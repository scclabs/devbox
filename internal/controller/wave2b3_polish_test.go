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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

const (
	polishNS           = "team-polish"
	polishBoxName      = "polish-box"
	polishPrewarmNS    = "devbox-system"
	polishRegSecret    = "platform-registry"
	polishHarborHost   = "harbor.corp.internal:5000"
	polishSnapshotName = "snap-200g"
	polishRebaseImage  = "registry.example.com/proj/rebased:v2"
)

func TestRVFenceAndSSHSecretCacheConcurrentRace(t *testing.T) {
	t.Parallel()

	r := &DevBoxReconciler{}
	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers * 2)
	for i := range workers {
		go func(id int) {
			defer wg.Done()
			box := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{
					Name:            fmt.Sprintf("box-%d", id),
					Namespace:       polishNS,
					UID:             types.UID(fmt.Sprintf("uid-%d", id)),
					ResourceVersion: fmt.Sprintf("%d", 100+id),
				},
			}
			key := client.ObjectKeyFromObject(box)
			for j := range 50 {
				if j%2 == 0 {
					_ = r.rvFenceStale(key, fmt.Sprintf("%d", 90+j))
				} else {
					r.RecordRVFence(box)
				}
			}
		}(i)
		go func(id int) {
			defer wg.Done()
			box := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("box-%d", id),
					Namespace: polishNS,
					UID:       types.UID(fmt.Sprintf("uid-%d", id)),
				},
			}
			cacheKey := sshSecretCacheKey{namespace: box.Namespace, name: box.Name + SSHSecretSuffix, uid: box.UID}
			for j := range 50 {
				if j%2 == 0 {
					r.clearSSHSecretCache(box)
				} else {
					r.sshSecretCache().Set(cacheKey, sshSecretCacheEntry{
						authorizedKeysHash: [32]byte{byte(id), byte(j)},
						hostPublicKey:      "ssh-ed25519 AAAA",
					})
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestWakeServerWaiterCleanupRateLimitBeforeAuthAndFailedStoppedRace(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)

	t.Run("rate limit executes before auth check", func(t *testing.T) {
		t.Parallel()
		fc := fake.NewClientBuilder().WithScheme(s).Build()
		srv := NewWakeServer(fc, fc, ":0")
		srv.AuthToken = "secret-token"
		srv.RateLimitPerSecond = 0.01
		srv.RateLimitBurst = 1
		h := srv.Handler()
		path := fmt.Sprintf("/wake/%s/%s", polishNS, polishBoxName)

		req1 := httptest.NewRequest(http.MethodPost, path, nil)
		req1.RemoteAddr = "10.0.0.55:12345"
		rec1 := httptest.NewRecorder()
		h.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusUnauthorized {
			t.Fatalf("first unauthenticated request = %d, want 401", rec1.Code)
		}

		req2 := httptest.NewRequest(http.MethodPost, path, nil)
		req2.RemoteAddr = "10.0.0.55:12346"
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusTooManyRequests {
			t.Fatalf("second unauthenticated request = %d, want 429 (rate-limited before auth)", rec2.Code)
		}
	})

	t.Run("waiters cleaned up on fast-exit and timeout without leaking", func(t *testing.T) {
		t.Parallel()
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: polishBoxName, Namespace: polishNS, Generation: 1},
			Spec: devpilotv1alpha1.DevBoxSpec{
				DesiredState: devpilotv1alpha1.DesiredStateRunning,
				Image:        testUbuntuImage,
				Access:       devpilotv1alpha1.DevBoxAccess{AutoWake: true},
			},
			Status: devpilotv1alpha1.DevBoxStatus{Phase: devpilotv1alpha1.PhaseStarting},
		}
		fc := fake.NewClientBuilder().WithScheme(s).WithObjects(box).Build()
		srv := NewWakeServer(fc, fc, ":0")
		srv.EnableWatchMode()
		h := srv.Handler()
		path := fmt.Sprintf("/wake/%s/%s?wait=true&timeout=40ms", polishNS, polishBoxName)

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("timeout wake status = %d, want 503", rec.Code)
		}

		srv.watchMu.Lock()
		leaked := len(srv.waiters)
		srv.watchMu.Unlock()
		if leaked != 0 {
			t.Fatalf("waiters map leaked %d entries after timeout exit", leaked)
		}

		// Concurrent refcount: 2 subscribers on same key, 1 unsubscribes -> entry stays until 2nd exits.
		key := client.ObjectKeyFromObject(box)
		ch1, ok1 := srv.subscribe(key)
		ch2, ok2 := srv.subscribe(key)
		if !ok1 || !ok2 || ch1 != ch2 {
			t.Fatalf("expected shared waiter channel for same key")
		}
		srv.unsubscribe(key, ch1)
		srv.watchMu.Lock()
		remaining := len(srv.waiters)
		srv.watchMu.Unlock()
		if remaining != 1 {
			t.Fatalf("expected waiter entry kept while 1 subscriber remains, got %d", remaining)
		}
		srv.unsubscribe(key, ch2)
		srv.watchMu.Lock()
		remaining = len(srv.waiters)
		srv.watchMu.Unlock()
		if remaining != 0 {
			t.Fatalf("expected waiter entry deleted after last subscriber exited, got %d", remaining)
		}
	})

	t.Run("Failed+Stopped wake ignores stale pre-reconcile ObservedGeneration", func(t *testing.T) {
		t.Parallel()
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "failed-stopped-box", Namespace: polishNS, Generation: 1},
			Spec: devpilotv1alpha1.DevBoxSpec{
				DesiredState: devpilotv1alpha1.DesiredStateStopped,
				Image:        testUbuntuImage,
				Access:       devpilotv1alpha1.DevBoxAccess{AutoWake: true},
			},
			Status: devpilotv1alpha1.DevBoxStatus{
				Phase:              devpilotv1alpha1.PhaseFailed,
				ObservedGeneration: 1,
				Message:            "previous failure before stop",
			},
		}
		fc := fake.NewClientBuilder().WithScheme(s).WithObjects(box).WithStatusSubresource(box).Build()
		srv := NewWakeServer(fc, fc, ":0")
		srv.EnableWatchMode()
		h := srv.Handler()
		key := client.ObjectKeyFromObject(box)
		path := fmt.Sprintf("/wake/%s/%s?wait=true&timeout=3s", box.Namespace, box.Name)

		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		}()

		// Wait until subscriber is registered.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			srv.watchMu.Lock()
			hasWaiter := len(srv.waiters) > 0
			srv.watchMu.Unlock()
			if hasWaiter {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		// Notify while status is still stale PhaseFailed (ObservedGeneration=1 < targetGen=2): must NOT exit 503.
		srv.NotifyKey(key)
		time.Sleep(30 * time.Millisecond)
		select {
		case <-done:
			t.Fatalf("wake exited prematurely on stale PhaseFailed: code=%d body=%s", rec.Code, rec.Body.String())
		default:
		}

		// Now transition box to Running+Ready at ObservedGeneration=2 and notify.
		cur := &devpilotv1alpha1.DevBox{}
		if err := fc.Get(t.Context(), key, cur); err != nil {
			t.Fatal(err)
		}
		cur.Status.Phase = devpilotv1alpha1.PhaseRunning
		cur.Status.ObservedGeneration = 2
		cur.Status.Conditions = []metav1.Condition{{Type: ConditionReady, Status: metav1.ConditionTrue}}
		if err := fc.Status().Update(t.Context(), cur); err != nil {
			t.Fatal(err)
		}
		srv.NotifyKey(key)

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("wake did not complete after DevBox became Ready")
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("Failed+Stopped wake status = %d (body=%s), want 200", rec.Code, rec.Body.String())
		}
	})
}

func TestDiagnosticsPoolBoundedLRUForgetAndOptimisticLock(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: polishBoxName, Namespace: polishNS, UID: types.UID("uid-diag-opt")},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			Conditions: []metav1.Condition{{
				Type:   ConditionReady,
				Status: metav1.ConditionTrue,
				Reason: "PodReady",
			}},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: polishBoxName, Namespace: polishNS},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if err := controllerutil.SetControllerReference(box, pod, s); err != nil {
		t.Fatal(err)
	}

	var conflictInjected atomic.Bool
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(box, pod).
		WithStatusSubresource(box).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				// Simulate a concurrent DevBoxReconciler status write right before DiagnosticsPool patches.
				if conflictInjected.CompareAndSwap(false, true) {
					live := &devpilotv1alpha1.DevBox{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err == nil {
						upsertCondition(&live.Status.Conditions, ConditionPreempted, metav1.ConditionTrue, "Preempted", "node lost", 1)
						_ = c.Status().Update(ctx, live)
					}
				}
				return c.Status().Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	checker := &fakeDiagnosticsChecker{
		state: initroot.RuntimeState{RootDiskPercent: 95, RootDiskUsed: 95 << 30, RootDiskTotal: 100 << 30},
	}
	pool := &DiagnosticsPool{Client: fc, Checker: checker, Workers: 1}
	key := client.ObjectKeyFromObject(box)

	// Optimistic lock conflict must prevent clobbering the concurrent Preempted condition.
	pool.processItem(t.Context(), diagnosticsWorkItem{key: key, uid: box.UID, pod: pod})
	after := &devpilotv1alpha1.DevBox{}
	if err := fc.Get(t.Context(), key, after); err != nil {
		t.Fatal(err)
	}
	if conditionOf(after, ConditionPreempted) == nil {
		t.Fatalf("concurrent ConditionPreempted was clobbered: %+v", after.Status.Conditions)
	}
	if _, has := pool.lastSampled.Get(key); has {
		t.Fatal("expected lastSampled entry to be cleared on conflict so next sample retries cleanly")
	}

	// Non-Running / deleted DevBox removes entry from boundedLRU instead of leaking.
	pool.lastSampled.Set(key, time.Now())
	after.Status.Phase = devpilotv1alpha1.PhaseStopped
	if err := fc.Status().Update(t.Context(), after); err != nil {
		t.Fatal(err)
	}
	pool.processItem(t.Context(), diagnosticsWorkItem{key: key, uid: box.UID, pod: pod})
	if _, has := pool.lastSampled.Get(key); has {
		t.Fatal("expected lastSampled entry deleted when DevBox is no longer Running")
	}

	// NotFound DevBox also clears lastSampled.
	missingKey := types.NamespacedName{Namespace: polishNS, Name: "deleted-box"}
	pool.lastSampled.Set(missingKey, time.Now())
	pool.processItem(t.Context(), diagnosticsWorkItem{key: missingKey, uid: "gone", pod: pod})
	if _, has := pool.lastSampled.Get(missingKey); has {
		t.Fatal("expected lastSampled entry deleted on NotFound")
	}
}

func TestHasActiveRestoreOperationSkipsNewDevBoxAndUsesIndex(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	var listCalls atomic.Int32
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithIndex(&devpilotv1alpha1.DevBoxOperation{}, indexActiveOpByDevBox, func(obj client.Object) []string {
			op, ok := obj.(*devpilotv1alpha1.DevBoxOperation)
			if !ok || op.Status.Phase == devpilotv1alpha1.OperationPhaseSucceeded || op.Status.Phase == devpilotv1alpha1.OperationPhaseFailed {
				return nil
			}
			return []string{op.Spec.DevBoxName}
		}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*devpilotv1alpha1.DevBoxOperationList); ok {
					listCalls.Add(1)
				}
				return c.List(ctx, list, opts...)
			},
		}).
		Build()

	r := &DevBoxReconciler{
		Client:        fc,
		APIReader:     fc,
		Scheme:        s,
		UseFieldIndex: true,
		Config:        Config{DefaultRootDiskStorageClass: testStorageClassNVMe},
	}

	// Brand-new DevBox (Phase == "" && RootDiskPVC == ""): ensureRootDisk issues 0 DevBoxOperation List calls.
	newBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "brand-new", Namespace: polishNS, UID: types.UID("uid-new-1")},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
	}
	if _, err := r.ensureRootDisk(t.Context(), newBox); err != nil {
		t.Fatalf("ensureRootDisk(brand-new) error = %v", err)
	}
	if got := listCalls.Load(); got != 0 {
		t.Fatalf("brand-new DevBox issued %d DevBoxOperation List calls, want 0", got)
	}

	// Existing DevBox with cached active RestoreRootDisk: cache index hit returns true with 1 indexed List and 0 APIReader fallback.
	existingBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "restoring-box", Namespace: polishNS, UID: types.UID("uid-old-1")},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
		Status:     devpilotv1alpha1.DevBoxStatus{Phase: devpilotv1alpha1.PhaseStopped, RootDiskPVC: "restoring-box-rootdisk"},
	}
	op := &devpilotv1alpha1.DevBoxOperation{
		ObjectMeta: metav1.ObjectMeta{Name: "op-restore", Namespace: polishNS},
		Spec: devpilotv1alpha1.DevBoxOperationSpec{
			DevBoxName:   existingBox.Name,
			Type:         devpilotv1alpha1.OperationTypeRestoreRootDisk,
			SnapshotName: polishSnapshotName,
		},
		Status: devpilotv1alpha1.DevBoxOperationStatus{Phase: devpilotv1alpha1.OperationPhaseRunning},
	}
	if err := fc.Create(t.Context(), op); err != nil {
		t.Fatal(err)
	}
	var apiReaderLists atomic.Int32
	r.APIReader = fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			apiReaderLists.Add(1)
			return c.List(ctx, list, opts...)
		},
	}).Build()

	active, err := r.hasActiveRestoreOperation(t.Context(), existingBox)
	if err != nil || !active {
		t.Fatalf("hasActiveRestoreOperation(cached hit) = (%v, %v), want (true, nil)", active, err)
	}
	if apiReaderLists.Load() != 0 {
		t.Fatalf("expected 0 APIReader List calls on cached index hit, got %d", apiReaderLists.Load())
	}
}

func TestRouteMetadataCacheNegativeCaching(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		sshGatewayGVK.GroupVersion(),
		gatewayGVK.GroupVersion(),
	})
	mapper.Add(sshGatewayGVK, meta.RESTScopeNamespace)
	mapper.Add(gatewayGVK, meta.RESTScopeNamespace)

	var cmGets, sshGWGets, tcpGWGets atomic.Int32
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithRESTMapper(mapper).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				switch obj.(type) {
				case *corev1.ConfigMap:
					cmGets.Add(1)
				case *unstructured.Unstructured:
					if obj.GetObjectKind().GroupVersionKind() == sshGatewayGVK {
						sshGWGets.Add(1)
					} else if obj.GetObjectKind().GroupVersionKind() == gatewayGVK {
						tcpGWGets.Add(1)
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	r := &DevBoxReconciler{
		Client:    fc,
		APIReader: fc,
		Scheme:    s,
		Config: Config{
			SSHGatewayTrustedKeys: types.NamespacedName{Namespace: "gw", Name: "missing-keys"},
			AccessSSHGateway:      types.NamespacedName{Namespace: "gw", Name: "missing-ssh"},
			AccessTCPGateway:      types.NamespacedName{Namespace: "gw", Name: "missing-tcp"},
		},
	}

	for range 5 {
		if _, err := r.gatewayTrustedKeys(t.Context()); !apierrors.IsNotFound(err) {
			t.Fatalf("gatewayTrustedKeys(missing) err = %v, want NotFound", err)
		}
		if addr, err := r.sshGatewayAddress(t.Context()); err != nil || addr != "" {
			t.Fatalf("sshGatewayAddress(missing) = (%q, %v), want (\"\", nil)", addr, err)
		}
		if info := r.tcpGatewayEndpointInfo(t.Context()); info.host != "" || info.port != 0 {
			t.Fatalf("tcpGatewayEndpointInfo(missing) = %+v, want empty", info)
		}
	}
	if cmGets.Load() != 1 || sshGWGets.Load() != 1 || tcpGWGets.Load() != 1 {
		t.Fatalf("negative cache GET counts = (cm=%d, sshGW=%d, tcpGW=%d), want (1, 1, 1)",
			cmGets.Load(), sshGWGets.Load(), tcpGWGets.Load())
	}
}

func TestOutputBufferBoundedCapacity(t *testing.T) {
	t.Parallel()

	var buf outputBuffer
	chunk := bytes.Repeat([]byte("a"), 1000)
	for range 200 {
		if _, err := buf.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	tail := bytes.Repeat([]byte("z"), 64*1024)
	if _, err := buf.Write(tail); err != nil {
		t.Fatal(err)
	}
	if len(buf.data) != 2048 {
		t.Fatalf("len(buf.data) = %d, want 2048", len(buf.data))
	}
	if cap(buf.data) > 4096 {
		t.Fatalf("cap(buf.data) = %d, want <= 4096", cap(buf.data))
	}
	if buf.String() != strings.Repeat("z", 2048) {
		t.Fatalf("unexpected outputBuffer tail content")
	}
}

func TestImagePrewarmSecurityAndObservedGen(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	otherMirror := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-ipw-pull-team-a-cred",
			Namespace: polishPrewarmNS,
			Labels:    map[string]string{LabelManagedBy: ValueManagedBy, LabelImagePrewarm: "other-ipw"},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"other.io":{"username":"u","password":"p"}}}`)},
	}
	opRegSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: polishRegSecret, Namespace: polishPrewarmNS},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"operator.io":{"username":"op","password":"secret"}}}`)},
	}
	opaqueSameNS := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "controller-tls", Namespace: polishPrewarmNS},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{"tls-key": []byte("private")},
	}
	cachedNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "cached-node", Labels: map[string]string{overhaulLabelPool: testTplLabelGPU}},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			Images:     []corev1.ContainerImage{{Names: []string{pinnedImageRef(testUbuntuImage, overhaulDigest)}}},
		},
	}

	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(otherMirror, opRegSecret, opaqueSameNS, cachedNode).
		WithStatusSubresource(&devpilotv1alpha1.ImagePrewarm{}).
		Build()

	r := &ImagePrewarmReconciler{
		Client:    fc,
		APIReader: fc,
		Scheme:    s,
		Config: Config{
			InitImage:        testInitImage,
			PrewarmNamespace: polishPrewarmNS,
			RegistrySecret:   polishRegSecret,
		},
		Images: benchImageResolver{info: ImageInfo{ImageRef: testUbuntuImage, Digest: overhaulDigest}},
	}

	// Same-namespace (prewarmNS) forbidden secrets must be rejected.
	for _, secName := range []string{otherMirror.Name, polishRegSecret, opaqueSameNS.Name} {
		ipw := &devpilotv1alpha1.ImagePrewarm{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-same-ns", UID: types.UID("uid-bad-same")},
			Spec: devpilotv1alpha1.ImagePrewarmSpec{
				Image:            testUbuntuImage,
				ImagePullSecrets: []devpilotv1alpha1.PrewarmSecretReference{{Name: secName}},
			},
		}
		if err := r.validatePrewarmPullSecrets(t.Context(), ipw, polishPrewarmNS); err == nil {
			t.Fatalf("validatePrewarmPullSecrets allowed forbidden prewarmNS secret %q", secName)
		}
		if _, err := r.syncPrewarmPullSecrets(t.Context(), ipw, polishPrewarmNS); err == nil {
			t.Fatalf("syncPrewarmPullSecrets allowed forbidden prewarmNS secret %q", secName)
		}
	}

	// prewarmKeychain must NOT implicitly load prewarmNS/RegistrySecret.
	emptyIPW := &devpilotv1alpha1.ImagePrewarm{ObjectMeta: metav1.ObjectMeta{Name: "no-creds"}}
	kc := r.prewarmKeychain(t.Context(), emptyIPW, polishPrewarmNS)
	opRef, _ := name.ParseReference("operator.io/private/img:v1")
	if auth, err := kc.Resolve(opRef.Context()); err != nil || auth != authn.Anonymous {
		t.Fatalf("prewarmKeychain unexpectedly resolved operator RegistrySecret: (%v, %v)", auth, err)
	}

	// Forbidden wildcard toleration marks ImagePrewarm Degraded (TolerationForbidden).
	badTolIPW := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-tol", Generation: 1, Finalizers: []string{PrewarmFinalizer}},
		Spec: devpilotv1alpha1.ImagePrewarmSpec{
			Image:       testUbuntuImage,
			PinImage:    true,
			Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
		},
	}
	if err := fc.Create(t.Context(), badTolIPW); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: badTolIPW.Name}}); err != nil {
		t.Fatalf("Reconcile(bad-tol) returned error = %v, want terminal Degraded", err)
	}
	gotBadTol := &devpilotv1alpha1.ImagePrewarm{}
	if err := fc.Get(t.Context(), types.NamespacedName{Name: badTolIPW.Name}, gotBadTol); err != nil {
		t.Fatal(err)
	}
	if gotBadTol.Status.Phase != devpilotv1alpha1.ImagePrewarmPhaseDegraded {
		t.Fatalf("bad-tol phase = %q, want Degraded", gotBadTol.Status.Phase)
	}
	if cond := meta.FindStatusCondition(gotBadTol.Status.Conditions, ConditionReady); cond == nil || cond.Reason != "TolerationForbidden" {
		t.Fatalf("bad-tol Ready condition = %+v, want TolerationForbidden", cond)
	}

	// ObservedGeneration must NOT advance on pull-secret validation failure when all nodes already cache image.
	obsIPW := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{Name: "obs-gen-test", Generation: 2, Finalizers: []string{PrewarmFinalizer}},
		Spec: devpilotv1alpha1.ImagePrewarmSpec{
			Image:            testUbuntuImage,
			NodeSelector:     map[string]string{overhaulLabelPool: testTplLabelGPU},
			ImagePullSecrets: []devpilotv1alpha1.PrewarmSecretReference{{Name: polishRegSecret}},
		},
		Status: devpilotv1alpha1.ImagePrewarmStatus{
			ObservedGeneration: 1,
			ResolvedDigest:     overhaulDigest,
		},
	}
	if err := fc.Create(t.Context(), obsIPW); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: obsIPW.Name}}); err == nil {
		t.Fatal("expected first Reconcile with forbidden pull secret to fail")
	}
	gotObs := &devpilotv1alpha1.ImagePrewarm{}
	if err := fc.Get(t.Context(), types.NamespacedName{Name: obsIPW.Name}, gotObs); err != nil {
		t.Fatal(err)
	}
	if gotObs.Status.ObservedGeneration == 2 {
		t.Fatalf("ObservedGeneration advanced to 2 despite PullSecretSyncFailed")
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: obsIPW.Name}}); err == nil {
		t.Fatal("expected retry Reconcile to keep rejecting forbidden pull secret")
	}
}

func TestImagePrewarmPinSteadyStateAndEdgeCases(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	validSameNS := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pull", Namespace: polishPrewarmNS},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"shared.io":{"username":"s","password":"p"}}}`)},
	}
	cachedNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "cached-node", Labels: map[string]string{overhaulLabelPool: testTplLabelGPU}},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			Images:     []corev1.ContainerImage{{Names: []string{pinnedImageRef(testUbuntuImage, overhaulDigest)}}},
		},
	}
	unrelatedNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "cpu-node", Labels: map[string]string{overhaulLabelPool: "cpu"}},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}

	var secretGets atomic.Int32
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(validSameNS, cachedNode, unrelatedNode).
		WithStatusSubresource(&devpilotv1alpha1.ImagePrewarm{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					secretGets.Add(1)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	r := &ImagePrewarmReconciler{
		Client:    fc,
		APIReader: fc,
		Scheme:    s,
		Config: Config{
			InitImage:        testInitImage,
			PrewarmNamespace: polishPrewarmNS,
			RegistrySecret:   polishRegSecret,
		},
		Images: benchImageResolver{info: ImageInfo{ImageRef: testUbuntuImage, Digest: overhaulDigest}},
	}

	// PinImage=true steady-state (Completed, !genChanged) performs 0 Secret GETs.
	pinIPW := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{Name: "pin-steady", UID: types.UID("uid-pin"), Generation: 1, Finalizers: []string{PrewarmFinalizer}},
		Spec: devpilotv1alpha1.ImagePrewarmSpec{
			Image:            testUbuntuImage,
			NodeSelector:     map[string]string{overhaulLabelPool: testTplLabelGPU},
			PinImage:         true,
			ImagePullSecrets: []devpilotv1alpha1.PrewarmSecretReference{{Name: validSameNS.Name}},
		},
		Status: devpilotv1alpha1.ImagePrewarmStatus{
			ObservedGeneration: 1,
			ResolvedDigest:     overhaulDigest,
			Phase:              devpilotv1alpha1.ImagePrewarmPhaseCompleted,
		},
	}
	if err := fc.Create(t.Context(), pinIPW); err != nil {
		t.Fatal(err)
	}
	sentinelPod, err := r.buildPrewarmPod(pinIPW, polishPrewarmNS, cachedNode.Name, pinnedImageRef(testUbuntuImage, overhaulDigest), []corev1.LocalObjectReference{{Name: validSameNS.Name}})
	if err != nil {
		t.Fatal(err)
	}
	sentinelPod.Status.Phase = corev1.PodRunning
	if err := fc.Create(t.Context(), sentinelPod); err != nil {
		t.Fatal(err)
	}
	beforeSecretGets := secretGets.Load()
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: pinIPW.Name}}); err != nil {
		t.Fatalf("Reconcile(pin-steady) error = %v", err)
	}
	if got := secretGets.Load() - beforeSecretGets; got != 0 {
		t.Fatalf("steady-state PinImage=true issued %d Secret GETs, want 0", got)
	}

	// podMatchesPrewarmSpec detects pull-secret & toleration edits via AnnotationSpecHash.
	if !podMatchesPrewarmSpec(sentinelPod, pinIPW, pinnedImageRef(testUbuntuImage, overhaulDigest)) {
		t.Fatal("expected sentinelPod to match unchanged spec")
	}
	editedIPW := pinIPW.DeepCopy()
	editedIPW.Spec.Tolerations = []corev1.Toleration{{Key: testTplLabelGPU, Operator: corev1.TolerationOpExists}}
	if podMatchesPrewarmSpec(sentinelPod, editedIPW, pinnedImageRef(testUbuntuImage, overhaulDigest)) {
		t.Fatal("expected podMatchesPrewarmSpec=false after editing Tolerations")
	}

	// requestsForNode ignores unrelated CPU node for GPU-selected ImagePrewarm.
	if reqs := r.requestsForNode(t.Context(), unrelatedNode); slices.ContainsFunc(reqs, func(req ctrl.Request) bool {
		return req.Name == pinIPW.Name
	}) {
		t.Fatalf("requestsForNode(cpu-node) unexpectedly enqueued GPU ImagePrewarm %s", pinIPW.Name)
	}

	// evaluateNoopNode deletes an active Running pod when node already caches the image.
	activePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "active-noop", Namespace: polishPrewarmNS},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if err := fc.Create(t.Context(), activePod); err != nil {
		t.Fatal(err)
	}
	var counts prewarmCounts
	var pending []string
	if err := r.evaluateNoopNode(t.Context(), cachedNode.Name, activePod, true, &counts, &pending); err != nil {
		t.Fatalf("evaluateNoopNode(cached+Running) error = %v", err)
	}
	if err := fc.Get(t.Context(), client.ObjectKeyFromObject(activePod), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected active pod on cached node to be deleted, got %v", err)
	}

	// launchPrewarmPods detects foreign pod on AlreadyExists and marks Degraded (ResourceConflict).
	foreignIPW := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{Name: "foreign-conflict", UID: types.UID("uid-fc")},
		Spec:       devpilotv1alpha1.ImagePrewarmSpec{Image: testUbuntuImage},
	}
	foreignPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: prewarmPodName(foreignIPW.Name, cachedNode.Name), Namespace: polishPrewarmNS},
	}
	if err := fc.Create(t.Context(), foreignPod); err != nil {
		t.Fatal(err)
	}
	_, launchErr := r.launchPrewarmPods(t.Context(), foreignIPW, polishPrewarmNS, []string{cachedNode.Name}, pinnedImageRef(testUbuntuImage, overhaulDigest), nil, 0)
	if !errors.Is(launchErr, errPrewarmResourceConflict) {
		t.Fatalf("launchPrewarmPods(foreign pod) err = %v, want errPrewarmResourceConflict", launchErr)
	}
	if cond := meta.FindStatusCondition(foreignIPW.Status.Conditions, ConditionReady); cond == nil || cond.Reason != reasonResourceConflict {
		t.Fatalf("foreign pod conflict condition = %+v, want ResourceConflict", cond)
	}
}

func TestDevBoxPullSecretsBuildNSLabelCheckAndPrepullUnblock(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	unlabeledBuildNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: polishNS + BuildNamespaceSuffixDefault}}
	buildSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: polishRegSecret, Namespace: unlabeledBuildNS.Name},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"build-only.io":{"username":"bot","password":"pw"}}}`)},
	}
	managedSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "polish-managed-secret",
			Namespace: polishNS,
			Labels:    map[string]string{LabelManagedBy: ValueManagedBy},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"managed.io":{"username":"m","password":"p"}}}`)},
	}

	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(unlabeledBuildNS, buildSecret, managedSecret).Build()
	r := &DevBoxReconciler{
		Client:    fc,
		APIReader: fc,
		Scheme:    s,
		Config: Config{
			InitImage:                   testInitImage,
			RegistrySecret:              polishRegSecret,
			BuildNamespaceSuffix:        BuildNamespaceSuffixDefault,
			DefaultRootDiskStorageClass: testStorageClassNVMe,
		},
	}

	// imagePullSecrets referencing managed secrets fails validateExtraVolumes and is filtered out defensively.
	for _, badSec := range []string{"box-hostkey", polishRegSecret, managedSecret.Name} {
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: polishBoxName, Namespace: polishNS, UID: types.UID("uid-ps-1")},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image:            testUbuntuImage,
				ImagePullSecrets: []corev1.LocalObjectReference{{Name: badSec}},
			},
		}
		if err := r.validateExtraVolumes(t.Context(), box); err == nil {
			t.Fatalf("validateExtraVolumes allowed managed imagePullSecret %q", badSec)
		}
		if got := r.effectiveImagePullSecrets(t.Context(), box); len(got) != 0 {
			t.Fatalf("effectiveImagePullSecrets did not filter managed secret %q: %+v", badSec, got)
		}
	}

	// imageKeychain must NOT read <ns>-build/RegistrySecret when namespace lacks ownership labels.
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: polishBoxName, Namespace: polishNS, UID: types.UID("uid-ps-2")},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
	}
	ref, _ := name.ParseReference("build-only.io/proj/img:v1")
	if auth, err := r.imageKeychain(t.Context(), box).Resolve(ref.Context()); err != nil || auth != authn.Anonymous {
		t.Fatalf("imageKeychain read from unlabeled build namespace: (%v, %v)", auth, err)
	}
	// Labeling the build namespace with managed-by + project-namespace permits reading it.
	unlabeledBuildNS.Labels = map[string]string{LabelManagedBy: ValueManagedBy, LabelProjectNS: polishNS}
	if err := fc.Update(t.Context(), unlabeledBuildNS); err != nil {
		t.Fatal(err)
	}
	if auth, err := r.imageKeychain(t.Context(), box).Resolve(ref.Context()); err != nil || auth == authn.Anonymous {
		t.Fatalf("imageKeychain failed on properly labeled build namespace: (%v, %v)", auth, err)
	}

	// buildPrepullPod rejects forbidden tolerations before creating prepull pods.
	badTolBox := box.DeepCopy()
	badTolBox.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	if _, err := r.buildPrepullPod(t.Context(), badTolBox, ImageInfo{ImageRef: testUbuntuImage, Digest: overhaulDigest}); err == nil {
		t.Fatal("buildPrepullPod unexpectedly allowed wildcard toleration")
	}

	// Retained failed prepull pod unblocks immediately when user sets prepull: Never or removes GPUs.
	gpuBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "unblock-pp", Namespace: polishNS, UID: types.UID("uid-unblock")},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{GPUResourceName: apiresource.MustParse("1")},
			},
			Scheduling: devpilotv1alpha1.DevBoxScheduling{Prepull: devpilotv1alpha1.PrepullPolicyAlways},
		},
	}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: overhaulDigest, TotalSizeBytes: 30 << 30}
	failedPrepull, err := r.buildPrepullPod(t.Context(), gpuBox, info)
	if err != nil {
		t.Fatal(err)
	}
	failedPrepull.Status.Phase = corev1.PodFailed
	if err := fc.Create(t.Context(), failedPrepull); err != nil {
		t.Fatal(err)
	}

	gpuBox.Spec.Scheduling.Prepull = devpilotv1alpha1.PrepullPolicyNever
	ready, _, err := r.reconcilePrepull(t.Context(), gpuBox, info, imageCacheSummary{})
	if err != nil || !ready {
		t.Fatalf("reconcilePrepull(prepull=Never) = (%v, %v), want (true, nil)", ready, err)
	}
	if getErr := fc.Get(t.Context(), client.ObjectKeyFromObject(failedPrepull), &corev1.Pod{}); !apierrors.IsNotFound(getErr) {
		t.Fatalf("expected retained failed prepull pod deleted when prepull switched to Never, got %v", getErr)
	}
}

func TestEffectiveAllowedInternalRegistriesAndNormalizeHost(t *testing.T) {
	t.Parallel()

	cfg := Config{
		AllowedInternalRegistries: []string{polishHarborHost},
		AllowedImageRegistries:    []string{"ghcr.io/scclabs", "docker.io/library", "nvcr.io/nvidia", "*.public.example.com"},
		CommitAllowedRepositories: []string{"ghcr.io/{namespace}/"},
		InitImage:                 "ghcr.io/scclabs/devbox-init:v1",
		CommitImage:               "registry.devbox-system.svc.cluster.local:5000/devbox-commit:v1",
	}
	got := cfg.EffectiveAllowedInternalRegistries()
	for _, forbidden := range []string{"ghcr.io", "docker.io", "nvcr.io", "*.public.example.com"} {
		if slices.Contains(got, forbidden) {
			t.Fatalf("EffectiveAllowedInternalRegistries leaked public/wildcard host %q: %v", forbidden, got)
		}
	}
	if !slices.Contains(got, polishHarborHost) || !slices.Contains(got, "registry.devbox-system.svc.cluster.local:5000") {
		t.Fatalf("EffectiveAllowedInternalRegistries = %v, missing explicit internal or cluster-local host", got)
	}

	// Private IP literal in InitImage is permitted; loopback/link-local are rejected.
	cfgIP := Config{
		InitImage:   "10.243.147.247:5000/devbox/init:v1",
		CommitImage: "169.254.169.254/evil/commit:v1",
	}
	gotIP := cfgIP.EffectiveAllowedInternalRegistries()
	if !slices.Equal(gotIP, []string{"10.243.147.247:5000"}) {
		t.Fatalf("EffectiveAllowedInternalRegistries(IP) = %v, want [10.243.147.247:5000]", gotIP)
	}

	// normalizeRegistryHost strips trailing dots with and without ports.
	cases := map[string]string{
		"registry.example.com.":                  "registry.example.com",
		"https://registry.example.com.:5000/v2/": "registry.example.com:5000",
		"docker.io.":                             name.DefaultRegistry,
		"registry-1.docker.io.":                  name.DefaultRegistry,
	}
	for in, want := range cases {
		if actual := normalizeRegistryHost(in); actual != want {
			t.Errorf("normalizeRegistryHost(%q) = %q, want %q", in, actual, want)
		}
	}
}

func TestReleaseRetentionReclaimTrashRollbackOnForbiddenAndPartialFailure(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: polishBoxName, Namespace: polishNS, UID: types.UID("uid-ret-rb")},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			Image:        testUbuntuImage,
			Docker:       &devpilotv1alpha1.DockerSpec{Enabled: true},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:         devpilotv1alpha1.PhaseStopped,
			RootDiskPVC:   polishBoxName + RootDiskPVCSuffix,
			DockerDiskPVC: polishBoxName + DockerDiskPVCSuffix,
		},
	}
	rootPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: polishBoxName + RootDiskPVCSuffix, Namespace: polishNS},
	}
	dockerPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: polishBoxName + DockerDiskPVCSuffix, Namespace: polishNS},
	}
	if err := controllerutil.SetControllerReference(box, rootPVC, s); err != nil {
		t.Fatal(err)
	}
	if err := controllerutil.SetControllerReference(box, dockerPVC, s); err != nil {
		t.Fatal(err)
	}

	// Case 1: Delete returns 403 Forbidden (e.g. concurrent deletionProtection) -> BOTH PVCs must be rolled back.
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(box, rootPVC, dockerPVC).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*devpilotv1alpha1.DevBox); ok {
					return apierrors.NewForbidden(schema.GroupResource{Group: "devbox.scclabs.dev", Resource: "devboxes"}, obj.GetName(), errors.New("deletionProtection enabled"))
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	r := &DevBoxReconciler{
		Client:    fc,
		APIReader: fc,
		Scheme:    s,
		Config:    Config{RetentionReclaim: ReclaimTrash},
	}
	if err := r.releaseRetention(t.Context(), box, time.Now().UTC()); err == nil {
		t.Fatal("expected releaseRetention to return error on Forbidden delete")
	}
	for _, pvcName := range []string{rootPVC.Name, dockerPVC.Name} {
		got := &corev1.PersistentVolumeClaim{}
		if err := fc.Get(t.Context(), types.NamespacedName{Namespace: polishNS, Name: pvcName}, got); err != nil {
			t.Fatal(err)
		}
		if !metav1.IsControlledBy(got, box) {
			t.Fatalf("PVC %s lost owner reference after Forbidden delete rollback", pvcName)
		}
		if got.Labels[r.Config.EffectiveRetentionTrashLabel()] != "" {
			t.Fatalf("PVC %s retained trash label after rollback: %+v", pvcName, got.Labels)
		}
	}

	// Case 2: Second moveToTrash fails -> first trashed PVC must be rolled back.
	fc2 := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(box, rootPVC, dockerPVC).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if obj.GetName() == dockerPVC.Name {
					return apierrors.NewServiceUnavailable("transient patch error on docker PVC")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r2 := &DevBoxReconciler{Client: fc2, APIReader: fc2, Scheme: s, Config: Config{RetentionReclaim: ReclaimTrash}}
	if err := r2.releaseRetention(t.Context(), box, time.Now().UTC()); err == nil {
		t.Fatal("expected error when second moveToTrash fails")
	}
	gotRoot := &corev1.PersistentVolumeClaim{}
	if err := fc2.Get(t.Context(), types.NamespacedName{Namespace: polishNS, Name: rootPVC.Name}, gotRoot); err != nil {
		t.Fatal(err)
	}
	if !metav1.IsControlledBy(gotRoot, box) || gotRoot.Labels[r2.Config.EffectiveRetentionTrashLabel()] != "" {
		t.Fatalf("root PVC was not rolled back after docker PVC trash failure: owners=%+v labels=%+v", gotRoot.OwnerReferences, gotRoot.Labels)
	}
}

func TestDevBoxCommitErrorClassificationTerminalSyncAndOptimisticRebase(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)

	// Legacy SecretTypeDockercfg must be rejected consistently.
	legacyDockercfg := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: polishRegSecret, Namespace: polishNS},
		Type:       corev1.SecretTypeDockercfg,
		Data:       map[string][]byte{corev1.DockerConfigKey: []byte(`{}`)},
	}
	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(legacyDockercfg).Build()
	rec := &DevBoxCommitReconciler{
		Client:    fc,
		APIReader: fc,
		Scheme:    s,
		Config: Config{
			RegistrySecret:                 polishRegSecret,
			BuildNamespaceSuffix:           BuildNamespaceSuffixDefault,
			CommitAllowLegacyProjectSecret: true,
		},
	}
	if _, err := rec.readRegistryCredential(t.Context(), polishNS, polishNS+BuildNamespaceSuffixDefault); !errors.Is(err, errRegistryCredentialPermanent) {
		t.Fatalf("readRegistryCredential(dockercfg) err = %v, want errRegistryCredentialPermanent", err)
	}

	// syncFreshTerminalStatus must check APIReader when Phase=="" if CommitFinalizer is set or forceCheck=true.
	terminalServer := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: "c-term", Namespace: polishNS, Finalizers: []string{CommitFinalizer}},
		Status:     devpilotv1alpha1.DevBoxCommitStatus{Phase: devpilotv1alpha1.CommitPhaseFailed, Message: "permanent"},
	}
	fcTerm := fake.NewClientBuilder().WithScheme(s).WithObjects(terminalServer).Build()
	recTerm := &DevBoxCommitReconciler{Client: fcTerm, APIReader: fcTerm, Scheme: s}
	staleCached := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: "c-term", Namespace: polishNS, Finalizers: []string{CommitFinalizer}},
	}
	terminal, err := recTerm.syncFreshTerminalStatus(t.Context(), staleCached, false)
	if err != nil || !terminal || staleCached.Status.Phase != devpilotv1alpha1.CommitPhaseFailed {
		t.Fatalf("syncFreshTerminalStatus(cached empty + finalizer) = (%v, %v, phase=%q), want (true, nil, Failed)",
			terminal, err, staleCached.Status.Phase)
	}

	// Transient 503 on rootDiskClaim in ensureSourceSnapshot must return retryable error (NOT mark Failed).
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: polishBoxName, Namespace: polishNS, UID: types.UID("uid-c-1")},
	}
	commit := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: "c-transient", Namespace: polishNS},
		Spec:       devpilotv1alpha1.DevBoxCommitSpec{DevBoxName: box.Name},
	}
	fc503 := fake.NewClientBuilder().WithScheme(s).WithObjects(box, commit).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
				return apierrors.NewServiceUnavailable("etcd timeout")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	rec503 := &DevBoxCommitReconciler{Client: fc503, APIReader: fc503, Scheme: s}
	_, _, snapErr := rec503.ensureSourceSnapshot(t.Context(), commit, box, nil, "snapclass", devpilotv1alpha1.CommitModeOnlineSnapshot)
	if snapErr == nil || errors.Is(snapErr, errCommitTerminal) || commit.Status.Phase == devpilotv1alpha1.CommitPhaseFailed {
		t.Fatalf("transient 503 on rootDiskClaim should retry, got err=%v phase=%q", snapErr, commit.Status.Phase)
	}

	// True NotFound on rootDiskClaim in ensureClonePVC must fail permanently with RootDiskMissing.
	fcMissing := fake.NewClientBuilder().WithScheme(s).WithObjects(box, commit).Build()
	recMissing := &DevBoxCommitReconciler{Client: fcMissing, APIReader: fcMissing, Scheme: s}
	_, _, cloneErr := recMissing.ensureClonePVC(t.Context(), commit, box, polishNS, "snap-1", devpilotv1alpha1.CommitModeOnlineSnapshot)
	if !errors.Is(cloneErr, errCommitTerminal) || commit.Status.Phase != devpilotv1alpha1.CommitPhaseFailed {
		t.Fatalf("missing root disk in ensureClonePVC should fail permanently, got err=%v phase=%q", cloneErr, commit.Status.Phase)
	}

	// scheduleRebase uses optimistic lock (retries on 409 Conflict) and calls OnDevBoxPatched.
	var patchedBox *devpilotv1alpha1.DevBox
	var conflictOnce atomic.Bool
	fcRebase := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(box).
		WithStatusSubresource(box).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if conflictOnce.CompareAndSwap(false, true) {
					live := &devpilotv1alpha1.DevBox{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err == nil {
						live.Status.Message = "concurrent status change"
						_ = c.Status().Update(ctx, live)
					}
				}
				return c.Status().Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	recRebase := &DevBoxCommitReconciler{
		Client:          fcRebase,
		APIReader:       fcRebase,
		Scheme:          s,
		OnDevBoxPatched: func(b *devpilotv1alpha1.DevBox) { patchedBox = b.DeepCopy() },
	}
	suffix := recRebase.scheduleRebase(t.Context(), commit, "registry.example.com/proj/app:v2")
	if !strings.Contains(suffix, "will rebase onto it") || patchedBox == nil || patchedBox.Status.PendingRebaseImage != "registry.example.com/proj/app:v2" {
		t.Fatalf("scheduleRebase after optimistic conflict retry = (%q, patched=%+v)", suffix, patchedBox)
	}
}

func TestDevBoxOperationTemplateRestoreRetrySafetyAndRVFence(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	snapMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{snapshotv1.SchemeGroupVersion})
	snapMapper.Add(snapshotv1.SchemeGroupVersion.WithKind("VolumeSnapshot"), meta.RESTScopeNamespace)

	tpl := &devpilotv1alpha1.DevBoxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "large-disk-tpl"},
		Spec: devpilotv1alpha1.DevBoxTemplateSpec{
			Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
				Image: testUbuntuImage,
				RootDisk: &devpilotv1alpha1.RootDiskSpec{
					Size:             apiresource.MustParse("200Gi"),
					StorageClassName: "fast-nvme",
				},
			},
		},
	}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: polishBoxName, Namespace: polishNS, UID: types.UID("uid-op-tpl")},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			TemplateRef:  &devpilotv1alpha1.DevBoxTemplateRef{Name: tpl.Name},
		},
		Status: devpilotv1alpha1.DevBoxStatus{Phase: devpilotv1alpha1.PhaseStopped},
	}
	restoreSize := apiresource.MustParse("150Gi")
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: polishSnapshotName, Namespace: polishNS},
		Status:     &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true), RestoreSize: &restoreSize},
	}
	restoreOp := &devpilotv1alpha1.DevBoxOperation{
		ObjectMeta: metav1.ObjectMeta{Name: "op-tpl-restore", Namespace: polishNS},
		Spec: devpilotv1alpha1.DevBoxOperationSpec{
			DevBoxName:   box.Name,
			Type:         devpilotv1alpha1.OperationTypeRestoreRootDisk,
			SnapshotName: snap.Name,
		},
	}

	// Inject a transient failure on the final op status patch (Succeeded) to prove retry safety!
	var failSucceededPatchOnce atomic.Bool
	var fencedBox *devpilotv1alpha1.DevBox
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithRESTMapper(snapMapper).
		WithObjects(tpl, box, snap, restoreOp).
		WithStatusSubresource(box, restoreOp).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if opObj, ok := obj.(*devpilotv1alpha1.DevBoxOperation); ok && opObj.Status.Phase == devpilotv1alpha1.OperationPhaseSucceeded {
					if failSucceededPatchOnce.CompareAndSwap(false, true) {
						return apierrors.NewServiceUnavailable("transient op status patch failure")
					}
				}
				return c.Status().Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	opRec := &DevBoxOperationReconciler{
		Client:          fc,
		APIReader:       fc,
		Scheme:          s,
		OnDevBoxPatched: func(b *devpilotv1alpha1.DevBox) { fencedBox = b.DeepCopy() },
	}
	opKey := client.ObjectKeyFromObject(restoreOp)

	// Attempt 1: resolves template (200Gi + fast-nvme), creates restored PVC, patches box.Status.Phase=Pending, then fails op status patch transiently.
	if _, err := opRec.Reconcile(t.Context(), ctrl.Request{NamespacedName: opKey}); err == nil {
		t.Fatal("expected Attempt 1 to return injected transient status patch error")
	}
	if fencedBox == nil || fencedBox.Status.Phase != devpilotv1alpha1.PhasePending {
		t.Fatalf("expected OnDevBoxPatched with PhasePending, got %+v", fencedBox)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := fc.Get(t.Context(), types.NamespacedName{Namespace: polishNS, Name: box.Name + RootDiskPVCSuffix}, pvc); err != nil {
		t.Fatalf("expected restored PVC: %v", err)
	}
	if gotSize := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; gotSize.Cmp(apiresource.MustParse("200Gi")) != 0 {
		t.Fatalf("restored PVC size = %s, want 200Gi from DevBoxTemplate", gotSize.String())
	}
	if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != "fast-nvme" {
		t.Fatalf("restored PVC storageClassName = %v, want fast-nvme from DevBoxTemplate", pvc.Spec.StorageClassName)
	}

	// Attempt 2 (retry): box is now PhasePending; retry must succeed instead of failing with DevBoxNotStopped!
	if _, err := opRec.Reconcile(t.Context(), ctrl.Request{NamespacedName: opKey}); err != nil {
		t.Fatalf("Attempt 2 retry error = %v", err)
	}
	afterOp := &devpilotv1alpha1.DevBoxOperation{}
	if err := fc.Get(t.Context(), opKey, afterOp); err != nil {
		t.Fatal(err)
	}
	if afterOp.Status.Phase != devpilotv1alpha1.OperationPhaseSucceeded {
		t.Fatalf("RestoreRootDisk retry phase = %q (msg=%q), want Succeeded", afterOp.Status.Phase, afterOp.Status.Message)
	}

	// Waiting on a terminating PVC returns RequeueAfter == requeueWhileOperationBusy (no deadlock).
	now := metav1.Now()
	termPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "term-box-rootdisk",
			Namespace:         polishNS,
			Finalizers:        []string{"kubernetes.io/pvc-protection"},
			DeletionTimestamp: &now,
		},
	}
	termBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "term-box", Namespace: polishNS, UID: types.UID("uid-term")},
		Status:     devpilotv1alpha1.DevBoxStatus{Phase: devpilotv1alpha1.PhaseStopped},
	}
	if err := controllerutil.SetControllerReference(termBox, termPVC, s); err != nil {
		t.Fatal(err)
	}
	fcTerm := fake.NewClientBuilder().WithScheme(s).WithObjects(termBox, termPVC).Build()
	opRecTerm := &DevBoxOperationReconciler{Client: fcTerm, APIReader: fcTerm, Scheme: s}
	termOp := &devpilotv1alpha1.DevBoxOperation{ObjectMeta: metav1.ObjectMeta{Name: "op-term", Namespace: polishNS}}
	_, waitRes, done, err := opRecTerm.replaceRootDiskPVC(t.Context(), termOp, termBox, termBox, termPVC.Name, polishSnapshotName, "")
	if err != nil || !done || waitRes.RequeueAfter != requeueWhileOperationBusy {
		t.Fatalf("replaceRootDiskPVC(terminating) = (res=%+v, done=%v, err=%v), want RequeueAfter=%v",
			waitRes, done, err, requeueWhileOperationBusy)
	}

	// DevBoxReconciler.reconcileRunning refreshes live.Status when live.ResourceVersion != box.ResourceVersion.
	liveBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "rv-refresh", Namespace: polishNS, UID: types.UID("uid-rv"), ResourceVersion: "200", Generation: 2},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateRunning,
			Image:        testUbuntuImage,
			RootDisk:     devpilotv1alpha1.RootDiskSpec{Size: apiresource.MustParse("20Gi"), StorageClassName: testStorageClassNVMe},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:              devpilotv1alpha1.PhasePending,
			PendingRebaseImage: polishRebaseImage,
		},
	}
	staleBox := liveBox.DeepCopy()
	staleBox.ResourceVersion = "100"
	staleBox.Status = devpilotv1alpha1.DevBoxStatus{
		Phase:             devpilotv1alpha1.PhaseRunning,
		PodName:           "rv-refresh",
		ActiveImage:       testUbuntuImage,
		ActiveImageDigest: overhaulDigest,
	}
	boundPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "rv-refresh-rootdisk", Namespace: polishNS},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	fcRV := fake.NewClientBuilder().WithScheme(s).WithObjects(liveBox, boundPVC).Build()
	devRec := &DevBoxReconciler{
		Client:    fcRV,
		APIReader: fcRV,
		Scheme:    s,
		Config:    Config{InitImage: testInitImage, DefaultRootDiskStorageClass: testStorageClassNVMe},
		Images:    benchImageResolver{info: ImageInfo{ImageRef: polishRebaseImage, Digest: overhaulDigest}},
	}
	if _, err := devRec.reconcileRunning(t.Context(), staleBox, boundPVC, nil); err != nil {
		t.Fatalf("reconcileRunning(stale RV refresh) error = %v", err)
	}
	if staleBox.Status.PendingRebaseImage != polishRebaseImage {
		t.Fatalf("reconcileRunning did not refresh PendingRebaseImage from live: %+v", staleBox.Status)
	}
	createdPod := &corev1.Pod{}
	if err := fcRV.Get(t.Context(), types.NamespacedName{Namespace: polishNS, Name: liveBox.Name + PodSuffix}, createdPod); err != nil {
		t.Fatalf("expected rebase pod created: %v", err)
	}
	if createdPod.Annotations[devpilotv1alpha1.AnnotationOverlayReset] != annotationValueTrue {
		t.Fatalf("expected rebase pod to carry overlay reset annotation, got %+v", createdPod.Annotations)
	}
}

func TestDevBoxOperationResetAndRestartRetrySafety(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	cases := []struct {
		name     string
		opType   devpilotv1alpha1.OperationType
		boxPhase devpilotv1alpha1.DevBoxPhase
		desired  devpilotv1alpha1.DesiredState
	}{
		{"ResetRootDisk", devpilotv1alpha1.OperationTypeResetRootDisk, devpilotv1alpha1.PhaseStopped, devpilotv1alpha1.DesiredStateStopped},
		{"Restart", devpilotv1alpha1.OperationTypeRestart, devpilotv1alpha1.PhaseRunning, devpilotv1alpha1.DesiredStateRunning},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			box := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{Name: "retry-" + strings.ToLower(tc.name), Namespace: polishNS, UID: types.UID("uid-" + tc.name)},
				Spec:       devpilotv1alpha1.DevBoxSpec{DesiredState: tc.desired, Image: testUbuntuImage},
				Status:     devpilotv1alpha1.DevBoxStatus{Phase: tc.boxPhase},
			}
			op := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "op-" + strings.ToLower(tc.name), Namespace: polishNS},
				Spec:       devpilotv1alpha1.DevBoxOperationSpec{DevBoxName: box.Name, Type: tc.opType},
			}
			var failOnce atomic.Bool
			fc := fake.NewClientBuilder().
				WithScheme(s).
				WithObjects(box, op).
				WithStatusSubresource(box, op).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if opObj, ok := obj.(*devpilotv1alpha1.DevBoxOperation); ok && opObj.Status.Phase == devpilotv1alpha1.OperationPhaseSucceeded {
							if failOnce.CompareAndSwap(false, true) {
								return apierrors.NewServiceUnavailable("transient patch failure")
							}
						}
						return c.Status().Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			rec := &DevBoxOperationReconciler{Client: fc, APIReader: fc, Scheme: s}
			opKey := client.ObjectKeyFromObject(op)
			if _, err := rec.Reconcile(t.Context(), ctrl.Request{NamespacedName: opKey}); err == nil {
				t.Fatalf("%s attempt 1 expected injected error", tc.name)
			}
			if _, err := rec.Reconcile(t.Context(), ctrl.Request{NamespacedName: opKey}); err != nil {
				t.Fatalf("%s attempt 2 retry error = %v", tc.name, err)
			}
			after := &devpilotv1alpha1.DevBoxOperation{}
			if err := fc.Get(t.Context(), opKey, after); err != nil {
				t.Fatal(err)
			}
			if after.Status.Phase != devpilotv1alpha1.OperationPhaseSucceeded {
				t.Fatalf("%s retry phase = %q (msg=%q), want Succeeded", tc.name, after.Status.Phase, after.Status.Message)
			}
		})
	}
}
