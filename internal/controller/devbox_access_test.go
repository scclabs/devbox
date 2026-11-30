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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// testPortAPI and testPortInference are the two application ports the specs
	// publish.
	testPortAPI       = "api"
	testPortInference = "inference"
)

var _ = Describe("DevBox access hosting", func() {
	var (
		namespace string
		r         *DevBoxReconciler
	)

	BeforeEach(func() {
		specCounter++
		namespace = fmt.Sprintf("access-%d-%d", GinkgoRandomSeed(), specCounter)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
		r = newTestReconciler(newTestResolver())
	})

	AfterEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ns))).To(Succeed())
	})

	// createBound creates a devbox and runs the reconciler far enough that the
	// claim is bound and the pod is built.
	createBound := func(box *devpilotv1alpha1.DevBox) types.NamespacedName {
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: box.Namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		return key
	}

	// One Service fronts every access path, so every northbound route (SSH,
	// HTTP or gRPC) resolves the same name and the ports never drift apart.
	It("carries SSH and the extra ports on one Service", func() {
		box := newSSHDevBox("access-ports", namespace, testClientKey())
		box.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
			{Name: testPortAPI, Port: 3000, Protocol: ProtocolHTTP},
			{Name: testPortInference, Port: 50051, Protocol: ProtocolGRPC},
		}
		key := createBound(box)

		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name}, svc)).To(Succeed())
		Expect(svc.Labels).To(HaveKeyWithValue(LabelManagedBy, ValueManagedBy))
		Expect(svc.Spec.Selector).To(Equal(map[string]string{LabelDevBoxName: box.Name}))

		By("advertising the wire protocol of every port")
		names := make([]string, 0, len(svc.Spec.Ports))
		appProtocols := map[string]string{}
		for _, port := range svc.Spec.Ports {
			names = append(names, port.Name)
			Expect(port.TargetPort.IntVal).To(Equal(port.Port))
			Expect(port.Protocol).To(Equal(corev1.ProtocolTCP))
			Expect(port.AppProtocol).NotTo(BeNil())
			appProtocols[port.Name] = *port.AppProtocol
		}
		Expect(names).To(Equal([]string{SSHServicePortName, testPortAPI, testPortInference}))
		Expect(appProtocols).To(Equal(map[string]string{
			SSHServicePortName: AppProtocolSSH,
			testPortAPI:        AppProtocolHTTP,
			testPortInference:  AppProtocolGRPC,
		}))

		By("reporting the backend Service name for the northbound layer")
		stored := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, key, stored)).To(Succeed())
		Expect(stored.Status.ServiceName).To(Equal(box.Name))
	})

	// D3: the northbound addresses live on the DevBox itself so a platform can
	// watch one resource. Publishing is opt-in through the operator's
	// --access-* flags.
	It("publishes status.endpoints when public access is configured", func() {
		r.Config.AccessDomain = testAccessDomain
		r.Config.AccessPublicPort = 7443
		r.Config.AccessSSHHost = "gw.example.com:2222"

		box := newSSHDevBox("access-endpoints", namespace, testClientKey())
		box.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
			{Name: testPortAPI, Port: 3000, Protocol: ProtocolHTTP},
			{Name: testPortInference, Port: 50051, Protocol: ProtocolGRPC},
		}
		key := createBound(box)

		stored := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, key, stored)).To(Succeed())
		Expect(stored.Status.Endpoints).NotTo(BeNil())
		Expect(stored.Status.Endpoints.SSH).To(Equal(publishedSSHUsername(box) + "@gw.example.com:2222"))
		Expect(stored.Status.Endpoints.Ports).To(Equal(map[string]string{
			testPortAPI:       "https://" + publishedHost(box, testPortAPI, testAccessDomain) + ":7443/",
			testPortInference: "grpcs://" + publishedHost(box, testPortInference, testAccessDomain) + ":7443/",
		}))
	})

	It("withdraws the Service and clears serviceName when no port is left", func() {
		box := newSSHDevBox("access-withdraw", namespace, testClientKey())
		key := createBound(box)

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Spec.Access.SSH = nil
		box.Spec.Access.Ports = nil
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name}, &corev1.Service{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the Service should be gone, got %v", err)

		stored := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, key, stored)).To(Succeed())
		Expect(stored.Status.ServiceName).To(BeEmpty())
	})
})
