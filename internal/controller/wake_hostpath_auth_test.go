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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// Regression coverage for GitHub issue #120: the host-matched auto-wake path
// (Gateway-forwarded published DevBox hostnames) used to dispatch straight to
// handleHTTPWake without ever calling checkAuth, so a client with no
// Authorization header could wake an autoWake DevBox even when an AuthToken was
// configured. Every case below drives WakeServer.Handler() directly through
// httptest with a controller-runtime fake client (no envtest/kind needed).

const wakeHostAuthToken = "super-secret-token"

// newWakeHostAuthServer builds a WakeServer whose host index contains a single
// stopped autoWake DevBox published at a deterministic hostname.
func newWakeHostAuthServer(t *testing.T, authToken string) (*WakeServer, client.Client, *devpilotv1alpha1.DevBox, string) {
	t.Helper()

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "web-box", Namespace: testWakeNS, Generation: 1},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			Access: devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				Ports: []devpilotv1alpha1.DevBoxPort{
					{Name: testWakePortName, Port: 8080, Protocol: ProtocolHTTP},
				},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{Phase: devpilotv1alpha1.PhaseStopped},
	}
	fc := fake.NewClientBuilder().
		WithScheme(newOverhaulScheme(t)).
		WithStatusSubresource(box).
		WithObjects(box).
		Build()

	srv := NewWakeServer(fc, fc, testWakeAddr)
	srv.AuthToken = authToken
	srv.AccessDomain = testAccessDomain
	srv.SyncDevBoxHostIndex(box)

	return srv, fc, box, publishedHost(box, testWakePortName, testAccessDomain)
}

// newHostBrowserRequest builds a browser navigation request addressed to the
// published hostname — exactly the shape a Gateway forwards when a user opens
// the DevBox URL. Browser navigations cannot carry an Authorization header.
func newHostBrowserRequest(host string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/dashboard", nil)
	req.Host = host
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.RemoteAddr = "10.0.0.55:32123"
	return req
}

func desiredStateOf(t *testing.T, fc client.Client, box *devpilotv1alpha1.DevBox) devpilotv1alpha1.DesiredState {
	t.Helper()
	got := &devpilotv1alpha1.DevBox{}
	if err := fc.Get(context.Background(), client.ObjectKeyFromObject(box), got); err != nil {
		t.Fatalf("get devbox: %v", err)
	}
	return got.Spec.DesiredState
}

// TestWakeHostPathRejectsUnauthenticatedRequests is the core regression for
// issue #120: with AuthToken configured, a Host-matched request must be
// rejected with 401 and must NOT transition the DevBox out of Stopped.
func TestWakeHostPathRejectsUnauthenticatedRequests(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		header string
	}{
		{name: "no authorization header", header: ""},
		{name: "wrong scheme", header: "Token " + wakeHostAuthToken},
		{name: "wrong token", header: "Bearer not-the-token"},
		{name: "token with wrong case prefix", header: "bearer " + wakeHostAuthToken + "-suffix"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv, fc, box, host := newWakeHostAuthServer(t, wakeHostAuthToken)
			req := newHostBrowserRequest(host)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("host-path %s = %d (body %q), want 401", tc.name, rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer realm="devbox-wake"` {
				t.Fatalf("WWW-Authenticate = %q, want %q", got, `Bearer realm="devbox-wake"`)
			}
			if !strings.Contains(rec.Body.String(), `"message":"unauthorized"`) {
				t.Fatalf("401 body = %q, want unauthorized message", rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "Waking up DevBox instance") {
				t.Fatalf("401 body leaked the wake page: %q", rec.Body.String())
			}
			if state := desiredStateOf(t, fc, box); state != devpilotv1alpha1.DesiredStateStopped {
				t.Fatalf("unauthenticated host-path request changed DesiredState to %q, want Stopped", state)
			}
			if phase := box.Status.Phase; phase != devpilotv1alpha1.PhaseStopped {
				t.Fatalf("unauthenticated host-path request changed Phase to %q, want Stopped", phase)
			}
		})
	}
}

// TestWakeHostPathAllowsAuthenticatedWake proves the gate is not a blanket
// denial: a host-matched browser request carrying the configured bearer token
// still auto-wakes the stopped DevBox.
func TestWakeHostPathAllowsAuthenticatedWake(t *testing.T) {
	t.Parallel()

	srv, fc, box, host := newWakeHostAuthServer(t, wakeHostAuthToken)
	req := newHostBrowserRequest(host)
	req.Header.Set("Authorization", "Bearer "+wakeHostAuthToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("authenticated host-path browser wake = %d (body %q), want 503 waking page",
			rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Waking up DevBox instance") {
		t.Fatalf("authenticated host-path body = %q, want the auto-refresh waking page", rec.Body.String())
	}
	if state := desiredStateOf(t, fc, box); state != devpilotv1alpha1.DesiredStateRunning {
		t.Fatalf("authenticated host-path wake left DesiredState = %q, want Running", state)
	}
}

// TestWakeHostPathRateLimitRunsBeforeAuth mirrors the /wake ordering guarantee:
// the per-caller-IP bucket is charged before the token check, so an
// unauthenticated flood is bounded at 429 instead of receiving unlimited 401s.
func TestWakeHostPathRateLimitRunsBeforeAuth(t *testing.T) {
	t.Parallel()

	srv, _, _, host := newWakeHostAuthServer(t, wakeHostAuthToken)
	srv.RateLimitPerSecond = 0.01
	srv.RateLimitBurst = 1
	h := srv.Handler()

	first := httptest.NewRecorder()
	h.ServeHTTP(first, newHostBrowserRequest(host))
	if first.Code != http.StatusUnauthorized {
		t.Fatalf("first unauthenticated host-path request = %d, want 401", first.Code)
	}

	second := httptest.NewRecorder()
	h.ServeHTTP(second, newHostBrowserRequest(host))
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second unauthenticated host-path request = %d, want 429 (rate-limited before auth)", second.Code)
	}
}

// TestWakeHostPathGateLeavesOtherRoutesIntact pins the blast radius of the fix:
// /wake keeps its own 401 and /healthz stays reachable without credentials.
func TestWakeHostPathGateLeavesOtherRoutesIntact(t *testing.T) {
	t.Parallel()

	srv, _, _, _ := newWakeHostAuthServer(t, wakeHostAuthToken)
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/wake/"+testWakeNS+"/web-box", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /wake = %d, want 401", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testWakeHealthzPath, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != testWakeHealthzBody {
		t.Fatalf("GET /healthz = (%d, %q), want (200, ok\\n)", rec.Code, rec.Body.String())
	}
}

// TestWakeHostPathUnauthenticatedWithoutTokenStillServes covers deployments
// that leave wake.authTokenSecretName unset: with no token configured the
// host-path auto-wake flow must keep working unchanged. (The empty-token
// fail-open in checkAuth itself is tracked separately in issue #121.)
func TestWakeHostPathUnauthenticatedWithoutTokenStillServes(t *testing.T) {
	t.Parallel()

	srv, fc, box, host := newWakeHostAuthServer(t, "")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, newHostBrowserRequest(host))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("host-path wake without configured token = %d (body %q), want 503 waking page",
			rec.Code, rec.Body.String())
	}
	if state := desiredStateOf(t, fc, box); state != devpilotv1alpha1.DesiredStateRunning {
		t.Fatalf("host-path wake without configured token left DesiredState = %q, want Running", state)
	}
}
