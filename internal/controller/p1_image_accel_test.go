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
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	p1TestNS  = "p1-accel-ns"
	p1TestBox = "p1-accel-box"
)

func makeTestNodeWithImages(
	name string,
	ready bool,
	unschedulable bool,
	labels map[string]string,
	taints []corev1.Taint,
	images []string,
) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	containerImages := make([]corev1.ContainerImage, 0, len(images))
	for _, img := range images {
		containerImages = append(containerImages, corev1.ContainerImage{Names: []string{img}})
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{Unschedulable: unschedulable, Taints: taints},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
			Images:     containerImages,
		},
	}
}

func TestNodeImageIndexCachedEligibleNodesAndThreeTierAffinity(t *testing.T) {
	const (
		imgRef        = "proxy-cr.example.com/proxy/nvcr.io/nvidia/pytorch:25.08-py3"
		digest        = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		p1PoolKey     = "accel-pool"
		p1PoolGPU     = "accel-gpu"
		p1PoolCPU     = "accel-cpu"
		p1GPUTaintKey = "accel.example.com/gpu"
	)
	pinned := pinnedImageRef(imgRef, digest)
	gpuLabels := map[string]string{p1PoolKey: p1PoolGPU}
	gpuTaint := []corev1.Taint{{Key: p1GPUTaintKey, Effect: corev1.TaintEffectNoSchedule}}

	idx := NewNodeImageIndex()
	// Eligible cached nodes (out of order to verify deterministic sorting).
	idx.OnNodeAddOrUpdate(makeTestNodeWithImages("gpu-node-03", true, false, gpuLabels, gpuTaint, []string{pinned}))
	idx.OnNodeAddOrUpdate(makeTestNodeWithImages("gpu-node-01", true, false, gpuLabels, gpuTaint, []string{imgRef}))
	idx.OnNodeAddOrUpdate(makeTestNodeWithImages("gpu-node-02", true, false, gpuLabels, gpuTaint, []string{"other@" + digest}))
	// Excluded: primary sticky node.
	idx.OnNodeAddOrUpdate(makeTestNodeWithImages("gpu-node-sticky", true, false, gpuLabels, gpuTaint, []string{pinned}))
	// Ineligible: NotReady, Unschedulable, wrong label, untolerated taint, no image.
	idx.OnNodeAddOrUpdate(makeTestNodeWithImages("gpu-node-notready", false, false, gpuLabels, gpuTaint, []string{pinned}))
	idx.OnNodeAddOrUpdate(makeTestNodeWithImages("gpu-node-cordoned", true, true, gpuLabels, gpuTaint, []string{pinned}))
	idx.OnNodeAddOrUpdate(makeTestNodeWithImages("cpu-node-01", true, false, map[string]string{p1PoolKey: p1PoolCPU}, nil, []string{pinned}))
	idx.OnNodeAddOrUpdate(makeTestNodeWithImages("gpu-node-other-taint", true, false, gpuLabels, []corev1.Taint{
		{Key: "reserved-pool", Value: "reserved", Effect: corev1.TaintEffectNoSchedule},
	}, []string{pinned}))
	idx.OnNodeAddOrUpdate(makeTestNodeWithImages("gpu-node-cold", true, false, gpuLabels, gpuTaint, []string{"ubuntu:24.04"}))

	tols := []corev1.Toleration{{Key: p1GPUTaintKey, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	got := idx.CachedEligibleNodes(imgRef, digest, "gpu-node-sticky", gpuLabels, tols, 16)
	want := []string{"gpu-node-01", "gpu-node-02", "gpu-node-03"}
	if !slices.Equal(got, want) {
		t.Fatalf("CachedEligibleNodes() = %v, want %v", got, want)
	}

	// Verify cap enforcement.
	capped := idx.CachedEligibleNodes(imgRef, digest, "gpu-node-sticky", gpuLabels, tols, 2)
	if !slices.Equal(capped, []string{"gpu-node-01", "gpu-node-02"}) {
		t.Fatalf("CachedEligibleNodes(limit=2) = %v, want [gpu-node-01 gpu-node-02]", capped)
	}

	// Verify three-tier Pod affinity merges sticky (80) + cached pool (40) without mutating user affinity.
	userAffinity := &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
				{
					Weight: 10,
					Preference: corev1.NodeSelectorTerm{
						MatchExpressions: []corev1.NodeSelectorRequirement{
							{Key: "topology.kubernetes.io/zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"az1"}},
						},
					},
				},
			},
		},
	}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: p1TestBox, Namespace: p1TestNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:        "nvcr.io/nvidia/pytorch:25.08-py3",
			NodeSelector: gpuLabels,
			Tolerations:  tols,
			Scheduling:   devpilotv1alpha1.DevBoxScheduling{Affinity: userAffinity},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			LastNodeName: "gpu-node-sticky",
		},
	}
	info := ImageInfo{
		ImageRef:     box.Spec.Image,
		PullImageRef: imgRef,
		Digest:       digest,
	}
	r := &DevBoxReconciler{NodeIndex: idx}
	aff := r.nodeAffinityForBox(box, info)
	if aff == nil || aff.NodeAffinity == nil {
		t.Fatal("expected non-nil NodeAffinity")
	}
	terms := aff.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	if len(terms) != 3 {
		t.Fatalf("preferred terms len = %d, want 3 (user=10, sticky=80, cached=40): %+v", len(terms), terms)
	}
	if terms[0].Weight != 10 || terms[1].Weight != stickyNodeAffinityWeight || terms[2].Weight != cachedNodeAffinityWeight {
		t.Fatalf("unexpected weights: %d, %d, %d", terms[0].Weight, terms[1].Weight, terms[2].Weight)
	}
	if !slices.Equal(terms[1].Preference.MatchExpressions[0].Values, []string{"gpu-node-sticky"}) {
		t.Fatalf("sticky term values = %v", terms[1].Preference.MatchExpressions[0].Values)
	}
	if !slices.Equal(terms[2].Preference.MatchExpressions[0].Values, want) {
		t.Fatalf("cached term values = %v, want %v", terms[2].Preference.MatchExpressions[0].Values, want)
	}
	if len(userAffinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Fatal("userAffinity was mutated in place")
	}

	// Verify specHashWithConfig is unaffected by cached node changes (zero Pod churn on upgrade).
	hBefore, err := specHashWithConfig(Config{InitImage: testK8sInitImg}, box, "p1-accel-root", info)
	if err != nil {
		t.Fatalf("specHashWithConfig before: %v", err)
	}
	idx.OnNodeAddOrUpdate(makeTestNodeWithImages("gpu-node-04", true, false, gpuLabels, gpuTaint, []string{pinned}))
	hAfter, err := specHashWithConfig(Config{InitImage: testK8sInitImg}, box, "p1-accel-root", info)
	if err != nil {
		t.Fatalf("specHashWithConfig after: %v", err)
	}
	if hBefore != hAfter {
		t.Fatalf("specHash drifted across node cache update: %s != %s", hBefore, hAfter)
	}
}

func TestEnsureAutoPrewarmCreateRefreshLRUEvictionAndSecurityGuards(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}

	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	// Seed a manual ImagePrewarm that must NEVER be evicted by LRU.
	manualIPW := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{
			Name: "official-pytorch",
		},
		Spec: devpilotv1alpha1.ImagePrewarmSpec{
			Image:    "proxy-cr.example.com/official/pytorch:25.08",
			PinImage: true,
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(manualIPW).Build()
	r := &DevBoxReconciler{
		Client: cl,
		Scheme: scheme,
		Config: Config{
			AutoPrewarmEnabled:        true,
			AutoPrewarmMirrorOnly:     new(true),
			AutoPrewarmMinSizeBytes:   5 << 30,
			AutoPrewarmMaxImages:      2,
			AutoPrewarmMaxConcurrency: 4,
			AutoPrewarmTTLHours:       72,
			AutoPrewarmNodeSelector:   map[string]string{overhaulLabelPool: testTplLabelGPU},
			AutoPrewarmTolerations: []corev1.Toleration{
				{Key: string(defaultGPUResourceName), Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			},
		},
	}

	ctx := context.Background()
	publicBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "box-pub", Namespace: p1TestNS},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: "nvcr.io/nvidia/pytorch:25.08-py3"},
	}
	publicPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "box-pub", Namespace: p1TestNS}}

	makeInfo := func(tag, hexByte string, size int64, mirrored bool) ImageInfo {
		pull := ""
		if mirrored {
			pull = "proxy-cr.example.com/proxy/nvcr.io/nvidia/pytorch:" + tag
		}
		return ImageInfo{
			ImageRef:       "nvcr.io/nvidia/pytorch:" + tag,
			PullImageRef:   pull,
			Digest:         "sha256:" + strings.Repeat(hexByte, 64),
			TotalSizeBytes: size,
		}
	}

	// Guard 1: private box pull secret -> skipped.
	privBox := publicBox.DeepCopy()
	privBox.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "p1-private-pull"}}
	r.ensureAutoPrewarmAt(ctx, privBox, publicPod, makeInfo("priv1", "a", 20<<30, true), now)

	// Guard 2: pod-level operator RegistrySecret -> skipped.
	privPod := publicPod.DeepCopy()
	privPod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "devbox-registry"}}
	r.ensureAutoPrewarmAt(ctx, publicBox, privPod, makeInfo("priv2", "b", 20<<30, true), now)

	// Guard 3: below threshold (< 5GiB) -> skipped.
	r.ensureAutoPrewarmAt(ctx, publicBox, publicPod, makeInfo("small", "c", 2<<30, true), now)

	// Guard 4: non-mirror image when AutoPrewarmMirrorOnly=true -> skipped.
	r.ensureAutoPrewarmAt(ctx, publicBox, publicPod, makeInfo("direct", "d", 20<<30, false), now)

	var list devpilotv1alpha1.ImagePrewarmList
	if err := cl.List(ctx, &list, client.MatchingLabels{LabelAutoPrewarm: annotationValueTrue}); err != nil {
		t.Fatalf("list auto prewarms: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("expected 0 auto ImagePrewarms after guard checks, got %d", len(list.Items))
	}

	// Create 1st eligible public mirrored image at T=0.
	info1 := makeInfo("25.06", "1", 18<<30, true)
	r.ensureAutoPrewarmAt(ctx, publicBox, publicPod, info1, now)
	name1 := autoPrewarmName(pinnedImageRef(info1.EffectivePullImageRef(), info1.Digest))
	ipw1 := &devpilotv1alpha1.ImagePrewarm{}
	if err := cl.Get(ctx, types.NamespacedName{Name: name1}, ipw1); err != nil {
		t.Fatalf("expected auto ImagePrewarm %s: %v", name1, err)
	}
	if ipw1.Spec.PinImage {
		t.Fatal("auto ImagePrewarm must never set PinImage=true")
	}
	if ipw1.Spec.MaxConcurrency != 4 || ipw1.Spec.TTLHoursAfterComplete != 72 {
		t.Fatalf("unexpected spec concurrency=%d ttl=%d", ipw1.Spec.MaxConcurrency, ipw1.Spec.TTLHoursAfterComplete)
	}
	if ipw1.Spec.NodeSelector[overhaulLabelPool] != testTplLabelGPU || len(ipw1.Spec.Tolerations) != 1 {
		t.Fatalf("unexpected scheduling spec: selector=%v tols=%v", ipw1.Spec.NodeSelector, ipw1.Spec.Tolerations)
	}
	if ipw1.Annotations[AnnotationAutoPrewarmLastUsed] != now.Format(time.RFC3339) {
		t.Fatalf("last-used-at = %q, want %q", ipw1.Annotations[AnnotationAutoPrewarmLastUsed], now.Format(time.RFC3339))
	}

	// Create 2nd image at T+10m (fills maxImages=2).
	now = now.Add(10 * time.Minute)
	info2 := makeInfo("25.07", "2", 22<<30, true)
	r.ensureAutoPrewarmAt(ctx, publicBox, publicPod, info2, now)
	name2 := autoPrewarmName(pinnedImageRef(info2.EffectivePullImageRef(), info2.Digest))

	// Refresh 1st image at T+2h (> 1h touch interval) so info2 becomes the oldest LRU entry.
	now = now.Add(2 * time.Hour)
	r.ensureAutoPrewarmAt(ctx, publicBox, publicPod, info1, now)
	if err := cl.Get(ctx, types.NamespacedName{Name: name1}, ipw1); err != nil {
		t.Fatalf("get refreshed ipw1: %v", err)
	}
	if ipw1.Annotations[AnnotationAutoPrewarmLastUsed] != now.Format(time.RFC3339) {
		t.Fatalf("refreshed last-used-at = %q, want %q", ipw1.Annotations[AnnotationAutoPrewarmLastUsed], now.Format(time.RFC3339))
	}

	// Create 3rd image at T+2h10m -> must evict info2 (oldest LRU), keeping info1, info3, and manualIPW.
	now = now.Add(10 * time.Minute)
	info3 := makeInfo("25.08", "3", 25<<30, true)
	r.ensureAutoPrewarmAt(ctx, publicBox, publicPod, info3, now)
	name3 := autoPrewarmName(pinnedImageRef(info3.EffectivePullImageRef(), info3.Digest))

	if err := cl.List(ctx, &list, client.MatchingLabels{LabelAutoPrewarm: annotationValueTrue}); err != nil {
		t.Fatalf("list auto prewarms after eviction: %v", err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("auto prewarm count = %d, want 2 after LRU eviction", len(list.Items))
	}
	names := []string{list.Items[0].Name, list.Items[1].Name}
	slices.Sort(names)
	wantNames := []string{name1, name3}
	slices.Sort(wantNames)
	if !slices.Equal(names, wantNames) {
		t.Fatalf("surviving auto prewarms = %v, want %v (expected %s evicted)", names, wantNames, name2)
	}
	// Manual ImagePrewarm must remain untouched.
	if err := cl.Get(ctx, types.NamespacedName{Name: manualIPW.Name}, &devpilotv1alpha1.ImagePrewarm{}); err != nil {
		t.Fatalf("manual ImagePrewarm unexpectedly affected: %v", err)
	}
}

func TestDevBoxCommitOptimizeBaseResourcesArgsAndLargeUpperWarning(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add batchv1 scheme: %v", err)
	}
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}

	commit := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-commit", Namespace: p1TestNS},
		Spec: devpilotv1alpha1.DevBoxCommitSpec{
			DevBoxName: p1TestBox,
			Destination: devpilotv1alpha1.CommitDestination{
				Repository: "cr.example.com/team-a/vllm",
				Tags:       []string{"v1"},
			},
			Compression:        devpilotv1alpha1.CompressionZstdChunked,
			OptimizeBaseLayers: true,
		},
	}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: p1TestBox, Namespace: p1TestNS},
		Status: devpilotv1alpha1.DevBoxStatus{
			ActiveImage:       "cr.example.com/proxy/nvcr.io/nvidia/pytorch:25.08-py3",
			ActiveImageDigest: "sha256:" + strings.Repeat("a", 64),
		},
	}

	// Verify termination log parsing sets OptimizedBaseLayers + emits LargeUpperLayer warning with top dirs.
	payload, err := json.Marshal(buildResult{
		BaseDigest:          box.Status.ActiveImageDigest,
		ManifestDigest:      "sha256:" + strings.Repeat("b", 64),
		DiffID:              "sha256:" + strings.Repeat("c", 64),
		LayerSize:           6 << 30,
		OptimizedBaseLayers: 3,
		Images:              []string{"cr.example.com/team-a/vllm:v1@sha256:" + strings.Repeat("b", 64)},
		Stats: buildStats{
			UncompressedBytes: 14 << 30,
			TopDirs: []buildDirUsage{
				{Path: "/opt/conda", Bytes: 12 << 30},
				{Path: "/workspace", Bytes: 2 << 30},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      "prod-commit-build",
		Namespace: p1TestNS,
		UID:       types.UID("job-uid-1"),
	}}
	jobPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "prod-commit-build-pod",
			Namespace: p1TestNS,
			Labels:    map[string]string{batchv1.JobNameLabel: job.Name},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job")),
			},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: CommitContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{Message: string(payload)},
					},
				},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box, job, jobPod).Build()
	recorder := events.NewFakeRecorder(10)
	r := &DevBoxCommitReconciler{
		Client:   cl,
		Scheme:   scheme,
		Recorder: recorder,
		Config: Config{
			CommitImage: "ghcr.io/scclabs/devbox-commit:v0.15.0",
		},
	}

	ctr := r.commitContainerWithCredentials(commit, box, commitCredentials{}, "amd64", box.Status.ActiveImage)
	if !slices.Contains(ctr.Args, "--optimize-base=true") {
		t.Fatalf("commit container args missing --optimize-base=true: %v", ctr.Args)
	}
	wantCPULim := apiresource.MustParse(DefaultCommitOptimizeCPULimit)
	wantMemLim := apiresource.MustParse(DefaultCommitOptimizeMemoryLimit)
	wantScratch := apiresource.MustParse(DefaultCommitOptimizeScratchSizeLimit)
	if ctr.Resources.Limits.Cpu().Cmp(wantCPULim) != 0 {
		t.Fatalf("optimize CPU limit = %s, want %s", ctr.Resources.Limits.Cpu(), &wantCPULim)
	}
	if ctr.Resources.Limits.Memory().Cmp(wantMemLim) != 0 {
		t.Fatalf("optimize memory limit = %s, want %s", ctr.Resources.Limits.Memory(), &wantMemLim)
	}
	if ctr.Resources.Limits.StorageEphemeral().Cmp(wantScratch) != 0 {
		t.Fatalf("optimize scratch limit = %s, want %s", ctr.Resources.Limits.StorageEphemeral(), &wantScratch)
	}

	vols := r.commitVolumesWithCredentials("box-a-root", commitCredentials{}, true)
	var foundScratch bool
	for _, v := range vols {
		if v.Name == "scratch" && v.EmptyDir != nil && v.EmptyDir.SizeLimit != nil {
			foundScratch = true
			if v.EmptyDir.SizeLimit.Cmp(wantScratch) != 0 {
				t.Fatalf("scratch emptyDir sizeLimit = %s, want %s", v.EmptyDir.SizeLimit, &wantScratch)
			}
		}
	}
	if !foundScratch {
		t.Fatal("scratch volume missing")
	}

	if err := r.finishBuild(context.Background(), commit, job); err != nil {
		t.Fatalf("finishBuild: %v", err)
	}
	if commit.Status.OptimizedBaseLayers != 3 {
		t.Fatalf("status.optimizedBaseLayers = %d, want 3", commit.Status.OptimizedBaseLayers)
	}
	if !strings.Contains(commit.Status.Message, "optimized 3 base layers to zstd:chunked") {
		t.Fatalf("status.message missing optimized base count: %q", commit.Status.Message)
	}
	if !strings.Contains(commit.Status.Message, "/opt/conda=12.0 GiB") || !strings.Contains(commit.Status.Message, "chmod/chown copy-up") {
		t.Fatalf("status.message missing LargeUpperLayer top-dirs warning: %q", commit.Status.Message)
	}
	select {
	case ev := <-recorder.Events:
		if !strings.Contains(ev, "LargeUpperLayer") {
			t.Fatalf("unexpected event: %s", ev)
		}
	default:
		t.Fatal("expected LargeUpperLayer Warning event")
	}
}

func TestParseTolerationsAndAutoPrewarmConfigValidation(t *testing.T) {
	gpuKey := string(defaultGPUResourceName)
	tols, err := ParseTolerations(gpuKey + ":NoSchedule,accel=ai:NoExecute")
	if err != nil {
		t.Fatalf("ParseTolerations CSV: %v", err)
	}
	if len(tols) != 2 ||
		tols[0].Key != gpuKey || tols[0].Operator != corev1.TolerationOpExists || tols[0].Effect != corev1.TaintEffectNoSchedule ||
		tols[1].Key != "accel" || tols[1].Operator != corev1.TolerationOpEqual || tols[1].Value != "ai" || tols[1].Effect != corev1.TaintEffectNoExecute {
		t.Fatalf("unexpected CSV tolerations: %+v", tols)
	}

	jsonTols, err := ParseTolerations(`[{"key":"` + gpuKey + `","operator":"Exists","effect":"NoSchedule"}]`)
	if err != nil {
		t.Fatalf("ParseTolerations JSON: %v", err)
	}
	if len(jsonTols) != 1 || jsonTols[0].Key != gpuKey {
		t.Fatalf("unexpected JSON tolerations: %+v", jsonTols)
	}

	if _, err := ParseTolerations(gpuKey + ":BadEffect"); err == nil {
		t.Fatal("expected error for unsupported taint effect")
	}

	// Wildcard/control-plane tolerations must be rejected by Config.Validate().
	badCfg := Config{
		InitImage: testK8sInitImg,
		AutoPrewarmTolerations: []corev1.Toleration{
			{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists},
		},
	}
	if err := badCfg.Validate(); err == nil || !strings.Contains(fmt.Sprint(err), "auto prewarm tolerations") {
		t.Fatalf("expected Config.Validate to reject control-plane auto-prewarm toleration, got %v", err)
	}
}
