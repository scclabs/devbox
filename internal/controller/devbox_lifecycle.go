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

package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// errResourceNotOwned is returned when a pre-existing Pod or PVC occupies a
// DevBox's expected name without belonging to that DevBox.
var errResourceNotOwned = errors.New("existing resource is not managed by this devbox")

// isOwnedByDevBox reports whether obj belongs to box. An object with a
// populated box.UID or any ControllerRef must match metav1.IsControlledBy
// strictly so same-name unowned resources are never adopted via forged labels.
// Label-only fallback applies only to UID-less synthetic test fixtures.
func isOwnedByDevBox(obj metav1.Object, box *devpilotv1alpha1.DevBox) bool {
	if obj == nil || box == nil {
		return false
	}
	if metav1.IsControlledBy(obj, box) {
		return true
	}
	if box.UID != "" || metav1.GetControllerOf(obj) != nil {
		return false
	}
	lbls := obj.GetLabels()
	return lbls[LabelManagedBy] == ValueManagedBy && lbls[LabelDevBoxName] == box.Name
}

// isManagedDevBoxPVC reports whether pvc is managed by the devbox operator
// (root disk, persistent Docker disk, or commit clone claim) and must never be
// cross-mounted via spec.volumes.
func isManagedDevBoxPVC(pvc *corev1.PersistentVolumeClaim) bool {
	if pvc == nil {
		return false
	}
	if pvc.Labels[LabelManagedBy] == ValueManagedBy {
		return true
	}
	for _, ref := range pvc.OwnerReferences {
		if ref.Kind == kindDevBox || ref.Kind == "DevBoxCommit" {
			return true
		}
	}
	return false
}

const (
	kindDevBox          = "DevBox"
	annotationValueTrue = "true"
	// RootDiskPVCSuffix is appended to the DevBox name for the root disk claim.
	RootDiskPVCSuffix = "-rootdisk"
	// DockerDiskPVCSuffix is appended to the DevBox name for the optional
	// persistent Docker data disk claim.
	DockerDiskPVCSuffix = "-docker"
	// PodSuffix is appended to the DevBox name for the running pod. The main
	// pod uses the DevBox name directly (matching Service and SSHRoute).
	PodSuffix = ""
	// legacyPodSuffix is the historical pod suffix checked on lookup/cleanup so
	// running pods created before the rename are adopted across upgrades.
	legacyPodSuffix = "-pod"

	// LabelManagedBy marks every object the operator owns.
	LabelManagedBy = devpilotv1alpha1.LabelManagedBy
	// LabelDevBoxName points back at the owning DevBox.
	LabelDevBoxName = devpilotv1alpha1.LabelDevBoxName
	// ValueManagedBy is the LabelManagedBy value.
	ValueManagedBy = devpilotv1alpha1.ValueManagedBy

	// LabelInstanceType is the annotation/label key consumed by a Pod-level
	// mutating webhook (e.g. workspace) to inject flavor resources, nodeSelector,
	// tolerations, and RuntimeClass. devbox passes it through to the Pod and
	// hashes it into specHash without reading any workspace CRD.
	LabelInstanceType = devpilotv1alpha1.LabelInstanceType

	// LabelWorkloadRole classifies operator-owned Pods so admission/queueing
	// systems such as Kueue can exempt auxiliary pods via a single podSelector.
	LabelWorkloadRole = devpilotv1alpha1.LabelWorkloadRole
	// WorkloadRoleHelper marks non-workload auxiliary Pods (prepull, prewarm,
	// commit build Jobs) that must not be queued against GPU quotas.
	WorkloadRoleHelper = devpilotv1alpha1.WorkloadRoleHelper

	// AnnotationSpecHash fingerprints the pod template so an in-place
	// incompatible spec change triggers a pod replacement.
	AnnotationSpecHash = devpilotv1alpha1.AnnotationSpecHash

	// lifecycleFieldManager owns spec.desiredState transitions initiated by
	// platform automation (idle shutdown and preemption) under server-side apply.
	lifecycleFieldManager = "devbox-lifecycle"

	// InitContainerName copies the devbox-init binary into the shared volume.
	InitContainerName = "devbox-init-install"
	// MainContainerName runs the user command under devbox-init.
	MainContainerName = "devbox"
	// InitVolumeName is the emptyDir holding the helper binary.
	InitVolumeName = "devbox-init"
	// InitMountPath is where the emptyDir is mounted in both containers.
	InitMountPath = "/run/devbox"
	// InitBinaryPath is the helper's final path inside the main container.
	InitBinaryPath = InitMountPath + "/devbox-init"
	// StateVolumeName is the small writable emptyDir holding devbox-init runtime
	// state (such as idle/activity files) while /run/devbox stays read-only.
	StateVolumeName = "devbox-state"
	// StateMountPath is where the writable runtime state emptyDir is mounted.
	StateMountPath = "/run/devbox-state"
	// KubeAPIAccessVolumeName is the projected volume holding the short-lived
	// ServiceAccount token, cluster CA, and namespace downward API file when
	// spec.kubernetesAccess is configured.
	KubeAPIAccessVolumeName = "kube-api-access"
	// KubeAPIAccessMountPath is the standard Kubernetes ServiceAccount mount
	// path inside the main container.
	KubeAPIAccessMountPath = "/var/run/secrets/kubernetes.io/serviceaccount"
	// KubeconfigStatePath is the read-only kubeconfig rendered by devbox-init
	// inside StateMountPath when spec.kubernetesAccess is active.
	KubeconfigStatePath = StateMountPath + "/kubeconfig"
	// RootDiskMountPath must match initroot.DefaultRootDisk.
	RootDiskMountPath = "/mnt/.devbox-rootdisk"
	// DockerMountPath must match initroot.DefaultDockerMount.
	DockerMountPath = "/run/devbox-docker"
	// DockerDataMountPath must match initroot.DefaultDockerDataMount.
	DockerDataMountPath = "/mnt/.devbox-docker"

	// PodTerminationGracePeriodSeconds is set explicitly on every DevBox pod
	// so a later change to the cluster default cannot shrink it below the
	// window devbox-init needs: the managed command gets
	// initroot.DefaultGracePeriod (20s) to exit, and the remaining time is
	// left for refreshing the opaque index and flushing the root disk before
	// the kubelet sends SIGKILL. 30s also matches the reclaim notice that
	// spot and preemptible nodes typically give.
	PodTerminationGracePeriodSeconds int64 = 30

	// RootDiskVolumeName is the pod volume backed by the root disk claim.
	RootDiskVolumeName = "rootdisk"
	// DockerDiskVolumeName is the pod volume backed by the optional persistent
	// Docker data disk claim.
	DockerDiskVolumeName = "docker-data"
	// ShmVolumeName is the memory backed /dev/shm volume.
	ShmVolumeName = "shm"

	// ZoneLabel is the standard zone topology label.
	ZoneLabel = "topology.kubernetes.io/zone"
	// GPUResourceName is the NVIDIA extended resource.
	GPUResourceName corev1.ResourceName = "nvidia.com/gpu"
	// RDMAResourceName is the RDMA extended resource.
	RDMAResourceName corev1.ResourceName = "rdma/hca"
	// AnnotationMultusNetworks is the Multus CNI secondary network attachment
	// annotation propagated to DevBox pods only when --enable-rdma is enabled.
	AnnotationMultusNetworks = "k8s.v1.cni.cncf.io/networks"

	// nvidiaMIGResourcePrefix matches NVIDIA Multi-Instance GPU extended
	// resources (e.g. nvidia.com/mig-1g.5gb).
	nvidiaMIGResourcePrefix = "nvidia.com/mig-"

	// ConditionReady summarises whether the DevBox is usable.
	ConditionReady = devpilotv1alpha1.ConditionReady
	// ConditionRootDiskReady tracks the root disk claim.
	ConditionRootDiskReady = devpilotv1alpha1.ConditionRootDiskReady

	requeueWhileStarting = 5 * time.Second

	// capabilityAll is the capability set that drops every Linux capability.
	capabilityAll corev1.Capability = "ALL"
	// capabilityDACOverride bypasses file read/write permission checks. It is
	// the DAC capability Pod Security Admission baseline permits (DAC_READ_SEARCH
	// is not), and the only object the commit Job writes is the separate output
	// volume, so the source claim stays read-only.
	capabilityDACOverride corev1.Capability = "DAC_OVERRIDE"
	// capabilityIPCLock permits RDMA memory registration (ibv_reg_mr) when
	// --enable-rdma is active and a DevBox requests an RDMA device.
	capabilityIPCLock corev1.Capability = "IPC_LOCK"
)

// canReset reports whether the lifecycle allows wiping the root disk.
func canReset(phase devpilotv1alpha1.DevBoxPhase) bool {
	switch phase {
	case devpilotv1alpha1.PhaseStopped, devpilotv1alpha1.PhaseFailed:
		return true
	default:
		return false
	}
}

// instanceTypeHint returns the configured instance-type value (defaulting to
// workspace.scclabs.dev/instance-type) set on the DevBox labels (preferred) or
// annotations, if any.
func instanceTypeHint(box *devpilotv1alpha1.DevBox) string {
	return instanceTypeHintWithConfig(Config{}, box)
}

func instanceTypeHintWithConfig(cfg Config, box *devpilotv1alpha1.DevBox) string {
	if box == nil {
		return ""
	}
	key := cfg.EffectiveInstanceTypeLabel()
	if key == "" {
		return ""
	}
	if v := strings.TrimSpace(box.Labels[key]); v != "" {
		return v
	}
	return strings.TrimSpace(box.Annotations[key])
}

// hasNVIDIAMIGRequest reports whether res requests any positive NVIDIA MIG
// slice resource matching the nvidia.com/mig-* prefix.
func hasNVIDIAMIGRequest(res corev1.ResourceRequirements) bool {
	for _, list := range []corev1.ResourceList{res.Limits, res.Requests} {
		for rn, q := range list {
			if strings.HasPrefix(string(rn), nvidiaMIGResourcePrefix) && q.Sign() > 0 {
				return true
			}
		}
	}
	return false
}

// gpuRuntimeClass resolves the RuntimeClassName and GPU presence for res using
// EffectiveGPUResources plus nvidia.com/mig-* prefix matching.
func (c Config) gpuRuntimeClass(res corev1.ResourceRequirements) (string, bool) {
	if rc, hasGPU := c.GPURuntimeClass(res); hasGPU {
		return rc, true
	}
	if hasNVIDIAMIGRequest(res) {
		return c.EffectiveGPUResources()[GPUResourceName], true
	}
	return "", false
}

// HasGPURequest reports whether res requests any configured GPU/accelerator
// resource (or an NVIDIA MIG slice matching nvidia.com/mig-*).
func (c Config) HasGPURequest(res corev1.ResourceRequirements) bool {
	_, hasGPU := c.gpuRuntimeClass(res)
	return hasGPU
}

// hasGPURequest reports whether the ResourceRequirements request a positive GPU
// or NVIDIA MIG count under the default GPU resource mapping.
func hasGPURequest(res corev1.ResourceRequirements) bool {
	return (Config{}).HasGPURequest(res)
}

// podReady reports the PodReady condition.
func podReady(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

const (
	reasonPreempted                  = "Preempted"
	reasonCrashLoopBackOff           = "CrashLoopBackOff"
	reasonImagePullBackOff           = "ImagePullBackOff"
	reasonInvalidImageName           = "InvalidImageName"
	reasonCreateContainerConfigError = "CreateContainerConfigError"
	reasonCreateContainerError       = "CreateContainerError"
	reasonRunContainerError          = "RunContainerError"
	reasonPodFailed                  = "PodFailed"
)

// isValidConditionReason checks Kubernetes metav1.Condition.Reason syntax:
// ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$ with length 1..1024.
func isValidConditionReason(s string) bool {
	if len(s) == 0 || len(s) > 1024 {
		return false
	}
	isAlpha := func(c byte) bool {
		return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
	}
	isAlphaNumOrUnderscore := func(c byte) bool {
		return isAlpha(c) || (c >= '0' && c <= '9') || c == '_'
	}
	if !isAlpha(s[0]) {
		return false
	}
	if len(s) == 1 {
		return true
	}
	if !isAlphaNumOrUnderscore(s[len(s)-1]) {
		return false
	}
	for i := 1; i < len(s)-1; i++ {
		c := s[i]
		if !isAlphaNumOrUnderscore(c) && c != ',' && c != ':' {
			return false
		}
	}
	return true
}

// sanitizeConditionReason returns raw if it is a valid metav1.Condition.Reason,
// otherwise fallback.
func sanitizeConditionReason(raw, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	if isValidConditionReason(trimmed) {
		return trimmed
	}
	return fallback
}

func containerWaitingMessage(status corev1.ContainerStatus, fallback string) string {
	if status.State.Waiting != nil && status.State.Waiting.Message != "" {
		return status.State.Waiting.Message
	}
	if status.LastTerminationState.Terminated != nil {
		if msg := formatContainerFailure(status.Name, status.LastTerminationState.Terminated); msg != "" {
			return msg
		}
	}
	return fallback
}

// pendingStep picks the most informative StartingStep from the pod status.
// InitContainerStatuses are checked before ContainerStatuses so image pull or
// mount failures in devbox-init-install surface immediately.
func pendingStep(pod *corev1.Pod) (devpilotv1alpha1.StartingStep, string) {
	step, _, msg := podPendingDetail(pod)
	return step, msg
}

// podPendingDetail extracts the coarse StartingStep, a specific Ready condition
// reason (e.g. Unschedulable, ImagePullBackOff, CrashLoopBackOff), and a human
// readable message from a pending or unknown pod.
func podPendingDetail(pod *corev1.Pod) (devpilotv1alpha1.StartingStep, string, string) {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
			if cond.Reason == corev1.PodReasonUnschedulable {
				return devpilotv1alpha1.StartingStepAllocatingResources, corev1.PodReasonUnschedulable, "Waiting for a node: " + cond.Message
			}
		}
	}
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			if status.State.Waiting != nil {
				reason := status.State.Waiting.Reason
				switch reason {
				case "ErrImagePull", reasonImagePullBackOff, reasonInvalidImageName:
					return devpilotv1alpha1.StartingStepPullingImage,
						sanitizeConditionReason(reason, string(devpilotv1alpha1.StartingStepPullingImage)),
						containerWaitingMessage(status, "Pulling the base image")
				case reasonCrashLoopBackOff:
					return devpilotv1alpha1.StartingStepStartingContainers,
						reasonCrashLoopBackOff,
						containerWaitingMessage(status, "Container is in CrashLoopBackOff")
				case reasonCreateContainerConfigError, reasonCreateContainerError, reasonRunContainerError:
					return devpilotv1alpha1.StartingStepMountingStorage,
						sanitizeConditionReason(reason, string(devpilotv1alpha1.StartingStepMountingStorage)),
						containerWaitingMessage(status, "Waiting for container creation")
				}
			}
			if status.State.Terminated != nil && status.State.Terminated.ExitCode != 0 {
				term := status.State.Terminated
				return devpilotv1alpha1.StartingStepStartingContainers,
					sanitizeConditionReason(term.Reason, string(devpilotv1alpha1.StartingStepStartingContainers)),
					formatContainerFailure(status.Name, term)
			}
		}
	}
	if pod.Spec.NodeName != "" {
		return devpilotv1alpha1.StartingStepStartingContainers,
			string(devpilotv1alpha1.StartingStepStartingContainers),
			"Waiting for the devbox container to become ready"
	}
	return devpilotv1alpha1.StartingStepAllocatingResources,
		string(devpilotv1alpha1.StartingStepAllocatingResources),
		"Waiting for the pod to be scheduled"
}

// podNotReadyDetail extracts a specific Ready condition reason and message when
// a pod is in PodRunning phase but PodReady is false (for example during
// CrashLoopBackOff or OOMKilled restarts).
func podNotReadyDetail(pod *corev1.Pod) (string, string) {
	const defaultReason = string(devpilotv1alpha1.StartingStepStartingContainers)
	const defaultMessage = "Starting the devbox-init supervisor"
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			if status.State.Waiting != nil {
				reason := status.State.Waiting.Reason
				switch reason {
				case reasonCrashLoopBackOff, "ErrImagePull", reasonImagePullBackOff, "InvalidImageName",
					"CreateContainerConfigError", "CreateContainerError", "RunContainerError":
					return sanitizeConditionReason(reason, defaultReason),
						containerWaitingMessage(status, defaultMessage)
				}
			}
			if status.State.Terminated != nil && status.State.Terminated.ExitCode != 0 {
				term := status.State.Terminated
				return sanitizeConditionReason(term.Reason, defaultReason),
					formatContainerFailure(status.Name, term)
			}
		}
	}
	return defaultReason, defaultMessage
}

// podFailureReason extracts the most specific Ready condition reason for a
// PodFailed pod (such as OOMKilled or Evicted), falling back to PodFailed.
func podFailureReason(pod *corev1.Pod) string {
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			term := status.State.Terminated
			if term == nil {
				term = status.LastTerminationState.Terminated
			}
			if term != nil && term.Reason == reasonOOMKilled {
				return reasonOOMKilled
			}
		}
	}
	if pod.Status.Reason != "" {
		return sanitizeConditionReason(pod.Status.Reason, reasonPodFailed)
	}
	return reasonPodFailed
}

// podFailureMessage collects the most useful failure text from a pod, falling
// back to termination Reason and ExitCode when Message is empty (for example
// OOMKilled with exit code 137).
func podFailureMessage(pod *corev1.Pod) string {
	var parts []string
	if pod.Status.Message != "" {
		parts = append(parts, pod.Status.Message)
	}
	if pod.Status.Reason != "" {
		parts = append(parts, pod.Status.Reason)
	}
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			term := status.State.Terminated
			if term == nil {
				term = status.LastTerminationState.Terminated
			}
			if msg := formatContainerFailure(status.Name, term); msg != "" {
				parts = append(parts, msg)
			}
		}
	}
	if len(parts) == 0 {
		return "the devbox pod failed"
	}
	return strings.Join(parts, ": ")
}

func formatContainerFailure(name string, term *corev1.ContainerStateTerminated) string {
	if term == nil {
		return ""
	}
	if term.Message != "" {
		return name + ": " + term.Message
	}
	if term.Reason != "" {
		if term.ExitCode != 0 {
			return fmt.Sprintf("%s: %s (exit code %d)", name, term.Reason, term.ExitCode)
		}
		return name + ": " + term.Reason
	}
	if term.ExitCode != 0 {
		return fmt.Sprintf("%s: exited with code %d", name, term.ExitCode)
	}
	return ""
}

// containerResources derives the main container's ResourceRequirements.
//   - When spec.resources sets limits (and omits requests), limits are mirrored
//     to requests for Guaranteed QoS.
//   - When spec.resources is empty and the DevBox carries the configured
//     instance-type annotation/label, resources are left empty so a Pod-level
//     mutating webhook can inject the flavor shape.
//   - Otherwise, a 4 CPU / 8Gi memory default is applied for bare clusters.
func containerResources(box *devpilotv1alpha1.DevBox) corev1.ResourceRequirements {
	return containerResourcesWithConfig(Config{}, box)
}

func containerResourcesWithConfig(cfg Config, box *devpilotv1alpha1.DevBox) corev1.ResourceRequirements {
	spec := box.Spec.Resources
	hasLimits := len(spec.Limits) > 0
	hasRequests := len(spec.Requests) > 0
	if hasLimits || hasRequests {
		out := *spec.DeepCopy()
		if !hasRequests && hasLimits {
			out.Requests = out.Limits.DeepCopy()
		}
		return out
	}
	if instanceTypeHintWithConfig(cfg, box) != "" {
		return corev1.ResourceRequirements{}
	}
	defaults := corev1.ResourceList{
		corev1.ResourceCPU:    apiresource.MustParse("4"),
		corev1.ResourceMemory: apiresource.MustParse("8Gi"),
	}
	return corev1.ResourceRequirements{
		Limits:   defaults,
		Requests: defaults.DeepCopy(),
	}
}

// dockerEnabled reports whether the DevBox opts into in-container Docker support.
func dockerEnabled(box *devpilotv1alpha1.DevBox) bool {
	return box != nil && box.Spec.Docker != nil && box.Spec.Docker.Enabled
}

// dockerPersistent reports whether the DevBox opts into persistent block-backed
// Docker storage via spec.docker.dataDisk.
func dockerPersistent(box *devpilotv1alpha1.DevBox) bool {
	return dockerEnabled(box) && box.Spec.Docker.DataDisk != nil
}

// dockerDiskClaimName returns the persistent Docker data disk PVC name for box.
func dockerDiskClaimName(box *devpilotv1alpha1.DevBox) string {
	if box == nil {
		return ""
	}
	if box.Status.DockerDiskPVC != "" {
		return box.Status.DockerDiskPVC
	}
	return box.Name + DockerDiskPVCSuffix
}

// effectiveNodeSelectors merges operator-configured DockerNodeSelector with the
// DevBox's own nodeSelectors when Docker is enabled; operator placement wins on
// conflict so tenants cannot bypass Docker node isolation.
func (r *DevBoxReconciler) effectiveNodeSelectors(box *devpilotv1alpha1.DevBox) map[string]string {
	base := nodeSelectors(box)
	if !dockerEnabled(box) || len(r.Config.DockerNodeSelector) == 0 {
		return base
	}
	out := map[string]string{}
	maps.Copy(out, base)
	maps.Copy(out, r.Config.DockerNodeSelector)
	return out
}

// nodeSelectors merges the user's selector with the zone constraint implied by
// the spec. User entries win on conflict.
func nodeSelectors(box *devpilotv1alpha1.DevBox) map[string]string {
	out := map[string]string{}
	if box.Spec.Zone != "" {
		out[ZoneLabel] = box.Spec.Zone
	}
	maps.Copy(out, box.Spec.NodeSelector)
	if len(out) == 0 {
		return nil
	}
	return out
}

const (
	// LabelKueueQueueName is the standard Kueue queue label that operators may
	// opt into propagating via --allowed-pod-labels.
	LabelKueueQueueName = "kueue.x-k8s.io/queue-name"
	// LabelKueuePriorityClass is the standard Kueue priority class label that
	// operators may opt into propagating via --allowed-pod-labels.
	LabelKueuePriorityClass = "kueue.x-k8s.io/priority-class"
)

// filterAllowedMetadata returns a new map containing only keys in allowlist.
func filterAllowedMetadata(src map[string]string, allowlist map[string]struct{}) map[string]string {
	out := map[string]string{}
	if len(src) == 0 || len(allowlist) == 0 {
		return out
	}
	for k, v := range src {
		if _, ok := allowlist[k]; ok {
			out[k] = v
		}
	}
	return out
}

func podHasRebaseFlag(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	if pod.Annotations[devpilotv1alpha1.AnnotationOverlayReset] == annotationValueTrue {
		return true
	}
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		if c.Name != MainContainerName {
			continue
		}
		for _, arg := range c.Command {
			if arg == "--" {
				return false
			}
			if arg == "--rebase" {
				return true
			}
		}
	}
	return false
}

// podSpecHash fingerprints the rendered Pod template using the reconciler's
// Config (for Config-gated Pod attributes such as EnableRDMA).
func (r *DevBoxReconciler) podSpecHash(box *devpilotv1alpha1.DevBox, pvcName string, info ImageInfo) (string, error) {
	return specHashWithConfig(r.Config, box, pvcName, info)
}

// specHash fingerprints everything the pod template depends on. A change that
// cannot be applied in place replaces the pod; the root disk survives. Dynamic
// labels and annotations are excluded intentionally except for
// workspace.scclabs.dev/instance-type (and k8s.v1.cni.cncf.io/networks when
// RDMA is enabled), whose change must rebuild the pod.
func specHash(box *devpilotv1alpha1.DevBox, pvcName string, info ImageInfo) (string, error) {
	return specHashWithConfig(Config{}, box, pvcName, info)
}

type containerPortHash struct {
	Name string
	Port int32
}

func specHashWithConfig(cfg Config, box *devpilotv1alpha1.DevBox, pvcName string, info ImageInfo) (string, error) {
	sshOn := sshEnabled(box)
	rdmaOn := cfg.EnableRDMA && cfg.HasRDMARequest(containerResourcesWithConfig(cfg, box))
	payload := struct {
		Image       string
		Digest      string
		Entrypoint  []string
		Cmd         []string
		Command     []string
		Args        []string
		Env         []corev1.EnvVar
		PullSecrets []corev1.LocalObjectReference
		Resources   corev1.ResourceRequirements
		// ShmSizePercent, Affinity, and all v0.9.0 Pod-affecting fields are
		// omitted when unset so adding them never changes the hash of, and
		// therefore never restarts, existing DevBox pods on operator upgrade.
		ShmSizePercent *int32 `json:",omitempty"`
		InstanceType   string
		Volumes        []devpilotv1alpha1.DevBoxVolume
		NodeSelect     map[string]string
		Zone           string
		Tolerations    []corev1.Toleration
		Affinity       *corev1.Affinity `json:",omitempty"`
		InitImage      string
		PVC            string
		// SSH only records whether the server runs, never the keys themselves:
		// authorized_keys is read from the mounted secret per connection, so
		// editing the list must not replace a running pod.
		SSH                        bool
		Docker                     bool                                     `json:",omitempty"`
		DockerPVC                  string                                   `json:",omitempty"`
		DockerStorageLimit         string                                   `json:",omitempty"`
		AccessPorts                []containerPortHash                      `json:",omitempty"`
		WorkingDir                 string                                   `json:",omitempty"`
		EnvFrom                    []corev1.EnvFromSource                   `json:",omitempty"`
		ReadinessProbe             *devpilotv1alpha1.DevBoxProbe            `json:",omitempty"`
		StartupProbe               *devpilotv1alpha1.DevBoxProbe            `json:",omitempty"`
		Security                   *devpilotv1alpha1.DevBoxSecurity         `json:",omitempty"`
		PostCreateCommand          []string                                 `json:",omitempty"`
		PostStartCommand           []string                                 `json:",omitempty"`
		SSHShell                   string                                   `json:",omitempty"`
		SSHLocalForwardingDisabled bool                                     `json:",omitempty"`
		SSHAgentForwarding         bool                                     `json:",omitempty"`
		SSHReverseForwarding       bool                                     `json:",omitempty"`
		EnableRDMA                 bool                                     `json:",omitempty"`
		MultusNetworks             string                                   `json:",omitempty"`
		KubernetesAccess           *devpilotv1alpha1.DevBoxKubernetesAccess `json:",omitempty"`
	}{
		// ImageRef rather than spec.image: a pending rebase starts the pod from
		// the committed image before spec.image is updated to match.
		Image:                      info.ImageRef,
		Digest:                     info.Digest,
		Entrypoint:                 info.Entrypoint,
		Cmd:                        info.Cmd,
		Command:                    box.Spec.Command,
		Args:                       box.Spec.Args,
		Env:                        box.Spec.Env,
		PullSecrets:                box.Spec.ImagePullSecrets,
		Resources:                  box.Spec.Resources,
		ShmSizePercent:             box.Spec.ShmSizePercent,
		InstanceType:               instanceTypeHintWithConfig(cfg, box),
		Volumes:                    box.Spec.Volumes,
		NodeSelect:                 box.Spec.NodeSelector,
		Zone:                       box.Spec.Zone,
		Tolerations:                box.Spec.Tolerations,
		Affinity:                   box.Spec.Scheduling.Affinity,
		InitImage:                  "",
		PVC:                        pvcName,
		SSH:                        sshOn,
		Docker:                     dockerEnabled(box),
		DockerPVC:                  specHashDockerPVC(box),
		DockerStorageLimit:         specHashDockerStorageLimit(cfg, box),
		AccessPorts:                specHashAccessPorts(box),
		WorkingDir:                 strings.TrimSpace(box.Spec.WorkingDir),
		EnvFrom:                    box.Spec.EnvFrom,
		ReadinessProbe:             box.Spec.ReadinessProbe,
		StartupProbe:               box.Spec.StartupProbe,
		Security:                   box.Spec.Security,
		PostCreateCommand:          box.Spec.Lifecycle.PostCreateCommand,
		PostStartCommand:           box.Spec.Lifecycle.PostStartCommand,
		SSHShell:                   specHashSSHShell(box, sshOn),
		SSHLocalForwardingDisabled: sshOn && !box.Spec.Access.SSH.LocalPortForwardingEnabled(),
		SSHAgentForwarding:         sshOn && box.Spec.Access.SSH.AllowAgentForwarding,
		SSHReverseForwarding:       sshOn && box.Spec.Access.SSH.AllowReversePortForwarding,
		EnableRDMA:                 rdmaOn,
		MultusNetworks:             specHashMultusNetworks(rdmaOn, box),
		KubernetesAccess:           box.Spec.KubernetesAccess,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal pod spec: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8]), nil
}

func specHashSSHShell(box *devpilotv1alpha1.DevBox, sshOn bool) string {
	if !sshOn || box.Spec.Access.SSH == nil {
		return ""
	}
	return strings.TrimSpace(box.Spec.Access.SSH.Shell)
}

func specHashMultusNetworks(rdmaOn bool, box *devpilotv1alpha1.DevBox) string {
	if !rdmaOn || box == nil {
		return ""
	}
	return strings.TrimSpace(box.Annotations[AnnotationMultusNetworks])
}

func specHashDockerPVC(box *devpilotv1alpha1.DevBox) string {
	if !dockerPersistent(box) {
		return ""
	}
	return dockerDiskClaimName(box)
}

func specHashDockerStorageLimit(cfg Config, box *devpilotv1alpha1.DevBox) string {
	if !dockerEnabled(box) || dockerPersistent(box) {
		return ""
	}
	return cfg.EffectiveDockerStorageLimit()
}

func specHashAccessPorts(box *devpilotv1alpha1.DevBox) []containerPortHash {
	if box == nil || len(box.Spec.Access.Ports) == 0 {
		return nil
	}
	out := make([]containerPortHash, len(box.Spec.Access.Ports))
	for i, p := range box.Spec.Access.Ports {
		out[i] = containerPortHash{Name: p.Name, Port: p.Port}
	}
	return out
}

// podHash reads the spec fingerprint recorded on an existing pod. A pod
// created before this controller version has none, which forces one replace.
func podHash(pod *corev1.Pod) string {
	if pod.Annotations == nil {
		return ""
	}
	return pod.Annotations[AnnotationSpecHash]
}
