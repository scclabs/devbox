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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// Regression coverage for the wake credential scoping fix (issue #121): the
// wake credential must be bound to the namespace it may wake, instead of a
// single global token that can wake any tenant's DevBox.

const (
	wakeScopeNSTenantA        = "wake-scope-tenant-a"
	wakeScopeNSTenantB        = "wake-scope-tenant-b"
	wakeScopeOperatorNS       = "devbox-system"
	wakeScopeScopedSecretName = "devbox-wake-scoped-tokens"
	wakeScopeTokenA           = "scoped-token-tenant-a"
	wakeScopeTokenB           = "scoped-token-tenant-b"
	wakeScopeLegacyToken      = "legacy-global-wake-token"
	wakeScopeUnknownToken     = "not-a-configured-token"
)

// wakeScopeRig drives the production HTTP handler over a fake client so the
// auth/authorization decision, the URL path parsing, and the actual wake are
// all exercised through the same code path as production.
type wakeScopeRig struct {
	t       *testing.T
	client  client.WithWatch
	handler http.Handler
	srv     *WakeServer
}

func newWakeScopeRig(t *testing.T, objects ...client.Object) *wakeScopeRig {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	boxes := make([]client.Object, 0, len(objects))
	for _, obj := range objects {
		if _, ok := obj.(*devpilotv1alpha1.DevBox); ok {
			boxes = append(boxes, obj)
		}
	}
	fc := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(boxes...).
		WithObjects(objects...).
		Build()

	srv := NewWakeServer(fc, fc, ":0")
	// Read the scoped token Secret on every request by default, so tests other
	// than the cache-expiry one do not depend on wall-clock cache freshness.
	srv.ScopedTokensRefreshInterval = -1

	return &wakeScopeRig{t: t, client: fc, handler: srv.Handler(), srv: srv}
}

func (r *wakeScopeRig) post(namespace, name, token string) (int, WakeResponse) {
	r.t.Helper()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/wake/"+namespace+"/"+name, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	r.handler.ServeHTTP(rec, req)

	var resp WakeResponse
	if body := rec.Body.Bytes(); len(body) > 0 {
		_ = json.Unmarshal(body, &resp)
	}
	return rec.Code, resp
}

// box returns the current DevBox object.
func (r *wakeScopeRig) box(namespace, name string) *devpilotv1alpha1.DevBox {
	r.t.Helper()

	got := &devpilotv1alpha1.DevBox{}
	if err := r.client.Get(r.t.Context(), types.NamespacedName{Namespace: namespace, Name: name}, got); err != nil {
		r.t.Fatalf("get DevBox %s/%s: %v", namespace, name, err)
	}
	return got
}

// mustRemainStopped asserts the denied request produced no side effect at all.
func (r *wakeScopeRig) mustRemainStopped(namespace, name string) {
	r.t.Helper()

	box := r.box(namespace, name)
	if box.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped {
		r.t.Fatalf("DevBox %s/%s desiredState = %q after denied wake, want %q",
			namespace, name, box.Spec.DesiredState, devpilotv1alpha1.DesiredStateStopped)
	}
	if _, ok := box.Annotations[devpilotv1alpha1.AnnotationLastActive]; ok {
		r.t.Fatalf("DevBox %s/%s gained %s annotation after denied wake, want no side effect",
			namespace, name, devpilotv1alpha1.AnnotationLastActive)
	}
}

func (r *wakeScopeRig) mustBeWoken(namespace, name string) {
	r.t.Helper()

	if box := r.box(namespace, name); box.Spec.DesiredState != devpilotv1alpha1.DesiredStateRunning {
		r.t.Fatalf("DevBox %s/%s desiredState = %q after authorized wake, want %q",
			namespace, name, box.Spec.DesiredState, devpilotv1alpha1.DesiredStateRunning)
	}
}

func wakeScopeStoppedAutoWakeBox(name, namespace string) *devpilotv1alpha1.DevBox {
	return &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Generation: 1},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateStopped,
			Access: devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				Ports:    []devpilotv1alpha1.DevBoxPort{{Name: testWakePortName, Port: 8080, Protocol: ProtocolHTTP}},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:      devpilotv1alpha1.PhaseStopped,
			StopReason: devpilotv1alpha1.StopReasonIdleTimeout,
		},
	}
}

// wakeScopeScopedSecret builds the namespace-scoped token Secret. Keys are
// namespaces and values are the tokens, mirroring the Secret layout read by
// WakeServer (which reads Secret.Data, as the API server stores StringData there
// after conversion — the fake client does not perform that conversion).
func wakeScopeScopedSecret(data map[string]string) *corev1.Secret {
	encoded := make(map[string][]byte, len(data))
	for namespace, token := range data {
		encoded[namespace] = []byte(token)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: wakeScopeScopedSecretName, Namespace: wakeScopeOperatorNS},
		Data:       encoded,
	}
}

// TestWakeGlobalTokenIsNotAuthorizedAcrossNamespaces is the issue #121 headline
// case after the fix: with the legacy global token configured but no namespace
// allowlist, the same token can no longer wake a DevBox in any namespace.
func TestWakeGlobalTokenIsNotAuthorizedAcrossNamespaces(t *testing.T) {
	t.Parallel()

	boxA := wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA)
	boxB := wakeScopeStoppedAutoWakeBox("box-b", wakeScopeNSTenantB)
	rig := newWakeScopeRig(t, boxA, boxB)
	rig.srv.AuthToken = wakeScopeLegacyToken

	// Control: auth is enabled, so a missing or wrong credential is 401.
	if code, _ := rig.post(wakeScopeNSTenantA, "box-a", ""); code != http.StatusUnauthorized {
		t.Fatalf("no-token wake = %d, want 401", code)
	}
	if code, _ := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeUnknownToken); code != http.StatusUnauthorized {
		t.Fatalf("wrong-token wake = %d, want 401", code)
	}

	// Fail-closed default: an unconfigured allowlist authorizes no namespace.
	codeA, respA := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeLegacyToken)
	if codeA != http.StatusForbidden {
		t.Fatalf("legacy token on %s (no allowlist) = %d (%q), want 403", wakeScopeNSTenantA, codeA, respA.Message)
	}
	codeB, respB := rig.post(wakeScopeNSTenantB, "box-b", wakeScopeLegacyToken)
	if codeB != http.StatusForbidden {
		t.Fatalf("legacy token on %s (no allowlist) = %d (%q), want 403", wakeScopeNSTenantB, codeB, respB.Message)
	}
	rig.mustRemainStopped(wakeScopeNSTenantA, "box-a")
	rig.mustRemainStopped(wakeScopeNSTenantB, "box-b")
}

// TestWakeLegacyTokenAllowlistScopesNamespaces covers the migration control:
// AuthTokenNamespaces authorizes exactly the listed namespaces, and the
// explicit "*" entry restores the historical cluster-wide behaviour.
func TestWakeLegacyTokenAllowlistScopesNamespaces(t *testing.T) {
	t.Parallel()

	t.Run("listed namespace is woken and other namespaces are forbidden", func(t *testing.T) {
		t.Parallel()

		rig := newWakeScopeRig(t,
			wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA),
			wakeScopeStoppedAutoWakeBox("box-b", wakeScopeNSTenantB),
		)
		rig.srv.AuthToken = wakeScopeLegacyToken
		rig.srv.AuthTokenNamespaces = []string{wakeScopeNSTenantA}

		if code, resp := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeLegacyToken); code != http.StatusAccepted {
			t.Fatalf("allowlisted namespace wake = %d (%q), want 202", code, resp.Message)
		}
		rig.mustBeWoken(wakeScopeNSTenantA, "box-a")

		if code, resp := rig.post(wakeScopeNSTenantB, "box-b", wakeScopeLegacyToken); code != http.StatusForbidden {
			t.Fatalf("unlisted namespace wake = %d (%q), want 403", code, resp.Message)
		}
		rig.mustRemainStopped(wakeScopeNSTenantB, "box-b")
	})

	t.Run("wildcard restores cluster-wide legacy behaviour", func(t *testing.T) {
		t.Parallel()

		rig := newWakeScopeRig(t,
			wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA),
			wakeScopeStoppedAutoWakeBox("box-b", wakeScopeNSTenantB),
		)
		rig.srv.AuthToken = wakeScopeLegacyToken
		rig.srv.AuthTokenNamespaces = []string{wakeAuthWildcardNamespace}

		for _, target := range []struct{ namespace, name string }{
			{wakeScopeNSTenantA, "box-a"},
			{wakeScopeNSTenantB, "box-b"},
		} {
			if code, resp := rig.post(target.namespace, target.name, wakeScopeLegacyToken); code != http.StatusAccepted {
				t.Fatalf("wildcard wake of %s/%s = %d (%q), want 202", target.namespace, target.name, code, resp.Message)
			}
			rig.mustBeWoken(target.namespace, target.name)
		}
	})
}

// TestWakeScopedTokenAuthorizesOnlyItsOwnNamespace is the primary regression
// test: each namespace-scoped credential wakes only the namespace it is stored
// for, and a valid credential used on another namespace is 403 without touching
// (or revealing) the target DevBox.
func TestWakeScopedTokenAuthorizesOnlyItsOwnNamespace(t *testing.T) {
	t.Parallel()

	rig := newWakeScopeRig(t,
		wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA),
		wakeScopeStoppedAutoWakeBox("box-b", wakeScopeNSTenantB),
		wakeScopeScopedSecret(map[string]string{
			wakeScopeNSTenantA: wakeScopeTokenA,
			wakeScopeNSTenantB: wakeScopeTokenB,
		}),
	)
	rig.srv.ScopedTokensSecretName = wakeScopeScopedSecretName
	rig.srv.ScopedTokensSecretNamespace = wakeScopeOperatorNS

	// Own namespace: authorized and the DevBox actually wakes.
	if code, resp := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeTokenA); code != http.StatusAccepted {
		t.Fatalf("scoped token on %s = %d (%q), want 202", wakeScopeNSTenantA, code, resp.Message)
	}
	rig.mustBeWoken(wakeScopeNSTenantA, "box-a")

	// Cross-namespace with the tenant-a credential: 403 and no side effect.
	codeB, respB := rig.post(wakeScopeNSTenantB, "box-b", wakeScopeTokenA)
	if codeB != http.StatusForbidden {
		t.Fatalf("tenant-a credential on %s = %d (%q), want 403", wakeScopeNSTenantB, codeB, respB.Message)
	}
	rig.mustRemainStopped(wakeScopeNSTenantB, "box-b")

	// Cross-namespace in the other direction is symmetric.
	if code, resp := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeTokenB); code != http.StatusForbidden {
		t.Fatalf("tenant-b credential on %s = %d (%q), want 403", wakeScopeNSTenantA, code, resp.Message)
	}

	// A credential that is valid for the target namespace still wakes it.
	if code, resp := rig.post(wakeScopeNSTenantB, "box-b", wakeScopeTokenB); code != http.StatusAccepted {
		t.Fatalf("scoped token on %s = %d (%q), want 202", wakeScopeNSTenantB, code, resp.Message)
	}
	rig.mustBeWoken(wakeScopeNSTenantB, "box-b")

	// Unknown and missing credentials stay 401 (not 403).
	if code, _ := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeUnknownToken); code != http.StatusUnauthorized {
		t.Fatalf("unknown credential = %d, want 401", code)
	}
	if code, _ := rig.post(wakeScopeNSTenantA, "box-a", ""); code != http.StatusUnauthorized {
		t.Fatalf("missing credential = %d, want 401", code)
	}
}

// TestWakeAuthorizationDenialDoesNotRevealTargetDevBox pins that an
// unauthorized wake is rejected identically whether or not the target DevBox
// exists, so the wake API cannot be used to enumerate instances.
func TestWakeAuthorizationDenialDoesNotRevealTargetDevBox(t *testing.T) {
	t.Parallel()

	rig := newWakeScopeRig(t,
		wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA),
		wakeScopeScopedSecret(map[string]string{wakeScopeNSTenantA: wakeScopeTokenA}),
	)
	rig.srv.ScopedTokensSecretName = wakeScopeScopedSecretName
	rig.srv.ScopedTokensSecretNamespace = wakeScopeOperatorNS

	// An unknown credential is 401 for an existing and for a missing DevBox alike.
	existing, respExisting := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeUnknownToken)
	missing, respMissing := rig.post(wakeScopeNSTenantA, "does-not-exist", wakeScopeUnknownToken)
	if existing != http.StatusUnauthorized || missing != http.StatusUnauthorized {
		t.Fatalf("unknown credential responses = (%d, %d), want (401, 401)", existing, missing)
	}
	if respExisting.Message != respMissing.Message {
		t.Fatalf("unknown credential messages differ by target existence: %q vs %q", respExisting.Message, respMissing.Message)
	}
	rig.mustRemainStopped(wakeScopeNSTenantA, "box-a")

	// With the tenant-a credential the target namespace is authorized, so a
	// missing DevBox is still reported as 404 as before the change.
	if code, resp := rig.post(wakeScopeNSTenantA, "does-not-exist", wakeScopeTokenA); code != http.StatusNotFound {
		t.Fatalf("authorized wake of missing DevBox = %d (%q), want 404", code, resp.Message)
	}

	// Under a denial the two cases are indistinguishable: a credential valid for
	// tenant-a used on tenant-b is 403 either way, with the same body.
	scopedRig := newWakeScopeRig(t,
		wakeScopeStoppedAutoWakeBox("box-b", wakeScopeNSTenantB),
		wakeScopeScopedSecret(map[string]string{
			wakeScopeNSTenantA: wakeScopeTokenA,
			wakeScopeNSTenantB: wakeScopeTokenB,
		}),
	)
	scopedRig.srv.ScopedTokensSecretName = wakeScopeScopedSecretName
	scopedRig.srv.ScopedTokensSecretNamespace = wakeScopeOperatorNS

	codeExisting, respCrossExisting := scopedRig.post(wakeScopeNSTenantB, "box-b", wakeScopeTokenA)
	codeMissing, respCrossMissing := scopedRig.post(wakeScopeNSTenantB, "does-not-exist", wakeScopeTokenA)
	if codeExisting != http.StatusForbidden || codeMissing != http.StatusForbidden {
		t.Fatalf("cross-namespace denial responses = (%d, %d), want (403, 403)", codeExisting, codeMissing)
	}
	if respCrossExisting.Message != respCrossMissing.Message {
		t.Fatalf("cross-namespace denial messages differ by target existence: %q vs %q",
			respCrossExisting.Message, respCrossMissing.Message)
	}
	scopedRig.mustRemainStopped(wakeScopeNSTenantB, "box-b")
}

// TestWakeScopedTokenRotation covers rotating the scoped token Secret: the new
// credential takes effect without restarting the server, and the previous one
// stops authorizing.
func TestWakeScopedTokenRotation(t *testing.T) {
	t.Parallel()

	rotatedToken := wakeScopeTokenA + "-rotated"
	secret := wakeScopeScopedSecret(map[string]string{wakeScopeNSTenantA: wakeScopeTokenA})
	rig := newWakeScopeRig(t,
		wakeScopeStoppedAutoWakeBox("box-1", wakeScopeNSTenantA),
		wakeScopeStoppedAutoWakeBox("box-2", wakeScopeNSTenantA),
		secret,
	)
	rig.srv.ScopedTokensSecretName = wakeScopeScopedSecretName
	rig.srv.ScopedTokensSecretNamespace = wakeScopeOperatorNS

	if code, resp := rig.post(wakeScopeNSTenantA, "box-1", wakeScopeTokenA); code != http.StatusAccepted {
		t.Fatalf("pre-rotation wake = %d (%q), want 202", code, resp.Message)
	}
	rig.mustBeWoken(wakeScopeNSTenantA, "box-1")

	updated := &corev1.Secret{}
	if err := rig.client.Get(t.Context(), types.NamespacedName{
		Namespace: wakeScopeOperatorNS, Name: wakeScopeScopedSecretName,
	}, updated); err != nil {
		t.Fatalf("get scoped token Secret: %v", err)
	}
	updated.Data = map[string][]byte{wakeScopeNSTenantA: []byte(rotatedToken)}
	if err := rig.client.Update(t.Context(), updated); err != nil {
		t.Fatalf("rotate scoped token Secret: %v", err)
	}

	if code, resp := rig.post(wakeScopeNSTenantA, "box-2", wakeScopeTokenA); code != http.StatusUnauthorized {
		t.Fatalf("pre-rotation credential after rotation = %d (%q), want 401", code, resp.Message)
	}
	rig.mustRemainStopped(wakeScopeNSTenantA, "box-2")

	if code, resp := rig.post(wakeScopeNSTenantA, "box-2", rotatedToken); code != http.StatusAccepted {
		t.Fatalf("rotated credential = %d (%q), want 202", code, resp.Message)
	}
	rig.mustBeWoken(wakeScopeNSTenantA, "box-2")
}

// TestWakeScopedTokenCacheHonoursRefreshInterval pins the documented rotation
// latency: a cached read is reused until ScopedTokensRefreshInterval elapses, so
// an operator-visible rotation lag is bounded but not zero.
func TestWakeScopedTokenCacheHonoursRefreshInterval(t *testing.T) {
	t.Parallel()

	rig := newWakeScopeRig(t,
		wakeScopeStoppedAutoWakeBox("box-1", wakeScopeNSTenantA),
		wakeScopeStoppedAutoWakeBox("box-2", wakeScopeNSTenantA),
		wakeScopeScopedSecret(map[string]string{wakeScopeNSTenantA: wakeScopeTokenA}),
	)
	rig.srv.ScopedTokensSecretName = wakeScopeScopedSecretName
	rig.srv.ScopedTokensSecretNamespace = wakeScopeOperatorNS
	rig.srv.ScopedTokensRefreshInterval = time.Hour

	if code, resp := rig.post(wakeScopeNSTenantA, "box-1", wakeScopeTokenA); code != http.StatusAccepted {
		t.Fatalf("wake with cached credential = %d (%q), want 202", code, resp.Message)
	}

	updated := &corev1.Secret{}
	if err := rig.client.Get(t.Context(), types.NamespacedName{
		Namespace: wakeScopeOperatorNS, Name: wakeScopeScopedSecretName,
	}, updated); err != nil {
		t.Fatalf("get scoped token Secret: %v", err)
	}
	updated.Data = map[string][]byte{wakeScopeNSTenantA: []byte(wakeScopeTokenA + "-rotated")}
	if err := rig.client.Update(t.Context(), updated); err != nil {
		t.Fatalf("rotate scoped token Secret: %v", err)
	}

	// Still inside the refresh window: the cached credential keeps working.
	if code, resp := rig.post(wakeScopeNSTenantA, "box-2", wakeScopeTokenA); code != http.StatusAccepted {
		t.Fatalf("wake inside refresh interval = %d (%q), want 202 (cached read)", code, resp.Message)
	}
}

// TestWakeScopedSecretUnreadableFailsClosed pins that a configured but
// unreadable scoped token Secret authorizes nothing, including for the
// namespaces it would otherwise cover.
func TestWakeScopedSecretUnreadableFailsClosed(t *testing.T) {
	t.Parallel()

	rig := newWakeScopeRig(t, wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA))
	rig.srv.ScopedTokensSecretName = wakeScopeScopedSecretName
	rig.srv.ScopedTokensSecretNamespace = wakeScopeOperatorNS

	// The Secret does not exist in the fake client.
	if code, resp := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeTokenA); code != http.StatusUnauthorized {
		t.Fatalf("wake with unreadable scoped Secret = %d (%q), want 401", code, resp.Message)
	}
	rig.mustRemainStopped(wakeScopeNSTenantA, "box-a")

	// A configured Secret without a namespace cannot be read either.
	unscoped := newWakeScopeRig(t, wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA))
	unscoped.srv.ScopedTokensSecretName = wakeScopeScopedSecretName
	if code, resp := unscoped.post(wakeScopeNSTenantA, "box-a", wakeScopeTokenA); code != http.StatusUnauthorized {
		t.Fatalf("wake with namespace-less scoped Secret = %d (%q), want 401", code, resp.Message)
	}
	unscoped.mustRemainStopped(wakeScopeNSTenantA, "box-a")
}

// TestWakeScopedSecretIgnoresEmptyEntries pins that empty keys and empty values
// in the scoped token Secret can never authorize an empty credential.
func TestWakeScopedSecretIgnoresEmptyEntries(t *testing.T) {
	t.Parallel()

	rig := newWakeScopeRig(t,
		wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA),
		wakeScopeScopedSecret(map[string]string{
			wakeScopeNSTenantA: "",
			"":                 wakeScopeTokenB,
		}),
	)
	rig.srv.ScopedTokensSecretName = wakeScopeScopedSecretName
	rig.srv.ScopedTokensSecretNamespace = wakeScopeOperatorNS

	if code, resp := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeTokenB); code != http.StatusUnauthorized {
		t.Fatalf("wake with credential stored under an empty key = %d (%q), want 401", code, resp.Message)
	}
	if code, resp := rig.post(wakeScopeNSTenantA, "box-a", ""); code != http.StatusUnauthorized {
		t.Fatalf("wake with empty credential = %d (%q), want 401", code, resp.Message)
	}
	rig.mustRemainStopped(wakeScopeNSTenantA, "box-a")
}

// TestWakeScopedCredentialTakesPrecedenceOverLegacyToken pins that a namespace
// scoped credential is authorized for its namespace even when the legacy token
// is configured with a non-overlapping allowlist.
func TestWakeScopedCredentialTakesPrecedenceOverLegacyToken(t *testing.T) {
	t.Parallel()

	rig := newWakeScopeRig(t,
		wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA),
		wakeScopeStoppedAutoWakeBox("box-b", wakeScopeNSTenantB),
		wakeScopeScopedSecret(map[string]string{wakeScopeNSTenantA: wakeScopeTokenA}),
	)
	rig.srv.ScopedTokensSecretName = wakeScopeScopedSecretName
	rig.srv.ScopedTokensSecretNamespace = wakeScopeOperatorNS
	rig.srv.AuthToken = wakeScopeLegacyToken
	rig.srv.AuthTokenNamespaces = []string{wakeScopeNSTenantB}

	if code, resp := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeTokenA); code != http.StatusAccepted {
		t.Fatalf("scoped credential wake = %d (%q), want 202", code, resp.Message)
	}
	rig.mustBeWoken(wakeScopeNSTenantA, "box-a")

	if code, resp := rig.post(wakeScopeNSTenantB, "box-b", wakeScopeLegacyToken); code != http.StatusAccepted {
		t.Fatalf("legacy credential on allowlisted namespace = %d (%q), want 202", code, resp.Message)
	}
	rig.mustBeWoken(wakeScopeNSTenantB, "box-b")

	// The legacy token stays forbidden outside its allowlist even while scoped
	// credentials exist.
	if code, resp := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeLegacyToken); code != http.StatusForbidden {
		t.Fatalf("legacy credential outside its allowlist = %d (%q), want 403", code, resp.Message)
	}
}

// TestWakeAuthWithoutConfiguredCredentialIsUnchanged pins the pre-existing
// fail-open branch as out of scope for this change: with neither a legacy token
// nor a scoped token Secret configured, wake requests are still unauthenticated.
// Changing this branch is tracked separately (issue #121's adjacent variant).
func TestWakeAuthWithoutConfiguredCredentialIsUnchanged(t *testing.T) {
	t.Parallel()

	rig := newWakeScopeRig(t, wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA))

	if code, resp := rig.post(wakeScopeNSTenantA, "box-a", ""); code != http.StatusAccepted {
		t.Fatalf("wake without configured credential = %d (%q), want 202 (unchanged fail-open)", code, resp.Message)
	}
	rig.mustBeWoken(wakeScopeNSTenantA, "box-a")
}

// TestWakeAuthRejectsMalformedAuthorizationHeaders pins the bearer parsing
// contract used by the credential check.
func TestWakeAuthRejectsMalformedAuthorizationHeaders(t *testing.T) {
	t.Parallel()

	rig := newWakeScopeRig(t, wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA))
	rig.srv.AuthToken = wakeScopeLegacyToken
	rig.srv.AuthTokenNamespaces = []string{wakeScopeNSTenantA}

	for _, header := range []string{
		wakeScopeLegacyToken,            // no scheme
		"Basic " + wakeScopeLegacyToken, // wrong scheme
		"Bearer",                        // scheme without a credential
		"Bearer ",                       // empty credential
		"Bearer " + wakeScopeUnknownToken,
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/wake/"+wakeScopeNSTenantA+"/box-a", nil)
		req.Header.Set("Authorization", header)
		rig.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("Authorization %q = %d, want 401", header, rec.Code)
		}
	}
	rig.mustRemainStopped(wakeScopeNSTenantA, "box-a")

	// A case-insensitive scheme with the configured credential is accepted.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/wake/"+wakeScopeNSTenantA+"/box-a", nil)
	req.Header.Set("Authorization", "bearer "+wakeScopeLegacyToken)
	rig.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("lowercase bearer scheme = %d, want 202", rec.Code)
	}
}

// TestWakeRequestPathValidationPrecedesAuthorization pins the request ordering:
// a malformed target path is rejected with 400 before the credential decision,
// so the namespace compared against the allowlist (and logged on a denial) is
// always well formed. Note this is the one intentional HTTP contract change of
// the fix: such a request used to answer 401 when no credential was presented.
func TestWakeRequestPathValidationPrecedesAuthorization(t *testing.T) {
	t.Parallel()

	rig := newWakeScopeRig(t, wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA))
	rig.srv.AuthToken = wakeScopeLegacyToken
	rig.srv.AuthTokenNamespaces = []string{wakeScopeNSTenantA}

	for _, path := range []string{"/wake/UPPER/box-a", "/wake/bad_ns/box-a", "/wake/team-a/BAD_NAME"} {
		for _, credential := range []string{"", "Bearer " + wakeScopeLegacyToken, "Bearer " + wakeScopeUnknownToken} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, path, nil)
			if credential != "" {
				req.Header.Set("Authorization", credential)
			}
			rig.handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST %s with %q = %d, want 400", path, credential, rec.Code)
			}
		}
	}
	rig.mustRemainStopped(wakeScopeNSTenantA, "box-a")
}

// TestWakeLegacyAllowlistMatchIsExact pins that allowlist entries are matched
// exactly, so a similarly named namespace is not accidentally authorized.
func TestWakeLegacyAllowlistMatchIsExact(t *testing.T) {
	t.Parallel()

	rig := newWakeScopeRig(t, wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA))
	rig.srv.AuthToken = wakeScopeLegacyToken
	rig.srv.AuthTokenNamespaces = []string{wakeScopeNSTenantA + "-other", " " + wakeScopeNSTenantB + " "}

	if code, resp := rig.post(wakeScopeNSTenantA, "box-a", wakeScopeLegacyToken); code != http.StatusForbidden {
		t.Fatalf("non-matching allowlist entry = %d (%q), want 403", code, resp.Message)
	}
	rig.mustRemainStopped(wakeScopeNSTenantA, "box-a")

	exact := newWakeScopeRig(t, wakeScopeStoppedAutoWakeBox("box-a", wakeScopeNSTenantA))
	exact.srv.AuthToken = wakeScopeLegacyToken
	exact.srv.AuthTokenNamespaces = []string{" " + wakeScopeNSTenantA + " "}
	if code, resp := exact.post(wakeScopeNSTenantA, "box-a", wakeScopeLegacyToken); code != http.StatusAccepted {
		t.Fatalf("padded allowlist entry = %d (%q), want 202", code, resp.Message)
	}
	exact.mustBeWoken(wakeScopeNSTenantA, "box-a")
}
