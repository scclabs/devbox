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
// +kubebuilder:validation:Enum=Pending;Starting;Running;Stopping;Stopped;Interrupted;Failed
type DevBoxPhase string

const (
	PhasePending     DevBoxPhase = "Pending"
	PhaseStarting    DevBoxPhase = "Starting"
	PhaseRunning     DevBoxPhase = "Running"
	PhaseStopping    DevBoxPhase = "Stopping"
	PhaseStopped     DevBoxPhase = "Stopped"
	PhaseInterrupted DevBoxPhase = "Interrupted"
	PhaseFailed      DevBoxPhase = "Failed"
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

// SuspendedReason explains why a DevBox with desiredState=Running is currently
// held in a non-running state by platform automation.
// +kubebuilder:validation:Enum=IdleTimeout
type SuspendedReason string

const (
	SuspendedReasonNone        SuspendedReason = ""
	SuspendedReasonIdleTimeout SuspendedReason = "IdleTimeout"
)

// DevBoxSpec defines the desired state of DevBox.
type DevBoxSpec struct {
	// displayName is a human readable name shown in consoles.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	DisplayName string `json:"displayName,omitempty"`

	// desiredState is the requested power state.
	// +optional
	// +kubebuilder:default=Running
	DesiredState DesiredState `json:"desiredState,omitempty"`

	// restartAt is an opaque token (typically an RFC 3339 timestamp) that
	// triggers a pod restart—or resumes an idle-suspended or interrupted
	// DevBox—whenever its value changes. It participates in the pod spec hash
	// so the controller never rewrites spec or metadata.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	RestartAt string `json:"restartAt,omitempty"`

	// image is the base image. The resolved immutable digest is pinned on first
	// start into status.activeImageDigest.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// imagePullSecrets references pull secrets in the same namespace used to
	// resolve and pull a private base image.
	// +optional
	// +listType=atomic
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// command overrides the image ENTRYPOINT/CMD. Empty inherits them; when the
	// image has no long running command the container falls back to sleep infinity.
	// +optional
	Command []string `json:"command,omitempty"`

	// args overrides the image CMD when command is set.
	// +optional
	Args []string `json:"args,omitempty"`

	// env is appended to the container environment. DEVBOX_* names are reserved.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:XValidation:rule="self.all(e, !e.name.startsWith('DEVBOX_'))",message="spec.env must not override reserved DEVBOX_* variables"
	Env []corev1.EnvVar `json:"env,omitempty"`

	// resources describes the compute shape of the DevBox.
	// +optional
	// +kubebuilder:default={}
	Resources DevBoxResources `json:"resources,omitempty"`

	// instanceTypeRef names a cluster-scoped workspace.scclabs.dev/v1alpha1
	// InstanceType flavor. When set, the flavor's compute shape (cpu, memory,
	// gpus, gpuModel, shmRatio) wins over spec.resources, its nodeSelector and
	// toleration are merged with the spec values (spec entries win on conflict),
	// and the resolved flavor name is stamped on the pod. rootDisk stays
	// explicit because the claim shape is immutable in place.
	// +optional
	InstanceTypeRef string `json:"instanceTypeRef,omitempty"`

	// zone optionally constrains scheduling to a site/zone label value.
	// +optional
	Zone string `json:"zone,omitempty"`

	// rootDisk configures the persistent overlay upperdir block volume.
	RootDisk RootDiskSpec `json:"rootDisk"`

	// volumes are extra shared data mounts; they are never captured by a commit.
	// +optional
	// +listType=map
	// +listMapKey=name
	Volumes []DevBoxVolume `json:"volumes,omitempty"`

	// access configures SSH and custom web ports.
	// +optional
	Access DevBoxAccess `json:"access,omitempty"`

	// lifecycle configures idle shutdown and runtime limits.
	// +optional
	Lifecycle DevBoxLifecycle `json:"lifecycle,omitempty"`

	// nodeSelector is merged into the pod scheduling requirements.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// tolerations are passed through to the pod.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// scheduling configures sticky node cache affinity and GPU-free pre-pulling.
	// +optional
	// +kubebuilder:default={}
	Scheduling DevBoxScheduling `json:"scheduling,omitempty"`
}

// DevBoxScheduling configures image locality and pre-pull scheduling hints.
type DevBoxScheduling struct {
	// stickyNodeAffinity prefers scheduling the DevBox back onto status.lastNodeName
	// so the node's local containerd layer cache is reused. Defaults to true.
	// +optional
	StickyNodeAffinity *bool `json:"stickyNodeAffinity,omitempty"`

	// prepull controls GPU-free two-phase pre-pulling before claiming GPUs.
	// Auto enables it when GPUs > 0, no eligible node caches the image, and
	// the image size meets the operator threshold. Always forces pre-pull on
	// GPU DevBoxes when not cached; Never disables it.
	// +optional
	// +kubebuilder:default=Auto
	Prepull PrepullPolicy `json:"prepull,omitempty"`
}

// DevBoxResources describes the compute shape of a DevBox. A zero cpu or
// memory means "unset" (a typed client cannot omit a non-pointer Quantity), so
// the operator applies the documented defaults; negative values are rejected.
// +kubebuilder:validation:XValidation:rule="!has(self.cpu) || quantity(self.cpu).compareTo(quantity('0')) >= 0",message="resources.cpu must not be negative"
// +kubebuilder:validation:XValidation:rule="!has(self.memory) || quantity(self.memory).compareTo(quantity('0')) >= 0",message="resources.memory must not be negative"
// +kubebuilder:validation:XValidation:rule="!has(self.ephemeralStorage) || quantity(self.ephemeralStorage).compareTo(quantity('0')) >= 0",message="resources.ephemeralStorage must not be negative"
type DevBoxResources struct {
	// gpus is the number of GPUs; 0 means a CPU only devbox.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=64
	GPUs int32 `json:"gpus,omitempty"`

	// gpuModel selects GPU nodes by label value (scclabs.dev/gpu by default).
	// +optional
	GPUModel string `json:"gpuModel,omitempty"`

	// cpu is the CPU request/limit quantity, e.g. "8".
	// +optional
	// +kubebuilder:default="4"
	CPU resource.Quantity `json:"cpu,omitempty"`

	// memory is the memory request/limit quantity, e.g. "32Gi".
	// +optional
	// +kubebuilder:default="8Gi"
	Memory resource.Quantity `json:"memory,omitempty"`

	// ephemeralStorage is the optional local scratch disk request/limit, e.g. "200Gi".
	// +optional
	EphemeralStorage *resource.Quantity `json:"ephemeralStorage,omitempty"`

	// rdma requests one RDMA device via the rdma/hca extended resource.
	// +optional
	RDMA bool `json:"rdma,omitempty"`

	// shmRatio is the fraction of memory given to /dev/shm, e.g. "0.5".
	// +optional
	// +kubebuilder:default="0.5"
	// +kubebuilder:validation:Pattern=`^(0(\.[0-9]+)?|1(\.0+)?)$`
	ShmRatio string `json:"shmRatio,omitempty"`
}

// RootDiskSpec configures the overlay root disk.
// +kubebuilder:validation:XValidation:rule="quantity(self.size).compareTo(quantity('0')) > 0",message="rootDisk.size must be greater than zero"
// +kubebuilder:validation:XValidation:rule="(!has(oldSelf.storageClassName) && !has(self.storageClassName)) || (has(oldSelf.storageClassName) && has(self.storageClassName) && self.storageClassName == oldSelf.storageClassName)",message="rootDisk.storageClassName is immutable"
// +kubebuilder:validation:XValidation:rule="quantity(self.size).compareTo(quantity(oldSelf.size)) >= 0",message="rootDisk.size may only grow"
type RootDiskSpec struct {
	// size is the volume size; online expansion is supported, shrinking is not.
	// +kubebuilder:validation:XIntOrString
	Size resource.Quantity `json:"size"`

	// storageClassName must be an RWO block storage class such as block-nvme.
	// When omitted, the operator applies its configured default root disk
	// storage class to newly created claims.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`

	// volumeSnapshotClassName overrides the per-storageclass snapshot class
	// mapping used for online commits.
	// +optional
	VolumeSnapshotClassName string `json:"volumeSnapshotClassName,omitempty"`

	// retentionDaysAfterStop releases the devbox after this many days without
	// running. 0 disables automatic release.
	// +optional
	// +kubebuilder:default=15
	// +kubebuilder:validation:Minimum=0
	RetentionDaysAfterStop *int32 `json:"retentionDaysAfterStop,omitempty"`

	// persistWorkspace mounts the persistent root disk subPath "workspace" at
	// /workspace outside the OverlayFS upper/ directory so user code survives
	// image rebases and never bloats snapshot layers. Defaults to true unless a
	// user volume in spec.volumes already targets /workspace.
	// +optional
	PersistWorkspace *bool `json:"persistWorkspace,omitempty"`
}

// DevBoxVolume is an additional mount attached to the devbox.
// +kubebuilder:validation:XValidation:rule="has(self.persistentVolumeClaim) && has(self.persistentVolumeClaim.claimName) && self.persistentVolumeClaim.claimName.size() > 0",message="volumes[].persistentVolumeClaim.claimName is required"
// +kubebuilder:validation:XValidation:rule="self.mountPath.startsWith('/')",message="volumes[].mountPath must be an absolute path"
// +kubebuilder:validation:XValidation:rule="!self.mountPath.startsWith('/mnt/.devbox-rootdisk') && !self.mountPath.startsWith('/run/devbox') && !self.mountPath.startsWith('/dev/shm')",message="volumes[].mountPath must not shadow a path the operator owns (/mnt/.devbox-rootdisk, /run/devbox, /dev/shm)"
type DevBoxVolume struct {
	// name identifies the volume.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// persistentVolumeClaim references an existing claim in the same namespace.
	// +optional
	PersistentVolumeClaim *corev1.PersistentVolumeClaimVolumeSource `json:"persistentVolumeClaim,omitempty"`

	// mountPath is where the volume is mounted inside the devbox root. It must
	// be absolute and outside the paths the operator owns.
	// +kubebuilder:validation:MinLength=1
	MountPath string `json:"mountPath"`

	// readOnly mounts the volume read only.
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`
}

// DevBoxAccess configures the interactive access surface.
// +kubebuilder:validation:XValidation:rule="!has(self.ssh) || !has(self.ssh.enabled) || !self.ssh.enabled || !has(self.ports) || self.ports.all(p, p.port != 22)",message="port 22 is reserved by the built-in SSH server"
type DevBoxAccess struct {
	// http configures northbound HTTP/gRPC gateway routing for spec.access.ports.
	// +optional
	HTTP *HTTPAccess `json:"http,omitempty"`

	// ssh configures the in-container SSH server.
	// +optional
	SSH *SSHAccess `json:"ssh,omitempty"`

	// ports exposes extra web ports on the shared access Service. A northbound
	// gateway assembles its own routes from the Service and its appProtocol.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(p, p.name != 'ssh')",message="port name ssh is reserved"
	// +kubebuilder:validation:XValidation:rule="self.all(p, self.filter(q, q.port == p.port).size() == 1)",message="port numbers must be unique"
	Ports []DevBoxPort `json:"ports,omitempty"`
}

// HTTPAccess configures northbound HTTP/gRPC route publication.
type HTTPAccess struct {
	// enabled turns operator-managed HTTPRoute/GRPCRoute publication on. A
	// pointer so an explicit false survives serialization against the true
	// default, leaving only the cluster-internal Service for custom gateways.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`

	// profile selects a named HTTP gateway profile registered in the operator
	// configuration. Empty uses the operator's default HTTP gateway profile.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?)?$`
	Profile string `json:"profile,omitempty"`
}

// SSHAccess configures SSH.
type SSHAccess struct {
	// enabled turns the in-container sshd on. A pointer so an explicit false
	// survives the omitempty/serialization round trip against the true default.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`

	// profile selects a named SSH gateway profile registered in the operator
	// configuration. Empty uses the operator's default SSH gateway profile.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?)?$`
	Profile string `json:"profile,omitempty"`

	// authorizedKeys is the managed login key set. It is a set so a northbound
	// gateway can SSA-merge its own identity key under a separate field manager
	// without disturbing the user's keys.
	// +optional
	// +listType=set
	AuthorizedKeys []string `json:"authorizedKeys,omitempty"`
}

// DevBoxPort is an extra HTTP port.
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
}

// DevBoxStatus defines the observed state of DevBox.
type DevBoxStatus struct {
	// observedGeneration is the last spec generation the controller reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// phase is the lifecycle phase.
	// +optional
	Phase DevBoxPhase `json:"phase,omitempty"`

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

	// suspendedReason records why the controller stopped a DevBox whose
	// spec.desiredState is still Running (for example IdleTimeout).
	// +optional
	SuspendedReason SuspendedReason `json:"suspendedReason,omitempty"`

	// suspendedRestartAt snapshots spec.restartAt at the moment the DevBox
	// entered an idle suspension or interruption so updating spec.restartAt to
	// a new value resumes it without the controller ever rewriting spec.
	// +optional
	SuspendedRestartAt string `json:"suspendedRestartAt,omitempty"`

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
	// across stops and interruptions and cleared on root disk reset.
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
	// instanceType is the flavor whose compute shape and scheduling
	// constraints were applied from spec.instanceTypeRef. It is empty when no
	// reference is set.
	// +optional
	InstanceType string `json:"instanceType,omitempty"`

	// stoppedAt records when the devbox last entered Stopped.
	// +optional
	StoppedAt *metav1.Time `json:"stoppedAt,omitempty"`

	// interruptedAt records when the devbox last entered Interrupted.
	// +optional
	InterruptedAt *metav1.Time `json:"interruptedAt,omitempty"`

	// nonRunningSince is the first instant of the current non-running streak.
	// +optional
	NonRunningSince *metav1.Time `json:"nonRunningSince,omitempty"`

	// scheduledReleaseTime is nonRunningSince + retentionDaysAfterStop.
	// +optional
	ScheduledReleaseTime *metav1.Time `json:"scheduledReleaseTime,omitempty"`

	// totalUsageSeconds aggregates closed usage segments.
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
	// ssh is the public SSH target in [user@]host[:port] form. It is empty
	// when SSH is disabled or no public gateway has been assigned.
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
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.spec.desiredState`
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.status.instanceType`,priority=1
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.status.activeImage`,priority=1
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.nodeName`,priority=1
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
