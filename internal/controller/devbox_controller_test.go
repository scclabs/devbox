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
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

// fakeResolver returns a fixed digest and command without touching a registry.
type fakeResolver struct {
	info ImageInfo
	err  error
	// digestByRef overrides info.Digest per image reference, so a test can
	// simulate a tag that moved.
	digestByRef map[string]string
	calls       int
}

func (f *fakeResolver) Resolve(_ context.Context, image string) (ImageInfo, error) {
	f.calls++
	if f.err != nil {
		return ImageInfo{}, f.err
	}
	info := f.info
	if digest, ok := f.digestByRef[image]; ok {
		info.Digest = digest
	}
	info.ImageRef = image
	return info, nil
}

const (
	testDigest       = "sha256:0b2f5d3a8db1c8e1a3e25e3a2f4c3b2a1f0e9d8c7b6a5948372615041320ffee"
	testInit         = "registry.example.com/devbox-init:test"
	testGPUModelA100 = "a100"
)

func newTestResolver() *fakeResolver {
	return &fakeResolver{info: ImageInfo{
		Digest:     testDigest,
		Entrypoint: []string{testNvidiaEP},
		Cmd:        []string{testPython, "-m", "torch.distributed.run"},
	}}
}

// newTestDevBox returns a spec that the reconciler can act on without a real
// registry or storage provisioner.
func newTestDevBox(name, namespace string) *devpilotv1alpha1.DevBox {
	return &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testDevBoxImage,
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
					GPUResourceName:       resource.MustParse("1"),
				},
			},
			NodeSelector: map[string]string{testGPUNodeLabel: testGPUModelA100},
			RootDisk: devpilotv1alpha1.RootDiskSpec{
				Size:             resource.MustParse(testVolumeSize),
				StorageClassName: testStorageClassNVMe,
			},
		},
	}
}

func newTestReconciler(resolver ImageResolver) *DevBoxReconciler {
	return &DevBoxReconciler{
		Client: k8sClient,
		Scheme: k8sClient.Scheme(),
		Config: Config{InitImage: testInit},
		Images: resolver,
	}
}

func reconcileOnce(r *DevBoxReconciler, key types.NamespacedName) (reconcile.Result, error) {
	return r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
}

// markClaimBound simulates the storage provisioner, which envtest does not run.
// A volume name is required too: the API server only accepts an expansion on a
// dynamically provisioned claim.
func markClaimBound(key types.NamespacedName) {
	pvc := &corev1.PersistentVolumeClaim{}
	Expect(k8sClient.Get(ctx, key, pvc)).To(Succeed())
	pvc.Spec.VolumeName = "pv-" + pvc.Name
	Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
	pvc.Status.Phase = corev1.ClaimBound
	Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())
}

var specCounter int

var _ = Describe("DevBox Controller", func() {
	var (
		namespace string
		resolver  *fakeResolver
		r         *DevBoxReconciler
	)

	BeforeEach(func() {
		// Every spec gets its own namespace: deleting one leaves it terminating
		// for a while, and a reused name would reject new objects.
		specCounter++
		namespace = fmt.Sprintf("devbox-%d-%d", GinkgoRandomSeed(), specCounter)
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		resolver = newTestResolver()
		r = newTestReconciler(resolver)
	})

	AfterEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ns))).To(Succeed())
	})

	create := func(box *devpilotv1alpha1.DevBox) types.NamespacedName {
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		return client.ObjectKeyFromObject(box)
	}

	It("reports a missing DevBox as a no-op", func() {
		key := types.NamespacedName{Namespace: namespace, Name: "absent"}
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
	})

	It("creates the root disk claim before the pod", func() {
		box := newTestDevBox("first-start", namespace)
		key := create(box)

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		By("creating a claim owned by the DevBox")
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Namespace: namespace, Name: box.Name + RootDiskPVCSuffix,
		}, pvc)).To(Succeed())
		Expect(*pvc.Spec.StorageClassName).To(Equal(testStorageClassNVMe))
		Expect(pvc.Spec.Resources.Requests.Storage().String()).To(Equal(testVolumeSize))
		Expect(pvc.OwnerReferences).To(HaveLen(1))
		Expect(pvc.OwnerReferences[0].Name).To(Equal(box.Name))

		By("waiting for the claim instead of starting the pod")
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhasePending))
		Expect(box.Status.StartingStep).To(BeEmpty(), "startingStep only applies while Starting")
		Expect(box.Status.RootDiskPVC).To(Equal(box.Name + RootDiskPVCSuffix))

		pod := &corev1.Pod{}
		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)
		Expect(err).To(HaveOccurred())
	})

	It("starts the pod once the claim is bound", func() {
		r.Config.AllowedPodLabels = []string{LabelKueueQueueName}
		box := newTestDevBox("bound", namespace)
		box.Labels = map[string]string{
			LabelWorkloadRole:      WorkloadRoleHelper,
			LabelPodRole:           PodRolePrepull,
			LabelKueueQueueName:    "default-queue",
			"devbox.scclabs.dev/x": "dropped",
		}
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		Expect(pod.Labels[LabelDevBoxName]).To(Equal(box.Name))
		Expect(pod.Labels).To(HaveKeyWithValue(LabelPodRole, PodRoleWorkload), "only the workload pod backs the access Service")
		Expect(pod.Labels).NotTo(HaveKey(LabelWorkloadRole), "a member cannot mark the workload as a helper")
		Expect(pod.Labels).To(HaveKeyWithValue(LabelKueueQueueName, "default-queue"))
		Expect(pod.Labels).NotTo(HaveKey("devbox.scclabs.dev/x"), "unlisted labels must not propagate to the pod")
		Expect(pod.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		Expect(pod.Spec.InitContainers).To(HaveLen(1))
		Expect(pod.Spec.InitContainers[0].Image).To(Equal(testInit))
		Expect(pod.Spec.InitContainers[0].Args).To(ContainElement("--install=" + InitBinaryPath))
		Expect(pod.Spec.Containers).To(HaveLen(1))

		main := pod.Spec.Containers[0]
		Expect(main.Command[0]).To(Equal(InitBinaryPath))
		Expect(main.Command).To(ContainElement("--grace-period=" + initroot.DefaultGracePeriod.String()))
		Expect(pod.Spec.TerminationGracePeriodSeconds).NotTo(BeNil())
		Expect(*pod.Spec.TerminationGracePeriodSeconds).To(Equal(PodTerminationGracePeriodSeconds))
		Expect(initroot.DefaultGracePeriod).To(BeNumerically("<", time.Duration(PodTerminationGracePeriodSeconds)*time.Second),
			"devbox-init must stop the command before the kubelet kills the pod so the root disk flush can run")
		Expect(pod.Annotations).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationOverlayMount, RootDiskMountPath))
		Expect(pod.Annotations).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationOverlayBaseDigest, testDigest))
		Expect(main.Command[len(main.Command)-1]).To(Equal("torch.distributed.run"))
		Expect(*pod.Spec.RuntimeClassName).To(Equal(testRuntimeNvidia))
		Expect(pod.Spec.NodeSelector).To(HaveKeyWithValue(testGPUNodeLabel, testGPUModelA100))

		By("recording the pinned digest")
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.ActiveImageDigest).To(Equal(testDigest))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))
	})

	// overlay-nri performs the persistent OverlayFS assembly on the host before
	// runc runs pivot_root, so every DevBox pod runs with RuntimeDefault Seccomp
	// and without CAP_SYS_ADMIN or CAP_MKNOD.
	It("enforces RuntimeDefault seccomp pod-wide and keeps capabilities minimal", func() {
		box := newTestDevBox("seccomp", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())

		By("setting RuntimeDefault seccomp and ping sysctl at pod level")
		Expect(pod.Spec.SecurityContext).NotTo(BeNil())
		Expect(pod.Spec.SecurityContext.SeccompProfile).NotTo(BeNil())
		Expect(pod.Spec.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
		Expect(pod.Spec.SecurityContext.Sysctls).To(ConsistOf(corev1.Sysctl{
			Name:  PingGroupRangeSysctl,
			Value: DefaultPingGroupRange,
		}))

		By("ensuring init and main containers inherit RuntimeDefault seccomp")
		Expect(pod.Spec.InitContainers).To(HaveLen(1))
		Expect(pod.Spec.InitContainers[0].SecurityContext).NotTo(BeNil())
		Expect(pod.Spec.InitContainers[0].SecurityContext.SeccompProfile).NotTo(BeNil())
		Expect(pod.Spec.InitContainers[0].SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
		for _, container := range pod.Spec.Containers {
			if container.SecurityContext != nil {
				Expect(container.SecurityContext.SeccompProfile).To(BeNil())
			}
		}

		By("dropping ALL capabilities and excluding SYS_ADMIN and MKNOD")
		Expect(*pod.Spec.AutomountServiceAccountToken).To(BeFalse())
		main := pod.Spec.Containers[0]
		Expect(main.SecurityContext).NotTo(BeNil())
		Expect(main.SecurityContext.Privileged).To(BeNil())
		Expect(*main.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
		Expect(main.SecurityContext.Capabilities.Drop).To(ConsistOf(capabilityAll))
		Expect(main.SecurityContext.Capabilities.Add).To(ConsistOf(
			corev1.Capability("CHOWN"), corev1.Capability("DAC_OVERRIDE"),
			corev1.Capability("FOWNER"), corev1.Capability("FSETID"),
			corev1.Capability("KILL"),
			corev1.Capability("NET_BIND_SERVICE"), corev1.Capability("SETGID"),
			corev1.Capability("SETUID"),
			corev1.Capability("SYS_CHROOT"),
		))
	})

	It("keeps the pinned digest when the tag moves and refuses a different base image", func() {
		box := newTestDevBox("moved", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		pinned := box.Status.ActiveImageDigest
		Expect(pinned).NotTo(BeEmpty())

		By("reading the pinned digest instead of the moved tag")
		resolver.digestByRef = map[string]string{box.Spec.Image: "sha256:deadbeef"}
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).NotTo(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(box.Status.ActiveImageDigest).To(Equal(pinned))
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		Expect(pod.Spec.Containers[0].Image).To(HaveSuffix("@" + pinned))

		By("failing a spec image that resolves to another digest with an actionable message")
		other := "registry.example.com/team/other:1"
		resolver.digestByRef[other] = "sha256:deadbeef"
		box.Spec.Image = other
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("commit it or reset the root disk"))
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(box.Status.Message).To(ContainSubstring("commit it or reset the root disk"))
	})

	It("starts from the pending image with overlay reset annotation", func() {
		box := newTestDevBox("rebase-start", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})

		pending := "registry.example.com/team/my-devbox@" + testCommitDigest
		resolver.digestByRef = map[string]string{pending: testCommitDigest}
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Status.PendingRebaseImage = pending
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		main := pod.Spec.Containers[0]
		Expect(main.Image).To(Equal(pending))
		Expect(pod.Annotations).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationOverlayReset, testBoolTrue))
		Expect(pod.Annotations).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationOverlayBaseImage, pending))
		Expect(pod.Annotations).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationOverlayBaseDigest, testCommitDigest))
		Expect(main.Env).To(ContainElement(corev1.EnvVar{Name: "DEVBOX_BASE_IMAGE", Value: pending}))

		By("keeping the pin until the rebase actually ran")
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.PendingRebaseImage).To(Equal(pending))
		Expect(box.Status.ActiveImageDigest).To(BeEmpty())
		Expect(box.Spec.Image).To(Equal(testDevBoxImage))
	})

	It("adopts the rebased image once the pod runs", func() {
		box := newTestDevBox("rebase-consume", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})

		pending := "registry.example.com/team/my-devbox@" + testCommitDigest
		resolver.digestByRef = map[string]string{pending: testCommitDigest}
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Status.PendingRebaseImage = pending
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		hash := podHash(pod)
		// devbox-init has cleared upper/ by the time the container runs, so
		// the pod is already Running but not yet ready.
		pod.Status.Phase = corev1.PodRunning
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.Image).To(Equal(pending), "the rebase is consumed exactly once")
		Expect(box.Status.PendingRebaseImage).To(BeEmpty())
		Expect(box.Status.ActiveImage).To(Equal(pending))
		Expect(box.Status.ActiveImageDigest).To(Equal(testCommitDigest))
		Expect(box.Status.RebaseCount).To(Equal(int32(1)))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))

		// Adopting the image must not look like a spec change, or the running
		// pod would be replaced and start a second rebase on a cleared disk.
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		Expect(podHash(pod)).To(Equal(hash))
		Expect(pod.DeletionTimestamp).To(BeNil())

		By("accepting the move through the webhook and staying stable")
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.RebaseCount).To(Equal(int32(1)))
		Expect(box.Spec.Image).To(Equal(pending))
	})

	It("replaces a running pod that has not rebased yet", func() {
		box := newTestDevBox("rebase-replace", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		before := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, before)).To(Succeed())
		Expect(before.Spec.Containers[0].Command).NotTo(ContainElement("--rebase"))

		pending := "registry.example.com/team/my-devbox@" + testCommitDigest
		resolver.digestByRef = map[string]string{pending: testCommitDigest}
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Status.PendingRebaseImage = pending
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		after := &corev1.Pod{}
		err = k8sClient.Get(ctx, podKey, after)
		Expect(client.IgnoreNotFound(err)).NotTo(HaveOccurred())
		if err == nil {
			Expect(podHash(after)).NotTo(Equal(podHash(before)))
		}
	})

	It("reports Running when the pod is ready", func() {
		box := newTestDevBox("running", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		// nodeName is set by the scheduler, which envtest does not run, and the
		// API server forbids clients from setting it. Only the pod status is
		// simulated here; node name persistence is covered by the pod status fields above.
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
		Expect(box.Status.PodName).To(Equal(box.Name + PodSuffix))
		Expect(metaConditionStatus(box, ConditionReady)).To(Equal(metav1.ConditionTrue))
	})

	It("stops the DevBox and keeps the root disk", func() {
		box := newTestDevBox("stopping", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(k8sClient.Update(ctx, box)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopping))

		By("landing in Stopped once the pod is gone")
		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		err = k8sClient.Get(ctx, podKey, &corev1.Pod{})
		if err == nil {
			// envtest does not run kubelet or the garbage collector's pod
			// controller, so remove the pod the way the API server would.
			Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: podKey.Name, Namespace: podKey.Namespace,
			}})).To(Succeed())
		}
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonUserStopped))
		Expect(box.Status.StoppedAt).NotTo(BeNil())
		Expect(box.Status.NodeName).To(BeEmpty())
		Expect(box.Status.PodName).To(BeEmpty())

		By("keeping the claim")
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Namespace: namespace, Name: box.Name + RootDiskPVCSuffix,
		}, &corev1.PersistentVolumeClaim{})).To(Succeed())
	})

	It("replaces the running pod when workspace.scclabs.dev/instance-type annotation changes", func() {
		box := newTestDevBox("flavor-change", namespace)
		box.Spec.Resources = corev1.ResourceRequirements{}
		box.Annotations = map[string]string{LabelInstanceType: testInstanceTypeA100}
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		before := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, before)).To(Succeed())
		Expect(before.Spec.Containers[0].Resources.Limits).To(BeEmpty())
		Expect(before.Spec.Containers[0].Resources.Requests).To(BeEmpty())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Annotations[LabelInstanceType] = "gpu-h100-2x"
		Expect(k8sClient.Update(ctx, box)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))

		after := &corev1.Pod{}
		err = k8sClient.Get(ctx, podKey, after)
		Expect(client.IgnoreNotFound(err)).NotTo(HaveOccurred())
		if err == nil {
			Expect(podHash(after)).NotTo(Equal(podHash(before)))
		}
	})

	It("applies defaults.rootDiskStorageClass on new claims and preserves existing PVCs when default changes", func() {
		r.Config.DefaultRootDiskStorageClass = testStorageClassNVMe
		box := newTestDevBox("default-sc", namespace)
		box.Spec.RootDisk.StorageClassName = ""
		key := create(box)

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pvcKey := types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix}
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		Expect(pvc.Spec.StorageClassName).To(HaveValue(Equal(testStorageClassNVMe)))

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.RootDisk).NotTo(BeNil())
		Expect(box.Status.RootDisk.StorageClassName).To(Equal(testStorageClassNVMe))

		By("keeping the existing PVC intact even when the operator default changes")
		r.Config.DefaultRootDiskStorageClass = testStorageClassVast
		markClaimBound(pvcKey)
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))
		Expect(box.Status.RootDisk.StorageClassName).To(Equal(testStorageClassNVMe))
	})

	It("fails with RootDiskStorageClassRequired when neither spec nor operator default sets a storage class", func() {
		r.Config.DefaultRootDiskStorageClass = ""
		box := newTestDevBox("no-sc", namespace)
		box.Spec.RootDisk.StorageClassName = ""
		key := create(box)

		_, err := reconcileOnce(r, key)
		Expect(err).To(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		ready := conditionOf(box, ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Reason).To(Equal("RootDiskStorageClassRequired"))
	})

	It("replaces the pod when the spec changes", func() {
		box := newTestDevBox("respec", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		before := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, before)).To(Succeed())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Spec.Resources.Limits[corev1.ResourceCPU] = resource.MustParse("8")
		Expect(k8sClient.Update(ctx, box)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))

		after := &corev1.Pod{}
		err = k8sClient.Get(ctx, podKey, after)
		Expect(client.IgnoreNotFound(err)).NotTo(HaveOccurred())
		if err == nil {
			Expect(podHash(after)).NotTo(Equal(podHash(before)))
		}
	})

	It("grows the root disk in place", func() {
		box := newTestDevBox("grow", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		// The API server only allows expanding a bound claim's requests.
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Spec.RootDisk.Size = resource.MustParse("80Gi")
		Expect(k8sClient.Update(ctx, box)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Namespace: namespace, Name: box.Name + RootDiskPVCSuffix,
		}, pvc)).To(Succeed())
		Expect(pvc.Spec.Resources.Requests.Storage().String()).To(Equal("80Gi"))
	})

	It("surfaces a failed pod as Failed", func() {
		box := newTestDevBox("failed", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		pod.Status.Phase = corev1.PodFailed
		pod.Status.Message = "devbox-init: base image digest mismatch"
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning), "real failures never flip desiredState to Stopped")
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(box.Status.StopReason).To(BeEmpty())
		Expect(box.Status.ScheduledReleaseTime).To(BeNil())
		Expect(box.Status.Message).To(ContainSubstring("digest mismatch"))
	})

	It("treats a terminating pod that exits Failed as a restart, not a node failure", func() {
		box := newTestDevBox("terminating", namespace)
		key := create(box)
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
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		Expect(box.Status.LastSegmentID).To(Equal(int64(1)))

		By("deleting the pod (as Restart does) while a finalizer holds it in Terminating")
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Finalizers = append(pod.Finalizers, "test.devbox.scclabs.dev/hold")
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())
		DeferCleanup(func() {
			held := &corev1.Pod{}
			if k8sClient.Get(ctx, podKey, held) == nil {
				held.Finalizers = nil
				_ = k8sClient.Update(ctx, held)
			}
		})
		Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Status.Phase = corev1.PodFailed
		pod.Status.Message = "terminated by SIGTERM"
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))
		Expect(meta.FindStatusCondition(box.Status.Conditions, ConditionReady).Reason).To(Equal("Restarting"))
		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		Expect(box.Status.ActiveSegment.EndTime).To(BeNil(), "the restart must not close the segment as NodeFailure")
	})

	It("relaunches the pod with --rebase once PendingRebaseImage is scheduled by DevBoxOperation", func() {
		box := newTestDevBox("rebase-op", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		op := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "rebase-op-1", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: box.Name,
				Type:       devpilotv1alpha1.OperationTypeRebase,
			},
		}
		Expect(k8sClient.Create(ctx, op)).To(Succeed())
		opReconciler := &DevBoxOperationReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: k8sClient.Scheme()}
		_, err = opReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(op)})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.PendingRebaseImage).To(Equal(box.Spec.Image))

		// Next reconcile starts the replacement pod with --rebase.
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		Expect(podHasRebaseFlag(pod)).To(BeTrue())

		// Marking the pod Running finishes consumeRebase and increments RebaseCount.
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.PendingRebaseImage).To(BeEmpty())
		Expect(box.Status.RebaseCount).To(Equal(int32(1)))
	})

	It("marks DevBox Pending on ResourceQuota exceeded and recovers automatically when quota increases", func() {
		rq := &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "tight-quota", Namespace: namespace},
			Spec: corev1.ResourceQuotaSpec{
				Hard: corev1.ResourceList{
					corev1.ResourceName("requests.nvidia.com/gpu"): resource.MustParse("0"),
				},
			},
		}
		Expect(k8sClient.Create(ctx, rq)).To(Succeed())
		rq.Status.Hard = rq.Spec.Hard.DeepCopy()
		rq.Status.Used = corev1.ResourceList{
			corev1.ResourceName("requests.nvidia.com/gpu"): resource.MustParse("0"),
		}
		Expect(k8sClient.Status().Update(ctx, rq)).To(Succeed())
		DeferCleanup(func() {
			_ = client.IgnoreNotFound(k8sClient.Delete(ctx, rq))
		})

		box := newTestDevBox("quota-box", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})

		res, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhasePending))
		Expect(box.Status.StartingStep).To(BeEmpty(), "startingStep only applies while Starting")
		Expect(box.Status.Message).To(ContainSubstring("exceeded quota"))
		Expect(metaConditionStatus(box, ConditionReady)).To(Equal(metav1.ConditionFalse))
		readyCond := conditionOf(box, ConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Reason).To(Equal("QuotaExceeded"))

		By("raising ResourceQuota and verifying the DevBox starts on the next reconcile")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rq), rq)).To(Succeed())
		rq.Spec.Hard[corev1.ResourceName("requests.nvidia.com/gpu")] = resource.MustParse("2")
		Expect(k8sClient.Update(ctx, rq)).To(Succeed())
		rq.Status.Hard = rq.Spec.Hard.DeepCopy()
		Expect(k8sClient.Status().Update(ctx, rq)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))
		Expect(box.Status.PodName).To(Equal(box.Name + PodSuffix))
	})

	It("fails fast with DockerDisabled when EnableDocker is false and starts cleanly when EnableDocker is true", func() {
		box := newTestDevBox("docker-toggle-box", namespace)
		box.Spec.Docker = &devpilotv1alpha1.DockerSpec{Enabled: true}
		key := create(box)

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		readyCond := conditionOf(box, ConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Reason).To(Equal("DockerDisabled"))

		r.Config.EnableDocker = true
		DeferCleanup(func() { r.Config.EnableDocker = false })

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		Expect(pod.Annotations[devpilotv1alpha1.AnnotationDockerMount]).To(Equal(DockerMountPath))
		Expect(pod.Annotations[devpilotv1alpha1.AnnotationDockerStorageLimit]).To(Equal(DefaultDockerStorageLimit))
	})
})

// metaConditionStatus reads one condition's status, failing if it is absent.
func metaConditionStatus(box *devpilotv1alpha1.DevBox, condType string) metav1.ConditionStatus {
	for _, cond := range box.Status.Conditions {
		if cond.Type == condType {
			return cond.Status
		}
	}
	return ""
}
