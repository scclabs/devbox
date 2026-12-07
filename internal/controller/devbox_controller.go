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
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/google/go-containerregistry/pkg/authn"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// DevBoxReconciler reconciles a DevBox object.
type DevBoxReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Config Config
	// Images resolves base image digests and configs; nil means
	// RegistryResolver, and tests inject a fake to stay offline.
	Images ImageResolver
	// Recorder publishes Events about interruptions. It is optional: the tests
	// build the reconciler by hand and the helpers skip a nil recorder.
	Recorder events.EventRecorder
	// APIReader reads straight from the API server, bypassing the informer
	// cache. A nil one falls back to Client, which is what the envtest suite
	// wants because its client does not cache.
	APIReader client.Reader
	// IdleChecker optionally verifies in-container CPU/GPU/IO/SSH activity
	// right before idleShutdownMinutes stops a running DevBox, preventing
	// false shutdowns of background tmux/GPU workloads.
	IdleChecker IdleChecker

	// UseFieldIndex enables O(1) indexed lookups via RegisterFieldIndexes.
	UseFieldIndex bool

	// MaxConcurrentReconciles controls worker concurrency; <=0 defaults to 10.
	MaxConcurrentReconciles int

	// pinnedImages caches ImageInfo by repo@digest. A digest is immutable, so
	// entries never go stale.
	pinnedImages sync.Map
}

// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes;grpcroutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=sshgw.scclabs.dev,resources=sshroutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=sshgw.scclabs.dev,resources=sshgateways,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get

// Reconcile drives one DevBox toward its desired state: spec.desiredState
// selects between the running and stopped halves of the state machine.
func (r *DevBoxReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	box := &devpilotv1alpha1.DevBox{}
	// The DevBox is read from the API server, not the informer cache: the pod
	// deletion that follows an interruption wakes the controller before the
	// cache has seen the status patch, and acting on that stale Running phase
	// would relaunch the pod the interruption just removed.
	if err := r.reader().Get(ctx, req.NamespacedName, box); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !box.DeletionTimestamp.IsZero() {
		// The pod and the claim carry owner references, so garbage collection
		// releases the disk without help from the controller.
		return ctrl.Result{}, nil
	}

	original := box.DeepCopy()

	result, err := r.reconcileLifecycle(ctx, box)
	log.V(1).Info("Reconciled DevBox", "phase", box.Status.Phase, "desiredState", box.Spec.DesiredState)

	// The ledger is settled first, after the lifecycle wrote the phase: a segment
	// opens as soon as the devbox is Running, so the idle check below judges the
	// current run rather than an empty ledger, and a segment closes in the same
	// status patch that moves the devbox to Stopped or Failed.
	now := timeNow()
	released := false
	r.settleMetering(ctx, box, now)

	// Idle shutdown runs after the pod is observed, so it only stops a devbox
	// that is actually running. The segment it just opened is closed here as
	// IdleTimeout, which is why the settle above must not be skipped when the
	// devbox is shut down on this pass.
	idleStopped, idleErr := r.shutdownIfIdle(ctx, box, now)
	if idleErr != nil {
		err = errors.Join(err, idleErr)
	} else if idleStopped {
		result = ctrl.Result{RequeueAfter: requeueWhileStarting}
	} else {
		released = r.settleRetention(box, now)
	}
	if wake := automationWake(box, now, r.Config.RetentionDays()); wake > 0 && (result.RequeueAfter == 0 || wake < result.RequeueAfter) {
		result.RequeueAfter = wake
	}
	if statusErr := r.patchStatus(ctx, original, box); statusErr != nil {
		return result, statusErr
	}
	if released {
		// The countdown is persisted before the devbox goes, so a release that
		// fails leaves an expired devbox behind instead of one that vanished.
		return result, r.releaseRetention(ctx, box, now)
	}
	return result, err
}

// reconcileLifecycle ensures the root disk claim, then drives the pod.
func (r *DevBoxReconciler) reconcileLifecycle(ctx context.Context, box *devpilotv1alpha1.DevBox) (ctrl.Result, error) {
	pvc, err := r.ensureRootDisk(ctx, box)
	if err != nil {
		if errors.Is(err, errRootDiskRestoreInProgress) {
			return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
		}
		if errors.Is(err, errResourceNotOwned) {
			r.setFailed(ctx, box, "ResourceConflict", err)
			return ctrl.Result{}, nil
		}
		reason := "RootDiskFailed"
		if errors.Is(err, errRootDiskStorageClassRequired) {
			reason = "RootDiskStorageClassRequired"
		}
		r.setFailed(ctx, box, reason, err)
		return ctrl.Result{}, err
	}
	if box.Status.RootDiskPVC != pvc.Name {
		box.Status.RootDiskPVC = pvc.Name
	}
	if pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName != "" {
		if box.Status.RootDisk == nil || box.Status.RootDisk.StorageClassName != *pvc.Spec.StorageClassName {
			box.Status.RootDisk = &devpilotv1alpha1.RootDiskStatus{
				StorageClassName: *pvc.Spec.StorageClassName,
			}
		}
	}
	if dockerPersistent(box) && r.Config.EnableDocker {
		if err := r.reconcileDockerDisk(ctx, box, pvc); err != nil {
			if errors.Is(err, errResourceNotOwned) {
				r.setFailed(ctx, box, "ResourceConflict", err)
				return ctrl.Result{}, nil
			}
			r.setFailed(ctx, box, "DockerDiskFailed", err)
			return ctrl.Result{}, err
		}
	}

	// The access Service outlives a stop: a northbound gateway binds its routes
	// to the stable name, so stopping and starting the devbox must not take the
	// Service away. status.serviceName tells that layer where to bind.
	if err := r.ensureAccessService(ctx, box); err != nil {
		r.setFailed(ctx, box, "AccessServiceFailed", err)
		return ctrl.Result{}, err
	}
	if len(accessServicePorts(box)) > 0 {
		box.Status.ServiceName = box.Name
	} else {
		box.Status.ServiceName = ""
	}

	// status.endpoints is the read contract for platforms: the operator owns
	// the routes and publishes the addresses they serve, so a platform only has
	// to watch the DevBox. A route failure is reported on AccessReady and
	// retried; it never holds the workload back.
	routeErr := r.reconcileRoutes(ctx, box)
	if routeErr != nil {
		logf.FromContext(ctx).Error(routeErr, "Failed to reconcile northbound routes")
	}

	pod, err := r.currentPod(ctx, box)
	if err != nil {
		if errors.Is(err, errResourceNotOwned) {
			r.setFailed(ctx, box, "ResourceConflict", err)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if err := r.ensureWorkloadRoleLabel(ctx, box, pod); err != nil {
		return ctrl.Result{}, err
	}

	var result ctrl.Result
	if box.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped {
		result, err = r.reconcileStopped(ctx, box, pod)
	} else {
		result, err = r.reconcileRunning(ctx, box, pvc, pod)
	}
	if routeErr != nil && (result.RequeueAfter == 0 || result.RequeueAfter > requeueAfterRouteError) {
		result.RequeueAfter = requeueAfterRouteError
	}
	return result, err
}

func (r *DevBoxReconciler) reconcileDockerDisk(
	ctx context.Context, box *devpilotv1alpha1.DevBox, rootDiskPVC *corev1.PersistentVolumeClaim,
) error {
	dockerPVC, err := r.ensureDockerDisk(ctx, box, rootDiskPVC)
	if err != nil {
		return err
	}
	if box.Status.DockerDiskPVC != dockerPVC.Name {
		box.Status.DockerDiskPVC = dockerPVC.Name
	}
	if dockerPVC.Spec.StorageClassName != nil && *dockerPVC.Spec.StorageClassName != "" {
		if box.Status.DockerDisk == nil || box.Status.DockerDisk.StorageClassName != *dockerPVC.Spec.StorageClassName {
			box.Status.DockerDisk = &devpilotv1alpha1.RootDiskStatus{
				StorageClassName: *dockerPVC.Spec.StorageClassName,
			}
		}
	}
	return nil
}

// reconcileStopped deletes the pod and lands in Stopped once it is gone.
func (r *DevBoxReconciler) reconcileStopped(ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if err := r.deletePrepullPod(ctx, box); err != nil {
		return ctrl.Result{}, err
	}
	box.Status.PrepulledNode = ""

	if box.Status.StopReason == devpilotv1alpha1.StopReasonNone {
		box.Status.StopReason = devpilotv1alpha1.StopReasonUserStopped
	}
	if box.Status.StopReason != devpilotv1alpha1.StopReasonPreempted {
		r.clearCondition(box, ConditionPreempted)
	}

	if pod == nil {
		if box.Status.Phase != devpilotv1alpha1.PhaseStopped {
			now := nowUTC()
			box.Status.Phase = devpilotv1alpha1.PhaseStopped
			box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
			box.Status.ImageCacheState = devpilotv1alpha1.ImageCacheStateNone
			box.Status.PodName = ""
			box.Status.NodeName = ""
			box.Status.StoppedAt = &now
			if box.Status.NonRunningSince == nil {
				box.Status.NonRunningSince = &now
			}
			readyReason := "Stopped"
			switch box.Status.StopReason {
			case devpilotv1alpha1.StopReasonIdleTimeout:
				readyReason = reasonIdleTimeout
				if box.Status.Message == "" {
					box.Status.Message = "Stopped after idle timeout; set spec.desiredState=Running to resume"
				}
			case devpilotv1alpha1.StopReasonPreempted:
				readyReason = "Preempted"
				if box.Status.Message == "" {
					box.Status.Message = "Stopped after preemption; the root disk is retained"
				}
			default:
				box.Status.Message = "Stopped; the GPU is released and the root disk is retained"
			}
			r.setCondition(box, ConditionReady, metav1ConditionFalse, readyReason, box.Status.Message)
			log.Info("DevBox stopped", "rootDiskPVC", box.Status.RootDiskPVC, "reason", readyReason)
		}
		return ctrl.Result{}, nil
	}

	box.Status.Phase = devpilotv1alpha1.PhaseStopping
	if box.Status.StopReason == devpilotv1alpha1.StopReasonUserStopped {
		box.Status.Message = "Waiting for the pod to terminate"
	}
	if !pod.DeletionTimestamp.IsZero() {
		return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
	}
	if !isOwnedByDevBox(pod, box) {
		r.setFailed(ctx, box, "ResourceConflict", fmt.Errorf("%w: pod %s/%s", errResourceNotOwned, pod.Namespace, pod.Name))
		return ctrl.Result{}, nil
	}
	log.Info("Deleting DevBox pod", "pod", pod.Name)
	if err := r.Delete(ctx, pod, client.PropagationPolicy(metav1DeleteBackground)); err != nil && !isNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("delete pod %s: %w", pod.Name, err)
	}
	return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
}

// handlePreemption transitions a reclaimed DevBox to Stopped via SSA and cleans
// up its pods. It returns handled=true when preemption took place.
func (r *DevBoxReconciler) handlePreemption(ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod) (bool, error) {
	message, reclaimed := r.reclaim(ctx, box, pod)
	if !reclaimed {
		return false, nil
	}
	if err := r.setDesiredStateStopped(ctx, box); err != nil {
		return true, err
	}
	podName := box.Status.PodName
	if pod != nil {
		podName = pod.Name
	}
	nodeName := box.Status.NodeName
	r.markPreempted(box, "Preempted", message)
	if err := r.deleteOwnedPod(ctx, box, podName); err != nil && !errors.Is(err, errResourceNotOwned) {
		return true, err
	}
	if err := r.deletePrepullPod(ctx, box); err != nil {
		return true, err
	}
	logf.FromContext(ctx).Info("DevBox preempted", "pod", podName, "node", nodeName, "reason", message)
	return true, nil
}

// reconcileRunning starts the pod or reflects its progress into status.
func (r *DevBoxReconciler) reconcileRunning(ctx context.Context, box *devpilotv1alpha1.DevBox, pvc *corev1.PersistentVolumeClaim, pod *corev1.Pod) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Preemption is a resting state, not a blind retry: relaunching in place
	// would fight the scheduler for the capacity that just went away. Transition
	// spec.desiredState to Stopped via SSA and mark stopReason=Preempted so the
	// user explicitly decides when to start it again.
	if handled, err := r.handlePreemption(ctx, box, pod); handled {
		return ctrl.Result{}, err
	}
	// Starting (or resuming) clears any previous stop reason and preemption
	// condition so a later manual stop is recorded as UserStopped.
	box.Status.StopReason = devpilotv1alpha1.StopReasonNone
	r.clearCondition(box, ConditionPreempted)

	if dockerEnabled(box) && !r.Config.EnableDocker {
		if err := r.deletePrepullPod(ctx, box); err != nil {
			return ctrl.Result{}, err
		}
		r.setFailed(ctx, box, "DockerDisabled", errDockerDisabled)
		return ctrl.Result{}, nil
	}

	if pvc.Status.Phase != corev1.ClaimBound {
		// startingStep only describes a Starting devbox; the message and the
		// RootDiskReady condition carry the detail while it is Pending.
		box.Status.Phase = devpilotv1alpha1.PhasePending
		box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
		box.Status.Message = "Waiting for the root disk claim to be bound"
		r.setCondition(box, ConditionRootDiskReady, metav1ConditionFalse, "Provisioning", box.Status.Message)
		return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
	}
	r.setCondition(box, ConditionRootDiskReady, metav1ConditionTrue, "Bound", "The root disk claim is bound")

	info, err := r.resolveImage(ctx, box)
	if err != nil {
		// A registry outage must not fail a devbox whose pod is already up:
		// the pod keeps running and the resolve is retried with backoff.
		if pod != nil && !errors.Is(err, errImageDigestMismatch) {
			logf.FromContext(ctx).Error(err, "Failed to resolve the base image, retrying", "image", box.Spec.Image)
			return ctrl.Result{}, err
		}
		r.setFailed(ctx, box, "ImageResolutionFailed", err)
		return ctrl.Result{}, err
	}
	if info.TotalSizeBytes > 0 {
		box.Status.ImageSizeBytes = info.TotalSizeBytes
	}

	// A pending rebase switches the base image and clears upper/ on this start,
	// so the pod runs devbox-init with --rebase. The flag is derived from
	// status on every reconcile, never from spec, so it survives a failed
	// image pull without ever landing in the spec hash.
	rebase := box.Status.PendingRebaseImage != ""

	// The host key must exist before the pod starts, because the pod mounts it
	// and a missing volume keeps the container in ContainerCreating.
	if sshEnabled(box) {
		if _, err := r.ensureSSHSecret(ctx, box); err != nil {
			r.setFailed(ctx, box, "SSHKeyFailed", err)
			return ctrl.Result{}, err
		}
	}

	if pod == nil {
		summary, cacheErr := r.inspectImageCache(ctx, box, info, "")
		if cacheErr != nil {
			return ctrl.Result{}, cacheErr
		}
		done, prepullRes, prepullErr := r.reconcilePrepull(ctx, box, info, summary)
		if prepullErr != nil || !done {
			return prepullRes, prepullErr
		}

		desired, err := r.buildPod(ctx, box, pvc, info, rebase)
		if err != nil {
			r.setFailed(ctx, box, "PodSpecInvalid", err)
			return ctrl.Result{}, err
		}
		log.Info("Creating DevBox pod", "pod", desired.Name)
		if err := r.Create(ctx, desired); err != nil && !isAlreadyExists(err) {
			if isQuotaExceeded(err) {
				r.setQuotaExceeded(ctx, box, desired.Name, err)
				return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
			}
			r.setFailed(ctx, box, "PodCreateFailed", err)
			return ctrl.Result{}, fmt.Errorf("create pod %s: %w", desired.Name, err)
		}
		box.Status.PodName = desired.Name
		box.Status.Phase = devpilotv1alpha1.PhaseStarting
		box.Status.StartingStep = devpilotv1alpha1.StartingStepPullingImage
		box.Status.ImageCacheState = classifyImageCacheState(box, nil, summary)
		box.Status.Message = "Pulling the base image"
		r.setCondition(box, ConditionReady, metav1ConditionFalse, string(box.Status.StartingStep), box.Status.Message)
		return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
	}

	hash, err := specHash(box, pvc.Name, info)
	if err != nil {
		r.setFailed(ctx, box, "PodSpecInvalid", err)
		return ctrl.Result{}, err
	}
	if podHash(pod) != hash || (rebase && !podHasRebaseFlag(pod)) {
		if err := r.validateExtraVolumes(ctx, box); err != nil {
			r.setFailed(ctx, box, "PodSpecInvalid", err)
			return ctrl.Result{}, err
		}
		box.Status.Phase = devpilotv1alpha1.PhaseStarting
		box.Status.Message = "Restarting the pod to apply the new spec"
		r.setCondition(box, ConditionReady, metav1ConditionFalse, "Restarting", box.Status.Message)
		if pod.DeletionTimestamp.IsZero() {
			log.Info("Replacing outdated DevBox pod", "pod", pod.Name)
			if err := r.Delete(ctx, pod, client.PropagationPolicy(metav1DeleteBackground)); err != nil && !isNotFound(err) {
				return ctrl.Result{}, fmt.Errorf("delete outdated pod %s: %w", pod.Name, err)
			}
		}
		return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
	}

	return r.observePod(ctx, box, pod, info)
}

// observePod maps the pod's state into the DevBox phase.
func (r *DevBoxReconciler) observePod(ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod, info ImageInfo) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	box.Status.PodName = pod.Name
	if pod.Spec.NodeName != "" {
		box.Status.NodeName = pod.Spec.NodeName
	}

	// A pod on its way out (Restart, a manual delete) usually ends Failed or
	// Succeeded once its process gets SIGTERM. That is a replacement in
	// progress, not a failure: reporting it as Starting keeps the metering
	// segment open instead of closing it as NodeFailure. Node loss and eviction
	// are caught earlier by reclaim.
	if !pod.DeletionTimestamp.IsZero() {
		box.Status.Phase = devpilotv1alpha1.PhaseStarting
		box.Status.StartingStep = devpilotv1alpha1.StartingStepAllocatingResources
		box.Status.Message = "Waiting for the previous pod to terminate"
		r.setCondition(box, ConditionReady, metav1ConditionFalse, "Restarting", box.Status.Message)
		return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
	}

	switch pod.Status.Phase {
	case corev1.PodRunning:
		// devbox-init cleared upper/ before this container started, so the
		// root disk now belongs to the committed image. The spec moves to it
		// in the same reconcile the pin does, so a recycled pod can never run
		// --rebase twice for the same commit.
		if box.Status.PendingRebaseImage != "" {
			if err := r.consumeRebase(ctx, box, info); err != nil {
				return ctrl.Result{}, err
			}
		}
		if !podReady(pod) {
			box.Status.Phase = devpilotv1alpha1.PhaseStarting
			box.Status.StartingStep = devpilotv1alpha1.StartingStepStartingContainers
			box.Status.Message = "Starting the devbox-init supervisor"
			r.setCondition(box, ConditionReady, metav1ConditionFalse, string(box.Status.StartingStep), box.Status.Message)
			return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
		}
		box.Status.Phase = devpilotv1alpha1.PhaseRunning
		box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
		// imageCacheState records how this start obtained the image, so the
		// value classified while starting is kept; only a pod adopted without
		// one (it was already up) is reported as a cache hit.
		if box.Status.ImageCacheState == devpilotv1alpha1.ImageCacheStateNone {
			box.Status.ImageCacheState = devpilotv1alpha1.ImageCacheStateCacheHit
		}
		if pod.Spec.NodeName != "" {
			box.Status.LastNodeName = pod.Spec.NodeName
		}
		box.Status.PrepulledNode = ""
		if box.Status.PrepullPodName != "" {
			if err := r.deletePrepullPod(ctx, box); err != nil {
				return ctrl.Result{}, err
			}
		}
		box.Status.Message = ""
		box.Status.StoppedAt = nil
		box.Status.StopReason = devpilotv1alpha1.StopReasonNone
		box.Status.NonRunningSince = nil
		box.Status.ScheduledReleaseTime = nil
		r.clearCondition(box, ConditionPreempted)
		// Running is the one thing that resets the retention countdown, so the
		// warnings it produced no longer apply.
		r.clearCondition(box, ConditionRetentionExpiring)
		r.setCondition(box, ConditionReady, metav1ConditionTrue, "PodReady", "The devbox is running on "+pod.Spec.NodeName)
		log.Info("DevBox running", "pod", pod.Name, "node", pod.Spec.NodeName)
		return ctrl.Result{}, nil
	case corev1.PodFailed:
		r.setFailed(ctx, box, "PodFailed", fmt.Errorf("%s", podFailureMessage(pod)))
		return ctrl.Result{}, nil
	case corev1.PodSucceeded:
		r.setFailed(ctx, box, "PodExited",
			fmt.Errorf("the devbox command exited successfully; set spec.command to a long running process"))
		return ctrl.Result{}, nil
	case corev1.PodPending, corev1.PodUnknown:
	}

	step, message := pendingStep(pod)
	box.Status.Phase = devpilotv1alpha1.PhaseStarting
	box.Status.StartingStep = step
	if summary, err := r.inspectImageCache(ctx, box, info, pod.Spec.NodeName); err == nil {
		box.Status.ImageCacheState = classifyImageCacheState(box, pod, summary)
	}
	box.Status.Message = message
	r.setCondition(box, ConditionReady, metav1ConditionFalse, string(step), message)
	return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
}

// resolveImage resolves the base image once and refuses to continue when a tag
// now moves: the root disk was built on the pinned lower layer.
//
// A pending rebase is the sanctioned way past that: the next start runs on the
// committed image, clears upper/ and adopts its digest. The pin is not moved
// here, only once the pod that runs with --rebase is up.
func (r *DevBoxReconciler) imageResolver() ImageResolver {
	if r.Images != nil {
		return r.Images
	}
	return RegistryResolver{}
}

func (r *DevBoxReconciler) resolveImageWithKeychain(ctx context.Context, box *devpilotv1alpha1.DevBox, image string) (ImageInfo, error) {
	return resolveWithKeychain(ctx, r.imageResolver(), image, func() authn.Keychain {
		return r.imageKeychain(ctx, box)
	})
}

func (r *DevBoxReconciler) resolveImage(ctx context.Context, box *devpilotv1alpha1.DevBox) (ImageInfo, error) {
	if pending := box.Status.PendingRebaseImage; pending != "" {
		return r.resolveImageWithKeychain(ctx, box, pending)
	}
	// Once the digest is pinned the image is read by digest, so a tag that
	// moved on in the registry cannot fail a devbox that keeps its image. The
	// result is immutable and cached, so a steady-state reconcile does not
	// depend on the registry at all.
	if pinned := box.Status.ActiveImageDigest; pinned != "" && box.Status.ActiveImage == box.Spec.Image {
		return r.resolvePinnedImage(ctx, box, pinned)
	}
	info, err := r.resolveImageWithKeychain(ctx, box, box.Spec.Image)
	if err != nil {
		return ImageInfo{}, err
	}
	if box.Status.ActiveImageDigest == "" {
		box.Status.ActiveImageDigest = info.Digest
		box.Status.ActiveImage = box.Spec.Image
		return info, nil
	}
	if box.Status.ActiveImageDigest != info.Digest {
		return ImageInfo{}, fmt.Errorf("%w: image %q now resolves to %s but the root disk was created from %s; "+
			"commit it or reset the root disk before switching base images",
			errImageDigestMismatch, box.Spec.Image, info.Digest, box.Status.ActiveImageDigest)
	}
	return info, nil
}

// errImageDigestMismatch marks a spec image that no longer matches the root
// disk. Unlike a registry outage it is a user error, so it fails the devbox.
var errImageDigestMismatch = errors.New("base image changed")

// resolvePinnedImage reads the pinned digest of spec.image. ImageRef keeps the
// tag the user wrote, so the spec hash of a running pod does not change.
func (r *DevBoxReconciler) resolvePinnedImage(ctx context.Context, box *devpilotv1alpha1.DevBox, digest string) (ImageInfo, error) {
	ref := pinnedImageRef(box.Spec.Image, digest)
	if cached, ok := r.pinnedImages.Load(ref); ok {
		info := cached.(ImageInfo)
		info.ImageRef = box.Spec.Image
		info.Digest = digest
		return info, nil
	}
	info, err := r.resolveImageWithKeychain(ctx, box, ref)
	if err != nil {
		return ImageInfo{}, err
	}
	info.ImageRef = box.Spec.Image
	info.Digest = digest
	r.pinnedImages.Store(ref, info)
	return info, nil
}

// consumeRebase adopts the pending image once the pod that ran with --rebase is
// up. Clearing upper/ is destructive, so it happens exactly once: the pending
// field and the spec image move together, and the status patch that follows
// makes the two writes durable in one reconcile.
func (r *DevBoxReconciler) consumeRebase(ctx context.Context, box *devpilotv1alpha1.DevBox, info ImageInfo) error {
	pending := box.Status.PendingRebaseImage
	specCopy := box.DeepCopy()
	specCopy.Spec.Image = pending
	// Update on a copy so controller-runtime's response unmarshal does not
	// overwrite the in-memory box.Status mutations made earlier in reconcile.
	if err := r.Update(ctx, specCopy); err != nil {
		return fmt.Errorf("adopt the rebased base image %s: %w", pending, err)
	}
	box.Spec.Image = specCopy.Spec.Image
	box.Generation = specCopy.Generation
	box.ResourceVersion = specCopy.ResourceVersion
	box.Status.ActiveImage = info.ImageRef
	box.Status.ActiveImageDigest = info.Digest
	box.Status.RebaseCount++
	box.Status.PendingRebaseImage = ""
	logf.FromContext(ctx).Info("Rebased the root disk",
		"image", info.ImageRef, "digest", info.Digest, "rebaseCount", box.Status.RebaseCount)
	return nil
}

// currentPod returns the pod owned by the DevBox, or nil.
func (r *DevBoxReconciler) currentPod(ctx context.Context, box *devpilotv1alpha1.DevBox) (*corev1.Pod, error) {
	return findDevBoxPod(ctx, r.Client, box)
}

// reader returns the client the reconciler reads DevBoxes with: the direct API
// reader when the manager provided one, the injected client otherwise.
func (r *DevBoxReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// SetupWithManager sets up the controller with the Manager.
func (r *DevBoxReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder("devbox")
	}
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if err := RegisterFieldIndexes(context.Background(), mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("register field indexes: %w", err)
	}
	r.UseFieldIndex = true

	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&devpilotv1alpha1.DevBox{}, builder.WithPredicates(devBoxForPredicate())).
		Owns(&corev1.Pod{}, builder.WithPredicates(devBoxPodPredicate())).
		Owns(&corev1.PersistentVolumeClaim{}, builder.WithPredicates(devBoxPVCPredicate())).
		Owns(&corev1.Service{}, builder.WithPredicates(devBoxServicePredicate()))
	// Routes are watched only for the gateways the operator is configured to
	// use and only when their API is served, for the same reason: a route's
	// status turning Accepted is what moves AccessReady.
	for _, gvk := range r.ownedRouteKinds(mgr.GetRESTMapper()) {
		route := &unstructured.Unstructured{}
		route.SetGroupVersionKind(gvk)
		ctrlBuilder = ctrlBuilder.Owns(route)
	}
	return ctrlBuilder.
		WithOptions(controller.Options{MaxConcurrentReconciles: effectiveMaxConcurrentReconciles(r.MaxConcurrentReconciles)}).
		Named("devbox").
		Complete(r)
}

func devBoxForPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return true
			}
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
				return true
			}
			if e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero() {
				return true
			}
			if !equality.Semantic.DeepEqual(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()) {
				return true
			}
			if !equality.Semantic.DeepEqual(e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations()) {
				return true
			}
			oldBox, okOld := e.ObjectOld.(*devpilotv1alpha1.DevBox)
			newBox, okNew := e.ObjectNew.(*devpilotv1alpha1.DevBox)
			if !okOld || !okNew {
				return true
			}
			if oldBox.Status.Phase != newBox.Status.Phase && newBox.Status.Phase == devpilotv1alpha1.PhasePending {
				return true
			}
			return oldBox.Status.PendingRebaseImage != newBox.Status.PendingRebaseImage
		},
	}
}

func devBoxPodPredicate() predicate.Predicate {
	return predicate.Funcs{
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPod, okOld := e.ObjectOld.(*corev1.Pod)
			newPod, okNew := e.ObjectNew.(*corev1.Pod)
			if !okOld || !okNew {
				return true
			}
			return oldPod.DeletionTimestamp.IsZero() != newPod.DeletionTimestamp.IsZero() ||
				oldPod.Status.Phase != newPod.Status.Phase ||
				oldPod.Status.Reason != newPod.Status.Reason ||
				oldPod.Spec.NodeName != newPod.Spec.NodeName ||
				podHash(oldPod) != podHash(newPod) ||
				!equality.Semantic.DeepEqual(oldPod.Status.Conditions, newPod.Status.Conditions) ||
				!equality.Semantic.DeepEqual(oldPod.Status.InitContainerStatuses, newPod.Status.InitContainerStatuses) ||
				!equality.Semantic.DeepEqual(oldPod.Status.ContainerStatuses, newPod.Status.ContainerStatuses)
		},
	}
}

func devBoxPVCPredicate() predicate.Predicate {
	return predicate.Funcs{
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPVC, okOld := e.ObjectOld.(*corev1.PersistentVolumeClaim)
			newPVC, okNew := e.ObjectNew.(*corev1.PersistentVolumeClaim)
			if !okOld || !okNew {
				return true
			}
			return oldPVC.DeletionTimestamp.IsZero() != newPVC.DeletionTimestamp.IsZero() ||
				oldPVC.Status.Phase != newPVC.Status.Phase ||
				!equality.Semantic.DeepEqual(oldPVC.Spec.Resources, newPVC.Spec.Resources) ||
				!equality.Semantic.DeepEqual(oldPVC.Status.Capacity, newPVC.Status.Capacity)
		},
	}
}

func devBoxServicePredicate() predicate.Predicate {
	return predicate.Funcs{
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSvc, okOld := e.ObjectOld.(*corev1.Service)
			newSvc, okNew := e.ObjectNew.(*corev1.Service)
			if !okOld || !okNew {
				return true
			}
			return oldSvc.DeletionTimestamp.IsZero() != newSvc.DeletionTimestamp.IsZero() ||
				!equality.Semantic.DeepEqual(oldSvc.Spec.Selector, newSvc.Spec.Selector) ||
				!equality.Semantic.DeepEqual(oldSvc.Spec.Ports, newSvc.Spec.Ports)
		},
	}
}
