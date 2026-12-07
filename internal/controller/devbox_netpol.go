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

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete

const (
	// NetworkPolicySuffix is appended to the DevBox name for the optional
	// operator-managed tenant isolation NetworkPolicy.
	NetworkPolicySuffix = "-netpol"

	dnsServicePort int32 = 53
	// cloudMetadataLinkLocalCIDR blocks link-local and cloud metadata IMDS
	// endpoints (169.254.169.254/32 across AWS/GCP/OpenStack/Azure).
	cloudMetadataLinkLocalCIDR = "169.254.0.0/16"
	// alibabaMetadataCIDR blocks the Alibaba Cloud metadata service endpoint.
	alibabaMetadataCIDR = "100.100.100.200/32"
)

// ensureTenantNetworkPolicy reconciles the optional tenant isolation
// NetworkPolicy (<devbox>-netpol) when Config.EnableTenantNetworkPolicy is
// enabled, or deletes any owned policy idempotently when disabled.
func (r *DevBoxReconciler) ensureTenantNetworkPolicy(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	log := logf.FromContext(ctx)
	key := client.ObjectKey{Namespace: box.Namespace, Name: box.Name + NetworkPolicySuffix}

	if !r.Config.EnableTenantNetworkPolicy {
		existing := &networkingv1.NetworkPolicy{}
		err := r.Get(ctx, key, existing)
		if isNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get networkpolicy %s: %w", key.Name, err)
		}
		if !isOwnedByDevBox(existing, box) {
			return nil
		}
		if delErr := r.Delete(ctx, existing); delErr != nil && !isNotFound(delErr) {
			return fmt.Errorf("delete networkpolicy %s: %w", existing.Name, delErr)
		}
		log.Info("Deleted tenant NetworkPolicy", "networkPolicy", existing.Name)
		return nil
	}

	wanted := tenantNetworkPolicy(box)
	existing := &networkingv1.NetworkPolicy{}
	err := r.Get(ctx, key, existing)
	if isNotFound(err) {
		if ownerErr := ctrlSetOwner(wanted, box, r.Scheme); ownerErr != nil {
			return fmt.Errorf("set owner reference on networkpolicy %s: %w", wanted.Name, ownerErr)
		}
		if createErr := r.Create(ctx, wanted); createErr != nil && !isAlreadyExists(createErr) {
			return fmt.Errorf("create networkpolicy %s: %w", wanted.Name, createErr)
		}
		log.Info("Created tenant NetworkPolicy", "networkPolicy", wanted.Name)
		return nil
	}
	if err != nil {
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

// tenantNetworkPolicy builds the desired Ingress/Egress isolation policy for a
// DevBox workload Pod.
func tenantNetworkPolicy(box *devpilotv1alpha1.DevBox) *networkingv1.NetworkPolicy {
	ingress := []networkingv1.NetworkPolicyIngressRule{
		{
			// Allow pods within the same tenant namespace.
			From: []networkingv1.NetworkPolicyPeer{
				{PodSelector: &metav1.LabelSelector{}},
			},
		},
	}
	if accessPorts := tenantNetworkPolicyIngressPorts(box); len(accessPorts) > 0 {
		// Allow northbound gateways in any namespace to reach declared access ports.
		ingress = append(ingress, networkingv1.NetworkPolicyIngressRule{
			From: []networkingv1.NetworkPolicyPeer{
				{NamespaceSelector: &metav1.LabelSelector{}},
			},
			Ports: accessPorts,
		})
	}

	egress := []networkingv1.NetworkPolicyEgressRule{
		{
			// Allow DNS resolution over UDP and TCP to cluster or node-local DNS.
			Ports: []networkingv1.NetworkPolicyPort{
				{Protocol: new(corev1.ProtocolUDP), Port: new(intstr.FromInt32(dnsServicePort))},
				{Protocol: new(corev1.ProtocolTCP), Port: new(intstr.FromInt32(dnsServicePort))},
			},
		},
		{
			// Allow communication with peers in the same tenant namespace.
			To: []networkingv1.NetworkPolicyPeer{
				{PodSelector: &metav1.LabelSelector{}},
			},
		},
		{
			// Allow external egress while blocking link-local / cloud IMDS endpoints.
			To: []networkingv1.NetworkPolicyPeer{
				{
					IPBlock: &networkingv1.IPBlock{
						CIDR:   "0.0.0.0/0",
						Except: []string{cloudMetadataLinkLocalCIDR, alibabaMetadataCIDR},
					},
				},
			},
		},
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
