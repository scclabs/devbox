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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// ConditionPreempted records that the platform took the devbox back. It is
	// separate from Ready so a console can show the cause without parsing the
	// message, and it stays True until the devbox runs again.
	ConditionPreempted = devpilotv1alpha1.ConditionPreempted

	// outOfServiceTaint is what a cluster administrator or a cloud controller puts
	// on a node before evicting everything from it, which is how a reclaim
	// announces itself before the pods are actually deleted.
	outOfServiceTaint = "node.kubernetes.io/out-of-service"

	// conditionTypeTerminationTarget is the Pod condition stamped by Kueue's
	// standalone Pod integration (pkg/controller/jobs/pod) before deleting a
	// preempted or evicted Pod.
	conditionTypeTerminationTarget = corev1.PodConditionType("TerminationTarget")

	maxPreemptedPodEntries = 16_384
	preemptedPodTTL        = 5 * time.Minute
)

type preemptedPodEntry struct {
	podUID    types.UID
	expiresAt time.Time
}

func (r *DevBoxReconciler) preemptedPodCache() *boundedLRU[types.NamespacedName, preemptedPodEntry] {
	r.preemptedPodsOnce.Do(func() {
		r.preemptedPods = newBoundedLRU[types.NamespacedName, preemptedPodEntry](maxPreemptedPodEntries)
	})
	return r.preemptedPods
}

func (r *DevBoxReconciler) recordPreemptedPod(pod *corev1.Pod) {
	if r == nil || pod == nil || pod.Namespace == "" || pod.Name == "" {
		return
	}
	r.preemptedPodCache().Set(
		types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name},
		preemptedPodEntry{
			podUID:    pod.UID,
			expiresAt: timeNow().Add(preemptedPodTTL),
		},
	)
}

func (r *DevBoxReconciler) hasRecordedPreemption(box *devpilotv1alpha1.DevBox, pod *corev1.Pod) bool {
	if r == nil || box == nil {
		return false
	}
	podName := box.Status.PodName
	if podName == "" {
		return false
	}
	key := types.NamespacedName{Namespace: box.Namespace, Name: podName}
	cache := r.preemptedPodCache()
	entry, ok := cache.Get(key)
	if !ok {
		return false
	}
	if timeNow().After(entry.expiresAt) {
		cache.Delete(key)
		return false
	}
	if pod != nil && entry.podUID != "" && pod.UID != entry.podUID {
		return false
	}
	return true
}

func (r *DevBoxReconciler) clearRecordedPreemption(box *devpilotv1alpha1.DevBox) {
	if r == nil || box == nil {
		return
	}
	cache := r.preemptedPodCache()
	if box.Status.PodName != "" {
		cache.Delete(types.NamespacedName{Namespace: box.Namespace, Name: box.Status.PodName})
	}
	if defName := box.Name + PodSuffix; defName != "" && defName != box.Status.PodName {
		cache.Delete(types.NamespacedName{Namespace: box.Namespace, Name: defName})
	}
}

// eventf records an Event when the manager gave the reconciler a recorder. The
// envtest suite builds reconcilers by hand, so the recorder can be nil.
func (r *DevBoxReconciler) eventf(obj runtime.Object, eventType, reason, message string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(obj, nil, eventType, reason, reason, message)
}

// setDesiredStateStopped transitions spec.desiredState to Stopped via
// server-side apply under a dedicated fieldManager so spec and status stay
// aligned after an idle timeout or preemption while leaving all other spec
// fields untouched.
func (r *DevBoxReconciler) setDesiredStateStopped(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	if err := applyDesiredState(ctx, r.Client, box, devpilotv1alpha1.DesiredStateStopped, lifecycleFieldManager, nil); err != nil {
		return err
	}
	r.recordRVFence(box)
	return nil
}

// preempted reports whether the pod itself says the platform, scheduler, or
// Kueue reclaimed its capacity.
func preempted(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	if pod.Status.Reason == "Evicted" || pod.Status.Reason == reasonPreempted {
		return true
	}
	for _, cond := range pod.Status.Conditions {
		if (cond.Type == corev1.DisruptionTarget || cond.Type == conditionTypeTerminationTarget) &&
			cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return pod.Status.Phase == corev1.PodFailed &&
		strings.Contains(strings.ToLower(pod.Status.Message), "out of service")
}

// nodeOutOfService reports whether an administrator or a cloud controller has
// tainted the node for eviction, which is how a reclaim announces itself before
// the pods are actually deleted.
func nodeOutOfService(node *corev1.Node) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key == outOfServiceTaint && taint.Effect == corev1.TaintEffectNoExecute {
			return true
		}
	}
	return false
}

// reclaim reports whether the platform, scheduler, or Kueue took capacity back
// from this devbox, and the message to record when it did. Preemption is
// controlled by the workload's queue/priority class rather than a boolean on
// DevBox, so every queue gets the same graceful stop with stopReason=Preempted.
func (r *DevBoxReconciler) reclaim(ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod) (string, bool) {
	switch box.Status.Phase {
	case devpilotv1alpha1.PhaseRunning, devpilotv1alpha1.PhaseStarting:
	default:
		return "", false
	}
	if preempted(pod) || r.hasRecordedPreemption(box, pod) {
		return "The devbox pod was preempted or evicted; the root disk is retained", true
	}
	// The pod can vanish before the controller sees why, so the node in status
	// is the remaining evidence. A missing node reads as nothing to do: the
	// controller was not granted enough access to tell, and guessing would
	// stop devboxes on every run.
	if box.Status.NodeName == "" {
		return "", false
	}
	node := &corev1.Node{}
	if err := r.Get(ctx, client.ObjectKey{Name: box.Status.NodeName}, node); err != nil {
		return "", false
	}
	if nodeOutOfService(node) {
		return "Node " + box.Status.NodeName + " was taken out of service; the root disk is retained", true
	}
	return "", false
}

// markPreempting records an in-progress graceful stop after preemption while
// the evicted pod still exists (for example, holding a finalizer or finishing
// termination) so Phase progresses cleanly Running -> Stopping -> Stopped
// without oscillating back to Stopped while the pod is alive.
func (r *DevBoxReconciler) markPreempting(ctx context.Context, box *devpilotv1alpha1.DevBox, reason, message string, now time.Time) {
	alreadyPreempting := box.Status.Phase == devpilotv1alpha1.PhaseStopping &&
		box.Status.StopReason == devpilotv1alpha1.StopReasonPreempted
	box.Status.Phase = devpilotv1alpha1.PhaseStopping
	box.Status.StopReason = devpilotv1alpha1.StopReasonPreempted
	box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
	box.Status.PrepulledNode = ""
	box.Status.ImageCacheState = devpilotv1alpha1.ImageCacheStateNone
	clearPerPodDiagnostics(box)
	box.Status.Message = message
	r.closeMeteringSegment(ctx, box, now, devpilotv1alpha1.EndReasonPreempted)
	r.setCondition(box, ConditionReady, metav1ConditionFalse, reason, message)
	r.setCondition(box, ConditionPreempted, metav1ConditionTrue, reason, message)
	if !alreadyPreempting {
		r.eventf(box, corev1.EventTypeWarning, "Preempted", message)
		RecordLifecycleEvent(lifecycleEventPreempted)
	}
}

// markPreempted moves the devbox to Stopped with stopReason=Preempted. The root
// disk is untouched so setting desiredState back to Running resumes on the same
// overlay.
func (r *DevBoxReconciler) markPreempted(box *devpilotv1alpha1.DevBox, reason, message string) {
	alreadyPreempting := box.Status.Phase == devpilotv1alpha1.PhaseStopping &&
		box.Status.StopReason == devpilotv1alpha1.StopReasonPreempted
	now := nowUTC()
	box.Status.Phase = devpilotv1alpha1.PhaseStopped
	box.Status.StopReason = devpilotv1alpha1.StopReasonPreempted
	box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
	box.Status.StoppedAt = &now
	if box.Status.NonRunningSince == nil {
		box.Status.NonRunningSince = &now
	}
	// The devbox occupies no node while stopped; where the last segment ran is
	// already in the ledger.
	box.Status.NodeName = ""
	box.Status.PodName = ""
	box.Status.PrepulledNode = ""
	box.Status.ImageCacheState = devpilotv1alpha1.ImageCacheStateNone
	clearPerPodDiagnostics(box)
	box.Status.Message = message
	r.setCondition(box, ConditionReady, metav1ConditionFalse, reason, message)
	r.setCondition(box, ConditionPreempted, metav1ConditionTrue, reason, message)
	if !alreadyPreempting {
		r.eventf(box, corev1.EventTypeWarning, "Preempted", message)
		RecordLifecycleEvent(lifecycleEventPreempted)
	}
}
