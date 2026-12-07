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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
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

	devboxInstancesDesc = prometheus.NewDesc(
		"devbox_instances",
		"Current number of DevBox instances by namespace, phase, and stop reason.",
		[]string{"namespace", "phase", "stop_reason"},
		nil,
	)

	devboxAllocatedResourcesDesc = prometheus.NewDesc(
		"devbox_allocated_resources",
		"Total resources allocated to Running and Starting DevBoxes by namespace and resource.",
		[]string{"namespace", "resource"},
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
// and cache-backed state collector with controller-runtime's metrics registry.
// Repeated calls are safe and idempotent.
func RegisterDevBoxMetrics(reader client.Reader) {
	staticMetricsOnce.Do(func() {
		registerCollectors(ctrlmetrics.Registry,
			devboxStartupDurationSeconds,
			devboxLifecycleEventsTotal,
			devboxCommitDurationSeconds,
			devboxCommitLayerBytes,
		)
	})
	if reader != nil {
		stateCollectorOnce.Do(func() {
			registerCollectors(ctrlmetrics.Registry, NewDevBoxStateCollector(reader))
		})
	}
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

// DevBoxStateCollector is a leak-free Prometheus Collector that derives live
// DevBox and ImagePrewarm gauges from the controller-runtime informer cache on
// every scrape.
type DevBoxStateCollector struct {
	reader client.Reader
}

// NewDevBoxStateCollector constructs a DevBoxStateCollector backed by reader.
func NewDevBoxStateCollector(reader client.Reader) *DevBoxStateCollector {
	return &DevBoxStateCollector{reader: reader}
}

// Describe implements prometheus.Collector.
func (c *DevBoxStateCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- devboxInstancesDesc
	ch <- devboxAllocatedResourcesDesc
	ch <- devboxImagePrewarmNodesDesc
}

// Collect implements prometheus.Collector.
func (c *DevBoxStateCollector) Collect(ch chan<- prometheus.Metric) {
	if c == nil || c.reader == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), metricsCollectTimeout)
	defer cancel()

	c.collectDevBoxes(ctx, ch)
	c.collectImagePrewarms(ctx, ch)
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

	instances := make(map[instanceMetricKey]float64, len(list.Items))
	allocated := make(map[resourceMetricKey]float64)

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

		if box.Status.Phase != devpilotv1alpha1.PhaseRunning && box.Status.Phase != devpilotv1alpha1.PhaseStarting {
			continue
		}
		for resName, qty := range devBoxAllocatedResources(box) {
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

	items := list.Items
	slices.SortFunc(items, func(a, b devpilotv1alpha1.ImagePrewarm) int {
		return cmp.Compare(a.Name, b.Name)
	})
	for i := range items {
		pw := &items[i]
		states := [4]struct {
			name  string
			value float64
		}{
			{"desired", float64(pw.Status.DesiredNodes)},
			{"warmed", float64(pw.Status.WarmedNodes)},
			{"in_progress", float64(pw.Status.InProgressNodes)},
			{"failed", float64(pw.Status.FailedNodes)},
		}
		for _, st := range states {
			ch <- prometheus.MustNewConstMetric(
				devboxImagePrewarmNodesDesc,
				prometheus.GaugeValue,
				st.value,
				pw.Name,
				st.name,
			)
		}
	}
}

func devBoxAllocatedResources(box *devpilotv1alpha1.DevBox) corev1.ResourceList {
	if seg := openUsageSegment(box); seg != nil && len(seg.Resources) > 0 {
		return seg.Resources
	}
	if len(box.Spec.Resources.Limits) == 0 && len(box.Spec.Resources.Requests) == 0 {
		return nil
	}
	out := make(corev1.ResourceList, len(box.Spec.Resources.Limits)+len(box.Spec.Resources.Requests))
	for k, v := range box.Spec.Resources.Requests {
		out[k] = v.DeepCopy()
	}
	for k, v := range box.Spec.Resources.Limits {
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
