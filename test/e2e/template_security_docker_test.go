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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pkg/sftp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

var _ = Describe("DevBoxTemplate, DeletionProtection, Non-Root Security & Docker-NRI", func() {
	BeforeEach(func() {
		env.requireOverlayNRI()
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			env.dumpNamespaceDiagnostics(env.testNS)
		}
	})

	It("should inherit DevBoxTemplate defaults, override fields, and enforce template deletionProtection", func() {
		tplName := "devbox-e2e-tpl-" + randomHex(3)
		boxName := "e2e-tplbox-" + randomHex(3)
		trueVal := true
		falseVal := false

		tpl := &devpilotv1alpha1.DevBoxTemplate{
			ObjectMeta: metav1.ObjectMeta{
				Name: tplName,
				Labels: map[string]string{
					labelE2E:    strTrue,
					labelE2ERun: env.runID,
				},
			},
			Spec: devpilotv1alpha1.DevBoxTemplateSpec{
				DisplayName: "E2E Template " + tplName,
				Description: "Automated E2E template inheritance and deletion protection test",
				Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
					Image:      env.baseImage,
					WorkingDir: "/workspace",
					Env: []corev1.EnvVar{
						{Name: "FROM_TEMPLATE", Value: "tpl-default"},
						{Name: "OVERRIDE_ME", Value: "from-tpl"},
					},
					Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    apiresource.MustParse("500m"),
							corev1.ResourceMemory: apiresource.MustParse("512Mi"),
						},
					},
					RootDisk: &devpilotv1alpha1.RootDiskSpec{
						Size: apiresource.MustParse(defaultRootDiskSizeStr),
					},
					Lifecycle: &devpilotv1alpha1.DevBoxLifecycle{
						DeletionProtection: &trueVal,
					},
				},
			},
		}
		Expect(env.k8sClient.Create(env.ctx, tpl)).To(Succeed())
		env.trackTemplate(tplName)
		DeferCleanup(func() {
			env.forceDeleteDevBox(env.testNS, boxName)
			env.assertNoDevBoxOrphans(env.testNS, boxName)
			_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, tpl))
		})

		By("creating DevBox referencing template (omitting image and rootDisk.size) with an env override")
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      boxName,
				Namespace: env.testNS,
				Labels:    map[string]string{labelE2E: strTrue, labelE2ERun: env.runID},
			},
			Spec: devpilotv1alpha1.DevBoxSpec{
				TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: tplName},
				Env: []corev1.EnvVar{
					{Name: "OVERRIDE_ME", Value: "from-devbox"},
				},
			},
		}
		Expect(env.k8sClient.Create(env.ctx, box)).To(Succeed())

		running := env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
		Expect(running.Finalizers).To(ContainElement(devpilotv1alpha1.AnnotationDeletionProtection))
		// Template-inherited deletionProtection also exempts from retention release.
		Expect(running.Status.ScheduledReleaseTime).To(BeNil())

		By("verifying template env inheritance and DevBox override inside the running container")
		stdout, stderr, err := env.execInPod(
			env.testNS, running.Status.PodName,
			shellBin, "-c", "printf '%s|%s' \"$FROM_TEMPLATE\" \"$OVERRIDE_ME\"",
		)
		Expect(err).NotTo(HaveOccurred(), "stderr=%s", stderr)
		Expect(stdout).To(Equal("tpl-default|from-devbox"))

		By("verifying deletion is blocked by template-aware Validating Webhook when deletionProtection is inherited")
		if env.hasWebhooks {
			delErr := env.k8sClient.Delete(env.ctx, running)
			Expect(delErr).To(HaveOccurred(), "expected deletion to be blocked by template deletionProtection")
			Expect(apierrors.IsForbidden(delErr)).To(BeTrue(), "expected Forbidden, got: %v", delErr)
		}

		By("explicitly setting deletionProtection=false to opt out of template default and deleting cleanly")
		var cur devpilotv1alpha1.DevBox
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur)).To(Succeed())
		orig := cur.DeepCopy()
		cur.Spec.Lifecycle.DeletionProtection = &falseVal
		Expect(env.k8sClient.Patch(env.ctx, &cur, client.MergeFrom(orig))).To(Succeed())

		boxKey := types.NamespacedName{Namespace: env.testNS, Name: boxName}
		Eventually(func(g Gomega) {
			var refreshed devpilotv1alpha1.DevBox
			g.Expect(env.k8sClient.Get(env.ctx, boxKey, &refreshed)).To(Succeed())
			g.Expect(refreshed.Finalizers).NotTo(ContainElement(devpilotv1alpha1.AnnotationDeletionProtection))
		}, shortTimeout, pollInterval).Should(Succeed())

		Expect(env.k8sClient.Delete(env.ctx, &cur)).To(Succeed())
		env.assertNoDevBoxOrphans(env.testNS, boxName)
	})

	It("should enforce non-root spec.security with PR_SET_NO_NEW_PRIVS on main process, SSH, and SFTP", func() {
		boxName := "e2e-nonroot-" + randomHex(3)
		signer, pubKey := generateSSHKeyPair()
		uid := int64(1000)
		gid := int64(1000)
		fsGrp := int64(1000)

		box := env.newMinimalDevBox(boxName)
		box.Spec.Security = &devpilotv1alpha1.DevBoxSecurity{
			RunAsUser:          &uid,
			RunAsGroup:         &gid,
			FSGroup:            &fsGrp,
			SupplementalGroups: []int64{2000},
		}
		box.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{
			AuthorizedKeys: []string{pubKey},
		}
		Expect(env.k8sClient.Create(env.ctx, box)).To(Succeed())
		DeferCleanup(func() {
			env.forceDeleteDevBox(env.testNS, boxName)
			env.assertNoDevBoxOrphans(env.testNS, boxName)
		})

		running := env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)

		By("verifying managed child process runs as UID/GID 1000 with NoNewPrivs=1")
		stdout, stderr, err := env.execInPod(
			env.testNS, running.Status.PodName,
			shellBin, "-c",
			"for p in /proc/[0-9]*; do "+
				"pid=$(basename \"$p\"); "+
				"[ \"$pid\" = \"1\" ] && continue; "+
				"grep -q 'sleep' \"$p/cmdline\" 2>/dev/null || continue; "+
				"awk '/^(Uid|Gid|NoNewPrivs):/ {print $1, $2}' \"$p/status\"; "+
				"break; "+
				"done",
		)
		Expect(err).NotTo(HaveOccurred(), "stderr=%s", stderr)
		Expect(stdout).To(ContainSubstring("Uid: 1000"))
		Expect(stdout).To(ContainSubstring("Gid: 1000"))
		Expect(stdout).To(ContainSubstring("NoNewPrivs: 1"))

		By("verifying SSH exec and SFTP subprocess both drop privileges to UID/GID 1000")
		var hkSec corev1.Secret
		Expect(env.k8sClient.Get(
			env.ctx,
			types.NamespacedName{Namespace: env.testNS, Name: boxName + "-hostkey"},
			&hkSec,
		)).To(Succeed())
		hostPub := strings.TrimSpace(string(hkSec.Data["ssh_host_ed25519_key.pub"]))

		localAddr, closePF, err := env.portForwardPod(env.testNS, running.Status.PodName, 22)
		Expect(err).NotTo(HaveOccurred())
		defer closePF()

		cli, err := dialDevBoxSSH(localAddr, signer, hostPub)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = cli.Close() }()

		idOut, err := sshRunCommand(cli, "id -u && id -g && grep '^NoNewPrivs:' /proc/self/status")
		Expect(err).NotTo(HaveOccurred(), "out=%s", idOut)
		Expect(idOut).To(ContainSubstring("1000"))
		Expect(idOut).To(ContainSubstring("NoNewPrivs:\t1"))

		got, err := sftpRoundTrip(cli, "/workspace/nonroot-sftp.txt", "uid1000-ok")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("uid1000-ok"))

		// Non-root SFTP must NOT be able to write to root-owned /etc.
		sc, err := sftp.NewClient(cli)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = sc.Close() }()
		_, rootWriteErr := sc.Create("/etc/nonroot-should-fail")
		Expect(rootWriteErr).To(HaveOccurred(), "non-root SFTP must not be able to write into /etc")
	})

	It("should support in-container Docker via docker-nri with persistent dataDisk under PSA baseline", func() {
		if !env.hasDockerNRI {
			Skip("cluster does not have docker-nri DaemonSet ready")
		}
		boxName := "e2e-docker-" + randomHex(3)
		box := env.newMinimalDevBox(boxName)
		box.Spec.Docker = &devpilotv1alpha1.DockerSpec{
			Enabled: true,
			DataDisk: &devpilotv1alpha1.DockerDiskSpec{
				Size: apiresource.MustParse(defaultRootDiskSizeStr),
			},
		}
		Expect(env.k8sClient.Create(env.ctx, box)).To(Succeed())
		DeferCleanup(func() {
			env.forceDeleteDevBox(env.testNS, boxName)
			env.assertNoDevBoxOrphans(env.testNS, boxName)
		})

		running := env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
		Expect(running.Status.DockerDiskPVC).To(Equal(boxName + "-docker"))

		By("verifying Pod carries docker-nri annotations and remains PSA-baseline unprivileged")
		var pod corev1.Pod
		podKey := types.NamespacedName{Namespace: env.testNS, Name: running.Status.PodName}
		Expect(env.k8sClient.Get(env.ctx, podKey, &pod)).To(Succeed())
		Expect(pod.Annotations).To(HaveKey(devpilotv1alpha1.AnnotationDockerMount))
		Expect(pod.Annotations).To(HaveKey(devpilotv1alpha1.AnnotationDockerDataMount))

		By("verifying docker daemon is reachable via docker-nri socket inside the DevBox")
		dockerCmd := "export PATH=/run/devbox-docker/bin:$PATH DOCKER_HOST=unix:///run/devbox-docker/docker.sock && " +
			"docker version --format '{{.Server.Version}}'"
		Eventually(func(g Gomega) {
			stdout, stderr, err := env.execInPod(
				env.testNS, running.Status.PodName,
				shellBin, "-c", dockerCmd,
			)
			g.Expect(err).NotTo(HaveOccurred(), "stderr=%s stdout=%s", stderr, stdout)
			g.Expect(strings.TrimSpace(stdout)).NotTo(BeEmpty())
		}, 90*time.Second, 2*time.Second).Should(Succeed())

		By("deleting DevBox and verifying both rootdisk and docker PVCs are removed")
		env.forceDeleteDevBox(env.testNS, boxName)
		env.assertNoDevBoxOrphans(env.testNS, boxName)
	})
})
