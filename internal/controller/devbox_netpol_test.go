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
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func newNetpolTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := networkingv1.AddToScheme(s); err != nil {
		t.Fatalf("add networking scheme: %v", err)
	}
	return s
}

const (
	testNetPolGWHTTP        = "gw-http"
	testNetPolGWSSH         = "gw-ssh"
	testNetPolAppLabel      = "app"
	testNetPolGWVal         = "gateway"
	testNetPolBlockedV4     = "10.96.0.0/12"
	testNetPolEgressHarbor  = "harbor"
	testNetPolEgressIngress = "ingress-nginx"
	testNetPolBlockedV6     = "fd00:1234::/32"
)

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

	cfg := Config{
		AccessHTTPGateway:                   types.NamespacedName{Namespace: testNetPolGWHTTP, Name: "main"},
		AccessSSHGateway:                    types.NamespacedName{Namespace: testNetPolGWSSH, Name: AppProtocolSSH},
		TenantNetPolGatewayPodSelector:      map[string]string{testNetPolAppLabel: testNetPolGWVal},
		TenantNetPolBlockedCIDRs:            []string{testNetPolBlockedV4, testNetPolBlockedV6},
		TenantNetPolAllowedInternalCIDRs:    []string{"10.243.147.247/32"},
		TenantNetPolAllowedEgressNamespaces: []string{testNetPolEgressIngress, testNetPolEgressHarbor, testNetPolEgressIngress},
	}

	np := tenantNetworkPolicy(box, cfg)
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

	assertTenantNetpolIngress(t, np)
	assertTenantNetpolEgress(t, np)

	// Without any configured gateway namespaces, no wildcard cross-namespace ingress rule is emitted.
	noGW := tenantNetworkPolicy(box, Config{})
	if len(noGW.Spec.Ingress) != 1 {
		t.Fatalf("expected only same-namespace ingress without configured gateways, got %+v", noGW.Spec.Ingress)
	}
}

func assertTenantNetpolIngress(t *testing.T, np *networkingv1.NetworkPolicy) {
	t.Helper()
	// Ingress: rule 0 = same-namespace pods; rule 1 = scoped gateway namespaces on SSH 22 + 8080 + 5432.
	if len(np.Spec.Ingress) != 2 {
		t.Fatalf("Ingress rule count = %d, want 2: %+v", len(np.Spec.Ingress), np.Spec.Ingress)
	}
	if len(np.Spec.Ingress[0].From) != 1 || np.Spec.Ingress[0].From[0].PodSelector == nil ||
		np.Spec.Ingress[0].From[0].NamespaceSelector != nil {
		t.Fatalf("Ingress[0] should allow same-namespace pods, got %+v", np.Spec.Ingress[0])
	}
	if len(np.Spec.Ingress[1].From) != 2 {
		t.Fatalf("Ingress[1] should allow 2 scoped gateway namespaces, got %+v", np.Spec.Ingress[1].From)
	}
	for i, wantNS := range []string{testNetPolGWHTTP, testNetPolGWSSH} {
		peer := np.Spec.Ingress[1].From[i]
		if peer.NamespaceSelector == nil || peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != wantNS {
			t.Fatalf("Ingress[1].From[%d] NamespaceSelector = %+v, want %s", i, peer.NamespaceSelector, wantNS)
		}
		if peer.PodSelector == nil || peer.PodSelector.MatchLabels[testNetPolAppLabel] != testNetPolGWVal {
			t.Fatalf("Ingress[1].From[%d] PodSelector = %+v, want app=gateway", i, peer.PodSelector)
		}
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
}

func assertTenantNetpolEgress(t *testing.T, np *networkingv1.NetworkPolicy) {
	t.Helper()
	// Egress: rule 0 = kube-system DNS (53/5353); rule 1 = same-namespace pods;
	// rule 2 = IPv4 external; rule 3 = IPv6 external; rule 4 = allowed internal CIDR;
	// rule 5 = allowed egress namespaces.
	if len(np.Spec.Egress) != 6 {
		t.Fatalf("Egress rule count = %d, want 6: %+v", len(np.Spec.Egress), np.Spec.Egress)
	}
	dnsRule := np.Spec.Egress[0]
	if len(dnsRule.To) != 1 || dnsRule.To[0].NamespaceSelector == nil ||
		dnsRule.To[0].NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != kubeSystemNamespace {
		t.Fatalf("Egress[0] should scope DNS to kube-system, got %+v", dnsRule.To)
	}
	if len(dnsRule.Ports) != 4 {
		t.Fatalf("Egress[0] should allow UDP/TCP 53 and 5353 DNS, got %+v", dnsRule.Ports)
	}
	if len(np.Spec.Egress[1].To) != 1 || np.Spec.Egress[1].To[0].PodSelector == nil {
		t.Fatalf("Egress[1] should allow same-namespace pods, got %+v", np.Spec.Egress[1])
	}
	ipv4Block := np.Spec.Egress[2].To[0].IPBlock
	for _, wantCIDR := range []string{
		ipv4ThisNetworkCIDR,
		rfc1918ClassACIDR,
		cgnatCIDR,
		alibabaMetadataCIDR,
		ipv4LoopbackCIDR,
		cloudMetadataLinkLocalCIDR,
		rfc1918ClassBCIDR,
		rfc1918ClassCCIDR,
		testNetPolBlockedV4,
	} {
		if ipv4Block == nil || ipv4Block.CIDR != defaultIPv4EgressCIDR || !slices.Contains(ipv4Block.Except, wantCIDR) {
			t.Fatalf("Egress[2] IPv4 IPBlock = %+v, missing expected exclusion %s", ipv4Block, wantCIDR)
		}
	}
	ipv6Block := np.Spec.Egress[3].To[0].IPBlock
	for _, wantCIDR := range []string{
		ipv6LoopbackCIDR,
		nat64WellKnownCIDR,
		nat64LocalUseCIDR,
		ipv6ULACIDR,
		awsIPv6MetadataCIDR,
		ipv6LinkLocalCIDR,
		testNetPolBlockedV6,
	} {
		if ipv6Block == nil || ipv6Block.CIDR != defaultIPv6EgressCIDR || !slices.Contains(ipv6Block.Except, wantCIDR) {
			t.Fatalf("Egress[3] IPv6 IPBlock = %+v, missing expected exclusion %s", ipv6Block, wantCIDR)
		}
	}
	allowedInternalBlock := np.Spec.Egress[4].To[0].IPBlock
	if allowedInternalBlock == nil || allowedInternalBlock.CIDR != "10.243.147.247/32" {
		t.Fatalf("Egress[4] allowed internal IPBlock = %+v, want 10.243.147.247/32", allowedInternalBlock)
	}
	if len(np.Spec.Egress[5].To) != 2 {
		t.Fatalf("Egress[5] allowed egress namespaces peer count = %d, want 2: %+v", len(np.Spec.Egress[5].To), np.Spec.Egress[5].To)
	}
	for i, wantNS := range []string{testNetPolEgressHarbor, testNetPolEgressIngress} {
		peer := np.Spec.Egress[5].To[i]
		if peer.NamespaceSelector == nil || peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != wantNS {
			t.Fatalf("Egress[5].To[%d] = %+v, want namespaceSelector %s", i, peer, wantNS)
		}
	}
}

func TestEnsureTenantNetworkPolicyCreateUpdateAndIdempotency(t *testing.T) {
	t.Parallel()

	s := newNetpolTestScheme(t)
	fc := fake.NewClientBuilder().WithScheme(s).Build()
	r := &DevBoxReconciler{
		Client: fc,
		Scheme: s,
		Config: Config{
			EnableTenantNetworkPolicy:     true,
			TenantNetPolGatewayNamespaces: []string{testNetPolGWSSH},
		},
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

func TestEnsureTenantNetworkPolicyDisabledNoClientCallsAndForeignConflict(t *testing.T) {
	t.Parallel()

	s := newNetpolTestScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cleanup-box",
			Namespace: "team-netpol-del",
			UID:       types.UID("uid-netpol-3"),
		},
	}
	key := client.ObjectKey{Namespace: box.Namespace, Name: box.Name + NetworkPolicySuffix}
	foreign := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
	}

	var getCalls atomic.Int32
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(foreign).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				getCalls.Add(1)
				return c.Get(ctx, k, obj, opts...)
			},
		}).
		Build()
	r := &DevBoxReconciler{
		Client: fc,
		Scheme: s,
		Config: Config{
			EnableTenantNetworkPolicy:     false,
			TenantNetPolGatewayNamespaces: []string{testNetPolGWSSH},
		},
	}

	// When disabled, ensureTenantNetworkPolicy must return nil immediately
	// without calling cached r.Get (avoiding starting a NetworkPolicy informer).
	if err := r.ensureTenantNetworkPolicy(t.Context(), box); err != nil {
		t.Fatalf("disabled reconcile returned error: %v", err)
	}
	if calls := getCalls.Load(); calls != 0 {
		t.Fatalf("disabled ensureTenantNetworkPolicy issued %d Get calls, want 0", calls)
	}

	// When enabled, a foreign (user-created) NetworkPolicy must fail closed with errResourceNotOwned.
	r.Config.EnableTenantNetworkPolicy = true
	if err := r.ensureTenantNetworkPolicy(t.Context(), box); !errors.Is(err, errResourceNotOwned) {
		t.Fatalf("enabled reconcile with foreign NetworkPolicy = %v, want errResourceNotOwned", err)
	}
}

func TestEnsureTenantNetworkPolicySkipNamespaceLabelKeys(t *testing.T) {
	t.Parallel()

	s := newNetpolTestScheme(t)
	managedNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "ext-managed-ns",
			Labels: map[string]string{"platform.example.com/netpol-managed": annotationValueTrue},
		},
	}
	plainNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "plain-ns"},
	}
	boxManaged := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "box-skip",
			Namespace: managedNS.Name,
			UID:       types.UID("uid-netpol-skip"),
		},
	}
	boxPlain := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "box-keep",
			Namespace: plainNS.Name,
			UID:       types.UID("uid-netpol-keep"),
		},
	}

	// Pre-seed an owned NetworkPolicy in managedNS to verify opt-out removes stale owned policies.
	staleOwned := tenantNetworkPolicy(boxManaged, Config{EnableTenantNetworkPolicy: true})
	if err := ctrlSetOwner(staleOwned, boxManaged, s); err != nil {
		t.Fatalf("set owner ref: %v", err)
	}

	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(managedNS, plainNS, staleOwned).
		Build()
	r := &DevBoxReconciler{
		Client: fc,
		Scheme: s,
		Config: Config{
			EnableTenantNetworkPolicy:          true,
			TenantNetPolSkipNamespaceLabelKeys: []string{"platform.example.com/netpol-managed"},
		},
	}

	if err := r.ensureTenantNetworkPolicy(t.Context(), boxManaged); err != nil {
		t.Fatalf("ensureTenantNetworkPolicy(managedNS) error = %v", err)
	}
	if err := fc.Get(t.Context(), client.ObjectKey{Namespace: managedNS.Name, Name: boxManaged.Name + NetworkPolicySuffix}, &networkingv1.NetworkPolicy{}); !isNotFound(err) {
		t.Fatalf("expected stale owned NetworkPolicy deleted in opted-out namespace, got err = %v", err)
	}

	// Foreign policy in opted-out namespace must not be deleted.
	foreign := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: boxManaged.Name + NetworkPolicySuffix, Namespace: managedNS.Name},
	}
	if err := fc.Create(t.Context(), foreign); err != nil {
		t.Fatalf("create foreign netpol: %v", err)
	}
	if err := r.ensureTenantNetworkPolicy(t.Context(), boxManaged); err != nil {
		t.Fatalf("ensureTenantNetworkPolicy(managedNS foreign) error = %v", err)
	}
	if err := fc.Get(t.Context(), client.ObjectKeyFromObject(foreign), &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("expected foreign NetworkPolicy preserved in opted-out namespace, got err = %v", err)
	}

	// Plain namespace without skip label still receives managed tenant NetworkPolicy.
	if err := r.ensureTenantNetworkPolicy(t.Context(), boxPlain); err != nil {
		t.Fatalf("ensureTenantNetworkPolicy(plainNS) error = %v", err)
	}
	if err := fc.Get(t.Context(), client.ObjectKey{Namespace: plainNS.Name, Name: boxPlain.Name + NetworkPolicySuffix}, &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("expected tenant NetworkPolicy created in plain namespace, got err = %v", err)
	}

	// Invalid skip label key fails config validation.
	badCfg := Config{TenantNetPolSkipNamespaceLabelKeys: []string{"invalid label key"}}
	if err := badCfg.Validate(); err == nil {
		t.Fatal("expected Config.Validate to reject invalid TenantNetPolSkipNamespaceLabelKeys")
	}
}

func TestExternalEgressDefaultPrivateRangeIsolation(t *testing.T) {
	t.Parallel()

	rules := externalEgressRules(Config{})
	if len(rules) != 2 {
		t.Fatalf("default externalEgressRules count = %d, want 2 (IPv4 + IPv6)", len(rules))
	}
	v4Except := rules[0].To[0].IPBlock.Except
	for _, want := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "100.100.100.200/32",
		"127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16",
	} {
		if !slices.Contains(v4Except, want) {
			t.Fatalf("default IPv4 Except = %v, missing %s", v4Except, want)
		}
	}
	v6Except := rules[1].To[0].IPBlock.Except
	for _, want := range []string{
		"::1/128", "64:ff9b::/96", "64:ff9b:1::/48", "fc00::/7", "fd00:ec2::254/128", "fe80::/10",
	} {
		if !slices.Contains(v6Except, want) {
			t.Fatalf("default IPv6 Except = %v, missing %s", v6Except, want)
		}
	}
}
