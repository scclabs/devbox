//go:build e2e

/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/metering"
)

var _ = Describe("DevBox Core Lifecycle, Persistence, SSH/SFTP, Routes & Metering", Ordered, func() {
	var (
		boxName      string
		cmName       string
		secName      string
		basicAuthSec string
		sshSigner1   ssh.Signer
		sshPubKey1   string
		sshSigner2   ssh.Signer
		sshPubKey2   string
		hostPubKey   string
		initialPodID types.UID
	)

	BeforeAll(func() {
		env.requireOverlayNRI()
		boxName = "e2e-life-" + randomHex(3)
		cmName = boxName + "-cfg"
		secName = boxName + "-sec"
		basicAuthSec = boxName + "-basic-creds"

		s1, pub1 := generateSSHKeyPair()
		s2, pub2 := generateSSHKeyPair()
		sshSigner1, sshPubKey1 = s1, pub1
		sshSigner2, sshPubKey2 = s2, pub2

		By("creating auxiliary ConfigMap, Secret, and custom port-auth Secret")
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cmName, Namespace: env.testNS},
			Data: map[string]string{
				"CM_VAR":      "from-configmap",
				"config.yaml": "mode: e2e-cm\n",
			},
		}
		Expect(env.k8sClient.Create(env.ctx, cm)).To(Succeed())

		sec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secName, Namespace: env.testNS},
			StringData: map[string]string{
				"SEC_VAR":   "from-secret",
				"token.txt": "super-secret-value",
			},
		}
		Expect(env.k8sClient.Create(env.ctx, sec)).To(Succeed())

		authSec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: basicAuthSec, Namespace: env.testNS},
			StringData: map[string]string{
				"username": "e2euser",
				"password": "e2epassword",
			},
		}
		Expect(env.k8sClient.Create(env.ctx, authSec)).To(Succeed())
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			env.dumpNamespaceDiagnostics(env.testNS)
		}
	})

	AfterAll(func() {
		if env == nil || boxName == "" {
			return
		}
		env.forceDeleteDevBox(env.testNS, boxName)
		env.assertNoDevBoxOrphans(env.testNS, boxName)
		for _, obj := range []client.Object{
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cmName, Namespace: env.testNS}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secName, Namespace: env.testNS}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: basicAuthSec, Namespace: env.testNS}},
		} {
			_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, obj))
		}
	})

	It("should boot a full-featured DevBox with security invariants, hooks, volumes, and routes", func() {
		shmPct := int32(60)
		scratchLimit := apiresource.MustParse("32Mi")
		box := env.newMinimalDevBox(boxName)
		box.Spec.ShmSizePercent = &shmPct
		box.Spec.Env = []corev1.EnvVar{
			{Name: "E2E_ENV", Value: "hello-devbox"},
		}
		box.Spec.EnvFrom = []corev1.EnvFromSource{
			{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: cmName}}},
			{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: secName}}},
		}
		box.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{
			{
				Name:      "cfg-vol",
				ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: cmName}},
				MountPath: "/etc/e2e-config.yaml",
				SubPath:   "config.yaml",
			},
			{
				Name:      "sec-vol",
				Secret:    &corev1.SecretVolumeSource{SecretName: secName},
				MountPath: "/mnt/e2e-secret",
			},
			{
				Name:      "scratch-vol",
				EmptyDir:  &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &scratchLimit},
				MountPath: "/mnt/e2e-scratch",
			},
		}
		box.Spec.Access = devpilotv1alpha1.DevBoxAccess{
			SSH: &devpilotv1alpha1.SSHAccess{
				AuthorizedKeys:             []string{sshPubKey1},
				AllowAgentForwarding:       true,
				AllowReversePortForwarding: true,
			},
			Ports: []devpilotv1alpha1.DevBoxPort{
				{
					Name:     "web",
					Port:     8080,
					Protocol: devpilotv1alpha1.PortProtocolHTTP,
					Auth:     &devpilotv1alpha1.DevBoxPortAuth{Mode: devpilotv1alpha1.PortAuthModeBearer},
				},
				{
					Name:     "app",
					Port:     8081,
					Protocol: devpilotv1alpha1.PortProtocolHTTP,
					Auth: &devpilotv1alpha1.DevBoxPortAuth{
						Mode:      devpilotv1alpha1.PortAuthModeBasic,
						SecretRef: &corev1.LocalObjectReference{Name: basicAuthSec},
					},
				},
				{
					Name:       "grpc",
					Port:       9090,
					Protocol:   devpilotv1alpha1.PortProtocolGRPC,
					Visibility: devpilotv1alpha1.PortVisibilityPublic,
				},
			},
		}
		box.Spec.Lifecycle = devpilotv1alpha1.DevBoxLifecycle{
			PostCreateCommand: []string{
				shellBin, "-c",
				"mkdir -p /workspace && echo 1 >> /workspace/.post-create-runs && echo init-ok > /workspace/init.txt",
			},
			PostStartCommand: []string{
				shellBin, "-c",
				"mkdir -p /workspace && echo start >> /workspace/.post-start-runs",
			},
		}

		Expect(env.k8sClient.Create(env.ctx, box)).To(Succeed())

		By("waiting for DevBox to become Running and Ready")
		running := env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
		Expect(running.Status.ActiveImageDigest).To(HavePrefix("sha256:"))
		Expect(running.Status.RootDiskPVC).To(Equal(boxName + "-rootdisk"))
		Expect(running.Status.PodName).NotTo(BeEmpty())
		Expect(running.Status.NodeName).NotTo(BeEmpty())
		Expect(running.Status.LastNodeName).To(Equal(running.Status.NodeName))
		Expect(running.Status.ServiceName).To(Equal(boxName))
		Expect(running.Status.ActiveSegment).NotTo(BeNil())
		Expect(running.Status.LastSegmentID).To(Equal(int64(1)))
		Expect(running.Status.ActiveSegment.Resources).To(HaveKey(corev1.ResourceCPU))

		rdCond := meta.FindStatusCondition(running.Status.Conditions, devpilotv1alpha1.ConditionRootDiskReady)
		Expect(rdCond).NotTo(BeNil())
		Expect(rdCond.Status).To(Equal(metav1.ConditionTrue))

		By("verifying Pod zero-privilege security contract, Guaranteed QoS, /dev/shm sizing, and NRI annotations")
		var pod corev1.Pod
		podKey := types.NamespacedName{Namespace: env.testNS, Name: running.Status.PodName}
		Expect(env.k8sClient.Get(env.ctx, podKey, &pod)).To(Succeed())
		initialPodID = pod.UID

		Expect(pod.Spec.HostNetwork).To(BeFalse())
		Expect(pod.Spec.HostPID).To(BeFalse())
		Expect(pod.Spec.HostIPC).To(BeFalse())
		Expect(pod.Spec.AutomountServiceAccountToken).NotTo(BeNil())
		Expect(*pod.Spec.AutomountServiceAccountToken).To(BeFalse())
		Expect(pod.Spec.SecurityContext).NotTo(BeNil())
		Expect(pod.Spec.SecurityContext.SeccompProfile).NotTo(BeNil())
		Expect(pod.Spec.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
		Expect(pod.Annotations).To(HaveKey(devpilotv1alpha1.AnnotationOverlayMount))
		Expect(pod.Annotations).To(HaveKey(devpilotv1alpha1.AnnotationOverlayBaseDigest))
		if env.hasResViewNRI {
			Expect(pod.Annotations).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationResViewEnable, strTrue))
		}

		var mainC *corev1.Container
		for i := range pod.Spec.Containers {
			if pod.Spec.Containers[i].Name == devboxContainer {
				mainC = &pod.Spec.Containers[i]
				break
			}
		}
		Expect(mainC).NotTo(BeNil())
		Expect(mainC.SecurityContext).NotTo(BeNil())
		if mainC.SecurityContext.Privileged != nil {
			Expect(*mainC.SecurityContext.Privileged).To(BeFalse())
		}
		Expect(mainC.SecurityContext.AllowPrivilegeEscalation).NotTo(BeNil())
		Expect(*mainC.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
		Expect(mainC.SecurityContext.Capabilities).NotTo(BeNil())
		Expect(mainC.SecurityContext.Capabilities.Drop).To(ContainElement(corev1.Capability("ALL")))
		Expect(mainC.SecurityContext.Capabilities.Add).NotTo(ContainElement(corev1.Capability("SYS_ADMIN")))
		Expect(mainC.SecurityContext.Capabilities.Add).NotTo(ContainElement(corev1.Capability("MKNOD")))
		// Guaranteed QoS mirroring: requests match limits.
		Expect(mainC.Resources.Requests.Cpu().Cmp(*mainC.Resources.Limits.Cpu())).To(Equal(0))
		Expect(mainC.Resources.Requests.Memory().Cmp(*mainC.Resources.Limits.Memory())).To(Equal(0))
		// Default TCP :22 readiness probe injected when SSH enabled.
		Expect(mainC.ReadinessProbe).NotTo(BeNil())
		Expect(mainC.ReadinessProbe.TCPSocket).NotTo(BeNil())
		Expect(mainC.ReadinessProbe.TCPSocket.Port.IntVal).To(Equal(int32(22)))

		// Verify /dev/shm emptyDir sizeLimit is 60% of 512Mi (~307Mi).
		var shmVol *corev1.Volume
		for i := range pod.Spec.Volumes {
			if pod.Spec.Volumes[i].Name == "shm" {
				shmVol = &pod.Spec.Volumes[i]
				break
			}
		}
		Expect(shmVol).NotTo(BeNil())
		Expect(shmVol.EmptyDir).NotTo(BeNil())
		Expect(shmVol.EmptyDir.Medium).To(Equal(corev1.StorageMediumMemory))
		Expect(shmVol.EmptyDir.SizeLimit).NotTo(BeNil())
		Expect(shmVol.EmptyDir.SizeLimit.Value()).To(BeNumerically("~", (512<<20)*60/100, 1<<20))

		By("verifying shared Service, HostKey Secret, managed port-auth Secret, and northbound routes")
		var svc corev1.Service
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &svc)).To(Succeed())
		Expect(svc.Spec.Ports).To(HaveLen(4))

		var hkSec corev1.Secret
		hkKey := types.NamespacedName{Namespace: env.testNS, Name: boxName + "-hostkey"}
		Expect(env.k8sClient.Get(env.ctx, hkKey, &hkSec)).To(Succeed())
		Expect(hkSec.Data).To(HaveKey("ssh_host_ed25519_key"))
		Expect(hkSec.Data).To(HaveKey("ssh_host_ed25519_key.pub"))
		Expect(hkSec.Data).To(HaveKey("authorized_keys"))
		hostPubKey = strings.TrimSpace(string(hkSec.Data["ssh_host_ed25519_key.pub"]))

		if env.hasHTTPGateway {
			var webAuthSec corev1.Secret
			Expect(env.k8sClient.Get(
				env.ctx,
				types.NamespacedName{Namespace: env.testNS, Name: boxName + "-port-web-auth"},
				&webAuthSec,
			)).To(Succeed())
			Expect(webAuthSec.Labels).To(HaveKeyWithValue(devpilotv1alpha1.LabelAuthManaged, strTrue))
			Expect(webAuthSec.Labels).To(HaveKeyWithValue(devpilotv1alpha1.LabelAuthCredentials, strTrue))
			Expect(webAuthSec.Data).To(HaveKey("token"))

			webRoute := &unstructured.Unstructured{}
			webRoute.SetGroupVersionKind(httpRouteGVK)
			Expect(env.k8sClient.Get(
				env.ctx,
				types.NamespacedName{Namespace: env.testNS, Name: boxName + "-web"},
				webRoute,
			)).To(Succeed())
			webAnn := webRoute.GetAnnotations()
			Expect(webAnn).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationAuthMode, "bearer"))
			Expect(webAnn).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationAuthSecret, boxName+"-port-web-auth"))
			Expect(webAnn).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationAuthStripAuthorization, strTrue))

			appRoute := &unstructured.Unstructured{}
			appRoute.SetGroupVersionKind(httpRouteGVK)
			Expect(env.k8sClient.Get(
				env.ctx,
				types.NamespacedName{Namespace: env.testNS, Name: boxName + "-app"},
				appRoute,
			)).To(Succeed())
			Expect(appRoute.GetAnnotations()).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationAuthMode, "basic"))
			Expect(appRoute.GetAnnotations()).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationAuthSecret, basicAuthSec))
			Expect(appRoute.GetAnnotations()).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationAuthStripAuthorization, "false"))

			grpcRoute := &unstructured.Unstructured{}
			grpcRoute.SetGroupVersionKind(grpcRouteGVK)
			Expect(env.k8sClient.Get(
				env.ctx,
				types.NamespacedName{Namespace: env.testNS, Name: boxName + "-grpc"},
				grpcRoute,
			)).To(Succeed())
			Expect(grpcRoute.GetAnnotations()).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationVisibility, "public"))

			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.DevBox
				g.Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur)).To(Succeed())
				g.Expect(cur.Status.Endpoints).NotTo(BeNil())
				g.Expect(cur.Status.Endpoints.Ports).To(HaveKey("web"))
				g.Expect(cur.Status.Endpoints.Ports).To(HaveKey("app"))
				g.Expect(cur.Status.Endpoints.Ports).To(HaveKey("grpc"))
			}, shortTimeout, pollInterval).Should(Succeed())
		}

		if env.hasSSHGateway {
			sshRoute := &unstructured.Unstructured{}
			sshRoute.SetGroupVersionKind(sshRouteGVK)
			Expect(env.k8sClient.Get(
				env.ctx,
				types.NamespacedName{Namespace: env.testNS, Name: boxName},
				sshRoute,
			)).To(Succeed())
			rules, found, err := unstructured.NestedSlice(sshRoute.Object, "spec", "rules")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(rules).NotTo(BeEmpty())

			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.DevBox
				g.Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur)).To(Succeed())
				g.Expect(cur.Status.Endpoints).NotTo(BeNil())
				g.Expect(cur.Status.Endpoints.SSH).To(HavePrefix("ssh://"))
			}, shortTimeout, pollInterval).Should(Succeed())
		}
	})

	It("should verify fail-closed overlay-nri, hooks, mounts, resview-nri, SSH/SFTP, and diagnostics", func() {
		var box devpilotv1alpha1.DevBox
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &box)).To(Succeed())

		By("verifying inside container via pods/exec: overlay-nri intercepted raw rootdisk, hooks & mounts work")
		script := strings.Join([]string{
			"set -e",
			"test ! -d /mnt/.devbox-rootdisk/upper",
			"test -f /var/lib/devbox/.post-create-done",
			"test \"$(wc -l < /workspace/.post-create-runs)\" -eq 1",
			"test \"$(wc -l < /workspace/.post-start-runs)\" -eq 1",
			"test \"$(cat /workspace/init.txt)\" = \"init-ok\"",
			"test \"$E2E_ENV\" = \"hello-devbox\"",
			"test \"$CM_VAR\" = \"from-configmap\"",
			"test \"$SEC_VAR\" = \"from-secret\"",
			"grep -q 'mode: e2e-cm' /etc/e2e-config.yaml",
			"test \"$(cat /mnt/e2e-secret/token.txt)\" = \"super-secret-value\"",
			"test -w /mnt/e2e-scratch",
			"if touch /mnt/e2e-secret/should-fail 2>/dev/null; then exit 99; fi",
			"echo ok",
		}, " && ")
		stdout, stderr, err := env.execInPod(env.testNS, box.Status.PodName, shellBin, "-c", script)
		Expect(err).NotTo(HaveOccurred(), "stderr=%s stdout=%s", stderr, stdout)
		Expect(strings.TrimSpace(stdout)).To(Equal("ok"))

		if env.hasResViewNRI {
			By("verifying resview-nri reflects Pod memory limit in /proc/meminfo")
			memOut, memErr, err := env.execInPod(
				env.testNS, box.Status.PodName,
				shellBin, "-c", "awk '/^MemTotal:/ {print $2}' /proc/meminfo",
			)
			Expect(err).NotTo(HaveOccurred(), "stderr=%s", memErr)
			memKB, parseErr := strconv.ParseInt(strings.TrimSpace(memOut), 10, 64)
			Expect(parseErr).NotTo(HaveOccurred())
			// 512Mi = 524288 KiB; verify MemTotal is bounded near 512Mi (not host RAM).
			Expect(memKB).To(BeNumerically("<=", 600*1024), "expected resview-nri virtualized MemTotal <= 600MiB")
		}

		By("connecting via built-in Go SSH server over SPDY port-forward (hostkey pinning, exec, SFTP, -L)")
		localAddr, closePF, err := env.portForwardPod(env.testNS, box.Status.PodName, 22)
		Expect(err).NotTo(HaveOccurred())
		defer closePF()

		sshCli, err := dialDevBoxSSH(localAddr, sshSigner1, hostPubKey)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = sshCli.Close() }()

		sshCmd := "pwd && echo persisted-v1 > /workspace/ssh-persisted.txt && " +
			"echo etc-v1 > /etc/devbox-persisted.conf && echo done"
		out, err := sshRunCommand(sshCli, sshCmd)
		Expect(err).NotTo(HaveOccurred(), "ssh exec output=%s", out)
		Expect(out).To(ContainSubstring("/workspace"))
		Expect(out).To(ContainSubstring("done"))

		By("verifying built-in Go SFTP upload and download round-trip")
		sftpPayload := "sftp-e2e-payload-" + env.runID
		got, err := sftpRoundTrip(sshCli, "/workspace/sftp-test.txt", sftpPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(sftpPayload))

		By("verifying SSH direct-tcpip loopback forwarding works and non-loopback is rejected")
		loopConn, err := sshCli.Dial("tcp", "127.0.0.1:22")
		Expect(err).NotTo(HaveOccurred())
		_ = loopConn.Close()

		nonLoopConn, nonLoopErr := sshCli.Dial("tcp", "10.255.255.1:80")
		if nonLoopConn != nil {
			_ = nonLoopConn.Close()
		}
		Expect(nonLoopErr).To(HaveOccurred(), "non-loopback SSH local forwarding must be rejected")

		if env.diagnosticsIntv > 0 && env.diagnosticsIntv <= 60*time.Second {
			By("waiting for periodic runtime diagnostics snapshot to populate status.diagnostics")
			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.DevBox
				g.Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur)).To(Succeed())
				g.Expect(cur.Status.Diagnostics).NotTo(BeNil())
				g.Expect(cur.Status.Diagnostics.SampledAt).NotTo(BeNil())
				g.Expect(cur.Status.Diagnostics.RootDiskTotalBytes).To(BeNumerically(">", 0))
			}, 90*time.Second, 2*time.Second).Should(Succeed())
		}
	})

	It("should support live hot-updates: SSH key reload, port/auth pruning, and online rootdisk expansion", func() {
		By("adding a second SSH key and verifying hot-reload without recreating the Pod")
		var box devpilotv1alpha1.DevBox
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &box)).To(Succeed())
		orig := box.DeepCopy()
		box.Spec.Access.SSH.AuthorizedKeys = append(box.Spec.Access.SSH.AuthorizedKeys, sshPubKey2)
		Expect(env.k8sClient.Patch(env.ctx, &box, client.MergeFrom(orig))).To(Succeed())

		// Verify second key authenticates over SSH while Pod UID remains unchanged.
		localAddr, closePF, err := env.portForwardPod(env.testNS, box.Status.PodName, 22)
		Expect(err).NotTo(HaveOccurred())
		defer closePF()

		Eventually(func(g Gomega) {
			cli2, dialErr := dialDevBoxSSH(localAddr, sshSigner2, hostPubKey)
			g.Expect(dialErr).NotTo(HaveOccurred())
			defer func() { _ = cli2.Close() }()
			res, runErr := sshRunCommand(cli2, "echo key2-ok")
			g.Expect(runErr).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(res)).To(Equal("key2-ok"))
		}, defaultTimeout, 2*time.Second).Should(Succeed())

		var pod corev1.Pod
		podKey := types.NamespacedName{Namespace: env.testNS, Name: box.Status.PodName}
		Expect(env.k8sClient.Get(env.ctx, podKey, &pod)).To(Succeed())
		Expect(pod.UID).To(Equal(initialPodID), "hot-updating authorizedKeys must not recreate the Pod")

		By("expanding rootDisk.size online from 2Gi to 3Gi")
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &box)).To(Succeed())
		orig = box.DeepCopy()
		box.Spec.RootDisk.Size = apiresource.MustParse("3Gi")
		Expect(env.k8sClient.Patch(env.ctx, &box, client.MergeFrom(orig))).To(Succeed())

		Eventually(func(g Gomega) {
			var pvc corev1.PersistentVolumeClaim
			g.Expect(env.k8sClient.Get(
				env.ctx,
				types.NamespacedName{Namespace: env.testNS, Name: boxName + "-rootdisk"},
				&pvc,
			)).To(Succeed())
			req := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
			g.Expect(req.Cmp(apiresource.MustParse("3Gi"))).To(Equal(0))
		}, shortTimeout, pollInterval).Should(Succeed())

		By("removing a managed-auth HTTP port and verifying its HTTPRoute and managed Secret are pruned")
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &box)).To(Succeed())
		orig = box.DeepCopy()
		box.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{
			Name:       "grpc",
			Port:       9090,
			Protocol:   devpilotv1alpha1.PortProtocolGRPC,
			Visibility: devpilotv1alpha1.PortVisibilityPublic,
		}}
		Expect(env.k8sClient.Patch(env.ctx, &box, client.MergeFrom(orig))).To(Succeed())

		if env.hasHTTPGateway {
			Eventually(func(g Gomega) {
				var sec corev1.Secret
				secKey := types.NamespacedName{Namespace: env.testNS, Name: boxName + "-port-web-auth"}
				err := env.k8sClient.Get(env.ctx, secKey, &sec)
				g.Expect(client.IgnoreNotFound(err)).To(Succeed())
				g.Expect(err).To(HaveOccurred(), "managed port-web-auth Secret should be pruned")

				route := &unstructured.Unstructured{}
				route.SetGroupVersionKind(httpRouteGVK)
				rErr := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName + "-web"}, route)
				g.Expect(rErr).To(HaveOccurred(), "HTTPRoute for removed port web should be pruned")
			}, defaultTimeout, pollInterval).Should(Succeed())
		}
		// Wait for DevBox to return Ready after port change Pod recreation.
		env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
	})

	It("should persist rootfs across Stop -> Start, close/reopen metering segments, and keep SSH hostkey stable", func() {
		By("stopping the DevBox declaratively")
		var box devpilotv1alpha1.DevBox
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &box)).To(Succeed())
		orig := box.DeepCopy()
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(env.k8sClient.Patch(env.ctx, &box, client.MergeFrom(orig))).To(Succeed())

		stopped := env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseStopped, false, defaultTimeout)
		Expect(stopped.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonUserStopped))
		Expect(stopped.Status.StoppedAt).NotTo(BeNil())
		Expect(stopped.Status.NonRunningSince).NotTo(BeNil())
		Expect(stopped.Status.ActiveSegment).To(BeNil())
		Expect(stopped.Status.TotalUsageSeconds).To(BeNumerically(">=", 1))
		Expect(stopped.Status.PodName).To(BeEmpty())

		By("verifying metering outbox drains pendingSegments and emits UsageSegmentClosed event")
		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBox
			g.Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur)).To(Succeed())
			g.Expect(cur.Status.PendingSegments).To(BeEmpty())
		}, shortTimeout, pollInterval).Should(Succeed())

		Eventually(func(g Gomega) {
			var evs corev1.EventList
			g.Expect(env.k8sClient.List(env.ctx, &evs, client.InNamespace(env.testNS))).To(Succeed())
			found := false
			for i := range evs.Items {
				if evs.Items[i].InvolvedObject.Name == boxName &&
					evs.Items[i].Reason == metering.EventReasonSegmentClosed {
					found = true
					break
				}
			}
			g.Expect(found).To(BeTrue(), "expected UsageSegmentClosed metering event on %s", boxName)
		}, shortTimeout, pollInterval).Should(Succeed())

		By("verifying rootdisk PVC, Service, and HostKey Secret survive while Stopped")
		var pvc corev1.PersistentVolumeClaim
		pvcKey := types.NamespacedName{Namespace: env.testNS, Name: boxName + "-rootdisk"}
		Expect(env.k8sClient.Get(env.ctx, pvcKey, &pvc)).To(Succeed())
		var svc corev1.Service
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &svc)).To(Succeed())

		By("starting the DevBox back up")
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &box)).To(Succeed())
		orig = box.DeepCopy()
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
		Expect(env.k8sClient.Patch(env.ctx, &box, client.MergeFrom(orig))).To(Succeed())

		restarted := env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
		Expect(restarted.Status.StopReason).To(BeEmpty())
		Expect(restarted.Status.ActiveSegment).NotTo(BeNil())
		Expect(restarted.Status.LastSegmentID).To(BeNumerically(">=", 2))

		By("verifying files in /workspace and /etc persisted, postCreate did NOT re-run, and postStart DID re-run")
		verifyScript := strings.Join([]string{
			"set -e",
			"test \"$(cat /workspace/ssh-persisted.txt)\" = \"persisted-v1\"",
			"test \"$(cat /etc/devbox-persisted.conf)\" = \"etc-v1\"",
			"test \"$(cat /workspace/sftp-test.txt)\" = \"sftp-e2e-payload-" + env.runID + "\"",
			"test \"$(wc -l < /workspace/.post-create-runs)\" -eq 1",
			"test \"$(wc -l < /workspace/.post-start-runs)\" -ge 2",
			"echo persist-ok",
		}, " && ")
		stdout, stderr, err := env.execInPod(env.testNS, restarted.Status.PodName, shellBin, "-c", verifyScript)
		Expect(err).NotTo(HaveOccurred(), "stderr=%s stdout=%s", stderr, stdout)
		Expect(strings.TrimSpace(stdout)).To(Equal("persist-ok"))

		By("verifying SSH hostkey remained identical after Stop -> Start")
		localAddr, closePF, err := env.portForwardPod(env.testNS, restarted.Status.PodName, 22)
		Expect(err).NotTo(HaveOccurred())
		defer closePF()
		sshCli, err := dialDevBoxSSH(localAddr, sshSigner1, hostPubKey)
		Expect(err).NotTo(HaveOccurred())
		_ = sshCli.Close()
	})

	It("should recover automatically with rootdisk intact when the workload Pod is abruptly killed", func() {
		var box devpilotv1alpha1.DevBox
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &box)).To(Succeed())
		oldPodName := box.Status.PodName
		var oldPod corev1.Pod
		oldPodKey := types.NamespacedName{Namespace: env.testNS, Name: oldPodName}
		Expect(env.k8sClient.Get(env.ctx, oldPodKey, &oldPod)).To(Succeed())
		oldUID := oldPod.UID

		By("force-deleting the running workload Pod to simulate an abrupt container/node crash")
		grace := int64(0)
		Expect(env.k8sClient.Delete(env.ctx, &oldPod, &client.DeleteOptions{GracePeriodSeconds: &grace})).To(Succeed())

		By("waiting for controller to recreate the Pod with a new UID and return DevBox to Ready")
		var recoveredPod corev1.Pod
		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBox
			g.Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur)).To(Succeed())
			g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
			cond := meta.FindStatusCondition(cur.Status.Conditions, devpilotv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			podKey := types.NamespacedName{Namespace: env.testNS, Name: cur.Status.PodName}
			g.Expect(env.k8sClient.Get(env.ctx, podKey, &recoveredPod)).To(Succeed())
			g.Expect(recoveredPod.UID).NotTo(Equal(oldUID))
		}, defaultTimeout, pollInterval).Should(Succeed())

		By("verifying persisted files survived abrupt Pod termination")
		stdout, stderr, err := env.execInPod(
			env.testNS, recoveredPod.Name,
			shellBin, "-c", "cat /workspace/ssh-persisted.txt",
		)
		Expect(err).NotTo(HaveOccurred(), "stderr=%s", stderr)
		Expect(strings.TrimSpace(stdout)).To(Equal("persisted-v1"))
	})

	It("should delete cleanly and leave zero orphan resources", func() {
		env.forceDeleteDevBox(env.testNS, boxName)
		env.assertNoDevBoxOrphans(env.testNS, boxName)
	})
})
