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
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// Tenant isolation NetworkPolicy is opt-in (--enable-tenant-network-policy).
// Cluster-scoped write on networking.k8s.io/networkpolicies and read on
// namespaces are therefore NOT part of manager-role: they are granted by the
// opt-in kustomize component config/rbac/optional/tenant-netpol, which mirrors
// the Helm gate networkPolicy.tenant.enabled.

const (
	// NetworkPolicySuffix is appended to the DevBox name for the optional
	// operator-managed tenant isolation NetworkPolicy.
	NetworkPolicySuffix = "-netpol"

	dnsServicePort             int32 = 53
	coreDNSServicePort         int32 = 5353
	kubeAPIHTTPSPort           int32 = 443
	kubeAPISecurePort          int32 = 6443
	namespaceMetadataNameLabel       = "kubernetes.io/metadata.name"
	kubeSystemNamespace              = "kube-system"

	// Default IPv4 and IPv6 non-public / private ranges blocked from tenant
	// and commit-build egress unless explicitly allowed via
	// --tenant-netpol-allowed-internal-cidrs.
	ipv4ThisNetworkCIDR        = "0.0.0.0/8"
	rfc1918ClassACIDR          = "10.0.0.0/8"
	cgnatCIDR                  = "100.64.0.0/10"
	alibabaMetadataCIDR        = "100.100.100.200/32"
	ipv4LoopbackCIDR           = "127.0.0.0/8"
	cloudMetadataLinkLocalCIDR = "169.254.0.0/16"
	rfc1918ClassBCIDR          = "172.16.0.0/12"
	rfc1918ClassCCIDR          = "192.168.0.0/16"
	ipv6LoopbackCIDR           = "::1/128"
	nat64WellKnownCIDR         = "64:ff9b::/96"
	nat64LocalUseCIDR          = "64:ff9b:1::/48"
	ipv6ULACIDR                = "fc00::/7"
	awsIPv6MetadataCIDR        = "fd00:ec2::254/128"
	ipv6LinkLocalCIDR          = "fe80::/10"
	defaultIPv4EgressCIDR      = "0.0.0.0/0"
	defaultIPv6EgressCIDR      = "::/0"
)

// ensureTenantNetworkPolicy reconciles the optional tenant isolation
// NetworkPolicy (<devbox>-netpol) when Config.EnableTenantNetworkPolicy is
// enabled. When disabled, it returns immediately without issuing cached reads
// so no cluster-wide NetworkPolicy informer is started when NetworkPolicy RBAC
// is feature-gated off.
func (r *DevBoxReconciler) ensureTenantNetworkPolicy(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	if !r.Config.EnableTenantNetworkPolicy {
		return nil
	}
	log := logf.FromContext(ctx)
	key := client.ObjectKey{Namespace: box.Namespace, Name: box.Name + NetworkPolicySuffix}

	if len(r.Config.TenantNetPolSkipNamespaceLabelKeys) > 0 {
		skip, skipErr := r.namespaceSkipsTenantNetworkPolicy(ctx, box.Namespace)
		if skipErr != nil {
			return skipErr
		}
		if skip {
			return r.deleteOwnedTenantNetworkPolicy(ctx, box, key)
		}
	}

	wanted := tenantNetworkPolicy(box, r.Config)
	existing := &networkingv1.NetworkPolicy{}
	err := r.Get(ctx, key, existing)
	if isNotFound(err) {
		if ownerErr := ctrlSetOwner(wanted, box, r.Scheme); ownerErr != nil {
			return fmt.Errorf("set owner reference on networkpolicy %s: %w", wanted.Name, ownerErr)
		}
		if createErr := r.Create(ctx, wanted); createErr != nil {
			if isAlreadyExists(createErr) {
				// Re-read live via APIReader so an unlabelled foreign policy
				// hidden from the managed-by cache selector is detected cleanly.
				if getErr := r.reader().Get(ctx, key, existing); getErr != nil {
					return fmt.Errorf("get networkpolicy %s: %w", wanted.Name, getErr)
				}
			} else {
				return fmt.Errorf("create networkpolicy %s: %w", wanted.Name, createErr)
			}
		} else {
			log.Info("Created tenant NetworkPolicy", "networkPolicy", wanted.Name)
			return nil
		}
	} else if err != nil {
		return fmt.Errorf("get networkpolicy %s: %w", wanted.Name, err)
	}
	if !isOwnedByDevBox(existing, box) {
		return fmt.Errorf("%w: networkpolicy %s/%s", errResourceNotOwned, existing.Namespace, existing.Name)
	}
	if equality.Semantic.DeepEqual(existing.Spec, wanted.Spec) &&
		existing.Labels[LabelManagedBy] == ValueManagedBy &&
		existing.Labels[LabelDevBoxName] == box.Name {
		return nil
	}
	before := existing.DeepCopy()
	if existing.Labels == nil {
		existing.Labels = map[string]string{}
	}
	existing.Labels[LabelManagedBy] = ValueManagedBy
	existing.Labels[LabelDevBoxName] = box.Name
	existing.Spec = wanted.Spec
	if patchErr := r.Patch(ctx, existing, client.MergeFrom(before)); patchErr != nil {
		return fmt.Errorf("update networkpolicy %s: %w", wanted.Name, patchErr)
	}
	log.Info("Updated tenant NetworkPolicy", "networkPolicy", wanted.Name)
	return nil
}

func (r *DevBoxReconciler) namespaceSkipsTenantNetworkPolicy(ctx context.Context, namespace string) (bool, error) {
	return namespaceSkipsTenantNetPol(ctx, r.reader(), namespace, r.Config.TenantNetPolSkipNamespaceLabelKeys)
}

func namespaceSkipsTenantNetPol(
	ctx context.Context, reader client.Reader, namespace string, skipLabelKeys []string,
) (bool, error) {
	if len(skipLabelKeys) == 0 {
		return false, nil
	}
	ns := &corev1.Namespace{}
	if err := reader.Get(ctx, client.ObjectKey{Name: namespace}, ns); err != nil {
		return false, fmt.Errorf("get namespace %s for tenant network policy opt-out: %w", namespace, err)
	}
	for _, rawKey := range skipLabelKeys {
		if k := strings.TrimSpace(rawKey); k != "" {
			if _, ok := ns.Labels[k]; ok {
				return true, nil
			}
		}
	}
	return false, nil
}

func (r *DevBoxReconciler) deleteOwnedTenantNetworkPolicy(
	ctx context.Context, box *devpilotv1alpha1.DevBox, key client.ObjectKey,
) error {
	existing := &networkingv1.NetworkPolicy{}
	if err := r.Get(ctx, key, existing); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("get networkpolicy %s for opt-out cleanup: %w", key.Name, err)
	}
	if !isOwnedByDevBox(existing, box) {
		return nil
	}
	if err := r.Delete(ctx, existing); err != nil && !isNotFound(err) {
		return fmt.Errorf("delete networkpolicy %s for opt-out cleanup: %w", key.Name, err)
	}
	logf.FromContext(ctx).Info("Deleted tenant NetworkPolicy for externally isolated namespace", "networkPolicy", key.Name)
	return nil
}

// tenantNetworkPolicy builds the desired Ingress/Egress isolation policy for a
// DevBox workload Pod. Gateway ingress is strictly scoped to explicit or
// auto-derived gateway namespaces (never a wildcard namespace selector), DNS
// egress is scoped to kube-system CoreDNS/kube-dns, and both IPv4 and IPv6
// egress block link-local, loopback, cloud IMDS, the Kubernetes API server IP,
// and any operator-configured blocked CIDRs.
func tenantNetworkPolicy(box *devpilotv1alpha1.DevBox, cfg Config) *networkingv1.NetworkPolicy {
	ingress := []networkingv1.NetworkPolicyIngressRule{
		{
			// Allow pods within the same tenant namespace.
			From: []networkingv1.NetworkPolicyPeer{
				{PodSelector: &metav1.LabelSelector{}},
			},
		},
	}
	if accessPorts := tenantNetworkPolicyIngressPorts(box); len(accessPorts) > 0 {
		if peers := tenantGatewayIngressPeers(cfg); len(peers) > 0 {
			ingress = append(ingress, networkingv1.NetworkPolicyIngressRule{
				From:  peers,
				Ports: accessPorts,
			})
		}
	}

	external := externalEgressRules(cfg)
	egress := make([]networkingv1.NetworkPolicyEgressRule, 0, 2+len(external))
	egress = append(egress,
		dnsEgressRule(),
		networkingv1.NetworkPolicyEgressRule{
			// Allow communication with peers in the same tenant namespace.
			To: []networkingv1.NetworkPolicyPeer{
				{PodSelector: &metav1.LabelSelector{}},
			},
		},
	)
	egress = append(egress, external...)
	if box.Spec.KubernetesAccess != nil {
		if apiRule, ok := kubernetesAPIEgressRule(cfg.KubernetesAccessAPIServerCIDRs); ok {
			egress = append(egress, apiRule)
		}
	}

	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      box.Name + NetworkPolicySuffix,
			Namespace: box.Namespace,
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: box.Name,
			},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					LabelManagedBy:  ValueManagedBy,
					LabelDevBoxName: box.Name,
				},
			},
			PolicyTypes: []networkingv1.PolicyType{
				networkingv1.PolicyTypeIngress,
				networkingv1.PolicyTypeEgress,
			},
			Ingress: ingress,
			Egress:  egress,
		},
	}
}

func tenantGatewayIngressPeers(cfg Config) []networkingv1.NetworkPolicyPeer {
	namespaces := resolveTenantNetPolGatewayNamespaces(cfg)
	if len(namespaces) == 0 {
		return nil
	}
	peers := make([]networkingv1.NetworkPolicyPeer, 0, len(namespaces))
	for _, ns := range namespaces {
		peer := networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{namespaceMetadataNameLabel: ns},
			},
		}
		if len(cfg.TenantNetPolGatewayPodSelector) > 0 {
			peer.PodSelector = &metav1.LabelSelector{
				MatchLabels: maps.Clone(cfg.TenantNetPolGatewayPodSelector),
			}
		}
		peers = append(peers, peer)
	}
	return peers
}

func resolveTenantNetPolGatewayNamespaces(cfg Config) []string {
	var raw []string
	if len(cfg.TenantNetPolGatewayNamespaces) > 0 {
		raw = cfg.TenantNetPolGatewayNamespaces
	} else {
		if cfg.AccessHTTPGateway.Name != "" && cfg.AccessHTTPGateway.Namespace != "" {
			raw = append(raw, cfg.AccessHTTPGateway.Namespace)
		}
		if cfg.AccessSSHGateway.Name != "" && cfg.AccessSSHGateway.Namespace != "" {
			raw = append(raw, cfg.AccessSSHGateway.Namespace)
		}
		if cfg.AccessTCPGateway.Name != "" && cfg.AccessTCPGateway.Namespace != "" {
			raw = append(raw, cfg.AccessTCPGateway.Namespace)
		}
		if cfg.WakeProxyEnabled() {
			wakeNS := strings.TrimSpace(cfg.WakeServiceNamespace)
			if wakeNS == "" {
				wakeNS = strings.TrimSpace(os.Getenv("DEVBOX_NAMESPACE"))
			}
			if wakeNS != "" {
				raw = append(raw, wakeNS)
			}
		}
	}
	out := make([]string, 0, len(raw))
	for _, ns := range raw {
		if trimmed := strings.TrimSpace(ns); trimmed != "" && !slices.Contains(out, trimmed) {
			out = append(out, trimmed)
		}
	}
	slices.Sort(out)
	return out
}

func dnsEgressRule() networkingv1.NetworkPolicyEgressRule {
	return networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{
			{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{namespaceMetadataNameLabel: kubeSystemNamespace},
				},
				PodSelector: &metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{
						{
							Key:      "k8s-app",
							Operator: metav1.LabelSelectorOpIn,
							Values:   []string{"kube-dns", "coredns"},
						},
					},
				},
			},
		},
		Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: new(corev1.ProtocolUDP), Port: new(intstr.FromInt32(dnsServicePort))},
			{Protocol: new(corev1.ProtocolTCP), Port: new(intstr.FromInt32(dnsServicePort))},
			{Protocol: new(corev1.ProtocolUDP), Port: new(intstr.FromInt32(coreDNSServicePort))},
			{Protocol: new(corev1.ProtocolTCP), Port: new(intstr.FromInt32(coreDNSServicePort))},
		},
	}
}

func externalEgressRules(cfg Config) []networkingv1.NetworkPolicyEgressRule {
	exceptV4 := []string{
		ipv4ThisNetworkCIDR,
		rfc1918ClassACIDR,
		cgnatCIDR,
		alibabaMetadataCIDR,
		ipv4LoopbackCIDR,
		cloudMetadataLinkLocalCIDR,
		rfc1918ClassBCIDR,
		rfc1918ClassCCIDR,
		"198.18.0.0/15",
		"240.0.0.0/4",
	}
	exceptV6 := []string{
		ipv6LoopbackCIDR,
		nat64WellKnownCIDR,
		nat64LocalUseCIDR,
		"2002::/16",
		ipv6ULACIDR,
		awsIPv6MetadataCIDR,
		ipv6LinkLocalCIDR,
	}

	if k8sHost := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST")); k8sHost != "" {
		if addr, err := netip.ParseAddr(k8sHost); err == nil {
			addr = addr.Unmap()
			if addr.Is4() {
				exceptV4 = appendUniqueString(exceptV4, addr.String()+"/32")
			} else if addr.Is6() {
				exceptV6 = appendUniqueString(exceptV6, addr.String()+"/128")
			}
		}
	}
	for _, raw := range cfg.TenantNetPolBlockedCIDRs {
		if pfx, err := netip.ParsePrefix(strings.TrimSpace(raw)); err == nil {
			masked := pfx.Masked()
			if masked.Addr().Is4() {
				exceptV4 = appendUniqueString(exceptV4, masked.String())
			} else {
				exceptV6 = appendUniqueString(exceptV6, masked.String())
			}
		}
	}
	slices.Sort(exceptV4)
	slices.Sort(exceptV6)

	rules := []networkingv1.NetworkPolicyEgressRule{
		{
			To: []networkingv1.NetworkPolicyPeer{
				{
					IPBlock: &networkingv1.IPBlock{
						CIDR:   defaultIPv4EgressCIDR,
						Except: exceptV4,
					},
				},
			},
		},
		{
			To: []networkingv1.NetworkPolicyPeer{
				{
					IPBlock: &networkingv1.IPBlock{
						CIDR:   defaultIPv6EgressCIDR,
						Except: exceptV6,
					},
				},
			},
		},
	}

	if rule, ok := allowedInternalCIDREgressRule(cfg); ok {
		rules = append(rules, rule)
	}
	if len(cfg.TenantNetPolAllowedEgressNamespaces) > 0 {
		namespaces := make([]string, 0, len(cfg.TenantNetPolAllowedEgressNamespaces))
		for _, raw := range cfg.TenantNetPolAllowedEgressNamespaces {
			namespaces = appendUniqueString(namespaces, strings.TrimSpace(raw))
		}
		slices.Sort(namespaces)
		if len(namespaces) > 0 {
			peers := make([]networkingv1.NetworkPolicyPeer, 0, len(namespaces))
			for _, ns := range namespaces {
				peers = append(peers, networkingv1.NetworkPolicyPeer{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{namespaceMetadataNameLabel: ns},
					},
				})
			}
			rules = append(rules, networkingv1.NetworkPolicyEgressRule{To: peers})
		}
	}
	return rules
}

func sensitiveInternalCIDRs(cfg Config) ([]string, []string) {
	sensitiveV4 := []string{alibabaMetadataCIDR, cloudMetadataLinkLocalCIDR}
	sensitiveV6 := []string{awsIPv6MetadataCIDR, ipv6LinkLocalCIDR}
	if k8sHost := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST")); k8sHost != "" {
		if addr, err := netip.ParseAddr(k8sHost); err == nil {
			addr = addr.Unmap()
			if addr.Is4() {
				sensitiveV4 = appendUniqueString(sensitiveV4, addr.String()+"/32")
			} else if addr.Is6() {
				sensitiveV6 = appendUniqueString(sensitiveV6, addr.String()+"/128")
			}
		}
	}
	for _, raw := range cfg.TenantNetPolBlockedCIDRs {
		if pfx, err := netip.ParsePrefix(strings.TrimSpace(raw)); err == nil {
			masked := pfx.Masked()
			if masked.Addr().Is4() {
				sensitiveV4 = appendUniqueString(sensitiveV4, masked.String())
			} else {
				sensitiveV6 = appendUniqueString(sensitiveV6, masked.String())
			}
		}
	}
	return sensitiveV4, sensitiveV6
}

// allowedInternalCIDREgressRule builds the optional additive egress rule for
// TenantNetPolAllowedInternalCIDRs while excluding KUBERNETES_SERVICE_HOST,
// cloud metadata endpoints, and TenantNetPolBlockedCIDRs. Entries equal to or
// narrower than a sensitive/blocked prefix are omitted entirely.
func allowedInternalCIDREgressRule(cfg Config) (networkingv1.NetworkPolicyEgressRule, bool) {
	if len(cfg.TenantNetPolAllowedInternalCIDRs) == 0 {
		return networkingv1.NetworkPolicyEgressRule{}, false
	}
	sensitiveV4, sensitiveV6 := sensitiveInternalCIDRs(cfg)
	allowed := make([]netip.Prefix, 0, len(cfg.TenantNetPolAllowedInternalCIDRs))
	seenAllowed := make(map[string]struct{}, len(cfg.TenantNetPolAllowedInternalCIDRs))
	for _, raw := range cfg.TenantNetPolAllowedInternalCIDRs {
		if pfx, err := netip.ParsePrefix(strings.TrimSpace(raw)); err == nil {
			masked := pfx.Masked()
			s := masked.String()
			if _, dup := seenAllowed[s]; !dup {
				seenAllowed[s] = struct{}{}
				allowed = append(allowed, masked)
			}
		}
	}
	slices.SortFunc(allowed, func(a, b netip.Prefix) int {
		return strings.Compare(a.String(), b.String())
	})
	peers := make([]networkingv1.NetworkPolicyPeer, 0, len(allowed))
	for _, pfx := range allowed {
		candidates := sensitiveV6
		if pfx.Addr().Is4() {
			candidates = sensitiveV4
		}
		var blockExcept []string
		fullyBlocked := false
		for _, ex := range candidates {
			exPfx, err := netip.ParsePrefix(ex)
			if err != nil {
				continue
			}
			if exPfx.Contains(pfx.Addr()) && exPfx.Bits() <= pfx.Bits() {
				fullyBlocked = true
				break
			}
			if pfx.Contains(exPfx.Addr()) && exPfx.Bits() > pfx.Bits() {
				blockExcept = appendUniqueString(blockExcept, exPfx.String())
			}
		}
		if fullyBlocked {
			continue
		}
		slices.Sort(blockExcept)
		peers = append(peers, networkingv1.NetworkPolicyPeer{
			IPBlock: &networkingv1.IPBlock{
				CIDR:   pfx.String(),
				Except: blockExcept,
			},
		})
	}
	if len(peers) == 0 {
		return networkingv1.NetworkPolicyEgressRule{}, false
	}
	return networkingv1.NetworkPolicyEgressRule{To: peers}, true
}

func appendUniqueString(dst []string, v string) []string {
	if v == "" || slices.Contains(dst, v) {
		return dst
	}
	return append(dst, v)
}

func kubernetesAPIEgressRule(rawCIDRs []string) (networkingv1.NetworkPolicyEgressRule, bool) {
	if len(rawCIDRs) == 0 {
		return networkingv1.NetworkPolicyEgressRule{}, false
	}
	var cidrs []string
	for _, raw := range rawCIDRs {
		if pfx, err := netip.ParsePrefix(strings.TrimSpace(raw)); err == nil {
			cidrs = appendUniqueString(cidrs, pfx.Masked().String())
		}
	}
	if len(cidrs) == 0 {
		return networkingv1.NetworkPolicyEgressRule{}, false
	}
	slices.Sort(cidrs)
	peers := make([]networkingv1.NetworkPolicyPeer, 0, len(cidrs))
	for _, cidr := range cidrs {
		peers = append(peers, networkingv1.NetworkPolicyPeer{
			IPBlock: &networkingv1.IPBlock{CIDR: cidr},
		})
	}
	return networkingv1.NetworkPolicyEgressRule{
		To: peers,
		Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: new(corev1.ProtocolTCP), Port: new(intstr.FromInt32(kubeAPIHTTPSPort))},
			{Protocol: new(corev1.ProtocolTCP), Port: new(intstr.FromInt32(kubeAPISecurePort))},
		},
	}, true
}

func tenantNetworkPolicyIngressPorts(box *devpilotv1alpha1.DevBox) []networkingv1.NetworkPolicyPort {
	ports := make([]networkingv1.NetworkPolicyPort, 0, 1+len(box.Spec.Access.Ports))
	if sshEnabled(box) {
		ports = append(ports, networkingv1.NetworkPolicyPort{
			Protocol: new(corev1.ProtocolTCP),
			Port:     new(intstr.FromInt32(SSHPort)),
		})
	}
	for _, p := range box.Spec.Access.Ports {
		ports = append(ports, networkingv1.NetworkPolicyPort{
			Protocol: new(corev1.ProtocolTCP),
			Port:     new(intstr.FromInt32(p.Port)),
		})
	}
	return ports
}

func commitNetworkPolicyName(commit *devpilotv1alpha1.DevBoxCommit) string {
	return boundedCommitChildName(commit.Name, CommitJobSuffix+NetworkPolicySuffix)
}

func commitBuildNetworkPolicy(commit *devpilotv1alpha1.DevBoxCommit, cfg Config) *networkingv1.NetworkPolicy {
	commitLabelVal := boundedCommitLabelValue(commit.Name)
	external := externalEgressRules(cfg)
	egress := make([]networkingv1.NetworkPolicyEgressRule, 0, 2+len(external))
	egress = append(egress,
		dnsEgressRule(),
		networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{
				{PodSelector: &metav1.LabelSelector{}},
			},
		},
	)
	egress = append(egress, external...)

	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      commitNetworkPolicyName(commit),
			Namespace: commit.Namespace,
			Labels: map[string]string{
				LabelManagedBy:  ValueManagedBy,
				LabelDevBoxName: commit.Spec.DevBoxName,
				CommitJobLabel:  commitLabelVal,
			},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					LabelManagedBy: ValueManagedBy,
					CommitJobLabel: commitLabelVal,
				},
			},
			PolicyTypes: []networkingv1.PolicyType{
				networkingv1.PolicyTypeIngress,
				networkingv1.PolicyTypeEgress,
			},
			Egress: egress,
		},
	}
}

// ensureCommitNetworkPolicy reconciles a DevBoxCommit-owned egress NetworkPolicy
// for the commit build Job Pod so deleting the source DevBox while a commit is
// in Building phase neither severs registry egress under Cilium default-deny nor
// drops cloud IMDS / RFC1918 egress isolation on standard CNIs.
func (r *DevBoxCommitReconciler) ensureCommitNetworkPolicy(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit,
) error {
	if !r.Config.EnableTenantNetworkPolicy {
		return nil
	}
	skip, err := namespaceSkipsTenantNetPol(ctx, r.reader(), commit.Namespace, r.Config.TenantNetPolSkipNamespaceLabelKeys)
	if err != nil {
		return err
	}
	if skip {
		return r.releaseCommitNetworkPolicy(ctx, commit)
	}

	wanted := commitBuildNetworkPolicy(commit, r.Config)
	key := client.ObjectKeyFromObject(wanted)
	existing := &networkingv1.NetworkPolicy{}
	getErr := r.Get(ctx, key, existing)
	if isNotFound(getErr) {
		if ownerErr := controllerutil.SetControllerReference(commit, wanted, r.Scheme); ownerErr != nil {
			return fmt.Errorf("set owner reference on commit networkpolicy %s: %w", wanted.Name, ownerErr)
		}
		if createErr := r.Create(ctx, wanted); createErr != nil {
			if isAlreadyExists(createErr) {
				if liveErr := r.reader().Get(ctx, key, existing); liveErr != nil {
					return fmt.Errorf("get commit networkpolicy %s: %w", wanted.Name, liveErr)
				}
			} else {
				return fmt.Errorf("create commit networkpolicy %s: %w", wanted.Name, createErr)
			}
		} else {
			logf.FromContext(ctx).Info("Created commit NetworkPolicy", "networkPolicy", wanted.Name, "commit", commit.Name)
			return nil
		}
	} else if getErr != nil {
		return fmt.Errorf("get commit networkpolicy %s: %w", wanted.Name, getErr)
	}

	if !isOwnedByCommit(existing, commit) {
		return fmt.Errorf("%w: networkpolicy %s/%s", errResourceNotOwned, existing.Namespace, existing.Name)
	}
	commitLabelVal := boundedCommitLabelValue(commit.Name)
	if equality.Semantic.DeepEqual(existing.Spec, wanted.Spec) &&
		existing.Labels[LabelManagedBy] == ValueManagedBy &&
		existing.Labels[CommitJobLabel] == commitLabelVal {
		return nil
	}
	before := existing.DeepCopy()
	if existing.Labels == nil {
		existing.Labels = map[string]string{}
	}
	existing.Labels[LabelManagedBy] = ValueManagedBy
	existing.Labels[LabelDevBoxName] = commit.Spec.DevBoxName
	existing.Labels[CommitJobLabel] = commitLabelVal
	existing.Spec = wanted.Spec
	if patchErr := r.Patch(ctx, existing, client.MergeFrom(before)); patchErr != nil {
		return fmt.Errorf("update commit networkpolicy %s: %w", wanted.Name, patchErr)
	}
	return nil
}

func (r *DevBoxCommitReconciler) releaseCommitNetworkPolicy(
	ctx context.Context, commit *devpilotv1alpha1.DevBoxCommit,
) error {
	if !r.Config.EnableTenantNetworkPolicy {
		return nil
	}
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      commitNetworkPolicyName(commit),
			Namespace: commit.Namespace,
		},
	}
	return r.deleteOwnedByCommit(ctx, commit, np)
}
