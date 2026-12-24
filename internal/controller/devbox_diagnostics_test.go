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
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

type fakeDiagnosticsChecker struct {
	state initroot.RuntimeState
	err   error
	calls int
}

func (f *fakeDiagnosticsChecker) CheckDiagnostics(_ context.Context, _ *corev1.Pod) (initroot.RuntimeState, error) {
	f.calls++
	if f.err != nil {
		return initroot.RuntimeState{}, f.err
	}
	return f.state, nil
}

func drainEvents(rec *events.FakeRecorder) []string {
	var out []string
	for {
		select {
		case ev := <-rec.Events:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func TestPodDiagnosticsCheckerOwnershipChecks(t *testing.T) {
	t.Parallel()

	var nilChecker *PodDiagnosticsChecker
	if _, err := nilChecker.CheckDiagnostics(t.Context(), nil); err == nil {
		t.Fatal("nil PodDiagnosticsChecker should return error")
	}

	noCfg := &PodDiagnosticsChecker{}
	if _, err := noCfg.CheckDiagnostics(t.Context(), &corev1.Pod{}); err == nil {
		t.Fatal("PodDiagnosticsChecker without rest.Config should return error")
	}

	checker := &PodDiagnosticsChecker{Config: &rest.Config{Host: testLoopbackAPIServer}}

	unownedCases := []*corev1.Pod{
		nil,
		{ObjectMeta: metav1.ObjectMeta{Name: testForeignName}},
		{ObjectMeta: metav1.ObjectMeta{Name: "no-devbox-label", Labels: map[string]string{LabelManagedBy: ValueManagedBy}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "wrong-manager", Labels: map[string]string{LabelManagedBy: "other", LabelDevBoxName: "box"}}},
	}
	for i, pod := range unownedCases {
		_, err := checker.CheckDiagnostics(t.Context(), pod)
		if !errors.Is(err, errResourceNotOwned) {
			t.Fatalf("case %d: CheckDiagnostics() err = %v, want %v", i, err, errResourceNotOwned)
		}
	}
}

func TestApplyIdleCheckDiagnosticsTransitions(t *testing.T) {
	t.Parallel()

	rec := events.NewFakeRecorder(16)
	r := &DevBoxReconciler{Recorder: rec}
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "diag-box", Namespace: "ns-diag"},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			Diagnostics: &devpilotv1alpha1.DevBoxDiagnostics{
				RootDiskUsedBytes:  40 << 30,
				RootDiskTotalBytes: 100 << 30,
			},
		},
	}

	// Below thresholds: updates metrics, preserves byte totals, no conditions/events.
	r.ApplyIdleCheckDiagnostics(box, initroot.IdleCheckResult{
		RootDiskPercent: 55,
		OOMKills:        0,
		GPUActive:       true,
	}, now)
	if box.Status.Diagnostics.RootDiskPercent != 55 || !box.Status.Diagnostics.GPUActive {
		t.Fatalf("unexpected diagnostics: %+v", box.Status.Diagnostics)
	}
	if box.Status.Diagnostics.RootDiskUsedBytes != 40<<30 || box.Status.Diagnostics.RootDiskTotalBytes != 100<<30 {
		t.Fatalf("byte totals were not preserved: %+v", box.Status.Diagnostics)
	}
	if conditionOf(box, ConditionDiskPressure) != nil || conditionOf(box, ConditionOOMKilled) != nil {
		t.Fatalf("unexpected conditions below thresholds: %+v", box.Status.Conditions)
	}
	if evs := drainEvents(rec); len(evs) != 0 {
		t.Fatalf("unexpected events below thresholds: %v", evs)
	}

	// Cross disk >= 90% and OOMKills 0 -> 1: sets both conditions and emits 2 Warning events.
	t1 := now.Add(time.Minute)
	r.ApplyIdleCheckDiagnostics(box, initroot.IdleCheckResult{
		RootDiskPercent: 92,
		OOMKills:        1,
		GPUActive:       false,
	}, t1)
	if cond := conditionOf(box, ConditionDiskPressure); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("DiskPressure condition = %+v, want True", cond)
	}
	if cond := conditionOf(box, ConditionOOMKilled); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("OOMKilled condition = %+v, want True", cond)
	}
	if box.Status.Diagnostics.LastOOMAt == nil || !box.Status.Diagnostics.LastOOMAt.Time.Equal(t1) {
		t.Fatalf("LastOOMAt = %v, want %v", box.Status.Diagnostics.LastOOMAt, t1)
	}
	evs := drainEvents(rec)
	if len(evs) != 2 {
		t.Fatalf("expected 2 transition events, got %v", evs)
	}

	// Repeated high disk and same OOM count: NO duplicate events.
	t2 := now.Add(2 * time.Minute)
	r.ApplyIdleCheckDiagnostics(box, initroot.IdleCheckResult{
		RootDiskPercent: 95,
		OOMKills:        1,
	}, t2)
	if evs = drainEvents(rec); len(evs) != 0 {
		t.Fatalf("expected 0 events without transition or OOM increase, got %v", evs)
	}
	if !box.Status.Diagnostics.LastOOMAt.Time.Equal(t1) {
		t.Fatalf("LastOOMAt should stay at %v when OOM count did not increase, got %v", t1, box.Status.Diagnostics.LastOOMAt)
	}

	// OOM count increases 1 -> 2 and disk recovers below 90%: clears DiskPressure, emits new OOMKilled event.
	t3 := now.Add(3 * time.Minute)
	r.ApplyIdleCheckDiagnostics(box, initroot.IdleCheckResult{
		RootDiskPercent: 80,
		OOMKills:        2,
	}, t3)
	if conditionOf(box, ConditionDiskPressure) != nil {
		t.Fatal("DiskPressure condition should clear when below 90%")
	}
	if !box.Status.Diagnostics.LastOOMAt.Time.Equal(t3) {
		t.Fatalf("LastOOMAt = %v, want %v", box.Status.Diagnostics.LastOOMAt, t3)
	}
	evs = drainEvents(rec)
	if len(evs) != 1 || !strings.Contains(evs[0], "OOMKilled") {
		t.Fatalf("expected 1 OOMKilled event on count increase, got %v", evs)
	}

	// Clamping out-of-range inputs and clearing OOM when count resets to 0.
	r.ApplyIdleCheckDiagnostics(box, initroot.IdleCheckResult{
		RootDiskPercent: 150,
		OOMKills:        -3,
	}, now.Add(4*time.Minute))
	if box.Status.Diagnostics.RootDiskPercent != 100 || box.Status.Diagnostics.OOMKills != 0 {
		t.Fatalf("clamping failed: %+v", box.Status.Diagnostics)
	}
	if conditionOf(box, ConditionOOMKilled) != nil {
		t.Fatal("OOMKilled condition should clear when OOMKills == 0")
	}
}

func TestReconcileDiagnosticsLifecycle(t *testing.T) {
	t.Parallel()

	rec := events.NewFakeRecorder(16)
	r := &DevBoxReconciler{Recorder: rec}
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	interval := 5 * time.Minute

	const testDiagBox = "box-a"
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: testDiagBox, Namespace: "ns-a"},
		Status:     devpilotv1alpha1.DevBoxStatus{Phase: devpilotv1alpha1.PhaseRunning},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testDiagBox,
			Namespace: "ns-a",
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: testDiagBox,
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	oomAt := now.Add(-30 * time.Second)
	checker := &fakeDiagnosticsChecker{
		state: initroot.RuntimeState{
			RootDiskPercent: 91,
			RootDiskUsed:    91 << 30,
			RootDiskTotal:   100 << 30,
			OOMKills:        3,
			LastOOMAt:       oomAt,
			GPUActive:       true,
		},
	}

	// Disabled interval, unowned pod, and non-running DevBox are no-ops.
	assertDiagNoOp(t, r, box, pod, checker, 0, now, "interval=0")

	foreignPod := pod.DeepCopy()
	foreignPod.Labels[LabelDevBoxName] = "other-box"
	assertDiagNoOp(t, r, box, foreignPod, checker, interval, now, "unowned pod")

	stoppedBox := box.DeepCopy()
	stoppedBox.Status.Phase = devpilotv1alpha1.PhaseStopped
	assertDiagNoOp(t, r, stoppedBox, pod, checker, interval, now, "stopped box")

	// First sample collects full state and returns full interval.
	next, err := r.ReconcileDiagnostics(t.Context(), box, pod, checker, interval, now)
	if err != nil || next != interval || checker.calls != 1 {
		t.Fatalf("first sample got (%v, %v, calls=%d), want (%v, nil, 1)", next, err, checker.calls, interval)
	}
	assertFirstDiagnosticsSample(t, box.Status.Diagnostics, oomAt, now)
	if len(drainEvents(rec)) != 2 {
		t.Fatal("expected DiskPressure and OOMKilled warning events on first sample")
	}

	// Reconcile 2 minutes later: within interval -> does NOT exec, returns 3m remaining.
	next, err = r.ReconcileDiagnostics(t.Context(), box, pod, checker, interval, now.Add(2*time.Minute))
	if err != nil || next != 3*time.Minute || checker.calls != 1 {
		t.Fatalf("within interval got (%v, %v, calls=%d), want (3m, nil, 1)", next, err, checker.calls)
	}

	// Reconcile at interval boundary with checker error: preserves existing diagnostics and backs off for interval without failing reconcile.
	checker.err = errors.New("spdy timeout")
	next, err = r.ReconcileDiagnostics(t.Context(), box, pod, checker, interval, now.Add(interval))
	if err != nil || next != interval || checker.calls != 2 {
		t.Fatalf("error sample got (%v, %v, calls=%d), want (%v, nil, 2)", next, err, checker.calls, interval)
	}
	if box.Status.Diagnostics.RootDiskPercent != 91 {
		t.Fatalf("existing diagnostics should be preserved on error, got %+v", box.Status.Diagnostics)
	}

	// Next sample recovers both disk and OOM: clears both conditions cleanly.
	checker.err = nil
	checker.state = initroot.RuntimeState{
		RootDiskPercent: 45,
		RootDiskUsed:    45 << 30,
		RootDiskTotal:   100 << 30,
		OOMKills:        0,
		GPUActive:       false,
	}
	next, err = r.ReconcileDiagnostics(t.Context(), box, pod, checker, interval, now.Add(2*interval))
	if err != nil || next != interval || checker.calls != 3 {
		t.Fatalf("recovery sample got (%v, %v, calls=%d), want (%v, nil, 3)", next, err, checker.calls, interval)
	}
	if conditionOf(box, ConditionDiskPressure) != nil || conditionOf(box, ConditionOOMKilled) != nil {
		t.Fatalf("conditions should clear after recovery: %+v", box.Status.Conditions)
	}
}

func assertDiagNoOp(
	t *testing.T,
	r *DevBoxReconciler,
	box *devpilotv1alpha1.DevBox,
	pod *corev1.Pod,
	checker *fakeDiagnosticsChecker,
	interval time.Duration,
	now time.Time,
	label string,
) {
	t.Helper()
	next, err := r.ReconcileDiagnostics(t.Context(), box, pod, checker, interval, now)
	if err != nil || next != 0 || checker.calls != 0 {
		t.Fatalf("%s got (%v, %v, calls=%d), want (0, nil, 0)", label, next, err, checker.calls)
	}
}

func assertFirstDiagnosticsSample(t *testing.T, d *devpilotv1alpha1.DevBoxDiagnostics, oomAt, now time.Time) {
	t.Helper()
	if d == nil {
		t.Fatal("sampled diagnostics is nil")
	}
	if d.RootDiskPercent != 91 || d.RootDiskUsedBytes != 91<<30 || d.RootDiskTotalBytes != 100<<30 {
		t.Fatalf("unexpected sampled disk metrics: %+v", d)
	}
	if d.OOMKills != 3 || !d.GPUActive {
		t.Fatalf("unexpected sampled OOM/GPU metrics: %+v", d)
	}
	if d.LastOOMAt == nil || !d.LastOOMAt.Time.Equal(oomAt) || d.SampledAt == nil || !d.SampledAt.Time.Equal(now) {
		t.Fatalf("unexpected sampled timestamps: %+v", d)
	}
}

func TestDiagnosticsRootDiskReadOnlyTransitions(t *testing.T) {
	t.Parallel()

	rec := events.NewFakeRecorder(16)
	r := &DevBoxReconciler{Recorder: rec}
	now := time.Date(2026, 12, 24, 12, 18, 0, 0, time.UTC)

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "ro-box", Namespace: "ns-ro"},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			Diagnostics: &devpilotv1alpha1.DevBoxDiagnostics{
				RootDiskPercent:    12,
				RootDiskUsedBytes:  3 << 30,
				RootDiskTotalBytes: 100 << 30,
			},
		},
	}

	// Flipping RootDiskReadOnly from false to true must count as a material change.
	roState := initroot.RuntimeState{
		RootDiskPercent:  12,
		RootDiskUsed:     3 << 30,
		RootDiskTotal:    100 << 30,
		RootDiskReadOnly: true,
	}
	if !diagnosticsMateriallyChanged(box.Status.Diagnostics, roState) {
		t.Fatal("expected diagnosticsMateriallyChanged=true when RootDiskReadOnly flips to true")
	}

	// Applying read-only state sets ConditionRootDiskReadOnly and emits one Warning event.
	r.applyRuntimeDiagnostics(box, roState, now)
	if !box.Status.Diagnostics.RootDiskReadOnly {
		t.Fatalf("expected status.diagnostics.rootDiskReadOnly=true, got %+v", box.Status.Diagnostics)
	}
	if cond := conditionOf(box, ConditionRootDiskReadOnly); cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != reasonRootDiskReadOnly {
		t.Fatalf("RootDiskReadOnly condition = %+v, want True/%s", cond, reasonRootDiskReadOnly)
	}
	evs := drainEvents(rec)
	if len(evs) != 1 || !strings.Contains(evs[0], reasonRootDiskReadOnly) {
		t.Fatalf("expected 1 RootDiskReadOnly event, got %v", evs)
	}

	// Repeated read-only sample emits no duplicate event and is not a material change.
	if diagnosticsMateriallyChanged(box.Status.Diagnostics, roState) {
		t.Fatal("expected diagnosticsMateriallyChanged=false when RootDiskReadOnly stays true")
	}
	r.ApplyIdleCheckDiagnostics(box, initroot.IdleCheckResult{
		RootDiskPercent:  12,
		RootDiskReadOnly: true,
	}, now.Add(time.Minute))
	if evs = drainEvents(rec); len(evs) != 0 {
		t.Fatalf("expected 0 duplicate events while RootDiskReadOnly remains true, got %v", evs)
	}

	// Recovery clears the condition and counts as a material change.
	rwState := roState
	rwState.RootDiskReadOnly = false
	if !diagnosticsMateriallyChanged(box.Status.Diagnostics, rwState) {
		t.Fatal("expected diagnosticsMateriallyChanged=true when RootDiskReadOnly clears")
	}
	r.applyRuntimeDiagnostics(box, rwState, now.Add(2*time.Minute))
	if box.Status.Diagnostics.RootDiskReadOnly {
		t.Fatalf("expected status.diagnostics.rootDiskReadOnly=false after recovery, got %+v", box.Status.Diagnostics)
	}
	if cond := conditionOf(box, ConditionRootDiskReadOnly); cond != nil {
		t.Fatalf("RootDiskReadOnly condition should clear on recovery, got %+v", cond)
	}
}
