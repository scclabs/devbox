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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

const (
	// ConditionDiskPressure indicates the persistent root disk utilization has
	// crossed the high-watermark warning threshold.
	ConditionDiskPressure = devpilotv1alpha1.ConditionDiskPressure
	// ConditionOOMKilled indicates the kernel OOM killer terminated one or more
	// processes inside the DevBox container.
	ConditionOOMKilled = devpilotv1alpha1.ConditionOOMKilled

	defaultDiagnosticsTimeout          = 10 * time.Second
	diskPressureThresholdPercent int32 = 90
	reasonDiskPressure                 = "RootDiskHighUsage"
	reasonOOMKilled                    = "OOMKilled"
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
	Config  *rest.Config
	Timeout time.Duration

	clients execClientCache
}

func diagnosticsCommand(pod *corev1.Pod) []string {
	return []string{devboxExecBinary(pod), "--diagnostics"}
}

// CheckDiagnostics executes `devbox-init --diagnostics` inside pod and decodes
// its JSON RuntimeState output.
func (c *PodDiagnosticsChecker) CheckDiagnostics(ctx context.Context, pod *corev1.Pod) (initroot.RuntimeState, error) {
	if c == nil || c.Config == nil {
		return initroot.RuntimeState{}, errors.New("no rest config for diagnostics exec")
	}
	if pod == nil || pod.Labels[LabelManagedBy] != ValueManagedBy || pod.Labels[LabelDevBoxName] == "" {
		return initroot.RuntimeState{}, fmt.Errorf("%w: refusing to exec diagnostics on unmanaged pod", errResourceNotOwned)
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultDiagnosticsTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	argv := diagnosticsCommand(pod)
	exec, err := c.clients.executor(c.Config, pod, argv, false)
	if err != nil {
		return initroot.RuntimeState{}, fmt.Errorf("open diagnostics exec: %w", err)
	}
	var stdout, stderr outputBuffer
	if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		return initroot.RuntimeState{}, fmt.Errorf("diagnostics exec on pod %s: %w: %s", pod.Name, err, stderr.String())
	}
	var st initroot.RuntimeState
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &st); err != nil {
		return initroot.RuntimeState{}, fmt.Errorf("parse diagnostics output %q: %w", stdout.String(), err)
	}
	return st, nil
}

// ApplyIdleCheckDiagnostics projects runtime diagnostics returned by
// `devbox-init --check-idle` onto box.Status.Diagnostics and updates
// DiskPressure/OOMKilled conditions and transition Warning Events.
func (r *DevBoxReconciler) ApplyIdleCheckDiagnostics(box *devpilotv1alpha1.DevBox, res initroot.IdleCheckResult, now time.Time) {
	if r == nil || box == nil {
		return
	}
	prevDiskPressure, prevOOMCond, prevOOMKills, prevDiag := snapshotPreviousDiagnostics(box)
	oomKills := max(res.OOMKills, 0)

	diag := &devpilotv1alpha1.DevBoxDiagnostics{
		RootDiskPercent: clampDiskPercent(res.RootDiskPercent),
		OOMKills:        oomKills,
		GPUActive:       res.GPUActive,
		SampledAt:       new(metav1.NewTime(now.UTC())),
	}
	if prevDiag != nil {
		diag.RootDiskUsedBytes = prevDiag.RootDiskUsedBytes
		diag.RootDiskTotalBytes = prevDiag.RootDiskTotalBytes
		if oomKills > 0 && prevDiag.LastOOMAt != nil {
			diag.LastOOMAt = prevDiag.LastOOMAt.DeepCopy()
		}
	}
	if oomKills > prevOOMKills {
		diag.LastOOMAt = new(metav1.NewTime(now.UTC()))
	}
	box.Status.Diagnostics = diag
	r.syncDiagnosticConditionsAndEvents(box, prevDiskPressure, prevOOMCond, prevOOMKills)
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
	prevDiskPressure, prevOOMCond, prevOOMKills, prevDiag := snapshotPreviousDiagnostics(box)
	oomKills := max(st.OOMKills, 0)

	var lastOOMAt *metav1.Time
	switch {
	case !st.LastOOMAt.IsZero():
		lastOOMAt = new(metav1.NewTime(st.LastOOMAt.UTC()))
	case oomKills > prevOOMKills:
		lastOOMAt = new(metav1.NewTime(now.UTC()))
	case oomKills > 0 && prevDiag != nil && prevDiag.LastOOMAt != nil:
		lastOOMAt = prevDiag.LastOOMAt.DeepCopy()
	}

	box.Status.Diagnostics = &devpilotv1alpha1.DevBoxDiagnostics{
		RootDiskPercent:    clampDiskPercent(st.RootDiskPercent),
		RootDiskUsedBytes:  clampUint64ToInt64(st.RootDiskUsed),
		RootDiskTotalBytes: clampUint64ToInt64(st.RootDiskTotal),
		OOMKills:           oomKills,
		LastOOMAt:          lastOOMAt,
		GPUActive:          st.GPUActive,
		SampledAt:          new(metav1.NewTime(now.UTC())),
	}
	r.syncDiagnosticConditionsAndEvents(box, prevDiskPressure, prevOOMCond, prevOOMKills)
}

func (r *DevBoxReconciler) syncDiagnosticConditionsAndEvents(
	box *devpilotv1alpha1.DevBox,
	prevDiskPressure, prevOOMCond bool,
	prevOOMKills int64,
) {
	diag := box.Status.Diagnostics
	if diag == nil {
		return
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
		r.setCondition(box, ConditionDiskPressure, metav1ConditionTrue, reasonDiskPressure, message)
		if !prevDiskPressure {
			r.eventf(box, corev1.EventTypeWarning, "DiskPressure", message)
		}
	} else {
		r.clearCondition(box, ConditionDiskPressure)
	}

	if diag.OOMKills > 0 {
		message := fmt.Sprintf("Kernel OOM killer terminated %d process(es) inside the DevBox container; increase spec.resources memory limit",
			diag.OOMKills)
		r.setCondition(box, ConditionOOMKilled, metav1ConditionTrue, reasonOOMKilled, message)
		if diag.OOMKills > prevOOMKills || !prevOOMCond {
			r.eventf(box, corev1.EventTypeWarning, reasonOOMKilled, message)
		}
	} else {
		r.clearCondition(box, ConditionOOMKilled)
	}
}

func snapshotPreviousDiagnostics(box *devpilotv1alpha1.DevBox) (prevDiskPressure, prevOOMCond bool, prevOOMKills int64, prevDiag *devpilotv1alpha1.DevBoxDiagnostics) {
	if cond := conditionOf(box, ConditionDiskPressure); cond != nil && cond.Status == metav1.ConditionTrue {
		prevDiskPressure = true
	}
	if cond := conditionOf(box, ConditionOOMKilled); cond != nil && cond.Status == metav1.ConditionTrue {
		prevOOMCond = true
	}
	if box.Status.Diagnostics != nil {
		prevDiag = box.Status.Diagnostics
		prevOOMKills = prevDiag.OOMKills
	}
	return prevDiskPressure, prevOOMCond, prevOOMKills, prevDiag
}

func clampDiskPercent(pct int) int32 {
	return int32(min(max(pct, 0), 100))
}

func clampUint64ToInt64(v uint64) int64 {
	return int64(min(v, math.MaxInt64))
}
