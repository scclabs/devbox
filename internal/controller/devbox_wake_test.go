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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testWakeAddr        = ":8082"
	testWakeHealthzPath = "/healthz"
	testWakePathFmt     = "/wake/%s/%s"
	testWakePathValid   = "/wake/team-a/dev-1"
	testWakeSSHURI      = "ssh://dev-1-team-a@ssh.example.com:2222"
	testWakeWebURL      = "https://web-dev-1-team-a.dev.example.com/"
	testWakeReadyReason = "PodReady"
	testWakeReadyMsg    = "ready"
	testWakeNS          = "wake-ns"
	testWakePortName    = "web"
)

func decodeWakeResponse(t *testing.T, rec *httptest.ResponseRecorder) WakeResponse {
	t.Helper()
	var resp WakeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode WakeResponse (%q): %v", rec.Body.String(), err)
	}
	return resp
}

func TestParseWakeQuery(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodPost, testWakePathValid, nil)
	wait, timeout, err := parseWakeQuery(req)
	if err != nil || wait || timeout != defaultWakeTimeout {
		t.Fatalf("default parseWakeQuery() = (%v, %v, %v), want (false, %v, nil)", wait, timeout, err, defaultWakeTimeout)
	}

	req = httptest.NewRequest(http.MethodGet, testWakePathValid+"?wait=true&timeout=45s", nil)
	wait, timeout, err = parseWakeQuery(req)
	if err != nil || !wait || timeout != 45*time.Second {
		t.Fatalf("wait+timeout parseWakeQuery() = (%v, %v, %v), want (true, 45s, nil)", wait, timeout, err)
	}

	req = httptest.NewRequest(http.MethodPost, testWakePathValid+"?wait=true&timeout=900s", nil)
	wait, timeout, err = parseWakeQuery(req)
	if err != nil || !wait || timeout != maxWakeTimeout {
		t.Fatalf("clamped timeout parseWakeQuery() = (%v, %v, %v), want (true, %v, nil)", wait, timeout, err, maxWakeTimeout)
	}

	for _, badQuery := range []string{"?wait=maybe", "?timeout=0s", "?timeout=-5s", "?timeout=notaduration"} {
		badReq := httptest.NewRequest(http.MethodGet, testWakePathValid+badQuery, nil)
		if _, _, err := parseWakeQuery(badReq); err == nil {
			t.Fatalf("parseWakeQuery(%q) succeeded, want error", badQuery)
		}
	}
}

func TestWakeServerHealthzValidationAndConcurrency(t *testing.T) {
	t.Parallel()

	srv := NewWakeServer(nil, nil, testWakeAddr)
	if srv.NeedLeaderElection() {
		t.Fatal("WakeServer.NeedLeaderElection() = true, want false")
	}
	h := srv.Handler()

	// Healthz GET, HEAD, and disallowed POST.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testWakeHealthzPath, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != testWakeHealthzBody {
		t.Fatalf("GET /healthz = (%d, %q), want (200, ok\\n)", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, testWakeHealthzPath, nil))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD /healthz = (%d, %q), want (200, empty)", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, testWakeHealthzPath, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz = %d, want 405", rec.Code)
	}

	// Method not allowed on /wake (POST-only).
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, testWakePathValid, nil))
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
			t.Fatalf("%s /wake = (%d, Allow=%q), want (405, POST)", method, rec.Code, rec.Header().Get("Allow"))
		}
	}

	// Invalid DNS-1123 namespace / name rejected with 400.
	for _, badPath := range []string{
		"/wake/UPPER/dev-1",
		"/wake/bad_ns/dev-1",
		"/wake/team-a/BAD_NAME",
		"/wake/team-a/-leading-dash",
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, badPath, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s = %d, want 400", badPath, rec.Code)
		}
		body := decodeWakeResponse(t, rec)
		if !strings.Contains(body.Message, "invalid") {
			t.Fatalf("POST %s body = %+v, want invalid message", badPath, body)
		}
	}

	// Invalid query parameter rejected with 400.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, testWakePathValid+"?wait=invalid", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid query = %d, want 400", rec.Code)
	}

	// Concurrency semaphore returns 429 when full.
	limited := NewWakeServer(nil, nil, testWakeAddr)
	limited.MaxConcurrency = 1
	limited.semaphore() <- struct{}{}
	rec = httptest.NewRecorder()
	limited.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, testWakePathValid, nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("full semaphore = %d, want 429", rec.Code)
	}
	<-limited.semaphore()
}

func TestWakeServerStartAndShutdown(t *testing.T) {
	t.Parallel()

	for _, disabledAddr := range []string{"", "0"} {
		srv := NewWakeServer(nil, nil, disabledAddr)
		if err := srv.Start(t.Context()); err == nil {
			t.Fatalf("Start(%q) succeeded, want error", disabledAddr)
		}
	}

	srv := NewWakeServer(nil, nil, "127.0.0.1:0")
	runCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- srv.Start(runCtx)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start() returned unexpected error on graceful shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WakeServer.Start() did not exit after context cancellation")
	}
}

type countingWakeReader struct {
	client.Reader
	gets atomic.Int32
}

func (c *countingWakeReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets.Add(1)
	return c.Reader.Get(ctx, key, obj, opts...)
}

type countingWakeClient struct {
	client.Client
	gets atomic.Int32
}

func (c *countingWakeClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets.Add(1)
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestWakeServerWaitPollsCachedClient(t *testing.T) {
	t.Parallel()

	s := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "dev-1", Namespace: testNamespaceTeamA},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:        testUbuntuImage,
			DesiredState: devpilotv1alpha1.DesiredStateRunning,
			Access:       devpilotv1alpha1.DevBoxAccess{AutoWake: true},
		},
		Status: devpilotv1alpha1.DevBoxStatus{Phase: devpilotv1alpha1.PhaseStarting},
	}
	baseClient := fake.NewClientBuilder().WithScheme(s).WithObjects(box).Build()
	cached := &countingWakeClient{Client: baseClient}
	apiReader := &countingWakeReader{Reader: baseClient}

	srv := NewWakeServer(cached, apiReader, testWakeAddr)
	srv.PollInterval = 15 * time.Millisecond

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, testWakePathValid+"?wait=true&timeout=80ms", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("wait timeout status = %d, want 503", rec.Code)
	}
	if got := apiReader.gets.Load(); got != 1 {
		t.Fatalf("APIReader.Get calls = %d, want 1 (initial read only)", got)
	}
	if got := cached.gets.Load(); got < 2 {
		t.Fatalf("cached Client.Get calls = %d, want >= 2 during wait loop", got)
	}
}

var _ = Describe("DevBox WakeServer", func() {
	var (
		namespace string
		srv       *WakeServer
		handler   http.Handler
	)

	BeforeEach(func() {
		specCounter++
		namespace = fmt.Sprintf("wake-%d-%d", GinkgoRandomSeed(), specCounter)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
		srv = NewWakeServer(k8sClient, k8sClient, testWakeAddr)
		srv.PollInterval = 20 * time.Millisecond
		handler = srv.Handler()
	})

	AfterEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ns))).To(Succeed())
	})

	doWake := func(method, path string) (*httptest.ResponseRecorder, WakeResponse) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		handler.ServeHTTP(rec, req)
		var resp WakeResponse
		Expect(json.Unmarshal(rec.Body.Bytes(), &resp)).To(Succeed())
		return rec, resp
	}

	It("returns 404 when the DevBox does not exist", func() {
		rec, resp := doWake(http.MethodPost, fmt.Sprintf("/wake/%s/missing", namespace))
		Expect(rec.Code).To(Equal(http.StatusNotFound))
		Expect(resp.Ready).To(BeFalse())
		Expect(resp.Message).To(ContainSubstring("not found"))
	})

	It("fails closed with 403 without leaking state when spec.access.autoWake is false", func() {
		box := newTestDevBox("no-wake", namespace)
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		box.Status.Phase = devpilotv1alpha1.PhaseRunning
		upsertCondition(&box.Status.Conditions, ConditionReady, metav1.ConditionTrue, testWakeReadyReason, testWakeReadyMsg, box.Generation)
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		rec, resp := doWake(http.MethodPost, fmt.Sprintf(testWakePathFmt, namespace, box.Name))
		Expect(rec.Code).To(Equal(http.StatusForbidden))
		Expect(resp.Message).To(ContainSubstring("disabled"))
		Expect(resp.Phase).To(BeEmpty(), "403 must not disclose phase of a DevBox without autoWake")
		Expect(resp.Ready).To(BeFalse(), "403 must not disclose readiness of a DevBox without autoWake")

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
	})

	It("returns 200 immediately when already Running and Ready, refreshing last-active", func() {
		box := newTestDevBox("already-up", namespace)
		box.Spec.Access.AutoWake = true
		Expect(k8sClient.Create(ctx, box)).To(Succeed())

		box.Status.Phase = devpilotv1alpha1.PhaseRunning
		box.Status.Endpoints = &devpilotv1alpha1.DevBoxEndpoints{
			SSH:   testWakeSSHURI,
			Ports: map[string]string{testTplPortWeb: testWakeWebURL},
		}
		upsertCondition(&box.Status.Conditions, ConditionReady, metav1.ConditionTrue, testWakeReadyReason, testWakeReadyMsg, box.Generation)
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		rec, resp := doWake(http.MethodPost, fmt.Sprintf(testWakePathFmt, namespace, box.Name))
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(resp.Ready).To(BeTrue())
		Expect(resp.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
		Expect(resp.Endpoints).NotTo(BeNil())
		Expect(resp.Endpoints.SSH).To(Equal(testWakeSSHURI))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), box)).To(Succeed())
		Expect(box.Annotations).To(HaveKey(AnnotationLastActive))
	})

	It("wakes a Stopped DevBox via SSA, refreshes last-active, and returns 202 when wait is false", func() {
		box := newTestDevBox("sleepy", namespace)
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		box.Spec.Access.AutoWake = true
		Expect(k8sClient.Create(ctx, box)).To(Succeed())

		box.Status.Phase = devpilotv1alpha1.PhaseStopped
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		beforeMetric := testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventAutoWake))

		rec, resp := doWake(http.MethodPost, fmt.Sprintf(testWakePathFmt, namespace, box.Name))
		Expect(rec.Code).To(Equal(http.StatusAccepted))
		Expect(resp.Ready).To(BeFalse())
		Expect(resp.Namespace).To(Equal(namespace))
		Expect(resp.Name).To(Equal(box.Name))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))
		Expect(box.Annotations).To(HaveKey(AnnotationLastActive))
		Expect(testutil.ToFloat64(devboxLifecycleEventsTotal.WithLabelValues(lifecycleEventAutoWake))).To(Equal(beforeMetric + 1))
	})

	It("honors autoWake inherited from a cluster-scoped DevBoxTemplate", func() {
		tplName := fmt.Sprintf("wake-tpl-%d", specCounter)
		tpl := &devpilotv1alpha1.DevBoxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: tplName},
			Spec: devpilotv1alpha1.DevBoxTemplateSpec{
				Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
					Access: &devpilotv1alpha1.DevBoxAccess{AutoWake: true},
				},
			},
		}
		Expect(k8sClient.Create(ctx, tpl)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, tpl))).To(Succeed())
		})

		box := newTestDevBox("tpl-sleepy", namespace)
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		box.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: tplName}
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		box.Status.Phase = devpilotv1alpha1.PhaseStopped
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		rec, _ := doWake(http.MethodPost, fmt.Sprintf(testWakePathFmt, namespace, box.Name))
		Expect(rec.Code).To(Equal(http.StatusAccepted))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))
	})

	It("waits until the DevBox becomes Running and Ready when wait=true", func() {
		box := newTestDevBox("wait-ready", namespace)
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		box.Spec.Access.AutoWake = true
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		box.Status.Phase = devpilotv1alpha1.PhaseStopped
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		key := client.ObjectKeyFromObject(box)
		go func() {
			defer GinkgoRecover()
			time.Sleep(60 * time.Millisecond)
			updated := &devpilotv1alpha1.DevBox{}
			if err := k8sClient.Get(ctx, key, updated); err != nil {
				return
			}
			updated.Status.Phase = devpilotv1alpha1.PhaseRunning
			updated.Status.Endpoints = &devpilotv1alpha1.DevBoxEndpoints{SSH: testWakeSSHURI}
			upsertCondition(&updated.Status.Conditions, ConditionReady, metav1.ConditionTrue, testWakeReadyReason, testWakeReadyMsg, updated.Generation)
			_ = k8sClient.Status().Update(ctx, updated)
		}()

		rec, resp := doWake(http.MethodPost, fmt.Sprintf("/wake/%s/%s?wait=true&timeout=5s", namespace, box.Name))
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(resp.Ready).To(BeTrue())
		Expect(resp.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
		Expect(resp.Endpoints).NotTo(BeNil())
		Expect(resp.Endpoints.SSH).To(Equal(testWakeSSHURI))
	})

	It("returns 503 when wait=true observes Failed phase or times out", func() {
		By("returning 503 immediately if a waking DevBox transitions to Failed")
		failedBox := newTestDevBox("wait-fail", namespace)
		failedBox.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		failedBox.Spec.Access.AutoWake = true
		Expect(k8sClient.Create(ctx, failedBox)).To(Succeed())
		failedBox.Status.Phase = devpilotv1alpha1.PhaseStopped
		Expect(k8sClient.Status().Update(ctx, failedBox)).To(Succeed())

		failKey := client.ObjectKeyFromObject(failedBox)
		go func() {
			defer GinkgoRecover()
			time.Sleep(60 * time.Millisecond)
			updated := &devpilotv1alpha1.DevBox{}
			if err := k8sClient.Get(ctx, failKey, updated); err != nil {
				return
			}
			updated.Status.Phase = devpilotv1alpha1.PhaseFailed
			updated.Status.Message = "image pull failed"
			_ = k8sClient.Status().Update(ctx, updated)
		}()

		rec, resp := doWake(http.MethodPost, fmt.Sprintf("/wake/%s/%s?wait=true&timeout=5s", namespace, failedBox.Name))
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(resp.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(resp.Message).To(ContainSubstring("image pull failed"))

		By("returning 503 when wait=true times out while still Starting")
		slowBox := newTestDevBox("wait-timeout", namespace)
		slowBox.Spec.Access.AutoWake = true
		Expect(k8sClient.Create(ctx, slowBox)).To(Succeed())
		slowBox.Status.Phase = devpilotv1alpha1.PhaseStarting
		Expect(k8sClient.Status().Update(ctx, slowBox)).To(Succeed())

		rec, resp = doWake(http.MethodPost, fmt.Sprintf("/wake/%s/%s?wait=true&timeout=120ms", namespace, slowBox.Name))
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(resp.Ready).To(BeFalse())
		Expect(resp.Message).To(ContainSubstring("timed out"))
	})
})

func TestWakeServerHTTPAutoWakeAndProxy(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Host", r.Host)
		w.Header().Set("X-Upstream-Path", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello-from-devbox"))
	}))
	defer upstream.Close()
	upstreamAddr := strings.TrimPrefix(upstream.URL, "http://")

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "web-box",
			Namespace:  testWakeNS,
			Generation: 1,
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			Access: devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				Ports: []devpilotv1alpha1.DevBoxPort{
					{Name: testWakePortName, Port: 8080, Protocol: ProtocolHTTP},
				},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseStopped,
		},
	}

	fc := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(box).WithObjects(box).Build()
	srv := NewWakeServer(fc, fc, testWakeAddr)
	srv.AccessDomain = testAccessDomain
	srv.PollInterval = 20 * time.Millisecond
	srv.BackendDialTarget = func(_, _ string, _ int32) string { return upstreamAddr }
	srv.SyncDevBoxHostIndex(box)

	host := publishedHost(box, testWakePortName, testAccessDomain)
	h := srv.Handler()

	// 1. Browser HTML GET triggers wake asynchronously and returns a 503 auto-refresh HTML page.
	browserReq := httptest.NewRequest(http.MethodGet, "http://"+host+"/dashboard", nil)
	browserReq.Host = host
	browserReq.Header.Set("Accept", "text/html,application/xhtml+xml")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, browserReq)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("browser wake status = %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") != "3" {
		t.Fatalf("Retry-After = %q, want 3", rec.Header().Get("Retry-After"))
	}
	if !strings.Contains(rec.Body.String(), `<meta http-equiv="refresh" content="3">`) {
		t.Fatalf("browser body missing meta refresh: %s", rec.Body.String())
	}

	got := &devpilotv1alpha1.DevBox{}
	if err := fc.Get(context.Background(), client.ObjectKeyFromObject(box), got); err != nil {
		t.Fatalf("get devbox after browser wake: %v", err)
	}
	if got.Spec.DesiredState != devpilotv1alpha1.DesiredStateRunning {
		t.Fatalf("DesiredState = %q, want Running", got.Spec.DesiredState)
	}

	// 2. Non-browser API request waits until Ready and proxies to the backend, preserving Host and Path.
	go func() {
		time.Sleep(50 * time.Millisecond)
		fresh := &devpilotv1alpha1.DevBox{}
		if err := fc.Get(context.Background(), client.ObjectKeyFromObject(box), fresh); err != nil {
			return
		}
		fresh.Status.Phase = devpilotv1alpha1.PhaseRunning
		fresh.Status.ObservedGeneration = fresh.Generation
		upsertCondition(&fresh.Status.Conditions, ConditionReady, metav1.ConditionTrue, testWakeReadyReason, testWakeReadyMsg, fresh.Generation)
		_ = fc.Status().Update(context.Background(), fresh)
	}()

	apiReq := httptest.NewRequest(http.MethodGet, "http://"+host+testWakeHealthzPath, nil)
	apiReq.Host = host
	apiReq.Header.Set("Accept", "application/json")
	apiRec := httptest.NewRecorder()
	h.ServeHTTP(apiRec, apiReq)

	if apiRec.Code != http.StatusOK || apiRec.Body.String() != "hello-from-devbox" {
		t.Fatalf("api wake proxy = (%d, %q), want (200, hello-from-devbox)", apiRec.Code, apiRec.Body.String())
	}
	if apiRec.Header().Get("X-Upstream-Host") != host || apiRec.Header().Get("X-Upstream-Path") != testWakeHealthzPath {
		t.Fatalf("proxied host/path = (%q, %q), want (%q, %s)",
			apiRec.Header().Get("X-Upstream-Host"), apiRec.Header().Get("X-Upstream-Path"), host, testWakeHealthzPath)
	}

	// 3. Once Ready, even a browser request is proxied directly instead of looping refresh.
	browserReadyReq := httptest.NewRequest(http.MethodGet, "http://"+host+"/app", nil)
	browserReadyReq.Host = host
	browserReadyReq.Header.Set("Accept", "text/html")
	browserReadyRec := httptest.NewRecorder()
	h.ServeHTTP(browserReadyRec, browserReadyReq)
	if browserReadyRec.Code != http.StatusOK || browserReadyRec.Body.String() != "hello-from-devbox" {
		t.Fatalf("ready browser proxy = (%d, %q), want (200, hello-from-devbox)", browserReadyRec.Code, browserReadyRec.Body.String())
	}

	// 4. Control-plane /healthz on non-devbox host still answers 200 ok.
	ctrlReq := httptest.NewRequest(http.MethodGet, testWakeHealthzPath, nil)
	ctrlRec := httptest.NewRecorder()
	h.ServeHTTP(ctrlRec, ctrlReq)
	if ctrlRec.Code != http.StatusOK || ctrlRec.Body.String() != testWakeHealthzBody {
		t.Fatalf("control-plane /healthz = (%d, %q), want (200, ok\\n)", ctrlRec.Code, ctrlRec.Body.String())
	}
}

func TestShouldRouteToWakeProxyAndDesiredHTTPRoute(t *testing.T) {
	t.Parallel()

	cfg := Config{
		AccessHTTPGateway:    client.ObjectKey{Namespace: "gw-ns", Name: "gw-main"},
		AccessDomain:         testAccessDomain,
		WakeBindAddress:      testWakeAddr,
		WakeServiceName:      "devbox-wake",
		WakeServiceNamespace: DefaultPrewarmNamespace,
		WakeServicePort:      8082,
	}
	rec := &DevBoxReconciler{Config: cfg}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "mybox", Namespace: testWakeNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			Access: devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				Ports:    []devpilotv1alpha1.DevBoxPort{{Name: testWakePortName, Port: 8888, Protocol: ProtocolHTTP}},
			},
		},
	}

	if !shouldRouteToWakeProxy(cfg, box, nil) {
		t.Fatal("expected Stopped autoWake DevBox to route to wake proxy")
	}

	wakeRoute := rec.desiredHTTPRoute(box, httpRouteGVK, "mybox-web", "web.dev.example.com", box.Spec.Access.Ports[0], "", true)
	rules := wakeRoute.Object[fieldSpec].(map[string]any)[fieldRules].([]any)
	backend := rules[0].(map[string]any)[fieldBackendRefs].([]any)[0].(map[string]any)
	if backend[fieldName] != "devbox-wake" || backend[fieldNamespace] != DefaultPrewarmNamespace || backend[fieldPort] != int64(8082) {
		t.Fatalf("unexpected wake backendRef: %#v", backend)
	}

	// Running + nil Pod (just woke, pod not yet created) must still route to wake proxy without panicking.
	box.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
	if !shouldRouteToWakeProxy(cfg, box, nil) {
		t.Fatal("expected Running DevBox with nil Pod to route to wake proxy")
	}

	// Running + Ready Pod switches back to direct DevBox Service.
	readyPod := &corev1.Pod{
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	if shouldRouteToWakeProxy(cfg, box, readyPod) {
		t.Fatal("expected Running Ready DevBox to route directly to DevBox Service")
	}

	directRoute := rec.desiredHTTPRoute(box, httpRouteGVK, "mybox-web", "web.dev.example.com", box.Spec.Access.Ports[0], "", false)
	directRules := directRoute.Object[fieldSpec].(map[string]any)[fieldRules].([]any)
	directBackend := directRules[0].(map[string]any)[fieldBackendRefs].([]any)[0].(map[string]any)
	if directBackend[fieldName] != "mybox" || directBackend[fieldPort] != int64(8888) {
		t.Fatalf("unexpected direct backendRef: %#v", directBackend)
	}
}

func TestWakeServerGuardrailsUserStoppedBackgroundAndCooldown(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}

	// 1. UserStopped must not be woken by POST /wake or HTTP browser navigation.
	userStopped := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "manual-box", Namespace: testWakeNS, Generation: 1},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			Access: devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				Ports:    []devpilotv1alpha1.DevBoxPort{{Name: testWakePortName, Port: 8888, Protocol: ProtocolHTTP}},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:      devpilotv1alpha1.PhaseStopped,
			StopReason: devpilotv1alpha1.StopReasonUserStopped,
		},
	}

	// 2. IdleTimeout within stop cooldown must not wake; after cooldown it wakes.
	recentStop := metav1.NewTime(time.Now().Add(-5 * time.Second))
	cooldownBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "cool-box", Namespace: testWakeNS, Generation: 1},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			Access: devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				Ports:    []devpilotv1alpha1.DevBoxPort{{Name: testWakePortName, Port: 8888, Protocol: ProtocolHTTP}},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:      devpilotv1alpha1.PhaseStopped,
			StopReason: devpilotv1alpha1.StopReasonIdleTimeout,
			StoppedAt:  &recentStop,
		},
	}

	// 3. IdleTimeout past cooldown: background browser requests (Jupyter polling / WS)
	// must NOT wake, while a real browser navigation wakes it.
	oldStop := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	idleBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "idle-box", Namespace: testWakeNS, Generation: 1},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			Access: devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				Ports:    []devpilotv1alpha1.DevBoxPort{{Name: testWakePortName, Port: 8888, Protocol: ProtocolHTTP}},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:      devpilotv1alpha1.PhaseStopped,
			StopReason: devpilotv1alpha1.StopReasonIdleTimeout,
			StoppedAt:  &oldStop,
		},
	}

	fc := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(userStopped, cooldownBox, idleBox).
		WithObjects(userStopped, cooldownBox, idleBox).Build()
	srv := NewWakeServer(fc, fc, testWakeAddr)
	srv.AccessDomain = testAccessDomain
	srv.StopCooldown = 30 * time.Second
	srv.SyncDevBoxHostIndex(userStopped)
	srv.SyncDevBoxHostIndex(cooldownBox)
	srv.SyncDevBoxHostIndex(idleBox)
	h := srv.Handler()

	// Verify UserStopped rejected on POST /wake and HTTP browser.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/wake/wake-ns/manual-box", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST /wake on UserStopped = %d, want 409", rec.Code)
	}
	manualHost := publishedHost(userStopped, testWakePortName, testAccessDomain)
	manualBrowser := httptest.NewRequest(http.MethodGet, "http://"+manualHost+"/", nil)
	manualBrowser.Host = manualHost
	manualBrowser.Header.Set("Accept", "text/html")
	manualBrowser.Header.Set("Sec-Fetch-Mode", "navigate")
	manualRec := httptest.NewRecorder()
	h.ServeHTTP(manualRec, manualBrowser)
	if manualRec.Code != http.StatusConflict || strings.Contains(manualRec.Body.String(), "http-equiv=\"refresh\"") {
		t.Fatalf("browser on UserStopped = (%d, %q), want 409 without meta refresh", manualRec.Code, manualRec.Body.String())
	}

	// Verify StopCooldown defers wake.
	coolRec := httptest.NewRecorder()
	h.ServeHTTP(coolRec, httptest.NewRequest(http.MethodPost, "/wake/wake-ns/cool-box", nil))
	if coolRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST /wake during cooldown = %d, want 503", coolRec.Code)
	}

	// Verify background Jupyter/XHR/WS requests do NOT wake idleBox.
	idleHost := publishedHost(idleBox, testWakePortName, testAccessDomain)
	bgRequests := []func() *http.Request{
		func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "http://"+idleHost+"/api/sessions", nil)
			r.Host = idleHost
			r.Header.Set("Sec-Fetch-Mode", "cors")
			r.Header.Set("Sec-Fetch-Dest", "empty")
			return r
		},
		func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "http://"+idleHost+"/api/kernels/1/channels", nil)
			r.Host = idleHost
			r.Header.Set("Upgrade", "websocket")
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Origin", "https://"+idleHost)
			return r
		},
	}
	for i, mk := range bgRequests {
		bgRec := httptest.NewRecorder()
		h.ServeHTTP(bgRec, mk())
		if bgRec.Code != http.StatusServiceUnavailable {
			t.Fatalf("background request #%d status = %d, want 503", i, bgRec.Code)
		}
	}
	stillStopped := &devpilotv1alpha1.DevBox{}
	if err := fc.Get(context.Background(), client.ObjectKeyFromObject(idleBox), stillStopped); err != nil {
		t.Fatalf("get idleBox: %v", err)
	}
	if stillStopped.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped {
		t.Fatalf("idleBox DesiredState = %q after background requests, want Stopped", stillStopped.Spec.DesiredState)
	}

	// Verify genuine browser navigation DOES wake idleBox.
	navReq := httptest.NewRequest(http.MethodGet, "http://"+idleHost+"/lab", nil)
	navReq.Host = idleHost
	navReq.Header.Set("Accept", "text/html")
	navReq.Header.Set("Sec-Fetch-Mode", "navigate")
	navReq.Header.Set("Sec-Fetch-Dest", "document")
	navRec := httptest.NewRecorder()
	h.ServeHTTP(navRec, navReq)
	if navRec.Code != http.StatusServiceUnavailable || !strings.Contains(navRec.Body.String(), `<meta http-equiv="refresh" content="3">`) {
		t.Fatalf("genuine browser navigation = (%d, %q), want 503 with meta refresh", navRec.Code, navRec.Body.String())
	}
	woken := &devpilotv1alpha1.DevBox{}
	if err := fc.Get(context.Background(), client.ObjectKeyFromObject(idleBox), woken); err != nil {
		t.Fatalf("get idleBox after navigation: %v", err)
	}
	if woken.Spec.DesiredState != devpilotv1alpha1.DesiredStateRunning {
		t.Fatalf("idleBox DesiredState = %q after navigation, want Running", woken.Spec.DesiredState)
	}
}
