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
	// testUserTokenSecret is the secret a spec brings its own token in.
	testUserTokenSecret = "my-token"
	// testPortAPI and testPortInference are the two application ports the specs
	// publish.
	testPortAPI       = "api"
	testPortInference = "inference"
)

// newJupyterDevBox is a startable DevBox that hosts JupyterLab.
func newJupyterDevBox(name, namespace string) *devpilotv1alpha1.DevBox {
	box := newTestDevBox(name, namespace)
	box.Spec.Access.Jupyter = &devpilotv1alpha1.JupyterAccess{Enabled: true}
	return box
}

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

	It("generates the token before the pod and mounts it read-only", func() {
		box := newJupyterDevBox("jupyter-token", namespace)
		createBound(box)

		By("storing a token long enough to be unguessable")
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Namespace: namespace, Name: box.Name + JupyterSecretSuffix,
		}, secret)).To(Succeed())
		token := string(secret.Data[JupyterTokenKey])
		Expect(token).To(MatchRegexp(`^[0-9a-f]{64}$`))
		Expect(secret.OwnerReferences).To(HaveLen(1))
		Expect(secret.OwnerReferences[0].Name).To(Equal(box.Name))

		By("mounting exactly that token into the container")
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Namespace: namespace, Name: box.Name + PodSuffix,
		}, pod)).To(Succeed())
		Expect(pod.Spec.Volumes).To(ContainElement(Satisfy(func(v corev1.Volume) bool {
			return v.Name == JupyterVolumeName && v.Secret != nil &&
				v.Secret.SecretName == box.Name+JupyterSecretSuffix &&
				v.Secret.Items[0].Key == JupyterTokenKey && v.Secret.Items[0].Path == JupyterTokenFile
		})))
		Expect(pod.Spec.Containers[0].VolumeMounts).To(ContainElement(Satisfy(func(m corev1.VolumeMount) bool {
			return m.Name == JupyterVolumeName && m.MountPath == JupyterMountPath && m.ReadOnly
		})))

		By("telling devbox-init to host JupyterLab behind it")
		command := strings.Join(pod.Spec.Containers[0].Command, " ")
		Expect(command).To(ContainSubstring("--jupyter-port=8888"))
		Expect(command).To(ContainSubstring("--jupyter-token-file=" + JupyterMountPath + "/" + JupyterTokenFile))
		Expect(pod.Spec.Containers[0].Ports).To(ContainElement(Satisfy(func(p corev1.ContainerPort) bool {
			return p.Name == JupyterServicePortName && p.ContainerPort == DefaultJupyterPort
		})))
	})

	// Rotating the token on every reconcile would log out a browser tab the
	// user already has open, and rewriting the secret wakes every mount.
	It("keeps the token while nothing asks for a new one", func() {
		box := newJupyterDevBox("jupyter-stable", namespace)
		key := createBound(box)

		secretKey := types.NamespacedName{Namespace: namespace, Name: box.Name + JupyterSecretSuffix}
		first := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, first)).To(Succeed())

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		second := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, second)).To(Succeed())
		Expect(second.ResourceVersion).To(Equal(first.ResourceVersion))
		Expect(second.Data[JupyterTokenKey]).To(Equal(first.Data[JupyterTokenKey]))
	})

	It("reuses a token the user supplied", func() {
		token := "user-chosen-token"
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: testUserTokenSecret, Namespace: namespace},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"password": []byte(token)},
		})).To(Succeed())

		box := newJupyterDevBox("jupyter-user", namespace)
		box.Spec.Access.Jupyter.TokenSecretRef = &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: testUserTokenSecret},
			Key:                  "password",
		}
		createBound(box)

		By("leaving the user's secret untouched")
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: testUserTokenSecret}, secret)).To(Succeed())
		Expect(string(secret.Data["password"])).To(Equal(token))
		Expect(secret.OwnerReferences).To(BeEmpty())

		By("generating no secret of its own")
		err := k8sClient.Get(ctx, types.NamespacedName{
			Namespace: namespace, Name: box.Name + JupyterSecretSuffix,
		}, &corev1.Secret{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		By("mounting the user's secret instead")
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Namespace: namespace, Name: box.Name + PodSuffix,
		}, pod)).To(Succeed())
		Expect(pod.Spec.Volumes).To(ContainElement(Satisfy(func(v corev1.Volume) bool {
			return v.Name == JupyterVolumeName && v.Secret != nil && v.Secret.SecretName == testUserTokenSecret
		})))
	})

	// The pod would sit in ContainerCreating with no useful message, so the
	// reconcile fails where the user can see why.
	It("fails when the referenced token secret is missing", func() {
		box := newJupyterDevBox("jupyter-nosecret", namespace)
		box.Spec.Access.Jupyter.TokenSecretRef = &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "absent"},
			Key:                  "token",
		}
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})

		_, err = reconcileOnce(r, key)
		Expect(err).To(MatchError(ContainSubstring("get jupyter token secret absent")))
	})

	It("fails when the referenced secret has no token key", func() {
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "wrong-key", Namespace: namespace},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"other": []byte("x")},
		})).To(Succeed())

		box := newJupyterDevBox("jupyter-badkey", namespace)
		box.Spec.Access.Jupyter.TokenSecretRef = &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "wrong-key"},
			Key:                  "token",
		}
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})

		_, err = reconcileOnce(r, key)
		Expect(err).To(MatchError(ContainSubstring(`has no key "token"`)))
	})

	// One Service fronts every access path, so every northbound route (SSH,
	// HTTP or gRPC) resolves the same name and the ports never drift apart.
	It("carries SSH, JupyterLab and the extra ports on one Service", func() {
		box := newSSHDevBox("access-ports", namespace, testClientKey())
		box.Spec.Access.Jupyter = &devpilotv1alpha1.JupyterAccess{Enabled: true}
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
		Expect(names).To(Equal([]string{SSHServicePortName, JupyterServicePortName, testPortAPI, testPortInference}))
		Expect(appProtocols).To(Equal(map[string]string{
			SSHServicePortName:     AppProtocolSSH,
			JupyterServicePortName: AppProtocolHTTP,
			testPortAPI:            AppProtocolHTTP,
			testPortInference:      AppProtocolGRPC,
		}))

		By("reporting the backend Service name for the northbound layer")
		stored := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, key, stored)).To(Succeed())
		Expect(stored.Status.ServiceName).To(Equal(box.Name))
	})

	It("withdraws the Service and clears serviceName when no port is left", func() {
		box := newJupyterDevBox("access-withdraw", namespace)
		key := createBound(box)

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Spec.Access.Jupyter = nil
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name}, &corev1.Service{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the Service should be gone, got %v", err)

		stored := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, key, stored)).To(Succeed())
		Expect(stored.Status.ServiceName).To(BeEmpty())
	})

	// The port is a flag devbox-init reads once, so it replaces the pod; the
	// token is read from the mounted secret, so a new one must not.
	It("replaces the pod when the Jupyter port changes only", func() {
		box := newJupyterDevBox("access-replace", namespace)
		key := createBound(box)

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		before := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, before)).To(Succeed())

		stored := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, key, stored)).To(Succeed())
		stored.Spec.Access.Jupyter.Port = 9999
		Expect(k8sClient.Update(ctx, stored)).To(Succeed())
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		after := &corev1.Pod{}
		err = k8sClient.Get(ctx, podKey, after)
		Expect(client.IgnoreNotFound(err)).NotTo(HaveOccurred())
		if err == nil {
			Expect(podHash(after)).NotTo(Equal(podHash(before)))
		} else {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
	})

	It("leaves the pod alone when only the token changes", func() {
		box := newJupyterDevBox("access-token-change", namespace)
		key := createBound(box)

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		before := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, before)).To(Succeed())
		hash := podHash(before)

		By("deleting the secret, which is the only way to rotate")
		stale := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: box.Name + JupyterSecretSuffix},
		}
		Expect(k8sClient.Delete(ctx, stale)).To(Succeed())
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Namespace: namespace, Name: box.Name + JupyterSecretSuffix,
		}, secret)).To(Succeed())
		Expect(string(secret.Data[JupyterTokenKey])).To(MatchRegexp(`^[0-9a-f]{64}$`))

		after := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, after)).To(Succeed())
		Expect(podHash(after)).To(Equal(hash), "a rotated token must not replace the pod")
	})
})
