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
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/policy"
)

const (
	// PrepullPodSuffix is appended to the DevBox name for the GPU-free pre-pull pod.
	PrepullPodSuffix = "-prepull"

	// LabelImagePrewarm links pre-warm Pods and synced pull Secrets to an ImagePrewarm.
	LabelImagePrewarm = devpilotv1alpha1.LabelImagePrewarm
	// LabelAutoPrewarm marks ImagePrewarm objects managed by the operator's LRU
	// public-image auto-prewarm policy.
	LabelAutoPrewarm = devpilotv1alpha1.LabelAutoPrewarm
	// LabelPodRole distinguishes auxiliary prewarm/prepull Pods from DevBox pods.
	LabelPodRole = devpilotv1alpha1.LabelPodRole
	// PodRolePrepull marks two-phase DevBox pre-pull Pods.
	PodRolePrepull = "prepull"
	// PodRoleWorkload marks the DevBox workload Pod itself, the only Pod the
	// access Service may select: prepull pods and commit build pods carry the
	// same devbox label but serve nothing.
	PodRoleWorkload = "workload"
	// PodRolePrewarm marks ImagePrewarm Pods.
	PodRolePrewarm = "prewarm"

	// AnnotationPrewarmNode records the target node on an ImagePrewarm Pod.
	AnnotationPrewarmNode = devpilotv1alpha1.AnnotationPrewarmNode
	// AnnotationAutoPrewarmLastUsed records the RFC 3339 UTC timestamp when an
	// auto-managed ImagePrewarm was last refreshed by a starting DevBox.
	AnnotationAutoPrewarmLastUsed = devpilotv1alpha1.AnnotationAutoPrewarmLastUsed

	cachedNodeAffinityWeight    int32 = 40
	stickyNodeAffinityWeight    int32 = 80
	prepulledNodeAffinityWeight int32 = 100
	maxCachedNodeAffinityValues       = 16
	autoPrewarmTouchInterval          = time.Hour
	requeueAfterQuotaExceeded         = 30 * time.Second
)

// NodeImageIndex maintains an inverted in-memory index mapping exact OCI image
// names and sha256 digests to the set of cluster nodes caching them, plus
// compact per-node scheduling metadata (Ready, Labels, Taints). It reduces
// DevBox image-cache locality checks from O(N_nodes * M_images) List scans to
// O(1) map lookups.
type NodeImageIndex struct {
	mu      sync.RWMutex
	nodes   map[string]*indexedNode
	byImage map[string]map[string]struct{}
}

type indexedNode struct {
	name   string
	ready  bool
	labels map[string]string
	taints []corev1.Taint
	images map[string]struct{}
}

// NewNodeImageIndex constructs an empty NodeImageIndex.
func NewNodeImageIndex() *NodeImageIndex {
	return &NodeImageIndex{
		nodes:   make(map[string]*indexedNode),
		byImage: make(map[string]map[string]struct{}),
	}
}

// AttachCache subscribes the index to the Node informer on c.
func (idx *NodeImageIndex) AttachCache(ctx context.Context, c cache.Cache) error {
	if idx == nil || c == nil {
		return nil
	}
	inf, err := c.GetInformer(ctx, &corev1.Node{})
	if err != nil {
		return fmt.Errorf("get Node informer for NodeImageIndex: %w", err)
	}
	if _, err := inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if node, ok := obj.(*corev1.Node); ok {
				idx.OnNodeAddOrUpdate(node)
			}
		},
		UpdateFunc: func(_, newObj any) {
			if node, ok := newObj.(*corev1.Node); ok {
				idx.OnNodeAddOrUpdate(node)
			}
		},
		DeleteFunc: func(obj any) {
			if node := unwrapNode(obj); node != nil {
				idx.OnNodeDelete(node.Name)
			}
		},
	}); err != nil {
		return fmt.Errorf("add NodeImageIndex event handler: %w", err)
	}
	return nil
}

func unwrapNode(obj any) *corev1.Node {
	if node, ok := obj.(*corev1.Node); ok {
		return node
	}
	if d, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		if node, ok := d.Obj.(*corev1.Node); ok {
			return node
		}
	}
	return nil
}

func extractNodeImageKeys(node *corev1.Node) map[string]struct{} {
	if node == nil || len(node.Status.Images) == 0 {
		return nil
	}
	keys := make(map[string]struct{}, len(node.Status.Images)*2)
	for _, img := range node.Status.Images {
		for _, n := range img.Names {
			if n == "" {
				continue
			}
			keys[n] = struct{}{}
			if _, after, ok := strings.Cut(n, "@"); ok && after != "" {
				keys[after] = struct{}{}
			}
		}
	}
	return keys
}

// OnNodeAddOrUpdate updates the index for node with incremental inverted-map diffs.
func (idx *NodeImageIndex) OnNodeAddOrUpdate(node *corev1.Node) {
	if idx == nil || node == nil || node.Name == "" {
		return
	}
	newImages := extractNodeImageKeys(node)
	entry := &indexedNode{
		name:   node.Name,
		ready:  nodeReady(node),
		labels: maps.Clone(node.Labels),
		taints: slices.Clone(node.Spec.Taints),
		images: newImages,
	}

	idx.mu.Lock()
	defer idx.mu.Unlock()
	if prev, exists := idx.nodes[node.Name]; exists {
		for imgKey := range prev.images {
			if _, keep := newImages[imgKey]; !keep {
				if peers := idx.byImage[imgKey]; peers != nil {
					delete(peers, node.Name)
					if len(peers) == 0 {
						delete(idx.byImage, imgKey)
					}
				}
			}
		}
		for imgKey := range newImages {
			if _, had := prev.images[imgKey]; !had {
				if idx.byImage[imgKey] == nil {
					idx.byImage[imgKey] = make(map[string]struct{})
				}
				idx.byImage[imgKey][node.Name] = struct{}{}
			}
		}
	} else {
		for imgKey := range newImages {
			if idx.byImage[imgKey] == nil {
				idx.byImage[imgKey] = make(map[string]struct{})
			}
			idx.byImage[imgKey][node.Name] = struct{}{}
		}
	}
	idx.nodes[node.Name] = entry
}

// OnNodeDelete removes nodeName and its image entries from the index.
func (idx *NodeImageIndex) OnNodeDelete(nodeName string) {
	if idx == nil || nodeName == "" {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	prev, exists := idx.nodes[nodeName]
	if !exists {
		return
	}
	for imgKey := range prev.images {
		if peers := idx.byImage[imgKey]; peers != nil {
			delete(peers, nodeName)
			if len(peers) == 0 {
				delete(idx.byImage, imgKey)
			}
		}
	}
	delete(idx.nodes, nodeName)
}

func (n *indexedNode) matches(selector map[string]string, tolerations []corev1.Toleration) bool {
	if n == nil || !n.ready {
		return false
	}
	for k, v := range selector {
		if n.labels[k] != v {
			return false
		}
	}
	for _, taint := range n.taints {
		if taint.Effect != corev1.TaintEffectNoSchedule && taint.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		if !tolerationsTolerate(tolerations, taint) {
			return false
		}
	}
	return true
}

func imageLookupTokens(imageRef, imageDigest string) [3]string {
	var tokens [3]string
	tokens[0] = imageRef
	tokens[1] = imageDigest
	if _, after, ok := strings.Cut(imageDigest, "@"); ok && after != "" {
		tokens[2] = after
	}
	return tokens
}

// InspectImageCache evaluates cache locality for a DevBox in O(nodes_with_image)
// instead of scanning every node in the cluster.
func (idx *NodeImageIndex) InspectImageCache(
	imageRef, imageDigest, scheduledNode, lastNodeName string,
	selector map[string]string,
	tolerations []corev1.Toleration,
	prepullNever bool,
) imageCacheSummary {
	if idx == nil {
		return imageCacheSummary{}
	}
	tokens := imageLookupTokens(imageRef, imageDigest)

	idx.mu.RLock()
	defer idx.mu.RUnlock()

	if idx.nodeHasAnyTokenLocked(scheduledNode, tokens) {
		return imageCacheSummary{
			TargetNodeCached:  true,
			AnyClusterCached:  true,
			AnyEligibleCached: true,
		}
	}

	var summary imageCacheSummary
	var visited map[string]struct{}
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		peers := idx.byImage[tok]
		if len(peers) == 0 {
			continue
		}
		for nodeName := range peers {
			if _, seen := visited[nodeName]; seen {
				continue
			}
			if idx.accumulateNodeCacheLocked(
				nodeName, scheduledNode, lastNodeName, selector, tolerations, prepullNever, &summary,
			) {
				return summary
			}
			if visited == nil {
				visited = make(map[string]struct{}, len(peers))
			}
			visited[nodeName] = struct{}{}
		}
	}
	return summary
}

func (idx *NodeImageIndex) nodeHasAnyTokenLocked(nodeName string, tokens [3]string) bool {
	if nodeName == "" {
		return false
	}
	target := idx.nodes[nodeName]
	if target == nil {
		return false
	}
	for _, tok := range tokens {
		if tok != "" {
			if _, ok := target.images[tok]; ok {
				return true
			}
		}
	}
	return false
}

func (idx *NodeImageIndex) accumulateNodeCacheLocked(
	nodeName, scheduledNode, lastNodeName string,
	selector map[string]string,
	tolerations []corev1.Toleration,
	prepullNever bool,
	summary *imageCacheSummary,
) bool {
	node := idx.nodes[nodeName]
	if node == nil {
		return false
	}
	if node.ready {
		summary.AnyClusterCached = true
		if (scheduledNode != "" && !summary.TargetNodeCached) || (prepullNever && lastNodeName == "") {
			return true
		}
	}
	if scheduledNode != "" && nodeName == scheduledNode {
		summary.TargetNodeCached = true
	}
	if node.matches(selector, tolerations) {
		summary.AnyEligibleCached = true
		if lastNodeName != "" && nodeName == lastNodeName {
			summary.StickyNodeCached = true
		}
	}
	return (lastNodeName == "" || summary.StickyNodeCached) &&
		summary.AnyClusterCached && summary.AnyEligibleCached &&
		(scheduledNode == "" || summary.TargetNodeCached)
}

// EligibleNodes returns sorted eligible Ready node names matching selector and
// tolerations along with whether each already caches imageRef/imageDigest.
func (idx *NodeImageIndex) EligibleNodes(
	selector map[string]string,
	tolerations []corev1.Toleration,
	imageRef, imageDigest string,
) (eligible []string, cached map[string]bool) {
	if idx == nil {
		return nil, nil
	}
	tokens := imageLookupTokens(imageRef, imageDigest)
	idx.mu.RLock()

	cached = make(map[string]bool)
	for _, node := range idx.nodes {
		if !node.matches(selector, tolerations) {
			continue
		}
		eligible = append(eligible, node.name)
		for _, tok := range tokens {
			if tok != "" {
				if _, ok := node.images[tok]; ok {
					cached[node.name] = true
					break
				}
			}
		}
	}
	idx.mu.RUnlock()
	slices.Sort(eligible)
	return eligible, cached
}

// CachedEligibleNodes returns up to limit sorted Ready node names that match
// selector and tolerations and already cache imageRef or imageDigest, excluding
// excludeNode (typically covered by a higher-weight affinity term).
func (idx *NodeImageIndex) CachedEligibleNodes(
	imageRef, imageDigest, excludeNode string,
	selector map[string]string,
	tolerations []corev1.Toleration,
	limit int,
) []string {
	if idx == nil || limit <= 0 {
		return nil
	}
	tokens := imageLookupTokens(imageRef, imageDigest)
	if tokens[0] == "" && tokens[1] == "" && tokens[2] == "" {
		return nil
	}

	idx.mu.RLock()
	var (
		seen    map[string]struct{}
		matched []string
	)
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		peers := idx.byImage[tok]
		if len(peers) == 0 {
			continue
		}
		for nodeName := range peers {
			if nodeName == "" || nodeName == excludeNode {
				continue
			}
			if _, dup := seen[nodeName]; dup {
				continue
			}
			if seen == nil {
				seen = make(map[string]struct{}, len(peers))
			}
			seen[nodeName] = struct{}{}
			if node := idx.nodes[nodeName]; node != nil && node.matches(selector, tolerations) {
				matched = append(matched, nodeName)
			}
		}
	}
	idx.mu.RUnlock()

	if len(matched) == 0 {
		return nil
	}
	slices.Sort(matched)
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return matched
}

// NodeCount returns the number of nodes currently tracked in the index.
func (idx *NodeImageIndex) NodeCount() int {
	if idx == nil {
		return 0
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.nodes)
}

type imageCacheSummary struct {
	AnyEligibleCached bool
	StickyNodeCached  bool
	AnyClusterCached  bool
	TargetNodeCached  bool
}

// stickyNodeAffinityEnabled reports whether soft affinity to status.lastNodeName is enabled.
func stickyNodeAffinityEnabled(box *devpilotv1alpha1.DevBox) bool {
	if box.Spec.Scheduling.StickyNodeAffinity == nil {
		return true
	}
	return *box.Spec.Scheduling.StickyNodeAffinity
}

// nodeAffinityForBoxWithCached builds Pod Affinity merging user-defined
// spec.scheduling.affinity with up to two soft locality terms:
//   - primary single-node target: prepulledNode (weight 100) or lastNodeName (weight 80)
//   - secondary multi-node cached pool: other Ready eligible nodes caching the
//     base image (weight 40)
func nodeAffinityForBoxWithCached(box *devpilotv1alpha1.DevBox, cachedNodes []string) *corev1.Affinity {
	target, weight := primaryAffinityTarget(box)
	out := mergeHostnameAffinity(box.Spec.Scheduling.Affinity, target, weight)
	if len(cachedNodes) == 0 {
		return out
	}
	return mergeHostnamesAffinity(out, cachedNodes, cachedNodeAffinityWeight)
}

func primaryAffinityTarget(box *devpilotv1alpha1.DevBox) (string, int32) {
	switch {
	case box.Status.PrepulledNode != "":
		return box.Status.PrepulledNode, prepulledNodeAffinityWeight
	case stickyNodeAffinityEnabled(box) && box.Status.LastNodeName != "":
		return box.Status.LastNodeName, stickyNodeAffinityWeight
	default:
		return "", 0
	}
}

func (r *DevBoxReconciler) nodeAffinityForBox(box *devpilotv1alpha1.DevBox, info ImageInfo) *corev1.Affinity {
	var cachedNodes []string
	if r != nil && r.NodeIndex != nil {
		pullRef := info.EffectivePullImageRef()
		if pullRef != "" || info.Digest != "" {
			primary, _ := primaryAffinityTarget(box)
			cachedNodes = r.NodeIndex.CachedEligibleNodes(
				pullRef,
				info.Digest,
				primary,
				r.effectiveNodeSelectors(box),
				box.Spec.Tolerations,
				maxCachedNodeAffinityValues,
			)
		}
	}
	return nodeAffinityForBoxWithCached(box, cachedNodes)
}

func mergeHostnameAffinity(base *corev1.Affinity, nodeName string, weight int32) *corev1.Affinity {
	if nodeName == "" {
		if base == nil {
			return nil
		}
		return base.DeepCopy()
	}
	return mergeHostnamesAffinity(base, []string{nodeName}, weight)
}

func mergeHostnamesAffinity(base *corev1.Affinity, nodeNames []string, weight int32) *corev1.Affinity {
	if len(nodeNames) == 0 {
		if base == nil {
			return nil
		}
		return base.DeepCopy()
	}
	var out *corev1.Affinity
	if base != nil {
		out = base.DeepCopy()
	} else {
		out = &corev1.Affinity{}
	}
	if out.NodeAffinity == nil {
		out.NodeAffinity = &corev1.NodeAffinity{}
	}
	out.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution = append(
		out.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
		corev1.PreferredSchedulingTerm{
			Weight: weight,
			Preference: corev1.NodeSelectorTerm{
				MatchExpressions: []corev1.NodeSelectorRequirement{
					{
						Key:      corev1.LabelHostname,
						Operator: corev1.NodeSelectorOpIn,
						Values:   slices.Clone(nodeNames),
					},
				},
			},
		},
	)
	return out
}

// nodeReady reports whether a node has Ready=True and is schedulable.
func nodeReady(node *corev1.Node) bool {
	if node.Spec.Unschedulable {
		return false
	}
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// nodeMatches checks label selectors and taints/tolerations against a node.
func nodeMatches(node *corev1.Node, selector map[string]string, tolerations []corev1.Toleration) bool {
	if !nodeReady(node) {
		return false
	}
	for k, v := range selector {
		if node.Labels[k] != v {
			return false
		}
	}
	for _, taint := range node.Spec.Taints {
		if taint.Effect != corev1.TaintEffectNoSchedule && taint.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		if !tolerationsTolerate(tolerations, taint) {
			return false
		}
	}
	return true
}

func tolerationsTolerate(tolerations []corev1.Toleration, taint corev1.Taint) bool {
	for _, tol := range tolerations {
		if tol.Effect != "" && tol.Effect != taint.Effect {
			continue
		}
		if tol.Key == "" && tol.Operator == corev1.TolerationOpExists {
			return true
		}
		if tol.Key != taint.Key {
			continue
		}
		switch tol.Operator {
		case corev1.TolerationOpExists:
			return true
		case "", corev1.TolerationOpEqual:
			if tol.Value == taint.Value {
				return true
			}
		}
	}
	return false
}

func imageDigestSuffix(imageDigest string) string {
	if imageDigest == "" {
		return ""
	}
	if _, d, ok := strings.Cut(imageDigest, "@"); ok && d != "" {
		return "@" + d
	}
	return "@" + imageDigest
}

// nodeHasImage checks whether node.Status.Images already caches imageRef or imageDigest.
func nodeHasImage(node *corev1.Node, imageRef, imageDigest string) bool {
	return nodeHasImageWithSuffix(node, imageRef, imageDigest, imageDigestSuffix(imageDigest))
}

func nodeHasImageWithSuffix(node *corev1.Node, imageRef, imageDigest, digestSuffix string) bool {
	for _, img := range node.Status.Images {
		for _, n := range img.Names {
			if imageRef != "" && n == imageRef {
				return true
			}
			if imageDigest != "" && n == imageDigest {
				return true
			}
			if digestSuffix != "" && strings.HasSuffix(n, digestSuffix) {
				return true
			}
		}
	}
	return false
}

// pinnedImageRef resolves imageRef to an immutable repo@digest reference when
// digest is available so P2P/Spegel peers and kubelet cache keys align exactly.
func pinnedImageRef(imageRef, digest string) string {
	return policy.PinImageDigest(imageRef, digest)
}

// inspectImageCache scans cluster nodes (or queries the O(1) NodeImageIndex
// when wired) to classify cache locality for a DevBox.
func (r *DevBoxReconciler) inspectImageCache(
	ctx context.Context, box *devpilotv1alpha1.DevBox, info ImageInfo, scheduledNode string,
) (imageCacheSummary, error) {
	selector := r.effectiveNodeSelectors(box)
	prepullNever := box.Spec.Scheduling.Prepull == devpilotv1alpha1.PrepullPolicyNever
	pullRef := info.EffectivePullImageRef()
	if r.NodeIndex != nil {
		return r.NodeIndex.InspectImageCache(
			pullRef,
			info.Digest,
			scheduledNode,
			box.Status.LastNodeName,
			selector,
			box.Spec.Tolerations,
			prepullNever,
		), nil
	}

	digestSuffix := imageDigestSuffix(info.Digest)
	if scheduledNode != "" {
		target := &corev1.Node{}
		if err := r.Get(ctx, client.ObjectKey{Name: scheduledNode}, target); err == nil {
			if nodeHasImageWithSuffix(target, pullRef, info.Digest, digestSuffix) {
				return imageCacheSummary{
					TargetNodeCached:  true,
					AnyClusterCached:  true,
					AnyEligibleCached: true,
				}, nil
			}
		} else if !isNotFound(err) {
			return imageCacheSummary{}, fmt.Errorf("get scheduled node %s for image cache check: %w", scheduledNode, err)
		}
	}

	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return imageCacheSummary{}, fmt.Errorf("list nodes for image cache check: %w", err)
	}
	var summary imageCacheSummary
	for i := range nodes.Items {
		node := &nodes.Items[i]
		cached := nodeHasImageWithSuffix(node, pullRef, info.Digest, digestSuffix)
		if !cached {
			continue
		}
		if nodeReady(node) {
			summary.AnyClusterCached = true
			// classifyImageCacheState for a scheduled pod only distinguishes
			// TargetNodeCached vs AnyClusterCached.
			if scheduledNode != "" && !summary.TargetNodeCached {
				return summary, nil
			}
			// When prepull is disabled and no sticky node is tracked, finding
			// one Ready peer already determines P2PPulling without further work.
			if prepullNever && box.Status.LastNodeName == "" {
				return summary, nil
			}
		}
		if scheduledNode != "" && node.Name == scheduledNode {
			summary.TargetNodeCached = true
		}
		if nodeMatches(node, selector, box.Spec.Tolerations) {
			summary.AnyEligibleCached = true
			if box.Status.LastNodeName != "" && node.Name == box.Status.LastNodeName {
				summary.StickyNodeCached = true
			}
		}
		if box.Status.LastNodeName == "" || summary.StickyNodeCached {
			if summary.AnyClusterCached && summary.AnyEligibleCached && (scheduledNode == "" || summary.TargetNodeCached) {
				return summary, nil
			}
		}
	}
	return summary, nil
}

func classifyImageCacheState(
	box *devpilotv1alpha1.DevBox, pod *corev1.Pod, summary imageCacheSummary,
) devpilotv1alpha1.ImageCacheState {
	if pod != nil && pod.Spec.NodeName != "" {
		if summary.TargetNodeCached {
			return devpilotv1alpha1.ImageCacheStateCacheHit
		}
		if summary.AnyClusterCached {
			return devpilotv1alpha1.ImageCacheStateP2PPulling
		}
		return devpilotv1alpha1.ImageCacheStateColdPulling
	}
	if box.Status.PrepulledNode != "" || summary.StickyNodeCached {
		return devpilotv1alpha1.ImageCacheStateCacheHit
	}
	if summary.AnyClusterCached {
		return devpilotv1alpha1.ImageCacheStateP2PPulling
	}
	return devpilotv1alpha1.ImageCacheStateColdPulling
}

func (r *DevBoxReconciler) shouldTwoPhasePrepull(
	box *devpilotv1alpha1.DevBox, info ImageInfo, summary imageCacheSummary,
) bool {
	if !r.Config.HasGPURequest(box.Spec.Resources) {
		return false
	}
	if box.Status.PrepulledNode != "" {
		return false
	}
	if summary.StickyNodeCached {
		return false
	}
	prepullPolicy := box.Spec.Scheduling.Prepull
	if prepullPolicy == "" {
		prepullPolicy = devpilotv1alpha1.PrepullPolicyAuto
	}
	switch prepullPolicy {
	case devpilotv1alpha1.PrepullPolicyNever:
		return false
	case devpilotv1alpha1.PrepullPolicyAlways:
		return !summary.AnyEligibleCached
	case devpilotv1alpha1.PrepullPolicyAuto:
		return r.Config.PrepullThresholdBytes > 0 &&
			info.TotalSizeBytes >= r.Config.PrepullThresholdBytes &&
			!summary.AnyEligibleCached
	default:
		return false
	}
}

func (r *DevBoxReconciler) currentPrepullPod(ctx context.Context, box *devpilotv1alpha1.DevBox) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	podKey := types.NamespacedName{Namespace: box.Namespace, Name: box.Name + PrepullPodSuffix}
	if err := r.Get(ctx, podKey, pod); err != nil {
		return nil, clientIgnoreNotFound(fmt.Errorf("get prepull pod %s: %w", podKey.Name, err), err)
	}
	if !isOwnedByDevBox(pod, box) {
		return nil, fmt.Errorf("%w: prepull pod %s/%s", errResourceNotOwned, pod.Namespace, pod.Name)
	}
	return pod, nil
}

func clientIgnoreNotFound(wrapped, raw error) error {
	if isNotFound(raw) {
		return nil
	}
	return wrapped
}

// deletePrepullPod removes the temporary GPU-free pre-pull pod if present and owned by box.
func (r *DevBoxReconciler) deletePrepullPod(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	podName := box.Status.PrepullPodName
	if podName == "" {
		podName = box.Name + PrepullPodSuffix
	}
	if err := r.deleteOwnedPod(ctx, box, podName); err != nil && !errors.Is(err, errResourceNotOwned) {
		return err
	}
	box.Status.PrepullPodName = ""
	return nil
}

// reconcilePrepull drives the GPU-free pre-pull phase before creating the GPU Pod.
// When done is true, the caller proceeds immediately to build/create the GPU Pod.
func (r *DevBoxReconciler) reconcilePrepull(
	ctx context.Context, box *devpilotv1alpha1.DevBox, info ImageInfo, summary imageCacheSummary,
) (bool, ctrl.Result, error) {
	log := logf.FromContext(ctx)

	prepullPod, err := r.currentPrepullPod(ctx, box)
	if err != nil {
		if errors.Is(err, errResourceNotOwned) {
			r.setFailed(ctx, box, "ResourceConflict", err)
			return false, ctrl.Result{}, nil
		}
		return false, ctrl.Result{}, err
	}

	if prepullPod == nil {
		if !r.shouldTwoPhasePrepull(box, info, summary) {
			return true, ctrl.Result{}, nil
		}
		desired, err := r.buildPrepullPod(ctx, box, info)
		if err != nil {
			r.setFailed(ctx, box, "PrepullSpecInvalid", err)
			return false, ctrl.Result{}, err
		}
		log.Info("Creating GPU-free prepull pod", "pod", desired.Name, "image", info.ImageRef, "sizeBytes", info.TotalSizeBytes)
		if err := r.Create(ctx, desired); err != nil {
			if isAlreadyExists(err) {
				existing := &corev1.Pod{}
				if getErr := r.reader().Get(ctx, client.ObjectKeyFromObject(desired), existing); getErr != nil {
					return false, ctrl.Result{}, fmt.Errorf("get existing prepull pod %s: %w", desired.Name, getErr)
				}
				if !isOwnedByDevBox(existing, box) {
					r.setFailed(ctx, box, reasonResourceConflict,
						fmt.Errorf("%w: prepull pod %s/%s", errResourceNotOwned, existing.Namespace, existing.Name))
					return false, ctrl.Result{}, nil
				}
				prepullPod = existing
			} else if isQuotaExceeded(err) {
				r.setQuotaExceeded(ctx, box, desired.Name, err)
				return false, ctrl.Result{RequeueAfter: requeueAfterQuotaExceeded}, nil
			} else {
				r.setFailed(ctx, box, "PrepullCreateFailed", err)
				return false, ctrl.Result{}, fmt.Errorf("create prepull pod %s: %w", desired.Name, err)
			}
		} else {
			box.Status.Phase = devpilotv1alpha1.PhaseStarting
			box.Status.StartingStep = devpilotv1alpha1.StartingStepPrepullingImage
			box.Status.ImageCacheState = devpilotv1alpha1.ImageCacheStatePrepulling
			box.Status.PrepullPodName = desired.Name
			box.Status.Message = "Pre-pulling image without locking GPUs"
			r.setCondition(box, ConditionReady, metav1ConditionFalse, string(devpilotv1alpha1.StartingStepPrepullingImage), box.Status.Message)
			return false, ctrl.Result{}, nil
		}
	}

	if prepullPod.Status.Phase != corev1.PodSucceeded && !r.shouldTwoPhasePrepull(box, info, summary) {
		// Prepull is no longer needed (e.g., user set prepull: Never, removed
		// GPUs, or another workload warmed the image); remove any retained
		// pending/failed prepull pod so startup unblocks immediately.
		if err := r.deleteOwnedPod(ctx, box, prepullPod.Name); err != nil && !errors.Is(err, errResourceNotOwned) {
			return false, ctrl.Result{}, err
		}
		box.Status.PrepullPodName = ""
		return true, ctrl.Result{}, nil
	}

	pullSecrets := r.effectiveImagePullSecretsForImage(ctx, box, info.ImageRef)
	wantHash := prepullSpecHash(box, info, r.effectiveNodeSelectors(box), pullSecrets)
	drifted := prepullPod.Annotations[AnnotationSpecHash] != "" && prepullPod.Annotations[AnnotationSpecHash] != wantHash

	switch prepullPod.Status.Phase {
	case corev1.PodSucceeded:
		if prepullPod.Spec.NodeName != "" {
			box.Status.PrepulledNode = prepullPod.Spec.NodeName
		}
		if err := r.deleteOwnedPod(ctx, box, prepullPod.Name); err != nil && !errors.Is(err, errResourceNotOwned) {
			return false, ctrl.Result{}, err
		}
		box.Status.PrepullPodName = ""
		log.Info("Prepull pod completed", "pod", prepullPod.Name, "node", box.Status.PrepulledNode)
		return true, ctrl.Result{}, nil
	case corev1.PodFailed:
		if drifted {
			// User updated the DevBox spec (image, pull secrets, or scheduling);
			// remove the stale failed prepull pod so the next reconcile retries.
			if err := r.deleteOwnedPod(ctx, box, prepullPod.Name); err != nil && !errors.Is(err, errResourceNotOwned) {
				return false, ctrl.Result{}, err
			}
			box.Status.PrepullPodName = ""
			return false, ctrl.Result{}, nil
		}
		// Retain the failed prepull pod so its events and logs stay inspectable
		// and the controller does not enter a delete-recreate spin loop.
		msg := podFailureMessage(prepullPod)
		box.Status.PrepullPodName = prepullPod.Name
		r.setFailed(ctx, box, "PrepullFailed", fmt.Errorf("%s", msg))
		return false, ctrl.Result{}, nil
	default:
		if drifted {
			if err := r.deleteOwnedPod(ctx, box, prepullPod.Name); err != nil && !errors.Is(err, errResourceNotOwned) {
				return false, ctrl.Result{}, err
			}
			box.Status.PrepullPodName = ""
			return false, ctrl.Result{}, nil
		}
		box.Status.Phase = devpilotv1alpha1.PhaseStarting
		box.Status.StartingStep = devpilotv1alpha1.StartingStepPrepullingImage
		box.Status.ImageCacheState = devpilotv1alpha1.ImageCacheStatePrepulling
		box.Status.PrepullPodName = prepullPod.Name
		reason := string(devpilotv1alpha1.StartingStepPrepullingImage)
		message := "Pre-pulling image without locking GPUs"
		if _, podReason, podMsg := podPendingDetail(prepullPod); podReason != string(devpilotv1alpha1.StartingStepAllocatingResources) &&
			podReason != string(devpilotv1alpha1.StartingStepStartingContainers) {
			reason = podReason
			message = podMsg
		}
		box.Status.Message = message
		r.setCondition(box, ConditionReady, metav1ConditionFalse, reason, message)
		return false, ctrl.Result{}, nil
	}
}

func prepullSpecHash(
	box *devpilotv1alpha1.DevBox,
	info ImageInfo,
	selectors map[string]string,
	pullSecrets []corev1.LocalObjectReference,
) string {
	payload := struct {
		Image       string
		PullSecrets []corev1.LocalObjectReference
		NodeSelect  map[string]string
		Tolerations []corev1.Toleration
		Affinity    *corev1.Affinity `json:",omitempty"`
	}{
		Image:       pinnedImageRef(info.EffectivePullImageRef(), info.Digest),
		PullSecrets: pullSecrets,
		NodeSelect:  selectors,
		Tolerations: box.Spec.Tolerations,
		Affinity:    box.Spec.Scheduling.Affinity,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func (r *DevBoxReconciler) buildPrepullPod(ctx context.Context, box *devpilotv1alpha1.DevBox, info ImageInfo) (*corev1.Pod, error) {
	if err := r.validateExtraVolumes(ctx, box); err != nil {
		return nil, err
	}
	var target string
	if stickyNodeAffinityEnabled(box) && box.Status.LastNodeName != "" {
		target = box.Status.LastNodeName
	}
	affinity := mergeHostnameAffinity(box.Spec.Scheduling.Affinity, target, stickyNodeAffinityWeight)
	selectors := maps.Clone(r.effectiveNodeSelectors(box))
	pullSecrets := r.effectiveImagePullSecretsForImage(ctx, box, info.ImageRef)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      box.Name + PrepullPodSuffix,
			Namespace: box.Namespace,
			Labels: map[string]string{
				LabelManagedBy:    ValueManagedBy,
				LabelDevBoxName:   box.Name,
				LabelPodRole:      PodRolePrepull,
				LabelWorkloadRole: WorkloadRoleHelper,
			},
			Annotations: map[string]string{
				AnnotationSpecHash: prepullSpecHash(box, info, selectors, pullSecrets),
			},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: new(false),
			EnableServiceLinks:           new(false),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   new(true),
				RunAsUser:      new(helperNonRootUID),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			ImagePullSecrets: pullSecrets,
			InitContainers:   []corev1.Container{nonRootInitContainer(r.Config.InitImage)},
			Containers: []corev1.Container{
				{
					Name:            "prepull",
					Image:           pinnedImageRef(info.EffectivePullImageRef(), info.Digest),
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{InitBinaryPath},
					Args:            []string{"--noop"},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    apiresource.MustParse("50m"),
							corev1.ResourceMemory: apiresource.MustParse("64Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    apiresource.MustParse("50m"),
							corev1.ResourceMemory: apiresource.MustParse("64Mi"),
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
			NodeSelector: selectors,
			Tolerations:  box.Spec.Tolerations,
			Affinity:     affinity,
		},
	}
	if err := ctrlSetOwner(pod, box, r.Scheme); err != nil {
		return nil, fmt.Errorf("set owner reference on prepull pod: %w", err)
	}
	return pod, nil
}

// autoPrewarmName returns a deterministic DNS-1123 name for an auto-managed
// ImagePrewarm covering pinnedImage.
func autoPrewarmName(pinnedImage string) string {
	sum := sha256.Sum256([]byte(pinnedImage))
	return "auto-" + hex.EncodeToString(sum[:6])
}

// ensureAutoPrewarm creates or refreshes a cluster-scoped LRU ImagePrewarm for
// public large images once a DevBox Pod reaches Running/Ready. Errors are
// logged and swallowed so background prewarm bookkeeping never disrupts a
// healthy DevBox reconcile.
func (r *DevBoxReconciler) ensureAutoPrewarm(
	ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod, info ImageInfo,
) {
	r.ensureAutoPrewarmAt(ctx, box, pod, info, timeNow().UTC())
}

func (r *DevBoxReconciler) ensureAutoPrewarmAt(
	ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod, info ImageInfo, now time.Time,
) {
	if !r.Config.AutoPrewarmEnabled || box == nil || pod == nil {
		return
	}
	// Never auto-prewarm private images or anything carrying pull credentials.
	if len(box.Spec.ImagePullSecrets) > 0 || len(pod.Spec.ImagePullSecrets) > 0 {
		return
	}
	if r.Config.EffectiveAutoPrewarmMirrorOnly() && strings.TrimSpace(info.PullImageRef) == "" {
		return
	}
	if strings.TrimSpace(info.Digest) == "" || info.TotalSizeBytes < r.Config.EffectiveAutoPrewarmMinSizeBytes() {
		return
	}

	pinned := pinnedImageRef(info.EffectivePullImageRef(), info.Digest)
	if pinned == "" {
		return
	}
	name := autoPrewarmName(pinned)
	now = now.UTC()
	nowStr := now.Format(time.RFC3339)
	log := logf.FromContext(ctx)

	existing := &devpilotv1alpha1.ImagePrewarm{}
	err := r.Get(ctx, types.NamespacedName{Name: name}, existing)
	if err == nil {
		if existing.Labels[LabelAutoPrewarm] != annotationValueTrue || !existing.DeletionTimestamp.IsZero() {
			return
		}
		lastUsed, ok := parseAutoPrewarmLastUsed(existing)
		if ok && now.Sub(lastUsed) < autoPrewarmTouchInterval {
			return
		}
		before := existing.DeepCopy()
		if existing.Annotations == nil {
			existing.Annotations = make(map[string]string, 1)
		}
		existing.Annotations[AnnotationAutoPrewarmLastUsed] = nowStr
		if patchErr := r.Patch(ctx, existing, client.MergeFrom(before)); patchErr != nil && !isNotFound(patchErr) {
			log.Error(patchErr, "Could not refresh auto ImagePrewarm timestamp", "imageprewarm", name)
		}
		return
	}
	if !isNotFound(err) {
		log.Error(err, "Could not look up auto ImagePrewarm", "imageprewarm", name)
		return
	}

	ipw := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				LabelManagedBy:   ValueManagedBy,
				LabelAutoPrewarm: annotationValueTrue,
			},
			Annotations: map[string]string{
				AnnotationAutoPrewarmLastUsed: nowStr,
			},
		},
		Spec: devpilotv1alpha1.ImagePrewarmSpec{
			Image:                 pinned,
			NodeSelector:          maps.Clone(r.Config.AutoPrewarmNodeSelector),
			Tolerations:           slices.Clone(r.Config.AutoPrewarmTolerations),
			MaxConcurrency:        r.Config.EffectiveAutoPrewarmMaxConcurrency(),
			PinImage:              false,
			TTLHoursAfterComplete: r.Config.EffectiveAutoPrewarmTTLHours(),
		},
	}
	if createErr := r.Create(ctx, ipw); createErr != nil {
		if !isAlreadyExists(createErr) {
			log.Error(createErr, "Could not create auto ImagePrewarm", "imageprewarm", name, "image", pinned)
		}
		return
	}
	log.Info("Created auto ImagePrewarm", "imageprewarm", name, "image", pinned, "sizeBytes", info.TotalSizeBytes)
	r.pruneAutoPrewarms(ctx, name)
}

func parseAutoPrewarmLastUsed(ipw *devpilotv1alpha1.ImagePrewarm) (time.Time, bool) {
	if ipw == nil || ipw.Annotations == nil {
		return time.Time{}, false
	}
	raw := strings.TrimSpace(ipw.Annotations[AnnotationAutoPrewarmLastUsed])
	if raw == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func autoPrewarmSortKey(ipw *devpilotv1alpha1.ImagePrewarm) time.Time {
	if t, ok := parseAutoPrewarmLastUsed(ipw); ok {
		return t
	}
	return ipw.CreationTimestamp.Time
}

func (r *DevBoxReconciler) pruneAutoPrewarms(ctx context.Context, keepName string) {
	maxImages := r.Config.EffectiveAutoPrewarmMaxImages()
	if maxImages <= 0 {
		return
	}
	list := &devpilotv1alpha1.ImagePrewarmList{}
	if err := r.List(ctx, list, client.MatchingLabels{LabelAutoPrewarm: annotationValueTrue}); err != nil {
		logf.FromContext(ctx).Error(err, "Could not list auto ImagePrewarms for LRU eviction")
		return
	}

	activeCount := 0
	candidates := make([]*devpilotv1alpha1.ImagePrewarm, 0, len(list.Items))
	for i := range list.Items {
		item := &list.Items[i]
		if !item.DeletionTimestamp.IsZero() {
			continue
		}
		activeCount++
		if item.Name != keepName {
			candidates = append(candidates, item)
		}
	}
	excess := activeCount - maxImages
	if excess <= 0 || len(candidates) == 0 {
		return
	}

	slices.SortFunc(candidates, func(a, b *devpilotv1alpha1.ImagePrewarm) int {
		ta, tb := autoPrewarmSortKey(a), autoPrewarmSortKey(b)
		if !ta.Equal(tb) {
			if ta.Before(tb) {
				return -1
			}
			return 1
		}
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})

	log := logf.FromContext(ctx)
	for i := 0; i < excess && i < len(candidates); i++ {
		victim := candidates[i]
		if err := r.Delete(ctx, victim); err != nil && !isNotFound(err) {
			log.Error(err, "Could not evict stale auto ImagePrewarm", "imageprewarm", victim.Name)
			continue
		}
		log.Info("Evicted stale auto ImagePrewarm", "imageprewarm", victim.Name, "image", victim.Spec.Image)
	}
}
