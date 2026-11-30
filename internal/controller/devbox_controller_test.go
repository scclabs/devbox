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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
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
		Entrypoint: []string{"/opt/nvidia/nvidia_entrypoint.sh"},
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
			Resources: devpilotv1alpha1.DevBoxResources{
				GPUs:     1,
				GPUModel: testGPUModelA100,
			},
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
		Expect(box.Status.StartingStep).To(Equal(devpilotv1alpha1.StartingStepAllocatingResources))
		Expect(box.Status.RootDiskPVC).To(Equal(box.Name + RootDiskPVCSuffix))

		pod := &corev1.Pod{}
		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)
		Expect(err).To(HaveOccurred())
	})

	It("starts the pod once the claim is bound", func() {
		box := newTestDevBox("bound", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		Expect(pod.Labels[LabelDevBoxName]).To(Equal(box.Name))
		Expect(pod.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		Expect(pod.Spec.InitContainers).To(HaveLen(1))
		Expect(pod.Spec.InitContainers[0].Image).To(Equal(testInit))
		Expect(pod.Spec.InitContainers[0].Args).To(ContainElement("--install=" + InitBinaryPath))
		Expect(pod.Spec.Containers).To(HaveLen(1))

		main := pod.Spec.Containers[0]
		Expect(main.Command[0]).To(Equal(InitBinaryPath))
		Expect(main.Command).To(ContainElement("--image-digest=" + testDigest))
		Expect(main.Command[len(main.Command)-1]).To(Equal("torch.distributed.run"))
		Expect(*pod.Spec.RuntimeClassName).To(Equal("nvidia"))
		Expect(pod.Spec.NodeSelector).To(HaveKeyWithValue(DefaultGPUNodeLabel, testGPUModelA100))

		By("recording the pinned digest")
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.ActiveImageDigest).To(Equal(testDigest))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))
	})

	// pivot_root is denied with EPERM under RuntimeDefault: the profile only
	// allows it for CAP_SYS_ADMIN holders while no_new_privs is off, and
	// allowPrivilegeEscalation=false sets no_new_privs. Losing that assertion
	// would only surface on a real cluster, as a DevBox stuck in Starting.
	It("lifts the seccomp profile pod-wide and keeps capabilities minimal", func() {
		box := newTestDevBox("seccomp", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())

		By("setting the profile at pod level")
		Expect(pod.Spec.SecurityContext).NotTo(BeNil())
		Expect(pod.Spec.SecurityContext.SeccompProfile).NotTo(BeNil())
		Expect(pod.Spec.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeUnconfined))

		By("never overriding it per container")
		for _, container := range append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...) {
			if container.SecurityContext != nil {
				Expect(container.SecurityContext.SeccompProfile).To(BeNil())
			}
		}

		By("keeping the compensating capability restrictions")
		Expect(*pod.Spec.AutomountServiceAccountToken).To(BeFalse())
		main := pod.Spec.Containers[0]
		Expect(main.SecurityContext).NotTo(BeNil())
		Expect(main.SecurityContext.Privileged).To(BeNil())
		Expect(*main.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
		Expect(main.SecurityContext.Capabilities.Drop).To(ConsistOf(capabilityAll))
		// SYS_ADMIN is only needed while the overlay is mounted; devbox-init
		// drops it from the bounding set once the root disk is in place.
		Expect(main.SecurityContext.Capabilities.Add).To(ConsistOf(
			corev1.Capability("CHOWN"), corev1.Capability("DAC_OVERRIDE"),
			corev1.Capability("FOWNER"), corev1.Capability("FSETID"),
			corev1.Capability("KILL"), corev1.Capability("MKNOD"),
			corev1.Capability("NET_BIND_SERVICE"), corev1.Capability("SETGID"),
			corev1.Capability("SETUID"), corev1.Capability("SYS_ADMIN"),
			corev1.Capability("SYS_CHROOT"),
		))
	})

	It("refuses to mount the root disk over a base image that moved", func() {
		box := newTestDevBox("moved", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		resolver.digestByRef = map[string]string{box.Spec.Image: "sha256:deadbeef"}

		_, err = reconcileOnce(r, key)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("commit it or reset the root disk"))

		By("failing the DevBox with an actionable message")
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(box.Status.Message).To(ContainSubstring("commit it or reset the root disk"))
	})

	It("starts from the pending image with --rebase", func() {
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
		Expect(main.Command).To(ContainElements("--image-ref="+pending, "--image-digest="+testCommitDigest, "--rebase"))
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
		// simulated here; the node name is covered by the bz1-dev1 run.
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
		Expect(box.Status.StoppedAt).NotTo(BeNil())
		Expect(box.Status.NodeName).To(BeEmpty())
		Expect(box.Status.PodName).To(BeEmpty())

		By("keeping the claim")
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Namespace: namespace, Name: box.Name + RootDiskPVCSuffix,
		}, &corev1.PersistentVolumeClaim{})).To(Succeed())
	})

	It("consumes the action annotation so the same verb works again", func() {
		box := newTestDevBox("action-stop", namespace)
		box.Annotations = map[string]string{AnnotationAction: "stop=" + epochNow()}
		key := create(box)

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
		Expect(box.Annotations).NotTo(HaveKey(AnnotationAction))

		By("applying no action when the annotation is gone")
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))

		// The marker this replaced compared annotation text, so the second
		// "stop" looked like a replay of the first and was silently ignored.
		By("honouring a second stop with the identical value")
		box.Annotations = map[string]string{AnnotationAction: "stop=" + epochNow()}
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
		Expect(box.Annotations).NotTo(HaveKey(AnnotationAction))
	})

	It("rejects an unknown action", func() {
		box := newTestDevBox("action-bad", namespace)
		box.Annotations = map[string]string{AnnotationAction: "explode"}
		key := create(box)

		// The error is permanent until the user fixes the annotation, so it is
		// reported in status instead of being retried with backoff.
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(box.Status.Message).To(ContainSubstring("unsupported action"))
	})

	It("refuses reset-rootdisk while the DevBox is running", func() {
		box := newTestDevBox("action-reset-running", namespace)
		box.Annotations = map[string]string{AnnotationAction: "reset-rootdisk"}
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		// Force a running phase, then send the action again: the first pass
		// consumed the annotation, so this is a fresh request, not a replay.
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Status.Phase = devpilotv1alpha1.PhaseRunning
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())
		box.Annotations = map[string]string{AnnotationAction: "reset-rootdisk=" + epochNow()}
		Expect(k8sClient.Update(ctx, box)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(box.Status.Message).To(ContainSubstring("reset-rootdisk requires a stopped devbox"))
	})

	It("resets the root disk from a stopped DevBox", func() {
		box := newTestDevBox("action-reset", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pvcKey := types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix}
		Expect(k8sClient.Get(ctx, pvcKey, &corev1.PersistentVolumeClaim{})).To(Succeed())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Status.Phase = devpilotv1alpha1.PhaseStopped
		box.Status.ActiveImageDigest = testDigest
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())
		// A status update returns the object without the annotations that
		// were only set locally, so they must be applied after it.
		box.Annotations = map[string]string{AnnotationAction: "reset-rootdisk=" + epochNow()}
		Expect(k8sClient.Update(ctx, box)).To(Succeed())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.ActiveImageDigest).To(BeEmpty())
		Expect(box.Status.RootDiskPVC).To(BeEmpty())

		err = k8sClient.Get(ctx, pvcKey, &corev1.PersistentVolumeClaim{})
		Expect(client.IgnoreNotFound(err)).NotTo(HaveOccurred())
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
		box.Spec.Resources.CPU = resource.MustParse("8")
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
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(box.Status.Message).To(ContainSubstring("digest mismatch"))
	})

	It("consumes the one-shot rebase annotation and relaunches the pod with --rebase", func() {
		box := newTestDevBox("rebase-annot", namespace)
		key := create(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Annotations = map[string]string{AnnotationRebase: testBoolTrue}
		Expect(k8sClient.Update(ctx, box)).To(Succeed())

		res, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Annotations).NotTo(HaveKey(AnnotationRebase))
		Expect(box.Status.PendingRebaseImage).To(Equal(box.Spec.Image))

		// Second reconcile starts the replacement pod with --rebase.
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
		Expect(box.Status.StartingStep).To(Equal(devpilotv1alpha1.StartingStepAllocatingResources))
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
