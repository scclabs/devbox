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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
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
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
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
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;create
// +kubebuilder:rbac:groups="",resources=pods/exec,verbs=create
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotcontents,verbs=get;list;watch;create;delete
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
	// CommitResultPath is the termination message path the binary writes and
	// the kubelet copies into the container's terminated state.
	CommitResultPath = "/dev/termination-log"
	// CommitJobLabel marks the build Job for convenient selection.
	CommitJobLabel = devpilotv1alpha1.LabelCommit

	requeueWhileCommitting = 5 * time.Second
	modelCacheWarningBytes = int64(5) << 30
)

// CommitConditionReady summarises whether the image was published.
const CommitConditionReady = devpilotv1alpha1.ConditionReady

type buildStats struct {
	ModelCacheBytes int64 `json:"modelCacheBytes"`
}

// buildResult is the JSON summary devbox-commit writes to the termination log.
// Every field is optional here so a failure payload, which carries only error,
// decodes into the same struct.
type buildResult struct {
	BaseDigest     string     `json:"baseDigest"`
	ManifestDigest string     `json:"manifestDigest"`
	ConfigDigest   string     `json:"configDigest"`
	DiffID         string     `json:"diffID"`
	LayerSize      int64      `json:"layerSize"`
	Images         []string   `json:"images"`
	Stats          buildStats `json:"stats"`
	Error          string     `json:"error"`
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
func (r *DevBoxCommitReconciler) validateDestinationRepository(commit *devpilotv1alpha1.DevBoxCommit) error {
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
	targetNS := r.jobNamespace(commit)
	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: targetNS, Name: buildJobName(commit)}, job); err == nil {
		if !isOwnedByCommit(job, commit) {
			_ = r.failCommit(ctx, commit, reasonResourceConflict,
				fmt.Errorf("%w: build job %s/%s", errResourceNotOwned, job.Namespace, job.Name))
			return nil, commitSource{}, false, nil
		}
		return job, commitSource{Namespace: targetNS, Mode: commit.Status.Mode}, false, nil
	} else if !isNotFound(err) {
		return nil, commitSource{}, false, fmt.Errorf("get commit build job %s/%s: %w", targetNS, buildJobName(commit), err)
	}
	// If the controller upgraded mid-commit from a legacy project-namespace Job,
	// keep observing that Job until it finishes rather than launching a second one.
	if targetNS != commit.Namespace {
		if err := r.Get(ctx, types.NamespacedName{Namespace: commit.Namespace, Name: buildJobName(commit)}, job); err == nil {
			if !isOwnedByCommit(job, commit) {
				_ = r.failCommit(ctx, commit, reasonResourceConflict,
					fmt.Errorf("%w: build job %s/%s", errResourceNotOwned, job.Namespace, job.Name))
				return nil, commitSource{}, false, nil
			}
			return job, commitSource{Namespace: commit.Namespace, Mode: commit.Status.Mode}, false, nil
		} else if !isNotFound(err) {
			return nil, commitSource{}, false, fmt.Errorf("get legacy commit build job %s/%s: %w", commit.Namespace, buildJobName(commit), err)
		}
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

	targetNS := source.Namespace
	if targetNS == "" {
		targetNS = commit.Namespace
	}
	pvcName := source.PVCName
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: targetNS, Name: pvcName}, pvc); err != nil {
		if isNotFound(err) {
			return nil, r.failCommit(ctx, commit, "RootDiskMissing",
				fmt.Errorf("commit source claim %s/%s of devbox %s does not exist", targetNS, pvcName, box.Name))
		}
		return nil, fmt.Errorf("get root disk claim %s/%s: %w", targetNS, pvcName, err)
	}

	credential, err := r.syncRegistryCredential(ctx, commit)
	if err != nil {
		if isPermanentCommitError(err) {
			return nil, r.failCommit(ctx, commit, "RegistryCredentialFailed", err)
		}
		return nil, err
	}
	arch := r.commitTargetArch(ctx, box)
	job, err := r.buildJobWithArch(commit, box, source, credential, arch)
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

// buildJobWithArch assembles the isolated build Job. It mounts the source claim
// read-only and gives the container no credentials beyond the registry secret,
// so a compromised commit binary cannot write the source or assume a cluster
// role.
func (r *DevBoxCommitReconciler) buildJobWithArch(
	commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox, source commitSource, credential, arch string,
) (*batchv1.Job, error) {
	backoff := int32(0)
	runAsNonRoot := false
	targetNS := source.Namespace
	if targetNS == "" {
		targetNS = commit.Namespace
	}
	jobLabels := map[string]string{
		LabelManagedBy:  ValueManagedBy,
		LabelDevBoxName: commit.Spec.DevBoxName,
		CommitJobLabel:  commit.Name,
	}
	podLabels := map[string]string{
		LabelManagedBy:    ValueManagedBy,
		LabelDevBoxName:   commit.Spec.DevBoxName,
		CommitJobLabel:    commit.Name,
		LabelWorkloadRole: WorkloadRoleHelper,
	}
	if targetNS != commit.Namespace {
		jobLabels[LabelProjectNS] = commit.Namespace
		podLabels[LabelProjectNS] = commit.Namespace
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      buildJobName(commit),
			Namespace: targetNS,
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
					Volumes:    r.commitVolumes(source.PVCName, credential),
					Containers: []corev1.Container{r.commitContainer(commit, box, credential, arch)},
				},
			},
		},
	}
	if targetNS == commit.Namespace {
		if err := controllerutil.SetControllerReference(commit, job, r.Scheme); err != nil {
			return nil, fmt.Errorf("set owner reference on build job: %w", err)
		}
	}
	return job, nil
}

// commitUserID is the identity the build runs as. It has to be root: the
// snapshot carries an overlay written by root-owned processes inside the
// DevBox, and devbox-init leaves its pin in a 0600 .meta/base-image.json, so
// a non-root reader fails on the very first file it opens. The image itself
// still declares USER nonroot; only the pod overrides it.
const commitUserID = 0

func (r *DevBoxCommitReconciler) commitVolumes(pvcName, credential string) []corev1.Volume {
	scratchLimit := r.Config.EffectiveCommitScratchSizeLimit()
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
	if credential != "" {
		vols = append(vols, corev1.Volume{
			Name: "registry",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: credential,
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
	// Pass the operator-tracked base image and digest explicitly so devbox-commit
	// does not trust a user-tamperable .meta/base-image.json on the root disk.
	if box != nil {
		baseImage := strings.TrimSpace(box.Status.ActiveImage)
		if baseImage == "" {
			baseImage = strings.TrimSpace(box.Spec.Image)
		}
		if baseImage != "" {
			args = append(args, "--base-image="+baseImage)
		}
		if baseDigest := strings.TrimSpace(box.Status.ActiveImageDigest); baseDigest != "" {
			args = append(args, "--base-digest="+baseDigest)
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
	if credential != "" {
		env = append(env, corev1.EnvVar{Name: "DOCKER_CONFIG", Value: CommitRegistryMount})
		mounts = append(mounts, corev1.VolumeMount{
			Name: "registry", MountPath: CommitRegistryMount, ReadOnly: true,
		})
	}

	allowPrivilege := false
	readOnlyRoot := true
	return corev1.Container{
		Name:            CommitContainerName,
		Image:           r.Config.CommitImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Args:            args,
		Env:             env,
		Resources:       r.Config.EffectiveCommitResources(),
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
		message := "the build Job failed"
		if detail := r.terminationMessage(ctx, job); detail != "" {
			message = detail
		}
		return ctrl.Result{}, r.failCommit(ctx, commit, "BuildFailed", errors.New(message))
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
	raw := r.terminationMessage(ctx, job)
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
		return r.failCommit(ctx, commit, "BuildFailed", errors.New(result.Error))
	}
	if result.ManifestDigest == "" || len(result.Images) == 0 {
		return r.failCommit(ctx, commit, "ResultIncomplete",
			errors.New("the build Job result carries no manifest digest"))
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
	commit.Status.BaseImageDigest = result.BaseDigest
	commit.Status.CompletionTime = &now
	commit.Status.Message = fmt.Sprintf("Pushed %s", result.Images[0])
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
	targetNode := box.Status.LastNodeName
	if targetNode == "" {
		targetNode = box.Status.NodeName
	}
	if targetNode == "" {
		return ""
	}

	pullSecrets := r.postCommitPrewarmPullSecrets(ctx, commit, box)

	ipw := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{
			Name: prewarmPodName("commit-"+commit.Namespace, commit.Name),
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: box.Name,
				CommitJobLabel:  commit.Name,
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

func (r *DevBoxCommitReconciler) postCommitPrewarmPullSecrets(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit, box *devpilotv1alpha1.DevBox,
) []devpilotv1alpha1.PrewarmSecretReference {
	seen := make(map[string]struct{})
	var out []devpilotv1alpha1.PrewarmSecretReference
	add := func(ns, secretName string) {
		if ns == "" || secretName == "" {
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
	// Never attach push credentials from an isolated build namespace to a
	// cluster-scoped ImagePrewarm: ImagePrewarm only needs pull secrets already
	// belonging to the DevBox (or the project secret when isolation is off).
	if regSecret := r.Config.RegistrySecret; regSecret != "" && r.buildNamespace(commit) == "" {
		sec := &corev1.Secret{}
		if err := r.reader().Get(ctx, types.NamespacedName{Namespace: commit.Namespace, Name: regSecret}, sec); err == nil {
			add(commit.Namespace, regSecret)
		}
	}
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

// terminationMessage returns the message the commit binary wrote. The kubelet
// copies the file into the container state, so no second log stream is needed.
func (r *DevBoxCommitReconciler) terminationMessage(ctx context.Context, job *batchv1.Job) string {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		logf.FromContext(ctx).Error(err, "Could not list the build Job pods", "job", job.Name)
		return ""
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
				return state.Message
			}
			if state := status.LastTerminationState.Terminated; state != nil && state.Message != "" {
				return state.Message
			}
		}
	}
	return ""
}

// commitInProgress reports whether an earlier commit of the same DevBox still
// holds the lock. Two builds reading one root disk would race on the same PVC.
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
		if other.Name == commit.Name || other.Spec.DevBoxName != commit.Spec.DevBoxName || !other.Active() {
			continue
		}
		// The oldest active commit wins; the rest wait their turn.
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

// requestsForIsolatedBuildObject maps build-namespace Jobs, VolumeSnapshots,
// and clone PVCs (which cannot carry cross-namespace OwnerReferences) back to
// the DevBoxCommit in the project namespace.
func requestsForIsolatedBuildObject(_ context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	if labels[LabelManagedBy] != ValueManagedBy {
		return nil
	}
	projectNS := labels[LabelProjectNS]
	commitName := labels[CommitJobLabel]
	if projectNS == "" || commitName == "" {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{Namespace: projectNS, Name: commitName},
	}}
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

	mapIsolated := handler.EnqueueRequestsFromMapFunc(requestsForIsolatedBuildObject)
	isolatedPred := isolatedBuildObjectPredicate()
	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&devpilotv1alpha1.DevBoxCommit{}, builder.WithPredicates(generationOrDeletionPredicate())).
		Owns(&batchv1.Job{}, builder.WithPredicates(jobStatusPredicate())).
		Owns(&corev1.PersistentVolumeClaim{}, builder.WithPredicates(devBoxPVCPredicate())).
		// Watch cross-namespace build Job and clone PVC in <project><suffix>
		// (filtered strictly to objects carrying LabelProjectNS so same-namespace
		// owned objects are not reconciled twice).
		Watches(&batchv1.Job{}, mapIsolated, builder.WithPredicates(isolatedPred, jobStatusPredicate())).
		Watches(&corev1.PersistentVolumeClaim{}, mapIsolated, builder.WithPredicates(isolatedPred, devBoxPVCPredicate()))
	if snapshotAPIAvailable(mgr.GetRESTMapper()) {
		ctrlBuilder = ctrlBuilder.
			Owns(&snapshotv1.VolumeSnapshot{}).
			Watches(&snapshotv1.VolumeSnapshot{}, mapIsolated, builder.WithPredicates(isolatedPred))
	}
	return ctrlBuilder.
		WithOptions(controller.Options{MaxConcurrentReconciles: effectiveMaxConcurrentReconciles(r.MaxConcurrentReconciles)}).
		Named("devboxcommit").
		Complete(r)
}

func isolatedBuildObjectPredicate() predicate.Predicate {
	match := func(obj client.Object) bool {
		if obj == nil {
			return false
		}
		lbls := obj.GetLabels()
		return lbls[LabelManagedBy] == ValueManagedBy && lbls[LabelProjectNS] != "" && lbls[CommitJobLabel] != ""
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return match(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return match(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return match(e.ObjectNew) },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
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
	if obj == nil || commit == nil {
		return false
	}
	if obj.GetNamespace() == commit.Namespace {
		if metav1.IsControlledBy(obj, commit) {
			return true
		}
		if commit.UID != "" || metav1.GetControllerOf(obj) != nil {
			return false
		}
		labels := obj.GetLabels()
		return labels[LabelManagedBy] == ValueManagedBy && labels[CommitJobLabel] == commit.Name
	}
	if metav1.GetControllerOf(obj) != nil {
		return false
	}
	labels := obj.GetLabels()
	return labels[LabelManagedBy] == ValueManagedBy &&
		labels[LabelProjectNS] == commit.Namespace &&
		labels[CommitJobLabel] == commit.Name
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

// buildJobName derives the Job name from the commit, which is unique per
// namespace, so a commit never adopts another commit's build.
func buildJobName(commit *devpilotv1alpha1.DevBoxCommit) string {
	return commit.Name + CommitJobSuffix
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
		pairs = append(pairs, entry.Name+"="+entry.Value)
	}
	data, err := json.Marshal(pairs)
	if err != nil {
		return ""
	}
	return string(data)
}
