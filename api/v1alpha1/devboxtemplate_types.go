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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DevBoxTemplateRef references a cluster-scoped DevBoxTemplate whose defaults
// populate omitted fields on a DevBox.
type DevBoxTemplateRef struct {
	// name is the metadata.name of the cluster-scoped DevBoxTemplate.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// DevBoxTemplateDefaults holds reusable default DevBoxSpec fields applied to
// DevBoxes that reference this DevBoxTemplate. Explicit fields on a DevBox spec
// always override template defaults.
// +kubebuilder:validation:XValidation:rule="!has(self.startupProbe) || !has(self.startupProbe.successThreshold) || self.startupProbe.successThreshold == 1",message="startupProbe.successThreshold must be 1"
type DevBoxTemplateDefaults struct {
	// image is the default base image reference.
	// +optional
	Image string `json:"image,omitempty"`

	// imagePullSecrets are default pull secrets in the DevBox namespace.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="size(self) <= 16 && self.all(s, has(s.name) && size(s.name) > 0)",message="defaults.imagePullSecrets entries must have a non-empty name and at most 16 entries"
	// +kubebuilder:validation:XValidation:rule="self.all(s, !has(s.name) || (!s.name.endsWith('-hostkey') && !s.name.endsWith('-registry') && !s.name.endsWith('-auth')))",message="defaults.imagePullSecrets must not reference managed DevBox hostkey, registry, or auth Secrets"
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// command overrides the default image ENTRYPOINT/CMD.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	Command []string `json:"command,omitempty"`

	// args overrides the default image CMD (or supplies arguments to command).
	// +optional
	// +kubebuilder:validation:MaxItems=128
	Args []string `json:"args,omitempty"`

	// workingDir sets the default working directory inside the container.
	// Must be a clean normalized absolute path when set.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="size(self) == 0 || self == '/' || (self.startsWith('/') && !self.endsWith('/') && !self.contains('//') && !self.split('/').exists(seg, seg == '.' || seg == '..'))",message="workingDir must be a clean normalized absolute path"
	WorkingDir string `json:"workingDir,omitempty"`

	// env is appended to the container environment. DEVBOX_*, NVIDIA_*,
	// dynamic loader override variables (LD_PRELOAD, LD_AUDIT, LD_LIBRARY_PATH),
	// and secretKeyRef references to managed DevBox Secrets (*-hostkey, *-registry)
	// are forbidden.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:XValidation:rule="self.all(e, !e.name.startsWith('DEVBOX_') && !e.name.startsWith('NVIDIA_') && !(e.name in ['LD_PRELOAD', 'LD_AUDIT', 'LD_LIBRARY_PATH', 'LD_ORIGIN_PATH', 'LD_DEBUG_OUTPUT', 'LD_PROFILE', 'LD_PROFILE_OUTPUT', 'GLIBC_TUNABLES', 'GCONV_PATH', 'HOSTALIASES', 'NLSPATH']))",message="defaults.env must not override reserved DEVBOX_*, NVIDIA_*, or dynamic loader variables"
	// +kubebuilder:validation:XValidation:rule="self.all(e, !has(e.valueFrom) || !has(e.valueFrom.secretKeyRef) || !has(e.valueFrom.secretKeyRef.name) || (!e.valueFrom.secretKeyRef.name.endsWith('-hostkey') && !e.valueFrom.secretKeyRef.name.endsWith('-registry') && !e.valueFrom.secretKeyRef.name.endsWith('-auth')))",message="defaults.env valueFrom.secretKeyRef must not reference managed DevBox hostkey, registry, or auth Secrets"
	Env []corev1.EnvVar `json:"env,omitempty"`

	// envFrom loads environment variables from ConfigMaps or Secrets in the
	// DevBox namespace. Managed DevBox Secrets (*-hostkey, *-registry) and
	// reserved operator/loader prefixes (DEVBOX_*, NVIDIA_*, LD_*) are forbidden.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(e, !has(e.secretRef) || !has(e.secretRef.name) || (!e.secretRef.name.endsWith('-hostkey') && !e.secretRef.name.endsWith('-registry') && !e.secretRef.name.endsWith('-auth')))",message="defaults.envFrom must not reference managed DevBox hostkey, registry, or auth Secrets"
	// +kubebuilder:validation:XValidation:rule="self.all(e, (has(e.configMapRef) ? 1 : 0) + (has(e.secretRef) ? 1 : 0) == 1)",message="defaults.envFrom entries must specify exactly one of configMapRef or secretRef"
	// +kubebuilder:validation:XValidation:rule="self.all(e, (!has(e.configMapRef) || (has(e.configMapRef.name) && size(e.configMapRef.name) > 0)) && (!has(e.secretRef) || (has(e.secretRef.name) && size(e.secretRef.name) > 0)))",message="defaults.envFrom configMapRef.name or secretRef.name must be non-empty"
	// +kubebuilder:validation:XValidation:rule="self.all(e, !has(e.prefix) || (!e.prefix.startsWith('DEVBOX_') && !e.prefix.startsWith('NVIDIA_') && !e.prefix.startsWith('LD_')))",message="defaults.envFrom prefix must not start with reserved DEVBOX_, NVIDIA_, or LD_ prefixes"
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`

	// resources follows the standard Pod container ResourceRequirements schema.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// shmSizePercent sizes the memory-backed /dev/shm as a percentage (1-100)
	// of the main container's memory limit.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	ShmSizePercent *int32 `json:"shmSizePercent,omitempty"`

	// rootDisk configures default persistent overlay root disk settings.
	// +optional
	RootDisk *RootDiskSpec `json:"rootDisk,omitempty"`

	// volumes are default extra data mounts; they are never captured by a commit.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:XValidation:rule="self.all(v, self.filter(w, w.mountPath == v.mountPath).size() == 1)",message="volumes[].mountPath must be unique"
	Volumes []DevBoxVolume `json:"volumes,omitempty"`

	// access configures default SSH and custom port settings.
	// +optional
	Access *DevBoxAccess `json:"access,omitempty"`

	// docker configures default optional in-container Docker support.
	// +optional
	Docker *DockerSpec `json:"docker,omitempty"`

	// lifecycle configures default lifecycle automation and FinOps guardrails.
	// +optional
	Lifecycle *DevBoxLifecycle `json:"lifecycle,omitempty"`

	// nodeSelector is merged into the pod scheduling requirements.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// tolerations are passed through to the pod. Wildcard Exists tolerations
	// and control-plane node tolerations are forbidden.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:XValidation:rule="self.all(t, has(t.key) && size(t.key) > 0 && !(t.key in ['node-role.kubernetes.io/control-plane', 'node-role.kubernetes.io/master']))",message="defaults.tolerations must have a non-empty key and must not tolerate control-plane nodes"
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// scheduling configures default image locality, custom affinity, and pre-pulling.
	// +optional
	Scheduling *DevBoxScheduling `json:"scheduling,omitempty"`

	// security configures default non-root user and group identities.
	// +optional
	Security *DevBoxSecurity `json:"security,omitempty"`

	// kubernetesAccess configures default opt-in in-cluster Kubernetes API access.
	// +optional
	KubernetesAccess *DevBoxKubernetesAccess `json:"kubernetesAccess,omitempty"`

	// readinessProbe configures the default readiness probe for the main container.
	// +optional
	ReadinessProbe *DevBoxProbe `json:"readinessProbe,omitempty"`

	// startupProbe configures the default startup probe for the main container.
	// +optional
	StartupProbe *DevBoxProbe `json:"startupProbe,omitempty"`
}

// DevBoxTemplateSpec defines the desired state of DevBoxTemplate.
type DevBoxTemplateSpec struct {
	// displayName is a human-readable template title shown in consoles and CLIs.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	DisplayName string `json:"displayName,omitempty"`

	// description summarizes the intended workload, pre-installed toolchain, or usage notes.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Description string `json:"description,omitempty"`

	// defaults holds the DevBox spec fields inherited by DevBoxes referencing this template.
	// +optional
	Defaults DevBoxTemplateDefaults `json:"defaults,omitempty"`
}

// DevBoxTemplate is the Schema for the devboxtemplates API.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=dboxtpl
// +kubebuilder:printcolumn:name="DisplayName",type=string,JSONPath=`.spec.displayName`
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.defaults.image`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type DevBoxTemplate struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of DevBoxTemplate
	// +required
	Spec DevBoxTemplateSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// DevBoxTemplateList contains a list of DevBoxTemplate.
type DevBoxTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []DevBoxTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &DevBoxTemplate{}, &DevBoxTemplateList{})
		return nil
	})
}
