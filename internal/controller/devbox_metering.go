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
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

type meteringCloseDelta struct {
	reason  devpilotv1alpha1.SegmentEndReason
	seconds int64
	dropped int
}

type meteringDeltaCollector struct {
	deltas []meteringCloseDelta
}

type meteringCollectorCtxKey struct{}

func withMeteringCollector(ctx context.Context) (context.Context, *meteringDeltaCollector) {
	c := &meteringDeltaCollector{}
	return context.WithValue(ctx, meteringCollectorCtxKey{}, c), c
}

func meteringCollectorFromContext(ctx context.Context) *meteringDeltaCollector {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(meteringCollectorCtxKey{}).(*meteringDeltaCollector)
	return c
}

func (c *meteringDeltaCollector) record(delta meteringCloseDelta) {
	if c == nil || (delta.seconds <= 0 && delta.dropped <= 0) {
		return
	}
	c.deltas = append(c.deltas, delta)
}

func (c *meteringDeltaCollector) flush(namespace string) {
	if c == nil || len(c.deltas) == 0 {
		return
	}
	for _, d := range c.deltas {
		if d.seconds > 0 {
			RecordMeteringUsage(namespace, d.reason, d.seconds)
		}
		if d.dropped > 0 {
			RecordMeteringDropped(namespace, d.dropped)
		}
	}
	c.deltas = nil
}

func isPodLiveRunning(pod *corev1.Pod) bool {
	return pod != nil && pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp.IsZero()
}

const (
	// maxUsageSegments is the upper bound for the deprecated status.segments
	// mirror when --metering-legacy-segments-max is enabled during migration.
	maxUsageSegments = 32

	// defaultPendingSegmentsMax bounds the status.pendingSegments outbox so a
	// prolonged external sink outage cannot bloat etcd objects.
	defaultPendingSegmentsMax = 8

	// maxPendingSegmentsCap matches the CRD OpenAPI MaxItems=16 validation on
	// status.pendingSegments.
	maxPendingSegmentsCap = 16
)

// settleMeteringWithPod keeps metering status in step with the phase: a running
// devbox has exactly one activeSegment, and a devbox that stops or fails closes
// it (unless a live workload Pod is still Running).
func (r *DevBoxReconciler) settleMeteringWithPod(
	ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod, now time.Time,
) {
	legacyMax := r.Config.EffectiveMeteringLegacySegmentsMax()
	migrateLegacySegments(box, legacyMax)

	ensureRunningSegment := func() {
		curRes := r.segmentResourcesWithPod(ctx, box, pod)
		curNode := box.Status.NodeName
		if curNode == "" && pod != nil {
			curNode = pod.Spec.NodeName
		}
		seg := openUsageSegment(box)
		if seg == nil {
			if box.Status.NodeName == "" && curNode != "" {
				box.Status.NodeName = curNode
			}
			openSegmentWithLegacy(box, now, curRes, legacyMax)
			return
		}
		// Rotate the active segment when an in-place resize or pod replacement
		// changes the effective allocated resources or node so billing and
		// resource metrics never stay pinned to the pre-resize shape.
		resChanged := !equality.Semantic.DeepEqual(seg.Resources, curRes)
		nodeChanged := curNode != "" && seg.NodeName != "" && seg.NodeName != curNode
		if resChanged || nodeChanged {
			r.closeMeteringSegment(ctx, box, now, devpilotv1alpha1.EndReasonUserStopped)
			if curNode != "" {
				box.Status.NodeName = curNode
			}
			openSegmentWithLegacy(box, now, curRes, legacyMax)
		}
	}

	switch box.Status.Phase {
	case devpilotv1alpha1.PhaseRunning:
		ensureRunningSegment()
	case devpilotv1alpha1.PhaseStopped:
		reason := devpilotv1alpha1.EndReasonUserStopped
		switch box.Status.StopReason {
		case devpilotv1alpha1.StopReasonPreempted:
			reason = devpilotv1alpha1.EndReasonPreempted
		case devpilotv1alpha1.StopReasonIdleTimeout:
			reason = devpilotv1alpha1.EndReasonIdleTimeout
		case devpilotv1alpha1.StopReasonMaxRunDuration:
			reason = devpilotv1alpha1.EndReasonMaxRunDuration
		case devpilotv1alpha1.StopReasonScheduled:
			reason = devpilotv1alpha1.EndReasonScheduled
		}
		r.closeMeteringSegment(ctx, box, now, reason)
	case devpilotv1alpha1.PhaseFailed:
		// Never close metering while a workload Pod is still Running (for
		// example when a live spec update failed validation without stopping
		// the running container).
		if isPodLiveRunning(pod) {
			ensureRunningSegment()
			return
		}
		r.closeMeteringSegment(ctx, box, now, devpilotv1alpha1.EndReasonNodeFailure)
	case devpilotv1alpha1.PhasePending, devpilotv1alpha1.PhaseStarting, devpilotv1alpha1.PhaseStopping:
	}
}

// closeMeteringSegment closes the active usage segment using the reconciler's
// configured outbox and legacy mirror settings. Metric counters are deferred
// into ctx's meteringDeltaCollector (if present) so they are only recorded once
// the status patch succeeds.
func (r *DevBoxReconciler) closeMeteringSegment(
	ctx context.Context, box *devpilotv1alpha1.DevBox, now time.Time, reason devpilotv1alpha1.SegmentEndReason,
) {
	enqueuePending := r.MeteringDispatcher != nil && r.MeteringDispatcher.Enabled()
	delta := closeSegmentWithOptions(
		box,
		now,
		reason,
		enqueuePending,
		r.Config.EffectiveMeteringPendingMax(),
		r.Config.EffectiveMeteringLegacySegmentsMax(),
	)
	if c := meteringCollectorFromContext(ctx); c != nil {
		c.record(delta)
		return
	}
	if delta.seconds > 0 {
		RecordMeteringUsage(box.Namespace, delta.reason, delta.seconds)
	}
	if delta.dropped > 0 {
		RecordMeteringDropped(box.Namespace, delta.dropped)
	}
}

// migrateLegacySegments upgrades DevBox objects populated by older controller
// versions that stored history in status.segments. It preserves active runs,
// keeps lastSegmentID and totalUsageSeconds strictly monotonic, and clears
// deprecated status.segments / archivedUsageSeconds once legacyMax == 0.
func migrateLegacySegments(box *devpilotv1alpha1.DevBox, legacyMax int) {
	if box == nil {
		return
	}
	if id := highestSegmentID(box); id > box.Status.LastSegmentID {
		box.Status.LastSegmentID = id
	}

	// Promote any open legacy segment to activeSegment.
	if box.Status.ActiveSegment == nil {
		for i := len(box.Status.Segments) - 1; i >= 0; i-- {
			if box.Status.Segments[i].EndTime == nil {
				box.Status.ActiveSegment = box.Status.Segments[i].DeepCopy()
				break
			}
		}
	}

	// Ensure totalUsageSeconds is at least archivedUsageSeconds + closed legacy segments.
	if legacyTotal := legacyTotalUsageSeconds(box); legacyTotal > box.Status.TotalUsageSeconds {
		box.Status.TotalUsageSeconds = legacyTotal
	}

	if legacyMax <= 0 {
		if len(box.Status.Segments) > 0 {
			box.Status.Segments = nil
		}
		if box.Status.ArchivedUsageSeconds > 0 {
			box.Status.ArchivedUsageSeconds = 0
		}
		return
	}
	trimLegacySegments(box, legacyMax)
}

func legacyTotalUsageSeconds(box *devpilotv1alpha1.DevBox) int64 {
	total := box.Status.ArchivedUsageSeconds
	for _, segment := range box.Status.Segments {
		if segment.EndTime == nil || segment.DurationSeconds <= 0 {
			continue
		}
		total += segment.DurationSeconds
	}
	return total
}

// totalUsageSeconds returns the monotonic cumulative closed usage seconds.
func totalUsageSeconds(box *devpilotv1alpha1.DevBox) int64 {
	if legacy := legacyTotalUsageSeconds(box); legacy > box.Status.TotalUsageSeconds {
		return legacy
	}
	return box.Status.TotalUsageSeconds
}

// segmentResources snapshots what the running pod was actually allocated. The
// pod is read rather than the spec because an instance-type webhook fills the
// resources in at admission and leaves spec.resources empty; the spec is the
// fallback when the pod cannot be read.
func (r *DevBoxReconciler) segmentResourcesWithPod(
	ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod,
) corev1.ResourceList {
	if pod == nil {
		if live, err := r.currentPod(ctx, box); err == nil {
			pod = live
		}
	}
	if pod != nil {
		for _, c := range pod.Spec.Containers {
			if c.Name != MainContainerName {
				continue
			}
			if res := effectiveSegmentResources(c.Resources); res != nil {
				return res
			}
		}
	}
	return effectiveSegmentResources(containerResourcesWithConfig(r.Config, box))
}

// effectiveSegmentResources returns a snapshot of the container resource limits
// (falling back to requests) active when a metering segment opens.
func effectiveSegmentResources(res corev1.ResourceRequirements) corev1.ResourceList {
	if len(res.Limits) > 0 {
		return res.Limits.DeepCopy()
	}
	if len(res.Requests) > 0 {
		return res.Requests.DeepCopy()
	}
	return nil
}

// openSegment starts a metering interval unless one is already open. A segment
// left open by a controller that died mid-reconcile is adopted rather than
// duplicated, so a restart cannot double count an interval.
func openSegment(box *devpilotv1alpha1.DevBox, now time.Time, resources corev1.ResourceList) {
	openSegmentWithLegacy(box, now, resources, 0)
}

func openSegmentWithLegacy(
	box *devpilotv1alpha1.DevBox, now time.Time, resources corev1.ResourceList, legacyMax int,
) {
	if current := openUsageSegment(box); current != nil {
		if box.Status.ActiveSegment == nil {
			box.Status.ActiveSegment = current.DeepCopy()
		}
		return
	}
	id := nextSegmentID(box)
	segment := devpilotv1alpha1.UsageSegment{
		ID:        id,
		NodeName:  box.Status.NodeName,
		StartTime: metav1.NewTime(now.UTC()),
		Resources: resources,
	}
	box.Status.ActiveSegment = segment.DeepCopy()
	box.Status.LastSegmentID = id

	if legacyMax > 0 {
		box.Status.Segments = append(box.Status.Segments, segment)
		trimLegacySegments(box, legacyMax)
	}
}

// closeSegment stamps the open segment with its end time, duration and reason.
// A devbox that never ran has nothing to close, and closing twice is a no-op.
func closeSegment(box *devpilotv1alpha1.DevBox, now time.Time, reason devpilotv1alpha1.SegmentEndReason) {
	closeSegmentWithOptions(box, now, reason, false, defaultPendingSegmentsMax, 0)
}

func closeSegmentWithOptions(
	box *devpilotv1alpha1.DevBox,
	now time.Time,
	reason devpilotv1alpha1.SegmentEndReason,
	enqueuePending bool,
	pendingMax int,
	legacyMax int,
) meteringCloseDelta {
	current := openUsageSegment(box)
	if current == nil {
		return meteringCloseDelta{}
	}
	closed := *current.DeepCopy()
	end := now.UTC()
	// The clock is reported, not trusted: a clock that stepped backwards must
	// not produce a negative usage duration.
	seconds := end.Sub(closed.StartTime.Time).Seconds()
	if seconds < 0 {
		seconds = 0
	}
	closed.EndTime = new(metav1.NewTime(end))
	closed.DurationSeconds = int64(seconds)
	closed.EndReason = reason

	delta := meteringCloseDelta{reason: reason}
	if closed.ID > box.Status.LastSegmentID {
		box.Status.LastSegmentID = closed.ID
	}
	if closed.DurationSeconds > 0 {
		box.Status.TotalUsageSeconds += closed.DurationSeconds
		delta.seconds = closed.DurationSeconds
	}
	box.Status.ActiveSegment = nil

	if enqueuePending {
		delta.dropped = appendPendingSegment(box, closed, pendingMax)
	}

	if legacyMax > 0 {
		upsertLegacySegment(box, closed)
		trimLegacySegments(box, legacyMax)
	} else if len(box.Status.Segments) > 0 || box.Status.ArchivedUsageSeconds > 0 {
		box.Status.Segments = nil
		box.Status.ArchivedUsageSeconds = 0
	}
	return delta
}

func appendPendingSegment(box *devpilotv1alpha1.DevBox, closed devpilotv1alpha1.UsageSegment, pendingMax int) int {
	if pendingMax <= 0 {
		pendingMax = defaultPendingSegmentsMax
	}
	if pendingMax > maxPendingSegmentsCap {
		pendingMax = maxPendingSegmentsCap
	}
	for _, existing := range box.Status.PendingSegments {
		if existing.ID == closed.ID {
			return 0
		}
	}
	box.Status.PendingSegments = append(box.Status.PendingSegments, closed)
	if over := len(box.Status.PendingSegments) - pendingMax; over > 0 {
		box.Status.PendingSegments = append([]devpilotv1alpha1.UsageSegment(nil), box.Status.PendingSegments[over:]...)
		return over
	}
	return 0
}

func upsertLegacySegment(box *devpilotv1alpha1.DevBox, closed devpilotv1alpha1.UsageSegment) {
	for i := len(box.Status.Segments) - 1; i >= 0; i-- {
		if box.Status.Segments[i].ID == closed.ID {
			box.Status.Segments[i] = closed
			return
		}
	}
	box.Status.Segments = append(box.Status.Segments, closed)
}

// openUsageSegment returns the segment still running, or nil.
func openUsageSegment(box *devpilotv1alpha1.DevBox) *devpilotv1alpha1.UsageSegment {
	if box == nil {
		return nil
	}
	if box.Status.ActiveSegment != nil && box.Status.ActiveSegment.EndTime == nil {
		return box.Status.ActiveSegment
	}
	for i := len(box.Status.Segments) - 1; i >= 0; i-- {
		if box.Status.Segments[i].EndTime == nil {
			return &box.Status.Segments[i]
		}
	}
	return nil
}

func highestSegmentID(box *devpilotv1alpha1.DevBox) int64 {
	highest := box.Status.LastSegmentID
	if box.Status.ActiveSegment != nil && box.Status.ActiveSegment.ID > highest {
		highest = box.Status.ActiveSegment.ID
	}
	for _, segment := range box.Status.PendingSegments {
		if segment.ID > highest {
			highest = segment.ID
		}
	}
	for _, segment := range box.Status.Segments {
		if segment.ID > highest {
			highest = segment.ID
		}
	}
	return highest
}

// nextSegmentID continues the sequence, which is what makes an out-of-order
// status patch detectable downstream.
func nextSegmentID(box *devpilotv1alpha1.DevBox) int64 {
	return highestSegmentID(box) + 1
}

// trimLegacySegments drops the oldest closed segments once the deprecated
// status.segments mirror exceeds legacyMax, folding their durations into
// status.archivedUsageSeconds. An open segment is never dropped.
func trimLegacySegments(box *devpilotv1alpha1.DevBox, legacyMax int) {
	if legacyMax <= 0 {
		return
	}
	over := len(box.Status.Segments) - legacyMax
	for ; over > 0; over-- {
		if box.Status.Segments[0].EndTime == nil {
			return
		}
		if box.Status.Segments[0].DurationSeconds > 0 {
			box.Status.ArchivedUsageSeconds += box.Status.Segments[0].DurationSeconds
		}
		box.Status.Segments = box.Status.Segments[1:]
	}
}
