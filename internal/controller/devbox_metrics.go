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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	lifecycleEventIdleShutdown      = "idle_shutdown"
	lifecycleEventMaxRunDuration    = "max_run_duration"
	lifecycleEventScheduledStop     = "scheduled_stop"
	lifecycleEventScheduledStart    = "scheduled_start"
	lifecycleEventRetentionReleased = "retention_released"
	lifecycleEventAutoWake          = "auto_wake"
	lifecycleEventPreempted         = "preempted"

	metricUnknownLabel    = "unknown"
	metricsCollectTimeout = 10 * time.Second
)

var (
	devboxStartupDurationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "devbox_startup_duration_seconds",
		Help:    "Duration in seconds from DevBox start to Running and Ready.",
		Buckets: []float64{1, 2, 5, 10, 20, 30, 60, 120, 300, 600, 1200},
	}, []string{"image_cache_state"})

	devboxLifecycleEventsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devbox_lifecycle_events_total",
		Help: "Total number of automated DevBox lifecycle events.",
	}, []string{"event"})

	devboxCommitDurationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "devbox_commit_duration_seconds",
		Help:    "Duration in seconds of DevBoxCommit operations by mode and status.",
		Buckets: []float64{5, 10, 30, 60, 120, 300, 600, 1200, 1800, 3600},
	}, []string{"mode", "status"})

	devboxCommitLayerBytes = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "devbox_commit_layer_bytes",
		Help: "Committed upper layer size in bytes by commit mode.",
		Buckets: []float64{
			1 << 20, 16 << 20, 64 << 20, 256 << 20,
			1 << 30, 4 << 30, 16 << 30, 64 << 30,
		},
	}, []string{"mode"})

	devboxMeteringUsageSecondsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devbox_metering_usage_seconds_total",
		Help: "Cumulative closed DevBox usage duration in seconds by namespace and end reason.",
	}, []string{fieldNamespace, "end_reason"})

	devboxMeteringDeliveryTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devbox_metering_delivery_total",
		Help: "Total number of external metering segment delivery attempts by sink and result.",
	}, []string{"sink", "result"})

	devboxMeteringDroppedSegmentsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "devbox_metering_dropped_segments_total",
		Help: "Total number of closed metering segments dropped when status.pendingSegments exceeded its cap.",
	}, []string{fieldNamespace})

	devboxInstancesDesc = prometheus.NewDesc(
		"devbox_instances",
		"Current number of DevBox instances by namespace, phase, and stop reason.",
		[]string{fieldNamespace, "phase", "stop_reason"},
		nil,
	)

	devboxAllocatedResourcesDesc = prometheus.NewDesc(
		"devbox_allocated_resources",
		"Total resources allocated to Running and Starting DevBoxes by namespace and resource.",
		[]string{fieldNamespace, "resource"},
		nil,
	)

	devboxMeteringPendingSegmentsDesc = prometheus.NewDesc(
		"devbox_metering_pending_segments",
		"Current number of closed metering segments awaiting external sink acknowledgement by namespace.",
		[]string{fieldNamespace},
		nil,
	)

	devboxImagePrewarmNodesDesc = prometheus.NewDesc(
		"devbox_image_prewarm_nodes",
		"Current node counts per ImagePrewarm and rollout state.",
		[]string{"name", "state"},
		nil,
	)

	staticMetricsOnce  sync.Once
	stateCollectorOnce sync.Once
)

// RegisterDevBoxMetrics registers the DevBox Prometheus histograms, counters,
// and reader-backed state collector with controller-runtime's metrics registry.
// Repeated calls are safe and idempotent.
func RegisterDevBoxMetrics(reader client.Reader) {
	registerStaticMetrics()
	if reader != nil {
		stateCollectorOnce.Do(func() {
			registerCollectors(ctrlmetrics.Registry, NewDevBoxStateCollector(reader))
		})
	}
}

// RegisterCachedDevBoxMetrics registers the DevBox Prometheus histograms,
// counters, and O(1) informer-event-driven state collector backed by cache c.
func RegisterCachedDevBoxMetrics(ctx context.Context, c cache.Cache) error {
	registerStaticMetrics()
	if c == nil {
		return nil
	}
	var regErr error
	stateCollectorOnce.Do(func() {
		col, err := NewCachedDevBoxStateCollector(ctx, c)
		if err != nil {
			regErr = err
			return
		}
		registerCollectors(ctrlmetrics.Registry, col)
	})
	return regErr
}

func registerStaticMetrics() {
	staticMetricsOnce.Do(func() {
		registerCollectors(ctrlmetrics.Registry,
			devboxStartupDurationSeconds,
			devboxLifecycleEventsTotal,
			devboxCommitDurationSeconds,
			devboxCommitLayerBytes,
			devboxMeteringUsageSecondsTotal,
			devboxMeteringDeliveryTotal,
			devboxMeteringDroppedSegmentsTotal,
		)
	})
}

func registerCollectors(reg prometheus.Registerer, collectors ...prometheus.Collector) {
	for _, c := range collectors {
		if err := reg.Register(c); err != nil {
			if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); !ok {
				logf.Log.WithName("metrics").Error(err, "Failed to register Prometheus collector")
			}
		}
	}
}

// RecordLifecycleEvent increments devbox_lifecycle_events_total for event.
func RecordLifecycleEvent(event string) {
	event = strings.TrimSpace(event)
	if event == "" {
		return
	}
	devboxLifecycleEventsTotal.WithLabelValues(event).Inc()
}

// RecordMeteringUsage increments devbox_metering_usage_seconds_total when a segment closes.
func RecordMeteringUsage(namespace string, reason devpilotv1alpha1.SegmentEndReason, seconds int64) {
	if seconds <= 0 {
		return
	}
	if namespace == "" {
		namespace = metricUnknownLabel
	}
	endReason := strings.TrimSpace(string(reason))
	if endReason == "" {
		endReason = metricUnknownLabel
	}
	devboxMeteringUsageSecondsTotal.WithLabelValues(namespace, endReason).Add(float64(seconds))
}

// RecordMeteringDelivery increments devbox_metering_delivery_total for sink delivery attempts.
func RecordMeteringDelivery(sinkName string, err error) {
	sinkName = strings.TrimSpace(sinkName)
	if sinkName == "" {
		sinkName = metricUnknownLabel
	}
	result := "success"
	if err != nil {
		result = "error"
	}
	devboxMeteringDeliveryTotal.WithLabelValues(sinkName, result).Inc()
}

// RecordMeteringDropped increments devbox_metering_dropped_segments_total when outbox overflows.
func RecordMeteringDropped(namespace string, count int) {
	if count <= 0 {
		return
	}
	if namespace == "" {
		namespace = metricUnknownLabel
	}
	devboxMeteringDroppedSegmentsTotal.WithLabelValues(namespace).Add(float64(count))
}

// ObserveStartupDuration records a DevBox startup duration labeled by image cache state.
func ObserveStartupDuration(cacheState string, d time.Duration) {
	if d < 0 {
		return
	}
	cacheState = strings.TrimSpace(cacheState)
	if cacheState == "" {
		cacheState = metricUnknownLabel
	}
	devboxStartupDurationSeconds.WithLabelValues(cacheState).Observe(d.Seconds())
}

// ObserveCommitResult records DevBoxCommit duration and optional committed layer size.
func ObserveCommitResult(mode, status string, d time.Duration, layerBytes int64) {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		mode = metricUnknownLabel
	}
	status = strings.TrimSpace(status)
	if status == "" {
		status = metricUnknownLabel
	}
	if d >= 0 {
		devboxCommitDurationSeconds.WithLabelValues(mode, status).Observe(d.Seconds())
	}
	if layerBytes > 0 {
		devboxCommitLayerBytes.WithLabelValues(mode).Observe(float64(layerBytes))
	}
}

// DevBoxStateCollector is a leak-free Prometheus Collector that exposes live
// DevBox and ImagePrewarm gauges. When constructed with
// NewCachedDevBoxStateCollector (or NewEventDrivenDevBoxStateCollector), gauges
// are maintained incrementally via informer callbacks so scrapes run in O(series)
// with zero List() calls and zero DeepCopy() allocations. When constructed with
// NewDevBoxStateCollector(reader), it falls back to listing from reader.
type DevBoxStateCollector struct {
	reader      client.Reader
	eventDriven bool

	mu              sync.RWMutex
	boxes           map[types.NamespacedName]boxMetricState
	instanceCounts  map[instanceMetricKey]int64
	allocatedTotals map[resourceMetricKey]*resourceMetricTotal
	pendingSegments map[string]int64
	templates       map[string]map[corev1.ResourceName]float64
	byTemplate      map[string]map[types.NamespacedName]struct{}
	prewarms        map[string][4]int32
}

type boxMetricState struct {
	ik             instanceMetricKey
	active         bool
	hasExplicitRes bool
	templateName   string
	pendingCount   int64
	explicitAlloc  map[corev1.ResourceName]float64
	appliedAlloc   map[corev1.ResourceName]float64
}

type resourceMetricTotal struct {
	sum   float64
	count int64
}

// NewDevBoxStateCollector constructs a reader-backed DevBoxStateCollector.
func NewDevBoxStateCollector(reader client.Reader) *DevBoxStateCollector {
	return &DevBoxStateCollector{reader: reader}
}

// NewEventDrivenDevBoxStateCollector constructs an empty event-driven
// DevBoxStateCollector suitable for attaching to informer handlers or direct
// unit/benchmark testing.
func NewEventDrivenDevBoxStateCollector() *DevBoxStateCollector {
	return &DevBoxStateCollector{
		eventDriven:     true,
		boxes:           make(map[types.NamespacedName]boxMetricState),
		instanceCounts:  make(map[instanceMetricKey]int64),
		allocatedTotals: make(map[resourceMetricKey]*resourceMetricTotal),
		pendingSegments: make(map[string]int64),
		templates:       make(map[string]map[corev1.ResourceName]float64),
		byTemplate:      make(map[string]map[types.NamespacedName]struct{}),
		prewarms:        make(map[string][4]int32),
	}
}

// NewCachedDevBoxStateCollector attaches incremental event handlers to the
// DevBox, DevBoxTemplate, and ImagePrewarm informers on c so Prometheus scrapes
// read pre-aggregated counters without listing or deep-copying cluster objects.
func NewCachedDevBoxStateCollector(ctx context.Context, c cache.Cache) (*DevBoxStateCollector, error) {
	col := NewEventDrivenDevBoxStateCollector()
	if c == nil {
		return col, nil
	}
	boxInf, err := c.GetInformer(ctx, &devpilotv1alpha1.DevBox{})
	if err != nil {
		return nil, fmt.Errorf("get DevBox informer for metrics: %w", err)
	}
	if _, err := boxInf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if box, ok := obj.(*devpilotv1alpha1.DevBox); ok {
				col.OnDevBoxAddOrUpdate(box)
			}
		},
		UpdateFunc: func(_, newObj any) {
			if box, ok := newObj.(*devpilotv1alpha1.DevBox); ok {
				col.OnDevBoxAddOrUpdate(box)
			}
		},
		DeleteFunc: func(obj any) {
			if box := unwrapDevBox(obj); box != nil {
				col.OnDevBoxDelete(box)
			}
		},
	}); err != nil {
		return nil, fmt.Errorf("add DevBox metrics event handler: %w", err)
	}

	tplInf, err := c.GetInformer(ctx, &devpilotv1alpha1.DevBoxTemplate{})
	if err != nil {
		return nil, fmt.Errorf("get DevBoxTemplate informer for metrics: %w", err)
	}
	if _, err := tplInf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if tpl, ok := obj.(*devpilotv1alpha1.DevBoxTemplate); ok {
				col.OnTemplateAddOrUpdate(tpl)
			}
		},
		UpdateFunc: func(_, newObj any) {
			if tpl, ok := newObj.(*devpilotv1alpha1.DevBoxTemplate); ok {
				col.OnTemplateAddOrUpdate(tpl)
			}
		},
		DeleteFunc: func(obj any) {
			if tpl := unwrapDevBoxTemplate(obj); tpl != nil {
				col.OnTemplateDelete(tpl.Name)
			}
		},
	}); err != nil {
		return nil, fmt.Errorf("add DevBoxTemplate metrics event handler: %w", err)
	}

	pwInf, err := c.GetInformer(ctx, &devpilotv1alpha1.ImagePrewarm{})
	if err != nil {
		return nil, fmt.Errorf("get ImagePrewarm informer for metrics: %w", err)
	}
	if _, err := pwInf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if pw, ok := obj.(*devpilotv1alpha1.ImagePrewarm); ok {
				col.OnImagePrewarmAddOrUpdate(pw)
			}
		},
		UpdateFunc: func(_, newObj any) {
			if pw, ok := newObj.(*devpilotv1alpha1.ImagePrewarm); ok {
				col.OnImagePrewarmAddOrUpdate(pw)
			}
		},
		DeleteFunc: func(obj any) {
			if pw := unwrapImagePrewarm(obj); pw != nil {
				col.OnImagePrewarmDelete(pw.Name)
			}
		},
	}); err != nil {
		return nil, fmt.Errorf("add ImagePrewarm metrics event handler: %w", err)
	}

	return col, nil
}

func unwrapDevBox(obj any) *devpilotv1alpha1.DevBox {
	if box, ok := obj.(*devpilotv1alpha1.DevBox); ok {
		return box
	}
	if d, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		if box, ok := d.Obj.(*devpilotv1alpha1.DevBox); ok {
			return box
		}
	}
	return nil
}

func unwrapDevBoxTemplate(obj any) *devpilotv1alpha1.DevBoxTemplate {
	if tpl, ok := obj.(*devpilotv1alpha1.DevBoxTemplate); ok {
		return tpl
	}
	if d, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		if tpl, ok := d.Obj.(*devpilotv1alpha1.DevBoxTemplate); ok {
			return tpl
		}
	}
	return nil
}

func unwrapImagePrewarm(obj any) *devpilotv1alpha1.ImagePrewarm {
	if pw, ok := obj.(*devpilotv1alpha1.ImagePrewarm); ok {
		return pw
	}
	if d, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		if pw, ok := d.Obj.(*devpilotv1alpha1.ImagePrewarm); ok {
			return pw
		}
	}
	return nil
}

// OnDevBoxAddOrUpdate incrementally updates aggregate gauges for box.
func (c *DevBoxStateCollector) OnDevBoxAddOrUpdate(box *devpilotv1alpha1.DevBox) {
	if c == nil || !c.eventDriven || box == nil {
		return
	}
	key := types.NamespacedName{Namespace: box.Namespace, Name: box.Name}
	phase := string(box.Status.Phase)
	if phase == "" {
		phase = string(devpilotv1alpha1.PhasePending)
	}
	ik := instanceMetricKey{
		namespace:  box.Namespace,
		phase:      phase,
		stopReason: string(box.Status.StopReason),
	}
	active := box.Status.Phase == devpilotv1alpha1.PhaseRunning || box.Status.Phase == devpilotv1alpha1.PhaseStarting
	tplName := ""
	if box.Spec.TemplateRef != nil {
		tplName = strings.TrimSpace(box.Spec.TemplateRef.Name)
	}
	explicitAlloc := extractTrackedAlloc(devBoxAllocatedResources(box))
	hasExplicit := len(explicitAlloc) > 0

	c.mu.Lock()
	defer c.mu.Unlock()

	next := boxMetricState{
		ik:             ik,
		active:         active,
		hasExplicitRes: hasExplicit,
		templateName:   tplName,
		pendingCount:   int64(len(box.Status.PendingSegments)),
		explicitAlloc:  explicitAlloc,
	}
	if active {
		if hasExplicit {
			next.appliedAlloc = explicitAlloc
		} else if tplName != "" {
			// c.templates entries are replaced atomically on template updates
			// and never mutated in place, so sharing avoids per-event cloning.
			next.appliedAlloc = c.templates[tplName]
		}
	}
	if prev, exists := c.boxes[key]; exists {
		if boxMetricStateEqual(prev, next) {
			return
		}
		c.removeBoxLocked(key, prev)
	}
	c.addBoxLocked(key, next)
}

func boxMetricStateEqual(a, b boxMetricState) bool {
	return a.ik == b.ik &&
		a.active == b.active &&
		a.hasExplicitRes == b.hasExplicitRes &&
		a.templateName == b.templateName &&
		a.pendingCount == b.pendingCount &&
		maps.Equal(a.explicitAlloc, b.explicitAlloc) &&
		maps.Equal(a.appliedAlloc, b.appliedAlloc)
}

// OnDevBoxDelete removes box from all incremental gauges.
func (c *DevBoxStateCollector) OnDevBoxDelete(box *devpilotv1alpha1.DevBox) {
	if c == nil || !c.eventDriven || box == nil {
		return
	}
	key := types.NamespacedName{Namespace: box.Namespace, Name: box.Name}
	c.mu.Lock()
	defer c.mu.Unlock()
	if prev, exists := c.boxes[key]; exists {
		c.removeBoxLocked(key, prev)
		delete(c.boxes, key)
	}
}

// OnTemplateAddOrUpdate updates cached default resources for tpl and refreshes
// active DevBoxes referencing tpl that do not declare explicit resources.
func (c *DevBoxStateCollector) OnTemplateAddOrUpdate(tpl *devpilotv1alpha1.DevBoxTemplate) {
	if c == nil || !c.eventDriven || tpl == nil {
		return
	}
	var alloc map[corev1.ResourceName]float64
	if tpl.Spec.Defaults.Resources != nil {
		alloc = extractTrackedAlloc(resourceListFromRequirements(*tpl.Spec.Defaults.Resources))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if maps.Equal(c.templates[tpl.Name], alloc) {
		return
	}
	if len(alloc) == 0 {
		delete(c.templates, tpl.Name)
	} else {
		c.templates[tpl.Name] = alloc
	}
	c.refreshTemplateDependentsLocked(tpl.Name)
}

// OnTemplateDelete clears cached default resources for tplName and refreshes
// dependent DevBoxes.
func (c *DevBoxStateCollector) OnTemplateDelete(tplName string) {
	if c == nil || !c.eventDriven || tplName == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.templates, tplName)
	c.refreshTemplateDependentsLocked(tplName)
}

func (c *DevBoxStateCollector) refreshTemplateDependentsLocked(tplName string) {
	deps := c.byTemplate[tplName]
	if len(deps) == 0 {
		return
	}
	tplAlloc := c.templates[tplName]
	for key := range deps {
		st, ok := c.boxes[key]
		if !ok || !st.active || st.hasExplicitRes {
			continue
		}
		c.adjustAllocatedLocked(key.Namespace, st.appliedAlloc, -1)
		st.appliedAlloc = tplAlloc
		c.adjustAllocatedLocked(key.Namespace, st.appliedAlloc, +1)
		c.boxes[key] = st
	}
}

func (c *DevBoxStateCollector) addBoxLocked(key types.NamespacedName, st boxMetricState) {
	c.boxes[key] = st
	c.instanceCounts[st.ik]++
	if st.pendingCount > 0 {
		c.pendingSegments[key.Namespace] += st.pendingCount
	}
	if st.templateName != "" {
		if c.byTemplate[st.templateName] == nil {
			c.byTemplate[st.templateName] = make(map[types.NamespacedName]struct{})
		}
		c.byTemplate[st.templateName][key] = struct{}{}
	}
	c.adjustAllocatedLocked(key.Namespace, st.appliedAlloc, +1)
}

func (c *DevBoxStateCollector) removeBoxLocked(key types.NamespacedName, st boxMetricState) {
	if n := c.instanceCounts[st.ik] - 1; n <= 0 {
		delete(c.instanceCounts, st.ik)
	} else {
		c.instanceCounts[st.ik] = n
	}
	if st.pendingCount > 0 {
		if rem := c.pendingSegments[key.Namespace] - st.pendingCount; rem <= 0 {
			delete(c.pendingSegments, key.Namespace)
		} else {
			c.pendingSegments[key.Namespace] = rem
		}
	}
	if st.templateName != "" {
		if deps := c.byTemplate[st.templateName]; deps != nil {
			delete(deps, key)
			if len(deps) == 0 {
				delete(c.byTemplate, st.templateName)
			}
		}
	}
	c.adjustAllocatedLocked(key.Namespace, st.appliedAlloc, -1)
}

func (c *DevBoxStateCollector) adjustAllocatedLocked(ns string, alloc map[corev1.ResourceName]float64, sign int64) {
	for resName, val := range alloc {
		rk := resourceMetricKey{namespace: ns, resource: string(resName)}
		tot := c.allocatedTotals[rk]
		if sign > 0 {
			if tot == nil {
				tot = &resourceMetricTotal{}
				c.allocatedTotals[rk] = tot
			}
			tot.sum += val
			tot.count++
		} else if tot != nil {
			tot.sum -= val
			tot.count--
			if tot.count <= 0 {
				delete(c.allocatedTotals, rk)
			}
		}
	}
}

// OnImagePrewarmAddOrUpdate updates cached rollout node counts for pw.
func (c *DevBoxStateCollector) OnImagePrewarmAddOrUpdate(pw *devpilotv1alpha1.ImagePrewarm) {
	if c == nil || !c.eventDriven || pw == nil {
		return
	}
	c.mu.Lock()
	c.prewarms[pw.Name] = [4]int32{
		pw.Status.DesiredNodes,
		pw.Status.WarmedNodes,
		pw.Status.InProgressNodes,
		pw.Status.FailedNodes,
	}
	c.mu.Unlock()
}

// OnImagePrewarmDelete removes pw from the cached ImagePrewarm gauges.
func (c *DevBoxStateCollector) OnImagePrewarmDelete(name string) {
	if c == nil || !c.eventDriven || name == "" {
		return
	}
	c.mu.Lock()
	delete(c.prewarms, name)
	c.mu.Unlock()
}

// Describe implements prometheus.Collector.
func (c *DevBoxStateCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- devboxInstancesDesc
	ch <- devboxAllocatedResourcesDesc
	ch <- devboxMeteringPendingSegmentsDesc
	ch <- devboxImagePrewarmNodesDesc
}

// Collect implements prometheus.Collector.
func (c *DevBoxStateCollector) Collect(ch chan<- prometheus.Metric) {
	if c == nil {
		return
	}
	if c.eventDriven {
		c.collectFromCache(ch)
		return
	}
	if c.reader == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), metricsCollectTimeout)
	defer cancel()

	c.collectDevBoxes(ctx, ch)
	c.collectImagePrewarms(ctx, ch)
}

func (c *DevBoxStateCollector) collectFromCache(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	instances := make(map[instanceMetricKey]float64, len(c.instanceCounts))
	for k, n := range c.instanceCounts {
		instances[k] = float64(n)
	}
	allocated := make(map[resourceMetricKey]float64, len(c.allocatedTotals))
	for k, tot := range c.allocatedTotals {
		if tot.count > 0 && tot.sum > 0 {
			allocated[k] = tot.sum
		}
	}
	pending := make(map[string]float64, len(c.pendingSegments))
	for ns, n := range c.pendingSegments {
		if n > 0 {
			pending[ns] = float64(n)
		}
	}
	prewarms := make(map[string][4]int32, len(c.prewarms))
	maps.Copy(prewarms, c.prewarms)
	c.mu.RUnlock()

	emitDevBoxGauges(ch, instances, allocated)
	emitPendingSegmentsGauges(ch, pending)
	emitImagePrewarmGauges(ch, prewarms)
}

type instanceMetricKey struct {
	namespace  string
	phase      string
	stopReason string
}

type resourceMetricKey struct {
	namespace string
	resource  string
}

func (c *DevBoxStateCollector) collectDevBoxes(ctx context.Context, ch chan<- prometheus.Metric) {
	var list devpilotv1alpha1.DevBoxList
	if err := c.reader.List(ctx, &list); err != nil {
		logf.Log.WithName("metrics").V(1).Info("Failed to list DevBoxes for Prometheus scrape", "err", err.Error())
		return
	}

	instances := make(map[instanceMetricKey]float64)
	allocated := make(map[resourceMetricKey]float64)
	pending := make(map[string]float64)
	tplCache := map[string]corev1.ResourceList{}

	for i := range list.Items {
		box := &list.Items[i]
		phase := string(box.Status.Phase)
		if phase == "" {
			phase = string(devpilotv1alpha1.PhasePending)
		}
		ik := instanceMetricKey{
			namespace:  box.Namespace,
			phase:      phase,
			stopReason: string(box.Status.StopReason),
		}
		instances[ik]++
		if n := len(box.Status.PendingSegments); n > 0 {
			pending[box.Namespace] += float64(n)
		}

		if box.Status.Phase != devpilotv1alpha1.PhaseRunning && box.Status.Phase != devpilotv1alpha1.PhaseStarting {
			continue
		}
		resList := devBoxAllocatedResources(box)
		if len(resList) == 0 && box.Spec.TemplateRef != nil {
			if tplName := strings.TrimSpace(box.Spec.TemplateRef.Name); tplName != "" {
				cached, seen := tplCache[tplName]
				if !seen {
					tpl := &devpilotv1alpha1.DevBoxTemplate{}
					if err := c.reader.Get(ctx, client.ObjectKey{Name: tplName}, tpl); err == nil && tpl.Spec.Defaults.Resources != nil {
						cached = resourceListFromRequirements(*tpl.Spec.Defaults.Resources)
					}
					tplCache[tplName] = cached
				}
				resList = cached
			}
		}
		for resName, qty := range resList {
			if qty.Sign() <= 0 || !isTrackedAllocatedResource(resName) {
				continue
			}
			rk := resourceMetricKey{
				namespace: box.Namespace,
				resource:  string(resName),
			}
			allocated[rk] += qty.AsApproximateFloat64()
		}
	}

	emitDevBoxGauges(ch, instances, allocated)
	emitPendingSegmentsGauges(ch, pending)
}

func emitPendingSegmentsGauges(ch chan<- prometheus.Metric, pending map[string]float64) {
	if len(pending) == 0 {
		return
	}
	namespaces := make([]string, 0, len(pending))
	for ns := range pending {
		namespaces = append(namespaces, ns)
	}
	slices.Sort(namespaces)
	for _, ns := range namespaces {
		ch <- prometheus.MustNewConstMetric(
			devboxMeteringPendingSegmentsDesc,
			prometheus.GaugeValue,
			pending[ns],
			ns,
		)
	}
}

func emitDevBoxGauges(
	ch chan<- prometheus.Metric,
	instances map[instanceMetricKey]float64,
	allocated map[resourceMetricKey]float64,
) {
	instanceKeys := make([]instanceMetricKey, 0, len(instances))
	for k := range instances {
		instanceKeys = append(instanceKeys, k)
	}
	slices.SortFunc(instanceKeys, func(a, b instanceMetricKey) int {
		if n := cmp.Compare(a.namespace, b.namespace); n != 0 {
			return n
		}
		if n := cmp.Compare(a.phase, b.phase); n != 0 {
			return n
		}
		return cmp.Compare(a.stopReason, b.stopReason)
	})
	for _, k := range instanceKeys {
		ch <- prometheus.MustNewConstMetric(
			devboxInstancesDesc,
			prometheus.GaugeValue,
			instances[k],
			k.namespace,
			k.phase,
			k.stopReason,
		)
	}

	resourceKeys := make([]resourceMetricKey, 0, len(allocated))
	for k := range allocated {
		resourceKeys = append(resourceKeys, k)
	}
	slices.SortFunc(resourceKeys, func(a, b resourceMetricKey) int {
		if n := cmp.Compare(a.namespace, b.namespace); n != 0 {
			return n
		}
		return cmp.Compare(a.resource, b.resource)
	})
	for _, k := range resourceKeys {
		ch <- prometheus.MustNewConstMetric(
			devboxAllocatedResourcesDesc,
			prometheus.GaugeValue,
			allocated[k],
			k.namespace,
			k.resource,
		)
	}
}

func (c *DevBoxStateCollector) collectImagePrewarms(ctx context.Context, ch chan<- prometheus.Metric) {
	var list devpilotv1alpha1.ImagePrewarmList
	if err := c.reader.List(ctx, &list); err != nil {
		logf.Log.WithName("metrics").V(1).Info("Failed to list ImagePrewarms for Prometheus scrape", "err", err.Error())
		return
	}

	prewarms := make(map[string][4]int32, len(list.Items))
	for i := range list.Items {
		pw := &list.Items[i]
		prewarms[pw.Name] = [4]int32{
			pw.Status.DesiredNodes,
			pw.Status.WarmedNodes,
			pw.Status.InProgressNodes,
			pw.Status.FailedNodes,
		}
	}
	emitImagePrewarmGauges(ch, prewarms)
}

func emitImagePrewarmGauges(ch chan<- prometheus.Metric, prewarms map[string][4]int32) {
	names := make([]string, 0, len(prewarms))
	for name := range prewarms {
		names = append(names, name)
	}
	slices.Sort(names)
	stateLabels := [4]string{"desired", "warmed", "in_progress", "failed"}
	for _, name := range names {
		counts := prewarms[name]
		for i, state := range stateLabels {
			ch <- prometheus.MustNewConstMetric(
				devboxImagePrewarmNodesDesc,
				prometheus.GaugeValue,
				float64(counts[i]),
				name,
				state,
			)
		}
	}
}

func extractTrackedAlloc(resList corev1.ResourceList) map[corev1.ResourceName]float64 {
	if len(resList) == 0 {
		return nil
	}
	var out map[corev1.ResourceName]float64
	for resName, qty := range resList {
		if qty.Sign() <= 0 || !isTrackedAllocatedResource(resName) {
			continue
		}
		if out == nil {
			out = make(map[corev1.ResourceName]float64, len(resList))
		}
		out[resName] = qty.AsApproximateFloat64()
	}
	return out
}

func devBoxAllocatedResources(box *devpilotv1alpha1.DevBox) corev1.ResourceList {
	if seg := openUsageSegment(box); seg != nil && len(seg.Resources) > 0 {
		return seg.Resources
	}
	return resourceListFromRequirements(box.Spec.Resources)
}

func resourceListFromRequirements(res corev1.ResourceRequirements) corev1.ResourceList {
	if len(res.Limits) == 0 && len(res.Requests) == 0 {
		return nil
	}
	out := make(corev1.ResourceList, len(res.Limits)+len(res.Requests))
	for k, v := range res.Requests {
		out[k] = v.DeepCopy()
	}
	for k, v := range res.Limits {
		out[k] = v.DeepCopy()
	}
	return out
}

func isTrackedAllocatedResource(name corev1.ResourceName) bool {
	if name == corev1.ResourceCPU || name == corev1.ResourceMemory {
		return true
	}
	s := string(name)
	return strings.Contains(s, "/") && !strings.HasPrefix(s, "hugepages-")
}
