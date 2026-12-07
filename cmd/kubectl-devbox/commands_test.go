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

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testNS                  = "ml-team"
	testBoxName             = "pytorch"
	testAlphaBox            = "alpha"
	testBetaBox             = "beta"
	testDemoBox             = "demo"
	testBox1                = "box1"
	testSrcBox              = "src-box"
	testMyBox               = "mybox"
	testDevToken            = "dev"
	testGWHost              = "gw.example.com"
	testInstanceType        = "gpu.a100.1x"
	testPyTorchImage        = "nvcr.io/nvidia/pytorch:25.08-py3"
	testPyTorchRepoAt       = "nvcr.io/nvidia/pytorch@"
	testUbuntuImage         = "ubuntu:24.04"
	testStorageClass        = "block-nvme"
	testNodeName            = "gpu-node-01"
	testSubcmdList          = "list"
	testSubcmdStart         = "start"
	testSubcmdResetRootDisk = "reset-rootdisk"
	testSubcmdClone         = "clone"
	testSubcmdHelp          = "help"
	testSubcmdVersion       = "version"
	testFlagHelp            = "--help"
	testFlagWait            = "--wait"
	testFlagTimeout         = "--timeout"
	testFlagTTL             = "--ttl"
	testFlagSnapshot        = "--snapshot"
	testFlagConsistency     = "--consistency"
	testFlagRepo            = "--repo"
	testFlagTag             = "--tag"
	testConsistencyFreeze   = "Freeze"
	testConsistencySync     = "Sync"
	testFieldSpec           = "spec"
	testSnap1               = "snap-1"
	testSnapCustom          = "snap-custom"
	testCommitImageV1       = "ghcr.io/org/app:v1"
	testForwardSpec         = "8080:127.0.0.1:8080"
	testNvidiaSMI           = "nvidia-smi"
	testBeginMarker         = "# BEGIN DEVBOX ml-team/pytorch"
	testNSFlag              = "--namespace=" + testNS
	testAddrFlag            = "--address=" + loopbackAddr
	testLabelRootDisk       = "Root Disk:"
	testLabelDockerDisk     = "Docker Disk:"
)

var testCreated = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

type recordedCall struct {
	name string
	args []string
}

type fakeBGProcess struct {
	mu      sync.Mutex
	stopped bool
	done    chan struct{}
}

func newFakeBGProcess() *fakeBGProcess {
	return &fakeBGProcess{done: make(chan struct{})}
}

func (p *fakeBGProcess) Wait() error {
	<-p.done
	return nil
}

func (p *fakeBGProcess) Stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.stopped {
		p.stopped = true
		close(p.done)
	}
	return nil
}

func (p *fakeBGProcess) wasStopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped
}

type fakeRunner struct {
	mu          sync.Mutex
	interactive []recordedCall
	background  []recordedCall
	bgProcs     []*fakeBGProcess
	interErr    error
	bgErr       error
}

func (r *fakeRunner) RunInteractive(
	_ context.Context, name string, args []string, _ io.Reader, _, _ io.Writer,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.interactive = append(r.interactive, recordedCall{name: name, args: slices.Clone(args)})
	return r.interErr
}

func (r *fakeRunner) StartBackground(
	_ context.Context, name string, args []string, _ io.Writer,
) (backgroundProcess, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.background = append(r.background, recordedCall{name: name, args: slices.Clone(args)})
	if r.bgErr != nil {
		return nil, r.bgErr
	}
	proc := newFakeBGProcess()
	r.bgProcs = append(r.bgProcs, proc)
	return proc, nil
}

// recordingCreateClient wraps a controller-runtime Client to capture raw
// objects passed to Create (for asserting unstructured fields cleanly).
type recordingCreateClient struct {
	ctrlclient.Client
	mu      sync.Mutex
	created []ctrlclient.Object
}

func (c *recordingCreateClient) Create(
	ctx context.Context, obj ctrlclient.Object, opts ...ctrlclient.CreateOption,
) error {
	c.mu.Lock()
	c.created = append(c.created, obj.DeepCopyObject().(ctrlclient.Object))
	c.mu.Unlock()
	return c.Client.Create(ctx, obj, opts...)
}

type testHarness struct {
	app    *app
	cl     ctrlclient.Client
	runner *fakeRunner
	stdout *bytes.Buffer
	stderr *bytes.Buffer
}

func newTestHarness(t *testing.T, objs ...ctrlclient.Object) *testHarness {
	t.Helper()
	sch := newScheme()
	cloned := make([]ctrlclient.Object, len(objs))
	for i, obj := range objs {
		cloned[i] = obj.DeepCopyObject().(ctrlclient.Object)
	}
	cl := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(cloned...).
		WithStatusSubresource(
			&devpilotv1alpha1.DevBox{},
			&devpilotv1alpha1.DevBoxOperation{},
			&devpilotv1alpha1.DevBoxCommit{},
		).
		Build()
	return newTestHarnessWithClient(t, cl)
}

func newTestHarnessWithClient(t *testing.T, cl ctrlclient.Client) *testHarness {
	t.Helper()
	fixedNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	runner := &fakeRunner{}
	tmpHome := t.TempDir()

	a := &app{
		stdin:  strings.NewReader(""),
		stdout: stdout,
		stderr: stderr,
		clientFactory: func(opts globalOptions) (ctrlclient.Client, string, error) {
			ns := opts.namespace
			if ns == "" {
				ns = testNS
			}
			return cl, ns, nil
		},
		execRunner: runner,
		waitTCP: func(_ context.Context, _ string, _ <-chan struct{}, _ func() error) error {
			return nil
		},
		pickPort:     func() (int, error) { return 34567, nil },
		userHomeDir:  func() (string, error) { return tmpHome, nil },
		now:          func() time.Time { return fixedNow },
		pollInterval: 5 * time.Millisecond,
	}
	return &testHarness{
		app:    a,
		cl:     cl,
		runner: runner,
		stdout: stdout,
		stderr: stderr,
	}
}

func sampleRunningDevBox(ns, name string) *devpilotv1alpha1.DevBox {
	shm := int32(60)
	sticky := true
	return &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         ns,
			CreationTimestamp: metav1.NewTime(testCreated),
			Labels: map[string]string{
				"team":                             "ml",
				devpilotv1alpha1.LabelInstanceType: testInstanceType,
			},
			Annotations: map[string]string{
				devpilotv1alpha1.LabelInstanceType: testInstanceType,
			},
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DisplayName:    "PyTorch Trainer",
			DesiredState:   devpilotv1alpha1.DesiredStateRunning,
			Image:          testPyTorchImage,
			Command:        []string{"sleep", "infinity"},
			Env:            []corev1.EnvVar{{Name: "HF_HOME", Value: "/workspace/hf"}},
			ShmSizePercent: &shm,
			Zone:           "az-1",
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("8"),
					corev1.ResourceMemory: resource.MustParse("32Gi"),
				},
			},
			RootDisk: devpilotv1alpha1.RootDiskSpec{
				Size:             resource.MustParse("100Gi"),
				StorageClassName: testStorageClass,
			},
			Access: devpilotv1alpha1.DevBoxAccess{
				SSH: &devpilotv1alpha1.SSHAccess{
					AuthorizedKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest user@laptop"},
				},
				Ports: []devpilotv1alpha1.DevBoxPort{
					{Name: "tensorboard", Port: 6006, Protocol: "HTTP"},
				},
			},
			Docker: &devpilotv1alpha1.DockerSpec{
				Enabled: true,
				DataDisk: &devpilotv1alpha1.DockerDiskSpec{
					Size: resource.MustParse("50Gi"),
				},
			},
			NodeSelector: map[string]string{"gpu": "a100"},
			Scheduling:   devpilotv1alpha1.DevBoxScheduling{StickyNodeAffinity: &sticky},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:                devpilotv1alpha1.PhaseRunning,
			ActiveImage:          testPyTorchImage,
			ActiveImageDigest:    "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			ImageCacheState:      devpilotv1alpha1.ImageCacheStateCacheHit,
			ImageSizeBytes:       4 * 1024 * 1024 * 1024,
			RootDiskPVC:          name + "-rootdisk",
			RootDisk:             &devpilotv1alpha1.RootDiskStatus{StorageClassName: testStorageClass},
			DockerDiskPVC:        name + "-docker",
			DockerDisk:           &devpilotv1alpha1.RootDiskStatus{StorageClassName: testStorageClass},
			PodName:              name + "-pod-0",
			NodeName:             testNodeName,
			ServiceName:          name,
			ArchivedUsageSeconds: 1800,
			TotalUsageSeconds:    5400,
			Endpoints: &devpilotv1alpha1.DevBoxEndpoints{
				SSH: "ssh://" + name + "-" + ns + "-a1b2c3d4@gw.example.com:2222",
				Ports: map[string]string{
					"tensorboard": "https://tensorboard-" + name + ".dev.example.com/",
				},
			},
			Segments: []devpilotv1alpha1.UsageSegment{
				{
					ID:        1,
					NodeName:  testNodeName,
					StartTime: metav1.NewTime(testCreated),
				},
			},
			Conditions: []metav1.Condition{
				{
					Type:               devpilotv1alpha1.ConditionReady,
					Status:             metav1.ConditionTrue,
					Reason:             "PodReady",
					Message:            "The devbox is running on gpu-node-01",
					LastTransitionTime: metav1.NewTime(testCreated),
				},
			},
		},
	}
}

func TestCmdListAndLS(t *testing.T) {
	t.Parallel()

	boxA := sampleRunningDevBox(testNS, testAlphaBox)
	boxB := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              testBetaBox,
			Namespace:         testNS,
			CreationTimestamp: metav1.NewTime(testCreated.Add(time.Hour)),
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			Image:        testUbuntuImage,
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:      devpilotv1alpha1.PhaseStopped,
			StopReason: devpilotv1alpha1.StopReasonIdleTimeout,
		},
	}
	boxOther := sampleRunningDevBox("other-ns", "gamma")

	t.Run("namespace table via ls alias", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t, boxB, boxA, boxOther)
		code := h.app.run(context.Background(), []string{"ls"})
		if code != 0 {
			t.Fatalf("ls exit=%d stderr=%s", code, h.stderr.String())
		}
		out := h.stdout.String()
		for _, want := range []string{
			"NAME", "PHASE", "READY", "STOP_REASON", "NODE", "SSH", "AGE",
			testAlphaBox, "Running", "True", testNodeName, "2h",
			testBetaBox, "Stopped", "IdleTimeout", "1h",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("ls output missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "gamma") {
			t.Errorf("namespace-scoped ls leaked other namespace:\n%s", out)
		}
		if strings.Index(out, testAlphaBox) > strings.Index(out, testBetaBox) {
			t.Errorf("expected sorted order alpha before beta:\n%s", out)
		}
	})

	t.Run("all namespaces and label selector", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t, boxA, boxB, boxOther)
		code := h.app.run(context.Background(), []string{testSubcmdList, "-A", "-l", "team=ml"})
		if code != 0 {
			t.Fatalf("list -A exit=%d stderr=%s", code, h.stderr.String())
		}
		out := h.stdout.String()
		if !strings.Contains(out, "NAMESPACE") ||
			!strings.Contains(out, testAlphaBox) ||
			!strings.Contains(out, "gamma") {
			t.Errorf("unexpected -A output:\n%s", out)
		}
		if strings.Contains(out, testBetaBox) {
			t.Errorf("label selector failed to exclude beta:\n%s", out)
		}
	})

	t.Run("json and yaml output", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t, boxA)
		if code := h.app.run(context.Background(), []string{testSubcmdList, "-o", outputJSON}); code != 0 {
			t.Fatalf("list -o json exit=%d stderr=%s", code, h.stderr.String())
		}
		var parsed devpilotv1alpha1.DevBoxList
		if err := json.Unmarshal(h.stdout.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid json output: %v\n%s", err, h.stdout.String())
		}
		if len(parsed.Items) != 1 || parsed.Items[0].Name != testAlphaBox {
			t.Errorf("unexpected json items: %+v", parsed.Items)
		}

		h.stdout.Reset()
		if code := h.app.run(context.Background(), []string{testSubcmdList, "-o", outputYAML}); code != 0 {
			t.Fatalf("list -o yaml exit=%d stderr=%s", code, h.stderr.String())
		}
		if !strings.Contains(h.stdout.String(), "kind: DevBoxList") ||
			!strings.Contains(h.stdout.String(), "name: alpha") {
			t.Errorf("unexpected yaml output:\n%s", h.stdout.String())
		}
	})
}

func TestCmdStatus(t *testing.T) {
	t.Parallel()

	box := sampleRunningDevBox(testNS, testBoxName)
	box.Status.StartingStep = devpilotv1alpha1.StartingStepStartingContainers
	box.Status.Message = "Ready for training"
	h := newTestHarness(t, box)

	code := h.app.run(context.Background(), []string{subcmdStatus, testBoxName})
	if code != 0 {
		t.Fatalf("status exit=%d stderr=%s", code, h.stderr.String())
	}
	out := h.stdout.String()
	for _, want := range []string{
		"Name:", testBoxName,
		"Phase:", "Running",
		"Starting Step:", "StartingContainers",
		"Active Digest:", "sha256:0123456789abcdef",
		testLabelRootDisk, "pvc=pytorch-rootdisk", "storageClass=block-nvme",
		testLabelDockerDisk, "pvc=pytorch-docker",
		"Metering Total:", "1h30m0s", "archived=30m0s",
		"Endpoints:", "ssh://pytorch-ml-team-a1b2c3d4@gw.example.com:2222",
		"Port tensorboard:", "https://tensorboard-pytorch.dev.example.com/",
		"Conditions:", "PodReady", "Ready for training",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output missing %q:\n%s", want, out)
		}
	}
}

func TestCmdStatusTemplateAndDiagnostics(t *testing.T) {
	t.Parallel()

	t.Run("templateRef with PVCs shows Template, PVC capacity, and Diagnostics", func(t *testing.T) {
		t.Parallel()

		lastOOM := time.Date(2026, 12, 7, 11, 50, 0, 0, time.UTC)
		sampledAt := time.Date(2026, 12, 7, 11, 59, 0, 0, time.UTC)
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "tpl-box",
				Namespace:         testNS,
				CreationTimestamp: metav1.NewTime(testCreated),
			},
			Spec: devpilotv1alpha1.DevBoxSpec{
				TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: "gpu-small"},
			},
			Status: devpilotv1alpha1.DevBoxStatus{
				Phase:         devpilotv1alpha1.PhaseRunning,
				ActiveImage:   testPyTorchImage,
				RootDiskPVC:   "tpl-box-rootdisk",
				RootDisk:      &devpilotv1alpha1.RootDiskStatus{StorageClassName: testStorageClass},
				DockerDiskPVC: "tpl-box-docker",
				DockerDisk:    &devpilotv1alpha1.RootDiskStatus{StorageClassName: testStorageClass},
				Diagnostics: &devpilotv1alpha1.DevBoxDiagnostics{
					RootDiskPercent:    64,
					RootDiskUsedBytes:  3 * 1024 * 1024 * 1024,
					RootDiskTotalBytes: 5 * 1024 * 1024 * 1024,
					OOMKills:           2,
					LastOOMAt:          new(metav1.NewTime(lastOOM)),
					GPUActive:          true,
					SampledAt:          new(metav1.NewTime(sampledAt)),
				},
			},
		}
		rootPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "tpl-box-rootdisk", Namespace: testNS},
			Spec: corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("5Gi"),
					},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{
				Capacity: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("5Gi"),
				},
			},
		}
		dockerPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "tpl-box-docker", Namespace: testNS},
			Spec: corev1.PersistentVolumeClaimSpec{
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("10Gi"),
					},
				},
			},
		}

		h := newTestHarness(t, box, rootPVC, dockerPVC)
		if code := h.app.run(context.Background(), []string{subcmdStatus, "tpl-box"}); code != 0 {
			t.Fatalf("status(tpl-box) exit=%d stderr=%s", code, h.stderr.String())
		}
		out := h.stdout.String()
		for _, want := range []string{
			"Template:", "gpu-small",
			testLabelRootDisk, "pvc=tpl-box-rootdisk", "size=5Gi", "storageClass=block-nvme",
			testLabelDockerDisk, "pvc=tpl-box-docker", "size=10Gi",
			"Diagnostics:", "disk=64% (3.00GiB/5.00GiB)", "oomKills=2", "gpuActive=true",
			"lastOOM=2026-12-07T11:50:00Z", "sampledAt=2026-12-07T11:59:00Z",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("status(tpl-box) output missing %q:\n%s", want, out)
			}
		}
		for _, forbidden := range []string{"size=100Gi", "size=50Gi"} {
			if strings.Contains(out, forbidden) {
				t.Errorf("status output must not fall back to %q:\n%s", forbidden, out)
			}
		}
	})

	t.Run("templateRef without accessible PVC omits default disk size", func(t *testing.T) {
		t.Parallel()

		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "tpl-pending",
				Namespace:         testNS,
				CreationTimestamp: metav1.NewTime(testCreated),
			},
			Spec: devpilotv1alpha1.DevBoxSpec{
				TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: "cpu-mini"},
			},
			Status: devpilotv1alpha1.DevBoxStatus{
				Phase:         devpilotv1alpha1.PhasePending,
				RootDiskPVC:   "tpl-pending-rootdisk",
				DockerDiskPVC: "tpl-pending-docker",
				Diagnostics: &devpilotv1alpha1.DevBoxDiagnostics{
					RootDiskPercent: 12,
					OOMKills:        0,
					GPUActive:       false,
				},
			},
		}

		h := newTestHarness(t, box)
		if code := h.app.run(context.Background(), []string{subcmdStatus, "tpl-pending"}); code != 0 {
			t.Fatalf("status(tpl-pending) exit=%d stderr=%s", code, h.stderr.String())
		}
		out := h.stdout.String()
		for _, want := range []string{
			"Template:", "cpu-mini",
			testLabelRootDisk, "pvc=tpl-pending-rootdisk",
			testLabelDockerDisk, "pvc=tpl-pending-docker",
			"Diagnostics:", "disk=12%", "oomKills=0", "gpuActive=false",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("status(tpl-pending) output missing %q:\n%s", want, out)
			}
		}
		for _, forbidden := range []string{"size=100Gi", "size=50Gi", "size="} {
			if strings.Contains(out, forbidden) {
				t.Errorf("status output must omit disk size (%q) when template PVC is absent:\n%s",
					forbidden, out)
			}
		}
	})
}

func TestCmdStartStopAndWait(t *testing.T) {
	t.Parallel()

	box := sampleRunningDevBox(testNS, testDemoBox)
	box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
	box.Status.Phase = devpilotv1alpha1.PhaseStopped

	t.Run("start patches desiredState and waits for Running", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t, box.DeepCopy())
		key := types.NamespacedName{Namespace: testNS, Name: testDemoBox}

		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(15 * time.Millisecond)
			cur := &devpilotv1alpha1.DevBox{}
			if err := h.cl.Get(context.Background(), key, cur); err == nil {
				cur.Status.Phase = devpilotv1alpha1.PhaseRunning
				_ = h.cl.Status().Update(context.Background(), cur)
			}
		}()

		code := h.app.run(context.Background(), []string{
			testSubcmdStart, testDemoBox, testFlagWait, testFlagTimeout, "2s",
		})
		<-done
		if code != 0 {
			t.Fatalf("start --wait exit=%d stderr=%s", code, h.stderr.String())
		}
		got := &devpilotv1alpha1.DevBox{}
		if err := h.cl.Get(context.Background(), key, got); err != nil {
			t.Fatalf("get devbox: %v", err)
		}
		if got.Spec.DesiredState != devpilotv1alpha1.DesiredStateRunning {
			t.Errorf("desiredState = %q, want Running", got.Spec.DesiredState)
		}
		// Ensure merge patch preserved existing spec fields.
		if got.Spec.Image != box.Spec.Image {
			t.Errorf("spec.image clobbered: %q", got.Spec.Image)
		}
	})

	t.Run("stop patches desiredState to Stopped", func(t *testing.T) {
		t.Parallel()
		running := sampleRunningDevBox(testNS, testDemoBox)
		h := newTestHarness(t, running)
		if code := h.app.run(context.Background(), []string{"stop", testDemoBox}); code != 0 {
			t.Fatalf("stop exit=%d stderr=%s", code, h.stderr.String())
		}
		got := &devpilotv1alpha1.DevBox{}
		key := types.NamespacedName{Namespace: testNS, Name: testDemoBox}
		if err := h.cl.Get(context.Background(), key, got); err != nil {
			t.Fatalf("get devbox: %v", err)
		}
		if got.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped {
			t.Errorf("desiredState = %q, want Stopped", got.Spec.DesiredState)
		}
	})

	t.Run("start --wait surfaces Failed phase error", func(t *testing.T) {
		t.Parallel()
		failedBox := box.DeepCopy()
		failedBox.Status.Phase = devpilotv1alpha1.PhaseFailed
		failedBox.Status.Message = "image pull failed"
		h := newTestHarness(t, failedBox)

		code := h.app.run(context.Background(), []string{
			testSubcmdStart, testDemoBox, testFlagWait, testFlagTimeout, "1s",
		})
		if code == 0 {
			t.Fatalf("expected non-zero exit on Failed phase")
		}
		if !strings.Contains(h.stderr.String(), "image pull failed") {
			t.Errorf("expected failure message in stderr, got: %s", h.stderr.String())
		}
	})
}

func TestCmdOperations(t *testing.T) {
	t.Parallel()

	t.Run("restart and rebase and restore create expected DevBoxOperation", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)

		if code := h.app.run(context.Background(), []string{
			subcmdRestart, testBox1, testFlagTTL, "600",
		}); code != 0 {
			t.Fatalf("restart exit=%d stderr=%s", code, h.stderr.String())
		}
		if code := h.app.run(context.Background(), []string{
			subcmdRebase, testBox1, "--image", "repo/img:v2",
		}); code != 0 {
			t.Fatalf("rebase exit=%d stderr=%s", code, h.stderr.String())
		}
		if code := h.app.run(context.Background(), []string{
			subcmdRestore, testBox1, testFlagSnapshot, testSnap1,
		}); code != 0 {
			t.Fatalf("restore exit=%d stderr=%s", code, h.stderr.String())
		}

		ops := &devpilotv1alpha1.DevBoxOperationList{}
		if err := h.cl.List(context.Background(), ops, ctrlclient.InNamespace(testNS)); err != nil {
			t.Fatalf("list operations: %v", err)
		}
		if len(ops.Items) != 3 {
			t.Fatalf("got %d operations, want 3", len(ops.Items))
		}
		byType := make(map[devpilotv1alpha1.OperationType]devpilotv1alpha1.DevBoxOperation, len(ops.Items))
		for i := range ops.Items {
			byType[ops.Items[i].Spec.Type] = ops.Items[i]
		}
		restartOp := byType[devpilotv1alpha1.OperationTypeRestart]
		if restartOp.Spec.DevBoxName != testBox1 ||
			restartOp.Spec.TTLSecondsAfterFinished == nil ||
			*restartOp.Spec.TTLSecondsAfterFinished != 600 {
			t.Errorf("unexpected restart op: %+v", restartOp.Spec)
		}
		rebaseOp := byType[devpilotv1alpha1.OperationTypeRebase]
		if rebaseOp.Spec.TargetImage != "repo/img:v2" {
			t.Errorf("unexpected rebase op: %+v", rebaseOp.Spec)
		}
		restoreOp := byType[devpilotv1alpha1.OperationTypeRestoreRootDisk]
		if restoreOp.Spec.SnapshotName != testSnap1 {
			t.Errorf("unexpected restore op: %+v", restoreOp.Spec)
		}
	})

	t.Run("restart --wait tracks typed operation completion", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)

		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 50 {
				time.Sleep(5 * time.Millisecond)
				list := &devpilotv1alpha1.DevBoxOperationList{}
				if err := h.cl.List(context.Background(), list, ctrlclient.InNamespace(testNS)); err == nil &&
					len(list.Items) == 1 {
					op := list.Items[0].DeepCopy()
					op.Status.Phase = devpilotv1alpha1.OperationPhaseSucceeded
					op.Status.Message = "Restarted pod of devbox box1"
					_ = h.cl.Status().Update(context.Background(), op)
					return
				}
			}
		}()

		code := h.app.run(context.Background(), []string{
			subcmdRestart, testBox1, testFlagWait, testFlagTimeout, "2s",
		})
		<-done
		if code != 0 {
			t.Fatalf("restart --wait exit=%d stderr=%s", code, h.stderr.String())
		}
		if !strings.Contains(h.stdout.String(), "Restarted pod of devbox box1") {
			t.Errorf("expected completion message in stdout, got: %s", h.stdout.String())
		}
	})

	t.Run("reset-rootdisk requires confirmation or --yes", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		h.app.stdin = strings.NewReader("no\n")
		if code := h.app.run(context.Background(), []string{testSubcmdResetRootDisk, testBox1}); code == 0 {
			t.Fatalf("expected abort when confirmation denied")
		}
		ops := &devpilotv1alpha1.DevBoxOperationList{}
		if err := h.cl.List(context.Background(), ops); err != nil {
			t.Fatalf("list ops: %v", err)
		}
		if len(ops.Items) != 0 {
			t.Fatalf("expected 0 ops after abort, got %d", len(ops.Items))
		}

		if code := h.app.run(context.Background(), []string{testSubcmdResetRootDisk, testBox1, "--yes"}); code != 0 {
			t.Fatalf("reset-rootdisk --yes exit=%d stderr=%s", code, h.stderr.String())
		}
		if err := h.cl.List(context.Background(), ops); err != nil {
			t.Fatalf("list ops: %v", err)
		}
		if len(ops.Items) != 1 || ops.Items[0].Spec.Type != devpilotv1alpha1.OperationTypeResetRootDisk {
			t.Errorf("unexpected reset op: %+v", ops.Items)
		}
	})

	t.Run("restore missing --snapshot fails with usage error", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		if code := h.app.run(context.Background(), []string{subcmdRestore, testBox1}); code != 2 {
			t.Fatalf("expected exit 2, got %d", code)
		}
	})
}

func TestCmdSnapshotOperation(t *testing.T) {
	t.Parallel()

	t.Run("snapshot unstructured object construction and wait", func(t *testing.T) {
		t.Parallel()
		// Build a scheme without DevBoxOperation so fake client retains v0.9.0
		// unstructured fields (spec.consistency and status.snapshotName) verbatim.
		sch := runtime.NewScheme()
		if err := clientgoscheme.AddToScheme(sch); err != nil {
			t.Fatal(err)
		}
		baseFake := fake.NewClientBuilder().WithScheme(sch).Build()
		rec := &recordingCreateClient{Client: baseFake}
		h := newTestHarnessWithClient(t, rec)

		// Concurrently advance the created unstructured snapshot op to Succeeded.
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 50 {
				time.Sleep(5 * time.Millisecond)
				rec.mu.Lock()
				var createdName string
				if len(rec.created) > 0 {
					createdName = rec.created[0].GetName()
				}
				rec.mu.Unlock()
				if createdName == "" {
					continue
				}
				cur := &unstructured.Unstructured{}
				cur.SetGroupVersionKind(devpilotv1alpha1.GroupVersion.WithKind(kindDevBoxOperation))
				key := types.NamespacedName{Namespace: testNS, Name: createdName}
				if err := baseFake.Get(context.Background(), key, cur); err == nil {
					_ = unstructured.SetNestedMap(cur.Object, map[string]any{
						"phase":        opPhaseSucceeded,
						"snapshotName": testSnapCustom,
					}, fieldStatus)
					_ = baseFake.Update(context.Background(), cur)
					return
				}
			}
		}()

		code := h.app.run(context.Background(), []string{
			subcmdSnapshot, testBox1, "--name", testSnapCustom,
			testFlagConsistency, testConsistencyFreeze, testFlagTTL, "300",
			testFlagWait, testFlagTimeout, "2s",
		})
		<-done
		if code != 0 {
			t.Fatalf("snapshot --wait exit=%d stderr=%s", code, h.stderr.String())
		}
		if !strings.Contains(h.stdout.String(), "snapshot: snap-custom") {
			t.Errorf("expected snapshot name in stdout, got: %s", h.stdout.String())
		}

		rec.mu.Lock()
		defer rec.mu.Unlock()
		if len(rec.created) != 1 {
			t.Fatalf("expected 1 created object, got %d", len(rec.created))
		}
		u, ok := rec.created[0].(*unstructured.Unstructured)
		if !ok {
			t.Fatalf("expected *unstructured.Unstructured, got %T", rec.created[0])
		}
		gotType, _, _ := unstructured.NestedString(u.Object, testFieldSpec, "type")
		gotConsistency, _, _ := unstructured.NestedString(u.Object, testFieldSpec, flagConsistency)
		gotSnap, _, _ := unstructured.NestedString(u.Object, testFieldSpec, fieldSnapshotName)
		gotTTL, _, _ := unstructured.NestedInt64(u.Object, testFieldSpec, "ttlSecondsAfterFinished")
		if gotType != operationTypeSnapshot ||
			gotConsistency != testConsistencyFreeze ||
			gotSnap != testSnapCustom ||
			gotTTL != 300 {
			t.Errorf("unexpected snapshot spec: %#v", u.Object[testFieldSpec])
		}
	})

	t.Run("snapshot compiles and creates against full typed scheme", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		code := h.app.run(context.Background(), []string{
			subcmdSnapshot, testBox1, testFlagConsistency, testConsistencySync,
		})
		if code != 0 {
			t.Fatalf("snapshot against full scheme exit=%d stderr=%s", code, h.stderr.String())
		}
	})
}

func TestPinImageDigestAndClone(t *testing.T) {
	t.Parallel()

	digest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cases := []struct {
		name   string
		base   string
		digest string
		want   string
	}{
		{
			name:   "tagged image gets digest pinned",
			base:   testPyTorchImage,
			digest: digest,
			want:   testPyTorchRepoAt + digest,
		},
		{
			name:   "registry port preserved while stripping tag",
			base:   "localhost:5000/team/pytorch:v1",
			digest: digest,
			want:   "localhost:5000/team/pytorch@" + digest,
		},
		{
			name:   "registry port without tag preserved",
			base:   "localhost:5000/team/pytorch",
			digest: digest,
			want:   "localhost:5000/team/pytorch@" + digest,
		},
		{
			name:   "full repo@digest passed through verbatim",
			base:   testPyTorchImage,
			digest: testPyTorchRepoAt + digest,
			want:   testPyTorchRepoAt + digest,
		},
		{
			name:   "empty digest keeps base image",
			base:   testUbuntuImage,
			digest: "",
			want:   testUbuntuImage,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := pinImageDigest(tc.base, tc.digest); got != tc.want {
				t.Errorf("pinImageDigest(%q, %q) = %q, want %q", tc.base, tc.digest, got, tc.want)
			}
		})
	}

	t.Run("clone inherits spec and pins activeImageDigest", func(t *testing.T) {
		t.Parallel()
		src := sampleRunningDevBox(testNS, testSrcBox)
		src.Spec.RootDisk.StorageClassName = "" // verify backfill from status.rootDisk
		h := newTestHarness(t, src)

		code := h.app.run(context.Background(), []string{
			testSubcmdClone, testSrcBox, "dst-box", testFlagSnapshot, "snap-golden",
		})
		if code != 0 {
			t.Fatalf("clone exit=%d stderr=%s", code, h.stderr.String())
		}

		dst := &devpilotv1alpha1.DevBox{}
		dstKey := types.NamespacedName{Namespace: testNS, Name: "dst-box"}
		if err := h.cl.Get(context.Background(), dstKey, dst); err != nil {
			t.Fatalf("get cloned devbox: %v", err)
		}
		wantImage := testPyTorchRepoAt + src.Status.ActiveImageDigest
		if dst.Spec.Image != wantImage {
			t.Errorf("cloned image = %q, want %q", dst.Spec.Image, wantImage)
		}
		if dst.Spec.RootDisk.FromSnapshot != "snap-golden" {
			t.Errorf("fromSnapshot = %q, want snap-golden", dst.Spec.RootDisk.FromSnapshot)
		}
		if dst.Spec.RootDisk.StorageClassName != testStorageClass {
			t.Errorf("storageClassName = %q, want block-nvme", dst.Spec.RootDisk.StorageClassName)
		}
		if dst.Spec.DisplayName != "" {
			t.Errorf("displayName should be cleared on clone, got %q", dst.Spec.DisplayName)
		}
		if dst.Labels[devpilotv1alpha1.LabelInstanceType] != testInstanceType {
			t.Errorf("instance-type label not propagated: %+v", dst.Labels)
		}
		if len(dst.Spec.Env) != 1 || dst.Spec.Env[0].Name != "HF_HOME" {
			t.Errorf("env not inherited: %+v", dst.Spec.Env)
		}
	})

	t.Run("clone with explicit --image overrides digest pin", func(t *testing.T) {
		t.Parallel()
		src := sampleRunningDevBox(testNS, testSrcBox)
		h := newTestHarness(t, src)

		code := h.app.run(context.Background(), []string{
			testSubcmdClone, testSrcBox, "dst-custom", testFlagSnapshot, testSnap1,
			"--image", "custom/img:v9", "--stopped",
		})
		if code != 0 {
			t.Fatalf("clone exit=%d stderr=%s", code, h.stderr.String())
		}
		dst := &devpilotv1alpha1.DevBox{}
		dstKey := types.NamespacedName{Namespace: testNS, Name: "dst-custom"}
		if err := h.cl.Get(context.Background(), dstKey, dst); err != nil {
			t.Fatalf("get cloned devbox: %v", err)
		}
		if dst.Spec.Image != "custom/img:v9" {
			t.Errorf("image = %q, want custom/img:v9", dst.Spec.Image)
		}
		if dst.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped {
			t.Errorf("desiredState = %q, want Stopped", dst.Spec.DesiredState)
		}
	})
}

func TestCmdCommitAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("validation rejects rebase with Freeze and tagged repo", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		if code := h.app.run(context.Background(), []string{
			subcmdCommit, testBox1, testFlagRepo, "ghcr.io/org/app", testFlagTag, "v1",
			testFlagConsistency, testConsistencyFreeze, "--rebase",
		}); code != 2 {
			t.Fatalf("expected usage exit 2 for --rebase + Freeze, got %d", code)
		}
		if code := h.app.run(context.Background(), []string{
			subcmdCommit, testBox1, testFlagRepo, testCommitImageV1, testFlagTag, "v1",
		}); code != 2 {
			t.Fatalf("expected usage exit 2 for tagged --repo, got %d", code)
		}
	})

	t.Run("commit --wait prints digest and pushed images", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)

		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 50 {
				time.Sleep(5 * time.Millisecond)
				list := &devpilotv1alpha1.DevBoxCommitList{}
				if err := h.cl.List(context.Background(), list, ctrlclient.InNamespace(testNS)); err == nil &&
					len(list.Items) == 1 {
					c := list.Items[0].DeepCopy()
					c.Status.Phase = devpilotv1alpha1.CommitPhaseSucceeded
					c.Status.Mode = devpilotv1alpha1.CommitModeOnlineSnapshot
					c.Status.Digest = "sha256:deadbeef"
					c.Status.LayerSize = 128 * 1024 * 1024
					c.Status.Images = []string{testCommitImageV1, "ghcr.io/org/app:latest"}
					_ = h.cl.Status().Update(context.Background(), c)
					return
				}
			}
		}()

		code := h.app.run(context.Background(), []string{
			subcmdCommit, testBox1,
			testFlagRepo, "ghcr.io/org/app",
			testFlagTag, "v1,latest",
			testFlagTag, "v1",
			testFlagConsistency, testConsistencySync,
			"--no-clean-package-cache",
			testFlagTTL, "1800",
			testFlagWait, testFlagTimeout, "2s",
		})
		<-done
		if code != 0 {
			t.Fatalf("commit --wait exit=%d stderr=%s", code, h.stderr.String())
		}
		out := h.stdout.String()
		wants := []string{"sha256:deadbeef", testCommitImageV1, "ghcr.io/org/app:latest", "128.00MiB"}
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("commit output missing %q:\n%s", want, out)
			}
		}

		list := &devpilotv1alpha1.DevBoxCommitList{}
		if err := h.cl.List(context.Background(), list, ctrlclient.InNamespace(testNS)); err != nil {
			t.Fatal(err)
		}
		if len(list.Items) != 1 {
			t.Fatalf("expected 1 commit, got %d", len(list.Items))
		}
		spec := list.Items[0].Spec
		if !slices.Equal(spec.Destination.Tags, []string{"v1", "latest"}) {
			t.Errorf("tags = %v, want [v1 latest]", spec.Destination.Tags)
		}
		if spec.CleanPackageCache == nil || *spec.CleanPackageCache {
			t.Errorf("expected CleanPackageCache=false, got %v", spec.CleanPackageCache)
		}
	})
}

func TestCmdSSH(t *testing.T) {
	t.Parallel()

	t.Run("ssh uses gateway endpoint when present", func(t *testing.T) {
		t.Parallel()
		box := sampleRunningDevBox(testNS, testBoxName)
		h := newTestHarness(t, box)

		code := h.app.run(context.Background(), []string{
			sshBin, testBoxName, "--", "-L", testForwardSpec, testNvidiaSMI,
		})
		if code != 0 {
			t.Fatalf("ssh exit=%d stderr=%s", code, h.stderr.String())
		}
		if len(h.runner.interactive) != 1 {
			t.Fatalf("expected 1 ssh invocation, got %d", len(h.runner.interactive))
		}
		got := h.runner.interactive[0]
		wantArgs := []string{
			"-p", "2222",
			"-L", testForwardSpec,
			"--", "pytorch-ml-team-a1b2c3d4@gw.example.com",
			testNvidiaSMI,
		}
		if got.name != sshBin || !slices.Equal(got.args, wantArgs) {
			t.Errorf("ssh call = %s %v, want ssh %v", got.name, got.args, wantArgs)
		}
	})

	t.Run("ssh falls back to kubectl port-forward and cleans up", func(t *testing.T) {
		t.Parallel()
		box := sampleRunningDevBox(testNS, testBoxName)
		box.Status.Endpoints = nil
		h := newTestHarness(t, box)

		code := h.app.run(context.Background(), []string{sshBin, testBoxName, "--", "hostname"})
		if code != 0 {
			t.Fatalf("ssh port-forward exit=%d stderr=%s", code, h.stderr.String())
		}
		if len(h.runner.background) != 1 {
			t.Fatalf("expected 1 background port-forward, got %d", len(h.runner.background))
		}
		wantPF := []string{
			testNSFlag, subcmdPortForward, testAddrFlag, "--", "svc/pytorch", "34567:22",
		}
		if !slices.Equal(h.runner.background[0].args, wantPF) {
			t.Errorf("port-forward args = %v, want %v", h.runner.background[0].args, wantPF)
		}
		if !h.runner.bgProcs[0].wasStopped() {
			t.Errorf("background port-forward process was not stopped after ssh exit")
		}
		wantSSH := []string{
			"-p", "34567",
			"-o", "HostKeyAlias=devbox-ml-team-pytorch",
			"--", "root@127.0.0.1",
			"hostname",
		}
		if len(h.runner.interactive) != 1 || !slices.Equal(h.runner.interactive[0].args, wantSSH) {
			t.Errorf("ssh args = %+v, want %v", h.runner.interactive, wantSSH)
		}
	})

	t.Run("ssh --write-ssh-config writes config without launching ssh", func(t *testing.T) {
		t.Parallel()
		box := sampleRunningDevBox(testNS, testBoxName)
		h := newTestHarness(t, box)
		cfgPath := filepath.Join(t.TempDir(), "ssh_config")

		code := h.app.run(context.Background(), []string{
			sshBin, testBoxName, "--write-ssh-config", "--ssh-config-path", cfgPath,
		})
		if code != 0 {
			t.Fatalf("ssh --write-ssh-config exit=%d stderr=%s", code, h.stderr.String())
		}
		if len(h.runner.interactive) != 0 {
			t.Errorf("expected no ssh execution when --write-ssh-config is set")
		}
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read written ssh config: %v", err)
		}
		if !strings.Contains(string(raw), testBeginMarker) ||
			!strings.Contains(string(raw), "Host devbox-pytorch") {
			t.Errorf("unexpected ssh config:\n%s", string(raw))
		}
	})
}

func TestCmdPortForwardAndLogs(t *testing.T) {
	t.Parallel()

	t.Run("port-forward derives defaults and supports explicit ports + --pod", func(t *testing.T) {
		t.Parallel()
		box := sampleRunningDevBox(testNS, testBoxName)
		h := newTestHarness(t, box)

		if code := h.app.run(context.Background(), []string{subcmdPortForward, testBoxName}); code != 0 {
			t.Fatalf("port-forward exit=%d stderr=%s", code, h.stderr.String())
		}
		wantDefault := []string{
			testNSFlag, subcmdPortForward, testAddrFlag, "--", "svc/pytorch", "2222:22", "6006:6006",
		}
		if !slices.Equal(h.runner.interactive[0].args, wantDefault) {
			t.Errorf("default port-forward args = %v, want %v", h.runner.interactive[0].args, wantDefault)
		}

		if code := h.app.run(context.Background(), []string{"pf", testBoxName, "8888:8888", "--pod"}); code != 0 {
			t.Fatalf("pf --pod exit=%d stderr=%s", code, h.stderr.String())
		}
		wantPod := []string{
			testNSFlag, subcmdPortForward, testAddrFlag, "--", "pod/pytorch-pod-0", "8888:8888",
		}
		if !slices.Equal(h.runner.interactive[1].args, wantPod) {
			t.Errorf("pod port-forward args = %v, want %v", h.runner.interactive[1].args, wantPod)
		}
	})

	t.Run("logs targets status.podName and forwards flags", func(t *testing.T) {
		t.Parallel()
		box := sampleRunningDevBox(testNS, testBoxName)
		h := newTestHarness(t, box)

		code := h.app.run(context.Background(), []string{
			subcmdLogs, testBoxName, "-f", "--tail", "50", "-c", "devbox",
		})
		if code != 0 {
			t.Fatalf("logs exit=%d stderr=%s", code, h.stderr.String())
		}
		wantLogs := []string{
			testNSFlag, subcmdLogs, "--container=devbox", "-f", "--tail=50", "--", "pytorch-pod-0",
		}
		if len(h.runner.interactive) != 1 || !slices.Equal(h.runner.interactive[0].args, wantLogs) {
			t.Errorf("logs args = %+v, want %v", h.runner.interactive, wantLogs)
		}
	})

	t.Run("logs errors cleanly when DevBox is Stopped without pod", func(t *testing.T) {
		t.Parallel()
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "sleeping", Namespace: testNS},
			Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
			Status:     devpilotv1alpha1.DevBoxStatus{Phase: devpilotv1alpha1.PhaseStopped},
		}
		h := newTestHarness(t, box)
		h.runner.interErr = errors.New("should not be called")

		if code := h.app.run(context.Background(), []string{subcmdLogs, "sleeping"}); code == 0 {
			t.Fatalf("expected error for logs on Stopped DevBox without pod")
		}
		if !strings.Contains(h.stderr.String(), "is Stopped and has no Pod") {
			t.Errorf("unexpected stderr: %s", h.stderr.String())
		}
	})

	t.Run("rejects injected kubectl flags and untrusted status fields", func(t *testing.T) {
		t.Parallel()

		const badFlag = "--kubeconfig=/tmp/evil"

		// Malicious status.podName must not reach kubectl logs.
		badPodBox := sampleRunningDevBox(testNS, testBoxName)
		badPodBox.Status.PodName = badFlag
		hLogs := newTestHarness(t, badPodBox)
		if code := hLogs.app.run(context.Background(), []string{subcmdLogs, testBoxName}); code == 0 {
			t.Fatal("expected logs to reject non-DNS-1123 status.podName")
		}
		if len(hLogs.runner.interactive) != 0 {
			t.Fatalf("kubectl logs was invoked with invalid podName: %+v", hLogs.runner.interactive)
		}

		// Malicious status.serviceName must not reach kubectl port-forward or ssh --port-forward.
		badSvcBox := sampleRunningDevBox(testNS, testBoxName)
		badSvcBox.Status.ServiceName = "--server=https://evil"
		badSvcBox.Status.Endpoints = nil
		hPF := newTestHarness(t, badSvcBox)
		if code := hPF.app.run(context.Background(), []string{subcmdPortForward, testBoxName}); code == 0 {
			t.Fatal("expected port-forward to reject non-DNS-1123 status.serviceName")
		}
		if code := hPF.app.run(context.Background(), []string{sshBin, testBoxName}); code == 0 {
			t.Fatal("expected ssh --port-forward to reject non-DNS-1123 status.serviceName")
		}
		if len(hPF.runner.interactive) != 0 || len(hPF.runner.background) != 0 {
			t.Fatalf("kubectl invoked with invalid serviceName: inter=%+v bg=%+v",
				hPF.runner.interactive, hPF.runner.background)
		}

		// Extra flags smuggled after "--" into port-forward ports must be rejected.
		cleanBox := sampleRunningDevBox(testNS, testBoxName)
		hDash := newTestHarness(t, cleanBox)
		if code := hDash.app.run(context.Background(), []string{
			subcmdPortForward, testBoxName, "--", badFlag,
		}); code != 2 {
			t.Fatalf("expected exit 2 for injected port-forward flag, got %d (stderr=%s)",
				code, hDash.stderr.String())
		}
		if len(hDash.runner.interactive) != 0 {
			t.Fatalf("kubectl port-forward was invoked with injected flag: %+v", hDash.runner.interactive)
		}

		// Untrusted URL-encoded metacharacters in status.endpoints.ssh must be rejected.
		badSSHBox := sampleRunningDevBox(testNS, testBoxName)
		badSSHBox.Status.Endpoints.SSH = "ssh://alice%40evil.com@gw.example.com:22"
		hSSH := newTestHarness(t, badSSHBox)
		if code := hSSH.app.run(context.Background(), []string{sshBin, testBoxName}); code == 0 {
			t.Fatal("expected ssh to reject URL-encoded '@' in status.endpoints.ssh")
		}
		if len(hSSH.runner.interactive) != 0 {
			t.Fatalf("ssh was invoked with unsafe endpoint: %+v", hSSH.runner.interactive)
		}
	})
}
