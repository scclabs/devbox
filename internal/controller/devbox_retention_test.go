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
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

const (
	testCronShanghaiTZ = "Asia/Shanghai"
	testCronWeekday9   = "0 9 * * 1-5"
	testCronWeekday22  = "0 22 * * 1-5"
)

type retentionFakeIdleChecker struct {
	res   initroot.IdleCheckResult
	err   error
	calls int
}

func (f *retentionFakeIdleChecker) CheckIdle(_ context.Context, _ *corev1.Pod, _ time.Duration) (initroot.IdleCheckResult, error) {
	f.calls++
	if f.err != nil {
		return initroot.IdleCheckResult{}, f.err
	}
	return f.res, nil
}

var _ = Describe("DevBox automation", func() {
	var (
		namespace string
		recorder  *events.FakeRecorder
		r         *DevBoxReconciler
	)

	BeforeEach(func() {
		specCounter++
		namespace = fmt.Sprintf("automation-%d-%d", GinkgoRandomSeed(), specCounter)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
		r = newTestReconciler(newTestResolver())
		recorder = events.NewFakeRecorder(32)
		r.Recorder = recorder
	})

	AfterEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ns))).To(Succeed())
	})

	podKey := func(name string) types.NamespacedName {
		return types.NamespacedName{Namespace: namespace, Name: name + PodSuffix}
	}

	// runBox drives a fresh devbox to Running.
	runBox := func(box *devpilotv1alpha1.DevBox) types.NamespacedName {
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey(box.Name), pod)).To(Succeed())
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		return key
	}

	// backdateStart makes the open segment look old, the way a session that has
	// been going for a while does.
	backdateStart := func(key types.NamespacedName, d time.Duration) *devpilotv1alpha1.DevBox {
		box := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Segments).NotTo(BeEmpty())
		start := metav1.NewTime(timeNow().Add(-d))
		box.Status.Segments[len(box.Status.Segments)-1].StartTime = start
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())
		return box
	}

	// setHeartbeat writes the platform's activity annotation.
	setHeartbeat := func(key types.NamespacedName, d time.Duration) *devpilotv1alpha1.DevBox {
		box := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		if box.Annotations == nil {
			box.Annotations = map[string]string{}
		}
		box.Annotations[AnnotationLastActive] = timeNow().Add(-d).Format(time.RFC3339)
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		return box
	}

	// stopBox shuts a devbox down through the user-facing path and returns once
	// the pod is gone and the phase has landed.
	stopBox := func(key types.NamespacedName) *devpilotv1alpha1.DevBox {
		box := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{}))
		}, "10s").Should(BeTrue())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		return box
	}

	// rewindNonRunning moves the start of the non-running streak into the past,
	// which is how a devbox that has sat idle for days looks.
	rewindNonRunning := func(key types.NamespacedName, d time.Duration) *devpilotv1alpha1.DevBox {
		box := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		since := metav1.NewTime(timeNow().Add(-d))
		box.Status.NonRunningSince = &since
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())
		return box
	}

	Context("idle shutdown", func() {
		It("stops a devbox whose open segment has been idle past the limit", func() {
			box := newTestDevBox("idle", namespace)
			box.Spec.Lifecycle.IdleShutdownMinutes = 10
			key := runBox(box)

			backdateStart(key, 11*time.Minute)
			_, err := reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped), "idle shutdown transitions desiredState=Stopped via SSA")
			Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonIdleTimeout))
			Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopping))
			Expect(box.Status.Message).To(ContainSubstring("No activity for 10 minutes"))

			By("closing the segment as an idle timeout, not a user stop")
			Expect(box.Status.Segments).To(HaveLen(1))
			Expect(box.Status.Segments[0].EndReason).To(Equal(devpilotv1alpha1.EndReasonIdleTimeout))
			Expect(box.Status.Segments[0].EndTime).NotTo(BeNil())
			Expect(box.Status.Segments[0].DurationSeconds).To(BeNumerically(">=", 600))
			Expect(box.Status.TotalUsageSeconds).To(Equal(box.Status.Segments[0].DurationSeconds))

			By("reporting what happened")
			ready := metaCondition(box, ConditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Reason).To(Equal(reasonIdleTimeout))
			Eventually(recorder.Events).Should(Receive(ContainSubstring("IdleShutdown")))

			By("settling into Stopped with stopReason=IdleTimeout")
			_, err = reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{}))
			}, "10s").Should(BeTrue())
			_, err = reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
			Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonIdleTimeout))
			Expect(box.Status.Segments).To(HaveLen(1), "the stop does not close the segment twice")

			By("resuming when the user sets spec.desiredState=Running")
			box.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
			Expect(k8sClient.Update(ctx, box)).To(Succeed())
			_, err = reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonNone))
			Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStarting))
			Expect(k8sClient.Get(ctx, podKey(box.Name), &corev1.Pod{})).To(Succeed())
		})

		It("takes the heartbeat as the later activity and leaves a refreshed devbox alone", func() {
			box := newTestDevBox("heartbeat", namespace)
			box.Spec.Lifecycle.IdleShutdownMinutes = 10
			key := runBox(box)

			By("being older than the heartbeat")
			backdateStart(key, 60*time.Minute)
			setHeartbeat(key, 5*time.Minute)
			_, err := reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
			Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))

			By("being idle once the heartbeat goes stale too")
			setHeartbeat(key, 15*time.Minute)
			_, err = reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopping))
		})

		It("meters the run it shuts down even when the heartbeat is older than the pod", func() {
			// The ledger must open before the idle verdict is taken: a stale
			// heartbeat left over from the previous run would otherwise shut a
			// freshly started devbox down in the same reconcile that first sees it
			// Running, closing no segment and recording zero usage.
			box := newTestDevBox("fresh", namespace)
			box.Spec.Lifecycle.IdleShutdownMinutes = 10
			box.Annotations = map[string]string{AnnotationLastActive: timeNow().Add(-time.Hour).Format(time.RFC3339)}
			key := runBox(box)

			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning), "the segment start outranks a stale heartbeat")
			Expect(box.Status.Segments).To(HaveLen(1))
			Expect(box.Status.Segments[0].EndTime).To(BeNil())

			backdateStart(key, 11*time.Minute)
			_, err := reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopping))
			Expect(box.Status.Segments).To(HaveLen(1))
			Expect(box.Status.Segments[0].EndReason).To(Equal(devpilotv1alpha1.EndReasonIdleTimeout))
			Expect(box.Status.Segments[0].DurationSeconds).To(BeNumerically(">=", 600))
			Expect(box.Status.TotalUsageSeconds).To(BeNumerically(">=", 600), "an idle timeout is still a run to meter")
		})

		It("leaves a devbox alone when idle shutdown is disabled", func() {
			box := newTestDevBox("nodle", namespace)
			key := runBox(box)

			backdateStart(key, 48*time.Hour)
			_, err := reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
			Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))
		})

		It("applies cluster default and max idle shutdown limits and surfaces idle-check diagnostics", func() {
			r.Config.DefaultIdleShutdownMinutes = 10
			r.Config.MaxIdleShutdownMinutes = 15

			By("deferring shutdown and surfacing diagnostics when IdleChecker reports activity")
			checker := &retentionFakeIdleChecker{
				res: initroot.IdleCheckResult{
					Active:          true,
					Reason:          testTplLabelGPU,
					GPUActive:       true,
					RootDiskPercent: 93,
					OOMKills:        1,
				},
			}
			r.IdleChecker = checker

			box := newTestDevBox("default-idle", namespace)
			// spec.lifecycle.idleShutdownMinutes=0 inherits cluster default 10m.
			key := runBox(box)
			backdateStart(key, 12*time.Minute)

			_, err := reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(checker.calls).To(Equal(1))

			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
			Expect(box.Status.Diagnostics).NotTo(BeNil())
			Expect(box.Status.Diagnostics.RootDiskPercent).To(Equal(int32(93)))
			Expect(box.Status.Diagnostics.OOMKills).To(Equal(int64(1)))
			Expect(box.Status.Diagnostics.GPUActive).To(BeTrue())
			Expect(metaCondition(box, ConditionDiskPressure)).NotTo(BeNil())
			Expect(metaCondition(box, ConditionOOMKilled)).NotTo(BeNil())
			Eventually(recorder.Events).Should(Receive(ContainSubstring("DiskPressure")))
			Eventually(recorder.Events).Should(Receive(ContainSubstring("OOMKilled")))

			By("capping spec.lifecycle.idleShutdownMinutes by MaxIdleShutdownMinutes and recording idle_shutdown metric")
			r.IdleChecker = nil
			capped := newTestDevBox("capped-idle", namespace)
			capped.Spec.Lifecycle.IdleShutdownMinutes = 120
			cappedKey := runBox(capped)
			backdateStart(cappedKey, 20*time.Minute)

			beforeIdle := testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventIdleShutdown))
			_, err = reconcileOnce(r, cappedKey)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, cappedKey, capped)).To(Succeed())
			Expect(capped.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
			Expect(capped.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonIdleTimeout))
			Expect(capped.Status.Message).To(ContainSubstring("No activity for 15 minutes"))
			Expect(testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventIdleShutdown))).To(Equal(beforeIdle + 1))
		})
	})

	Context("FinOps runtime limits, schedules, retention exemption, and deletion protection", func() {
		It("stops a running devbox when maxRunDurationMinutes is reached", func() {
			box := newTestDevBox("max-run", namespace)
			box.Spec.Lifecycle.MaxRunDurationMinutes = 30
			key := runBox(box)
			backdateStart(key, 35*time.Minute)

			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			beforeMetric := testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventMaxRunDuration))

			changed, err := r.ReconcileLifecycleLimitsAndSchedule(ctx, box, timeNow())
			Expect(err).NotTo(HaveOccurred())
			Expect(changed).To(BeTrue())
			Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
			Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonMaxRunDuration))
			Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopping))
			Expect(box.Status.Segments).To(HaveLen(1))
			Expect(box.Status.Segments[0].EndReason).To(Equal(devpilotv1alpha1.EndReasonMaxRunDuration))
			ready := metaCondition(box, ConditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Reason).To(Equal(reasonMaxRunDuration))
			Eventually(recorder.Events).Should(Receive(ContainSubstring("MaxRunDurationShutdown")))
			Expect(testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventMaxRunDuration))).To(Equal(beforeMetric + 1))
		})

		It("stops once at autoStopAt and allows manual restart after autoStopAt", func() {
			now := time.Date(2026, 7, 10, 15, 0, 0, 0, time.UTC)
			stopAt := metav1.NewTime(now.Add(-5 * time.Minute))

			box := newTestDevBox("auto-stop", namespace)
			box.Spec.Lifecycle.AutoStopAt = &stopAt
			key := runBox(box)

			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			// Segment started BEFORE autoStopAt -> must stop.
			box.Status.Segments[0].StartTime = metav1.NewTime(stopAt.Add(-30 * time.Minute))
			beforeMetric := testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventScheduledStop))

			changed, err := r.ReconcileLifecycleLimitsAndSchedule(ctx, box, now)
			Expect(err).NotTo(HaveOccurred())
			Expect(changed).To(BeTrue())
			Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
			Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonScheduled))
			Expect(box.Status.Segments[0].EndReason).To(Equal(devpilotv1alpha1.EndReasonScheduled))
			Eventually(recorder.Events).Should(Receive(ContainSubstring("ScheduledShutdown")))
			Expect(testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventScheduledStop))).To(Equal(beforeMetric + 1))

			// Simulating a manual restart AFTER autoStopAt -> must NOT immediately stop again.
			box.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
			box.Status.Phase = devpilotv1alpha1.PhaseRunning
			box.Status.Segments = append(box.Status.Segments, devpilotv1alpha1.UsageSegment{
				ID:        2,
				StartTime: metav1.NewTime(stopAt.Add(2 * time.Minute)),
			})
			changed, err = r.ReconcileLifecycleLimitsAndSchedule(ctx, box, now)
			Expect(err).NotTo(HaveOccurred())
			Expect(changed).To(BeFalse())
			Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))
		})

		It("executes recurring stopCron and startCron windows and respects manual overrides", func() {
			loc, locErr := time.LoadLocation(testCronShanghaiTZ)
			Expect(locErr).NotTo(HaveOccurred())

			box := newTestDevBox("scheduled", namespace)
			box.Spec.Lifecycle.Schedule = &devpilotv1alpha1.DevBoxSchedule{
				StartCron: testCronWeekday9,
				StopCron:  testCronWeekday22,
				TimeZone:  testCronShanghaiTZ,
			}
			key := runBox(box)

			// Wednesday 2026-07-08 22:01 Asia/Shanghai: started at 09:05 -> stopCron triggers!
			stopNow := time.Date(2026, 7, 8, 22, 1, 0, 0, loc)
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			box.Status.Segments[0].StartTime = metav1.NewTime(time.Date(2026, 7, 8, 9, 5, 0, 0, loc).UTC())

			beforeStop := testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventScheduledStop))
			changed, err := r.ReconcileLifecycleLimitsAndSchedule(ctx, box, stopNow)
			Expect(err).NotTo(HaveOccurred())
			Expect(changed).To(BeTrue())
			Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
			Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonScheduled))
			Expect(box.Annotations).To(HaveKey(AnnotationLastScheduleTrigger))
			Eventually(recorder.Events).Should(Receive(ContainSubstring("ScheduledShutdown")))
			Expect(testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventScheduledStop))).To(Equal(beforeStop + 1))

			// Manual restart at 22:05 Asia/Shanghai must NOT re-stop at 22:06.
			box.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
			box.Status.Phase = devpilotv1alpha1.PhaseRunning
			box.Status.Segments = append(box.Status.Segments, devpilotv1alpha1.UsageSegment{
				ID:        2,
				StartTime: metav1.NewTime(time.Date(2026, 7, 8, 22, 5, 0, 0, loc).UTC()),
			})
			changed, err = r.ReconcileLifecycleLimitsAndSchedule(ctx, box, time.Date(2026, 7, 8, 22, 6, 0, 0, loc))
			Expect(err).NotTo(HaveOccurred())
			Expect(changed).To(BeFalse())

			// Thursday 2026-07-09 09:01 Asia/Shanghai: Stopped since Wed 22:01 -> startCron triggers!
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
			box.Status.Phase = devpilotv1alpha1.PhaseStopped
			stoppedAt := metav1.NewTime(stopNow.UTC())
			box.Status.StoppedAt = &stoppedAt

			beforeStart := testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventScheduledStart))
			startNow := time.Date(2026, 7, 9, 9, 1, 0, 0, loc)
			changed, err = r.ReconcileLifecycleLimitsAndSchedule(ctx, box, startNow)
			Expect(err).NotTo(HaveOccurred())
			Expect(changed).To(BeTrue())
			Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))
			Eventually(recorder.Events).Should(Receive(ContainSubstring("ScheduledStart")))
			Expect(testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventScheduledStart))).To(Equal(beforeStart + 1))

			// Verify persisted SSA update on API server.
			live := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, key, live)).To(Succeed())
			Expect(live.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))
			Expect(live.Annotations[AnnotationLastScheduleTrigger]).To(Equal(time.Date(2026, 7, 9, 9, 0, 0, 0, loc).UTC().Format(time.RFC3339)))

			// Manual stop at 09:05 must NOT re-trigger startCron at 09:06.
			live.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
			live.Status.Phase = devpilotv1alpha1.PhaseStopped
			manualStop := metav1.NewTime(time.Date(2026, 7, 9, 9, 5, 0, 0, loc).UTC())
			live.Status.StoppedAt = &manualStop
			changed, err = r.ReconcileLifecycleLimitsAndSchedule(ctx, live, time.Date(2026, 7, 9, 9, 6, 0, 0, loc))
			Expect(err).NotTo(HaveOccurred())
			Expect(changed).To(BeFalse())
		})

		It("exempts a stopped devbox from retention when retentionExempt is true", func() {
			box := newTestDevBox("exempt", namespace)
			box.Spec.Lifecycle.RetentionExempt = true
			key := runBox(box)
			stopBox(key)

			rewindNonRunning(key, 30*24*time.Hour)
			_, err := reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Status.ScheduledReleaseTime).To(BeNil())
			Expect(metaCondition(box, ConditionRetentionExpiring)).To(BeNil())
			Expect(r.releaseRetention(ctx, box, timeNow())).To(Succeed())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		})

		It("guards deletion with DeletionProtectionFinalizer until deletionProtection is cleared", func() {
			box := newTestDevBox("protected", namespace)
			box.Spec.Lifecycle.DeletionProtection = new(true)
			Expect(k8sClient.Create(ctx, box)).To(Succeed())
			key := client.ObjectKeyFromObject(box)

			Expect(r.ReconcileDeletionProtectionFinalizer(ctx, box)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(controllerutil.ContainsFinalizer(box, DeletionProtectionFinalizer)).To(BeTrue())

			By("blocking garbage collection on delete while deletionProtection remains true")
			Expect(k8sClient.Delete(ctx, box)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(r.ReconcileDeletionProtectionFinalizer(ctx, box)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(controllerutil.ContainsFinalizer(box, DeletionProtectionFinalizer)).To(BeTrue())

			By("removing the finalizer and allowing deletion once deletionProtection is false")
			box.Spec.Lifecycle.DeletionProtection = new(false)
			Expect(k8sClient.Update(ctx, box)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(r.ReconcileDeletionProtectionFinalizer(ctx, box)).To(Succeed())

			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, key, &devpilotv1alpha1.DevBox{}))
			}, "10s").Should(BeTrue())
		})

		It("never releases or trashes PVCs when DeletionProtectionFinalizer or template-inherited exemption applies", func() {
			tplName := fmt.Sprintf("ret-exempt-tpl-%d", specCounter)
			tpl := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: tplName},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Lifecycle: &devpilotv1alpha1.DevBoxLifecycle{RetentionExempt: true},
					},
				},
			}
			Expect(k8sClient.Create(ctx, tpl)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, tpl))).To(Succeed())
			})

			By("refusing releaseRetention when template sets retentionExempt")
			tplBox := newTestDevBox("tpl-exempt", namespace)
			tplBox.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: tplName}
			tplKey := runBox(tplBox)
			stopBox(tplKey)
			rewindNonRunning(tplKey, 30*24*time.Hour)

			Expect(k8sClient.Get(ctx, tplKey, tplBox)).To(Succeed())
			Expect(r.releaseRetention(ctx, tplBox, timeNow())).To(Succeed())
			Expect(k8sClient.Get(ctx, tplKey, tplBox)).To(Succeed())
			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: tplBox.Name + RootDiskPVCSuffix,
			}, pvc)).To(Succeed())
			Expect(pvc.OwnerReferences).NotTo(BeEmpty(), "root disk must stay owned when template exempts retention")
			Expect(pvc.Labels).NotTo(HaveKey(LabelExpireAt))

			By("refusing releaseRetention when DeletionProtectionFinalizer is still present")
			finBox := newTestDevBox("fin-guarded", namespace)
			finKey := runBox(finBox)
			stopBox(finKey)
			Expect(k8sClient.Get(ctx, finKey, finBox)).To(Succeed())
			controllerutil.AddFinalizer(finBox, DeletionProtectionFinalizer)
			Expect(k8sClient.Update(ctx, finBox)).To(Succeed())
			DeferCleanup(func() {
				live := &devpilotv1alpha1.DevBox{}
				if k8sClient.Get(ctx, finKey, live) == nil {
					controllerutil.RemoveFinalizer(live, DeletionProtectionFinalizer)
					_ = k8sClient.Update(ctx, live)
				}
			})

			Expect(r.releaseRetention(ctx, finBox, timeNow())).To(Succeed())
			Expect(k8sClient.Get(ctx, finKey, finBox)).To(Succeed())
			finPVC := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: finBox.Name + RootDiskPVCSuffix,
			}, finPVC)).To(Succeed())
			Expect(finPVC.OwnerReferences).NotTo(BeEmpty(), "root disk must not be trashed while deletion protection finalizer is present")
			Expect(finPVC.Labels).NotTo(HaveKey(LabelExpireAt))
		})
	})

	Context("retention", func() {
		It("counts down from the first non-running instant and resets on a run", func() {
			box := newTestDevBox("countdown", namespace)
			key := runBox(box)

			By("starting the countdown when it stops")
			box = stopBox(key)
			Expect(box.Status.NonRunningSince).NotTo(BeNil())
			Expect(box.Status.ScheduledReleaseTime).NotTo(BeNil())
			Expect(box.Status.ScheduledReleaseTime.Time).To(
				BeTemporally("==", box.Status.NonRunningSince.Add(15*24*time.Hour)))

			By("keeping the first instant across a preempted stop")
			// metav1.Time goes through the API as whole seconds, so the value the
			// status is compared against is truncated the same way.
			since := metav1.NewTime(timeNow().Add(-48 * time.Hour).Truncate(time.Second))
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			box.Status.NonRunningSince = &since
			box.Status.Phase = devpilotv1alpha1.PhaseStopped
			box.Status.StopReason = devpilotv1alpha1.StopReasonPreempted
			Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

			_, err := reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Status.NonRunningSince.Equal(&since)).To(BeTrue(), "keeping Stopped with Preempted preserves the streak")
			Expect(box.Status.ScheduledReleaseTime.Time).To(BeTemporally("==", since.Add(15*24*time.Hour)))

			By("clearing the countdown once it runs again via spec.desiredState=Running")
			box.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
			Expect(k8sClient.Update(ctx, box)).To(Succeed())
			_, err = reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())

			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, podKey(box.Name), pod)).To(Succeed())
			pod.Status.Phase = corev1.PodRunning
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			_, err = reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
			Expect(box.Status.NonRunningSince).To(BeNil())
			Expect(box.Status.ScheduledReleaseTime).To(BeNil())
			Expect(metaCondition(box, ConditionRetentionExpiring)).To(BeNil())
		})

		It("warns at 72 hours and at 24 hours, once each", func() {
			box := newTestDevBox("warn", namespace)
			key := runBox(box)
			stopBox(key)

			By("warning 60 hours before the release")
			rewindNonRunning(key, 15*24*time.Hour-60*time.Hour)
			_, err := reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			cond := metaCondition(box, ConditionRetentionExpiring)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(reasonExpiring72h))
			Eventually(recorder.Events).Should(Receive(ContainSubstring("ShutdownRetentionExpiring")))

			By("staying quiet while the same threshold still holds")
			_, err = reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())
			Consistently(recorder.Events, "500ms").ShouldNot(Receive())

			By("warning again inside the last day")
			rewindNonRunning(key, 15*24*time.Hour-10*time.Hour)
			_, err = reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(metaCondition(box, ConditionRetentionExpiring).Reason).To(Equal(reasonExpiring24h))
			Eventually(recorder.Events).Should(Receive(ContainSubstring("ShutdownRetentionExpiring")))

			By("dropping the warning while the release is still far off")
			rewindNonRunning(key, 24*time.Hour)
			_, err = reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
			Expect(metaCondition(box, ConditionRetentionExpiring)).To(BeNil())
		})

		It("hands an expired root disk to voltrash and deletes the devbox", func() {
			r.Config.RetentionReclaim = ReclaimTrash
			box := newTestDevBox("expired", namespace)
			key := runBox(box)
			stopBox(key)

			rewindNonRunning(key, 16*24*time.Hour)
			_, err := reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, key, &devpilotv1alpha1.DevBox{}))
			}, "10s").Should(BeTrue())

			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: box.Name + RootDiskPVCSuffix,
			}, pvc)).To(Succeed(), "the recycler owns the volume, not the garbage collector")
			Expect(pvc.Labels).To(HaveKey(LabelExpireAt))
			_, parseErr := time.Parse(expireAtLayout, pvc.Labels[LabelExpireAt])
			Expect(parseErr).NotTo(HaveOccurred())
			Expect(pvc.OwnerReferences).To(BeEmpty(), "a kept owner reference would let GC delete the disk")

			Eventually(recorder.Events).Should(Receive(ContainSubstring("Released")))
		})

		It("deletes an expired root disk when the operator reclaims by deletion", func() {
			r.Config.RetentionReclaim = ReclaimDelete
			box := newTestDevBox("expired-delete", namespace)
			key := runBox(box)
			stopBox(key)

			rewindNonRunning(key, 16*24*time.Hour)
			_, err := reconcileOnce(r, key)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, key, &devpilotv1alpha1.DevBox{}))
			}, "10s").Should(BeTrue())
			// envtest runs no volume controller, so pvc-protection keeps the claim
			// around after the delete; the deletion timestamp is the evidence the
			// operator asked for it.
			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: box.Name + RootDiskPVCSuffix,
			}, pvc)).To(Succeed())
			Expect(pvc.DeletionTimestamp).NotTo(BeNil(), "the root disk of an expired devbox is deleted")
			Expect(pvc.Labels).NotTo(HaveKey(LabelExpireAt))
		})
	})
})

var _ = Describe("Retention arithmetic", func() {
	It("keeps a devbox forever when retention is disabled", func() {
		box := &devpilotv1alpha1.DevBox{ObjectMeta: metav1.ObjectMeta{Name: "forever"}}
		since := metav1.NewTime(timeNow().Add(-400 * 24 * time.Hour))
		box.Status.Phase = devpilotv1alpha1.PhaseStopped
		box.Status.NonRunningSince = &since

		zero := int32(0)
		r := &DevBoxReconciler{Config: Config{RetentionDaysAfterStop: &zero}}
		Expect(r.settleRetention(box, timeNow())).To(BeFalse())
		Expect(box.Status.ScheduledReleaseTime).To(BeNil())
		Expect(automationWake(box, timeNow(), r.Config.RetentionDays())).To(BeZero())
	})

	It("wakes at the next threshold rather than polling", func() {
		box := &devpilotv1alpha1.DevBox{ObjectMeta: metav1.ObjectMeta{Name: "wake"}}
		now := timeNow()
		// Ten days in, the next thing to do is warn at 72 hours before release,
		// which is two days (48h) away: no artificial hourly polling cap.
		since := metav1.NewTime(now.Add(-10 * 24 * time.Hour))
		box.Status.Phase = devpilotv1alpha1.PhaseStopped
		box.Status.NonRunningSince = &since
		Expect(automationWake(box, now, DefaultRetentionDays)).To(Equal(48 * time.Hour))

		// Forty minutes before release the next wake is the release itself, which
		// is under the hourly cap.
		since = metav1.NewTime(now.Add(-15*24*time.Hour + 40*time.Minute))
		box.Status.NonRunningSince = &since
		Expect(automationWake(box, now, DefaultRetentionDays)).To(Equal(40 * time.Minute))
	})

	It("wakes for idle shutdown only while the devbox runs", func() {
		box := &devpilotv1alpha1.DevBox{ObjectMeta: metav1.ObjectMeta{Name: "idle-wake"}}
		box.Spec.Lifecycle.IdleShutdownMinutes = 30
		now := timeNow()
		start := metav1.NewTime(now.Add(-10 * time.Minute))
		box.Status.Phase = devpilotv1alpha1.PhaseRunning
		box.Status.Segments = []devpilotv1alpha1.UsageSegment{{ID: 1, StartTime: start}}
		Expect(automationWake(box, now, DefaultRetentionDays)).To(Equal(20 * time.Minute))

		box.Status.Phase = devpilotv1alpha1.PhaseStopped
		box.Status.NonRunningSince = nil
		Expect(automationWake(box, now, DefaultRetentionDays)).To(BeZero())
	})
})

func TestCronScheduleParserNextAndPrev(t *testing.T) {
	t.Parallel()

	shanghai, err := loadScheduleLocation(testCronShanghaiTZ)
	if err != nil {
		t.Fatalf("loadScheduleLocation(%s) error = %v", testCronShanghaiTZ, err)
	}
	if _, err := loadScheduleLocation("Local"); err == nil {
		t.Fatal("loadScheduleLocation(Local) succeeded, want error")
	}
	if loc, err := loadScheduleLocation(""); err != nil || loc != time.UTC {
		t.Fatalf("loadScheduleLocation(empty) = (%v, %v), want (UTC, nil)", loc, err)
	}

	// Weekday 09:00 Asia/Shanghai: Friday 2026-07-10 09:00 -> next is Monday 2026-07-13 09:00.
	sched, err := parseCronSchedule(testCronWeekday9, shanghai)
	if err != nil {
		t.Fatalf("parseCronSchedule() error = %v", err)
	}
	friAt9 := time.Date(2026, 7, 10, 9, 0, 0, 0, shanghai)
	next, ok := sched.Next(friAt9)
	wantNext := time.Date(2026, 7, 13, 9, 0, 0, 0, shanghai)
	if !ok || !next.Equal(wantNext) {
		t.Fatalf("Next(Fri 09:00) = (%v, %v), want (%v, true)", next, ok, wantNext)
	}
	prev, ok := sched.Prev(time.Date(2026, 7, 12, 15, 0, 0, 0, shanghai))
	if !ok || !prev.Equal(friAt9) {
		t.Fatalf("Prev(Sun 15:00) = (%v, %v), want (%v, true)", prev, ok, friAt9)
	}

	// Sunday as 7 (range 5-7 = Fri, Sat, Sun) and month names.
	weekend, err := parseCronSchedule("15/30 8-12/2 * JUL 5-7", time.UTC)
	if err != nil {
		t.Fatalf("parseCronSchedule(weekend) error = %v", err)
	}
	gotNext, ok := weekend.Next(time.Date(2026, 7, 12, 8, 14, 0, 0, time.UTC))
	wantSun := time.Date(2026, 7, 12, 8, 15, 0, 0, time.UTC)
	if !ok || !gotNext.Equal(wantSun) {
		t.Fatalf("Sunday 7 match Next() = (%v, %v), want (%v, true)", gotNext, ok, wantSun)
	}
	gotNext, ok = weekend.Next(wantSun)
	wantSun45 := time.Date(2026, 7, 12, 8, 45, 0, 0, time.UTC)
	if !ok || !gotNext.Equal(wantSun45) {
		t.Fatalf("step 15/30 Next() = (%v, %v), want (%v, true)", gotNext, ok, wantSun45)
	}

	// Standard Vixie OR semantics when BOTH dom and dow are restricted:
	// 15th of month OR Monday at 10:00.
	domOrDow, err := parseCronSchedule("0 10 15 * MON", time.UTC)
	if err != nil {
		t.Fatalf("parseCronSchedule(domOrDow) error = %v", err)
	}
	// 2026-07-13 is Monday, 2026-07-15 is Wednesday -> Monday comes first, then Wednesday 15th!
	t1, ok := domOrDow.Next(time.Date(2026, 7, 12, 0, 0, 0, 0, time.UTC))
	if !ok || !t1.Equal(time.Date(2026, 7, 13, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("domOrDow first = (%v, %v), want Mon 2026-07-13 10:00", t1, ok)
	}
	t2, ok := domOrDow.Next(t1)
	if !ok || !t2.Equal(time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("domOrDow second = (%v, %v), want Wed 2026-07-15 10:00", t2, ok)
	}

	// Leap year Feb 29.
	leap, err := parseCronSchedule("0 9 29 2 *", time.UTC)
	if err != nil {
		t.Fatalf("parseCronSchedule(leap) error = %v", err)
	}
	leapNext, ok := leap.Next(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	if !ok || !leapNext.Equal(time.Date(2028, 2, 29, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("leap Next() = (%v, %v), want 2028-02-29 09:00 UTC", leapNext, ok)
	}

	// Impossible date Feb 31 terminates cleanly with false.
	impossible, err := parseCronSchedule("0 0 31 2 *", time.UTC)
	if err != nil {
		t.Fatalf("parseCronSchedule(impossible) error = %v", err)
	}
	if _, ok := impossible.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); ok {
		t.Fatal("impossible date Feb 31 unexpectedly matched")
	}

	// Invalid expressions rejected.
	for _, bad := range []string{"* * *", "60 * * * *", "* 24 * * *", "*/0 * * * *", "5-2 * * * *", "1,,2 * * * *"} {
		if _, err := parseCronSchedule(bad, time.UTC); err == nil {
			t.Fatalf("parseCronSchedule(%q) succeeded, want error", bad)
		}
	}
}

func TestAutomationWakeFinOpsAndSchedule(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC) // Wednesday

	// Cluster default idle shutdown applies when spec omits idleShutdownMinutes.
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "wake-default-idle"},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			Segments: []devpilotv1alpha1.UsageSegment{
				{ID: 1, StartTime: metav1.NewTime(now.Add(-5 * time.Minute))},
			},
		},
	}
	cfg := Config{DefaultIdleShutdownMinutes: 20, MaxIdleShutdownMinutes: 30}
	if got := AutomationWake(box, now, cfg); got != 15*time.Minute {
		t.Fatalf("AutomationWake(default idle) = %v, want 15m", got)
	}

	// Cluster max idle caps higher spec value.
	box.Spec.Lifecycle.IdleShutdownMinutes = 120
	if got := AutomationWake(box, now, cfg); got != 25*time.Minute {
		t.Fatalf("AutomationWake(capped idle) = %v, want 25m", got)
	}

	// MaxRunDuration earlier than idle wins.
	box.Spec.Lifecycle.MaxRunDurationMinutes = 12
	if got := AutomationWake(box, now, cfg); got != 7*time.Minute {
		t.Fatalf("AutomationWake(maxRunDuration) = %v, want 7m", got)
	}

	// AutoStopAt earlier than maxRunDuration wins, and past AutoStopAt with later restart does not wake.
	autoStop := metav1.NewTime(now.Add(4 * time.Minute))
	box.Spec.Lifecycle.AutoStopAt = &autoStop
	if got := AutomationWake(box, now, cfg); got != 4*time.Minute {
		t.Fatalf("AutomationWake(autoStopAt) = %v, want 4m", got)
	}
	pastStop := metav1.NewTime(now.Add(-10 * time.Minute))
	restartedBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "restarted-after-autostop"},
		Spec:       devpilotv1alpha1.DevBoxSpec{Lifecycle: devpilotv1alpha1.DevBoxLifecycle{AutoStopAt: &pastStop}},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			Segments: []devpilotv1alpha1.UsageSegment{
				{ID: 1, StartTime: metav1.NewTime(now.Add(-2 * time.Minute))},
			},
		},
	}
	if got := AutomationWake(restartedBox, now, Config{}); got != 0 {
		t.Fatalf("AutomationWake(restarted after autoStopAt) = %v, want 0", got)
	}

	// StopCron in 15m wakes accurately while Running.
	const cronNoon30 = "30 12 * * *"
	cronBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "cron-wake"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Lifecycle: devpilotv1alpha1.DevBoxLifecycle{
				Schedule: &devpilotv1alpha1.DevBoxSchedule{
					StartCron: cronNoon30,
					StopCron:  "15 12 * * *",
				},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			Segments: []devpilotv1alpha1.UsageSegment{
				{ID: 1, StartTime: metav1.NewTime(now.Add(-5 * time.Minute))},
			},
		},
	}
	if got := AutomationWake(cronBox, now, Config{}); got != 15*time.Minute {
		t.Fatalf("AutomationWake(stopCron) = %v, want 15m", got)
	}

	// Stopped with RetentionExempt: true and no startCron -> 0; with startCron in 30m -> 30m.
	stoppedSince := metav1.NewTime(now.Add(-20 * 24 * time.Hour))
	exemptBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "exempt-wake"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Lifecycle: devpilotv1alpha1.DevBoxLifecycle{
				RetentionExempt: true,
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:           devpilotv1alpha1.PhaseStopped,
			StoppedAt:       &stoppedSince,
			NonRunningSince: &stoppedSince,
		},
	}
	if got := AutomationWake(exemptBox, now, Config{}); got != 0 {
		t.Fatalf("AutomationWake(retentionExempt, no schedule) = %v, want 0", got)
	}
	exemptBox.Spec.Lifecycle.Schedule = &devpilotv1alpha1.DevBoxSchedule{StartCron: cronNoon30}
	if got := AutomationWake(exemptBox, now, Config{}); got != 30*time.Minute {
		t.Fatalf("AutomationWake(retentionExempt + startCron) = %v, want 30m", got)
	}

	// Long-running DevBox with newly attached stopCron whose previous tick was >15m ago waits for next tick.
	longRunning := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "long-running-stopcron"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Lifecycle: devpilotv1alpha1.DevBoxLifecycle{
				Schedule: &devpilotv1alpha1.DevBoxSchedule{StopCron: cronNoon30},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			Segments: []devpilotv1alpha1.UsageSegment{
				{ID: 1, StartTime: metav1.NewTime(now.Add(-48 * time.Hour))},
			},
		},
	}
	if got := AutomationWake(longRunning, now, Config{}); got != 30*time.Minute {
		t.Fatalf("AutomationWake(long-running + stale stopCron) = %v, want 30m", got)
	}

	// DeletionProtection also exempts stopped DevBox from retention countdown wakeups.
	protectedStopped := exemptBox.DeepCopy()
	protectedStopped.Spec.Lifecycle.RetentionExempt = false
	protectedStopped.Spec.Lifecycle.DeletionProtection = new(true)
	protectedStopped.Spec.Lifecycle.Schedule = nil
	if got := AutomationWake(protectedStopped, now, Config{}); got != 0 {
		t.Fatalf("AutomationWake(deletionProtection, no schedule) = %v, want 0", got)
	}
}
