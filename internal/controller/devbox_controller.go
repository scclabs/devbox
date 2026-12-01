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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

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
}

// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=workspace.scclabs.dev,resources=instancetypes,verbs=get;list;watch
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
	if r.Images == nil {
		r.Images = RegistryResolver{}
	}

	original := box.DeepCopy()

	// The flavor seeds resources and scheduling constraints in memory only, so
	// a missing or broken reference fails the DevBox before any workload is
	// created instead of scheduling a pod with the wrong shape. The expanded
	// spec lives on a working copy: the user's spec is never rewritten.
	shape, err := r.resolveInstanceType(ctx, box)
	if err != nil {
		r.setFailed(ctx, box, "InstanceTypeUnavailable", err)
		r.settleMetering(box, timeNow())
		return ctrl.Result{}, r.patchStatus(ctx, original, box)
	}

	work := workloadBox(box, shape)
	result, err := r.reconcileLifecycle(ctx, work)
	// The workload path writes status on its copy; carry it back so the status
	// patch below persists phases, conditions and release countdowns.
	box.Status = work.Status
	log.V(1).Info("Reconciled DevBox", "phase", box.Status.Phase, "desiredState", box.Spec.DesiredState)

	// The ledger is settled first, after the lifecycle wrote the phase: a segment
	// opens as soon as the devbox is Running, so the idle check below judges the
	// current run rather than an empty ledger, and a segment closes in the same
	// status patch that moves the devbox to Stopped or Interrupted.
	now := timeNow()
	released := false
	r.settleMetering(box, now)

	// Idle shutdown runs after the pod is observed, so it only stops a devbox
	// that is actually running. The segment it just opened is closed here as
	// IdleTimeout, which is why the settle above must not be skipped when the
	// devbox is shut down on this pass.
	if r.shutdownIfIdle(ctx, box, now) {
		result = ctrl.Result{RequeueAfter: requeueWhileStarting}
	} else {
		released = r.settleRetention(box, now)
	}
	if wake := automationWake(box, now); wake > 0 && (result.RequeueAfter == 0 || wake < result.RequeueAfter) {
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
		return ctrl.Result{}, err
	}

	var result ctrl.Result
	switch {
	case box.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped:
		box.Status.SuspendedReason = devpilotv1alpha1.SuspendedReasonNone
		box.Status.SuspendedRestartAt = ""
		r.clearCondition(box, ConditionPreempted)
		result, err = r.reconcileStopped(ctx, box, pod)
	case box.Status.SuspendedReason != devpilotv1alpha1.SuspendedReasonNone:
		if box.Spec.RestartAt != box.Status.SuspendedRestartAt {
			box.Status.SuspendedReason = devpilotv1alpha1.SuspendedReasonNone
			box.Status.SuspendedRestartAt = ""
			result, err = r.reconcileRunning(ctx, box, pvc, pod)
		} else {
			result, err = r.reconcileStopped(ctx, box, pod)
		}
	default:
		result, err = r.reconcileRunning(ctx, box, pvc, pod)
	}
	if routeErr != nil && (result.RequeueAfter == 0 || result.RequeueAfter > requeueAfterRouteError) {
		result.RequeueAfter = requeueAfterRouteError
	}
	return result, err
}

// reconcileStopped deletes the pod and lands in Stopped once it is gone.
func (r *DevBoxReconciler) reconcileStopped(ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if err := r.deletePrepullPod(ctx, box); err != nil {
		return ctrl.Result{}, err
	}
	box.Status.PrepulledNode = ""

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
			if box.Status.SuspendedReason == devpilotv1alpha1.SuspendedReasonIdleTimeout {
				readyReason = reasonIdleTimeout
				if box.Status.Message == "" {
					box.Status.Message = "Suspended after idle timeout; update spec.restartAt or cycle spec.desiredState to resume"
				}
			} else {
				box.Status.Message = "Stopped; the GPU is released and the root disk is retained"
			}
			r.setCondition(box, ConditionReady, metav1ConditionFalse, readyReason, box.Status.Message)
			log.Info("DevBox stopped", "rootDiskPVC", box.Status.RootDiskPVC, "reason", readyReason)
		}
		return ctrl.Result{}, nil
	}

	box.Status.Phase = devpilotv1alpha1.PhaseStopping
	if box.Status.SuspendedReason != devpilotv1alpha1.SuspendedReasonIdleTimeout {
		box.Status.Message = "Waiting for the pod to terminate"
	}
	if !pod.DeletionTimestamp.IsZero() {
		return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
	}
	log.Info("Deleting DevBox pod", "pod", pod.Name)
	if err := r.Delete(ctx, pod, client.PropagationPolicy(metav1DeleteBackground)); err != nil && !isNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("delete pod %s: %w", pod.Name, err)
	}
	return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
}

// reconcileRunning starts the pod or reflects its progress into status.
func (r *DevBoxReconciler) reconcileRunning(ctx context.Context, box *devpilotv1alpha1.DevBox, pvc *corev1.PersistentVolumeClaim, pod *corev1.Pod) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// An interruption is a resting state, not a retry: relaunching in place
	// would fight the scheduler for the capacity that just went away. Bumping
	// spec.restartAt or cycling spec.desiredState leaves it.
	if message, reclaimed := r.reclaim(ctx, box, pod); reclaimed {
		podName := box.Status.PodName
		if pod != nil {
			podName = pod.Name
		}
		nodeName := box.Status.NodeName
		r.markInterrupted(box, "Preempted", message)
		if err := r.deletePod(ctx, podName, box.Namespace); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.deletePrepullPod(ctx, box); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("DevBox interrupted", "pod", podName, "node", nodeName, "reason", message)
		return ctrl.Result{}, nil
	}
	if box.Status.Phase == devpilotv1alpha1.PhaseInterrupted {
		if box.Spec.RestartAt != box.Status.SuspendedRestartAt {
			r.resumeInterrupted(box)
		} else {
			// A pod left behind by the interruption would otherwise be adopted on
			// the next start and metered as if it had never stopped.
			if pod != nil {
				if err := r.deletePod(ctx, pod.Name, box.Namespace); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
			}
			return ctrl.Result{}, nil
		}
	}

	if pvc.Status.Phase != corev1.ClaimBound {
		box.Status.Phase = devpilotv1alpha1.PhasePending
		box.Status.StartingStep = devpilotv1alpha1.StartingStepAllocatingResources
		box.Status.Message = "Waiting for the root disk claim to be bound"
		r.setCondition(box, ConditionRootDiskReady, metav1ConditionFalse, "Provisioning", box.Status.Message)
		return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
	}
	r.setCondition(box, ConditionRootDiskReady, metav1ConditionTrue, "Bound", "The root disk claim is bound")

	info, err := r.resolveImage(ctx, box)
	if err != nil {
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
		return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
	}

	desired, err := r.buildPod(ctx, box, pvc, info, rebase)
	if err != nil {
		r.setFailed(ctx, box, "PodSpecInvalid", err)
		return ctrl.Result{}, err
	}
	if podHash(pod) != desired.Annotations[AnnotationSpecHash] || (rebase && !podHasRebaseFlag(pod)) {
		box.Status.Phase = devpilotv1alpha1.PhaseStarting
		box.Status.Message = "Restarting the pod to apply the new spec"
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
			return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
		}
		box.Status.Phase = devpilotv1alpha1.PhaseRunning
		box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
		box.Status.ImageCacheState = devpilotv1alpha1.ImageCacheStateCacheHit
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
		box.Status.NonRunningSince = nil
		box.Status.ScheduledReleaseTime = nil
		box.Status.InterruptedAt = nil
		box.Status.SuspendedReason = devpilotv1alpha1.SuspendedReasonNone
		box.Status.SuspendedRestartAt = ""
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
	return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
}

// resolveImage resolves the base image once and refuses to continue when a tag
// now moves: the root disk was built on the pinned lower layer.
//
// A pending rebase is the sanctioned way past that: the next start runs on the
// committed image, clears upper/ and adopts its digest. The pin is not moved
// here, only once the pod that runs with --rebase is up.
func (r *DevBoxReconciler) resolveImageWithKeychain(ctx context.Context, box *devpilotv1alpha1.DevBox, image string) (ImageInfo, error) {
	switch res := r.Images.(type) {
	case RegistryResolver:
		if res.Keychain == nil {
			res.Keychain = r.imageKeychain(ctx, box)
		}
		return res.Resolve(ctx, image)
	case *RegistryResolver:
		if res != nil && res.Keychain != nil {
			return res.Resolve(ctx, image)
		}
		return (RegistryResolver{Keychain: r.imageKeychain(ctx, box)}).Resolve(ctx, image)
	default:
		return r.Images.Resolve(ctx, image)
	}
}

func (r *DevBoxReconciler) resolveImage(ctx context.Context, box *devpilotv1alpha1.DevBox) (ImageInfo, error) {
	if pending := box.Status.PendingRebaseImage; pending != "" {
		return r.resolveImageWithKeychain(ctx, box, pending)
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
		return ImageInfo{}, fmt.Errorf("image %q now resolves to %s but the root disk was created from %s; "+
			"commit it or reset the root disk before switching base images",
			box.Spec.Image, info.Digest, box.Status.ActiveImageDigest)
	}
	return info, nil
}

// consumeRebase adopts the pending image once the pod that ran with --rebase is
// up. Clearing upper/ is destructive, so it happens exactly once: the pending
// field and the spec image move together, and the status patch that follows
// makes the two writes durable in one reconcile.
func (r *DevBoxReconciler) consumeRebase(ctx context.Context, box *devpilotv1alpha1.DevBox, info ImageInfo) error {
	pending := box.Status.PendingRebaseImage
	box.Spec.Image = pending
	// A spec write bumps the generation, so the old object is the right base
	// for the merge patch.
	if err := r.Update(ctx, box); err != nil {
		return fmt.Errorf("adopt the rebased base image %s: %w", pending, err)
	}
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
	pod := &corev1.Pod{}
	name := types.NamespacedName{Namespace: box.Namespace, Name: box.Name + PodSuffix}
	if err := r.Get(ctx, name, pod); err != nil {
		return nil, client.IgnoreNotFound(fmt.Errorf("get pod %s: %w", name.Name, err))
	}
	return pod, nil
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
	builder := ctrl.NewControllerManagedBy(mgr).
		For(&devpilotv1alpha1.DevBox{}).
		Owns(&corev1.Pod{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(&corev1.Service{})
	// spec.instanceTypeRef is optional: watch flavors only when the workspace
	// API is installed, because an informer for an absent CRD never syncs.
	if _, err := mgr.GetRESTMapper().RESTMapping(instanceTypeGVK.GroupKind()); err == nil {
		flavor := &unstructured.Unstructured{}
		flavor.SetGroupVersionKind(instanceTypeGVK)
		builder = builder.Watches(flavor, handler.EnqueueRequestsFromMapFunc(r.devBoxesForInstanceType))
	}
	// Routes are watched only for the gateways the operator is configured to
	// use and only when their API is served, for the same reason: a route's
	// status turning Accepted is what moves AccessReady.
	for _, gvk := range r.ownedRouteKinds(mgr.GetRESTMapper()) {
		route := &unstructured.Unstructured{}
		route.SetGroupVersionKind(gvk)
		builder = builder.Owns(route)
	}
	return builder.Named("devbox").Complete(r)
}
