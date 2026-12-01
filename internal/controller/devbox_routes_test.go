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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testGatewayNamespace = "gateways"
	testHTTPGateway      = "web"
	testSSHGateway       = "ssh"
	testHTTPSection      = "http"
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
			{Name: "api", Port: 3000, Protocol: ProtocolHTTP},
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
		Expect(hosts).To(Equal([]string{"api-demo-" + namespace + "." + testAccessDomain}))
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
		Expect(box.Status.Endpoints.SSH).To(Equal(namespace + "-demo@" + testSSHHost))
		Expect(box.Status.Endpoints.Ports).To(HaveKeyWithValue("api",
			"https://api-demo-"+namespace+"."+testAccessDomain+":7443/"))
		Expect(box.Status.Endpoints.Ports).To(HaveKeyWithValue("infer",
			"grpcs://infer-demo-"+namespace+"."+testAccessDomain+":7443/"))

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

	It("withdraws the routes of removed ports and of SSH once it is off", func() {
		box := reconcileBox(newRoutedBox("prune", testClientKey()))

		box.Spec.Access.Ports = box.Spec.Access.Ports[:1]
		box.Spec.Access.SSH.Enabled = new(false)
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

	// An SSHRoute needs at least one key; without one the gateway has nobody
	// to admit, and the condition has to say so rather than the apply failing.
	It("publishes no SSH route without a user key", func() {
		box := reconcileBox(newRoutedBox("keyless"))

		_, err := getRoute(sshRouteGVK, namespace, "keyless")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(box.Status.Endpoints.SSH).To(BeEmpty())
		cond := meta.FindStatusCondition(box.Status.Conditions, ConditionAccessReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(reasonNoAuthorizedKeys))
	})

	// Routes kubeport projected carry the same names, so taking them over must
	// keep every connection string valid and leave no second writer behind.
	It("adopts a route another projector created under the same name", func() {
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
		Expect(metav1.IsControlledBy(route, box)).To(BeTrue())
		hosts, _, _ := unstructured.NestedStringSlice(route.Object, "spec", "hostnames")
		Expect(hosts).To(Equal([]string{"api-adopt-" + namespace + "." + testAccessDomain}))
		parents, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs")
		Expect(parents).To(HaveLen(1))
		Expect(parents[0]).To(HaveKeyWithValue(fieldName, testHTTPGateway))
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

	It("selects named gateway profiles, enforces namespace allowlists, and honors access.http.enabled=false", func() {
		r.Config.AccessHTTPGateway = types.NamespacedName{}
		r.Config.AccessSSHGateway = types.NamespacedName{}
		r.Config.DefaultHTTPGatewayProfile = testProfileInternal
		r.Config.HTTPGatewayProfiles = map[string]HTTPGatewayProfile{
			testProfileInternal: {
				Gateway:    types.NamespacedName{Namespace: testGatewayNamespace, Name: "gw-internal"},
				Section:    AppProtocolHTTP,
				Domain:     "int.example.com",
				Scheme:     AppProtocolHTTP,
				PublicPort: 18443,
			},
			testProfilePublic: {
				Gateway:           types.NamespacedName{Namespace: testGatewayNamespace, Name: "gw-public"},
				Section:           DefaultAccessScheme,
				Domain:            "pub.example.com",
				Scheme:            DefaultAccessScheme,
				PublicPort:        7443,
				AllowedNamespaces: []string{namespace},
			},
			"restricted": {
				Gateway:           types.NamespacedName{Namespace: testGatewayNamespace, Name: "gw-restricted"},
				Domain:            "sec.example.com",
				AllowedNamespaces: []string{"other-ns"},
			},
		}
		r.Config.DefaultSSHGatewayProfile = testProfileMain
		r.Config.SSHGatewayProfiles = map[string]SSHGatewayProfile{
			testProfileMain: {
				Gateway: types.NamespacedName{Namespace: testGatewayNamespace, Name: "ssh-main"},
				Host:    "ssh-main.example.com:2222",
			},
			testProfilePublic: {
				Gateway: types.NamespacedName{Namespace: testGatewayNamespace, Name: "ssh-public"},
				Host:    "ssh-pub.example.com:2222",
			},
		}

		userKey := testClientKey()
		box := newRoutedBox("profiled", userKey)

		By("using the default HTTP and SSH profiles when omitted")
		box = reconcileBox(box)
		Expect(box.Status.Endpoints.Ports["api"]).To(Equal("http://api-profiled-" + namespace + ".int.example.com:18443/"))
		Expect(box.Status.Endpoints.SSH).To(Equal(namespace + "-profiled@ssh-main.example.com:2222"))

		By("switching to the public HTTP and SSH profiles")
		box.Spec.Access.HTTP = &devpilotv1alpha1.HTTPAccess{Profile: testProfilePublic}
		box.Spec.Access.SSH.Profile = testProfilePublic
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		box = reconcileBox(box)
		Expect(box.Status.Endpoints.Ports["api"]).To(Equal("https://api-profiled-" + namespace + ".pub.example.com:7443/"))
		Expect(box.Status.Endpoints.SSH).To(Equal(namespace + "-profiled@ssh-pub.example.com:2222"))

		By("reporting GatewayProfileNotAllowed when namespace is not permitted")
		box.Spec.Access.HTTP = &devpilotv1alpha1.HTTPAccess{Profile: "restricted"}
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		box = reconcileBox(box)
		cond := meta.FindStatusCondition(box.Status.Conditions, ConditionAccessReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(reasonGatewayProfileNotAllowed))
		_, err := getRoute(httpRouteGVK, namespace, "profiled-api")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		By("reporting GatewayProfileNotFound when selecting an unregistered profile")
		box.Spec.Access.HTTP = &devpilotv1alpha1.HTTPAccess{Profile: testMissingName}
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		box = reconcileBox(box)
		cond = meta.FindStatusCondition(box.Status.Conditions, ConditionAccessReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(reasonGatewayProfileNotFound))

		By("withdrawing HTTP routes when access.http.enabled=false")
		box.Spec.Access.HTTP = &devpilotv1alpha1.HTTPAccess{Enabled: new(false)}
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		box = reconcileBox(box)
		Expect(box.Status.Endpoints.Ports).To(BeEmpty())
		Expect(box.Status.Endpoints.SSH).To(Equal(namespace + "-profiled@ssh-pub.example.com:2222"))
	})
})
