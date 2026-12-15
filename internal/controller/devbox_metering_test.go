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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/metering"
)

const (
	// testPreemptibleNode is a node the specs drain to simulate a reclaim.
	testPreemptibleNode = "preemptible-node-1"
)

// cachedClient stands in for the informer cache: it keeps serving the DevBox
// status it was handed, the way a cache that has not yet seen a status patch
// does. Everything else goes to the real client.
type cachedClient struct {
	client.Client
	box *devpilotv1alpha1.DevBox
}

func (c cachedClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if box, ok := obj.(*devpilotv1alpha1.DevBox); ok {
		c.box.DeepCopyInto(box)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// metaCondition returns one condition of a DevBox.
func metaCondition(box *devpilotv1alpha1.DevBox, condType string) *metav1.Condition {
	for i := range box.Status.Conditions {
		if box.Status.Conditions[i].Type == condType {
			return &box.Status.Conditions[i]
		}
	}
	return nil
}

var _ = Describe("Metering arithmetic", func() {
	It("drops the oldest closed segments in legacy mirror mode, preserves their duration in archivedUsageSeconds, and snapshots resources", func() {
		box := &devpilotv1alpha1.DevBox{
			Spec: devpilotv1alpha1.DevBoxSpec{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU: apiresource.MustParse("8"),
					},
				},
			},
		}
		for i := 1; i <= maxUsageSegments; i++ {
			end := metav1.NewTime(time.Unix(int64(i)*100, 0))
			box.Status.Segments = append(box.Status.Segments, devpilotv1alpha1.UsageSegment{
				ID:              int64(i),
				EndTime:         &end,
				DurationSeconds: 10,
			})
		}
		Expect(totalUsageSeconds(box)).To(Equal(int64(maxUsageSegments * 10)))

		openSegmentWithLegacy(box, time.Unix(100_000, 0), effectiveSegmentResources(containerResources(box)), maxUsageSegments)

		Expect(box.Status.Segments).To(HaveLen(maxUsageSegments))
		Expect(box.Status.Segments[0].ID).To(Equal(int64(2)), "the oldest closed segment goes first")
		Expect(box.Status.ArchivedUsageSeconds).To(Equal(int64(10)))
		Expect(totalUsageSeconds(box)).To(Equal(int64(maxUsageSegments*10)), "totalUsageSeconds stays monotonic across trims")
		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		Expect(box.Status.ActiveSegment.ID).To(Equal(int64(maxUsageSegments + 1)))
		Expect(box.Status.ActiveSegment.EndTime).To(BeNil())
		Expect(box.Status.ActiveSegment.Resources).To(HaveKeyWithValue(corev1.ResourceCPU, apiresource.MustParse("8")))
	})

	It("adopts an open segment instead of opening a second one", func() {
		box := &devpilotv1alpha1.DevBox{}
		res := corev1.ResourceList{corev1.ResourceCPU: apiresource.MustParse("2")}
		openSegment(box, time.Unix(100, 0), res)
		openSegment(box, time.Unix(200, 0), nil)

		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		Expect(box.Status.ActiveSegment.StartTime.Time.Unix()).To(Equal(int64(100)))
		Expect(box.Status.ActiveSegment.Resources).To(HaveKeyWithValue(corev1.ResourceCPU, apiresource.MustParse("2")))
		Expect(box.Status.LastSegmentID).To(Equal(int64(1)))
		Expect(box.Status.Segments).To(BeEmpty())
	})

	It("sums closed segments and clamps negative durations", func() {
		box := &devpilotv1alpha1.DevBox{}
		openSegment(box, time.Unix(500, 0), nil)
		closeSegment(box, time.Unix(400, 0), devpilotv1alpha1.EndReasonUserStopped)
		Expect(box.Status.ActiveSegment).To(BeNil())
		Expect(box.Status.TotalUsageSeconds).To(Equal(int64(0)))

		openSegment(box, time.Unix(1000, 0), nil)
		closeSegment(box, time.Unix(1120, 0), devpilotv1alpha1.EndReasonUserStopped)
		openSegment(box, time.Unix(2000, 0), nil)

		Expect(box.Status.LastSegmentID).To(Equal(int64(3)))
		Expect(totalUsageSeconds(box)).To(Equal(int64(120)))
		Expect(box.Status.Segments).To(BeEmpty())
	})

	It("migrates legacy status.segments into activeSegment, lastSegmentID, and totalUsageSeconds then clears deprecated fields", func() {
		end1 := metav1.NewTime(time.Unix(200, 0))
		box := &devpilotv1alpha1.DevBox{
			Status: devpilotv1alpha1.DevBoxStatus{
				ArchivedUsageSeconds: 500,
				Segments: []devpilotv1alpha1.UsageSegment{
					{ID: 5, StartTime: metav1.NewTime(time.Unix(100, 0)), EndTime: &end1, DurationSeconds: 100},
					{ID: 6, StartTime: metav1.NewTime(time.Unix(300, 0)), NodeName: "gpu-1"},
				},
			},
		}

		migrateLegacySegments(box, 0)

		Expect(box.Status.Segments).To(BeNil())
		Expect(box.Status.ArchivedUsageSeconds).To(BeZero())
		Expect(box.Status.LastSegmentID).To(Equal(int64(6)))
		Expect(box.Status.TotalUsageSeconds).To(Equal(int64(600)))
		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		Expect(box.Status.ActiveSegment.ID).To(Equal(int64(6)))
		Expect(box.Status.ActiveSegment.NodeName).To(Equal("gpu-1"))
	})

	It("bounds status.pendingSegments outbox size when external sink is unavailable", func() {
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		}
		for i := range 5 {
			openSegment(box, time.Unix(int64(i*100), 0), nil)
			closeSegmentWithOptions(box, time.Unix(int64(i*100+30), 0), devpilotv1alpha1.EndReasonUserStopped, true, 3, 0)
		}
		Expect(box.Status.PendingSegments).To(HaveLen(3))
		Expect(box.Status.PendingSegments[0].ID).To(Equal(int64(3)))
		Expect(box.Status.PendingSegments[2].ID).To(Equal(int64(5)))
		Expect(box.Status.TotalUsageSeconds).To(Equal(int64(150)))
	})
})

var _ = Describe("DevBox metering ledger", func() {
	var (
		namespace string
		recorder  *events.FakeRecorder
		r         *DevBoxReconciler
	)

	BeforeEach(func() {
		specCounter++
		namespace = fmt.Sprintf("metering-%d-%d", GinkgoRandomSeed(), specCounter)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
		r = newTestReconciler(newTestResolver())
		recorder = events.NewFakeRecorder(16)
		r.Recorder = recorder
	})

	AfterEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ns))).To(Succeed())
	})

	// createBound creates a devbox with a bound claim and a pod the kubelet has
	// not picked up yet.
	createBound := func(box *devpilotv1alpha1.DevBox) types.NamespacedName {
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: box.Namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		return key
	}

	podKey := func(name string) types.NamespacedName {
		return types.NamespacedName{Namespace: namespace, Name: name + PodSuffix}
	}

	// markPodStatus writes a pod phase the way a kubelet would report it.
	markPodStatus := func(name string, phase corev1.PodPhase, reason, message string) {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey(name), pod)).To(Succeed())
		pod.Status.Phase = phase
		pod.Status.Reason = reason
		pod.Status.Message = message
		if phase == corev1.PodRunning {
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	markRunning := func(name string) {
		markPodStatus(name, corev1.PodRunning, "", "")
	}

	// runUntilRunning drives a fresh devbox to Running.
	runUntilRunning := func(box *devpilotv1alpha1.DevBox) types.NamespacedName {
		key := createBound(box)
		markRunning(box.Name)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		return key
	}

	preemptibleBox := func(name string) *devpilotv1alpha1.DevBox {
		box := newTestDevBox(name, namespace)
		box.Labels = map[string]string{LabelKueueQueueName: testQueueSpot}
		return box
	}

	It("opens a segment while the devbox runs", func() {
		box := preemptibleBox("running")
		key := runUntilRunning(box)

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
		Expect(box.Status.Segments).To(BeEmpty())
		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		segment := box.Status.ActiveSegment
		Expect(segment.ID).To(Equal(int64(1)))
		Expect(box.Status.LastSegmentID).To(Equal(int64(1)))
		Expect(segment.StartTime.IsZero()).To(BeFalse())
		Expect(segment.EndTime).To(BeNil())
		Expect(segment.DurationSeconds).To(BeZero())
		Expect(box.Status.TotalUsageSeconds).To(BeZero())

		By("not rewriting the active segment on an unchanged run")
		first := box.Status.ActiveSegment.StartTime
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		Expect(box.Status.ActiveSegment.StartTime.Equal(&first)).To(BeTrue())
	})

	It("closes the segment when the devbox stops and aggregates totalUsageSeconds across runs", func() {
		box := preemptibleBox("stopped")
		key := runUntilRunning(box)

		By("backdating segment start so duration is non-zero")
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		box.Status.ActiveSegment.StartTime = metav1.NewTime(timeNow().Add(-2 * time.Minute))
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		By("stopping")
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		By("deleting the pod the way the controller did")
		pod := &corev1.Pod{}
		err = k8sClient.Get(ctx, podKey(box.Name), pod)
		if err == nil {
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		}
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{}))
		}, "10s").Should(BeTrue())

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(box.Status.ActiveSegment).To(BeNil())
		Expect(box.Status.LastSegmentID).To(Equal(int64(1)))
		Expect(box.Status.TotalUsageSeconds).To(BeNumerically(">=", 120))
		Expect(box.Status.Segments).To(BeEmpty())
		firstRunTotal := box.Status.TotalUsageSeconds

		By("starting again")
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markRunning(box.Name)
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		Expect(box.Status.ActiveSegment.ID).To(Equal(int64(2)))
		Expect(box.Status.LastSegmentID).To(Equal(int64(2)))
		Expect(box.Status.ActiveSegment.EndTime).To(BeNil())
		Expect(box.Status.TotalUsageSeconds).To(Equal(firstRunTotal))
	})

	It("stops a preemptible devbox the platform evicted, sets desiredState=Stopped, and closes the segment as preempted", func() {
		box := preemptibleBox("preempted")
		key := runUntilRunning(box)

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Status.NodeName = testPreemptibleNode
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		markPodStatus(box.Name, corev1.PodFailed, "Evicted", "The node was low on resource: ephemeral-storage.")
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonPreempted))
		Expect(box.Status.StoppedAt).NotTo(BeNil())
		Expect(box.Status.NonRunningSince).NotTo(BeNil())
		Expect(box.Status.Message).To(ContainSubstring("preempted or evicted"))
		Expect(box.Status.NodeName).To(BeEmpty(), "a preempted devbox is on no node")

		By("reporting the cause without a running verdict")
		ready := metaCondition(box, ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal("Preempted"))
		preempt := metaCondition(box, ConditionPreempted)
		Expect(preempt).NotTo(BeNil())
		Expect(preempt.Status).To(Equal(metav1.ConditionTrue))

		By("closing the ledger segment")
		Expect(box.Status.ActiveSegment).To(BeNil())
		Expect(box.Status.LastSegmentID).To(Equal(int64(1)))

		By("publishing an Event")
		Eventually(recorder.Events).Should(Receive(ContainSubstring("Warning Preempted")))

		By("leaving the pod deleted")
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{}))
		}, "10s").Should(BeTrue())
	})

	It("stops a preemptible devbox whose node was taken out of service", func() {
		box := preemptibleBox("drained")
		key := createBound(box)

		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testPreemptibleNode}}
		node.Spec.Taints = []corev1.Taint{{
			Key:    outOfServiceTaint,
			Effect: corev1.TaintEffectNoExecute,
		}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed())
		})

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Status.Phase = devpilotv1alpha1.PhaseStarting
		box.Status.NodeName = testPreemptibleNode
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonPreempted))
		Expect(box.Status.Message).To(ContainSubstring("out of service"))

		By("staying stopped on subsequent reconciles once the node is cleared")
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.NodeName).To(BeEmpty())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonPreempted))
	})

	It("stops cleanly even if the pod vanished before the out-of-service node check", func() {
		box := preemptibleBox("vanished-pod")
		key := runUntilRunning(box)

		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testPreemptibleNode}}
		node.Spec.Taints = []corev1.Taint{{
			Key:    outOfServiceTaint,
			Effect: corev1.TaintEffectNoExecute,
		}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed())
		})

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Status.NodeName = testPreemptibleNode
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey(box.Name), pod)).To(Succeed())
		Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{}))
		}, "10s").Should(BeTrue())

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonPreempted))
		Expect(box.Status.ActiveSegment).To(BeNil())
		Expect(box.Status.LastSegmentID).To(Equal(int64(1)))
	})

	It("resumes a preempted devbox only when the user sets desiredState=Running", func() {
		box := preemptibleBox("resume")
		key := runUntilRunning(box)

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Status.NodeName = testPreemptibleNode
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())
		markPodStatus(box.Name, corev1.PodFailed, "Preempted", "pod was preempted")
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{}))
		}, "10s").Should(BeTrue())

		By("staying stopped while nothing asks it to start")
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonPreempted))
		Expect(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{})).NotTo(Succeed())

		By("starting on request via spec.desiredState=Running")
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))
		Expect(box.Status.StopReason).To(BeEmpty())
		Expect(metaCondition(box, ConditionPreempted)).To(BeNil(), "a start clears the verdict")
		Expect(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{})).To(Succeed())

		By("running again and opening a second segment")
		markRunning(box.Name)
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
		Expect(box.Status.StoppedAt).To(BeNil())
		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		Expect(box.Status.ActiveSegment.ID).To(Equal(int64(2)))
		Expect(box.Status.LastSegmentID).To(Equal(int64(2)))
	})

	It("does not relaunch a preempted devbox from a stale cached status", func() {
		box := preemptibleBox("stale")
		key := runUntilRunning(box)

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Status.NodeName = testPreemptibleNode
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		// This is the running devbox as the informer cache still reports it.
		stale := box.DeepCopy()
		Expect(stale.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))

		markPodStatus(box.Name, corev1.PodFailed, "Evicted", "The node was low on resource: ephemeral-storage.")
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{}))
		}, "10s").Should(BeTrue())

		By("reconciling against a cache that has not seen the preemption")
		r.APIReader = k8sClient
		r.Client = cachedClient{Client: k8sClient, box: stale}
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonPreempted))
		Expect(box.Status.ActiveSegment).To(BeNil())
		Expect(box.Status.LastSegmentID).To(Equal(int64(1)))
		Expect(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{})).NotTo(Succeed(),
			"a preempted devbox is not relaunched from a stale cache")
	})

	It("stops any devbox when Kueue or the scheduler marks DisruptionTarget=True", func() {
		box := newTestDevBox("kueue-disrupted", namespace)
		key := runUntilRunning(box)

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey(box.Name), pod)).To(Succeed())
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type:    corev1.DisruptionTarget,
			Status:  corev1.ConditionTrue,
			Reason:  "PreemptedByKueue",
			Message: "Preempted to accommodate a higher priority workload",
		})
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonPreempted))
		Expect(box.Status.StoppedAt).NotTo(BeNil())
		Expect(box.Status.ActiveSegment).To(BeNil())
		Expect(box.Status.LastSegmentID).To(Equal(int64(1)))
	})

	It("stops any devbox when Kueue marks TerminationTarget=True (StoppedByKueue)", func() {
		box := newTestDevBox("kueue-term-target", namespace)
		key := runUntilRunning(box)

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey(box.Name), pod)).To(Succeed())
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type:    conditionTypeTerminationTarget,
			Status:  corev1.ConditionTrue,
			Reason:  "StoppedByKueue",
			Message: "Preempted to accommodate a workload due to reclamation within the cohort while borrowing",
		})
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonPreempted))
		Expect(box.Status.StoppedAt).NotTo(BeNil())
		Expect(box.Status.ActiveSegment).To(BeNil())
		Expect(box.Status.LastSegmentID).To(Equal(int64(1)))
	})

	It("stops a devbox and closes activeSegment even when a Kueue-preempted pod disappears before reconcile", func() {
		box := newTestDevBox("kueue-fast-delete", namespace)
		key := runUntilRunning(box)

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey(box.Name), pod)).To(Succeed())
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type:    conditionTypeTerminationTarget,
			Status:  corev1.ConditionTrue,
			Reason:  "StoppedByKueue",
			Message: "Preempted to accommodate a workload",
		})
		// Simulate the watch predicate observing TerminationTarget right before fast pod deletion.
		r.recordPreemptedPod(pod)
		Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{}))
		}, "10s").Should(BeTrue())

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonPreempted))
		Expect(box.Status.StoppedAt).NotTo(BeNil())
		Expect(box.Status.ActiveSegment).To(BeNil())
		Expect(box.Status.LastSegmentID).To(Equal(int64(1)))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{}))).To(BeTrue(),
			"must not recreate pod after Kueue preemption")
	})

	It("delivers closed segments asynchronously to a webhook sink and clears status.pendingSegments", func() {
		var mu sync.Mutex
		var received []metering.Event
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var ev metering.Event
			Expect(json.NewDecoder(req.Body).Decode(&ev)).To(Succeed())
			mu.Lock()
			received = append(received, ev)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		DeferCleanup(srv.Close)

		sink, err := metering.NewWebhookSink(metering.WebhookSinkConfig{URL: srv.URL})
		Expect(err).NotTo(HaveOccurred())
		disp := &metering.Dispatcher{
			Client:          k8sClient,
			Sink:            sink,
			Cluster:         "bz1-dev1",
			Workers:         1,
			OnStatusPatched: r.RecordRVFence,
		}
		dispCtx, cancel := context.WithCancel(ctx)
		dispDone := make(chan error, 1)
		go func() { dispDone <- disp.Start(dispCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(dispDone, "5s").Should(Receive(BeNil()))
		})
		r.MeteringDispatcher = disp

		box := newTestDevBox("webhook-metered", namespace)
		key := runUntilRunning(box)

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		box.Status.ActiveSegment.StartTime = metav1.NewTime(timeNow().Add(-3 * time.Minute))
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		pod := &corev1.Pod{}
		if k8sClient.Get(ctx, podKey(box.Name), pod) == nil {
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		}
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{}))
		}, "10s").Should(BeTrue())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() int {
			mu.Lock()
			defer mu.Unlock()
			return len(received)
		}, "10s").Should(Equal(1))

		mu.Lock()
		ev := received[0]
		mu.Unlock()
		Expect(ev.Cluster).To(Equal("bz1-dev1"))
		Expect(ev.DevBoxName).To(Equal("webhook-metered"))
		Expect(ev.Segment.ID).To(Equal(int64(1)))
		Expect(ev.Segment.EndReason).To(Equal(devpilotv1alpha1.EndReasonUserStopped))
		Expect(ev.Segment.DurationSeconds).To(BeNumerically(">=", 180))

		Eventually(func() []devpilotv1alpha1.UsageSegment {
			latest := &devpilotv1alpha1.DevBox{}
			if err := k8sClient.Get(ctx, key, latest); err != nil {
				return nil
			}
			return latest.Status.PendingSegments
		}, "10s").Should(BeEmpty())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Segments).To(BeEmpty())
		Expect(box.Status.TotalUsageSeconds).To(BeNumerically(">=", 180))
	})
})
