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
	"errors"
	"fmt"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

var _ = Describe("DevBox v0.9.0 Integration", func() {
	var (
		namespace string
		resolver  *fakeResolver
		r         *DevBoxReconciler
	)

	BeforeEach(func() {
		specCounter++
		namespace = fmt.Sprintf("v090-%d-%d", GinkgoRandomSeed(), specCounter)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
		resolver = newTestResolver()
		r = newTestReconciler(resolver)
	})

	AfterEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ns))).To(Succeed())
	})

	It("resolves DevBoxTemplate defaults into PVC, Service, and Pod without mutating DevBox.spec", func() {
		const (
			tplImage       = "nvcr.io/nvidia/pytorch:25.09-py3"
			tplMountPath   = "/mnt/tpl-shared"
			tplRootSize    = "40Gi"
			tplPortWebName = "web"
		)
		tplName := fmt.Sprintf("v090-tpl-%d", specCounter)
		tpl := &devpilotv1alpha1.DevBoxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: tplName},
			Spec: devpilotv1alpha1.DevBoxTemplateSpec{
				Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
					Image: tplImage,
					Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("6"),
							corev1.ResourceMemory: resource.MustParse("12Gi"),
						},
					},
					RootDisk: &devpilotv1alpha1.RootDiskSpec{
						Size:             resource.MustParse(tplRootSize),
						StorageClassName: testStorageClassNVMe,
					},
					Volumes: []devpilotv1alpha1.DevBoxVolume{{
						Name:      "tpl-scratch",
						MountPath: tplMountPath,
						EmptyDir:  &corev1.EmptyDirVolumeSource{},
					}},
					Access: &devpilotv1alpha1.DevBoxAccess{
						AutoWake: true,
						Ports: []devpilotv1alpha1.DevBoxPort{{
							Name:     tplPortWebName,
							Port:     8080,
							Protocol: ProtocolHTTP,
						}},
					},
					Lifecycle: &devpilotv1alpha1.DevBoxLifecycle{
						IdleShutdownMinutes: 45,
					},
					Scheduling: &devpilotv1alpha1.DevBoxScheduling{
						Prepull: devpilotv1alpha1.PrepullPolicyNever,
					},
					Security: &devpilotv1alpha1.DevBoxSecurity{
						RunAsUser: new(int64(1000)),
						FSGroup:   new(int64(2000)),
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, tpl)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, tpl))).To(Succeed())
		})

		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "from-template", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxSpec{
				TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: tplName},
				Env:         []corev1.EnvVar{{Name: "APP_ENV", Value: "prod"}},
			},
		}
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)

		By("creating the root disk PVC and access Service from template defaults")
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pvcKey := types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix}
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		Expect(pvc.Spec.Resources.Requests.Storage().String()).To(Equal(tplRootSize))
		Expect(pvc.Spec.StorageClassName).To(HaveValue(Equal(testStorageClassNVMe)))

		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name}, svc)).To(Succeed())
		Expect(svc.Annotations).To(HaveKeyWithValue(AnnotationAutoWake, annotationValueTrue))
		Expect(svc.Spec.Ports).To(HaveLen(1))
		Expect(svc.Spec.Ports[0].Name).To(Equal(tplPortWebName))
		Expect(svc.Spec.Ports[0].Port).To(Equal(int32(8080)))

		By("binding the root disk and launching the Pod with merged resources, volumes, and security")
		markClaimBound(pvcKey)
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		main := pod.Spec.Containers[0]
		Expect(main.Image).To(Equal("nvcr.io/nvidia/pytorch@" + testDigest))
		Expect(main.Resources.Limits.Cpu().Cmp(resource.MustParse("6"))).To(BeZero())
		Expect(main.Resources.Limits.Memory().Cmp(resource.MustParse("12Gi"))).To(BeZero())
		Expect(main.VolumeMounts).To(ContainElement(HaveField("MountPath", tplMountPath)))
		Expect(main.Env).To(ContainElement(corev1.EnvVar{Name: "APP_ENV", Value: "prod"}))
		Expect(main.Command).To(ContainElements("--run-as-user=1000", "--supplemental-groups=2000"))

		By("verifying the persisted DevBox.spec was never mutated with template defaults")
		live := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, key, live)).To(Succeed())
		Expect(live.Spec.Image).To(BeEmpty())
		Expect(live.Spec.Resources.Limits).To(BeEmpty())
		Expect(live.Spec.RootDisk.Size.IsZero()).To(BeTrue())
		Expect(live.Spec.RootDisk.StorageClassName).To(BeEmpty())
		Expect(live.Spec.Volumes).To(BeEmpty())
		Expect(live.Spec.Access.Ports).To(BeEmpty())
		Expect(live.Spec.Access.AutoWake).To(BeFalse())
		Expect(live.Spec.Lifecycle.IdleShutdownMinutes).To(BeZero())
		Expect(live.Spec.Scheduling.Prepull).To(BeEmpty())
		Expect(live.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))
		Expect(live.Status.ActiveImage).To(Equal(tplImage))
		Expect(live.Status.ActiveImageDigest).To(Equal(testDigest))

		By("failing with TemplateNotFound when a referenced DevBoxTemplate does not exist")
		missingBox := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "missing-tpl-box", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxSpec{
				TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: "nonexistent-template"},
			},
		}
		Expect(k8sClient.Create(ctx, missingBox)).To(Succeed())
		missingKey := client.ObjectKeyFromObject(missingBox)
		_, err = reconcileOnce(r, missingKey)
		Expect(err).To(HaveOccurred())
		Expect(k8sClient.Get(ctx, missingKey, missingBox)).To(Succeed())
		Expect(missingBox.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		readyCond := conditionOf(missingBox, ConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Reason).To(Equal(reasonTemplateNotFound))
	})

	It("adds and holds DeletionProtectionFinalizer through Reconcile until deletionProtection is cleared", func() {
		box := newTestDevBox("del-protect-e2e", namespace)
		box.Spec.Lifecycle.DeletionProtection = new(true)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(controllerutil.ContainsFinalizer(box, DeletionProtectionFinalizer)).To(BeTrue())

		By("holding the finalizer after Delete while deletionProtection remains true")
		Expect(k8sClient.Delete(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.DeletionTimestamp.IsZero()).To(BeFalse())
		Expect(controllerutil.ContainsFinalizer(box, DeletionProtectionFinalizer)).To(BeTrue())

		By("releasing the finalizer and allowing deletion once deletionProtection becomes false")
		box.Spec.Lifecycle.DeletionProtection = new(false)
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key, &devpilotv1alpha1.DevBox{}))
		}, 10*time.Second).Should(BeTrue())
	})

	It("creates an owned tenant NetworkPolicy when enabled and deletes it cleanly when disabled", func() {
		r.Config.EnableTenantNetworkPolicy = true
		r.Config.TenantNetPolGatewayNamespaces = []string{"gateway-system"}

		box := newTestDevBox("netpol-e2e", namespace)
		box.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{testUserKey}}
		box.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{
			Name:     "app",
			Port:     8080,
			Protocol: ProtocolHTTP,
		}}
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		npKey := types.NamespacedName{Namespace: namespace, Name: box.Name + NetworkPolicySuffix}
		np := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, npKey, np)).To(Succeed())
		Expect(metav1.IsControlledBy(np, box)).To(BeTrue())
		Expect(np.Spec.Ingress).To(HaveLen(2))
		Expect(np.Spec.Egress).To(HaveLen(4))
		Expect(np.Spec.Egress[2].To[0].IPBlock.Except).To(ContainElements(
			ipv4ThisNetworkCIDR, rfc1918ClassACIDR, cgnatCIDR, alibabaMetadataCIDR,
			ipv4LoopbackCIDR, cloudMetadataLinkLocalCIDR, rfc1918ClassBCIDR, rfc1918ClassCCIDR,
		))
		Expect(np.Spec.Egress[3].To[0].IPBlock.Except).To(ContainElements(
			ipv6LoopbackCIDR, nat64WellKnownCIDR, nat64LocalUseCIDR, ipv6ULACIDR,
			awsIPv6MetadataCIDR, ipv6LinkLocalCIDR,
		))

		By("returning without touching NetworkPolicy resources when EnableTenantNetworkPolicy is turned off")
		r.Config.EnableTenantNetworkPolicy = false
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, npKey, &networkingv1.NetworkPolicy{})).To(Succeed())
	})

	It("rejects disallowed images with ImageRegistryForbidden for both direct and template-inherited specs", func() {
		r.Config.AllowedImageRegistries = []string{"nvcr.io/nvidia", "ghcr.io/allowed-org/"}

		box := newTestDevBox("disallowed-img", namespace)
		box.Spec.Image = "docker.io/library/alpine:3.20"
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)

		res, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred(), "disallowed registry is a non-retriable user policy failure")
		Expect(res.RequeueAfter).To(BeZero())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		readyCond := conditionOf(box, ConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Reason).To(Equal(reasonImageRegistryForbidden))

		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, &corev1.Pod{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		By("also blocking a disallowed image inherited from a DevBoxTemplate")
		tplName := fmt.Sprintf("bad-reg-tpl-%d", specCounter)
		tpl := &devpilotv1alpha1.DevBoxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: tplName},
			Spec: devpilotv1alpha1.DevBoxTemplateSpec{
				Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
					Image: "quay.io/example/disallowed:v1",
					RootDisk: &devpilotv1alpha1.RootDiskSpec{
						Size:             resource.MustParse(testVolumeSize),
						StorageClassName: testStorageClassNVMe,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, tpl)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, tpl))).To(Succeed())
		})

		tplBox := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "tpl-disallowed-img", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxSpec{
				TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: tplName},
			},
		}
		Expect(k8sClient.Create(ctx, tplBox)).To(Succeed())
		tplKey := client.ObjectKeyFromObject(tplBox)

		_, err = reconcileOnce(r, tplKey)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, tplKey, tplBox)).To(Succeed())
		Expect(tplBox.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		tplReady := conditionOf(tplBox, ConditionReady)
		Expect(tplReady).NotTo(BeNil())
		Expect(tplReady.Reason).To(Equal(reasonImageRegistryForbidden))
	})

	It("pins fromSnapshot clones to AnnotationSnapshotBaseDigest and keeps podSpecHash stable across reconciles", func() {
		const (
			cloneImageTag = "nvcr.io/nvidia/pytorch:25.09-py3"
			snapDigest    = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
			movedDigest   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
			pinnedRef     = "nvcr.io/nvidia/pytorch@" + snapDigest
			snapName      = "clone-base-snap"
		)

		resolver.digestByRef = map[string]string{
			cloneImageTag: movedDigest,
			pinnedRef:     snapDigest,
		}

		snap := &snapshotv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      snapName,
				Namespace: namespace,
				Annotations: map[string]string{
					devpilotv1alpha1.AnnotationSnapshotBaseImage:  cloneImageTag,
					devpilotv1alpha1.AnnotationSnapshotBaseDigest: snapDigest,
				},
			},
			Spec: snapshotv1.VolumeSnapshotSpec{
				VolumeSnapshotClassName: new(testSnapshotClass),
				Source:                  snapshotv1.VolumeSnapshotSource{PersistentVolumeClaimName: new("src-pvc")},
			},
		}
		Expect(k8sClient.Create(ctx, snap)).To(Succeed())
		snap.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true)}
		Expect(k8sClient.Status().Update(ctx, snap)).To(Succeed())

		box := newTestDevBox("clone-box", namespace)
		box.Spec.Image = cloneImageTag
		box.Spec.RootDisk.FromSnapshot = snapName
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)

		By("creating the cloned PVC referencing the VolumeSnapshot")
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		pvcKey := types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix}
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		Expect(pvc.Spec.DataSource).NotTo(BeNil())
		Expect(pvc.Spec.DataSource.Name).To(Equal(snapName))

		By("starting the Pod pinned to the snapshot digest rather than the moved tag")
		markClaimBound(pvcKey)
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		Expect(pod.Spec.Containers[0].Image).To(Equal(pinnedRef))
		firstUID := pod.UID
		firstHash := podHash(pod)

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.ActiveImage).To(Equal(cloneImageTag))
		Expect(box.Status.ActiveImageDigest).To(Equal(snapDigest))

		By("keeping the exact same Pod on subsequent reconciles without hash drift")
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		Expect(pod.UID).To(Equal(firstUID))
		Expect(podHash(pod)).To(Equal(firstHash))
		Expect(pod.DeletionTimestamp).To(BeNil())
	})

	It("samples DiagnosticsChecker on a Running DevBox, populates conditions and events, and tolerates exec errors", func() {
		recorder := events.NewFakeRecorder(16)
		checker := &fakeDiagnosticsChecker{
			state: initroot.RuntimeState{
				RootDiskPercent: 94,
				RootDiskUsed:    94 << 30,
				RootDiskTotal:   100 << 30,
				OOMKills:        2,
				GPUActive:       true,
			},
		}
		r.Recorder = recorder
		r.DiagnosticsChecker = checker
		r.Config.DiagnosticsInterval = 2 * time.Minute

		box := newTestDevBox("diag-e2e", namespace)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		By("sampling diagnostics once the DevBox reaches Running")
		res, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(checker.calls).To(Equal(1))
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(res.RequeueAfter).To(BeNumerically("<=", r.Config.DiagnosticsInterval))

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
		Expect(box.Status.Diagnostics).NotTo(BeNil())
		Expect(box.Status.Diagnostics.RootDiskPercent).To(Equal(int32(94)))
		Expect(box.Status.Diagnostics.OOMKills).To(Equal(int64(2)))
		Expect(box.Status.Diagnostics.GPUActive).To(BeTrue())
		Expect(metaConditionStatus(box, ConditionDiskPressure)).To(Equal(metav1.ConditionTrue))
		Expect(metaConditionStatus(box, ConditionOOMKilled)).To(Equal(metav1.ConditionTrue))
		Eventually(recorder.Events).Should(Receive(ContainSubstring(ConditionDiskPressure)))
		Eventually(recorder.Events).Should(Receive(ContainSubstring(ConditionOOMKilled)))

		By("respecting DiagnosticsInterval rate limiting and avoiding reconcile errors on transient exec failures")
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(checker.calls).To(Equal(1))

		// Backdate SampledAt beyond DiagnosticsInterval and inject an exec failure.
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Status.Diagnostics.SampledAt = new(metav1.NewTime(timeNow().Add(-5 * time.Minute)))
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		checker.err = errors.New("pre-v0.9.0 devbox-init lacks --diagnostics")
		res, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred(), "diagnostics exec failure must not trigger exponential reconcile retries")
		Expect(checker.calls).To(Equal(2))
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(res.RequeueAfter).To(BeNumerically("<=", r.Config.DiagnosticsInterval))

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Diagnostics.RootDiskPercent).To(Equal(int32(94)), "previous diagnostics must be preserved on error")
	})
})
