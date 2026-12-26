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

// Well-known labels, annotations, and condition types forming the public API
// contract between the devbox operator and external platforms (consoles,
// gateways, schedulers, and metering collectors).
const (
	// LabelManagedBy marks every Kubernetes object managed by the devbox operator.
	LabelManagedBy = "app.kubernetes.io/managed-by"
	// ValueManagedBy is the LabelManagedBy value written by the devbox operator.
	ValueManagedBy = "devbox"

	// LabelDevBoxName points from a child resource back to its owning DevBox.
	LabelDevBoxName = "devbox.scclabs.dev/devbox"
	// LabelCommit links build Jobs, snapshots, and helper resources to a DevBoxCommit.
	LabelCommit = "devbox.scclabs.dev/commit"
	// LabelCommitAuth marks ephemeral OCI Bearer token Secrets created for a
	// DevBoxCommit build Job in token-exchange mode.
	LabelCommitAuth = "devbox.scclabs.dev/commit-auth"
	// LabelImagePrewarm links pre-warm Pods and synced pull Secrets to an ImagePrewarm.
	LabelImagePrewarm = "devbox.scclabs.dev/imageprewarm"
	// LabelAutoPrewarm marks ImagePrewarm objects automatically managed by the
	// operator's LRU public-image auto-prewarm policy.
	LabelAutoPrewarm = "devbox.scclabs.dev/auto-prewarm"
	// LabelPodRole distinguishes auxiliary helper Pods (prepull, prewarm) from workload Pods.
	LabelPodRole = "devbox.scclabs.dev/role"
	// LabelWorkloadRole classifies operator-owned Pods so admission/queueing systems
	// (e.g. Kueue) can exempt auxiliary helper Pods via a single selector.
	LabelWorkloadRole = "devbox.scclabs.dev/workload-role"
	// WorkloadRoleHelper marks non-workload auxiliary Pods (prepull, prewarm, commit Jobs).
	WorkloadRoleHelper = "helper"

	// LabelInstanceType is the annotation/label key consumed by a Pod-level mutating
	// webhook (e.g. workspace) to inject flavor resources, nodeSelector, tolerations,
	// and RuntimeClass. DevBox propagates it to Pods without reading workspace CRDs.
	LabelInstanceType = "workspace.scclabs.dev/instance-type"

	// LabelExpireAt marks a root disk PVC handed to the voltrash recycler.
	LabelExpireAt = "voltrash.scclabs.dev/expire-at"
	// LabelVoltrashExpireAt is the canonical alias for LabelExpireAt marking a
	// root disk PVC handed to the voltrash recycler.
	LabelVoltrashExpireAt = "voltrash.scclabs.dev/expire-at"
	// LabelVoltrashTrash controls voltrash intake on PVC deletion ("skip" bypasses trash).
	LabelVoltrashTrash = "voltrash.scclabs.dev/trash"
	// LabelVoltrashManaged marks PVs protected by voltrash's ProtectReconciler.
	LabelVoltrashManaged = "voltrash.scclabs.dev/managed"

	// LabelAuthManaged marks Secrets created and owned by the operator for
	// per-port gateway authentication.
	LabelAuthManaged = "auth.scclabs.dev/managed"
	// LabelAuthCredentials opts a Secret into gateway-authz's filtered Secret informer.
	LabelAuthCredentials = "auth.scclabs.dev/credentials"

	// AnnotationLastActive is the RFC 3339 heartbeat timestamp refreshed by a console
	// or platform while a DevBox is actively used. Used by spec.lifecycle.idleShutdownMinutes.
	AnnotationLastActive = "devbox.scclabs.dev/last-active"
	// AnnotationVisibility projects a port's access visibility ("private" or
	// "public") onto northbound routes so gateways can enforce authentication.
	AnnotationVisibility = "devbox.scclabs.dev/visibility"
	// AnnotationAuthMode projects a port's gateway authentication mode ("basic"
	// or "bearer") onto northbound HTTP/gRPC routes. Presence enables gateway auth.
	AnnotationAuthMode = "auth.scclabs.dev/mode"
	// AnnotationAuthSecret names the same-namespace Secret holding credentials
	// for a gateway-authenticated HTTP/gRPC route.
	AnnotationAuthSecret = "auth.scclabs.dev/secret"
	// AnnotationAuthStripAuthorization tells the gateway authz service whether to
	// strip the Authorization header after verification before forwarding upstream.
	AnnotationAuthStripAuthorization = "auth.scclabs.dev/strip-authorization"
	// AnnotationAutoWake marks the access Service and northbound routes of a
	// DevBox that opts into auto-wake on incoming traffic.
	AnnotationAutoWake = "devbox.scclabs.dev/auto-wake"
	// AnnotationLastScheduleTrigger records the RFC 3339 UTC timestamp of the
	// last cron schedule start/stop transition applied to a DevBox.
	AnnotationLastScheduleTrigger = "devbox.scclabs.dev/last-schedule-trigger"
	// AnnotationDeletionProtection is the deletion-protection key used on
	// DevBoxes (also attached as a finalizer) while spec.lifecycle.deletionProtection
	// is enabled.
	AnnotationDeletionProtection = "devbox.scclabs.dev/deletion-protection"
	// FinalizerMetering ensures active and queued UsageSegments are closed and
	// flushed with EndReasonReleased before a DevBox is removed from etcd.
	FinalizerMetering = "devbox.scclabs.dev/metering"
	// AnnotationSpecHash fingerprints the rendered Pod template on a DevBox Pod.
	AnnotationSpecHash = "devbox.scclabs.dev/spec-hash"
	// AnnotationPrewarmNode records the target node on an ImagePrewarm Pod.
	AnnotationPrewarmNode = "devbox.scclabs.dev/prewarm-node"
	// AnnotationAutoPrewarmLastUsed records the RFC 3339 UTC timestamp when an
	// auto-managed ImagePrewarm was last referenced by a starting DevBox.
	AnnotationAutoPrewarmLastUsed = "devbox.scclabs.dev/last-used-at"
	// AnnotationSnapshotBaseImage records the DevBox base image reference on a
	// managed VolumeSnapshot so clones can detect base-image compatibility.
	AnnotationSnapshotBaseImage = "devbox.scclabs.dev/base-image"
	// AnnotationSnapshotBaseDigest records the immutable base image digest on a
	// managed VolumeSnapshot so clones can pin the exact lower layer.
	AnnotationSnapshotBaseDigest = "devbox.scclabs.dev/base-digest"

	// AnnotationOverlayMount opts the devbox container into the host-side
	// overlay-nri plugin, naming the mountPath carrying the persistent root disk.
	AnnotationOverlayMount = "overlay.nri.scclabs.dev/mount.devbox"
	// AnnotationOverlayReset tells overlay-nri to clear upper/ and work/ before
	// mounting (used on Rebase).
	AnnotationOverlayReset = "overlay.nri.scclabs.dev/reset.devbox"
	// AnnotationOverlayShmSizePercent tells overlay-nri to resize /dev/shm to a
	// percentage of the container's memory limit when injected by a Pod webhook.
	AnnotationOverlayShmSizePercent = "overlay.nri.scclabs.dev/shm-size-percent.devbox"
	// AnnotationOverlayBaseImage supplies the base image reference for
	// overlay-nri metadata pinning (needed on containerd < 2.1 where NRI
	// Container.Image is not populated).
	AnnotationOverlayBaseImage = "overlay.nri.scclabs.dev/base-image.devbox"
	// AnnotationOverlayBaseDigest supplies the immutable base image digest for
	// overlay-nri metadata pinning.
	AnnotationOverlayBaseDigest = "overlay.nri.scclabs.dev/base-digest.devbox"

	// AnnotationDockerMount opts the devbox container into the host-side
	// docker-nri plugin, naming the mountPath carrying docker.sock and CLI binaries.
	AnnotationDockerMount = "docker.nri.scclabs.dev/mount.devbox"
	// AnnotationDockerStorageLimit bounds per-DevBox writable container/image storage
	// enforced by docker-nri in ephemeral mode.
	AnnotationDockerStorageLimit = "docker.nri.scclabs.dev/storage-limit.devbox"
	// AnnotationDockerDataMount tells docker-nri to adopt the persistent RWO
	// block PVC mounted at this container path as dockerd's overlay2 data-root
	// and strip the raw mount from the user container.
	AnnotationDockerDataMount = "docker.nri.scclabs.dev/data-mount.devbox"
	// AnnotationDockerSocketUID delegates ownership and SO_PEERCRED authorization
	// of the injected docker.sock to the privilege-dropped workload UID when
	// spec.security.runAsUser > 0 while PID 1 (devbox-init) runs as UID 0.
	AnnotationDockerSocketUID = "docker.nri.scclabs.dev/socket-uid.devbox"
	// AnnotationDockerSocketGID delegates group ownership of the injected
	// docker.sock to spec.security.runAsGroup when configured alongside non-root
	// spec.security.runAsUser.
	AnnotationDockerSocketGID = "docker.nri.scclabs.dev/socket-gid.devbox"

	// AnnotationResViewEnable opts the devbox container into the host-side
	// resview-nri plugin for per-Pod /proc and /sys resource virtualization
	// (free, lscpu, iostat, top, uptime).
	AnnotationResViewEnable = "resview.nri.scclabs.dev/enable.devbox"
	// AnnotationResViewScope selects Pod-wide resource view aggregation ("pod")
	// so sibling docker-nri cgroups (<pod>/docker-daemon, <pod>/docker/*) and
	// stripped persistent Docker volumes are included in /proc and /sys views.
	AnnotationResViewScope = "resview.nri.scclabs.dev/scope.devbox"
	// AnnotationResViewSingleProcessOOM asks resview-nri to set cgroup v2
	// memory.oom.group=0 on the devbox container so an OOMing child process is
	// killed individually without terminating PID 1, SSH, tmux, or Jupyter.
	AnnotationResViewSingleProcessOOM = "resview.nri.scclabs.dev/single-process-oom.devbox"

	// ConditionReady summarises whether a DevBox, DevBoxCommit, DevBoxOperation,
	// or ImagePrewarm has reached its ready/succeeded state.
	ConditionReady = "Ready"
	// ConditionRootDiskReady tracks whether the DevBox root disk PVC is bound.
	ConditionRootDiskReady = "RootDiskReady"
	// ConditionPreempted records that the DevBox was stopped due to preemption/reclaim.
	ConditionPreempted = "Preempted"
	// ConditionRetentionExpiring warns that a stopped DevBox is approaching automatic release.
	ConditionRetentionExpiring = "RetentionExpiring"
	// ConditionAccessReady tracks whether northbound HTTP/gRPC/SSH/TCP routes are accepted.
	ConditionAccessReady = "AccessReady"
	// ConditionDiskPressure indicates the persistent root disk is approaching full capacity.
	ConditionDiskPressure = "DiskPressure"
	// ConditionRootDiskReadOnly indicates the persistent root disk became read-only
	// (for example after underlying storage I/O errors or CSI self-fencing).
	ConditionRootDiskReadOnly = "RootDiskReadOnly"
	// ConditionOOMKilled indicates a process inside the DevBox container was killed by the OOM killer.
	ConditionOOMKilled = "OOMKilled"

	// PortProtocolHTTP, PortProtocolGRPC, and PortProtocolTCP are the valid
	// DevBoxPort.Protocol values.
	PortProtocolHTTP = "HTTP"
	PortProtocolGRPC = "GRPC"
	PortProtocolTCP  = "TCP"

	// PortVisibilityPrivate and PortVisibilityPublic are the valid
	// DevBoxPort.Visibility values.
	PortVisibilityPrivate = "Private"
	PortVisibilityPublic  = "Public"

	// PortAuthModeBasic and PortAuthModeBearer are the valid
	// DevBoxPortAuth.Mode values.
	PortAuthModeBasic  = "Basic"
	PortAuthModeBearer = "Bearer"
)
