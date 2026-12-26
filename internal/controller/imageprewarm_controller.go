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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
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
	"github.com/scclabs/devbox/internal/policy"
)

const (
	// PrewarmFinalizer ensures owned zero-GPU pre-warm Pods are cleaned up
	// cleanly even in environments without a garbage collector controller.
	PrewarmFinalizer = "devbox.scclabs.dev/imageprewarm"

	defaultPrewarmMaxConcurrency int32 = 5
	prewarmSentinelCPU                 = "5m"
	prewarmSentinelMemory              = "8Mi"
	prewarmNoopCPU                     = "50m"
	prewarmNoopMemory                  = "64Mi"
)

var errPrewarmResourceConflict = errors.New("prewarm resource conflict")

type syncedSecretState struct {
	generation int64
	hasMirrors bool
}

// ImagePrewarmReconciler reconciles an ImagePrewarm object.
type ImagePrewarmReconciler struct {
	client.Client
	// APIReader bypasses the informer cache for Secrets and Namespaces. Nil
	// falls back to Client.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Config    Config
	Images    ImageResolver
	Recorder  events.EventRecorder
	// NodeIndex provides O(1) eligible-node and cached-image lookups across
	// cluster nodes. Nil falls back to listing Nodes from the client.
	NodeIndex *NodeImageIndex
	// MaxConcurrentReconciles controls worker concurrency; <=0 defaults to 10.
	MaxConcurrentReconciles int

	// syncedSecretGen tracks the last observed generation and whether an
	// ImagePrewarm has mirrored pull secrets in prewarmNS so steady-state
	// reconciles avoid uncached Secret LIST calls.
	syncedSecretGen sync.Map

	// resolvedPullRefs records the effective pull repository selected when
	// ensureResolvedDigest resolved the current generation/digest (preserving
	// upstream fallback when a configured registry mirror failed).
	resolvedPullRefs sync.Map
}

type prewarmPullRefState struct {
	generation int64
	digest     string
	pullImage  string
}

func (r *ImagePrewarmReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=imageprewarms,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=imageprewarms/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=devbox.scclabs.dev,resources=imageprewarms/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;create;update;delete
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile drives an ImagePrewarm rollout across all matching cluster nodes.
func (r *ImagePrewarmReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	ipw := &devpilotv1alpha1.ImagePrewarm{}
	if err := r.Get(ctx, req.NamespacedName, ipw); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ipw.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalize(ctx, ipw)
	}
	if !controllerutil.ContainsFinalizer(ipw, PrewarmFinalizer) {
		if err := r.patchFinalizer(ctx, ipw, true); err != nil {
			return ctrl.Result{}, fmt.Errorf("add imageprewarm finalizer: %w", err)
		}
	}

	original := ipw.DeepCopy()
	result, expired, err := r.reconcilePrewarm(ctx, ipw)
	if expired {
		log.Info("Deleting expired ImagePrewarm", "imageprewarm", ipw.Name)
		if delErr := r.Delete(ctx, ipw); delErr != nil && !isNotFound(delErr) {
			return ctrl.Result{}, fmt.Errorf("delete expired imageprewarm %s: %w", ipw.Name, delErr)
		}
		return ctrl.Result{}, nil
	}
	if statusErr := r.patchStatus(ctx, original, ipw); statusErr != nil {
		return result, statusErr
	}
	return result, err
}

func (r *ImagePrewarmReconciler) reconcilePrewarm(
	ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm,
) (ctrl.Result, bool, error) {
	if r.Config.InitImage == "" {
		err := errors.New("devbox init image must be set")
		r.markDegraded(ipw, "InitImageMissing", err.Error())
		return ctrl.Result{}, false, err
	}

	prewarmNS := r.Config.PrewarmNamespaceOrDefault()

	if err := validateImageAllowed(r.Config, ipw.Spec.Image); err != nil {
		r.markDegraded(ipw, reasonImageRegistryForbidden, err.Error())
		r.eventf(ipw, corev1.EventTypeWarning, reasonImageRegistryForbidden, err.Error())
		return ctrl.Result{}, false, nil
	}
	if err := validatePrewarmTolerations(ipw.Spec.Tolerations); err != nil {
		r.markDegraded(ipw, "TolerationForbidden", err.Error())
		r.eventf(ipw, corev1.EventTypeWarning, "TolerationForbidden", err.Error())
		return ctrl.Result{}, false, nil
	}

	genChanged := ipw.Status.ObservedGeneration != ipw.Generation
	if err := r.ensureResolvedDigest(ctx, ipw, prewarmNS); err != nil {
		r.markDegraded(ipw, "ImageResolutionFailed", err.Error())
		r.eventf(ipw, corev1.EventTypeWarning, "ImageResolutionFailed", err.Error())
		return ctrl.Result{}, false, err
	}

	eligible, cachedByNode, podsByNode, err := r.collectNodesAndPods(ctx, ipw, prewarmNS)
	if err != nil {
		return ctrl.Result{}, false, err
	}

	pullImage := r.effectivePrewarmPullImage(ctx, ipw, prewarmNS, podsByNode)
	targetImage := pinnedImageRef(pullImage, ipw.Status.ResolvedDigest)
	counts, pendingNodes, err := r.evaluateNodes(ctx, ipw, eligible, cachedByNode, podsByNode, targetImage)
	if err != nil {
		return ctrl.Result{}, false, err
	}

	needPullSecrets := len(pendingNodes) > 0 || counts.inProgress > 0 || (ipw.Spec.PinImage && genChanged)
	if needPullSecrets {
		pullSecrets, syncErr := r.syncPrewarmPullSecrets(ctx, ipw, prewarmNS)
		if syncErr != nil {
			r.markDegraded(ipw, "PullSecretSyncFailed", syncErr.Error())
			return ctrl.Result{}, false, syncErr
		}
		counts.inProgress, err = r.launchPrewarmPods(ctx, ipw, prewarmNS, pendingNodes, targetImage, pullSecrets, counts.inProgress)
		if err != nil {
			if errors.Is(err, errPrewarmResourceConflict) {
				return ctrl.Result{}, false, nil
			}
			return ctrl.Result{}, false, err
		}
	} else if genChanged && len(ipw.Spec.ImagePullSecrets) > 0 {
		if valErr := r.validatePrewarmPullSecrets(ctx, ipw, prewarmNS); valErr != nil {
			r.markDegraded(ipw, "PullSecretSyncFailed", valErr.Error())
			return ctrl.Result{}, false, valErr
		}
	}

	// Only mark ObservedGeneration once digest resolution and pull-secret
	// validation/sync succeed so retries never skip validation on Degraded specs.
	ipw.Status.ObservedGeneration = ipw.Generation

	res, expired := r.updateRolloutStatus(ipw, int32(len(eligible)), counts)
	if !expired && counts.inProgress == 0 && len(pendingNodes) == 0 &&
		((ipw.Status.Phase == devpilotv1alpha1.ImagePrewarmPhaseCompleted && !ipw.Spec.PinImage) ||
			ipw.Status.Phase == devpilotv1alpha1.ImagePrewarmPhaseDegraded) {
		if pruneErr := r.pruneTrackedMirroredPullSecrets(ctx, ipw, prewarmNS); pruneErr != nil {
			return res, false, pruneErr
		}
	}
	return res, expired, nil
}

func validatePrewarmTolerations(tolerations []corev1.Toleration) error {
	for i, t := range tolerations {
		if policy.IsForbiddenToleration(t.Key, string(t.Operator)) {
			return fmt.Errorf("tolerations[%d]: tolerating %q is forbidden", i, t.Key)
		}
	}
	return nil
}

type prewarmCounts struct {
	warmed     int32
	inProgress int32
	failed     int32
}

func (r *ImagePrewarmReconciler) prewarmKeychain(ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, prewarmNS string) authn.Keychain {
	if r.reader() == nil {
		return authn.DefaultKeychain
	}
	seen := make(map[secretRefKey]struct{}, len(ipw.Spec.ImagePullSecrets))
	secrets := make([]*corev1.Secret, 0, len(ipw.Spec.ImagePullSecrets))
	load := func(ns, name string) {
		if ns == "" || name == "" {
			return
		}
		k := secretRefKey{namespace: ns, secret: name}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		if policy.IsManagedSecretName(name) || (r.Config.RegistrySecret != "" && name == r.Config.RegistrySecret) {
			return
		}
		if commitPull := strings.TrimSpace(r.Config.CommitPullSecret); commitPull != "" && name == commitPull &&
			!r.Config.AllowOperatorCommitPullSecretForImage(ns, ipw.Spec.Image) {
			return
		}
		sec := &corev1.Secret{}
		if err := r.reader().Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, sec); err == nil {
			if isForbiddenPrewarmSecret(sec) {
				return
			}
			if sec.Type != corev1.SecretTypeDockerConfigJson && sec.Type != corev1.SecretTypeDockercfg {
				return
			}
			secrets = append(secrets, sec)
		}
	}
	for _, ref := range ipw.Spec.ImagePullSecrets {
		ns := ref.Namespace
		if ns == "" {
			ns = prewarmNS
		}
		load(ns, ref.Name)
	}
	return dockerConfigKeychain(secrets...)
}

func (r *ImagePrewarmReconciler) imageResolver() ImageResolver {
	if r.Images != nil {
		return r.Images
	}
	return RegistryResolver{}
}

func (r *ImagePrewarmReconciler) mirrorImageForPrewarm(
	ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, prewarmNS, image string,
) (string, bool) {
	if len(r.Config.RegistryMirrors) == 0 {
		return strings.TrimSpace(image), false
	}
	upstreamHost := imageRegistryHost(image)
	hasUpstreamAuth := false
	if ipw != nil && upstreamHost != "" && len(ipw.Spec.ImagePullSecrets) > 0 {
		refs := make([]types.NamespacedName, 0, len(ipw.Spec.ImagePullSecrets))
		commitPull := strings.TrimSpace(r.Config.CommitPullSecret)
		for _, ref := range ipw.Spec.ImagePullSecrets {
			ns := strings.TrimSpace(ref.Namespace)
			if ns == "" {
				ns = prewarmNS
			}
			name := strings.TrimSpace(ref.Name)
			if name == "" || policy.IsManagedSecretName(name) ||
				(r.Config.RegistrySecret != "" && name == r.Config.RegistrySecret) ||
				(commitPull != "" && name == commitPull && !r.Config.AllowOperatorCommitPullSecretForImage(ns, ipw.Spec.Image)) {
				continue
			}
			sec := &corev1.Secret{}
			if err := r.reader().Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, sec); err != nil || isForbiddenPrewarmSecret(sec) {
				continue
			}
			refs = append(refs, types.NamespacedName{Namespace: ns, Name: name})
		}
		if len(refs) > 0 {
			hasUpstreamAuth = secretsHaveAuthForRegistry(ctx, r.reader(), refs, upstreamHost)
		}
	}
	return r.Config.RewriteMirrorImage(image, hasUpstreamAuth)
}

func (r *ImagePrewarmReconciler) resolvePrewarmImage(ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, prewarmNS string) (ImageInfo, error) {
	pullImage, mirrored := r.mirrorImageForPrewarm(ctx, ipw, prewarmNS, ipw.Spec.Image)
	arch := targetArchForSelector(r.Config, ipw.Spec.NodeSelector)
	keychainFn := func() authn.Keychain {
		return r.prewarmKeychain(ctx, ipw, prewarmNS)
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
		info.ImageRef = ipw.Spec.Image
		if mirrored {
			info.PullImageRef = pullImage
		}
		return info, nil
	}
	if !mirrored || pullImage == ipw.Spec.Image || strings.Contains(err.Error(), "defines forbidden environment variable") {
		return ImageInfo{}, err
	}
	logf.FromContext(ctx).Info("Mirror prewarm image resolution failed, falling back to upstream",
		"image", ipw.Spec.Image, "mirror", pullImage, "error", err.Error())
	fallbackInfo, fallbackErr := resolveWithOptions(
		ctx,
		r.imageResolver(),
		ipw.Spec.Image,
		arch,
		r.Config.EffectiveAllowedInternalRegistries(),
		r.Config.CommitRegistryCAFile,
		keychainFn,
	)
	if fallbackErr != nil {
		return ImageInfo{}, fmt.Errorf("mirror %q failed (%w); upstream fallback failed: %w", pullImage, err, fallbackErr)
	}
	fallbackInfo.ImageRef = ipw.Spec.Image
	fallbackInfo.PullImageRef = ""
	return fallbackInfo, nil
}

func (r *ImagePrewarmReconciler) ensureResolvedDigest(ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, prewarmNS string) error {
	if ipw.Status.ResolvedDigest == "" || ipw.Status.ObservedGeneration != ipw.Generation {
		info, err := r.resolvePrewarmImage(ctx, ipw, prewarmNS)
		if err != nil {
			return err
		}
		ipw.Status.ResolvedDigest = info.Digest
		r.resolvedPullRefs.Store(ipw.Name, prewarmPullRefState{
			generation: ipw.Generation,
			digest:     info.Digest,
			pullImage:  info.EffectivePullImageRef(),
		})
	}
	return nil
}

func (r *ImagePrewarmReconciler) effectivePrewarmPullImage(
	ctx context.Context,
	ipw *devpilotv1alpha1.ImagePrewarm,
	prewarmNS string,
	podsByNode map[string]*corev1.Pod,
) string {
	if raw, ok := r.resolvedPullRefs.Load(ipw.Name); ok {
		if st, ok := raw.(prewarmPullRefState); ok &&
			st.generation == ipw.Generation &&
			st.digest == ipw.Status.ResolvedDigest &&
			st.pullImage != "" {
			return st.pullImage
		}
	}
	pullImage, mirrored := r.mirrorImageForPrewarm(ctx, ipw, prewarmNS, ipw.Spec.Image)
	if !mirrored || pullImage == strings.TrimSpace(ipw.Spec.Image) || ipw.Status.ResolvedDigest == "" {
		return pullImage
	}
	// Survive controller restarts mid-rollout: if active prewarm Pods were
	// already launched against the upstream reference after a mirror fallback,
	// keep using upstream rather than churning them onto the broken mirror.
	upstreamPinned := pinnedImageRef(ipw.Spec.Image, ipw.Status.ResolvedDigest)
	for _, pod := range podsByNode {
		if pod != nil && len(pod.Spec.Containers) > 0 && pod.Spec.Containers[0].Image == upstreamPinned {
			return strings.TrimSpace(ipw.Spec.Image)
		}
	}
	return pullImage
}

// AnnotationCredentialSource records where a mirrored pull secret was copied from.
const AnnotationCredentialSource = "devbox.scclabs.dev/credential-source"

func credentialCopy(
	namespace, name string, source *corev1.Secret, labels, annotations map[string]string,
) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   namespace,
			Name:        name,
			Labels:      labels,
			Annotations: annotations,
		},
		Type: source.Type,
		Data: source.Data,
	}
}

func sameSecretData(a, b map[string][]byte) bool {
	return maps.EqualFunc(a, b, bytes.Equal)
}

func isForbiddenPrewarmSecret(sec *corev1.Secret) bool {
	if sec == nil {
		return false
	}
	return sec.Labels[LabelManagedBy] == ValueManagedBy || isManagedDevBoxSecret(sec)
}

func (r *ImagePrewarmReconciler) validateSourcePullSecret(
	ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, srcNS, name, prewarmNS string,
) (*corev1.Secret, error) {
	if srcNS == "" {
		srcNS = prewarmNS
	}
	if policy.IsManagedSecretName(name) || (r.Config.RegistrySecret != "" && name == r.Config.RegistrySecret) {
		return nil, fmt.Errorf("pull secret %s/%s matches an operator-managed secret name and is forbidden", srcNS, name)
	}
	if commitPull := strings.TrimSpace(r.Config.CommitPullSecret); commitPull != "" && name == commitPull {
		targetImg := ""
		if ipw != nil {
			targetImg = ipw.Spec.Image
		}
		if !r.Config.AllowOperatorCommitPullSecretForImage(srcNS, targetImg) {
			return nil, fmt.Errorf("pull secret %s/%s matches operator commit pull secret and is not authorized for image %q", srcNS, name, targetImg)
		}
	}
	src := &corev1.Secret{}
	if err := r.reader().Get(ctx, types.NamespacedName{Namespace: srcNS, Name: name}, src); err != nil {
		return nil, fmt.Errorf("read pull secret %s/%s: %w", srcNS, name, err)
	}
	if isForbiddenPrewarmSecret(src) {
		return nil, fmt.Errorf("pull secret %s/%s is operator-managed and cannot be used", srcNS, name)
	}
	// Only registry credentials may be referenced or mirrored: accepting an
	// arbitrary Secret would let an ImagePrewarm author copy or mount it.
	if src.Type != corev1.SecretTypeDockerConfigJson && src.Type != corev1.SecretTypeDockercfg {
		return nil, fmt.Errorf("pull secret %s/%s has type %q; only %s or %s can be mirrored",
			srcNS, name, src.Type, corev1.SecretTypeDockerConfigJson, corev1.SecretTypeDockercfg)
	}
	return src, nil
}

func (r *ImagePrewarmReconciler) validatePrewarmPullSecrets(
	ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, prewarmNS string,
) error {
	for _, ref := range ipw.Spec.ImagePullSecrets {
		if ref.Name == "" {
			continue
		}
		srcNS := ref.Namespace
		if srcNS == "" {
			srcNS = prewarmNS
		}
		if _, err := r.validateSourcePullSecret(ctx, ipw, srcNS, ref.Name, prewarmNS); err != nil {
			return err
		}
	}
	return nil
}

func hasCrossNamespacePullSecret(ipw *devpilotv1alpha1.ImagePrewarm, prewarmNS string) bool {
	for _, ref := range ipw.Spec.ImagePullSecrets {
		if ref.Name != "" && ref.Namespace != "" && ref.Namespace != prewarmNS {
			return true
		}
	}
	return false
}

// syncPrewarmPullSecrets ensures every pull secret referenced by ipw is
// available inside prewarmNS. Same-namespace secrets are validated and
// referenced directly; cross-namespace secrets are transiently mirrored into
// prewarmNS with an owner reference so they are cleaned up when the
// ImagePrewarm finishes or is deleted.
func (r *ImagePrewarmReconciler) syncPrewarmPullSecrets(
	ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, prewarmNS string,
) ([]corev1.LocalObjectReference, error) {
	seen := make(map[string]struct{}, len(ipw.Spec.ImagePullSecrets))
	out := make([]corev1.LocalObjectReference, 0, len(ipw.Spec.ImagePullSecrets))
	hasMirrors := false
	for _, ref := range ipw.Spec.ImagePullSecrets {
		if ref.Name == "" {
			continue
		}
		srcNS := ref.Namespace
		if srcNS == "" {
			srcNS = prewarmNS
		}
		src, err := r.validateSourcePullSecret(ctx, ipw, srcNS, ref.Name, prewarmNS)
		if err != nil {
			return nil, err
		}
		if srcNS == prewarmNS {
			if _, dup := seen[ref.Name]; !dup {
				seen[ref.Name] = struct{}{}
				out = append(out, corev1.LocalObjectReference{Name: ref.Name})
			}
			continue
		}
		mirrorName := prewarmPodName(ipw.Name+"-pull", srcNS+"-"+ref.Name)
		mirror := credentialCopy(prewarmNS, mirrorName, src, map[string]string{
			LabelManagedBy:    ValueManagedBy,
			LabelImagePrewarm: boundedPrewarmLabelValue(ipw.Name),
		}, map[string]string{
			AnnotationCredentialSource: srcNS + "/" + ref.Name,
		})
		if err := controllerutil.SetControllerReference(ipw, mirror, r.Scheme); err != nil {
			return nil, fmt.Errorf("set owner reference on mirrored pull secret %s: %w", mirrorName, err)
		}
		if err := r.upsertMirroredPullSecret(ctx, ipw, mirror); err != nil {
			return nil, err
		}
		hasMirrors = true
		if _, dup := seen[mirrorName]; !dup {
			seen[mirrorName] = struct{}{}
			out = append(out, corev1.LocalObjectReference{Name: mirrorName})
		}
	}

	prev, seenPrev := r.loadSyncedSecretState(ipw.Name)
	needPrune := false
	if hasMirrors {
		needPrune = !seenPrev || prev.generation != ipw.Generation || !prev.hasMirrors
	} else {
		needPrune = (seenPrev && prev.hasMirrors) || (!seenPrev && ipw.Generation > 1)
	}
	if needPrune {
		if err := r.pruneMirroredPullSecrets(ctx, ipw, prewarmNS, seen); err != nil {
			return nil, err
		}
	}
	r.syncedSecretGen.Store(ipw.Name, syncedSecretState{generation: ipw.Generation, hasMirrors: hasMirrors})

	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func (r *ImagePrewarmReconciler) loadSyncedSecretState(name string) (syncedSecretState, bool) {
	raw, ok := r.syncedSecretGen.Load(name)
	if !ok {
		return syncedSecretState{}, false
	}
	st, ok := raw.(syncedSecretState)
	return st, ok
}

func (r *ImagePrewarmReconciler) upsertMirroredPullSecret(
	ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, mirror *corev1.Secret,
) error {
	key := client.ObjectKeyFromObject(mirror)
	existing := &corev1.Secret{}
	err := r.reader().Get(ctx, key, existing)
	if isNotFound(err) {
		createErr := r.Create(ctx, mirror)
		if createErr == nil {
			return nil
		}
		if !isAlreadyExists(createErr) {
			return fmt.Errorf("create mirrored pull secret %s/%s: %w", mirror.Namespace, mirror.Name, createErr)
		}
		if err = r.reader().Get(ctx, key, existing); err != nil {
			return fmt.Errorf("re-read mirrored pull secret %s/%s: %w", mirror.Namespace, mirror.Name, err)
		}
	} else if err != nil {
		return fmt.Errorf("get mirrored pull secret %s/%s: %w", mirror.Namespace, mirror.Name, err)
	}

	if !metav1.IsControlledBy(existing, ipw) {
		return fmt.Errorf("%w: secret %s/%s", errResourceNotOwned, existing.Namespace, existing.Name)
	}
	if existing.Type == mirror.Type && sameSecretData(existing.Data, mirror.Data) {
		return nil
	}
	if existing.Immutable != nil && *existing.Immutable {
		if delErr := r.Delete(ctx, existing); delErr != nil && !isNotFound(delErr) {
			return fmt.Errorf("delete immutable mirrored pull secret %s/%s: %w", existing.Namespace, existing.Name, delErr)
		}
		if createErr := r.Create(ctx, mirror); createErr != nil {
			return fmt.Errorf("recreate mirrored pull secret %s/%s: %w", mirror.Namespace, mirror.Name, createErr)
		}
		return nil
	}
	existing.Type = mirror.Type
	existing.Data = mirror.Data
	if updErr := r.Update(ctx, existing); updErr != nil {
		return fmt.Errorf("update mirrored pull secret %s/%s: %w", existing.Namespace, existing.Name, updErr)
	}
	return nil
}

func (r *ImagePrewarmReconciler) pruneTrackedMirroredPullSecrets(
	ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, prewarmNS string,
) error {
	prev, seenPrev := r.loadSyncedSecretState(ipw.Name)
	if seenPrev && !prev.hasMirrors {
		return nil
	}
	if !seenPrev && !hasCrossNamespacePullSecret(ipw, prewarmNS) && ipw.Generation <= 1 {
		r.syncedSecretGen.Store(ipw.Name, syncedSecretState{generation: ipw.Generation, hasMirrors: false})
		return nil
	}
	if err := r.pruneMirroredPullSecrets(ctx, ipw, prewarmNS, nil); err != nil {
		return err
	}
	r.syncedSecretGen.Store(ipw.Name, syncedSecretState{generation: ipw.Generation, hasMirrors: false})
	return nil
}

// pruneMirroredPullSecrets deletes mirrored pull Secrets this ImagePrewarm no
// longer references, so dropping a cross-namespace secret from the spec stops
// its copy from lingering in the pre-warm namespace.
func (r *ImagePrewarmReconciler) pruneMirroredPullSecrets(
	ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, prewarmNS string, keep map[string]struct{},
) error {
	secrets := &corev1.SecretList{}
	if err := r.reader().List(ctx, secrets,
		client.InNamespace(prewarmNS),
		client.MatchingLabels{LabelImagePrewarm: boundedPrewarmLabelValue(ipw.Name), LabelManagedBy: ValueManagedBy},
	); err != nil {
		return fmt.Errorf("list mirrored pull secrets: %w", err)
	}
	for i := range secrets.Items {
		sec := &secrets.Items[i]
		if _, used := keep[sec.Name]; used || !metav1.IsControlledBy(sec, ipw) {
			continue
		}
		if err := r.Delete(ctx, sec); err != nil && !isNotFound(err) {
			return fmt.Errorf("delete stale mirrored pull secret %s/%s: %w", prewarmNS, sec.Name, err)
		}
	}
	return nil
}

func (r *ImagePrewarmReconciler) collectNodesAndPods(
	ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, prewarmNS string,
) ([]string, map[string]bool, map[string]*corev1.Pod, error) {
	var eligible []string
	var cachedByNode map[string]bool
	if r.NodeIndex != nil {
		eligible, cachedByNode = r.NodeIndex.EligibleNodes(
			ipw.Spec.NodeSelector, ipw.Spec.Tolerations, ipw.Spec.Image, ipw.Status.ResolvedDigest,
		)
	} else {
		nodes := &corev1.NodeList{}
		if err := r.List(ctx, nodes); err != nil {
			return nil, nil, nil, fmt.Errorf("list nodes: %w", err)
		}
		eligible = make([]string, 0, len(nodes.Items))
		cachedByNode = make(map[string]bool, len(nodes.Items))
		for i := range nodes.Items {
			node := &nodes.Items[i]
			if nodeMatches(node, ipw.Spec.NodeSelector, ipw.Spec.Tolerations) {
				eligible = append(eligible, node.Name)
				if nodeHasImage(node, ipw.Spec.Image, ipw.Status.ResolvedDigest) {
					cachedByNode[node.Name] = true
				}
			}
		}
		slices.Sort(eligible)
	}

	eligibleSet := make(map[string]struct{}, len(eligible))
	for _, name := range eligible {
		eligibleSet[name] = struct{}{}
	}

	podList := &corev1.PodList{}
	if err := r.List(ctx, podList,
		client.InNamespace(prewarmNS),
		client.MatchingLabels{LabelImagePrewarm: boundedPrewarmLabelValue(ipw.Name)},
	); err != nil {
		return nil, nil, nil, fmt.Errorf("list prewarm pods: %w", err)
	}

	podsByNode := make(map[string]*corev1.Pod, len(podList.Items))
	for i := range podList.Items {
		pod := &podList.Items[i]
		if !metav1.IsControlledBy(pod, ipw) {
			continue
		}
		nodeName := prewarmPodNode(pod)
		if _, ok := eligibleSet[nodeName]; !ok || nodeName == "" {
			if err := r.deletePodIfActive(ctx, pod, "delete orphan prewarm pod"); err != nil {
				return nil, nil, nil, err
			}
			continue
		}
		podsByNode[nodeName] = pod
	}
	return eligible, cachedByNode, podsByNode, nil
}

func (r *ImagePrewarmReconciler) evaluateNodes(
	ctx context.Context,
	ipw *devpilotv1alpha1.ImagePrewarm,
	eligible []string,
	cachedByNode map[string]bool,
	podsByNode map[string]*corev1.Pod,
	targetImage string,
) (prewarmCounts, []string, error) {
	var counts prewarmCounts
	var pendingNodes []string

	for _, nodeName := range eligible {
		pod := podsByNode[nodeName]
		if pod != nil && !podMatchesPrewarmSpec(pod, ipw, targetImage) {
			if err := r.deletePodIfActive(ctx, pod, "replace outdated prewarm pod"); err != nil {
				return counts, nil, err
			}
			counts.inProgress++
			continue
		}

		if ipw.Spec.PinImage {
			evaluatePinnedNode(nodeName, pod, &counts, &pendingNodes)
			continue
		}

		if err := r.evaluateNoopNode(ctx, nodeName, pod, cachedByNode[nodeName], &counts, &pendingNodes); err != nil {
			return counts, nil, err
		}
	}
	return counts, pendingNodes, nil
}

func prewarmPodContainerFailed(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	isFatalWait := func(w *corev1.ContainerStateWaiting) bool {
		if w == nil {
			return false
		}
		switch w.Reason {
		case reasonImagePullBackOff, reasonInvalidImageName, reasonCreateContainerConfigError,
			reasonCreateContainerError, reasonCrashLoopBackOff, reasonRunContainerError:
			return true
		default:
			return false
		}
	}
	for i := range pod.Status.InitContainerStatuses {
		if isFatalWait(pod.Status.InitContainerStatuses[i].State.Waiting) {
			return true
		}
	}
	for i := range pod.Status.ContainerStatuses {
		if isFatalWait(pod.Status.ContainerStatuses[i].State.Waiting) {
			return true
		}
	}
	return false
}

func prewarmSentinelRunning(pod *corev1.Pod) bool {
	if pod == nil || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	if len(pod.Status.ContainerStatuses) == 0 {
		// Fake clients and unit tests often set Phase=PodRunning without
		// populating ContainerStatuses.
		return true
	}
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name == "prewarm" {
			return cs.State.Running != nil || (cs.Ready && cs.State.Waiting == nil && cs.State.Terminated == nil)
		}
	}
	return false
}

func evaluatePinnedNode(nodeName string, pod *corev1.Pod, counts *prewarmCounts, pendingNodes *[]string) {
	switch {
	case pod == nil:
		*pendingNodes = append(*pendingNodes, nodeName)
	case pod.Status.Phase == corev1.PodFailed || prewarmPodContainerFailed(pod):
		counts.failed++
	case prewarmSentinelRunning(pod):
		counts.warmed++
	default:
		counts.inProgress++
	}
}

func (r *ImagePrewarmReconciler) evaluateNoopNode(
	ctx context.Context,
	nodeName string,
	pod *corev1.Pod,
	cached bool,
	counts *prewarmCounts,
	pendingNodes *[]string,
) error {
	switch {
	case cached:
		counts.warmed++
		if pod != nil {
			return r.deletePodIfActive(ctx, pod, "clean up completed prewarm pod")
		}
	case pod != nil && pod.Status.Phase == corev1.PodSucceeded:
		counts.warmed++
	case pod != nil && (pod.Status.Phase == corev1.PodFailed || prewarmPodContainerFailed(pod)):
		counts.failed++
	case pod != nil:
		counts.inProgress++
	default:
		*pendingNodes = append(*pendingNodes, nodeName)
	}
	return nil
}

func (r *ImagePrewarmReconciler) deletePodIfActive(ctx context.Context, pod *corev1.Pod, action string) error {
	if !pod.DeletionTimestamp.IsZero() {
		return nil
	}
	if err := r.Delete(ctx, pod, client.PropagationPolicy(metav1DeleteBackground)); err != nil && !isNotFound(err) {
		return fmt.Errorf("%s %s: %w", action, pod.Name, err)
	}
	return nil
}

func (r *ImagePrewarmReconciler) launchPrewarmPods(
	ctx context.Context,
	ipw *devpilotv1alpha1.ImagePrewarm,
	prewarmNS string,
	pendingNodes []string,
	targetImage string,
	pullSecrets []corev1.LocalObjectReference,
	inProgress int32,
) (int32, error) {
	log := logf.FromContext(ctx)
	maxConc := ipw.Spec.MaxConcurrency
	if maxConc <= 0 {
		maxConc = defaultPrewarmMaxConcurrency
	}
	for _, nodeName := range pendingNodes {
		if inProgress >= maxConc {
			break
		}
		pod, err := r.buildPrewarmPod(ipw, prewarmNS, nodeName, targetImage, pullSecrets)
		if err != nil {
			r.markDegraded(ipw, "PodSpecInvalid", err.Error())
			return inProgress, err
		}
		log.Info("Creating ImagePrewarm pod", "pod", pod.Name, "node", nodeName, "image", targetImage, "pin", ipw.Spec.PinImage)
		if err := r.Create(ctx, pod); err != nil {
			if isAlreadyExists(err) {
				existing := &corev1.Pod{}
				if getErr := r.reader().Get(ctx, client.ObjectKeyFromObject(pod), existing); getErr != nil {
					return inProgress, fmt.Errorf("get existing prewarm pod %s: %w", pod.Name, getErr)
				}
				if !metav1.IsControlledBy(existing, ipw) {
					msg := fmt.Sprintf("%s: prewarm pod %s/%s", errResourceNotOwned, existing.Namespace, existing.Name)
					r.markDegraded(ipw, reasonResourceConflict, msg)
					return inProgress, errPrewarmResourceConflict
				}
				inProgress++
				continue
			}
			r.markDegraded(ipw, "PodCreateFailed", err.Error())
			return inProgress, fmt.Errorf("create prewarm pod %s: %w", pod.Name, err)
		}
		inProgress++
	}
	return inProgress, nil
}

func (r *ImagePrewarmReconciler) updateRolloutStatus(
	ipw *devpilotv1alpha1.ImagePrewarm, desired int32, counts prewarmCounts,
) (ctrl.Result, bool) {
	ipw.Status.DesiredNodes = desired
	ipw.Status.WarmedNodes = counts.warmed
	ipw.Status.InProgressNodes = counts.inProgress
	ipw.Status.FailedNodes = counts.failed

	switch {
	case counts.failed > 0:
		msg := fmt.Sprintf("%d/%d nodes failed to prewarm; %d/%d warmed", counts.failed, desired, counts.warmed, desired)
		r.markDegraded(ipw, "PrewarmFailed", msg)
		return ctrl.Result{}, false
	case desired == 0:
		ipw.Status.Phase = devpilotv1alpha1.ImagePrewarmPhasePending
		ipw.Status.CompletedAt = nil
		ipw.Status.Message = "Waiting for eligible nodes matching selector and tolerations"
		r.setCondition(ipw, metav1.ConditionFalse, "NoEligibleNodes", ipw.Status.Message)
		return ctrl.Result{}, false
	case counts.warmed == desired && counts.inProgress == 0:
		ipw.Status.Phase = devpilotv1alpha1.ImagePrewarmPhaseCompleted
		ipw.Status.Message = fmt.Sprintf("Warmed %d/%d nodes", counts.warmed, desired)
		if ipw.Status.CompletedAt == nil {
			now := nowUTC()
			ipw.Status.CompletedAt = &now
			r.eventf(ipw, corev1.EventTypeNormal, "Completed", ipw.Status.Message)
		}
		r.setCondition(ipw, metav1.ConditionTrue, "Completed", ipw.Status.Message)
		if ipw.Spec.TTLHoursAfterComplete > 0 && ipw.Status.CompletedAt != nil {
			expiresAt := ipw.Status.CompletedAt.Add(time.Duration(ipw.Spec.TTLHoursAfterComplete) * time.Hour)
			remaining := expiresAt.Sub(timeNow())
			if remaining <= 0 {
				return ctrl.Result{}, true
			}
			return ctrl.Result{RequeueAfter: remaining}, false
		}
		return ctrl.Result{}, false
	default:
		ipw.Status.Phase = devpilotv1alpha1.ImagePrewarmPhaseRunning
		ipw.Status.CompletedAt = nil
		ipw.Status.Message = fmt.Sprintf("Warming %d/%d nodes (%d in progress)", counts.warmed, desired, counts.inProgress)
		r.setCondition(ipw, metav1.ConditionFalse, "Warming", ipw.Status.Message)
		return ctrl.Result{}, false
	}
}

func (r *ImagePrewarmReconciler) buildPrewarmPod(
	ipw *devpilotv1alpha1.ImagePrewarm, namespace, nodeName, imageRef string, pullSecrets []corev1.LocalObjectReference,
) (*corev1.Pod, error) {
	modeFlag := "--noop"
	restartPolicy := corev1.RestartPolicyNever
	cpuReq := apiresource.MustParse(prewarmNoopCPU)
	memReq := apiresource.MustParse(prewarmNoopMemory)
	if ipw.Spec.PinImage {
		modeFlag = "--hold"
		restartPolicy = corev1.RestartPolicyAlways
		cpuReq = apiresource.MustParse(prewarmSentinelCPU)
		memReq = apiresource.MustParse(prewarmSentinelMemory)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      prewarmPodName(ipw.Name, nodeName),
			Namespace: namespace,
			Labels: map[string]string{
				LabelManagedBy:    ValueManagedBy,
				LabelImagePrewarm: boundedPrewarmLabelValue(ipw.Name),
				LabelPodRole:      PodRolePrewarm,
				LabelWorkloadRole: WorkloadRoleHelper,
			},
			Annotations: map[string]string{
				AnnotationPrewarmNode: nodeName,
				AnnotationSpecHash:    prewarmPodSpecHash(ipw, imageRef),
			},
		},
		Spec: corev1.PodSpec{
			NodeName:                     nodeName,
			RestartPolicy:                restartPolicy,
			AutomountServiceAccountToken: new(false),
			EnableServiceLinks:           new(false),
			Tolerations:                  ipw.Spec.Tolerations,
			ImagePullSecrets:             pullSecrets,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   new(true),
				RunAsUser:      new(helperNonRootUID),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			InitContainers: []corev1.Container{nonRootInitContainer(r.Config.InitImage)},
			Containers: []corev1.Container{
				{
					Name:            "prewarm",
					Image:           imageRef,
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{InitBinaryPath},
					Args:            []string{modeFlag},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    cpuReq,
							corev1.ResourceMemory: memReq,
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    cpuReq,
							corev1.ResourceMemory: memReq,
						},
					},
					SecurityContext: &corev1.SecurityContext{
						RunAsNonRoot:             new(true),
						RunAsUser:                new(helperNonRootUID),
						AllowPrivilegeEscalation: new(false),
						ReadOnlyRootFilesystem:   new(true),
						Capabilities: &corev1.Capabilities{
							Drop: []corev1.Capability{capabilityAll},
						},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: InitVolumeName, MountPath: InitMountPath, ReadOnly: true},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name:         InitVolumeName,
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
				},
			},
		},
	}
	if err := controllerutil.SetControllerReference(ipw, pod, r.Scheme); err != nil {
		return nil, fmt.Errorf("set owner reference on prewarm pod: %w", err)
	}
	return pod, nil
}

func boundedPrewarmLabelValue(prewarmName string) string {
	if len(prewarmName) <= 63 {
		return prewarmName
	}
	sum := sha256.Sum256([]byte(prewarmName))
	suffix := "-" + hex.EncodeToString(sum[:4])
	prefix := strings.TrimRight(prewarmName[:63-len(suffix)], "-.")
	if prefix == "" {
		prefix = "pw"
	}
	return prefix + suffix
}

func prewarmPodName(prewarmName, nodeName string) string {
	raw := prewarmName + "-" + nodeName
	if len(raw) <= 63 {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	suffix := "-" + hex.EncodeToString(sum[:4])
	prefixLen := 63 - len(suffix)
	prefix := strings.TrimRight(raw[:prefixLen], "-.")
	if prefix == "" {
		prefix = "pw"
	}
	return prefix + suffix
}

func prewarmPodNode(pod *corev1.Pod) string {
	if pod.Spec.NodeName != "" {
		return pod.Spec.NodeName
	}
	if pod.Annotations != nil {
		return pod.Annotations[AnnotationPrewarmNode]
	}
	return ""
}

func prewarmPodSpecHash(ipw *devpilotv1alpha1.ImagePrewarm, targetImage string) string {
	payload := struct {
		Image       string
		PinImage    bool
		PullSecrets []devpilotv1alpha1.PrewarmSecretReference
		Tolerations []corev1.Toleration
	}{
		Image:       targetImage,
		PinImage:    ipw.Spec.PinImage,
		PullSecrets: ipw.Spec.ImagePullSecrets,
		Tolerations: ipw.Spec.Tolerations,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func podMatchesSpec(pod *corev1.Pod, targetImage string, pinImage bool) bool {
	if len(pod.Spec.Containers) == 0 || pod.Spec.Containers[0].Image != targetImage {
		return false
	}
	wantRestart := corev1.RestartPolicyNever
	if pinImage {
		wantRestart = corev1.RestartPolicyAlways
	}
	return pod.Spec.RestartPolicy == wantRestart
}

func podMatchesPrewarmSpec(pod *corev1.Pod, ipw *devpilotv1alpha1.ImagePrewarm, targetImage string) bool {
	if !podMatchesSpec(pod, targetImage, ipw.Spec.PinImage) {
		return false
	}
	if gotHash := pod.Annotations[AnnotationSpecHash]; gotHash != "" {
		wantHash := prewarmPodSpecHash(ipw, targetImage)
		if wantHash != "" && gotHash != wantHash {
			return false
		}
	}
	return true
}

func (r *ImagePrewarmReconciler) markDegraded(ipw *devpilotv1alpha1.ImagePrewarm, reason, message string) {
	ipw.Status.Phase = devpilotv1alpha1.ImagePrewarmPhaseDegraded
	ipw.Status.CompletedAt = nil
	ipw.Status.Message = message
	r.setCondition(ipw, metav1.ConditionFalse, reason, message)
}

func (r *ImagePrewarmReconciler) setCondition(
	ipw *devpilotv1alpha1.ImagePrewarm, status metav1.ConditionStatus, reason, message string,
) {
	upsertCondition(&ipw.Status.Conditions, ConditionReady, status, reason, message, ipw.Generation)
}

func (r *ImagePrewarmReconciler) eventf(obj runtime.Object, eventType, reason, message string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(obj, nil, eventType, reason, reason, message)
}

func (r *ImagePrewarmReconciler) patchStatus(
	ctx context.Context, before, after *devpilotv1alpha1.ImagePrewarm,
) error {
	if equality.Semantic.DeepEqual(before.Status, after.Status) {
		return nil
	}
	base := after.DeepCopy()
	base.Status = before.Status
	if err := r.Status().Patch(ctx, after, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch ImagePrewarm status: %w", err)
	}
	return nil
}

func (r *ImagePrewarmReconciler) patchFinalizer(
	ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm, add bool,
) error {
	patched := ipw.DeepCopy()
	if add {
		controllerutil.AddFinalizer(patched, PrewarmFinalizer)
	} else {
		controllerutil.RemoveFinalizer(patched, PrewarmFinalizer)
	}
	if err := r.Patch(ctx, patched, client.MergeFrom(ipw)); err != nil {
		return err
	}
	*ipw = *patched
	return nil
}

func (r *ImagePrewarmReconciler) finalize(ctx context.Context, ipw *devpilotv1alpha1.ImagePrewarm) error {
	if !controllerutil.ContainsFinalizer(ipw, PrewarmFinalizer) {
		return nil
	}
	prewarmNS := r.Config.PrewarmNamespaceOrDefault()
	labelVal := boundedPrewarmLabelValue(ipw.Name)
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods,
		client.InNamespace(prewarmNS),
		client.MatchingLabels{LabelImagePrewarm: labelVal},
	); err != nil {
		return fmt.Errorf("list prewarm pods for cleanup: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !metav1.IsControlledBy(pod, ipw) {
			continue
		}
		if pod.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, pod, client.PropagationPolicy(metav1DeleteBackground)); err != nil && !isNotFound(err) {
				return fmt.Errorf("delete prewarm pod %s: %w", pod.Name, err)
			}
		}
	}
	secrets := &corev1.SecretList{}
	if err := r.reader().List(ctx, secrets,
		client.InNamespace(prewarmNS),
		client.MatchingLabels{LabelImagePrewarm: labelVal},
	); err != nil {
		return fmt.Errorf("list mirrored prewarm secrets for cleanup: %w", err)
	}
	for i := range secrets.Items {
		sec := &secrets.Items[i]
		if !metav1.IsControlledBy(sec, ipw) {
			continue
		}
		if sec.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, sec); err != nil && !isNotFound(err) {
				return fmt.Errorf("delete mirrored prewarm secret %s: %w", sec.Name, err)
			}
		}
	}
	r.syncedSecretGen.Delete(ipw.Name)
	r.resolvedPullRefs.Delete(ipw.Name)
	if err := r.patchFinalizer(ctx, ipw, false); err != nil && !isNotFound(err) {
		return fmt.Errorf("remove imageprewarm finalizer: %w", err)
	}
	return nil
}

func (r *ImagePrewarmReconciler) requestsForNode(ctx context.Context, obj client.Object) []reconcile.Request {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return nil
	}
	list := &devpilotv1alpha1.ImagePrewarmList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		ipw := &list.Items[i]
		if nodeMatches(node, ipw.Spec.NodeSelector, ipw.Spec.Tolerations) {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: ipw.Name}})
		}
	}
	return reqs
}

func (r *ImagePrewarmReconciler) requestsForNodeUpdate(ctx context.Context, oldNode, newNode *corev1.Node) []reconcile.Request {
	if oldNode == nil || newNode == nil {
		return nil
	}
	eligChanged := oldNode.DeletionTimestamp.IsZero() != newNode.DeletionTimestamp.IsZero() ||
		nodeReady(oldNode) != nodeReady(newNode) ||
		!equality.Semantic.DeepEqual(oldNode.Spec, newNode.Spec) ||
		!equality.Semantic.DeepEqual(oldNode.Labels, newNode.Labels)
	var changedImages map[string]struct{}
	if !eligChanged {
		changedImages = diffNodeImages(oldNode, newNode)
		if len(changedImages) == 0 {
			return nil
		}
	}
	list := &devpilotv1alpha1.ImagePrewarmList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		ipw := &list.Items[i]
		if eligChanged {
			if nodeMatches(oldNode, ipw.Spec.NodeSelector, ipw.Spec.Tolerations) ||
				nodeMatches(newNode, ipw.Spec.NodeSelector, ipw.Spec.Tolerations) {
				reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: ipw.Name}})
			}
			continue
		}
		if ipw.Spec.PinImage {
			continue
		}
		if nodeMatches(newNode, ipw.Spec.NodeSelector, ipw.Spec.Tolerations) &&
			prewarmMatchesImageKeys(ipw, changedImages) {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: ipw.Name}})
		}
	}
	return reqs
}

func diffNodeImages(oldNode, newNode *corev1.Node) map[string]struct{} {
	if equality.Semantic.DeepEqual(oldNode.Status.Images, newNode.Status.Images) {
		return nil
	}
	oldKeys := extractNodeImageKeys(oldNode)
	newKeys := extractNodeImageKeys(newNode)
	diff := make(map[string]struct{})
	for k := range oldKeys {
		if _, ok := newKeys[k]; !ok {
			diff[k] = struct{}{}
		}
	}
	for k := range newKeys {
		if _, ok := oldKeys[k]; !ok {
			diff[k] = struct{}{}
		}
	}
	return diff
}

func prewarmMatchesImageKeys(ipw *devpilotv1alpha1.ImagePrewarm, changed map[string]struct{}) bool {
	if ipw == nil || len(changed) == 0 {
		return false
	}
	for _, tok := range imageLookupTokens(ipw.Spec.Image, ipw.Status.ResolvedDigest) {
		if tok != "" {
			if _, ok := changed[tok]; ok {
				return true
			}
		}
	}
	if pinned := pinnedImageRef(ipw.Spec.Image, ipw.Status.ResolvedDigest); pinned != "" {
		if _, ok := changed[pinned]; ok {
			return true
		}
	}
	return false
}

func (r *ImagePrewarmReconciler) nodeEventHandler() handler.EventHandler {
	enqueue := func(q workqueue.TypedRateLimitingInterface[reconcile.Request], reqs []reconcile.Request) {
		for _, req := range reqs {
			q.Add(req)
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(q, r.requestsForNode(ctx, e.Object))
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(q, r.requestsForNode(ctx, e.Object))
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldNode, okOld := e.ObjectOld.(*corev1.Node)
			newNode, okNew := e.ObjectNew.(*corev1.Node)
			if !okOld || !okNew {
				return
			}
			enqueue(q, r.requestsForNodeUpdate(ctx, oldNode, newNode))
		},
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ImagePrewarmReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder("imageprewarm")
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&devpilotv1alpha1.ImagePrewarm{}, builder.WithPredicates(generationOrDeletionPredicate())).
		Owns(&corev1.Pod{}, builder.WithPredicates(devBoxPodPredicate())).
		Watches(&corev1.Node{}, r.nodeEventHandler(), builder.WithPredicates(imagePrewarmNodePredicate())).
		WithOptions(controller.Options{MaxConcurrentReconciles: effectiveMaxConcurrentReconciles(r.MaxConcurrentReconciles)}).
		Named("imageprewarm").
		Complete(r)
}

// imagePrewarmNodePredicate suppresses noisy kubelet heartbeat/lease/condition
// timestamp updates on Nodes, triggering only when scheduling eligibility,
// Ready status, or cached images change.
func imagePrewarmNodePredicate() predicate.Predicate {
	return predicate.Funcs{
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, okOld := e.ObjectOld.(*corev1.Node)
			newNode, okNew := e.ObjectNew.(*corev1.Node)
			if !okOld || !okNew {
				return true
			}
			return oldNode.DeletionTimestamp.IsZero() != newNode.DeletionTimestamp.IsZero() ||
				nodeReady(oldNode) != nodeReady(newNode) ||
				!equality.Semantic.DeepEqual(oldNode.Spec, newNode.Spec) ||
				!equality.Semantic.DeepEqual(oldNode.Labels, newNode.Labels) ||
				!equality.Semantic.DeepEqual(oldNode.Status.Images, newNode.Status.Images)
		},
	}
}
