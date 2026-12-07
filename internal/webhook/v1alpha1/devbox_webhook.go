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
	"strconv"
	"strings"
	"time"
	"unicode"

	ociref "github.com/google/go-containerregistry/pkg/name"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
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
	reservedEnvPrefix           = "DEVBOX_"
	nvidiaEnvPrefix             = "NVIDIA_"
	loaderEnvPrefix             = "LD_"
	managedHostKeySecretSuffix  = "-hostkey"
	managedRegistrySecretSuffix = "-registry"
	loopbackIPv4                = "127.0.0.1"
	loopbackHostname            = "localhost"
	canonicalDockerHub          = "docker.io"
	maxEnvFromEntries           = 16
	maxLifecycleCmdItems        = 64
	maxSupplementalGrps         = 64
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

// DevBoxWebhookOptions configures operator-level admission policies enforced by
// the DevBox defaulting and validating webhooks.
type DevBoxWebhookOptions struct {
	// AllowedImageRegistries restricts spec.image to matching registry hosts or
	// repository prefixes. Empty permits any registry.
	AllowedImageRegistries []string
	// DefaultIdleShutdownMinutes fills spec.lifecycle.idleShutdownMinutes when
	// omitted (and no templateRef is set). Zero disables defaulting.
	DefaultIdleShutdownMinutes int32
	// MaxIdleShutdownMinutes caps spec.lifecycle.idleShutdownMinutes. Zero
	// disables the cap.
	MaxIdleShutdownMinutes int32
}

// SetupDevBoxWebhookWithManager registers the webhook for DevBox in the manager
// with default (unrestricted) options.
func SetupDevBoxWebhookWithManager(mgr ctrl.Manager) error {
	return SetupDevBoxWebhookWithOptions(mgr, DevBoxWebhookOptions{})
}

// SetupDevBoxWebhookWithOptions registers the webhook for DevBox in the manager
// with operator-configured admission policies.
func SetupDevBoxWebhookWithOptions(mgr ctrl.Manager, opts DevBoxWebhookOptions) error {
	return ctrl.NewWebhookManagedBy(mgr, &devpilotv1alpha1.DevBox{}).
		WithValidator(&DevBoxValidator{
			AllowedImageRegistries: opts.AllowedImageRegistries,
			MaxIdleShutdownMinutes: opts.MaxIdleShutdownMinutes,
		}).
		WithDefaulter(&DevBoxDefaulter{
			DefaultIdleShutdownMinutes: opts.DefaultIdleShutdownMinutes,
		}).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-devbox-scclabs-dev-v1alpha1-devbox,mutating=true,failurePolicy=fail,sideEffects=None,groups=devbox.scclabs.dev,resources=devboxes,verbs=create;update,versions=v1alpha1,name=mdevbox-v1alpha1.kb.io,admissionReviewVersions=v1

// DevBoxDefaulter sets the defaults the CRD schema cannot express, and keeps
// the zero values meaningful for clients that bypass the schema defaults.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as it is used only for temporary operations and does not need to be deeply copied.
type DevBoxDefaulter struct {
	// DefaultIdleShutdownMinutes fills spec.lifecycle.idleShutdownMinutes when
	// omitted and no templateRef is specified.
	DefaultIdleShutdownMinutes int32
}

// Default implements admission.Defaulter so a webhook will be registered for the Kind DevBox.
func (d *DevBoxDefaulter) Default(_ context.Context, obj *devpilotv1alpha1.DevBox) error {
	hasTemplate := obj.Spec.TemplateRef != nil && strings.TrimSpace(obj.Spec.TemplateRef.Name) != ""
	if obj.Spec.DesiredState == "" {
		obj.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
	}
	if !hasTemplate {
		if obj.Spec.Scheduling.Prepull == "" {
			obj.Spec.Scheduling.Prepull = devpilotv1alpha1.PrepullPolicyAuto
		}
		if obj.Spec.RootDisk.Size.IsZero() {
			obj.Spec.RootDisk.Size = apiresource.MustParse(devpilotv1alpha1.DefaultRootDiskSize)
		}
	}
	if obj.Spec.Docker != nil && obj.Spec.Docker.DataDisk != nil && obj.Spec.Docker.DataDisk.Size.IsZero() {
		obj.Spec.Docker.DataDisk.Size = apiresource.MustParse(devpilotv1alpha1.DefaultDockerDiskSize)
	}
	for i := range obj.Spec.Access.Ports {
		if obj.Spec.Access.Ports[i].Protocol == "" {
			obj.Spec.Access.Ports[i].Protocol = devpilotv1alpha1.PortProtocolHTTP
		}
		if obj.Spec.Access.Ports[i].Visibility == "" {
			obj.Spec.Access.Ports[i].Visibility = devpilotv1alpha1.PortVisibilityPrivate
		}
	}
	if d.DefaultIdleShutdownMinutes > 0 && !hasTemplate && obj.Spec.Lifecycle.IdleShutdownMinutes == 0 {
		obj.Spec.Lifecycle.IdleShutdownMinutes = d.DefaultIdleShutdownMinutes
	}
	return nil
}

// +kubebuilder:webhook:path=/validate-devbox-scclabs-dev-v1alpha1-devbox,mutating=false,failurePolicy=fail,sideEffects=None,groups=devbox.scclabs.dev,resources=devboxes,verbs=create;update;delete,versions=v1alpha1,name=vdevbox-v1alpha1.kb.io,admissionReviewVersions=v1

// DevBoxValidator enforces the invariants that protect the persistent root
// disk, deletion protection, image registry policies, and cross-field rules.
// The CEL rules in the CRD cover what they can see in the spec; status-backed
// pins, deletion protection, cron/timezone parsing, and cluster-level policies
// live here.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type DevBoxValidator struct {
	// AllowedImageRegistries restricts spec.image to matching registry hosts or
	// repository prefixes. Empty permits any registry.
	AllowedImageRegistries []string
	// MaxIdleShutdownMinutes caps spec.lifecycle.idleShutdownMinutes. Zero
	// disables the cap.
	MaxIdleShutdownMinutes int32
}

var devBoxGroupKind = schema.GroupKind{
	Group: devpilotv1alpha1.GroupVersion.Group,
	Kind:  "DevBox",
}

// ValidateCreate implements admission.Validator so a webhook will be registered for the type DevBox.
func (v *DevBoxValidator) ValidateCreate(_ context.Context, obj *devpilotv1alpha1.DevBox) (admission.Warnings, error) {
	devboxlog.V(1).Info("Validating DevBox on creation", "name", obj.GetName())
	if errs := v.validateDevBoxSpec(obj); len(errs) > 0 {
		return nil, apierrors.NewInvalid(devBoxGroupKind, obj.GetName(), errs)
	}
	return nil, nil
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type DevBox.
func (v *DevBoxValidator) ValidateUpdate(_ context.Context, oldObj, newObj *devpilotv1alpha1.DevBox) (admission.Warnings, error) {
	devboxlog.V(1).Info("Validating DevBox on update", "name", newObj.GetName())

	errs := v.validateDevBoxSpec(newObj)
	errs = append(errs, validateImmutableFields(oldObj, newObj)...)
	if len(errs) > 0 {
		return nil, apierrors.NewInvalid(devBoxGroupKind, newObj.GetName(), errs)
	}
	return nil, nil
}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type DevBox.
func (v *DevBoxValidator) ValidateDelete(_ context.Context, obj *devpilotv1alpha1.DevBox) (admission.Warnings, error) {
	devboxlog.V(1).Info("Validating DevBox on deletion", "name", obj.GetName())
	if obj.Spec.Lifecycle.DeletionProtection {
		return nil, apierrors.NewForbidden(
			schema.GroupResource{Group: devBoxGroupKind.Group, Resource: "devboxes"},
			obj.GetName(),
			fmt.Errorf("deletion is blocked because spec.lifecycle.deletionProtection is true; clear spec.lifecycle.deletionProtection before deleting"),
		)
	}
	return nil, nil
}

// validateDevBoxSpec checks the stateless rules. They mirror the CRD's CEL
// rules so the same message reaches the user whether or not the webhook is
// installed, plus richer checks (registry allowlist, cron, timezone, ports).
func (v *DevBoxValidator) validateDevBoxSpec(obj *devpilotv1alpha1.DevBox) field.ErrorList {
	var errs field.ErrorList
	spec := &obj.Spec

	errs = append(errs, v.validateImageAndTemplate(spec)...)
	if spec.WorkingDir != "" && !isCleanAbsPath(spec.WorkingDir, true) {
		errs = append(errs, field.Invalid(field.NewPath("spec", "workingDir"), spec.WorkingDir,
			"workingDir must be a clean normalized absolute path"))
	}
	hasTemplate := spec.TemplateRef != nil && strings.TrimSpace(spec.TemplateRef.Name) != ""
	if spec.RootDisk.Size.Sign() < 0 {
		errs = append(errs, field.Invalid(field.NewPath("spec", "rootDisk", "size"),
			spec.RootDisk.Size.String(), "rootDisk.size must be greater than zero"))
	} else if spec.RootDisk.Size.IsZero() && !hasTemplate {
		errs = append(errs, field.Required(field.NewPath("spec", "rootDisk", "size"),
			"a root disk size is required"))
	}
	if spec.Docker != nil && spec.Docker.DataDisk != nil && spec.Docker.DataDisk.Size.Cmp(apiresource.Quantity{}) <= 0 {
		errs = append(errs, field.Invalid(field.NewPath("spec", "docker", "dataDisk", "size"),
			spec.Docker.DataDisk.Size.String(), "docker.dataDisk.size must be greater than zero"))
	}
	if p := spec.ShmSizePercent; p != nil && (*p < 1 || *p > 100) {
		errs = append(errs, field.Invalid(field.NewPath("spec", "shmSizePercent"),
			*p, "shmSizePercent must be between 1 and 100"))
	}
	errs = append(errs, validateEnv(spec.Env)...)
	errs = append(errs, validateEnvFrom(spec.EnvFrom)...)
	errs = append(errs, validateTolerations(spec.Tolerations)...)
	errs = append(errs, validateVolumes(spec.Volumes)...)
	errs = append(errs, validateAccess(spec.Access)...)
	errs = append(errs, validateLifecycle(spec.Lifecycle, v.MaxIdleShutdownMinutes)...)
	errs = append(errs, validateSecurity(spec.Security)...)
	errs = append(errs, validateProbe(spec.ReadinessProbe, field.NewPath("spec", "readinessProbe"), false)...)
	errs = append(errs, validateProbe(spec.StartupProbe, field.NewPath("spec", "startupProbe"), true)...)
	return errs
}

func (v *DevBoxValidator) validateImageAndTemplate(spec *devpilotv1alpha1.DevBoxSpec) field.ErrorList {
	var errs field.ErrorList
	hasImage := strings.TrimSpace(spec.Image) != ""
	hasTemplate := spec.TemplateRef != nil && strings.TrimSpace(spec.TemplateRef.Name) != ""
	if spec.TemplateRef != nil && !hasTemplate {
		errs = append(errs, field.Required(field.NewPath("spec", "templateRef", "name"),
			"templateRef.name is required when templateRef is set"))
	}
	if !hasImage && !hasTemplate {
		errs = append(errs, field.Required(field.NewPath("spec", "image"),
			"a base image or spec.templateRef.name is required"))
	}
	if hasImage && len(v.AllowedImageRegistries) > 0 && !ImageRegistryAllowed(spec.Image, v.AllowedImageRegistries) {
		errs = append(errs, field.Forbidden(field.NewPath("spec", "image"),
			fmt.Sprintf("image %q is not from an allowed registry", spec.Image)))
	}
	return errs
}

func validateEnv(env []corev1.EnvVar) field.ErrorList {
	var errs field.ErrorList
	base := field.NewPath("spec", "env")
	for i, entry := range env {
		switch {
		case strings.HasPrefix(entry.Name, reservedEnvPrefix):
			errs = append(errs, field.Forbidden(
				base.Index(i).Child("name"),
				fmt.Sprintf("%s* names are reserved for the operator", reservedEnvPrefix)))
		case strings.HasPrefix(entry.Name, nvidiaEnvPrefix):
			errs = append(errs, field.Forbidden(
				base.Index(i).Child("name"),
				fmt.Sprintf("%s* variables are managed by the runtime and cannot be overridden", nvidiaEnvPrefix)))
		default:
			if _, blocked := forbiddenEnvNames[entry.Name]; blocked {
				errs = append(errs, field.Forbidden(
					base.Index(i).Child("name"),
					fmt.Sprintf("%s is forbidden in spec.env", entry.Name)))
			}
		}
		if entry.ValueFrom != nil && entry.ValueFrom.SecretKeyRef != nil {
			secName := strings.TrimSpace(entry.ValueFrom.SecretKeyRef.Name)
			if strings.HasSuffix(secName, managedHostKeySecretSuffix) || strings.HasSuffix(secName, managedRegistrySecretSuffix) {
				errs = append(errs, field.Forbidden(
					base.Index(i).Child("valueFrom", "secretKeyRef", "name"),
					fmt.Sprintf("secretKeyRef.name %q must not reference a managed DevBox hostkey or registry Secret", secName)))
			}
		}
	}
	return errs
}

func validateEnvFrom(envFrom []corev1.EnvFromSource) field.ErrorList {
	var errs field.ErrorList
	base := field.NewPath("spec", "envFrom")
	if len(envFrom) > maxEnvFromEntries {
		errs = append(errs, field.TooMany(base, len(envFrom), maxEnvFromEntries))
	}
	for i, src := range envFrom {
		idx := base.Index(i)
		if strings.HasPrefix(src.Prefix, reservedEnvPrefix) ||
			strings.HasPrefix(src.Prefix, nvidiaEnvPrefix) ||
			strings.HasPrefix(src.Prefix, loaderEnvPrefix) {
			errs = append(errs, field.Forbidden(idx.Child("prefix"),
				fmt.Sprintf("envFrom prefix %q must not start with reserved %s, %s, or %s prefixes",
					src.Prefix, reservedEnvPrefix, nvidiaEnvPrefix, loaderEnvPrefix)))
		}
		hasCM := src.ConfigMapRef != nil
		hasSecret := src.SecretRef != nil
		switch {
		case hasCM && hasSecret:
			errs = append(errs, field.Invalid(idx, "",
				"envFrom entries must specify exactly one of configMapRef or secretRef"))
		case !hasCM && !hasSecret:
			errs = append(errs, field.Required(idx,
				"envFrom entries must specify either configMapRef or secretRef"))
		case hasCM:
			if strings.TrimSpace(src.ConfigMapRef.Name) == "" {
				errs = append(errs, field.Required(idx.Child("configMapRef", "name"),
					"configMapRef.name is required"))
			}
		case hasSecret:
			secName := strings.TrimSpace(src.SecretRef.Name)
			if secName == "" {
				errs = append(errs, field.Required(idx.Child("secretRef", "name"),
					"secretRef.name is required"))
			} else if strings.HasSuffix(secName, managedHostKeySecretSuffix) || strings.HasSuffix(secName, managedRegistrySecretSuffix) {
				errs = append(errs, field.Forbidden(idx.Child("secretRef", "name"),
					fmt.Sprintf("secretRef.name %q must not reference a managed DevBox hostkey or registry Secret", secName)))
			}
		}
	}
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
		errs = append(errs, validateVolumeSource(volume, idxPath)...)
		if volume.SubPath != "" && !isCleanRelativePath(volume.SubPath) {
			errs = append(errs, field.Invalid(idxPath.Child("subPath"), volume.SubPath,
				"subPath must be a clean relative path without leading/trailing '/', '//', '.' or '..'"))
		}
		mp := volume.MountPath
		if !strings.HasPrefix(mp, "/") || mp == "/" {
			errs = append(errs, field.Invalid(idxPath.Child("mountPath"), mp,
				"mountPath must be a non-root absolute path"))
		} else if strings.HasSuffix(mp, "/") || strings.Contains(mp, "//") || hasDotSegment(mp) || hasControlChar(mp) {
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

func validateVolumeSource(volume devpilotv1alpha1.DevBoxVolume, idxPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	sources := 0
	if volume.PersistentVolumeClaim != nil {
		sources++
	}
	if volume.Secret != nil {
		sources++
	}
	if volume.ConfigMap != nil {
		sources++
	}
	if volume.EmptyDir != nil {
		sources++
	}
	switch {
	case sources == 0:
		errs = append(errs, field.Required(idxPath,
			"volumes[] must specify one of persistentVolumeClaim, secret, configMap, or emptyDir"))
	case sources > 1:
		errs = append(errs, field.Invalid(idxPath, volume.Name,
			"volumes[] must specify exactly one of persistentVolumeClaim, secret, configMap, or emptyDir"))
	case volume.PersistentVolumeClaim != nil:
		claim := strings.TrimSpace(volume.PersistentVolumeClaim.ClaimName)
		if claim == "" {
			errs = append(errs, field.Required(idxPath.Child("persistentVolumeClaim", "claimName"),
				"claimName is required"))
		} else if strings.HasSuffix(claim, "-rootdisk") || strings.HasSuffix(claim, "-docker") {
			errs = append(errs, field.Forbidden(idxPath.Child("persistentVolumeClaim", "claimName"),
				fmt.Sprintf("claimName %q must not reference a managed DevBox rootdisk or docker PVC", claim)))
		}
	case volume.Secret != nil:
		secName := strings.TrimSpace(volume.Secret.SecretName)
		if secName == "" {
			errs = append(errs, field.Required(idxPath.Child("secret", "secretName"),
				"secretName is required"))
		} else if strings.HasSuffix(secName, managedHostKeySecretSuffix) || strings.HasSuffix(secName, managedRegistrySecretSuffix) {
			errs = append(errs, field.Forbidden(idxPath.Child("secret", "secretName"),
				fmt.Sprintf("secretName %q must not reference a managed DevBox hostkey or registry Secret", secName)))
		}
	case volume.ConfigMap != nil:
		if strings.TrimSpace(volume.ConfigMap.Name) == "" {
			errs = append(errs, field.Required(idxPath.Child("configMap", "name"),
				"configMap.name is required"))
		}
	case volume.EmptyDir != nil:
		if volume.EmptyDir.SizeLimit != nil && volume.EmptyDir.SizeLimit.Sign() < 0 {
			errs = append(errs, field.Invalid(idxPath.Child("emptyDir", "sizeLimit"),
				volume.EmptyDir.SizeLimit.String(), "emptyDir.sizeLimit must not be negative"))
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

func isCleanAbsPath(p string, allowRoot bool) bool {
	if !strings.HasPrefix(p, "/") || hasControlChar(p) {
		return false
	}
	if p == "/" {
		return allowRoot
	}
	return !strings.HasSuffix(p, "/") && !strings.Contains(p, "//") && !hasDotSegment(p)
}

func isCleanRelativePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") ||
		strings.Contains(p, "//") || hasDotSegment(p) || hasControlChar(p) {
		return false
	}
	return true
}

func hasDotSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// reservedServicePortNames are the ports the operator reserves on the shared
// access Service. A spec port reusing one would collide with SSH.
var reservedServicePortNames = []string{"ssh"}

var (
	validPortProtocols    = []string{devpilotv1alpha1.PortProtocolHTTP, devpilotv1alpha1.PortProtocolGRPC, devpilotv1alpha1.PortProtocolTCP}
	validPortVisibilities = []string{devpilotv1alpha1.PortVisibilityPrivate, devpilotv1alpha1.PortVisibilityPublic}
)

// validateAccess checks SSH settings and port layouts on spec.access.
func validateAccess(access devpilotv1alpha1.DevBoxAccess) field.ErrorList {
	var errs field.ErrorList
	if access.SSH != nil && access.SSH.Shell != "" {
		sh := access.SSH.Shell
		if !isCleanAbsPath(sh, false) || hasWhitespaceOrControl(sh) {
			errs = append(errs, field.Invalid(field.NewPath("spec", "access", "ssh", "shell"), sh,
				"ssh.shell must be a clean non-root absolute path without whitespace"))
		}
	}
	portsPath := field.NewPath("spec", "access", "ports")

	sshOn := access.SSH != nil && len(access.SSH.AuthorizedKeys) > 0
	seen := map[int32]string{}
	for i, extra := range access.Ports {
		idx := portsPath.Index(i)
		if sshOn && extra.Port == 22 {
			errs = append(errs, field.Forbidden(idx.Child("port"),
				"port 22 is reserved by the built-in SSH server"))
		}
		for _, reserved := range reservedServicePortNames {
			if extra.Name == reserved {
				errs = append(errs, field.Forbidden(idx.Child("name"),
					fmt.Sprintf("%q is reserved for the operator's own access port", reserved)))
			}
		}
		switch extra.Protocol {
		case "", devpilotv1alpha1.PortProtocolHTTP, devpilotv1alpha1.PortProtocolGRPC, devpilotv1alpha1.PortProtocolTCP:
		default:
			errs = append(errs, field.NotSupported(idx.Child("protocol"), extra.Protocol, validPortProtocols))
		}
		switch extra.Visibility {
		case "", devpilotv1alpha1.PortVisibilityPrivate, devpilotv1alpha1.PortVisibilityPublic:
		default:
			errs = append(errs, field.NotSupported(idx.Child("visibility"), extra.Visibility, validPortVisibilities))
		}
		if other, dup := seen[extra.Port]; dup {
			errs = append(errs, field.Invalid(idx.Child("port"), extra.Port,
				fmt.Sprintf("port %d is already used by %q", extra.Port, other)))
			continue
		}
		seen[extra.Port] = extra.Name
	}
	return errs
}

func validateLifecycle(lc devpilotv1alpha1.DevBoxLifecycle, maxIdleMinutes int32) field.ErrorList {
	var errs field.ErrorList
	base := field.NewPath("spec", "lifecycle")
	if lc.IdleShutdownMinutes < 0 {
		errs = append(errs, field.Invalid(base.Child("idleShutdownMinutes"), lc.IdleShutdownMinutes,
			"idleShutdownMinutes must be non-negative"))
	} else if maxIdleMinutes > 0 && lc.IdleShutdownMinutes > maxIdleMinutes {
		errs = append(errs, field.Invalid(base.Child("idleShutdownMinutes"), lc.IdleShutdownMinutes,
			fmt.Sprintf("idleShutdownMinutes exceeds cluster maximum of %d", maxIdleMinutes)))
	}
	if lc.MaxRunDurationMinutes < 0 {
		errs = append(errs, field.Invalid(base.Child("maxRunDurationMinutes"), lc.MaxRunDurationMinutes,
			"maxRunDurationMinutes must be non-negative"))
	}
	if len(lc.PostCreateCommand) > maxLifecycleCmdItems {
		errs = append(errs, field.TooMany(base.Child("postCreateCommand"), len(lc.PostCreateCommand), maxLifecycleCmdItems))
	}
	if len(lc.PostStartCommand) > maxLifecycleCmdItems {
		errs = append(errs, field.TooMany(base.Child("postStartCommand"), len(lc.PostStartCommand), maxLifecycleCmdItems))
	}
	if lc.Schedule != nil {
		errs = append(errs, validateSchedule(lc.Schedule, base.Child("schedule"))...)
	}
	return errs
}

func validateSchedule(sched *devpilotv1alpha1.DevBoxSchedule, schedPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	start := strings.TrimSpace(sched.StartCron)
	stop := strings.TrimSpace(sched.StopCron)
	if start == "" && stop == "" {
		errs = append(errs, field.Required(schedPath,
			"schedule must specify at least one of startCron or stopCron"))
	}
	if start != "" {
		if err := ValidateCronExpression(start); err != nil {
			errs = append(errs, field.Invalid(schedPath.Child("startCron"), sched.StartCron, err.Error()))
		}
	}
	if stop != "" {
		if err := ValidateCronExpression(stop); err != nil {
			errs = append(errs, field.Invalid(schedPath.Child("stopCron"), sched.StopCron, err.Error()))
		}
	}
	if tz := strings.TrimSpace(sched.TimeZone); tz != "" {
		if tz == "Local" {
			errs = append(errs, field.Invalid(schedPath.Child("timeZone"), sched.TimeZone,
				"timeZone must be an explicit IANA time zone name, not \"Local\""))
		} else if _, err := time.LoadLocation(tz); err != nil {
			errs = append(errs, field.Invalid(schedPath.Child("timeZone"), sched.TimeZone,
				fmt.Sprintf("invalid IANA time zone: %v", err)))
		}
	}
	return errs
}

func validateSecurity(sec *devpilotv1alpha1.DevBoxSecurity) field.ErrorList {
	if sec == nil {
		return nil
	}
	var errs field.ErrorList
	base := field.NewPath("spec", "security")
	if sec.RunAsUser != nil && *sec.RunAsUser < 0 {
		errs = append(errs, field.Invalid(base.Child("runAsUser"), *sec.RunAsUser,
			"security.runAsUser must be non-negative"))
	}
	if sec.RunAsGroup != nil && *sec.RunAsGroup < 0 {
		errs = append(errs, field.Invalid(base.Child("runAsGroup"), *sec.RunAsGroup,
			"security.runAsGroup must be non-negative"))
	}
	if sec.FSGroup != nil && *sec.FSGroup < 0 {
		errs = append(errs, field.Invalid(base.Child("fsGroup"), *sec.FSGroup,
			"security.fsGroup must be non-negative"))
	}
	if len(sec.SupplementalGroups) > maxSupplementalGrps {
		errs = append(errs, field.TooMany(base.Child("supplementalGroups"), len(sec.SupplementalGroups), maxSupplementalGrps))
	}
	for i, gid := range sec.SupplementalGroups {
		if gid < 0 {
			errs = append(errs, field.Invalid(base.Child("supplementalGroups").Index(i), gid,
				"security.supplementalGroups entries must be non-negative"))
		}
	}
	return errs
}

func validateProbe(p *devpilotv1alpha1.DevBoxProbe, fldPath *field.Path, isStartup bool) field.ErrorList {
	if p == nil {
		return nil
	}
	var errs field.ErrorList
	hasHTTP := p.HTTPGet != nil
	hasTCP := p.TCPSocket != nil
	switch {
	case !hasHTTP && !hasTCP:
		errs = append(errs, field.Required(fldPath, "probe must specify exactly one of httpGet or tcpSocket"))
	case hasHTTP && hasTCP:
		errs = append(errs, field.Invalid(fldPath, "", "probe must specify exactly one of httpGet or tcpSocket"))
	case hasHTTP:
		errs = append(errs, validateProbePort(p.HTTPGet.Port, fldPath.Child("httpGet", "port"))...)
		if err := validateProbeHost(p.HTTPGet.Host, fldPath.Child("httpGet", "host")); err != nil {
			errs = append(errs, err)
		}
		if p.HTTPGet.Scheme != "" && p.HTTPGet.Scheme != corev1.URISchemeHTTP && p.HTTPGet.Scheme != corev1.URISchemeHTTPS {
			errs = append(errs, field.NotSupported(fldPath.Child("httpGet", "scheme"), p.HTTPGet.Scheme,
				[]string{string(corev1.URISchemeHTTP), string(corev1.URISchemeHTTPS)}))
		}
	case hasTCP:
		errs = append(errs, validateProbePort(p.TCPSocket.Port, fldPath.Child("tcpSocket", "port"))...)
		if err := validateProbeHost(p.TCPSocket.Host, fldPath.Child("tcpSocket", "host")); err != nil {
			errs = append(errs, err)
		}
	}
	if p.InitialDelaySeconds < 0 {
		errs = append(errs, field.Invalid(fldPath.Child("initialDelaySeconds"), p.InitialDelaySeconds,
			"initialDelaySeconds must be non-negative"))
	}
	if p.PeriodSeconds < 0 {
		errs = append(errs, field.Invalid(fldPath.Child("periodSeconds"), p.PeriodSeconds,
			"periodSeconds must be positive when set"))
	}
	if p.TimeoutSeconds < 0 {
		errs = append(errs, field.Invalid(fldPath.Child("timeoutSeconds"), p.TimeoutSeconds,
			"timeoutSeconds must be positive when set"))
	}
	if p.SuccessThreshold < 0 {
		errs = append(errs, field.Invalid(fldPath.Child("successThreshold"), p.SuccessThreshold,
			"successThreshold must be positive when set"))
	} else if isStartup && p.SuccessThreshold > 1 {
		errs = append(errs, field.Invalid(fldPath.Child("successThreshold"), p.SuccessThreshold,
			"startupProbe.successThreshold must be 1"))
	}
	if p.FailureThreshold < 0 {
		errs = append(errs, field.Invalid(fldPath.Child("failureThreshold"), p.FailureThreshold,
			"failureThreshold must be positive when set"))
	}
	return errs
}

func validateProbePort(port intstr.IntOrString, fldPath *field.Path) field.ErrorList {
	switch port.Type {
	case intstr.Int:
		if port.IntVal < 1 || port.IntVal > 65535 {
			return field.ErrorList{field.Invalid(fldPath, port.IntVal, "port must be between 1 and 65535")}
		}
	case intstr.String:
		if strings.TrimSpace(port.StrVal) == "" {
			return field.ErrorList{field.Required(fldPath, "named probe port must be non-empty")}
		}
	}
	return nil
}

func validateProbeHost(host string, fldPath *field.Path) *field.Error {
	h := strings.TrimSpace(host)
	if h == "" || h == loopbackIPv4 || h == loopbackHostname {
		return nil
	}
	return field.Forbidden(fldPath, "probe host must be empty or loopback (127.0.0.1/localhost)")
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
	oldTpl, newTpl := "", ""
	if oldObj.Spec.TemplateRef != nil {
		oldTpl = oldObj.Spec.TemplateRef.Name
	}
	if newObj.Spec.TemplateRef != nil {
		newTpl = newObj.Spec.TemplateRef.Name
	}
	if oldObj.Status.ActiveImageDigest != "" && oldTpl != newTpl && newObj.Spec.Image == "" && !rebase {
		errs = append(errs, field.Forbidden(field.NewPath("spec", "templateRef", "name"),
			"templateRef cannot be changed once a base image digest is pinned while spec.image is empty; commit the devbox or run a DevBoxOperation (ResetRootDisk/Rebase) first"))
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

// ImageRegistryAllowed reports whether image matches at least one allowed
// registry host or repository prefix. Empty allowlist permits all images.
func ImageRegistryAllowed(image string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	ref, err := ociref.ParseReference(strings.TrimSpace(image))
	if err != nil {
		return false
	}
	reg := canonicalRegistry(ref.Context().RegistryStr())
	repo := strings.ToLower(ref.Context().RepositoryStr())

	for _, rawPattern := range allowed {
		pat := strings.TrimSpace(rawPattern)
		if _, after, ok := strings.Cut(pat, "://"); ok {
			pat = after
		}
		pat = strings.TrimRight(strings.ToLower(strings.TrimSpace(pat)), "/")
		if pat == "" {
			continue
		}
		patHost, patPath, hasPath := strings.Cut(pat, "/")
		patHost = canonicalRegistry(patHost)
		if reg != patHost {
			continue
		}
		if !hasPath {
			return true
		}
		if repo == patPath || strings.HasPrefix(repo, patPath+"/") {
			return true
		}
		if patHost == canonicalDockerHub && !strings.Contains(patPath, "/") && repo == "library/"+patPath {
			return true
		}
	}
	return false
}

func canonicalRegistry(raw string) string {
	host := strings.ToLower(strings.TrimSpace(raw))
	switch host {
	case "", canonicalDockerHub, "index.docker.io", "registry-1.docker.io":
		return canonicalDockerHub
	default:
		return host
	}
}

type cronFieldSpec struct {
	label string
	min   int
	max   int
	names map[string]int
}

var cronFieldSpecs = [5]cronFieldSpec{
	{label: "minute", min: 0, max: 59},
	{label: "hour", min: 0, max: 23},
	{label: "day-of-month", min: 1, max: 31},
	{label: "month", min: 1, max: 12, names: map[string]int{
		"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6,
		"JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12,
	}},
	{label: "day-of-week", min: 0, max: 7, names: map[string]int{
		"SUN": 0, "MON": 1, "TUE": 2, "WED": 3, "THU": 4, "FRI": 5, "SAT": 6,
	}},
}

// ValidateCronExpression validates a standard 5-field cron expression
// ("minute hour day-of-month month day-of-week").
func ValidateCronExpression(expr string) error {
	parts := strings.Fields(expr)
	if len(parts) != 5 {
		return fmt.Errorf("expected standard 5-field cron expression (minute hour dom month dow), got %d field(s)", len(parts))
	}
	for i, part := range parts {
		if err := validateCronField(part, cronFieldSpecs[i]); err != nil {
			return fmt.Errorf("invalid %s field %q: %w", cronFieldSpecs[i].label, part, err)
		}
	}
	return nil
}

func validateCronField(raw string, spec cronFieldSpec) error {
	for item := range strings.SplitSeq(raw, ",") {
		if item == "" {
			return fmt.Errorf("empty list element")
		}
		rangeExpr, stepExpr, hasStep := strings.Cut(item, "/")
		if hasStep {
			if strings.Contains(stepExpr, "/") || stepExpr == "" {
				return fmt.Errorf("invalid step in %q", item)
			}
			step, err := strconv.Atoi(stepExpr)
			if err != nil || step < 1 {
				return fmt.Errorf("step %q must be a positive integer", stepExpr)
			}
		}
		if rangeExpr == "*" {
			continue
		}
		if startRaw, endRaw, hasDash := strings.Cut(rangeExpr, "-"); hasDash {
			if strings.Contains(endRaw, "-") {
				return fmt.Errorf("invalid range %q", rangeExpr)
			}
			start, err := parseCronAtom(startRaw, spec)
			if err != nil {
				return err
			}
			end, err := parseCronAtom(endRaw, spec)
			if err != nil {
				return err
			}
			if start > end {
				return fmt.Errorf("range start %d exceeds end %d", start, end)
			}
			continue
		}
		if _, err := parseCronAtom(rangeExpr, spec); err != nil {
			return err
		}
	}
	return nil
}

func parseCronAtom(tok string, spec cronFieldSpec) (int, error) {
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
