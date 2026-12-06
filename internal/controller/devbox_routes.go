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
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// The northbound side of a DevBox: the operator attaches the shared access
// Service to the cluster's configured HTTP and SSH gateways. The DevBox spec
// only declares which ports exist and which SSH keys are authorized; gateway
// topology and public hostnames stay in cluster configuration.

const (
	// ConditionAccessReady summarizes whether every northbound route the
	// operator owns for this DevBox has been accepted by its gateway.
	ConditionAccessReady = devpilotv1alpha1.ConditionAccessReady

	// accessFieldManager owns the routes under server-side apply. Forcing
	// ownership lets the operator adopt routes another projector created under
	// the same names, so connection strings survive the hand-over.
	accessFieldManager = "devbox"

	// SSHBackendUser is the account the gateway logs in to the devbox as.
	SSHBackendUser = "root"
	// GatewayTrustedKeysKey is the ConfigMap entry holding the gateway keys.
	GatewayTrustedKeysKey = "authorized_keys"

	gatewayAPIGroup = "gateway.networking.k8s.io"
	sshgwGroup      = "sshgw.scclabs.dev"

	reasonRoutesAccepted   = "RoutesAccepted"
	reasonRoutePending     = "RoutePending"
	reasonRouteRejected    = "RouteRejected"
	reasonRouteAPIMissing  = "RouteAPIUnavailable"
	reasonRouteApplyFailed = "RouteApplyFailed"
	reasonNoAuthorizedKeys = "NoAuthorizedKeys"

	// fieldName and fieldNamespace are the keys of a parent or backend
	// reference in an unstructured route.
	fieldName      = "name"
	fieldNamespace = "namespace"
)

var (
	httpRouteGVK  = schema.GroupVersionKind{Group: gatewayAPIGroup, Version: "v1", Kind: "HTTPRoute"}
	grpcRouteGVK  = schema.GroupVersionKind{Group: gatewayAPIGroup, Version: "v1", Kind: "GRPCRoute"}
	sshRouteGVK   = schema.GroupVersionKind{Group: sshgwGroup, Version: "v1alpha1", Kind: "SSHRoute"}
	sshGatewayGVK = schema.GroupVersionKind{Group: sshgwGroup, Version: "v1alpha1", Kind: "SSHGateway"}
)

// requeueAfterRouteError paces retries of a failed route apply. The workload is
// unaffected, so there is no reason to hammer the API server.
const requeueAfterRouteError = 30 * time.Second

// ownedRouteKinds lists the route kinds the operator writes and the cluster
// serves, which are the kinds worth an informer.
func (r *DevBoxReconciler) ownedRouteKinds(mapper meta.RESTMapper) []schema.GroupVersionKind {
	var kinds []schema.GroupVersionKind
	if r.Config.AccessHTTPGateway.Name != "" {
		kinds = append(kinds, httpRouteGVK, grpcRouteGVK)
	}
	if r.Config.AccessSSHGateway.Name != "" {
		kinds = append(kinds, sshRouteGVK)
	}
	return slices.DeleteFunc(kinds, func(gvk schema.GroupVersionKind) bool {
		_, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		return err != nil
	})
}

// routeOutcome is one route's contribution to the AccessReady condition.
type routeOutcome struct {
	ready   bool
	reason  string
	message string
}

// reconcileRoutes keeps the operator's HTTPRoutes, GRPCRoutes and SSHRoute in
// step with the DevBox and publishes the addresses they serve. Routes outlive
// a stop for the same reason the Service does: a stable URL. An error leaves
// the workload alone; the caller retries, and AccessReady says what is wrong.
func (r *DevBoxReconciler) reconcileRoutes(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	if !r.Config.NorthboundEnabled() {
		// Someone else may own routing and status.endpoints; touch neither.
		return nil
	}
	endpoints := &devpilotv1alpha1.DevBoxEndpoints{}
	var outcomes []routeOutcome
	var errs []error

	if r.Config.AccessHTTPGateway.Name != "" {
		ports, out, err := r.reconcileHTTPRoutes(ctx, box)
		outcomes = append(outcomes, out...)
		errs = append(errs, err)
		if len(ports) > 0 {
			endpoints.Ports = ports
		}
	}
	if r.Config.AccessSSHGateway.Name != "" {
		addr, out, err := r.reconcileSSHRoute(ctx, box)
		if out != nil {
			outcomes = append(outcomes, *out)
		}
		errs = append(errs, err)
		endpoints.SSH = addr
	}

	if endpoints.SSH == "" && len(endpoints.Ports) == 0 {
		box.Status.Endpoints = nil
	} else {
		box.Status.Endpoints = endpoints
	}
	r.setAccessCondition(box, outcomes)
	return errors.Join(errs...)
}

// setAccessCondition folds the per-route outcomes into AccessReady. A DevBox
// with nothing to route carries no condition at all.
func (r *DevBoxReconciler) setAccessCondition(box *devpilotv1alpha1.DevBox, outcomes []routeOutcome) {
	if len(outcomes) == 0 {
		meta.RemoveStatusCondition(&box.Status.Conditions, ConditionAccessReady)
		return
	}
	// A problem someone has to fix outranks a route that is merely waiting for
	// its gateway, so the condition names the actionable one first.
	var pending *routeOutcome
	for i, out := range outcomes {
		switch {
		case out.ready:
		case out.reason == reasonRoutePending:
			if pending == nil {
				pending = &outcomes[i]
			}
		default:
			r.setCondition(box, ConditionAccessReady, metav1.ConditionFalse, out.reason, out.message)
			return
		}
	}
	if pending != nil {
		r.setCondition(box, ConditionAccessReady, metav1.ConditionFalse, pending.reason, pending.message)
		return
	}
	r.setCondition(box, ConditionAccessReady, metav1.ConditionTrue, reasonRoutesAccepted,
		fmt.Sprintf("%d northbound route(s) accepted", len(outcomes)))
}

// routeAPIAvailable reports whether the cluster serves the route kind. A
// missing CRD is a configuration state, not an error: the condition says so
// and the workload runs regardless.
func (r *DevBoxReconciler) routeAPIAvailable(gvk schema.GroupVersionKind) bool {
	_, err := r.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	return err == nil
}

// reconcileHTTPRoutes applies one route per access port and removes the
// routes of ports that are gone. It returns the published URL per port.
func (r *DevBoxReconciler) reconcileHTTPRoutes(ctx context.Context, box *devpilotv1alpha1.DevBox) (map[string]string, []routeOutcome, error) {
	httpScheme, grpcScheme := publishedSchemes(r.Config.AccessScheme)
	domain := strings.Trim(strings.TrimSpace(r.Config.AccessDomain), ".")

	wanted := map[schema.GroupVersionKind][]string{}
	ports := map[string]string{}
	var outcomes []routeOutcome
	var errs []error
	for _, port := range box.Spec.Access.Ports {
		gvk, scheme := httpRouteGVK, httpScheme
		if port.Protocol == ProtocolGRPC {
			gvk, scheme = grpcRouteGVK, grpcScheme
		}
		name := routeName(box, port.Name)
		if !r.routeAPIAvailable(gvk) {
			outcomes = append(outcomes, routeOutcome{reason: reasonRouteAPIMissing,
				message: fmt.Sprintf("%s is not served by this cluster; install the Gateway API CRDs to expose port %s",
					gvk.Kind, port.Name)})
			continue
		}
		wanted[gvk] = append(wanted[gvk], name)
		host := publishedHost(box, port.Name, domain)
		route := r.desiredHTTPRoute(box, gvk, name, host, port)
		out, err := r.applyRoute(ctx, route, r.Config.AccessHTTPGateway)
		outcomes = append(outcomes, out)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ports[port.Name] = publishedURL(host, r.Config.AccessPublicPort, scheme)
	}
	for _, gvk := range []schema.GroupVersionKind{httpRouteGVK, grpcRouteGVK} {
		if !r.routeAPIAvailable(gvk) {
			continue
		}
		errs = append(errs, r.pruneRoutes(ctx, box, gvk, wanted[gvk]))
	}
	return ports, outcomes, errors.Join(errs...)
}

// reconcileSSHRoute applies the DevBox's SSHRoute, or withdraws it when SSH has
// no user authorized keys. It returns the published address.
func (r *DevBoxReconciler) reconcileSSHRoute(ctx context.Context, box *devpilotv1alpha1.DevBox) (string, *routeOutcome, error) {
	if !r.routeAPIAvailable(sshRouteGVK) {
		if !sshEnabled(box) {
			return "", nil, nil
		}
		return "", &routeOutcome{reason: reasonRouteAPIMissing,
			message: "SSHRoute is not served by this cluster; install sshgw to expose SSH"}, nil
	}
	if !sshEnabled(box) {
		return "", nil, r.pruneRoutes(ctx, box, sshRouteGVK, nil)
	}

	gatewayKeys, err := r.gatewayTrustedKeys(ctx)
	if err != nil {
		return "", &routeOutcome{reason: reasonRouteApplyFailed, message: err.Error()}, err
	}
	// The gateway's own keys log in to the backend; they are not client keys,
	// and routing a client through them would let anyone holding the gateway
	// identity in through the front door too.
	userKeys := userAuthorizedKeys(box, gatewayKeys)
	if len(userKeys) == 0 {
		if pruneErr := r.pruneRoutes(ctx, box, sshRouteGVK, nil); pruneErr != nil {
			return "", nil, pruneErr
		}
		return "", &routeOutcome{reason: reasonNoAuthorizedKeys,
			message: "spec.access.ssh.authorizedKeys contains no user keys, so the SSH gateway has nobody to admit"}, nil
	}

	route := r.desiredSSHRoute(box, userKeys)
	out, err := r.applyRoute(ctx, route, r.Config.AccessSSHGateway)
	if err != nil {
		return "", &out, err
	}
	host, err := r.sshGatewayAddress(ctx)
	if err != nil {
		return "", &out, err
	}
	if host == "" {
		return "", &out, nil
	}
	return publishedSSHEndpoint(publishedSSHUsername(box), host), &out, nil
}

// routeName names the route for one access port. It matches the name kubeport
// used, so adopting an existing route needs no rename.
func routeName(box *devpilotv1alpha1.DevBox, portName string) string {
	return box.Name + "-" + portName
}

// routeObject starts a route owned by the DevBox and labelled so the operator
// can find and prune its own routes without touching anyone else's.
func routeObject(box *devpilotv1alpha1.DevBox, gvk schema.GroupVersionKind, name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace(box.Namespace)
	obj.SetName(name)
	obj.SetLabels(map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: box.Name})
	controller, blockOwnerDeletion := true, true
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion:         devpilotv1alpha1.GroupVersion.String(),
		Kind:               kindDevBox,
		Name:               box.Name,
		UID:                box.UID,
		Controller:         &controller,
		BlockOwnerDeletion: &blockOwnerDeletion,
	}})
	return obj
}

// desiredHTTPRoute renders the route for one HTTP or gRPC access port. Fields
// the API server would default (group, kind, weight) are spelled out so the
// applied intent equals the stored object and a re-apply is a no-op.
func (r *DevBoxReconciler) desiredHTTPRoute(box *devpilotv1alpha1.DevBox, gvk schema.GroupVersionKind,
	name, host string, port devpilotv1alpha1.DevBoxPort) *unstructured.Unstructured {
	obj := routeObject(box, gvk, name)
	parent := map[string]any{
		"group":        gatewayAPIGroup,
		"kind":         "Gateway",
		fieldName:      r.Config.AccessHTTPGateway.Name,
		fieldNamespace: r.Config.AccessHTTPGateway.Namespace,
	}
	if section := strings.TrimSpace(r.Config.AccessHTTPSection); section != "" {
		parent["sectionName"] = section
	}
	backend := map[string]any{
		"group":   "",
		"kind":    "Service",
		fieldName: box.Name,
		"port":    int64(port.Port),
		"weight":  int64(1),
	}
	rule := map[string]any{"backendRefs": []any{backend}}
	if gvk == httpRouteGVK {
		rule["matches"] = []any{map[string]any{
			"path": map[string]any{"type": "PathPrefix", "value": "/"},
		}}
	}
	obj.Object["spec"] = map[string]any{
		"parentRefs": []any{parent},
		"hostnames":  []any{host},
		"rules":      []any{rule},
	}
	return obj
}

// desiredSSHRoute renders the DevBox's SSHRoute: the gateway admits the user's
// keys under <devbox>-<namespace> and logs in to the access Service as root.
func (r *DevBoxReconciler) desiredSSHRoute(box *devpilotv1alpha1.DevBox, userKeys []string) *unstructured.Unstructured {
	obj := routeObject(box, sshRouteGVK, box.Name)
	keys := make([]any, 0, len(userKeys))
	for _, key := range userKeys {
		keys = append(keys, key)
	}
	obj.Object["spec"] = map[string]any{
		"parentRefs": []any{map[string]any{
			fieldName:      r.Config.AccessSSHGateway.Name,
			fieldNamespace: r.Config.AccessSSHGateway.Namespace,
		}},
		"rules": []any{map[string]any{
			"matches":        []any{map[string]any{"username": publishedSSHUsername(box)}},
			"authorizedKeys": keys,
			"backendRefs": []any{map[string]any{
				fieldName:  box.Name,
				"port":     int64(SSHPort),
				"username": SSHBackendUser,
			}},
		}},
	}
	return obj
}

// applyRoute server-side applies a route and reads back whether its gateway
// accepted it. The applied object comes back with its current status, so no
// second read is needed.
func (r *DevBoxReconciler) applyRoute(ctx context.Context, route *unstructured.Unstructured, gateway types.NamespacedName) (routeOutcome, error) {
	kind, name := route.GetKind(), route.GetName()
	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(route),
		client.FieldOwner(accessFieldManager), client.ForceOwnership); err != nil {
		return routeOutcome{reason: reasonRouteApplyFailed,
			message: fmt.Sprintf("apply %s %s: %v", kind, name, err)}, fmt.Errorf("apply %s %s: %w", kind, name, err)
	}
	return routeAcceptance(route, gateway), nil
}

// routeAcceptance reads the route's status for the operator's parent. Gateway
// API and sshgw report the same shape: status.parents[].conditions with
// Accepted and ResolvedRefs.
func routeAcceptance(route *unstructured.Unstructured, gateway types.NamespacedName) routeOutcome {
	kind, name := route.GetKind(), route.GetName()
	parents, _, _ := unstructured.NestedSlice(route.Object, "status", "parents")
	for _, raw := range parents {
		parent, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		refName, _, _ := unstructured.NestedString(parent, "parentRef", fieldName)
		refNamespace, _, _ := unstructured.NestedString(parent, "parentRef", fieldNamespace)
		if refNamespace == "" {
			refNamespace = route.GetNamespace()
		}
		if refName != gateway.Name || refNamespace != gateway.Namespace {
			continue
		}
		conditions, _, _ := unstructured.NestedSlice(parent, "conditions")
		for _, condType := range []string{"Accepted", "ResolvedRefs"} {
			status, reason, message := routeCondition(conditions, condType)
			if status != "True" {
				if status == "" {
					return routeOutcome{reason: reasonRoutePending,
						message: fmt.Sprintf("%s %s: waiting for gateway %s to report %s", kind, name, gateway, condType)}
				}
				return routeOutcome{reason: reasonRouteRejected,
					message: fmt.Sprintf("%s %s: %s=%s (%s) %s", kind, name, condType, status, reason, message)}
			}
		}
		return routeOutcome{ready: true}
	}
	return routeOutcome{reason: reasonRoutePending,
		message: fmt.Sprintf("%s %s: waiting for gateway %s to accept the route", kind, name, gateway)}
}

func routeCondition(conditions []any, condType string) (status, reason, message string) {
	for _, raw := range conditions {
		cond, ok := raw.(map[string]any)
		if !ok || cond["type"] != condType {
			continue
		}
		status, _ = cond["status"].(string)
		reason, _ = cond["reason"].(string)
		message, _ = cond["message"].(string)
		return status, reason, message
	}
	return "", "", ""
}

// pruneRoutes deletes the operator's routes of one kind that are no longer
// wanted. Only routes labelled as the operator's own for this DevBox are
// candidates, so a route a user or another projector created is never taken.
func (r *DevBoxReconciler) pruneRoutes(ctx context.Context, box *devpilotv1alpha1.DevBox, gvk schema.GroupVersionKind, keep []string) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := r.List(ctx, list, client.InNamespace(box.Namespace),
		client.MatchingLabels{LabelManagedBy: ValueManagedBy, LabelDevBoxName: box.Name}); err != nil {
		return fmt.Errorf("list %s for devbox %s: %w", gvk.Kind, box.Name, err)
	}
	var errs []error
	for i := range list.Items {
		route := &list.Items[i]
		if slices.Contains(keep, route.GetName()) || !route.GetDeletionTimestamp().IsZero() {
			continue
		}
		if err := r.Delete(ctx, route); client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("delete %s %s: %w", gvk.Kind, route.GetName(), err))
			continue
		}
		logf.FromContext(ctx).Info("Deleted route", "kind", gvk.Kind, "route", route.GetName())
	}
	return errors.Join(errs...)
}

// gatewayTrustedKeys reads the public keys the SSH gateway logs in to backends
// with. It reads past the cache: one ConfigMap in the gateway's namespace is
// not worth a cluster-wide ConfigMap informer.
func (r *DevBoxReconciler) gatewayTrustedKeys(ctx context.Context) ([]string, error) {
	ref := r.Config.SSHGatewayTrustedKeys
	if ref.Name == "" {
		return nil, nil
	}
	cm := &corev1.ConfigMap{}
	if err := r.reader().Get(ctx, ref, cm); err != nil {
		return nil, fmt.Errorf("read SSH gateway keys %s: %w", ref, err)
	}
	return authorizedKeyLines(cm.Data[GatewayTrustedKeysKey]), nil
}

// sshGatewayAddress is where clients connect: the configured override, or the
// first address the SSHGateway reports. An unprogrammed gateway yields "".
func (r *DevBoxReconciler) sshGatewayAddress(ctx context.Context) (string, error) {
	if host := strings.TrimSpace(r.Config.AccessSSHHost); host != "" {
		return host, nil
	}
	if !r.routeAPIAvailable(sshGatewayGVK) {
		return "", nil
	}
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(sshGatewayGVK)
	if err := r.reader().Get(ctx, r.Config.AccessSSHGateway, gw); err != nil {
		return "", client.IgnoreNotFound(fmt.Errorf("read SSHGateway %s: %w", r.Config.AccessSSHGateway, err))
	}
	addrs, _, _ := unstructured.NestedStringSlice(gw.Object, "status", "addresses")
	if len(addrs) == 0 {
		return "", nil
	}
	return addrs[0], nil
}

// authorizedKeyLines splits an authorized_keys document into its key lines.
func authorizedKeyLines(raw string) []string {
	var out []string
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// keyIdentity extracts the canonical public key identity (type + wire-encoded
// key bytes) from an authorized_keys line using ssh.ParseAuthorizedKey so
// leading OpenSSH key options (e.g. command="...",restrict) cannot bypass
// gateway-key filtering or deduplication.
func keyIdentity(line string) string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return ""
	}
	if pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(trimmed)); err == nil {
		return pub.Type() + " " + base64.StdEncoding.EncodeToString(pub.Marshal())
	}
	fields := strings.Fields(trimmed)
	for i := 0; i+1 < len(fields); i++ {
		if looksLikeSSHKeyType(fields[i]) {
			return fields[i] + " " + fields[i+1]
		}
	}
	if len(fields) < 2 {
		return trimmed
	}
	return fields[0] + " " + fields[1]
}

func looksLikeSSHKeyType(token string) bool {
	return strings.HasPrefix(token, "ssh-") ||
		strings.HasPrefix(token, "ecdsa-sha2-") ||
		strings.HasPrefix(token, "sk-ssh-") ||
		strings.HasPrefix(token, "sk-ecdsa-")
}

// userAuthorizedKeys returns the spec's keys minus the gateway's own. A key
// projected into the spec by an earlier gateway integration is not a user key.
func userAuthorizedKeys(box *devpilotv1alpha1.DevBox, gatewayKeys []string) []string {
	if box.Spec.Access.SSH == nil {
		return nil
	}
	skip := map[string]struct{}{}
	for _, key := range gatewayKeys {
		skip[keyIdentity(key)] = struct{}{}
	}
	var out []string
	seen := map[string]struct{}{}
	for _, key := range box.Spec.Access.SSH.AuthorizedKeys {
		id := keyIdentity(key)
		if id == "" {
			continue
		}
		if _, gateway := skip[id]; gateway {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, strings.TrimSpace(key))
	}
	return out
}
