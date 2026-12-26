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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/commitauth"
	"github.com/scclabs/devbox/internal/initroot"
	"github.com/scclabs/devbox/internal/policy"
)

// DevBoxCommitReconciler reconciles a DevBoxCommit object. Each commit is one
// immutable build record: the reconciler runs it once and never reopens a
// finished one.
type DevBoxCommitReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Config Config
	// APIReader reads straight from the API server, bypassing the informer
	// cache. Nil falls back to Client, which is only correct in tests.
	APIReader client.Reader
	// Flusher pushes a running DevBox's page cache to its root disk before an
	// online snapshot. Nil means no flush; production wires the exec one.
	Flusher RootDiskFlusher
	// Recorder publishes warning Events such as large model cache detection.
	Recorder events.EventRecorder
	// OnDevBoxPatched notifies DevBoxReconciler's rvFence after out-of-band
	// DevBox status patches (e.g. scheduleRebase).
	OnDevBoxPatched func(*devpilotv1alpha1.DevBox)
	// TokenExchanger mints short-lived, single-repository OCI Bearer tokens when
	// Config.CommitPushAuthMode is "token-exchange". Nil lazily constructs one
	// from Config on first use.
	TokenExchanger commitauth.Exchanger
	// UseFieldIndex enables O(1) indexed lookups via RegisterFieldIndexes.
	UseFieldIndex bool
	// MaxConcurrentReconciles controls worker concurrency; <=0 defaults to 10.
	MaxConcurrentReconciles int
}

// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxcommits,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxcommits/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxcommits/finalizers,verbs=update
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=devboxes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=imageprewarms,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=pods/exec,verbs=create
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;create;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

const (
	// CommitFinalizer guards the build Job and any temporary snapshot until
	// the reconciler has released them.
	CommitFinalizer = "devbox.scclabs.dev/commit"

	// CommitJobSuffix is appended to the commit name for the build Job.
	CommitJobSuffix = "-build"
	// CommitContainerName runs the devbox-commit binary.
	CommitContainerName = "commit"
	// CommitScratchMount holds the staged layer blob, which must be on a
	// writable filesystem: the image is read-only and the root disk is mounted
	// read-only.
	CommitScratchMount = "/scratch"
	// CommitRegistryMount holds a docker config so the binary can authenticate.
	CommitRegistryMount = "/registry"
	// CommitPullMount holds an optional read-only tenant pull Secret
	// (--commit-pull-secret) isolated from destination push credentials.
	CommitPullMount = "/pull-registry"
	// CommitAuthSecretPrefix and CommitAuthSecretSuffix bound ephemeral
	// token-exchange Secrets ("devbox-commit-<commitNameHash>-auth").
	CommitAuthSecretPrefix = "devbox-commit-"
	CommitAuthSecretSuffix = "-auth"
	// CommitAuthLabel marks ephemeral token-exchange Secrets created by the
	// commit controller.
	CommitAuthLabel = devpilotv1alpha1.LabelCommitAuth
	// commitRegistryCAKey is the optional PEM CA bundle key stored alongside
	// .dockerconfigjson in the ephemeral auth Secret when --commit-registry-ca-file
	// is configured.
	commitRegistryCAKey = "ca.crt"
	// CommitResultPath is the termination message path the binary writes and
	// the kubelet copies into the container's terminated state.
	CommitResultPath = "/dev/termination-log"
	// CommitJobLabel marks the build Job for convenient selection.
	CommitJobLabel = devpilotv1alpha1.LabelCommit

	requeueWhileCommitting = 5 * time.Second
	modelCacheWarningBytes = int64(5) << 30
	largeUpperWarningBytes = int64(10) << 30
)

// CommitConditionReady summarises whether the image was published.
const CommitConditionReady = devpilotv1alpha1.ConditionReady

type buildDirUsage struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

type buildStats struct {
	UncompressedBytes int64           `json:"uncompressedBytes"`
	ModelCacheBytes   int64           `json:"modelCacheBytes"`
	TopDirs           []buildDirUsage `json:"topDirs"`
}

// buildResult is the JSON summary devbox-commit writes to the termination log.
// Every field is optional here so a failure payload, which carries only error,
// decodes into the same struct.
type buildResult struct {
	BaseDigest          string     `json:"baseDigest"`
	ManifestDigest      string     `json:"manifestDigest"`
	ConfigDigest        string     `json:"configDigest"`
	DiffID              string     `json:"diffID"`
	LayerSize           int64      `json:"layerSize"`
	OptimizedBaseLayers int32      `json:"optimizedBaseLayers"`
	Images              []string   `json:"images"`
	Stats               buildStats `json:"stats"`
	Error               string     `json:"error"`
}

func isTerminalCommitPhase(phase devpilotv1alpha1.CommitPhase) bool {
	return phase == devpilotv1alpha1.CommitPhaseSucceeded ||
		phase == devpilotv1alpha1.CommitPhaseFailed
}

// syncFreshTerminalStatus checks the uncached API server when the cached copy
// looks active past initial creation. Releasing the owned Job/VolumeSnapshot
// wakes a watch reconcile before the informer cache observes the terminal
// status patch; checking APIReader at the entry point stops resolveSource or
// patchCommitStatus from regressing Succeeded/Failed back to Snapshotting.
func (r *DevBoxCommitReconciler) syncFreshTerminalStatus(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, forceCheck bool,
) (bool, error) {
	if isTerminalCommitPhase(commit.Status.Phase) {
		return true, nil
	}
	if r.APIReader == nil {
		return false, nil
	}
	if !forceCheck && commit.Status.Phase == "" && !controllerutil.ContainsFinalizer(commit, CommitFinalizer) {
		return false, nil
	}
	fresh := &devpilotv1alpha1.DevBoxCommit{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(commit), fresh); err != nil {
		if isNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("get fresh commit %s: %w", commit.Name, err)
	}
	if isTerminalCommitPhase(fresh.Status.Phase) {
		commit.Status = fresh.Status
		return true, nil
	}
	return false, nil
}

// Reconcile drives one DevBoxCommit to a terminal phase.
func (r *DevBoxCommitReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	commit := &devpilotv1alpha1.DevBoxCommit{}
	if err := r.Get(ctx, req.NamespacedName, commit); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !commit.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalize(ctx, commit)
	}
	if terminal, err := r.syncFreshTerminalStatus(ctx, commit, false); err != nil {
		return ctrl.Result{}, err
	} else if terminal {
		// Terminal commits release their owned Job, clone PVC, and snapshot
		// idempotently here as well so any stale-cache wakeup or controller
		// restart after patching status finishes cleanup cleanly.
		r.releaseEphemeralBestEffort(ctx, commit)
		return r.reconcileCommitTTL(ctx, commit)
	}
	if !controllerutil.ContainsFinalizer(commit, CommitFinalizer) {
		if err := r.patchCommitFinalizer(ctx, commit, true); err != nil {
			return ctrl.Result{}, fmt.Errorf("add commit finalizer: %w", err)
		}
	}

	original := commit.DeepCopy()
	if commit.Status.StartTime == nil {
		now := nowUTC()
		commit.Status.StartTime = &now
	}
	commit.Status.ObservedGeneration = commit.Generation

	result, err := r.reconcileCommit(ctx, commit)
	log.V(1).Info("Reconciled DevBoxCommit", "phase", commit.Status.Phase, "mode", commit.Status.Mode)
	if statusErr := r.patchCommitStatus(ctx, original, commit); statusErr != nil {
		return result, statusErr
	}
	if isTerminalCommitPhase(commit.Status.Phase) {
		if !isTerminalCommitPhase(original.Status.Phase) {
			observeCommitCompletion(commit)
		}
		// Release the build Job, clone claim, and snapshot only AFTER the
		// terminal status is persisted to etcd so delete watch events never
		// outrun the status write itself.
		r.releaseEphemeralBestEffort(ctx, commit)
		ttlRes, ttlErr := r.reconcileCommitTTL(ctx, commit)
		if ttlErr != nil {
			return result, ttlErr
		}
		if ttlRes.RequeueAfter > 0 && (result.RequeueAfter == 0 || ttlRes.RequeueAfter < result.RequeueAfter) {
			result.RequeueAfter = ttlRes.RequeueAfter
		}
	}
	return result, err
}

func observeCommitCompletion(commit *devpilotv1alpha1.DevBoxCommit) {
	if commit == nil || commit.Status.CompletionTime == nil {
		return
	}
	duration := time.Duration(-1)
	if commit.Status.StartTime != nil {
		duration = commit.Status.CompletionTime.Sub(commit.Status.StartTime.Time)
	}
	ObserveCommitResult(string(commit.Status.Mode), string(commit.Status.Phase), duration, commit.Status.LayerSize)
}

func (r *DevBoxCommitReconciler) reconcileCommitTTL(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit,
) (ctrl.Result, error) {
	return reconcileFinishedTTL(
		ctx,
		r.Client,
		commit,
		"DevBoxCommit",
		string(commit.Status.Phase),
		commit.Spec.TTLSecondsAfterFinished,
		commit.Status.CompletionTime,
	)
}

// reconcileCommit advances the commit by one step: pick the source path, start
// the build Job, then read its result.
func (r *DevBoxCommitReconciler) reconcileCommit(ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if r.Config.CommitImage == "" {
		return ctrl.Result{}, r.failCommit(ctx, commit, "CommitDisabled",
			errors.New("no devbox-commit image is configured; set --devbox-commit-image"))
	}
	if err := r.validateDestinationRepository(commit); err != nil {
		return ctrl.Result{}, r.failCommit(ctx, commit, "RepositoryForbidden", err)
	}

	box := &devpilotv1alpha1.DevBox{}
	key := types.NamespacedName{Namespace: commit.Namespace, Name: commit.Spec.DevBoxName}
	if err := r.Get(ctx, key, box); err != nil {
		if isNotFound(err) {
			return ctrl.Result{}, r.failCommit(ctx, commit, "DevBoxNotFound",
				fmt.Errorf("devbox %s does not exist in namespace %s", commit.Spec.DevBoxName, commit.Namespace))
		}
		return ctrl.Result{}, fmt.Errorf("get devbox %s: %w", commit.Spec.DevBoxName, err)
	}
	effectiveBox, err := ResolveEffectiveDevBox(ctx, r.Client, box)
	if err != nil {
		if isNotFound(err) {
			return ctrl.Result{}, r.failCommit(ctx, commit, reasonTemplateNotFound, err)
		}
		return ctrl.Result{}, fmt.Errorf("resolve template for devbox %s: %w", box.Name, err)
	}
	box = effectiveBox

	if busy, err := r.commitInProgress(ctx, commit); err != nil {
		return ctrl.Result{}, err
	} else if busy {
		commit.Status.Phase = devpilotv1alpha1.CommitPhasePending
		commit.Status.Message = fmt.Sprintf("Waiting for an earlier commit of %s to finish", box.Name)
		return ctrl.Result{RequeueAfter: requeueWhileCommitting}, nil
	}

	job, source, waiting, err := r.buildJobFor(ctx, commit, box)
	if err != nil {
		return ctrl.Result{}, err
	}
	if isTerminalCommitPhase(commit.Status.Phase) {
		return ctrl.Result{}, nil
	}
	if waiting {
		return ctrl.Result{RequeueAfter: requeueWhileSnapshotting}, nil
	}
	if err := r.ensureCommitNetworkPolicy(ctx, commit); err != nil {
		if errors.Is(err, errResourceNotOwned) {
			return ctrl.Result{}, r.failCommit(ctx, commit, reasonResourceConflict, err)
		}
		return ctrl.Result{}, err
	}
	if job == nil {
		if job, err = r.ensureBuildJob(ctx, commit, box, source); err != nil {
			return ctrl.Result{}, err
		}
		if job == nil {
			// ensureBuildJob recorded the failure on the status instead of
			// starting a Job, so there is nothing to observe.
			return ctrl.Result{}, nil
		}
	}
	log.V(1).Info("Observed commit build Job", "job", job.Name, "succeeded", job.Status.Succeeded, "failed", job.Status.Failed)
	return r.observeBuildJob(ctx, commit, job)
}

// validateDestinationRepository validates the repository syntax and enforces
// any operator-configured per-namespace prefix policy (--commit-allowed-repositories).
// In token-exchange mode this fails closed if --commit-allowed-repositories is
// empty or if any rule omits {namespace}.
func (r *DevBoxCommitReconciler) validateDestinationRepository(commit *devpilotv1alpha1.DevBoxCommit) error {
	if r.Config.EffectiveCommitPushAuthMode() == CommitPushAuthModeTokenExchange {
		if err := r.Config.ValidateTokenExchangePolicy(); err != nil {
			return err
		}
	}
	repo := strings.TrimSpace(commit.Spec.Destination.Repository)
	if repo == "" {
		return errors.New("destination.repository must not be empty")
	}
	if strings.Contains(repo, "..") || strings.ContainsAny(repo, " \t\r\n?#") {
		return fmt.Errorf("destination repository %q contains forbidden characters", repo)
	}
	if _, err := name.NewRepository(repo); err != nil {
		return fmt.Errorf("invalid destination repository %q: %w", repo, err)
	}
	if !r.Config.RepositoryAllowed(commit.Namespace, repo) {
		return fmt.Errorf("destination repository %q is not permitted for namespace %s", repo, commit.Namespace)
	}
	return nil
}

// buildJobFor reports the commit's existing build Job plus the volume it reads.
// Transient API errors are returned for controller-runtime backoff; terminal
// commit failures return waiting=false and err=nil so no 5s requeue is scheduled.
func (r *DevBoxCommitReconciler) buildJobFor(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox,
) (*batchv1.Job, commitSource, bool, error) {
	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: commit.Namespace, Name: buildJobName(commit)}, job); err == nil {
		if !isOwnedByCommit(job, commit) {
			_ = r.failCommit(ctx, commit, reasonResourceConflict,
				fmt.Errorf("%w: build job %s/%s", errResourceNotOwned, job.Namespace, job.Name))
			return nil, commitSource{}, false, nil
		}
		return job, commitSource{Mode: commit.Status.Mode}, false, nil
	} else if !isNotFound(err) {
		return nil, commitSource{}, false, fmt.Errorf("get commit build job %s/%s: %w", commit.Namespace, buildJobName(commit), err)
	}

	source, waiting, err := r.resolveSource(ctx, commit, box)
	if err != nil {
		if errors.Is(err, errCommitTerminal) {
			return nil, commitSource{}, false, nil
		}
		return nil, commitSource{}, false, err
	}
	if waiting {
		return nil, commitSource{}, true, nil
	}
	return nil, source, false, nil
}

// ensureBuildJob creates the isolated build Job that reads the resolved source.
func (r *DevBoxCommitReconciler) ensureBuildJob(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox, source commitSource,
) (*batchv1.Job, error) {
	// The commit reached a terminal phase while this reconcile was building up
	// to the Job, so the callback is a stale queue entry. Read it back from the
	// API rather than the cache: a delete event can arrive before the cache
	// catches up, and starting a Job then leaks one that never schedules.
	fresh := &devpilotv1alpha1.DevBoxCommit{}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(commit), fresh); err != nil {
		return nil, fmt.Errorf("get commit %s: %w", commit.Name, err)
	}
	if fresh.Status.Phase == devpilotv1alpha1.CommitPhaseSucceeded ||
		fresh.Status.Phase == devpilotv1alpha1.CommitPhaseFailed {
		commit.Status = fresh.Status
		return nil, nil
	}

	pvcName := source.PVCName
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: commit.Namespace, Name: pvcName}, pvc); err != nil {
		if isNotFound(err) {
			return nil, r.failCommit(ctx, commit, "RootDiskMissing",
				fmt.Errorf("commit source claim %s/%s of devbox %s does not exist", commit.Namespace, pvcName, box.Name))
		}
		return nil, fmt.Errorf("get root disk claim %s/%s: %w", commit.Namespace, pvcName, err)
	}

	cred, err := r.resolveCommitCredentials(ctx, commit, box)
	if err != nil {
		switch {
		case errors.Is(err, errResourceNotOwned):
			return nil, r.failCommit(ctx, commit, reasonResourceConflict, err)
		case errors.Is(err, commitauth.ErrRegistryProjectNotFound):
			return nil, r.failCommit(ctx, commit, "RegistryProjectNotFound", err)
		case errors.Is(err, commitauth.ErrRegistryAuthFailed):
			return nil, r.failCommit(ctx, commit, "RegistryAuthFailed", err)
		case isPermanentCommitError(err):
			return nil, r.failCommit(ctx, commit, "RegistryCredentialFailed", err)
		default:
			return nil, err
		}
	}
	arch := r.commitTargetArch(ctx, box)
	baseImage := r.commitBaseImage(ctx, commit, box)
	job, err := r.buildJobWithCredentials(commit, box, source, cred, arch, baseImage)
	if err != nil {
		return nil, err
	}
	if err := r.Create(ctx, job); err != nil {
		if isAlreadyExists(err) {
			if getErr := r.reader().Get(ctx, client.ObjectKeyFromObject(job), job); getErr != nil {
				return nil, fmt.Errorf("get build job %s/%s: %w", job.Namespace, job.Name, getErr)
			}
			if !isOwnedByCommit(job, commit) {
				return nil, r.failCommit(ctx, commit, "ResourceConflict",
					fmt.Errorf("%w: build job %s/%s", errResourceNotOwned, job.Namespace, job.Name))
			}
			return job, nil
		}
		if apierrors.IsInvalid(err) {
			return nil, r.failCommit(ctx, commit, "InvalidBuildJob",
				fmt.Errorf("create build job %s/%s: %w", job.Namespace, job.Name, err))
		}
		return nil, fmt.Errorf("create build job %s/%s: %w", job.Namespace, job.Name, err)
	}

	commit.Status.Phase = devpilotv1alpha1.CommitPhaseBuilding
	commit.Status.BuildJobName = job.Name
	commit.Status.Message = fmt.Sprintf("Building increment layer from the root disk of %s", box.Name)
	r.setCommitCondition(commit, metav1.ConditionFalse, "Building", commit.Status.Message)
	logf.FromContext(ctx).Info("Created commit build Job",
		"namespace", job.Namespace, "job", job.Name, "rootDiskPVC", pvcName)
	return job, nil
}

func (r *DevBoxCommitReconciler) commitTargetArch(ctx context.Context, box *devpilotv1alpha1.DevBox) string {
	if box != nil {
		if arch := strings.TrimSpace(box.Spec.NodeSelector[corev1.LabelArchStable]); arch != "" {
			return arch
		}
		nodeName := box.Status.NodeName
		if nodeName == "" {
			nodeName = box.Status.LastNodeName
		}
		if nodeName != "" && r.Client != nil {
			node := &corev1.Node{}
			if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, node); err == nil {
				if arch := strings.TrimSpace(node.Labels[corev1.LabelArchStable]); arch != "" {
					return arch
				}
			}
		}
	}
	return r.Config.EffectiveArch()
}

type commitCredentials struct {
	PushSecret  string
	CASecret    string
	HasCustomCA bool
	PullSecret  string
}

func (r *DevBoxCommitReconciler) resolveCommitCredentials(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox,
) (commitCredentials, error) {
	var cred commitCredentials
	if pullName := strings.TrimSpace(r.Config.CommitPullSecret); pullName != "" {
		resolvedPull, err := r.resolveOptionalPullSecret(ctx, commit.Namespace, pullName)
		if err != nil {
			return commitCredentials{}, err
		}
		cred.PullSecret = resolvedPull
	}

	switch r.Config.EffectiveCommitPushAuthMode() {
	case CommitPushAuthModeNamespaceSecret:
		pushSecret, err := r.resolveRegistryCredential(ctx, commit)
		if err != nil {
			return commitCredentials{}, err
		}
		cred.PushSecret = pushSecret
		if cred.PullSecret == cred.PushSecret {
			cred.PullSecret = ""
		}
		if strings.TrimSpace(r.Config.CommitRegistryCAFile) != "" {
			caSecret, err := r.ensureNamespaceCommitCASecret(ctx, commit)
			if err != nil {
				return commitCredentials{}, err
			}
			cred.CASecret = caSecret
			cred.HasCustomCA = true
		}
		return cred, nil
	case CommitPushAuthModeTokenExchange:
		pushSecret, hasCA, err := r.ensureTokenExchangeAuthSecret(ctx, commit, box)
		if err != nil {
			return commitCredentials{}, err
		}
		cred.PushSecret = pushSecret
		cred.HasCustomCA = hasCA
		return cred, nil
	default:
		return commitCredentials{}, fmt.Errorf("%w: unsupported commit push auth mode %q",
			errRegistryCredentialPermanent, r.Config.CommitPushAuthMode)
	}
}

// ensureNamespaceCommitCASecret creates an immutable, commit-owned ephemeral
// Secret holding the operator's --commit-registry-ca-file PEM bundle so
// devbox-commit Jobs in namespace-secret mode verify private registry CAs too.
func (r *DevBoxCommitReconciler) ensureNamespaceCommitCASecret(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit,
) (string, error) {
	caFile := strings.TrimSpace(r.Config.CommitRegistryCAFile)
	if caFile == "" {
		return "", nil
	}
	secretName := commitAuthSecretName(commit)
	key := types.NamespacedName{Namespace: commit.Namespace, Name: secretName}
	existing := &corev1.Secret{}
	if getErr := r.reader().Get(ctx, key, existing); getErr == nil {
		if err := validateCommitAuthSecret(existing, commit); err != nil {
			return "", fmt.Errorf("%w: commit CA secret %s/%s: %v",
				errResourceNotOwned, existing.Namespace, existing.Name, err)
		}
		if len(existing.Data[commitRegistryCAKey]) > 0 {
			return existing.Name, nil
		}
		return "", fmt.Errorf("%w: existing commit CA secret %s/%s is missing %s",
			errRegistryCredentialPermanent, existing.Namespace, existing.Name, commitRegistryCAKey)
	} else if !isNotFound(getErr) {
		return "", fmt.Errorf("read ephemeral commit CA secret %s/%s: %w", commit.Namespace, secretName, getErr)
	}

	caPEM, caErr := commitauth.LoadCAPEM(caFile)
	if caErr != nil {
		return "", fmt.Errorf("%w: load commit registry CA file: %v", errRegistryCredentialPermanent, caErr)
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: commit.Namespace,
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: commit.Spec.DevBoxName,
				CommitJobLabel:  boundedCommitLabelValue(commit.Name),
				CommitAuthLabel: annotationValueTrue,
			},
		},
		Type:      corev1.SecretTypeOpaque,
		Immutable: new(true),
		Data: map[string][]byte{
			commitRegistryCAKey: caPEM,
		},
	}
	if err := controllerutil.SetControllerReference(commit, sec, r.Scheme); err != nil {
		return "", fmt.Errorf("set owner reference on commit CA secret: %w", err)
	}
	if err := r.createGuardedCommitAuthSecret(ctx, commit, sec); err != nil {
		if isAlreadyExists(err) {
			if getErr := r.reader().Get(ctx, key, existing); getErr != nil {
				return "", fmt.Errorf("read existing commit CA secret %s/%s: %w", commit.Namespace, secretName, getErr)
			}
			if guardErr := validateCommitAuthSecret(existing, commit); guardErr != nil {
				return "", fmt.Errorf("%w: commit CA secret %s/%s: %v",
					errResourceNotOwned, existing.Namespace, existing.Name, guardErr)
			}
			return existing.Name, nil
		}
		return "", fmt.Errorf("create ephemeral commit CA secret %s/%s: %w", commit.Namespace, secretName, err)
	}
	return sec.Name, nil
}

func (r *DevBoxCommitReconciler) resolveOptionalPullSecret(
	ctx context.Context, namespace, secretName string,
) (string, error) {
	if policy.IsManagedSecretName(secretName) {
		return "", fmt.Errorf("%w: commit pull secret %q must not reference a managed DevBox secret",
			errRegistryCredentialPermanent, secretName)
	}
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: namespace, Name: secretName}
	if err := r.reader().Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			// Pull secret is optional in the tenant namespace (base image may be
			// public or covered by the multi-scope Bearer token).
			return "", nil
		}
		return "", fmt.Errorf("read commit pull secret %s: %w", key, err)
	}
	if isManagedDevBoxSecret(secret) {
		return "", fmt.Errorf("%w: commit pull secret %s references an operator-managed Secret",
			errRegistryCredentialPermanent, key)
	}
	if secret.Type != corev1.SecretTypeDockerConfigJson {
		return "", fmt.Errorf("%w: commit pull secret %s has unsupported type %q; expected %s",
			errRegistryCredentialPermanent, key, secret.Type, corev1.SecretTypeDockerConfigJson)
	}
	return secretName, nil
}

// resolveRegistryCredential validates that the configured registry push Secret
// exists in the commit's namespace and carries dockerconfigjson data.
func (r *DevBoxCommitReconciler) resolveRegistryCredential(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit,
) (string, error) {
	if r.Config.RegistrySecret == "" {
		return "", nil
	}
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: commit.Namespace, Name: r.Config.RegistrySecret}
	if err := r.reader().Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("%w: registry secret %s does not exist in namespace %s",
				errRegistryCredentialPermanent, r.Config.RegistrySecret, commit.Namespace)
		}
		return "", fmt.Errorf("read registry secret %s: %w", key, err)
	}
	if secret.Type != corev1.SecretTypeDockerConfigJson {
		return "", fmt.Errorf("%w: registry secret %s has unsupported type %q; expected %s",
			errRegistryCredentialPermanent, key, secret.Type, corev1.SecretTypeDockerConfigJson)
	}
	return r.Config.RegistrySecret, nil
}

func (r *DevBoxCommitReconciler) commitTokenExchanger() (commitauth.Exchanger, error) {
	if r.TokenExchanger != nil {
		return r.TokenExchanger, nil
	}
	ex, err := commitauth.NewTokenExchanger(commitauth.ExchangeOptions{
		CredentialsFile:      r.Config.CommitSystemCredentialsFile,
		CAFile:               r.Config.CommitRegistryCAFile,
		AllowedInternalHosts: r.Config.EffectiveAllowedInternalRegistries(),
	})
	if err != nil {
		return nil, fmt.Errorf("%w: initialize commit token exchanger: %v", errRegistryCredentialPermanent, err)
	}
	return ex, nil
}

// ensureTokenExchangeAuthSecret exchanges the controller-only System Robot
// credential for a single-repository short-lived OCI Bearer JWT and writes it
// to a strictly guarded, DevBoxCommit-owned ephemeral Secret in commit.Namespace.
func (r *DevBoxCommitReconciler) ensureTokenExchangeAuthSecret(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox,
) (secretName string, hasCustomCA bool, err error) {
	if err := r.Config.ValidateTokenExchangePolicy(); err != nil {
		return "", false, fmt.Errorf("%w: %v", errRegistryCredentialPermanent, err)
	}
	destRepo := strings.TrimSpace(commit.Spec.Destination.Repository)
	if !r.Config.RepositoryAllowed(commit.Namespace, destRepo) {
		return "", false, fmt.Errorf("%w: destination repository %q is not permitted for namespace %s",
			errRegistryCredentialPermanent, destRepo, commit.Namespace)
	}

	secretName = commitAuthSecretName(commit)
	existing := &corev1.Secret{}
	key := types.NamespacedName{Namespace: commit.Namespace, Name: secretName}
	if getErr := r.reader().Get(ctx, key, existing); getErr == nil {
		if guardErr := validateCommitAuthSecret(existing, commit); guardErr != nil {
			return "", false, fmt.Errorf("%w: commit auth secret %s/%s: %v",
				errResourceNotOwned, existing.Namespace, existing.Name, guardErr)
		}
		return existing.Name, len(existing.Data[commitRegistryCAKey]) > 0, nil
	} else if !isNotFound(getErr) {
		return "", false, fmt.Errorf("read ephemeral commit auth secret %s/%s: %w", commit.Namespace, secretName, getErr)
	}

	exchanger, err := r.commitTokenExchanger()
	if err != nil {
		return "", false, err
	}
	extraPullRepos := r.authorizedSameRegistryBasePullRepos(ctx, commit, box)
	tokRes, err := exchanger.MintRepoPushToken(ctx, commitauth.TokenRequest{
		Repository:            destRepo,
		ExtraPullRepositories: extraPullRepos,
	})
	if err != nil {
		if errors.Is(err, commitauth.ErrRegistryProjectNotFound) {
			return "", false, fmt.Errorf(
				"target registry project for %s is not initialized; provision the tenant registry project before committing: %w",
				destRepo, err,
			)
		}
		return "", false, err
	}

	dockerCfg, err := commitauth.MarshalDockerConfigJSON(tokRes.Registry, tokRes.Token)
	if err != nil {
		return "", false, fmt.Errorf("%w: encode ephemeral registry token config: %v", errRegistryCredentialPermanent, err)
	}
	secretData := map[string][]byte{
		corev1.DockerConfigJsonKey: dockerCfg,
	}
	if caFile := strings.TrimSpace(r.Config.CommitRegistryCAFile); caFile != "" {
		caPEM, caErr := commitauth.LoadCAPEM(caFile)
		if caErr != nil {
			return "", false, fmt.Errorf("%w: load commit registry CA file: %v", errRegistryCredentialPermanent, caErr)
		}
		secretData[commitRegistryCAKey] = caPEM
		hasCustomCA = true
	}

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: commit.Namespace,
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: commit.Spec.DevBoxName,
				CommitJobLabel:  boundedCommitLabelValue(commit.Name),
				CommitAuthLabel: annotationValueTrue,
			},
		},
		Type:      corev1.SecretTypeDockerConfigJson,
		Immutable: new(true),
		Data:      secretData,
	}
	if err := controllerutil.SetControllerReference(commit, sec, r.Scheme); err != nil {
		return "", false, fmt.Errorf("set owner reference on commit auth secret: %w", err)
	}
	if err := r.createGuardedCommitAuthSecret(ctx, commit, sec); err != nil {
		if isAlreadyExists(err) {
			if getErr := r.reader().Get(ctx, key, existing); getErr != nil {
				return "", false, fmt.Errorf("read existing commit auth secret %s/%s: %w", commit.Namespace, secretName, getErr)
			}
			if guardErr := validateCommitAuthSecret(existing, commit); guardErr != nil {
				return "", false, fmt.Errorf("%w: commit auth secret %s/%s: %v",
					errResourceNotOwned, existing.Namespace, existing.Name, guardErr)
			}
			return existing.Name, len(existing.Data[commitRegistryCAKey]) > 0, nil
		}
		return "", false, fmt.Errorf("create ephemeral commit auth secret %s/%s: %w", commit.Namespace, secretName, err)
	}
	logf.FromContext(ctx).Info("Created ephemeral commit auth Secret",
		"namespace", sec.Namespace, "secret", sec.Name, "commit", commit.Name, "scopeCount", len(tokRes.Scopes))
	return sec.Name, hasCustomCA, nil
}

// commitBaseImage resolves the effective base image reference passed to
// devbox-commit and token-exchange scope calculation. When --registry-mirrors
// matches the DevBox's base image (and no tenant pull Secret provides explicit
// credentials for the upstream registry), it rewrites to the mirror so commits
// pull from the local mirror and trigger OCI cross-repository blob mounts when
// the mirror lives on the destination registry.
//
// In token-exchange mode, a same-registry mirror rewrite is only activated if
// the mirrored repository is authorized for commit.Namespace (via
// CommitAllowedRepositories or CommitTokenExchangePublicPrefixes), ensuring an
// unconfigured public prefix never breaks token-scoped commits.
func (r *DevBoxCommitReconciler) commitBaseImage(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox,
) string {
	if box == nil {
		return ""
	}
	baseImage := strings.TrimSpace(box.Status.ActiveImage)
	if baseImage == "" {
		baseImage = strings.TrimSpace(box.Spec.Image)
	}
	if baseImage == "" || len(r.Config.RegistryMirrors) == 0 {
		return baseImage
	}
	upstreamHost := imageRegistryHost(baseImage)
	hasUpstreamAuth := false
	if commit != nil && upstreamHost != "" {
		var refs []types.NamespacedName
		for _, s := range box.Spec.ImagePullSecrets {
			secName := strings.TrimSpace(s.Name)
			if secName == "" || policy.IsManagedSecretName(secName) ||
				(r.Config.RegistrySecret != "" && secName == r.Config.RegistrySecret) ||
				(strings.TrimSpace(r.Config.CommitPullSecret) != "" && secName == strings.TrimSpace(r.Config.CommitPullSecret)) {
				continue
			}
			sec := &corev1.Secret{}
			if err := r.reader().Get(ctx, types.NamespacedName{Namespace: commit.Namespace, Name: secName}, sec); err != nil || isManagedDevBoxSecret(sec) {
				continue
			}
			refs = append(refs, types.NamespacedName{Namespace: commit.Namespace, Name: secName})
		}
		if pullName := strings.TrimSpace(r.Config.CommitPullSecret); pullName != "" && !policy.IsManagedSecretName(pullName) {
			refs = append(refs, types.NamespacedName{Namespace: commit.Namespace, Name: pullName})
		}
		if len(refs) > 0 {
			hasUpstreamAuth = secretsHaveAuthForRegistry(ctx, r.reader(), refs, upstreamHost)
		}
	}
	mirroredRef, mirrored := r.Config.RewriteMirrorImage(baseImage, hasUpstreamAuth)
	if !mirrored || mirroredRef == baseImage {
		return baseImage
	}
	if commit != nil && r.Config.EffectiveCommitPushAuthMode() == CommitPushAuthModeTokenExchange {
		destRegistry, _, destErr := commitauth.SplitRepository(commit.Spec.Destination.Repository)
		if destErr == nil {
			if mRef, parseErr := name.ParseReference(mirroredRef); parseErr == nil &&
				policy.NormalizeRegistry(mRef.Context().RegistryStr()) == policy.NormalizeRegistry(destRegistry) {
				mRepoPath := strings.Trim(mRef.Context().RepositoryStr(), "/")
				mFullRepo := destRegistry + "/" + mRepoPath
				if !r.Config.RepositoryAllowed(commit.Namespace, mFullRepo) &&
					!r.Config.TokenExchangePublicPrefixAllowed(destRegistry, mRepoPath) {
					return baseImage
				}
			}
		}
	}
	return mirroredRef
}

// authorizedSameRegistryBasePullRepos returns the base image repository when it
// lives on the same registry host as commit.Spec.Destination.Repository AND is
// strictly authorized for commit.Namespace (matching CommitAllowedRepositories
// with {namespace} or explicit CommitTokenExchangePublicPrefixes). Cross-tenant
// repositories on the same registry are never requested.
func (r *DevBoxCommitReconciler) authorizedSameRegistryBasePullRepos(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox,
) []string {
	if commit == nil || box == nil {
		return nil
	}
	baseImage := r.commitBaseImage(ctx, commit, box)
	if baseImage == "" {
		return nil
	}
	baseRef, err := name.ParseReference(baseImage)
	if err != nil {
		return nil
	}
	destRegistry, destRepoPath, err := commitauth.SplitRepository(commit.Spec.Destination.Repository)
	if err != nil {
		return nil
	}
	if policy.NormalizeRegistry(baseRef.Context().RegistryStr()) != policy.NormalizeRegistry(destRegistry) {
		return nil
	}
	baseRepoPath := strings.Trim(baseRef.Context().RepositoryStr(), "/")
	if baseRepoPath == "" || baseRepoPath == destRepoPath || strings.Contains(baseRepoPath, "..") {
		return nil
	}
	baseFullRepo := destRegistry + "/" + baseRepoPath
	if r.Config.RepositoryAllowed(commit.Namespace, baseFullRepo) ||
		r.Config.TokenExchangePublicPrefixAllowed(destRegistry, baseRepoPath) {
		return []string{baseFullRepo}
	}
	return nil
}

// commitAuthSecretName returns the deterministic ephemeral auth Secret name
// "devbox-commit-<commitNameHash>-auth" (35 chars, DNS-1123 safe).
func commitAuthSecretName(commit *devpilotv1alpha1.DevBoxCommit) string {
	sum := sha256.Sum256([]byte(commit.Namespace + "/" + commit.Name))
	return CommitAuthSecretPrefix + hex.EncodeToString(sum[:8]) + CommitAuthSecretSuffix
}

// validateCommitAuthSecret enforces the controller-side Secret write guard:
// DevBoxCommitReconciler may only create or delete Secrets matching the exact
// "devbox-commit-<hash>-auth" naming pattern, owned by commit, and carrying
// app.kubernetes.io/managed-by=devbox and devbox.scclabs.dev/commit-auth=true.
func validateCommitAuthSecret(sec *corev1.Secret, commit *devpilotv1alpha1.DevBoxCommit) error {
	if sec == nil || commit == nil {
		return errors.New("secret and commit must be non-nil")
	}
	if sec.Namespace != commit.Namespace {
		return fmt.Errorf("secret namespace %q does not match commit namespace %q", sec.Namespace, commit.Namespace)
	}
	if !strings.HasPrefix(sec.Name, CommitAuthSecretPrefix) || !strings.HasSuffix(sec.Name, CommitAuthSecretSuffix) ||
		sec.Name != commitAuthSecretName(commit) {
		return fmt.Errorf("secret name %q does not match guarded commit auth secret name %q", sec.Name, commitAuthSecretName(commit))
	}
	if sec.Labels[LabelManagedBy] != ValueManagedBy {
		return fmt.Errorf("secret %s/%s is missing %s=%s label", sec.Namespace, sec.Name, LabelManagedBy, ValueManagedBy)
	}
	if sec.Labels[CommitAuthLabel] != "true" {
		return fmt.Errorf("secret %s/%s is missing %s=true label", sec.Namespace, sec.Name, CommitAuthLabel)
	}
	if !isOwnedByCommit(sec, commit) {
		return fmt.Errorf("secret %s/%s is not owned by DevBoxCommit %s", sec.Namespace, sec.Name, commit.Name)
	}
	return nil
}

func (r *DevBoxCommitReconciler) createGuardedCommitAuthSecret(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, sec *corev1.Secret,
) error {
	if err := validateCommitAuthSecret(sec, commit); err != nil {
		return fmt.Errorf("%w: commit secret write guard rejected create: %v", errRegistryCredentialPermanent, err)
	}
	return r.Create(ctx, sec)
}

// releaseCommitAuthSecret explicitly deletes the ephemeral token-exchange
// Secret once a commit finishes or is deleted, verifying ownership and labels
// through the Secret write guard before issuing Delete.
func (r *DevBoxCommitReconciler) releaseCommitAuthSecret(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit,
) error {
	if r.Config.EffectiveCommitPushAuthMode() != CommitPushAuthModeTokenExchange &&
		strings.TrimSpace(r.Config.CommitRegistryCAFile) == "" {
		return nil
	}
	key := types.NamespacedName{Namespace: commit.Namespace, Name: commitAuthSecretName(commit)}
	existing := &corev1.Secret{}
	if err := r.reader().Get(ctx, key, existing); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("read ephemeral commit auth secret %s: %w", key, err)
	}
	if err := validateCommitAuthSecret(existing, commit); err != nil {
		logf.FromContext(ctx).Info("Skipped deleting unguarded Secret matching commit auth name",
			"namespace", existing.Namespace, "secret", existing.Name, "reason", err.Error())
		return nil
	}
	if err := r.Delete(ctx, existing); err != nil && !isNotFound(err) {
		return fmt.Errorf("delete ephemeral commit auth secret %s: %w", key, err)
	}
	logf.FromContext(ctx).Info("Deleted ephemeral commit auth Secret",
		"namespace", existing.Namespace, "secret", existing.Name, "commit", commit.Name)
	return nil
}

// buildJobWithCredentials assembles the build Job in the commit's namespace. It
// mounts the source claim read-only and gives the container no credentials
// beyond the scoped registry secret(s), so a compromised commit binary cannot
// write the source or assume a cluster role.
func (r *DevBoxCommitReconciler) buildJobWithCredentials(
	commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox, source commitSource, cred commitCredentials, arch, baseImage string,
) (*batchv1.Job, error) {
	backoff := int32(0)
	runAsNonRoot := false
	jobLabels := map[string]string{
		LabelManagedBy:  ValueManagedBy,
		LabelDevBoxName: commit.Spec.DevBoxName,
		CommitJobLabel:  boundedCommitLabelValue(commit.Name),
	}
	podLabels := map[string]string{
		LabelManagedBy:    ValueManagedBy,
		LabelDevBoxName:   commit.Spec.DevBoxName,
		CommitJobLabel:    boundedCommitLabelValue(commit.Name),
		LabelWorkloadRole: WorkloadRoleHelper,
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      buildJobName(commit),
			Namespace: commit.Namespace,
			Labels:    jobLabels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoff,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: podLabels,
				},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: new(false),
					EnableServiceLinks:           new(false),
					// The root disk belongs to the user's own processes, which
					// run as root inside the DevBox; nothing else can read
					// upper/ or .meta/. Containment comes from the read-only
					// mount, the dropped capabilities and the absent token, not
					// from the user ID.
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: &runAsNonRoot,
						RunAsUser:    new(int64(commitUserID)),
						RunAsGroup:   new(int64(commitUserID)),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
					Volumes:    r.commitVolumesWithCredentials(source.PVCName, cred, commit.Spec.OptimizeBaseLayers),
					Containers: []corev1.Container{r.commitContainerWithCredentials(commit, box, cred, arch, baseImage)},
				},
			},
		},
	}
	if err := controllerutil.SetControllerReference(commit, job, r.Scheme); err != nil {
		return nil, fmt.Errorf("set owner reference on build job: %w", err)
	}
	return job, nil
}

// commitUserID is the identity the build runs as. It has to be root: the
// snapshot carries an overlay written by root-owned processes inside the
// DevBox, and devbox-init leaves its pin in a 0600 .meta/base-image.json, so
// a non-root reader fails on the very first file it opens. The image itself
// still declares USER nonroot; only the pod overrides it.
const commitUserID = 0

func (r *DevBoxCommitReconciler) commitVolumesWithCredentials(pvcName string, cred commitCredentials, optimizeBase bool) []corev1.Volume {
	scratchLimit := r.Config.EffectiveCommitScratchSizeLimitForCommit(optimizeBase)
	vols := []corev1.Volume{
		{
			Name: RootDiskVolumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvcName,
					ReadOnly:  true,
				},
			},
		},
		{
			Name: "scratch",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					SizeLimit: &scratchLimit,
				},
			},
		},
	}
	if cred.PushSecret != "" {
		items := []corev1.KeyToPath{
			{Key: corev1.DockerConfigJsonKey, Path: "config.json"},
		}
		if cred.HasCustomCA && cred.CASecret == "" {
			items = append(items, corev1.KeyToPath{
				Key: commitRegistryCAKey, Path: commitRegistryCAKey,
			})
		}
		vols = append(vols, corev1.Volume{
			Name: "registry",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: cred.PushSecret,
					Items:      items,
				},
			},
		})
	}
	if cred.CASecret != "" {
		vols = append(vols, corev1.Volume{
			Name: "registry-ca",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: cred.CASecret,
					Items: []corev1.KeyToPath{
						{Key: commitRegistryCAKey, Path: commitRegistryCAKey},
					},
				},
			},
		})
	}
	if cred.PullSecret != "" {
		vols = append(vols, corev1.Volume{
			Name: "pull-registry",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: cred.PullSecret,
					Items: []corev1.KeyToPath{
						{Key: corev1.DockerConfigJsonKey, Path: "config.json"},
					},
				},
			},
		})
	}
	return vols
}

// commitContainer renders the build container and its flags from the spec, so
// the binary never has to read the DevBox API itself.
func (r *DevBoxCommitReconciler) commitContainer(
	commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox, credential, arch string,
) corev1.Container {
	baseImage := r.commitBaseImage(context.Background(), commit, box)
	return r.commitContainerWithCredentials(commit, box, commitCredentials{PushSecret: credential}, arch, baseImage)
}

func (r *DevBoxCommitReconciler) commitContainerWithCredentials(
	commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox, cred commitCredentials, arch, baseImage string,
) corev1.Container {
	spec := commit.Spec
	if strings.TrimSpace(arch) == "" {
		arch = r.Config.EffectiveArch()
	}
	args := []string{
		"--rootdisk=" + initroot.DefaultRootDisk,
		"--repository=" + spec.Destination.Repository,
		"--tags=" + strings.Join(spec.Destination.Tags, ","),
		"--compression=" + string(spec.Compression),
		fmt.Sprintf("--clean-package-cache=%t", cleanPackageCache(spec)),
		"--scratch-dir=" + CommitScratchMount,
		"--result-file=" + CommitResultPath,
		"--arch=" + arch,
	}
	if spec.OptimizeBaseLayers {
		args = append(args, "--optimize-base=true")
	}
	if allowedInternal := r.Config.EffectiveAllowedInternalRegistries(); len(allowedInternal) > 0 {
		args = append(args, "--allowed-internal-registries="+strings.Join(allowedInternal, ","))
	}
	// Pass the operator-tracked base image and digest explicitly so devbox-commit
	// does not trust a user-tamperable .meta/base-image.json on the root disk.
	if box != nil {
		effectiveBase := strings.TrimSpace(baseImage)
		if effectiveBase == "" {
			effectiveBase = strings.TrimSpace(box.Status.ActiveImage)
			if effectiveBase == "" {
				effectiveBase = strings.TrimSpace(box.Spec.Image)
			}
		}
		if effectiveBase != "" {
			args = append(args, "--base-image="+effectiveBase)
		}
		if baseDigest := strings.TrimSpace(box.Status.ActiveImageDigest); baseDigest != "" {
			args = append(args, "--base-digest="+baseDigest)
			if effectiveBase != "" {
				args = append(args, "--require-explicit-base=true")
			}
		}
	}
	// Lists are passed as JSON so an entry may contain a comma (a {a,b} glob,
	// NO_PROXY=a,b); the CLI still reads a plain comma separated list.
	if excludes := spec.ExcludePaths; len(excludes) > 0 {
		if data, err := json.Marshal(excludes); err == nil {
			args = append(args, "--exclude="+string(data))
		}
	}
	changes := spec.Changes
	if changes == nil {
		changes = &devpilotv1alpha1.CommitChanges{}
	}
	if changes.Author != "" {
		args = append(args, "--author="+changes.Author)
	}
	if changes.Comment != "" {
		args = append(args, "--comment="+changes.Comment)
	}
	if changes.WorkingDir != "" {
		args = append(args, "--working-dir="+changes.WorkingDir)
	}
	if env := envPairs(changes.Env); env != "" {
		args = append(args, "--env="+env)
	}
	if len(changes.Cmd) > 0 {
		// The CMD is passed as JSON so a shell-quoted rewrite cannot corrupt it.
		if data, err := json.Marshal(changes.Cmd); err == nil {
			args = append(args, "--cmd="+string(data))
		}
	}

	env := []corev1.EnvVar{
		{Name: "TMPDIR", Value: CommitScratchMount},
		{Name: "HOME", Value: CommitScratchMount},
	}
	mounts := []corev1.VolumeMount{
		{Name: RootDiskVolumeName, MountPath: initroot.DefaultRootDisk, ReadOnly: true},
		{Name: "scratch", MountPath: CommitScratchMount},
	}
	if cred.PushSecret != "" {
		env = append(env, corev1.EnvVar{Name: "DOCKER_CONFIG", Value: CommitRegistryMount})
		mounts = append(mounts, corev1.VolumeMount{
			Name: "registry", MountPath: CommitRegistryMount, ReadOnly: true,
		})
		if cred.HasCustomCA && cred.CASecret == "" {
			args = append(args, "--registry-ca-file="+CommitRegistryMount+"/"+commitRegistryCAKey)
		}
	}
	if cred.CASecret != "" {
		mounts = append(mounts, corev1.VolumeMount{
			Name: "registry-ca", MountPath: "/registry-ca", ReadOnly: true,
		})
		args = append(args, "--registry-ca-file=/registry-ca/"+commitRegistryCAKey)
	}
	if cred.PullSecret != "" {
		mounts = append(mounts, corev1.VolumeMount{
			Name: "pull-registry", MountPath: CommitPullMount, ReadOnly: true,
		})
		args = append(args, "--base-docker-config="+CommitPullMount+"/config.json")
	}

	allowPrivilege := false
	readOnlyRoot := true
	return corev1.Container{
		Name:            CommitContainerName,
		Image:           r.Config.CommitImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Args:            args,
		Env:             env,
		Resources:       r.Config.EffectiveCommitResourcesForCommit(spec.OptimizeBaseLayers),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &allowPrivilege,
			ReadOnlyRootFilesystem:   &readOnlyRoot,
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{capabilityAll},
				// The scan must read files the user's own processes made
				// private, such as apt's 0700 lists/partial directory. Without
				// this, root is refused like any other user and the build
				// fails with "walk upper dir: permission denied". DAC_OVERRIDE
				// is the baseline-permitted equivalent of DAC_READ_SEARCH, and
				// the source claim is mounted read-only regardless.
				Add: []corev1.Capability{capabilityDACOverride},
			},
		},
		VolumeMounts: mounts,
	}
}

// observeBuildJob turns the Job's state into a commit phase. The result comes
// from the container's termination message, which the binary writes before it
// exits, so a failed build never reports a digest.
func (r *DevBoxCommitReconciler) observeBuildJob(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, job *batchv1.Job,
) (ctrl.Result, error) {
	switch {
	case job.Status.Succeeded > 0:
		return ctrl.Result{}, r.finishBuild(ctx, commit, job)
	case job.Status.Failed > 0:
		detail, err := r.terminationMessage(ctx, job)
		if err != nil {
			return ctrl.Result{}, err
		}
		message := "the build Job failed"
		if detail != "" {
			message = detail
		}
		reason, formatted := classifyCommitBuildError(commit.Spec.Destination.Repository, message)
		return ctrl.Result{}, r.failCommit(ctx, commit, reason, errors.New(formatted))
	default:
		commit.Status.Phase = devpilotv1alpha1.CommitPhaseBuilding
		commit.Status.BuildJobName = job.Name
		return ctrl.Result{RequeueAfter: requeueWhileCommitting}, nil
	}
}

// finishBuild records the pulled result. A missing or unparsable message means
// the build is not trustworthy, so it is reported as a failure rather than as a
// success without a digest.
func (r *DevBoxCommitReconciler) finishBuild(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, job *batchv1.Job,
) error {
	raw, err := r.terminationMessage(ctx, job)
	if err != nil {
		return err
	}
	if raw == "" {
		return r.failCommit(ctx, commit, "ResultMissing",
			errors.New("the build Job reported no termination message"))
	}
	var result buildResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return r.failCommit(ctx, commit, "ResultUnreadable",
			fmt.Errorf("parse the build Job result: %w", err))
	}
	if result.Error != "" {
		reason, formatted := classifyCommitBuildError(commit.Spec.Destination.Repository, result.Error)
		return r.failCommit(ctx, commit, reason, errors.New(formatted))
	}
	if result.ManifestDigest == "" {
		return r.failCommit(ctx, commit, "ResultIncomplete",
			errors.New("the build Job result carries no manifest digest"))
	}
	if len(result.Images) == 0 {
		result.Images = reconstructCompactedCommitImages(
			commit.Spec.Destination.Repository,
			commit.Spec.Destination.Tags,
			result.ManifestDigest,
		)
	}
	if len(result.Images) == 0 {
		return r.failCommit(ctx, commit, "ResultIncomplete",
			errors.New("the build Job result carries no pushed image references"))
	}
	if !commitImagesMatchDestination(result.Images, commit.Spec.Destination.Repository) {
		return r.failCommit(ctx, commit, "ResultInvalid",
			fmt.Errorf("the build Job image %q does not match destination repository %q",
				result.Images[0], commit.Spec.Destination.Repository))
	}

	now := nowUTC()
	commit.Status.Phase = devpilotv1alpha1.CommitPhaseSucceeded
	commit.Status.Digest = result.ManifestDigest
	commit.Status.Images = result.Images
	commit.Status.LayerDiffID = result.DiffID
	commit.Status.LayerSize = result.LayerSize
	commit.Status.ModelCacheBytes = result.Stats.ModelCacheBytes
	commit.Status.OptimizedBaseLayers = result.OptimizedBaseLayers
	commit.Status.BaseImageDigest = result.BaseDigest
	commit.Status.CompletionTime = &now
	commit.Status.Message = fmt.Sprintf("Pushed %s", result.Images[0])
	if result.OptimizedBaseLayers > 0 {
		commit.Status.Message += fmt.Sprintf(" (optimized %d base layers to zstd:chunked)", result.OptimizedBaseLayers)
	}
	if result.Stats.ModelCacheBytes >= modelCacheWarningBytes {
		warnMsg := fmt.Sprintf(
			"detected %.1f GiB of ML model caches under ~/.cache; move HF_HOME or model weights to a shared PVC to keep images lean",
			float64(result.Stats.ModelCacheBytes)/float64(1<<30),
		)
		commit.Status.Message += "; warning: " + warnMsg
		if r.Recorder != nil {
			r.Recorder.Eventf(commit, nil, corev1.EventTypeWarning, "LargeModelCache", "LargeModelCache", warnMsg)
		}
	}
	if result.Stats.UncompressedBytes >= largeUpperWarningBytes {
		warnMsg := formatLargeUpperWarning(result.Stats.UncompressedBytes, result.Stats.TopDirs)
		commit.Status.Message += "; warning: " + warnMsg
		if r.Recorder != nil {
			r.Recorder.Eventf(commit, nil, corev1.EventTypeWarning, "LargeUpperLayer", "LargeUpperLayer", warnMsg)
		}
	}
	if commit.Spec.RebaseDevBox {
		commit.Status.Message += r.scheduleRebase(ctx, commit, result.Images[0])
	}
	if shouldPrewarmCommitNode(commit) {
		commit.Status.Message += r.ensurePostCommitPrewarm(ctx, commit, result.Images[0])
	}
	r.setCommitCondition(commit, metav1.ConditionTrue, "Pushed", commit.Status.Message)
	logf.FromContext(ctx).Info("Commit succeeded",
		"commit", commit.Name, "digest", result.ManifestDigest, "images", result.Images,
		"modelCacheBytes", result.Stats.ModelCacheBytes)
	return nil
}

func shouldPrewarmCommitNode(commit *devpilotv1alpha1.DevBoxCommit) bool {
	if commit.Spec.PrewarmNode != nil {
		return *commit.Spec.PrewarmNode
	}
	return commit.Spec.RebaseDevBox
}

func formatLargeUpperWarning(uncompressedBytes int64, topDirs []buildDirUsage) string {
	const gib = float64(1 << 30)
	base := fmt.Sprintf("large upper layer (%.1f GiB", float64(uncompressedBytes)/gib)
	if len(topDirs) > 0 {
		limit := min(len(topDirs), 3)
		parts := make([]string, 0, limit)
		for _, d := range topDirs[:limit] {
			parts = append(parts, fmt.Sprintf("%s=%.1f GiB", d.Path, float64(d.Bytes)/gib))
		}
		base += "; top dirs: " + strings.Join(parts, ", ")
	}
	return base + "); check for accidental chmod/chown copy-up or unmounted caches"
}

func (r *DevBoxCommitReconciler) ensurePostCommitPrewarm(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, image string,
) string {
	log := logf.FromContext(ctx)

	box := &devpilotv1alpha1.DevBox{}
	key := types.NamespacedName{Namespace: commit.Namespace, Name: commit.Spec.DevBoxName}
	if err := r.Get(ctx, key, box); err != nil {
		log.Error(err, "Could not read the DevBox to schedule post-commit prewarm", "devbox", commit.Spec.DevBoxName)
		return ""
	}
	if effectiveBox, err := ResolveEffectiveDevBox(ctx, r.Client, box); err == nil {
		box = effectiveBox
	}
	targetNode := box.Status.LastNodeName
	if targetNode == "" {
		targetNode = box.Status.NodeName
	}
	if targetNode == "" {
		return ""
	}

	pullSecrets := postCommitPrewarmPullSecretsWithConfig(box, r.Config)
	if pullName := strings.TrimSpace(r.Config.CommitPullSecret); pullName != "" &&
		!policy.IsManagedSecretName(pullName) &&
		r.Config.AllowOperatorCommitPullSecretForImage(commit.Namespace, image) {
		if resolvedPull, pullErr := r.resolveOptionalPullSecret(ctx, commit.Namespace, pullName); pullErr == nil && resolvedPull != "" {
			hasRef := false
			for _, ref := range pullSecrets {
				if ref.Namespace == commit.Namespace && ref.Name == resolvedPull {
					hasRef = true
					break
				}
			}
			if !hasRef {
				pullSecrets = append(pullSecrets, devpilotv1alpha1.PrewarmSecretReference{
					Namespace: commit.Namespace,
					Name:      resolvedPull,
				})
			}
		}
	}

	ipw := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{
			Name: prewarmPodName("commit-"+commit.Namespace, commit.Name),
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: box.Name,
				CommitJobLabel:  boundedCommitLabelValue(commit.Name),
			},
		},
		Spec: devpilotv1alpha1.ImagePrewarmSpec{
			Image:                 image,
			NodeSelector:          map[string]string{corev1.LabelHostname: targetNode},
			Tolerations:           box.Spec.Tolerations,
			ImagePullSecrets:      pullSecrets,
			MaxConcurrency:        1,
			TTLHoursAfterComplete: 1,
		},
	}
	if err := r.Create(ctx, ipw); err != nil {
		if isAlreadyExists(err) {
			return ""
		}
		log.Error(err, "Could not create post-commit ImagePrewarm", "imageprewarm", ipw.Name, "node", targetNode)
		return "; could not schedule node prewarm on " + targetNode
	}
	log.Info("Scheduled post-commit ImagePrewarm", "imageprewarm", ipw.Name, "node", targetNode, "image", image)
	return fmt.Sprintf("; prewarming %s on node %s", box.Name, targetNode)
}

func postCommitPrewarmPullSecrets(
	box *devpilotv1alpha1.DevBox,
) []devpilotv1alpha1.PrewarmSecretReference {
	return postCommitPrewarmPullSecretsWithConfig(box, Config{})
}

func postCommitPrewarmPullSecretsWithConfig(
	box *devpilotv1alpha1.DevBox, cfg Config,
) []devpilotv1alpha1.PrewarmSecretReference {
	seen := make(map[string]struct{})
	var out []devpilotv1alpha1.PrewarmSecretReference
	commitPull := strings.TrimSpace(cfg.CommitPullSecret)
	add := func(ns, secretName string) {
		secretName = strings.TrimSpace(secretName)
		if ns == "" || secretName == "" {
			return
		}
		if policy.IsManagedSecretName(secretName) ||
			(cfg.RegistrySecret != "" && secretName == cfg.RegistrySecret) ||
			(commitPull != "" && secretName == commitPull) {
			return
		}
		key := ns + "/" + secretName
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, devpilotv1alpha1.PrewarmSecretReference{
			Name:      secretName,
			Namespace: ns,
		})
	}
	// Never attach the operator's RegistrySecret (which ImagePrewarm explicitly
	// rejects as a managed credential) to a cluster-scoped ImagePrewarm. Only
	// forward pull secrets explicitly declared on the DevBox.
	for _, ref := range box.Spec.ImagePullSecrets {
		add(box.Namespace, ref.Name)
	}
	return out
}

// scheduleRebase points the DevBox at the image this commit published, so its
// next start switches base image and clears the previous upper layer.
// resolveSource already keeps a live commit away from rebaseDevBox; the pod is
// checked again because one can appear while the build runs, and clearing
// upper/ afterwards would drop every write it made since the snapshot.
//
// The returned suffix reaches the commit message: the image is published either
// way, so a rebase that could not be scheduled is reported there rather than
// turning a successful push into a failed commit.
func (r *DevBoxCommitReconciler) scheduleRebase(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, image string,
) string {
	log := logf.FromContext(ctx)
	key := types.NamespacedName{Namespace: commit.Namespace, Name: commit.Spec.DevBoxName}

	const maxAttempts = 5
	for attempt := range maxAttempts {
		box := &devpilotv1alpha1.DevBox{}
		if err := r.reader().Get(ctx, key, box); err != nil {
			log.Error(err, "Could not read the DevBox to schedule its rebase", "devbox", commit.Spec.DevBoxName)
			return "; could not schedule the rebase on " + commit.Spec.DevBoxName
		}

		pod, err := findDevBoxPod(ctx, r.reader(), box)
		switch {
		case err != nil:
			log.Error(err, "Could not read the DevBox pod to schedule its rebase", "devbox", box.Name)
			return "; could not schedule the rebase on " + box.Name
		case pod != nil:
			log.Info("Skipped rebase scheduling: the root disk is in use", "devbox", box.Name, "pod", pod.Name)
			return fmt.Sprintf("; %s started before the build finished, so pendingRebaseImage was not set", box.Name)
		}

		before := box.DeepCopy()
		box.Status.PendingRebaseImage = image
		if err := r.Status().Patch(ctx, box, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			if isConflict(err) && attempt+1 < maxAttempts {
				continue
			}
			log.Error(err, "Could not schedule the DevBox rebase", "devbox", box.Name)
			return "; could not schedule the rebase on " + box.Name
		}
		if r.OnDevBoxPatched != nil {
			r.OnDevBoxPatched(box)
		}
		log.Info("Scheduled the DevBox rebase", "devbox", box.Name, "image", image)
		return fmt.Sprintf("; %s will rebase onto it on its next start", box.Name)
	}
	return "; could not schedule the rebase on " + commit.Spec.DevBoxName
}

// terminationMessage returns the message the commit binary wrote. It reads
// directly via r.reader() (APIReader when available) so a Job-completion watch
// event that arrives before the Pod informer catches up never mistakes a
// succeeded build for ResultMissing.
func (r *DevBoxCommitReconciler) terminationMessage(ctx context.Context, job *batchv1.Job) (string, error) {
	pods := &corev1.PodList{}
	if err := r.reader().List(ctx, pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		return "", fmt.Errorf("list build Job %s pods: %w", job.Name, err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !metav1.IsControlledBy(pod, job) {
			continue
		}
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name != CommitContainerName {
				continue
			}
			if state := status.State.Terminated; state != nil && state.Message != "" {
				return state.Message, nil
			}
			if state := status.LastTerminationState.Terminated; state != nil && state.Message != "" {
				return state.Message, nil
			}
		}
	}
	return "", nil
}

// commitInProgress reports whether another commit of the same DevBox holds the
// per-DevBox serialization lock. Two builds reading one root disk would race on
// the same PVC.
func (r *DevBoxCommitReconciler) commitInProgress(ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit) (bool, error) {
	commits := &devpilotv1alpha1.DevBoxCommitList{}
	opts := []client.ListOption{client.InNamespace(commit.Namespace)}
	if r.UseFieldIndex {
		opts = append(opts, client.MatchingFields{indexActiveCommitByDevBox: commit.Spec.DevBoxName})
	}
	if err := r.List(ctx, commits, opts...); err != nil {
		return false, fmt.Errorf("list devboxcommits: %w", err)
	}
	for i := range commits.Items {
		other := &commits.Items[i]
		if other.Name == commit.Name || other.Spec.DevBoxName != commit.Spec.DevBoxName ||
			isTerminalCommitPhase(other.Status.Phase) {
			continue
		}
		// Any commit that has not yet entered Snapshotting/Building must
		// unconditionally yield to an already-active commit regardless of
		// creation timestamp.
		if !commit.Active() && other.Active() {
			return true, nil
		}
		// If commit is already active and other is still waiting, commit keeps
		// the lock.
		if commit.Active() && !other.Active() {
			continue
		}
		// Between two commits in the same state (both waiting or both active),
		// the oldest wins and the rest wait their turn.
		if other.CreationTimestamp.Before(&commit.CreationTimestamp) ||
			(other.CreationTimestamp.Equal(&commit.CreationTimestamp) && other.Name < commit.Name) {
			return true, nil
		}
	}
	return false, nil
}

// failCommit lands the commit in Failed with a condition reason the user can
// act on. The error is returned so a transient cause is retried, unless it is
// a permanent configuration or input problem.
func (r *DevBoxCommitReconciler) failCommit(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, reason string, err error,
) error {
	now := nowUTC()
	commit.Status.Phase = devpilotv1alpha1.CommitPhaseFailed
	commit.Status.Message = err.Error()
	commit.Status.CompletionTime = &now
	r.setCommitCondition(commit, metav1.ConditionFalse, reason, err.Error())
	logf.FromContext(ctx).Error(err, "DevBoxCommit failed", "commit", commit.Name, "reason", reason)
	return nil
}

// setCommitCondition upserts the Ready condition, keeping the transition time
// stable while the observed state does not change.
func (r *DevBoxCommitReconciler) setCommitCondition(
	commit *devpilotv1alpha1.DevBoxCommit, status metav1.ConditionStatus, reason, message string,
) {
	upsertCondition(&commit.Status.Conditions, CommitConditionReady, status, reason, message, commit.Generation)
}

// patchCommitStatus writes the status subresource against the pre-reconcile
// status so a concurrent writer's changes survive, and refuses to regress an
// already-terminal phase on the API server.
func (r *DevBoxCommitReconciler) patchCommitStatus(
	ctx context.Context, before, after *devpilotv1alpha1.DevBoxCommit,
) error {
	if !isTerminalCommitPhase(after.Status.Phase) {
		if terminal, err := r.syncFreshTerminalStatus(ctx, after, true); err != nil {
			return err
		} else if terminal {
			return nil
		}
	}
	after.Status.ObservedGeneration = after.Generation
	if equality.Semantic.DeepEqual(before.Status, after.Status) {
		return nil
	}
	base := after.DeepCopy()
	base.Status = before.Status
	if err := r.Status().Patch(ctx, after, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch DevBoxCommit status: %w", err)
	}
	return nil
}

// finalize releases the build Job. The Job carries an owner reference, but an
// explicit delete makes the release prompt instead of waiting for the garbage
// collector, and it also covers a Job orphaned by an interrupted create.
func (r *DevBoxCommitReconciler) finalize(ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit) error {
	if !controllerutil.ContainsFinalizer(commit, CommitFinalizer) {
		return nil
	}
	if err := r.releaseBuildJob(ctx, commit); err != nil {
		return err
	}
	if err := r.releaseCommitAuthSecret(ctx, commit); err != nil {
		return err
	}
	if err := r.releaseCommitNetworkPolicy(ctx, commit); err != nil {
		return err
	}
	// A commit deleted mid-flight still holds a clone claim and a snapshot.
	// Releasing them is part of the finalizer contract, so an error here keeps
	// the commit around for a retry instead of leaking the storage.
	if err := r.releaseEphemeral(ctx, commit); err != nil {
		return err
	}
	if err := r.patchCommitFinalizer(ctx, commit, false); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("remove commit finalizer: %w", err)
	}
	return nil
}

// patchCommitFinalizer adds or removes the finalizer with a merge patch that
// carries metadata alone.
//
// A full Update cannot do this job: the spec is immutable by CEL, and the typed
// client always renders the optional changes struct, so a commit created from
// a manifest without changes goes out with changes: {} and is refused as a
// spec change. envtest never shows it because it creates every commit through
// the same typed client, which fills changes in from the start.
func (r *DevBoxCommitReconciler) patchCommitFinalizer(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, add bool,
) error {
	patched := commit.DeepCopy()
	if add {
		controllerutil.AddFinalizer(patched, CommitFinalizer)
	} else {
		controllerutil.RemoveFinalizer(patched, CommitFinalizer)
	}
	if err := r.Patch(ctx, patched, client.MergeFrom(commit)); err != nil {
		return err
	}
	*commit = *patched
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *DevBoxCommitReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder("devboxcommit")
	}
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if err := RegisterFieldIndexes(context.Background(), mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("register field indexes: %w", err)
	}
	r.UseFieldIndex = true

	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&devpilotv1alpha1.DevBoxCommit{}, builder.WithPredicates(generationOrDeletionPredicate())).
		Owns(&batchv1.Job{}, builder.WithPredicates(jobStatusPredicate())).
		Owns(&corev1.PersistentVolumeClaim{}, builder.WithPredicates(devBoxPVCPredicate()))
	if snapshotAPIAvailable(mgr.GetRESTMapper()) {
		ctrlBuilder = ctrlBuilder.
			Owns(&snapshotv1.VolumeSnapshot{})
	}
	if r.Config.EnableTenantNetworkPolicy {
		ctrlBuilder = ctrlBuilder.Owns(&networkingv1.NetworkPolicy{}, builder.WithPredicates(devBoxNetPolPredicate()))
	}
	return ctrlBuilder.
		WithOptions(controller.Options{MaxConcurrentReconciles: effectiveMaxConcurrentReconciles(r.MaxConcurrentReconciles)}).
		Named("devboxcommit").
		Complete(r)
}

func (r *DevBoxCommitReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func jobStatusPredicate() predicate.Predicate {
	return predicate.Funcs{
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldJob, okOld := e.ObjectOld.(*batchv1.Job)
			newJob, okNew := e.ObjectNew.(*batchv1.Job)
			if !okOld || !okNew {
				return true
			}
			return oldJob.Status.Succeeded != newJob.Status.Succeeded ||
				oldJob.Status.Failed != newJob.Status.Failed ||
				oldJob.Status.Active != newJob.Status.Active ||
				!equality.Semantic.DeepEqual(oldJob.Status.CompletionTime, newJob.Status.CompletionTime) ||
				oldJob.DeletionTimestamp.IsZero() != newJob.DeletionTimestamp.IsZero()
		},
	}
}

func isOwnedByCommit(obj metav1.Object, commit *devpilotv1alpha1.DevBoxCommit) bool {
	if obj == nil || commit == nil || obj.GetNamespace() != commit.Namespace {
		return false
	}
	if metav1.IsControlledBy(obj, commit) {
		return true
	}
	if commit.UID != "" || metav1.GetControllerOf(obj) != nil {
		return false
	}
	labels := obj.GetLabels()
	return labels[LabelManagedBy] == ValueManagedBy &&
		(labels[CommitJobLabel] == commit.Name || labels[CommitJobLabel] == boundedCommitLabelValue(commit.Name))
}

func boundedCommitChildName(commitName, suffix string) string {
	candidate := commitName + suffix
	if len(candidate) <= 63 {
		return candidate
	}
	sum := sha256.Sum256([]byte(commitName))
	hashSuffix := "-" + hex.EncodeToString(sum[:4]) + suffix
	maxPrefix := 63 - len(hashSuffix)
	prefix := strings.TrimRight(commitName[:maxPrefix], "-.")
	return prefix + hashSuffix
}

func boundedCommitLabelValue(commitName string) string {
	if len(commitName) <= 63 {
		return commitName
	}
	sum := sha256.Sum256([]byte(commitName))
	hashSuffix := "-" + hex.EncodeToString(sum[:4])
	maxPrefix := 63 - len(hashSuffix)
	prefix := strings.TrimRight(commitName[:maxPrefix], "-.")
	return prefix + hashSuffix
}

// reconstructCompactedCommitImages rebuilds repo:tag@digest references when
// devbox-commit compacted the "images" array out of /dev/termination-log to
// stay within kubelet's 4096-byte termination message cap.
func reconstructCompactedCommitImages(repository string, rawTags []string, manifestDigest string) []string {
	normDigest := policy.NormalizeDigest(manifestDigest)
	if normDigest == "" {
		return nil
	}
	destRepo, err := name.NewRepository(strings.TrimSpace(repository))
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{}, len(rawTags))
	tags := make([]string, 0, max(1, len(rawTags)))
	for _, t := range rawTags {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" || strings.ContainsAny(trimmed, "/:@") {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		tags = append(tags, trimmed)
	}
	if len(tags) == 0 {
		tags = []string{"latest"}
	}
	images := make([]string, 0, len(tags))
	for _, tag := range tags {
		images = append(images, destRepo.Tag(tag).Name()+"@"+normDigest)
	}
	return images
}

func commitImagesMatchDestination(images []string, repository string) bool {
	expectedRepo, err := name.NewRepository(strings.TrimSpace(repository))
	if err != nil {
		return false
	}
	for _, img := range images {
		ref, err := name.ParseReference(strings.TrimSpace(img))
		if err != nil {
			return false
		}
		if ref.Context().Name() != expectedRepo.Name() {
			return false
		}
	}
	return len(images) > 0
}

// buildJobName derives the Job name from the commit, bounded to <=63 chars so
// batch/v1 job-name label validation never deadlocks long commit names.
func buildJobName(commit *devpilotv1alpha1.DevBoxCommit) string {
	return boundedCommitChildName(commit.Name, CommitJobSuffix)
}

// cleanPackageCache applies the true default the CRD declares when the field is
// omitted by a client that bypassed schema defaulting.
func cleanPackageCache(spec devpilotv1alpha1.DevBoxCommitSpec) bool {
	return spec.CleanPackageCache == nil || *spec.CleanPackageCache
}

// envPairs renders the config env overlay as the CLI's JSON array of
// NAME=VALUE entries, or "" when there is nothing to set.
func envPairs(env []devpilotv1alpha1.NameValue) string {
	if len(env) == 0 {
		return ""
	}
	pairs := make([]string, 0, len(env))
	for _, entry := range env {
		if policy.IsReservedCommitEnvKey(entry.Name) {
			continue
		}
		pairs = append(pairs, entry.Name+"="+entry.Value)
	}
	if len(pairs) == 0 {
		return ""
	}
	data, err := json.Marshal(pairs)
	if err != nil {
		return ""
	}
	return string(data)
}

// classifyCommitBuildError unwraps JSON termination payloads ({"error":"..."})
// written by devbox-commit and maps Harbor/OCI destination 404 / project-not-
// found push failures to a clear, actionable status message without ever
// attempting to auto-create the Harbor project.
func classifyCommitBuildError(destinationRepo, raw string) (reason, message string) {
	detail := strings.TrimSpace(raw)
	if detail == "" {
		return "BuildFailed", "the build Job failed"
	}
	if strings.HasPrefix(detail, "{") {
		var parsed buildResult
		if err := json.Unmarshal([]byte(detail), &parsed); err == nil && strings.TrimSpace(parsed.Error) != "" {
			detail = strings.TrimSpace(parsed.Error)
		}
	}
	if isDestinationProjectNotFoundError(detail) {
		return "RegistryProjectNotFound", fmt.Sprintf(
			"target registry project for %s is not initialized (Harbor 404 / project not found); "+
				"provision the tenant registry project before retrying: %s",
			strings.TrimSpace(destinationRepo), detail,
		)
	}
	return "BuildFailed", detail
}

func isDestinationProjectNotFoundError(detail string) bool {
	lower := strings.ToLower(detail)
	if strings.Contains(lower, "read base image") {
		return false
	}
	if strings.Contains(lower, "project") && strings.Contains(lower, "not found") {
		return true
	}
	if strings.Contains(lower, "name_unknown") {
		return true
	}
	hasNotFound := strings.Contains(lower, "404") || strings.Contains(lower, "not_found")
	if !hasNotFound {
		return false
	}
	return strings.Contains(lower, "push ") ||
		strings.Contains(lower, "upload") ||
		strings.Contains(lower, "blobs/uploads") ||
		strings.Contains(lower, "manifests/") ||
		strings.Contains(lower, "tag ")
}
