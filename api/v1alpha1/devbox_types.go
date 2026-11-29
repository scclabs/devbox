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
	"k8s.io/apimachinery/pkg/types"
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
// +kubebuilder:validation:Enum="";AllocatingResources;MountingStorage;PrepullingImage;PullingImage;StartingContainers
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
// +kubebuilder:validation:Enum="";CacheHit;P2PPulling;Prepulling;ColdPulling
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

	// desiredState is the requested power state.
	// +optional
	// +kubebuilder:default=Running
	DesiredState DesiredState `json:"desiredState,omitempty"`

	// preemptible marks the DevBox as running on reclaimable capacity. When
	// true, a platform preemption or node out-of-service drain moves the
	// DevBox to Interrupted rather than Failed. Immutable after creation.
	// +optional
	// +kubebuilder:default=false
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="preemptible is immutable after creation"
	Preemptible bool `json:"preemptible,omitempty"`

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
	Resources DevBoxResources `json:"resources,omitempty"`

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

	// access configures SSH, Jupyter and custom web ports.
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

// DevBoxResources describes the compute shape of a DevBox.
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

	// shmRatio is the fraction of memory given to /dev/shm, e.g. "0.5".
	// +optional
	// +kubebuilder:default="0.5"
	// +kubebuilder:validation:Pattern=`^(0(\.[0-9]+)?|1(\.0+)?)$`
	ShmRatio string `json:"shmRatio,omitempty"`
}

// RootDiskSpec configures the overlay root disk.
// +kubebuilder:validation:XValidation:rule="self.storageClassName == oldSelf.storageClassName",message="rootDisk.storageClassName is immutable"
// +kubebuilder:validation:XValidation:rule="quantity(self.size).compareTo(quantity(oldSelf.size)) >= 0",message="rootDisk.size may only grow"
type RootDiskSpec struct {
	// size is the volume size; online expansion is supported, shrinking is not.
	// +kubebuilder:validation:XIntOrString
	Size resource.Quantity `json:"size"`

	// storageClassName must be an RWO block storage class such as block-nvme.
	// +kubebuilder:validation:MinLength=1
	StorageClassName string `json:"storageClassName"`

	// volumeSnapshotClassName overrides the per-storageclass snapshot class
	// mapping used for online commits.
	// +optional
	VolumeSnapshotClassName string `json:"volumeSnapshotClassName,omitempty"`

	// retentionDaysAfterStop releases the devbox after this many days without
	// running. 0 disables automatic release.
	// +optional
	// +kubebuilder:default=15
	// +kubebuilder:validation:Minimum=0
	RetentionDaysAfterStop int32 `json:"retentionDaysAfterStop,omitempty"`

	// persistWorkspace mounts the persistent root disk subPath "workspace" at
	// /workspace outside the OverlayFS upper/ directory so user code survives
	// image rebases and never bloats snapshot layers. Defaults to true unless a
	// user volume in spec.volumes already targets /workspace.
	// +optional
	PersistWorkspace *bool `json:"persistWorkspace,omitempty"`
}

// DevBoxVolume is an additional mount attached to the devbox.
type DevBoxVolume struct {
	// name identifies the volume.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// persistentVolumeClaim references an existing claim in the same namespace.
	// +optional
	PersistentVolumeClaim *corev1.PersistentVolumeClaimVolumeSource `json:"persistentVolumeClaim,omitempty"`

	// mountPath is where the volume is mounted inside the devbox root.
	// +kubebuilder:validation:MinLength=1
	MountPath string `json:"mountPath"`

	// readOnly mounts the volume read only.
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`
}

// DevBoxAccess configures the interactive access surface.
type DevBoxAccess struct {
	// ssh configures the in-container SSH server.
	// +optional
	SSH *SSHAccess `json:"ssh,omitempty"`

	// jupyter configures the JupyterLab server.
	// +optional
	Jupyter *JupyterAccess `json:"jupyter,omitempty"`

	// ports exposes extra HTTP ports through the gateway/ingress.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(p, !(p.name in ['ssh', 'jupyter']))",message="port names ssh and jupyter are reserved"
	// +kubebuilder:validation:XValidation:rule="self.all(p, self.filter(q, q.port == p.port).size() == 1)",message="port numbers must be unique"
	Ports []DevBoxPort `json:"ports,omitempty"`
}

// SSHAccess configures SSH.
type SSHAccess struct {
	// enabled turns the in-container sshd on.
	// +optional
	// +kubebuilder:default=true
	Enabled bool `json:"enabled,omitempty"`

	// username is the login user, root by default.
	// +optional
	// +kubebuilder:default=root
	Username string `json:"username,omitempty"`

	// authorizedKeys are injected with a managed-by:devbox marker.
	// +optional
	// +listType=set
	AuthorizedKeys []string `json:"authorizedKeys,omitempty"`

	// passwordSecretRef enables password login from an existing secret.
	// +optional
	PasswordSecretRef *corev1.SecretKeySelector `json:"passwordSecretRef,omitempty"`

	// gatewayRef asks the operator to publish an SSHRoute.
	// +optional
	GatewayRef *NamespacedName `json:"gatewayRef,omitempty"`
}

// JupyterAccess configures JupyterLab.
type JupyterAccess struct {
	// enabled turns JupyterLab on.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// port is the JupyterLab port, 8888 by default.
	// +optional
	// +kubebuilder:default=8888
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// tokenSecretRef points at an existing token secret; when empty the operator
	// generates and persists one.
	// +optional
	TokenSecretRef *corev1.SecretKeySelector `json:"tokenSecretRef,omitempty"`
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

	// maxRuntimeHours stops the devbox after this many hours; 0 means unlimited.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MaxRuntimeHours int32 `json:"maxRuntimeHours,omitempty"`
}

// NamespacedName references an object in a namespace.
type NamespacedName struct {
	// +optional
	Name string `json:"name,omitempty"`
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// DevBoxEndpoint holds the externally reachable URLs.
type DevBoxEndpoint struct {
	// ssh is the ssh:// gateway URL.
	// +optional
	SSH string `json:"ssh,omitempty"`

	// jupyter is the JupyterLab URL.
	// +optional
	Jupyter string `json:"jupyter,omitempty"`

	// ports maps a spec port name to its public URL.
	// +optional
	Ports map[string]string `json:"ports,omitempty"`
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

	// endpoints are the externally reachable URLs.
	// +optional
	Endpoints DevBoxEndpoint `json:"endpoints,omitzero"`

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

// DevBox is the Schema for the devboxes API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.spec.desiredState`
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

// NamespacedNameValue returns the referenced namespaced name, defaulting the
// namespace to fallback when unset.
func (n *NamespacedName) NamespacedNameValue(fallback string) types.NamespacedName {
	if n == nil {
		return types.NamespacedName{Namespace: fallback}
	}
	ns := n.Namespace
	if ns == "" {
		ns = fallback
	}
	return types.NamespacedName{Namespace: ns, Name: n.Name}
}
