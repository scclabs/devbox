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
	"slices"
	"strconv"
	"strings"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
	"github.com/scclabs/devbox/internal/policy"
)

// errRootDiskStorageClassRequired is returned when neither the DevBox spec nor
// the operator default configures a root disk StorageClass. Falling back to the
// cluster default StorageClass is intentionally forbidden because OverlayFS
// upperdir requires an RWO block storage class.
var errRootDiskStorageClassRequired = errors.New("rootDisk.storageClassName is required when no operator default (--default-root-disk-storage-class) is configured")

// errDockerDisabled is returned when a DevBox sets spec.docker.enabled=true
// while the operator was started without --enable-docker.
var errDockerDisabled = errors.New("spec.docker.enabled requires Docker support to be enabled on the operator (--enable-docker)")

// errKubernetesAccessDisabled is returned when a DevBox configures
// spec.kubernetesAccess while the operator was started without
// --enable-kubernetes-access.
var errKubernetesAccessDisabled = errors.New("spec.kubernetesAccess requires Kubernetes access to be enabled on the operator (--enable-kubernetes-access)")

// errRootDiskRestoreInProgress signals that a RestoreRootDisk DevBoxOperation
// is actively replacing the root disk PVC, so DevBoxReconciler must wait
// instead of provisioning an empty replacement claim.
var errRootDiskRestoreInProgress = errors.New("root disk restore operation is in progress")

// deleteOwnedPod removes the named pod only when it is owned by box, tolerating absence.
func (r *DevBoxReconciler) deleteOwnedPod(ctx context.Context, box *devpilotv1alpha1.DevBox, name string) error {
	if name == "" {
		return nil
	}
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pod); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("get pod %s: %w", name, err)
	}
	if !isOwnedByDevBox(pod, box) {
		return fmt.Errorf("%w: pod %s/%s", errResourceNotOwned, pod.Namespace, pod.Name)
	}
	if err := r.Delete(ctx, pod, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !isNotFound(err) {
		return fmt.Errorf("delete pod %s: %w", name, err)
	}
	return nil
}

// effectiveRootDiskSize returns spec.rootDisk.size, falling back to 100Gi for
// clients that bypass CRD/webhook defaulting.
func effectiveRootDiskSize(box *devpilotv1alpha1.DevBox) apiresource.Quantity {
	if !box.Spec.RootDisk.Size.IsZero() {
		return box.Spec.RootDisk.Size
	}
	return apiresource.MustParse(devpilotv1alpha1.DefaultRootDiskSize)
}

// ensureRootDisk creates the claim when missing and grows it in place when the
// user raises spec.rootDisk.size.
func (r *DevBoxReconciler) ensureRootDisk(ctx context.Context, box *devpilotv1alpha1.DevBox) (*corev1.PersistentVolumeClaim, error) {
	return r.ensureRootDiskWithCreate(ctx, box, true)
}

func (r *DevBoxReconciler) ensureRootDiskWithCreate(
	ctx context.Context, box *devpilotv1alpha1.DevBox, allowCreate bool,
) (*corev1.PersistentVolumeClaim, error) {
	name := box.Name + RootDiskPVCSuffix
	size := effectiveRootDiskSize(box)
	pvc := &corev1.PersistentVolumeClaim{}
	err := r.Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pvc)
	if isNotFound(err) {
		// Confirm absence against the API server before creating a new claim so
		// we neither miss a PVC just created by RestoreRootDisk nor race with
		// an in-progress restore replacing the old PVC.
		liveErr := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pvc)
		if liveErr == nil {
			err = nil
		} else if !isNotFound(liveErr) {
			return nil, fmt.Errorf("get root disk %s: %w", name, liveErr)
		}
	}
	if isNotFound(err) {
		if !allowCreate {
			return nil, nil
		}
		// A brand-new DevBox (no recorded root disk PVC and empty phase) has
		// never had a root disk to restore, so skip listing DevBoxOperations.
		if box.Status.RootDiskPVC != "" || box.Status.Phase != "" {
			restoring, checkErr := r.hasActiveRestoreOperation(ctx, box)
			if checkErr != nil {
				return nil, checkErr
			}
			if restoring {
				return nil, errRootDiskRestoreInProgress
			}
		}
		fromSnap := strings.TrimSpace(box.Spec.RootDisk.FromSnapshot)
		if fromSnap != "" {
			if snapErr := validateVolumeSnapshotForRootDisk(ctx, r.reader(), box.Namespace, fromSnap, size); snapErr != nil {
				return nil, snapErr
			}
		}
		wanted, buildErr := r.rootDiskPVC(box, name, fromSnap)
		if buildErr != nil {
			return nil, buildErr
		}
		logf.FromContext(ctx).Info("Creating root disk claim", "pvc", name, "size", size.String(), "fromSnapshot", fromSnap)
		if createErr := r.Create(ctx, wanted); createErr != nil {
			if isAlreadyExists(createErr) {
				// Another reconcile won the race or an unlabelled foreign PVC
				// already occupies the name; read live via APIReader.
				if getErr := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pvc); getErr != nil {
					return nil, fmt.Errorf("get root disk %s: %w", name, getErr)
				}
			} else {
				return nil, fmt.Errorf("create root disk %s: %w", name, createErr)
			}
		} else {
			return wanted, nil
		}
	} else if err != nil {
		return nil, fmt.Errorf("get root disk %s: %w", name, err)
	}

	if !isOwnedByDevBox(pvc, box) {
		return nil, fmt.Errorf("%w: persistentvolumeclaim %s/%s", errResourceNotOwned, pvc.Namespace, pvc.Name)
	}
	if !pvc.DeletionTimestamp.IsZero() {
		return nil, errRootDiskRestoreInProgress
	}
	if specSC := strings.TrimSpace(box.Spec.RootDisk.StorageClassName); specSC != "" &&
		pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName != specSC {
		return nil, fmt.Errorf("root disk %s uses storage class %q but the spec requires %q; "+
			"run a DevBoxOperation (ResetRootDisk) to move it", name, *pvc.Spec.StorageClassName, specSC)
	}
	if err := r.growRootDisk(ctx, pvc, size); err != nil {
		return nil, err
	}
	return pvc, nil
}

func (r *DevBoxReconciler) hasActiveRestoreOperation(ctx context.Context, box *devpilotv1alpha1.DevBox) (bool, error) {
	if r.UseFieldIndex && r.Client != nil {
		active, err := hasActiveRestoreOperation(ctx, r.Client, box, client.MatchingFields{indexActiveOpByDevBox: box.Name})
		if err != nil || active {
			return active, err
		}
		if r.APIReader != nil {
			// Server-side label-filtered live check catches an active
			// RestoreRootDisk that just deleted the PVC before entering the
			// informer cache without scanning unrelated historical operations.
			return hasActiveRestoreOperation(ctx, r.APIReader, box, client.MatchingLabels{LabelDevBoxName: box.Name})
		}
		return false, nil
	}
	return hasActiveRestoreOperation(ctx, r.reader(), box)
}

func hasActiveRestoreOperation(
	ctx context.Context, reader client.Reader, box *devpilotv1alpha1.DevBox, extraOpts ...client.ListOption,
) (bool, error) {
	list := &devpilotv1alpha1.DevBoxOperationList{}
	opts := append([]client.ListOption{client.InNamespace(box.Namespace)}, extraOpts...)
	if err := reader.List(ctx, list, opts...); err != nil {
		return false, fmt.Errorf("list devbox operations in %s: %w", box.Namespace, err)
	}
	for i := range list.Items {
		op := &list.Items[i]
		if op.Spec.DevBoxName != box.Name ||
			(op.Spec.Type != devpilotv1alpha1.OperationTypeRestoreRootDisk &&
				op.Spec.Type != devpilotv1alpha1.OperationTypeResetRootDisk) {
			continue
		}
		if !op.DeletionTimestamp.IsZero() {
			continue
		}
		if op.Status.Phase == "" ||
			op.Status.Phase == devpilotv1alpha1.OperationPhasePending ||
			op.Status.Phase == devpilotv1alpha1.OperationPhaseRunning {
			return true, nil
		}
	}
	return false, nil
}

// growRootDisk raises the requested size. Kubernetes never shrinks a claim, so
// a smaller spec is ignored rather than rejected at reconcile time.
func (r *DevBoxReconciler) growRootDisk(ctx context.Context, pvc *corev1.PersistentVolumeClaim, wanted apiresource.Quantity) error {
	if wanted.Cmp(pvc.Spec.Resources.Requests[corev1.ResourceStorage]) <= 0 {
		return nil
	}

	key := client.ObjectKeyFromObject(pvc)
	for range 3 {
		latest := &corev1.PersistentVolumeClaim{}
		if err := r.Get(ctx, key, latest); err != nil {
			return fmt.Errorf("get root disk %s for expansion: %w", key.Name, err)
		}
		if wanted.Cmp(latest.Spec.Resources.Requests[corev1.ResourceStorage]) <= 0 {
			return nil
		}
		before := latest.DeepCopy()
		requests := latest.Spec.Resources.Requests.DeepCopy()
		if requests == nil {
			requests = corev1.ResourceList{}
		}
		requests[corev1.ResourceStorage] = wanted
		latest.Spec.Resources.Requests = requests
		if err := r.Patch(ctx, latest, client.MergeFrom(before)); err != nil {
			if isConflict(err) {
				continue
			}
			return fmt.Errorf("expand root disk %s: %w", key.Name, err)
		}
		*pvc = *latest
		logf.FromContext(ctx).Info("Expanded root disk claim", "pvc", key.Name, "size", wanted.String())
		return nil
	}
	return fmt.Errorf("expand root disk %s: too many update conflicts", key.Name)
}

// rootDiskPVC builds the claim for a new DevBox, optionally cloning from a
// same-namespace VolumeSnapshot when fromSnapshot is non-empty.
func (r *DevBoxReconciler) rootDiskPVC(box *devpilotv1alpha1.DevBox, name, fromSnapshot string) (*corev1.PersistentVolumeClaim, error) {
	return buildRootDiskPVC(box, r.Scheme, r.Config, name, "", fromSnapshot)
}

func buildRootDiskPVC(
	box *devpilotv1alpha1.DevBox,
	scheme *runtime.Scheme,
	cfg Config,
	name, storageClassOverride, fromSnapshot string,
) (*corev1.PersistentVolumeClaim, error) {
	storageClass := strings.TrimSpace(storageClassOverride)
	if storageClass == "" {
		storageClass = strings.TrimSpace(box.Spec.RootDisk.StorageClassName)
	}
	if storageClass == "" {
		storageClass = strings.TrimSpace(cfg.DefaultRootDiskStorageClass)
	}
	if storageClass == "" {
		return nil, errRootDiskStorageClassRequired
	}
	mode := corev1.PersistentVolumeFilesystem
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: box.Namespace,
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: box.Name,
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{cfg.EffectiveRootDiskAccessMode()},
			StorageClassName: &storageClass,
			VolumeMode:       &mode,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: effectiveRootDiskSize(box),
				},
			},
		},
	}
	if snap := strings.TrimSpace(fromSnapshot); snap != "" {
		apiGroup := snapshotv1.GroupName
		pvc.Spec.DataSource = &corev1.TypedLocalObjectReference{
			APIGroup: &apiGroup,
			Kind:     "VolumeSnapshot",
			Name:     snap,
		}
	}
	if err := ctrlSetOwner(pvc, box, scheme); err != nil {
		return nil, fmt.Errorf("set owner reference on root disk claim: %w", err)
	}
	return pvc, nil
}

// validateVolumeSnapshotForRootDisk verifies that snapshotName exists in
// namespace, is ReadyToUse, and fits within targetSize.
func validateVolumeSnapshotForRootDisk(
	ctx context.Context, reader client.Reader, namespace, snapshotName string, targetSize apiresource.Quantity,
) error {
	if reader == nil {
		return fmt.Errorf("cannot verify volume snapshot %q without API reader", snapshotName)
	}
	snap := &snapshotv1.VolumeSnapshot{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: snapshotName}, snap); err != nil {
		if isNotFound(err) {
			return fmt.Errorf("volume snapshot %s/%s not found", namespace, snapshotName)
		}
		return fmt.Errorf("get volume snapshot %s/%s: %w", namespace, snapshotName, err)
	}
	if snap.Status == nil || snap.Status.ReadyToUse == nil || !*snap.Status.ReadyToUse {
		return fmt.Errorf("volume snapshot %s/%s is not ready to use yet", namespace, snapshotName)
	}
	if !snap.DeletionTimestamp.IsZero() {
		return fmt.Errorf("volume snapshot %s/%s is being deleted", namespace, snapshotName)
	}
	if snap.Labels[devpilotv1alpha1.LabelCommit] != "" {
		return fmt.Errorf("volume snapshot %s/%s is an ephemeral commit snapshot and cannot be cloned", namespace, snapshotName)
	}
	if snap.Status.RestoreSize != nil && snap.Status.RestoreSize.Cmp(targetSize) > 0 {
		return fmt.Errorf("volume snapshot %s/%s restore size %s exceeds rootDisk.size %s",
			namespace, snapshotName, snap.Status.RestoreSize.String(), targetSize.String())
	}
	return nil
}

// effectiveDockerDiskSize returns spec.docker.dataDisk.size, falling back to 50Gi.
func effectiveDockerDiskSize(box *devpilotv1alpha1.DevBox) apiresource.Quantity {
	if box != nil && box.Spec.Docker != nil && box.Spec.Docker.DataDisk != nil && !box.Spec.Docker.DataDisk.Size.IsZero() {
		return box.Spec.Docker.DataDisk.Size
	}
	return apiresource.MustParse(devpilotv1alpha1.DefaultDockerDiskSize)
}

// ensureDockerDisk creates the persistent Docker data disk claim (<name>-docker)
// when missing and grows it in place when spec.docker.dataDisk.size increases.
func (r *DevBoxReconciler) ensureDockerDisk(
	ctx context.Context, box *devpilotv1alpha1.DevBox, rootDiskPVC *corev1.PersistentVolumeClaim,
) (*corev1.PersistentVolumeClaim, error) {
	return r.ensureDockerDiskWithCreate(ctx, box, rootDiskPVC, true)
}

func (r *DevBoxReconciler) ensureDockerDiskWithCreate(
	ctx context.Context, box *devpilotv1alpha1.DevBox, rootDiskPVC *corev1.PersistentVolumeClaim, allowCreate bool,
) (*corev1.PersistentVolumeClaim, error) {
	name := box.Name + DockerDiskPVCSuffix
	size := effectiveDockerDiskSize(box)
	pvc := &corev1.PersistentVolumeClaim{}
	err := r.Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pvc)
	if isNotFound(err) {
		if !allowCreate {
			return nil, nil
		}
		wanted, buildErr := r.dockerDiskPVC(box, name, rootDiskPVC)
		if buildErr != nil {
			return nil, buildErr
		}
		logf.FromContext(ctx).Info("Creating Docker data disk claim", "pvc", name, "size", size.String())
		if createErr := r.Create(ctx, wanted); createErr != nil {
			if isAlreadyExists(createErr) {
				if getErr := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pvc); getErr != nil {
					return nil, fmt.Errorf("get Docker disk %s: %w", name, getErr)
				}
			} else {
				return nil, fmt.Errorf("create Docker disk %s: %w", name, createErr)
			}
		} else {
			return wanted, nil
		}
	} else if err != nil {
		return nil, fmt.Errorf("get Docker disk %s: %w", name, err)
	}

	if !isOwnedByDevBox(pvc, box) {
		return nil, fmt.Errorf("%w: persistentvolumeclaim %s/%s", errResourceNotOwned, pvc.Namespace, pvc.Name)
	}
	if !pvc.DeletionTimestamp.IsZero() {
		return nil, errRootDiskRestoreInProgress
	}
	if specSC := strings.TrimSpace(box.Spec.Docker.DataDisk.StorageClassName); specSC != "" &&
		pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName != specSC {
		return nil, fmt.Errorf("docker disk %s uses storage class %q but the spec requires %q; "+
			"run a DevBoxOperation (ResetRootDisk) to move it", name, *pvc.Spec.StorageClassName, specSC)
	}
	if err := r.growRootDisk(ctx, pvc, size); err != nil {
		return nil, err
	}
	return pvc, nil
}

func (r *DevBoxReconciler) dockerDiskPVC(
	box *devpilotv1alpha1.DevBox, name string, rootDiskPVC *corev1.PersistentVolumeClaim,
) (*corev1.PersistentVolumeClaim, error) {
	storageClass := strings.TrimSpace(box.Spec.Docker.DataDisk.StorageClassName)
	if storageClass == "" && rootDiskPVC != nil && rootDiskPVC.Spec.StorageClassName != nil {
		storageClass = strings.TrimSpace(*rootDiskPVC.Spec.StorageClassName)
	}
	if storageClass == "" {
		storageClass = strings.TrimSpace(box.Spec.RootDisk.StorageClassName)
	}
	if storageClass == "" {
		storageClass = strings.TrimSpace(r.Config.DefaultRootDiskStorageClass)
	}
	if storageClass == "" {
		return nil, errRootDiskStorageClassRequired
	}
	mode := corev1.PersistentVolumeFilesystem
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: box.Namespace,
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: box.Name,
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{r.Config.EffectiveRootDiskAccessMode()},
			StorageClassName: &storageClass,
			VolumeMode:       &mode,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: effectiveDockerDiskSize(box),
				},
			},
		},
	}
	if err := ctrlSetOwner(pvc, box, r.Scheme); err != nil {
		return nil, fmt.Errorf("set owner reference on Docker disk claim: %w", err)
	}
	return pvc, nil
}

// effectiveImagePullSecrets merges spec.imagePullSecrets with the operator's
// RegistrySecret (when configured and authorized for box.Spec.Image) in order
// without duplicates, defensively filtering out any operator-managed Secrets.
func (r *DevBoxReconciler) effectiveImagePullSecrets(ctx context.Context, box *devpilotv1alpha1.DevBox) []corev1.LocalObjectReference {
	if box == nil {
		return nil
	}
	return r.effectiveImagePullSecretsForImage(ctx, box, box.Spec.Image)
}

func (r *DevBoxReconciler) effectiveImagePullSecretsForImage(
	ctx context.Context, box *devpilotv1alpha1.DevBox, targetImage string,
) []corev1.LocalObjectReference {
	if box == nil {
		return nil
	}
	if strings.TrimSpace(targetImage) == "" {
		targetImage = box.Spec.Image
	}
	seen := make(map[string]struct{}, len(box.Spec.ImagePullSecrets)+1)
	out := make([]corev1.LocalObjectReference, 0, len(box.Spec.ImagePullSecrets)+1)
	for _, ref := range box.Spec.ImagePullSecrets {
		secName := strings.TrimSpace(ref.Name)
		if secName == "" {
			continue
		}
		if _, dup := seen[secName]; dup {
			continue
		}
		if r.isForbiddenUserSecretRef(ctx, box.Namespace, secName) {
			continue
		}
		seen[secName] = struct{}{}
		out = append(out, corev1.LocalObjectReference{Name: secName})
	}
	if regSecret := r.Config.RegistrySecret; regSecret != "" && r.reader() != nil &&
		r.allowOperatorRegistrySecretForImage(box.Namespace, targetImage) {
		if _, dup := seen[regSecret]; !dup {
			sec := &corev1.Secret{}
			if err := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: regSecret}, sec); err == nil &&
				!isManagedDevBoxSecret(sec) {
				seen[regSecret] = struct{}{}
				out = append(out, corev1.LocalObjectReference{Name: regSecret})
			}
		}
	}
	if pullSecret := strings.TrimSpace(r.Config.CommitPullSecret); pullSecret != "" &&
		!policy.IsManagedSecretName(pullSecret) && r.reader() != nil &&
		r.Config.AllowOperatorCommitPullSecretForImage(box.Namespace, targetImage) {
		if _, dup := seen[pullSecret]; !dup {
			sec := &corev1.Secret{}
			if err := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: pullSecret}, sec); err == nil &&
				!isManagedDevBoxSecret(sec) &&
				(sec.Type == corev1.SecretTypeDockerConfigJson || sec.Type == corev1.SecretTypeDockercfg) {
				seen[pullSecret] = struct{}{}
				out = append(out, corev1.LocalObjectReference{Name: pullSecret})
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (r *DevBoxReconciler) isForbiddenUserSecretRef(ctx context.Context, namespace, secName string) bool {
	if policy.IsManagedSecretName(secName) ||
		(r.Config.RegistrySecret != "" && secName == r.Config.RegistrySecret) ||
		(strings.TrimSpace(r.Config.CommitPullSecret) != "" && secName == strings.TrimSpace(r.Config.CommitPullSecret)) {
		return true
	}
	if r.reader() == nil {
		return false
	}
	sec := &corev1.Secret{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: secName}, sec); err == nil {
		return isManagedDevBoxSecret(sec)
	}
	return false
}

func (r *DevBoxReconciler) buildPod(ctx context.Context, box *devpilotv1alpha1.DevBox, pvc *corev1.PersistentVolumeClaim, info ImageInfo, rebase bool) (*corev1.Pod, error) {
	if dockerEnabled(box) && !r.Config.EnableDocker {
		return nil, errDockerDisabled
	}
	if err := r.validateKubernetesAccess(ctx, box); err != nil {
		return nil, err
	}
	if err := r.validateExtraVolumes(ctx, box); err != nil {
		return nil, err
	}
	resources := containerResourcesWithConfig(r.Config, box)
	hash, err := r.podSpecHash(box, pvc.Name, info)
	if err != nil {
		return nil, err
	}
	runtimeClass, hasGPU := r.Config.gpuRuntimeClass(resources)
	rdmaEnabled := r.Config.EnableRDMA && r.Config.HasRDMARequest(resources)

	env := []corev1.EnvVar{
		{Name: "DEVBOX_BASE_IMAGE", Value: info.ImageRef},
		{Name: "DEVBOX_BASE_IMAGE_DIGEST", Value: info.Digest},
		{Name: "DEVBOX_ROOT_DISK", Value: RootDiskMountPath},
		{Name: initroot.EnvStateDir, Value: StateMountPath},
		{Name: "HOME", Value: "/root"},
	}
	// Always neutralize any image-baked NVIDIA_VISIBLE_DEVICES=all when the
	// DevBox does not explicitly request a GPU (including when an instance-type
	// label is present: a GPU webhook that injects GPUs can override this env).
	if hasGPU {
		env = append(env, corev1.EnvVar{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: "compute,utility"})
	} else {
		env = append(env, corev1.EnvVar{Name: "NVIDIA_VISIBLE_DEVICES", Value: "void"})
	}
	if box.Spec.KubernetesAccess != nil && !hasEnvVar(box.Spec.Env, "KUBECONFIG") {
		env = append(env, corev1.EnvVar{Name: "KUBECONFIG", Value: KubeconfigStatePath})
	}
	env = append(env, box.Spec.Env...)

	// Only explicitly allowlisted scheduling/platform keys propagate from the
	// DevBox to its Pod; operator-owned keys are always written directly below.
	labels := filterAllowedMetadata(box.Labels, r.Config.AllowedPodLabelSet())
	labels[LabelManagedBy] = ValueManagedBy
	labels[LabelDevBoxName] = box.Name
	labels[LabelPodRole] = PodRoleWorkload

	annotations := filterAllowedMetadata(box.Annotations, r.Config.AllowedPodAnnotationSet())
	if rdmaEnabled {
		if networks := strings.TrimSpace(box.Annotations[AnnotationMultusNetworks]); networks != "" {
			validated, valErr := validateMultusNetworks(networks, box.Namespace, r.Config.RDMAAllowedNetworks)
			if valErr != nil {
				return nil, valErr
			}
			annotations[AnnotationMultusNetworks] = validated
		}
	}
	annotations[AnnotationSpecHash] = hash
	annotations[devpilotv1alpha1.AnnotationOverlayMount] = RootDiskMountPath
	annotations[devpilotv1alpha1.AnnotationOverlayBaseImage] = info.ImageRef
	annotations[devpilotv1alpha1.AnnotationOverlayBaseDigest] = info.Digest
	if rebase {
		annotations[devpilotv1alpha1.AnnotationOverlayReset] = annotationValueTrue
	}
	// When a Pod-level mutating webhook injects the memory limit the
	// controller cannot size /dev/shm emptyDir, so overlay-nri resizes
	// /dev/shm to this percentage of the container's memory limit before start.
	if shmSizeLimit(box, resources) == nil {
		annotations[devpilotv1alpha1.AnnotationOverlayShmSizePercent] = strconv.Itoa(int(shmSizePercent(box)))
	}
	if dockerEnabled(box) {
		annotations[devpilotv1alpha1.AnnotationDockerMount] = DockerMountPath
		if dockerPersistent(box) {
			annotations[devpilotv1alpha1.AnnotationDockerDataMount] = DockerDataMountPath
		} else {
			annotations[devpilotv1alpha1.AnnotationDockerStorageLimit] = r.Config.EffectiveDockerStorageLimit()
		}
		if sec := box.Spec.Security; sec != nil && sec.RunAsUser != nil && *sec.RunAsUser > 0 {
			annotations[devpilotv1alpha1.AnnotationDockerSocketUID] = strconv.FormatInt(*sec.RunAsUser, 10)
			if sec.RunAsGroup != nil && *sec.RunAsGroup >= 0 {
				annotations[devpilotv1alpha1.AnnotationDockerSocketGID] = strconv.FormatInt(*sec.RunAsGroup, 10)
			}
		}
	}
	if r.Config.EnableResourceView {
		annotations[devpilotv1alpha1.AnnotationResViewEnable] = annotationValueTrue
		annotations[devpilotv1alpha1.AnnotationResViewScope] = "pod"
		annotations[devpilotv1alpha1.AnnotationResViewSingleProcessOOM] = annotationValueTrue
	}

	pullSecrets := r.effectiveImagePullSecretsForImage(ctx, box, info.ImageRef)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        box.Name + PodSuffix,
			Namespace:   box.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			Hostname:                      podHostname(box.Name),
			RestartPolicy:                 corev1.RestartPolicyNever,
			TerminationGracePeriodSeconds: new(PodTerminationGracePeriodSeconds),
			AutomountServiceAccountToken:  new(false),
			EnableServiceLinks:            new(false),
			// overlay-nri assembles the persistent userxattr OverlayFS on the host
			// before pivot_root, so every container in the Pod runs unprivileged
			// under RuntimeDefault Seccomp without CAP_SYS_ADMIN or CAP_MKNOD.
			SecurityContext:  podSecurityContextForBox(r.Config, box.Spec.Security),
			ImagePullSecrets: pullSecrets,
			InitContainers:   []corev1.Container{devBoxInitContainer(r.Config.InitImage, resources)},
			Containers:       []corev1.Container{mainContainer(box, info, env, resources, rdmaEnabled, len(pullSecrets) > 0)},
			Volumes:          volumes(box, pvc, resources),
			NodeSelector:     r.effectiveNodeSelectors(box),
			Tolerations:      box.Spec.Tolerations,
			Affinity:         r.nodeAffinityForBox(box, info),
		},
	}
	if runtimeClass != "" {
		pod.Spec.RuntimeClassName = new(runtimeClass)
	}
	if box.Spec.KubernetesAccess != nil {
		pod.Spec.ServiceAccountName = strings.TrimSpace(box.Spec.KubernetesAccess.ServiceAccountName)
	}
	if err := ctrlSetOwner(pod, box, r.Scheme); err != nil {
		return nil, fmt.Errorf("set owner reference on pod: %w", err)
	}
	return pod, nil
}

// podSecurityContext builds the pod-level security context for a DevBox pod.
// When PingGroupRange is enabled, it sets the Kubernetes safe sysctl
// net.ipv4.ping_group_range so ping uses unprivileged SOCK_DGRAM ICMP sockets
// without granting CAP_NET_RAW.
func podSecurityContext(cfg Config) *corev1.PodSecurityContext {
	return podSecurityContextForBox(cfg, nil)
}

func podSecurityContextForBox(cfg Config, sec *devpilotv1alpha1.DevBoxSecurity) *corev1.PodSecurityContext {
	sc := &corev1.PodSecurityContext{
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if pingRange := cfg.EffectivePingGroupRange(); pingRange != "" {
		sc.Sysctls = []corev1.Sysctl{
			{Name: PingGroupRangeSysctl, Value: pingRange},
		}
	}
	if sec != nil {
		if sec.FSGroup != nil {
			sc.FSGroup = new(*sec.FSGroup)
		}
		if len(sec.SupplementalGroups) > 0 {
			sc.SupplementalGroups = slices.Clone(sec.SupplementalGroups)
		}
	}
	return sc
}

// podHostname returns the Linux hostname for the DevBox container: the DevBox
// name itself when it is already a valid RFC 1123 label, or a sanitized/bounded
// DNS label otherwise so Pod creation never fails on dotted or >63-char names.
func podHostname(name string) string {
	if len(validation.IsDNS1123Label(name)) == 0 {
		return name
	}
	return publishedDNSLabel(name)
}

// devboxPodCandidateNames returns the ordered Pod names to check for a DevBox:
// the canonical name (<devbox>), any recorded status.podName, and the legacy
// <devbox>-pod name so existing running pods are adopted across upgrades
// without triggering RWO multi-attach conflicts.
func devboxPodCandidateNames(box *devpilotv1alpha1.DevBox) []string {
	names := []string{box.Name + PodSuffix}
	for _, extra := range []string{box.Status.PodName, box.Name + legacyPodSuffix} {
		if extra != "" && !slices.Contains(names, extra) {
			names = append(names, extra)
		}
	}
	return names
}

// findDevBoxPod returns the live pod owned by the DevBox (preferring the
// canonical name and falling back to legacy names), or nil when none exists.
// If an unowned pod occupies the canonical name, errResourceNotOwned is
// returned so the controller never adopts, modifies, execs into, or deletes it.
func findDevBoxPod(ctx context.Context, reader client.Reader, box *devpilotv1alpha1.DevBox) (*corev1.Pod, error) {
	canonical := box.Name + PodSuffix
	for _, podName := range devboxPodCandidateNames(box) {
		pod := &corev1.Pod{}
		key := types.NamespacedName{Namespace: box.Namespace, Name: podName}
		if err := reader.Get(ctx, key, pod); err == nil {
			if isOwnedByDevBox(pod, box) {
				return pod, nil
			}
			if podName == canonical {
				return nil, fmt.Errorf("%w: pod %s/%s", errResourceNotOwned, pod.Namespace, pod.Name)
			}
			// An unrelated pod holding a legacy candidate name is ignored.
			continue
		} else if !isNotFound(err) {
			return nil, fmt.Errorf("get pod %s: %w", podName, err)
		}
	}
	return nil, nil
}

const (
	shmMountPath   = "/dev/shm"
	stateSizeLimit = "16Mi"
)

// validateMultusNetworks validates k8s.v1.cni.cncf.io/networks annotation values.
// Only comma-separated [<namespace>/]<name>[@<iface>] entries are accepted; JSON
// network specifications are rejected so tenants cannot inject arbitrary IPs,
// MACs, routes, or CNI args. Cross-namespace NetworkAttachmentDefinitions are
// denied unless explicitly present in allowed.
func validateMultusNetworks(raw, boxNamespace string, allowed []string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") || strings.ContainsAny(trimmed, "{}\n\r\t") {
		return "", fmt.Errorf("annotation %s must be a comma-separated list of [<namespace>/]<name>[@<iface>], not JSON", AnnotationMultusNetworks)
	}
	var allowedSet map[string]struct{}
	if len(allowed) > 0 {
		allowedSet = make(map[string]struct{}, len(allowed))
		for _, a := range allowed {
			if v := strings.TrimSpace(a); v != "" {
				allowedSet[v] = struct{}{}
			}
		}
	}
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			return "", fmt.Errorf("annotation %s contains an empty network entry", AnnotationMultusNetworks)
		}
		refPart, ifacePart, hasIface := strings.Cut(entry, "@")
		if hasIface {
			if err := validateMultusIfaceName(ifacePart); err != nil {
				return "", fmt.Errorf("annotation %s entry %q: %w", AnnotationMultusNetworks, entry, err)
			}
		}
		var nadNS, nadName string
		if before, after, hasSlash := strings.Cut(refPart, "/"); hasSlash {
			if strings.Contains(after, "/") {
				return "", fmt.Errorf("annotation %s entry %q has invalid network reference", AnnotationMultusNetworks, entry)
			}
			nadNS = before
			nadName = after
			if len(validation.IsDNS1123Label(nadNS)) > 0 {
				return "", fmt.Errorf("annotation %s entry %q has invalid namespace %q", AnnotationMultusNetworks, entry, nadNS)
			}
		} else {
			nadNS = boxNamespace
			nadName = refPart
		}
		if nadName == "" || len(validation.IsDNS1123Subdomain(nadName)) > 0 {
			return "", fmt.Errorf("annotation %s entry %q has invalid network name %q", AnnotationMultusNetworks, entry, nadName)
		}
		canonical := nadNS + "/" + nadName
		if len(allowedSet) > 0 {
			_, okFull := allowedSet[canonical]
			_, okBare := allowedSet[nadName]
			if !okFull && (nadNS != boxNamespace || !okBare) {
				return "", fmt.Errorf("annotation %s network %q is not in --rdma-allowed-networks", AnnotationMultusNetworks, canonical)
			}
		} else if nadNS != boxNamespace {
			return "", fmt.Errorf("annotation %s cross-namespace network %q is forbidden unless explicitly listed in --rdma-allowed-networks",
				AnnotationMultusNetworks, canonical)
		}
		out = append(out, entry)
	}
	return strings.Join(out, ","), nil
}

func validateMultusIfaceName(iface string) error {
	if iface == "" || len(iface) > 15 {
		return fmt.Errorf("interface name %q must be 1-15 characters", iface)
	}
	for i := range len(iface) {
		ch := iface[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			continue
		}
		return fmt.Errorf("interface name %q contains invalid character %q", iface, ch)
	}
	return nil
}

// validateExtraVolumes rejects user volumes, env/envFrom entries, tolerations,
// probes, and access settings that violate operator security invariants
// (including defaults merged from a DevBoxTemplate or submitted when admission
// webhooks are disabled).
func (r *DevBoxReconciler) validateExtraVolumes(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	ownRoot := rootDiskClaimName(box)
	ownDocker := dockerDiskClaimName(box)
	seenMountPaths := make(map[string]string, len(box.Spec.Volumes))
	for _, extra := range extraVolumes(box) {
		if extra.SubPath != "" && !policy.IsCleanRelativePath(extra.SubPath) {
			return fmt.Errorf("volume %q has invalid subPath %q: must be a clean relative path without leading '/', '.', or '..'",
				extra.Name, extra.SubPath)
		}
		if err := validateVolumeMountPath(extra.Name, extra.MountPath, seenMountPaths); err != nil {
			return err
		}
		if extra.PersistentVolumeClaim != nil {
			claim := strings.TrimSpace(extra.PersistentVolumeClaim.ClaimName)
			if claim == "" {
				continue
			}
			if policy.IsManagedPVCName(claim) || claim == ownRoot || claim == ownDocker {
				return fmt.Errorf("volume %q references managed DevBox PVC %q, which cannot be mounted via spec.volumes", extra.Name, claim)
			}
			if r.reader() == nil {
				continue
			}
			pvc := &corev1.PersistentVolumeClaim{}
			if err := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: claim}, pvc); err == nil {
				if isManagedDevBoxPVC(pvc) {
					return fmt.Errorf("volume %q references devbox-managed PVC %q, which cannot be mounted via spec.volumes", extra.Name, claim)
				}
			} else if !isNotFound(err) {
				return fmt.Errorf("verify volume %q claim %q: %w", extra.Name, claim, err)
			}
		}
		if extra.Secret != nil {
			secName := strings.TrimSpace(extra.Secret.SecretName)
			if secName == "" {
				continue
			}
			if err := r.validateManagedSecretRef(ctx, box.Namespace, secName, fmt.Sprintf("volume %q", extra.Name), "spec.volumes"); err != nil {
				return err
			}
		}
		if extra.EmptyDir != nil {
			switch extra.EmptyDir.Medium {
			case corev1.StorageMediumDefault:
				if extra.EmptyDir.SizeLimit != nil && extra.EmptyDir.SizeLimit.Sign() < 0 {
					return fmt.Errorf("volume %q emptyDir.sizeLimit must be non-negative", extra.Name)
				}
			case corev1.StorageMediumMemory:
				if extra.EmptyDir.SizeLimit == nil || extra.EmptyDir.SizeLimit.Sign() <= 0 {
					return fmt.Errorf("volume %q emptyDir.sizeLimit must be positive when medium is Memory", extra.Name)
				}
			default:
				return fmt.Errorf("volume %q emptyDir.medium %q is forbidden (only default or Memory is allowed)", extra.Name, extra.EmptyDir.Medium)
			}
		}
	}
	if err := r.validateImagePullSecrets(ctx, box); err != nil {
		return err
	}
	if err := r.validateEnv(ctx, box); err != nil {
		return err
	}
	if err := r.validateEnvFrom(ctx, box); err != nil {
		return err
	}
	if err := r.validateKubernetesAccess(ctx, box); err != nil {
		return err
	}
	return validateEffectivePodSecurity(box)
}

func hasEnvVar(env []corev1.EnvVar, name string) bool {
	for i := range env {
		if env[i].Name == name {
			return true
		}
	}
	return false
}

// validateKubernetesAccess enforces operator-side policy on spec.kubernetesAccess
// (feature flag, non-default SA, allowlist, token TTL, and optional SA label
// requirement) as defense-in-depth for template-merged specs or clusters without
// admission webhooks.
func (r *DevBoxReconciler) validateKubernetesAccess(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	if box == nil || box.Spec.KubernetesAccess == nil {
		return nil
	}
	ka := box.Spec.KubernetesAccess
	if !r.Config.EnableKubernetesAccess {
		return errKubernetesAccessDisabled
	}
	if err := policy.ValidateKubernetesAccess(
		ka.ServiceAccountName,
		ka.ExpirationSeconds,
		ka.Audience,
		r.Config.EnableKubernetesAccess,
		r.Config.AllowedKubernetesServiceAccounts,
	); err != nil {
		return err
	}
	saName := strings.TrimSpace(ka.ServiceAccountName)
	if msgs := validation.IsDNS1123Subdomain(saName); len(msgs) > 0 {
		return fmt.Errorf("spec.kubernetesAccess.serviceAccountName %q is invalid: %s", saName, strings.Join(msgs, "; "))
	}
	if key, val, ok := r.Config.KubernetesSARequiredLabelPair(); ok {
		if r.reader() == nil {
			return fmt.Errorf("cannot verify required label %s=%s on ServiceAccount %s/%s without API reader", key, val, box.Namespace, saName)
		}
		sa := &corev1.ServiceAccount{}
		if err := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: saName}, sa); err != nil {
			if isNotFound(err) {
				return fmt.Errorf("ServiceAccount %s/%s referenced by spec.kubernetesAccess not found", box.Namespace, saName)
			}
			return fmt.Errorf("get ServiceAccount %s/%s for spec.kubernetesAccess: %w", box.Namespace, saName, err)
		}
		if sa.Labels[key] != val {
			return fmt.Errorf("ServiceAccount %s/%s does not carry required label %s=%s", box.Namespace, saName, key, val)
		}
	}
	return nil
}

func (r *DevBoxReconciler) validateImagePullSecrets(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	for i, ref := range box.Spec.ImagePullSecrets {
		secName := strings.TrimSpace(ref.Name)
		if secName == "" {
			continue
		}
		if err := r.validateManagedSecretRef(ctx, box.Namespace, secName,
			fmt.Sprintf("imagePullSecrets[%d]", i), "spec.imagePullSecrets"); err != nil {
			return err
		}
	}
	return nil
}

func (r *DevBoxReconciler) validateEnv(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	for i, entry := range box.Spec.Env {
		if policy.IsForbiddenEnvName(entry.Name) {
			return fmt.Errorf("env[%d] name %q is forbidden in spec.env", i, entry.Name)
		}
		if entry.ValueFrom == nil || entry.ValueFrom.SecretKeyRef == nil {
			continue
		}
		secName := strings.TrimSpace(entry.ValueFrom.SecretKeyRef.Name)
		if secName == "" {
			continue
		}
		if err := r.validateManagedSecretRef(ctx, box.Namespace, secName, fmt.Sprintf("env[%d]", i), "spec.env"); err != nil {
			return err
		}
	}
	return nil
}

func validateVolumeMountPath(volName, mountPath string, seen map[string]string) error {
	if !policy.IsCleanNonRootAbsPath(mountPath) {
		return fmt.Errorf("volume %q has invalid mountPath %q: must be a clean non-root absolute path", volName, mountPath)
	}
	if conflict := policy.ForbiddenVolumeMountTarget(mountPath); conflict != "" {
		return fmt.Errorf("volume %q mountPath %q must not shadow or mount inside %s", volName, mountPath, conflict)
	}
	if prev, dup := seen[mountPath]; dup {
		return fmt.Errorf("volume %q mountPath %q is already used by volume %q", volName, mountPath, prev)
	}
	seen[mountPath] = volName
	return nil
}

func validateEffectivePodSecurity(box *devpilotv1alpha1.DevBox) error {
	if box.Spec.WorkingDir != "" && !policy.IsCleanAbsPath(box.Spec.WorkingDir) {
		return fmt.Errorf("workingDir %q must be a clean normalized absolute path", box.Spec.WorkingDir)
	}
	for i, t := range box.Spec.Tolerations {
		if policy.IsForbiddenToleration(t.Key, string(t.Operator)) {
			return fmt.Errorf("tolerations[%d]: tolerating %q is forbidden", i, t.Key)
		}
	}
	if err := validateControllerProbeHost("readinessProbe", box.Spec.ReadinessProbe); err != nil {
		return err
	}
	if err := validateControllerProbeHost("startupProbe", box.Spec.StartupProbe); err != nil {
		return err
	}
	if box.Spec.Access.SSH != nil {
		if sh := box.Spec.Access.SSH.Shell; sh != "" {
			if !policy.IsCleanNonRootAbsPath(sh) || policy.HasWhitespaceOrControl(sh) {
				return fmt.Errorf("access.ssh.shell %q must be a clean non-root absolute path without whitespace", sh)
			}
		}
		for i, key := range box.Spec.Access.SSH.AuthorizedKeys {
			if err := policy.ValidateSSHAuthorizedKey(key); err != nil {
				return fmt.Errorf("access.ssh.authorizedKeys[%d]: %w", i, err)
			}
		}
	}
	sshOn := sshEnabled(box)
	seenPorts := make(map[int32]string, len(box.Spec.Access.Ports))
	for i, p := range box.Spec.Access.Ports {
		if p.Name == SSHServicePortName {
			return fmt.Errorf("access.ports[%d] name %q is reserved for the operator's SSH port", i, p.Name)
		}
		if sshOn && p.Port == SSHPort {
			return fmt.Errorf("access.ports[%d] port %d is reserved by the built-in SSH server", i, p.Port)
		}
		if prev, dup := seenPorts[p.Port]; dup {
			return fmt.Errorf("access.ports[%d] port %d is already used by %q", i, p.Port, prev)
		}
		seenPorts[p.Port] = p.Name
	}
	return nil
}

func validateControllerProbeHost(fieldName string, p *devpilotv1alpha1.DevBoxProbe) error {
	if p == nil {
		return nil
	}
	if p.HTTPGet != nil {
		if err := policy.ValidateProbeHost(p.HTTPGet.Host); err != nil {
			return fmt.Errorf("%s: %w", fieldName, err)
		}
	}
	if p.TCPSocket != nil {
		if err := policy.ValidateProbeHost(p.TCPSocket.Host); err != nil {
			return fmt.Errorf("%s: %w", fieldName, err)
		}
	}
	return nil
}

func (r *DevBoxReconciler) validateEnvFrom(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	for i, src := range box.Spec.EnvFrom {
		if policy.IsForbiddenEnvFromPrefix(src.Prefix) {
			return fmt.Errorf("envFrom[%d] prefix %q must not start with reserved DEVBOX_, NVIDIA_, or LD_ prefixes", i, src.Prefix)
		}
		if src.ConfigMapRef != nil {
			cmName := strings.TrimSpace(src.ConfigMapRef.Name)
			if cmName != "" && r.reader() != nil {
				cm := &corev1.ConfigMap{}
				if err := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: cmName}, cm); err == nil {
					for k := range cm.Data {
						if policy.IsForbiddenEnvName(src.Prefix + k) {
							return fmt.Errorf("envFrom[%d] configMap %q defines forbidden environment variable %q", i, cmName, src.Prefix+k)
						}
					}
				} else if !isNotFound(err) {
					return fmt.Errorf("verify envFrom[%d] configMap %q: %w", i, cmName, err)
				}
			}
		}
		if src.SecretRef == nil {
			continue
		}
		secName := strings.TrimSpace(src.SecretRef.Name)
		if secName == "" {
			continue
		}
		if err := r.validateManagedSecretRef(ctx, box.Namespace, secName, fmt.Sprintf("envFrom[%d]", i), "spec.envFrom"); err != nil {
			return err
		}
		if r.reader() != nil {
			sec := &corev1.Secret{}
			if err := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: secName}, sec); err == nil {
				for k := range sec.Data {
					if policy.IsForbiddenEnvName(src.Prefix + k) {
						return fmt.Errorf("envFrom[%d] secret %q defines forbidden environment variable %q", i, secName, src.Prefix+k)
					}
				}
			} else if !isNotFound(err) {
				return fmt.Errorf("verify envFrom[%d] secret %q: %w", i, secName, err)
			}
		}
	}
	return nil
}

func (r *DevBoxReconciler) validateManagedSecretRef(
	ctx context.Context, namespace, secName, refDesc, fieldDesc string,
) error {
	if policy.IsManagedSecretName(secName) ||
		(r.Config.RegistrySecret != "" && secName == r.Config.RegistrySecret) ||
		(strings.TrimSpace(r.Config.CommitPullSecret) != "" && secName == strings.TrimSpace(r.Config.CommitPullSecret)) {
		return fmt.Errorf("%s references managed DevBox Secret %q, which cannot be mounted via %s", refDesc, secName, fieldDesc)
	}
	if r.reader() == nil {
		return nil
	}
	sec := &corev1.Secret{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: secName}, sec); err == nil {
		if isManagedDevBoxSecret(sec) {
			return fmt.Errorf("%s references devbox-managed Secret %q, which cannot be mounted via %s", refDesc, secName, fieldDesc)
		}
	} else if !isNotFound(err) {
		return fmt.Errorf("verify %s secret %q: %w", refDesc, secName, err)
	}
	return nil
}

func isManagedDevBoxSecret(sec *corev1.Secret) bool {
	if sec == nil {
		return false
	}
	if sec.Labels[LabelManagedBy] == ValueManagedBy {
		return true
	}
	for _, ref := range sec.OwnerReferences {
		if ref.Kind == kindDevBox || ref.Kind == "DevBoxCommit" || ref.Kind == "ImagePrewarm" {
			return true
		}
	}
	return false
}

// initContainer copies the helper binary into the shared emptyDir. The user
// image needs neither a shell nor cp, so arbitrary distroless images work.
func initContainer(image string) corev1.Container {
	return corev1.Container{
		Name:            InitContainerName,
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/devbox-init"},
		Args:            []string{"--install=" + InitBinaryPath},
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:                new(int64(0)),
			AllowPrivilegeEscalation: new(false),
			ReadOnlyRootFilesystem:   new(true),
			// Seccomp stays RuntimeDefault here because initContainer only runs
			// "--install" (a file copy) before devbox-init drops privileges.
			SeccompProfile: &corev1.SeccompProfile{
				Type: corev1.SeccompProfileTypeRuntimeDefault,
			},
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{capabilityAll},
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: InitVolumeName, MountPath: InitMountPath},
		},
	}
}

const helperNonRootUID int64 = 65532

// nonRootInitContainer copies the helper binary as UID 65532 so zero-GPU
// ImagePrewarm and prepull helper pods satisfy PodSecurity "restricted".
func nonRootInitContainer(image string) corev1.Container {
	c := initContainer(image)
	c.SecurityContext.RunAsNonRoot = new(true)
	c.SecurityContext.RunAsUser = new(helperNonRootUID)
	return c
}

// devBoxInitContainer is the install init container of a DevBox pod. It
// carries the main container's CPU and memory shape: an init container without
// limits leaves the pod Burstable and its memory limit undeclared, which makes
// kubelet size the memory-backed /dev/shm to the whole node allocatable memory.
// Init containers do not add to the pod's effective request (that is the max
// of the init and the sum of the app containers), so this reserves nothing
// extra. Extended resources such as GPUs are not copied.
func devBoxInitContainer(image string, resources corev1.ResourceRequirements) corev1.Container {
	c := initContainer(image)
	pick := func(src corev1.ResourceList) corev1.ResourceList {
		out := corev1.ResourceList{}
		for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			if q, ok := src[name]; ok {
				out[name] = q.DeepCopy()
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	c.Resources = corev1.ResourceRequirements{Limits: pick(resources.Limits), Requests: pick(resources.Requests)}
	return c
}

// mainContainer runs devbox-init as PID 1, supervising the image's own
// entrypoint and built-in SSH server inside the overlay rootfs assembled by
// overlay-nri on the host.
func mainContainer(
	box *devpilotv1alpha1.DevBox,
	info ImageInfo,
	env []corev1.EnvVar,
	resources corev1.ResourceRequirements,
	rdmaEnabled bool,
	hasPullSecrets bool,
) corev1.Container {
	caps := []corev1.Capability{
		"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL",
		"NET_BIND_SERVICE", "SETGID", "SETUID", "SYS_CHROOT",
	}
	if rdmaEnabled {
		caps = append(caps, capabilityIPCLock)
	}
	pullPolicy := corev1.PullIfNotPresent
	if hasPullSecrets || len(box.Spec.ImagePullSecrets) > 0 {
		// Enforce registry authorization on private images so a tenant cannot
		// bypass credentials via a cached layer left by another tenant on the node.
		pullPolicy = corev1.PullAlways
	}
	return corev1.Container{
		Name: MainContainerName,
		// The pod pulls the pinned digest (via configured pull mirror when
		// active), never a tag that may have moved.
		Image:           pinnedImageRef(info.EffectivePullImageRef(), info.Digest),
		ImagePullPolicy: pullPolicy,
		Command:         append([]string{InitBinaryPath}, devBoxCommand(box, info)...),
		WorkingDir:      strings.TrimSpace(box.Spec.WorkingDir),
		Env:             env,
		EnvFrom:         cloneEnvFrom(box.Spec.EnvFrom),
		Resources:       resources,
		SecurityContext: &corev1.SecurityContext{
			// Keep container UID 0 so devbox-init binds SSH :22 and reads the
			// 0400/0600 hostkey before dropping credentials on supervised
			// commands, hooks, SSH shells, and SFTP helpers per spec.security.
			RunAsUser:                new(int64(0)),
			AllowPrivilegeEscalation: new(false),
			ReadOnlyRootFilesystem:   new(false),
			Capabilities: &corev1.Capabilities{
				Add:  caps,
				Drop: []corev1.Capability{capabilityAll},
			},
		},
		ReadinessProbe: readinessProbeForBox(box),
		StartupProbe:   toContainerProbe(box.Spec.StartupProbe),
		// Advertise the access ports so `kubectl describe pod` and any tooling
		// reading the pod spec see what the devbox serves, matching the Service.
		Ports:        containerPorts(box),
		VolumeMounts: volumeMounts(box),
	}
}

func cloneEnvFrom(src []corev1.EnvFromSource) []corev1.EnvFromSource {
	if len(src) == 0 {
		return nil
	}
	out := make([]corev1.EnvFromSource, len(src))
	for i := range src {
		out[i] = *src[i].DeepCopy()
	}
	return out
}

func toContainerProbe(p *devpilotv1alpha1.DevBoxProbe) *corev1.Probe {
	if p == nil {
		return nil
	}
	var handler corev1.ProbeHandler
	switch {
	case p.HTTPGet != nil:
		handler.HTTPGet = p.HTTPGet.DeepCopy()
		handler.HTTPGet.Host = ""
	case p.TCPSocket != nil:
		handler.TCPSocket = p.TCPSocket.DeepCopy()
		handler.TCPSocket.Host = ""
	default:
		return nil
	}
	return &corev1.Probe{
		ProbeHandler:        handler,
		InitialDelaySeconds: p.InitialDelaySeconds,
		PeriodSeconds:       p.PeriodSeconds,
		TimeoutSeconds:      p.TimeoutSeconds,
		SuccessThreshold:    p.SuccessThreshold,
		FailureThreshold:    p.FailureThreshold,
	}
}

func readinessProbeForBox(box *devpilotv1alpha1.DevBox) *corev1.Probe {
	if box == nil {
		return nil
	}
	if box.Spec.ReadinessProbe != nil {
		return toContainerProbe(box.Spec.ReadinessProbe)
	}
	if sshEnabled(box) {
		return &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				TCPSocket: &corev1.TCPSocketAction{
					Port: intstr.FromInt32(SSHPort),
				},
			},
			InitialDelaySeconds: 1,
			PeriodSeconds:       3,
			TimeoutSeconds:      2,
			FailureThreshold:    3,
		}
	}
	return nil
}

// containerPorts lists the ports the container listens on for each access path.
func containerPorts(box *devpilotv1alpha1.DevBox) []corev1.ContainerPort {
	ports := make([]corev1.ContainerPort, 0, 1+len(box.Spec.Access.Ports))
	if sshEnabled(box) {
		ports = append(ports, containerPort(SSHServicePortName, SSHPort))
	}
	for _, extra := range box.Spec.Access.Ports {
		ports = append(ports, containerPort(extra.Name, extra.Port))
	}
	return ports
}

// containerPort renders one container port with the shared TCP protocol.
func containerPort(name string, port int32) corev1.ContainerPort {
	return corev1.ContainerPort{Name: name, ContainerPort: port, Protocol: corev1.ProtocolTCP}
}

// volumeMounts lists the main container's mounts. The helper binary volume and
// SSH keys are mounted read-only; runtime state lives on a separate small
// emptyDir at StateMountPath.
func volumeMounts(box *devpilotv1alpha1.DevBox) []corev1.VolumeMount {
	mounts := []corev1.VolumeMount{
		{Name: InitVolumeName, MountPath: InitMountPath, ReadOnly: true},
		{Name: StateVolumeName, MountPath: StateMountPath},
		{Name: RootDiskVolumeName, MountPath: RootDiskMountPath},
		{Name: ShmVolumeName, MountPath: shmMountPath},
	}
	if dockerPersistent(box) {
		mounts = append(mounts, corev1.VolumeMount{
			Name:      DockerDiskVolumeName,
			MountPath: DockerDataMountPath,
		})
	}
	if sshEnabled(box) {
		mounts = append(mounts, corev1.VolumeMount{
			Name:      SSHVolumeName,
			MountPath: SSHMountPath,
			ReadOnly:  true,
		})
	}
	if box.Spec.KubernetesAccess != nil {
		mounts = append(mounts, corev1.VolumeMount{
			Name:      KubeAPIAccessVolumeName,
			MountPath: KubeAPIAccessMountPath,
			ReadOnly:  true,
		})
	}
	for _, extra := range extraVolumes(box) {
		ro := extra.ReadOnly || extra.Secret != nil || extra.ConfigMap != nil ||
			(extra.PersistentVolumeClaim != nil && extra.PersistentVolumeClaim.ReadOnly)
		mounts = append(mounts, corev1.VolumeMount{
			Name:      extra.Name,
			MountPath: extra.MountPath,
			SubPath:   extra.SubPath,
			ReadOnly:  ro,
		})
	}
	return mounts
}

// shellNames are the interpreters that exit immediately without a TTY: with
// stdin on /dev/null the shell reads EOF and quits, which turns a pod meant to
// host an interactive session into a Finished one.
var shellNames = map[string]struct{}{
	"bash": {}, "dash": {}, "ash": {}, "sh": {}, "zsh": {}, "fish": {},
}

// startCommand resolves the process devbox-init should supervise. An explicit
// spec.command wins; otherwise the image's own ENTRYPOINT/CMD is inherited,
// unless that only opens a shell or the image declares no CMD at all. A
// CMD-less image has no command of its own: nvcr.io/nvidia/pytorch sets
// ENTRYPOINT=/opt/nvidia/nvidia_entrypoint.sh with Cmd=None, and that wrapper
// prints its banner and exec's an empty argument list, so the pod would exit at
// once. An image whose ENTRYPOINT alone is the server needs spec.command.
// Flags must precede "--"; everything after it is exec'd as the user process.
func startCommand(box *devpilotv1alpha1.DevBox, info ImageInfo) []string {
	if len(box.Spec.Command) > 0 {
		return append(append([]string{}, box.Spec.Command...), box.Spec.Args...)
	}
	if len(box.Spec.Args) > 0 {
		return append(append([]string{}, info.Entrypoint...), box.Spec.Args...)
	}
	argv := append(append([]string{}, info.Entrypoint...), info.Cmd...)
	if len(info.Cmd) == 0 || isBareShell(argv) {
		// Keep the container alive so the user can attach, as documented. A
		// shell is reachable through the session, not through PID 1's stdin.
		return []string{"sleep", "infinity"}
	}
	return argv
}

// isBareShell reports whether the resolved command ends in an interpreter, with
// no script or flag that would keep it busy. An image entrypoint that only
// exec's "$@" (the NVIDIA images do) leaves the CMD's shell as the real process,
// so the last argument decides.
func isBareShell(argv []string) bool {
	last := argv[len(argv)-1]
	_, bare := shellNames[last[strings.LastIndex(last, "/")+1:]]
	return bare
}

// devBoxCommand renders the supervisor flags and the user command for
// devbox-init. Overlay mount, base-image pinning, rebase reset, and /dev/shm
// sizing are communicated to host-side overlay-nri via Pod annotations.
func devBoxCommand(box *devpilotv1alpha1.DevBox, info ImageInfo) []string {
	user := startCommand(box, info)
	argv := make([]string, 0, 12+len(user))
	argv = append(argv,
		// Pinned here rather than left to the helper's default so an older
		// devbox-init image still stops the command before the pod's
		// termination grace period runs out.
		"--grace-period="+initroot.DefaultGracePeriod.String())
	if wd := strings.TrimSpace(box.Spec.WorkingDir); wd != "" {
		argv = append(argv, "--workdir="+wd)
	}
	if sec := box.Spec.Security; sec != nil {
		if sec.RunAsUser != nil {
			argv = append(argv, "--run-as-user="+strconv.FormatInt(*sec.RunAsUser, 10))
		}
		if sec.RunAsGroup != nil {
			argv = append(argv, "--run-as-group="+strconv.FormatInt(*sec.RunAsGroup, 10))
		}
		if supGroups := effectiveSupplementalGroups(sec); len(supGroups) > 0 {
			gids := make([]string, 0, len(supGroups))
			for _, gid := range supGroups {
				gids = append(gids, strconv.FormatInt(gid, 10))
			}
			argv = append(argv, "--supplemental-groups="+strings.Join(gids, ","))
		}
	}
	if len(box.Spec.Lifecycle.PostCreateCommand) > 0 {
		if raw, err := json.Marshal(box.Spec.Lifecycle.PostCreateCommand); err == nil {
			argv = append(argv, "--post-create-cmd="+string(raw))
		}
	}
	if len(box.Spec.Lifecycle.PostStartCommand) > 0 {
		if raw, err := json.Marshal(box.Spec.Lifecycle.PostStartCommand); err == nil {
			argv = append(argv, "--post-start-cmd="+string(raw))
		}
	}
	if sshEnabled(box) {
		argv = append(argv, sshCommandFlags()...)
		if sh := strings.TrimSpace(box.Spec.Access.SSH.Shell); sh != "" {
			argv = append(argv, "--ssh-shell="+sh)
		}
		if !box.Spec.Access.SSH.LocalPortForwardingEnabled() {
			argv = append(argv, "--ssh-allow-local-port-forwarding=false")
		}
		if box.Spec.Access.SSH.AllowAgentForwarding {
			argv = append(argv, "--ssh-allow-agent-forwarding")
		}
		if box.Spec.Access.SSH.AllowReversePortForwarding {
			argv = append(argv, "--ssh-allow-reverse-port-forwarding")
		}
	}
	if dockerEnabled(box) {
		argv = append(argv, "--docker")
	}
	argv = append(argv, "--")
	return append(argv, user...)
}

// effectiveSupplementalGroups merges spec.security.supplementalGroups with
// spec.security.fsGroup (deduplicated, preserving order) so devbox-init retains
// volume FSGroup membership when dropping privileges via setgroups.
func effectiveSupplementalGroups(sec *devpilotv1alpha1.DevBoxSecurity) []int64 {
	if sec == nil {
		return nil
	}
	groups := make([]int64, 0, len(sec.SupplementalGroups)+1)
	for _, gid := range sec.SupplementalGroups {
		if !slices.Contains(groups, gid) {
			groups = append(groups, gid)
		}
	}
	if sec.FSGroup != nil && !slices.Contains(groups, *sec.FSGroup) {
		groups = append(groups, *sec.FSGroup)
	}
	return groups
}

// volumes lists the pod volumes: the helper binary, the root disk and shared
// memory. /dev/shm is a memory backed emptyDir sized by shmSizeLimit.
func volumes(box *devpilotv1alpha1.DevBox, pvc *corev1.PersistentVolumeClaim, resources corev1.ResourceRequirements) []corev1.Volume {
	shm := &corev1.EmptyDirVolumeSource{
		Medium:    corev1.StorageMediumMemory,
		SizeLimit: shmSizeLimit(box, resources),
	}
	vols := []corev1.Volume{
		{
			Name:         InitVolumeName,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
		{
			Name: StateVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					SizeLimit: new(apiresource.MustParse(stateSizeLimit)),
				},
			},
		},
		{
			Name: RootDiskVolumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name},
			},
		},
		{
			Name: ShmVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: shm,
			},
		},
	}
	if sshEnabled(box) {
		vols = append(vols, sshVolume(box))
	}
	if box.Spec.KubernetesAccess != nil {
		vols = append(vols, kubernetesAccessVolume(box.Spec.KubernetesAccess))
	}
	if dockerPersistent(box) {
		vols = append(vols, corev1.Volume{
			Name: DockerDiskVolumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: dockerDiskClaimName(box),
				},
			},
		})
	}
	for _, extra := range extraVolumes(box) {
		switch {
		case extra.PersistentVolumeClaim != nil:
			pvcSrc := extra.PersistentVolumeClaim.DeepCopy()
			if extra.ReadOnly {
				pvcSrc.ReadOnly = true
			}
			vols = append(vols, corev1.Volume{
				Name: extra.Name,
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: pvcSrc,
				},
			})
		case extra.Secret != nil:
			vols = append(vols, corev1.Volume{
				Name: extra.Name,
				VolumeSource: corev1.VolumeSource{
					Secret: extra.Secret.DeepCopy(),
				},
			})
		case extra.ConfigMap != nil:
			vols = append(vols, corev1.Volume{
				Name: extra.Name,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: extra.ConfigMap.DeepCopy(),
				},
			})
		case extra.EmptyDir != nil:
			vols = append(vols, corev1.Volume{
				Name: extra.Name,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: extra.EmptyDir.DeepCopy(),
				},
			})
		}
	}
	return vols
}

// kubernetesAccessVolume constructs the explicit projected ServiceAccount token
// volume mounted at KubeAPIAccessMountPath when spec.kubernetesAccess is set.
// Pod.Spec.AutomountServiceAccountToken remains false so kubelet never mounts
// any implicit token volume.
func kubernetesAccessVolume(ka *devpilotv1alpha1.DevBoxKubernetesAccess) corev1.Volume {
	exp := ka.EffectiveExpirationSeconds()
	return corev1.Volume{
		Name: KubeAPIAccessVolumeName,
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{
				DefaultMode: new(int32(0444)),
				Sources: []corev1.VolumeProjection{
					{
						ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
							Path:              "token",
							ExpirationSeconds: new(exp),
							Audience:          strings.TrimSpace(ka.Audience),
						},
					},
					{
						ConfigMap: &corev1.ConfigMapProjection{
							LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"},
							Items: []corev1.KeyToPath{
								{Key: "ca.crt", Path: "ca.crt"},
							},
						},
					},
					{
						DownwardAPI: &corev1.DownwardAPIProjection{
							Items: []corev1.DownwardAPIVolumeFile{
								{
									Path: "namespace",
									FieldRef: &corev1.ObjectFieldSelector{
										APIVersion: "v1",
										FieldPath:  "metadata.namespace",
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

// extraVolumes returns the user PVC, Secret, ConfigMap, and EmptyDir volumes
// declared on the DevBox, skipping duplicate names and names reserved by the
// operator's own volumes.
func extraVolumes(box *devpilotv1alpha1.DevBox) []devpilotv1alpha1.DevBoxVolume {
	seen := make(map[string]struct{}, len(box.Spec.Volumes))
	out := make([]devpilotv1alpha1.DevBoxVolume, 0, len(box.Spec.Volumes))
	for _, extra := range box.Spec.Volumes {
		hasSource := extra.PersistentVolumeClaim != nil || extra.Secret != nil ||
			extra.ConfigMap != nil || extra.EmptyDir != nil
		if policy.IsReservedVolumeName(extra.Name) {
			continue
		}
		if _, dup := seen[extra.Name]; dup || !hasSource {
			continue
		}
		seen[extra.Name] = struct{}{}
		out = append(out, extra)
	}
	return out
}

// setQuotaExceeded records a transient Pending state when a namespace
// ResourceQuota rejects pod creation so the reconciler retries until quota is freed.
func (r *DevBoxReconciler) setQuotaExceeded(ctx context.Context, box *devpilotv1alpha1.DevBox, podName string, err error) {
	box.Status.Phase = devpilotv1alpha1.PhasePending
	box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
	box.Status.Message = err.Error()
	r.setCondition(box, ConditionReady, metav1ConditionFalse, "QuotaExceeded", err.Error())
	logf.FromContext(ctx).Info("Waiting for namespace quota", "devbox", box.Name, "pod", podName, "message", err.Error())
}

// setFailed marks the DevBox as failed without blocking future reconciles: a
// spec change or a new action moves it forward again.
func (r *DevBoxReconciler) setFailed(ctx context.Context, box *devpilotv1alpha1.DevBox, reason string, err error) {
	box.Status.Phase = devpilotv1alpha1.PhaseFailed
	box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
	box.Status.Message = err.Error()
	r.setCondition(box, ConditionReady, metav1.ConditionFalse, reason, err.Error())
	logf.FromContext(ctx).Error(err, "DevBox failed", "devbox", box.Name, "reason", reason)
}

// setCondition upserts one condition, keeping the transition time stable while
// the observed state does not change.
func (r *DevBoxReconciler) setCondition(box *devpilotv1alpha1.DevBox, condType string, status metav1.ConditionStatus, reason, message string) {
	upsertCondition(&box.Status.Conditions, condType, status, reason, message, box.Generation)
}

// conditionOf returns one condition of a DevBox, or nil when it has none.
func conditionOf(box *devpilotv1alpha1.DevBox, condType string) *metav1.Condition {
	for i := range box.Status.Conditions {
		if box.Status.Conditions[i].Type == condType {
			return &box.Status.Conditions[i]
		}
	}
	return nil
}

// clearCondition drops a condition that no longer applies, so a spec that turns
// a feature off does not leave a stale verdict behind.
func (r *DevBoxReconciler) clearCondition(box *devpilotv1alpha1.DevBox, condType string) {
	removeCondition(&box.Status.Conditions, condType)
}

// patchStatus writes the status subresource, merging from the pre-reconcile
// status so a concurrent writer's changes are not clobbered, and skipping the
// API write when nothing changed.
func (r *DevBoxReconciler) patchStatus(ctx context.Context, before, after *devpilotv1alpha1.DevBox) error {
	return r.patchStatusWithGeneration(ctx, before, after, after.Generation)
}

func (r *DevBoxReconciler) patchStatusWithGeneration(
	ctx context.Context, before, after *devpilotv1alpha1.DevBox, observedGen int64,
) error {
	after.Status.ObservedGeneration = observedGen
	if equality.Semantic.DeepEqual(before.Status, after.Status) {
		return nil
	}
	base := after.DeepCopy()
	base.Status = before.Status
	if err := r.Status().Patch(ctx, after, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch DevBox status: %w", err)
	}
	r.recordRVFence(after)
	return nil
}

// DefaultShmSizePercent is the share of the memory limit /dev/shm may use
// when spec.shmSizePercent is omitted.
const DefaultShmSizePercent int32 = 50

// shmSizePercent returns spec.shmSizePercent or the 50% default.
func shmSizePercent(box *devpilotv1alpha1.DevBox) int32 {
	if p := box.Spec.ShmSizePercent; p != nil && *p >= 1 && *p <= 100 {
		return *p
	}
	return DefaultShmSizePercent
}

// shmSizeLimit returns the /dev/shm emptyDir sizeLimit: shmSizePercent of the
// main container's memory limit. kubelet sizes a memory-backed emptyDir
// without sizeLimit to the pod memory limit (or the node's allocatable memory
// when the pod has none), so the percentage has to be explicit. Nil means the
// memory limit is unknown here (a Pod-level webhook injects it) and
// devbox-init applies the percentage at boot.
func shmSizeLimit(box *devpilotv1alpha1.DevBox, resources corev1.ResourceRequirements) *apiresource.Quantity {
	limit, ok := resources.Limits[corev1.ResourceMemory]
	if !ok || limit.Sign() <= 0 {
		return nil
	}
	return apiresource.NewQuantity(limit.Value()*int64(shmSizePercent(box))/100, apiresource.BinarySI)
}
