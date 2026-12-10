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
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func TestPortAuthSecretLifecycleAndRouteAnnotations(t *testing.T) {
	const testAuthNS = "auth-ns"
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ml-box",
			Namespace: testAuthNS,
			UID:       types.UID("11111111-1111-1111-1111-111111111111"),
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box).Build()
	r := &DevBoxReconciler{
		Client: c,
		Scheme: scheme,
		Config: Config{
			AccessHTTPGateway: types.NamespacedName{Namespace: "gateway-system", Name: "shared-gw"},
			AccessHTTPSection: "https",
		},
	}

	// 1. Managed Basic auth port generates a Secret with username, password, and valid bcrypt htpasswd.
	jupyterPort := devpilotv1alpha1.DevBoxPort{
		Name:     "jupyter",
		Port:     8888,
		Protocol: ProtocolHTTP,
		Auth:     &devpilotv1alpha1.DevBoxPortAuth{Mode: devpilotv1alpha1.PortAuthModeBasic},
	}
	secName, managed, err := r.ensurePortAuthSecret(ctx, box, jupyterPort)
	if err != nil {
		t.Fatalf("ensurePortAuthSecret(basic) error = %v", err)
	}
	if !managed || secName != "ml-box-port-jupyter-auth" {
		t.Fatalf("ensurePortAuthSecret(basic) = (%q, %v), want (ml-box-port-jupyter-auth, true)", secName, managed)
	}
	sec := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testAuthNS, Name: secName}, sec); err != nil {
		t.Fatalf("get managed basic secret: %v", err)
	}
	pw := string(sec.Data[portAuthKeyPassword])
	ht := strings.TrimSpace(string(sec.Data[portAuthKeyHTPasswd]))
	parts := strings.SplitN(ht, ":", 2)
	if len(parts) != 2 || parts[0] != portAuthDefaultUsername {
		t.Fatalf("unexpected htpasswd format: %q", ht)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(parts[1]), []byte(pw)); err != nil {
		t.Fatalf("bcrypt hash does not match password: %v", err)
	}
	// Idempotent re-reconcile preserves the generated password.
	if _, _, err := r.ensurePortAuthSecret(ctx, box, jupyterPort); err != nil {
		t.Fatalf("second ensurePortAuthSecret(basic) error = %v", err)
	}
	secAgain := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testAuthNS, Name: secName}, secAgain); err != nil {
		t.Fatalf("re-get managed basic secret: %v", err)
	}
	if string(secAgain.Data[portAuthKeyPassword]) != pw {
		t.Fatalf("password rotated unexpectedly on idempotent reconcile")
	}

	// Route annotations for Basic: strip-authorization defaults to false.
	routeBasic := r.desiredHTTPRoute(box, httpRouteGVK, "ml-box-jupyter", "jupyter.example.com", jupyterPort, secName, false)
	ann := routeBasic.GetAnnotations()
	if ann[devpilotv1alpha1.AnnotationAuthMode] != "basic" ||
		ann[devpilotv1alpha1.AnnotationAuthSecret] != secName ||
		ann[devpilotv1alpha1.AnnotationAuthStripAuthorization] != "false" {
		t.Fatalf("unexpected basic route annotations: %+v", ann)
	}

	// 2. Managed Bearer auth port generates token + tokens and defaults strip-authorization to true.
	vllmPort := devpilotv1alpha1.DevBoxPort{
		Name:     "vllm",
		Port:     8000,
		Protocol: ProtocolHTTP,
		Auth:     &devpilotv1alpha1.DevBoxPortAuth{Mode: devpilotv1alpha1.PortAuthModeBearer},
	}
	vllmSecName, managed, err := r.ensurePortAuthSecret(ctx, box, vllmPort)
	if err != nil {
		t.Fatalf("ensurePortAuthSecret(bearer) error = %v", err)
	}
	if !managed || vllmSecName != "ml-box-port-vllm-auth" {
		t.Fatalf("ensurePortAuthSecret(bearer) = (%q, %v)", vllmSecName, managed)
	}
	routeBearer := r.desiredHTTPRoute(box, httpRouteGVK, "ml-box-vllm", "vllm.example.com", vllmPort, vllmSecName, false)
	annBearer := routeBearer.GetAnnotations()
	if annBearer[devpilotv1alpha1.AnnotationAuthMode] != "bearer" ||
		annBearer[devpilotv1alpha1.AnnotationAuthSecret] != vllmSecName ||
		annBearer[devpilotv1alpha1.AnnotationAuthStripAuthorization] != "true" {
		t.Fatalf("unexpected bearer route annotations: %+v", annBearer)
	}

	// 3. Explicit secretRef does not create a managed Secret.
	customPort := devpilotv1alpha1.DevBoxPort{
		Name:     testPortAPI,
		Port:     9000,
		Protocol: ProtocolHTTP,
		Auth: &devpilotv1alpha1.DevBoxPortAuth{
			Mode:      devpilotv1alpha1.PortAuthModeBearer,
			SecretRef: &corev1.LocalObjectReference{Name: "team-api-tokens"},
		},
	}
	gotSec, managed, err := r.ensurePortAuthSecret(ctx, box, customPort)
	if err != nil || managed || gotSec != "team-api-tokens" {
		t.Fatalf("ensurePortAuthSecret(custom) = (%q, %v, %v), want (team-api-tokens, false, nil)", gotSec, managed, err)
	}

	// 4. Prune deletes stale managed port auth secrets.
	if err := r.prunePortAuthSecrets(ctx, box, []string{secName}); err != nil {
		t.Fatalf("prunePortAuthSecrets error = %v", err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testAuthNS, Name: vllmSecName}, &corev1.Secret{}); !isNotFound(err) {
		t.Fatalf("expected stale secret %q to be pruned, got err=%v", vllmSecName, err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testAuthNS, Name: secName}, &corev1.Secret{}); err != nil {
		t.Fatalf("expected kept secret %q to remain, got err=%v", secName, err)
	}
}
