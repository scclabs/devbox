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
	"container/list"
	"context"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"sync"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// indexActiveCommitByDevBox indexes active (Snapshotting/Building) DevBoxCommits
	// by spec.devBoxName for O(1) concurrency-lock checks.
	indexActiveCommitByDevBox = "status.activeCommitByDevBox"
	// indexActiveOpByDevBox indexes non-terminal (Pending/Running) DevBoxOperations
	// by spec.devBoxName for O(1) serialization and restore checks.
	indexActiveOpByDevBox = "status.activeOpByDevBox"
	// indexRouteByDevBox indexes Gateway/SSH routes by their DevBox owner label
	// for O(1) route pruning per DevBox.
	indexRouteByDevBox = "metadata.devboxRouteName"
	// indexDevBoxByTemplate indexes DevBoxes by spec.templateRef.name for O(1)
	// template change fan-out.
	indexDevBoxByTemplate = "spec.templateRef.name"
)

// findActiveRootDiskCommit returns an in-flight DevBoxCommit on devBoxName that
// currently locks the persistent root disk (or any active commit when
// rootDiskLockOnly is false), using the in-memory FieldIndexer when enabled.
func findActiveRootDiskCommit(
	ctx context.Context,
	cachedClient client.Client,
	apiReader client.Reader,
	useFieldIndex bool,
	namespace, devBoxName string,
	rootDiskLockOnly bool,
) (*devpilotv1alpha1.DevBoxCommit, error) {
	if namespace == "" || devBoxName == "" {
		return nil, nil
	}
	var reader client.Reader = cachedClient
	var opts []client.ListOption
	opts = append(opts, client.InNamespace(namespace))
	if useFieldIndex && cachedClient != nil {
		opts = append(opts, client.MatchingFields{indexActiveCommitByDevBox: devBoxName})
	} else if apiReader != nil {
		reader = apiReader
	}
	if reader == nil {
		return nil, nil
	}
	commits := &devpilotv1alpha1.DevBoxCommitList{}
	if err := reader.List(ctx, commits, opts...); err != nil {
		return nil, fmt.Errorf("list devboxcommits in %s: %w", namespace, err)
	}
	for i := range commits.Items {
		c := &commits.Items[i]
		if c.Spec.DevBoxName != devBoxName || !c.DeletionTimestamp.IsZero() || !c.Active() {
			continue
		}
		if rootDiskLockOnly &&
			c.Status.Phase != devpilotv1alpha1.CommitPhaseSnapshotting &&
			c.Status.Mode != devpilotv1alpha1.CommitModeOfflinePVC {
			continue
		}
		return c, nil
	}
	return nil, nil
}

type routeIndexKey struct {
	indexer any
	gvk     schema.GroupVersionKind
}

var (
	fieldIndexMu    sync.Mutex
	fieldIndexCache = map[any]struct{}{}
	routeIndexCache = map[routeIndexKey]struct{}{}
)

// RegisterFieldIndexes registers the controller-runtime FieldIndexers used by
// DevBox, DevBoxCommit, and DevBoxOperation reconcilers for O(1) lookups.
// Calling it repeatedly on the same FieldIndexer is a safe no-op so shared
// manager setups never fail with indexer conflicts.
func RegisterFieldIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	fieldIndexMu.Lock()
	defer fieldIndexMu.Unlock()
	if indexer != nil && reflect.ValueOf(indexer).Comparable() {
		if _, exists := fieldIndexCache[indexer]; exists {
			return nil
		}
	}
	if err := indexer.IndexField(ctx, &devpilotv1alpha1.DevBoxCommit{}, indexActiveCommitByDevBox,
		func(obj client.Object) []string {
			c, ok := obj.(*devpilotv1alpha1.DevBoxCommit)
			if !ok || c.Spec.DevBoxName == "" ||
				c.Status.Phase == devpilotv1alpha1.CommitPhaseSucceeded ||
				c.Status.Phase == devpilotv1alpha1.CommitPhaseFailed {
				return nil
			}
			return []string{c.Spec.DevBoxName}
		}); err != nil {
		return err
	}
	if err := indexer.IndexField(ctx, &devpilotv1alpha1.DevBoxOperation{}, indexActiveOpByDevBox,
		func(obj client.Object) []string {
			op, ok := obj.(*devpilotv1alpha1.DevBoxOperation)
			if !ok || op.Spec.DevBoxName == "" {
				return nil
			}
			if op.Status.Phase == devpilotv1alpha1.OperationPhaseSucceeded ||
				op.Status.Phase == devpilotv1alpha1.OperationPhaseFailed {
				return nil
			}
			return []string{op.Spec.DevBoxName}
		}); err != nil {
		return err
	}
	if err := indexer.IndexField(ctx, &devpilotv1alpha1.DevBox{}, indexDevBoxByTemplate,
		func(obj client.Object) []string {
			b, ok := obj.(*devpilotv1alpha1.DevBox)
			if !ok || b.Spec.TemplateRef == nil {
				return nil
			}
			name := strings.TrimSpace(b.Spec.TemplateRef.Name)
			if name == "" {
				return nil
			}
			return []string{name}
		}); err != nil {
		return err
	}
	if indexer != nil && reflect.ValueOf(indexer).Comparable() {
		fieldIndexCache[indexer] = struct{}{}
	}
	return nil
}

// RegisterRouteFieldIndexes registers the indexRouteByDevBox field index for
// every route GVK present in kinds. Repeated calls on the same indexer and GVK
// are safe no-ops.
func RegisterRouteFieldIndexes(
	ctx context.Context, indexer client.FieldIndexer, kinds []schema.GroupVersionKind,
) error {
	if indexer == nil || len(kinds) == 0 {
		return nil
	}
	fieldIndexMu.Lock()
	defer fieldIndexMu.Unlock()
	comparableIndexer := reflect.ValueOf(indexer).Comparable()
	for _, gvk := range kinds {
		rk := routeIndexKey{indexer: indexer, gvk: gvk}
		if comparableIndexer {
			if _, exists := routeIndexCache[rk]; exists {
				continue
			}
		}
		tmpl := &unstructured.Unstructured{}
		tmpl.SetGroupVersionKind(gvk)
		if err := indexer.IndexField(ctx, tmpl, indexRouteByDevBox, func(obj client.Object) []string {
			if name := obj.GetLabels()[LabelDevBoxName]; name != "" {
				return []string{name}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("index %s by %s: %w", gvk.Kind, indexRouteByDevBox, err)
		}
		if comparableIndexer {
			routeIndexCache[rk] = struct{}{}
		}
	}
	return nil
}

// upsertCondition updates an existing condition or appends a new one, preserving
// LastTransitionTime whenever Status does not change.
func upsertCondition(
	conditions *[]metav1.Condition,
	condType string,
	status metav1.ConditionStatus,
	reason, message string,
	generation int64,
) {
	now := metav1.NewTime(timeNow())
	for i := range *conditions {
		cond := &(*conditions)[i]
		if cond.Type != condType {
			continue
		}
		if cond.Status != status {
			cond.LastTransitionTime = now
		}
		cond.Status = status
		cond.Reason = reason
		cond.Message = message
		cond.ObservedGeneration = generation
		return
	}
	*conditions = append(*conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: generation,
		LastTransitionTime: now,
	})
}

// removeCondition removes any condition of condType from conditions in place.
func removeCondition(conditions *[]metav1.Condition, condType string) {
	kept := (*conditions)[:0]
	for _, cond := range *conditions {
		if cond.Type != condType {
			kept = append(kept, cond)
		}
	}
	*conditions = kept
}

// Short aliases keep the call sites readable; they are constants, not state.
const (
	metav1DeleteBackground = metav1.DeletePropagationBackground
	metav1ConditionTrue    = metav1.ConditionTrue
	metav1ConditionFalse   = metav1.ConditionFalse
)

// ctrlSetOwner makes owner the controller of obj so the garbage collector
// releases the pod, the claim and their volumes together.
func ctrlSetOwner(obj client.Object, owner *devpilotv1alpha1.DevBox, scheme *runtime.Scheme) error {
	return controllerutil.SetControllerReference(owner, obj, scheme)
}

func isNotFound(err error) bool {
	return apierrors.IsNotFound(err)
}

func isAlreadyExists(err error) bool {
	return apierrors.IsAlreadyExists(err)
}

func isConflict(err error) bool {
	return apierrors.IsConflict(err)
}

func isQuotaExceeded(err error) bool {
	if !apierrors.IsForbidden(err) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "exceeded quota") || strings.Contains(msg, "status unknown for quota")
}

// timeNow is the single clock read by the controller.
func timeNow() time.Time {
	return time.Now().UTC()
}

// nowUTC returns the current UTC time wrapped as a metav1.Time.
func nowUTC() metav1.Time {
	return metav1.NewTime(timeNow())
}

// gvkAvailable reports whether gvk is registered in mapper.
func gvkAvailable(mapper meta.RESTMapper, gvk schema.GroupVersionKind) bool {
	if mapper == nil {
		return false
	}
	_, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	return err == nil
}

// snapshotAPIAvailable reports whether the CSI VolumeSnapshot CRD is installed
// in the cluster RESTMapper.
func snapshotAPIAvailable(mapper meta.RESTMapper) bool {
	return gvkAvailable(mapper, snapshotv1.SchemeGroupVersion.WithKind("VolumeSnapshot"))
}

// applyDesiredState transitions spec.desiredState (and optional annotations
// owned by fieldManager) atomically via Server-Side Apply and updates box's
// in-memory Spec.DesiredState, Annotations, Generation, and ResourceVersion.
func applyDesiredState(
	ctx context.Context,
	c client.Client,
	box *devpilotv1alpha1.DevBox,
	desired devpilotv1alpha1.DesiredState,
	fieldManager string,
	extraAnnotations map[string]string,
) error {
	patch := &unstructured.Unstructured{}
	patch.SetGroupVersionKind(devpilotv1alpha1.GroupVersion.WithKind(kindDevBox))
	patch.SetNamespace(box.Namespace)
	patch.SetName(box.Name)
	if len(extraAnnotations) > 0 {
		patch.SetAnnotations(maps.Clone(extraAnnotations))
	}
	patch.Object["spec"] = map[string]any{
		"desiredState": string(desired),
	}
	if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(patch),
		client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("set desiredState=%s on devbox %s: %w", desired, box.Name, err)
	}
	box.Spec.DesiredState = desired
	if len(extraAnnotations) > 0 {
		if box.Annotations == nil {
			box.Annotations = make(map[string]string, len(extraAnnotations))
		}
		maps.Copy(box.Annotations, extraAnnotations)
	}
	if gen := patch.GetGeneration(); gen > 0 {
		box.Generation = gen
	}
	if rv := patch.GetResourceVersion(); rv != "" {
		box.ResourceVersion = rv
	}
	return nil
}

// reconcileFinishedTTL deletes a terminal resource once ttlSeconds have elapsed
// since completionTime, or returns the remaining duration as RequeueAfter.
func reconcileFinishedTTL(
	ctx context.Context,
	c client.Client,
	obj client.Object,
	resourceKind string,
	phase string,
	ttlSeconds *int32,
	completionTime *metav1.Time,
) (ctrl.Result, error) {
	if ttlSeconds == nil || completionTime == nil {
		return ctrl.Result{}, nil
	}
	ttl := time.Duration(*ttlSeconds) * time.Second
	remaining := completionTime.Add(ttl).Sub(timeNow())
	if remaining <= 0 {
		logf.FromContext(ctx).Info("Deleted expired resource",
			"kind", resourceKind, "name", obj.GetName(), "phase", phase)
		if err := c.Delete(ctx, obj); err != nil && !isNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("delete expired %s %s: %w",
				strings.ToLower(resourceKind), obj.GetName(), err)
		}
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: remaining}, nil
}

// inFlightGroup coalesces concurrent calls for the same key so only one
// execution runs while other callers wait on its result (respecting ctx).
type inFlightGroup[T any] struct {
	mu    sync.Mutex
	calls map[string]*inFlightCall[T]
}

type inFlightCall[T any] struct {
	done chan struct{}
	val  T
	err  error
}

func (g *inFlightGroup[T]) Do(ctx context.Context, key string, fn func() (T, error)) (T, error) {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*inFlightCall[T])
	}
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		select {
		case <-c.done:
			return c.val, c.err
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
	}
	c := &inFlightCall[T]{done: make(chan struct{})}
	g.calls[key] = c
	g.mu.Unlock()

	go func() {
		defer func() {
			g.mu.Lock()
			delete(g.calls, key)
			g.mu.Unlock()
			close(c.done)
		}()
		c.val, c.err = fn()
	}()

	select {
	case <-c.done:
		return c.val, c.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// boundedLRU is a goroutine-safe fixed-capacity LRU map.
type boundedLRU[K comparable, V any] struct {
	mu    sync.Mutex
	cap   int
	order *list.List
	items map[K]*list.Element
}

type lruEntry[K comparable, V any] struct {
	key K
	val V
}

func newBoundedLRU[K comparable, V any](capacity int) *boundedLRU[K, V] {
	if capacity <= 0 {
		capacity = 1
	}
	return &boundedLRU[K, V]{
		cap:   capacity,
		order: list.New(),
		items: make(map[K]*list.Element),
	}
}

func (l *boundedLRU[K, V]) Get(key K) (V, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if elem, ok := l.items[key]; ok {
		l.order.MoveToFront(elem)
		return elem.Value.(*lruEntry[K, V]).val, true
	}
	var zero V
	return zero, false
}

func (l *boundedLRU[K, V]) Set(key K, val V) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if elem, ok := l.items[key]; ok {
		elem.Value.(*lruEntry[K, V]).val = val
		l.order.MoveToFront(elem)
		return
	}
	if l.order.Len() >= l.cap {
		if oldest := l.order.Back(); oldest != nil {
			l.order.Remove(oldest)
			delete(l.items, oldest.Value.(*lruEntry[K, V]).key)
		}
	}
	elem := l.order.PushFront(&lruEntry[K, V]{key: key, val: val})
	l.items[key] = elem
}

// Update atomically inspects the current entry for key (if any) and writes the
// returned value when fn reports ok=true.
func (l *boundedLRU[K, V]) Update(key K, fn func(prev V, exists bool) (V, bool)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var prev V
	elem, exists := l.items[key]
	if exists {
		prev = elem.Value.(*lruEntry[K, V]).val
	}
	next, write := fn(prev, exists)
	if !write {
		return
	}
	if exists {
		elem.Value.(*lruEntry[K, V]).val = next
		l.order.MoveToFront(elem)
		return
	}
	if l.order.Len() >= l.cap {
		if oldest := l.order.Back(); oldest != nil {
			l.order.Remove(oldest)
			delete(l.items, oldest.Value.(*lruEntry[K, V]).key)
		}
	}
	l.items[key] = l.order.PushFront(&lruEntry[K, V]{key: key, val: next})
}

func (l *boundedLRU[K, V]) Delete(key K) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if elem, ok := l.items[key]; ok {
		l.order.Remove(elem)
		delete(l.items, key)
	}
}

func (l *boundedLRU[K, V]) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.items)
}

func (l *boundedLRU[K, V]) Purge() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.order.Init()
	clear(l.items)
}

// DefaultMaxConcurrentReconciles is the default per-controller worker count.
const DefaultMaxConcurrentReconciles = 10

func effectiveMaxConcurrentReconciles(n int) int {
	if n > 0 {
		return n
	}
	return DefaultMaxConcurrentReconciles
}

// generationOrDeletionPredicate triggers reconciles only when an object's
// spec generation or deletion state changes, suppressing self status-patch loops.
func generationOrDeletionPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return true
			}
			return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
				e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero()
		},
	}
}
