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

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots/status,verbs=get

var (
	// errCommitTerminal signals that failCommit already moved the DevBoxCommit
	// to a terminal Failed phase, so callers must return immediately without
	// requeuing or returning a retryable error.
	errCommitTerminal = errors.New("commit reached terminal phase")
	// errSnapshotFailed signals that a VolumeSnapshot reported status.error.
	errSnapshotFailed = errors.New("volume snapshot failed")
	// errRootDiskMissing signals that the DevBox root disk PVC does not exist.
	errRootDiskMissing = errors.New("root disk claim missing")
	// errRegistryCredentialPermanent marks non-retryable registry credential errors
	// (missing secret, unsupported secret type, or invalid build namespace name).
	errRegistryCredentialPermanent = errors.New("permanent registry credential error")
)

func isPermanentCommitError(err error) bool {
	return errors.Is(err, errResourceNotOwned) ||
		errors.Is(err, errSnapshotFailed) ||
		errors.Is(err, errRootDiskMissing) ||
		errors.Is(err, errRegistryCredentialPermanent) ||
		apierrors.IsNotFound(err) ||
		apierrors.IsInvalid(err) ||
		apierrors.IsForbidden(err)
}

func snapshotStatusErrorMessage(snapErr *snapshotv1.VolumeSnapshotError) string {
	if snapErr != nil && snapErr.Message != nil && strings.TrimSpace(*snapErr.Message) != "" {
		return strings.TrimSpace(*snapErr.Message)
	}
	return "unknown CSI snapshot error"
}

const (
	// CommitSnapshotSuffix is appended to the commit name for the temporary
	// VolumeSnapshot of a running root disk.
	CommitSnapshotSuffix = "-snapshot"
	// CommitCloneSuffix is appended to the commit name for the read-only claim
	// restored from that snapshot.
	CommitCloneSuffix = "-ro"

	// requeueWhileSnapshotting bounds how long a snapshot and its restore wait
	// for the CSI driver to catch up.
	requeueWhileSnapshotting = 5 * time.Second
)

// RootDiskFlusher pushes the dirty pages of a running DevBox to its root disk
// so a volume snapshot sees every write the process already returned from. The
// default implementation execs into the pod; tests inject a fake.
type RootDiskFlusher interface {
	Flush(ctx context.Context, pod *corev1.Pod) error
}

// effectiveRootDiskStorageClass resolves the storage class actually backing
// the DevBox's root disk: bound PVC first, then status, then spec, then the
// operator default.
func (r *DevBoxCommitReconciler) effectiveRootDiskStorageClass(ctx context.Context, box *devpilotv1alpha1.DevBox) string {
	if r.Client != nil {
		if pvc, err := r.rootDiskClaim(ctx, box); err == nil && pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName != "" {
			return *pvc.Spec.StorageClassName
		}
	}
	if box.Status.RootDisk != nil && box.Status.RootDisk.StorageClassName != "" {
		return box.Status.RootDisk.StorageClassName
	}
	if sc := strings.TrimSpace(box.Spec.RootDisk.StorageClassName); sc != "" {
		return sc
	}
	return strings.TrimSpace(r.Config.DefaultRootDiskStorageClass)
}

// snapshotClass resolves the volume snapshot class for the root disk from the
// operator-wide per-storageclass mapping.
func (r *DevBoxCommitReconciler) snapshotClass(ctx context.Context, box *devpilotv1alpha1.DevBox) (string, error) {
	return r.Config.SnapshotClass(r.effectiveRootDiskStorageClass(ctx, box))
}

// resolveSource decides where the build Job reads the root disk from. The
// second result is set when the source is not available yet and the caller
// only waits: a root disk must never be read while a running pod still writes
// to it, so an online commit snapshots a clone instead. When credential
// isolation is active (--build-namespace-suffix + --devbox-registry-secret),
// every commit bridges a VolumeSnapshot into <project><suffix> so the push
// credential never enters the tenant namespace.
func (r *DevBoxCommitReconciler) resolveSource(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox,
) (commitSource, bool, error) {
	log := logf.FromContext(ctx)

	pod, err := findDevBoxPod(ctx, r.Client, box)
	if err != nil {
		if errors.Is(err, errResourceNotOwned) {
			_ = r.failCommit(ctx, commit, reasonResourceConflict, err)
			return commitSource{}, false, errCommitTerminal
		}
		log.Error(err, "Could not read the DevBox pod", "devbox", box.Name)
		return commitSource{}, false, err
	}

	// OfflineOnly waits for the pod to go before anything else, so an offline
	// rebase commit created while the devbox runs waits instead of failing.
	if pod != nil && commit.Spec.Consistency == devpilotv1alpha1.ConsistencyOfflineOnly {
		commit.Status.Phase = devpilotv1alpha1.CommitPhasePending
		commit.Status.Message = fmt.Sprintf(
			"Waiting for the pod of %s to terminate; consistency is OfflineOnly", box.Name)
		return commitSource{}, true, nil
	}

	// Rebasing clears upper/ on the next start, which silently drops every write
	// made after the snapshot. Only an offline commit, where nothing writes,
	// may rebase.
	if pod != nil && commit.Spec.RebaseDevBox {
		_ = r.failCommit(ctx, commit, "RebaseOnLiveCommit",
			fmt.Errorf("rebaseDevBox is only allowed while no pod holds the root disk of %s: "+
				"stop the DevBox or set consistency to OfflineOnly", box.Name))
		return commitSource{}, false, errCommitTerminal
	}

	// Once an online snapshot is in flight, stay on it even if the pod exits
	// meanwhile: the build reads one point in time rather than mixing it with
	// later writes.
	online := commit.Status.Mode == devpilotv1alpha1.CommitModeOnlineSnapshot || pod != nil
	isolated := r.useIsolatedBuildNamespace(commit)

	if !online && !isolated {
		// Nothing holds the claim and no isolated push secret is involved, so
		// it can be mounted read-only directly in the project namespace.
		if _, err := r.rootDiskClaim(ctx, box); err != nil {
			if errors.Is(err, errResourceNotOwned) {
				_ = r.failCommit(ctx, commit, reasonResourceConflict, err)
				return commitSource{}, false, errCommitTerminal
			}
			if !errors.Is(err, errRootDiskMissing) && !isNotFound(err) {
				return commitSource{}, false, err
			}
			// Missing PVC is handled uniformly by ensureBuildJob (RootDiskMissing).
		}
		commit.Status.Mode = devpilotv1alpha1.CommitModeOfflinePVC
		return commitSource{
			Namespace: commit.Namespace,
			PVCName:   rootDiskClaimName(box),
			Mode:      devpilotv1alpha1.CommitModeOfflinePVC,
		}, false, nil
	}

	mode := devpilotv1alpha1.CommitModeOfflinePVC
	if online {
		mode = devpilotv1alpha1.CommitModeOnlineSnapshot
	}

	if isolated {
		// Validate push credentials and build namespace ownership before taking
		// any CSI snapshot. Fail permanently only on non-retryable credential
		// or ownership errors; retry transient API/conflict errors with backoff.
		if _, credErr := r.syncRegistryCredential(ctx, commit); credErr != nil {
			if isPermanentCommitError(credErr) {
				_ = r.failCommit(ctx, commit, "RegistryCredentialFailed", credErr)
				return commitSource{}, false, errCommitTerminal
			}
			return commitSource{}, false, credErr
		}
	}

	if r.RESTMapper() != nil && !snapshotAPIAvailable(r.RESTMapper()) {
		if isolated {
			_ = r.failCommit(ctx, commit, "SnapshotAPIUnavailable",
				fmt.Errorf("isolated build namespace %s requires the VolumeSnapshot CRD (snapshot.storage.k8s.io/v1); "+
					"install external-snapshotter CRDs or disable isolation with --build-namespace-suffix=\"\"",
					r.buildNamespace(commit)))
			return commitSource{}, false, errCommitTerminal
		}
		commit.Status.Phase = devpilotv1alpha1.CommitPhasePending
		commit.Status.Message = fmt.Sprintf(
			"Waiting for the pod of %s to terminate: VolumeSnapshot CRD is not installed in this cluster", box.Name)
		return commitSource{}, true, nil
	}

	class, err := r.snapshotClass(ctx, box)
	if err != nil {
		if isolated {
			_ = r.failCommit(ctx, commit, "IsolatedBuildRequiresSnapshotClass",
				fmt.Errorf("isolated build namespace %s requires a VolumeSnapshotClass for the root disk of %s (%w); "+
					"configure --registry-default-snapshot-class or disable isolation with --build-namespace-suffix=\"\"",
					r.buildNamespace(commit), box.Name, err))
			return commitSource{}, false, errCommitTerminal
		}
		// Stopping the DevBox is a valid answer when isolation is off, so wait
		// rather than failing: the offline path picks up once the pod is gone.
		commit.Status.Phase = devpilotv1alpha1.CommitPhasePending
		commit.Status.Message = fmt.Sprintf(
			"Waiting for the pod of %s to terminate: %v; configure a default VolumeSnapshotClass for its StorageClass to commit it while it runs",
			box.Name, err)
		return commitSource{}, true, nil
	}

	if isolated {
		return r.ensureIsolatedSnapshotSource(ctx, commit, box, pod, class, mode)
	}
	pvcName, waiting, err := r.ensureSnapshotSource(ctx, commit, box, pod, class, mode)
	if err != nil {
		return commitSource{}, false, err
	}
	if waiting {
		return commitSource{}, true, nil
	}
	return commitSource{Namespace: commit.Namespace, PVCName: pvcName, Mode: mode}, false, nil
}

// commitSource is the volume one build Job reads.
type commitSource struct {
	// Namespace is the namespace containing PVCName (and where the build Job runs).
	Namespace string
	// PVCName is the claim mounted read-only at the root disk path.
	PVCName string
	// Mode records how the source was obtained.
	Mode devpilotv1alpha1.CommitMode
}

// rootDiskClaimName is the claim holding the DevBox root disk.
func rootDiskClaimName(box *devpilotv1alpha1.DevBox) string {
	if box.Status.RootDiskPVC != "" {
		return box.Status.RootDiskPVC
	}
	return box.Name + RootDiskPVCSuffix
}

// commitSnapshotName and commitClonePVCName derive the temporary objects from
// the commit name, which is unique per namespace.
func commitSnapshotName(commit *devpilotv1alpha1.DevBoxCommit) string {
	return commit.Name + CommitSnapshotSuffix
}

func commitClonePVCName(commit *devpilotv1alpha1.DevBoxCommit) string {
	return commit.Name + CommitCloneSuffix
}

// ensureSourceSnapshot creates and waits on the project-namespace
// VolumeSnapshot of box's root disk.
func (r *DevBoxCommitReconciler) ensureSourceSnapshot(
	ctx context.Context,
	commit *devpilotv1alpha1.DevBoxCommit,
	box *devpilotv1alpha1.DevBox,
	pod *corev1.Pod,
	class string,
	mode devpilotv1alpha1.CommitMode,
) (*snapshotv1.VolumeSnapshot, bool, error) {
	log := logf.FromContext(ctx)

	snap := &snapshotv1.VolumeSnapshot{}
	snapKey := types.NamespacedName{Namespace: commit.Namespace, Name: commitSnapshotName(commit)}
	switch err := r.Get(ctx, snapKey, snap); {
	case isNotFound(err):
		if _, claimErr := r.rootDiskClaim(ctx, box); claimErr != nil {
			switch {
			case errors.Is(claimErr, errResourceNotOwned):
				_ = r.failCommit(ctx, commit, reasonResourceConflict, claimErr)
				return nil, false, errCommitTerminal
			case errors.Is(claimErr, errRootDiskMissing) || isNotFound(claimErr):
				_ = r.failCommit(ctx, commit, "RootDiskMissing", claimErr)
				return nil, false, errCommitTerminal
			default:
				return nil, false, claimErr
			}
		}
		if pod != nil && commit.Spec.Consistency == devpilotv1alpha1.ConsistencyFreeze {
			driver, supported, chkErr := r.rootDiskSupportsHostFreeze(ctx, box)
			if chkErr != nil {
				return nil, false, chkErr
			}
			if !supported {
				_ = r.failCommit(ctx, commit, "FreezeUnsupported",
					fmt.Errorf("consistency Freeze requires a CSI driver with host-side snapshot freeze (e.g. %s), "+
						"but the root disk of %s uses %q; use consistency Sync or OfflineOnly",
						LoopCSIDriverName, box.Name, driver))
				return nil, false, errCommitTerminal
			}
		}
		if err := r.flushRootDisk(ctx, pod); err != nil {
			_ = r.failCommit(ctx, commit, "FlushFailed",
				fmt.Errorf("flush the root disk of %s before snapshotting: %w", box.Name, err))
			return nil, false, errCommitTerminal
		}
		created, err := r.createSnapshot(ctx, commit, box, class)
		if err != nil {
			if isAlreadyExists(err) {
				if getErr := r.reader().Get(ctx, snapKey, snap); getErr != nil {
					return nil, false, fmt.Errorf("get existing volume snapshot %s: %w", snapKey.Name, getErr)
				}
				break
			}
			return nil, false, fmt.Errorf("create volume snapshot %s: %w", snapKey.Name, err)
		}
		commit.Status.Mode = mode
		commit.Status.Phase = devpilotv1alpha1.CommitPhaseSnapshotting
		commit.Status.SnapshotName = created.Name
		commit.Status.Message = fmt.Sprintf("Snapshotting the root disk of %s", box.Name)
		r.setCommitCondition(commit, metav1.ConditionFalse, "Snapshotting", commit.Status.Message)
		log.Info("Created root disk snapshot", "snapshot", created.Name, "class", class)
		return nil, true, nil
	case err != nil:
		return nil, false, fmt.Errorf("get volume snapshot %s: %w", snapKey.Name, err)
	}
	if !isOwnedByCommit(snap, commit) {
		_ = r.failCommit(ctx, commit, reasonResourceConflict,
			fmt.Errorf("%w: volume snapshot %s/%s", errResourceNotOwned, snap.Namespace, snap.Name))
		return nil, false, errCommitTerminal
	}

	commit.Status.Mode = mode
	commit.Status.SnapshotName = snap.Name
	if snap.Status != nil && snap.Status.Error != nil {
		_ = r.failCommit(ctx, commit, "SnapshotFailed",
			fmt.Errorf("%w: volume snapshot %s/%s: %s", errSnapshotFailed, snap.Namespace, snap.Name, snapshotStatusErrorMessage(snap.Status.Error)))
		return nil, false, errCommitTerminal
	}
	// Status is a pointer and stays nil until the CSI snapshot controller first
	// touches the object, which is exactly the window right after Create.
	if snap.Status == nil || snap.Status.ReadyToUse == nil || !*snap.Status.ReadyToUse {
		commit.Status.Phase = devpilotv1alpha1.CommitPhaseSnapshotting
		commit.Status.Message = fmt.Sprintf("Waiting for volume snapshot %s to become ready", snap.Name)
		return nil, true, nil
	}
	return snap, false, nil
}

// ensureSnapshotSource takes a snapshot of the running root disk and restores
// it into a read-only claim in the commit namespace (when isolation is off).
func (r *DevBoxCommitReconciler) ensureSnapshotSource(
	ctx context.Context,
	commit *devpilotv1alpha1.DevBoxCommit,
	box *devpilotv1alpha1.DevBox,
	pod *corev1.Pod,
	class string,
	mode devpilotv1alpha1.CommitMode,
) (string, bool, error) {
	if _, waiting, err := r.ensureSourceSnapshot(ctx, commit, box, pod, class, mode); err != nil || waiting {
		return "", waiting, err
	}
	// A ready snapshot is the point in time the build must read, so a permanent
	// restore error is fatal while transient API errors are retried with backoff.
	pvcName, waiting, err := r.ensureClonePVC(ctx, commit, box, commit.Namespace, commitSnapshotName(commit), mode)
	if err != nil {
		if errors.Is(err, errCommitTerminal) {
			return "", false, errCommitTerminal
		}
		if isPermanentCommitError(err) {
			_ = r.failCommit(ctx, commit, "CloneFailed",
				fmt.Errorf("restore the root disk snapshot of %s: %w", box.Name, err))
			return "", false, errCommitTerminal
		}
		return "", false, err
	}
	if waiting {
		return "", true, nil
	}
	return pvcName, false, nil
}

// ensureIsolatedSnapshotSource bridges the project-namespace VolumeSnapshot
// into <project><suffix> via a static Retain VolumeSnapshotContent so the
// build clone PVC and build Job execute completely inside the isolated build
// namespace without ever copying push credentials into the tenant namespace.
func (r *DevBoxCommitReconciler) ensureIsolatedSnapshotSource(
	ctx context.Context,
	commit *devpilotv1alpha1.DevBoxCommit,
	box *devpilotv1alpha1.DevBox,
	pod *corev1.Pod,
	class string,
	mode devpilotv1alpha1.CommitMode,
) (commitSource, bool, error) {
	sourceSnap, waiting, err := r.ensureSourceSnapshot(ctx, commit, box, pod, class, mode)
	if err != nil || waiting {
		return commitSource{}, waiting, err
	}
	if sourceSnap.Status == nil || sourceSnap.Status.BoundVolumeSnapshotContentName == nil ||
		*sourceSnap.Status.BoundVolumeSnapshotContentName == "" {
		commit.Status.Phase = devpilotv1alpha1.CommitPhaseSnapshotting
		commit.Status.Message = fmt.Sprintf("Waiting for volume snapshot %s to bind its content", sourceSnap.Name)
		return commitSource{}, true, nil
	}

	sourceVSC := &snapshotv1.VolumeSnapshotContent{}
	vscName := *sourceSnap.Status.BoundVolumeSnapshotContentName
	if err := r.reader().Get(ctx, types.NamespacedName{Name: vscName}, sourceVSC); err != nil {
		return commitSource{}, false, fmt.Errorf("get bound volume snapshot content %s: %w", vscName, err)
	}
	if sourceVSC.Status == nil || sourceVSC.Status.SnapshotHandle == nil || *sourceVSC.Status.SnapshotHandle == "" {
		commit.Status.Phase = devpilotv1alpha1.CommitPhaseSnapshotting
		commit.Status.Message = fmt.Sprintf("Waiting for snapshot handle on %s", vscName)
		return commitSource{}, true, nil
	}

	buildNS := r.buildNamespace(commit)
	if err := r.ensureBuildNamespace(ctx, buildNS, commit.Namespace); err != nil {
		if isPermanentCommitError(err) {
			_ = r.failCommit(ctx, commit, reasonResourceConflict, err)
			return commitSource{}, false, errCommitTerminal
		}
		return commitSource{}, false, err
	}
	buildSnapName := commitSnapshotName(commit)
	staticVSCName := buildSnapshotContentName(commit)
	if err := r.ensureStaticSnapshotContent(ctx, commit, sourceVSC, staticVSCName, buildNS, buildSnapName); err != nil {
		if isPermanentCommitError(err) {
			_ = r.failCommit(ctx, commit, "CloneFailed", err)
			return commitSource{}, false, errCommitTerminal
		}
		return commitSource{}, false, err
	}
	ready, err := r.ensureBuildVolumeSnapshot(ctx, commit, sourceVSC, staticVSCName, buildNS, buildSnapName)
	if err != nil {
		if isPermanentCommitError(err) {
			reason := "CloneFailed"
			if errors.Is(err, errSnapshotFailed) {
				reason = "SnapshotFailed"
			}
			_ = r.failCommit(ctx, commit, reason, err)
			return commitSource{}, false, errCommitTerminal
		}
		return commitSource{}, false, err
	}
	if !ready {
		commit.Status.Phase = devpilotv1alpha1.CommitPhaseSnapshotting
		commit.Status.Message = fmt.Sprintf("Waiting for isolated build snapshot %s/%s to become ready", buildNS, buildSnapName)
		return commitSource{}, true, nil
	}

	pvcName, pvcWaiting, err := r.ensureClonePVC(ctx, commit, box, buildNS, buildSnapName, mode)
	if err != nil {
		if errors.Is(err, errCommitTerminal) {
			return commitSource{}, false, errCommitTerminal
		}
		if isPermanentCommitError(err) {
			_ = r.failCommit(ctx, commit, "CloneFailed",
				fmt.Errorf("restore the root disk snapshot of %s in %s: %w", box.Name, buildNS, err))
			return commitSource{}, false, errCommitTerminal
		}
		return commitSource{}, false, err
	}
	if pvcWaiting {
		return commitSource{}, true, nil
	}
	return commitSource{Namespace: buildNS, PVCName: pvcName, Mode: mode}, false, nil
}

func (r *DevBoxCommitReconciler) ensureStaticSnapshotContent(
	ctx context.Context,
	commit *devpilotv1alpha1.DevBoxCommit,
	sourceVSC *snapshotv1.VolumeSnapshotContent,
	staticVSCName, buildNS, buildSnapName string,
) error {
	existing := &snapshotv1.VolumeSnapshotContent{}
	err := r.reader().Get(ctx, types.NamespacedName{Name: staticVSCName}, existing)
	switch {
	case err == nil:
		if existing.Labels[LabelManagedBy] != ValueManagedBy ||
			existing.Labels[LabelProjectNS] != commit.Namespace ||
			existing.Labels[CommitJobLabel] != commit.Name {
			return fmt.Errorf("%w: volume snapshot content %s already exists and is not managed for commit %s/%s",
				errResourceNotOwned, staticVSCName, commit.Namespace, commit.Name)
		}
		return nil
	case !isNotFound(err):
		return fmt.Errorf("get static volume snapshot content %s: %w", staticVSCName, err)
	}

	handle := *sourceVSC.Status.SnapshotHandle
	staticVSC := &snapshotv1.VolumeSnapshotContent{
		ObjectMeta: metav1.ObjectMeta{
			Name: staticVSCName,
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelProjectNS:  commit.Namespace,
				LabelDevBoxName: commit.Spec.DevBoxName,
				CommitJobLabel:  commit.Name,
			},
		},
		Spec: snapshotv1.VolumeSnapshotContentSpec{
			// Retain guarantees deleting this cross-namespace bridge never
			// calls CSI DeleteSnapshot; the source VolumeSnapshot owns the
			// underlying snapshot's lifecycle.
			DeletionPolicy:          snapshotv1.VolumeSnapshotContentRetain,
			Driver:                  sourceVSC.Spec.Driver,
			SourceVolumeMode:        sourceVSC.Spec.SourceVolumeMode,
			VolumeSnapshotClassName: sourceVSC.Spec.VolumeSnapshotClassName,
			Source: snapshotv1.VolumeSnapshotContentSource{
				SnapshotHandle: &handle,
			},
			VolumeSnapshotRef: corev1.ObjectReference{
				Namespace: buildNS,
				Name:      buildSnapName,
			},
		},
	}
	if err := r.Create(ctx, staticVSC); err != nil && !isAlreadyExists(err) {
		return fmt.Errorf("create static volume snapshot content %s: %w", staticVSCName, err)
	}
	logf.FromContext(ctx).Info("Created isolated static VolumeSnapshotContent",
		"vsc", staticVSCName, "buildNamespace", buildNS, "driver", sourceVSC.Spec.Driver)
	return nil
}

func (r *DevBoxCommitReconciler) ensureBuildVolumeSnapshot(
	ctx context.Context,
	commit *devpilotv1alpha1.DevBoxCommit,
	sourceVSC *snapshotv1.VolumeSnapshotContent,
	staticVSCName, buildNS, buildSnapName string,
) (bool, error) {
	snap := &snapshotv1.VolumeSnapshot{}
	key := types.NamespacedName{Namespace: buildNS, Name: buildSnapName}
	switch err := r.Get(ctx, key, snap); {
	case isNotFound(err):
		created := &snapshotv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      buildSnapName,
				Namespace: buildNS,
				Labels: map[string]string{
					LabelManagedBy:  ValueManagedBy,
					LabelProjectNS:  commit.Namespace,
					LabelDevBoxName: commit.Spec.DevBoxName,
					CommitJobLabel:  commit.Name,
				},
			},
			Spec: snapshotv1.VolumeSnapshotSpec{
				VolumeSnapshotClassName: sourceVSC.Spec.VolumeSnapshotClassName,
				Source: snapshotv1.VolumeSnapshotSource{
					VolumeSnapshotContentName: &staticVSCName,
				},
			},
		}
		if err := r.Create(ctx, created); err != nil {
			if isAlreadyExists(err) {
				if getErr := r.reader().Get(ctx, key, snap); getErr != nil {
					return false, fmt.Errorf("get existing isolated volume snapshot %s/%s: %w", buildNS, buildSnapName, getErr)
				}
				break
			}
			return false, fmt.Errorf("create isolated volume snapshot %s/%s: %w", buildNS, buildSnapName, err)
		}
		logf.FromContext(ctx).Info("Created isolated build VolumeSnapshot",
			"namespace", buildNS, "snapshot", buildSnapName, "vsc", staticVSCName)
		return false, nil
	case err != nil:
		return false, fmt.Errorf("get isolated volume snapshot %s/%s: %w", buildNS, buildSnapName, err)
	}
	if !isOwnedByCommit(snap, commit) {
		return false, fmt.Errorf("%w: isolated volume snapshot %s/%s", errResourceNotOwned, buildNS, buildSnapName)
	}
	if snap.Status != nil && snap.Status.Error != nil {
		return false, fmt.Errorf("%w: isolated volume snapshot %s/%s: %s",
			errSnapshotFailed, buildNS, buildSnapName, snapshotStatusErrorMessage(snap.Status.Error))
	}
	return snap.Status != nil && snap.Status.ReadyToUse != nil && *snap.Status.ReadyToUse, nil
}

// flushRootDisk asks the running pod to push its page cache to the root disk.
// A missing flusher is only possible in a unit test, so it is not an error:
// production always wires the exec based one.
func (r *DevBoxCommitReconciler) flushRootDisk(ctx context.Context, pod *corev1.Pod) error {
	if r.Flusher == nil || pod == nil {
		// A snapshot taken after the pod is gone still captures a quiescent
		// disk: nothing flushed is lost because nothing is writing.
		return nil
	}
	return r.Flusher.Flush(ctx, pod)
}

// rootDiskSupportsHostFreeze checks whether the root disk PV is served by a
// CSI driver configured in Config.FreezeCSIDrivers (such as scclabs/loop-csi,
// which freezes its host ext4 mount during CreateSnapshot).
func (r *DevBoxCommitReconciler) rootDiskSupportsHostFreeze(
	ctx context.Context, box *devpilotv1alpha1.DevBox,
) (string, bool, error) {
	name := rootDiskClaimName(box)
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: box.Namespace, Name: name}, pvc); err != nil {
		if isNotFound(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("get root disk claim %s: %w", name, err)
	}
	if pvc.Spec.VolumeName == "" {
		return "", false, nil
	}
	pv := &corev1.PersistentVolume{}
	if err := r.Get(ctx, types.NamespacedName{Name: pvc.Spec.VolumeName}, pv); err != nil {
		if isNotFound(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("get root disk volume %s: %w", pvc.Spec.VolumeName, err)
	}
	if pv.Spec.CSI == nil {
		return "non-csi", false, nil
	}
	return pv.Spec.CSI.Driver, r.Config.RequiresFreeze(pv.Spec.CSI.Driver), nil
}

// createSnapshot records the point in time copied into the clone claim.
func (r *DevBoxCommitReconciler) createSnapshot(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox, class string,
) (*snapshotv1.VolumeSnapshot, error) {
	claim := rootDiskClaimName(box)
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      commitSnapshotName(commit),
			Namespace: commit.Namespace,
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: commit.Spec.DevBoxName,
				CommitJobLabel:  commit.Name,
			},
		},
		Spec: snapshotv1.VolumeSnapshotSpec{
			VolumeSnapshotClassName: &class,
			Source: snapshotv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: &claim,
			},
		},
	}
	if err := controllerutil.SetControllerReference(commit, snap, r.Scheme); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, snap); err != nil {
		return nil, err
	}
	return snap, nil
}

// ensureClonePVC restores the snapshot into a claim the build Job can mount
// read-only. The CSI driver provisions it asynchronously, so this waits for the
// bound phase rather than assuming the restore finished.
func (r *DevBoxCommitReconciler) ensureClonePVC(
	ctx context.Context,
	commit *devpilotv1alpha1.DevBoxCommit,
	box *devpilotv1alpha1.DevBox,
	targetNamespace, snapshotName string,
	mode devpilotv1alpha1.CommitMode,
) (string, bool, error) {
	pvcName := commitClonePVCName(commit)
	pvc := &corev1.PersistentVolumeClaim{}
	switch err := r.Get(ctx, types.NamespacedName{Namespace: targetNamespace, Name: pvcName}, pvc); {
	case isNotFound(err):
		source, err := r.rootDiskClaim(ctx, box)
		if err != nil {
			switch {
			case errors.Is(err, errResourceNotOwned):
				_ = r.failCommit(ctx, commit, reasonResourceConflict, err)
				return "", false, errCommitTerminal
			case errors.Is(err, errRootDiskMissing) || isNotFound(err):
				_ = r.failCommit(ctx, commit, "RootDiskMissing", err)
				return "", false, errCommitTerminal
			default:
				return "", false, err
			}
		}
		created, err := r.clonePVC(commit, box, source, targetNamespace, snapshotName)
		if err != nil {
			_ = r.failCommit(ctx, commit, "CloneFailed",
				fmt.Errorf("prepare the read-only clone of the root disk: %w", err))
			return "", false, errCommitTerminal
		}
		if err := r.Create(ctx, created); err != nil {
			if isAlreadyExists(err) {
				if getErr := r.reader().Get(ctx, types.NamespacedName{Namespace: targetNamespace, Name: pvcName}, pvc); getErr != nil {
					return "", false, fmt.Errorf("get existing clone claim %s/%s: %w", targetNamespace, pvcName, getErr)
				}
				break
			}
			return "", false, fmt.Errorf("create clone claim %s/%s: %w", targetNamespace, pvcName, err)
		}
		commit.Status.Phase = devpilotv1alpha1.CommitPhaseSnapshotting
		commit.Status.Message = fmt.Sprintf("Restoring the snapshot into %s", pvcName)
		return pvcName, true, nil
	case err != nil:
		return "", false, fmt.Errorf("get clone claim %s/%s: %w", targetNamespace, pvcName, err)
	}
	if !isOwnedByCommit(pvc, commit) {
		return "", false, fmt.Errorf("%w: clone claim %s/%s", errResourceNotOwned, pvc.Namespace, pvc.Name)
	}

	if pvc.Status.Phase != corev1.ClaimBound {
		commit.Status.Phase = devpilotv1alpha1.CommitPhaseSnapshotting
		commit.Status.Message = fmt.Sprintf("Waiting for the restore into %s to bind", pvcName)
		return pvcName, true, nil
	}
	commit.Status.Mode = mode
	commit.Status.Phase = devpilotv1alpha1.CommitPhaseSnapshotting
	commit.Status.Message = fmt.Sprintf("Reading the restored root disk from %s", pvcName)
	return pvcName, false, nil
}

// rootDiskClaim reads the source claim, whose storage class and volume mode the
// clone must match, verifying that the claim is owned by box.
func (r *DevBoxCommitReconciler) rootDiskClaim(
	ctx context.Context, box *devpilotv1alpha1.DevBox,
) (*corev1.PersistentVolumeClaim, error) {
	name := rootDiskClaimName(box)
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: box.Namespace, Name: name}, pvc); err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("%w: root disk claim %s of devbox %s does not exist (%w)",
				errRootDiskMissing, name, box.Name, err)
		}
		return nil, fmt.Errorf("get root disk claim %s: %w", name, err)
	}
	if !isOwnedByDevBox(pvc, box) {
		return nil, fmt.Errorf("%w: persistentvolumeclaim %s/%s", errResourceNotOwned, pvc.Namespace, pvc.Name)
	}
	return pvc, nil
}

// clonePVC describes the read-only restore target. A block volume is cloned as
// a block volume: a filesystem-mode clone of a block source is refused by the
// provisioner, and the commit binary needs the raw device either way.
func (r *DevBoxCommitReconciler) clonePVC(
	commit *devpilotv1alpha1.DevBoxCommit,
	box *devpilotv1alpha1.DevBox,
	source *corev1.PersistentVolumeClaim,
	targetNamespace, snapshotName string,
) (*corev1.PersistentVolumeClaim, error) {
	apiGroup := snapshotv1.GroupName
	storageClass := source.Spec.StorageClassName
	if storageClass == nil {
		if sc := strings.TrimSpace(box.Spec.RootDisk.StorageClassName); sc != "" {
			storageClass = &sc
		} else if box.Status.RootDisk != nil && box.Status.RootDisk.StorageClassName != "" {
			sc := box.Status.RootDisk.StorageClassName
			storageClass = &sc
		}
	}
	labels := map[string]string{
		LabelManagedBy:  ValueManagedBy,
		LabelDevBoxName: commit.Spec.DevBoxName,
		CommitJobLabel:  commit.Name,
	}
	if targetNamespace != commit.Namespace {
		labels[LabelProjectNS] = commit.Namespace
	}
	clone := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      commitClonePVCName(commit),
			Namespace: targetNamespace,
			Labels:    labels,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      source.Spec.AccessModes,
			StorageClassName: storageClass,
			VolumeMode:       source.Spec.VolumeMode,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: source.Spec.Resources.Requests[corev1.ResourceStorage]},
			},
			DataSourceRef: &corev1.TypedObjectReference{
				APIGroup: &apiGroup,
				Kind:     "VolumeSnapshot",
				Name:     snapshotName,
			},
		},
	}
	if targetNamespace == commit.Namespace {
		if err := controllerutil.SetControllerReference(commit, clone, r.Scheme); err != nil {
			return nil, err
		}
	}
	return clone, nil
}

// releaseEphemeralBestEffort releases the build Job and the temporary storage
// after a terminal phase, where a failure must not hide the result the commit
// already reached: the deletion is retried by the garbage collector through the
// owner references and by the finalizer on delete.
func (r *DevBoxCommitReconciler) releaseEphemeralBestEffort(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit,
) {
	// The Job is released before the storage check below: an offline commit
	// has no temporary storage, yet its failed pod still holds a claim, and a
	// Job that outlives its commit keeps that claim in Terminating forever.
	if err := r.releaseBuildJob(ctx, commit); err != nil {
		logf.FromContext(ctx).Error(err, "Could not release the commit build Job", "commit", commit.Name)
	}
	if commit.Status.SnapshotName == "" && commit.Status.Mode != devpilotv1alpha1.CommitModeOnlineSnapshot &&
		!r.useIsolatedBuildNamespace(commit) {
		return
	}
	if err := r.releaseEphemeral(ctx, commit); err != nil {
		logf.FromContext(ctx).Error(err, "Could not release the temporary commit storage", "commit", commit.Name)
	}
}

// releaseBuildJob deletes the build Job (in the isolated build namespace and
// any legacy project-namespace Job) with a background propagation policy so
// its pod goes with it.
func (r *DevBoxCommitReconciler) releaseBuildJob(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit,
) error {
	var errs []error
	namespaces := []string{commit.Namespace}
	if buildNS := r.buildNamespace(commit); buildNS != "" {
		namespaces = append([]string{buildNS}, namespaces...)
	}
	for _, ns := range namespaces {
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: buildJobName(commit), Namespace: ns}}
		if err := r.deleteOwnedByCommit(ctx, commit, job, client.PropagationPolicy(metav1DeleteBackground)); err != nil {
			errs = append(errs, fmt.Errorf("delete build job %s/%s: %w", ns, job.Name, err))
		}
	}
	// Clean up any pre-upgrade transient credential copy if present.
	if err := r.releaseRegistryCredential(ctx, commit); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// releaseEphemeral deletes the temporary clone(s), isolated snapshot bridge,
// and source snapshot. Claims go first, then the Retain bridge VSC/VS, and
// finally the source VolumeSnapshot that owns the underlying CSI snapshot.
func (r *DevBoxCommitReconciler) releaseEphemeral(ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit) error {
	var errs []error
	if buildNS := r.buildNamespace(commit); buildNS != "" {
		buildPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: commitClonePVCName(commit), Namespace: buildNS},
		}
		if err := r.deleteOwnedByCommit(ctx, commit, buildPVC); err != nil {
			errs = append(errs, fmt.Errorf("delete isolated clone claim %s/%s: %w", buildNS, buildPVC.Name, err))
		}
		buildSnap := &snapshotv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{Name: commitSnapshotName(commit), Namespace: buildNS},
		}
		if err := r.deleteOwnedByCommit(ctx, commit, buildSnap); err != nil && !apierrors.IsForbidden(err) {
			errs = append(errs, fmt.Errorf("delete isolated volume snapshot %s/%s: %w", buildNS, buildSnap.Name, err))
		}
		vscName := buildSnapshotContentName(commit)
		vsc := &snapshotv1.VolumeSnapshotContent{}
		if err := r.reader().Get(ctx, types.NamespacedName{Name: vscName}, vsc); err == nil {
			if vsc.Labels[LabelManagedBy] == ValueManagedBy &&
				vsc.Labels[LabelProjectNS] == commit.Namespace &&
				vsc.Labels[CommitJobLabel] == commit.Name {
				if delErr := r.Delete(ctx, vsc); delErr != nil && !isNotFound(delErr) {
					errs = append(errs, fmt.Errorf("delete static volume snapshot content %s: %w", vscName, delErr))
				}
			}
		} else if !isNotFound(err) && !apierrors.IsForbidden(err) && !meta.IsNoMatchError(err) {
			errs = append(errs, fmt.Errorf("get static volume snapshot content %s: %w", vscName, err))
		}
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: commitClonePVCName(commit), Namespace: commit.Namespace},
	}
	if err := r.deleteOwnedByCommit(ctx, commit, pvc); err != nil {
		errs = append(errs, fmt.Errorf("delete clone claim %s: %w", pvc.Name, err))
	}
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: commitSnapshotName(commit), Namespace: commit.Namespace},
	}
	if err := r.deleteOwnedByCommit(ctx, commit, snap); err != nil && !apierrors.IsForbidden(err) {
		errs = append(errs, fmt.Errorf("delete volume snapshot %s: %w", snap.Name, err))
	}
	return errors.Join(errs...)
}

func (r *DevBoxCommitReconciler) deleteOwnedByCommit(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, obj client.Object, opts ...client.DeleteOption,
) error {
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		if isNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	if !isOwnedByCommit(obj, commit) {
		return nil
	}
	if err := r.Delete(ctx, obj, opts...); err != nil && !isNotFound(err) && !meta.IsNoMatchError(err) {
		return err
	}
	return nil
}
