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
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func TestSanitizeConditionReason(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		fallback string
		want     string
	}{
		{name: "valid camel case", raw: reasonImagePullBackOff, fallback: string(devpilotv1alpha1.StartingStepPullingImage), want: reasonImagePullBackOff},
		{name: "trimmed valid", raw: "  " + reasonCrashLoopBackOff + " ", fallback: string(devpilotv1alpha1.StartingStepStartingContainers), want: reasonCrashLoopBackOff},
		{name: "empty uses fallback", raw: "", fallback: reasonPodFailed, want: reasonPodFailed},
		{name: "starts with digit rejected", raw: "123Invalid", fallback: reasonPodFailed, want: reasonPodFailed},
		{name: "spaces inside rejected", raw: "Bad Reason", fallback: reasonPodFailed, want: reasonPodFailed},
		{name: "hyphen rejected", raw: "image-pull-error", fallback: string(devpilotv1alpha1.StartingStepPullingImage), want: string(devpilotv1alpha1.StartingStepPullingImage)},
		{name: "trailing colon rejected", raw: "Error:", fallback: reasonPodFailed, want: reasonPodFailed},
		{name: "single letter allowed", raw: "A", fallback: reasonPodFailed, want: "A"},
		{name: "too long rejected", raw: strings.Repeat("A", 1025), fallback: reasonPodFailed, want: reasonPodFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeConditionReason(tc.raw, tc.fallback); got != tc.want {
				t.Fatalf("sanitizeConditionReason(%q, %q) = %q, want %q", tc.raw, tc.fallback, got, tc.want)
			}
		})
	}
}

func TestPodPendingDetail(t *testing.T) {
	t.Run("unschedulable", func(t *testing.T) {
		pod := &corev1.Pod{
			Status: corev1.PodStatus{
				Conditions: []corev1.PodCondition{{
					Type:    corev1.PodScheduled,
					Status:  corev1.ConditionFalse,
					Reason:  corev1.PodReasonUnschedulable,
					Message: "0/3 nodes are available: 3 Insufficient nvidia.com/gpu.",
				}},
			},
		}
		step, reason, msg := podPendingDetail(pod)
		if step != devpilotv1alpha1.StartingStepAllocatingResources {
			t.Fatalf("step = %q, want AllocatingResources", step)
		}
		if reason != corev1.PodReasonUnschedulable {
			t.Fatalf("reason = %q, want Unschedulable", reason)
		}
		if !strings.Contains(msg, "Insufficient nvidia.com/gpu") {
			t.Fatalf("message = %q, want Insufficient nvidia.com/gpu", msg)
		}
	})

	t.Run("image pull backoff", func(t *testing.T) {
		pod := &corev1.Pod{
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: MainContainerName,
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{
							Reason:  reasonImagePullBackOff,
							Message: `Back-off pulling image "example.com/missing:latest"`,
						},
					},
				}},
			},
		}
		step, reason, msg := podPendingDetail(pod)
		if step != devpilotv1alpha1.StartingStepPullingImage {
			t.Fatalf("step = %q, want PullingImage", step)
		}
		if reason != reasonImagePullBackOff {
			t.Fatalf("reason = %q, want %s", reason, reasonImagePullBackOff)
		}
		if !strings.Contains(msg, "Back-off pulling image") {
			t.Fatalf("message = %q, want Back-off pulling image", msg)
		}
	})

	t.Run("crash loop backoff", func(t *testing.T) {
		pod := &corev1.Pod{
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: MainContainerName,
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{
							Reason: reasonCrashLoopBackOff,
						},
					},
					LastTerminationState: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							Reason:   reasonOOMKilled,
							ExitCode: 137,
						},
					},
				}},
			},
		}
		step, reason, msg := podPendingDetail(pod)
		if step != devpilotv1alpha1.StartingStepStartingContainers {
			t.Fatalf("step = %q, want StartingContainers", step)
		}
		if reason != reasonCrashLoopBackOff {
			t.Fatalf("reason = %q, want %s", reason, reasonCrashLoopBackOff)
		}
		if !strings.Contains(msg, reasonOOMKilled) {
			t.Fatalf("message = %q, want %s fallback from last termination", msg, reasonOOMKilled)
		}
	})

	t.Run("create container config error", func(t *testing.T) {
		pod := &corev1.Pod{
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: MainContainerName,
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{
							Reason:  "CreateContainerConfigError",
							Message: `secret "missing" not found`,
						},
					},
				}},
			},
		}
		step, reason, _ := podPendingDetail(pod)
		if step != devpilotv1alpha1.StartingStepMountingStorage {
			t.Fatalf("step = %q, want MountingStorage", step)
		}
		if reason != "CreateContainerConfigError" {
			t.Fatalf("reason = %q, want CreateContainerConfigError", reason)
		}
	})

	t.Run("scheduled waiting for container", func(t *testing.T) {
		pod := &corev1.Pod{Spec: corev1.PodSpec{NodeName: "node-1"}}
		step, reason, _ := podPendingDetail(pod)
		if step != devpilotv1alpha1.StartingStepStartingContainers || reason != string(devpilotv1alpha1.StartingStepStartingContainers) {
			t.Fatalf("got (%q, %q), want StartingContainers", step, reason)
		}
	})
}

func TestPodNotReadyDetail(t *testing.T) {
	t.Run("crash loop backoff while pod running", func(t *testing.T) {
		pod := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: MainContainerName,
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{
							Reason:  reasonCrashLoopBackOff,
							Message: "back-off 40s restarting failed container=devbox",
						},
					},
				}},
			},
		}
		reason, msg := podNotReadyDetail(pod)
		if reason != reasonCrashLoopBackOff {
			t.Fatalf("reason = %q, want %s", reason, reasonCrashLoopBackOff)
		}
		if !strings.Contains(msg, "restarting failed container") {
			t.Fatalf("message = %q", msg)
		}
	})

	t.Run("terminated oomkilled while pod running", func(t *testing.T) {
		pod := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: MainContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							Reason:   reasonOOMKilled,
							ExitCode: 137,
						},
					},
				}},
			},
		}
		reason, msg := podNotReadyDetail(pod)
		if reason != reasonOOMKilled {
			t.Fatalf("reason = %q, want %s", reason, reasonOOMKilled)
		}
		if !strings.Contains(msg, reasonOOMKilled) {
			t.Fatalf("message = %q", msg)
		}
	})

	t.Run("normal startup falls back to StartingContainers", func(t *testing.T) {
		pod := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  MainContainerName,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}},
			},
		}
		reason, _ := podNotReadyDetail(pod)
		if reason != string(devpilotv1alpha1.StartingStepStartingContainers) {
			t.Fatalf("reason = %q, want StartingContainers", reason)
		}
	})
}

func TestPodFailureReason(t *testing.T) {
	t.Run("oomkilled takes priority", func(t *testing.T) {
		pod := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodFailed,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: MainContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{Reason: reasonOOMKilled, ExitCode: 137},
					},
				}},
			},
		}
		if got := podFailureReason(pod); got != reasonOOMKilled {
			t.Fatalf("podFailureReason = %q, want %s", got, reasonOOMKilled)
		}
	})

	t.Run("evicted from pod status reason", func(t *testing.T) {
		pod := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase:  corev1.PodFailed,
				Reason: "Evicted",
			},
		}
		if got := podFailureReason(pod); got != "Evicted" {
			t.Fatalf("podFailureReason = %q, want Evicted", got)
		}
	})

	t.Run("fallback to PodFailed", func(t *testing.T) {
		pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed}}
		if got := podFailureReason(pod); got != reasonPodFailed {
			t.Fatalf("podFailureReason = %q, want %s", got, reasonPodFailed)
		}
	})
}

var _ = Describe("DevBox Ready Reason reporting", func() {
	var (
		ns string
		r  *DevBoxReconciler
	)

	BeforeEach(func() {
		specCounter++
		ns = fmt.Sprintf("devbox-reason-%d-%d", GinkgoRandomSeed(), specCounter)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		r = newTestReconciler(newTestResolver())
	})

	AfterEach(func() {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))).To(Succeed())
	})

	It("surfaces granular Ready condition reasons across lifecycle states", func() {
		box := newTestDevBox("status-reasons", ns)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := types.NamespacedName{Name: box.Name, Namespace: ns}

		By("reporting ProvisioningRootDisk while the root PVC is Pending")
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhasePending))
		ready := conditionOf(box, ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal("ProvisioningRootDisk"))

		By("binding the PVC and creating the pod")
		markClaimBound(types.NamespacedName{Name: box.Status.RootDiskPVC, Namespace: ns})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		podKey := types.NamespacedName{Name: box.Name + PodSuffix, Namespace: ns}
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())

		By("reporting Unschedulable when the pod cannot be scheduled")
		pod.Status.Phase = corev1.PodPending
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:    corev1.PodScheduled,
			Status:  corev1.ConditionFalse,
			Reason:  corev1.PodReasonUnschedulable,
			Message: "0/1 nodes available: Insufficient nvidia.com/gpu",
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))
		Expect(box.Status.StartingStep).To(Equal(devpilotv1alpha1.StartingStepAllocatingResources))
		Expect(conditionOf(box, ConditionReady).Reason).To(Equal(corev1.PodReasonUnschedulable))

		By("reporting ImagePullBackOff when image pull fails")
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodScheduled,
			Status: corev1.ConditionTrue,
		}}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: MainContainerName,
			State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{
					Reason:  reasonImagePullBackOff,
					Message: "Back-off pulling image",
				},
			},
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.StartingStep).To(Equal(devpilotv1alpha1.StartingStepPullingImage))
		Expect(conditionOf(box, ConditionReady).Reason).To(Equal(reasonImagePullBackOff))

		By("reporting CrashLoopBackOff when the pod is Running but not Ready")
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodReady,
			Status: corev1.ConditionFalse,
		}}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: MainContainerName,
			State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{
					Reason:  reasonCrashLoopBackOff,
					Message: "back-off 10s restarting failed container",
				},
			},
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))
		Expect(conditionOf(box, ConditionReady).Reason).To(Equal(reasonCrashLoopBackOff))

		By("reporting PodReady once the pod becomes Ready")
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodReady,
			Status: corev1.ConditionTrue,
		}}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:  MainContainerName,
			Ready: true,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
		Expect(conditionOf(box, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(conditionOf(box, ConditionReady).Reason).To(Equal("PodReady"))

		By("reporting Stopping while the pod is terminating after desiredState=Stopped")
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Finalizers = append(pod.Finalizers, "test.scclabs.dev/hold")
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopping))
		Expect(conditionOf(box, ConditionReady).Status).To(Equal(metav1.ConditionFalse))
		Expect(conditionOf(box, ConditionReady).Reason).To(Equal("Stopping"))

		By("releasing the pod finalizer and observing Stopped")
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Finalizers = nil
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(conditionOf(box, ConditionReady).Reason).To(Equal("Stopped"))

		By("reporting Terminating when the DevBox has DeletionTimestamp and a finalizer")
		box.Finalizers = append(box.Finalizers, "test.scclabs.dev/hold-delete")
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		Expect(k8sClient.Delete(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(conditionOf(box, ConditionReady).Status).To(Equal(metav1.ConditionFalse))
		Expect(conditionOf(box, ConditionReady).Reason).To(Equal("Terminating"))

		// Cleanup finalizer so namespace can terminate cleanly.
		box.Finalizers = nil
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
	})

	It("reports OOMKilled when the pod fails due to OOM", func() {
		box := newTestDevBox("status-oom", ns)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := types.NamespacedName{Name: box.Name, Namespace: ns}

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		markClaimBound(types.NamespacedName{Name: box.Status.RootDiskPVC, Namespace: ns})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		podKey := types.NamespacedName{Name: box.Name + PodSuffix, Namespace: ns}
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Status.Phase = corev1.PodFailed
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: MainContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					Reason:   reasonOOMKilled,
					ExitCode: 137,
				},
			},
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(conditionOf(box, ConditionReady).Reason).To(Equal(reasonOOMKilled))
	})
})
