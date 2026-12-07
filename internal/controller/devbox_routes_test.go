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
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testGatewayNamespace = "gateways"
	testHTTPGateway      = "web"
	testSSHGateway       = "ssh"
	testTCPGateway       = "tcp"
	testHTTPSection      = "http"
	testTCPSection       = "tcp-listener"
	testSSHHost          = "ssh.example.com:2222"
)

// getRoute reads one route the operator should own.
func getRoute(gvk schema.GroupVersionKind, namespace, name string) (*unstructured.Unstructured, error) {
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(gvk)
	return route, k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, route)
}

// acceptRoute plays the gateway controller, which envtest does not run.
func acceptRoute(route *unstructured.Unstructured, gateway string) {
	now := metav1.Now().UTC().Format(time.RFC3339)
	cond := func(condType string) any {
		return map[string]any{"type": condType, "status": "True", "reason": condType,
			"message": "", "lastTransitionTime": now}
	}
	route.Object["status"] = map[string]any{"parents": []any{map[string]any{
		"controllerName": "example.com/gateway",
		"parentRef":      map[string]any{fieldName: gateway, fieldNamespace: testGatewayNamespace},
		"conditions":     []any{cond("Accepted"), cond("ResolvedRefs")},
	}}}
	ExpectWithOffset(1, k8sClient.Status().Update(ctx, route)).To(Succeed())
}

var _ = Describe("DevBox northbound routes", func() {
	var (
		namespace string
		r         *DevBoxReconciler
	)

	BeforeEach(func() {
		specCounter++
		namespace = fmt.Sprintf("routes-%d-%d", GinkgoRandomSeed(), specCounter)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
		r = newTestReconciler(newTestResolver())
		r.Config.AccessHTTPGateway = types.NamespacedName{Namespace: testGatewayNamespace, Name: testHTTPGateway}
		r.Config.AccessHTTPSection = testHTTPSection
		r.Config.AccessDomain = testAccessDomain
		r.Config.AccessPublicPort = 7443
		r.Config.AccessSSHGateway = types.NamespacedName{Namespace: testGatewayNamespace, Name: testSSHGateway}
		r.Config.AccessSSHHost = testSSHHost
	})

	AfterEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ns))).To(Succeed())
	})

	// newRoutedBox has SSH and one port of each protocol.
	newRoutedBox := func(name string, keys ...string) *devpilotv1alpha1.DevBox {
		box := newSSHDevBox(name, namespace, keys...)
		box.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
			{Name: testPortAPI, Port: 3000, Protocol: ProtocolHTTP},
			{Name: "infer", Port: 50051, Protocol: ProtocolGRPC},
		}
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		return box
	}

	reconcileBox := func(box *devpilotv1alpha1.DevBox) *devpilotv1alpha1.DevBox {
		key := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(r, key)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		out := &devpilotv1alpha1.DevBox{}
		ExpectWithOffset(1, k8sClient.Get(ctx, key, out)).To(Succeed())
		return out
	}

	It("owns one route per port plus an SSHRoute, and publishes their addresses", func() {
		userKey := testClientKey()
		box := reconcileBox(newRoutedBox("demo", userKey))

		By("attaching an HTTPRoute for the HTTP port to the configured listener")
		route, err := getRoute(httpRouteGVK, namespace, "demo-api")
		Expect(err).NotTo(HaveOccurred())
		Expect(route.GetLabels()).To(HaveKeyWithValue(LabelDevBoxName, "demo"))
		Expect(metav1.IsControlledBy(route, box)).To(BeTrue())
		hosts, _, _ := unstructured.NestedStringSlice(route.Object, "spec", "hostnames")
		expectedAPIHost := publishedHost(box, testPortAPI, testAccessDomain)
		expectedInferHost := publishedHost(box, "infer", testAccessDomain)
		Expect(hosts).To(Equal([]string{expectedAPIHost}))
		parents, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs")
		Expect(parents).To(HaveLen(1))
		Expect(parents[0]).To(HaveKeyWithValue("sectionName", testHTTPSection))
		rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
		backends, _, _ := unstructured.NestedSlice(rules[0].(map[string]any), "backendRefs")
		Expect(backends[0]).To(HaveKeyWithValue(fieldName, "demo"))
		Expect(backends[0]).To(HaveKeyWithValue("port", int64(3000)))

		By("attaching a GRPCRoute for the gRPC port")
		_, err = getRoute(grpcRouteGVK, namespace, "demo-infer")
		Expect(err).NotTo(HaveOccurred())

		By("admitting only the user's keys on the SSHRoute")
		sshRoute, err := getRoute(sshRouteGVK, namespace, "demo")
		Expect(err).NotTo(HaveOccurred())
		sshRules, _, _ := unstructured.NestedSlice(sshRoute.Object, "spec", "rules")
		keys, _, _ := unstructured.NestedStringSlice(sshRules[0].(map[string]any), "authorizedKeys")
		Expect(keys).To(Equal([]string{userKey}))

		By("publishing the addresses those routes serve")
		Expect(box.Status.Endpoints).NotTo(BeNil())
		Expect(box.Status.Endpoints.SSH).To(Equal("ssh://" + publishedSSHUsername(box) + "@" + testSSHHost))
		Expect(box.Status.Endpoints.Ports).To(HaveKeyWithValue(testPortAPI,
			"https://"+expectedAPIHost+":7443/"))
		Expect(box.Status.Endpoints.Ports).To(HaveKeyWithValue("infer",
			"grpcs://"+expectedInferHost+":7443/"))

		By("reporting AccessReady False until the gateways accept the routes")
		cond := meta.FindStatusCondition(box.Status.Conditions, ConditionAccessReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(reasonRoutePending))

		for _, ref := range []struct {
			gvk     schema.GroupVersionKind
			name    string
			gateway string
		}{
			{httpRouteGVK, "demo-api", testHTTPGateway},
			{grpcRouteGVK, "demo-infer", testHTTPGateway},
			{sshRouteGVK, "demo", testSSHGateway},
		} {
			accepted, getErr := getRoute(ref.gvk, namespace, ref.name)
			Expect(getErr).NotTo(HaveOccurred())
			acceptRoute(accepted, ref.gateway)
		}
		box = reconcileBox(box)
		cond = meta.FindStatusCondition(box.Status.Conditions, ConditionAccessReady)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(reasonRoutesAccepted))
	})

	It("withdraws the routes of removed ports and of SSH once authorizedKeys are cleared", func() {
		box := reconcileBox(newRoutedBox("prune", testClientKey()))

		box.Spec.Access.Ports = box.Spec.Access.Ports[:1]
		box.Spec.Access.SSH = nil
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		box = reconcileBox(box)

		_, err := getRoute(httpRouteGVK, namespace, "prune-api")
		Expect(err).NotTo(HaveOccurred())
		_, err = getRoute(grpcRouteGVK, namespace, "prune-infer")
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the gRPC route outlived its port")
		_, err = getRoute(sshRouteGVK, namespace, "prune")
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the SSHRoute outlived SSH")
		Expect(box.Status.Endpoints.SSH).To(BeEmpty())
		Expect(box.Status.Endpoints.Ports).To(HaveLen(1))
	})

	// When authorizedKeys only contains gateway keys (no user keys), the gateway
	// has nobody to admit and AccessReady reports NoAuthorizedKeys.
	It("publishes no SSH route when only gateway keys are present", func() {
		gatewayKey := testClientKey()
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "sshgw-only-keys"},
			Data:       map[string]string{GatewayTrustedKeysKey: gatewayKey + "\n"},
		})).To(Succeed())
		r.Config.SSHGatewayTrustedKeys = types.NamespacedName{Namespace: namespace, Name: "sshgw-only-keys"}

		box := reconcileBox(newRoutedBox("keyless", gatewayKey))

		_, err := getRoute(sshRouteGVK, namespace, "keyless")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(box.Status.Endpoints.SSH).To(BeEmpty())
		cond := meta.FindStatusCondition(box.Status.Conditions, ConditionAccessReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(reasonNoAuthorizedKeys))
	})

	// A foreign route occupying a DevBox's deterministic route name must never
	// be overwritten or adopted (C3 ownership guard); the DevBox surfaces
	// ResourceConflict and omits the conflicting endpoint.
	It("refuses to overwrite a foreign route occupying a DevBox route name", func() {
		box := newRoutedBox("adopt", testClientKey())
		stale := &unstructured.Unstructured{}
		stale.SetGroupVersionKind(httpRouteGVK)
		stale.SetNamespace(namespace)
		stale.SetName("adopt-api")
		stale.Object["spec"] = map[string]any{
			"parentRefs": []any{map[string]any{fieldName: "legacy", fieldNamespace: testGatewayNamespace}},
			"hostnames":  []any{"legacy.example.com"},
			"rules":      []any{map[string]any{"backendRefs": []any{map[string]any{fieldName: "adopt", "port": int64(3000)}}}},
		}
		Expect(k8sClient.Create(ctx, stale, client.FieldOwner("kubeport"))).To(Succeed())

		box = reconcileBox(box)
		route, err := getRoute(httpRouteGVK, namespace, "adopt-api")
		Expect(err).NotTo(HaveOccurred())
		Expect(metav1.IsControlledBy(route, box)).To(BeFalse())
		hosts, _, _ := unstructured.NestedStringSlice(route.Object, "spec", "hostnames")
		Expect(hosts).To(Equal([]string{"legacy.example.com"}))
		if box.Status.Endpoints != nil {
			Expect(box.Status.Endpoints.Ports).NotTo(HaveKey(testPortAPI))
		}
		cond := meta.FindStatusCondition(box.Status.Conditions, ConditionAccessReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(reasonResourceConflict))
	})

	// The gateway's key lets it log in to the backend: it goes into the
	// devbox's authorized_keys file and nowhere near the user's spec or the
	// client side of the route.
	It("renders the gateway's keys into authorized_keys only", func() {
		gatewayKey := testClientKey()
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "sshgw-keys"},
			Data:       map[string]string{GatewayTrustedKeysKey: "# sshgw\n" + gatewayKey + "\n"},
		})).To(Succeed())
		r.Config.SSHGatewayTrustedKeys = types.NamespacedName{Namespace: namespace, Name: "sshgw-keys"}

		userKey := testClientKey()
		box := newRoutedBox("trust", userKey)
		_, err := reconcileOnce(r, client.ObjectKeyFromObject(box))
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		box = reconcileBox(box)

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "trust" + SSHSecretSuffix},
			secret)).To(Succeed())
		Expect(strings.Split(strings.TrimSpace(string(secret.Data[SSHAuthorizedKeyID])), "\n")).
			To(Equal([]string{userKey, gatewayKey}))
		Expect(box.Spec.Access.SSH.AuthorizedKeys).To(Equal([]string{userKey}))

		sshRoute, err := getRoute(sshRouteGVK, namespace, "trust")
		Expect(err).NotTo(HaveOccurred())
		sshRules, _, _ := unstructured.NestedSlice(sshRoute.Object, "spec", "rules")
		keys, _, _ := unstructured.NestedStringSlice(sshRules[0].(map[string]any), "authorizedKeys")
		Expect(keys).To(Equal([]string{userKey}))
	})

	// Without a gateway the operator must leave routing, and the endpoints a
	// northbound layer may be writing, entirely alone.
	It("touches neither routes nor endpoints when no gateway is configured", func() {
		r.Config.AccessHTTPGateway = types.NamespacedName{}
		r.Config.AccessSSHGateway = types.NamespacedName{}
		box := newRoutedBox("external", testClientKey())
		box.Status.Endpoints = &devpilotv1alpha1.DevBoxEndpoints{SSH: "someone@else"}
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		box = reconcileBox(box)
		_, err := getRoute(httpRouteGVK, namespace, "external-api")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(box.Status.Endpoints).NotTo(BeNil())
		Expect(box.Status.Endpoints.SSH).To(Equal("someone@else"))
		Expect(meta.FindStatusCondition(box.Status.Conditions, ConditionAccessReady)).To(BeNil())
	})

	It("projects port visibility and auto-wake annotations onto routes and skips TCP ports in HTTP routing", func() {
		const visWakeBox = "vis-wake"
		box := newSSHDevBox(visWakeBox, namespace, testClientKey())
		box.Spec.Access.AutoWake = true
		box.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
			{Name: "priv", Port: 3000, Protocol: ProtocolHTTP},
			{Name: "pub", Port: 50051, Protocol: ProtocolGRPC, Visibility: devpilotv1alpha1.PortVisibilityPublic},
			{Name: "raw", Port: 5432, Protocol: ProtocolTCP, Visibility: devpilotv1alpha1.PortVisibilityPublic},
		}
		Expect(k8sClient.Create(ctx, box)).To(Succeed())

		box = reconcileBox(box)

		httpRoute, err := getRoute(httpRouteGVK, namespace, visWakeBox+"-priv")
		Expect(err).NotTo(HaveOccurred())
		Expect(httpRoute.GetAnnotations()).To(HaveKeyWithValue(AnnotationVisibility, visibilityPrivate))
		Expect(httpRoute.GetAnnotations()).To(HaveKeyWithValue(AnnotationAutoWake, annotationValueTrue))

		grpcRoute, err := getRoute(grpcRouteGVK, namespace, visWakeBox+"-pub")
		Expect(err).NotTo(HaveOccurred())
		Expect(grpcRoute.GetAnnotations()).To(HaveKeyWithValue(AnnotationVisibility, visibilityPublic))
		Expect(grpcRoute.GetAnnotations()).To(HaveKeyWithValue(AnnotationAutoWake, annotationValueTrue))

		sshRoute, err := getRoute(sshRouteGVK, namespace, visWakeBox)
		Expect(err).NotTo(HaveOccurred())
		Expect(sshRoute.GetAnnotations()).To(HaveKeyWithValue(AnnotationAutoWake, annotationValueTrue))

		// TCP port must not produce an HTTPRoute.
		_, err = getRoute(httpRouteGVK, namespace, visWakeBox+"-raw")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		// Toggling AutoWake off removes devbox.scclabs.dev/auto-wake via SSA.
		box.Spec.Access.AutoWake = false
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_ = reconcileBox(box)

		httpRoute, err = getRoute(httpRouteGVK, namespace, visWakeBox+"-priv")
		Expect(err).NotTo(HaveOccurred())
		Expect(httpRoute.GetAnnotations()).To(HaveKeyWithValue(AnnotationVisibility, visibilityPrivate))
		Expect(httpRoute.GetAnnotations()).NotTo(HaveKey(AnnotationAutoWake))

		sshRoute, err = getRoute(sshRouteGVK, namespace, visWakeBox)
		Expect(err).NotTo(HaveOccurred())
		Expect(sshRoute.GetAnnotations()).NotTo(HaveKey(AnnotationAutoWake))
	})
})

func newTCPRouteTestHarness(t *testing.T, includeTCPRoute bool) (*DevBoxReconciler, client.Client, *meta.DefaultRESTMapper) {
	t.Helper()

	s := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	gvs := []schema.GroupVersion{httpRouteGVK.GroupVersion(), sshRouteGVK.GroupVersion()}
	if includeTCPRoute {
		gvs = append(gvs, tcpRouteGVK.GroupVersion())
	}
	mapper := meta.NewDefaultRESTMapper(gvs)
	mapper.Add(httpRouteGVK, meta.RESTScopeNamespace)
	mapper.Add(grpcRouteGVK, meta.RESTScopeNamespace)
	mapper.Add(sshRouteGVK, meta.RESTScopeNamespace)
	if includeTCPRoute {
		mapper.Add(tcpRouteGVK, meta.RESTScopeNamespace)
	}

	fc := fake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).Build()
	rec := &DevBoxReconciler{
		Client: fc,
		Scheme: s,
		Config: Config{
			AccessHTTPGateway:   types.NamespacedName{Namespace: testGatewayNamespace, Name: testHTTPGateway},
			AccessTCPGateway:    types.NamespacedName{Namespace: testGatewayNamespace, Name: testTCPGateway},
			AccessTCPSection:    testTCPSection,
			AccessDomain:        testAccessDomain,
			AccessPublicPort:    8443,
			AccessTCPPublicPort: 9443,
		},
	}
	return rec, fc, mapper
}

func TestTCPRouteReconciliationAndPruning(t *testing.T) {
	t.Parallel()

	const (
		tcpPortRedis = "redis"
		tcpBoxName   = "tcp-demo"
	)

	rec, fc, mapper := newTCPRouteTestHarness(t, true)
	if !slices.Contains(rec.ownedRouteKinds(mapper), tcpRouteGVK) {
		t.Fatalf("ownedRouteKinds() missing %v", tcpRouteGVK)
	}

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tcpBoxName,
			Namespace: "team-tcp",
			UID:       types.UID("uid-tcp-1"),
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Access: devpilotv1alpha1.DevBoxAccess{
				AutoWake: true,
				Ports: []devpilotv1alpha1.DevBoxPort{
					{Name: "pg", Port: 5432, Protocol: ProtocolTCP, Visibility: devpilotv1alpha1.PortVisibilityPublic},
					{Name: tcpPortRedis, Port: 6379, Protocol: ProtocolTCP},
				},
			},
		},
	}

	if err := rec.reconcileRoutes(t.Context(), box); err != nil {
		t.Fatalf("reconcileRoutes() error = %v", err)
	}

	pgRoute := &unstructured.Unstructured{}
	pgRoute.SetGroupVersionKind(tcpRouteGVK)
	if err := fc.Get(t.Context(), types.NamespacedName{Namespace: box.Namespace, Name: tcpBoxName + "-pg"}, pgRoute); err != nil {
		t.Fatalf("get TCPRoute pg: %v", err)
	}
	if got := pgRoute.GetAnnotations()[AnnotationVisibility]; got != visibilityPublic {
		t.Fatalf("TCPRoute pg visibility = %q, want %q", got, visibilityPublic)
	}
	if got := pgRoute.GetAnnotations()[AnnotationAutoWake]; got != annotationValueTrue {
		t.Fatalf("TCPRoute pg auto-wake = %q, want %q", got, annotationValueTrue)
	}
	parents, _, _ := unstructured.NestedSlice(pgRoute.Object, fieldSpec, fieldParentRefs)
	if len(parents) != 1 {
		t.Fatalf("TCPRoute parentRefs = %v, want 1 entry", parents)
	}
	parentMap := parents[0].(map[string]any)
	if parentMap[fieldName] != testTCPGateway || parentMap["sectionName"] != testTCPSection {
		t.Fatalf("TCPRoute parentRef = %v, want name=%s sectionName=%s", parentMap, testTCPGateway, testTCPSection)
	}
	rules, _, _ := unstructured.NestedSlice(pgRoute.Object, fieldSpec, fieldRules)
	backends, _, _ := unstructured.NestedSlice(rules[0].(map[string]any), fieldBackendRefs)
	if len(backends) != 1 || backends[0].(map[string]any)[fieldPort] != int64(5432) {
		t.Fatalf("TCPRoute backendRefs = %v, want port 5432", backends)
	}

	redisRoute := &unstructured.Unstructured{}
	redisRoute.SetGroupVersionKind(tcpRouteGVK)
	if err := fc.Get(t.Context(), types.NamespacedName{Namespace: box.Namespace, Name: tcpBoxName + "-" + tcpPortRedis}, redisRoute); err != nil {
		t.Fatalf("get TCPRoute redis: %v", err)
	}
	if got := redisRoute.GetAnnotations()[AnnotationVisibility]; got != visibilityPrivate {
		t.Fatalf("TCPRoute redis visibility = %q, want default %q", got, visibilityPrivate)
	}

	expectedPGHost := publishedHost(box, "pg", testAccessDomain)
	expectedRedisHost := publishedHost(box, tcpPortRedis, testAccessDomain)
	if box.Status.Endpoints == nil ||
		box.Status.Endpoints.Ports["pg"] != tcpEndpointPrefix+expectedPGHost+":9443" ||
		box.Status.Endpoints.Ports[tcpPortRedis] != tcpEndpointPrefix+expectedRedisHost+":9443" {
		t.Fatalf("unexpected TCP endpoints: %+v", box.Status.Endpoints)
	}

	// Without AccessTCPPublicPort (even while HTTP AccessPublicPort stays set),
	// publish tcp://<host> without inheriting the HTTP port and prune removed port.
	rec.Config.AccessTCPPublicPort = 0
	box.Spec.Access.Ports = box.Spec.Access.Ports[:1]
	if err := rec.reconcileRoutes(t.Context(), box); err != nil {
		t.Fatalf("reconcileRoutes(prune) error = %v", err)
	}
	if box.Status.Endpoints == nil || box.Status.Endpoints.Ports["pg"] != tcpEndpointPrefix+expectedPGHost {
		t.Fatalf("expected portless tcp endpoint, got %+v", box.Status.Endpoints)
	}
	if _, stillHas := box.Status.Endpoints.Ports[tcpPortRedis]; stillHas {
		t.Fatalf("removed redis port still in endpoints: %+v", box.Status.Endpoints)
	}
	staleRedis := &unstructured.Unstructured{}
	staleRedis.SetGroupVersionKind(tcpRouteGVK)
	if err := fc.Get(t.Context(), types.NamespacedName{Namespace: box.Namespace, Name: tcpBoxName + "-" + tcpPortRedis}, staleRedis); !apierrors.IsNotFound(err) {
		t.Fatalf("expected stale TCPRoute to be pruned, got %v", err)
	}
}

func TestTCPRouteMissingCRDReportsUnavailable(t *testing.T) {
	t.Parallel()

	rec, _, mapper := newTCPRouteTestHarness(t, false)
	if slices.Contains(rec.ownedRouteKinds(mapper), tcpRouteGVK) {
		t.Fatal("ownedRouteKinds should omit TCPRoute when CRD is absent")
	}

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "tcp-missing", Namespace: "team-tcp", UID: types.UID("uid-tcp-2")},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Access: devpilotv1alpha1.DevBoxAccess{
				Ports: []devpilotv1alpha1.DevBoxPort{{Name: "pg", Port: 5432, Protocol: ProtocolTCP}},
			},
		},
	}
	if err := rec.reconcileRoutes(t.Context(), box); err != nil {
		t.Fatalf("reconcileRoutes(missing TCPRoute CRD) error = %v", err)
	}
	cond := meta.FindStatusCondition(box.Status.Conditions, ConditionAccessReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonRouteAPIMissing {
		t.Fatalf("AccessReady condition = %+v, want False/%s", cond, reasonRouteAPIMissing)
	}
}
