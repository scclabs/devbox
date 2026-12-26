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
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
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
	testSubcmdStop          = "stop"
	testSubcmdResetRootDisk = "reset-rootdisk"
	testSubcmdClone         = "clone"
	testDstBox              = "dst-box"
	testCommitRepo          = "ghcr.io/org/app"
	testSSHConfigUser       = "ml-team-box-1234"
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
	testFlagChunkSize       = "--chunk-size"
	testFlagWriteSSHConfig  = "--write-ssh-config"
	testConsistencyFreeze   = "Freeze"
	testConsistencySync     = "Sync"
	testSnap1               = "snap-1"
	testSnapCustom          = "snap-custom"
	testCommitImageV1       = "ghcr.io/org/app:v1"
	testForwardSpec         = "8080:127.0.0.1:8080"
	testSSHForwardDefault   = "2222:22"
	testPort8888            = "8888:8888"
	testNvidiaSMI           = "nvidia-smi"
	testCmdHostname         = "hostname"
	testCmdTmux             = "tmux"
	testCmdAttach           = "attach"
	testFlagVL              = "-vL"
	testSSHKeyPath          = "/tmp/id_ed25519"
	testSvcPyTorch          = "svc/pytorch"
	testTplBox              = "tpl-box"
	testBeginMarker         = "# BEGIN DEVBOX ml-team/pytorch"
	testHostAlias           = "devbox.ml-team.pytorch"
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
	waitErr error
	done    chan struct{}
}

func newFakeBGProcess() *fakeBGProcess {
	return &fakeBGProcess{done: make(chan struct{})}
}

func (p *fakeBGProcess) Wait() error {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitErr
}

func (p *fakeBGProcess) exitEarly(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.stopped {
		p.waitErr = err
		p.stopped = true
		close(p.done)
	}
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
	onStartBG   func(name string, args []string, stdout, stderr io.Writer) (backgroundProcess, error)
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
	_ context.Context, name string, args []string, stdout, stderr io.Writer,
) (backgroundProcess, error) {
	r.mu.Lock()
	r.background = append(r.background, recordedCall{name: name, args: slices.Clone(args)})
	hook := r.onStartBG
	bgErr := r.bgErr
	r.mu.Unlock()

	if hook != nil {
		return hook(name, args, stdout, stderr)
	}
	if bgErr != nil {
		return nil, bgErr
	}
	proc := newFakeBGProcess()
	r.mu.Lock()
	r.bgProcs = append(r.bgProcs, proc)
	r.mu.Unlock()
	if stdout != nil {
		for _, a := range args {
			if a == ":22" {
				_, _ = io.WriteString(stdout, "Forwarding from 127.0.0.1:34567 -> 22\n")
				break
			}
			if lp, ok := strings.CutSuffix(a, ":22"); ok && lp != "" {
				_, _ = io.WriteString(stdout, "Forwarding from 127.0.0.1:"+lp+" -> 22\n")
				break
			}
		}
	}
	return proc, nil
}

// paginatedListClient simulates Kubernetes List pagination using Limit/Continue.
type paginatedListClient struct {
	ctrlclient.Client
	mu                     sync.Mutex
	seenLimits             []int64
	seenContinues          []string
	repeatContinue         string
	resourceVersion        string
	retryResourceVersion   string
	remainingCountOverride *int64
	reportRemaining        bool
	expireMidPageRemaining int
	expiredCount           int
}

func (c *paginatedListClient) List(
	ctx context.Context, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption,
) error {
	var lo ctrlclient.ListOptions
	lo.ApplyOptions(opts)

	c.mu.Lock()
	c.seenLimits = append(c.seenLimits, lo.Limit)
	c.seenContinues = append(c.seenContinues, lo.Continue)
	repeatTok := c.repeatContinue
	rv := c.resourceVersion
	if c.expiredCount > 0 && c.retryResourceVersion != "" {
		rv = c.retryResourceVersion
	}
	reportRem := c.reportRemaining
	remOverride := c.remainingCountOverride
	shouldExpire := lo.Continue != "" && c.expireMidPageRemaining > 0
	if shouldExpire {
		c.expireMidPageRemaining--
		c.expiredCount++
	}
	c.mu.Unlock()

	if shouldExpire {
		return apierrors.NewResourceExpired("continue token expired")
	}

	full := &devpilotv1alpha1.DevBoxList{}
	baseOpts := make([]ctrlclient.ListOption, 0, 2)
	if lo.Namespace != "" {
		baseOpts = append(baseOpts, ctrlclient.InNamespace(lo.Namespace))
	}
	if lo.LabelSelector != nil {
		baseOpts = append(baseOpts, ctrlclient.MatchingLabelsSelector{Selector: lo.LabelSelector})
	}
	if err := c.Client.List(ctx, full, baseOpts...); err != nil {
		return err
	}
	dst, ok := list.(*devpilotv1alpha1.DevBoxList)
	if !ok {
		return c.Client.List(ctx, list, opts...)
	}
	dst.ResourceVersion = rv
	if repeatTok != "" {
		dst.Items = full.Items
		dst.Continue = repeatTok
		return nil
	}
	if lo.Limit <= 0 {
		dst.Items = full.Items
		return nil
	}
	start := 0
	if lo.Continue != "" {
		var err error
		start, err = strconv.Atoi(lo.Continue)
		if err != nil {
			return fmt.Errorf("invalid continue token %q: %w", lo.Continue, err)
		}
	}
	if start >= len(full.Items) {
		return nil
	}
	end := min(start+int(lo.Limit), len(full.Items))
	dst.Items = slices.Clone(full.Items[start:end])
	if end < len(full.Items) {
		dst.Continue = strconv.Itoa(end)
		if remOverride != nil {
			dst.RemainingItemCount = new(*remOverride)
		} else if reportRem {
			dst.RemainingItemCount = new(int64(len(full.Items) - end))
		}
	}
	return nil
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
	sch := cliScheme()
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
			&devpilotv1alpha1.ImagePrewarm{},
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
		userHomeDir:    func() (string, error) { return tmpHome, nil },
		now:            func() time.Time { return fixedNow },
		pollInterval:   5 * time.Millisecond,
		pfReadyTimeout: 200 * time.Millisecond,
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

	t.Run("chunk-size paginates with Limit and Continue", func(t *testing.T) {
		t.Parallel()
		objs := make([]ctrlclient.Object, 0, 5)
		for i := range 5 {
			objs = append(objs, sampleRunningDevBox(testNS, fmt.Sprintf("box-%d", i)))
		}
		base := fake.NewClientBuilder().WithScheme(cliScheme()).WithObjects(objs...).Build()
		paged := &paginatedListClient{Client: base, resourceVersion: "42"}
		h := newTestHarnessWithClient(t, paged)

		code := h.app.run(context.Background(), []string{
			testSubcmdList, testFlagChunkSize, "2", "-o", outputJSON,
		})
		if code != 0 {
			t.Fatalf("list --chunk-size 2 exit=%d stderr=%s", code, h.stderr.String())
		}
		var parsed devpilotv1alpha1.DevBoxList
		if err := json.Unmarshal(h.stdout.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal json: %v", err)
		}
		if len(parsed.Items) != 5 {
			t.Fatalf("got %d items across pages, want 5", len(parsed.Items))
		}
		if parsed.ResourceVersion != "42" {
			t.Errorf("resourceVersion = %q, want 42", parsed.ResourceVersion)
		}
		if !slices.Equal(paged.seenLimits, []int64{2, 2, 2}) {
			t.Errorf("seenLimits = %v, want [2 2 2]", paged.seenLimits)
		}
		if !slices.Equal(paged.seenContinues, []string{"", "2", "4"}) {
			t.Errorf("seenContinues = %v, want [\"\" \"2\" \"4\"]", paged.seenContinues)
		}
	})

	t.Run("chunk-size 0 disables pagination and unchanged continue token guards loop", func(t *testing.T) {
		t.Parallel()
		base := fake.NewClientBuilder().WithScheme(cliScheme()).WithObjects(boxA, boxB).Build()
		paged := &paginatedListClient{Client: base}
		h := newTestHarnessWithClient(t, paged)

		if code := h.app.run(context.Background(), []string{testSubcmdList, testFlagChunkSize, "0"}); code != 0 {
			t.Fatalf("list --chunk-size 0 exit=%d stderr=%s", code, h.stderr.String())
		}
		if !slices.Equal(paged.seenLimits, []int64{0}) {
			t.Errorf("seenLimits = %v, want [0]", paged.seenLimits)
		}

		// Guard against server echoing the same non-empty Continue token forever.
		stuck := &paginatedListClient{Client: base, repeatContinue: "stuck-token"}
		hStuck := newTestHarnessWithClient(t, stuck)
		if code := hStuck.app.run(context.Background(), []string{testSubcmdList, testFlagChunkSize, "1"}); code != 0 {
			t.Fatalf("list with stuck continue token exit=%d stderr=%s", code, hStuck.stderr.String())
		}
		if len(stuck.seenContinues) != 2 {
			t.Errorf("expected loop to stop on unchanged continue token after 2 calls, got %v", stuck.seenContinues)
		}

		// Negative chunk-size is a usage error.
		if code := h.app.run(context.Background(), []string{testSubcmdList, testFlagChunkSize, "-1"}); code != 2 {
			t.Fatalf("expected exit 2 for --chunk-size -1, got %d", code)
		}
	})
}

func TestListDevBoxesPreallocAndRetry(t *testing.T) {
	t.Parallel()

	objs := make([]ctrlclient.Object, 0, 5)
	for i := range 5 {
		objs = append(objs, sampleRunningDevBox(testNS, fmt.Sprintf("box-%d", i)))
	}
	base := fake.NewClientBuilder().WithScheme(cliScheme()).WithObjects(objs...).Build()

	t.Run("pre-sizes from RemainingItemCount and caps huge counts", func(t *testing.T) {
		t.Parallel()

		paged := &paginatedListClient{Client: base, reportRemaining: true, resourceVersion: "50"}
		got, err := listDevBoxes(
			context.Background(), paged, []ctrlclient.ListOption{ctrlclient.InNamespace(testNS)}, 2,
		)
		if err != nil {
			t.Fatalf("listDevBoxes(pre-size): %v", err)
		}
		if len(got.Items) != 5 || cap(got.Items) != 5 {
			t.Errorf("got len=%d cap=%d, want len=5 cap=5", len(got.Items), cap(got.Items))
		}

		huge := int64(math.MaxInt64)
		cappedClient := &paginatedListClient{Client: base, remainingCountOverride: &huge}
		gotCapped, err := listDevBoxes(
			context.Background(), cappedClient, []ctrlclient.ListOption{ctrlclient.InNamespace(testNS)}, 2,
		)
		if err != nil {
			t.Fatalf("listDevBoxes(capped): %v", err)
		}
		if len(gotCapped.Items) != 5 || cap(gotCapped.Items) != int(maxListPreallocItems) {
			t.Errorf("capped len=%d cap=%d, want len=5 cap=%d",
				len(gotCapped.Items), cap(gotCapped.Items), maxListPreallocItems)
		}
	})

	t.Run("retries mid-pagination 410 Gone from page 1 once", func(t *testing.T) {
		t.Parallel()

		expiredOnce := &paginatedListClient{
			Client:                 base,
			resourceVersion:        "100",
			retryResourceVersion:   "200",
			expireMidPageRemaining: 1,
		}
		gotRetry, err := listDevBoxes(
			context.Background(), expiredOnce, []ctrlclient.ListOption{ctrlclient.InNamespace(testNS)}, 2,
		)
		if err != nil {
			t.Fatalf("listDevBoxes(410 retry): %v", err)
		}
		if len(gotRetry.Items) != 5 {
			t.Fatalf("got %d items after 410 retry, want 5", len(gotRetry.Items))
		}
		if gotRetry.ResourceVersion != "200" {
			t.Errorf("resourceVersion after retry = %q, want 200", gotRetry.ResourceVersion)
		}
		wantContinues := []string{"", "2", "", "2", "4"}
		if !slices.Equal(expiredOnce.seenContinues, wantContinues) {
			t.Errorf("seenContinues = %v, want %v", expiredOnce.seenContinues, wantContinues)
		}

		expiredTwice := &paginatedListClient{
			Client:                 base,
			expireMidPageRemaining: 2,
		}
		if _, err := listDevBoxes(
			context.Background(), expiredTwice, []ctrlclient.ListOption{ctrlclient.InNamespace(testNS)}, 2,
		); err == nil || !apierrors.IsResourceExpired(err) {
			t.Fatalf("expected ResourceExpired error on second 410, got: %v", err)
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
				Name:              testTplBox,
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
					RootDiskReadOnly:   true,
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
		if code := h.app.run(context.Background(), []string{subcmdStatus, testTplBox}); code != 0 {
			t.Fatalf("status(tpl-box) exit=%d stderr=%s", code, h.stderr.String())
		}
		out := h.stdout.String()
		for _, want := range []string{
			"Template:", "gpu-small",
			testLabelRootDisk, "pvc=tpl-box-rootdisk", "size=5Gi", "storageClass=block-nvme",
			testLabelDockerDisk, "pvc=tpl-box-docker", "size=10Gi",
			"Diagnostics:", "disk=64% (3.00GiB/5.00GiB)", "rootDiskReadOnly=true", "oomKills=2", "gpuActive=true",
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
		if code := h.app.run(context.Background(), []string{testSubcmdStop, testDemoBox}); code != 0 {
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

	t.Run("start --wait ignores stale Failed when ObservedGeneration is 0", func(t *testing.T) {
		t.Parallel()
		stale := box.DeepCopy()
		stale.Generation = 2
		stale.Status.ObservedGeneration = 0
		stale.Status.Phase = devpilotv1alpha1.PhaseFailed
		stale.Status.Message = "stale failure from previous run"
		h := newTestHarness(t, stale)
		key := types.NamespacedName{Namespace: testNS, Name: testDemoBox}

		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(20 * time.Millisecond)
			cur := &devpilotv1alpha1.DevBox{}
			if err := h.cl.Get(context.Background(), key, cur); err == nil {
				cur.Status.ObservedGeneration = 2
				cur.Status.Phase = devpilotv1alpha1.PhaseRunning
				cur.Status.Message = ""
				_ = h.cl.Status().Update(context.Background(), cur)
			}
		}()

		code := h.app.run(context.Background(), []string{
			testSubcmdStart, testDemoBox, testFlagWait, testFlagTimeout, "2s",
		})
		<-done
		if code != 0 {
			t.Fatalf("start --wait aborted on stale ObservedGeneration==0: exit=%d stderr=%s", code, h.stderr.String())
		}
		if !strings.Contains(h.stdout.String(), "is Running") {
			t.Errorf("expected Running output, got: %s", h.stdout.String())
		}
	})
}

type scriptedWatchClient struct {
	ctrlclient.Client
	mu         sync.Mutex
	watchCalls int
	seenOpts   []ctrlclient.ListOptions
	onWatch    func(call int, opts ctrlclient.ListOptions) (watch.Interface, error)
	onGet      func(call int, key types.NamespacedName, obj ctrlclient.Object) error
	getCalls   int
}

func (c *scriptedWatchClient) Get(
	ctx context.Context, key types.NamespacedName, obj ctrlclient.Object, opts ...ctrlclient.GetOption,
) error {
	c.mu.Lock()
	c.getCalls++
	call := c.getCalls
	hook := c.onGet
	c.mu.Unlock()
	if hook != nil {
		return hook(call, key, obj)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *scriptedWatchClient) Watch(
	_ context.Context, _ ctrlclient.ObjectList, opts ...ctrlclient.ListOption,
) (watch.Interface, error) {
	var lo ctrlclient.ListOptions
	lo.ApplyOptions(opts)
	c.mu.Lock()
	c.watchCalls++
	call := c.watchCalls
	c.seenOpts = append(c.seenOpts, lo)
	hook := c.onWatch
	c.mu.Unlock()
	return hook(call, lo)
}

func TestWatchOrPollPaths(t *testing.T) {
	t.Parallel()

	key := types.NamespacedName{Namespace: testNS, Name: testDemoBox}

	t.Run("receives Modified event via Watch with namespace, name field selector, and RV", func(t *testing.T) {
		t.Parallel()
		initial := sampleRunningDevBox(testNS, testDemoBox)
		initial.ResourceVersion = "10"
		initial.Status.Phase = devpilotv1alpha1.PhaseStarting
		base := fake.NewClientBuilder().WithScheme(cliScheme()).WithObjects(initial).Build()

		fw := watch.NewFakeWithChanSize(4, false)
		sc := &scriptedWatchClient{
			Client: base,
			onWatch: func(_ int, _ ctrlclient.ListOptions) (watch.Interface, error) {
				go func() {
					updated := initial.DeepCopy()
					updated.ResourceVersion = "11"
					updated.Status.Phase = devpilotv1alpha1.PhaseRunning
					fw.Modify(updated)
				}()
				return fw, nil
			},
		}
		h := newTestHarnessWithClient(t, sc)
		// Use a large poll interval to prove completion came from Watch, not polling.
		h.app.pollInterval = 10 * time.Second

		got, err := h.app.waitForDevBoxPhase(
			context.Background(), sc, key, devpilotv1alpha1.PhaseRunning, 0, 2*time.Second,
		)
		if err != nil {
			t.Fatalf("waitForDevBoxPhase via watch: %v", err)
		}
		if got.Status.Phase != devpilotv1alpha1.PhaseRunning {
			t.Errorf("phase = %q, want Running", got.Status.Phase)
		}
		if len(sc.seenOpts) != 1 {
			t.Fatalf("expected 1 Watch call, got %d", len(sc.seenOpts))
		}
		lo := sc.seenOpts[0]
		if lo.Namespace != testNS {
			t.Errorf("watch namespace = %q, want %q", lo.Namespace, testNS)
		}
		if lo.FieldSelector == nil || lo.FieldSelector.String() != "metadata.name="+testDemoBox {
			t.Errorf("watch fieldSelector = %v, want metadata.name=%s", lo.FieldSelector, testDemoBox)
		}
		if lo.Raw == nil || lo.Raw.ResourceVersion != "10" || !lo.Raw.AllowWatchBookmarks {
			t.Errorf("unexpected raw list options: %+v", lo.Raw)
		}
	})

	t.Run("post-watch Get closes race window and stops watch", func(t *testing.T) {
		t.Parallel()
		initial := sampleRunningDevBox(testNS, testDemoBox)
		initial.ResourceVersion = "20"
		initial.Status.Phase = devpilotv1alpha1.PhaseStarting
		base := fake.NewClientBuilder().WithScheme(cliScheme()).
			WithObjects(initial).
			WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
			Build()

		fw := watch.NewFakeWithChanSize(1, false)
		sc := &scriptedWatchClient{
			Client: base,
			onWatch: func(_ int, _ ctrlclient.ListOptions) (watch.Interface, error) {
				// Simulate state transition occurring right before post-watch Get.
				cur := &devpilotv1alpha1.DevBox{}
				if err := base.Get(context.Background(), key, cur); err == nil {
					cur.Status.Phase = devpilotv1alpha1.PhaseRunning
					_ = base.Status().Update(context.Background(), cur)
				}
				return fw, nil
			},
		}
		h := newTestHarnessWithClient(t, sc)
		h.app.pollInterval = 10 * time.Second

		got, err := h.app.waitForDevBoxPhase(
			context.Background(), sc, key, devpilotv1alpha1.PhaseRunning, 0, 2*time.Second,
		)
		if err != nil {
			t.Fatalf("waitForDevBoxPhase race closure: %v", err)
		}
		if got.Status.Phase != devpilotv1alpha1.PhaseRunning {
			t.Errorf("phase = %q, want Running", got.Status.Phase)
		}
		if !fw.IsStopped() {
			t.Errorf("expected watch to be stopped after post-watch Get satisfied condition")
		}
	})

	t.Run("handles Bookmark reconnect and 410 Error reconnect", func(t *testing.T) {
		t.Parallel()
		initial := sampleRunningDevBox(testNS, testDemoBox)
		initial.ResourceVersion = "30"
		initial.Status.Phase = devpilotv1alpha1.PhaseStarting
		base := fake.NewClientBuilder().WithScheme(cliScheme()).WithObjects(initial).Build()

		sc := &scriptedWatchClient{
			Client: base,
			onWatch: func(call int, _ ctrlclient.ListOptions) (watch.Interface, error) {
				fw := watch.NewFakeWithChanSize(4, false)
				switch call {
				case 1:
					go func() {
						bm := initial.DeepCopy()
						bm.ResourceVersion = "35"
						fw.Action(watch.Bookmark, bm)
						fw.Stop()
					}()
				case 2:
					go func() {
						fw.Error(&metav1.Status{
							Status: metav1.StatusFailure,
							Reason: metav1.StatusReasonExpired,
							Code:   http.StatusGone,
						})
					}()
				default:
					go func() {
						updated := initial.DeepCopy()
						updated.ResourceVersion = "40"
						updated.Status.Phase = devpilotv1alpha1.PhaseRunning
						fw.Modify(updated)
					}()
				}
				return fw, nil
			},
		}
		h := newTestHarnessWithClient(t, sc)

		got, err := h.app.waitForDevBoxPhase(
			context.Background(), sc, key, devpilotv1alpha1.PhaseRunning, 0, 2*time.Second,
		)
		if err != nil {
			t.Fatalf("waitForDevBoxPhase reconnect: %v", err)
		}
		if got.Status.Phase != devpilotv1alpha1.PhaseRunning {
			t.Errorf("phase = %q, want Running", got.Status.Phase)
		}
		if len(sc.seenOpts) != 3 {
			t.Fatalf("expected 3 Watch calls, got %d", len(sc.seenOpts))
		}
		if sc.seenOpts[1].Raw.ResourceVersion != "35" {
			t.Errorf("2nd Watch RV = %q, want 35 from Bookmark", sc.seenOpts[1].Raw.ResourceVersion)
		}
		if sc.seenOpts[2].Raw.ResourceVersion != "30" {
			t.Errorf("3rd Watch RV after 410 refresh = %q, want 30", sc.seenOpts[2].Raw.ResourceVersion)
		}
	})

	t.Run("returns error on Watch Deleted event", func(t *testing.T) {
		t.Parallel()
		initial := sampleRunningDevBox(testNS, testDemoBox)
		initial.ResourceVersion = "50"
		initial.Status.Phase = devpilotv1alpha1.PhaseStarting
		base := fake.NewClientBuilder().WithScheme(cliScheme()).WithObjects(initial).Build()

		sc := &scriptedWatchClient{
			Client: base,
			onWatch: func(_ int, _ ctrlclient.ListOptions) (watch.Interface, error) {
				fw := watch.NewFakeWithChanSize(2, false)
				go func() {
					fw.Delete(initial.DeepCopy())
				}()
				return fw, nil
			},
		}
		h := newTestHarnessWithClient(t, sc)

		_, err := h.app.waitForDevBoxPhase(
			context.Background(), sc, key, devpilotv1alpha1.PhaseRunning, 0, 2*time.Second,
		)
		if err == nil || !strings.Contains(err.Error(), "was deleted while waiting") {
			t.Fatalf("expected deleted error, got: %v", err)
		}
	})
}

func TestWatchOrPollBackoffAndRefresh(t *testing.T) {
	t.Parallel()

	key := types.NamespacedName{Namespace: testNS, Name: testDemoBox}

	t.Run("Bookmark-EOF rapid spin backs off and falls back to polling after max errors", func(t *testing.T) {
		t.Parallel()
		initial := sampleRunningDevBox(testNS, testDemoBox)
		initial.ResourceVersion = "60"
		initial.Status.Phase = devpilotv1alpha1.PhaseStarting
		base := fake.NewClientBuilder().WithScheme(cliScheme()).
			WithObjects(initial).
			WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
			Build()

		var getCount int
		sc := &scriptedWatchClient{
			Client: base,
			onGet: func(call int, k types.NamespacedName, obj ctrlclient.Object) error {
				getCount = call
				if err := base.Get(context.Background(), k, obj); err != nil {
					return err
				}
				// Satisfy condition once polling starts (after 1 initial + 3 post-watch Gets).
				if call >= 5 {
					if b, ok := obj.(*devpilotv1alpha1.DevBox); ok {
						b.Status.Phase = devpilotv1alpha1.PhaseRunning
					}
				}
				return nil
			},
			onWatch: func(call int, _ ctrlclient.ListOptions) (watch.Interface, error) {
				fw := watch.NewFakeWithChanSize(2, false)
				go func() {
					bm := initial.DeepCopy()
					bm.ResourceVersion = strconv.Itoa(60 + call)
					fw.Action(watch.Bookmark, bm)
					fw.Stop()
				}()
				return fw, nil
			},
		}
		h := newTestHarnessWithClient(t, sc)
		h.app.pollInterval = 10 * time.Millisecond

		start := time.Now()
		got, err := h.app.waitForDevBoxPhase(
			context.Background(), sc, key, devpilotv1alpha1.PhaseRunning, 0, 2*time.Second,
		)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("waitForDevBoxPhase bookmark spin fallback: %v", err)
		}
		if got.Status.Phase != devpilotv1alpha1.PhaseRunning {
			t.Errorf("phase = %q, want Running", got.Status.Phase)
		}
		if sc.watchCalls != maxWatchReconnectErrors {
			t.Errorf("watchCalls = %d, want %d (must fall back instead of spinning)",
				sc.watchCalls, maxWatchReconnectErrors)
		}
		if elapsed < 15*time.Millisecond {
			t.Errorf("elapsed = %v, expected reconnect backoff before fallback", elapsed)
		}
		if getCount < 5 {
			t.Errorf("expected polling Get after fallback, got %d Get calls", getCount)
		}
	})

	t.Run("watch.Error preserves hadEvent after Modified advancing RV across many 410s", func(t *testing.T) {
		t.Parallel()
		initial := sampleRunningDevBox(testNS, testDemoBox)
		initial.ResourceVersion = "100"
		initial.Status.Phase = devpilotv1alpha1.PhaseStarting
		base := fake.NewClientBuilder().WithScheme(cliScheme()).WithObjects(initial).Build()

		const expiredCycles = 5
		sc := &scriptedWatchClient{
			Client: base,
			onWatch: func(call int, _ ctrlclient.ListOptions) (watch.Interface, error) {
				fw := watch.NewFakeWithChanSize(4, false)
				go func() {
					if call <= expiredCycles {
						prog := initial.DeepCopy()
						prog.ResourceVersion = strconv.Itoa(100 + call)
						prog.Status.StartingStep = devpilotv1alpha1.StartingStepStartingContainers
						fw.Modify(prog)
						fw.Error(&metav1.Status{
							Status: metav1.StatusFailure,
							Reason: metav1.StatusReasonExpired,
							Code:   http.StatusGone,
						})
						return
					}
					final := initial.DeepCopy()
					final.ResourceVersion = "200"
					final.Status.Phase = devpilotv1alpha1.PhaseRunning
					fw.Modify(final)
				}()
				return fw, nil
			},
		}
		h := newTestHarnessWithClient(t, sc)
		// Large poll interval proves watch never degraded to polling across 5 consecutive 410s.
		h.app.pollInterval = 10 * time.Second

		got, err := h.app.waitForDevBoxPhase(
			context.Background(), sc, key, devpilotv1alpha1.PhaseRunning, 0, 2*time.Second,
		)
		if err != nil {
			t.Fatalf("waitForDevBoxPhase across 410s with Modified: %v", err)
		}
		if got.Status.Phase != devpilotv1alpha1.PhaseRunning {
			t.Errorf("phase = %q, want Running", got.Status.Phase)
		}
		if sc.watchCalls != expiredCycles+1 {
			t.Errorf("watchCalls = %d, want %d", sc.watchCalls, expiredCycles+1)
		}
		// 1 initial Get + 1 post-watch Get on watch #1 + 5 refresh Gets (post-watch Get skipped after needRefresh).
		if sc.getCalls != 2+expiredCycles {
			t.Errorf("getCalls = %d, want %d (redundant post-watch Get after needRefresh should be skipped)",
				sc.getCalls, 2+expiredCycles)
		}
	})

	t.Run("long-lived watch >= 1s resets consecutiveErrors on 410 without degrading to polling", func(t *testing.T) {
		t.Parallel()
		initial := sampleRunningDevBox(testNS, testDemoBox)
		initial.ResourceVersion = "70"
		initial.Status.Phase = devpilotv1alpha1.PhaseStarting
		base := fake.NewClientBuilder().WithScheme(cliScheme()).WithObjects(initial).Build()

		const expiredCycles = 5
		sc := &scriptedWatchClient{
			Client: base,
			onWatch: func(call int, _ ctrlclient.ListOptions) (watch.Interface, error) {
				fw := watch.NewFakeWithChanSize(2, false)
				go func() {
					if call <= expiredCycles {
						fw.Error(&metav1.Status{
							Status: metav1.StatusFailure,
							Reason: metav1.StatusReasonExpired,
							Code:   http.StatusGone,
						})
						return
					}
					final := initial.DeepCopy()
					final.ResourceVersion = "80"
					final.Status.Phase = devpilotv1alpha1.PhaseRunning
					fw.Modify(final)
				}()
				return fw, nil
			},
		}
		h := newTestHarnessWithClient(t, sc)
		h.app.pollInterval = 10 * time.Second
		var (
			clockMu  sync.Mutex
			nowCalls int
			baseTime = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		)
		// Each watch calls getNow() twice (start and end); advance 2s between start and end.
		h.app.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			nowCalls++
			if nowCalls%2 == 0 {
				return baseTime.Add(time.Duration(nowCalls) * time.Second)
			}
			return baseTime.Add(time.Duration(nowCalls-1) * time.Second)
		}

		got, err := h.app.waitForDevBoxPhase(
			context.Background(), sc, key, devpilotv1alpha1.PhaseRunning, 0, 2*time.Second,
		)
		if err != nil {
			t.Fatalf("waitForDevBoxPhase long-lived 410s: %v", err)
		}
		if got.Status.Phase != devpilotv1alpha1.PhaseRunning {
			t.Errorf("phase = %q, want Running", got.Status.Phase)
		}
		if sc.watchCalls != expiredCycles+1 {
			t.Errorf("watchCalls = %d, want %d", sc.watchCalls, expiredCycles+1)
		}
	})

	t.Run("post-watch Get updates RV when newer for subsequent reconnect", func(t *testing.T) {
		t.Parallel()
		initial := sampleRunningDevBox(testNS, testDemoBox)
		initial.ResourceVersion = "20"
		initial.Status.Phase = devpilotv1alpha1.PhaseStarting
		base := fake.NewClientBuilder().WithScheme(cliScheme()).WithObjects(initial).Build()

		sc := &scriptedWatchClient{
			Client: base,
			onGet: func(call int, k types.NamespacedName, obj ctrlclient.Object) error {
				if err := base.Get(context.Background(), k, obj); err != nil {
					return err
				}
				// Post-watch Get on watch #1 returns a newer RV ("25").
				if call == 2 {
					obj.SetResourceVersion("25")
				}
				return nil
			},
			onWatch: func(call int, _ ctrlclient.ListOptions) (watch.Interface, error) {
				fw := watch.NewFakeWithChanSize(2, false)
				go func() {
					if call == 1 {
						fw.Stop()
						return
					}
					final := initial.DeepCopy()
					final.ResourceVersion = "26"
					final.Status.Phase = devpilotv1alpha1.PhaseRunning
					fw.Modify(final)
				}()
				return fw, nil
			},
		}
		h := newTestHarnessWithClient(t, sc)

		got, err := h.app.waitForDevBoxPhase(
			context.Background(), sc, key, devpilotv1alpha1.PhaseRunning, 0, 2*time.Second,
		)
		if err != nil {
			t.Fatalf("waitForDevBoxPhase post-watch RV refresh: %v", err)
		}
		if got.Status.Phase != devpilotv1alpha1.PhaseRunning {
			t.Errorf("phase = %q, want Running", got.Status.Phase)
		}
		if len(sc.seenOpts) != 2 || sc.seenOpts[1].Raw.ResourceVersion != "25" {
			t.Errorf("2nd Watch RV = %+v, want 25 from post-watch Get", sc.seenOpts)
		}
	})
}

func TestWaitTimeoutValidationPreMutation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		args []string
	}{
		{name: "start zero timeout", args: []string{testSubcmdStart, testDemoBox, testFlagWait, testFlagTimeout, "0s"}},
		{name: "stop negative timeout", args: []string{testSubcmdStop, testDemoBox, testFlagWait, testFlagTimeout, "-5s"}},
		{name: "restart zero timeout", args: []string{subcmdRestart, testDemoBox, testFlagWait, testFlagTimeout, "0"}},
		{name: "rebase negative timeout", args: []string{subcmdRebase, testDemoBox, testFlagWait, testFlagTimeout, "-1s"}},
		{
			name: "reset-rootdisk zero timeout",
			args: []string{testSubcmdResetRootDisk, testDemoBox, "--yes", testFlagWait, testFlagTimeout, "0s"},
		},
		{
			name: "restore zero timeout",
			args: []string{subcmdRestore, testDemoBox, testFlagSnapshot, testSnap1, testFlagWait, testFlagTimeout, "0s"},
		},
		{
			name: "snapshot negative timeout",
			args: []string{subcmdSnapshot, testDemoBox, testFlagWait, testFlagTimeout, "-2s"},
		},
		{
			name: "clone zero timeout",
			args: []string{
				testSubcmdClone, testDemoBox, testDstBox, testFlagSnapshot, testSnap1, testFlagWait, testFlagTimeout, "0s",
			},
		},
		{
			name: "commit negative timeout",
			args: []string{
				subcmdCommit, testDemoBox, testFlagRepo, testCommitRepo, testFlagTag, "v1",
				testFlagWait, testFlagTimeout, "-1s",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			box := sampleRunningDevBox(testNS, testDemoBox)
			box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
			box.Status.Phase = devpilotv1alpha1.PhaseStopped
			h := newTestHarness(t, box)

			code := h.app.run(context.Background(), tc.args)
			if code != 2 {
				t.Fatalf("args %v: exit = %d, want 2 (stderr=%s)", tc.args, code, h.stderr.String())
			}
			if !strings.Contains(h.stderr.String(), "--timeout must be > 0") {
				t.Errorf("stderr = %q, want --timeout must be > 0", h.stderr.String())
			}

			// Verify zero cluster mutations occurred.
			gotBox := &devpilotv1alpha1.DevBox{}
			boxKey := types.NamespacedName{Namespace: testNS, Name: testDemoBox}
			if err := h.cl.Get(context.Background(), boxKey, gotBox); err != nil {
				t.Fatalf("get devbox: %v", err)
			}
			if gotBox.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped {
				t.Errorf("devbox desiredState was mutated to %q", gotBox.Spec.DesiredState)
			}
			boxes := &devpilotv1alpha1.DevBoxList{}
			if err := h.cl.List(context.Background(), boxes, ctrlclient.InNamespace(testNS)); err != nil {
				t.Fatalf("list devboxes: %v", err)
			}
			if len(boxes.Items) != 1 {
				t.Errorf("expected 1 devbox (no clone created), got %d", len(boxes.Items))
			}
			ops := &devpilotv1alpha1.DevBoxOperationList{}
			if err := h.cl.List(context.Background(), ops, ctrlclient.InNamespace(testNS)); err != nil {
				t.Fatalf("list ops: %v", err)
			}
			if len(ops.Items) != 0 {
				t.Errorf("expected 0 operations created, got %d", len(ops.Items))
			}
			commits := &devpilotv1alpha1.DevBoxCommitList{}
			if err := h.cl.List(context.Background(), commits, ctrlclient.InNamespace(testNS)); err != nil {
				t.Fatalf("list commits: %v", err)
			}
			if len(commits.Items) != 0 {
				t.Errorf("expected 0 commits created, got %d", len(commits.Items))
			}
		})
	}

	t.Run("timeout 0 without --wait is allowed", func(t *testing.T) {
		t.Parallel()
		box := sampleRunningDevBox(testNS, testDemoBox)
		h := newTestHarness(t, box)
		if code := h.app.run(context.Background(), []string{
			testSubcmdStop, testDemoBox, testFlagTimeout, "0s",
		}); code != 0 {
			t.Fatalf("stop --timeout 0s without --wait exit=%d stderr=%s", code, h.stderr.String())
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

	t.Run("reset-rootdisk confirmation aborts on context cancel", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		pr, pw := io.Pipe()
		defer func() {
			_ = pw.Close()
			_ = pr.Close()
		}()
		h.app.stdin = pr

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(15 * time.Millisecond)
			cancel()
		}()

		code := h.app.run(ctx, []string{testSubcmdResetRootDisk, testBox1})
		if code == 0 {
			t.Fatalf("expected non-zero exit when context canceled during confirmation")
		}
		if !strings.Contains(h.stderr.String(), "aborted reset-rootdisk") ||
			!strings.Contains(h.stderr.String(), context.Canceled.Error()) {
			t.Errorf("unexpected stderr on cancel: %s", h.stderr.String())
		}
		ops := &devpilotv1alpha1.DevBoxOperationList{}
		if err := h.cl.List(context.Background(), ops); err != nil {
			t.Fatalf("list ops: %v", err)
		}
		if len(ops.Items) != 0 {
			t.Fatalf("expected 0 ops after canceled confirmation, got %d", len(ops.Items))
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

	t.Run("snapshot creates typed DevBoxOperation and waits for Status.SnapshotName", func(t *testing.T) {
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
					op.Status.SnapshotName = testSnapCustom
					_ = h.cl.Status().Update(context.Background(), op)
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

		ops := &devpilotv1alpha1.DevBoxOperationList{}
		if err := h.cl.List(context.Background(), ops, ctrlclient.InNamespace(testNS)); err != nil {
			t.Fatalf("list ops: %v", err)
		}
		if len(ops.Items) != 1 {
			t.Fatalf("expected 1 operation, got %d", len(ops.Items))
		}
		spec := ops.Items[0].Spec
		if spec.Type != devpilotv1alpha1.OperationTypeSnapshot ||
			spec.DevBoxName != testBox1 ||
			spec.Consistency != devpilotv1alpha1.ConsistencyFreeze ||
			spec.SnapshotName != testSnapCustom ||
			spec.TTLSecondsAfterFinished == nil ||
			*spec.TTLSecondsAfterFinished != 300 {
			t.Errorf("unexpected typed snapshot spec: %+v", spec)
		}
	})

	t.Run("snapshot without --wait creates typed operation", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		code := h.app.run(context.Background(), []string{
			subcmdSnapshot, testBox1, testFlagConsistency, testConsistencySync,
		})
		if code != 0 {
			t.Fatalf("snapshot exit=%d stderr=%s", code, h.stderr.String())
		}
		if !strings.Contains(h.stdout.String(), "created (type=Snapshot)") {
			t.Errorf("unexpected stdout: %s", h.stdout.String())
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

	t.Run("clone inherits spec, pins activeImageDigest, and propagates safe metadata", func(t *testing.T) {
		t.Parallel()
		src := sampleRunningDevBox(testNS, testSrcBox)
		src.Spec.RootDisk.StorageClassName = "" // verify backfill from status.rootDisk
		src.Labels[labelKueueQueueName] = "ml-queue"
		src.Labels["kueue.x-k8s.io/priority-class"] = "high-priority"
		src.Labels["workspace.scclabs.dev/name"] = "ws-source"
		src.Annotations[annotationMultusNetworks] = "rdma-net"
		src.Annotations["custom.example.com/note"] = "drop-me"
		h := newTestHarness(t, src)

		code := h.app.run(context.Background(), []string{
			testSubcmdClone, testSrcBox, testDstBox, testFlagSnapshot, "snap-golden",
		})
		if code != 0 {
			t.Fatalf("clone exit=%d stderr=%s", code, h.stderr.String())
		}

		dst := &devpilotv1alpha1.DevBox{}
		dstKey := types.NamespacedName{Namespace: testNS, Name: testDstBox}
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
		if dst.Labels[labelKueueQueueName] != "ml-queue" {
			t.Errorf("kueue queue-name label not propagated: %+v", dst.Labels)
		}
		for _, forbidden := range []string{"kueue.x-k8s.io/priority-class", "workspace.scclabs.dev/name", "team"} {
			if _, present := dst.Labels[forbidden]; present {
				t.Errorf("label %q must not be copied to clone: %+v", forbidden, dst.Labels)
			}
		}
		if dst.Annotations[devpilotv1alpha1.LabelInstanceType] != testInstanceType ||
			dst.Annotations[annotationMultusNetworks] != "rdma-net" {
			t.Errorf("expected annotations not propagated: %+v", dst.Annotations)
		}
		if _, present := dst.Annotations["custom.example.com/note"]; present {
			t.Errorf("unexpected annotation copied to clone: %+v", dst.Annotations)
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
			subcmdCommit, testBox1, testFlagRepo, testCommitRepo, testFlagTag, "v1",
			testFlagConsistency, testConsistencyFreeze, "--rebase",
		}); code != 2 {
			t.Fatalf("expected usage exit 2 for --rebase + Freeze, got %d", code)
		}
		if code := h.app.run(context.Background(), []string{
			subcmdCommit, testBox1, testFlagRepo, testCommitImageV1, testFlagTag, "v1",
		}); code != 2 {
			t.Fatalf("expected usage exit 2 for tagged --repo, got %d", code)
		}
		if code := h.app.run(context.Background(), []string{
			subcmdCommit, testBox1, testFlagRepo, testCommitRepo, testFlagTag, "v1",
			"--optimize-base", "--compression", "gzip",
		}); code != 2 {
			t.Fatalf("expected usage exit 2 for --optimize-base + gzip, got %d", code)
		}
	})

	t.Run("commit --optimize-base defaults compression to zstd:chunked", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		if code := h.app.run(context.Background(), []string{
			subcmdCommit, testBox1, testFlagRepo, testCommitRepo, testFlagTag, "prod",
			"--optimize-base",
		}); code != 0 {
			t.Fatalf("commit --optimize-base exit=%d stderr=%s", code, h.stderr.String())
		}
		list := &devpilotv1alpha1.DevBoxCommitList{}
		if err := h.cl.List(context.Background(), list, ctrlclient.InNamespace(testNS)); err != nil {
			t.Fatalf("list commits: %v", err)
		}
		if len(list.Items) != 1 {
			t.Fatalf("expected 1 DevBoxCommit, got %d", len(list.Items))
		}
		spec := list.Items[0].Spec
		if !spec.OptimizeBaseLayers || spec.Compression != devpilotv1alpha1.CompressionZstdChunked {
			t.Fatalf("spec.OptimizeBaseLayers=%v Compression=%q, want true / zstd:chunked",
				spec.OptimizeBaseLayers, spec.Compression)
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
			testFlagRepo, testCommitRepo,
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

	t.Run("ssh uses gateway endpoint with HostKeyAlias and bundled extra args", func(t *testing.T) {
		t.Parallel()
		box := sampleRunningDevBox(testNS, testBoxName)
		h := newTestHarness(t, box)

		code := h.app.run(context.Background(), []string{
			sshBin, testBoxName, "--", testFlagVL, testForwardSpec, testNvidiaSMI,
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
			"-o", "HostKeyAlias=" + testHostAlias,
			testFlagVL, testForwardSpec,
			"--", "pytorch-ml-team-a1b2c3d4@gw.example.com",
			testNvidiaSMI,
		}
		if got.name != sshBin || !slices.Equal(got.args, wantArgs) {
			t.Errorf("ssh call = %s %v, want ssh %v", got.name, got.args, wantArgs)
		}
	})

	t.Run("ssh gateway rejects invalid DNS-1123 namespace or name", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		err := h.app.connectSSHGateway(
			context.Background(), "Bad_NS", testBoxName,
			"ssh://root@gw.example.com:2222", "", nil,
		)
		if err == nil {
			t.Fatal("expected error for invalid namespace in connectSSHGateway")
		}
		if len(h.runner.interactive) != 0 {
			t.Fatalf("ssh must not be invoked on invalid namespace: %+v", h.runner.interactive)
		}
	})

	t.Run("ssh falls back to kubectl port-forward :22, parses local port, and cleans up", func(t *testing.T) {
		t.Parallel()
		box := sampleRunningDevBox(testNS, testBoxName)
		box.Status.Endpoints = nil
		h := newTestHarness(t, box)

		code := h.app.run(context.Background(), []string{sshBin, testBoxName, "--", testCmdHostname})
		if code != 0 {
			t.Fatalf("ssh port-forward exit=%d stderr=%s", code, h.stderr.String())
		}
		if len(h.runner.background) != 1 {
			t.Fatalf("expected 1 background port-forward, got %d", len(h.runner.background))
		}
		wantPF := []string{
			testNSFlag, subcmdPortForward, testAddrFlag, "--", testSvcPyTorch, ":22",
		}
		if !slices.Equal(h.runner.background[0].args, wantPF) {
			t.Errorf("port-forward args = %v, want %v", h.runner.background[0].args, wantPF)
		}
		if !h.runner.bgProcs[0].wasStopped() {
			t.Errorf("background port-forward process was not stopped after ssh exit")
		}
		wantSSH := []string{
			"-p", "34567",
			"-o", "HostKeyAlias=" + testHostAlias,
			"--", "root@127.0.0.1",
			testCmdHostname,
		}
		if len(h.runner.interactive) != 1 || !slices.Equal(h.runner.interactive[0].args, wantSSH) {
			t.Errorf("ssh args = %+v, want %v", h.runner.interactive, wantSSH)
		}
	})

	t.Run("ssh --port-forward with explicit --local-port passes fixed port", func(t *testing.T) {
		t.Parallel()
		box := sampleRunningDevBox(testNS, testBoxName)
		h := newTestHarness(t, box)

		code := h.app.run(context.Background(), []string{
			sshBin, testBoxName, "--port-forward", "--local-port", "2299",
		})
		if code != 0 {
			t.Fatalf("ssh --local-port exit=%d stderr=%s", code, h.stderr.String())
		}
		wantPF := []string{
			testNSFlag, subcmdPortForward, testAddrFlag, "--", testSvcPyTorch, "2299:22",
		}
		if len(h.runner.background) != 1 || !slices.Equal(h.runner.background[0].args, wantPF) {
			t.Errorf("port-forward args = %+v, want %v", h.runner.background, wantPF)
		}
	})

	t.Run("ssh port-forward :22 propagates early exit and timeout stderr", func(t *testing.T) {
		t.Parallel()
		box := sampleRunningDevBox(testNS, testBoxName)
		box.Status.Endpoints = nil

		// Early exit case.
		hExit := newTestHarness(t, box)
		hExit.runner.onStartBG = func(
			_ string, _ []string, _, stderr io.Writer,
		) (backgroundProcess, error) {
			proc := newFakeBGProcess()
			_, _ = io.WriteString(stderr, "error: pod not found\n")
			proc.exitEarly(errors.New("exit status 1"))
			return proc, nil
		}
		if code := hExit.app.run(context.Background(), []string{sshBin, testBoxName}); code == 0 {
			t.Fatal("expected failure on early port-forward exit")
		}
		if !strings.Contains(hExit.stderr.String(), "pod not found") {
			t.Errorf("expected stderr propagation on early exit, got: %s", hExit.stderr.String())
		}

		// Timeout case.
		hTimeout := newTestHarness(t, box)
		hTimeout.app.pfReadyTimeout = 30 * time.Millisecond
		hTimeout.runner.onStartBG = func(
			_ string, _ []string, _, stderr io.Writer,
		) (backgroundProcess, error) {
			_, _ = io.WriteString(stderr, "waiting for pod to start\n")
			return newFakeBGProcess(), nil
		}
		if code := hTimeout.app.run(context.Background(), []string{sshBin, testBoxName}); code == 0 {
			t.Fatal("expected failure on port-forward ready timeout")
		}
		if !strings.Contains(hTimeout.stderr.String(), "timed out waiting for port-forward local port") ||
			!strings.Contains(hTimeout.stderr.String(), "waiting for pod to start") {
			t.Errorf("expected timeout + stderr detail, got: %s", hTimeout.stderr.String())
		}
	})

	t.Run("ssh --write-ssh-config writes namespace-scoped Host without launching ssh", func(t *testing.T) {
		t.Parallel()
		box := sampleRunningDevBox(testNS, testBoxName)
		h := newTestHarness(t, box)
		cfgPath := filepath.Join(t.TempDir(), "ssh_config")

		code := h.app.run(context.Background(), []string{
			sshBin, testBoxName, testFlagWriteSSHConfig, "--ssh-config-path", cfgPath,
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
			!strings.Contains(string(raw), "Host "+testHostAlias) {
			t.Errorf("unexpected ssh config:\n%s", string(raw))
		}
		if !strings.Contains(h.stdout.String(), "Host "+testHostAlias) {
			t.Errorf("expected namespace-scoped Host in stdout, got: %s", h.stdout.String())
		}

		// Port-forward mode without explicit --local-port writes ProxyCommand (no manual tunnel hint).
		boxPF := sampleRunningDevBox(testNS, testBoxName)
		boxPF.Status.Endpoints = nil
		hPF := newTestHarness(t, boxPF)
		if code := hPF.app.run(context.Background(), []string{
			sshBin, testBoxName, testFlagWriteSSHConfig, "--ssh-config-path", cfgPath,
		}); code != 0 {
			t.Fatalf("ssh --write-ssh-config (pf proxy) exit=%d stderr=%s", code, hPF.stderr.String())
		}
		if rawPF, err := os.ReadFile(cfgPath); err != nil ||
			!strings.Contains(string(rawPF), "ProxyCommand kubectl devbox ssh-proxy -n "+testNS+" -- "+testBoxName) {
			t.Errorf("expected ProxyCommand in pf ssh config, err=%v content:\n%s", err, string(rawPF))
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
			testNSFlag, subcmdPortForward, testAddrFlag, "--", testSvcPyTorch, testSSHForwardDefault, "6006:6006",
		}
		if !slices.Equal(h.runner.interactive[0].args, wantDefault) {
			t.Errorf("default port-forward args = %v, want %v", h.runner.interactive[0].args, wantDefault)
		}

		if code := h.app.run(context.Background(), []string{"pf", testBoxName, testPort8888, "--pod"}); code != 0 {
			t.Fatalf("pf --pod exit=%d stderr=%s", code, h.stderr.String())
		}
		wantPod := []string{
			testNSFlag, subcmdPortForward, testAddrFlag, "--", "pod/pytorch-pod-0", testPort8888,
		}
		if !slices.Equal(h.runner.interactive[1].args, wantPod) {
			t.Errorf("pod port-forward args = %v, want %v", h.runner.interactive[1].args, wantPod)
		}
	})

	t.Run("defaultForwardPorts handles templates, endpoint fallback, collisions, and empty access", func(t *testing.T) {
		t.Parallel()

		// 1. Template provides SSH and ports; box overrides one port by name and adds another.
		tpl := &devpilotv1alpha1.DevBoxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "gpu-tpl"},
			Spec: devpilotv1alpha1.DevBoxTemplateSpec{
				Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
					Access: &devpilotv1alpha1.DevBoxAccess{
						SSH: &devpilotv1alpha1.SSHAccess{
							AuthorizedKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITpl tpl@host"},
						},
						Ports: []devpilotv1alpha1.DevBoxPort{
							{Name: "jupyter", Port: 8888},
							{Name: "web", Port: 8000},
						},
					},
				},
			},
		}
		tplBox := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: testTplBox, Namespace: testNS},
			Spec: devpilotv1alpha1.DevBoxSpec{
				TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: "gpu-tpl"},
				Access: devpilotv1alpha1.DevBoxAccess{
					Ports: []devpilotv1alpha1.DevBoxPort{
						{Name: "web", Port: 9000},
						{Name: "tb", Port: 6006},
					},
				},
			},
		}
		hTpl := newTestHarness(t, tpl, tplBox)
		gotTpl, err := defaultForwardPorts(context.Background(), hTpl.cl, tplBox)
		if err != nil {
			t.Fatalf("defaultForwardPorts(template): %v", err)
		}
		wantTpl := []string{testSSHForwardDefault, testPort8888, "9000:9000", "6006:6006"}
		if !slices.Equal(gotTpl, wantTpl) {
			t.Errorf("template ports = %v, want %v", gotTpl, wantTpl)
		}

		// 2. Status SSH endpoint enables SSH even when template cannot be fetched.
		epBox := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "ep-box", Namespace: testNS},
			Spec: devpilotv1alpha1.DevBoxSpec{
				TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: "missing-tpl"},
			},
			Status: devpilotv1alpha1.DevBoxStatus{
				Endpoints: &devpilotv1alpha1.DevBoxEndpoints{
					SSH: "ssh://ep-box@gw.example.com:2222",
				},
			},
		}
		hEP := newTestHarness(t, epBox)
		gotEP, err := defaultForwardPorts(context.Background(), hEP.cl, epBox)
		if err != nil {
			t.Fatalf("defaultForwardPorts(endpoint): %v", err)
		}
		if !slices.Equal(gotEP, []string{testSSHForwardDefault}) {
			t.Errorf("endpoint ports = %v, want [2222:22]", gotEP)
		}

		// 3. Ports-only DevBox without SSH does not synthesize 2222:22.
		webOnly := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "web-only", Namespace: testNS},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Access: devpilotv1alpha1.DevBoxAccess{
					Ports: []devpilotv1alpha1.DevBoxPort{{Name: "http", Port: 8080}},
				},
			},
		}
		gotWeb, err := defaultForwardPorts(context.Background(), nil, webOnly)
		if err != nil {
			t.Fatalf("defaultForwardPorts(web-only): %v", err)
		}
		if !slices.Equal(gotWeb, []string{"8080:8080"}) {
			t.Errorf("web-only ports = %v, want [8080:8080]", gotWeb)
		}

		// 4. Local SSH port increments past 2222 when spec.access.ports collides.
		collideBox := sampleRunningDevBox(testNS, "collide")
		collideBox.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
			{Name: "svc1", Port: 2222},
			{Name: "svc2", Port: 2223},
		}
		gotCollide, err := defaultForwardPorts(context.Background(), nil, collideBox)
		if err != nil {
			t.Fatalf("defaultForwardPorts(collision): %v", err)
		}
		wantCollide := []string{"2224:22", "2222:2222", "2223:2223"}
		if !slices.Equal(gotCollide, wantCollide) {
			t.Errorf("collision ports = %v, want %v", gotCollide, wantCollide)
		}

		// 5. Neither SSH nor access ports configured returns a clear error.
		emptyBox := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "empty-box", Namespace: testNS},
			Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
		}
		hEmpty := newTestHarness(t, emptyBox)
		if code := hEmpty.app.run(context.Background(), []string{subcmdPortForward, "empty-box"}); code == 0 {
			t.Fatal("expected error when DevBox has neither SSH nor ports configured")
		}
		if !strings.Contains(hEmpty.stderr.String(), "no SSH or access ports configured") {
			t.Errorf("unexpected error message: %s", hEmpty.stderr.String())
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

func TestCmdSSHAutoWakeStopped(t *testing.T) {
	t.Parallel()
	wakeBox := sampleRunningDevBox(testNS, "sleeping-wake")
	wakeBox.Status.Phase = devpilotv1alpha1.PhaseStopped
	wakeBox.Spec.Access.AutoWake = true
	hWake := newTestHarness(t, wakeBox)
	if code := hWake.app.run(context.Background(), []string{sshBin, "sleeping-wake"}); code != 0 {
		t.Fatalf("expected ssh via gateway autoWake on Stopped DevBox to succeed, got code=%d stderr=%s",
			code, hWake.stderr.String())
	}
	if len(hWake.runner.interactive) != 1 || hWake.runner.interactive[0].name != sshBin {
		t.Fatalf("expected interactive ssh call, got %+v", hWake.runner.interactive)
	}

	// Stopped with --port-forward still fails fast because port-forward bypasses sshgw auto-wake.
	hPF := newTestHarness(t, wakeBox.DeepCopy())
	if code := hPF.app.run(context.Background(), []string{sshBin, "--port-forward", "sleeping-wake"}); code == 0 {
		t.Fatal("expected ssh --port-forward on Stopped DevBox to fail")
	}

	// Stopped DevBox inheriting autoWake: true from DevBoxTemplate must succeed over gateway
	// and write --auto-start in ssh-proxy ProxyCommand.
	tpl := &devpilotv1alpha1.DevBoxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "wake-tpl"},
		Spec: devpilotv1alpha1.DevBoxTemplateSpec{
			Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
				Access: &devpilotv1alpha1.DevBoxAccess{AutoWake: true},
			},
		},
	}
	const (
		tplBoxName      = "tpl-wake"
		flagPortForward = "--port-forward"
	)
	tplBox := sampleRunningDevBox(testNS, tplBoxName)
	tplBox.Status.Phase = devpilotv1alpha1.PhaseStopped
	tplBox.Spec.Access.AutoWake = false
	tplBox.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: "wake-tpl"}
	hTpl := newTestHarness(t, tpl, tplBox)
	if code := hTpl.app.run(context.Background(), []string{sshBin, tplBoxName}); code != 0 {
		t.Fatalf("expected template-inherited autoWake ssh to succeed, code=%d stderr=%s", code, hTpl.stderr.String())
	}
	cfgPath := filepath.Join(t.TempDir(), "ssh_config")
	if code := hTpl.app.run(context.Background(), []string{
		sshBin, tplBoxName, flagPortForward, testFlagWriteSSHConfig, "--ssh-config-path=" + cfgPath,
	}); code != 0 {
		t.Fatalf("write-ssh-config with template autoWake failed: code=%d stderr=%s", code, hTpl.stderr.String())
	}
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawCfg), "--auto-start") {
		t.Fatalf("expected --auto-start from template autoWake in ssh config:\n%s", string(rawCfg))
	}

	// Explicit --local-port must fail if kubectl port-forward exits with EADDRINUSE
	// instead of blind-dialing an unrelated listener on that port.
	bindErrBox := sampleRunningDevBox(testNS, "bind-err")
	hBind := newTestHarness(t, bindErrBox)
	hBind.runner.onStartBG = func(_ string, _ []string, _, stderr io.Writer) (backgroundProcess, error) {
		proc := newFakeBGProcess()
		_, _ = io.WriteString(stderr, "unable to listen on any of the requested ports: address already in use\n")
		proc.exitEarly(errors.New("exit status 1"))
		return proc, nil
	}
	if code := hBind.app.run(context.Background(), []string{
		sshBin, "bind-err", flagPortForward, "--local-port=2299",
	}); code == 0 {
		t.Fatal("expected ssh --local-port to fail when port-forward exits with EADDRINUSE")
	}

	// --ttl > math.MaxInt32 must fail with usage error (exit 2) instead of int32 overflow.
	hTTL := newTestHarness(t, sampleRunningDevBox(testNS, testBoxName))
	if code := hTTL.app.run(context.Background(), []string{
		"snapshot", testBoxName, "--ttl", "3000000000",
	}); code != 2 {
		t.Fatalf("expected exit 2 for overflowing --ttl, got %d stderr=%s", code, hTTL.stderr.String())
	}
}

func TestConcurrentWriteSSHConfigFileAndCloneTemplateAndFlagNormalization(t *testing.T) {
	t.Parallel()

	// 1. Concurrent writeSSHConfigFile calls must serialize cleanly without losing blocks.
	cfgPath := filepath.Join(t.TempDir(), "ssh_config")
	var wg sync.WaitGroup
	const workers = 12
	errCh := make(chan error, workers)
	for i := range workers {
		boxName := fmt.Sprintf("box-%02d", i)
		wg.Go(func() {
			errCh <- writeSSHConfigFile(cfgPath, testNS, boxName, sshTarget{
				User: defaultSSHUser,
				Host: loopbackAddr,
				Port: strconv.Itoa(2200 + i),
			})
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent writeSSHConfigFile failed: %v", err)
		}
	}
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := range workers {
		alias := fmt.Sprintf("Host devbox.%s.box-%02d", testNS, i)
		if !strings.Contains(string(rawCfg), alias) {
			t.Fatalf("concurrent writeSSHConfigFile lost stanza %q:\n%s", alias, string(rawCfg))
		}
	}

	// 2. clone from template-backed DevBox with spec.image="" resolves template image,
	// preserves explicit deletionProtection: false override, and stamps LabelDevBoxName on operations.
	tpl := &devpilotv1alpha1.DevBoxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "clone-gpu-tpl"},
		Spec: devpilotv1alpha1.DevBoxTemplateSpec{
			Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
				Image: testPyTorchImage,
				Lifecycle: &devpilotv1alpha1.DevBoxLifecycle{
					DeletionProtection: new(true),
				},
			},
		},
	}
	src := sampleRunningDevBox(testNS, testSrcBox)
	src.Spec.Image = ""
	src.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: tpl.Name}
	src.Spec.Lifecycle.DeletionProtection = new(false)
	src.Status.ActiveImage = ""
	src.Status.ActiveImageDigest = ""

	hClone := newTestHarness(t, tpl, src)
	if code := hClone.app.run(context.Background(), []string{
		testSubcmdClone, testSrcBox, testDstBox, testFlagSnapshot, testSnap1,
	}); code != 0 {
		t.Fatalf("clone template-backed DevBox failed: code=%d stderr=%s", code, hClone.stderr.String())
	}
	var cloned devpilotv1alpha1.DevBox
	dstKey := types.NamespacedName{Namespace: testNS, Name: testDstBox}
	if err := hClone.cl.Get(context.Background(), dstKey, &cloned); err != nil {
		t.Fatalf("get cloned DevBox: %v", err)
	}
	if cloned.Spec.Image != testPyTorchImage {
		t.Fatalf("cloned.Spec.Image = %q, want %q from template defaults", cloned.Spec.Image, testPyTorchImage)
	}
	if cloned.Spec.Lifecycle.DeletionProtection == nil || *cloned.Spec.Lifecycle.DeletionProtection {
		t.Fatalf(
			"cloned.Spec.Lifecycle.DeletionProtection = %v, want explicit false override preserved",
			cloned.Spec.Lifecycle.DeletionProtection,
		)
	}

	// Verify CLI-created operation carries LabelDevBoxName.
	if code := hClone.app.run(context.Background(), []string{"restart", testDstBox}); code != 0 {
		t.Fatalf("restart failed: code=%d stderr=%s", code, hClone.stderr.String())
	}
	var ops devpilotv1alpha1.DevBoxOperationList
	if err := hClone.cl.List(context.Background(), &ops, ctrlclient.InNamespace(testNS)); err != nil {
		t.Fatal(err)
	}
	if len(ops.Items) != 1 || ops.Items[0].Labels[devpilotv1alpha1.LabelDevBoxName] != testDstBox {
		t.Fatalf("expected LabelDevBoxName=%q on CLI operation, got %+v", testDstBox, ops.Items)
	}

	// 3. normalizeFlagArgs must NOT treat "--" as a value argument for a preceding value flag.
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var tag string
	fs.StringVar(&tag, "tag", "", "tag")
	flagArgs, posArgs, dashArgs := normalizeFlagArgs(fs, []string{"mybox", "--tag", "--", "extra"})
	if !slices.Equal(flagArgs, []string{"--tag"}) ||
		!slices.Equal(posArgs, []string{"mybox"}) ||
		!slices.Equal(dashArgs, []string{"extra"}) {
		t.Fatalf("normalizeFlagArgs preserved '--' = (flags=%v, pos=%v, dash=%v), want ([--tag], [mybox], [extra])",
			flagArgs, posArgs, dashArgs)
	}
}

func TestCmdPrewarm(t *testing.T) {
	t.Parallel()

	t.Run("creates training-pool ImagePrewarm with selector, tolerations, pull-secret and ttl", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		code := h.app.run(context.Background(), []string{
			subcmdPrewarm, "cr.example.com/team-a/train:v2",
			"--name", "train-job-prewarm",
			"--node-selector", "node-pool=training-h100",
			"--toleration", "nvidia.com/gpu:NoSchedule,pool=ml:NoExecute",
			"--pull-secret", "team-pull,other-ns/shared-pull",
			"--concurrency", "15",
			"--ttl-hours", "24",
		})
		if code != 0 {
			t.Fatalf("prewarm exit=%d stderr=%s", code, h.stderr.String())
		}

		ipw := &devpilotv1alpha1.ImagePrewarm{}
		if err := h.cl.Get(context.Background(), types.NamespacedName{Name: "train-job-prewarm"}, ipw); err != nil {
			t.Fatalf("get ImagePrewarm: %v", err)
		}
		if ipw.Spec.Image != "cr.example.com/team-a/train:v2" ||
			ipw.Spec.MaxConcurrency != 15 ||
			ipw.Spec.TTLHoursAfterComplete != 24 ||
			ipw.Spec.PinImage {
			t.Fatalf("unexpected spec: %+v", ipw.Spec)
		}
		if ipw.Spec.NodeSelector["node-pool"] != "training-h100" {
			t.Fatalf("NodeSelector = %v", ipw.Spec.NodeSelector)
		}
		if len(ipw.Spec.Tolerations) != 2 ||
			ipw.Spec.Tolerations[0].Key != "nvidia.com/gpu" ||
			ipw.Spec.Tolerations[0].Operator != corev1.TolerationOpExists ||
			ipw.Spec.Tolerations[1].Key != "pool" ||
			ipw.Spec.Tolerations[1].Value != "ml" {
			t.Fatalf("Tolerations = %+v", ipw.Spec.Tolerations)
		}
		if len(ipw.Spec.ImagePullSecrets) != 2 ||
			ipw.Spec.ImagePullSecrets[0].Namespace != testNS ||
			ipw.Spec.ImagePullSecrets[0].Name != "team-pull" ||
			ipw.Spec.ImagePullSecrets[1].Namespace != "other-ns" ||
			ipw.Spec.ImagePullSecrets[1].Name != "shared-pull" {
			t.Fatalf("ImagePullSecrets = %+v", ipw.Spec.ImagePullSecrets)
		}
	})

	t.Run("validation rejects forbidden tolerations, managed secrets, and out-of-range concurrency", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		for _, args := range [][]string{
			{subcmdPrewarm, testCommitImageV1, "--toleration", "node-role.kubernetes.io/control-plane:NoSchedule"},
			{subcmdPrewarm, testCommitImageV1, "--pull-secret", "box-hostkey"},
			{subcmdPrewarm, testCommitImageV1, "--concurrency", "0"},
			{subcmdPrewarm, testCommitImageV1, "--node-selector", "bad-selector"},
		} {
			if code := h.app.run(context.Background(), args); code != 2 {
				t.Fatalf("args=%v exit=%d, want 2", args, code)
			}
		}
	})

	t.Run("wait returns success on Completed and error on Degraded", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)

		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 50 {
				time.Sleep(5 * time.Millisecond)
				list := &devpilotv1alpha1.ImagePrewarmList{}
				if err := h.cl.List(context.Background(), list); err == nil && len(list.Items) == 1 {
					ipw := list.Items[0].DeepCopy()
					ipw.Status.Phase = devpilotv1alpha1.ImagePrewarmPhaseCompleted
					ipw.Status.DesiredNodes = 4
					ipw.Status.WarmedNodes = 4
					ipw.Status.ResolvedDigest = "sha256:abcd"
					_ = h.cl.Status().Update(context.Background(), ipw)
					return
				}
			}
		}()

		code := h.app.run(context.Background(), []string{
			subcmdPrewarm, "proxy-cr.example.com/official/pytorch:25.08", "--pin", "--wait", "--timeout", "5s",
		})
		<-done
		if code != 0 {
			t.Fatalf("prewarm --wait exit=%d stderr=%s", code, h.stderr.String())
		}
		if !strings.Contains(h.stdout.String(), "completed (warmed=4/4, digest=sha256:abcd)") {
			t.Fatalf("unexpected stdout: %s", h.stdout.String())
		}
	})
}
