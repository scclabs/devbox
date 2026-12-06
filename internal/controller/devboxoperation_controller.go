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
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// OperationConditionReady summarizes whether a DevBoxOperation completed.
	OperationConditionReady = devpilotv1alpha1.ConditionReady

	annotationRestoredByOperation = "devbox.scclabs.dev/restored-by-operation"

	requeueWhileOperationBusy = 5 * time.Second
)

// DevBoxOperationReconciler reconciles immutable one-shot DevBoxOperation
// records (Restart, ResetRootDisk, Rebase). Each record runs once to a terminal
// phase and never re-opens, keeping failures isolated from the DevBox's own
// status.
type DevBoxOperationReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Config Config
	// APIReader bypasses the informer cache when reading the target DevBox so
	// an operation never acts on a stale phase. Nil falls back to Client.
	APIReader client.Reader
}

// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxoperations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxoperations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxoperations/finalizers,verbs=update
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes,verbs=get;list;watch
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch

func (r *DevBoxOperationReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// Reconcile drives one DevBoxOperation to a terminal phase.
func (r *DevBoxOperationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	op := &devpilotv1alpha1.DevBoxOperation{}
	if err := r.reader().Get(ctx, req.NamespacedName, op); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !op.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	if op.Status.Phase == devpilotv1alpha1.OperationPhaseSucceeded ||
		op.Status.Phase == devpilotv1alpha1.OperationPhaseFailed {
		return r.reconcileOperationTTL(ctx, op)
	}

	original := op.DeepCopy()
	if op.Status.StartTime == nil {
		now := nowUTC()
		op.Status.StartTime = &now
	}
	op.Status.ObservedGeneration = op.Generation

	res, err := r.execute(ctx, op)
	log.V(1).Info("Reconciled DevBoxOperation", "name", op.Name, "type", op.Spec.Type, "phase", op.Status.Phase)
	if statusErr := r.patchOperationStatus(ctx, original, op); statusErr != nil {
		return res, statusErr
	}
	if op.Status.Phase == devpilotv1alpha1.OperationPhaseSucceeded ||
		op.Status.Phase == devpilotv1alpha1.OperationPhaseFailed {
		ttlRes, ttlErr := r.reconcileOperationTTL(ctx, op)
		if ttlErr != nil {
			return res, ttlErr
		}
		if ttlRes.RequeueAfter > 0 && (res.RequeueAfter == 0 || ttlRes.RequeueAfter < res.RequeueAfter) {
			res.RequeueAfter = ttlRes.RequeueAfter
		}
	}
	return res, err
}

func (r *DevBoxOperationReconciler) reconcileOperationTTL(
	ctx context.Context, op *devpilotv1alpha1.DevBoxOperation,
) (ctrl.Result, error) {
	if op.Spec.TTLSecondsAfterFinished == nil || op.Status.CompletionTime == nil {
		return ctrl.Result{}, nil
	}
	ttl := time.Duration(*op.Spec.TTLSecondsAfterFinished) * time.Second
	remaining := op.Status.CompletionTime.Add(ttl).Sub(timeNow())
	if remaining <= 0 {
		logf.FromContext(ctx).Info("Deleting expired DevBoxOperation", "operation", op.Name, "phase", op.Status.Phase)
		if err := r.Delete(ctx, op); err != nil && !isNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("delete expired devboxoperation %s: %w", op.Name, err)
		}
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: remaining}, nil
}

func (r *DevBoxOperationReconciler) execute(ctx context.Context, op *devpilotv1alpha1.DevBoxOperation) (ctrl.Result, error) {
	box := &devpilotv1alpha1.DevBox{}
	key := types.NamespacedName{Namespace: op.Namespace, Name: op.Spec.DevBoxName}
	if err := r.reader().Get(ctx, key, box); err != nil {
		if isNotFound(err) {
			r.failOperation(op, "DevBoxNotFound",
				fmt.Sprintf("devbox %s does not exist in namespace %s", op.Spec.DevBoxName, op.Namespace))
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get devbox %s: %w", op.Spec.DevBoxName, err)
	}

	if busy, err := r.operationInProgress(ctx, op); err != nil {
		return ctrl.Result{}, err
	} else if busy {
		op.Status.Phase = devpilotv1alpha1.OperationPhasePending
		op.Status.Message = fmt.Sprintf("Waiting for an earlier operation on %s to finish", box.Name)
		r.setOperationCondition(op, metav1.ConditionFalse, "Waiting", op.Status.Message)
		return ctrl.Result{RequeueAfter: requeueWhileOperationBusy}, nil
	}

	// Running is persisted before the operation touches the devbox, so a later
	// operation on the same devbox waits for it even if this controller dies
	// half way; the retry then re-runs the (idempotent) steps.
	if op.Status.Phase != devpilotv1alpha1.OperationPhaseRunning {
		before := op.DeepCopy()
		op.Status.Phase = devpilotv1alpha1.OperationPhaseRunning
		op.Status.Message = fmt.Sprintf("Running %s on devbox %s", op.Spec.Type, box.Name)
		r.setOperationCondition(op, metav1.ConditionFalse, "Running", op.Status.Message)
		if err := r.patchOperationStatus(ctx, before, op); err != nil {
			return ctrl.Result{}, err
		}
	}

	switch op.Spec.Type {
	case devpilotv1alpha1.OperationTypeRestart:
		return r.executeRestart(ctx, op, box)
	case devpilotv1alpha1.OperationTypeResetRootDisk:
		return r.executeResetRootDisk(ctx, op, box)
	case devpilotv1alpha1.OperationTypeRebase:
		return r.executeRebase(ctx, op, box)
	case devpilotv1alpha1.OperationTypeRestoreRootDisk:
		return r.executeRestoreRootDisk(ctx, op, box)
	default:
		r.failOperation(op, "UnsupportedOperation", fmt.Sprintf("unsupported operation type %q", op.Spec.Type))
		return ctrl.Result{}, nil
	}
}

func (r *DevBoxOperationReconciler) executeRestart(
	ctx context.Context, op *devpilotv1alpha1.DevBoxOperation, box *devpilotv1alpha1.DevBox,
) (ctrl.Result, error) {
	if box.Spec.DesiredState != devpilotv1alpha1.DesiredStateRunning {
		r.failOperation(op, "DevBoxNotRunning",
			fmt.Sprintf("Restart requires spec.desiredState=Running, current desiredState is %q", box.Spec.DesiredState))
		return ctrl.Result{}, nil
	}
	if box.Status.Phase != devpilotv1alpha1.PhaseRunning && box.Status.Phase != devpilotv1alpha1.PhaseFailed {
		r.failOperation(op, "DevBoxNotRunning",
			fmt.Sprintf("Restart requires a running or failed devbox, current phase is %q", box.Status.Phase))
		return ctrl.Result{}, nil
	}

	if err := r.deleteDevBoxPods(ctx, box); err != nil {
		return ctrl.Result{}, err
	}
	prepullName := box.Status.PrepullPodName
	if prepullName == "" {
		prepullName = box.Name + PrepullPodSuffix
	}
	if err := r.deleteOwnedPod(ctx, box, prepullName); err != nil {
		return ctrl.Result{}, err
	}

	before := box.DeepCopy()
	box.Status.PodName = ""
	box.Status.NodeName = ""
	box.Status.PrepulledNode = ""
	box.Status.PrepullPodName = ""
	box.Status.Phase = devpilotv1alpha1.PhasePending
	box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
	box.Status.Message = "Restarting the devbox pod"
	setDevBoxCondition(box, ConditionReady, metav1.ConditionFalse, "Restarting", box.Status.Message)
	if err := r.Status().Patch(ctx, box, client.MergeFrom(before)); err != nil {
		return ctrl.Result{}, fmt.Errorf("patch devbox %s status after restart: %w", box.Name, err)
	}

	r.succeedOperation(op, fmt.Sprintf("Restarted pod of devbox %s", box.Name))
	logf.FromContext(ctx).Info("Restarted DevBox pod", "operation", op.Name, "devbox", box.Name)
	return ctrl.Result{}, nil
}

func (r *DevBoxOperationReconciler) executeResetRootDisk(
	ctx context.Context, op *devpilotv1alpha1.DevBoxOperation, box *devpilotv1alpha1.DevBox,
) (ctrl.Result, error) {
	if !canReset(box.Status.Phase) {
		r.failOperation(op, "DevBoxNotStopped",
			fmt.Sprintf("ResetRootDisk requires a stopped or failed devbox, current phase is %q", box.Status.Phase))
		return ctrl.Result{}, nil
	}

	if err := r.deleteDevBoxPods(ctx, box); err != nil {
		return ctrl.Result{}, err
	}
	prepullName := box.Status.PrepullPodName
	if prepullName == "" {
		prepullName = box.Name + PrepullPodSuffix
	}
	if err := r.deleteOwnedPod(ctx, box, prepullName); err != nil {
		return ctrl.Result{}, err
	}

	pvcName := box.Status.RootDiskPVC
	if pvcName == "" {
		pvcName = box.Name + RootDiskPVCSuffix
	}
	if err := r.deleteOwnedPVC(ctx, box, pvcName); err != nil {
		if errors.Is(err, errResourceNotOwned) {
			r.failOperation(op, "ResourceConflict", err.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("delete root disk %s: %w", pvcName, err)
	}

	dockerPVCName := dockerDiskClaimName(box)
	if err := r.deleteOwnedPVC(ctx, box, dockerPVCName); err != nil {
		if errors.Is(err, errResourceNotOwned) {
			r.failOperation(op, "ResourceConflict", err.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("delete Docker disk %s: %w", dockerPVCName, err)
	}

	before := box.DeepCopy()
	box.Status.ActiveImage = ""
	box.Status.ActiveImageDigest = ""
	box.Status.PendingRebaseImage = ""
	box.Status.RootDiskPVC = ""
	box.Status.RootDisk = nil
	box.Status.DockerDiskPVC = ""
	box.Status.DockerDisk = nil
	box.Status.PodName = ""
	box.Status.NodeName = ""
	box.Status.LastNodeName = ""
	box.Status.PrepulledNode = ""
	box.Status.PrepullPodName = ""
	box.Status.ImageCacheState = devpilotv1alpha1.ImageCacheStateNone
	box.Status.ImageSizeBytes = 0
	box.Status.StopReason = devpilotv1alpha1.StopReasonNone
	box.Status.Phase = devpilotv1alpha1.PhasePending
	box.Status.Message = "Root disk deleted; a fresh one is provisioned from spec.image"
	removeDevBoxCondition(box, ConditionPreempted)
	removeDevBoxCondition(box, ConditionRootDiskReady)
	if err := r.Status().Patch(ctx, box, client.MergeFrom(before)); err != nil {
		return ctrl.Result{}, fmt.Errorf("patch devbox %s status after root disk reset: %w", box.Name, err)
	}

	r.succeedOperation(op, fmt.Sprintf("Deleted root disk %s of devbox %s", pvcName, box.Name))
	logf.FromContext(ctx).Info("Reset DevBox root disk", "operation", op.Name, "devbox", box.Name, "pvc", pvcName)
	return ctrl.Result{}, nil
}

func (r *DevBoxOperationReconciler) executeRebase(
	ctx context.Context, op *devpilotv1alpha1.DevBoxOperation, box *devpilotv1alpha1.DevBox,
) (ctrl.Result, error) {
	targetImage := strings.TrimSpace(op.Spec.TargetImage)
	if targetImage == "" {
		targetImage = box.Spec.Image
	}

	if err := r.deleteDevBoxPods(ctx, box); err != nil {
		return ctrl.Result{}, err
	}
	prepullName := box.Status.PrepullPodName
	if prepullName == "" {
		prepullName = box.Name + PrepullPodSuffix
	}
	if err := r.deleteOwnedPod(ctx, box, prepullName); err != nil {
		return ctrl.Result{}, err
	}

	before := box.DeepCopy()
	box.Status.PendingRebaseImage = targetImage
	box.Status.PrepulledNode = ""
	box.Status.PrepullPodName = ""
	box.Status.Message = "Rebasing the root disk onto " + targetImage
	if err := r.Status().Patch(ctx, box, client.MergeFrom(before)); err != nil {
		return ctrl.Result{}, fmt.Errorf("patch devbox %s status for rebase: %w", box.Name, err)
	}

	r.succeedOperation(op, fmt.Sprintf("Scheduled root disk rebase of devbox %s onto %s", box.Name, targetImage))
	logf.FromContext(ctx).Info("Scheduled DevBox rebase", "operation", op.Name, "devbox", box.Name, "image", targetImage)
	return ctrl.Result{}, nil
}

func (r *DevBoxOperationReconciler) executeRestoreRootDisk(
	ctx context.Context, op *devpilotv1alpha1.DevBoxOperation, box *devpilotv1alpha1.DevBox,
) (ctrl.Result, error) {
	if !canReset(box.Status.Phase) {
		r.failOperation(op, "DevBoxNotStopped",
			fmt.Sprintf("RestoreRootDisk requires a stopped or failed devbox, current phase is %q", box.Status.Phase))
		return ctrl.Result{}, nil
	}
	snapName := strings.TrimSpace(op.Spec.SnapshotName)
	if snapName == "" {
		r.failOperation(op, "SnapshotRequired", "RestoreRootDisk requires spec.snapshotName")
		return ctrl.Result{}, nil
	}
	if err := validateVolumeSnapshotForRootDisk(ctx, r.reader(), op.Namespace, snapName, effectiveRootDiskSize(box)); err != nil {
		r.failOperation(op, "SnapshotInvalid", err.Error())
		return ctrl.Result{}, nil
	}

	if err := r.deleteDevBoxPods(ctx, box); err != nil {
		return ctrl.Result{}, err
	}
	prepullName := box.Status.PrepullPodName
	if prepullName == "" {
		prepullName = box.Name + PrepullPodSuffix
	}
	if err := r.deleteOwnedPod(ctx, box, prepullName); err != nil {
		return ctrl.Result{}, err
	}

	pvcName := box.Status.RootDiskPVC
	if pvcName == "" {
		pvcName = box.Name + RootDiskPVCSuffix
	}
	storageClassOverride := ""
	if box.Status.RootDisk != nil {
		storageClassOverride = strings.TrimSpace(box.Status.RootDisk.StorageClassName)
	}

	existing := &corev1.PersistentVolumeClaim{}
	var restored *corev1.PersistentVolumeClaim
	err := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: pvcName}, existing)
	if err == nil {
		if !isOwnedByDevBox(existing, box) {
			r.failOperation(op, "ResourceConflict", fmt.Sprintf("%s: persistentvolumeclaim %s/%s", errResourceNotOwned, existing.Namespace, existing.Name))
			return ctrl.Result{}, nil
		}
		if existing.Spec.StorageClassName != nil && *existing.Spec.StorageClassName != "" {
			storageClassOverride = *existing.Spec.StorageClassName
		}
		if existing.Annotations[annotationRestoredByOperation] == op.Name && existing.DeletionTimestamp.IsZero() {
			// A previous reconcile already created the restored PVC and is
			// retrying only the DevBox/Operation status updates.
			restored = existing
		} else {
			// If the old PVC is still present (either active or terminating), remove
			// it and wait until it disappears before creating the restored PVC.
			if existing.DeletionTimestamp.IsZero() {
				if delErr := r.Delete(ctx, existing); delErr != nil && !isNotFound(delErr) {
					return ctrl.Result{}, fmt.Errorf("delete root disk %s for restore: %w", pvcName, delErr)
				}
			}
			// Re-check immediately in case deletion completed synchronously (envtest).
			check := &corev1.PersistentVolumeClaim{}
			if getErr := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: pvcName}, check); getErr == nil {
				op.Status.Message = fmt.Sprintf("Waiting for previous root disk %s to terminate before restoring snapshot %s", pvcName, snapName)
				r.setOperationCondition(op, metav1.ConditionFalse, "WaitingForPVCDelete", op.Status.Message)
				return ctrl.Result{RequeueAfter: requeueWhileOperationBusy}, nil
			} else if !isNotFound(getErr) {
				return ctrl.Result{}, fmt.Errorf("re-check deleted root disk %s: %w", pvcName, getErr)
			}
		}
	} else if !isNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("get root disk %s for restore: %w", pvcName, err)
	}

	if restored == nil {
		wanted, buildErr := buildRootDiskPVC(box, r.Scheme, r.Config, pvcName, storageClassOverride, snapName)
		if buildErr != nil {
			r.failOperation(op, "RootDiskBuildFailed", buildErr.Error())
			return ctrl.Result{}, nil
		}
		if wanted.Annotations == nil {
			wanted.Annotations = map[string]string{}
		}
		wanted.Annotations[annotationRestoredByOperation] = op.Name
		if err := r.Create(ctx, wanted); err != nil {
			if isAlreadyExists(err) {
				return ctrl.Result{RequeueAfter: requeueWhileOperationBusy}, nil
			}
			return ctrl.Result{}, fmt.Errorf("create restored root disk %s from snapshot %s: %w", pvcName, snapName, err)
		}
		restored = wanted
	}

	before := box.DeepCopy()
	box.Status.PendingRebaseImage = ""
	box.Status.RootDiskPVC = pvcName
	if restored.Spec.StorageClassName != nil && *restored.Spec.StorageClassName != "" {
		box.Status.RootDisk = &devpilotv1alpha1.RootDiskStatus{
			StorageClassName: *restored.Spec.StorageClassName,
		}
	}
	box.Status.PodName = ""
	box.Status.NodeName = ""
	box.Status.LastNodeName = ""
	box.Status.PrepulledNode = ""
	box.Status.PrepullPodName = ""
	box.Status.Message = fmt.Sprintf("Restored root disk %s from snapshot %s", pvcName, snapName)
	removeDevBoxCondition(box, ConditionPreempted)
	if err := r.Status().Patch(ctx, box, client.MergeFrom(before)); err != nil {
		return ctrl.Result{}, fmt.Errorf("patch devbox %s status after restore: %w", box.Name, err)
	}

	r.succeedOperation(op, fmt.Sprintf("Restored root disk %s of devbox %s from snapshot %s", pvcName, box.Name, snapName))
	logf.FromContext(ctx).Info("Restored DevBox root disk from snapshot", "operation", op.Name, "devbox", box.Name, "pvc", pvcName, "snapshot", snapName)
	return ctrl.Result{}, nil
}

func (r *DevBoxOperationReconciler) operationInProgress(ctx context.Context, current *devpilotv1alpha1.DevBoxOperation) (bool, error) {
	list := &devpilotv1alpha1.DevBoxOperationList{}
	if err := r.List(ctx, list, client.InNamespace(current.Namespace)); err != nil {
		return false, fmt.Errorf("list operations in %s: %w", current.Namespace, err)
	}
	for i := range list.Items {
		other := &list.Items[i]
		if other.Name == current.Name || other.Spec.DevBoxName != current.Spec.DevBoxName {
			continue
		}
		switch other.Status.Phase {
		case devpilotv1alpha1.OperationPhaseRunning:
			return true, nil
		case devpilotv1alpha1.OperationPhaseSucceeded, devpilotv1alpha1.OperationPhaseFailed:
			continue
		}
		// Unfinished operations run in creation order, so two operations created
		// together cannot both pass this check and race on the devbox.
		if createdBefore(other, current) {
			return true, nil
		}
	}
	return false, nil
}

// createdBefore orders operations by creation time, then by name.
func createdBefore(a, b *devpilotv1alpha1.DevBoxOperation) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}

func (r *DevBoxOperationReconciler) deleteDevBoxPods(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	for _, podName := range devboxPodCandidateNames(box) {
		if err := r.deleteOwnedPod(ctx, box, podName); err != nil {
			return err
		}
	}
	return nil
}

// deleteOwnedPod deletes the named pod only when it is owned by box so a
// DevBoxOperation can never be abused to delete an unrelated pod in the same namespace.
func (r *DevBoxOperationReconciler) deleteOwnedPod(ctx context.Context, box *devpilotv1alpha1.DevBox, name string) error {
	if name == "" {
		return nil
	}
	pod := &corev1.Pod{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pod); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("get pod %s: %w", name, err)
	}
	if !isOwnedByDevBox(pod, box) {
		logf.FromContext(ctx).Info("Skipped deleting unowned pod", "pod", name, "devbox", box.Name)
		return nil
	}
	if err := r.Delete(ctx, pod, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !isNotFound(err) {
		return fmt.Errorf("delete pod %s: %w", name, err)
	}
	return nil
}

// deleteOwnedPVC deletes the named PVC only when it is owned by box.
func (r *DevBoxOperationReconciler) deleteOwnedPVC(ctx context.Context, box *devpilotv1alpha1.DevBox, name string) error {
	if name == "" {
		return nil
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pvc); err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	if !isOwnedByDevBox(pvc, box) {
		return fmt.Errorf("%w: persistentvolumeclaim %s/%s", errResourceNotOwned, pvc.Namespace, pvc.Name)
	}
	if err := r.Delete(ctx, pvc); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

func (r *DevBoxOperationReconciler) succeedOperation(op *devpilotv1alpha1.DevBoxOperation, message string) {
	now := nowUTC()
	op.Status.Phase = devpilotv1alpha1.OperationPhaseSucceeded
	op.Status.Message = message
	op.Status.CompletionTime = &now
	r.setOperationCondition(op, metav1.ConditionTrue, "Succeeded", message)
}

func (r *DevBoxOperationReconciler) failOperation(op *devpilotv1alpha1.DevBoxOperation, reason, message string) {
	now := nowUTC()
	op.Status.Phase = devpilotv1alpha1.OperationPhaseFailed
	op.Status.Message = message
	op.Status.CompletionTime = &now
	r.setOperationCondition(op, metav1.ConditionFalse, reason, message)
}

func (r *DevBoxOperationReconciler) setOperationCondition(
	op *devpilotv1alpha1.DevBoxOperation, status metav1.ConditionStatus, reason, message string,
) {
	now := metav1.NewTime(timeNow())
	for i := range op.Status.Conditions {
		cond := &op.Status.Conditions[i]
		if cond.Type != OperationConditionReady {
			continue
		}
		if cond.Status != status {
			cond.LastTransitionTime = now
		}
		cond.Status = status
		cond.Reason = reason
		cond.Message = message
		cond.ObservedGeneration = op.Generation
		return
	}
	op.Status.Conditions = append(op.Status.Conditions, metav1.Condition{
		Type:               OperationConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: op.Generation,
		LastTransitionTime: now,
	})
}

func (r *DevBoxOperationReconciler) patchOperationStatus(
	ctx context.Context, before, after *devpilotv1alpha1.DevBoxOperation,
) error {
	base := after.DeepCopy()
	base.Status = before.Status
	if err := r.Status().Patch(ctx, after, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch DevBoxOperation status: %w", err)
	}
	return nil
}

func removeDevBoxCondition(box *devpilotv1alpha1.DevBox, condType string) {
	kept := box.Status.Conditions[:0]
	for _, cond := range box.Status.Conditions {
		if cond.Type != condType {
			kept = append(kept, cond)
		}
	}
	box.Status.Conditions = kept
}

func setDevBoxCondition(
	box *devpilotv1alpha1.DevBox, condType string, status metav1.ConditionStatus, reason, message string,
) {
	now := metav1.NewTime(timeNow())
	for i := range box.Status.Conditions {
		cond := &box.Status.Conditions[i]
		if cond.Type != condType {
			continue
		}
		if cond.Status != status {
			cond.LastTransitionTime = now
		}
		cond.Status = status
		cond.Reason = reason
		cond.Message = message
		cond.ObservedGeneration = box.Generation
		return
	}
	box.Status.Conditions = append(box.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: box.Generation,
		LastTransitionTime: now,
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *DevBoxOperationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&devpilotv1alpha1.DevBoxOperation{}).
		Named("devboxoperation").
		Complete(r)
}
