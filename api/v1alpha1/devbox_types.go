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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DesiredState is the user-controlled power state of a DevBox.
// +kubebuilder:validation:Enum=Running;Stopped
type DesiredState string

const (
	DesiredStateRunning DesiredState = "Running"
	DesiredStateStopped DesiredState = "Stopped"
)

// DevBoxPhase is the high level lifecycle phase.
// +kubebuilder:validation:Enum=Pending;Starting;Running;Stopping;Stopped;Failed
type DevBoxPhase string

const (
	PhasePending  DevBoxPhase = "Pending"
	PhaseStarting DevBoxPhase = "Starting"
	PhaseRunning  DevBoxPhase = "Running"
	PhaseStopping DevBoxPhase = "Stopping"
	PhaseStopped  DevBoxPhase = "Stopped"
	PhaseFailed   DevBoxPhase = "Failed"
)

// StopReason explains why a DevBox entered Stopped.
// +kubebuilder:validation:Enum=UserStopped;IdleTimeout;Preempted;MaxRunDuration;Scheduled
type StopReason string

const (
	StopReasonNone           StopReason = ""
	StopReasonUserStopped    StopReason = "UserStopped"
	StopReasonIdleTimeout    StopReason = "IdleTimeout"
	StopReasonPreempted      StopReason = "Preempted"
	StopReasonMaxRunDuration StopReason = "MaxRunDuration"
	StopReasonScheduled      StopReason = "Scheduled"
)

// StartingStep reports granular progress while phase is Starting.
// +kubebuilder:validation:Enum=AllocatingResources;MountingStorage;PrepullingImage;PullingImage;StartingContainers
type StartingStep string

const (
	StartingStepNone                StartingStep = ""
	StartingStepAllocatingResources StartingStep = "AllocatingResources"
	StartingStepMountingStorage     StartingStep = "MountingStorage"
	StartingStepPrepullingImage     StartingStep = "PrepullingImage"
	StartingStepPullingImage        StartingStep = "PullingImage"
	StartingStepStartingContainers  StartingStep = "StartingContainers"
)

// ImageCacheState classifies how the DevBox obtains its base image on start.
// +kubebuilder:validation:Enum=CacheHit;P2PPulling;Prepulling;ColdPulling
type ImageCacheState string

const (
	ImageCacheStateNone        ImageCacheState = ""
	ImageCacheStateCacheHit    ImageCacheState = "CacheHit"
	ImageCacheStateP2PPulling  ImageCacheState = "P2PPulling"
	ImageCacheStatePrepulling  ImageCacheState = "Prepulling"
	ImageCacheStateColdPulling ImageCacheState = "ColdPulling"
)

// PrepullPolicy controls GPU-free two-phase image pre-pulling.
// +kubebuilder:validation:Enum=Auto;Always;Never
type PrepullPolicy string

const (
	PrepullPolicyAuto   PrepullPolicy = "Auto"
	PrepullPolicyAlways PrepullPolicy = "Always"
	PrepullPolicyNever  PrepullPolicy = "Never"
)

// SegmentEndReason closes a metering usage segment.
// +kubebuilder:validation:Enum=UserStopped;IdleTimeout;Preempted;MaxRunDuration;Scheduled;NodeFailure;Released
type SegmentEndReason string

const (
	EndReasonUserStopped    SegmentEndReason = "UserStopped"
	EndReasonIdleTimeout    SegmentEndReason = "IdleTimeout"
	EndReasonPreempted      SegmentEndReason = "Preempted"
	EndReasonMaxRunDuration SegmentEndReason = "MaxRunDuration"
	EndReasonScheduled      SegmentEndReason = "Scheduled"
	EndReasonNodeFailure    SegmentEndReason = "NodeFailure"
	EndReasonReleased       SegmentEndReason = "Released"
)

// DevBoxSpec defines the desired state of DevBox.
// +kubebuilder:validation:XValidation:rule="(has(self.templateRef) && size(self.templateRef.name) > 0) || (has(self.image) && size(self.image) > 0)",message="either spec.image or spec.templateRef.name must be set"
// +kubebuilder:validation:XValidation:rule="(has(self.templateRef) && size(self.templateRef.name) > 0) || !has(self.rootDisk) || !has(self.rootDisk.size) || quantity(self.rootDisk.size).compareTo(quantity('0')) > 0",message="rootDisk.size must be greater than zero when spec.templateRef is not set"
// +kubebuilder:validation:XValidation:rule="(has(self.templateRef) && size(self.templateRef.name) > 0) || !has(self.docker) || !has(self.docker.enabled) || !self.docker.enabled || !has(self.docker.dataDisk) || !has(self.docker.dataDisk.size) || quantity(self.docker.dataDisk.size).compareTo(quantity('0')) > 0",message="docker.dataDisk.size must be greater than zero when docker is enabled and spec.templateRef is not set"
// +kubebuilder:validation:XValidation:rule="!has(self.startupProbe) || !has(self.startupProbe.successThreshold) || self.startupProbe.successThreshold == 1",message="startupProbe.successThreshold must be 1"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.rootDisk) || !has(oldSelf.rootDisk.size) || !has(self.rootDisk) || !has(self.rootDisk.size) || quantity(self.rootDisk.size).compareTo(quantity(oldSelf.rootDisk.size)) >= 0",message="rootDisk.size may only grow"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.docker) || !has(oldSelf.docker.dataDisk) || !has(oldSelf.docker.dataDisk.size) || !has(self.docker) || !has(self.docker.dataDisk) || !has(self.docker.dataDisk.size) || quantity(self.docker.dataDisk.size).compareTo(quantity(oldSelf.docker.dataDisk.size)) >= 0",message="docker.dataDisk.size may only grow"
type DevBoxSpec struct {
	// displayName is a human readable name shown in consoles.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	DisplayName string `json:"displayName,omitempty"`

	// templateRef optionally references a cluster-scoped DevBoxTemplate whose
	// defaults fill omitted fields on this DevBox.
	// +optional
	TemplateRef *DevBoxTemplateRef `json:"templateRef,omitempty"`

	// desiredState is the requested power state. Idle timeout, schedule/max-run
	// limits, and preemption also transition desiredState to Stopped under a
	// dedicated fieldManager so spec and status stay consistent; real failures
	// keep desiredState Running.
	// +optional
	// +kubebuilder:default=Running
	DesiredState DesiredState `json:"desiredState,omitempty"`

	// image is the base image. The resolved immutable digest is pinned on first
	// start into status.activeImageDigest. Optional when templateRef is set and
	// the referenced DevBoxTemplate provides defaults.image.
	// +optional
	Image string `json:"image,omitempty"`

	// imagePullSecrets references pull secrets in the same namespace used to
	// resolve and pull a private base image.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="size(self) <= 16 && self.all(s, has(s.name) && size(s.name) > 0)",message="spec.imagePullSecrets entries must have a non-empty name and at most 16 entries"
	// +kubebuilder:validation:XValidation:rule="self.all(s, !has(s.name) || (!s.name.endsWith('-hostkey') && !s.name.endsWith('-registry') && !s.name.endsWith('-auth')))",message="spec.imagePullSecrets must not reference managed DevBox hostkey, registry, or auth Secrets"
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// command overrides the image ENTRYPOINT/CMD. Empty inherits them; when the
	// image has no long running command the container falls back to sleep infinity.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	Command []string `json:"command,omitempty"`

	// args overrides the image CMD (or supplies arguments to command when set),
	// matching standard Kubernetes Container.args semantics.
	// +optional
	// +kubebuilder:validation:MaxItems=128
	Args []string `json:"args,omitempty"`

	// workingDir sets the initial working directory for the main container process
	// and interactive SSH sessions. Must be a clean normalized absolute path when set.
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
	// +kubebuilder:validation:XValidation:rule="self.all(e, !e.name.startsWith('DEVBOX_') && !e.name.startsWith('NVIDIA_') && !(e.name in ['LD_PRELOAD', 'LD_AUDIT', 'LD_LIBRARY_PATH', 'LD_ORIGIN_PATH', 'LD_DEBUG_OUTPUT', 'LD_PROFILE', 'LD_PROFILE_OUTPUT', 'GLIBC_TUNABLES', 'GCONV_PATH', 'HOSTALIASES', 'NLSPATH']))",message="spec.env must not override reserved DEVBOX_*, NVIDIA_*, or dynamic loader variables"
	// +kubebuilder:validation:XValidation:rule="self.all(e, !has(e.valueFrom) || !has(e.valueFrom.secretKeyRef) || !has(e.valueFrom.secretKeyRef.name) || (!e.valueFrom.secretKeyRef.name.endsWith('-hostkey') && !e.valueFrom.secretKeyRef.name.endsWith('-registry') && !e.valueFrom.secretKeyRef.name.endsWith('-auth')))",message="spec.env valueFrom.secretKeyRef must not reference managed DevBox hostkey, registry, or auth Secrets"
	Env []corev1.EnvVar `json:"env,omitempty"`

	// envFrom loads environment variables from ConfigMaps or Secrets in the same
	// namespace. Managed DevBox Secrets (*-hostkey, *-registry) and reserved
	// operator/loader prefixes (DEVBOX_*, NVIDIA_*, LD_*) are forbidden.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(e, !has(e.secretRef) || !has(e.secretRef.name) || (!e.secretRef.name.endsWith('-hostkey') && !e.secretRef.name.endsWith('-registry') && !e.secretRef.name.endsWith('-auth')))",message="spec.envFrom must not reference managed DevBox hostkey, registry, or auth Secrets"
	// +kubebuilder:validation:XValidation:rule="self.all(e, (has(e.configMapRef) ? 1 : 0) + (has(e.secretRef) ? 1 : 0) == 1)",message="spec.envFrom entries must specify exactly one of configMapRef or secretRef"
	// +kubebuilder:validation:XValidation:rule="self.all(e, (!has(e.configMapRef) || (has(e.configMapRef.name) && size(e.configMapRef.name) > 0)) && (!has(e.secretRef) || (has(e.secretRef.name) && size(e.secretRef.name) > 0)))",message="spec.envFrom configMapRef.name or secretRef.name must be non-empty"
	// +kubebuilder:validation:XValidation:rule="self.all(e, !has(e.prefix) || (!e.prefix.startsWith('DEVBOX_') && !e.prefix.startsWith('NVIDIA_') && !e.prefix.startsWith('LD_')))",message="spec.envFrom prefix must not start with reserved DEVBOX_, NVIDIA_, or LD_ prefixes"
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`

	// resources follows the standard Pod container ResourceRequirements schema.
	// Setting limits alone is sufficient: the operator mirrors limits to
	// requests when requests is omitted to preserve Guaranteed QoS. Leave empty
	// when a Pod-level mutating webhook (e.g. workspace.scclabs.dev/instance-type)
	// injects resources at admission time.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// shmSizePercent sizes the memory-backed /dev/shm as a percentage (1-100)
	// of the main container's memory limit; it defaults to 50. Raise it for
	// PyTorch DataLoader, NCCL or Ray object store workloads. tmpfs pages count
	// against the container memory limit, so the percentage is a ceiling on
	// how much of that limit shared memory may take, never extra memory.
	// When resources.limits.memory is set the operator writes the resulting
	// emptyDir sizeLimit; when a Pod-level webhook injects the memory limit
	// (workspace.scclabs.dev/instance-type), overlay-nri applies the same
	// percentage to the container's memory limit before start.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	ShmSizePercent *int32 `json:"shmSizePercent,omitempty"`

	// zone optionally constrains scheduling to a site/zone label value.
	// +optional
	Zone string `json:"zone,omitempty"`

	// rootDisk configures the persistent overlay upperdir block volume.
	// Defaults to 100Gi when omitted and no DevBoxTemplate overrides it.
	// +optional
	RootDisk RootDiskSpec `json:"rootDisk,omitempty"`

	// volumes are extra shared data mounts; they are never captured by a commit.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:XValidation:rule="self.all(v, self.filter(w, w.mountPath == v.mountPath).size() == 1)",message="volumes[].mountPath must be unique"
	Volumes []DevBoxVolume `json:"volumes,omitempty"`

	// access configures SSH and custom web ports.
	// +optional
	Access DevBoxAccess `json:"access,omitempty"`

	// docker configures optional in-container Docker support backed by the
	// host-side docker-nri daemon.
	// +optional
	Docker *DockerSpec `json:"docker,omitempty"`

	// lifecycle configures idle shutdown and runtime limits.
	// +optional
	Lifecycle DevBoxLifecycle `json:"lifecycle,omitempty"`

	// nodeSelector is merged into the pod scheduling requirements.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// tolerations are passed through to the pod. Wildcard Exists tolerations
	// and control-plane node tolerations are forbidden.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:XValidation:rule="self.all(t, has(t.key) && size(t.key) > 0 && !(t.key in ['node-role.kubernetes.io/control-plane', 'node-role.kubernetes.io/master']))",message="spec.tolerations must have a non-empty key and must not tolerate control-plane nodes"
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// scheduling configures sticky node cache affinity, custom pod/node affinity,
	// and GPU-free pre-pulling.
	// +optional
	// +kubebuilder:default={}
	Scheduling DevBoxScheduling `json:"scheduling,omitempty"`

	// security configures optional non-root user and group identities while
	// preserving the zero-privilege RuntimeDefault Seccomp boundary.
	// +optional
	Security *DevBoxSecurity `json:"security,omitempty"`

	// kubernetesAccess optionally mounts a Pod-bound, kubelet-rotated projected
	// ServiceAccount token (never automountServiceAccountToken) for in-namespace
	// Kubernetes API access. Disabled by default and gated by operator policy
	// (--enable-kubernetes-access, allowlist, and/or required ServiceAccount label).
	// +optional
	KubernetesAccess *DevBoxKubernetesAccess `json:"kubernetesAccess,omitempty"`

	// readinessProbe configures an optional readiness probe on the main container.
	// +optional
	ReadinessProbe *DevBoxProbe `json:"readinessProbe,omitempty"`

	// startupProbe configures an optional startup probe on the main container.
	// +optional
	StartupProbe *DevBoxProbe `json:"startupProbe,omitempty"`
}

// DevBoxScheduling configures image locality, custom affinity, and pre-pull scheduling hints.
type DevBoxScheduling struct {
	// stickyNodeAffinity prefers scheduling the DevBox back onto status.lastNodeName
	// so the node's local containerd layer cache is reused. Defaults to true.
	// +optional
	StickyNodeAffinity *bool `json:"stickyNodeAffinity,omitempty"`

	// prepull controls GPU-free two-phase pre-pulling before claiming GPUs.
	// Auto enables it when spec.resources requests GPUs, no eligible node
	// caches the image, and the image size meets the operator threshold.
	// Always forces pre-pull on such GPU DevBoxes when not cached; Never
	// disables it. GPUs injected at admission by an instance-type webhook are
	// not visible in spec.resources, so those DevBoxes are not pre-pulled.
	// Defaults to Auto when omitted and no DevBoxTemplate overrides it.
	// +optional
	Prepull PrepullPolicy `json:"prepull,omitempty"`

	// affinity specifies optional Kubernetes scheduling affinity (such as
	// NodeAffinity In-expressions for multi-GPU-model matching). Any sticky or
	// pre-pulled node preference is merged alongside user-defined terms.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`
}

// DefaultRootDiskSize is the default size for spec.rootDisk.size when omitted.
const DefaultRootDiskSize = "100Gi"

// RootDiskSpec configures the overlay root disk. The root disk persists the
// whole OverlayFS root (including /workspace) and is the only rootdisk mount;
// directories that must outlive a rebase or reset belong on spec.volumes.
// Snapshot class mapping and stop retention policy are configured on the
// operator via Helm values.
//
// Immutability of storageClassName while a root disk claim exists is enforced
// by the validating webhook (which can inspect status.rootDiskPVC so
// ResetRootDisk and default backfill remain possible).
// +kubebuilder:validation:XValidation:rule="!has(self.size) || quantity(self.size).compareTo(quantity('0')) >= 0",message="rootDisk.size must not be negative"
type RootDiskSpec struct {
	// size is the volume size; online expansion is supported, shrinking is not.
	// Defaults to 100Gi when omitted and no DevBoxTemplate overrides it.
	// +optional
	// +kubebuilder:validation:XIntOrString
	Size resource.Quantity `json:"size,omitempty"`

	// storageClassName must be an RWO block storage class such as block-nvme.
	// When omitted, the operator applies its configured default root disk
	// storage class to newly created claims.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// fromSnapshot optionally initializes a newly created root disk PVC from an
	// existing VolumeSnapshot in the same namespace (enabling CoW DevBox cloning).
	// Ignored once the root disk claim already exists.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	FromSnapshot string `json:"fromSnapshot,omitempty"`
}

// DevBoxVolume is an additional mount attached to the devbox.
// +kubebuilder:validation:XValidation:rule="!['devbox-init', 'devbox-state', 'rootdisk', 'docker-data', 'shm', 'ssh-hostkey', 'kube-api-access'].exists(r, r == self.name)",message="volumes[].name uses a reserved operator volume name"
// +kubebuilder:validation:XValidation:rule="(has(self.persistentVolumeClaim) ? 1 : 0) + (has(self.secret) ? 1 : 0) + (has(self.configMap) ? 1 : 0) + (has(self.emptyDir) ? 1 : 0) == 1",message="volumes[] must specify exactly one of persistentVolumeClaim, secret, configMap, or emptyDir"
// +kubebuilder:validation:XValidation:rule="!has(self.persistentVolumeClaim) || (has(self.persistentVolumeClaim.claimName) && self.persistentVolumeClaim.claimName.size() > 0)",message="volumes[].persistentVolumeClaim.claimName is required"
// +kubebuilder:validation:XValidation:rule="!has(self.persistentVolumeClaim) || (!self.persistentVolumeClaim.claimName.endsWith('-rootdisk') && !self.persistentVolumeClaim.claimName.endsWith('-docker'))",message="volumes[].persistentVolumeClaim.claimName must not reference a managed DevBox rootdisk or docker PVC"
// +kubebuilder:validation:XValidation:rule="!has(self.secret) || (has(self.secret.secretName) && self.secret.secretName.size() > 0)",message="volumes[].secret.secretName is required"
// +kubebuilder:validation:XValidation:rule="!has(self.secret) || (!self.secret.secretName.endsWith('-hostkey') && !self.secret.secretName.endsWith('-registry') && !self.secret.secretName.endsWith('-auth'))",message="volumes[].secret.secretName must not reference a managed DevBox hostkey, registry, or auth Secret"
// +kubebuilder:validation:XValidation:rule="!has(self.configMap) || (has(self.configMap.name) && self.configMap.name.size() > 0)",message="volumes[].configMap.name is required"
// +kubebuilder:validation:XValidation:rule="!has(self.emptyDir) || !has(self.emptyDir.medium) || size(self.emptyDir.medium) == 0 || self.emptyDir.medium == 'Memory'",message="volumes[].emptyDir.medium must be empty or Memory (HugePages is forbidden)"
// +kubebuilder:validation:XValidation:rule="!has(self.emptyDir) || !has(self.emptyDir.medium) || self.emptyDir.medium != 'Memory' || (has(self.emptyDir.sizeLimit) && (type(self.emptyDir.sizeLimit) == int ? self.emptyDir.sizeLimit > 0 : (!self.emptyDir.sizeLimit.startsWith('-') && !['0', '+0', '0B', '0k', '0M', '0G', '0T', '0P', '0E', '0Ki', '0Mi', '0Gi', '0Ti', '0Pi', '0Ei', '0m'].exists(z, self.emptyDir.sizeLimit == z))))",message="volumes[].emptyDir.sizeLimit must be positive when medium is Memory"
// +kubebuilder:validation:XValidation:rule="!has(self.emptyDir) || !has(self.emptyDir.sizeLimit) || (type(self.emptyDir.sizeLimit) == int ? self.emptyDir.sizeLimit >= 0 : !self.emptyDir.sizeLimit.startsWith('-'))",message="volumes[].emptyDir.sizeLimit must be non-negative"
// +kubebuilder:validation:XValidation:rule="!has(self.subPath) || size(self.subPath) == 0 || (!self.subPath.startsWith('/') && !self.subPath.endsWith('/') && !self.subPath.contains('//') && !self.subPath.split('/').exists(seg, seg == '.' || seg == '..'))",message="volumes[].subPath must be a clean relative path without leading/trailing '/', '//', '.' or '..'"
// +kubebuilder:validation:XValidation:rule="self.mountPath.startsWith('/') && self.mountPath != '/'",message="volumes[].mountPath must be a non-root absolute path"
// +kubebuilder:validation:XValidation:rule="!self.mountPath.endsWith('/') && !self.mountPath.contains('//') && !self.mountPath.split('/').exists(seg, seg == '.' || seg == '..')",message="volumes[].mountPath must be a clean normalized path without trailing '/', '//', '.' or '..'"
// +kubebuilder:validation:XValidation:rule="!['/mnt/.devbox-rootdisk', '/mnt/.devbox-docker', '/run/devbox', '/run/devbox-ssh', '/run/devbox-docker', '/run/devbox-state', '/dev/shm', '/var/lib/devbox', '/etc/profile.d', '/var/run/secrets/kubernetes.io'].exists(p, self.mountPath == p || self.mountPath.startsWith(p + '/') || p.startsWith(self.mountPath + '/')) && !['/proc', '/sys', '/dev'].exists(s, self.mountPath == s || self.mountPath.startsWith(s + '/'))",message="volumes[].mountPath must not shadow or mount inside operator-owned or kernel pseudo-filesystem paths (/mnt/.devbox-rootdisk, /mnt/.devbox-docker, /run/devbox, /run/devbox-ssh, /run/devbox-docker, /run/devbox-state, /dev/shm, /var/lib/devbox, /etc/profile.d, /var/run/secrets/kubernetes.io, /proc, /sys, /dev)"
type DevBoxVolume struct {
	// name identifies the volume and must follow DNS-1123 label rules.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// persistentVolumeClaim references an existing claim in the same namespace.
	// +optional
	PersistentVolumeClaim *corev1.PersistentVolumeClaimVolumeSource `json:"persistentVolumeClaim,omitempty"`

	// secret references an existing Secret in the same namespace mounted read-only
	// on memory-backed tmpfs (never persisted in the root disk upper layer or captured
	// by DevBoxCommit). Managed DevBox Secrets (*-hostkey, *-registry, managed-by=devbox)
	// are forbidden.
	// +optional
	Secret *corev1.SecretVolumeSource `json:"secret,omitempty"`

	// configMap references an existing ConfigMap in the same namespace mounted
	// read-only (never persisted in the root disk upper layer or captured by DevBoxCommit).
	// +optional
	ConfigMap *corev1.ConfigMapVolumeSource `json:"configMap,omitempty"`

	// emptyDir provisions an ephemeral scratch volume scoped to the Pod lifetime.
	// +optional
	EmptyDir *corev1.EmptyDirVolumeSource `json:"emptyDir,omitempty"`

	// mountPath is where the volume is mounted inside the devbox root. It must
	// be absolute, normalized, and outside the paths the operator owns.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	MountPath string `json:"mountPath"`

	// subPath mounts a single file or subdirectory from the referenced volume
	// instead of its root. Must be a clean relative path without leading '/', '..', or '//'.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	SubPath string `json:"subPath,omitempty"`

	// readOnly mounts the volume read only. Setting either this field or
	// persistentVolumeClaim.readOnly mounts both the volume and mount read-only.
	// Secret and ConfigMap volumes are always mounted read-only.
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`
}

// DevBoxAccess configures the interactive access surface using presence-based
// activation: non-empty ssh.authorizedKeys enables the built-in SSH server
// (port 22) and SSHRoute, and non-empty ports exposes HTTP/gRPC/TCP Service ports
// and routes.
// +kubebuilder:validation:XValidation:rule="!has(self.ssh) || !has(self.ssh.authorizedKeys) || size(self.ssh.authorizedKeys) == 0 || !has(self.ports) || self.ports.all(p, p.port != 22)",message="port 22 is reserved by the built-in SSH server"
type DevBoxAccess struct {
	// ssh configures the in-container SSH server. When authorizedKeys is
	// non-empty, sshd listens on port 22 and is published on the access Service.
	// +optional
	SSH *SSHAccess `json:"ssh,omitempty"`

	// ports exposes extra HTTP/gRPC/TCP ports on the shared access Service. When
	// the operator has a gateway configured, it publishes one HTTPRoute, GRPCRoute,
	// or TCPRoute per port.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(p, p.name != 'ssh')",message="port name ssh is reserved"
	// +kubebuilder:validation:XValidation:rule="self.all(p, self.filter(q, q.port == p.port).size() == 1)",message="port numbers must be unique"
	Ports []DevBoxPort `json:"ports,omitempty"`

	// autoWake allows the operator's wake proxy (when --wake-bind-address is
	// configured) to automatically transition a Stopped DevBox back to Running
	// on incoming traffic.
	// +optional
	AutoWake bool `json:"autoWake,omitempty"`
}

// SSHAccess configures SSH login keys, default login shell, and forwarding policy.
type SSHAccess struct {
	// authorizedKeys is the managed login key set. Providing at least one key
	// enables the built-in SSH server; leaving it empty disables SSH.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	AuthorizedKeys []string `json:"authorizedKeys,omitempty"`

	// shell overrides the login shell launched by the built-in SSH server
	// (e.g. "/bin/zsh", "/bin/bash"). Must be a clean non-root absolute path when set.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="size(self) == 0 || (self.startsWith('/') && self != '/' && !self.endsWith('/') && !self.contains('//') && !self.split('/').exists(seg, seg == '.' || seg == '..'))",message="ssh.shell must be a clean non-root absolute path"
	Shell string `json:"shell,omitempty"`

	// allowLocalPortForwarding permits loopback-only SSH local port forwarding
	// (-L / direct-tcpip) on the built-in SSH server and propagates LoopbackOnly
	// local forwarding onto the managed SSHRoute. Defaults to true when omitted
	// so IDE Remote-SSH and localhost tunnels work out of the box; set explicitly
	// to false to disable local port forwarding.
	// +optional
	AllowLocalPortForwarding *bool `json:"allowLocalPortForwarding,omitempty"`

	// allowAgentForwarding permits SSH agent forwarding (auth-agent-req@openssh.com)
	// on the built-in SSH server. Disabled by default.
	// +optional
	AllowAgentForwarding bool `json:"allowAgentForwarding,omitempty"`

	// allowReversePortForwarding permits SSH reverse port forwarding (-R, bound
	// to loopback) on the built-in SSH server. Disabled by default.
	// +optional
	AllowReversePortForwarding bool `json:"allowReversePortForwarding,omitempty"`
}

// LocalPortForwardingEnabled reports whether loopback-only SSH local port
// forwarding (-L / direct-tcpip) is enabled for this SSHAccess configuration.
// It defaults to true when AllowLocalPortForwarding is nil.
func (s *SSHAccess) LocalPortForwardingEnabled() bool {
	return s != nil && (s.AllowLocalPortForwarding == nil || *s.AllowLocalPortForwarding)
}

// DevBoxPortAuth configures optional gateway-level authentication for an
// exposed HTTP/gRPC port. Presence of auth.mode enables gateway private auth
// on the port's HTTPRoute/GRPCRoute via auth.scclabs.dev/* annotations.
type DevBoxPortAuth struct {
	// mode enables gateway-level authentication for this port: Basic or Bearer.
	// +kubebuilder:validation:Enum=Basic;Bearer
	Mode string `json:"mode"`

	// secretRef names an existing Secret in the DevBox namespace containing
	// the port's credentials. When omitted, the controller creates a managed
	// Secret (<devbox>-port-<portName>-auth) with randomly generated credentials.
	// +optional
	SecretRef *corev1.LocalObjectReference `json:"secretRef,omitempty"`

	// stripAuthorization removes the Authorization header after gateway
	// verification before forwarding upstream. Defaults to true for Bearer
	// and false for Basic when omitted.
	// +optional
	StripAuthorization *bool `json:"stripAuthorization,omitempty"`
}

// DevBoxPort is an extra HTTP, gRPC, or TCP port.
// +kubebuilder:validation:XValidation:rule="!has(self.auth) || !has(self.protocol) || self.protocol != 'TCP'",message="access.ports[].auth is only supported for HTTP and GRPC ports"
// +kubebuilder:validation:XValidation:rule="!has(self.auth) || !has(self.auth.secretRef) || (has(self.auth.secretRef.name) && size(self.auth.secretRef.name) > 0 && !self.auth.secretRef.name.endsWith('-hostkey') && !self.auth.secretRef.name.endsWith('-registry') && !self.auth.secretRef.name.endsWith('-auth'))",message="access.ports[].auth.secretRef.name must be non-empty and must not reference managed DevBox hostkey, registry, or auth Secrets"
type DevBoxPort struct {
	// name identifies the exposed port. It becomes the Service port name and the
	// leftmost label of the public host, so it follows the DNS-1123 label rules.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// port is the container port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// protocol is the application/transport protocol; HTTP by default.
	// +optional
	// +kubebuilder:default=HTTP
	// +kubebuilder:validation:Enum=HTTP;GRPC;TCP
	Protocol string `json:"protocol,omitempty"`

	// visibility controls whether the exposed port requires cluster/gateway
	// authentication (Private, default) or is published publicly without auth (Public).
	// +optional
	// +kubebuilder:default=Private
	// +kubebuilder:validation:Enum=Private;Public
	Visibility string `json:"visibility,omitempty"`

	// auth enables optional gateway-level authentication (Basic or Bearer) on
	// HTTP/gRPC ports. Presence of auth enables private gateway authentication
	// via auth.scclabs.dev/* route annotations.
	// +optional
	Auth *DevBoxPortAuth `json:"auth,omitempty"`
}

// DevBoxSchedule configures recurring cron-based start and stop windows.
// +kubebuilder:validation:XValidation:rule="(has(self.startCron) && size(self.startCron) > 0) || (has(self.stopCron) && size(self.stopCron) > 0)",message="schedule must specify at least one of startCron or stopCron"
type DevBoxSchedule struct {
	// startCron is a standard 5-field cron expression (minute hour dom month dow)
	// that transitions spec.desiredState to Running.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	StartCron string `json:"startCron,omitempty"`

	// stopCron is a standard 5-field cron expression (minute hour dom month dow)
	// that transitions spec.desiredState to Stopped with stopReason=Scheduled.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	StopCron string `json:"stopCron,omitempty"`

	// timeZone is an optional IANA time zone name (e.g. "Asia/Shanghai", "UTC").
	// Defaults to UTC when omitted.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	TimeZone string `json:"timeZone,omitempty"`
}

// DevBoxLifecycle configures lifecycle automation, FinOps guardrails, and startup hooks.
type DevBoxLifecycle struct {
	// idleShutdownMinutes shuts the devbox down after this much idle time; 0 disables.
	// +optional
	// +kubebuilder:validation:Minimum=0
	IdleShutdownMinutes int32 `json:"idleShutdownMinutes,omitempty"`

	// maxRunDurationMinutes caps a single continuous running session before
	// automatically stopping the DevBox with stopReason=MaxRunDuration; 0 disables.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MaxRunDurationMinutes int32 `json:"maxRunDurationMinutes,omitempty"`

	// autoStopAt automatically stops the DevBox once this wall-clock timestamp
	// is reached (stopReason=Scheduled).
	// +optional
	AutoStopAt *metav1.Time `json:"autoStopAt,omitempty"`

	// schedule configures recurring cron-based start and stop windows.
	// +optional
	Schedule *DevBoxSchedule `json:"schedule,omitempty"`

	// retentionExempt exempts a stopped DevBox from automatic retention release.
	// +optional
	RetentionExempt bool `json:"retentionExempt,omitempty"`

	// deletionProtection prevents accidental deletion of the DevBox via the
	// validating admission webhook and controller finalizer until cleared.
	// Pointer-typed so a DevBox can explicitly set false to opt out of a
	// DevBoxTemplate's deletionProtection: true.
	// +optional
	DeletionProtection *bool `json:"deletionProtection,omitempty"`

	// postCreateCommand is executed once inside the DevBox rootfs after the
	// persistent root disk is first initialized.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	PostCreateCommand []string `json:"postCreateCommand,omitempty"`

	// postStartCommand is executed on every container start inside the DevBox rootfs.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	PostStartCommand []string `json:"postStartCommand,omitempty"`
}

// IsDeletionProtected reports whether deletionProtection is explicitly enabled.
func (l DevBoxLifecycle) IsDeletionProtected() bool {
	return l.DeletionProtection != nil && *l.DeletionProtection
}

// DevBoxProbe configures an HTTP or TCP readiness/startup probe on the main
// DevBox container. Only HTTPGet and TCPSocket handlers are supported.
// Probe.Host (httpGet.host / tcpSocket.host) must be empty: kubelet defaults
// an empty host to the Pod IP, whereas any non-empty host (including 127.0.0.1
// or localhost) targets the node's own network namespace and is rejected to
// prevent kubelet host-loopback SSRF.
// +kubebuilder:validation:XValidation:rule="(has(self.httpGet) ? 1 : 0) + (has(self.tcpSocket) ? 1 : 0) == 1",message="probe must specify exactly one of httpGet or tcpSocket"
// +kubebuilder:validation:XValidation:rule="(!has(self.httpGet) || !has(self.httpGet.host) || size(self.httpGet.host) == 0) && (!has(self.tcpSocket) || !has(self.tcpSocket.host) || size(self.tcpSocket.host) == 0)",message="probe host must be empty; non-empty host is rejected to prevent kubelet host-loopback SSRF"
type DevBoxProbe struct {
	// httpGet specifies an HTTP GET request to perform.
	// +optional
	HTTPGet *corev1.HTTPGetAction `json:"httpGet,omitempty"`

	// tcpSocket specifies a TCP port to connect to.
	// +optional
	TCPSocket *corev1.TCPSocketAction `json:"tcpSocket,omitempty"`

	// initialDelaySeconds is the number of seconds after container start before probes are initiated.
	// +optional
	// +kubebuilder:validation:Minimum=0
	InitialDelaySeconds int32 `json:"initialDelaySeconds,omitempty"`

	// periodSeconds specifies how often (in seconds) to perform the probe.
	// +optional
	// +kubebuilder:validation:Minimum=1
	PeriodSeconds int32 `json:"periodSeconds,omitempty"`

	// timeoutSeconds is the number of seconds after which the probe times out.
	// +optional
	// +kubebuilder:validation:Minimum=1
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`

	// successThreshold is the minimum consecutive successes for the probe to be considered successful.
	// +optional
	// +kubebuilder:validation:Minimum=1
	SuccessThreshold int32 `json:"successThreshold,omitempty"`

	// failureThreshold is the minimum consecutive failures for the probe to be considered failed.
	// +optional
	// +kubebuilder:validation:Minimum=1
	FailureThreshold int32 `json:"failureThreshold,omitempty"`
}

// DevBoxSecurity configures optional non-root user and group identities for
// the DevBox container and SSH sessions while preserving the zero-privilege
// RuntimeDefault Seccomp and dropped-capabilities boundary.
// +kubebuilder:validation:XValidation:rule="!has(self.runAsUser) || (self.runAsUser >= 0 && self.runAsUser <= 2147483647)",message="security.runAsUser must be between 0 and 2147483647"
// +kubebuilder:validation:XValidation:rule="!has(self.runAsGroup) || (self.runAsGroup >= 0 && self.runAsGroup <= 2147483647)",message="security.runAsGroup must be between 0 and 2147483647"
// +kubebuilder:validation:XValidation:rule="!has(self.fsGroup) || (self.fsGroup >= 0 && self.fsGroup <= 2147483647)",message="security.fsGroup must be between 0 and 2147483647"
// +kubebuilder:validation:XValidation:rule="!has(self.supplementalGroups) || self.supplementalGroups.all(g, g >= 0 && g <= 2147483647)",message="security.supplementalGroups entries must be between 0 and 2147483647"
type DevBoxSecurity struct {
	// runAsUser sets the UID for the user process and SSH login sessions.
	// Omitted runs as UID 0 (root inside the container).
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=2147483647
	RunAsUser *int64 `json:"runAsUser,omitempty"`

	// runAsGroup sets the primary GID for the user process and SSH login sessions.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=2147483647
	RunAsGroup *int64 `json:"runAsGroup,omitempty"`

	// fsGroup sets the Pod-level fsGroup so mounted volumes are writable by this GID.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=2147483647
	FSGroup *int64 `json:"fsGroup,omitempty"`

	// supplementalGroups adds extra GIDs to the Pod SecurityContext.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:Minimum=0
	// +kubebuilder:validation:items:Maximum=2147483647
	SupplementalGroups []int64 `json:"supplementalGroups,omitempty"`
}

// DefaultKubernetesTokenExpirationSeconds is the default TTL (30m) for a
// Pod-bound projected ServiceAccount token mounted via spec.kubernetesAccess.
const DefaultKubernetesTokenExpirationSeconds int64 = 1800

// DevBoxKubernetesAccess configures opt-in in-cluster Kubernetes API access
// backed by a Pod-bound, kubelet-rotated projected ServiceAccount token.
// +kubebuilder:validation:XValidation:rule="self.serviceAccountName != 'default'",message="kubernetesAccess.serviceAccountName must not be 'default'"
type DevBoxKubernetesAccess struct {
	// serviceAccountName names an existing ServiceAccount in the same namespace
	// permitted by operator policy (--allowed-kubernetes-service-accounts and/or
	// --kubernetes-sa-required-label). Must not be "default".
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	ServiceAccountName string `json:"serviceAccountName"`

	// expirationSeconds controls the lifetime of the kubelet-rotated Pod-bound
	// projected token (600-3600 seconds). Defaults to 1800 (30m) when omitted.
	// +optional
	// +kubebuilder:validation:Minimum=600
	// +kubebuilder:validation:Maximum=3600
	ExpirationSeconds *int64 `json:"expirationSeconds,omitempty"`

	// audience optionally binds the projected token to a specific non-default
	// audience (for example a Kubernetes guard proxy). Empty uses the cluster
	// API server's default audience.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Audience string `json:"audience,omitempty"`
}

// EffectiveExpirationSeconds returns the configured token TTL or the 1800s default.
func (k *DevBoxKubernetesAccess) EffectiveExpirationSeconds() int64 {
	if k != nil && k.ExpirationSeconds != nil && *k.ExpirationSeconds >= 600 && *k.ExpirationSeconds <= 3600 {
		return *k.ExpirationSeconds
	}
	return DefaultKubernetesTokenExpirationSeconds
}

// DefaultDockerDiskSize is the default size for spec.docker.dataDisk.size when omitted.
const DefaultDockerDiskSize = "50Gi"

// DockerSpec configures the optional in-container Docker support backed by the
// host-side docker-nri daemon.
type DockerSpec struct {
	// enabled exposes an isolated Docker daemon inside the DevBox with GPU and
	// volume mount support while keeping the Pod baseline-compliant.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// dataDisk provisions a dedicated RWO block PVC (<name>-docker) so Docker
	// images, containers, volumes, and build cache persist across stops and
	// cross-node scheduling. Omit to use fast ephemeral host-cached storage.
	// +optional
	DataDisk *DockerDiskSpec `json:"dataDisk,omitempty"`
}

// DockerDiskSpec configures the optional persistent Docker data block volume.
// +kubebuilder:validation:XValidation:rule="!has(self.size) || quantity(self.size).compareTo(quantity('0')) >= 0",message="docker.dataDisk.size must not be negative"
type DockerDiskSpec struct {
	// size is the volume size; online expansion is supported, shrinking is not.
	// Defaults to 50Gi when omitted and no DevBoxTemplate overrides it.
	// +optional
	// +kubebuilder:validation:XIntOrString
	Size resource.Quantity `json:"size,omitempty"`

	// storageClassName must be an RWO block storage class such as block-nvme.
	// When omitted, the operator inherits the DevBox rootDisk StorageClass.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`
}

// UsageSegment is one running interval recorded for resource metering.
type UsageSegment struct {
	// id is monotonically increasing per DevBox.
	// +kubebuilder:validation:Minimum=1
	ID int64 `json:"id"`

	// nodeName is the node the segment ran on.
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// startTime is when the segment opened.
	StartTime metav1.Time `json:"startTime"`

	// endTime is when the segment closed; empty while running.
	// +optional
	EndTime *metav1.Time `json:"endTime,omitempty"`

	// durationSeconds is the closed duration in seconds.
	// +optional
	DurationSeconds int64 `json:"durationSeconds,omitempty"`

	// endReason closes the segment.
	// +optional
	EndReason SegmentEndReason `json:"endReason,omitempty"`

	// resources snapshots the effective container resource limits (or requests)
	// allocated during this running segment so billing remains accurate across resizes.
	// +optional
	Resources corev1.ResourceList `json:"resources,omitempty"`
}

// DevBoxStatus defines the observed state of DevBox.
type DevBoxStatus struct {
	// observedGeneration is the last spec generation the controller reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// phase is the lifecycle phase.
	// +optional
	Phase DevBoxPhase `json:"phase,omitempty"`

	// stopReason explains why the DevBox is Stopped (UserStopped, IdleTimeout,
	// Preempted, MaxRunDuration, or Scheduled). Cleared once the DevBox starts
	// running again.
	// +optional
	StopReason StopReason `json:"stopReason,omitempty"`

	// startingStep reports granular progress while phase is Starting.
	// +optional
	StartingStep StartingStep `json:"startingStep,omitempty"`

	// message explains the current phase.
	// +optional
	Message string `json:"message,omitempty"`

	// activeImage is the image reference currently in use.
	// +optional
	ActiveImage string `json:"activeImage,omitempty"`

	// activeImageDigest pins the immutable base digest (repo@sha256:...).
	// +optional
	ActiveImageDigest string `json:"activeImageDigest,omitempty"`

	// pendingRebaseImage is applied and upper/ cleared on the next start.
	// +optional
	PendingRebaseImage string `json:"pendingRebaseImage,omitempty"`

	// rootDiskPVC is the generated root disk claim name.
	// +optional
	RootDiskPVC string `json:"rootDiskPVC,omitempty"`

	// rootDisk reports observed details of the bound root disk claim, such as
	// the effective storageClassName applied at creation time.
	// +optional
	RootDisk *RootDiskStatus `json:"rootDisk,omitempty"`

	// dockerDiskPVC is the generated persistent Docker data disk claim name
	// (<name>-docker) when spec.docker.dataDisk is configured.
	// +optional
	DockerDiskPVC string `json:"dockerDiskPVC,omitempty"`

	// dockerDisk reports observed details of the bound persistent Docker data
	// disk claim, such as the effective storageClassName applied at creation time.
	// +optional
	DockerDisk *RootDiskStatus `json:"dockerDisk,omitempty"`

	// rebaseCount counts completed rebases.
	// +optional
	RebaseCount int32 `json:"rebaseCount,omitempty"`

	// podName is the running devbox pod.
	// +optional
	PodName string `json:"podName,omitempty"`

	// nodeName is the node hosting the devbox pod.
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// lastNodeName remembers the last node that ran this devbox so restarts
	// can prefer the node with a warm containerd image cache. It is retained
	// across stops and cleared on root disk reset.
	// +optional
	LastNodeName string `json:"lastNodeName,omitempty"`

	// imageCacheState classifies how the node obtains the base image on start.
	// +optional
	ImageCacheState ImageCacheState `json:"imageCacheState,omitempty"`

	// imageSizeBytes is the sum of compressed layer sizes from the image manifest.
	// +optional
	ImageSizeBytes int64 `json:"imageSizeBytes,omitempty"`

	// prepullPodName is the temporary GPU-free pre-pull pod when two-phase
	// pre-pulling is active.
	// +optional
	PrepullPodName string `json:"prepullPodName,omitempty"`

	// prepulledNode records the node where the current base image was pre-pulled
	// so the GPU pod prefers scheduling onto it.
	// +optional
	PrepulledNode string `json:"prepulledNode,omitempty"`

	// serviceName is the shared cluster-internal Service that fronts the ssh
	// and custom ports. It is stable across stops and pod replacements, so a
	// northbound gateway can bind its routes to it. Empty when no access port
	// is enabled.
	// +optional
	ServiceName string `json:"serviceName,omitempty"`

	// endpoints publishes the northbound access addresses of this DevBox so a
	// platform can watch one resource instead of re-deriving routes. When the
	// operator is configured with an access gateway it owns the routes and is
	// the only writer, deriving each address from a route it applied; without
	// one the field is left to whichever component owns routing. Missing keys
	// mean the address is not published yet.
	// +optional
	Endpoints *DevBoxEndpoints `json:"endpoints,omitempty"`

	// stoppedAt records when the devbox last entered Stopped.
	// +optional
	StoppedAt *metav1.Time `json:"stoppedAt,omitempty"`

	// nonRunningSince is the first instant of the current non-running streak.
	// +optional
	NonRunningSince *metav1.Time `json:"nonRunningSince,omitempty"`

	// scheduledReleaseTime is nonRunningSince + operator retention.daysAfterStop.
	// +optional
	ScheduledReleaseTime *metav1.Time `json:"scheduledReleaseTime,omitempty"`

	// activeSegment holds the currently running metering interval. It is nil
	// whenever the DevBox is not running.
	// +optional
	ActiveSegment *UsageSegment `json:"activeSegment,omitempty"`

	// lastSegmentID is the monotonically increasing sequence number of the
	// most recently opened metering segment, preserved even after closed
	// segments are flushed to an external sink.
	// +optional
	LastSegmentID int64 `json:"lastSegmentID,omitempty"`

	// pendingSegments is a bounded outbox of closed metering segments awaiting
	// acknowledgement from the configured external metering sink. In steady
	// state (or when no external sink is configured) it is empty.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	PendingSegments []UsageSegment `json:"pendingSegments,omitempty"`

	// archivedUsageSeconds is deprecated; closed segment durations are now
	// accumulated directly into totalUsageSeconds. Retained for backward
	// compatibility with legacy status.segments trimming.
	// +optional
	ArchivedUsageSeconds int64 `json:"archivedUsageSeconds,omitempty"`

	// totalUsageSeconds is the strictly monotonic cumulative duration in
	// seconds of all closed running segments over the DevBox lifetime.
	// +optional
	TotalUsageSeconds int64 `json:"totalUsageSeconds,omitempty"`

	// segments is deprecated and retained only during migration when
	// --metering-legacy-segments-max > 0. Prefer activeSegment and the
	// external metering sink (webhook/event) for billing ledgers.
	// +optional
	// +kubebuilder:validation:MaxItems=256
	Segments []UsageSegment `json:"segments,omitempty"`

	// diagnostics reports periodic in-container root disk utilization, OOM kill
	// counters, and GPU activity when --diagnostics-interval is enabled.
	// +optional
	Diagnostics *DevBoxDiagnostics `json:"diagnostics,omitempty"`

	// conditions represent the current state of the DevBox resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// DevBoxDiagnostics reports periodic in-container runtime health telemetry
// sampled from a running DevBox Pod.
type DevBoxDiagnostics struct {
	// rootDiskPercent is the persistent root disk utilization percentage (0-100).
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	RootDiskPercent int32 `json:"rootDiskPercent,omitempty"`

	// rootDiskUsedBytes is the number of bytes currently used on the persistent root disk.
	// +optional
	// +kubebuilder:validation:Minimum=0
	RootDiskUsedBytes int64 `json:"rootDiskUsedBytes,omitempty"`

	// rootDiskTotalBytes is the total capacity of the persistent root disk in bytes.
	// +optional
	// +kubebuilder:validation:Minimum=0
	RootDiskTotalBytes int64 `json:"rootDiskTotalBytes,omitempty"`

	// rootDiskReadOnly reports whether the persistent root disk is currently read-only.
	// +optional
	RootDiskReadOnly bool `json:"rootDiskReadOnly,omitempty"`

	// oomKills is the cumulative cgroup v2 oom_kill count observed for the container.
	// +optional
	// +kubebuilder:validation:Minimum=0
	OOMKills int64 `json:"oomKills,omitempty"`

	// lastOOMAt is the timestamp when an OOM kill was most recently observed.
	// +optional
	LastOOMAt *metav1.Time `json:"lastOOMAt,omitempty"`

	// gpuActive reports whether a GPU or accelerator device was active at sampledAt.
	// +optional
	GPUActive bool `json:"gpuActive,omitempty"`

	// sampledAt is when this diagnostics snapshot was collected.
	// +optional
	SampledAt *metav1.Time `json:"sampledAt,omitempty"`
}

// RootDiskStatus reports observed attributes of the root disk claim.
type RootDiskStatus struct {
	// storageClassName is the storage class actually bound on the root disk PVC.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`
}

// DevBoxEndpoints is the northbound access surface of a DevBox.
type DevBoxEndpoints struct {
	// ssh is the SSH URI for connecting through the cluster SSH gateway,
	// formatted as ssh://<user>@<host>:<port> (omitting :22 on the default port).
	// It is empty when SSH is disabled or no SSH gateway is configured.
	// +optional
	SSH string `json:"ssh,omitempty"`

	// ports maps an access port name to its public URL, for example
	// "web": "https://web-demo-team-a-a1b2c3d4.dev.example.com:7443/".
	// +optional
	Ports map[string]string `json:"ports,omitempty"`
}

// DevBox is the Schema for the devboxes API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=dbox
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=='Ready')].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=='Ready')].reason`
// +kubebuilder:printcolumn:name="SSH",type=string,JSONPath=`.status.endpoints.ssh`
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.spec.desiredState`,priority=1
// +kubebuilder:printcolumn:name="StopReason",type=string,JSONPath=`.status.stopReason`,priority=1
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.nodeName`,priority=1
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.status.activeImage`,priority=1
// +kubebuilder:printcolumn:name="Ports",type=string,JSONPath=`.status.endpoints.ports.*`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="DevBox name must be a valid DNS-1035 label (lowercase alphanumeric or '-', starting with a letter, ending with alphanumeric, at most 63 characters)"
type DevBox struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of DevBox
	// +required
	Spec DevBoxSpec `json:"spec"`

	// status defines the observed state of DevBox
	// +optional
	Status DevBoxStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// DevBoxList contains a list of DevBox
type DevBoxList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []DevBox `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &DevBox{}, &DevBoxList{})
		return nil
	})
}
