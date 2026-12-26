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

package controller

import (
	"bytes"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func renderDevBoxChartTemplates(extraArgs ...string) ([]*unstructured.Unstructured, string) {
	chartPath := filepath.Join("..", "..", "charts", "devbox")
	args := append([]string{"template", ValueManagedBy, chartPath, "--namespace", DefaultPrewarmNamespace}, extraArgs...)
	cmd := exec.Command("helm", args...)
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "helm template failed: %s", string(out))

	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	var objs []*unstructured.Unstructured
	for {
		u := &unstructured.Unstructured{}
		err := dec.Decode(&u.Object)
		if err == io.EOF {
			break
		}
		Expect(err).NotTo(HaveOccurred())
		if len(u.Object) == 0 || u.GetKind() == "" {
			continue
		}
		objs = append(objs, u)
	}
	return objs, string(out)
}

func clientAsImpersonatedUser(username string) client.Client {
	rc := rest.CopyConfig(cfg)
	rc.Impersonate = rest.ImpersonationConfig{UserName: username}
	c, err := client.New(rc, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	return c
}

var _ = Describe("Chart NRI ValidatingAdmissionPolicy & NetworkPolicy Templates", Ordered, func() {
	It("renders skipNamespaceLabelKeys into deployment args, RBAC, and Cilium CCNP cleanly", func() {
		objs, raw := renderDevBoxChartTemplates(
			"--set", "networkPolicy.tenant.enabled=true",
			"--set", "networkPolicy.tenant.ciliumNodeLocalDNS.enabled=true",
			"--set", "networkPolicy.tenant.skipNamespaceLabelKeys={platform.example.com/netpol-managed}",
		)
		Expect(raw).To(ContainSubstring("--tenant-netpol-skip-namespace-label-keys=platform.example.com/netpol-managed"))

		var foundCCNP, foundRole bool
		for _, obj := range objs {
			switch obj.GetKind() {
			case "CiliumClusterwideNetworkPolicy":
				foundCCNP = true
				exprs, found, err := unstructured.NestedSlice(obj.Object, "spec", "endpointSelector", "matchExpressions")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())
				var matchedSkip bool
				for _, e := range exprs {
					m, _ := e.(map[string]any)
					if m["key"] == "k8s:io.cilium.k8s.namespace.labels.platform.example.com/netpol-managed" &&
						m["operator"] == "DoesNotExist" {
						matchedSkip = true
					}
				}
				Expect(matchedSkip).To(BeTrue(), "expected Cilium CCNP DoesNotExist selector for skipNamespaceLabelKeys")
			case "ClusterRole":
				if obj.GetName() == "devbox-manager" {
					foundRole = true
					rules, _, _ := unstructured.NestedSlice(obj.Object, "rules")
					var hasNSGet bool
					for _, r := range rules {
						rm, _ := r.(map[string]any)
						resources, _, _ := unstructured.NestedStringSlice(rm, "resources")
						verbs, _, _ := unstructured.NestedStringSlice(rm, "verbs")
						if len(resources) == 1 && resources[0] == "namespaces" && len(verbs) == 1 && verbs[0] == "get" {
							hasNSGet = true
						}
					}
					Expect(hasNSGet).To(BeTrue(), "expected read-only namespaces get rule when skipNamespaceLabelKeys is set")
				}
			}
		}
		Expect(foundCCNP).To(BeTrue())
		Expect(foundRole).To(BeTrue())

		// Without skipNamespaceLabelKeys, devbox-manager ClusterRole must NOT request namespaces RBAC.
		_, defaultRaw := renderDevBoxChartTemplates("--set", "networkPolicy.tenant.enabled=true")
		Expect(defaultRaw).NotTo(ContainSubstring("- namespaces"))

		// Chart models commit.registrySecret, wake.service.namespace, and explicit empty exemptGroups: [].
		const customWakeNS = "custom-wake-ns"
		wakeObjs, chartRaw := renderDevBoxChartTemplates(
			"--set", "commit.registrySecret=team-push-secret",
			"--set", "wake.enabled=true",
			"--set", "wake.service.namespace="+customWakeNS,
			"--set", "admissionPolicy.nri.enabled=true",
			"--set-json", "admissionPolicy.nri.exemptGroups=[]",
		)
		Expect(chartRaw).To(ContainSubstring("--devbox-registry-secret=team-push-secret"))
		Expect(chartRaw).To(ContainSubstring("--wake-service-namespace=" + customWakeNS))
		Expect(chartRaw).NotTo(ContainSubstring("system:masters"))
		var foundWakeRoleInCustomNS, foundWakeSvc bool
		for _, obj := range wakeObjs {
			if obj.GetKind() == "Role" && obj.GetName() == "devbox-wake-referencegrant" && obj.GetNamespace() == customWakeNS {
				foundWakeRoleInCustomNS = true
			}
			if obj.GetKind() == "Service" && obj.GetName() == ValueManagedBy+"-wake" {
				foundWakeSvc = true
			}
		}
		Expect(foundWakeRoleInCustomNS).To(BeTrue(), "expected wake-referencegrant Role in wake.service.namespace")
		Expect(foundWakeSvc).To(BeFalse(), "must not render local wake Service when wake.service.namespace targets another namespace")

		// Pre-existing cert-manager Certificate works when certificateName is supplied without issuerRef.name.
		_, whRaw := renderDevBoxChartTemplates(
			"--set", "webhook.enabled=true",
			"--set", "webhook.certManager.enabled=true",
			"--set", "webhook.certManager.certificateName=existing-cert",
			"--set", "metrics.tls.secretName=metrics-cert-secret",
			"--set", "wake.enabled=true",
			"--set", "wake.networkPolicy.enabled=true",
			"--set", "wake.networkPolicy.metricsAllowedNamespaces={monitoring}",
		)
		Expect(whRaw).To(ContainSubstring("cert-manager.io/inject-ca-from: devbox-system/existing-cert"))
		Expect(whRaw).To(ContainSubstring("--metrics-cert-path=/tmp/k8s-metrics-server/serving-certs"))
		Expect(whRaw).To(ContainSubstring("kubernetes.io/metadata.name: \"monitoring\""))

		// wake.service.create=false without wake.service.name omits --wake-service-* and wake-rbac.yaml,
		// and wake.authTokenNamespaces quotes CSV values properly.
		noSvcObjs, noSvcRaw := renderDevBoxChartTemplates(
			"--set", "wake.enabled=true",
			"--set", "wake.service.create=false",
			"--set", "wake.authTokenNamespaces={gateway-system,ssh-gateway}",
		)
		Expect(noSvcRaw).NotTo(ContainSubstring("--wake-service-name="))
		Expect(noSvcRaw).NotTo(ContainSubstring("--wake-service-namespace="))
		Expect(noSvcRaw).To(ContainSubstring("\"--wake-auth-token-namespaces=gateway-system,ssh-gateway\""))
		for _, obj := range noSvcObjs {
			Expect(obj.GetName()).NotTo(Equal("devbox-wake-referencegrant"))
		}

		// Invalid httpGateway without access.domain and webhook metering without URL must fail Helm render.
		chartPath := filepath.Join("..", "..", "charts", "devbox")
		outGW, errGW := exec.Command("helm", "template", ValueManagedBy, chartPath,
			"--set", "access.httpGateway=envoy-gw", "--set", "access.domain=").CombinedOutput()
		Expect(errGW).To(HaveOccurred())
		Expect(string(outGW)).To(ContainSubstring("access.domain is required"))

		outMeter, errMeter := exec.Command("helm", "template", ValueManagedBy, chartPath,
			"--set", "metering.sink=webhook", "--set", "metering.webhook.url=").CombinedOutput()
		Expect(errMeter).To(HaveOccurred())
		Expect(string(outMeter)).To(ContainSubstring("metering.webhook.url must be an http:// or https:// URL"))
	})

	It("blocks forged NRI annotations on CREATE/UPDATE while allowing unchanged NRI annotations on UPDATE", func() {
		objs, _ := renderDevBoxChartTemplates(
			"--set", "admissionPolicy.nri.enabled=true",
		)
		var applied []*unstructured.Unstructured
		for _, kind := range []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"} {
			for _, obj := range objs {
				if obj.GetKind() != kind {
					continue
				}
				o := obj.DeepCopy()
				Expect(k8sClient.Create(ctx, o)).To(Succeed())
				applied = append(applied, o)
			}
		}
		Expect(applied).To(HaveLen(2))
		DeferCleanup(func() {
			for _, obj := range slices.Backward(applied) {
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, obj))
			}
		})

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "nri-vap-test"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, ns)) })

		// Grant Pod CRUD (including pods/ephemeralcontainers) to test principals so RBAC passes and the VAP executes.
		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-rw", Namespace: ns.Name},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{""},
				Resources: []string{"pods", "pods/ephemeralcontainers"},
				Verbs:     []string{"get", "list", "create", "update", "patch", "delete"},
			}},
		}
		rb := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-rw", Namespace: ns.Name},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "system:serviceaccount:devbox-system:devbox-controller-manager"},
				{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "system:serviceaccount:kueue-system:kueue-controller-manager"},
				{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "tenant-alice"},
			},
		}
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		Expect(k8sClient.Create(ctx, rb)).To(Succeed())

		devboxCli := clientAsImpersonatedUser("system:serviceaccount:devbox-system:devbox-controller-manager")
		kueueCli := clientAsImpersonatedUser("system:serviceaccount:kueue-system:kueue-controller-manager")
		tenantCli := clientAsImpersonatedUser("tenant-alice")

		// Wait for VAP compilation and activation without CEL type warnings.
		Eventually(func(g Gomega) {
			pol := &unstructured.Unstructured{}
			pol.SetGroupVersionKind(applied[0].GroupVersionKind())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(applied[0]), pol)).To(Succeed())
			warns, _, _ := unstructured.NestedSlice(pol.Object, "status", "typeChecking", "expressionWarnings")
			g.Expect(warns).To(BeEmpty(), "devbox-nri-annotations has CEL type warnings: %v", warns)

			probe := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "vap-warmup",
					Namespace:   ns.Name,
					Annotations: map[string]string{"overlay.nri.scclabs.dev/mount.devbox": "/mnt"},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "probe", Image: testDevBoxImage}}},
			}
			err := tenantCli.Create(ctx, probe, client.DryRunAll)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring("devbox-nri-annotations"))
		}, 15*time.Second, 200*time.Millisecond).Should(Succeed())

		// 1. Non-exempt tenant CREATE with any of the three NRI prefixes is denied.
		for _, tc := range []struct {
			name string
			key  string
		}{
			{"forge-overlay", "overlay.nri.scclabs.dev/mount.app"},
			{"forge-docker", "docker.nri.scclabs.dev/enabled"},
			{"forge-resview", "resview.nri.scclabs.dev/enabled"},
		} {
			forged := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        tc.name,
					Namespace:   ns.Name,
					Annotations: map[string]string{tc.key: annotationValueTrue},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "forged", Image: testDevBoxImage}}},
			}
			err := tenantCli.Create(ctx, forged)
			Expect(err).To(HaveOccurred(), "expected %s denied", tc.name)
			Expect(err.Error()).To(ContainSubstring("devbox-nri-annotations"))
		}

		// 2. DevBox controller creates a gated Pod with all three NRI annotation prefixes.
		const commitRegVol = "registry"
		devboxPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "devbox-kueue-pod",
				Namespace: ns.Name,
				Labels: map[string]string{
					LabelManagedBy: ValueManagedBy,
				},
				Annotations: map[string]string{
					"overlay.nri.scclabs.dev/mount.devbox": "/mnt/.devbox-rootdisk",
					"docker.nri.scclabs.dev/enabled":       annotationValueTrue,
					"resview.nri.scclabs.dev/enabled":      annotationValueTrue,
				},
			},
			Spec: corev1.PodSpec{
				SchedulingGates: []corev1.PodSchedulingGate{{Name: "kueue.x-k8s.io/topology"}},
				Containers:      []corev1.Container{{Name: MainContainerName, Image: testDevBoxImage}},
				Volumes: []corev1.Volume{
					{
						Name:         RootDiskVolumeName,
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					},
					{
						Name:         InitVolumeName,
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					},
					{
						Name:         commitRegVol,
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					},
				},
			},
		}
		Expect(devboxCli.Create(ctx, devboxPod)).To(Succeed())

		// 3. Kueue controller (NOT in exemptUsers!) removes schedulingGates without touching NRI annotations: ALLOWED.
		kueueUpdated := &corev1.Pod{}
		Expect(kueueCli.Get(ctx, client.ObjectKeyFromObject(devboxPod), kueueUpdated)).To(Succeed())
		kueueUpdated.Spec.SchedulingGates = nil
		if kueueUpdated.Labels == nil {
			kueueUpdated.Labels = map[string]string{}
		}
		kueueUpdated.Labels["kueue.x-k8s.io/admitted"] = annotationValueTrue
		Expect(kueueCli.Update(ctx, kueueUpdated)).To(Succeed())

		// 4. Non-exempt caller trying to modify, add, or remove any NRI annotation on UPDATE is DENIED.
		tamperMod := kueueUpdated.DeepCopy()
		tamperMod.Annotations["docker.nri.scclabs.dev/enabled"] = "false"
		errMod := tenantCli.Update(ctx, tamperMod)
		Expect(errMod).To(HaveOccurred())
		Expect(errMod.Error()).To(ContainSubstring("devbox-nri-annotations"))

		tamperAdd := kueueUpdated.DeepCopy()
		tamperAdd.Annotations["overlay.nri.scclabs.dev/reset.devbox"] = annotationValueTrue
		errAdd := tenantCli.Update(ctx, tamperAdd)
		Expect(errAdd).To(HaveOccurred())
		Expect(errAdd.Error()).To(ContainSubstring("devbox-nri-annotations"))

		tamperDel := kueueUpdated.DeepCopy()
		delete(tamperDel.Annotations, "resview.nri.scclabs.dev/enabled")
		errDel := tenantCli.Update(ctx, tamperDel)
		Expect(errDel).To(HaveOccurred())
		Expect(errDel.Error()).To(ContainSubstring("devbox-nri-annotations"))

		// 5. Non-exempt caller trying to strip app.kubernetes.io/managed-by=devbox label on UPDATE is DENIED.
		tamperLabel := kueueUpdated.DeepCopy()
		delete(tamperLabel.Labels, LabelManagedBy)
		errLabel := tenantCli.Update(ctx, tamperLabel)
		Expect(errLabel).To(HaveOccurred())
		Expect(errLabel.Error()).To(ContainSubstring("devbox-nri-annotations"))

		// 6. Ephemeral debug containers mounting internal sensitive volumes (rootdisk,
		// devbox-init, registry) on a DevBox-managed Pod are DENIED, whereas a
		// volumeMount-free debug container is ALLOWED.
		for _, badVol := range []string{RootDiskVolumeName, InitVolumeName, commitRegVol} {
			ephemEscape := kueueUpdated.DeepCopy()
			ephemEscape.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
				EphemeralContainerCommon: corev1.EphemeralContainerCommon{
					Name:         "escape-" + badVol,
					Image:        testDevBoxImage,
					VolumeMounts: []corev1.VolumeMount{{Name: badVol, MountPath: "/raw"}},
				},
			}}
			errEphem := tenantCli.SubResource("ephemeralcontainers").Update(ctx, ephemEscape)
			Expect(errEphem).To(HaveOccurred(), "expected ephemeralContainer mounting %s to be denied", badVol)
			Expect(errEphem.Error()).To(ContainSubstring("devbox-nri-annotations"))
		}

		ephemSafe := kueueUpdated.DeepCopy()
		ephemSafe.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name:  "debugger",
				Image: testDevBoxImage,
			},
		}}
		Expect(tenantCli.SubResource("ephemeralcontainers").Update(ctx, ephemSafe)).To(Succeed())

		// 7. Helper / DevBoxCommit build pods deny ALL ephemeralContainers from non-exempt callers.
		commitPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "commit-build-pod",
				Namespace: ns.Name,
				Labels: map[string]string{
					LabelManagedBy:    ValueManagedBy,
					CommitJobLabel:    "mybox-commit-1",
					LabelWorkloadRole: WorkloadRoleHelper,
				},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "commit", Image: testDevBoxImage}},
			},
		}
		Expect(devboxCli.Create(ctx, commitPod)).To(Succeed())

		commitEphem := commitPod.DeepCopy()
		commitEphem.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name:  "steal-registry-token",
				Image: testDevBoxImage,
			},
		}}
		errCommitEphem := tenantCli.SubResource("ephemeralcontainers").Update(ctx, commitEphem)
		Expect(errCommitEphem).To(HaveOccurred())
		Expect(errCommitEphem.Error()).To(ContainSubstring("devbox-nri-annotations"))
	})
})
