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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

func reviewTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("clientgoscheme: %v", err)
	}
	if err := devpilotv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("devbox scheme: %v", err)
	}
	return s
}

func TestWakeProxyStripsAuthorizationHeaderFromBackend(t *testing.T) {
	s := reviewTestScheme(t)
	const portWeb = "web"
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "webbox", Namespace: testNamespaceTeamA, UID: "uid-web"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateRunning,
			Image:        testUbuntuImage,
			Access: devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				Ports:    []devpilotv1alpha1.DevBoxPort{{Name: portWeb, Port: 8080, Protocol: ProtocolHTTP}},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			Conditions: []metav1.Condition{{
				Type:   ConditionReady,
				Status: metav1.ConditionTrue,
			}},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(box).Build()

	var leakedAuth string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()
	backendAddr := strings.TrimPrefix(backend.URL, "http://")

	srv := &WakeServer{
		Client:              cl,
		AuthToken:           "super-secret-wake-token",
		AuthTokenNamespaces: []string{testNamespaceTeamA},
		AccessDomain:        testAccessDomain,
		BackendDialTarget:   func(string, string, int32) string { return backendAddr },
	}
	srv.SyncDevBoxHostIndex(box)
	host := publishedHost(box, portWeb, testAccessDomain)

	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/api", nil)
	req.Host = host
	req.Header.Set("Authorization", "Bearer super-secret-wake-token")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if leakedAuth != "" {
		t.Fatalf("wake proxy leaked Authorization header %q to tenant backend", leakedAuth)
	}
}

func TestWakeBackgroundBrowserRequestEnforcesAutoWake(t *testing.T) {
	s := reviewTestScheme(t)
	const portWeb = "web"
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "private-box", Namespace: testNamespaceTeamA, UID: "uid-priv"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateRunning,
			Image:        testUbuntuImage,
			Access: devpilotv1alpha1.DevBoxAccess{
				AutoWake: false,
				Ports:    []devpilotv1alpha1.DevBoxPort{{Name: portWeb, Port: 8080, Protocol: ProtocolHTTP}},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			Conditions: []metav1.Condition{{
				Type:   ConditionReady,
				Status: metav1.ConditionTrue,
			}},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(box).Build()

	var backendHit atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		backendHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	backendAddr := strings.TrimPrefix(backend.URL, "http://")

	srv := &WakeServer{
		Client:            cl,
		AccessDomain:      testAccessDomain,
		BackendDialTarget: func(string, string, int32) string { return backendAddr },
	}
	srv.SyncDevBoxHostIndex(box)
	host := publishedHost(box, portWeb, testAccessDomain)

	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/secret", nil)
	req.Host = host
	req.Header.Set("Sec-Fetch-Mode", "cors")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d body=%s, want 403 Forbidden", rec.Code, rec.Body.String())
	}
	if backendHit.Load() {
		t.Fatal("background browser request bypassed autoWake: false and hit backend")
	}
}

func TestWakeSemaphoreReleasedBeforeProxyingStream(t *testing.T) {
	s := reviewTestScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "stream-box", Namespace: testNamespaceTeamA, UID: "uid-stream"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			Image:        testUbuntuImage,
			Access: devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				Ports:    []devpilotv1alpha1.DevBoxPort{{Name: testPortAPI, Port: 8080, Protocol: ProtocolHTTP}},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{Phase: devpilotv1alpha1.PhaseStopped},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(box).WithObjects(box).Build()

	inBackend := make(chan struct{})
	releaseBackend := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(inBackend)
		<-releaseBackend
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	backendAddr := strings.TrimPrefix(backend.URL, "http://")

	srv := &WakeServer{
		Client:            cl,
		AccessDomain:      testAccessDomain,
		MaxConcurrency:    1,
		PollInterval:      10 * time.Millisecond,
		StopCooldown:      -1,
		BackendDialTarget: func(string, string, int32) string { return backendAddr },
	}
	srv.SyncDevBoxHostIndex(box)
	host := publishedHost(box, testPortAPI, testAccessDomain)

	// Mark Ready shortly after wake triggers.
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			cur := &devpilotv1alpha1.DevBox{}
			if err := cl.Get(context.Background(), client.ObjectKeyFromObject(box), cur); err == nil &&
				cur.Spec.DesiredState == devpilotv1alpha1.DesiredStateRunning {
				cur.Status.Phase = devpilotv1alpha1.PhaseRunning
				cur.Status.Conditions = []metav1.Condition{{Type: ConditionReady, Status: metav1.ConditionTrue}}
				_ = cl.Status().Update(context.Background(), cur)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	done := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+"/stream", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		done <- rec.Code
	}()

	select {
	case <-inBackend:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for wake proxy to reach backend")
	}
	// While the proxied stream is still active inside backend, the single wake
	// semaphore slot must already be free.
	if used := len(srv.semaphore()); used != 0 {
		t.Fatalf("wake semaphore still held during proxyToBackend: len=%d, want 0", used)
	}
	close(releaseBackend)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("proxied wake response = %d, want 200", code)
	}
}

func TestWakeScopedTokensTransientErrorNotCachedFullTTL(t *testing.T) {
	s := reviewTestScheme(t)
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "wake-scoped", Namespace: DefaultPrewarmNamespace},
		Data:       map[string][]byte{testNamespaceTeamA: []byte("tok-a")},
	}
	var failRead atomic.Bool
	failRead.Store(true)
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(sec).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if failRead.Load() {
				return errors.New("transient apiserver hiccup")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()

	srv := &WakeServer{
		Client:                      cl,
		ScopedTokensSecretName:      "wake-scoped",
		ScopedTokensSecretNamespace: DefaultPrewarmNamespace,
		ScopedTokensRefreshInterval: time.Hour,
	}
	if got := srv.scopedTokensFor(context.Background()); got != nil {
		t.Fatalf("expected fail-closed nil on error, got %v", got)
	}
	if srv.scopedLoaded {
		t.Fatal("transient error must not mark scopedLoaded=true for full 1h TTL")
	}
	// Once the short error backoff expires and API recovers, tokens load cleanly.
	failRead.Store(false)
	srv.scopedErrUntil = time.Now().Add(-time.Second)
	got := srv.scopedTokensFor(context.Background())
	if got[testNamespaceTeamA] != "tok-a" {
		t.Fatalf("expected recovered scoped token, got %v", got)
	}
}

func TestMeteringKeepsSegmentOpenOnFailedPhaseWithLivePodAndRotatesOnResize(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Minute)
	t2 := t1.Add(20 * time.Minute)

	smallPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "meter-gpu-box", Namespace: testNamespaceTeamA},
		Spec: corev1.PodSpec{
			NodeName: "meter-node-1",
			Containers: []corev1.Container{{
				Name: MainContainerName,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "meter-gpu-box", Namespace: testNamespaceTeamA},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateRunning,
			Lifecycle: devpilotv1alpha1.DevBoxLifecycle{
				IdleShutdownMinutes:   30,
				MaxRunDurationMinutes: 60,
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:    devpilotv1alpha1.PhaseRunning,
			NodeName: "meter-node-1",
		},
	}

	r := &DevBoxReconciler{}
	r.settleMeteringWithPod(context.Background(), box, smallPod, t0)
	if box.Status.ActiveSegment == nil || box.Status.ActiveSegment.ID != 1 {
		t.Fatalf("expected segment 1 open, got %+v", box.Status.ActiveSegment)
	}

	// Simulate spec validation failure setting PhaseFailed while pod stays Running.
	box.Status.Phase = devpilotv1alpha1.PhaseFailed
	r.settleMeteringWithPod(context.Background(), box, smallPod, t1)
	if box.Status.ActiveSegment == nil || box.Status.ActiveSegment.ID != 1 {
		t.Fatalf("PhaseFailed with live running pod must NOT close active segment, got %+v", box.Status.ActiveSegment)
	}
	if wake := automationWakeWithPod(box, smallPod, t1, r.Config); wake <= 0 {
		t.Fatalf("automationWakeWithPod must remain active on PhaseFailed with live pod, got %v", wake)
	}

	// Simulate in-place resize to 8 GPUs on node-2 while Running: segment must rotate.
	bigPod := smallPod.DeepCopy()
	bigPod.Spec.NodeName = "node-2"
	bigPod.Spec.Containers[0].Resources.Limits[corev1.ResourceName("nvidia.com/gpu")] = resource.MustParse("8")
	box.Status.Phase = devpilotv1alpha1.PhaseRunning
	box.Status.NodeName = "node-2"
	r.settleMeteringWithPod(context.Background(), box, bigPod, t2)
	if box.Status.ActiveSegment == nil || box.Status.ActiveSegment.ID != 2 {
		t.Fatalf("expected segment rotated to ID 2 after resize, got %+v", box.Status.ActiveSegment)
	}
	if gotGPU := box.Status.ActiveSegment.Resources[corev1.ResourceName("nvidia.com/gpu")]; gotGPU.Cmp(resource.MustParse("8")) != 0 {
		t.Fatalf("rotated segment GPU = %v, want 8", gotGPU)
	}
	if box.Status.TotalUsageSeconds != int64((30 * time.Minute).Seconds()) {
		t.Fatalf("TotalUsageSeconds = %d, want 1800", box.Status.TotalUsageSeconds)
	}
}

func TestHandleDeletionPersistsClosedMeteringAndRespectsDeletionProtection(t *testing.T) {
	s := reviewTestScheme(t)
	now := metav1.Now()
	tStart := metav1.NewTime(now.Add(-5 * time.Minute))

	// Case 1: Deletion blocked by deletionProtection finalizer must NOT close metering.
	protectedBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "prot-box",
			Namespace:         testNamespaceTeamA,
			Finalizers:        []string{DeletionProtectionFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Lifecycle: devpilotv1alpha1.DevBoxLifecycle{DeletionProtection: new(true)},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			ActiveSegment: &devpilotv1alpha1.UsageSegment{
				ID:        1,
				StartTime: tStart,
			},
		},
	}
	cl1 := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(protectedBox).WithObjects(protectedBox).Build()
	r1 := &DevBoxReconciler{Client: cl1, APIReader: cl1, Scheme: s}
	if err := r1.handleDeletion(context.Background(), client.ObjectKeyFromObject(protectedBox), protectedBox); err != nil {
		t.Fatalf("handleDeletion(protected): %v", err)
	}
	if protectedBox.Status.ActiveSegment == nil {
		t.Fatal("handleDeletion closed ActiveSegment even though DeletionProtectionFinalizer blocks deletion")
	}

	// Case 2: Unprotected box with an external finalizer persists ActiveSegment=nil to etcd.
	deletingBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "del-box",
			Namespace:         testNamespaceTeamA,
			Finalizers:        []string{"example.com/hold"},
			DeletionTimestamp: &now,
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			ActiveSegment: &devpilotv1alpha1.UsageSegment{
				ID:        1,
				StartTime: tStart,
			},
		},
	}
	cl2 := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(deletingBox).WithObjects(deletingBox).Build()
	r2 := &DevBoxReconciler{Client: cl2, APIReader: cl2, Scheme: s}
	if err := r2.handleDeletion(context.Background(), client.ObjectKeyFromObject(deletingBox), deletingBox); err != nil {
		t.Fatalf("handleDeletion(deleting): %v", err)
	}
	stored := &devpilotv1alpha1.DevBox{}
	if err := cl2.Get(context.Background(), client.ObjectKeyFromObject(deletingBox), stored); err != nil {
		t.Fatalf("get stored box: %v", err)
	}
	if stored.Status.ActiveSegment != nil {
		t.Fatalf("expected persisted ActiveSegment=nil in etcd, got %+v", stored.Status.ActiveSegment)
	}
	if stored.Status.TotalUsageSeconds <= 0 {
		t.Fatalf("expected persisted TotalUsageSeconds > 0, got %d", stored.Status.TotalUsageSeconds)
	}
}

func TestEffectiveImagePullSecretsAndKeychainCheckTargetImageScope(t *testing.T) {
	const regSecName = "op-shared-reg"
	s := reviewTestScheme(t)
	regSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: regSecName, Namespace: testNamespaceTeamA},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"cr.example.com":{"auth":"dXNlcjpwYXNz"}}}`)},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(regSecret).Build()
	r := &DevBoxReconciler{
		Client:    cl,
		APIReader: cl,
		Scheme:    s,
		Config: Config{
			RegistrySecret:            regSecName,
			CommitAllowedRepositories: []string{"cr.example.com/{namespace}/"},
		},
	}

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "b1", Namespace: testNamespaceTeamA},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: "cr.example.com/team-a/base:v1"},
	}
	// Cross-tenant rebase target must NOT receive shared-reg.
	if got := r.effectiveImagePullSecretsForImage(context.Background(), box, "cr.example.com/team-b/secret:v1"); len(got) != 0 {
		t.Fatalf("cross-tenant image received shared RegistrySecret: %+v", got)
	}
	// Same-tenant rebase from public spec.image MUST receive shared-reg.
	pubBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "b2", Namespace: testNamespaceTeamA},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
	}
	got := r.effectiveImagePullSecretsForImage(context.Background(), pubBox, "cr.example.com/team-a/committed:v1")
	if len(got) != 1 || got[0].Name != regSecName {
		t.Fatalf("same-tenant rebase image pullSecrets = %+v, want [%s]", got, regSecName)
	}
}

func TestExternalEgressRulesDropsAllowedCIDRCoveredByBlockedCIDR(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.99")
	cfg := Config{
		TenantNetPolBlockedCIDRs: []string{"10.20.0.0/16"},
		TenantNetPolAllowedInternalCIDRs: []string{
			"10.20.1.0/24",       // subnet of blocked /16 -> must be dropped
			"10.96.0.99/32",      // exact KUBERNETES_SERVICE_HOST -> must be dropped
			"169.254.169.254/32", // subnet of IMDS 169.254.0.0/16 -> must be dropped
			alibabaMetadataCIDR,  // exact Alibaba IMDS -> must be dropped
			"10.30.0.0/16",       // safe internal network -> must be kept
		},
	}
	rules := externalEgressRules(cfg)
	for _, rule := range rules {
		for _, peer := range rule.To {
			if peer.IPBlock == nil {
				continue
			}
			switch peer.IPBlock.CIDR {
			case "10.20.1.0/24", "10.96.0.99/32", "169.254.169.254/32", alibabaMetadataCIDR:
				t.Fatalf("blocked/sensitive CIDR %q was re-opened in egress peers", peer.IPBlock.CIDR)
			}
		}
	}
}

func TestEnsureWakeReferenceGrantScalesPast16Namespaces(t *testing.T) {
	s := reviewTestScheme(t)
	rm := meta.NewDefaultRESTMapper([]schema.GroupVersion{referenceGrantGVK.GroupVersion()})
	rm.Add(referenceGrantGVK, meta.RESTScopeNamespace)
	cl := fake.NewClientBuilder().WithScheme(s).WithRESTMapper(rm).Build()

	r := &DevBoxReconciler{
		Client:    cl,
		APIReader: cl,
		Scheme:    s,
		Config: Config{
			WakeServiceName:      "wake-svc",
			WakeServiceNamespace: DefaultPrewarmNamespace,
		},
	}

	for i := range 20 {
		ns := fmt.Sprintf("tenant-%02d", i)
		if err := r.ensureWakeReferenceGrant(context.Background(), ns); err != nil {
			t.Fatalf("ensureWakeReferenceGrant(%s): %v", ns, err)
		}
	}
	longNS := strings.Repeat("a", 60)
	if err := r.ensureWakeReferenceGrant(context.Background(), longNS); err != nil {
		t.Fatalf("ensureWakeReferenceGrant(longNS): %v", err)
	}
	if name := wakeReferenceGrantNameForNamespace(longNS); len(name) > 63 {
		t.Fatalf("long grant name exceeds 63 chars: %d (%s)", len(name), name)
	}

	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   referenceGrantGVK.Group,
		Version: referenceGrantGVK.Version,
		Kind:    referenceGrantGVK.Kind + "List",
	})
	if err := cl.List(context.Background(), list, client.InNamespace(DefaultPrewarmNamespace)); err != nil {
		t.Fatalf("list ReferenceGrants: %v", err)
	}
	if len(list.Items) != 21 {
		t.Fatalf("got %d per-namespace ReferenceGrants, want 21", len(list.Items))
	}
}

func TestDevBoxRoutePredicateDetectsSecurityAnnotationChanges(t *testing.T) {
	pred := devBoxRoutePredicate()
	oldObj := &unstructured.Unstructured{}
	oldObj.SetAnnotations(map[string]string{
		AnnotationVisibility:                "private",
		devpilotv1alpha1.AnnotationAuthMode: "basic",
	})
	newObj := oldObj.DeepCopy()
	newObj.SetAnnotations(map[string]string{
		AnnotationVisibility: "public",
	})
	if !pred.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}) {
		t.Fatal("devBoxRoutePredicate must reconcile when visibility/auth annotations are tampered with")
	}
}

func TestPortAuthSecretNameNoPortPrefixCollisionAndColdCachePrunes(t *testing.T) {
	const (
		portWeb = "web"
		boxName = "portauth-box"
	)
	a := portAuthSecretName("app-port", portWeb)
	b := portAuthSecretName("app", "port-web")
	if a == b {
		t.Fatalf("portAuthSecretName collision: both produced %q", a)
	}

	// Cold cache must still prune stale managed secrets even when len(keep) > 0.
	s := reviewTestScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: boxName, Namespace: testNamespaceTeamA, UID: "uid-pa"},
	}
	keepSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      portAuthSecretName(boxName, portWeb),
			Namespace: testNamespaceTeamA,
			Labels: map[string]string{
				LabelManagedBy:                        ValueManagedBy,
				LabelDevBoxName:                       boxName,
				devpilotv1alpha1.LabelAuthManaged:     annotationValueTrue,
				devpilotv1alpha1.LabelAuthCredentials: annotationValueTrue,
			},
		},
		Data: map[string][]byte{
			portAuthKeyUsername: []byte("devbox"),
			portAuthKeyPassword: []byte("pw"),
			portAuthKeyHTPasswd: []byte("devbox:$2a$04$x"),
		},
	}
	staleSec := keepSec.DeepCopy()
	staleSec.Name = portAuthSecretName(boxName, "old")
	_ = controllerutil.SetControllerReference(box, keepSec, s)
	_ = controllerutil.SetControllerReference(box, staleSec, s)

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(box, keepSec, staleSec).Build()
	r := &DevBoxReconciler{Client: cl, APIReader: cl, Scheme: s}

	// Populate cache via ensurePortAuthSecret on a cold cache.
	_, managed, err := r.ensurePortAuthSecret(context.Background(), box, devpilotv1alpha1.DevBoxPort{
		Name: portWeb,
		Port: 8080,
		Auth: &devpilotv1alpha1.DevBoxPortAuth{Mode: devpilotv1alpha1.PortAuthModeBasic},
	})
	if err != nil || !managed {
		t.Fatalf("ensurePortAuthSecret: managed=%v err=%v", managed, err)
	}
	if err := r.prunePortAuthSecrets(context.Background(), box, []string{keepSec.Name}); err != nil {
		t.Fatalf("prunePortAuthSecrets: %v", err)
	}
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(staleSec), &corev1.Secret{}); err == nil {
		t.Fatal("stale managed port auth Secret was NOT pruned on cold cache")
	}
}

func TestTemplateDefaultsPreservePinnedImageStorageClassAndMirrorRaisedGPU(t *testing.T) {
	tpl := &devpilotv1alpha1.DevBoxTemplateDefaults{
		Image: "nvcr.io/nvidia/pytorch:25.08",
		Resources: &corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:                    resource.MustParse("4"),
				corev1.ResourceMemory:                 resource.MustParse("16Gi"),
				corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
			},
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:                    resource.MustParse("4"),
				corev1.ResourceMemory:                 resource.MustParse("16Gi"),
				corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
			},
		},
		RootDisk: &devpilotv1alpha1.RootDiskSpec{StorageClassName: "new-sc"},
		Access: &devpilotv1alpha1.DevBoxAccess{
			Ports: []devpilotv1alpha1.DevBoxPort{{
				Name: testPortAPI,
				Port: 8080,
				Auth: &devpilotv1alpha1.DevBoxPortAuth{Mode: devpilotv1alpha1.PortAuthModeBasic},
			}},
		},
	}

	box := &devpilotv1alpha1.DevBox{
		Spec: devpilotv1alpha1.DevBoxSpec{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:                    resource.MustParse("8"),
					corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("2"),
				},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			ActiveImage:       "nvcr.io/nvidia/pytorch:24.08",
			ActiveImageDigest: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
			RootDiskPVC:       "box-rootdisk",
		},
	}
	eff := applyDevBoxTemplateDefaults(box, tpl)
	if eff.Spec.Image != "" {
		t.Fatalf("pinned box must not inherit updated template image, got %q", eff.Spec.Image)
	}
	if eff.Spec.RootDisk.StorageClassName != "" {
		t.Fatalf("bound rootdisk must not inherit updated template storageClassName, got %q", eff.Spec.RootDisk.StorageClassName)
	}
	if got := eff.Spec.Resources.Requests[corev1.ResourceName("nvidia.com/gpu")]; got.Cmp(resource.MustParse("2")) != 0 {
		t.Fatalf("raised GPU limit must mirror into request, got %v", got)
	}
	if got := eff.Spec.Resources.Requests[corev1.ResourceCPU]; got.Cmp(resource.MustParse("8")) != 0 {
		t.Fatalf("raised CPU limit over Guaranteed template must mirror into request, got %v", got)
	}
	// Mutating eff port Auth must not mutate template's shared Auth pointer.
	eff.Spec.Access.Ports[0].Auth.Mode = devpilotv1alpha1.PortAuthModeBearer
	if tpl.Access.Ports[0].Auth.Mode != devpilotv1alpha1.PortAuthModeBasic {
		t.Fatal("mergeTemplatePorts aliased template DevBoxPortAuth pointer")
	}
}

func TestDiagnosticsMateriallyChangedIgnoresSubsecondOOMDiff(t *testing.T) {
	ts := time.Date(2026, 12, 24, 13, 49, 33, 482917312, time.UTC)
	secOnly := metav1.NewTime(ts.Truncate(time.Second))
	prev := &devpilotv1alpha1.DevBoxDiagnostics{
		RootDiskPercent:    10,
		RootDiskUsedBytes:  1024,
		RootDiskTotalBytes: 10240,
		OOMKills:           1,
		LastOOMAt:          &secOnly,
	}
	st := initroot.RuntimeState{
		RootDiskPercent: 10,
		RootDiskUsed:    1024,
		RootDiskTotal:   10240,
		OOMKills:        1,
		LastOOMAt:       ts,
	}
	if diagnosticsMateriallyChanged(prev, st) {
		t.Fatal("sub-second LastOOMAt difference must not trigger steady-state diagnostics PATCH")
	}
}

func TestPublishedEndpointsIPv6Formatting(t *testing.T) {
	if got := publishedSSHEndpoint("user-1", "2001:db8::1"); got != "ssh://user-1@[2001:db8::1]" {
		t.Fatalf("publishedSSHEndpoint(bare IPv6) = %q", got)
	}
	if got := publishedTCPEndpoint("[2001:db8::1]", 9000); got != "tcp://[2001:db8::1]:9000" {
		t.Fatalf("publishedTCPEndpoint(bracketed IPv6, port) = %q", got)
	}
	if got := publishedTCPEndpoint("[2001:db8::1]", 0); got != "tcp://[2001:db8::1]" {
		t.Fatalf("publishedTCPEndpoint(bracketed IPv6, 0) = %q", got)
	}
}

func TestValidateExtraVolumesRejectsZeroMemoryEmptyDirAndHugePages(t *testing.T) {
	r := &DevBoxReconciler{}
	zero := resource.MustParse("0")
	neg := resource.MustParse("-1Gi")
	cases := []struct {
		name string
		vol  devpilotv1alpha1.DevBoxVolume
	}{
		{
			name: "memory-zero-sizeLimit",
			vol: devpilotv1alpha1.DevBoxVolume{
				Name:      "ram",
				MountPath: "/ram",
				EmptyDir:  &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &zero},
			},
		},
		{
			name: "hugepages",
			vol: devpilotv1alpha1.DevBoxVolume{
				Name:      "hp",
				MountPath: "/hp",
				EmptyDir:  &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumHugePages},
			},
		},
		{
			name: "negative-sizeLimit",
			vol: devpilotv1alpha1.DevBoxVolume{
				Name:      "neg",
				MountPath: "/neg",
				EmptyDir:  &corev1.EmptyDirVolumeSource{SizeLimit: &neg},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			box := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: testNamespaceTeamA},
				Spec:       devpilotv1alpha1.DevBoxSpec{Volumes: []devpilotv1alpha1.DevBoxVolume{tc.vol}},
			}
			if err := r.validateExtraVolumes(context.Background(), box); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestRecordRVFenceDoesNotRegress(t *testing.T) {
	r := &DevBoxReconciler{}
	box := &devpilotv1alpha1.DevBox{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns"}}
	box.ResourceVersion = "105"
	r.recordRVFence(box)
	box.ResourceVersion = "104"
	r.recordRVFence(box)
	if !r.rvFenceStale(client.ObjectKeyFromObject(box), "104") {
		t.Fatal("recordRVFence regressed fence from 105 down to 104")
	}
}

func TestCommitTerminationMessageReadsLiveAPIReaderAndPropagatesError(t *testing.T) {
	s := reviewTestScheme(t)
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "c1-build", Namespace: testNamespaceTeamA, UID: "job-uid"}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "c1-build-pod",
			Namespace: testNamespaceTeamA,
			Labels:    map[string]string{batchv1.JobNameLabel: job.Name},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: CommitContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{Message: `{"manifestDigest":"sha256:abc"}`},
				},
			}},
		},
	}
	_ = controllerutil.SetControllerReference(job, pod, s)

	staleCache := fake.NewClientBuilder().WithScheme(s).WithObjects(job).Build()
	liveReader := fake.NewClientBuilder().WithScheme(s).WithObjects(job, pod).Build()
	r := &DevBoxCommitReconciler{Client: staleCache, APIReader: liveReader, Scheme: s}

	msg, err := r.terminationMessage(context.Background(), job)
	if err != nil {
		t.Fatalf("terminationMessage: %v", err)
	}
	if msg == "" {
		t.Fatal("expected live APIReader termination message despite stale cache")
	}
}

func TestCommitInProgressYieldsToNewerActiveCommit(t *testing.T) {
	const boxName = "commit-box-1"
	s := reviewTestScheme(t)
	t0 := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	t1 := metav1.NewTime(t0.Add(time.Minute))
	olderPending := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: "commit-a", Namespace: testNamespaceTeamA, CreationTimestamp: t0},
		Spec:       devpilotv1alpha1.DevBoxCommitSpec{DevBoxName: boxName},
		Status:     devpilotv1alpha1.DevBoxCommitStatus{Phase: devpilotv1alpha1.CommitPhasePending},
	}
	newerBuilding := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: "commit-b", Namespace: testNamespaceTeamA, CreationTimestamp: t1},
		Spec:       devpilotv1alpha1.DevBoxCommitSpec{DevBoxName: boxName},
		Status:     devpilotv1alpha1.DevBoxCommitStatus{Phase: devpilotv1alpha1.CommitPhaseBuilding},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(olderPending, newerBuilding).Build()
	r := &DevBoxCommitReconciler{Client: cl, APIReader: cl, Scheme: s}

	busy, err := r.commitInProgress(context.Background(), olderPending)
	if err != nil || !busy {
		t.Fatalf("older Pending commit must yield to newer Building commit: busy=%v err=%v", busy, err)
	}
	busyB, err := r.commitInProgress(context.Background(), newerBuilding)
	if err != nil || busyB {
		t.Fatalf("already-Building commit must keep lock over Pending commit: busy=%v err=%v", busyB, err)
	}
}

func TestCommitNamespaceSecretModePropagatesCustomCAAndEffectiveInternalRegistries(t *testing.T) {
	s := reviewTestScheme(t)
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	const pemTypeCert = "CERTIFICATE"
	caPath := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: pemTypeCert, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}

	commit := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("c", 80), Namespace: testNamespaceTeamA, UID: "commit-uid"},
		Spec: devpilotv1alpha1.DevBoxCommitSpec{
			DevBoxName: "commit-ca-box",
			Destination: devpilotv1alpha1.CommitDestination{
				Repository: "harbor.harbor.svc:5000/team-a/app",
				Tags:       []string{"v1"},
			},
			Compression: devpilotv1alpha1.CompressionAuto,
		},
	}
	pushSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "reg-push", Namespace: testNamespaceTeamA},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(commit, pushSec).Build()
	r := &DevBoxCommitReconciler{
		Client:    cl,
		APIReader: cl,
		Scheme:    s,
		Config: Config{
			CommitPushAuthMode:   CommitPushAuthModeNamespaceSecret,
			RegistrySecret:       "reg-push",
			CommitRegistryCAFile: caPath,
			RegistryMirrors:      map[string]string{"quay.io": "harbor.harbor.svc:5000/proxy/quay.io"},
		},
	}
	cred, err := r.resolveCommitCredentials(context.Background(), commit, nil)
	if err != nil {
		t.Fatalf("resolveCommitCredentials: %v", err)
	}
	if !cred.HasCustomCA || cred.CASecret == "" {
		t.Fatalf("expected custom CA Secret in namespace-secret mode, got %+v", cred)
	}
	c := r.commitContainerWithCredentials(commit, nil, cred, "amd64", "harbor.harbor.svc:5000/proxy/quay.io/library/ubuntu:24.04")
	var foundCA, foundInternal bool
	for _, arg := range c.Args {
		if arg == "--registry-ca-file=/registry-ca/ca.crt" {
			foundCA = true
		}
		if strings.HasPrefix(arg, "--allowed-internal-registries=") && strings.Contains(arg, "harbor.harbor.svc:5000") {
			foundInternal = true
		}
	}
	if !foundCA {
		t.Fatalf("expected --registry-ca-file=/registry-ca/ca.crt in container args: %v", c.Args)
	}
	if !foundInternal {
		t.Fatalf("expected cluster-local mirror host in --allowed-internal-registries: %v", c.Args)
	}
}

func TestImagePrewarmBoundedLabelAndContainerFailureDetection(t *testing.T) {
	const prewarmContainer = "prewarm"
	longName := strings.Repeat("p", 100)
	if v := boundedPrewarmLabelValue(longName); len(v) > 63 {
		t.Fatalf("boundedPrewarmLabelValue len=%d (>63): %q", len(v), v)
	}

	pullErrPod := &corev1.Pod{
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  prewarmContainer,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reasonImagePullBackOff}},
			}},
		},
	}
	var counts prewarmCounts
	var pending []string
	evaluatePinnedNode("n1", pullErrPod, &counts, &pending)
	if counts.failed != 1 || counts.inProgress != 0 {
		t.Fatalf("ImagePullBackOff pinned pod counts=%+v, want failed=1", counts)
	}

	crashPod := &corev1.Pod{
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  prewarmContainer,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reasonCrashLoopBackOff}},
			}},
		},
	}
	counts = prewarmCounts{}
	evaluatePinnedNode("n2", crashPod, &counts, &pending)
	if counts.failed != 1 || counts.warmed != 0 {
		t.Fatalf("CrashLoopBackOff pinned pod counts=%+v, want failed=1 warmed=0", counts)
	}

	// A running pinImage sentinel Pod passed through TransformPod (production
	// informer cache transform) must still be recognized as warmed.
	runningPod := &corev1.Pod{
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  prewarmContainer,
				Ready: true,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}},
			}},
		},
	}
	transformedObj, err := TransformPod(runningPod)
	if err != nil {
		t.Fatalf("TransformPod: %v", err)
	}
	counts = prewarmCounts{}
	evaluatePinnedNode("n3", transformedObj.(*corev1.Pod), &counts, &pending)
	if counts.warmed != 1 || counts.inProgress != 0 || counts.failed != 0 {
		t.Fatalf("TransformPod + evaluatePinnedNode counts=%+v, want warmed=1", counts)
	}
}

func TestOperationRebaseRetryIdempotencyDoesNotReWipe(t *testing.T) {
	const boxName = "rebase-retry-box"
	s := reviewTestScheme(t)
	startTime := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: boxName, Namespace: testNamespaceTeamA, UID: "uid-rb"},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:              devpilotv1alpha1.PhaseRunning,
			ActiveImage:        testUbuntuImage,
			PendingRebaseImage: "",
		},
	}
	newPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              boxName,
			Namespace:         testNamespaceTeamA,
			CreationTimestamp: metav1.NewTime(startTime.Add(30 * time.Second)),
			Labels:            map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: boxName},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	_ = controllerutil.SetControllerReference(box, newPod, s)

	op := &devpilotv1alpha1.DevBoxOperation{
		ObjectMeta: metav1.ObjectMeta{Name: "op-rb", Namespace: testNamespaceTeamA},
		Spec: devpilotv1alpha1.DevBoxOperationSpec{
			DevBoxName:  boxName,
			Type:        devpilotv1alpha1.OperationTypeRebase,
			TargetImage: testUbuntuImage,
		},
		Status: devpilotv1alpha1.DevBoxOperationStatus{
			Phase:     devpilotv1alpha1.OperationPhaseRunning,
			StartTime: &startTime,
		},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(box, op).WithObjects(box, newPod, op).Build()
	r := &DevBoxOperationReconciler{Client: cl, APIReader: cl, Scheme: s}
	if _, err := r.executeRebase(context.Background(), op.DeepCopy(), op, box); err != nil {
		t.Fatalf("executeRebase retry: %v", err)
	}
	if op.Status.Phase != devpilotv1alpha1.OperationPhaseSucceeded {
		t.Fatalf("expected Succeeded on retry, got %q", op.Status.Phase)
	}
	// Verify post-StartTime rebased Pod was NOT deleted and PendingRebaseImage was NOT re-armed.
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(newPod), &corev1.Pod{}); err != nil {
		t.Fatalf("rebased post-StartTime Pod was unexpectedly deleted on retry: %v", err)
	}
	gotBox := &devpilotv1alpha1.DevBox{}
	_ = cl.Get(context.Background(), client.ObjectKeyFromObject(box), gotBox)
	if gotBox.Status.PendingRebaseImage != "" {
		t.Fatalf("PendingRebaseImage was re-armed on retry: %q", gotBox.Status.PendingRebaseImage)
	}
}
