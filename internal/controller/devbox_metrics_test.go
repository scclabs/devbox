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
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testMetricsNSAlpha = "team-alpha"
	testMetricsNSBeta  = "team-beta"
	testMetricsImage   = "registry.example.com/pytorch:25.08"
)

func TestDevBoxMetricsRecordingHelpers(t *testing.T) {
	t.Parallel()

	const testEvent = "test_metric_event"
	before := testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(testEvent))
	RecordLifecycleEvent(testEvent)
	RecordLifecycleEvent("  ")
	after := testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(testEvent))
	if after != before+1 {
		t.Fatalf("devbox_lifecycle_events_total delta = %v, want 1", after-before)
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(devboxStartupDurationSeconds, devboxCommitDurationSeconds, devboxCommitLayerBytes)

	ObserveStartupDuration(string(devpilotv1alpha1.ImageCacheStateCacheHit), 12*time.Second)
	ObserveStartupDuration("", 5*time.Second)
	ObserveStartupDuration(string(devpilotv1alpha1.ImageCacheStateColdPulling), -time.Second)

	ObserveCommitResult("online", "succeeded", 45*time.Second, 2<<30)
	ObserveCommitResult("", "", -time.Second, 0)

	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	found := map[string]bool{}
	for _, mf := range mfs {
		found[mf.GetName()] = true
	}
	for _, name := range []string{
		"devbox_startup_duration_seconds",
		"devbox_commit_duration_seconds",
		"devbox_commit_layer_bytes",
	} {
		if !found[name] {
			t.Errorf("expected metric family %q in registry output", name)
		}
	}
}

func TestDevBoxStateCollector(t *testing.T) {
	t.Parallel()

	sch := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}

	now := metav1.NewTime(time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC))

	runningBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "run-1", Namespace: testMetricsNSAlpha},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testMetricsImage,
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:              apiresource.MustParse("4"),
					corev1.ResourceMemory:           apiresource.MustParse("8Gi"),
					corev1.ResourceEphemeralStorage: apiresource.MustParse("20Gi"),
					GPUResourceName:                 apiresource.MustParse("2"),
				},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
		},
	}

	// Webhook-injected flavor: spec.resources is empty, open usage segment carries actual allocation.
	runningWebhookBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "run-2", Namespace: testMetricsNSAlpha},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testMetricsImage},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			Segments: []devpilotv1alpha1.UsageSegment{
				{
					ID:        1,
					StartTime: now,
					Resources: corev1.ResourceList{
						corev1.ResourceCPU:    apiresource.MustParse("500m"),
						corev1.ResourceMemory: apiresource.MustParse("2Gi"),
						"amd.com/gpu":         apiresource.MustParse("1"),
					},
				},
			},
		},
	}

	startingBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "start-1", Namespace: testMetricsNSBeta},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testMetricsImage,
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    apiresource.MustParse("2"),
					corev1.ResourceMemory: apiresource.MustParse("4Gi"),
				},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseStarting,
		},
	}

	// Stopped DevBox must be counted in devbox_instances, NOT in devbox_allocated_resources.
	stoppedBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "stop-1", Namespace: testMetricsNSAlpha},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testMetricsImage,
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    apiresource.MustParse("16"),
					corev1.ResourceMemory: apiresource.MustParse("64Gi"),
					GPUResourceName:       apiresource.MustParse("8"),
				},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:      devpilotv1alpha1.PhaseStopped,
			StopReason: devpilotv1alpha1.StopReasonIdleTimeout,
		},
	}

	prewarm := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{Name: "pytorch-warm"},
		Spec:       devpilotv1alpha1.ImagePrewarmSpec{Image: testMetricsImage},
		Status: devpilotv1alpha1.ImagePrewarmStatus{
			DesiredNodes:    10,
			WarmedNodes:     7,
			InProgressNodes: 2,
			FailedNodes:     1,
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(runningBox, runningWebhookBox, startingBox, stoppedBox, prewarm).
		Build()

	collector := NewDevBoxStateCollector(c)

	expected := `
# HELP devbox_allocated_resources Total resources allocated to Running and Starting DevBoxes by namespace and resource.
# TYPE devbox_allocated_resources gauge
devbox_allocated_resources{namespace="team-alpha",resource="amd.com/gpu"} 1
devbox_allocated_resources{namespace="team-alpha",resource="cpu"} 4.5
devbox_allocated_resources{namespace="team-alpha",resource="memory"} 10737418240
devbox_allocated_resources{namespace="team-alpha",resource="nvidia.com/gpu"} 2
devbox_allocated_resources{namespace="team-beta",resource="cpu"} 2
devbox_allocated_resources{namespace="team-beta",resource="memory"} 4294967296
# HELP devbox_image_prewarm_nodes Current node counts per ImagePrewarm and rollout state.
# TYPE devbox_image_prewarm_nodes gauge
devbox_image_prewarm_nodes{name="pytorch-warm",state="desired"} 10
devbox_image_prewarm_nodes{name="pytorch-warm",state="failed"} 1
devbox_image_prewarm_nodes{name="pytorch-warm",state="in_progress"} 2
devbox_image_prewarm_nodes{name="pytorch-warm",state="warmed"} 7
# HELP devbox_instances Current number of DevBox instances by namespace, phase, and stop reason.
# TYPE devbox_instances gauge
devbox_instances{namespace="team-alpha",phase="Running",stop_reason=""} 2
devbox_instances{namespace="team-alpha",phase="Stopped",stop_reason="IdleTimeout"} 1
devbox_instances{namespace="team-beta",phase="Starting",stop_reason=""} 1
`
	if err := testutil.CollectAndCompare(collector, strings.NewReader(expected)); err != nil {
		t.Fatalf("CollectAndCompare() mismatch:\n%v", err)
	}

	// Deleting a DevBox must immediately remove its gauge contribution on the next scrape (zero leak).
	if err := c.Delete(t.Context(), startingBox); err != nil {
		t.Fatalf("Delete(startingBox) error = %v", err)
	}
	expectedAfterDelete := `
# HELP devbox_allocated_resources Total resources allocated to Running and Starting DevBoxes by namespace and resource.
# TYPE devbox_allocated_resources gauge
devbox_allocated_resources{namespace="team-alpha",resource="amd.com/gpu"} 1
devbox_allocated_resources{namespace="team-alpha",resource="cpu"} 4.5
devbox_allocated_resources{namespace="team-alpha",resource="memory"} 10737418240
devbox_allocated_resources{namespace="team-alpha",resource="nvidia.com/gpu"} 2
# HELP devbox_image_prewarm_nodes Current node counts per ImagePrewarm and rollout state.
# TYPE devbox_image_prewarm_nodes gauge
devbox_image_prewarm_nodes{name="pytorch-warm",state="desired"} 10
devbox_image_prewarm_nodes{name="pytorch-warm",state="failed"} 1
devbox_image_prewarm_nodes{name="pytorch-warm",state="in_progress"} 2
devbox_image_prewarm_nodes{name="pytorch-warm",state="warmed"} 7
# HELP devbox_instances Current number of DevBox instances by namespace, phase, and stop reason.
# TYPE devbox_instances gauge
devbox_instances{namespace="team-alpha",phase="Running",stop_reason=""} 2
devbox_instances{namespace="team-alpha",phase="Stopped",stop_reason="IdleTimeout"} 1
`
	if err := testutil.CollectAndCompare(collector, strings.NewReader(expectedAfterDelete)); err != nil {
		t.Fatalf("CollectAndCompare() after delete mismatch:\n%v", err)
	}
}

func TestRegisterDevBoxMetricsIdempotent(t *testing.T) {
	sch := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(sch).Build()

	RegisterDevBoxMetrics(nil)
	RegisterDevBoxMetrics(c)
	RegisterDevBoxMetrics(c)
}
