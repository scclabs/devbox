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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/metering"
)

const (
	reasonImageRegistryForbidden = "ImageRegistryForbidden"
	reasonTemplateNotFound       = "TemplateNotFound"

	maxPinnedImageEntries = 16_384
	maxRVFenceEntries     = 16_384
	rvFenceTTL            = 30 * time.Second
)

type rvFenceEntry struct {
	rv        string
	rvNum     uint64
	hasNum    bool
	expiresAt time.Time
}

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
	// DiagnosticsChecker optionally samples in-container root disk utilization,
	// cgroup OOM kills, and live accelerator activity into status.diagnostics.
	DiagnosticsChecker DiagnosticsChecker
	// DiagnosticsPool executes runtime diagnostics probes asynchronously off the
	// reconcile goroutines. Nil falls back to synchronous DiagnosticsChecker.
	DiagnosticsPool *DiagnosticsPool
	// MeteringDispatcher drains status.pendingSegments asynchronously into an
	// external metering sink. Nil disables external delivery.
	MeteringDispatcher *metering.Dispatcher
	// NodeIndex provides O(1) image locality lookups across cluster nodes. Nil
	// falls back to listing nodes from the cache.
	NodeIndex *NodeImageIndex

	// UseFieldIndex enables O(1) indexed lookups via RegisterFieldIndexes.
	UseFieldIndex bool

	// MaxConcurrentReconciles controls worker concurrency; <=0 defaults to 10.
	MaxConcurrentReconciles int

	// pinnedImages caches ImageInfo by arch|repo@digest with a fixed LRU cap.
	pinnedImagesOnce   sync.Once
	pinnedImages       *boundedLRU[string, ImageInfo]
	imageResolveFlight inFlightGroup[ImageInfo]

	// rvFence tracks recent writes per DevBox so cache-first Reconcile reads
	// fall back to APIReader only when the informer cache lags our own write.
	rvFenceOnce sync.Once
	rvFence     *boundedLRU[types.NamespacedName, rvFenceEntry]

	// preemptedPods records pods observed with DisruptionTarget/TerminationTarget
	// or Evicted/Preempted status in the watch stream so fast Kueue/scheduler
	// deletions cannot race ahead of Reconcile and trigger a pod recreation.
	preemptedPodsOnce sync.Once
	preemptedPods     *boundedLRU[types.NamespacedName, preemptedPodEntry]

	// sshSecretHashes caches the verified authorized_keys digest and host public
	// key per DevBox so steady-state Running reconciles perform zero uncached
	// Secret GETs.
	sshSecretHashesOnce sync.Once
	sshSecretHashes     *boundedLRU[sshSecretCacheKey, sshSecretCacheEntry]

	// portAuthSecrets caches verified managed port-auth Secret state per DevBox
	// so steady-state reconciles avoid uncached Secret GET/LIST scans.
	portAuthCacheOnce sync.Once
	portAuthCache     *boundedLRU[types.UID, portAuthCacheEntry]

	// wakeGrantMu serializes in-process updates to the shared ReferenceGrant
	// permitting cross-namespace HTTPRoutes to target the WakeServer Service.
	wakeGrantMu sync.Mutex

	// routeCache holds short-TTL singleflight caches for SSH gateway trusted
	// keys, SSHGateway addresses, and TCP Gateway endpoint info.
	routeCacheOnce sync.Once
	routeCache     *routeMetadataCache
}

func (r *DevBoxReconciler) pinnedImageCache() *boundedLRU[string, ImageInfo] {
	r.pinnedImagesOnce.Do(func() {
		r.pinnedImages = newBoundedLRU[string, ImageInfo](maxPinnedImageEntries)
	})
	return r.pinnedImages
}

func (r *DevBoxReconciler) rvFenceCache() *boundedLRU[types.NamespacedName, rvFenceEntry] {
	r.rvFenceOnce.Do(func() {
		r.rvFence = newBoundedLRU[types.NamespacedName, rvFenceEntry](maxRVFenceEntries)
	})
	return r.rvFence
}

// RecordRVFence records the ResourceVersion of a DevBox after an out-of-band
// status patch (e.g. from DiagnosticsPool) so cache-first reads fence properly.
func (r *DevBoxReconciler) RecordRVFence(box *devpilotv1alpha1.DevBox) {
	r.recordRVFence(box)
}

func (r *DevBoxReconciler) recordRVFence(box *devpilotv1alpha1.DevBox) {
	if r == nil || box == nil || box.ResourceVersion == "" {
		return
	}
	now := timeNow()
	entry := rvFenceEntry{
		rv:        box.ResourceVersion,
		expiresAt: now.Add(rvFenceTTL),
	}
	if n, err := strconv.ParseUint(box.ResourceVersion, 10, 64); err == nil {
		entry.rvNum = n
		entry.hasNum = true
	}
	r.rvFenceCache().Update(client.ObjectKeyFromObject(box), func(prev rvFenceEntry, exists bool) (rvFenceEntry, bool) {
		if exists && !now.After(prev.expiresAt) && prev.hasNum && entry.hasNum && entry.rvNum < prev.rvNum {
			return prev, false
		}
		return entry, true
	})
}

func (r *DevBoxReconciler) rvFenceStale(key types.NamespacedName, gotRV string) bool {
	if r == nil {
		return false
	}
	cache := r.rvFenceCache()
	entry, ok := cache.Get(key)
	if !ok {
		return false
	}
	if timeNow().After(entry.expiresAt) {
		cache.Delete(key)
		return false
	}
	if entry.hasNum {
		if gotNum, err := strconv.ParseUint(gotRV, 10, 64); err == nil {
			if gotNum >= entry.rvNum {
				cache.Delete(key)
				return false
			}
			return true
		}
	}
	if gotRV == entry.rv {
		cache.Delete(key)
		return false
	}
	return true
}

func (r *DevBoxReconciler) getDevBoxFresh(ctx context.Context, key types.NamespacedName, box *devpilotv1alpha1.DevBox) error {
	if err := r.Get(ctx, key, box); err != nil {
		return err
	}
	if r.APIReader != nil && r.rvFenceStale(key, box.ResourceVersion) {
		live := &devpilotv1alpha1.DevBox{}
		if err := r.APIReader.Get(ctx, key, live); err != nil {
			return err
		}
		*box = *live
	}
	return nil
}

// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes/finalizers,verbs=update
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=imageprewarms,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;create;update;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// Northbound HTTP/gRPC and SSH routing is opt-in (--access-http-gateway,
// --access-ssh-gateway). Cluster-scoped write on gateway.networking.k8s.io
// httproutes/grpcroutes and sshgw.scclabs.dev sshroutes/sshgateways is therefore
// NOT part of manager-role: it is granted by the opt-in kustomize components
// config/rbac/optional/http-gateway and config/rbac/optional/ssh-gateway, which
// mirror the Helm gates access.httpGateway and access.sshGateway.
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get

// Reconcile drives one DevBox toward its desired state: spec.desiredState
// selects between the running and stopped halves of the state machine.
func (r *DevBoxReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	box := &devpilotv1alpha1.DevBox{}
	// Read cache-first for zero API server reads in steady state, falling back
	// to APIReader only when rvFence detects the cache lags our own recent write.
	if err := r.getDevBoxFresh(ctx, req.NamespacedName, box); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !box.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.handleDeletion(ctx, req.NamespacedName, box)
	}

	ctx, meteringDeltas := withMeteringCollector(ctx)

	effective, err := ResolveEffectiveDevBox(ctx, r.Client, box)
	if err != nil {
		return r.handleTemplateResolutionError(ctx, req.NamespacedName, box, meteringDeltas, err)
	}
	if err := r.reconcileDeletionProtectionFinalizer(ctx, box, effective); err != nil {
		return ctrl.Result{}, err
	}
	if effective != box {
		effective.Finalizers = box.Finalizers
		effective.ResourceVersion = box.ResourceVersion
	}

	original := box.DeepCopy()

	result, pod, err := r.reconcileLifecycle(ctx, effective)
	reconciledGen := effective.Generation
	log.V(1).Info("Reconciled DevBox", "phase", effective.Status.Phase, "desiredState", effective.Spec.DesiredState)
	if pod == nil && effective.Status.Phase == devpilotv1alpha1.PhaseFailed {
		if livePod, podErr := r.currentPod(ctx, effective); podErr == nil {
			pod = livePod
		}
	}

	// The ledger is settled first, after the lifecycle wrote the phase: a segment
	// opens as soon as the devbox is Running, so the idle check below judges the
	// current run rather than an empty ledger, and a segment closes in the same
	// status patch that moves the devbox to Stopped or Failed (unless a live Pod
	// is still running).
	now := timeNow()
	released := false
	r.settleMeteringWithPod(ctx, effective, pod, now)

	// Idle shutdown runs after the pod is observed, so it only stops a devbox
	// that is actually running. The segment it just opened is closed here as
	// IdleTimeout, which is why the settle above must not be skipped when the
	// devbox is shut down on this pass.
	idleStopped, idleErr := r.shutdownIfIdleWithPod(ctx, effective, pod, now)
	if idleErr != nil {
		err = errors.Join(err, idleErr)
	} else if !idleStopped {
		schedChanged, schedErr := r.reconcileLifecycleLimitsAndScheduleWithPod(ctx, effective, pod, now)
		if schedErr != nil {
			err = errors.Join(err, schedErr)
		} else if !schedChanged {
			released = r.settleRetention(effective, now)
		}
	}
	if effective.Status.Phase == devpilotv1alpha1.PhaseRunning && r.Config.DiagnosticsInterval > 0 {
		switch {
		case r.DiagnosticsPool != nil:
			diagWake := r.DiagnosticsPool.ScheduleIfDue(effective, pod, r.Config.DiagnosticsInterval, now)
			setEarlierRequeue(&result, diagWake)
		case r.DiagnosticsChecker != nil:
			diagWake, diagErr := r.ReconcileDiagnostics(ctx, effective, pod, r.DiagnosticsChecker, r.Config.DiagnosticsInterval, now)
			if diagErr != nil {
				err = errors.Join(err, diagErr)
			}
			setEarlierRequeue(&result, diagWake)
		}
	} else {
		r.DiagnosticsPool.Forget(req.NamespacedName)
	}
	setEarlierRequeue(&result, automationWakeWithPod(effective, pod, now, r.Config))

	if released {
		// Record the closed segment and release message before persisting
		// status so an incomplete release still leaves an accurate audit trail.
		r.closeMeteringSegment(ctx, effective, now, devpilotv1alpha1.EndReasonReleased)
		effective.Status.Message = "The devbox was not started within its retention window and is released"
	}

	syncEffectiveToBox(box, effective)
	if !released {
		if finErr := r.reconcileMeteringFinalizer(ctx, box); finErr != nil {
			return result, finErr
		}
	}
	if statusErr := r.patchStatusWithGeneration(ctx, original, box, reconciledGen); statusErr != nil {
		return result, statusErr
	}
	meteringDeltas.flush(box.Namespace)
	// Clear the one-shot overlay-nri reset annotation on the live running Pod
	// strictly AFTER PendingRebaseImage == "" is durable in etcd so a status
	// patch failure can never trigger a second destructive --rebase wipe.
	if box.Status.PendingRebaseImage == "" && isPodLiveRunning(pod) &&
		pod.Annotations[devpilotv1alpha1.AnnotationOverlayReset] != "" {
		if clearErr := r.clearOverlayResetAnnotation(ctx, pod); clearErr != nil {
			err = errors.Join(err, clearErr)
		}
	}
	if released {
		if flushErr := r.MeteringDispatcher.FlushBox(ctx, box); flushErr != nil {
			log.Error(flushErr, "Failed to flush DevBox metering segments before release", "devbox", box.Name)
		}
		// The countdown is persisted before the devbox goes, so a release that
		// fails leaves an expired devbox behind instead of one that vanished.
		return result, r.releaseRetention(ctx, box, now)
	}
	if len(box.Status.PendingSegments) > 0 {
		r.MeteringDispatcher.Enqueue(req.NamespacedName)
	}
	return result, err
}

func (r *DevBoxReconciler) handleTemplateResolutionError(
	ctx context.Context,
	key types.NamespacedName,
	box *devpilotv1alpha1.DevBox,
	meteringDeltas *meteringDeltaCollector,
	err error,
) (ctrl.Result, error) {
	if !isNotFound(err) {
		return ctrl.Result{}, err
	}
	if finErr := r.reconcileDeletionProtectionFinalizer(ctx, box, nil); finErr != nil {
		return ctrl.Result{}, finErr
	}
	original := box.DeepCopy()
	now := timeNow()
	pod, _ := r.currentPod(ctx, box)
	r.setFailed(ctx, box, reasonTemplateNotFound, err)
	r.settleMeteringWithPod(ctx, box, pod, now)
	if statusErr := r.patchStatus(ctx, original, box); statusErr != nil {
		return ctrl.Result{}, statusErr
	}
	meteringDeltas.flush(box.Namespace)
	if len(box.Status.PendingSegments) > 0 {
		r.MeteringDispatcher.Enqueue(key)
	}
	return ctrl.Result{}, err
}

func (r *DevBoxReconciler) handleDeletion(
	ctx context.Context,
	key types.NamespacedName,
	box *devpilotv1alpha1.DevBox,
) error {
	r.DiagnosticsPool.Forget(key)
	r.clearSSHSecretCache(box)
	r.clearPortAuthSecretCache(box)

	// If deletion protection is active and our finalizer is holding deletion,
	// do not close metering or emit EndReasonReleased while the DevBox remains alive.
	if controllerutil.ContainsFinalizer(box, DeletionProtectionFinalizer) {
		protected, err := r.isDeletionProtected(ctx, box, nil)
		if err != nil {
			return err
		}
		if protected {
			return nil
		}
	}

	ctx, meteringDeltas := withMeteringCollector(ctx)
	original := box.DeepCopy()
	if openUsageSegment(box) != nil {
		r.closeMeteringSegment(ctx, box, timeNow(), devpilotv1alpha1.EndReasonReleased)
	}
	if len(box.Status.PendingSegments) > 0 {
		if flushErr := r.MeteringDispatcher.FlushBox(ctx, box); flushErr != nil {
			logf.FromContext(ctx).Error(flushErr, "Failed to flush DevBox metering segments during deletion", "devbox", box.Name)
			if len(box.Finalizers) > 0 {
				box.Status.Message = "Deleting devbox resources"
				r.setCondition(box, ConditionReady, metav1ConditionFalse, "Terminating", box.Status.Message)
				_ = r.patchStatus(ctx, original, box)
			}
			meteringDeltas.flush(box.Namespace)
			return fmt.Errorf("flush metering segments during deletion: %w", flushErr)
		}
	}
	if hasNonOperatorFinalizers(box) {
		box.Status.Message = "Deleting devbox resources"
		r.setCondition(box, ConditionReady, metav1ConditionFalse, "Terminating", box.Status.Message)
		if err := r.patchStatus(ctx, original, box); err != nil && !isNotFound(err) {
			return err
		}
	}
	meteringDeltas.flush(box.Namespace)
	if err := r.removeOperatorFinalizersOnDelete(ctx, box); err != nil {
		return err
	}
	// The pod and the claim carry owner references, so garbage collection
	// releases the disk without help from the controller.
	return nil
}

func syncEffectiveToBox(box, effective *devpilotv1alpha1.DevBox) {
	if effective == box {
		return
	}
	box.Status = effective.Status
	box.Generation = effective.Generation
	box.ResourceVersion = effective.ResourceVersion
	box.Annotations = effective.Annotations
}

func setEarlierRequeue(result *ctrl.Result, d time.Duration) {
	if d > 0 && (result.RequeueAfter == 0 || d < result.RequeueAfter) {
		result.RequeueAfter = d
	}
}

// reconcileLifecycle ensures the root disk claim, then drives the pod.
func (r *DevBoxReconciler) reconcileLifecycle(ctx context.Context, box *devpilotv1alpha1.DevBox) (ctrl.Result, *corev1.Pod, error) {
	if !r.validateLifecycleSpec(ctx, box) {
		return ctrl.Result{}, nil, nil
	}

	// Defer re-creating deleted PVCs while an already-reconciled DevBox is
	// Stopped (e.g. immediately after ResetRootDisk) so the user can update
	// immutable storageClassName or docker.dataDisk fields before starting.
	// Brand-new Stopped DevBoxes (ObservedGeneration == 0 && Phase == "") still
	// pre-provision their initial root disk claim.
	allowDiskCreate := box.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped ||
		(box.Status.ObservedGeneration == 0 && box.Status.Phase == "" && box.Status.StoppedAt == nil)

	pvc, err := r.ensureRootDiskWithCreate(ctx, box, allowDiskCreate)
	if err != nil {
		return r.handleDiskEnsureError(ctx, box, err, "RootDiskFailed")
	}
	recordRootDiskStatus(box, pvc)

	if dockerPersistent(box) && r.Config.EnableDocker {
		if err := r.reconcileDockerDisk(ctx, box, pvc, allowDiskCreate); err != nil {
			return r.handleDiskEnsureError(ctx, box, err, "DockerDiskFailed")
		}
	}

	// The access Service outlives a stop: a northbound gateway binds its routes
	// to the stable name, so stopping and starting the devbox must not take the
	// Service away. status.serviceName tells that layer where to bind.
	if err := r.ensureAccessService(ctx, box); err != nil {
		if errors.Is(err, errResourceNotOwned) {
			r.setFailed(ctx, box, reasonResourceConflict, err)
			return ctrl.Result{}, nil, nil
		}
		r.setFailed(ctx, box, "AccessServiceFailed", err)
		return ctrl.Result{}, nil, err
	}
	if len(accessServicePorts(box)) > 0 {
		box.Status.ServiceName = box.Name
	} else {
		box.Status.ServiceName = ""
	}

	if err := r.ensureTenantNetworkPolicy(ctx, box); err != nil {
		if errors.Is(err, errResourceNotOwned) {
			r.setFailed(ctx, box, reasonResourceConflict, err)
			return ctrl.Result{}, nil, nil
		}
		r.setFailed(ctx, box, "NetworkPolicyFailed", err)
		return ctrl.Result{}, nil, err
	}

	pod, err := r.currentPod(ctx, box)
	if err != nil {
		if errors.Is(err, errResourceNotOwned) {
			r.setFailed(ctx, box, reasonResourceConflict, err)
			return ctrl.Result{}, nil, nil
		}
		return ctrl.Result{}, nil, err
	}
	if err := r.ensureWorkloadRoleLabel(ctx, box, pod); err != nil {
		return ctrl.Result{}, pod, err
	}

	// Ensure the SSH host key Secret and authorized_keys before reconciling
	// northbound routes so desiredSSHRoute can inline the DevBox's public host
	// key on SSHRoute without requiring sshgw to read the private host key Secret.
	var hostPublicKey string
	if sshEnabled(box) {
		var secretErr error
		_, hostPublicKey, secretErr = r.ensureSSHSecretAndHostKey(ctx, box, pod)
		if secretErr != nil {
			if errors.Is(secretErr, errResourceNotOwned) {
				r.setFailed(ctx, box, reasonResourceConflict, secretErr)
				return ctrl.Result{}, pod, nil
			}
			r.setFailed(ctx, box, "SSHKeyFailed", secretErr)
			return ctrl.Result{}, pod, secretErr
		}
	}

	// status.endpoints is the read contract for platforms: the operator owns
	// the routes and publishes the addresses they serve, so a platform only has
	// to watch the DevBox. A route failure is reported on AccessReady and
	// retried; it never holds the workload back.
	routeErr := r.reconcileRoutesWithHostKey(ctx, box, hostPublicKey, pod)
	if routeErr != nil {
		logf.FromContext(ctx).Error(routeErr, "Failed to reconcile northbound routes")
	}

	var result ctrl.Result
	if box.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped {
		pod, err = r.reconcileStoppedWithPod(ctx, box, pod)
	} else {
		result, err = r.reconcileRunning(ctx, box, pvc, pod)
	}
	if routeErr != nil {
		setEarlierRequeue(&result, requeueAfterRouteError)
	}
	return result, pod, err
}

func (r *DevBoxReconciler) validateLifecycleSpec(ctx context.Context, box *devpilotv1alpha1.DevBox) bool {
	if msgs := validation.IsDNS1035Label(box.Name); len(msgs) > 0 {
		r.setFailed(ctx, box, "InvalidDevBoxName",
			fmt.Errorf("DevBox name %q must be a valid DNS-1035 label: %s", box.Name, strings.Join(msgs, "; ")))
		return false
	}
	if err := validateEffectivePodSecurity(box); err != nil {
		r.setFailed(ctx, box, "PodSpecInvalid", err)
		return false
	}
	return true
}

func (r *DevBoxReconciler) handleDiskEnsureError(
	ctx context.Context, box *devpilotv1alpha1.DevBox, err error, defaultReason string,
) (ctrl.Result, *corev1.Pod, error) {
	if errors.Is(err, errRootDiskRestoreInProgress) {
		return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil, nil
	}
	if errors.Is(err, errResourceNotOwned) {
		r.setFailed(ctx, box, reasonResourceConflict, err)
		return ctrl.Result{}, nil, nil
	}
	reason := defaultReason
	if errors.Is(err, errRootDiskStorageClassRequired) {
		reason = "RootDiskStorageClassRequired"
	}
	r.setFailed(ctx, box, reason, err)
	return ctrl.Result{}, nil, err
}

func recordRootDiskStatus(box *devpilotv1alpha1.DevBox, pvc *corev1.PersistentVolumeClaim) {
	if pvc == nil {
		return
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
}

func (r *DevBoxReconciler) reconcileDockerDisk(
	ctx context.Context, box *devpilotv1alpha1.DevBox, rootDiskPVC *corev1.PersistentVolumeClaim, allowCreate bool,
) error {
	dockerPVC, err := r.ensureDockerDiskWithCreate(ctx, box, rootDiskPVC, allowCreate)
	if err != nil || dockerPVC == nil {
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
	_, err := r.reconcileStoppedWithPod(ctx, box, pod)
	return ctrl.Result{}, err
}

func (r *DevBoxReconciler) reconcileStoppedWithPod(
	ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod,
) (*corev1.Pod, error) {
	log := logf.FromContext(ctx)
	r.clearSSHSecretCache(box)
	r.clearPortAuthSecretCache(box)

	if err := r.deletePrepullPod(ctx, box); err != nil {
		return pod, err
	}
	box.Status.PrepulledNode = ""

	if box.Status.StopReason == devpilotv1alpha1.StopReasonNone {
		box.Status.StopReason = devpilotv1alpha1.StopReasonUserStopped
	}
	if box.Status.StopReason != devpilotv1alpha1.StopReasonPreempted {
		r.clearCondition(box, ConditionPreempted)
	}

	if pod == nil && r.APIReader != nil &&
		(box.Status.PodName != "" || (box.Status.Phase != "" && box.Status.Phase != devpilotv1alpha1.PhaseStopped)) {
		// Verify via APIReader before declaring Stopped so an owned Pod whose
		// app.kubernetes.io/managed-by label was removed from the scoped
		// informer cache cannot leak running and unbilled.
		livePod, liveErr := findDevBoxPod(ctx, r.APIReader, box)
		if liveErr != nil {
			return nil, liveErr
		}
		pod = livePod
	}

	if pod == nil {
		clearPerPodDiagnostics(box)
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
				readyReason = reasonPreempted
				if box.Status.Message == "" {
					box.Status.Message = "Stopped after preemption; the root disk is retained"
				}
			case devpilotv1alpha1.StopReasonMaxRunDuration:
				readyReason = reasonMaxRunDuration
				if box.Status.Message == "" {
					box.Status.Message = "Stopped after reaching maximum run duration; set spec.desiredState=Running to resume"
				}
			case devpilotv1alpha1.StopReasonScheduled:
				readyReason = reasonScheduled
				if box.Status.Message == "" {
					box.Status.Message = "Stopped on schedule; set spec.desiredState=Running to resume"
				}
			default:
				box.Status.Message = "Stopped; the GPU is released and the root disk is retained"
			}
			r.setCondition(box, ConditionReady, metav1ConditionFalse, readyReason, box.Status.Message)
			log.Info("DevBox stopped", "rootDiskPVC", box.Status.RootDiskPVC, "reason", readyReason)
		}
		return nil, nil
	}

	box.Status.Phase = devpilotv1alpha1.PhaseStopping
	stoppingReason := "Stopping"
	switch box.Status.StopReason {
	case devpilotv1alpha1.StopReasonIdleTimeout:
		stoppingReason = reasonIdleTimeout
	case devpilotv1alpha1.StopReasonPreempted:
		stoppingReason = reasonPreempted
	case devpilotv1alpha1.StopReasonMaxRunDuration:
		stoppingReason = reasonMaxRunDuration
	case devpilotv1alpha1.StopReasonScheduled:
		stoppingReason = reasonScheduled
	default:
		box.Status.Message = "Waiting for the pod to terminate"
	}
	r.setCondition(box, ConditionReady, metav1ConditionFalse, stoppingReason, box.Status.Message)
	if !pod.DeletionTimestamp.IsZero() {
		return pod, nil
	}
	if !isOwnedByDevBox(pod, box) {
		r.setFailed(ctx, box, reasonResourceConflict, fmt.Errorf("%w: pod %s/%s", errResourceNotOwned, pod.Namespace, pod.Name))
		return pod, nil
	}
	log.Info("Deleting DevBox pod", "pod", pod.Name)
	if err := r.Delete(ctx, pod, client.PropagationPolicy(metav1DeleteBackground)); err != nil && !isNotFound(err) {
		return pod, fmt.Errorf("delete pod %s: %w", pod.Name, err)
	}
	return pod, nil
}

// handlePreemption transitions a reclaimed DevBox to Stopped via SSA and cleans
// up its pods. If the pod still exists (e.g., terminating with a finalizer),
// Phase stays Stopping until the pod disappears so it never oscillates.
func (r *DevBoxReconciler) handlePreemption(ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod) (bool, error) {
	message, reclaimed := r.reclaim(ctx, box, pod)
	if !reclaimed {
		return false, nil
	}
	if err := r.setDesiredStateStopped(ctx, box); err != nil {
		return true, err
	}
	r.clearRecordedPreemption(box)
	podName := box.Status.PodName
	if pod != nil {
		podName = pod.Name
	}
	nodeName := box.Status.NodeName
	if err := r.deleteOwnedPod(ctx, box, podName); err != nil && !errors.Is(err, errResourceNotOwned) {
		return true, err
	}
	if err := r.deletePrepullPod(ctx, box); err != nil {
		return true, err
	}
	podStillAlive := false
	if podName != "" {
		livePod := &corev1.Pod{}
		if getErr := r.reader().Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: podName}, livePod); getErr == nil {
			podStillAlive = true
		} else if !isNotFound(getErr) {
			return true, fmt.Errorf("check preempted pod %s: %w", podName, getErr)
		}
	}
	if podStillAlive {
		r.markPreempting(ctx, box, "Preempted", message, timeNow())
	} else {
		r.markPreempted(box, "Preempted", message)
	}
	logf.FromContext(ctx).Info("DevBox preempted", "pod", podName, "node", nodeName, "reason", message, "podStillAlive", podStillAlive)
	return true, nil
}

// refreshLiveIfPodMissing performs a belt-and-suspenders live APIReader check
// when a Running/Starting DevBox has no pod in cache, refreshing box.Status /
// ResourceVersion on cache lag and reporting whether the DevBox is gone or has
// transitioned to DesiredStateStopped.
func (r *DevBoxReconciler) refreshLiveIfPodMissing(
	ctx context.Context, box *devpilotv1alpha1.DevBox, pvc *corev1.PersistentVolumeClaim, pod *corev1.Pod,
) (gone, stopped bool, err error) {
	if pod != nil || r.APIReader == nil {
		return false, false, nil
	}
	if box.Status.Phase != devpilotv1alpha1.PhaseRunning && box.Status.Phase != devpilotv1alpha1.PhaseStarting {
		return false, false, nil
	}
	live := &devpilotv1alpha1.DevBox{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(box), live); err != nil {
		if isNotFound(err) {
			return true, false, nil
		}
		return false, false, err
	}
	if !live.DeletionTimestamp.IsZero() {
		return true, false, nil
	}
	if live.ResourceVersion != box.ResourceVersion || live.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped {
		computedRootDiskPVC := box.Status.RootDiskPVC
		computedRootDisk := box.Status.RootDisk
		computedDockerDiskPVC := box.Status.DockerDiskPVC
		computedDockerDisk := box.Status.DockerDisk
		computedServiceName := box.Status.ServiceName
		computedEndpoints := box.Status.Endpoints
		var computedAccessCond *metav1.Condition
		for i := range box.Status.Conditions {
			if box.Status.Conditions[i].Type == ConditionAccessReady {
				c := box.Status.Conditions[i]
				computedAccessCond = &c
				break
			}
		}

		box.Generation = live.Generation
		box.ResourceVersion = live.ResourceVersion
		box.Status = live.Status
		if pvc != nil && box.Status.RootDiskPVC == "" {
			box.Status.RootDiskPVC = pvc.Name
		}
		if live.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped {
			if computedRootDiskPVC != "" {
				box.Status.RootDiskPVC = computedRootDiskPVC
			}
			if computedRootDisk != nil {
				box.Status.RootDisk = computedRootDisk
			}
			if computedDockerDiskPVC != "" {
				box.Status.DockerDiskPVC = computedDockerDiskPVC
			}
			if computedDockerDisk != nil {
				box.Status.DockerDisk = computedDockerDisk
			}
			box.Status.ServiceName = computedServiceName
			if computedEndpoints != nil {
				box.Status.Endpoints = computedEndpoints
			}
			if computedAccessCond != nil {
				upsertCondition(&box.Status.Conditions, computedAccessCond.Type, computedAccessCond.Status,
					computedAccessCond.Reason, computedAccessCond.Message, box.Generation)
			}
		}
	}
	if live.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped {
		box.Spec.DesiredState = live.Spec.DesiredState
		return false, true, nil
	}
	return false, false, nil
}

// reconcileRunning starts the pod or reflects its progress into status.
func (r *DevBoxReconciler) reconcileRunning(ctx context.Context, box *devpilotv1alpha1.DevBox, pvc *corev1.PersistentVolumeClaim, pod *corev1.Pod) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if gone, stopped, err := r.refreshLiveIfPodMissing(ctx, box, pvc, pod); err != nil {
		return ctrl.Result{}, err
	} else if gone {
		return ctrl.Result{}, nil
	} else if stopped {
		return r.reconcileStopped(ctx, box, nil)
	}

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

	if blocked, err := r.checkRunningPreconditions(ctx, box, pod); blocked || err != nil {
		return ctrl.Result{}, err
	}

	if pvc.Status.Phase != corev1.ClaimBound {
		// startingStep only describes a Starting devbox; the message and the
		// RootDiskReady condition carry the detail while it is Pending.
		box.Status.Phase = devpilotv1alpha1.PhasePending
		box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
		box.Status.Message = "Waiting for the root disk claim to be bound"
		r.setCondition(box, ConditionRootDiskReady, metav1ConditionFalse, "Provisioning", box.Status.Message)
		r.setCondition(box, ConditionReady, metav1ConditionFalse, "ProvisioningRootDisk", box.Status.Message)
		return ctrl.Result{}, nil
	}
	r.setCondition(box, ConditionRootDiskReady, metav1ConditionTrue, "Bound", "The root disk claim is bound")

	info, err := r.resolveImage(ctx, box)
	if err != nil {
		if errors.Is(err, errImageRegistryForbidden) {
			if err := r.deleteForbiddenRunningPod(ctx, pod); err != nil {
				return ctrl.Result{}, err
			}
			r.setFailed(ctx, box, reasonImageRegistryForbidden, err)
			return ctrl.Result{}, nil
		}
		// A registry outage must not fail a devbox whose pod is already up:
		// the pod keeps running and the resolve is retried with backoff.
		if pod != nil && !errors.Is(err, errImageDigestMismatch) {
			log.Error(err, "Failed to resolve the base image, retrying", "image", box.Spec.Image)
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

	// The host key Secret and authorized_keys were already ensured earlier in
	// reconcileLifecycle before reconcileRoutesWithHostKey.

	if pod == nil {
		return r.createPod(ctx, box, pvc, info, rebase)
	}

	hash, err := r.podSpecHash(box, pvc.Name, info)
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
		return ctrl.Result{}, nil
	}

	return r.observePod(ctx, box, pod, info)
}

func (r *DevBoxReconciler) deleteForbiddenRunningPod(ctx context.Context, pod *corev1.Pod) error {
	if pod == nil || !pod.DeletionTimestamp.IsZero() {
		return nil
	}
	if err := r.Delete(ctx, pod, client.PropagationPolicy(metav1DeleteBackground)); err != nil && !isNotFound(err) {
		return fmt.Errorf("delete forbidden pod %s: %w", pod.Name, err)
	}
	return nil
}

func (r *DevBoxReconciler) checkRunningPreconditions(ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod) (bool, error) {
	if dockerEnabled(box) && !r.Config.EnableDocker {
		if err := r.deleteForbiddenRunningPod(ctx, pod); err != nil {
			return true, err
		}
		if err := r.deletePrepullPod(ctx, box); err != nil {
			return true, err
		}
		r.setFailed(ctx, box, "DockerDisabled", errDockerDisabled)
		return true, nil
	}
	if box.Spec.KubernetesAccess != nil && !r.Config.EnableKubernetesAccess {
		if err := r.deleteForbiddenRunningPod(ctx, pod); err != nil {
			return true, err
		}
		if err := r.deletePrepullPod(ctx, box); err != nil {
			return true, err
		}
		r.setFailed(ctx, box, "KubernetesAccessDisabled", errKubernetesAccessDisabled)
		return true, nil
	}
	candidateImage := box.Status.PendingRebaseImage
	if candidateImage == "" {
		candidateImage = box.Spec.Image
	}
	if candidateImage == "" {
		candidateImage = box.Status.ActiveImage
	}
	if err := validateImageAllowed(r.Config, candidateImage); err != nil {
		if delErr := r.deleteForbiddenRunningPod(ctx, pod); delErr != nil {
			return true, delErr
		}
		if delErr := r.deletePrepullPod(ctx, box); delErr != nil {
			return true, delErr
		}
		r.setFailed(ctx, box, reasonImageRegistryForbidden, err)
		return true, nil
	}
	return false, nil
}

func (r *DevBoxReconciler) createPod(
	ctx context.Context, box *devpilotv1alpha1.DevBox, pvc *corev1.PersistentVolumeClaim, info ImageInfo, rebase bool,
) (ctrl.Result, error) {
	if err := r.validateExtraVolumes(ctx, box); err != nil {
		if delErr := r.deletePrepullPod(ctx, box); delErr != nil {
			return ctrl.Result{}, delErr
		}
		r.setFailed(ctx, box, "PodSpecInvalid", err)
		return ctrl.Result{}, err
	}
	if activeCommit, commitErr := findActiveRootDiskCommit(ctx, r.Client, r.APIReader, r.UseFieldIndex, box.Namespace, box.Name, true); commitErr != nil {
		return ctrl.Result{}, commitErr
	} else if activeCommit != nil {
		box.Status.Phase = devpilotv1alpha1.PhaseStarting
		box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
		box.Status.Message = fmt.Sprintf("Waiting for active DevBoxCommit %s to release the root disk", activeCommit.Name)
		r.setCondition(box, ConditionReady, metav1ConditionFalse, "CommitInProgress", box.Status.Message)
		return ctrl.Result{RequeueAfter: requeueWhileStarting}, nil
	}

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
	logf.FromContext(ctx).Info("Creating DevBox pod", "pod", desired.Name)
	r.clearRecordedPreemption(box)
	if err := r.Create(ctx, desired); err != nil {
		if isAlreadyExists(err) {
			// Re-read live via APIReader to distinguish a concurrent reconcile
			// from an unlabelled foreign Pod hidden by the managed-by cache selector.
			existing := &corev1.Pod{}
			if getErr := r.reader().Get(ctx, client.ObjectKeyFromObject(desired), existing); getErr != nil {
				return ctrl.Result{}, fmt.Errorf("get existing pod %s: %w", desired.Name, getErr)
			}
			if !isOwnedByDevBox(existing, box) {
				r.setFailed(ctx, box, reasonResourceConflict,
					fmt.Errorf("%w: pod %s/%s", errResourceNotOwned, existing.Namespace, existing.Name))
				return ctrl.Result{}, nil
			}
			if existing.Labels[LabelManagedBy] != ValueManagedBy ||
				existing.Labels[LabelDevBoxName] != box.Name ||
				existing.Labels[LabelPodRole] != PodRoleWorkload {
				beforePod := existing.DeepCopy()
				if existing.Labels == nil {
					existing.Labels = map[string]string{}
				}
				existing.Labels[LabelManagedBy] = ValueManagedBy
				existing.Labels[LabelDevBoxName] = box.Name
				existing.Labels[LabelPodRole] = PodRoleWorkload
				if patchErr := r.Patch(ctx, existing, client.MergeFrom(beforePod)); patchErr != nil && !isNotFound(patchErr) {
					return ctrl.Result{}, fmt.Errorf("restore operator labels on pod %s: %w", existing.Name, patchErr)
				}
			}
			return r.observePod(ctx, box, existing, info)
		}
		if isQuotaExceeded(err) {
			r.setQuotaExceeded(ctx, box, desired.Name, err)
			return ctrl.Result{RequeueAfter: requeueAfterQuotaExceeded}, nil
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
	return ctrl.Result{}, nil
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
		return ctrl.Result{}, nil
	}

	switch pod.Status.Phase {
	case corev1.PodRunning:
		// devbox-init cleared upper/ before this container started, so the
		// root disk now belongs to the committed image. The spec moves to it
		// in the same reconcile the pin does, so a recycled pod can never run
		// --rebase twice for the same commit.
		if box.Status.PendingRebaseImage != "" {
			if err := r.consumeRebase(ctx, box, pod, info); err != nil {
				return ctrl.Result{}, err
			}
		}
		if !podReady(pod) {
			reason, message := podNotReadyDetail(pod)
			box.Status.Phase = devpilotv1alpha1.PhaseStarting
			box.Status.StartingStep = devpilotv1alpha1.StartingStepStartingContainers
			box.Status.Message = message
			r.setCondition(box, ConditionReady, metav1ConditionFalse, reason, message)
			return ctrl.Result{}, nil
		}
		wasRunning := box.Status.Phase == devpilotv1alpha1.PhaseRunning
		box.Status.Phase = devpilotv1alpha1.PhaseRunning
		box.Status.StartingStep = devpilotv1alpha1.StartingStepNone
		// imageCacheState records how this start obtained the image, so the
		// value classified while starting is kept; only a pod adopted without
		// one (it was already up) is reported as a cache hit.
		if box.Status.ImageCacheState == devpilotv1alpha1.ImageCacheStateNone {
			box.Status.ImageCacheState = devpilotv1alpha1.ImageCacheStateCacheHit
		}
		if !wasRunning && !pod.CreationTimestamp.IsZero() {
			ObserveStartupDuration(string(box.Status.ImageCacheState), timeNow().Sub(pod.CreationTimestamp.Time))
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
		if !wasRunning {
			log.Info("DevBox running", "pod", pod.Name, "node", pod.Spec.NodeName)
			r.ensureAutoPrewarm(ctx, box, pod, info)
		}
		return ctrl.Result{}, nil
	case corev1.PodFailed:
		r.setFailed(ctx, box, podFailureReason(pod), fmt.Errorf("%s", podFailureMessage(pod)))
		return ctrl.Result{}, nil
	case corev1.PodSucceeded:
		r.setFailed(ctx, box, "PodExited",
			fmt.Errorf("the devbox command exited successfully; set spec.command to a long running process"))
		return ctrl.Result{}, nil
	case corev1.PodPending, corev1.PodUnknown:
	}

	step, reason, message := podPendingDetail(pod)
	box.Status.Phase = devpilotv1alpha1.PhaseStarting
	box.Status.StartingStep = step
	if summary, err := r.inspectImageCache(ctx, box, info, pod.Spec.NodeName); err == nil {
		box.Status.ImageCacheState = classifyImageCacheState(box, pod, summary)
	}
	box.Status.Message = message
	r.setCondition(box, ConditionReady, metav1ConditionFalse, reason, message)
	return ctrl.Result{}, nil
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

func (r *DevBoxReconciler) mirrorImageForBox(ctx context.Context, box *devpilotv1alpha1.DevBox, image string) (string, bool) {
	if len(r.Config.RegistryMirrors) == 0 {
		return strings.TrimSpace(image), false
	}
	upstreamHost := imageRegistryHost(image)
	hasUpstreamAuth := false
	if box != nil && upstreamHost != "" && len(box.Spec.ImagePullSecrets) > 0 {
		refs := make([]types.NamespacedName, 0, len(box.Spec.ImagePullSecrets))
		for _, s := range box.Spec.ImagePullSecrets {
			name := strings.TrimSpace(s.Name)
			if name == "" || r.isForbiddenUserSecretRef(ctx, box.Namespace, name) {
				continue
			}
			refs = append(refs, types.NamespacedName{Namespace: box.Namespace, Name: name})
		}
		if len(refs) > 0 {
			hasUpstreamAuth = secretsHaveAuthForRegistry(ctx, r.reader(), refs, upstreamHost)
		}
	}
	return r.Config.RewriteMirrorImage(image, hasUpstreamAuth)
}

func (r *DevBoxReconciler) resolveImageWithKeychain(ctx context.Context, box *devpilotv1alpha1.DevBox, image string) (ImageInfo, error) {
	arch := targetArchForSelector(r.Config, r.effectiveNodeSelectors(box))
	pullImage, mirrored := r.mirrorImageForBox(ctx, box, image)
	keychainFn := func() authn.Keychain {
		return r.imageKeychainForImage(ctx, box, image)
	}
	info, err := resolveWithOptions(
		ctx,
		r.imageResolver(),
		pullImage,
		arch,
		r.Config.EffectiveAllowedInternalRegistries(),
		r.Config.CommitRegistryCAFile,
		keychainFn,
	)
	if err == nil {
		info.ImageRef = image
		if mirrored {
			info.PullImageRef = pullImage
		}
		return info, nil
	}
	if !mirrored || pullImage == image || strings.Contains(err.Error(), "defines forbidden environment variable") {
		return ImageInfo{}, err
	}
	logf.FromContext(ctx).Info("Mirror image resolution failed, falling back to upstream",
		"image", image, "mirror", pullImage, "error", err.Error())
	info, fallbackErr := resolveWithOptions(
		ctx,
		r.imageResolver(),
		image,
		arch,
		r.Config.EffectiveAllowedInternalRegistries(),
		r.Config.CommitRegistryCAFile,
		keychainFn,
	)
	if fallbackErr != nil {
		return ImageInfo{}, fmt.Errorf("mirror %q failed (%w); upstream fallback failed: %w", pullImage, err, fallbackErr)
	}
	info.ImageRef = image
	info.PullImageRef = ""
	return info, nil
}

func (r *DevBoxReconciler) resolveImage(ctx context.Context, box *devpilotv1alpha1.DevBox) (ImageInfo, error) {
	if pending := box.Status.PendingRebaseImage; pending != "" {
		if err := validateImageAllowed(r.Config, pending); err != nil {
			return ImageInfo{}, err
		}
		return r.resolveImageWithKeychain(ctx, box, pending)
	}
	specImage := strings.TrimSpace(box.Spec.Image)
	// Once the digest is pinned the image is read by digest, so a tag that
	// moved on in the registry cannot fail a devbox that keeps its image. The
	// result is immutable and cached, so a steady-state reconcile does not
	// depend on the registry at all.
	if pinned := box.Status.ActiveImageDigest; pinned != "" &&
		(box.Status.ActiveImage == specImage || (specImage == "" && box.Status.ActiveImage != "")) {
		pinnedTarget := specImage
		if pinnedTarget == "" {
			pinnedTarget = box.Status.ActiveImage
		}
		if err := validatePinnedImageAllowed(r.Config, pinnedTarget, pinned); err != nil {
			return ImageInfo{}, err
		}
		return r.resolvePinnedImage(ctx, box, pinned)
	}
	targetImage := specImage
	if strings.TrimSpace(box.Spec.RootDisk.FromSnapshot) != "" && box.Status.ActiveImageDigest == "" {
		var snapErr error
		targetImage, snapErr = resolveSnapshotPinnedImage(ctx, r.reader(), box)
		if snapErr != nil {
			return ImageInfo{}, snapErr
		}
	}
	if targetImage == "" {
		return ImageInfo{}, errors.New("base image is empty; set spec.image or reference a DevBoxTemplate with defaults.image")
	}
	if err := validateImageAllowed(r.Config, targetImage); err != nil {
		return ImageInfo{}, err
	}
	info, err := r.resolveImageWithKeychain(ctx, box, targetImage)
	if err != nil {
		return ImageInfo{}, err
	}
	if box.Status.ActiveImageDigest == "" {
		activeRef := specImage
		if activeRef == "" {
			activeRef = targetImage
		}
		info.ImageRef = activeRef
		box.Status.ActiveImageDigest = info.Digest
		box.Status.ActiveImage = activeRef
		return info, nil
	}
	if box.Status.ActiveImageDigest != info.Digest {
		return ImageInfo{}, fmt.Errorf("%w: image %q now resolves to %s but the root disk was created from %s; "+
			"commit it or reset the root disk before switching base images",
			errImageDigestMismatch, specImage, info.Digest, box.Status.ActiveImageDigest)
	}
	return info, nil
}

// errImageDigestMismatch marks a spec image that no longer matches the root
// disk. Unlike a registry outage it is a user error, so it fails the devbox.
var errImageDigestMismatch = errors.New("base image changed")

// resolvePinnedImage reads the pinned digest of the box's image. ImageRef keeps
// the tag the user wrote (falling back to status.activeImage when spec.image is
// empty), so the spec hash of a running pod does not change.
func (r *DevBoxReconciler) resolvePinnedImage(ctx context.Context, box *devpilotv1alpha1.DevBox, digest string) (ImageInfo, error) {
	imageRef := strings.TrimSpace(box.Spec.Image)
	if imageRef == "" {
		imageRef = strings.TrimSpace(box.Status.ActiveImage)
	}
	ref := pinnedImageRef(imageRef, digest)
	pullRef, _ := r.mirrorImageForBox(ctx, box, ref)
	arch := targetArchForSelector(r.Config, r.effectiveNodeSelectors(box))
	cacheKey := arch + "|" + box.Namespace + "|" + pullSecretsCacheKey(box.Spec.ImagePullSecrets) + "|" + pullRef
	if cached, ok := r.pinnedImageCache().Get(cacheKey); ok {
		cached.ImageRef = imageRef
		cached.Digest = digest
		return cached, nil
	}
	info, err := r.imageResolveFlight.Do(ctx, cacheKey, func() (ImageInfo, error) {
		resolveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultImageResolveTimeout)
		defer cancel()
		resolved, resErr := r.resolveImageWithKeychain(resolveCtx, box, ref)
		if resErr != nil {
			return ImageInfo{}, resErr
		}
		r.pinnedImageCache().Set(cacheKey, resolved)
		return resolved, nil
	})
	if err != nil {
		return ImageInfo{}, err
	}
	info.ImageRef = imageRef
	info.Digest = digest
	return info, nil
}

// consumeRebase adopts the pending image once the pod that ran with --rebase is
// up. Clearing upper/ is destructive, so it happens exactly once: the pending
// field and the spec image move together, and the status patch that follows
// makes the two writes durable in one reconcile.
func (r *DevBoxReconciler) consumeRebase(
	ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod, info ImageInfo,
) error {
	pending := box.Status.PendingRebaseImage
	// Re-read the live DevBox and merge-patch only spec.image so template-merged
	// defaults on effective are never persisted back to spec in etcd, and
	// controller-runtime's response unmarshal never clobbers in-memory Status.
	live := &devpilotv1alpha1.DevBox{}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(box), live); err != nil {
		return fmt.Errorf("read devbox %s before rebase adoption: %w", box.Name, err)
	}
	before := live.DeepCopy()
	live.Spec.Image = pending
	if err := r.Patch(ctx, live, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("adopt the rebased base image %s: %w", pending, err)
	}
	// Persist the cleared PendingRebaseImage and updated digest/count BEFORE
	// stripping the one-shot overlay-nri reset annotation from the live Pod so a
	// transient status patch failure can never trigger a second destructive wipe.
	beforeStatus := live.DeepCopy()
	live.Status.ActiveImage = info.ImageRef
	live.Status.ActiveImageDigest = info.Digest
	if live.Status.PendingRebaseImage != "" {
		live.Status.RebaseCount++
	}
	live.Status.PendingRebaseImage = ""
	clearAllDiskDiagnostics(live)
	if err := r.Status().Patch(ctx, live, client.MergeFrom(beforeStatus)); err != nil {
		return fmt.Errorf("clear pendingRebaseImage on devbox %s after rebase adoption: %w", box.Name, err)
	}
	box.Spec.Image = live.Spec.Image
	box.Generation = live.Generation
	box.ResourceVersion = live.ResourceVersion
	r.recordRVFence(box)
	box.Status.ActiveImage = live.Status.ActiveImage
	box.Status.ActiveImageDigest = live.Status.ActiveImageDigest
	box.Status.RebaseCount = live.Status.RebaseCount
	box.Status.PendingRebaseImage = ""
	clearAllDiskDiagnostics(box)
	if err := r.clearOverlayResetAnnotation(ctx, pod); err != nil {
		return err
	}
	logf.FromContext(ctx).Info("Rebased the root disk",
		"image", info.ImageRef, "digest", info.Digest, "rebaseCount", box.Status.RebaseCount)
	return nil
}

// clearOverlayResetAnnotation removes the one-shot overlay-nri reset annotation
// from a running Pod after PendingRebaseImage has been durably cleared in etcd,
// so an in-place container restart never wipes user changes written after rebase.
func (r *DevBoxReconciler) clearOverlayResetAnnotation(ctx context.Context, pod *corev1.Pod) error {
	if pod == nil || pod.Annotations[devpilotv1alpha1.AnnotationOverlayReset] == "" {
		return nil
	}
	livePod := &corev1.Pod{}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(pod), livePod); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("read pod %s before clearing overlay reset annotation: %w", pod.Name, err)
	}
	if !livePod.DeletionTimestamp.IsZero() || livePod.Annotations[devpilotv1alpha1.AnnotationOverlayReset] == "" {
		return nil
	}
	beforePod := livePod.DeepCopy()
	delete(livePod.Annotations, devpilotv1alpha1.AnnotationOverlayReset)
	if patchErr := r.Patch(ctx, livePod, client.MergeFrom(beforePod)); patchErr != nil && !isNotFound(patchErr) {
		return fmt.Errorf("clear overlay reset annotation on pod %s after rebase: %w", livePod.Name, patchErr)
	}
	delete(pod.Annotations, devpilotv1alpha1.AnnotationOverlayReset)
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
	routeKinds := r.ownedRouteKinds(mgr.GetRESTMapper())
	if err := RegisterRouteFieldIndexes(context.Background(), mgr.GetFieldIndexer(), routeKinds); err != nil {
		return fmt.Errorf("register route field indexes: %w", err)
	}
	r.UseFieldIndex = true

	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&devpilotv1alpha1.DevBox{}, builder.WithPredicates(r.devBoxForPredicate())).
		Owns(&corev1.Pod{}, builder.WithPredicates(r.devBoxPodWatchPredicate())).
		Owns(&corev1.PersistentVolumeClaim{}, builder.WithPredicates(devBoxPVCPredicate())).
		Owns(&corev1.Service{}, builder.WithPredicates(devBoxServicePredicate())).
		Watches(&devpilotv1alpha1.DevBoxTemplate{}, handler.EnqueueRequestsFromMapFunc(r.enqueueDevBoxesForTemplate))
	if r.Config.EnableTenantNetworkPolicy {
		ctrlBuilder = ctrlBuilder.Owns(&networkingv1.NetworkPolicy{}, builder.WithPredicates(devBoxNetPolPredicate()))
	}
	// Routes are watched only for the gateways the operator is configured to
	// use and only when their API is served, for the same reason: a route's
	// status turning Accepted is what moves AccessReady.
	for _, gvk := range routeKinds {
		route := &unstructured.Unstructured{}
		route.SetGroupVersionKind(gvk)
		ctrlBuilder = ctrlBuilder.Owns(route, builder.WithPredicates(devBoxRoutePredicate()))
	}
	if r.Config.AccessSSHGateway.Name != "" || r.Config.SSHGatewayTrustedKeys.Name != "" {
		keyEvents := make(chan event.GenericEvent, 1024)
		ctrlBuilder = ctrlBuilder.WatchesRawSource(source.Channel(keyEvents, &handler.EnqueueRequestForObject{}))
		if err := mgr.Add(&sshGatewayKeysWatcher{
			reconciler: r,
			client:     mgr.GetClient(),
			events:     keyEvents,
			interval:   sshGatewayKeysPollInterval,
		}); err != nil {
			return fmt.Errorf("register SSH gateway keys watcher: %w", err)
		}
	}
	return ctrlBuilder.
		WithOptions(controller.Options{MaxConcurrentReconciles: effectiveMaxConcurrentReconciles(r.MaxConcurrentReconciles)}).
		Named("devbox").
		Complete(r)
}

func pullSecretsCacheKey(refs []corev1.LocalObjectReference) string {
	if len(refs) == 0 {
		return ""
	}
	names := make([]string, 0, len(refs))
	for _, r := range refs {
		if n := strings.TrimSpace(r.Name); n != "" {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

func (r *DevBoxReconciler) enqueueDevBoxesForTemplate(ctx context.Context, obj client.Object) []ctrl.Request {
	tpl, ok := obj.(*devpilotv1alpha1.DevBoxTemplate)
	if !ok || tpl.Name == "" {
		return nil
	}
	list := &devpilotv1alpha1.DevBoxList{}
	var opts []client.ListOption
	if r.UseFieldIndex {
		opts = append(opts, client.MatchingFields{indexDevBoxByTemplate: tpl.Name})
	}
	if err := r.List(ctx, list, opts...); err != nil {
		return nil
	}
	reqs := make([]ctrl.Request, 0, len(list.Items))
	for i := range list.Items {
		b := &list.Items[i]
		if b.Spec.TemplateRef != nil && strings.TrimSpace(b.Spec.TemplateRef.Name) == tpl.Name {
			reqs = append(reqs, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)})
		}
	}
	return reqs
}

func (r *DevBoxReconciler) devBoxForPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		DeleteFunc: func(e event.DeleteEvent) bool {
			if box := unwrapDevBox(e.Object); box != nil && r != nil {
				r.DiagnosticsPool.Forget(client.ObjectKeyFromObject(box))
				r.clearSSHSecretCache(box)
				r.clearPortAuthSecretCache(box)
			}
			return false
		},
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
			if !annotationsEqualIgnoring(e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations(), AnnotationLastActive) {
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

func devBoxForPredicate() predicate.Predicate {
	return (*DevBoxReconciler)(nil).devBoxForPredicate()
}

func annotationsEqualIgnoring(a, b map[string]string, ignoreKey string) bool {
	for k, v := range a {
		if k == ignoreKey {
			continue
		}
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	for k := range b {
		if k == ignoreKey {
			continue
		}
		if _, ok := a[k]; !ok {
			return false
		}
	}
	return true
}

func devBoxNetPolPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNP, okOld := e.ObjectOld.(*networkingv1.NetworkPolicy)
			newNP, okNew := e.ObjectNew.(*networkingv1.NetworkPolicy)
			if !okOld || !okNew {
				return true
			}
			return oldNP.DeletionTimestamp.IsZero() != newNP.DeletionTimestamp.IsZero() ||
				oldNP.Generation != newNP.Generation ||
				!equality.Semantic.DeepEqual(oldNP.Spec, newNP.Spec)
		},
	}
}

func (r *DevBoxReconciler) devBoxPodWatchPredicate() predicate.Predicate {
	base := devBoxPodPredicate()
	return predicate.Funcs{
		CreateFunc: base.Create,
		GenericFunc: func(e event.GenericEvent) bool {
			return base.Generic(e)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			if pod, ok := e.Object.(*corev1.Pod); ok && preempted(pod) {
				r.recordPreemptedPod(pod)
			}
			return base.Delete(e)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if newPod, ok := e.ObjectNew.(*corev1.Pod); ok && preempted(newPod) {
				r.recordPreemptedPod(newPod)
				return true
			}
			return base.Update(e)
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
				!equality.Semantic.DeepEqual(oldSvc.Spec.Ports, newSvc.Spec.Ports) ||
				oldSvc.Annotations[AnnotationAutoWake] != newSvc.Annotations[AnnotationAutoWake]
		},
	}
}
