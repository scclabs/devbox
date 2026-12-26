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
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/cron"
	"github.com/scclabs/devbox/internal/policy"
)

// nolint:unused
// log is for logging in this package.
var devboxlog = logf.Log.WithName("devbox-resource")

const (
	maxImagePullSecrets  = 16
	maxEnvFromEntries    = 16
	maxVolumes           = 32
	maxAccessPorts       = 16
	maxPortNameLength    = 15
	maxTolerations       = 64
	maxLifecycleCmdItems = 64
	maxSupplementalGrps  = 64
	maxAuthorizedKeys    = 64

	dockerStorageClassImmutableMsg = "storageClassName is immutable while a Docker disk exists; run a DevBoxOperation (ResetRootDisk) to move it"
)

// WebhookOptions configures operator-level admission policies enforced by the
// DevBox and DevBoxTemplate webhooks.
type WebhookOptions struct {
	// AllowedImageRegistries restricts base images to matching registry hosts or
	// repository prefixes. Empty permits any registry.
	AllowedImageRegistries []string
	// DefaultIdleShutdownMinutes fills DevBox spec.lifecycle.idleShutdownMinutes
	// when omitted (and no templateRef is set). Zero disables defaulting.
	DefaultIdleShutdownMinutes int32
	// MaxIdleShutdownMinutes caps idleShutdownMinutes on DevBox and DevBoxTemplate.
	// Zero disables the cap.
	MaxIdleShutdownMinutes int32
	// RegistrySecret is the configured operator registry push/pull Secret name
	// (--devbox-registry-secret), blocked from user spec references at admission.
	RegistrySecret string
	// CommitPullSecret is the configured operator registry pull Secret name
	// (--commit-pull-secret), blocked from user spec references at admission.
	CommitPullSecret string
	// EnableKubernetesAccess permits DevBox spec.kubernetesAccess when true.
	EnableKubernetesAccess bool
	// AllowedKubernetesServiceAccounts optionally restricts
	// spec.kubernetesAccess.serviceAccountName to listed ServiceAccount names.
	AllowedKubernetesServiceAccounts []string
	// KubernetesSARequiredLabel optionally requires the referenced
	// ServiceAccount in the DevBox namespace to carry this exact "key=value"
	// label.
	KubernetesSARequiredLabel string
}

// DevBoxWebhookOptions is an alias for WebhookOptions retained for compatibility.
type DevBoxWebhookOptions = WebhookOptions

// SetupDevBoxWebhookWithManager registers the webhook for DevBox in the manager
// with default (unrestricted) options.
func SetupDevBoxWebhookWithManager(mgr ctrl.Manager) error {
	return SetupDevBoxWebhookWithOptions(mgr, WebhookOptions{})
}

// SetupDevBoxWebhookWithOptions registers the webhook for DevBox in the manager
// with operator-configured admission policies.
func SetupDevBoxWebhookWithOptions(mgr ctrl.Manager, opts WebhookOptions) error {
	reader := mgr.GetAPIReader()
	if reader == nil {
		reader = mgr.GetClient()
	}
	return ctrl.NewWebhookManagedBy(mgr, &devpilotv1alpha1.DevBox{}).
		WithValidator(&DevBoxValidator{
			AllowedImageRegistries:           opts.AllowedImageRegistries,
			MaxIdleShutdownMinutes:           opts.MaxIdleShutdownMinutes,
			RegistrySecret:                   opts.RegistrySecret,
			CommitPullSecret:                 opts.CommitPullSecret,
			EnableKubernetesAccess:           opts.EnableKubernetesAccess,
			AllowedKubernetesServiceAccounts: opts.AllowedKubernetesServiceAccounts,
			KubernetesSARequiredLabel:        opts.KubernetesSARequiredLabel,
			Reader:                           reader,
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

var _ admission.Defaulter[*devpilotv1alpha1.DevBox] = &DevBoxDefaulter{}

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
		if obj.Spec.Docker != nil && obj.Spec.Docker.Enabled &&
			obj.Spec.Docker.DataDisk != nil && obj.Spec.Docker.DataDisk.Size.IsZero() {
			obj.Spec.Docker.DataDisk.Size = apiresource.MustParse(devpilotv1alpha1.DefaultDockerDiskSize)
		}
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
	// RegistrySecret is the configured operator registry Secret name blocked
	// from user spec references.
	RegistrySecret string
	// CommitPullSecret is the configured operator commit pull Secret name
	// blocked from user spec references.
	CommitPullSecret string
	// EnableKubernetesAccess permits spec.kubernetesAccess when true.
	EnableKubernetesAccess bool
	// AllowedKubernetesServiceAccounts restricts spec.kubernetesAccess.serviceAccountName
	// when non-empty.
	AllowedKubernetesServiceAccounts []string
	// KubernetesSARequiredLabel optionally requires the referenced ServiceAccount
	// in the DevBox namespace to carry this exact "key=value" label.
	KubernetesSARequiredLabel string
	// Reader optionally looks up cluster-scoped DevBoxTemplate objects during
	// ValidateDelete to enforce template-inherited deletionProtection and
	// namespace-scoped ServiceAccounts for kubernetesAccess label checks. Nil is
	// gracefully skipped in stateless unit tests.
	Reader client.Reader
}

// DevBoxCustomValidator is an alias for DevBoxValidator.
type DevBoxCustomValidator = DevBoxValidator

var _ admission.Validator[*devpilotv1alpha1.DevBox] = &DevBoxValidator{}

var (
	devBoxGroupKind = schema.GroupKind{
		Group: devpilotv1alpha1.GroupVersion.Group,
		Kind:  "DevBox",
	}
	devBoxGroupResource = schema.GroupResource{
		Group:    devpilotv1alpha1.GroupVersion.Group,
		Resource: "devboxes",
	}
)

// ValidateCreate implements admission.Validator so a webhook will be registered for the type DevBox.
func (v *DevBoxValidator) ValidateCreate(ctx context.Context, obj *devpilotv1alpha1.DevBox) (admission.Warnings, error) {
	devboxlog.V(1).Info("Validating DevBox on creation", "name", obj.GetName())
	var errs field.ErrorList
	if name := obj.GetName(); name != "" {
		if len(validation.IsDNS1035Label(name)) > 0 {
			errs = append(errs, field.Invalid(field.NewPath("metadata", "name"), name,
				"DevBox name must be a valid DNS-1035 label (lowercase alphanumeric or '-', starting with a letter, ending with alphanumeric, at most 63 characters)"))
		}
	}
	errs = append(errs, v.validateDevBoxSpec(obj)...)
	tpl, tplErr := v.resolveTemplateIfNeeded(ctx, obj)
	if tplErr != nil {
		return nil, tplErr
	}
	errs = append(errs, v.validateTemplateMergedSpec(obj, tpl)...)
	if len(errs) > 0 {
		return nil, apierrors.NewInvalid(devBoxGroupKind, obj.GetName(), errs)
	}
	if err := v.validateKubernetesAccessServiceAccount(ctx, obj, tpl); err != nil {
		return nil, err
	}
	return nil, nil
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type DevBox.
func (v *DevBoxValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *devpilotv1alpha1.DevBox) (admission.Warnings, error) {
	devboxlog.V(1).Info("Validating DevBox on update", "name", newObj.GetName())

	errs := v.validateDevBoxSpec(newObj)
	tpl, tplErr := v.resolveTemplateIfNeeded(ctx, newObj)
	if tplErr != nil {
		return nil, tplErr
	}
	errs = append(errs, v.validateTemplateMergedSpec(newObj, tpl)...)
	errs = append(errs, validateImmutableFieldsWithTemplate(oldObj, newObj, tpl)...)
	if len(errs) > 0 {
		return nil, apierrors.NewInvalid(devBoxGroupKind, newObj.GetName(), errs)
	}
	if err := v.validateKubernetesAccessServiceAccount(ctx, newObj, tpl); err != nil {
		return nil, err
	}
	return nil, nil
}

func (v *DevBoxValidator) resolveTemplateIfNeeded(
	ctx context.Context, obj *devpilotv1alpha1.DevBox,
) (*devpilotv1alpha1.DevBoxTemplate, error) {
	if obj == nil || obj.Spec.TemplateRef == nil || v.Reader == nil {
		return nil, nil
	}
	tplName := strings.TrimSpace(obj.Spec.TemplateRef.Name)
	if tplName == "" {
		return nil, nil
	}
	tpl := &devpilotv1alpha1.DevBoxTemplate{}
	if err := v.Reader.Get(ctx, client.ObjectKey{Name: tplName}, tpl); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, apierrors.NewInternalError(
			fmt.Errorf("resolve DevBoxTemplate %q: %w", tplName, err),
		)
	}
	return tpl, nil
}

func (v *DevBoxValidator) validateTemplateMergedSpec(
	obj *devpilotv1alpha1.DevBox, tpl *devpilotv1alpha1.DevBoxTemplate,
) field.ErrorList {
	if obj == nil || tpl == nil {
		return nil
	}
	var errs field.ErrorList
	// Reject port 22 on DevBox when SSH is enabled via DevBoxTemplate defaults
	// and not overridden by an explicit empty SSH block on the DevBox.
	tplSSHOn := obj.Spec.Access.SSH == nil &&
		tpl.Spec.Defaults.Access != nil &&
		tpl.Spec.Defaults.Access.SSH != nil &&
		len(tpl.Spec.Defaults.Access.SSH.AuthorizedKeys) > 0
	if tplSSHOn {
		portsPath := field.NewPath("spec", "access", "ports")
		for i, extra := range obj.Spec.Access.Ports {
			if extra.Port == 22 {
				errs = append(errs, field.Forbidden(portsPath.Index(i).Child("port"),
					"port 22 is reserved by the built-in SSH server inherited from DevBoxTemplate"))
			}
		}
	}
	if obj.Spec.KubernetesAccess == nil && tpl.Spec.Defaults.KubernetesAccess != nil {
		errs = append(errs, validateKubernetesAccessSpec(
			tpl.Spec.Defaults.KubernetesAccess,
			v.EnableKubernetesAccess,
			v.AllowedKubernetesServiceAccounts,
			field.NewPath("spec", "templateRef"),
		)...)
	}
	return errs
}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type DevBox.
func (v *DevBoxValidator) ValidateDelete(ctx context.Context, obj *devpilotv1alpha1.DevBox) (admission.Warnings, error) {
	devboxlog.V(1).Info("Validating DevBox on deletion", "name", obj.GetName())
	if obj.Spec.Lifecycle.DeletionProtection != nil {
		if *obj.Spec.Lifecycle.DeletionProtection {
			return nil, apierrors.NewForbidden(
				devBoxGroupResource,
				obj.GetName(),
				errors.New("deletion is blocked because spec.lifecycle.deletionProtection is true; set spec.lifecycle.deletionProtection to false before deleting"),
			)
		}
		return nil, nil
	}
	if obj.Spec.TemplateRef != nil && v.Reader != nil {
		tplName := strings.TrimSpace(obj.Spec.TemplateRef.Name)
		if tplName != "" {
			tpl := &devpilotv1alpha1.DevBoxTemplate{}
			if err := v.Reader.Get(ctx, client.ObjectKey{Name: tplName}, tpl); err != nil {
				if apierrors.IsNotFound(err) {
					return nil, nil
				}
				return nil, apierrors.NewInternalError(
					fmt.Errorf("resolve DevBoxTemplate %q for deletionProtection check: %w", tplName, err),
				)
			}
			if tpl.Spec.Defaults.Lifecycle != nil && tpl.Spec.Defaults.Lifecycle.IsDeletionProtected() {
				return nil, apierrors.NewForbidden(
					devBoxGroupResource,
					obj.GetName(),
					fmt.Errorf("deletion is blocked because referenced DevBoxTemplate %q sets defaults.lifecycle.deletionProtection=true; set spec.lifecycle.deletionProtection to false before deleting", tplName),
				)
			}
		}
	}
	return nil, nil
}

// validateDevBoxSpec checks the stateless rules. They mirror the CRD's CEL
// rules so the same message reaches the user whether or not the webhook is
// installed, plus richer checks (registry allowlist, cron, timezone, ports, SSH keys).
func (v *DevBoxValidator) validateDevBoxSpec(obj *devpilotv1alpha1.DevBox) field.ErrorList {
	var errs field.ErrorList
	spec := &obj.Spec
	specPath := field.NewPath("spec")

	errs = append(errs, v.validateImageAndTemplate(spec, specPath)...)
	if spec.WorkingDir != "" && !policy.IsCleanAbsPath(spec.WorkingDir) {
		errs = append(errs, field.Invalid(specPath.Child("workingDir"), spec.WorkingDir,
			"workingDir must be a clean normalized absolute path"))
	}
	hasTemplate := spec.TemplateRef != nil && strings.TrimSpace(spec.TemplateRef.Name) != ""
	if spec.RootDisk.Size.Sign() < 0 {
		errs = append(errs, field.Invalid(specPath.Child("rootDisk", "size"),
			spec.RootDisk.Size.String(), "rootDisk.size must be greater than zero"))
	} else if spec.RootDisk.Size.IsZero() && !hasTemplate {
		errs = append(errs, field.Required(specPath.Child("rootDisk", "size"),
			"a root disk size is required"))
	}
	if spec.Docker != nil && spec.Docker.DataDisk != nil {
		if spec.Docker.DataDisk.Size.Sign() < 0 || (spec.Docker.Enabled && spec.Docker.DataDisk.Size.IsZero() && !hasTemplate) {
			errs = append(errs, field.Invalid(specPath.Child("docker", "dataDisk", "size"),
				spec.Docker.DataDisk.Size.String(), "docker.dataDisk.size must be greater than zero"))
		}
	}
	if p := spec.ShmSizePercent; p != nil && (*p < 1 || *p > 100) {
		errs = append(errs, field.Invalid(specPath.Child("shmSizePercent"),
			*p, "shmSizePercent must be between 1 and 100"))
	}
	errs = append(errs, validateImagePullSecrets(spec.ImagePullSecrets, specPath.Child("imagePullSecrets"), v.RegistrySecret, v.CommitPullSecret)...)
	errs = append(errs, validateEnv(spec.Env, specPath.Child("env"), v.RegistrySecret, v.CommitPullSecret)...)
	errs = append(errs, validateEnvFrom(spec.EnvFrom, specPath.Child("envFrom"), v.RegistrySecret, v.CommitPullSecret)...)
	errs = append(errs, validateTolerations(spec.Tolerations, specPath.Child("tolerations"))...)
	errs = append(errs, validateVolumes(spec.Volumes, specPath.Child("volumes"), v.RegistrySecret, v.CommitPullSecret)...)
	errs = append(errs, validateAccess(spec.Access, specPath.Child("access"), v.RegistrySecret, v.CommitPullSecret)...)
	errs = append(errs, validateLifecycle(spec.Lifecycle, v.MaxIdleShutdownMinutes, specPath.Child("lifecycle"))...)
	errs = append(errs, validateSecurity(spec.Security, specPath.Child("security"))...)
	errs = append(errs, validateProbe(spec.ReadinessProbe, specPath.Child("readinessProbe"), false)...)
	errs = append(errs, validateProbe(spec.StartupProbe, specPath.Child("startupProbe"), true)...)
	errs = append(errs, validateKubernetesAccessSpec(spec.KubernetesAccess, v.EnableKubernetesAccess, v.AllowedKubernetesServiceAccounts, specPath.Child("kubernetesAccess"))...)
	return errs
}

func validateKubernetesAccessSpec(
	ka *devpilotv1alpha1.DevBoxKubernetesAccess,
	enabled bool,
	allowedSAs []string,
	base *field.Path,
) field.ErrorList {
	if ka == nil {
		return nil
	}
	if err := policy.ValidateKubernetesAccess(ka.ServiceAccountName, ka.ExpirationSeconds, ka.Audience, enabled, allowedSAs); err != nil {
		return field.ErrorList{field.Forbidden(base, err.Error())}
	}
	sa := strings.TrimSpace(ka.ServiceAccountName)
	if msgs := validation.IsDNS1123Subdomain(sa); len(msgs) > 0 {
		return field.ErrorList{field.Invalid(base.Child("serviceAccountName"), sa, strings.Join(msgs, "; "))}
	}
	return nil
}

func (v *DevBoxValidator) validateKubernetesAccessServiceAccount(
	ctx context.Context, obj *devpilotv1alpha1.DevBox, tpl *devpilotv1alpha1.DevBoxTemplate,
) error {
	ka := obj.Spec.KubernetesAccess
	if ka == nil && tpl != nil {
		ka = tpl.Spec.Defaults.KubernetesAccess
	}
	if ka == nil || !v.EnableKubernetesAccess || v.Reader == nil || obj.Namespace == "" {
		return nil
	}
	reqLabel := strings.TrimSpace(v.KubernetesSARequiredLabel)
	if reqLabel == "" {
		return nil
	}
	key, val, ok := strings.Cut(reqLabel, "=")
	key = strings.TrimSpace(key)
	val = strings.TrimSpace(val)
	if !ok || key == "" || val == "" {
		return nil
	}
	saName := strings.TrimSpace(ka.ServiceAccountName)
	sa := &corev1.ServiceAccount{}
	if err := v.Reader.Get(ctx, client.ObjectKey{Namespace: obj.Namespace, Name: saName}, sa); err != nil {
		if apierrors.IsNotFound(err) {
			return apierrors.NewInvalid(devBoxGroupKind, obj.GetName(), field.ErrorList{
				field.Forbidden(field.NewPath("spec", "kubernetesAccess", "serviceAccountName"),
					fmt.Sprintf("ServiceAccount %q does not exist in namespace %q", saName, obj.Namespace)),
			})
		}
		return apierrors.NewInternalError(fmt.Errorf("resolve ServiceAccount %s/%s for kubernetesAccess check: %w", obj.Namespace, saName, err))
	}
	if sa.Labels[key] != val {
		return apierrors.NewInvalid(devBoxGroupKind, obj.GetName(), field.ErrorList{
			field.Forbidden(field.NewPath("spec", "kubernetesAccess", "serviceAccountName"),
				fmt.Sprintf("ServiceAccount %q in namespace %q does not carry required label %s=%s", saName, obj.Namespace, key, val)),
		})
	}
	return nil
}

func (v *DevBoxValidator) validateImageAndTemplate(spec *devpilotv1alpha1.DevBoxSpec, specPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	hasImage := strings.TrimSpace(spec.Image) != ""
	hasTemplate := spec.TemplateRef != nil && strings.TrimSpace(spec.TemplateRef.Name) != ""
	if spec.TemplateRef != nil && !hasTemplate {
		errs = append(errs, field.Required(specPath.Child("templateRef", "name"),
			"templateRef.name is required when templateRef is set"))
	}
	if !hasImage && !hasTemplate {
		errs = append(errs, field.Required(specPath.Child("image"),
			"a base image or spec.templateRef.name is required"))
		return errs
	}
	if spec.Image != "" {
		if err := policy.ValidateImageAllowed(spec.Image, v.AllowedImageRegistries); err != nil {
			errs = append(errs, field.Forbidden(specPath.Child("image"), err.Error()))
		}
	}
	return errs
}

func isForbiddenSecretRefName(secName string, operatorSecrets ...string) bool {
	if policy.IsManagedSecretName(secName) {
		return true
	}
	for _, opSec := range operatorSecrets {
		if trimmed := strings.TrimSpace(opSec); trimmed != "" && secName == trimmed {
			return true
		}
	}
	return false
}

func validateImagePullSecrets(
	secrets []corev1.LocalObjectReference, base *field.Path, operatorSecrets ...string,
) field.ErrorList {
	var errs field.ErrorList
	if len(secrets) > maxImagePullSecrets {
		errs = append(errs, field.TooMany(base, len(secrets), maxImagePullSecrets))
	}
	for i, s := range secrets {
		name := strings.TrimSpace(s.Name)
		idxPath := base.Index(i).Child("name")
		if name == "" {
			errs = append(errs, field.Required(idxPath, "imagePullSecrets[].name is required"))
		} else if isForbiddenSecretRefName(name, operatorSecrets...) {
			errs = append(errs, field.Forbidden(idxPath,
				fmt.Sprintf("imagePullSecrets[].name %q must not reference a managed DevBox hostkey, registry, or auth Secret", name)))
		}
	}
	return errs
}

func validateEnv(env []corev1.EnvVar, base *field.Path, operatorSecrets ...string) field.ErrorList {
	var errs field.ErrorList
	for i, entry := range env {
		if policy.IsForbiddenEnvName(entry.Name) {
			errs = append(errs, field.Forbidden(
				base.Index(i).Child("name"),
				fmt.Sprintf("environment variable %q is reserved or forbidden", entry.Name)))
		}
		if entry.ValueFrom != nil && entry.ValueFrom.SecretKeyRef != nil {
			secName := strings.TrimSpace(entry.ValueFrom.SecretKeyRef.Name)
			if isForbiddenSecretRefName(secName, operatorSecrets...) {
				errs = append(errs, field.Forbidden(
					base.Index(i).Child("valueFrom", "secretKeyRef", "name"),
					fmt.Sprintf("secretKeyRef.name %q must not reference a managed DevBox hostkey, registry, or auth Secret", secName)))
			}
		}
	}
	return errs
}

func validateEnvFrom(envFrom []corev1.EnvFromSource, base *field.Path, operatorSecrets ...string) field.ErrorList {
	var errs field.ErrorList
	if len(envFrom) > maxEnvFromEntries {
		errs = append(errs, field.TooMany(base, len(envFrom), maxEnvFromEntries))
	}
	for i, src := range envFrom {
		idx := base.Index(i)
		if policy.IsForbiddenEnvFromPrefix(src.Prefix) {
			errs = append(errs, field.Forbidden(idx.Child("prefix"),
				fmt.Sprintf("envFrom prefix %q must not start with reserved DEVBOX_, NVIDIA_, or LD_ prefixes", src.Prefix)))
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
			} else if isForbiddenSecretRefName(secName, operatorSecrets...) {
				errs = append(errs, field.Forbidden(idx.Child("secretRef", "name"),
					fmt.Sprintf("secretRef.name %q must not reference a managed DevBox hostkey, registry, or auth Secret", secName)))
			}
		}
	}
	return errs
}

func validateTolerations(tolerations []corev1.Toleration, base *field.Path) field.ErrorList {
	var errs field.ErrorList
	if len(tolerations) > maxTolerations {
		errs = append(errs, field.TooMany(base, len(tolerations), maxTolerations))
	}
	for i, t := range tolerations {
		if policy.IsForbiddenToleration(t.Key, string(t.Operator)) {
			if strings.TrimSpace(t.Key) == "" {
				errs = append(errs, field.Forbidden(base.Index(i).Child("key"),
					"toleration key must be non-empty; wildcard tolerations are forbidden"))
			} else {
				errs = append(errs, field.Forbidden(base.Index(i).Child("key"),
					fmt.Sprintf("tolerating %q is forbidden", t.Key)))
			}
		}
	}
	return errs
}

func validateVolumes(
	volumes []devpilotv1alpha1.DevBoxVolume, volumesPath *field.Path, operatorSecrets ...string,
) field.ErrorList {
	var errs field.ErrorList
	if len(volumes) > maxVolumes {
		errs = append(errs, field.TooMany(volumesPath, len(volumes), maxVolumes))
	}
	seenNames := make(map[string]struct{}, len(volumes))
	seenMountPaths := make(map[string]string, len(volumes))

	for i, volume := range volumes {
		idxPath := volumesPath.Index(i)
		if strings.TrimSpace(volume.Name) == "" {
			errs = append(errs, field.Required(idxPath.Child("name"), "volume name is required"))
		} else if policy.IsReservedVolumeName(volume.Name) {
			errs = append(errs, field.Forbidden(idxPath.Child("name"),
				fmt.Sprintf("%q is reserved for an operator-managed volume", volume.Name)))
		} else if _, dup := seenNames[volume.Name]; dup {
			errs = append(errs, field.Duplicate(idxPath.Child("name"), volume.Name))
		} else {
			seenNames[volume.Name] = struct{}{}
		}
		errs = append(errs, validateVolumeSource(volume, idxPath, operatorSecrets...)...)
		if volume.SubPath != "" && !policy.IsCleanRelativePath(volume.SubPath) {
			errs = append(errs, field.Invalid(idxPath.Child("subPath"), volume.SubPath,
				"subPath must be a clean relative path without leading/trailing '/', '//', '.' or '..'"))
		}
		mp := volume.MountPath
		if !strings.HasPrefix(mp, "/") || mp == "/" {
			errs = append(errs, field.Invalid(idxPath.Child("mountPath"), mp,
				"mountPath must be a non-root absolute path"))
		} else if !policy.IsCleanNonRootAbsPath(mp) {
			errs = append(errs, field.Invalid(idxPath.Child("mountPath"), mp,
				"mountPath must be a clean normalized path without trailing '/', '//', '.' or '..'"))
		} else if owned := policy.ForbiddenVolumeMountTarget(mp); owned != "" {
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

func validateVolumeSource(
	volume devpilotv1alpha1.DevBoxVolume, idxPath *field.Path, operatorSecrets ...string,
) field.ErrorList {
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
		} else if policy.IsManagedPVCName(claim) {
			errs = append(errs, field.Forbidden(idxPath.Child("persistentVolumeClaim", "claimName"),
				fmt.Sprintf("claimName %q must not reference a managed DevBox rootdisk or docker PVC", claim)))
		}
	case volume.Secret != nil:
		secName := strings.TrimSpace(volume.Secret.SecretName)
		if secName == "" {
			errs = append(errs, field.Required(idxPath.Child("secret", "secretName"),
				"secretName is required"))
		} else if isForbiddenSecretRefName(secName, operatorSecrets...) {
			errs = append(errs, field.Forbidden(idxPath.Child("secret", "secretName"),
				fmt.Sprintf("secretName %q must not reference a managed DevBox hostkey, registry, or auth Secret", secName)))
		}
	case volume.ConfigMap != nil:
		if strings.TrimSpace(volume.ConfigMap.Name) == "" {
			errs = append(errs, field.Required(idxPath.Child("configMap", "name"),
				"configMap.name is required"))
		}
	case volume.EmptyDir != nil:
		med := string(volume.EmptyDir.Medium)
		switch {
		case med == string(corev1.StorageMediumHugePages) || strings.HasPrefix(med, string(corev1.StorageMediumHugePagesPrefix)):
			errs = append(errs, field.Forbidden(idxPath.Child("emptyDir", "medium"),
				fmt.Sprintf("emptyDir.medium %q is forbidden", volume.EmptyDir.Medium)))
		case volume.EmptyDir.Medium == corev1.StorageMediumMemory:
			if volume.EmptyDir.SizeLimit == nil || volume.EmptyDir.SizeLimit.Sign() <= 0 {
				errs = append(errs, field.Invalid(idxPath.Child("emptyDir", "sizeLimit"),
					volume.EmptyDir.SizeLimit, "emptyDir.sizeLimit must be set and greater than zero when emptyDir.medium is Memory"))
			}
		case volume.EmptyDir.Medium != corev1.StorageMediumDefault:
			errs = append(errs, field.NotSupported(idxPath.Child("emptyDir", "medium"),
				volume.EmptyDir.Medium, []string{string(corev1.StorageMediumDefault), string(corev1.StorageMediumMemory)}))
		}
		if volume.EmptyDir.Medium != corev1.StorageMediumMemory &&
			volume.EmptyDir.SizeLimit != nil && volume.EmptyDir.SizeLimit.Sign() < 0 {
			errs = append(errs, field.Invalid(idxPath.Child("emptyDir", "sizeLimit"),
				volume.EmptyDir.SizeLimit.String(), "emptyDir.sizeLimit must not be negative"))
		}
	}
	return errs
}

// reservedServicePortNames are the ports the operator reserves on the shared
// access Service. A spec port reusing one would collide with SSH.
var reservedServicePortNames = []string{"ssh"}

var (
	validPortProtocols    = []string{devpilotv1alpha1.PortProtocolHTTP, devpilotv1alpha1.PortProtocolGRPC, devpilotv1alpha1.PortProtocolTCP}
	validPortVisibilities = []string{devpilotv1alpha1.PortVisibilityPrivate, devpilotv1alpha1.PortVisibilityPublic}
	validPortAuthModes    = []string{devpilotv1alpha1.PortAuthModeBasic, devpilotv1alpha1.PortAuthModeBearer}
)

func validateSSHAuthorizedKey(line string) error {
	return policy.ValidateSSHAuthorizedKey(line)
}

// validateAccess checks SSH settings and port layouts on access.
func validateAccess(
	access devpilotv1alpha1.DevBoxAccess, base *field.Path, operatorSecrets ...string,
) field.ErrorList {
	var errs field.ErrorList
	if access.SSH != nil {
		sshPath := base.Child("ssh")
		if len(access.SSH.AuthorizedKeys) > maxAuthorizedKeys {
			errs = append(errs, field.TooMany(sshPath.Child("authorizedKeys"), len(access.SSH.AuthorizedKeys), maxAuthorizedKeys))
		}
		for i, key := range access.SSH.AuthorizedKeys {
			if err := validateSSHAuthorizedKey(key); err != nil {
				errs = append(errs, field.Invalid(sshPath.Child("authorizedKeys").Index(i), "", err.Error()))
			}
		}
		if access.SSH.Shell != "" {
			sh := access.SSH.Shell
			if !policy.IsCleanNonRootAbsPath(sh) || policy.HasWhitespaceOrControl(sh) {
				errs = append(errs, field.Invalid(sshPath.Child("shell"), sh,
					"ssh.shell must be a clean non-root absolute path without whitespace"))
			}
		}
	}
	portsPath := base.Child("ports")
	if len(access.Ports) > maxAccessPorts {
		errs = append(errs, field.TooMany(portsPath, len(access.Ports), maxAccessPorts))
	}

	sshOn := access.SSH != nil && len(access.SSH.AuthorizedKeys) > 0
	seenPorts := map[int32]string{}
	seenNames := make(map[string]struct{}, len(access.Ports))
	for i, extra := range access.Ports {
		idx := portsPath.Index(i)
		if extra.Name == "" || len(extra.Name) > maxPortNameLength || len(validation.IsDNS1123Label(extra.Name)) > 0 {
			errs = append(errs, field.Invalid(idx.Child("name"), extra.Name,
				"port name must be a valid DNS-1123 label of 1 to 15 characters"))
		} else if slices.Contains(reservedServicePortNames, extra.Name) {
			errs = append(errs, field.Forbidden(idx.Child("name"),
				fmt.Sprintf("%q is reserved for the operator's own access port", extra.Name)))
		} else if _, dup := seenNames[extra.Name]; dup {
			errs = append(errs, field.Duplicate(idx.Child("name"), extra.Name))
		} else {
			seenNames[extra.Name] = struct{}{}
		}
		if extra.Port < 1 || extra.Port > 65535 {
			errs = append(errs, field.Invalid(idx.Child("port"), extra.Port,
				"port must be between 1 and 65535"))
		}
		if sshOn && extra.Port == 22 {
			errs = append(errs, field.Forbidden(idx.Child("port"),
				"port 22 is reserved by the built-in SSH server"))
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
		if extra.Auth != nil {
			authPath := idx.Child("auth")
			if extra.Protocol == devpilotv1alpha1.PortProtocolTCP {
				errs = append(errs, field.Invalid(authPath, extra.Auth.Mode,
					"auth is only supported for HTTP and GRPC ports"))
			}
			switch extra.Auth.Mode {
			case devpilotv1alpha1.PortAuthModeBasic, devpilotv1alpha1.PortAuthModeBearer:
			default:
				errs = append(errs, field.NotSupported(authPath.Child("mode"), extra.Auth.Mode, validPortAuthModes))
			}
			if extra.Auth.SecretRef != nil {
				secName := strings.TrimSpace(extra.Auth.SecretRef.Name)
				if secName == "" {
					errs = append(errs, field.Required(authPath.Child("secretRef", "name"),
						"secretRef.name must not be empty"))
				} else if isForbiddenSecretRefName(secName, operatorSecrets...) {
					errs = append(errs, field.Forbidden(authPath.Child("secretRef", "name"),
						fmt.Sprintf("auth.secretRef.name %q must not reference a managed DevBox hostkey, registry, or auth Secret", secName)))
				}
			}
		}
		if other, dup := seenPorts[extra.Port]; dup {
			errs = append(errs, field.Invalid(idx.Child("port"), extra.Port,
				fmt.Sprintf("port %d is already used by %q", extra.Port, other)))
			continue
		}
		seenPorts[extra.Port] = extra.Name
	}
	return errs
}

func validateLifecycle(lc devpilotv1alpha1.DevBoxLifecycle, maxIdleMinutes int32, base *field.Path) field.ErrorList {
	var errs field.ErrorList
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
		if err := cron.Validate(start); err != nil {
			errs = append(errs, field.Invalid(schedPath.Child("startCron"), sched.StartCron, err.Error()))
		}
	}
	if stop != "" {
		if err := cron.Validate(stop); err != nil {
			errs = append(errs, field.Invalid(schedPath.Child("stopCron"), sched.StopCron, err.Error()))
		}
	}
	if tz := strings.TrimSpace(sched.TimeZone); tz != "" {
		if _, err := cron.LoadLocation(tz); err != nil {
			errs = append(errs, field.Invalid(schedPath.Child("timeZone"), sched.TimeZone, err.Error()))
		}
	}
	return errs
}

func validateSecurity(sec *devpilotv1alpha1.DevBoxSecurity, base *field.Path) field.ErrorList {
	if sec == nil {
		return nil
	}
	var errs field.ErrorList
	if sec.RunAsUser != nil && (*sec.RunAsUser < 0 || *sec.RunAsUser > math.MaxInt32) {
		errs = append(errs, field.Invalid(base.Child("runAsUser"), *sec.RunAsUser,
			fmt.Sprintf("security.runAsUser must be between 0 and %d", math.MaxInt32)))
	}
	if sec.RunAsGroup != nil && (*sec.RunAsGroup < 0 || *sec.RunAsGroup > math.MaxInt32) {
		errs = append(errs, field.Invalid(base.Child("runAsGroup"), *sec.RunAsGroup,
			fmt.Sprintf("security.runAsGroup must be between 0 and %d", math.MaxInt32)))
	}
	if sec.FSGroup != nil && (*sec.FSGroup < 0 || *sec.FSGroup > math.MaxInt32) {
		errs = append(errs, field.Invalid(base.Child("fsGroup"), *sec.FSGroup,
			fmt.Sprintf("security.fsGroup must be between 0 and %d", math.MaxInt32)))
	}
	if len(sec.SupplementalGroups) > maxSupplementalGrps {
		errs = append(errs, field.TooMany(base.Child("supplementalGroups"), len(sec.SupplementalGroups), maxSupplementalGrps))
	}
	for i, gid := range sec.SupplementalGroups {
		if gid < 0 || gid > math.MaxInt32 {
			errs = append(errs, field.Invalid(base.Child("supplementalGroups").Index(i), gid,
				fmt.Sprintf("security.supplementalGroups entries must be between 0 and %d", math.MaxInt32)))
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
		if err := policy.ValidateProbeHost(p.HTTPGet.Host); err != nil {
			errs = append(errs, field.Forbidden(fldPath.Child("httpGet", "host"), err.Error()))
		}
		if p.HTTPGet.Scheme != "" && p.HTTPGet.Scheme != corev1.URISchemeHTTP && p.HTTPGet.Scheme != corev1.URISchemeHTTPS {
			errs = append(errs, field.NotSupported(fldPath.Child("httpGet", "scheme"), p.HTTPGet.Scheme,
				[]string{string(corev1.URISchemeHTTP), string(corev1.URISchemeHTTPS)}))
		}
	case hasTCP:
		errs = append(errs, validateProbePort(p.TCPSocket.Port, fldPath.Child("tcpSocket", "port"))...)
		if err := policy.ValidateProbeHost(p.TCPSocket.Host); err != nil {
			errs = append(errs, field.Forbidden(fldPath.Child("tcpSocket", "host"), err.Error()))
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

// validateImmutableFields rejects changes that would invalidate the data in
// the root disk's upper layer.
func validateImmutableFields(oldObj, newObj *devpilotv1alpha1.DevBox) field.ErrorList {
	var errs field.ErrorList

	// status.activeImageDigest means upper/ was populated from that base image.
	// The overlay stores absolute library paths and hardlinks, so mounting it
	// over a different base silently corrupts the devbox. The operator's own
	// rebase is the exception: the new image is the digest the commit published
	// and devbox-init clears upper/ before it runs, so the move is safe.
	rebase := oldObj.Status.PendingRebaseImage != "" && newObj.Spec.Image == oldObj.Status.PendingRebaseImage
	backfillImage := oldObj.Spec.Image == "" && oldObj.Status.ActiveImage != "" && newObj.Spec.Image == oldObj.Status.ActiveImage
	if oldObj.Status.ActiveImageDigest != "" && oldObj.Spec.Image != newObj.Spec.Image && !rebase && !backfillImage {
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
	errs = append(errs, validateImmutableDockerDisk(oldObj, newObj, nil)...)
	return errs
}

func validateImmutableFieldsWithTemplate(
	oldObj, newObj *devpilotv1alpha1.DevBox, newTpl *devpilotv1alpha1.DevBoxTemplate,
) field.ErrorList {
	errs := validateImmutableFields(oldObj, newObj)
	if len(errs) > 0 {
		return errs
	}
	return validateImmutableDockerDiskTemplateDetach(oldObj, newObj, newTpl)
}

func validateImmutableDockerDiskTemplateDetach(
	oldObj, newObj *devpilotv1alpha1.DevBox, newTpl *devpilotv1alpha1.DevBoxTemplate,
) field.ErrorList {
	hasDockerDisk := oldObj.Status.DockerDiskPVC != "" ||
		(oldObj.Status.DockerDisk != nil && oldObj.Status.DockerDisk.StorageClassName != "")
	if !hasDockerDisk || (oldObj.Spec.Docker != nil && oldObj.Spec.Docker.DataDisk != nil) {
		return nil
	}
	if newObj.Spec.Docker != nil && newObj.Spec.Docker.DataDisk != nil {
		return nil
	}
	// Docker disk originally came from a DevBoxTemplate; ensure the updated
	// DevBox still retains persistent Docker via template defaults.
	hasNewTemplateRef := newObj.Spec.TemplateRef != nil && strings.TrimSpace(newObj.Spec.TemplateRef.Name) != ""
	if !hasNewTemplateRef {
		return field.ErrorList{field.Forbidden(field.NewPath("spec", "docker", "dataDisk"),
			"docker.dataDisk cannot be removed while a Docker disk exists; stop the DevBox and run ResetRootDisk first")}
	}
	if newTpl != nil {
		tplPersistent := newTpl.Spec.Defaults.Docker != nil &&
			newTpl.Spec.Defaults.Docker.Enabled &&
			newTpl.Spec.Defaults.Docker.DataDisk != nil
		if !tplPersistent {
			return field.ErrorList{field.Forbidden(field.NewPath("spec", "docker", "dataDisk"),
				"docker.dataDisk cannot be removed while a Docker disk exists; stop the DevBox and run ResetRootDisk first")}
		}
	}
	return nil
}

func validateImmutableDockerDisk(
	oldObj, newObj *devpilotv1alpha1.DevBox, _ *devpilotv1alpha1.DevBoxTemplate,
) field.ErrorList {
	var errs field.ErrorList
	hasDockerDisk := oldObj.Status.DockerDiskPVC != "" ||
		(oldObj.Status.DockerDisk != nil && oldObj.Status.DockerDisk.StorageClassName != "")

	if hasDockerDisk && newObj.Spec.Docker != nil && !newObj.Spec.Docker.Enabled {
		errs = append(errs, field.Forbidden(field.NewPath("spec", "docker", "enabled"),
			"docker cannot be disabled while a Docker disk exists; stop the DevBox and run ResetRootDisk first"))
	}

	oldHasDataDisk := oldObj.Spec.Docker != nil && oldObj.Spec.Docker.DataDisk != nil
	newHasDataDisk := newObj.Spec.Docker != nil && newObj.Spec.Docker.DataDisk != nil

	if !oldHasDataDisk {
		if hasDockerDisk && newHasDataDisk {
			newSC := newObj.Spec.Docker.DataDisk.StorageClassName
			boundSC := ""
			if oldObj.Status.DockerDisk != nil {
				boundSC = oldObj.Status.DockerDisk.StorageClassName
			}
			if newSC != "" && newSC != boundSC {
				errs = append(errs, field.Forbidden(field.NewPath("spec", "docker", "dataDisk", "storageClassName"),
					dockerStorageClassImmutableMsg))
			}
		}
		return errs
	}

	if !newHasDataDisk {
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
				dockerStorageClassImmutableMsg))
		}
	}
	return errs
}
