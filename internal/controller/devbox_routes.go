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
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// TCP routing is opt-in (--access-tcp-gateway): cluster-scoped write on
// gateway.networking.k8s.io/tcproutes and read on gateways are therefore NOT
// part of manager-role: they are granted by the opt-in kustomize component
// config/rbac/optional/tcp-gateway, which mirrors the Helm gate
// access.tcpGateway.
//
// The wake ReferenceGrant is different: ensureWakeReferenceGrant only ever
// writes ReferenceGrants into Config.WakeServiceNamespace, so the grant is
// namespace-scoped (a Role, not a ClusterRole) and matches the Helm chart's
// charts/devbox/templates/wake-rbac.yaml. controller-gen needs the literal
// namespace at generation time; config/default's namespace transformer rewrites
// it to the install namespace.
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,namespace=system,roleName=manager-wake-referencegrant-role,resources=referencegrants,verbs=get;create;update;patch

// The northbound side of a DevBox: the operator attaches the shared access
// Service to the cluster's configured HTTP and SSH gateways. The DevBox spec
// only declares which ports exist and which SSH keys are authorized; gateway
// topology and public hostnames stay in cluster configuration.

const (
	// ConditionAccessReady summarizes whether every northbound route the
	// operator owns for this DevBox has been accepted by its gateway.
	ConditionAccessReady = devpilotv1alpha1.ConditionAccessReady

	// accessFieldManager owns the routes under server-side apply.
	accessFieldManager = "devbox"

	// SSHBackendUser is the account the gateway logs in to the devbox as.
	SSHBackendUser = "root"
	// GatewayTrustedKeysKey is the ConfigMap entry holding the gateway keys.
	GatewayTrustedKeysKey = "authorized_keys"
	// SSHGatewayTrustedKeysConfigMapName is the public-key-only ConfigMap
	// published by sshgw (>= v0.6.5) so devbox does not need read RBAC on
	// sshgw's private-key Secret.
	SSHGatewayTrustedKeysConfigMapName = "sshgw-trusted-keys"
	// SSHGatewayIdentitySecretName is the legacy fallback sshgw backend identity Secret.
	SSHGatewayIdentitySecretName = "sshgw-identity"
	// GatewayIdentityAuthorizedKeysKey holds the aggregated active+next/previous
	// public keys in sshgw-identity during normal operation and 3-phase rotation.
	GatewayIdentityAuthorizedKeysKey = "authorized-publickeys"
	// GatewayIdentityPublicKeyKey holds the active public key in sshgw-identity.
	GatewayIdentityPublicKeyKey = "ssh-publickey"
	// sshGatewayKeysPollInterval bounds how quickly gateway identity key rotations
	// propagate to existing DevBox hostkey Secrets and authorized_keys files.
	sshGatewayKeysPollInterval = 15 * time.Second

	gatewayAPIGroup = "gateway.networking.k8s.io"
	sshgwGroup      = "sshgw.scclabs.dev"

	reasonRoutesAccepted   = "RoutesAccepted"
	reasonRoutePending     = "RoutePending"
	reasonRouteRejected    = "RouteRejected"
	reasonRouteAPIMissing  = "RouteAPIUnavailable"
	reasonRouteApplyFailed = "RouteApplyFailed"
	reasonResourceConflict = "ResourceConflict"
	reasonNoAuthorizedKeys = "NoAuthorizedKeys"

	// gatewayMetadataCacheTTL bounds how long gateway trusted keys and gateway
	// addresses are cached in memory to avoid repeating uncached API reads
	// across thousands of concurrent DevBox reconciles.
	gatewayMetadataCacheTTL = 30 * time.Second
	// gatewayMetadataNegativeCacheTTL bounds short-TTL negative caching for
	// NotFound ConfigMaps and unprogrammed Gateways to prevent thundering herds.
	gatewayMetadataNegativeCacheTTL = 5 * time.Second
	// sshRouteForwardingFallbackTTL caches older sshgw CRDs that do not yet
	// declare spec.rules[].forwarding so reconciles avoid repeating rejected SSA calls.
	sshRouteForwardingFallbackTTL = 60 * time.Second

	sshForwardingModeDisabled     = "Disabled"
	sshForwardingModeLoopbackOnly = "LoopbackOnly"

	// field* are recurring keys in unstructured route objects.
	fieldName        = "name"
	fieldNamespace   = "namespace"
	fieldGroup       = "group"
	fieldKind        = "kind"
	fieldSpec        = "spec"
	fieldParentRefs  = "parentRefs"
	fieldRules       = "rules"
	fieldBackendRefs = "backendRefs"
	fieldPort        = "port"
	kindHTTPRoute    = "HTTPRoute"
	kindService      = "Service"
)

var (
	httpRouteGVK      = schema.GroupVersionKind{Group: gatewayAPIGroup, Version: "v1", Kind: kindHTTPRoute}
	grpcRouteGVK      = schema.GroupVersionKind{Group: gatewayAPIGroup, Version: "v1", Kind: "GRPCRoute"}
	tcpRouteGVK       = schema.GroupVersionKind{Group: gatewayAPIGroup, Version: "v1alpha2", Kind: "TCPRoute"}
	gatewayGVK        = schema.GroupVersionKind{Group: gatewayAPIGroup, Version: "v1", Kind: "Gateway"}
	referenceGrantGVK = schema.GroupVersionKind{Group: gatewayAPIGroup, Version: "v1beta1", Kind: "ReferenceGrant"}
	sshRouteGVK       = schema.GroupVersionKind{Group: sshgwGroup, Version: "v1alpha1", Kind: "SSHRoute"}
	sshGatewayGVK     = schema.GroupVersionKind{Group: sshgwGroup, Version: "v1alpha1", Kind: "SSHGateway"}

	wakeReferenceGrantName = "devbox-wake-routes"
)

type gatewayKeysSnapshot struct {
	lines  []string
	ids    map[string]struct{}
	digest [32]byte
}

type tcpGatewayInfo struct {
	host string
	port int32
}

type routeMetadataCache struct {
	mu                        sync.RWMutex
	keysRef                   types.NamespacedName
	keysKind                  string
	keysAuto                  bool
	keysVal                   gatewayKeysSnapshot
	keysErr                   error
	keysExp                   time.Time
	keysFlight                inFlightGroup[gatewayKeysSnapshot]
	sshGWRef                  types.NamespacedName
	sshAddrVal                string
	sshAddrExp                time.Time
	sshFlight                 inFlightGroup[string]
	tcpGWRef                  types.NamespacedName
	tcpSection                string
	tcpInfoVal                tcpGatewayInfo
	tcpInfoExp                time.Time
	tcpFlight                 inFlightGroup[tcpGatewayInfo]
	sshRouteFwdUnsupportedExp time.Time
}

func (c *routeMetadataCache) sshRouteForwardingUnsupported() bool {
	c.mu.RLock()
	exp := c.sshRouteFwdUnsupportedExp
	c.mu.RUnlock()
	return !exp.IsZero() && timeNow().Before(exp)
}

func (c *routeMetadataCache) markSSHRouteForwardingUnsupported() {
	c.mu.Lock()
	c.sshRouteFwdUnsupportedExp = timeNow().Add(sshRouteForwardingFallbackTTL)
	c.mu.Unlock()
}

func (r *DevBoxReconciler) metadataCache() *routeMetadataCache {
	r.routeCacheOnce.Do(func() {
		r.routeCache = &routeMetadataCache{}
	})
	return r.routeCache
}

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
	if r.Config.AccessTCPGateway.Name != "" {
		kinds = append(kinds, tcpRouteGVK)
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
	ready    bool
	reason   string
	message  string
	endpoint string
}

// reconcileRoutes keeps the operator's HTTPRoutes, GRPCRoutes, TCPRoutes and
// SSHRoute in step with the DevBox and publishes the addresses they serve.
// Routes outlive a stop for the same reason the Service does: a stable URL. An
// error leaves the workload alone; the caller retries, and AccessReady says
// what is wrong.
func (r *DevBoxReconciler) reconcileRoutes(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	return r.reconcileRoutesWithHostKey(ctx, box, "", nil)
}

func (r *DevBoxReconciler) reconcileRoutesWithHostKey(ctx context.Context, box *devpilotv1alpha1.DevBox, hostPublicKey string, pod *corev1.Pod) error {
	if !r.Config.NorthboundEnabled() {
		// Someone else may own routing and status.endpoints; touch neither.
		return nil
	}
	endpoints := &devpilotv1alpha1.DevBoxEndpoints{}
	ports := map[string]string{}
	var outcomes []routeOutcome
	var errs []error

	if r.Config.AccessHTTPGateway.Name != "" {
		httpPorts, out, err := r.reconcileHTTPRoutes(ctx, box, pod)
		outcomes = append(outcomes, out...)
		errs = append(errs, err)
		maps.Copy(ports, httpPorts)
	}
	if r.Config.AccessTCPGateway.Name != "" {
		tcpPorts, out, err := r.reconcileTCPRoutes(ctx, box)
		outcomes = append(outcomes, out...)
		errs = append(errs, err)
		maps.Copy(ports, tcpPorts)
	}
	if len(ports) > 0 {
		endpoints.Ports = ports
	}
	if r.Config.AccessSSHGateway.Name != "" {
		addr, out, err := r.reconcileSSHRoute(ctx, box, hostPublicKey)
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

// reconcileHTTPRoutes applies one route per HTTP/gRPC access port and removes
// the routes of ports that are gone. It returns the published URL per port.
func (r *DevBoxReconciler) reconcileHTTPRoutes(ctx context.Context, box *devpilotv1alpha1.DevBox, pod *corev1.Pod) (map[string]string, []routeOutcome, error) {
	httpScheme, grpcScheme := publishedSchemes(r.Config.AccessScheme)
	domain := strings.Trim(strings.TrimSpace(r.Config.AccessDomain), ".")
	useWakeProxy := shouldRouteToWakeProxy(r.Config, box, pod)

	wanted := map[schema.GroupVersionKind][]string{}
	var wantedAuthSecrets []string
	ports := map[string]string{}
	var outcomes []routeOutcome
	var errs []error
	var wakeGrantEnsured bool
	for _, port := range box.Spec.Access.Ports {
		if port.Protocol == ProtocolTCP {
			continue
		}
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
		authSecret, managed, err := r.ensurePortAuthSecret(ctx, box, port)
		if err != nil {
			// Preserve the existing route and managed auth Secret across
			// transient API errors so pruneRoutes / prunePortAuthSecrets never
			// tear down live traffic or destroy existing credentials.
			wanted[gvk] = append(wanted[gvk], name)
			if port.Auth != nil && portAuthModeAnnotation(port.Auth) != "" && port.Auth.SecretRef == nil {
				wantedAuthSecrets = append(wantedAuthSecrets, portAuthSecretName(box.Name, port.Name))
			}
			errs = append(errs, err)
			outcomes = append(outcomes, routeOutcome{reason: reasonRouteApplyFailed,
				message: fmt.Sprintf("reconcile port %s auth secret: %v", port.Name, err)})
			continue
		}
		if managed {
			wantedAuthSecrets = append(wantedAuthSecrets, authSecret)
		}
		if gvk == httpRouteGVK && useWakeProxy && !wakeGrantEnsured && box.Namespace != r.Config.WakeServiceNamespace {
			if grantErr := r.ensureWakeReferenceGrant(ctx, box.Namespace); grantErr != nil {
				errs = append(errs, grantErr)
			} else {
				wakeGrantEnsured = true
			}
		}
		wanted[gvk] = append(wanted[gvk], name)
		host := publishedHost(box, port.Name, domain)
		route := r.desiredHTTPRoute(box, gvk, name, host, port, authSecret, gvk == httpRouteGVK && useWakeProxy)
		out, err := r.applyRoute(ctx, box, route, r.Config.AccessHTTPGateway, r.Config.AccessHTTPSection)
		outcomes = append(outcomes, out)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if out.reason == reasonResourceConflict {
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
	if err := r.prunePortAuthSecrets(ctx, box, wantedAuthSecrets); err != nil {
		errs = append(errs, err)
	}
	return ports, outcomes, errors.Join(errs...)
}

// reconcileTCPRoutes applies one TCPRoute per protocol=TCP access port and
// removes stale TCPRoutes when ports are removed or switch protocol.
func (r *DevBoxReconciler) reconcileTCPRoutes(ctx context.Context, box *devpilotv1alpha1.DevBox) (map[string]string, []routeOutcome, error) {
	domain := strings.Trim(strings.TrimSpace(r.Config.AccessDomain), ".")
	var tcpInfo tcpGatewayInfo
	var tcpInfoLoaded bool

	var wanted []string
	ports := map[string]string{}
	var outcomes []routeOutcome
	var errs []error
	for _, port := range box.Spec.Access.Ports {
		if port.Protocol != ProtocolTCP {
			continue
		}
		name := routeName(box, port.Name)
		if !r.routeAPIAvailable(tcpRouteGVK) {
			outcomes = append(outcomes, routeOutcome{reason: reasonRouteAPIMissing,
				message: fmt.Sprintf("%s is not served by this cluster; install the Gateway API CRDs to expose port %s",
					tcpRouteGVK.Kind, port.Name)})
			continue
		}
		wanted = append(wanted, name)
		route := r.desiredTCPRoute(box, name, port)
		out, err := r.applyRoute(ctx, box, route, r.Config.AccessTCPGateway, r.Config.AccessTCPSection)
		outcomes = append(outcomes, out)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if out.reason == reasonResourceConflict {
			continue
		}
		if !tcpInfoLoaded {
			tcpInfo = r.tcpGatewayEndpointInfo(ctx)
			tcpInfoLoaded = true
		}
		host := strings.TrimSpace(r.Config.AccessTCPHost)
		if host == "" {
			host = tcpInfo.host
		}
		if host == "" && domain != "" {
			host = publishedHost(box, port.Name, domain)
		}
		if host == "" {
			continue
		}
		tcpPort := r.Config.AccessTCPPublicPort
		if tcpPort <= 0 {
			tcpPort = int(tcpInfo.port)
		}
		ports[port.Name] = publishedTCPEndpoint(host, tcpPort)
	}
	if r.routeAPIAvailable(tcpRouteGVK) {
		errs = append(errs, r.pruneRoutes(ctx, box, tcpRouteGVK, wanted))
	}
	return ports, outcomes, errors.Join(errs...)
}

// reconcileSSHRoute applies the DevBox's SSHRoute, or withdraws it when SSH has
// no user authorized keys. It returns the published address.
func (r *DevBoxReconciler) reconcileSSHRoute(ctx context.Context, box *devpilotv1alpha1.DevBox, hostPublicKey string) (string, *routeOutcome, error) {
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

	gatewaySnap, err := r.gatewayTrustedKeysSnapshot(ctx)
	if err != nil {
		return "", &routeOutcome{reason: reasonRouteApplyFailed, message: err.Error()}, err
	}
	// The gateway's own keys log in to the backend; they are not client keys,
	// and routing a client through them would let anyone holding the gateway
	// identity in through the front door too.
	userKeys := userAuthorizedKeysWithSkip(box, gatewaySnap.ids)
	if len(userKeys) == 0 {
		if pruneErr := r.pruneRoutes(ctx, box, sshRouteGVK, nil); pruneErr != nil {
			return "", nil, pruneErr
		}
		return "", &routeOutcome{reason: reasonNoAuthorizedKeys,
			message: "spec.access.ssh.authorizedKeys contains no user keys, so the SSH gateway has nobody to admit"}, nil
	}

	mc := r.metadataCache()
	includeForwarding := !mc.sshRouteForwardingUnsupported()
	route := r.desiredSSHRoute(box, userKeys, hostPublicKey, includeForwarding)
	out, err := r.applyRoute(ctx, box, route, r.Config.AccessSSHGateway, r.Config.AccessSSHSection)
	if err != nil && includeForwarding && isSSHRouteForwardingUnsupportedError(err) {
		mc.markSSHRouteForwardingUnsupported()
		logf.FromContext(ctx).Info("Retried SSHRoute without forwarding because installed SSHRoute CRD does not declare forwarding",
			"sshroute", box.Name, "namespace", box.Namespace)
		route = r.desiredSSHRoute(box, userKeys, hostPublicKey, false)
		out, err = r.applyRoute(ctx, box, route, r.Config.AccessSSHGateway, r.Config.AccessSSHSection)
	}
	if err != nil {
		return "", &out, err
	}
	if out.reason == reasonResourceConflict {
		return "", &out, nil
	}
	if host := strings.TrimSpace(r.Config.AccessSSHHost); host != "" {
		return publishedSSHEndpoint(publishedSSHUsername(box), host), &out, nil
	}
	if out.endpoint != "" {
		return out.endpoint, &out, nil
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

// routeVisibility normalizes a DevBoxPort.Visibility value into the lowercase
// route annotation value ("private" by default, or "public").
func routeVisibility(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), devpilotv1alpha1.PortVisibilityPublic) {
		return visibilityPublic
	}
	return visibilityPrivate
}

// routeObject starts a route owned by the DevBox and labelled so the operator
// can find and prune its own routes without touching anyone else's.
func routeObject(box *devpilotv1alpha1.DevBox, gvk schema.GroupVersionKind, name, visibility string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace(box.Namespace)
	obj.SetName(name)
	obj.SetLabels(map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: box.Name})
	annotations := map[string]string{}
	if visibility != "" {
		annotations[AnnotationVisibility] = visibility
	}
	if box.Spec.Access.AutoWake {
		annotations[AnnotationAutoWake] = annotationValueTrue
	}
	if len(annotations) > 0 {
		obj.SetAnnotations(annotations)
	}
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

func gatewayParentRef(gw types.NamespacedName, section string) map[string]any {
	parent := map[string]any{
		fieldGroup:     gatewayAPIGroup,
		fieldKind:      "Gateway",
		fieldName:      gw.Name,
		fieldNamespace: gw.Namespace,
	}
	if trimmed := strings.TrimSpace(section); trimmed != "" {
		parent["sectionName"] = trimmed
	}
	return parent
}

func serviceBackendRef(serviceName string, port int32) map[string]any {
	return map[string]any{
		fieldGroup: "",
		fieldKind:  kindService,
		fieldName:  serviceName,
		fieldPort:  int64(port),
		"weight":   int64(1),
	}
}

// shouldRouteToWakeProxy reports whether HTTP routes of box should temporarily
// point at the operator's WakeServer Service until the workload Pod is Ready.
func shouldRouteToWakeProxy(cfg Config, box *devpilotv1alpha1.DevBox, pod *corev1.Pod) bool {
	if !cfg.WakeRouteBackendEnabled() || !box.Spec.Access.AutoWake {
		return false
	}
	if box.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped {
		return true
	}
	return pod == nil || !podReady(pod)
}

func wakeServiceBackendRef(cfg Config) map[string]any {
	return map[string]any{
		fieldGroup:     "",
		fieldKind:      kindService,
		fieldName:      strings.TrimSpace(cfg.WakeServiceName),
		fieldNamespace: strings.TrimSpace(cfg.WakeServiceNamespace),
		fieldPort:      int64(cfg.WakeServicePort),
		"weight":       int64(1),
	}
}

func wakeReferenceGrantNameForNamespace(tenantNS string) string {
	candidate := wakeReferenceGrantName + "-" + tenantNS
	if len(candidate) <= 63 {
		return candidate
	}
	sum := sha256.Sum256([]byte(tenantNS))
	suffix := "-" + hex.EncodeToString(sum[:4])
	maxPrefix := 63 - len(suffix)
	prefix := strings.TrimRight(candidate[:maxPrefix], "-.")
	return prefix + suffix
}

// ensureWakeReferenceGrant ensures a dedicated per-namespace ReferenceGrant in
// WakeServiceNamespace permits HTTPRoutes in tenantNS to reference the
// WakeServer Service (avoiding Gateway API's spec.from maxItems=16 limit on a
// single shared ReferenceGrant).
func (r *DevBoxReconciler) ensureWakeReferenceGrant(ctx context.Context, tenantNS string) error {
	if !r.routeAPIAvailable(referenceGrantGVK) {
		return nil
	}
	wakeNS := strings.TrimSpace(r.Config.WakeServiceNamespace)
	wakeSvc := strings.TrimSpace(r.Config.WakeServiceName)
	if wakeNS == "" || wakeSvc == "" || tenantNS == "" || tenantNS == wakeNS {
		return nil
	}

	r.wakeGrantMu.Lock()
	defer r.wakeGrantMu.Unlock()

	grantName := wakeReferenceGrantNameForNamespace(tenantNS)
	key := types.NamespacedName{Namespace: wakeNS, Name: grantName}
	desiredSpec := map[string]any{
		"from": []any{
			map[string]any{
				fieldGroup:     gatewayAPIGroup,
				fieldKind:      kindHTTPRoute,
				fieldNamespace: tenantNS,
			},
		},
		"to": []any{
			map[string]any{
				fieldGroup: "",
				fieldKind:  kindService,
				fieldName:  wakeSvc,
			},
		},
	}

	for attempt := range 3 {
		existing := &unstructured.Unstructured{}
		existing.SetGroupVersionKind(referenceGrantGVK)
		err := r.reader().Get(ctx, key, existing)
		if apierrors.IsNotFound(err) {
			grant := &unstructured.Unstructured{}
			grant.SetGroupVersionKind(referenceGrantGVK)
			grant.SetNamespace(wakeNS)
			grant.SetName(grantName)
			grant.SetLabels(map[string]string{LabelManagedBy: ValueManagedBy})
			grant.Object[fieldSpec] = desiredSpec
			if createErr := r.Create(ctx, grant); createErr != nil {
				if apierrors.IsAlreadyExists(createErr) && attempt < 2 {
					continue
				}
				return fmt.Errorf("create wake ReferenceGrant %s/%s: %w", wakeNS, grantName, createErr)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("get wake ReferenceGrant %s/%s: %w", wakeNS, grantName, err)
		}

		if equality.Semantic.DeepEqual(existing.Object[fieldSpec], desiredSpec) {
			return nil
		}
		existing.Object[fieldSpec] = desiredSpec
		if updateErr := r.Update(ctx, existing); updateErr != nil {
			if apierrors.IsConflict(updateErr) && attempt < 2 {
				continue
			}
			return fmt.Errorf("update wake ReferenceGrant %s/%s: %w", wakeNS, grantName, updateErr)
		}
		return nil
	}
	return fmt.Errorf("update wake ReferenceGrant %s/%s: exceeded conflict retries", wakeNS, grantName)
}

// desiredHTTPRoute renders the route for one HTTP or gRPC access port. Fields
// the API server would default (group, kind, weight) are spelled out so the
// applied intent equals the stored object and a re-apply is a no-op.
func (r *DevBoxReconciler) desiredHTTPRoute(box *devpilotv1alpha1.DevBox, gvk schema.GroupVersionKind,
	name, host string, port devpilotv1alpha1.DevBoxPort, authSecretName string, useWakeProxy bool) *unstructured.Unstructured {
	obj := routeObject(box, gvk, name, routeVisibility(port.Visibility))
	if mode := portAuthModeAnnotation(port.Auth); mode != "" && authSecretName != "" {
		ann := obj.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		ann[devpilotv1alpha1.AnnotationAuthMode] = mode
		ann[devpilotv1alpha1.AnnotationAuthSecret] = authSecretName
		if portAuthStripAuthorization(port.Auth) {
			ann[devpilotv1alpha1.AnnotationAuthStripAuthorization] = annotationValueTrue
		} else {
			ann[devpilotv1alpha1.AnnotationAuthStripAuthorization] = "false"
		}
		obj.SetAnnotations(ann)
	}
	parent := gatewayParentRef(r.Config.AccessHTTPGateway, r.Config.AccessHTTPSection)
	backend := serviceBackendRef(box.Name, port.Port)
	if useWakeProxy {
		backend = wakeServiceBackendRef(r.Config)
	}
	rule := map[string]any{fieldBackendRefs: []any{backend}}
	if gvk == httpRouteGVK {
		rule["matches"] = []any{map[string]any{
			"path": map[string]any{"type": "PathPrefix", "value": "/"},
		}}
	}
	obj.Object[fieldSpec] = map[string]any{
		fieldParentRefs: []any{parent},
		"hostnames":     []any{host},
		fieldRules:      []any{rule},
	}
	return obj
}

// desiredTCPRoute renders the Gateway API v1alpha2 TCPRoute for one TCP access port.
func (r *DevBoxReconciler) desiredTCPRoute(box *devpilotv1alpha1.DevBox, name string, port devpilotv1alpha1.DevBoxPort) *unstructured.Unstructured {
	obj := routeObject(box, tcpRouteGVK, name, routeVisibility(port.Visibility))
	parent := gatewayParentRef(r.Config.AccessTCPGateway, r.Config.AccessTCPSection)
	backend := serviceBackendRef(box.Name, port.Port)
	obj.Object[fieldSpec] = map[string]any{
		fieldParentRefs: []any{parent},
		fieldRules:      []any{map[string]any{fieldBackendRefs: []any{backend}}},
	}
	return obj
}

// desiredSSHRoute renders the DevBox's SSHRoute: the gateway admits the user's
// keys under <devbox>-<namespace>-<hash> and logs in to the access Service as
// root, pinning the DevBox's public host key inline when available. When
// includeForwarding is true, spec.rules[0].forwarding mirrors the DevBox's
// SSH forwarding settings (bounded by the parent SSHGateway forwarding ceiling).
func (r *DevBoxReconciler) desiredSSHRoute(
	box *devpilotv1alpha1.DevBox,
	userKeys []string,
	hostPublicKey string,
	includeForwarding bool,
) *unstructured.Unstructured {
	obj := routeObject(box, sshRouteGVK, box.Name, "")
	keys := make([]any, 0, len(userKeys))
	for _, key := range userKeys {
		keys = append(keys, key)
	}
	parent := map[string]any{
		fieldName:      r.Config.AccessSSHGateway.Name,
		fieldNamespace: r.Config.AccessSSHGateway.Namespace,
	}
	if section := strings.TrimSpace(r.Config.AccessSSHSection); section != "" {
		parent["sectionName"] = section
	}
	backend := map[string]any{
		fieldName:  box.Name,
		fieldPort:  int64(SSHPort),
		"username": SSHBackendUser,
	}
	if hk := strings.TrimSpace(hostPublicKey); hk != "" {
		backend["hostKey"] = hk
	}
	rule := map[string]any{
		"matches":        []any{map[string]any{"username": publishedSSHUsername(box)}},
		"authorizedKeys": keys,
		fieldBackendRefs: []any{backend},
	}
	if includeForwarding {
		if fwd := desiredSSHForwardingSpec(box); fwd != nil {
			rule["forwarding"] = fwd
		}
	}
	obj.Object[fieldSpec] = map[string]any{
		fieldParentRefs: []any{parent},
		fieldRules:      []any{rule},
	}
	return obj
}

func desiredSSHForwardingSpec(box *devpilotv1alpha1.DevBox) map[string]any {
	if box == nil || box.Spec.Access.SSH == nil {
		return nil
	}
	sshSpec := box.Spec.Access.SSH
	localOn := sshSpec.LocalPortForwardingEnabled()
	remoteOn := sshSpec.AllowReversePortForwarding
	agentOn := sshSpec.AllowAgentForwarding
	if !localOn && !remoteOn && !agentOn {
		return nil
	}
	localMode := sshForwardingModeDisabled
	if localOn {
		localMode = sshForwardingModeLoopbackOnly
	}
	remoteMode := sshForwardingModeDisabled
	if remoteOn {
		remoteMode = sshForwardingModeLoopbackOnly
	}
	fwd := map[string]any{
		"local":  localMode,
		"remote": remoteMode,
	}
	if agentOn {
		fwd["agent"] = true
	}
	return fwd
}

func isSSHRouteForwardingUnsupportedError(err error) bool {
	if err == nil {
		return false
	}
	if !apierrors.IsBadRequest(err) && !apierrors.IsInvalid(err) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "forwarding") &&
		(strings.Contains(msg, "field not declared in schema") ||
			strings.Contains(msg, "strict decoding error") ||
			strings.Contains(msg, "unknown field"))
}

// applyRoute verifies ownership, skips Server-Side Apply when the cached route
// already matches desired intent (zero etcd writes in steady state), and never
// adopts or overwrites a pre-existing route owned by another object or user.
func (r *DevBoxReconciler) applyRoute(
	ctx context.Context,
	box *devpilotv1alpha1.DevBox,
	route *unstructured.Unstructured,
	gateway types.NamespacedName,
	section string,
) (routeOutcome, error) {
	gvk := route.GroupVersionKind()
	kind, name := route.GetKind(), route.GetName()
	key := client.ObjectKey{Namespace: route.GetNamespace(), Name: name}

	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(gvk)
	found := false
	err := r.Get(ctx, key, existing)
	if err == nil {
		found = true
	} else if isNotFound(err) {
		// On cache miss (initial create or unlabelled foreign route hidden by
		// the managed-by cache selector), verify live via APIReader before SSA.
		if r.APIReader != nil {
			live := &unstructured.Unstructured{}
			live.SetGroupVersionKind(gvk)
			liveErr := r.APIReader.Get(ctx, key, live)
			if liveErr == nil {
				existing = live
				found = true
			} else if !isNotFound(liveErr) {
				return routeOutcome{reason: reasonRouteApplyFailed,
					message: fmt.Sprintf("get %s %s: %v", kind, name, liveErr)}, fmt.Errorf("get %s %s: %w", kind, name, liveErr)
			}
		}
	} else {
		return routeOutcome{reason: reasonRouteApplyFailed,
			message: fmt.Sprintf("get %s %s: %v", kind, name, err)}, fmt.Errorf("get %s %s: %w", kind, name, err)
	}

	if found {
		if !isOwnedByDevBox(existing, box) {
			return routeOutcome{
				reason: reasonResourceConflict,
				message: fmt.Sprintf("%s %s/%s already exists and is not owned by devbox %s",
					kind, existing.GetNamespace(), name, box.Name),
			}, nil
		}
		if routeMatchesDesired(existing, route) {
			return routeAcceptanceForSection(existing, gateway, section), nil
		}
	}

	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(route),
		client.FieldOwner(accessFieldManager), client.ForceOwnership); err != nil {
		return routeOutcome{reason: reasonRouteApplyFailed,
			message: fmt.Sprintf("apply %s %s: %v", kind, name, err)}, fmt.Errorf("apply %s %s: %w", kind, name, err)
	}
	return routeAcceptanceForSection(route, gateway, section), nil
}

func routeMatchesDesired(existing, desired *unstructured.Unstructured) bool {
	if existing == nil || desired == nil {
		return false
	}
	el, dl := existing.GetLabels(), desired.GetLabels()
	if el[LabelManagedBy] != dl[LabelManagedBy] || el[LabelDevBoxName] != dl[LabelDevBoxName] {
		return false
	}
	ea, da := existing.GetAnnotations(), desired.GetAnnotations()
	if ea[AnnotationVisibility] != da[AnnotationVisibility] ||
		ea[AnnotationAutoWake] != da[AnnotationAutoWake] ||
		ea[devpilotv1alpha1.AnnotationAuthMode] != da[devpilotv1alpha1.AnnotationAuthMode] ||
		ea[devpilotv1alpha1.AnnotationAuthSecret] != da[devpilotv1alpha1.AnnotationAuthSecret] ||
		ea[devpilotv1alpha1.AnnotationAuthStripAuthorization] != da[devpilotv1alpha1.AnnotationAuthStripAuthorization] {
		return false
	}
	return equality.Semantic.DeepEqual(existing.Object[fieldSpec], desired.Object[fieldSpec])
}

// devBoxRoutePredicate suppresses route watch churn unless the route's deletion
// state, Spec Generation, or status.parents changed.
func devBoxRoutePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return true
			}
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
				e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero() {
				return true
			}
			oldL, newL := e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()
			if oldL[LabelManagedBy] != newL[LabelManagedBy] || oldL[LabelDevBoxName] != newL[LabelDevBoxName] {
				return true
			}
			oldA, newA := e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations()
			if oldA[AnnotationVisibility] != newA[AnnotationVisibility] ||
				oldA[AnnotationAutoWake] != newA[AnnotationAutoWake] ||
				oldA[devpilotv1alpha1.AnnotationAuthMode] != newA[devpilotv1alpha1.AnnotationAuthMode] ||
				oldA[devpilotv1alpha1.AnnotationAuthSecret] != newA[devpilotv1alpha1.AnnotationAuthSecret] ||
				oldA[devpilotv1alpha1.AnnotationAuthStripAuthorization] != newA[devpilotv1alpha1.AnnotationAuthStripAuthorization] {
				return true
			}
			oldU, okOld := e.ObjectOld.(*unstructured.Unstructured)
			newU, okNew := e.ObjectNew.(*unstructured.Unstructured)
			if !okOld || !okNew {
				return true
			}
			oldParents, _, _ := unstructured.NestedSlice(oldU.Object, "status", "parents")
			newParents, _, _ := unstructured.NestedSlice(newU.Object, "status", "parents")
			return !equality.Semantic.DeepEqual(oldParents, newParents)
		},
	}
}

// routeAcceptance reads the route's status for the operator's parent. Gateway
// API and sshgw report the same shape: status.parents[].conditions with
// Accepted and ResolvedRefs.
func routeAcceptance(route *unstructured.Unstructured, gateway types.NamespacedName) routeOutcome {
	return routeAcceptanceForSection(route, gateway, "")
}

func routeAcceptanceForSection(route *unstructured.Unstructured, gateway types.NamespacedName, section string) routeOutcome {
	kind, name := route.GetKind(), route.GetName()
	trimmedSection := strings.TrimSpace(section)
	parents, _, _ := unstructured.NestedSlice(route.Object, "status", "parents")
	for _, raw := range parents {
		parent, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		refName, _, _ := unstructured.NestedString(parent, "parentRef", fieldName)
		refNamespace, _, _ := unstructured.NestedString(parent, "parentRef", fieldNamespace)
		refSection, _, _ := unstructured.NestedString(parent, "parentRef", "sectionName")
		if refNamespace == "" {
			refNamespace = route.GetNamespace()
		}
		if refName != gateway.Name || refNamespace != gateway.Namespace {
			continue
		}
		if trimmedSection != "" && refSection != trimmedSection {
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
		endpoint, _, _ := unstructured.NestedString(parent, "endpoint")
		return routeOutcome{ready: true, endpoint: strings.TrimSpace(endpoint)}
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
// wanted. Only routes controlled by this DevBox are removed, so a route a user
// or another projector created is never deleted.
func (r *DevBoxReconciler) pruneRoutes(ctx context.Context, box *devpilotv1alpha1.DevBox, gvk schema.GroupVersionKind, keep []string) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	opts := []client.ListOption{client.InNamespace(box.Namespace)}
	if r.UseFieldIndex {
		opts = append(opts, client.MatchingFields{indexRouteByDevBox: box.Name})
	} else {
		opts = append(opts, client.MatchingLabels{LabelManagedBy: ValueManagedBy, LabelDevBoxName: box.Name})
	}
	if err := r.List(ctx, list, opts...); err != nil {
		return fmt.Errorf("list %s for devbox %s: %w", gvk.Kind, box.Name, err)
	}
	var errs []error
	for i := range list.Items {
		route := &list.Items[i]
		if slices.Contains(keep, route.GetName()) || !route.GetDeletionTimestamp().IsZero() || !isOwnedByDevBox(route, box) {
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

func (r *DevBoxReconciler) trustedKeysTarget() (kind string, ref types.NamespacedName, auto bool) {
	if r.Config.SSHGatewayTrustedKeys.Name != "" {
		return r.Config.SSHGatewayTrustedKeysKind, r.Config.SSHGatewayTrustedKeys, false
	}
	if r.Config.AccessSSHGateway.Name != "" && r.Config.AccessSSHGateway.Namespace != "" {
		return TrustedKeysKindSecret, types.NamespacedName{
			Namespace: r.Config.AccessSSHGateway.Namespace,
			Name:      SSHGatewayIdentitySecretName,
		}, true
	}
	return "", types.NamespacedName{}, false
}

func (r *DevBoxReconciler) trustedKeysTargetDescription() string {
	kind, ref, _ := r.trustedKeysTarget()
	if ref.Name == "" {
		return ""
	}
	if kind == "" {
		return ref.String()
	}
	return kind + "/" + ref.String()
}

// gatewayTrustedKeys reads the public keys the SSH gateway logs in to backends
// with, cached briefly in memory with singleflight coalescing so thousands of
// concurrent reconciles do not hammer the API server with uncached reads.
// NotFound responses are cached for a short negative TTL (5s); transient API
// errors are never cached.
func (r *DevBoxReconciler) gatewayTrustedKeys(ctx context.Context) ([]string, error) {
	snap, err := r.gatewayTrustedKeysSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return snap.lines, nil
}

func (r *DevBoxReconciler) gatewayTrustedKeysSnapshot(ctx context.Context) (gatewayKeysSnapshot, error) {
	return r.fetchGatewayTrustedKeysSnapshot(ctx, false)
}

func (r *DevBoxReconciler) refreshGatewayTrustedKeysSnapshot(ctx context.Context) (gatewayKeysSnapshot, error) {
	return r.fetchGatewayTrustedKeysSnapshot(ctx, true)
}

func (r *DevBoxReconciler) fetchGatewayTrustedKeysSnapshot(ctx context.Context, forceRefresh bool) (gatewayKeysSnapshot, error) {
	kind, ref, auto := r.trustedKeysTarget()
	if ref.Name == "" {
		return gatewayKeysSnapshot{}, nil
	}
	mc := r.metadataCache()
	if !forceRefresh {
		now := timeNow()
		mc.mu.RLock()
		if mc.keysRef == ref && mc.keysKind == kind && mc.keysAuto == auto && now.Before(mc.keysExp) {
			snap, cachedErr := mc.keysVal, mc.keysErr
			mc.mu.RUnlock()
			return snap, cachedErr
		}
		mc.mu.RUnlock()
	}

	flightKey := kind + ":" + ref.String()
	if forceRefresh {
		flightKey = "refresh:" + flightKey
	}
	return mc.keysFlight.Do(ctx, flightKey, func() (gatewayKeysSnapshot, error) {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		lines, cacheNeg, err := r.readTrustedKeyLines(fetchCtx, kind, ref, auto)
		if err != nil {
			if cacheNeg {
				mc.mu.Lock()
				mc.keysRef = ref
				mc.keysKind = kind
				mc.keysAuto = auto
				mc.keysVal = gatewayKeysSnapshot{}
				mc.keysErr = err
				mc.keysExp = timeNow().Add(gatewayMetadataNegativeCacheTTL)
				mc.mu.Unlock()
			}
			return gatewayKeysSnapshot{}, err
		}
		if cacheNeg {
			mc.mu.Lock()
			mc.keysRef = ref
			mc.keysKind = kind
			mc.keysAuto = auto
			mc.keysVal = gatewayKeysSnapshot{}
			mc.keysErr = nil
			mc.keysExp = timeNow().Add(gatewayMetadataNegativeCacheTTL)
			mc.mu.Unlock()
			return gatewayKeysSnapshot{}, nil
		}
		snap := buildGatewayKeysSnapshot(lines)
		mc.mu.Lock()
		mc.keysRef = ref
		mc.keysKind = kind
		mc.keysAuto = auto
		mc.keysVal = snap
		mc.keysErr = nil
		mc.keysExp = timeNow().Add(gatewayMetadataCacheTTL)
		mc.mu.Unlock()
		return snap, nil
	})
}

func (r *DevBoxReconciler) readTrustedKeyLines(
	ctx context.Context, kind string, ref types.NamespacedName, auto bool,
) (lines []string, cacheNegative bool, err error) {
	switch kind {
	case TrustedKeysKindSecret:
		if auto {
			// Prefer the public-key-only ConfigMap published by sshgw so devbox
			// does not require Secret read RBAC on sshgw's private key.
			cmRef := types.NamespacedName{Namespace: ref.Namespace, Name: SSHGatewayTrustedKeysConfigMapName}
			cm := &corev1.ConfigMap{}
			if cmErr := r.reader().Get(ctx, cmRef, cm); cmErr == nil {
				return extractConfigMapTrustedKeyLines(cm), false, nil
			}
		}
		sec := &corev1.Secret{}
		getErr := r.reader().Get(ctx, ref, sec)
		if getErr == nil {
			return extractSecretTrustedKeyLines(sec), false, nil
		}
		if auto && isNotFound(getErr) {
			return nil, true, nil
		}
		return nil, isNotFound(getErr), fmt.Errorf("read SSH gateway keys %s: %w", ref, getErr)
	case TrustedKeysKindConfigMap:
		cm := &corev1.ConfigMap{}
		getErr := r.reader().Get(ctx, ref, cm)
		if getErr == nil {
			return extractConfigMapTrustedKeyLines(cm), false, nil
		}
		return nil, isNotFound(getErr), fmt.Errorf("read SSH gateway keys %s: %w", ref, getErr)
	default:
		cm := &corev1.ConfigMap{}
		cmErr := r.reader().Get(ctx, ref, cm)
		if cmErr == nil {
			return extractConfigMapTrustedKeyLines(cm), false, nil
		}
		if !isNotFound(cmErr) {
			return nil, false, fmt.Errorf("read SSH gateway keys %s: %w", ref, cmErr)
		}
		sec := &corev1.Secret{}
		secErr := r.reader().Get(ctx, ref, sec)
		if secErr == nil {
			return extractSecretTrustedKeyLines(sec), false, nil
		}
		if isNotFound(secErr) {
			return nil, true, fmt.Errorf("read SSH gateway keys %s: %w", ref, cmErr)
		}
		return nil, false, fmt.Errorf("read SSH gateway keys secret %s: %w", ref, secErr)
	}
}

func extractSecretTrustedKeyLines(sec *corev1.Secret) []string {
	if sec == nil || len(sec.Data) == 0 {
		return nil
	}
	for _, key := range []string{
		GatewayIdentityAuthorizedKeysKey,
		GatewayIdentityPublicKeyKey,
		GatewayTrustedKeysKey,
	} {
		if lines := authorizedKeyLines(string(sec.Data[key])); len(lines) > 0 {
			return lines
		}
	}
	return nil
}

func extractConfigMapTrustedKeyLines(cm *corev1.ConfigMap) []string {
	if cm == nil || len(cm.Data) == 0 {
		return nil
	}
	for _, key := range []string{
		GatewayTrustedKeysKey,
		GatewayIdentityAuthorizedKeysKey,
		GatewayIdentityPublicKeyKey,
	} {
		if lines := authorizedKeyLines(cm.Data[key]); len(lines) > 0 {
			return lines
		}
	}
	return nil
}

func buildGatewayKeysSnapshot(lines []string) gatewayKeysSnapshot {
	if len(lines) == 0 {
		return gatewayKeysSnapshot{}
	}
	ids := make(map[string]struct{}, len(lines))
	uniqueLines := make([]string, 0, len(lines))
	sortedIDs := make([]string, 0, len(lines))
	for _, line := range lines {
		id := keyIdentity(line)
		if id == "" {
			continue
		}
		if _, dup := ids[id]; dup {
			continue
		}
		ids[id] = struct{}{}
		uniqueLines = append(uniqueLines, line)
		sortedIDs = append(sortedIDs, id)
	}
	if len(sortedIDs) == 0 {
		return gatewayKeysSnapshot{}
	}
	slices.Sort(sortedIDs)
	return gatewayKeysSnapshot{
		lines:  uniqueLines,
		ids:    ids,
		digest: sha256.Sum256([]byte(strings.Join(sortedIDs, "\n"))),
	}
}

// sshGatewayKeysWatcher periodically polls the configured/auto-discovered SSH
// gateway trusted keys source (such as sshgw-identity during 3-phase rotation)
// and enqueues SSH-enabled DevBoxes whenever the key set changes.
type sshGatewayKeysWatcher struct {
	reconciler  *DevBoxReconciler
	client      client.Client
	events      chan<- event.GenericEvent
	interval    time.Duration
	initialized bool
	lastDigest  [32]byte
}

func (w *sshGatewayKeysWatcher) NeedLeaderElection() bool { return true }

func (w *sshGatewayKeysWatcher) Start(ctx context.Context) error {
	if w == nil || w.reconciler == nil {
		return nil
	}
	interval := w.interval
	if interval <= 0 {
		interval = sshGatewayKeysPollInterval
	}
	_ = w.pollOnce(ctx, true)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := w.pollOnce(ctx, false); err != nil {
				logf.FromContext(ctx).V(1).Info("Skipped SSH gateway trusted keys poll",
					"source", w.reconciler.trustedKeysTargetDescription(),
					"error", err.Error())
			}
		}
	}
}

func (w *sshGatewayKeysWatcher) pollOnce(ctx context.Context, seedOnly bool) error {
	snap, err := w.reconciler.refreshGatewayTrustedKeysSnapshot(ctx)
	if err != nil {
		return err
	}
	if !w.initialized || seedOnly {
		w.lastDigest = snap.digest
		w.initialized = true
		return nil
	}
	if snap.digest == w.lastDigest {
		return nil
	}
	if w.client == nil || w.events == nil {
		w.lastDigest = snap.digest
		return nil
	}
	var list devpilotv1alpha1.DevBoxList
	if err := w.client.List(ctx, &list); err != nil {
		return fmt.Errorf("list devboxes for SSH gateway key update: %w", err)
	}
	enqueued := 0
	for i := range list.Items {
		box := &list.Items[i]
		if !box.DeletionTimestamp.IsZero() {
			continue
		}
		effective, effErr := ResolveEffectiveDevBox(ctx, w.client, box)
		if effErr != nil || !sshEnabled(effective) {
			continue
		}
		select {
		case w.events <- event.GenericEvent{Object: box.DeepCopy()}:
			enqueued++
		case <-ctx.Done():
			return nil
		}
	}
	w.lastDigest = snap.digest
	if enqueued > 0 {
		logf.FromContext(ctx).Info("Detected SSH gateway trusted keys change; enqueued SSH DevBoxes", "count", enqueued)
	}
	return nil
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
	ref := r.Config.AccessSSHGateway
	mc := r.metadataCache()
	now := timeNow()
	mc.mu.RLock()
	if mc.sshGWRef == ref && now.Before(mc.sshAddrExp) {
		addr := mc.sshAddrVal
		mc.mu.RUnlock()
		return addr, nil
	}
	mc.mu.RUnlock()

	return mc.sshFlight.Do(ctx, ref.String(), func() (string, error) {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		gw := &unstructured.Unstructured{}
		gw.SetGroupVersionKind(sshGatewayGVK)
		if err := r.reader().Get(fetchCtx, ref, gw); err != nil {
			if isNotFound(err) {
				mc.mu.Lock()
				mc.sshGWRef = ref
				mc.sshAddrVal = ""
				mc.sshAddrExp = timeNow().Add(gatewayMetadataNegativeCacheTTL)
				mc.mu.Unlock()
				return "", nil
			}
			return "", fmt.Errorf("read SSHGateway %s: %w", ref, err)
		}
		addrs, _, _ := unstructured.NestedStringSlice(gw.Object, "status", "addresses")
		if len(addrs) == 0 || strings.TrimSpace(addrs[0]) == "" {
			mc.mu.Lock()
			mc.sshGWRef = ref
			mc.sshAddrVal = ""
			mc.sshAddrExp = timeNow().Add(gatewayMetadataNegativeCacheTTL)
			mc.mu.Unlock()
			return "", nil
		}
		addr := strings.TrimSpace(addrs[0])
		mc.mu.Lock()
		mc.sshGWRef = ref
		mc.sshAddrVal = addr
		mc.sshAddrExp = timeNow().Add(gatewayMetadataCacheTTL)
		mc.mu.Unlock()
		return addr, nil
	})
}

// tcpGatewayEndpointInfo looks up the Gateway API Gateway referenced by
// Config.AccessTCPGateway to discover its status address and listener port when
// --access-tcp-host / --access-tcp-public-port are unset. Missing CRDs,
// NotFound, and RBAC Forbidden responses degrade gracefully to empty values.
func (r *DevBoxReconciler) tcpGatewayEndpointInfo(ctx context.Context) tcpGatewayInfo {
	if strings.TrimSpace(r.Config.AccessTCPHost) != "" && r.Config.AccessTCPPublicPort > 0 {
		return tcpGatewayInfo{}
	}
	ref := r.Config.AccessTCPGateway
	if ref.Name == "" || !r.routeAPIAvailable(gatewayGVK) {
		return tcpGatewayInfo{}
	}
	section := strings.TrimSpace(r.Config.AccessTCPSection)
	mc := r.metadataCache()
	now := timeNow()
	mc.mu.RLock()
	if mc.tcpGWRef == ref && mc.tcpSection == section && now.Before(mc.tcpInfoExp) {
		info := mc.tcpInfoVal
		mc.mu.RUnlock()
		return info
	}
	mc.mu.RUnlock()

	info, err := mc.tcpFlight.Do(ctx, ref.String()+"/"+section, func() (tcpGatewayInfo, error) {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		gw := &unstructured.Unstructured{}
		gw.SetGroupVersionKind(gatewayGVK)
		if getErr := r.reader().Get(fetchCtx, ref, gw); getErr != nil {
			if isNotFound(getErr) || apierrors.IsForbidden(getErr) || meta.IsNoMatchError(getErr) {
				mc.mu.Lock()
				mc.tcpGWRef = ref
				mc.tcpSection = section
				mc.tcpInfoVal = tcpGatewayInfo{}
				mc.tcpInfoExp = timeNow().Add(gatewayMetadataNegativeCacheTTL)
				mc.mu.Unlock()
				return tcpGatewayInfo{}, nil
			}
			return tcpGatewayInfo{}, getErr
		}
		out := extractTCPGatewayInfo(gw, section)
		ttl := gatewayMetadataCacheTTL
		if out.host == "" && out.port == 0 {
			ttl = gatewayMetadataNegativeCacheTTL
		}
		mc.mu.Lock()
		mc.tcpGWRef = ref
		mc.tcpSection = section
		mc.tcpInfoVal = out
		mc.tcpInfoExp = timeNow().Add(ttl)
		mc.mu.Unlock()
		return out, nil
	})
	if err != nil {
		return tcpGatewayInfo{}
	}
	return info
}

func extractTCPGatewayInfo(gw *unstructured.Unstructured, section string) tcpGatewayInfo {
	var info tcpGatewayInfo
	addrs, _, _ := unstructured.NestedSlice(gw.Object, "status", "addresses")
	for _, raw := range addrs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if val, _ := m["value"].(string); strings.TrimSpace(val) != "" {
			info.host = strings.TrimSpace(val)
			break
		}
	}
	listeners, _, _ := unstructured.NestedSlice(gw.Object, fieldSpec, "listeners")
	var firstTCPPort int32
	for _, raw := range listeners {
		l, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		lName, _ := l[fieldName].(string)
		lProto, _ := l["protocol"].(string)
		lPort, okPort, _ := unstructured.NestedInt64(l, fieldPort)
		if !okPort || lPort <= 0 || lPort > 65535 {
			continue
		}
		if section != "" && lName == section {
			info.port = int32(lPort)
			return info
		}
		if firstTCPPort == 0 && strings.EqualFold(lProto, "TCP") {
			firstTCPPort = int32(lPort)
		}
	}
	if section == "" {
		info.port = firstTCPPort
	}
	return info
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
	skip := make(map[string]struct{}, len(gatewayKeys))
	for _, key := range gatewayKeys {
		if id := keyIdentity(key); id != "" {
			skip[id] = struct{}{}
		}
	}
	return userAuthorizedKeysWithSkip(box, skip)
}

func userAuthorizedKeysWithSkip(box *devpilotv1alpha1.DevBox, skip map[string]struct{}) []string {
	if box.Spec.Access.SSH == nil {
		return nil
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
