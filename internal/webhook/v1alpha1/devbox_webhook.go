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

package v1alpha1

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// nolint:unused
// log is for logging in this package.
var devboxlog = logf.Log.WithName("devbox-resource")

// Reserved environment prefixes and variables blocked for security isolation.
// The CRD CEL rule enforces the same policy so admission stays consistent even
// when webhooks are disabled.
const (
	reservedEnvPrefix = "DEVBOX_"
	nvidiaEnvPrefix   = "NVIDIA_"
)

var forbiddenEnvNames = map[string]struct{}{
	"LD_PRELOAD":      {},
	"LD_AUDIT":        {},
	"LD_LIBRARY_PATH": {},
}

var forbiddenTolerationKeys = map[string]struct{}{
	"node-role.kubernetes.io/control-plane": {},
	"node-role.kubernetes.io/master":        {},
}

// SetupDevBoxWebhookWithManager registers the webhook for DevBox in the manager.
func SetupDevBoxWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &devpilotv1alpha1.DevBox{}).
		WithValidator(&DevBoxValidator{}).
		WithDefaulter(&DevBoxDefaulter{}).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-devbox-scclabs-dev-v1alpha1-devbox,mutating=true,failurePolicy=fail,sideEffects=None,groups=devbox.scclabs.dev,resources=devboxes,verbs=create;update,versions=v1alpha1,name=mdevbox-v1alpha1.kb.io,admissionReviewVersions=v1

// DevBoxDefaulter sets the defaults the CRD schema cannot express, and keeps
// the zero values meaningful for clients that bypass the schema defaults.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as it is used only for temporary operations and does not need to be deeply copied.
type DevBoxDefaulter struct{}

// Default implements admission.Defaulter so a webhook will be registered for the Kind DevBox.
func (d *DevBoxDefaulter) Default(_ context.Context, obj *devpilotv1alpha1.DevBox) error {
	if obj.Spec.DesiredState == "" {
		obj.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
	}
	if obj.Spec.Scheduling.Prepull == "" {
		obj.Spec.Scheduling.Prepull = devpilotv1alpha1.PrepullPolicyAuto
	}
	if obj.Spec.RootDisk.Size.IsZero() {
		obj.Spec.RootDisk.Size = apiresource.MustParse(devpilotv1alpha1.DefaultRootDiskSize)
	}
	if obj.Spec.Docker != nil && obj.Spec.Docker.DataDisk != nil && obj.Spec.Docker.DataDisk.Size.IsZero() {
		obj.Spec.Docker.DataDisk.Size = apiresource.MustParse(devpilotv1alpha1.DefaultDockerDiskSize)
	}
	return nil
}

// +kubebuilder:webhook:path=/validate-devbox-scclabs-dev-v1alpha1-devbox,mutating=false,failurePolicy=fail,sideEffects=None,groups=devbox.scclabs.dev,resources=devboxes,verbs=create;update,versions=v1alpha1,name=vdevbox-v1alpha1.kb.io,admissionReviewVersions=v1

// DevBoxValidator enforces the invariants that protect the persistent root
// disk. The CEL rules in the CRD cover what they can see in the spec; the base
// image pin lives in status, so only a webhook can protect it.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type DevBoxValidator struct{}

var devBoxGroupKind = schema.GroupKind{
	Group: devpilotv1alpha1.GroupVersion.Group,
	Kind:  "DevBox",
}

// ValidateCreate implements admission.Validator so a webhook will be registered for the type DevBox.
func (v *DevBoxValidator) ValidateCreate(_ context.Context, obj *devpilotv1alpha1.DevBox) (admission.Warnings, error) {
	devboxlog.V(1).Info("Validating DevBox on creation", "name", obj.GetName())
	if errs := validateDevBoxSpec(obj); len(errs) > 0 {
		return nil, apierrors.NewInvalid(devBoxGroupKind, obj.GetName(), errs)
	}
	return nil, nil
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type DevBox.
func (v *DevBoxValidator) ValidateUpdate(_ context.Context, oldObj, newObj *devpilotv1alpha1.DevBox) (admission.Warnings, error) {
	devboxlog.V(1).Info("Validating DevBox on update", "name", newObj.GetName())

	errs := validateDevBoxSpec(newObj)
	errs = append(errs, validateImmutableFields(oldObj, newObj)...)
	if len(errs) > 0 {
		return nil, apierrors.NewInvalid(devBoxGroupKind, newObj.GetName(), errs)
	}
	return nil, nil
}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type DevBox.
func (v *DevBoxValidator) ValidateDelete(_ context.Context, obj *devpilotv1alpha1.DevBox) (admission.Warnings, error) {
	devboxlog.V(1).Info("Validating DevBox on deletion", "name", obj.GetName())
	// Deleting a DevBox releases the GPU and, through garbage collection, the
	// root disk. Nothing to block on.
	return nil, nil
}

// validateDevBoxSpec checks the stateless rules. They mirror the CRD's CEL
// rules so the same message reaches the user whether or not the webhook is
// installed.
func validateDevBoxSpec(obj *devpilotv1alpha1.DevBox) field.ErrorList {
	var errs field.ErrorList
	spec := &obj.Spec

	if strings.TrimSpace(spec.Image) == "" {
		errs = append(errs, field.Required(field.NewPath("spec", "image"), "a base image is required"))
	}
	if spec.RootDisk.Size.IsZero() {
		errs = append(errs, field.Required(field.NewPath("spec", "rootDisk", "size"),
			"a root disk size is required"))
	} else if spec.RootDisk.Size.Sign() < 0 {
		errs = append(errs, field.Invalid(field.NewPath("spec", "rootDisk", "size"),
			spec.RootDisk.Size.String(), "rootDisk.size must be greater than zero"))
	}
	if spec.Docker != nil && spec.Docker.DataDisk != nil && spec.Docker.DataDisk.Size.Cmp(apiresource.Quantity{}) <= 0 {
		errs = append(errs, field.Invalid(field.NewPath("spec", "docker", "dataDisk", "size"),
			spec.Docker.DataDisk.Size.String(), "docker.dataDisk.size must be greater than zero"))
	}
	if p := spec.ShmSizePercent; p != nil && (*p < 1 || *p > 100) {
		errs = append(errs, field.Invalid(field.NewPath("spec", "shmSizePercent"),
			*p, "shmSizePercent must be between 1 and 100"))
	}
	for i, env := range spec.Env {
		switch {
		case strings.HasPrefix(env.Name, reservedEnvPrefix):
			errs = append(errs, field.Forbidden(
				field.NewPath("spec", "env").Index(i).Child("name"),
				fmt.Sprintf("%s* names are reserved for the operator", reservedEnvPrefix)))
		case strings.HasPrefix(env.Name, nvidiaEnvPrefix):
			errs = append(errs, field.Forbidden(
				field.NewPath("spec", "env").Index(i).Child("name"),
				fmt.Sprintf("%s* variables are managed by the runtime and cannot be overridden", nvidiaEnvPrefix)))
		default:
			if _, blocked := forbiddenEnvNames[env.Name]; blocked {
				errs = append(errs, field.Forbidden(
					field.NewPath("spec", "env").Index(i).Child("name"),
					fmt.Sprintf("%s is forbidden in spec.env", env.Name)))
			}
		}
	}
	errs = append(errs, validateTolerations(spec.Tolerations)...)
	errs = append(errs, validateVolumes(spec.Volumes)...)
	errs = append(errs, validateAccessPorts(spec.Access)...)
	return errs
}

func validateTolerations(tolerations []corev1.Toleration) field.ErrorList {
	var errs field.ErrorList
	base := field.NewPath("spec", "tolerations")
	for i, t := range tolerations {
		if t.Key == "" && t.Operator == corev1.TolerationOpExists {
			errs = append(errs, field.Forbidden(base.Index(i),
				"wildcard Exists toleration without a key is forbidden"))
		} else if _, blocked := forbiddenTolerationKeys[t.Key]; blocked {
			errs = append(errs, field.Forbidden(base.Index(i).Child("key"),
				fmt.Sprintf("tolerating %q is forbidden", t.Key)))
		}
	}
	return errs
}

var reservedVolumeNames = map[string]struct{}{
	"devbox-init": {},
	"rootdisk":    {},
	"docker-data": {},
	"shm":         {},
	"ssh-hostkey": {},
}

func validateVolumes(volumes []devpilotv1alpha1.DevBoxVolume) field.ErrorList {
	var errs field.ErrorList
	volumesPath := field.NewPath("spec", "volumes")
	seenMountPaths := make(map[string]string, len(volumes))

	for i, volume := range volumes {
		idxPath := volumesPath.Index(i)
		if _, reserved := reservedVolumeNames[volume.Name]; reserved {
			errs = append(errs, field.Forbidden(idxPath.Child("name"),
				fmt.Sprintf("%q is reserved for an operator-managed volume", volume.Name)))
		}
		hasPVC := volume.PersistentVolumeClaim != nil
		hasSecret := volume.Secret != nil
		switch {
		case hasPVC && hasSecret:
			errs = append(errs, field.Invalid(idxPath, volume.Name,
				"volumes[] must specify exactly one of persistentVolumeClaim or secret"))
		case hasPVC:
			claim := strings.TrimSpace(volume.PersistentVolumeClaim.ClaimName)
			if claim == "" {
				errs = append(errs, field.Required(idxPath.Child("persistentVolumeClaim", "claimName"),
					"claimName is required"))
			} else if strings.HasSuffix(claim, "-rootdisk") || strings.HasSuffix(claim, "-docker") {
				errs = append(errs, field.Forbidden(idxPath.Child("persistentVolumeClaim", "claimName"),
					fmt.Sprintf("claimName %q must not reference a managed DevBox rootdisk or docker PVC", claim)))
			}
		case hasSecret:
			secName := strings.TrimSpace(volume.Secret.SecretName)
			if secName == "" {
				errs = append(errs, field.Required(idxPath.Child("secret", "secretName"),
					"secretName is required"))
			} else if strings.HasSuffix(secName, "-hostkey") || strings.HasSuffix(secName, "-registry") {
				errs = append(errs, field.Forbidden(idxPath.Child("secret", "secretName"),
					fmt.Sprintf("secretName %q must not reference a managed DevBox hostkey or registry Secret", secName)))
			}
		default:
			errs = append(errs, field.Required(idxPath,
				"volumes[] must specify either persistentVolumeClaim or secret"))
		}
		mp := volume.MountPath
		if !strings.HasPrefix(mp, "/") || mp == "/" {
			errs = append(errs, field.Invalid(idxPath.Child("mountPath"), mp,
				"mountPath must be a non-root absolute path"))
		} else if strings.HasSuffix(mp, "/") || strings.Contains(mp, "//") || hasDotSegment(mp) {
			errs = append(errs, field.Invalid(idxPath.Child("mountPath"), mp,
				"mountPath must be a clean normalized path without trailing '/', '//', '.' or '..'"))
		} else if owned := forbiddenVolumeMountTarget(mp); owned != "" {
			errs = append(errs, field.Forbidden(idxPath.Child("mountPath"),
				fmt.Sprintf("mountPath must not shadow or mount inside %s, a path the operator owns", owned)))
		} else if prev, dup := seenMountPaths[mp]; dup {
			errs = append(errs, field.Invalid(idxPath.Child("mountPath"), mp,
				fmt.Sprintf("mountPath %q is already used by volume %q", mp, prev)))
		} else {
			seenMountPaths[mp] = volume.Name
		}
	}
	return errs
}

// operatorOwnedMountPaths and kernelPseudoMountPaths mirror the CEL rule on volumes[].mountPath.
var (
	operatorOwnedMountPaths = []string{"/mnt/.devbox-rootdisk", "/mnt/.devbox-docker", "/run/devbox", "/run/devbox-ssh", "/run/devbox-docker", "/dev/shm"}
	kernelPseudoMountPaths  = []string{"/proc", "/sys", "/dev"}
)

// forbiddenVolumeMountTarget returns the operator or pseudo-fs path p conflicts with, or "".
func forbiddenVolumeMountTarget(p string) string {
	for _, owned := range operatorOwnedMountPaths {
		if p == owned || strings.HasPrefix(p, owned+"/") || strings.HasPrefix(owned, p+"/") {
			return owned
		}
	}
	for _, sys := range kernelPseudoMountPaths {
		if p == sys || strings.HasPrefix(p, sys+"/") {
			return sys
		}
	}
	return ""
}

func hasDotSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// reservedServicePortNames are the ports the operator reserves on the shared
// access Service. A spec port reusing one would collide with SSH.
var reservedServicePortNames = []string{"ssh"}

// validateAccessPorts rejects port layouts the shared Service cannot express.
// The schema covers the per-entry rules; only the cross-field ones need a
// webhook.
func validateAccessPorts(access devpilotv1alpha1.DevBoxAccess) field.ErrorList {
	var errs field.ErrorList
	portsPath := field.NewPath("spec", "access", "ports")

	sshOn := access.SSH != nil && len(access.SSH.AuthorizedKeys) > 0
	seen := map[int32]string{}
	for i, extra := range access.Ports {
		if sshOn && extra.Port == 22 {
			errs = append(errs, field.Forbidden(portsPath.Index(i).Child("port"),
				"port 22 is reserved by the built-in SSH server"))
		}
		for _, reserved := range reservedServicePortNames {
			if extra.Name == reserved {
				errs = append(errs, field.Forbidden(portsPath.Index(i).Child("name"),
					fmt.Sprintf("%q is reserved for the operator's own access port", reserved)))
			}
		}
		if other, dup := seen[extra.Port]; dup {
			errs = append(errs, field.Invalid(portsPath.Index(i).Child("port"), extra.Port,
				fmt.Sprintf("port %d is already used by %q", extra.Port, other)))
			continue
		}
		seen[extra.Port] = extra.Name
	}
	return errs
}

// validateImmutableFields rejects changes that would invalidate the data in
// the root disk's upper layer.
func validateImmutableFields(oldObj, newObj *devpilotv1alpha1.DevBox) field.ErrorList {
	var errs field.ErrorList

	// status.activeImageDigest means upper/ was populated from that base image.
	// The overlay stores absolute library paths and hardlinks, so mounting it
	// over a different base silently corrupts the devbox. The operator's own
	// rebase is the exception: the new image is the digest the commit published
	// and devbox-init clears upper/ before it runs, so the move is safe.
	rebase := newObj.Status.PendingRebaseImage != "" && newObj.Spec.Image == newObj.Status.PendingRebaseImage
	if oldObj.Status.ActiveImageDigest != "" && oldObj.Spec.Image != newObj.Spec.Image && !rebase {
		errs = append(errs, field.Forbidden(field.NewPath("spec", "image"),
			fmt.Sprintf("the root disk was created from %s (%s); commit the devbox or run a DevBoxOperation (ResetRootDisk/Rebase) before changing the base image",
				oldObj.Status.ActiveImage, oldObj.Status.ActiveImageDigest)))
	}
	hasRootDisk := oldObj.Status.RootDiskPVC != "" ||
		(oldObj.Status.RootDisk != nil && oldObj.Status.RootDisk.StorageClassName != "")
	if hasRootDisk && oldObj.Spec.RootDisk.StorageClassName != newObj.Spec.RootDisk.StorageClassName {
		backfill := oldObj.Spec.RootDisk.StorageClassName == "" &&
			oldObj.Status.RootDisk != nil &&
			newObj.Spec.RootDisk.StorageClassName == oldObj.Status.RootDisk.StorageClassName
		if !backfill {
			errs = append(errs, field.Forbidden(field.NewPath("spec", "rootDisk", "storageClassName"),
				"storageClassName is immutable while a root disk exists; run a DevBoxOperation (ResetRootDisk) to move it"))
		}
	}
	if newObj.Spec.RootDisk.Size.Cmp(oldObj.Spec.RootDisk.Size) < 0 {
		errs = append(errs, field.Invalid(field.NewPath("spec", "rootDisk", "size"),
			newObj.Spec.RootDisk.Size.String(), "the root disk may only grow"))
	}
	errs = append(errs, validateImmutableDockerDisk(oldObj, newObj)...)
	return errs
}

func validateImmutableDockerDisk(oldObj, newObj *devpilotv1alpha1.DevBox) field.ErrorList {
	var errs field.ErrorList
	if oldObj.Spec.Docker == nil || oldObj.Spec.Docker.DataDisk == nil {
		return nil
	}
	hasDockerDisk := oldObj.Status.DockerDiskPVC != "" ||
		(oldObj.Status.DockerDisk != nil && oldObj.Status.DockerDisk.StorageClassName != "")
	if newObj.Spec.Docker == nil || newObj.Spec.Docker.DataDisk == nil {
		if hasDockerDisk {
			errs = append(errs, field.Forbidden(field.NewPath("spec", "docker", "dataDisk"),
				"docker.dataDisk cannot be removed while a Docker disk exists; stop the DevBox and run ResetRootDisk first"))
		}
		return errs
	}
	oldDisk := oldObj.Spec.Docker.DataDisk
	newDisk := newObj.Spec.Docker.DataDisk
	if newDisk.Size.Cmp(oldDisk.Size) < 0 {
		errs = append(errs, field.Invalid(field.NewPath("spec", "docker", "dataDisk", "size"),
			newDisk.Size.String(), "docker.dataDisk.size may only grow"))
	}
	if hasDockerDisk && oldDisk.StorageClassName != newDisk.StorageClassName {
		backfill := oldDisk.StorageClassName == "" &&
			oldObj.Status.DockerDisk != nil &&
			newDisk.StorageClassName == oldObj.Status.DockerDisk.StorageClassName
		if !backfill {
			errs = append(errs, field.Forbidden(field.NewPath("spec", "docker", "dataDisk", "storageClassName"),
				"storageClassName is immutable while a Docker disk exists; run a DevBoxOperation (ResetRootDisk) to move it"))
		}
	}
	return errs
}
