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
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
	"github.com/scclabs/devbox/internal/metering"
)

const (
	deepReviewNS          = "deep-review-ns"
	deepReviewBox         = "deep-review-box"
	deepReviewNode        = "deep-review-gpu-1"
	deepReviewPullSecret  = "deep-review-commit-pull"
	deepReviewUserPull    = "deep-review-user-pull"
	deepReviewAllowedRepo = "cr.deep.example.com:7443/{namespace}/"
	deepReviewAppImage    = "cr.deep.example.com:7443/deep-review-ns/deep-review-box:v1"
	deepReviewWakeSvc     = "deep-review-wake-svc"
)

type countingMeteringSink struct {
	failNext  atomic.Bool
	delivered []devpilotv1alpha1.UsageSegment
}

func (s *countingMeteringSink) Name() string { return "counting-test" }
func (s *countingMeteringSink) Emit(_ context.Context, _ *devpilotv1alpha1.DevBox, ev metering.Event) error {
	if s.failNext.Load() {
		return errors.New("metering webhook unavailable")
	}
	s.delivered = append(s.delivered, ev.Segment)
	return nil
}

type staticDiagChecker struct {
	state initroot.RuntimeState
}

func (c staticDiagChecker) CheckDiagnostics(context.Context, *corev1.Pod) (initroot.RuntimeState, error) {
	return c.state, nil
}

type staticTestImageResolver struct {
	digest string
}

func (r staticTestImageResolver) Resolve(_ context.Context, image string) (ImageInfo, error) {
	return ImageInfo{ImageRef: image, Digest: r.digest, Cmd: []string{"sleep", "infinity"}}, nil
}

func TestMeteringFinalizerClosesAndFlushesActiveSegmentOnDelete(t *testing.T) {
	t.Parallel()
	scheme := newOverhaulScheme(t)
	start := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "metering-del-box",
			Namespace:  overhaulNS,
			UID:        types.UID("uid-metering-del"),
			Generation: 1,
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:        testUbuntuImage,
			DesiredState: devpilotv1alpha1.DesiredStateRunning,
			RootDisk: devpilotv1alpha1.RootDiskSpec{
				Size:             apiresource.MustParse("10Gi"),
				StorageClassName: "nvme",
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:         devpilotv1alpha1.PhaseRunning,
			LastSegmentID: 1,
			ActiveSegment: &devpilotv1alpha1.UsageSegment{
				ID:        1,
				NodeName:  deepReviewNode,
				StartTime: start,
			},
		},
	}

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
		WithObjects(box).
		Build()

	sink := &countingMeteringSink{}
	disp := &metering.Dispatcher{Client: cli, APIReader: cli, Sink: sink, Workers: 1}
	r := &DevBoxReconciler{
		Client:             cli,
		APIReader:          cli,
		Scheme:             scheme,
		Recorder:           events.NewFakeRecorder(16),
		Images:             staticTestImageResolver{digest: overhaulDigest},
		MeteringDispatcher: disp,
	}

	key := types.NamespacedName{Namespace: box.Namespace, Name: box.Name}
	// First reconcile attaches FinalizerMetering when metering is enabled.
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("initial Reconcile: %v", err)
	}
	var live devpilotv1alpha1.DevBox
	if err := cli.Get(context.Background(), key, &live); err != nil {
		t.Fatalf("Get DevBox: %v", err)
	}
	if !controllerutil.ContainsFinalizer(&live, devpilotv1alpha1.FinalizerMetering) {
		t.Fatalf("expected %s finalizer on DevBox, got %v", devpilotv1alpha1.FinalizerMetering, live.Finalizers)
	}

	// Re-seed an active segment and delete the DevBox while the metering sink temporarily fails.
	live.Status.Phase = devpilotv1alpha1.PhaseRunning
	live.Status.LastSegmentID = 2
	live.Status.ActiveSegment = &devpilotv1alpha1.UsageSegment{
		ID:        2,
		NodeName:  deepReviewNode,
		StartTime: start,
	}
	if err := cli.Status().Update(context.Background(), &live); err != nil {
		t.Fatalf("Status().Update: %v", err)
	}
	sink.failNext.Store(true)
	if err := cli.Delete(context.Background(), &live); err != nil {
		t.Fatalf("Delete DevBox: %v", err)
	}

	// Deletion reconcile must retain FinalizerMetering when FlushBox fails so no segment is lost.
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err == nil {
		t.Fatal("expected handleDeletion to return an error and retain finalizer when metering sink fails")
	}
	if err := cli.Get(context.Background(), key, &live); err != nil {
		t.Fatalf("DevBox was deleted before metering segment could flush: %v", err)
	}
	if !controllerutil.ContainsFinalizer(&live, devpilotv1alpha1.FinalizerMetering) {
		t.Fatalf("expected %s finalizer retained after failed flush, got %v", devpilotv1alpha1.FinalizerMetering, live.Finalizers)
	}
	if live.Status.ActiveSegment != nil || len(live.Status.PendingSegments) != 1 {
		t.Fatalf("expected ActiveSegment closed into PendingSegments, active=%v pending=%d",
			live.Status.ActiveSegment, len(live.Status.PendingSegments))
	}

	// Once the sink recovers, retry flushes the segment and removes the finalizer so deletion completes.
	sink.failNext.Store(false)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("retry Reconcile on deletion: %v", err)
	}
	if len(sink.delivered) != 1 || sink.delivered[0].ID != 2 || sink.delivered[0].EndReason != devpilotv1alpha1.EndReasonReleased {
		t.Fatalf("expected segment 2 delivered with EndReasonReleased, got %+v", sink.delivered)
	}
	if err := cli.Get(context.Background(), key, &live); !apierrors.IsNotFound(err) {
		t.Fatalf("expected DevBox to be finalized and deleted after flush, got err=%v finalizers=%v", err, live.Finalizers)
	}
}

func TestCommitPullSecretRepoScopingAndPostCommitPrewarm(t *testing.T) {
	t.Parallel()
	cfg := Config{
		CommitPullSecret:                  deepReviewPullSecret,
		CommitAllowedRepositories:         []string{deepReviewAllowedRepo},
		CommitTokenExchangePublicPrefixes: []string{"cr.deep.example.com:7443/library/"},
	}

	if !cfg.AllowOperatorCommitPullSecretForImage(deepReviewNS, deepReviewAppImage) {
		t.Fatal("expected CommitPullSecret allowed for matching tenant repository")
	}
	if !cfg.AllowOperatorCommitPullSecretForImage(deepReviewNS, "cr.deep.example.com:7443/library/pytorch:2.4") {
		t.Fatal("expected CommitPullSecret allowed for configured public prefix on same registry")
	}
	if cfg.AllowOperatorCommitPullSecretForImage(deepReviewNS, "cr.deep.example.com:7443/other-team/secret-app:v1") {
		t.Fatal("expected CommitPullSecret DENIED for cross-tenant repository")
	}
	if cfg.AllowOperatorCommitPullSecretForImage(deepReviewNS, "other.example.com/deep-review-ns/app:v1") {
		t.Fatal("expected CommitPullSecret DENIED for unauthorized registry")
	}

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: deepReviewBox, Namespace: deepReviewNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: deepReviewAppImage,
			ImagePullSecrets: []corev1.LocalObjectReference{
				{Name: deepReviewUserPull},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			LastNodeName: deepReviewNode,
		},
	}
	pullSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: deepReviewPullSecret, Namespace: deepReviewNS},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
	}
	scheme := newOverhaulScheme(t)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box, pullSec).Build()

	r := &DevBoxReconciler{Client: cli, APIReader: cli, Scheme: scheme, Config: cfg}
	allowedPull := r.effectiveImagePullSecretsForImage(context.Background(), box, deepReviewAppImage)
	names := make([]string, 0, len(allowedPull))
	for _, ref := range allowedPull {
		names = append(names, ref.Name)
	}
	if !slices.Equal(names, []string{deepReviewUserPull, deepReviewPullSecret}) {
		t.Fatalf("effectiveImagePullSecretsForImage(tenant repo) = %v, want [%s %s]",
			names, deepReviewUserPull, deepReviewPullSecret)
	}

	crossTenantPull := r.effectiveImagePullSecretsForImage(
		context.Background(), box, "cr.deep.example.com:7443/other-team/other:v1",
	)
	if len(crossTenantPull) != 1 || crossTenantPull[0].Name != deepReviewUserPull {
		t.Fatalf("effectiveImagePullSecretsForImage(cross-tenant) leaked CommitPullSecret: %+v", crossTenantPull)
	}

	commitObj := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: "deep-commit-1", Namespace: deepReviewNS},
		Spec: devpilotv1alpha1.DevBoxCommitSpec{
			DevBoxName: box.Name,
			Destination: devpilotv1alpha1.CommitDestination{
				Repository: "cr.deep.example.com:7443/deep-review-ns/deep-review-box",
				Tags:       []string{"v1"},
			},
		},
	}
	cr := &DevBoxCommitReconciler{Client: cli, APIReader: cli, Scheme: scheme, Config: cfg}
	cr.ensurePostCommitPrewarm(context.Background(), commitObj, deepReviewAppImage+"@"+overhaulDigest)

	var ipwList devpilotv1alpha1.ImagePrewarmList
	if err := cli.List(context.Background(), &ipwList); err != nil || len(ipwList.Items) != 1 {
		t.Fatalf("expected 1 post-commit ImagePrewarm, got len=%d err=%v", len(ipwList.Items), err)
	}
	prewarmNames := make([]string, 0, len(ipwList.Items[0].Spec.ImagePullSecrets))
	for _, ref := range ipwList.Items[0].Spec.ImagePullSecrets {
		prewarmNames = append(prewarmNames, ref.Name)
	}
	if !slices.Contains(prewarmNames, deepReviewPullSecret) {
		t.Fatalf("post-commit ImagePrewarm missing CommitPullSecret: %v", prewarmNames)
	}
}

func TestStoppedDevBoxDefersPVCRecreationAfterResetRootDiskAndSerializesOfflineCommit(t *testing.T) {
	t.Parallel()
	scheme := newOverhaulScheme(t)
	stoppedAt := metav1.NewTime(time.Now().Add(-time.Minute))

	// 1. Already-reconciled Stopped DevBox whose rootdisk PVC was deleted by ResetRootDisk
	// must NOT auto-recreate PVCs while DesiredState==Stopped.
	stoppedBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "reset-stopped-box",
			Namespace:  overhaulNS,
			UID:        types.UID("uid-reset-stopped"),
			Generation: 2,
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:        testUbuntuImage,
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			RootDisk: devpilotv1alpha1.RootDiskSpec{
				Size:             apiresource.MustParse("20Gi"),
				StorageClassName: "nvme-v2",
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:              devpilotv1alpha1.PhaseStopped,
			ObservedGeneration: 2,
			StoppedAt:          &stoppedAt,
		},
	}

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&devpilotv1alpha1.DevBox{}, &devpilotv1alpha1.DevBoxOperation{}, &devpilotv1alpha1.DevBoxCommit{}).
		WithObjects(stoppedBox).
		Build()

	r := &DevBoxReconciler{
		Client:    cli,
		APIReader: cli,
		Scheme:    scheme,
		Recorder:  events.NewFakeRecorder(16),
		Images:    staticTestImageResolver{digest: overhaulDigest},
	}

	key := types.NamespacedName{Namespace: overhaulNS, Name: stoppedBox.Name}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile(Stopped after ResetRootDisk): %v", err)
	}
	var pvc corev1.PersistentVolumeClaim
	pvcKey := types.NamespacedName{Namespace: overhaulNS, Name: stoppedBox.Name + "-rootdisk"}
	if err := cli.Get(context.Background(), pvcKey, &pvc); !apierrors.IsNotFound(err) {
		t.Fatalf("Stopped DevBox prematurely recreated rootdisk PVC before start: err=%v pvc=%+v", err, pvc)
	}

	// 2. ResetRootDisk operation stamps LabelDevBoxName and requestsForDeletedPVC wakes it on PVC deletion.
	resetOp := &devpilotv1alpha1.DevBoxOperation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "op-reset-1",
			Namespace: overhaulNS,
		},
		Spec: devpilotv1alpha1.DevBoxOperationSpec{
			DevBoxName: stoppedBox.Name,
			Type:       devpilotv1alpha1.OperationTypeResetRootDisk,
		},
		Status: devpilotv1alpha1.DevBoxOperationStatus{
			Phase: devpilotv1alpha1.OperationPhaseRunning,
		},
	}
	if err := cli.Create(context.Background(), resetOp); err != nil {
		t.Fatal(err)
	}
	opRec := &DevBoxOperationReconciler{
		Client:    cli,
		APIReader: cli,
		Scheme:    scheme,
	}
	if _, err := opRec.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: overhaulNS, Name: resetOp.Name},
	}); err != nil {
		t.Fatalf("DevBoxOperationReconciler.Reconcile(ResetRootDisk): %v", err)
	}
	var updatedOp devpilotv1alpha1.DevBoxOperation
	if err := cli.Get(context.Background(), client.ObjectKeyFromObject(resetOp), &updatedOp); err != nil {
		t.Fatal(err)
	}
	if updatedOp.Labels[devpilotv1alpha1.LabelDevBoxName] != stoppedBox.Name {
		t.Fatalf("expected LabelDevBoxName=%q on ResetRootDisk operation, got %v", stoppedBox.Name, updatedOp.Labels)
	}

	// Re-verify requestsForDeletedPVC maps rootdisk deletion to Running ResetRootDisk operations.
	runningResetOp := resetOp.DeepCopy()
	runningResetOp.Name = "op-reset-running"
	runningResetOp.ResourceVersion = ""
	runningResetOp.Labels = map[string]string{devpilotv1alpha1.LabelDevBoxName: stoppedBox.Name}
	if err := cli.Create(context.Background(), runningResetOp); err != nil {
		t.Fatal(err)
	}
	runningResetOp.Status.Phase = devpilotv1alpha1.OperationPhaseRunning
	if err := cli.Status().Update(context.Background(), runningResetOp); err != nil {
		t.Fatal(err)
	}
	deletedPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      stoppedBox.Name + "-rootdisk",
			Namespace: overhaulNS,
			Labels:    map[string]string{LabelDevBoxName: stoppedBox.Name},
		},
	}
	reqs := opRec.requestsForDeletedPVC(context.Background(), deletedPVC)
	var matched bool
	for _, req := range reqs {
		if req.Name == runningResetOp.Name {
			matched = true
		}
	}
	if !matched {
		t.Fatalf("requestsForDeletedPVC did not enqueue Running ResetRootDisk operation: %v", reqs)
	}

	// 3. Active DevBoxCommit mounting the rootdisk PVC blocks createPod so RWO/RWOP PVC never deadlocks or corrupts ext4.
	activeCommit := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "offline-commit-1",
			Namespace: overhaulNS,
		},
		Spec: devpilotv1alpha1.DevBoxCommitSpec{
			DevBoxName: stoppedBox.Name,
			Destination: devpilotv1alpha1.CommitDestination{
				Repository: "cr.example.com/team/app",
				Tags:       []string{"v1"},
			},
		},
		Status: devpilotv1alpha1.DevBoxCommitStatus{
			Mode:  devpilotv1alpha1.CommitModeOfflinePVC,
			Phase: devpilotv1alpha1.CommitPhaseBuilding,
		},
	}
	if err := cli.Create(context.Background(), activeCommit); err != nil {
		t.Fatal(err)
	}
	var liveBox devpilotv1alpha1.DevBox
	if err := cli.Get(context.Background(), key, &liveBox); err != nil {
		t.Fatal(err)
	}
	liveBox.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
	if err := cli.Update(context.Background(), &liveBox); err != nil {
		t.Fatal(err)
	}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("Reconcile(Running during active OfflinePVC commit): %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("expected RequeueAfter > 0 while OfflinePVC commit is Building, got %+v", res)
	}
	var pod corev1.Pod
	if err := cli.Get(context.Background(), key, &pod); !apierrors.IsNotFound(err) {
		t.Fatalf("expected workload Pod creation deferred while DevBoxCommit is Building, got pod=%+v err=%v", pod, err)
	}
}

func TestRestoresStrippedPodLabelsAndCleansUncachedPodOnStop(t *testing.T) {
	t.Parallel()
	scheme := newOverhaulScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "unlabeled-pod-box",
			Namespace:  overhaulNS,
			UID:        types.UID("uid-unlabeled-pod"),
			Generation: 1,
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:        testUbuntuImage,
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			RootDisk:     devpilotv1alpha1.RootDiskSpec{Size: apiresource.MustParse("10Gi")},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:              devpilotv1alpha1.PhaseRunning,
			ObservedGeneration: 1,
			PodName:            "unlabeled-pod-box",
		},
	}
	// Owned Pod exists in APIReader (live API server) without app.kubernetes.io/managed-by=devbox,
	// so the label-filtered controller cache (Client) cannot see it.
	isController := true
	strippedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      box.Name,
			Namespace: box.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: devpilotv1alpha1.GroupVersion.String(),
				Kind:       "DevBox",
				Name:       box.Name,
				UID:        box.UID,
				Controller: &isController,
			}},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: MainContainerName, Image: testUbuntuImage}},
		},
	}

	liveCli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
		WithObjects(box.DeepCopy(), strippedPod).
		Build()

	r := &DevBoxReconciler{
		Client:    liveCli,
		APIReader: liveCli,
		Scheme:    scheme,
		Recorder:  events.NewFakeRecorder(16),
		Images:    staticTestImageResolver{digest: overhaulDigest},
	}
	// Call reconcileStoppedWithPod with pod=nil (simulating filtered cache miss) while liveCli holds strippedPod.
	var liveBox devpilotv1alpha1.DevBox
	if err := liveCli.Get(context.Background(), client.ObjectKeyFromObject(box), &liveBox); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileStoppedWithPod(context.Background(), &liveBox, nil); err != nil {
		t.Fatalf("reconcileStoppedWithPod(pod=nil, live stripped pod): %v", err)
	}
	var checkPod corev1.Pod
	if err := liveCli.Get(context.Background(), client.ObjectKeyFromObject(strippedPod), &checkPod); !apierrors.IsNotFound(err) {
		t.Fatalf("expected APIReader fallback to delete owned Pod missing from filtered cache, got err=%v", err)
	}
}

func TestWakeServerStoppingCooldownAndTemplatePortHostIndex(t *testing.T) {
	t.Parallel()
	scheme := newOverhaulScheme(t)
	now := time.Now()
	tpl := &devpilotv1alpha1.DevBoxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "web-tpl"},
		Spec: devpilotv1alpha1.DevBoxTemplateSpec{
			Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
				Access: &devpilotv1alpha1.DevBoxAccess{
					AutoWake: true,
					Ports: []devpilotv1alpha1.DevBoxPort{{
						Name:       "jupyter",
						Port:       8888,
						Protocol:   devpilotv1alpha1.PortProtocolHTTP,
						Visibility: devpilotv1alpha1.PortVisibilityPublic,
					}},
				},
			},
		},
	}
	stoppingBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cooling-box",
			Namespace: deepReviewNS,
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			TemplateRef:  &devpilotv1alpha1.DevBoxTemplateRef{Name: tpl.Name},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseStopping,
			Conditions: []metav1.Condition{{
				Type:               ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             "Stopping",
				LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Second)),
			}},
		},
	}

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
		WithObjects(tpl, stoppingBox).
		Build()

	ws := NewWakeServer(cli, cli, "127.0.0.1:0")
	ws.AccessDomain = testAccessDomain
	ws.AuthToken = "wake-secret"
	ws.AuthTokenNamespaces = []string{deepReviewNS}
	ws.StopCooldown = 30 * time.Second

	// 1. SyncDevBoxHostIndex indexes template-inherited HTTP ports without clobbering other DevBoxes.
	ws.SyncDevBoxHostIndex(stoppingBox)
	host := publishedHost(stoppingBox, "jupyter", testAccessDomain)
	target, ok := ws.lookupHost(host)
	if !ok || target.Name != stoppingBox.Name || target.Port != 8888 {
		t.Fatalf("expected template-inherited port indexed in hostIndex, got ok=%v target=%+v", ok, target)
	}

	// 2. Browser wake request during PhaseStopping within StopCooldown must NOT flip DesiredState back to Running.
	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	req.Host = host
	req.Header.Set("Authorization", "Bearer wake-secret")
	rec := httptest.NewRecorder()
	ws.Handler().ServeHTTP(rec, req)

	var after devpilotv1alpha1.DevBox
	if err := cli.Get(context.Background(), client.ObjectKeyFromObject(stoppingBox), &after); err != nil {
		t.Fatal(err)
	}
	if after.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped {
		t.Fatalf("WakeServer bypassed StopCooldown during PhaseStopping and flipped DesiredState to %s", after.Spec.DesiredState)
	}
}

func TestCommitBuildNetPolAndNamespaceSecretCACleanup(t *testing.T) {
	t.Parallel()
	scheme := newOverhaulScheme(t)
	commit := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "commit-netpol-1",
			Namespace: overhaulNS,
			UID:       types.UID("uid-commit-1"),
		},
		Spec: devpilotv1alpha1.DevBoxCommitSpec{
			DevBoxName: overhaulBoxName,
			Destination: devpilotv1alpha1.CommitDestination{
				Repository: "cr.example.com/team-overhaul/app",
				Tags:       []string{"v1"},
			},
		},
	}
	isCtrl := true
	caCopy := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      commitAuthSecretName(commit),
			Namespace: overhaulNS,
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: overhaulBoxName,
				CommitJobLabel:  boundedCommitLabelValue(commit.Name),
				CommitAuthLabel: annotationValueTrue,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: devpilotv1alpha1.GroupVersion.String(),
				Kind:       "DevBoxCommit",
				Name:       commit.Name,
				UID:        commit.UID,
				Controller: &isCtrl,
			}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{commitRegistryCAKey: []byte("-----BEGIN CERTIFICATE-----\n")},
	}
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(commit, caCopy).
		Build()

	cr := &DevBoxCommitReconciler{
		Client:    cli,
		APIReader: cli,
		Scheme:    scheme,
		Config: Config{
			EnableTenantNetworkPolicy: true,
			CommitPushAuthMode:        CommitPushAuthModeNamespaceSecret,
			CommitRegistryCAFile:      "/etc/devbox-commit-ca/ca.crt",
		},
	}

	if err := cr.ensureCommitNetworkPolicy(context.Background(), commit); err != nil {
		t.Fatalf("ensureCommitNetworkPolicy: %v", err)
	}
	var np networkingv1.NetworkPolicy
	if err := cli.Get(context.Background(), types.NamespacedName{
		Namespace: overhaulNS,
		Name:      commitNetworkPolicyName(commit),
	}, &np); err != nil {
		t.Fatalf("expected commit build NetworkPolicy to be created: %v", err)
	}
	if np.Spec.PodSelector.MatchLabels[CommitJobLabel] != boundedCommitLabelValue(commit.Name) ||
		len(np.Spec.Ingress) != 0 {
		t.Fatalf("unexpected commit build NetworkPolicy spec: %+v", np.Spec)
	}

	// releaseCommitAuthSecret must clean up the copied CA Secret even in namespace-secret mode.
	if err := cr.releaseCommitAuthSecret(context.Background(), commit); err != nil {
		t.Fatalf("releaseCommitAuthSecret: %v", err)
	}
	var checkCA corev1.Secret
	if err := cli.Get(context.Background(), client.ObjectKeyFromObject(caCopy), &checkCA); !apierrors.IsNotFound(err) {
		t.Fatalf("expected namespace-secret CA copy %s to be deleted on commit completion, err=%v", caCopy.Name, err)
	}
}

func TestDiagnosticsPoolVerifiesPodUIDAndWakeServiceNamespaceNetPol(t *testing.T) {
	t.Parallel()
	scheme := newOverhaulScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "diag-uid-box",
			Namespace: overhaulNS,
			UID:       types.UID("uid-diag-box"),
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:   devpilotv1alpha1.PhaseRunning,
			PodName: "diag-uid-box",
		},
	}
	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      box.Name,
			Namespace: overhaulNS,
			UID:       types.UID("old-pod-uid"),
		},
	}
	newPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      box.Name,
			Namespace: overhaulNS,
			UID:       types.UID("new-pod-uid"),
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
		WithObjects(box, newPod).
		Build()

	pool := &DiagnosticsPool{
		Client: cli,
		Checker: staticDiagChecker{state: initroot.RuntimeState{
			RootDiskTotal:   100,
			RootDiskUsed:    90,
			RootDiskPercent: 90,
		}},
		Recorder: events.NewFakeRecorder(4),
	}
	pool.ensureInit()
	// Stale probe targeting oldPod.UID must NOT write stale diagnostics after newPod replaced oldPod.
	pool.processItem(context.Background(), diagnosticsWorkItem{
		key: client.ObjectKeyFromObject(box),
		uid: box.UID,
		pod: oldPod,
	})
	var after devpilotv1alpha1.DevBox
	if err := cli.Get(context.Background(), client.ObjectKeyFromObject(box), &after); err != nil {
		t.Fatal(err)
	}
	if after.Status.Diagnostics != nil {
		raw, _ := json.Marshal(after.Status.Diagnostics)
		t.Fatalf("stale Pod UID probe wrote diagnostics onto reincarnated Pod: %s", string(raw))
	}

	// Gateway namespace fallback for auto-wake NetworkPolicy uses WakeServiceNamespace when HTTP/SSH gateways are unset.
	gwNS := resolveTenantNetPolGatewayNamespaces(Config{
		WakeBindAddress:      ":8082",
		WakeServiceName:      deepReviewWakeSvc,
		WakeServicePort:      8082,
		WakeServiceNamespace: "custom-operator-ns",
		PrewarmNamespace:     "other-ns",
	})
	if !slices.Equal(gwNS, []string{"custom-operator-ns"}) {
		t.Fatalf("resolveTenantNetPolGatewayNamespaces = %v, want [custom-operator-ns]", gwNS)
	}
}
