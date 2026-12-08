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
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/crypto/ssh"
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
	"sigs.k8s.io/controller-runtime/pkg/event"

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
	var section string
	if specParents, ok, _ := unstructured.NestedSlice(route.Object, fieldSpec, fieldParentRefs); ok && len(specParents) > 0 {
		if first, ok := specParents[0].(map[string]any); ok {
			section, _ = first["sectionName"].(string)
		}
	}
	setRouteParentStatus(route, "example.com/gateway", gateway, testGatewayNamespace, section, "")
}

func setRouteParentStatus(route *unstructured.Unstructured, controllerName, gateway, gwNamespace, section, endpoint string) {
	now := metav1.Now().UTC().Format(time.RFC3339)
	cond := func(condType string) any {
		return map[string]any{"type": condType, "status": "True", "reason": condType,
			"message": "", "lastTransitionTime": now}
	}
	parentRef := map[string]any{fieldName: gateway, fieldNamespace: gwNamespace}
	if section != "" {
		parentRef["sectionName"] = section
	}
	parentStatus := map[string]any{
		"controllerName": controllerName,
		"parentRef":      parentRef,
		"conditions":     []any{cond("Accepted"), cond("ResolvedRefs")},
	}
	if endpoint != "" {
		parentStatus["endpoint"] = endpoint
	}
	route.Object["status"] = map[string]any{overhaulFieldParents: []any{parentStatus}}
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

	It("pins inline hostKey, binds sectionName, publishes status.parents endpoint, and auto-discovers sshgw-identity across rotation", func() {
		gwNS := namespace + "-gw"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: gwNS},
		})).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: gwNS},
			}))).To(Succeed())
		})

		k1 := testClientKey()
		k2 := testClientKey()
		identity := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: gwNS, Name: SSHGatewayIdentitySecretName},
			Data: map[string][]byte{
				GatewayIdentityAuthorizedKeysKey: []byte(k1 + "\n"),
				GatewayIdentityPublicKeyKey:      []byte(k1 + "\n"),
				"ssh-privatekey":                 []byte("-----BEGIN OPENSSH PRIVATE KEY-----\ndummy\n-----END OPENSSH PRIVATE KEY-----\n"),
			},
		}
		Expect(k8sClient.Create(ctx, identity)).To(Succeed())

		r.Config.AccessHTTPGateway = types.NamespacedName{}
		r.Config.AccessSSHGateway = types.NamespacedName{Namespace: gwNS, Name: testProfileMain}
		r.Config.AccessSSHSection = AppProtocolSSH
		r.Config.SSHGatewayTrustedKeys = types.NamespacedName{}
		r.Config.SSHGatewayTrustedKeysKind = ""
		r.Config.AccessSSHHost = ""

		userKey := testClientKey()
		box := newSSHDevBox("sshgw-box", namespace, userKey)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		_, err := reconcileOnce(r, client.ObjectKeyFromObject(box))
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		box = reconcileBox(box)

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		box = reconcileBox(box)
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))

		secret := &corev1.Secret{}
		secretKey := types.NamespacedName{Namespace: namespace, Name: box.Name + SSHSecretSuffix}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(strings.Split(strings.TrimSpace(string(secret.Data[SSHAuthorizedKeyID])), "\n")).
			To(Equal([]string{userKey, k1}))

		expectedHostPub, err := extractHostPublicKey(secret)
		Expect(err).NotTo(HaveOccurred())
		Expect(expectedHostPub).To(Equal(keyIdentity(string(secret.Data[SSHHostKeyPubKey]))))

		sshRoute, err := getRoute(sshRouteGVK, namespace, box.Name)
		Expect(err).NotTo(HaveOccurred())
		parents, _, _ := unstructured.NestedSlice(sshRoute.Object, fieldSpec, fieldParentRefs)
		Expect(parents).To(HaveLen(1))
		Expect(parents[0]).To(HaveKeyWithValue(fieldName, testProfileMain))
		Expect(parents[0]).To(HaveKeyWithValue(fieldNamespace, gwNS))
		Expect(parents[0]).To(HaveKeyWithValue("sectionName", AppProtocolSSH))

		rules, _, _ := unstructured.NestedSlice(sshRoute.Object, fieldSpec, fieldRules)
		Expect(rules).To(HaveLen(1))
		routeKeys, _, _ := unstructured.NestedStringSlice(rules[0].(map[string]any), "authorizedKeys")
		Expect(routeKeys).To(Equal([]string{userKey}))
		backends, _, _ := unstructured.NestedSlice(rules[0].(map[string]any), fieldBackendRefs)
		Expect(backends).To(HaveLen(1))
		Expect(backends[0]).To(HaveKeyWithValue("hostKey", expectedHostPub))

		// Parent status with mismatched sectionName keeps AccessReady pending.
		setRouteParentStatus(sshRoute, "sshgw.scclabs.dev/ssh-gateway", testProfileMain, gwNS, "other", "ssh://wrong-section@ssh.example.net:2222")
		box = reconcileBox(box)
		Expect(meta.FindStatusCondition(box.Status.Conditions, ConditionAccessReady).Reason).To(Equal(reasonRoutePending))

		// Matching sectionName publishes status.parents[].endpoint verbatim when AccessSSHHost is empty.
		sshRoute, err = getRoute(sshRouteGVK, namespace, box.Name)
		Expect(err).NotTo(HaveOccurred())
		const routeEndpoint = "ssh://custom-gw-user@ssh.dev1.example:2222"
		setRouteParentStatus(sshRoute, "sshgw.scclabs.dev/ssh-gateway", testProfileMain, gwNS, AppProtocolSSH, routeEndpoint)
		box = reconcileBox(box)
		Expect(meta.FindStatusCondition(box.Status.Conditions, ConditionAccessReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(box.Status.Endpoints).NotTo(BeNil())
		Expect(box.Status.Endpoints.SSH).To(Equal(routeEndpoint))

		// Explicit AccessSSHHost overrides SSHRoute status.parents[].endpoint.
		r.Config.AccessSSHHost = "override.example.com:2222"
		box = reconcileBox(box)
		Expect(box.Status.Endpoints.SSH).To(Equal("ssh://" + publishedSSHUsername(box) + "@override.example.com:2222"))
		r.Config.AccessSSHHost = ""

		// 3-phase rotation via sshGatewayKeysWatcher updates <box>-hostkey without recreating the Pod.
		initialPodUID := pod.UID
		initialSpecHash := pod.Annotations[AnnotationSpecHash]

		eventsCh := make(chan event.GenericEvent, 16)
		watcher := &sshGatewayKeysWatcher{
			reconciler: r,
			client:     k8sClient,
			events:     eventsCh,
		}
		Expect(watcher.pollOnce(ctx, true)).To(Succeed())
		Expect(eventsCh).To(BeEmpty())

		pollAndFindBox := func(wantNS, wantName string) bool {
			errCh := make(chan error, 1)
			go func() {
				errCh <- watcher.pollOnce(ctx, false)
			}()
			found := false
			var pollErr error
			for errCh != nil {
				select {
				case ev := <-eventsCh:
					if ev.Object != nil && ev.Object.GetNamespace() == wantNS && ev.Object.GetName() == wantName {
						found = true
					}
				case err := <-errCh:
					pollErr = err
					errCh = nil
				}
			}
			for {
				select {
				case ev := <-eventsCh:
					if ev.Object != nil && ev.Object.GetNamespace() == wantNS && ev.Object.GetName() == wantName {
						found = true
					}
				default:
					ExpectWithOffset(1, pollErr).NotTo(HaveOccurred())
					return found
				}
			}
		}

		// Phase 1: dual-key [K1, K2]
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(identity), identity)).To(Succeed())
		identity.Data[GatewayIdentityAuthorizedKeysKey] = []byte(k1 + "\n" + k2 + "\n")
		Expect(k8sClient.Update(ctx, identity)).To(Succeed())
		Expect(pollAndFindBox(namespace, box.Name)).To(BeTrue())
		box = reconcileBox(box)
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(strings.Split(strings.TrimSpace(string(secret.Data[SSHAuthorizedKeyID])), "\n")).
			To(Equal([]string{userKey, k1, k2}))

		// Phase 3: final single-key [K2]
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(identity), identity)).To(Succeed())
		identity.Data[GatewayIdentityAuthorizedKeysKey] = []byte(k2 + "\n")
		identity.Data[GatewayIdentityPublicKeyKey] = []byte(k2 + "\n")
		Expect(k8sClient.Update(ctx, identity)).To(Succeed())
		Expect(pollAndFindBox(namespace, box.Name)).To(BeTrue())
		_ = reconcileBox(box)
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(strings.Split(strings.TrimSpace(string(secret.Data[SSHAuthorizedKeyID])), "\n")).
			To(Equal([]string{userKey, k2}))

		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		Expect(pod.UID).To(Equal(initialPodUID))
		Expect(pod.Annotations[AnnotationSpecHash]).To(Equal(initialSpecHash))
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

func genEd25519AuthorizedKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
}

func TestSSHGatewayTrustedKeysSources(t *testing.T) {
	t.Parallel()

	s := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	kAutoAgg := genEd25519AuthorizedKey(t)
	kAutoPub := genEd25519AuthorizedKey(t)
	kExplicitSec := genEd25519AuthorizedKey(t)
	kExplicitCM := genEd25519AuthorizedKey(t)
	kLegacySec := genEd25519AuthorizedKey(t)

	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "gw-auto", Name: SSHGatewayIdentitySecretName},
			Data: map[string][]byte{
				GatewayIdentityAuthorizedKeysKey: []byte(kAutoAgg + "\n"),
				GatewayIdentityPublicKeyKey:      []byte(kAutoPub + "\n"),
				"ssh-privatekey":                 []byte("private-material-must-never-be-read"),
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "gw-pubonly", Name: SSHGatewayIdentitySecretName},
			Data: map[string][]byte{
				GatewayIdentityPublicKeyKey: []byte(kAutoPub + "\n"),
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "custom", Name: "sec-keys"},
			Data: map[string][]byte{
				GatewayIdentityAuthorizedKeysKey: []byte(kExplicitSec + "\n"),
			},
		},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "custom", Name: "cm-keys"},
			Data: map[string]string{
				GatewayTrustedKeysKey: kExplicitCM + "\n",
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "legacy", Name: "fallback-sec"},
			Data: map[string][]byte{
				GatewayTrustedKeysKey: []byte(kLegacySec + "\n"),
			},
		},
	).Build()

	t.Run("auto-discovers sshgw-identity authorized-publickeys", func(t *testing.T) {
		rec := &DevBoxReconciler{
			Client: fc,
			Scheme: s,
			Config: Config{
				AccessSSHGateway: types.NamespacedName{Namespace: "gw-auto", Name: testProfileMain},
			},
		}
		got, err := rec.gatewayTrustedKeys(t.Context())
		if err != nil {
			t.Fatalf("gatewayTrustedKeys() error = %v", err)
		}
		if !slices.Equal(got, []string{kAutoAgg}) {
			t.Fatalf("gatewayTrustedKeys() = %v, want [%s]", got, kAutoAgg)
		}
	})

	t.Run("auto-discovers ssh-publickey fallback when authorized-publickeys is absent", func(t *testing.T) {
		rec := &DevBoxReconciler{
			Client: fc,
			Scheme: s,
			Config: Config{
				AccessSSHGateway: types.NamespacedName{Namespace: "gw-pubonly", Name: testProfileMain},
			},
		}
		got, err := rec.gatewayTrustedKeys(t.Context())
		if err != nil {
			t.Fatalf("gatewayTrustedKeys() error = %v", err)
		}
		if !slices.Equal(got, []string{kAutoPub}) {
			t.Fatalf("gatewayTrustedKeys() = %v, want [%s]", got, kAutoPub)
		}
	})

	t.Run("auto-discovery caches negative empty snapshot on missing identity", func(t *testing.T) {
		rec := &DevBoxReconciler{
			Client: fc,
			Scheme: s,
			Config: Config{
				AccessSSHGateway: types.NamespacedName{Namespace: "gw-missing", Name: testProfileMain},
			},
		}
		got, err := rec.gatewayTrustedKeys(t.Context())
		if err != nil {
			t.Fatalf("gatewayTrustedKeys(missing auto) error = %v, want nil", err)
		}
		if len(got) != 0 {
			t.Fatalf("gatewayTrustedKeys(missing auto) = %v, want empty", got)
		}
	})

	t.Run("explicit secret configmap and legacy fallback", func(t *testing.T) {
		for _, tc := range []struct {
			raw  string
			want string
		}{
			{raw: "secret/custom/sec-keys", want: kExplicitSec},
			{raw: "configmap/custom/cm-keys", want: kExplicitCM},
			{raw: "legacy/fallback-sec", want: kLegacySec},
		} {
			kind, ref, err := ParseTrustedKeysRef(tc.raw)
			if err != nil {
				t.Fatalf("ParseTrustedKeysRef(%q) error = %v", tc.raw, err)
			}
			rec := &DevBoxReconciler{
				Client: fc,
				Scheme: s,
				Config: Config{
					SSHGatewayTrustedKeysKind: kind,
					SSHGatewayTrustedKeys:     ref,
				},
			}
			got, err := rec.gatewayTrustedKeys(t.Context())
			if err != nil {
				t.Fatalf("%s: gatewayTrustedKeys() error = %v", tc.raw, err)
			}
			if !slices.Equal(got, []string{tc.want}) {
				t.Fatalf("%s: gatewayTrustedKeys() = %v, want [%s]", tc.raw, got, tc.want)
			}
		}
	})
}

func TestSSHGatewayIdentityRotationWatcherWithTemplate(t *testing.T) {
	t.Parallel()

	const (
		directBoxName = "direct-ssh"
		tplBoxName    = "tpl-ssh"
	)

	s := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	k1 := genEd25519AuthorizedKey(t)
	k2 := genEd25519AuthorizedKey(t)
	userDirect := genEd25519AuthorizedKey(t)
	userTpl := genEd25519AuthorizedKey(t)

	identity := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "sshgw-system", Name: SSHGatewayIdentitySecretName},
		Data: map[string][]byte{
			GatewayIdentityAuthorizedKeysKey: []byte(k1 + "\n"),
			GatewayIdentityPublicKeyKey:      []byte(k1 + "\n"),
		},
	}
	tpl := &devpilotv1alpha1.DevBoxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "ssh-base"},
		Spec: devpilotv1alpha1.DevBoxTemplateSpec{
			Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
				Access: &devpilotv1alpha1.DevBoxAccess{
					SSH: &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{userTpl}},
				},
			},
		},
	}
	directBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: directBoxName, Namespace: testNamespaceTeamA, UID: types.UID("uid-direct")},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:  testUbuntuImage,
			Access: devpilotv1alpha1.DevBoxAccess{SSH: &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{userDirect}}},
		},
	}
	tplBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: tplBoxName, Namespace: testNamespaceTeamA, UID: types.UID("uid-tpl")},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:       testUbuntuImage,
			TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: tpl.Name},
		},
	}
	noSSHBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "no-ssh", Namespace: testNamespaceTeamA, UID: types.UID("uid-nossh")},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
	}

	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(identity, tpl, directBox, tplBox, noSSHBox).Build()
	rec := &DevBoxReconciler{
		Client: fc,
		Scheme: s,
		Config: Config{
			AccessSSHGateway: types.NamespacedName{Namespace: "sshgw-system", Name: testProfileMain},
			AccessSSHSection: AppProtocolSSH,
		},
	}
	eventsCh := make(chan event.GenericEvent, 16)
	w := &sshGatewayKeysWatcher{
		reconciler: rec,
		client:     fc,
		events:     eventsCh,
	}

	drainNames := func() []string {
		var names []string
		for {
			select {
			case ev := <-eventsCh:
				names = append(names, ev.Object.GetName())
			default:
				slices.Sort(names)
				return names
			}
		}
	}

	reconcileSecrets := func(wantDirect, wantTpl []string) {
		t.Helper()
		for _, tc := range []struct {
			raw  *devpilotv1alpha1.DevBox
			want []string
		}{
			{raw: directBox, want: wantDirect},
			{raw: tplBox, want: wantTpl},
		} {
			eff, err := ResolveEffectiveDevBox(t.Context(), fc, tc.raw)
			if err != nil {
				t.Fatalf("ResolveEffectiveDevBox(%s): %v", tc.raw.Name, err)
			}
			sec, hostPub, err := rec.ensureSSHSecretAndHostKey(t.Context(), eff, nil)
			if err != nil {
				t.Fatalf("ensureSSHSecretAndHostKey(%s): %v", tc.raw.Name, err)
			}
			if sec == nil || hostPub == "" {
				t.Fatalf("ensureSSHSecretAndHostKey(%s) returned empty secret or hostPub", tc.raw.Name)
			}
			gotLines := strings.Split(strings.TrimSpace(string(sec.Data[SSHAuthorizedKeyID])), "\n")
			if !slices.Equal(gotLines, tc.want) {
				t.Fatalf("%s authorized_keys = %v, want %v", tc.raw.Name, gotLines, tc.want)
			}
		}
	}

	// Seed phase: [K1]
	if err := w.pollOnce(context.Background(), true); err != nil {
		t.Fatalf("seed pollOnce() error = %v", err)
	}
	if got := drainNames(); len(got) != 0 {
		t.Fatalf("seed pollOnce enqueued unexpected boxes: %v", got)
	}
	reconcileSecrets([]string{userDirect, k1}, []string{userTpl, k1})

	// Phase 1: dual-key [K1, K2]
	if err := fc.Get(t.Context(), client.ObjectKeyFromObject(identity), identity); err != nil {
		t.Fatalf("get identity: %v", err)
	}
	identity.Data[GatewayIdentityAuthorizedKeysKey] = []byte(k1 + "\n" + k2 + "\n")
	if err := fc.Update(t.Context(), identity); err != nil {
		t.Fatalf("update identity phase 1: %v", err)
	}
	if err := w.pollOnce(context.Background(), false); err != nil {
		t.Fatalf("phase 1 pollOnce() error = %v", err)
	}
	if got := drainNames(); !slices.Equal(got, []string{directBoxName, tplBoxName}) {
		t.Fatalf("phase 1 enqueued = %v, want [%s %s]", got, directBoxName, tplBoxName)
	}
	reconcileSecrets([]string{userDirect, k1, k2}, []string{userTpl, k1, k2})

	// Phase 2: switch active publickey to K2 while authorized-publickeys keeps [K1, K2] -> no change
	if err := fc.Get(t.Context(), client.ObjectKeyFromObject(identity), identity); err != nil {
		t.Fatalf("get identity: %v", err)
	}
	identity.Data[GatewayIdentityPublicKeyKey] = []byte(k2 + "\n")
	if err := fc.Update(t.Context(), identity); err != nil {
		t.Fatalf("update identity phase 2: %v", err)
	}
	if err := w.pollOnce(context.Background(), false); err != nil {
		t.Fatalf("phase 2 pollOnce() error = %v", err)
	}
	if got := drainNames(); len(got) != 0 {
		t.Fatalf("phase 2 enqueued unexpected boxes: %v", got)
	}

	// Phase 3: final single-key [K2]
	if err := fc.Get(t.Context(), client.ObjectKeyFromObject(identity), identity); err != nil {
		t.Fatalf("get identity: %v", err)
	}
	identity.Data[GatewayIdentityAuthorizedKeysKey] = []byte(k2 + "\n")
	if err := fc.Update(t.Context(), identity); err != nil {
		t.Fatalf("update identity phase 3: %v", err)
	}
	if err := w.pollOnce(context.Background(), false); err != nil {
		t.Fatalf("phase 3 pollOnce() error = %v", err)
	}
	if got := drainNames(); !slices.Equal(got, []string{directBoxName, tplBoxName}) {
		t.Fatalf("phase 3 enqueued = %v, want [%s %s]", got, directBoxName, tplBoxName)
	}
	reconcileSecrets([]string{userDirect, k2}, []string{userTpl, k2})
}
