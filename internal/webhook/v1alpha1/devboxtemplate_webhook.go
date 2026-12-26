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
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/policy"
)

// nolint:unused
// devboxtemplatelog is for logging DevBoxTemplate webhook activity.
var devboxtemplatelog = logf.Log.WithName("devboxtemplate-resource")

var devBoxTemplateGroupKind = schema.GroupKind{
	Group: devpilotv1alpha1.GroupVersion.Group,
	Kind:  "DevBoxTemplate",
}

// SetupDevBoxTemplateWebhookWithManager registers the validating webhook for
// DevBoxTemplate in the manager with operator-configured admission policies.
func SetupDevBoxTemplateWebhookWithManager(mgr ctrl.Manager, opts WebhookOptions) error {
	return ctrl.NewWebhookManagedBy(mgr, &devpilotv1alpha1.DevBoxTemplate{}).
		WithValidator(&DevBoxTemplateCustomValidator{
			AllowedImageRegistries:           opts.AllowedImageRegistries,
			MaxIdleShutdownMinutes:           opts.MaxIdleShutdownMinutes,
			RegistrySecret:                   opts.RegistrySecret,
			CommitPullSecret:                 opts.CommitPullSecret,
			EnableKubernetesAccess:           opts.EnableKubernetesAccess,
			AllowedKubernetesServiceAccounts: opts.AllowedKubernetesServiceAccounts,
		}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-devbox-scclabs-dev-v1alpha1-devboxtemplate,mutating=false,failurePolicy=fail,sideEffects=None,groups=devbox.scclabs.dev,resources=devboxtemplates,verbs=create;update,versions=v1alpha1,name=vdevboxtemplate-v1alpha1.kb.io,admissionReviewVersions=v1

// DevBoxTemplateCustomValidator enforces admission policies on cluster-scoped
// DevBoxTemplate defaults so invalid images, schedules, mount paths, probes, or
// SSH keys are rejected when the template is created or updated.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type DevBoxTemplateCustomValidator struct {
	// AllowedImageRegistries restricts spec.defaults.image to matching registry
	// hosts or repository prefixes. Empty permits any registry.
	AllowedImageRegistries []string
	// MaxIdleShutdownMinutes caps spec.defaults.lifecycle.idleShutdownMinutes.
	// Zero disables the cap.
	MaxIdleShutdownMinutes int32
	// RegistrySecret is the configured operator registry Secret name blocked
	// from template secret references.
	RegistrySecret string
	// CommitPullSecret is the configured operator commit pull Secret name
	// blocked from template secret references.
	CommitPullSecret string
	// EnableKubernetesAccess permits spec.defaults.kubernetesAccess when true.
	EnableKubernetesAccess bool
	// AllowedKubernetesServiceAccounts restricts spec.defaults.kubernetesAccess.serviceAccountName
	// when non-empty.
	AllowedKubernetesServiceAccounts []string
}

var _ admission.Validator[*devpilotv1alpha1.DevBoxTemplate] = &DevBoxTemplateCustomValidator{}

// ValidateCreate implements admission.Validator so a webhook will be registered for the type DevBoxTemplate.
func (v *DevBoxTemplateCustomValidator) ValidateCreate(_ context.Context, obj *devpilotv1alpha1.DevBoxTemplate) (admission.Warnings, error) {
	devboxtemplatelog.V(1).Info("Validating DevBoxTemplate on creation", "name", obj.GetName())
	if errs := v.validateDefaults(&obj.Spec.Defaults); len(errs) > 0 {
		return nil, apierrors.NewInvalid(devBoxTemplateGroupKind, obj.GetName(), errs)
	}
	return nil, nil
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type DevBoxTemplate.
func (v *DevBoxTemplateCustomValidator) ValidateUpdate(_ context.Context, _, newObj *devpilotv1alpha1.DevBoxTemplate) (admission.Warnings, error) {
	devboxtemplatelog.V(1).Info("Validating DevBoxTemplate on update", "name", newObj.GetName())
	if errs := v.validateDefaults(&newObj.Spec.Defaults); len(errs) > 0 {
		return nil, apierrors.NewInvalid(devBoxTemplateGroupKind, newObj.GetName(), errs)
	}
	return nil, nil
}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type DevBoxTemplate.
func (v *DevBoxTemplateCustomValidator) ValidateDelete(_ context.Context, _ *devpilotv1alpha1.DevBoxTemplate) (admission.Warnings, error) {
	return nil, nil
}

func (v *DevBoxTemplateCustomValidator) validateDefaults(d *devpilotv1alpha1.DevBoxTemplateDefaults) field.ErrorList {
	var errs field.ErrorList
	base := field.NewPath("spec", "defaults")

	if d.Image != "" {
		if strings.TrimSpace(d.Image) == "" {
			errs = append(errs, field.Invalid(base.Child("image"), d.Image, "image must not be whitespace-only"))
		} else if err := policy.ValidateImageAllowed(d.Image, v.AllowedImageRegistries); err != nil {
			errs = append(errs, field.Forbidden(base.Child("image"), err.Error()))
		}
	}
	if d.WorkingDir != "" && !policy.IsCleanAbsPath(d.WorkingDir) {
		errs = append(errs, field.Invalid(base.Child("workingDir"), d.WorkingDir,
			"workingDir must be a clean normalized absolute path"))
	}
	if d.RootDisk != nil && d.RootDisk.Size.Sign() < 0 {
		errs = append(errs, field.Invalid(base.Child("rootDisk", "size"),
			d.RootDisk.Size.String(), "rootDisk.size must be greater than zero"))
	}
	if d.Docker != nil && d.Docker.DataDisk != nil && d.Docker.DataDisk.Size.Sign() < 0 {
		errs = append(errs, field.Invalid(base.Child("docker", "dataDisk", "size"),
			d.Docker.DataDisk.Size.String(), "docker.dataDisk.size must be greater than zero"))
	}
	if p := d.ShmSizePercent; p != nil && (*p < 1 || *p > 100) {
		errs = append(errs, field.Invalid(base.Child("shmSizePercent"),
			*p, "shmSizePercent must be between 1 and 100"))
	}
	errs = append(errs, validateImagePullSecrets(d.ImagePullSecrets, base.Child("imagePullSecrets"), v.RegistrySecret, v.CommitPullSecret)...)
	errs = append(errs, validateEnv(d.Env, base.Child("env"), v.RegistrySecret, v.CommitPullSecret)...)
	errs = append(errs, validateEnvFrom(d.EnvFrom, base.Child("envFrom"), v.RegistrySecret, v.CommitPullSecret)...)
	errs = append(errs, validateTolerations(d.Tolerations, base.Child("tolerations"))...)
	errs = append(errs, validateVolumes(d.Volumes, base.Child("volumes"), v.RegistrySecret, v.CommitPullSecret)...)
	if d.Access != nil {
		errs = append(errs, validateAccess(*d.Access, base.Child("access"), v.RegistrySecret, v.CommitPullSecret)...)
	}
	if d.Lifecycle != nil {
		errs = append(errs, validateLifecycle(*d.Lifecycle, v.MaxIdleShutdownMinutes, base.Child("lifecycle"))...)
	}
	errs = append(errs, validateSecurity(d.Security, base.Child("security"))...)
	errs = append(errs, validateProbe(d.ReadinessProbe, base.Child("readinessProbe"), false)...)
	errs = append(errs, validateProbe(d.StartupProbe, base.Child("startupProbe"), true)...)
	errs = append(errs, validateKubernetesAccessSpec(d.KubernetesAccess, v.EnableKubernetesAccess, v.AllowedKubernetesServiceAccounts, base.Child("kubernetesAccess"))...)
	return errs
}
