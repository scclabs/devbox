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
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// AnnotationLastActive is the heartbeat a console or the platform refreshes
	// while somebody works on the devbox. It is an RFC 3339 timestamp; a
	// devbox whose heartbeat is older than the effective idle shutdown window
	// is shut down.
	AnnotationLastActive = devpilotv1alpha1.AnnotationLastActive

	// AnnotationLastScheduleTrigger records the RFC 3339 UTC timestamp of the
	// most recent recurring cron schedule tick executed by the controller so
	// manual start/stop overrides hold until the next scheduled tick.
	AnnotationLastScheduleTrigger = "devbox.scclabs.dev/last-schedule-trigger"

	// DeletionProtectionFinalizer prevents garbage collection of a DevBox whose
	// spec.lifecycle.deletionProtection is true, even when admission webhooks
	// are disabled. It is removed only after deletionProtection is set to false.
	DeletionProtectionFinalizer = "devbox.scclabs.dev/deletion-protection"

	// LabelExpireAt marks a root disk that has left its devbox for the
	// voltrash recycler, which deletes the volume once the buffer expires.
	// The value is the instant the disk became eligible in the compact RFC 3339
	// layout: a label value cannot carry the colons of the usual one.
	LabelExpireAt = devpilotv1alpha1.LabelExpireAt

	// expireAtLayout is the label-safe form of a timestamp: 20260131T235959Z.
	expireAtLayout = "20060102T150405Z"

	// ConditionRetentionExpiring tracks the countdown to
	// status.scheduledReleaseTime. Its reason is the last threshold that was
	// announced, which is also what keeps each warning Event to one per
	// threshold.
	ConditionRetentionExpiring = devpilotv1alpha1.ConditionRetentionExpiring

	// reasonExpiring72h and reasonExpiring24h are the two warning marks before
	// an automatic release.
	reasonExpiring72h = "ExpiringIn72h"
	reasonExpiring24h = "ExpiringIn24h"

	// reasonIdleTimeout, reasonMaxRunDuration, and reasonScheduled explain
	// automated shutdowns performed by the operator.
	reasonIdleTimeout    = "IdleTimeout"
	reasonMaxRunDuration = "MaxRunDuration"
	reasonScheduled      = "Scheduled"

	// retentionWarn72h and retentionWarn24h are when the platform is warned
	// that a devbox is about to be released.
	retentionWarn72h = 72 * time.Hour
	retentionWarn24h = 24 * time.Hour

	// DefaultRetentionDays is the default number of days a stopped DevBox is
	// retained before automatic release when --retention-days-after-stop is not set.
	DefaultRetentionDays int32 = 15

	// automationRequeue caps how far ahead the controller plans a wake-up for
	// idle shutdown, limits, schedules, or retention. Every wake is one read of
	// one devbox, so an hourly cap bounds that cost while still re-deriving a
	// two week window from the clock rather than trusting a timer set weeks ago.
	automationRequeue = time.Hour

	// scheduleTickGraceWindow bounds how old a missed recurring cron tick may
	// be and still fire an automated start or stop. It is wide enough for the
	// controller to catch up after a restart or leader failover, while keeping
	// a newly attached schedule on a long-stopped or long-running DevBox from
	// firing a stale tick from hours or days earlier.
	scheduleTickGraceWindow = 15 * time.Minute
)

// ReconcileDeletionProtectionFinalizer keeps DeletionProtectionFinalizer aligned
// with spec.lifecycle.deletionProtection. When deletionProtection is true and
// the DevBox is not yet terminating, the finalizer is added; it is removed ONLY
// once deletionProtection is false so a protected DevBox cannot be garbage
// collected even if webhooks are disabled.
func (r *DevBoxReconciler) ReconcileDeletionProtectionFinalizer(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	if box == nil {
		return nil
	}
	protected := box.Spec.Lifecycle.DeletionProtection
	if !protected && box.Spec.TemplateRef != nil && strings.TrimSpace(box.Spec.TemplateRef.Name) != "" {
		effective, err := ResolveEffectiveDevBox(ctx, r.reader(), box)
		if err != nil {
			if !isNotFound(err) {
				return err
			}
		} else {
			protected = effective.Spec.Lifecycle.DeletionProtection
		}
	}
	hasFinalizer := controllerutil.ContainsFinalizer(box, DeletionProtectionFinalizer)
	if protected {
		if hasFinalizer || !box.DeletionTimestamp.IsZero() {
			return nil
		}
		before := box.DeepCopy()
		patched := box.DeepCopy()
		controllerutil.AddFinalizer(patched, DeletionProtectionFinalizer)
		if err := r.Patch(ctx, patched, client.MergeFrom(before)); err != nil {
			return fmt.Errorf("add deletion protection finalizer on devbox %s: %w", box.Name, err)
		}
		box.Finalizers = patched.Finalizers
		if patched.ResourceVersion != "" {
			box.ResourceVersion = patched.ResourceVersion
		}
		logf.FromContext(ctx).Info("Added deletion protection finalizer to DevBox", "devbox", box.Name)
		return nil
	}
	if !hasFinalizer {
		return nil
	}
	before := box.DeepCopy()
	patched := box.DeepCopy()
	controllerutil.RemoveFinalizer(patched, DeletionProtectionFinalizer)
	if err := r.Patch(ctx, patched, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("remove deletion protection finalizer on devbox %s: %w", box.Name, err)
	}
	box.Finalizers = patched.Finalizers
	if patched.ResourceVersion != "" {
		box.ResourceVersion = patched.ResourceVersion
	}
	logf.FromContext(ctx).Info("Removed deletion protection finalizer from DevBox", "devbox", box.Name)
	return nil
}

// shutdownIfIdle stops a running devbox nobody has used for the effective idle
// shutdown window (respecting cluster default and max caps). It sets
// spec.desiredState=Stopped via server-side apply under a dedicated
// fieldManager so spec and status stay aligned, and records
// status.stopReason=IdleTimeout.
func (r *DevBoxReconciler) shutdownIfIdle(ctx context.Context, box *devpilotv1alpha1.DevBox, now time.Time) (bool, error) {
	if box.Status.Phase != devpilotv1alpha1.PhaseRunning {
		return false, nil
	}
	minutes := r.Config.EffectiveIdleShutdownMinutes(box.Spec.Lifecycle.IdleShutdownMinutes)
	if minutes <= 0 {
		return false, nil
	}
	last, ok := lastActivity(box)
	window := time.Duration(minutes) * time.Minute
	if !ok || now.Before(last.Add(window)) {
		return false, nil
	}

	// Only probe the container at the exact expiry instant (zero background
	// polling) so active background GPU/CPU/SSH workloads are never false-killed.
	if r.IdleChecker != nil {
		pod, podErr := findDevBoxPod(ctx, r.reader(), box)
		if podErr == nil && pod != nil && pod.Status.Phase == corev1.PodRunning {
			res, checkErr := r.IdleChecker.CheckIdle(ctx, pod, window)
			if checkErr == nil {
				r.ApplyIdleCheckDiagnostics(box, res, now)
				if res.Active {
					activeAt := res.LastActiveAt.UTC()
					if activeAt.IsZero() || activeAt.After(now) || !activeAt.After(last) {
						activeAt = now.UTC()
					}
					if err := r.refreshLastActiveAnnotation(ctx, box, activeAt); err != nil {
						return false, err
					}
					logf.FromContext(ctx).Info("Deferred DevBox idle shutdown due to in-container activity",
						"devbox", box.Name, "reason", res.Reason, "gpuActive", res.GPUActive, "lastActive", activeAt.Format(time.RFC3339))
					return false, nil
				}
			} else {
				logf.FromContext(ctx).V(1).Info("Could not run in-container idle check; proceeding with annotation timer",
					"devbox", box.Name, "err", checkErr.Error())
			}
		}
	}

	if err := r.setDesiredStateStopped(ctx, box); err != nil {
		return false, err
	}

	// The segment closes here, while the reconcile still knows why the devbox
	// is going down: once the pod is gone the phase is Stopped, and settling
	// the ledger there would record the run as a user stop unless stopReason
	// is preserved.
	closeSegment(box, now, devpilotv1alpha1.EndReasonIdleTimeout)
	// settleMetering already ran for this reconcile, so derive the updated total
	// here rather than waiting for the next pass.
	box.Status.TotalUsageSeconds = totalUsageSeconds(box)
	message := fmt.Sprintf("No activity for %d minutes; shutting the devbox down", minutes)
	box.Status.StopReason = devpilotv1alpha1.StopReasonIdleTimeout
	box.Status.Phase = devpilotv1alpha1.PhaseStopping
	box.Status.Message = message
	r.setCondition(box, ConditionReady, metav1ConditionFalse, reasonIdleTimeout, message)
	r.eventf(box, corev1.EventTypeNormal, "IdleShutdown", message)
	RecordLifecycleEvent(lifecycleEventIdleShutdown)

	logf.FromContext(ctx).Info("DevBox idle shutdown", "devbox", box.Name, "idleMinutes", minutes)
	return true, nil
}

// ReconcileLifecycleLimitsAndSchedule enforces FinOps runtime limits
// (maxRunDurationMinutes, autoStopAt) and recurring cron windows
// (schedule.startCron / schedule.stopCron). It returns true when it initiated a
// state transition (Stopped or Running).
func (r *DevBoxReconciler) ReconcileLifecycleLimitsAndSchedule(
	ctx context.Context,
	box *devpilotv1alpha1.DevBox,
	now time.Time,
) (bool, error) {
	if box == nil {
		return false, nil
	}
	if box.Status.Phase == devpilotv1alpha1.PhaseRunning && box.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped {
		if stopped, err := r.shutdownIfMaxRunDuration(ctx, box, now); stopped || err != nil {
			return stopped, err
		}
		if stopped, err := r.shutdownIfAutoStopAt(ctx, box, now); stopped || err != nil {
			return stopped, err
		}
		return r.shutdownIfStopCron(ctx, box, now)
	}
	if box.Status.Phase == devpilotv1alpha1.PhaseStopped && box.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped {
		return r.startIfStartCron(ctx, box, now)
	}
	return false, nil
}

func (r *DevBoxReconciler) shutdownIfMaxRunDuration(ctx context.Context, box *devpilotv1alpha1.DevBox, now time.Time) (bool, error) {
	maxMinutes := box.Spec.Lifecycle.MaxRunDurationMinutes
	if maxMinutes <= 0 {
		return false, nil
	}
	seg := openUsageSegment(box)
	if seg == nil {
		return false, nil
	}
	limit := time.Duration(maxMinutes) * time.Minute
	if now.Before(seg.StartTime.Add(limit)) {
		return false, nil
	}
	if err := r.setDesiredStateStopped(ctx, box); err != nil {
		return false, err
	}
	closeSegment(box, now, devpilotv1alpha1.EndReasonMaxRunDuration)
	box.Status.TotalUsageSeconds = totalUsageSeconds(box)
	message := fmt.Sprintf("Maximum run duration of %d minutes reached; shutting the devbox down", maxMinutes)
	box.Status.StopReason = devpilotv1alpha1.StopReasonMaxRunDuration
	box.Status.Phase = devpilotv1alpha1.PhaseStopping
	box.Status.Message = message
	r.setCondition(box, ConditionReady, metav1ConditionFalse, reasonMaxRunDuration, message)
	r.eventf(box, corev1.EventTypeNormal, "MaxRunDurationShutdown", message)
	RecordLifecycleEvent(lifecycleEventMaxRunDuration)

	logf.FromContext(ctx).Info("Stopped DevBox after reaching max run duration", "devbox", box.Name, "maxRunDurationMinutes", maxMinutes)
	return true, nil
}

func (r *DevBoxReconciler) shutdownIfAutoStopAt(ctx context.Context, box *devpilotv1alpha1.DevBox, now time.Time) (bool, error) {
	if box.Spec.Lifecycle.AutoStopAt == nil || box.Spec.Lifecycle.AutoStopAt.IsZero() {
		return false, nil
	}
	autoStop := box.Spec.Lifecycle.AutoStopAt.UTC()
	if now.Before(autoStop) {
		return false, nil
	}
	seg := openUsageSegment(box)
	// Only stop runs that started BEFORE autoStopAt so a manual restart after
	// autoStopAt is not immediately shut down again.
	if seg == nil || !seg.StartTime.Time.Before(autoStop) {
		return false, nil
	}
	if err := r.setDesiredStateStopped(ctx, box); err != nil {
		return false, err
	}
	closeSegment(box, now, devpilotv1alpha1.EndReasonScheduled)
	box.Status.TotalUsageSeconds = totalUsageSeconds(box)
	message := fmt.Sprintf("Scheduled auto-stop time %s reached; shutting the devbox down", autoStop.Format(time.RFC3339))
	box.Status.StopReason = devpilotv1alpha1.StopReasonScheduled
	box.Status.Phase = devpilotv1alpha1.PhaseStopping
	box.Status.Message = message
	r.setCondition(box, ConditionReady, metav1ConditionFalse, reasonScheduled, message)
	r.eventf(box, corev1.EventTypeNormal, "ScheduledShutdown", message)
	RecordLifecycleEvent(lifecycleEventScheduledStop)

	logf.FromContext(ctx).Info("Stopped DevBox at scheduled auto-stop time", "devbox", box.Name, "autoStopAt", autoStop.Format(time.RFC3339))
	return true, nil
}

func (r *DevBoxReconciler) shutdownIfStopCron(ctx context.Context, box *devpilotv1alpha1.DevBox, now time.Time) (bool, error) {
	startSched, stopSched, ok := parseDevBoxSchedule(box.Spec.Lifecycle.Schedule)
	if !ok || stopSched == nil {
		return false, nil
	}
	tick, due := dueStopCronTick(box, startSched, stopSched, now)
	if !due {
		return false, nil
	}
	if err := r.setDesiredStateStopped(ctx, box); err != nil {
		return false, err
	}
	if err := r.recordScheduleTriggerAnnotation(ctx, box, tick); err != nil {
		return false, err
	}
	closeSegment(box, now, devpilotv1alpha1.EndReasonScheduled)
	box.Status.TotalUsageSeconds = totalUsageSeconds(box)
	message := fmt.Sprintf("Scheduled stop window (%s) reached; shutting the devbox down", strings.TrimSpace(box.Spec.Lifecycle.Schedule.StopCron))
	box.Status.StopReason = devpilotv1alpha1.StopReasonScheduled
	box.Status.Phase = devpilotv1alpha1.PhaseStopping
	box.Status.Message = message
	r.setCondition(box, ConditionReady, metav1ConditionFalse, reasonScheduled, message)
	r.eventf(box, corev1.EventTypeNormal, "ScheduledShutdown", message)
	RecordLifecycleEvent(lifecycleEventScheduledStop)

	logf.FromContext(ctx).Info("Stopped DevBox on recurring schedule", "devbox", box.Name, "stopCron", box.Spec.Lifecycle.Schedule.StopCron, "tick", tick.UTC().Format(time.RFC3339))
	return true, nil
}

func (r *DevBoxReconciler) startIfStartCron(ctx context.Context, box *devpilotv1alpha1.DevBox, now time.Time) (bool, error) {
	startSched, stopSched, ok := parseDevBoxSchedule(box.Spec.Lifecycle.Schedule)
	if !ok || startSched == nil {
		return false, nil
	}
	tick, due := dueStartCronTick(box, startSched, stopSched, now)
	if !due {
		return false, nil
	}
	if err := r.setDesiredStateRunning(ctx, box); err != nil {
		return false, err
	}
	if err := r.recordScheduleTriggerAnnotation(ctx, box, tick); err != nil {
		return false, err
	}
	message := fmt.Sprintf("Scheduled start window (%s) reached; starting the devbox", strings.TrimSpace(box.Spec.Lifecycle.Schedule.StartCron))
	r.eventf(box, corev1.EventTypeNormal, "ScheduledStart", message)
	RecordLifecycleEvent(lifecycleEventScheduledStart)

	logf.FromContext(ctx).Info("Started DevBox on recurring schedule", "devbox", box.Name, "startCron", box.Spec.Lifecycle.Schedule.StartCron, "tick", tick.UTC().Format(time.RFC3339))
	return true, nil
}

// setDesiredStateRunning transitions spec.desiredState to Running via
// server-side apply under lifecycleFieldManager, matching setDesiredStateStopped.
func (r *DevBoxReconciler) setDesiredStateRunning(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	return applyDesiredStateRunning(ctx, r.Client, box)
}

func applyDesiredStateRunning(ctx context.Context, c client.Client, box *devpilotv1alpha1.DevBox) error {
	patch := &unstructured.Unstructured{}
	patch.SetGroupVersionKind(devpilotv1alpha1.GroupVersion.WithKind(kindDevBox))
	patch.SetNamespace(box.Namespace)
	patch.SetName(box.Name)
	patch.Object["spec"] = map[string]any{
		"desiredState": string(devpilotv1alpha1.DesiredStateRunning),
	}
	if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(patch),
		client.FieldOwner(lifecycleFieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("set desiredState=Running on devbox %s: %w", box.Name, err)
	}
	box.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
	if gen := patch.GetGeneration(); gen > 0 {
		box.Generation = gen
	}
	return nil
}

func (r *DevBoxReconciler) refreshLastActiveAnnotation(ctx context.Context, box *devpilotv1alpha1.DevBox, activeAt time.Time) error {
	return patchLastActiveAnnotation(ctx, r.Client, box, activeAt)
}

func patchLastActiveAnnotation(ctx context.Context, c client.Client, box *devpilotv1alpha1.DevBox, activeAt time.Time) error {
	return patchAnnotation(ctx, c, box, AnnotationLastActive, activeAt.UTC().Format(time.RFC3339))
}

func (r *DevBoxReconciler) recordScheduleTriggerAnnotation(ctx context.Context, box *devpilotv1alpha1.DevBox, tick time.Time) error {
	return patchAnnotation(ctx, r.Client, box, AnnotationLastScheduleTrigger, tick.UTC().Format(time.RFC3339))
}

func patchAnnotation(ctx context.Context, c client.Client, box *devpilotv1alpha1.DevBox, key, value string) error {
	before := box.DeepCopy()
	patched := box.DeepCopy()
	if patched.Annotations == nil {
		patched.Annotations = map[string]string{}
	}
	patched.Annotations[key] = value
	if err := c.Patch(ctx, patched, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("refresh %s annotation on devbox %s: %w", key, box.Name, err)
	}
	if box.Annotations == nil {
		box.Annotations = map[string]string{}
	}
	box.Annotations[key] = value
	if patched.ResourceVersion != "" {
		box.ResourceVersion = patched.ResourceVersion
	}
	return nil
}

// lastActivity is the latest instant the devbox is known to have been used: the
// heartbeat a console refreshes, or the start of the open segment when no
// heartbeat was ever written. The later of the two wins, so a pod that just
// started is active as of its own segment and a stale heartbeat left over from
// the previous run cannot shut it down straight away.
func lastActivity(box *devpilotv1alpha1.DevBox) (time.Time, bool) {
	var last time.Time
	found := false
	if raw := strings.TrimSpace(box.Annotations[AnnotationLastActive]); raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			last, found = parsed.UTC(), true
		}
	}
	if segment := openUsageSegment(box); segment != nil {
		if start := segment.StartTime.Time; !found || start.After(last) {
			last, found = start, true
		}
	}
	return last, found
}

// settleRetention keeps the release countdown in step with the non-running
// streak, and reports whether the devbox has reached its release time. The
// caller persists the status that says so before deleting anything, so a
// release that fails part way is visible as an expired devbox rather than a
// devbox that quietly disappeared.
//
// Only Stopped counts: a devbox that is starting, stopping or failing is not
// idle, it is busy doing something the user asked for or awaiting inspection.
func (r *DevBoxReconciler) settleRetention(box *devpilotv1alpha1.DevBox, now time.Time) bool {
	if box.Status.Phase != devpilotv1alpha1.PhaseStopped {
		return false
	}
	if box.Status.NonRunningSince == nil {
		// The pointer lives in the status, not in this stack frame: a local
		// metav1.Time would dangle as soon as settleRetention returns.
		box.Status.NonRunningSince = new(metav1.NewTime(now.UTC()))
	}
	days := r.Config.RetentionDays()
	if box.Spec.Lifecycle.RetentionExempt || box.Spec.Lifecycle.DeletionProtection || days <= 0 {
		box.Status.ScheduledReleaseTime = nil
		r.clearCondition(box, ConditionRetentionExpiring)
		return false
	}
	releaseAt := box.Status.NonRunningSince.Add(time.Duration(days) * 24 * time.Hour)
	box.Status.ScheduledReleaseTime = new(metav1.NewTime(releaseAt.UTC()))
	if !now.Before(releaseAt) {
		return true
	}
	r.warnRetention(box, releaseAt.Sub(now), releaseAt)
	return false
}

// warnRetention publishes the warning at each threshold exactly once. The
// condition records which threshold was announced, so a reconcile that finds
// the same verdict already recorded stays quiet; a devbox that runs again and
// later idles out a second time announces both thresholds again.
func (r *DevBoxReconciler) warnRetention(box *devpilotv1alpha1.DevBox, remaining time.Duration, releaseAt time.Time) {
	reason := ""
	switch {
	case remaining <= retentionWarn24h:
		reason = reasonExpiring24h
	case remaining <= retentionWarn72h:
		reason = reasonExpiring72h
	}
	if reason == "" {
		r.clearCondition(box, ConditionRetentionExpiring)
		return
	}
	announced := false
	if cond := conditionOf(box, ConditionRetentionExpiring); cond != nil && cond.Status == metav1.ConditionTrue && cond.Reason == reason {
		announced = true
	}
	message := fmt.Sprintf("The devbox has not run since %s and will be released at %s unless it is started",
		box.Status.NonRunningSince.UTC().Format(time.RFC3339), releaseAt.UTC().Format(time.RFC3339))
	r.setCondition(box, ConditionRetentionExpiring, metav1ConditionTrue, reason, message)
	if !announced {
		r.eventf(box, corev1.EventTypeWarning, "ShutdownRetentionExpiring", message)
	}
}

// releaseRetention ends a devbox that sat out its retention window. Depending
// on the operator's configuration the root disk moves to the voltrash
// recycler, which holds it for a buffer and then deletes the volume, or it is
// deleted along with the devbox.
func (r *DevBoxReconciler) releaseRetention(ctx context.Context, box *devpilotv1alpha1.DevBox, now time.Time) error {
	log := logf.FromContext(ctx)

	// Re-read from the API server before destroying or trashing disks so a
	// concurrent desiredState=Running, retentionExempt, or deletionProtection
	// update cancels expiration safely.
	fresh := &devpilotv1alpha1.DevBox{}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(box), fresh); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("re-read devbox %s before retention release: %w", box.Name, err)
	}
	if !fresh.DeletionTimestamp.IsZero() ||
		fresh.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped ||
		controllerutil.ContainsFinalizer(fresh, DeletionProtectionFinalizer) {
		return nil
	}
	effectiveFresh, err := ResolveEffectiveDevBox(ctx, r.reader(), fresh)
	if err != nil {
		// Fail closed: never destroy or trash disks when template-backed
		// retentionExempt or deletionProtection cannot be verified.
		return fmt.Errorf("resolve effective devbox %s before retention release: %w", fresh.Name, err)
	}
	if effectiveFresh.Spec.Lifecycle.RetentionExempt ||
		effectiveFresh.Spec.Lifecycle.DeletionProtection {
		return nil
	}

	// A devbox that reached its release time without going through settleMetering
	// still gets a closed ledger line, so downstream metering never sees a run
	// that never ended.
	closeSegment(box, now, devpilotv1alpha1.EndReasonReleased)
	box.Status.TotalUsageSeconds = totalUsageSeconds(box)

	name := fresh.Status.RootDiskPVC
	if name == "" {
		name = fresh.Name + RootDiskPVCSuffix
	}
	dockerName := dockerDiskClaimName(fresh)
	if r.Config.RetentionReclaimMode() == ReclaimDelete {
		if err := r.deleteOwnedPVC(ctx, fresh, name); err != nil {
			return fmt.Errorf("delete released root disk %s: %w", name, err)
		}
		if err := r.deleteOwnedPVC(ctx, fresh, dockerName); err != nil {
			return fmt.Errorf("delete released Docker disk %s: %w", dockerName, err)
		}
		log.Info("Deleted root disk of an expired devbox", "pvc", name)
	} else {
		if err := r.moveToTrash(ctx, fresh, name, now); err != nil {
			return err
		}
		if err := r.moveToTrash(ctx, fresh, dockerName, now); err != nil {
			return err
		}
	}

	message := "The devbox was not started within its retention window and is released"
	r.eventf(fresh, corev1.EventTypeWarning, "Released", message)
	log.Info("Released expired devbox", "devbox", fresh.Name, "rootDiskPVC", name, "reclaim", r.Config.RetentionReclaimMode())
	box.Status.Message = message
	deleteOpts := []client.DeleteOption{}
	var pre client.Preconditions
	if fresh.UID != "" {
		pre.UID = &fresh.UID
	}
	if fresh.ResourceVersion != "" {
		pre.ResourceVersion = &fresh.ResourceVersion
	}
	if pre.UID != nil || pre.ResourceVersion != nil {
		deleteOpts = append(deleteOpts, pre)
	}
	if err := r.Delete(ctx, fresh, deleteOpts...); err != nil && !isNotFound(err) {
		return fmt.Errorf("delete expired devbox %s: %w", fresh.Name, err)
	}
	RecordLifecycleEvent(lifecycleEventRetentionReleased)
	return nil
}

// deleteOwnedPVC deletes the named PVC only when it is owned by box.
func (r *DevBoxReconciler) deleteOwnedPVC(ctx context.Context, box *devpilotv1alpha1.DevBox, name string) error {
	if name == "" {
		return nil
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pvc); err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	if !isOwnedByDevBox(pvc, box) {
		logf.FromContext(ctx).Info("Skipped deleting unowned PVC during retention release", "pvc", name, "devbox", box.Name)
		return nil
	}
	if err := r.Delete(ctx, pvc); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

// moveToTrash hands the root disk to the recycler. The claim loses its owner
// reference in the same update: garbage collection would otherwise delete the
// volume the recycler is now responsible for, which is the difference between a
// recoverable disk and a lost one.
func (r *DevBoxReconciler) moveToTrash(ctx context.Context, box *devpilotv1alpha1.DevBox, name string, now time.Time) error {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pvc); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("get root disk %s: %w", name, err))
	}
	if !isOwnedByDevBox(pvc, box) {
		logf.FromContext(ctx).Info("Skipped handing unowned PVC to voltrash", "pvc", name, "devbox", box.Name)
		return nil
	}
	before := pvc.DeepCopy()
	if pvc.Labels == nil {
		pvc.Labels = map[string]string{}
	}
	pvc.Labels[LabelExpireAt] = now.UTC().Format(expireAtLayout)
	kept := make([]metav1.OwnerReference, 0, len(pvc.OwnerReferences))
	for _, ref := range pvc.OwnerReferences {
		if ref.UID != box.UID {
			kept = append(kept, ref)
		}
	}
	pvc.OwnerReferences = kept
	if err := r.Patch(ctx, pvc, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("hand root disk %s to voltrash: %w", name, err)
	}
	logf.FromContext(ctx).Info("Handed root disk to voltrash", "pvc", name, "expireAt", pvc.Labels[LabelExpireAt])
	return nil
}

// AutomationWake computes when the controller must re-examine box for idle
// shutdown (respecting cluster default/max caps), maxRunDurationMinutes,
// autoStopAt, recurring startCron/stopCron schedules, or stop retention. It
// returns 0 when no automation timer is pending.
func AutomationWake(box *devpilotv1alpha1.DevBox, now time.Time, cfg Config) time.Duration {
	if box == nil {
		return 0
	}
	var earliest time.Duration
	hasWake := false
	consider := func(d time.Duration) {
		if d <= 0 {
			d = time.Second
		}
		if !hasWake || d < earliest {
			earliest = d
			hasWake = true
		}
	}

	switch box.Status.Phase {
	case devpilotv1alpha1.PhaseRunning:
		considerRunningAutomationWake(box, now, cfg, consider)
	case devpilotv1alpha1.PhaseStopped:
		considerStoppedAutomationWake(box, now, cfg, consider)
	}
	if !hasWake {
		return 0
	}
	return min(earliest, automationRequeue)
}

func considerRunningAutomationWake(box *devpilotv1alpha1.DevBox, now time.Time, cfg Config, consider func(time.Duration)) {
	if idleMins := cfg.EffectiveIdleShutdownMinutes(box.Spec.Lifecycle.IdleShutdownMinutes); idleMins > 0 {
		if last, ok := lastActivity(box); ok {
			consider(last.Add(time.Duration(idleMins) * time.Minute).Sub(now))
		}
	}
	seg := openUsageSegment(box)
	if maxMins := box.Spec.Lifecycle.MaxRunDurationMinutes; maxMins > 0 && seg != nil {
		consider(seg.StartTime.Add(time.Duration(maxMins) * time.Minute).Sub(now))
	}
	if box.Spec.Lifecycle.AutoStopAt != nil && !box.Spec.Lifecycle.AutoStopAt.IsZero() {
		autoStop := box.Spec.Lifecycle.AutoStopAt.UTC()
		if seg != nil && seg.StartTime.Time.Before(autoStop) {
			consider(autoStop.Sub(now))
		}
	}
	if startSched, stopSched, ok := parseDevBoxSchedule(box.Spec.Lifecycle.Schedule); ok && stopSched != nil {
		if _, due := dueStopCronTick(box, startSched, stopSched, now); due {
			consider(time.Second)
		} else if nextTick, found := stopSched.Next(now); found {
			consider(nextTick.Sub(now))
		}
	}
}

func considerStoppedAutomationWake(box *devpilotv1alpha1.DevBox, now time.Time, cfg Config, consider func(time.Duration)) {
	if !box.Spec.Lifecycle.RetentionExempt && !box.Spec.Lifecycle.DeletionProtection {
		if releaseAt, ok := releaseDeadline(box, cfg.RetentionDays()); ok {
			remaining := releaseAt.Sub(now)
			switch {
			case remaining > retentionWarn72h:
				consider(remaining - retentionWarn72h)
			case remaining > retentionWarn24h:
				consider(remaining - retentionWarn24h)
			default:
				consider(remaining)
			}
		}
	}
	if startSched, stopSched, ok := parseDevBoxSchedule(box.Spec.Lifecycle.Schedule); ok && startSched != nil {
		if _, due := dueStartCronTick(box, startSched, stopSched, now); due {
			consider(time.Second)
		} else if nextTick, found := startSched.Next(now); found {
			consider(nextTick.Sub(now))
		}
	}
}

// automationWake is the backward-compatible wrapper around AutomationWake using
// only retentionDays. Prefer AutomationWake(box, now, r.Config).
func automationWake(box *devpilotv1alpha1.DevBox, now time.Time, retentionDays int32) time.Duration {
	return AutomationWake(box, now, Config{RetentionDaysAfterStop: &retentionDays})
}

// releaseDeadline is when a stopped devbox is released, or false when retention
// is disabled or exempted.
func releaseDeadline(box *devpilotv1alpha1.DevBox, days int32) (time.Time, bool) {
	if box.Spec.Lifecycle.RetentionExempt || box.Spec.Lifecycle.DeletionProtection || days <= 0 || box.Status.NonRunningSince == nil {
		return time.Time{}, false
	}
	return box.Status.NonRunningSince.Add(time.Duration(days) * 24 * time.Hour), true
}

// --- Pure stdlib 5-field cron schedule evaluator ---

type cronRangeSpec struct {
	min   int
	max   int
	isDOW bool
	names map[string]int
}

var cronSpecs = [5]cronRangeSpec{
	{min: 0, max: 59},
	{min: 0, max: 23},
	{min: 1, max: 31},
	{min: 1, max: 12, names: map[string]int{
		"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6,
		"JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12,
	}},
	{min: 0, max: 7, isDOW: true, names: map[string]int{
		"SUN": 0, "MON": 1, "TUE": 2, "WED": 3, "THU": 4, "FRI": 5, "SAT": 6,
	}},
}

type cronSchedule struct {
	minute  uint64
	hour    uint32
	dom     uint32
	month   uint16
	dow     uint8
	domWild bool
	dowWild bool
	loc     *time.Location
}

func loadScheduleLocation(tz string) (*time.Location, error) {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return time.UTC, nil
	}
	if tz == "Local" {
		return nil, fmt.Errorf("timeZone must be an explicit IANA time zone name, not %q", tz)
	}
	return time.LoadLocation(tz)
}

func parseCronSchedule(expr string, loc *time.Location) (*cronSchedule, error) {
	if loc == nil {
		loc = time.UTC
	}
	parts := strings.Fields(expr)
	if len(parts) != 5 {
		return nil, fmt.Errorf("expected 5-field cron expression, got %d field(s)", len(parts))
	}
	var bits [5]uint64
	for i, part := range parts {
		mask, err := parseCronFieldMask(part, cronSpecs[i])
		if err != nil {
			return nil, fmt.Errorf("invalid cron field %d (%q): %w", i, part, err)
		}
		bits[i] = mask
	}
	return &cronSchedule{
		minute:  bits[0],
		hour:    uint32(bits[1]),
		dom:     uint32(bits[2]),
		month:   uint16(bits[3]),
		dow:     uint8(bits[4]),
		domWild: parts[2] == "*",
		dowWild: parts[4] == "*",
		loc:     loc,
	}, nil
}

func parseCronFieldMask(raw string, spec cronRangeSpec) (uint64, error) {
	var mask uint64
	for item := range strings.SplitSeq(raw, ",") {
		if item == "" {
			return 0, fmt.Errorf("empty list element")
		}
		itemMask, err := parseCronItemMask(item, spec)
		if err != nil {
			return 0, err
		}
		mask |= itemMask
	}
	if mask == 0 {
		return 0, fmt.Errorf("empty schedule field %q", raw)
	}
	return mask, nil
}

func parseCronItemMask(item string, spec cronRangeSpec) (uint64, error) {
	rangeExpr, stepExpr, hasStep := strings.Cut(item, "/")
	step := 1
	if hasStep {
		if strings.Contains(stepExpr, "/") || stepExpr == "" {
			return 0, fmt.Errorf("invalid step in %q", item)
		}
		parsedStep, err := strconv.Atoi(stepExpr)
		if err != nil || parsedStep < 1 {
			return 0, fmt.Errorf("step %q must be a positive integer", stepExpr)
		}
		step = parsedStep
	}

	wildMax := spec.max
	if spec.isDOW {
		wildMax = 6
	}
	if rangeExpr == "*" {
		return buildCronMask(spec.min, wildMax, step, spec.isDOW), nil
	}
	if startRaw, endRaw, hasDash := strings.Cut(rangeExpr, "-"); hasDash {
		if strings.Contains(endRaw, "-") {
			return 0, fmt.Errorf("invalid range %q", rangeExpr)
		}
		start, err := parseCronValue(startRaw, spec)
		if err != nil {
			return 0, err
		}
		end, err := parseCronValue(endRaw, spec)
		if err != nil {
			return 0, err
		}
		if start > end {
			return 0, fmt.Errorf("range start %d exceeds end %d", start, end)
		}
		return buildCronMask(start, end, step, spec.isDOW), nil
	}
	val, err := parseCronValue(rangeExpr, spec)
	if err != nil {
		return 0, err
	}
	if !hasStep {
		return buildCronMask(val, val, 1, spec.isDOW), nil
	}
	if spec.isDOW && val == 7 {
		val = 0
	}
	return buildCronMask(val, wildMax, step, spec.isDOW), nil
}

func parseCronValue(tok string, spec cronRangeSpec) (int, error) {
	if tok == "" {
		return 0, fmt.Errorf("empty value")
	}
	if spec.names != nil {
		if v, ok := spec.names[strings.ToUpper(tok)]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(tok)
	if err != nil {
		return 0, fmt.Errorf("%q is not a valid value", tok)
	}
	if v < spec.min || v > spec.max {
		return 0, fmt.Errorf("value %d out of range [%d, %d]", v, spec.min, spec.max)
	}
	return v, nil
}

func buildCronMask(start, end, step int, isDOW bool) uint64 {
	var mask uint64
	for v := start; v <= end; v += step {
		bit := v
		if isDOW && bit == 7 {
			bit = 0
		}
		mask |= 1 << uint(bit)
	}
	return mask
}

func (s *cronSchedule) matchMonth(m int) bool {
	return s.month&(1<<uint(m)) != 0
}

func (s *cronSchedule) matchDay(dom, dow int) bool {
	domMatch := s.dom&(1<<uint(dom)) != 0
	dowMatch := s.dow&(1<<uint(dow)) != 0
	if s.domWild || s.dowWild {
		return domMatch && dowMatch
	}
	return domMatch || dowMatch
}

func (s *cronSchedule) matchHour(h int) bool {
	return s.hour&(1<<uint(h)) != 0
}

func (s *cronSchedule) matchMinute(m int) bool {
	return s.minute&(1<<uint(m)) != 0
}

// Next returns the earliest scheduled instant strictly after after.
func (s *cronSchedule) Next(after time.Time) (time.Time, bool) {
	t := after.UTC().Truncate(time.Minute).Add(time.Minute).In(s.loc)
	maxYear := t.Year() + 5
	for t.Year() <= maxYear {
		if !s.matchMonth(int(t.Month())) {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, s.loc)
			continue
		}
		if !s.matchDay(t.Day(), int(t.Weekday())) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, s.loc)
			continue
		}
		if !s.matchHour(t.Hour()) {
			t = t.Add(time.Duration(60-t.Minute()) * time.Minute)
			continue
		}
		if !s.matchMinute(t.Minute()) {
			t = t.Add(time.Minute)
			continue
		}
		return t, true
	}
	return time.Time{}, false
}

// Prev returns the most recent scheduled instant at or before atOrBefore.
func (s *cronSchedule) Prev(atOrBefore time.Time) (time.Time, bool) {
	t := atOrBefore.UTC().Truncate(time.Minute).In(s.loc)
	minYear := t.Year() - 5
	for t.Year() >= minYear {
		if !s.matchMonth(int(t.Month())) {
			t = time.Date(t.Year(), t.Month(), 0, 23, 59, 0, 0, s.loc)
			continue
		}
		if !s.matchDay(t.Day(), int(t.Weekday())) {
			t = time.Date(t.Year(), t.Month(), t.Day()-1, 23, 59, 0, 0, s.loc)
			continue
		}
		if !s.matchHour(t.Hour()) {
			t = t.Add(-time.Duration(t.Minute()+1) * time.Minute)
			continue
		}
		if !s.matchMinute(t.Minute()) {
			t = t.Add(-time.Minute)
			continue
		}
		return t, true
	}
	return time.Time{}, false
}

func parseDevBoxSchedule(sched *devpilotv1alpha1.DevBoxSchedule) (startSched, stopSched *cronSchedule, ok bool) {
	if sched == nil {
		return nil, nil, false
	}
	loc, err := loadScheduleLocation(sched.TimeZone)
	if err != nil {
		return nil, nil, false
	}
	if raw := strings.TrimSpace(sched.StartCron); raw != "" {
		parsed, parseErr := parseCronSchedule(raw, loc)
		if parseErr != nil {
			return nil, nil, false
		}
		startSched = parsed
	}
	if raw := strings.TrimSpace(sched.StopCron); raw != "" {
		parsed, parseErr := parseCronSchedule(raw, loc)
		if parseErr != nil {
			return nil, nil, false
		}
		stopSched = parsed
	}
	if startSched == nil && stopSched == nil {
		return nil, nil, false
	}
	return startSched, stopSched, true
}

func lastScheduleTriggerTime(box *devpilotv1alpha1.DevBox) (time.Time, bool) {
	raw := strings.TrimSpace(box.Annotations[AnnotationLastScheduleTrigger])
	if raw == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false
	}
	return parsed.UTC(), true
}

func dueStopCronTick(box *devpilotv1alpha1.DevBox, startSched, stopSched *cronSchedule, now time.Time) (time.Time, bool) {
	if stopSched == nil {
		return time.Time{}, false
	}
	lastStop, ok := stopSched.Prev(now)
	if !ok || now.Sub(lastStop) > scheduleTickGraceWindow {
		return time.Time{}, false
	}
	if startSched != nil {
		if lastStart, hasStart := startSched.Prev(now); hasStart && lastStart.After(lastStop) {
			return time.Time{}, false
		}
	}
	seg := openUsageSegment(box)
	if seg == nil || !seg.StartTime.Time.Before(lastStop) {
		return time.Time{}, false
	}
	if triggered, hasTrigger := lastScheduleTriggerTime(box); hasTrigger && !triggered.Before(lastStop) {
		return time.Time{}, false
	}
	return lastStop, true
}

func dueStartCronTick(box *devpilotv1alpha1.DevBox, startSched, stopSched *cronSchedule, now time.Time) (time.Time, bool) {
	if startSched == nil {
		return time.Time{}, false
	}
	lastStart, ok := startSched.Prev(now)
	if !ok || now.Sub(lastStart) > scheduleTickGraceWindow {
		return time.Time{}, false
	}
	if stopSched != nil {
		if lastStop, hasStop := stopSched.Prev(now); hasStop && !lastStop.Before(lastStart) {
			return time.Time{}, false
		}
	}
	stoppedRef, hasRef := stoppedReferenceTime(box)
	if !hasRef || !stoppedRef.Before(lastStart) {
		return time.Time{}, false
	}
	if triggered, hasTrigger := lastScheduleTriggerTime(box); hasTrigger && !triggered.Before(lastStart) {
		return time.Time{}, false
	}
	return lastStart, true
}

func stoppedReferenceTime(box *devpilotv1alpha1.DevBox) (time.Time, bool) {
	if box.Status.StoppedAt != nil && !box.Status.StoppedAt.IsZero() {
		return box.Status.StoppedAt.UTC(), true
	}
	if box.Status.NonRunningSince != nil && !box.Status.NonRunningSince.IsZero() {
		return box.Status.NonRunningSince.UTC(), true
	}
	if !box.CreationTimestamp.IsZero() {
		return box.CreationTimestamp.UTC(), true
	}
	return time.Time{}, false
}
