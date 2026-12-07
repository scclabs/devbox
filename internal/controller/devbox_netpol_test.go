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
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func newNetpolTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	if err := networkingv1.AddToScheme(s); err != nil {
		t.Fatalf("add networking scheme: %v", err)
	}
	return s
}

func TestTenantNetworkPolicyRules(t *testing.T) {
	t.Parallel()

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "isolated-box",
			Namespace: "team-netpol",
			UID:       types.UID("uid-netpol-1"),
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Access: devpilotv1alpha1.DevBoxAccess{
				SSH: &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{testUserKey}},
				Ports: []devpilotv1alpha1.DevBoxPort{
					{Name: testTplPortWeb, Port: 8080, Protocol: ProtocolHTTP},
					{Name: "db", Port: 5432, Protocol: ProtocolTCP},
				},
			},
		},
	}

	np := tenantNetworkPolicy(box)
	if np.Name != box.Name+NetworkPolicySuffix || np.Namespace != box.Namespace {
		t.Fatalf("unexpected metadata: %s/%s", np.Namespace, np.Name)
	}
	if np.Spec.PodSelector.MatchLabels[LabelManagedBy] != ValueManagedBy ||
		np.Spec.PodSelector.MatchLabels[LabelDevBoxName] != box.Name {
		t.Fatalf("unexpected PodSelector: %+v", np.Spec.PodSelector)
	}
	wantTypes := []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}
	if !slices.Equal(np.Spec.PolicyTypes, wantTypes) {
		t.Fatalf("PolicyTypes = %v, want %v", np.Spec.PolicyTypes, wantTypes)
	}

	// Ingress: rule 0 = same-namespace pods; rule 1 = any namespace on SSH 22 + 8080 + 5432.
	if len(np.Spec.Ingress) != 2 {
		t.Fatalf("Ingress rule count = %d, want 2: %+v", len(np.Spec.Ingress), np.Spec.Ingress)
	}
	if len(np.Spec.Ingress[0].From) != 1 || np.Spec.Ingress[0].From[0].PodSelector == nil ||
		np.Spec.Ingress[0].From[0].NamespaceSelector != nil {
		t.Fatalf("Ingress[0] should allow same-namespace pods, got %+v", np.Spec.Ingress[0])
	}
	if len(np.Spec.Ingress[1].From) != 1 || np.Spec.Ingress[1].From[0].NamespaceSelector == nil {
		t.Fatalf("Ingress[1] should allow cross-namespace gateway access, got %+v", np.Spec.Ingress[1])
	}
	ingressPorts := make([]int32, 0, len(np.Spec.Ingress[1].Ports))
	for _, p := range np.Spec.Ingress[1].Ports {
		if p.Port == nil || p.Protocol == nil || *p.Protocol != corev1.ProtocolTCP {
			t.Fatalf("unexpected ingress port entry: %+v", p)
		}
		ingressPorts = append(ingressPorts, p.Port.IntVal)
	}
	if !slices.Equal(ingressPorts, []int32{SSHPort, 8080, 5432}) {
		t.Fatalf("Ingress[1] ports = %v, want [22 8080 5432]", ingressPorts)
	}

	// Egress: rule 0 = DNS UDP/TCP 53; rule 1 = same-namespace pods; rule 2 = 0.0.0.0/0 except 169.254.0.0/16.
	if len(np.Spec.Egress) != 3 {
		t.Fatalf("Egress rule count = %d, want 3: %+v", len(np.Spec.Egress), np.Spec.Egress)
	}
	dnsPorts := np.Spec.Egress[0].Ports
	if len(dnsPorts) != 2 ||
		*dnsPorts[0].Protocol != corev1.ProtocolUDP || dnsPorts[0].Port.IntVal != dnsServicePort ||
		*dnsPorts[1].Protocol != corev1.ProtocolTCP || dnsPorts[1].Port.IntVal != dnsServicePort {
		t.Fatalf("Egress[0] should allow UDP/TCP 53 DNS, got %+v", np.Spec.Egress[0])
	}
	if len(np.Spec.Egress[1].To) != 1 || np.Spec.Egress[1].To[0].PodSelector == nil {
		t.Fatalf("Egress[1] should allow same-namespace pods, got %+v", np.Spec.Egress[1])
	}
	ipBlock := np.Spec.Egress[2].To[0].IPBlock
	wantExcept := []string{cloudMetadataLinkLocalCIDR, alibabaMetadataCIDR}
	if ipBlock == nil || ipBlock.CIDR != "0.0.0.0/0" || !slices.Equal(ipBlock.Except, wantExcept) {
		t.Fatalf("Egress[2] IPBlock = %+v, want 0.0.0.0/0 except %v", ipBlock, wantExcept)
	}
}

func TestEnsureTenantNetworkPolicyCreateUpdateAndIdempotency(t *testing.T) {
	t.Parallel()

	s := newNetpolTestScheme(t)
	fc := fake.NewClientBuilder().WithScheme(s).Build()
	r := &DevBoxReconciler{
		Client: fc,
		Scheme: s,
		Config: Config{EnableTenantNetworkPolicy: true},
	}

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "reconcile-box",
			Namespace: "team-netpol",
			UID:       types.UID("uid-netpol-2"),
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Access: devpilotv1alpha1.DevBoxAccess{
				SSH: &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{testUserKey}},
			},
		},
	}

	if err := r.ensureTenantNetworkPolicy(t.Context(), box); err != nil {
		t.Fatalf("ensureTenantNetworkPolicy(create) error = %v", err)
	}

	key := client.ObjectKey{Namespace: box.Namespace, Name: box.Name + NetworkPolicySuffix}
	np := &networkingv1.NetworkPolicy{}
	if err := fc.Get(t.Context(), key, np); err != nil {
		t.Fatalf("get created NetworkPolicy: %v", err)
	}
	if !metav1.IsControlledBy(np, box) {
		t.Fatalf("NetworkPolicy is not controlled by DevBox: %+v", np.OwnerReferences)
	}
	if np.Labels[LabelManagedBy] != ValueManagedBy || np.Labels[LabelDevBoxName] != box.Name {
		t.Fatalf("unexpected NetworkPolicy labels: %+v", np.Labels)
	}

	// Idempotent no-op when spec has not changed.
	rvBefore := np.ResourceVersion
	if err := r.ensureTenantNetworkPolicy(t.Context(), box); err != nil {
		t.Fatalf("ensureTenantNetworkPolicy(noop) error = %v", err)
	}
	if err := fc.Get(t.Context(), key, np); err != nil {
		t.Fatalf("get NetworkPolicy after noop: %v", err)
	}
	if np.ResourceVersion != rvBefore {
		t.Fatalf("ResourceVersion changed on no-op reconcile: %s -> %s", rvBefore, np.ResourceVersion)
	}

	// Removing SSH updates the NetworkPolicy to keep only same-namespace ingress.
	box.Spec.Access.SSH = nil
	if err := r.ensureTenantNetworkPolicy(t.Context(), box); err != nil {
		t.Fatalf("ensureTenantNetworkPolicy(update) error = %v", err)
	}
	if err := fc.Get(t.Context(), key, np); err != nil {
		t.Fatalf("get updated NetworkPolicy: %v", err)
	}
	if len(np.Spec.Ingress) != 1 {
		t.Fatalf("expected 1 ingress rule after removing all access ports, got %+v", np.Spec.Ingress)
	}
}

func TestEnsureTenantNetworkPolicyDisabledDeletesOwnedOnly(t *testing.T) {
	t.Parallel()

	s := newNetpolTestScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cleanup-box",
			Namespace: "team-netpol-del",
			UID:       types.UID("uid-netpol-3"),
		},
	}

	fc := fake.NewClientBuilder().WithScheme(s).Build()
	r := &DevBoxReconciler{
		Client: fc,
		Scheme: s,
		Config: Config{EnableTenantNetworkPolicy: true},
	}

	// Create while enabled, then disable and confirm idempotent deletion.
	if err := r.ensureTenantNetworkPolicy(t.Context(), box); err != nil {
		t.Fatalf("create NetworkPolicy: %v", err)
	}
	r.Config.EnableTenantNetworkPolicy = false
	if err := r.ensureTenantNetworkPolicy(t.Context(), box); err != nil {
		t.Fatalf("delete NetworkPolicy when disabled: %v", err)
	}
	key := client.ObjectKey{Namespace: box.Namespace, Name: box.Name + NetworkPolicySuffix}
	if err := fc.Get(t.Context(), key, &networkingv1.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected owned NetworkPolicy to be deleted, got %v", err)
	}
	if err := r.ensureTenantNetworkPolicy(t.Context(), box); err != nil {
		t.Fatalf("idempotent delete when absent: %v", err)
	}

	// A foreign (user-created) NetworkPolicy with the same name must never be deleted when disabled,
	// and must fail with errResourceNotOwned when enabled.
	foreign := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
	}
	if err := fc.Create(t.Context(), foreign); err != nil {
		t.Fatalf("create foreign NetworkPolicy: %v", err)
	}
	if err := r.ensureTenantNetworkPolicy(t.Context(), box); err != nil {
		t.Fatalf("disabled reconcile should ignore foreign NetworkPolicy, got %v", err)
	}
	if err := fc.Get(t.Context(), key, &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("foreign NetworkPolicy should remain intact when disabled, got %v", err)
	}

	r.Config.EnableTenantNetworkPolicy = true
	if err := r.ensureTenantNetworkPolicy(t.Context(), box); !errors.Is(err, errResourceNotOwned) {
		t.Fatalf("enabled reconcile with foreign NetworkPolicy = %v, want errResourceNotOwned", err)
	}
}
