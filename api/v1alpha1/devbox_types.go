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
// +kubebuilder:validation:Enum=UserStopped;IdleTimeout;Preempted
type StopReason string

const (
	StopReasonNone        StopReason = ""
	StopReasonUserStopped StopReason = "UserStopped"
	StopReasonIdleTimeout StopReason = "IdleTimeout"
	StopReasonPreempted   StopReason = "Preempted"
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
// +kubebuilder:validation:Enum=UserStopped;IdleTimeout;Preempted;NodeFailure;Released
type SegmentEndReason string

const (
	EndReasonUserStopped SegmentEndReason = "UserStopped"
	EndReasonIdleTimeout SegmentEndReason = "IdleTimeout"
	EndReasonPreempted   SegmentEndReason = "Preempted"
	EndReasonNodeFailure SegmentEndReason = "NodeFailure"
	EndReasonReleased    SegmentEndReason = "Released"
)

// DevBoxSpec defines the desired state of DevBox.
type DevBoxSpec struct {
	// displayName is a human readable name shown in consoles.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	DisplayName string `json:"displayName,omitempty"`

	// desiredState is the requested power state. Idle timeout and preemption
	// also transition desiredState to Stopped under a dedicated fieldManager so
	// spec and status stay consistent; real failures keep desiredState Running.
	// +optional
	// +kubebuilder:default=Running
	DesiredState DesiredState `json:"desiredState,omitempty"`

	// image is the base image. The resolved immutable digest is pinned on first
	// start into status.activeImageDigest.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// imagePullSecrets references pull secrets in the same namespace used to
	// resolve and pull a private base image.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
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

	// env is appended to the container environment. DEVBOX_*, NVIDIA_*, and
	// dynamic loader override variables (LD_PRELOAD, LD_AUDIT, LD_LIBRARY_PATH)
	// are forbidden.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:XValidation:rule="self.all(e, !e.name.startsWith('DEVBOX_') && !e.name.startsWith('NVIDIA_') && !(e.name in ['LD_PRELOAD', 'LD_AUDIT', 'LD_LIBRARY_PATH']))",message="spec.env must not override reserved DEVBOX_*, NVIDIA_*, or dynamic loader variables (LD_PRELOAD, LD_AUDIT, LD_LIBRARY_PATH)"
	Env []corev1.EnvVar `json:"env,omitempty"`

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
	// Defaults to 100Gi when omitted.
	// +optional
	// +kubebuilder:default={size: "100Gi"}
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
	// +kubebuilder:validation:XValidation:rule="self.all(t, !((!has(t.key) || t.key == '') && has(t.operator) && t.operator == 'Exists') && !(has(t.key) && t.key in ['node-role.kubernetes.io/control-plane', 'node-role.kubernetes.io/master']))",message="spec.tolerations must not use wildcard Exists tolerations or tolerate control-plane nodes"
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// scheduling configures sticky node cache affinity, custom pod/node affinity,
	// and GPU-free pre-pulling.
	// +optional
	// +kubebuilder:default={}
	Scheduling DevBoxScheduling `json:"scheduling,omitempty"`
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
	// +optional
	// +kubebuilder:default=Auto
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
// +kubebuilder:validation:XValidation:rule="quantity(self.size).compareTo(quantity('0')) > 0",message="rootDisk.size must be greater than zero"
// +kubebuilder:validation:XValidation:rule="quantity(self.size).compareTo(quantity(oldSelf.size)) >= 0",message="rootDisk.size may only grow"
type RootDiskSpec struct {
	// size is the volume size; online expansion is supported, shrinking is not.
	// Defaults to 100Gi when omitted.
	// +optional
	// +kubebuilder:default="100Gi"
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
// +kubebuilder:validation:XValidation:rule="!['devbox-init', 'rootdisk', 'docker-data', 'shm', 'ssh-hostkey'].exists(r, r == self.name)",message="volumes[].name uses a reserved operator volume name"
// +kubebuilder:validation:XValidation:rule="(has(self.persistentVolumeClaim) ? 1 : 0) + (has(self.secret) ? 1 : 0) == 1",message="volumes[] must specify exactly one of persistentVolumeClaim or secret"
// +kubebuilder:validation:XValidation:rule="!has(self.persistentVolumeClaim) || (has(self.persistentVolumeClaim.claimName) && self.persistentVolumeClaim.claimName.size() > 0)",message="volumes[].persistentVolumeClaim.claimName is required"
// +kubebuilder:validation:XValidation:rule="!has(self.persistentVolumeClaim) || (!self.persistentVolumeClaim.claimName.endsWith('-rootdisk') && !self.persistentVolumeClaim.claimName.endsWith('-docker'))",message="volumes[].persistentVolumeClaim.claimName must not reference a managed DevBox rootdisk or docker PVC"
// +kubebuilder:validation:XValidation:rule="!has(self.secret) || (has(self.secret.secretName) && self.secret.secretName.size() > 0)",message="volumes[].secret.secretName is required"
// +kubebuilder:validation:XValidation:rule="!has(self.secret) || (!self.secret.secretName.endsWith('-hostkey') && !self.secret.secretName.endsWith('-registry'))",message="volumes[].secret.secretName must not reference a managed DevBox hostkey or registry Secret"
// +kubebuilder:validation:XValidation:rule="self.mountPath.startsWith('/') && self.mountPath != '/'",message="volumes[].mountPath must be a non-root absolute path"
// +kubebuilder:validation:XValidation:rule="!self.mountPath.endsWith('/') && !self.mountPath.contains('//') && !self.mountPath.split('/').exists(seg, seg == '.' || seg == '..')",message="volumes[].mountPath must be a clean normalized path without trailing '/', '//', '.' or '..'"
// +kubebuilder:validation:XValidation:rule="!['/mnt/.devbox-rootdisk', '/mnt/.devbox-docker', '/run/devbox', '/run/devbox-ssh', '/run/devbox-docker', '/dev/shm'].exists(p, self.mountPath == p || self.mountPath.startsWith(p + '/') || p.startsWith(self.mountPath + '/')) && !['/proc', '/sys', '/dev'].exists(s, self.mountPath == s || self.mountPath.startsWith(s + '/'))",message="volumes[].mountPath must not shadow or mount inside operator-owned or kernel pseudo-filesystem paths (/mnt/.devbox-rootdisk, /mnt/.devbox-docker, /run/devbox, /run/devbox-ssh, /run/devbox-docker, /dev/shm, /proc, /sys, /dev)"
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

	// mountPath is where the volume is mounted inside the devbox root. It must
	// be absolute, normalized, and outside the paths the operator owns.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	MountPath string `json:"mountPath"`

	// readOnly mounts the volume read only. Setting either this field or
	// persistentVolumeClaim.readOnly mounts both the volume and mount read-only.
	// Secret volumes are always mounted read-only.
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`
}

// DevBoxAccess configures the interactive access surface using presence-based
// activation: non-empty ssh.authorizedKeys enables the built-in SSH server
// (port 22) and SSHRoute, and non-empty ports exposes HTTP/gRPC Service ports
// and routes.
// +kubebuilder:validation:XValidation:rule="!has(self.ssh) || !has(self.ssh.authorizedKeys) || size(self.ssh.authorizedKeys) == 0 || !has(self.ports) || self.ports.all(p, p.port != 22)",message="port 22 is reserved by the built-in SSH server"
type DevBoxAccess struct {
	// ssh configures the in-container SSH server. When authorizedKeys is
	// non-empty, sshd listens on port 22 and is published on the access Service.
	// +optional
	SSH *SSHAccess `json:"ssh,omitempty"`

	// ports exposes extra HTTP/gRPC ports on the shared access Service. When
	// the operator has an HTTP gateway configured, it publishes one HTTPRoute
	// or GRPCRoute per port.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(p, p.name != 'ssh')",message="port name ssh is reserved"
	// +kubebuilder:validation:XValidation:rule="self.all(p, self.filter(q, q.port == p.port).size() == 1)",message="port numbers must be unique"
	Ports []DevBoxPort `json:"ports,omitempty"`
}

// SSHAccess configures SSH login keys.
type SSHAccess struct {
	// authorizedKeys is the managed login key set. Providing at least one key
	// enables the built-in SSH server; leaving it empty disables SSH.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	AuthorizedKeys []string `json:"authorizedKeys,omitempty"`
}

// DevBoxPort is an extra HTTP or gRPC port.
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

	// protocol is the application protocol; HTTP by default.
	// +optional
	// +kubebuilder:default=HTTP
	// +kubebuilder:validation:Enum=HTTP;GRPC
	Protocol string `json:"protocol,omitempty"`
}

// DevBoxLifecycle configures lifecycle automation.
type DevBoxLifecycle struct {
	// idleShutdownMinutes shuts the devbox down after this much idle time; 0 disables.
	// +optional
	// +kubebuilder:validation:Minimum=0
	IdleShutdownMinutes int32 `json:"idleShutdownMinutes,omitempty"`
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
// +kubebuilder:validation:XValidation:rule="quantity(self.size).compareTo(quantity('0')) > 0",message="docker.dataDisk.size must be greater than zero"
// +kubebuilder:validation:XValidation:rule="quantity(self.size).compareTo(quantity(oldSelf.size)) >= 0",message="docker.dataDisk.size may only grow"
type DockerDiskSpec struct {
	// size is the volume size; online expansion is supported, shrinking is not.
	// Defaults to 50Gi when omitted.
	// +optional
	// +kubebuilder:default="50Gi"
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
	// or Preempted). Cleared once the DevBox starts running again.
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

	// archivedUsageSeconds accumulates the closed durations of usage segments
	// trimmed from status.segments once the 256-entry window is exceeded, so
	// totalUsageSeconds remains strictly monotonic over the DevBox lifetime.
	// +optional
	ArchivedUsageSeconds int64 `json:"archivedUsageSeconds,omitempty"`

	// totalUsageSeconds aggregates archivedUsageSeconds plus closed usage segments.
	// +optional
	TotalUsageSeconds int64 `json:"totalUsageSeconds,omitempty"`

	// segments is the metering ledger, newest last.
	// +optional
	// +kubebuilder:validation:MaxItems=256
	Segments []UsageSegment `json:"segments,omitempty"`

	// conditions represent the current state of the DevBox resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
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
	// "web": "https://web-demo.team-a.dev.example.com:7443/".
	// +optional
	Ports map[string]string `json:"ports,omitempty"`
}

// DevBox is the Schema for the devboxes API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=dbox
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=='Ready')].status`
// +kubebuilder:printcolumn:name="SSH",type=string,JSONPath=`.status.endpoints.ssh`
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.spec.desiredState`,priority=1
// +kubebuilder:printcolumn:name="StopReason",type=string,JSONPath=`.status.stopReason`,priority=1
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.nodeName`,priority=1
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.status.activeImage`,priority=1
// +kubebuilder:printcolumn:name="Ports",type=string,JSONPath=`.status.endpoints.ports.*`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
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
