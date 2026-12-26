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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/policy"
)

const (
	// OperationConditionReady summarizes whether a DevBoxOperation completed.
	OperationConditionReady = devpilotv1alpha1.ConditionReady

	annotationRestoredByOperation  = "devbox.scclabs.dev/restored-by-operation"
	annotationSnapshotOperation    = "devbox.scclabs.dev/snapshot-operation"
	annotationSnapshotOperationUID = "devbox.scclabs.dev/snapshot-operation-uid"

	reasonDevBoxNotStopped      = "DevBoxNotStopped"
	reasonSnapshotAlreadyExists = "SnapshotAlreadyExists"

	maxSnapshotNameLen        = 253
	requeueWhileOperationBusy = 5 * time.Second
)

// DevBoxOperationReconciler reconciles immutable one-shot DevBoxOperation
// records (Restart, ResetRootDisk, Rebase, RestoreRootDisk, Snapshot). Each
// record runs once to a terminal phase and never re-opens, keeping failures
// isolated from the DevBox's own status.
type DevBoxOperationReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Config Config
	// APIReader bypasses the informer cache when reading the target DevBox so
	// an operation never acts on a stale phase. Nil falls back to Client.
	APIReader client.Reader
	// Flusher pushes a running DevBox's page cache to its root disk before an
	// online Snapshot operation. Nil skips flushing (tests); production wires
	// the exec-based flusher.
	Flusher RootDiskFlusher
	// OnDevBoxPatched notifies DevBoxReconciler's rvFence after out-of-band
	// DevBox status patches so cache-first reads never see stale pre-op status.
	OnDevBoxPatched func(*devpilotv1alpha1.DevBox)
	// UseFieldIndex enables O(1) indexed lookups via RegisterFieldIndexes.
	UseFieldIndex bool
	// MaxConcurrentReconciles controls worker concurrency; <=0 defaults to 10.
	MaxConcurrentReconciles int
}

// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxoperations,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxoperations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes,verbs=get;list;watch
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=pods/exec,verbs=create
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots/status,verbs=get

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

	res, err := r.execute(ctx, original, op)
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
	return reconcileFinishedTTL(
		ctx, r.Client, op, "DevBoxOperation", string(op.Status.Phase),
		op.Spec.TTLSecondsAfterFinished, op.Status.CompletionTime,
	)
}

func (r *DevBoxOperationReconciler) execute(
	ctx context.Context, original, op *devpilotv1alpha1.DevBoxOperation,
) (ctrl.Result, error) {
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

	if op.Spec.Type == devpilotv1alpha1.OperationTypeResetRootDisk ||
		op.Spec.Type == devpilotv1alpha1.OperationTypeRestoreRootDisk ||
		op.Spec.Type == devpilotv1alpha1.OperationTypeRebase {
		if activeCommit, commitErr := findActiveRootDiskCommit(ctx, r.Client, r.APIReader, r.UseFieldIndex, op.Namespace, box.Name, false); commitErr != nil {
			return ctrl.Result{}, commitErr
		} else if activeCommit != nil {
			op.Status.Phase = devpilotv1alpha1.OperationPhasePending
			op.Status.Message = fmt.Sprintf("Waiting for active DevBoxCommit %s on %s to finish", activeCommit.Name, box.Name)
			r.setOperationCondition(op, metav1.ConditionFalse, "WaitingForCommit", op.Status.Message)
			return ctrl.Result{RequeueAfter: requeueWhileOperationBusy}, nil
		}
	}

	switch op.Spec.Type {
	case devpilotv1alpha1.OperationTypeRestart:
		return r.executeRestart(ctx, original, op, box)
	case devpilotv1alpha1.OperationTypeResetRootDisk:
		return r.executeResetRootDisk(ctx, original, op, box)
	case devpilotv1alpha1.OperationTypeRebase:
		return r.executeRebase(ctx, original, op, box)
	case devpilotv1alpha1.OperationTypeRestoreRootDisk:
		return r.executeRestoreRootDisk(ctx, original, op, box)
	case devpilotv1alpha1.OperationTypeSnapshot:
		return r.executeSnapshot(ctx, original, op, box)
	default:
		r.failOperation(op, "UnsupportedOperation", fmt.Sprintf("unsupported operation type %q", op.Spec.Type))
		return ctrl.Result{}, nil
	}
}

// markOperationRunning persists Phase=Running (along with StartTime and
// ObservedGeneration) once preconditions pass and before mutating the DevBox
// so concurrent operations queue behind it and retries of a transient
// status-patch failure recognize that the initial phase gate was already satisfied.
func (r *DevBoxOperationReconciler) markOperationRunning(
	ctx context.Context, original, op *devpilotv1alpha1.DevBoxOperation, box *devpilotv1alpha1.DevBox,
) error {
	if op.Status.Phase == devpilotv1alpha1.OperationPhaseRunning {
		return nil
	}
	op.Status.Phase = devpilotv1alpha1.OperationPhaseRunning
	op.Status.Message = fmt.Sprintf("Running %s on devbox %s", op.Spec.Type, box.Name)
	r.setOperationCondition(op, metav1.ConditionFalse, "Running", op.Status.Message)
	if err := r.patchOperationStatus(ctx, original, op); err != nil {
		return err
	}
	original.Status = *op.Status.DeepCopy()
	return nil
}

func (r *DevBoxOperationReconciler) notifyDevBoxPatched(box *devpilotv1alpha1.DevBox) {
	if r.OnDevBoxPatched != nil && box != nil {
		r.OnDevBoxPatched(box)
	}
}

func (r *DevBoxOperationReconciler) ensureOperationDevBoxLabel(
	ctx context.Context, op *devpilotv1alpha1.DevBoxOperation, boxName string,
) error {
	if boxName == "" || op.Labels[LabelDevBoxName] == boxName {
		return nil
	}
	before := op.DeepCopy()
	patched := op.DeepCopy()
	if patched.Labels == nil {
		patched.Labels = map[string]string{}
	}
	patched.Labels[LabelDevBoxName] = boxName
	if err := r.Patch(ctx, patched, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("label devboxoperation %s with devbox %s: %w", op.Name, boxName, err)
	}
	op.Labels = patched.Labels
	op.ResourceVersion = patched.ResourceVersion
	return nil
}

func (r *DevBoxOperationReconciler) executeRestart(
	ctx context.Context, original, op *devpilotv1alpha1.DevBoxOperation, box *devpilotv1alpha1.DevBox,
) (ctrl.Result, error) {
	alreadyApplying := op.Status.Phase == devpilotv1alpha1.OperationPhaseRunning
	if alreadyApplying {
		if box.Status.Phase == devpilotv1alpha1.PhasePending ||
			(box.Status.Phase == devpilotv1alpha1.PhaseStarting && box.Status.PodName == "") {
			r.succeedOperation(op, fmt.Sprintf("Restarted pod of devbox %s", box.Name))
			return ctrl.Result{}, nil
		}
		if pod, err := findDevBoxPod(ctx, r.reader(), box); err == nil &&
			pod != nil && op.Status.StartTime != nil && pod.CreationTimestamp.After(op.Status.StartTime.Time) {
			r.succeedOperation(op, fmt.Sprintf("Restarted pod of devbox %s", box.Name))
			return ctrl.Result{}, nil
		}
	} else {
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
		if err := r.markOperationRunning(ctx, original, op, box); err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := r.ensureOperationDevBoxLabel(ctx, op, box.Name); err != nil {
		return ctrl.Result{}, err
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

	if err := r.patchDevBoxStatusWithRetry(ctx, box, func(target *devpilotv1alpha1.DevBox) {
		target.Status.PodName = ""
		target.Status.NodeName = ""
		target.Status.PrepulledNode = ""
		target.Status.PrepullPodName = ""
		target.Status.Phase = devpilotv1alpha1.PhasePending
		target.Status.StartingStep = devpilotv1alpha1.StartingStepNone
		target.Status.Message = "Restarting the devbox pod"
		clearPerPodDiagnostics(target)
		setDevBoxCondition(target, ConditionReady, metav1.ConditionFalse, "Restarting", target.Status.Message)
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("patch devbox %s status after restart: %w", box.Name, err)
	}

	r.succeedOperation(op, fmt.Sprintf("Restarted pod of devbox %s", box.Name))
	logf.FromContext(ctx).Info("Restarted DevBox pod", "operation", op.Name, "devbox", box.Name)
	return ctrl.Result{}, nil
}

func (r *DevBoxOperationReconciler) executeResetRootDisk(
	ctx context.Context, original, op *devpilotv1alpha1.DevBoxOperation, box *devpilotv1alpha1.DevBox,
) (ctrl.Result, error) {
	pvcName := box.Status.RootDiskPVC
	if pvcName == "" {
		pvcName = box.Name + RootDiskPVCSuffix
	}
	alreadyApplying := op.Status.Phase == devpilotv1alpha1.OperationPhaseRunning
	if alreadyApplying {
		// If a previous reconcile already deleted the disk and transitioned the
		// DevBox to Pending (or it progressed to Starting/Running) before
		// persisting op.Status.Phase=Succeeded, do not fail or re-delete.
		if !canReset(box.Status.Phase) {
			r.succeedOperation(op, fmt.Sprintf("Deleted root disk %s of devbox %s", pvcName, box.Name))
			return ctrl.Result{}, nil
		}
	} else {
		if !canReset(box.Status.Phase) {
			r.failOperation(op, reasonDevBoxNotStopped,
				fmt.Sprintf("ResetRootDisk requires a stopped or failed devbox, current phase is %q", box.Status.Phase))
			return ctrl.Result{}, nil
		}
		if err := r.markOperationRunning(ctx, original, op, box); err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := r.ensureOperationDevBoxLabel(ctx, op, box.Name); err != nil {
		return ctrl.Result{}, err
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

	if err := r.deleteOwnedPVC(ctx, box, pvcName); err != nil {
		if errors.Is(err, errResourceNotOwned) {
			r.failOperation(op, reasonResourceConflict, err.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("delete root disk %s: %w", pvcName, err)
	}

	dockerPVCName := dockerDiskClaimName(box)
	if err := r.deleteOwnedPVC(ctx, box, dockerPVCName); err != nil {
		if errors.Is(err, errResourceNotOwned) {
			r.failOperation(op, reasonResourceConflict, err.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("delete Docker disk %s: %w", dockerPVCName, err)
	}

	// Wait until both the root disk PVC and Docker data disk PVC have fully
	// disappeared (including kubernetes.io/pvc-protection finalizer removal)
	// before transitioning the DevBox to Pending so DevBoxReconciler never
	// attaches a fresh Pod to a Terminating old PVC.
	for _, checkPVCName := range []string{pvcName, dockerPVCName} {
		if checkPVCName == "" {
			continue
		}
		check := &corev1.PersistentVolumeClaim{}
		if getErr := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: checkPVCName}, check); getErr == nil {
			op.Status.Message = fmt.Sprintf("Waiting for disk %s of devbox %s to terminate", checkPVCName, box.Name)
			r.setOperationCondition(op, metav1.ConditionFalse, "WaitingForPVCDelete", op.Status.Message)
			return ctrl.Result{RequeueAfter: requeueWhileOperationBusy}, nil
		} else if !isNotFound(getErr) {
			return ctrl.Result{}, fmt.Errorf("re-check deleted disk %s: %w", checkPVCName, getErr)
		}
	}

	if err := r.patchDevBoxStatusWithRetry(ctx, box, func(target *devpilotv1alpha1.DevBox) {
		target.Status.ActiveImage = ""
		target.Status.ActiveImageDigest = ""
		target.Status.PendingRebaseImage = ""
		target.Status.RootDiskPVC = ""
		target.Status.RootDisk = nil
		target.Status.DockerDiskPVC = ""
		target.Status.DockerDisk = nil
		target.Status.PodName = ""
		target.Status.NodeName = ""
		target.Status.LastNodeName = ""
		target.Status.PrepulledNode = ""
		target.Status.PrepullPodName = ""
		target.Status.ImageCacheState = devpilotv1alpha1.ImageCacheStateNone
		target.Status.ImageSizeBytes = 0
		target.Status.StopReason = devpilotv1alpha1.StopReasonNone
		target.Status.Phase = devpilotv1alpha1.PhasePending
		target.Status.Message = "Root disk deleted; a fresh one is provisioned from spec.image"
		clearAllDiskDiagnostics(target)
		removeDevBoxCondition(target, ConditionPreempted)
		removeDevBoxCondition(target, ConditionRootDiskReady)
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("patch devbox %s status after root disk reset: %w", box.Name, err)
	}

	r.succeedOperation(op, fmt.Sprintf("Deleted root disk %s of devbox %s", pvcName, box.Name))
	logf.FromContext(ctx).Info("Reset DevBox root disk", "operation", op.Name, "devbox", box.Name, "pvc", pvcName)
	return ctrl.Result{}, nil
}

func (r *DevBoxOperationReconciler) executeRebase(
	ctx context.Context, original, op *devpilotv1alpha1.DevBoxOperation, box *devpilotv1alpha1.DevBox,
) (ctrl.Result, error) {
	targetImage := strings.TrimSpace(op.Spec.TargetImage)
	if targetImage == "" {
		resolved, err := r.resolveEffectiveBoxImage(ctx, box)
		if err != nil {
			if isNotFound(err) {
				r.failOperation(op, reasonTemplateNotFound, err.Error())
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
		targetImage = resolved
	}
	if targetImage == "" {
		r.failOperation(op, "TargetImageRequired",
			fmt.Sprintf("Rebase requires spec.targetImage when devbox %s has no resolved base image", box.Name))
		return ctrl.Result{}, nil
	}
	if err := validateImageAllowed(r.Config, targetImage); err != nil {
		r.failOperation(op, reasonImageRegistryForbidden, err.Error())
		return ctrl.Result{}, nil
	}
	alreadyApplying := op.Status.Phase == devpilotv1alpha1.OperationPhaseRunning
	if alreadyApplying {
		// Retry idempotency: if a previous reconcile already initiated the
		// rebase (and either a post-StartTime Pod is already running/adopted
		// targetImage, or PendingRebaseImage is already set with no old Pod
		// left to delete), complete the operation without re-arming
		// PendingRebaseImage or deleting the new Pod (which would double-wipe upper/).
		pod, podErr := findDevBoxPod(ctx, r.reader(), box)
		if podErr != nil {
			return ctrl.Result{}, fmt.Errorf("check devbox %s pod during rebase retry: %w", box.Name, podErr)
		}
		if box.Status.PendingRebaseImage == "" && box.Status.ActiveImage == targetImage {
			if pod == nil || op.Status.StartTime == nil || !pod.CreationTimestamp.Before(op.Status.StartTime) {
				r.succeedOperation(op, fmt.Sprintf("Scheduled root disk rebase of devbox %s onto %s", box.Name, targetImage))
				return ctrl.Result{}, nil
			}
		}
		if box.Status.PendingRebaseImage == targetImage {
			if pod == nil || (op.Status.StartTime != nil && pod.CreationTimestamp.After(op.Status.StartTime.Time)) {
				r.succeedOperation(op, fmt.Sprintf("Scheduled root disk rebase of devbox %s onto %s", box.Name, targetImage))
				return ctrl.Result{}, nil
			}
		}
	} else {
		if err := r.markOperationRunning(ctx, original, op, box); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Persist PendingRebaseImage BEFORE deleting the running Pod so the
	// Pod-delete watch event wakes DevBoxReconciler into the rebase path
	// instead of racing to recreate a Pod on the old base image.
	if err := r.patchDevBoxStatusWithRetry(ctx, box, func(target *devpilotv1alpha1.DevBox) {
		target.Status.PendingRebaseImage = targetImage
		target.Status.PrepulledNode = ""
		target.Status.PrepullPodName = ""
		target.Status.Message = "Rebasing the root disk onto " + targetImage
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("patch devbox %s status for rebase: %w", box.Name, err)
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

	r.succeedOperation(op, fmt.Sprintf("Scheduled root disk rebase of devbox %s onto %s", box.Name, targetImage))
	logf.FromContext(ctx).Info("Scheduled DevBox rebase", "operation", op.Name, "devbox", box.Name, "image", targetImage)
	return ctrl.Result{}, nil
}

func (r *DevBoxOperationReconciler) executeRestoreRootDisk(
	ctx context.Context, original, op *devpilotv1alpha1.DevBoxOperation, box *devpilotv1alpha1.DevBox,
) (ctrl.Result, error) {
	pvcName := box.Status.RootDiskPVC
	if pvcName == "" {
		pvcName = box.Name + RootDiskPVCSuffix
	}
	snapName := strings.TrimSpace(op.Spec.SnapshotName)

	// Retry safety: if this operation already created the restored PVC before
	// a transient status-patch failure, finish cleanly instead of failing the
	// initial phase gate on the already-transitioned Pending/Starting DevBox.
	existingPVC := &corev1.PersistentVolumeClaim{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: pvcName}, existingPVC); err == nil {
		if isOwnedByDevBox(existingPVC, box) &&
			existingPVC.DeletionTimestamp.IsZero() &&
			existingPVC.Annotations[annotationRestoredByOperation] == op.Name {
			if canReset(box.Status.Phase) {
				if err := r.patchBoxStatusAfterRestore(ctx, box, existingPVC, pvcName, snapName); err != nil {
					return ctrl.Result{}, err
				}
			}
			r.succeedOperation(op, fmt.Sprintf("Restored root disk %s of devbox %s from snapshot %s", pvcName, box.Name, snapName))
			return ctrl.Result{}, nil
		}
	} else if !isNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("get root disk %s for restore: %w", pvcName, err)
	}

	alreadyApplying := op.Status.Phase == devpilotv1alpha1.OperationPhaseRunning
	if !alreadyApplying && !canReset(box.Status.Phase) {
		r.failOperation(op, reasonDevBoxNotStopped,
			fmt.Sprintf("RestoreRootDisk requires a stopped or failed devbox, current phase is %q", box.Status.Phase))
		return ctrl.Result{}, nil
	}
	if snapName == "" {
		r.failOperation(op, "SnapshotRequired", "RestoreRootDisk requires spec.snapshotName")
		return ctrl.Result{}, nil
	}
	if r.RESTMapper() != nil && !snapshotAPIAvailable(r.RESTMapper()) {
		r.failOperation(op, "SnapshotAPIUnavailable",
			"VolumeSnapshot CRD (snapshot.storage.k8s.io/v1) is not installed in this cluster")
		return ctrl.Result{}, nil
	}
	effective, err := ResolveEffectiveDevBox(ctx, r.reader(), box)
	if err != nil {
		if isNotFound(err) {
			r.failOperation(op, reasonTemplateNotFound, err.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if err := validateVolumeSnapshotForRootDisk(ctx, r.reader(), op.Namespace, snapName, effectiveRootDiskSize(effective)); err != nil {
		r.failOperation(op, "SnapshotInvalid", err.Error())
		return ctrl.Result{}, nil
	}
	if mismatch, err := validateRestoreSnapshotBaseDigest(ctx, r.reader(), op.Namespace, snapName, box.Status.ActiveImageDigest); err != nil {
		return ctrl.Result{}, err
	} else if mismatch != "" {
		r.failOperation(op, "SnapshotBaseImageMismatch", mismatch)
		return ctrl.Result{}, nil
	}
	if err := r.markOperationRunning(ctx, original, op, box); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.ensureOperationDevBoxLabel(ctx, op, box.Name); err != nil {
		return ctrl.Result{}, err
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

	storageClassOverride := ""
	if box.Status.RootDisk != nil {
		storageClassOverride = strings.TrimSpace(box.Status.RootDisk.StorageClassName)
	}

	restored, res, done, err := r.replaceRootDiskPVC(ctx, op, box, effective, pvcName, snapName, storageClassOverride)
	if err != nil || done {
		return res, err
	}

	if err := r.patchBoxStatusAfterRestore(ctx, box, restored, pvcName, snapName); err != nil {
		return ctrl.Result{}, err
	}

	r.succeedOperation(op, fmt.Sprintf("Restored root disk %s of devbox %s from snapshot %s", pvcName, box.Name, snapName))
	logf.FromContext(ctx).Info("Restored DevBox root disk from snapshot", "operation", op.Name, "devbox", box.Name, "pvc", pvcName, "snapshot", snapName)
	return ctrl.Result{}, nil
}

func (r *DevBoxOperationReconciler) patchDevBoxStatusWithRetry(
	ctx context.Context,
	box *devpilotv1alpha1.DevBox,
	mutate func(target *devpilotv1alpha1.DevBox),
) error {
	key := client.ObjectKeyFromObject(box)
	current := box
	first := true
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if !first {
			fresh := &devpilotv1alpha1.DevBox{}
			if getErr := r.reader().Get(ctx, key, fresh); getErr != nil {
				return getErr
			}
			current = fresh
		}
		first = false
		before := current.DeepCopy()
		mutate(current)
		return r.Status().Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		return err
	}
	*box = *current
	r.notifyDevBoxPatched(box)
	return nil
}

func (r *DevBoxOperationReconciler) patchBoxStatusAfterRestore(
	ctx context.Context,
	box *devpilotv1alpha1.DevBox,
	restored *corev1.PersistentVolumeClaim,
	pvcName, snapName string,
) error {
	if err := r.patchDevBoxStatusWithRetry(ctx, box, func(target *devpilotv1alpha1.DevBox) {
		target.Status.PendingRebaseImage = ""
		target.Status.RootDiskPVC = pvcName
		if restored != nil && restored.Spec.StorageClassName != nil && *restored.Spec.StorageClassName != "" {
			target.Status.RootDisk = &devpilotv1alpha1.RootDiskStatus{
				StorageClassName: *restored.Spec.StorageClassName,
			}
		}
		target.Status.PodName = ""
		target.Status.NodeName = ""
		target.Status.LastNodeName = ""
		target.Status.PrepulledNode = ""
		target.Status.PrepullPodName = ""
		target.Status.Phase = devpilotv1alpha1.PhasePending
		target.Status.Message = fmt.Sprintf("Restored root disk %s from snapshot %s", pvcName, snapName)
		clearAllDiskDiagnostics(target)
		removeDevBoxCondition(target, ConditionPreempted)
		removeDevBoxCondition(target, ConditionRootDiskReady)
	}); err != nil {
		return fmt.Errorf("patch devbox %s status after restore: %w", box.Name, err)
	}
	return nil
}

func (r *DevBoxOperationReconciler) replaceRootDiskPVC(
	ctx context.Context,
	op *devpilotv1alpha1.DevBoxOperation,
	box *devpilotv1alpha1.DevBox,
	effective *devpilotv1alpha1.DevBox,
	pvcName, snapName, storageClassOverride string,
) (*corev1.PersistentVolumeClaim, ctrl.Result, bool, error) {
	existing := &corev1.PersistentVolumeClaim{}
	err := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: pvcName}, existing)
	if err == nil {
		if !isOwnedByDevBox(existing, box) {
			r.failOperation(op, reasonResourceConflict, fmt.Sprintf("%s: persistentvolumeclaim %s/%s", errResourceNotOwned, existing.Namespace, existing.Name))
			return nil, ctrl.Result{}, true, nil
		}
		if existing.Spec.StorageClassName != nil && *existing.Spec.StorageClassName != "" {
			storageClassOverride = *existing.Spec.StorageClassName
		}
		if existing.Annotations[annotationRestoredByOperation] == op.Name && existing.DeletionTimestamp.IsZero() {
			// A previous reconcile already created the restored PVC and is
			// retrying only the DevBox/Operation status updates.
			return existing, ctrl.Result{}, false, nil
		}
		// If the old PVC is still present (either active or terminating), remove
		// it and wait until it disappears before creating the restored PVC.
		if existing.DeletionTimestamp.IsZero() {
			if delErr := r.Delete(ctx, existing); delErr != nil && !isNotFound(delErr) {
				return nil, ctrl.Result{}, false, fmt.Errorf("delete root disk %s for restore: %w", pvcName, delErr)
			}
		}
		// Re-check immediately in case deletion completed synchronously (envtest).
		check := &corev1.PersistentVolumeClaim{}
		if getErr := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: pvcName}, check); getErr == nil {
			op.Status.Message = fmt.Sprintf("Waiting for previous root disk %s to terminate before restoring snapshot %s", pvcName, snapName)
			r.setOperationCondition(op, metav1.ConditionFalse, "WaitingForPVCDelete", op.Status.Message)
			return nil, ctrl.Result{RequeueAfter: requeueWhileOperationBusy}, true, nil
		} else if !isNotFound(getErr) {
			return nil, ctrl.Result{}, false, fmt.Errorf("re-check deleted root disk %s: %w", pvcName, getErr)
		}
	} else if !isNotFound(err) {
		return nil, ctrl.Result{}, false, fmt.Errorf("get root disk %s for restore: %w", pvcName, err)
	}

	wanted, buildErr := buildRootDiskPVC(effective, r.Scheme, r.Config, pvcName, storageClassOverride, snapName)
	if buildErr != nil {
		r.failOperation(op, "RootDiskBuildFailed", buildErr.Error())
		return nil, ctrl.Result{}, true, nil
	}
	if wanted.Annotations == nil {
		wanted.Annotations = map[string]string{}
	}
	wanted.Annotations[annotationRestoredByOperation] = op.Name
	if err := r.Create(ctx, wanted); err != nil {
		if isAlreadyExists(err) {
			return nil, ctrl.Result{RequeueAfter: requeueWhileOperationBusy}, true, nil
		}
		return nil, ctrl.Result{}, false, fmt.Errorf("create restored root disk %s from snapshot %s: %w", pvcName, snapName, err)
	}
	return wanted, ctrl.Result{}, false, nil
}

func (r *DevBoxOperationReconciler) executeSnapshot(
	ctx context.Context, original, op *devpilotv1alpha1.DevBoxOperation, box *devpilotv1alpha1.DevBox,
) (ctrl.Result, error) {
	if r.RESTMapper() != nil && !snapshotAPIAvailable(r.RESTMapper()) {
		r.failOperation(op, "SnapshotAPIUnavailable",
			"VolumeSnapshot CRD (snapshot.storage.k8s.io/v1) is not installed in this cluster")
		return ctrl.Result{}, nil
	}
	if err := r.markOperationRunning(ctx, original, op, box); err != nil {
		return ctrl.Result{}, err
	}

	snapName := snapshotOperationTargetName(op, box)
	snapKey := types.NamespacedName{Namespace: op.Namespace, Name: snapName}

	existing := &snapshotv1.VolumeSnapshot{}
	switch err := r.reader().Get(ctx, snapKey, existing); {
	case err == nil:
		return r.reconcileExistingSnapshot(ctx, op, box, existing)
	case !isNotFound(err):
		return ctrl.Result{}, fmt.Errorf("get volume snapshot %s/%s: %w", op.Namespace, snapName, err)
	}

	pvcName := rootDiskClaimName(box)
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.reader().Get(ctx, types.NamespacedName{Namespace: box.Namespace, Name: pvcName}, pvc); err != nil {
		if isNotFound(err) {
			r.failOperation(op, "RootDiskMissing",
				fmt.Sprintf("root disk claim %s of devbox %s does not exist", pvcName, box.Name))
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get root disk claim %s: %w", pvcName, err)
	}
	if !isOwnedByDevBox(pvc, box) {
		r.failOperation(op, reasonResourceConflict,
			fmt.Sprintf("%s: persistentvolumeclaim %s/%s", errResourceNotOwned, pvc.Namespace, pvc.Name))
		return ctrl.Result{}, nil
	}

	storageClass := effectiveSnapshotStorageClass(pvc, box, r.Config)
	snapClass, err := r.Config.SnapshotClass(storageClass)
	if err != nil {
		r.failOperation(op, "SnapshotClassUnavailable",
			fmt.Sprintf("cannot snapshot root disk %s of devbox %s: %v", pvcName, box.Name, err))
		return ctrl.Result{}, nil
	}

	if done, err := r.prepareSnapshotConsistency(ctx, op, box, pvc, storageClass); err != nil || done {
		return ctrl.Result{}, err
	}

	baseImage := strings.TrimSpace(box.Status.ActiveImage)
	if baseImage == "" {
		if resolved, resolveErr := r.resolveEffectiveBoxImage(ctx, box); resolveErr == nil {
			baseImage = resolved
		}
	}
	annotations := map[string]string{
		annotationSnapshotOperation: op.Name,
	}
	if op.UID != "" {
		annotations[annotationSnapshotOperationUID] = string(op.UID)
	}
	if baseImage != "" {
		annotations[devpilotv1alpha1.AnnotationSnapshotBaseImage] = baseImage
	}
	if digest := strings.TrimSpace(box.Status.ActiveImageDigest); digest != "" {
		annotations[devpilotv1alpha1.AnnotationSnapshotBaseDigest] = digest
	}

	// Intentionally omit OwnerReferences so the created VolumeSnapshot outlives
	// op.Spec.TTLSecondsAfterFinished and can be used for backup or CoW cloning.
	// LabelManagedBy keeps it visible to the scoped VolumeSnapshot informer.
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapName,
			Namespace: op.Namespace,
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: box.Name,
			},
			Annotations: annotations,
		},
		Spec: snapshotv1.VolumeSnapshotSpec{
			VolumeSnapshotClassName: &snapClass,
			Source: snapshotv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: &pvcName,
			},
		},
	}
	if err := r.Create(ctx, snap); err != nil {
		if isAlreadyExists(err) {
			if getErr := r.reader().Get(ctx, snapKey, existing); getErr == nil {
				return r.reconcileExistingSnapshot(ctx, op, box, existing)
			} else if !isNotFound(getErr) {
				return ctrl.Result{}, fmt.Errorf("re-read existing volume snapshot %s/%s: %w", op.Namespace, snapName, getErr)
			}
			return ctrl.Result{RequeueAfter: requeueWhileOperationBusy}, nil
		}
		if apierrors.IsInvalid(err) {
			r.failOperation(op, "SnapshotInvalid", err.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("create volume snapshot %s/%s: %w", op.Namespace, snapName, err)
	}

	op.Status.SnapshotName = snapName
	op.Status.Message = fmt.Sprintf("Waiting for volume snapshot %s to become ready", snapName)
	r.setOperationCondition(op, metav1.ConditionFalse, "Snapshotting", op.Status.Message)
	logf.FromContext(ctx).Info("Created DevBox root disk snapshot",
		"operation", op.Name, "devbox", box.Name, "snapshot", snapName, "class", snapClass)
	return ctrl.Result{}, nil
}

func (r *DevBoxOperationReconciler) reconcileExistingSnapshot(
	ctx context.Context,
	op *devpilotv1alpha1.DevBoxOperation,
	box *devpilotv1alpha1.DevBox,
	existing *snapshotv1.VolumeSnapshot,
) (ctrl.Result, error) {
	owned := existing.Annotations[annotationSnapshotOperation] == op.Name &&
		existing.Labels[LabelDevBoxName] == box.Name &&
		(op.UID == "" || existing.Annotations[annotationSnapshotOperationUID] == string(op.UID))
	if !owned {
		r.failOperation(op, reasonSnapshotAlreadyExists,
			fmt.Sprintf("volume snapshot %s/%s already exists and was not created by operation %s",
				existing.Namespace, existing.Name, op.Name))
		return ctrl.Result{}, nil
	}
	op.Status.SnapshotName = existing.Name
	if existing.Status != nil && existing.Status.ReadyToUse != nil && *existing.Status.ReadyToUse {
		r.succeedOperation(op, fmt.Sprintf("Created volume snapshot %s of devbox %s", existing.Name, box.Name))
		logf.FromContext(ctx).Info("Completed DevBox root disk snapshot",
			"operation", op.Name, "devbox", box.Name, "snapshot", existing.Name)
		return ctrl.Result{}, nil
	}
	if existing.Status != nil && existing.Status.Error != nil {
		errMsg := "unknown snapshot error"
		if existing.Status.Error.Message != nil && strings.TrimSpace(*existing.Status.Error.Message) != "" {
			errMsg = strings.TrimSpace(*existing.Status.Error.Message)
		}
		r.failOperation(op, "SnapshotFailed", fmt.Sprintf("volume snapshot %s failed: %s", existing.Name, errMsg))
		return ctrl.Result{}, nil
	}
	op.Status.Message = fmt.Sprintf("Waiting for volume snapshot %s to become ready", existing.Name)
	r.setOperationCondition(op, metav1.ConditionFalse, "Snapshotting", op.Status.Message)
	return ctrl.Result{}, nil
}

func (r *DevBoxOperationReconciler) resolveEffectiveBoxImage(
	ctx context.Context, box *devpilotv1alpha1.DevBox,
) (string, error) {
	if img := strings.TrimSpace(box.Spec.Image); img != "" {
		return img, nil
	}
	if box.Spec.TemplateRef != nil && strings.TrimSpace(box.Spec.TemplateRef.Name) != "" {
		effective, err := ResolveEffectiveDevBox(ctx, r.reader(), box)
		if err != nil {
			return "", err
		}
		if img := strings.TrimSpace(effective.Spec.Image); img != "" {
			return img, nil
		}
	}
	return strings.TrimSpace(box.Status.ActiveImage), nil
}

func validateRestoreSnapshotBaseDigest(
	ctx context.Context, reader client.Reader, namespace, snapName, activeDigest string,
) (string, error) {
	active := policy.NormalizeDigest(activeDigest)
	if active == "" || reader == nil {
		return "", nil
	}
	snap := &snapshotv1.VolumeSnapshot{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: snapName}, snap); err != nil {
		return "", fmt.Errorf("get volume snapshot %s/%s: %w", namespace, snapName, err)
	}
	snapDigest := policy.NormalizeDigest(snap.Annotations[devpilotv1alpha1.AnnotationSnapshotBaseDigest])
	if snapDigest != "" && snapDigest != active {
		return fmt.Sprintf("volume snapshot %s/%s was created from base image digest %s, "+
			"which does not match devbox activeImageDigest %s; run Rebase or create a new DevBox from the snapshot",
			namespace, snapName, snapDigest, active), nil
	}
	return "", nil
}

// prepareSnapshotConsistency enforces OfflineOnly, Freeze, or Sync consistency
// before creating the VolumeSnapshot. Returning done=true means the operation
// already transitioned to Failed.
func (r *DevBoxOperationReconciler) prepareSnapshotConsistency(
	ctx context.Context,
	op *devpilotv1alpha1.DevBoxOperation,
	box *devpilotv1alpha1.DevBox,
	pvc *corev1.PersistentVolumeClaim,
	storageClass string,
) (bool, error) {
	consistency := op.Spec.Consistency
	if consistency == "" {
		consistency = devpilotv1alpha1.ConsistencySync
	}

	pod, err := findDevBoxPod(ctx, r.reader(), box)
	if err != nil {
		if errors.Is(err, errResourceNotOwned) {
			r.failOperation(op, reasonResourceConflict, err.Error())
			return true, nil
		}
		return false, err
	}

	switch consistency {
	case devpilotv1alpha1.ConsistencyOfflineOnly:
		if pod != nil {
			r.failOperation(op, reasonDevBoxNotStopped,
				fmt.Sprintf("Snapshot with consistency OfflineOnly requires devbox %s to be stopped, but pod %s is still present",
					box.Name, pod.Name))
			return true, nil
		}
	case devpilotv1alpha1.ConsistencyFreeze:
		driver, drvErr := r.rootDiskCSIDriver(ctx, pvc, storageClass)
		if drvErr != nil {
			return false, drvErr
		}
		if !r.Config.RequiresFreeze(driver) {
			r.failOperation(op, "FreezeUnsupported",
				fmt.Sprintf("consistency Freeze requires a CSI driver with host-side snapshot freeze (e.g. %s), "+
					"but the root disk of %s uses %q; use consistency Sync or OfflineOnly",
					LoopCSIDriverName, box.Name, driver))
			return true, nil
		}
	case devpilotv1alpha1.ConsistencySync:
		if pod != nil && pod.Status.Phase == corev1.PodRunning && r.Flusher != nil {
			if flushErr := r.Flusher.Flush(ctx, pod); flushErr != nil {
				r.failOperation(op, "FlushFailed",
					fmt.Sprintf("flush the root disk of %s before snapshotting: %v", box.Name, flushErr))
				return true, nil
			}
		}
	}
	return false, nil
}

func (r *DevBoxOperationReconciler) rootDiskCSIDriver(
	ctx context.Context, pvc *corev1.PersistentVolumeClaim, storageClass string,
) (string, error) {
	if pvc != nil && pvc.Spec.VolumeName != "" {
		pv := &corev1.PersistentVolume{}
		if err := r.reader().Get(ctx, types.NamespacedName{Name: pvc.Spec.VolumeName}, pv); err == nil {
			if pv.Spec.CSI != nil && pv.Spec.CSI.Driver != "" {
				return pv.Spec.CSI.Driver, nil
			}
		} else if !isNotFound(err) {
			return "", fmt.Errorf("get root disk volume %s: %w", pvc.Spec.VolumeName, err)
		}
	}
	if storageClass != "" {
		sc := &storagev1.StorageClass{}
		if err := r.reader().Get(ctx, types.NamespacedName{Name: storageClass}, sc); err == nil {
			return strings.TrimSpace(sc.Provisioner), nil
		} else if !isNotFound(err) {
			return "", fmt.Errorf("get storage class %s: %w", storageClass, err)
		}
	}
	return "", nil
}

func effectiveSnapshotStorageClass(pvc *corev1.PersistentVolumeClaim, box *devpilotv1alpha1.DevBox, cfg Config) string {
	if pvc != nil && pvc.Spec.StorageClassName != nil {
		if sc := strings.TrimSpace(*pvc.Spec.StorageClassName); sc != "" {
			return sc
		}
	}
	if box.Status.RootDisk != nil {
		if sc := strings.TrimSpace(box.Status.RootDisk.StorageClassName); sc != "" {
			return sc
		}
	}
	if sc := strings.TrimSpace(box.Spec.RootDisk.StorageClassName); sc != "" {
		return sc
	}
	return strings.TrimSpace(cfg.DefaultRootDiskStorageClass)
}

func snapshotOperationTargetName(op *devpilotv1alpha1.DevBoxOperation, box *devpilotv1alpha1.DevBox) string {
	if explicit := strings.TrimSpace(op.Spec.SnapshotName); explicit != "" {
		return explicit
	}
	raw := box.Name + "-snap-" + op.Name
	if len(raw) <= maxSnapshotNameLen {
		return raw
	}
	sum := sha256.Sum256([]byte(box.Name + "\x00" + op.Name))
	suffix := "-" + hex.EncodeToString(sum[:4])
	prefix := strings.TrimRight(raw[:maxSnapshotNameLen-len(suffix)], "-.")
	if prefix == "" {
		prefix = ValueManagedBy
	}
	return prefix + suffix
}

func (r *DevBoxOperationReconciler) operationInProgress(ctx context.Context, current *devpilotv1alpha1.DevBoxOperation) (bool, error) {
	list := &devpilotv1alpha1.DevBoxOperationList{}
	opts := []client.ListOption{client.InNamespace(current.Namespace)}
	if r.UseFieldIndex {
		opts = append(opts, client.MatchingFields{indexActiveOpByDevBox: current.Spec.DevBoxName})
	}
	if err := r.List(ctx, list, opts...); err != nil {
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
	upsertCondition(&op.Status.Conditions, OperationConditionReady, status, reason, message, op.Generation)
}

func (r *DevBoxOperationReconciler) patchOperationStatus(
	ctx context.Context, before, after *devpilotv1alpha1.DevBoxOperation,
) error {
	if equality.Semantic.DeepEqual(before.Status, after.Status) {
		return nil
	}
	base := after.DeepCopy()
	base.Status = before.Status
	if err := r.Status().Patch(ctx, after, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch DevBoxOperation status: %w", err)
	}
	return nil
}

func removeDevBoxCondition(box *devpilotv1alpha1.DevBox, condType string) {
	removeCondition(&box.Status.Conditions, condType)
}

func setDevBoxCondition(
	box *devpilotv1alpha1.DevBox, condType string, status metav1.ConditionStatus, reason, message string,
) {
	upsertCondition(&box.Status.Conditions, condType, status, reason, message, box.Generation)
}

// SetupWithManager sets up the controller with the Manager.
func (r *DevBoxOperationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if err := RegisterFieldIndexes(context.Background(), mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("register field indexes: %w", err)
	}
	r.UseFieldIndex = true

	b := ctrl.NewControllerManagedBy(mgr).
		For(&devpilotv1alpha1.DevBoxOperation{}, builder.WithPredicates(generationOrDeletionPredicate())).
		Watches(&corev1.PersistentVolumeClaim{},
			handler.EnqueueRequestsFromMapFunc(r.requestsForDeletedPVC),
			builder.WithPredicates(operationPVCDeletePredicate())).
		WithOptions(controller.Options{MaxConcurrentReconciles: effectiveMaxConcurrentReconciles(r.MaxConcurrentReconciles)}).
		Named("devboxoperation")
	if snapshotAPIAvailable(mgr.GetRESTMapper()) {
		b = b.Watches(&snapshotv1.VolumeSnapshot{},
			handler.EnqueueRequestsFromMapFunc(requestsForOperationSnapshot),
			builder.WithPredicates(operationSnapshotPredicate()))
	}
	return b.Complete(r)
}

func operationPVCDeletePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc: func(e event.DeleteEvent) bool {
			return e.Object != nil && e.Object.GetLabels()[LabelDevBoxName] != ""
		},
	}
}

func (r *DevBoxOperationReconciler) requestsForDeletedPVC(ctx context.Context, obj client.Object) []reconcile.Request {
	boxName := obj.GetLabels()[LabelDevBoxName]
	if boxName == "" {
		return nil
	}
	list := &devpilotv1alpha1.DevBoxOperationList{}
	opts := []client.ListOption{client.InNamespace(obj.GetNamespace())}
	if r.UseFieldIndex {
		opts = append(opts, client.MatchingFields{indexActiveOpByDevBox: boxName})
	}
	if err := r.List(ctx, list, opts...); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		op := &list.Items[i]
		if op.Spec.DevBoxName != boxName ||
			(op.Spec.Type != devpilotv1alpha1.OperationTypeRestoreRootDisk &&
				op.Spec.Type != devpilotv1alpha1.OperationTypeResetRootDisk) {
			continue
		}
		if op.Status.Phase == devpilotv1alpha1.OperationPhaseSucceeded ||
			op.Status.Phase == devpilotv1alpha1.OperationPhaseFailed {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(op)})
	}
	return reqs
}

func operationSnapshotPredicate() predicate.Predicate {
	return predicate.Funcs{
		GenericFunc: func(event.GenericEvent) bool { return false },
		CreateFunc: func(e event.CreateEvent) bool {
			return e.Object != nil && e.Object.GetAnnotations()[annotationSnapshotOperation] != ""
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return e.Object != nil && e.Object.GetAnnotations()[annotationSnapshotOperation] != ""
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSnap, okOld := e.ObjectOld.(*snapshotv1.VolumeSnapshot)
			newSnap, okNew := e.ObjectNew.(*snapshotv1.VolumeSnapshot)
			if !okOld || !okNew {
				return true
			}
			if newSnap.Annotations[annotationSnapshotOperation] == "" {
				return false
			}
			oldReady := oldSnap.Status != nil && oldSnap.Status.ReadyToUse != nil && *oldSnap.Status.ReadyToUse
			newReady := newSnap.Status != nil && newSnap.Status.ReadyToUse != nil && *newSnap.Status.ReadyToUse
			oldErr := oldSnap.Status != nil && oldSnap.Status.Error != nil
			newErr := newSnap.Status != nil && newSnap.Status.Error != nil
			return oldReady != newReady || oldErr != newErr ||
				oldSnap.DeletionTimestamp.IsZero() != newSnap.DeletionTimestamp.IsZero()
		},
	}
}

func requestsForOperationSnapshot(_ context.Context, obj client.Object) []reconcile.Request {
	opName := obj.GetAnnotations()[annotationSnapshotOperation]
	if opName == "" {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: opName},
	}}
}
