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
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const testForwardingPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINdamAGCsQq31Uv+08lkBzoO4XLz2qYjJa8CGmj3B1Ea test@example.com"

func TestAllowLocalPortForwardingDefaultsTemplatePodAndHash(t *testing.T) {
	t.Parallel()

	boolPtr := func(v bool) *bool { return &v }
	const testFwdNS = "fwd-ns"
	makeBox := func(allowLocal *bool) *devpilotv1alpha1.DevBox {
		return &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "box-fwd", Namespace: testFwdNS},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image: testUbuntuImage,
				Access: devpilotv1alpha1.DevBoxAccess{
					SSH: &devpilotv1alpha1.SSHAccess{
						AuthorizedKeys:           []string{testForwardingPubKey},
						AllowLocalPortForwarding: allowLocal,
					},
				},
			},
		}
	}

	boxNil := makeBox(nil)
	boxTrue := makeBox(boolPtr(true))
	boxFalse := makeBox(boolPtr(false))

	if !boxNil.Spec.Access.SSH.LocalPortForwardingEnabled() {
		t.Fatal("nil AllowLocalPortForwarding must default to true")
	}
	if !boxTrue.Spec.Access.SSH.LocalPortForwardingEnabled() {
		t.Fatal("explicit true AllowLocalPortForwarding must report true")
	}
	if boxFalse.Spec.Access.SSH.LocalPortForwardingEnabled() {
		t.Fatal("explicit false AllowLocalPortForwarding must report false")
	}

	// Pod spec hash MUST be identical for nil vs explicit true (zero rolling
	// restarts for existing DevBoxes on operator upgrade), and distinct for false.
	img := ImageInfo{ImageRef: testUbuntuImage, Digest: "sha256:abc"}
	hNil, err := specHashWithConfig(Config{}, boxNil, "box-fwd-rootdisk", img)
	if err != nil {
		t.Fatalf("specHash(nil): %v", err)
	}
	hTrue, err := specHashWithConfig(Config{}, boxTrue, "box-fwd-rootdisk", img)
	if err != nil {
		t.Fatalf("specHash(true): %v", err)
	}
	hFalse, err := specHashWithConfig(Config{}, boxFalse, "box-fwd-rootdisk", img)
	if err != nil {
		t.Fatalf("specHash(false): %v", err)
	}
	if hNil != hTrue {
		t.Fatalf("specHash(nil)=%s != specHash(true)=%s; upgrade would restart running pods", hNil, hTrue)
	}
	if hNil == hFalse {
		t.Fatalf("specHash(false)=%s must differ from enabled hash %s", hFalse, hNil)
	}

	// devbox-init argv only emits --ssh-allow-local-port-forwarding=false when disabled.
	argvNil := devBoxCommand(boxNil, img)
	if slices.Contains(argvNil, "--ssh-allow-local-port-forwarding=false") {
		t.Fatalf("unexpected disable flag in default argv: %v", argvNil)
	}
	argvFalse := devBoxCommand(boxFalse, img)
	if !slices.Contains(argvFalse, "--ssh-allow-local-port-forwarding=false") {
		t.Fatalf("missing --ssh-allow-local-port-forwarding=false in argv: %v", argvFalse)
	}

	// Template inheritance: nil inherits false; explicit true overrides template false.
	tplDefaults := &devpilotv1alpha1.DevBoxTemplateDefaults{
		Access: &devpilotv1alpha1.DevBoxAccess{
			SSH: &devpilotv1alpha1.SSHAccess{
				AllowLocalPortForwarding: boolPtr(false),
			},
		},
	}
	effInherited := applyDevBoxTemplateDefaults(boxNil, tplDefaults)
	if effInherited.Spec.Access.SSH.LocalPortForwardingEnabled() {
		t.Fatal("nil DevBox must inherit AllowLocalPortForwarding=false from template")
	}
	effOverride := applyDevBoxTemplateDefaults(boxTrue, tplDefaults)
	if !effOverride.Spec.Access.SSH.LocalPortForwardingEnabled() {
		t.Fatal("explicit true DevBox must override AllowLocalPortForwarding=false from template")
	}
}

func TestDesiredSSHRouteForwardingAndLegacyCRDFallback(t *testing.T) {
	t.Parallel()

	boolPtr := func(v bool) *bool { return &v }
	const testGatewayNS = "gw-ns"
	r := &DevBoxReconciler{
		Config: Config{
			AccessSSHGateway: types.NamespacedName{Namespace: testGatewayNS, Name: testProfileMain},
			AccessSSHSection: AppProtocolSSH,
		},
	}

	// 1. Default SSHAccess (AllowLocalPortForwarding nil -> true, remote/agent false).
	boxDefault := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu", Namespace: "fwd-ns", UID: "uid-1"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Access: devpilotv1alpha1.DevBoxAccess{
				SSH: &devpilotv1alpha1.SSHAccess{
					AuthorizedKeys: []string{testForwardingPubKey},
				},
			},
		},
	}
	routeDefault := r.desiredSSHRoute(boxDefault, []string{testForwardingPubKey}, testForwardingPubKey, true)
	rules, _, _ := unstructured.NestedSlice(routeDefault.Object, fieldSpec, fieldRules)
	fwd, ok := rules[0].(map[string]any)["forwarding"].(map[string]any)
	if !ok {
		t.Fatalf("expected forwarding map on default SSHRoute, got %#v", rules[0])
	}
	if fwd["local"] != sshForwardingModeLoopbackOnly || fwd["remote"] != sshForwardingModeDisabled {
		t.Fatalf("unexpected default forwarding: %#v", fwd)
	}
	if _, hasAgent := fwd["agent"]; hasAgent {
		t.Fatalf("agent should be omitted when false, got %#v", fwd)
	}

	// 2. All three enabled.
	boxAll := boxDefault.DeepCopy()
	boxAll.Spec.Access.SSH.AllowAgentForwarding = true
	boxAll.Spec.Access.SSH.AllowReversePortForwarding = true
	routeAll := r.desiredSSHRoute(boxAll, []string{testForwardingPubKey}, testForwardingPubKey, true)
	rulesAll, _, _ := unstructured.NestedSlice(routeAll.Object, fieldSpec, fieldRules)
	fwdAll := rulesAll[0].(map[string]any)["forwarding"].(map[string]any)
	if fwdAll["local"] != sshForwardingModeLoopbackOnly || fwdAll["remote"] != sshForwardingModeLoopbackOnly || fwdAll["agent"] != true {
		t.Fatalf("unexpected all-enabled forwarding: %#v", fwdAll)
	}

	// 3. All disabled -> forwarding field omitted entirely.
	boxNone := boxDefault.DeepCopy()
	boxNone.Spec.Access.SSH.AllowLocalPortForwarding = boolPtr(false)
	routeNone := r.desiredSSHRoute(boxNone, []string{testForwardingPubKey}, testForwardingPubKey, true)
	rulesNone, _, _ := unstructured.NestedSlice(routeNone.Object, fieldSpec, fieldRules)
	if _, exists := rulesNone[0].(map[string]any)["forwarding"]; exists {
		t.Fatalf("expected forwarding to be omitted when all disabled, got %#v", rulesNone[0])
	}

	// 4. Legacy CRD fallback: first SSA rejects unknown field "forwarding",
	// controller caches fallback and retries without forwarding immediately.
	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{sshRouteGVK.GroupVersion()})
	mapper.Add(sshRouteGVK, meta.RESTScopeNamespace)

	var applyCalls int
	var applyPayloads []string
	fc := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(mapper).
		WithInterceptorFuncs(interceptor.Funcs{
			Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				applyCalls++
				raw, _ := json.Marshal(obj)
				s := string(raw)
				applyPayloads = append(applyPayloads, s)
				if strings.Contains(s, `"forwarding"`) {
					return apierrors.NewBadRequest(`SSHRoute.sshgw.scclabs.dev "gpu" is invalid: strict decoding error: unknown field "spec.rules[0].forwarding"`)
				}
				return nil
			},
		}).
		Build()

	reconciler := &DevBoxReconciler{
		Client: fc,
		Config: Config{
			AccessSSHGateway: types.NamespacedName{Namespace: testGatewayNS, Name: testProfileMain},
			AccessSSHHost:    "ssh.example.com:2222",
		},
	}
	// Pre-populate trusted keys cache so reconcileSSHRoute skips secret lookup.
	mc := reconciler.metadataCache()
	mc.mu.Lock()
	_, mc.keysRef, mc.keysAuto = reconciler.trustedKeysTarget()
	mc.keysKind = TrustedKeysKindSecret
	mc.keysExp = timeNow().Add(gatewayMetadataCacheTTL)
	mc.mu.Unlock()

	if !isSSHRouteForwardingUnsupportedError(apierrors.NewBadRequest(`strict decoding error: unknown field "spec.rules[0].forwarding"`)) {
		t.Fatal("isSSHRouteForwardingUnsupportedError returned false for strict decoding error")
	}
	if isSSHRouteForwardingUnsupportedError(errors.New("transient connection reset")) {
		t.Fatal("isSSHRouteForwardingUnsupportedError returned true for unrelated error")
	}

	// First reconcile tries with forwarding -> rejected -> immediately retries without forwarding and caches fallback.
	addr, out, err := reconciler.reconcileSSHRoute(context.Background(), boxDefault, testForwardingPubKey)
	if err != nil {
		t.Fatalf("reconcileSSHRoute legacy fallback error = %v", err)
	}
	if addr == "" || out == nil {
		t.Fatalf("expected published endpoint and outcome, got addr=%q out=%+v", addr, out)
	}
	if applyCalls != 2 || !strings.Contains(applyPayloads[0], `"forwarding"`) || strings.Contains(applyPayloads[1], `"forwarding"`) {
		t.Fatalf("expected 2 apply calls (with forwarding, then without), got calls=%d payloads=%v", applyCalls, applyPayloads)
	}
	if !mc.sshRouteForwardingUnsupported() {
		t.Fatal("expected legacy CRD fallback to be cached")
	}

	// Second reconcile skips forwarding immediately (1 apply call).
	if _, _, err := reconciler.reconcileSSHRoute(context.Background(), boxDefault, testForwardingPubKey); err != nil {
		t.Fatalf("second reconcileSSHRoute error = %v", err)
	}
	if applyCalls != 3 || strings.Contains(applyPayloads[2], `"forwarding"`) {
		t.Fatalf("expected cached fallback to skip forwarding on 2nd reconcile, got calls=%d", applyCalls)
	}
}
