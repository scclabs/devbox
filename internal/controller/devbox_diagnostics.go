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
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

const (
	// ConditionDiskPressure indicates the persistent root disk utilization has
	// crossed the high-watermark warning threshold.
	ConditionDiskPressure = devpilotv1alpha1.ConditionDiskPressure
	// ConditionRootDiskReadOnly indicates the persistent root disk became
	// read-only (for example after underlying storage I/O errors or CSI
	// self-fencing).
	ConditionRootDiskReadOnly = devpilotv1alpha1.ConditionRootDiskReadOnly
	// ConditionOOMKilled indicates the kernel OOM killer terminated one or more
	// processes inside the DevBox container.
	ConditionOOMKilled = devpilotv1alpha1.ConditionOOMKilled

	defaultDiagnosticsTimeout              = 10 * time.Second
	defaultDiagnosticsPoolWorkers          = 16
	defaultDiagnosticsPoolQueueSize        = 4096
	maxDiagnosticsLastSampledEntries       = 131_072
	minDiagnosticsBytesDelta         int64 = 64 << 20
	diskPressureThresholdPercent     int32 = 90
	reasonDiskPressure                     = "RootDiskHighUsage"
	reasonRootDiskReadOnly                 = "RootDiskReadOnly"
	reasonOOMKilled                        = "OOMKilled"
)

// DiagnosticsChecker samples in-container runtime health telemetry (root disk
// utilization, cgroup OOM kills, and live accelerator activity) from a running
// DevBox pod.
type DiagnosticsChecker interface {
	CheckDiagnostics(ctx context.Context, pod *corev1.Pod) (initroot.RuntimeState, error)
}

// +kubebuilder:rbac:groups="",resources=pods/exec,verbs=create

// PodDiagnosticsChecker invokes `devbox-init --diagnostics` (via InitBinaryPath
// on overlay-nri pods, or /proc/1/exe on legacy pre-NRI pods) inside a running
// DevBox container over pods/exec after strictly verifying DevBox ownership.
type PodDiagnosticsChecker struct {
	Config   *rest.Config
	Executor *SharedPodExecutor
	Timeout  time.Duration

	fallbackOnce sync.Once
	fallbackExec *SharedPodExecutor
}

func (c *PodDiagnosticsChecker) podExecutor() *SharedPodExecutor {
	if c.Executor != nil {
		return c.Executor
	}
	c.fallbackOnce.Do(func() {
		if c.Config != nil {
			c.fallbackExec = NewSharedPodExecutor(c.Config)
		}
	})
	return c.fallbackExec
}

func diagnosticsCommand(pod *corev1.Pod) []string {
	return []string{devboxExecBinary(pod), "--diagnostics"}
}

// CheckDiagnostics executes `devbox-init --diagnostics` inside pod and decodes
// its JSON RuntimeState output.
func (c *PodDiagnosticsChecker) CheckDiagnostics(ctx context.Context, pod *corev1.Pod) (initroot.RuntimeState, error) {
	if c == nil {
		return initroot.RuntimeState{}, errors.New("no rest config for diagnostics exec")
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultDiagnosticsTimeout
	}
	stdout, _, err := c.podExecutor().Run(ctx, pod, diagnosticsCommand(pod), timeout, "diagnostics")
	if err != nil {
		return initroot.RuntimeState{}, err
	}
	var st initroot.RuntimeState
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &st); err != nil {
		return initroot.RuntimeState{}, fmt.Errorf("parse diagnostics output %q: %w", stdout, err)
	}
	return st, nil
}

type diagnosticsWorkItem struct {
	key types.NamespacedName
	uid types.UID
	pod *corev1.Pod
}

// DiagnosticsPool executes DevBox runtime diagnostics probes off the reconcile
// worker goroutines on a bounded worker pool and suppresses no-op status PATCH
// writes when telemetry has not materially changed.
type DiagnosticsPool struct {
	Client          client.Client
	Checker         DiagnosticsChecker
	Recorder        events.EventRecorder
	Workers         int
	QueueSize       int
	OnStatusPatched func(*devpilotv1alpha1.DevBox)

	initOnce    sync.Once
	mu          sync.Mutex
	queue       chan diagnosticsWorkItem
	inFlight    map[types.NamespacedName]struct{}
	lastSampled *boundedLRU[types.NamespacedName, time.Time]
}

func (p *DiagnosticsPool) ensureInit() {
	p.initOnce.Do(func() {
		qSize := p.QueueSize
		if qSize <= 0 {
			qSize = defaultDiagnosticsPoolQueueSize
		}
		p.queue = make(chan diagnosticsWorkItem, qSize)
		p.inFlight = make(map[types.NamespacedName]struct{})
		p.lastSampled = newBoundedLRU[types.NamespacedName, time.Time](maxDiagnosticsLastSampledEntries)
	})
}

// NeedLeaderElection keeps diagnostics workers active only on the elected leader.
func (*DiagnosticsPool) NeedLeaderElection() bool {
	return true
}

// Start runs the bounded diagnostics worker pool until ctx is canceled.
func (p *DiagnosticsPool) Start(ctx context.Context) error {
	p.ensureInit()
	workers := p.Workers
	if workers <= 0 {
		workers = defaultDiagnosticsPoolWorkers
	}
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case item := <-p.queue:
					p.processItem(ctx, item)
				}
			}
		}()
	}
	<-ctx.Done()
	wg.Wait()
	return nil
}

// Forget removes cached sampling timestamps when a DevBox stops or is deleted.
func (p *DiagnosticsPool) Forget(key types.NamespacedName) {
	if p == nil {
		return
	}
	p.ensureInit()
	p.lastSampled.Delete(key)
}

// ScheduleIfDue enqueues an asynchronous diagnostics probe when interval has
// elapsed since the last sample and returns the duration until the next check.
// It never blocks the reconcile loop.
func (p *DiagnosticsPool) ScheduleIfDue(
	box *devpilotv1alpha1.DevBox,
	pod *corev1.Pod,
	interval time.Duration,
	now time.Time,
) time.Duration {
	if p == nil || interval <= 0 || p.Checker == nil || box == nil || box.Status.Phase != devpilotv1alpha1.PhaseRunning {
		return 0
	}
	if pod == nil || !isOwnedByDevBox(pod, box) || pod.Status.Phase != corev1.PodRunning || !pod.DeletionTimestamp.IsZero() {
		return 0
	}
	p.ensureInit()
	key := client.ObjectKeyFromObject(box)

	p.mu.Lock()
	last, hasLast := p.lastSampled.Get(key)
	if !hasLast && box.Status.Diagnostics != nil && box.Status.Diagnostics.SampledAt != nil {
		last = box.Status.Diagnostics.SampledAt.Time
		hasLast = true
	}
	if hasLast {
		if elapsed := now.Sub(last); elapsed >= 0 && elapsed < interval {
			p.mu.Unlock()
			return interval - elapsed
		}
	}
	if _, busy := p.inFlight[key]; busy {
		p.mu.Unlock()
		return interval
	}
	item := diagnosticsWorkItem{key: key, uid: box.UID, pod: pod.DeepCopy()}
	select {
	case p.queue <- item:
		p.inFlight[key] = struct{}{}
	default:
		// Queue saturated; retry on next interval rather than blocking reconcile.
	}
	p.mu.Unlock()
	return interval
}

func (p *DiagnosticsPool) processItem(ctx context.Context, item diagnosticsWorkItem) {
	p.ensureInit()
	forget := false
	defer func() {
		p.mu.Lock()
		delete(p.inFlight, item.key)
		p.mu.Unlock()
		if forget {
			p.lastSampled.Delete(item.key)
		} else {
			p.lastSampled.Set(item.key, timeNow())
		}
	}()
	if p.Checker == nil || p.Client == nil {
		return
	}
	st, err := p.Checker.CheckDiagnostics(ctx, item.pod)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("Failed to sample DevBox runtime diagnostics",
			"devbox", item.key.Name, "pod", item.pod.Name, "err", err.Error())
		return
	}
	box := &devpilotv1alpha1.DevBox{}
	if err := p.Client.Get(ctx, item.key, box); err != nil {
		if isNotFound(err) {
			forget = true
		}
		return
	}
	if box.Status.Phase != devpilotv1alpha1.PhaseRunning || !box.DeletionTimestamp.IsZero() {
		forget = true
		return
	}
	if item.uid != "" && box.UID != item.uid {
		forget = true
		return
	}
	if item.pod != nil && item.pod.UID != "" {
		curPod := &corev1.Pod{}
		if err := p.Client.Get(ctx, client.ObjectKeyFromObject(item.pod), curPod); err != nil ||
			curPod.UID != item.pod.UID || !curPod.DeletionTimestamp.IsZero() {
			forget = true
			return
		}
	}
	if !diagnosticsMateriallyChanged(box.Status.Diagnostics, st) {
		return
	}
	before := box.DeepCopy()
	applyRuntimeDiagnosticsWithRecorder(box, st, timeNow(), p.Recorder)
	if err := p.Client.Status().Patch(ctx, box, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		if isNotFound(err) {
			forget = true
			return
		}
		if isConflict(err) {
			forget = true
			logf.FromContext(ctx).V(1).Info("Skipped diagnostics status patch due to optimistic lock conflict",
				"devbox", item.key.Name)
			return
		}
		logf.FromContext(ctx).V(1).Info("Failed to patch DevBox diagnostics status",
			"devbox", item.key.Name, "err", err.Error())
		return
	}
	if p.OnStatusPatched != nil {
		p.OnStatusPatched(box)
	}
}

// clearPerPodDiagnostics clears container-scoped runtime diagnostics (OOM
// counters, live accelerator activity, and sample timestamp) when a Pod stops
// or is replaced, while retaining root-disk utilization across stops.
func clearPerPodDiagnostics(box *devpilotv1alpha1.DevBox) {
	if box == nil {
		return
	}
	removeCondition(&box.Status.Conditions, ConditionOOMKilled)
	if d := box.Status.Diagnostics; d != nil {
		d.OOMKills = 0
		d.LastOOMAt = nil
		d.GPUActive = false
		d.SampledAt = nil
	}
}

// clearAllDiskDiagnostics clears all runtime diagnostics and disk/OOM warning
// conditions when the persistent root disk is reset, restored, or rebased.
func clearAllDiskDiagnostics(box *devpilotv1alpha1.DevBox) {
	if box == nil {
		return
	}
	box.Status.Diagnostics = nil
	removeCondition(&box.Status.Conditions, ConditionOOMKilled)
	removeCondition(&box.Status.Conditions, ConditionDiskPressure)
	removeCondition(&box.Status.Conditions, ConditionRootDiskReadOnly)
}

// diagnosticsMateriallyChanged reports whether st differs enough from prev to
// warrant an etcd status PATCH. Suppressing timestamp-only refreshes avoids
// thousands of steady-state writes per minute across idle DevBoxes.
func diagnosticsMateriallyChanged(prev *devpilotv1alpha1.DevBoxDiagnostics, st initroot.RuntimeState) bool {
	if prev == nil {
		return true
	}
	if clampDiskPercent(st.RootDiskPercent) != prev.RootDiskPercent {
		return true
	}
	if max(st.OOMKills, 0) != prev.OOMKills {
		return true
	}
	if st.GPUActive != prev.GPUActive {
		return true
	}
	if st.RootDiskReadOnly != prev.RootDiskReadOnly {
		return true
	}
	newTotal := clampUint64ToInt64(st.RootDiskTotal)
	if newTotal != prev.RootDiskTotalBytes {
		return true
	}
	if !st.LastOOMAt.IsZero() && (prev.LastOOMAt == nil || !prev.LastOOMAt.Time.Truncate(time.Second).Equal(st.LastOOMAt.UTC().Truncate(time.Second))) {
		return true
	}
	newUsed := clampUint64ToInt64(st.RootDiskUsed)
	delta := newUsed - prev.RootDiskUsedBytes
	if delta < 0 {
		delta = -delta
	}
	threshold := max(minDiagnosticsBytesDelta, max(newTotal, prev.RootDiskTotalBytes)/100)
	return delta >= threshold
}

// ApplyIdleCheckDiagnostics projects runtime diagnostics returned by
// `devbox-init --check-idle` onto box.Status.Diagnostics and updates
// DiskPressure/RootDiskReadOnly/OOMKilled conditions and transition Warning Events.
func (r *DevBoxReconciler) ApplyIdleCheckDiagnostics(box *devpilotv1alpha1.DevBox, res initroot.IdleCheckResult, now time.Time) {
	if r == nil || box == nil {
		return
	}
	prev := snapshotPreviousDiagnostics(box)
	oomKills := max(res.OOMKills, 0)

	diag := &devpilotv1alpha1.DevBoxDiagnostics{
		RootDiskPercent:  clampDiskPercent(res.RootDiskPercent),
		RootDiskReadOnly: res.RootDiskReadOnly,
		OOMKills:         oomKills,
		GPUActive:        res.GPUActive,
		SampledAt:        new(metav1.NewTime(now.UTC())),
	}
	if prev.diag != nil {
		diag.RootDiskUsedBytes = prev.diag.RootDiskUsedBytes
		diag.RootDiskTotalBytes = prev.diag.RootDiskTotalBytes
		if oomKills > 0 && prev.diag.LastOOMAt != nil {
			diag.LastOOMAt = prev.diag.LastOOMAt.DeepCopy()
		}
	}
	if oomKills > prev.oomKills {
		diag.LastOOMAt = new(metav1.NewTime(now.UTC()))
	}
	box.Status.Diagnostics = diag
	r.syncDiagnosticConditionsAndEvents(box, prev)
}

// ReconcileDiagnostics periodically samples in-container runtime diagnostics
// for a running DevBox when interval > 0 and updates box.Status.Diagnostics,
// DiskPressure/OOMKilled conditions, and transition Warning Events. It returns
// the duration until the next sample should be taken, or 0 when disabled or
// inapplicable.
func (r *DevBoxReconciler) ReconcileDiagnostics(
	ctx context.Context,
	box *devpilotv1alpha1.DevBox,
	pod *corev1.Pod,
	checker DiagnosticsChecker,
	interval time.Duration,
	now time.Time,
) (time.Duration, error) {
	if r == nil || interval <= 0 || checker == nil || box == nil || box.Status.Phase != devpilotv1alpha1.PhaseRunning {
		return 0, nil
	}
	if pod == nil || !isOwnedByDevBox(pod, box) || pod.Status.Phase != corev1.PodRunning || !pod.DeletionTimestamp.IsZero() {
		return 0, nil
	}
	if box.Status.Diagnostics != nil && box.Status.Diagnostics.SampledAt != nil {
		elapsed := now.Sub(box.Status.Diagnostics.SampledAt.Time)
		if elapsed >= 0 && elapsed < interval {
			return interval - elapsed, nil
		}
	}

	st, err := checker.CheckDiagnostics(ctx, pod)
	if err != nil {
		logf.FromContext(ctx).V(1).Info("Failed to sample DevBox runtime diagnostics",
			"devbox", box.Name, "pod", pod.Name, "err", err.Error())
		return interval, nil
	}
	r.applyRuntimeDiagnostics(box, st, now)
	return interval, nil
}

func (r *DevBoxReconciler) applyRuntimeDiagnostics(box *devpilotv1alpha1.DevBox, st initroot.RuntimeState, now time.Time) {
	applyRuntimeDiagnosticsWithRecorder(box, st, now, r.Recorder)
}

func applyRuntimeDiagnosticsWithRecorder(
	box *devpilotv1alpha1.DevBox, st initroot.RuntimeState, now time.Time, rec events.EventRecorder,
) {
	prev := snapshotPreviousDiagnostics(box)
	oomKills := max(st.OOMKills, 0)

	var lastOOMAt *metav1.Time
	switch {
	case !st.LastOOMAt.IsZero():
		lastOOMAt = new(metav1.NewTime(st.LastOOMAt.UTC()))
	case oomKills > prev.oomKills:
		lastOOMAt = new(metav1.NewTime(now.UTC()))
	case oomKills > 0 && prev.diag != nil && prev.diag.LastOOMAt != nil:
		lastOOMAt = prev.diag.LastOOMAt.DeepCopy()
	}

	box.Status.Diagnostics = &devpilotv1alpha1.DevBoxDiagnostics{
		RootDiskPercent:    clampDiskPercent(st.RootDiskPercent),
		RootDiskUsedBytes:  clampUint64ToInt64(st.RootDiskUsed),
		RootDiskTotalBytes: clampUint64ToInt64(st.RootDiskTotal),
		RootDiskReadOnly:   st.RootDiskReadOnly,
		OOMKills:           oomKills,
		LastOOMAt:          lastOOMAt,
		GPUActive:          st.GPUActive,
		SampledAt:          new(metav1.NewTime(now.UTC())),
	}
	syncDiagnosticConditionsWithRecorder(box, prev, rec)
}

func (r *DevBoxReconciler) syncDiagnosticConditionsAndEvents(
	box *devpilotv1alpha1.DevBox,
	prev previousDiagnosticsSnapshot,
) {
	syncDiagnosticConditionsWithRecorder(box, prev, r.Recorder)
}

func syncDiagnosticConditionsWithRecorder(
	box *devpilotv1alpha1.DevBox,
	prev previousDiagnosticsSnapshot,
	rec events.EventRecorder,
) {
	diag := box.Status.Diagnostics
	if diag == nil {
		return
	}
	emitWarning := func(reason, message string) {
		if rec != nil {
			rec.Eventf(box, nil, corev1.EventTypeWarning, reason, reason, message)
		}
	}

	if diag.RootDiskPercent >= diskPressureThresholdPercent {
		var message string
		if diag.RootDiskTotalBytes > 0 {
			message = fmt.Sprintf("Persistent root disk is %d%% full (%d / %d bytes); free space or expand spec.rootDisk.size",
				diag.RootDiskPercent, diag.RootDiskUsedBytes, diag.RootDiskTotalBytes)
		} else {
			message = fmt.Sprintf("Persistent root disk is %d%% full; free space or expand spec.rootDisk.size",
				diag.RootDiskPercent)
		}
		upsertCondition(&box.Status.Conditions, ConditionDiskPressure, metav1ConditionTrue, reasonDiskPressure, message, box.Generation)
		if !prev.diskPressure {
			emitWarning("DiskPressure", message)
		}
	} else {
		removeCondition(&box.Status.Conditions, ConditionDiskPressure)
	}

	if diag.RootDiskReadOnly {
		message := "Persistent root disk is mounted read-only; writes will fail until the DevBox is restarted or underlying storage recovers"
		upsertCondition(&box.Status.Conditions, ConditionRootDiskReadOnly, metav1ConditionTrue, reasonRootDiskReadOnly, message, box.Generation)
		if !prev.rootDiskReadOnly {
			emitWarning(reasonRootDiskReadOnly, message)
		}
	} else {
		removeCondition(&box.Status.Conditions, ConditionRootDiskReadOnly)
	}

	if diag.OOMKills > 0 {
		message := fmt.Sprintf("Kernel OOM killer terminated %d process(es) inside the DevBox container; increase spec.resources memory limit",
			diag.OOMKills)
		upsertCondition(&box.Status.Conditions, ConditionOOMKilled, metav1ConditionTrue, reasonOOMKilled, message, box.Generation)
		if diag.OOMKills > prev.oomKills || !prev.oomCond {
			emitWarning(reasonOOMKilled, message)
		}
	} else {
		removeCondition(&box.Status.Conditions, ConditionOOMKilled)
	}
}

type previousDiagnosticsSnapshot struct {
	diskPressure     bool
	rootDiskReadOnly bool
	oomCond          bool
	oomKills         int64
	diag             *devpilotv1alpha1.DevBoxDiagnostics
}

func snapshotPreviousDiagnostics(box *devpilotv1alpha1.DevBox) previousDiagnosticsSnapshot {
	var snap previousDiagnosticsSnapshot
	if cond := conditionOf(box, ConditionDiskPressure); cond != nil && cond.Status == metav1.ConditionTrue {
		snap.diskPressure = true
	}
	if cond := conditionOf(box, ConditionRootDiskReadOnly); cond != nil && cond.Status == metav1.ConditionTrue {
		snap.rootDiskReadOnly = true
	}
	if cond := conditionOf(box, ConditionOOMKilled); cond != nil && cond.Status == metav1.ConditionTrue {
		snap.oomCond = true
	}
	if box.Status.Diagnostics != nil {
		snap.diag = box.Status.Diagnostics
		snap.oomKills = snap.diag.OOMKills
	}
	return snap
}

func clampDiskPercent(pct int) int32 {
	return int32(min(max(pct, 0), 100))
}

func clampUint64ToInt64(v uint64) int64 {
	return int64(min(v, math.MaxInt64))
}
