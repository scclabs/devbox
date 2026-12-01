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
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// flavorFixture matches the pinned upstream workspace.scclabs.dev/v1alpha1
// InstanceType schema (gpuModel, tolerations list, rdma, ephemeralStorage).
func flavorFixture(name string, cpu any, gpu int64) *unstructured.Unstructured {
	spec := map[string]any{
		"displayName":                       "Test Flavor",
		instanceTypeSpecKeyCPU:              cpu,
		instanceTypeSpecKeyMemory:           testFlavorMemory,
		instanceTypeSpecKeyEphemeralStorage: testFlavorEphemeralStorage,
		instanceTypeSpecKeyGPU:              gpu,
		"sharedMemory":                      testFlavorSharedMemory,
		instanceTypeSpecKeyRDMA:             true,
		"nodeSelector":                      map[string]any{testFlavorPoolKey: testFlavorPool},
		"tolerations": []any{
			map[string]any{
				instanceTypeSpecKeyKey: string(GPUResourceName), instanceTypeSpecKeyOperator: "Exists", instanceTypeSpecKeyEffect: "NoSchedule",
			},
		},
	}
	if gpu > 0 {
		spec["gpuModel"] = testFlavorGPUType
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": instanceTypeGroup + "/" + instanceTypeVersion,
		"kind":       instanceTypeKind,
		"metadata":   map[string]any{fieldName: name},
		"spec":       spec,
	}}
	obj.SetGroupVersionKind(instanceTypeGVK)
	return obj
}

var flavorCounter int

var _ = Describe("DevBox instanceTypeRef", func() {
	var (
		namespace string
		r         *DevBoxReconciler
		flavor    *unstructured.Unstructured
	)

	BeforeEach(func() {
		flavorCounter++
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("flavor-%d-%d", GinkgoRandomSeed(), flavorCounter),
		}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		namespace = ns.Name

		flavor = flavorFixture(fmt.Sprintf("h100-%d", flavorCounter), int64(32), 1)
		Expect(k8sClient.Create(ctx, flavor)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, flavor) })

		r = newTestReconciler(newTestResolver())
	})

	AfterEach(func() {
		_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
	})

	It("applies the flavor shape, RDMA, ephemeralStorage, gpuModel and tolerations", func() {
		box := newTestDevBox("flavored", namespace)
		box.Spec.InstanceTypeRef = flavor.GetName()
		// Explicit values that the flavor must override, plus a selector entry
		// the flavor does not carry.
		box.Spec.Resources.CPU = apiresource.MustParse("2")
		box.Spec.Resources.GPUModel = testGPUModelA100
		box.Spec.NodeSelector = map[string]string{"topology.kubernetes.io/zone": "z1"}
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		Expect(pod.Labels).To(HaveKeyWithValue(LabelInstanceType, flavor.GetName()))

		main := pod.Spec.Containers[0]
		Expect(main.Resources.Requests.Cpu().String()).To(Equal("32"))
		Expect(main.Resources.Requests.Memory().String()).To(Equal(testFlavorMemory))
		Expect(main.Resources.Requests.StorageEphemeral().String()).To(Equal(testFlavorEphemeralStorage))
		gpuRequest := main.Resources.Requests[GPUResourceName]
		Expect(gpuRequest.Value()).To(Equal(int64(1)))
		rdmaRequest := main.Resources.Requests[RDMAResourceName]
		Expect(rdmaRequest.Value()).To(Equal(int64(1)))
		Expect(pod.Spec.NodeSelector).To(HaveKeyWithValue(DefaultGPUNodeLabel, testFlavorGPUType))
		Expect(pod.Spec.NodeSelector).To(HaveKeyWithValue(testFlavorPoolKey, testFlavorPool))
		Expect(pod.Spec.NodeSelector).To(HaveKeyWithValue("topology.kubernetes.io/zone", "z1"))
		Expect(pod.Spec.Tolerations).To(ContainElement(corev1.Toleration{
			Key: string(GPUResourceName), Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule,
		}))

		By("recording the resolved flavor without rewriting the user spec")
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.InstanceType).To(Equal(flavor.GetName()))
		Expect(box.Spec.Resources.CPU.String()).To(Equal("2"))
		Expect(box.Spec.Resources.GPUModel).To(Equal(testGPUModelA100))
		Expect(conditionOf(box, ConditionInstanceTypeWarning)).To(BeNil())
	})

	It("supports fractional string CPU quantities from upstream InstanceType", func() {
		cpuFlavor := flavorFixture(fmt.Sprintf("cpu-frac-%d", flavorCounter), "500m", 0)
		Expect(k8sClient.Create(ctx, cpuFlavor)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cpuFlavor) })

		box := newTestDevBox("frac-cpu", namespace)
		box.Spec.InstanceTypeRef = cpuFlavor.GetName()
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		Expect(pod.Spec.Containers[0].Resources.Requests.Cpu().String()).To(Equal("500m"))
	})

	It("fails the DevBox when the flavor is missing and recovers when it appears", func() {
		box := newTestDevBox("missing-flavor", namespace)
		box.Spec.InstanceTypeRef = testMissingName
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(box.Status.Conditions).To(ContainElement(And(
			HaveField("Type", ConditionReady),
			HaveField("Reason", "InstanceTypeUnavailable"),
		)))
		Expect(box.Status.Message).To(ContainSubstring(testMissingName))

		pod := &corev1.Pod{}
		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)
		Expect(err).To(HaveOccurred())

		By("recovering once the reference names an existing flavor")
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		box.Spec.InstanceTypeRef = flavor.GetName()
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.InstanceType).To(Equal(flavor.GetName()))
		Expect(box.Status.Phase).NotTo(Equal(devpilotv1alpha1.PhaseFailed))
	})

	It("replaces the pod when the flavor shape changes", func() {
		box := newTestDevBox("flavor-update", namespace)
		box.Spec.InstanceTypeRef = flavor.GetName()
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)

		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		firstGPU := pod.Spec.Containers[0].Resources.Requests[GPUResourceName]
		Expect(firstGPU.Value()).To(Equal(int64(1)))

		By("scaling the flavor to two GPUs")
		current := flavorFixture(flavor.GetName(), int64(32), 2)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(flavor), current)).To(Succeed())
		if err := unstructured.SetNestedField(current.Object, int64(2), "spec", "gpu"); err != nil {
			panic(err)
		}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		By("replacing the outdated pod")
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool {
			return k8sClient.Get(ctx, podKey, &corev1.Pod{}) != nil
		}).Should(BeTrue())

		By("starting a pod with the new shape")
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		secondGPU := pod.Spec.Containers[0].Resources.Requests[GPUResourceName]
		Expect(secondGPU.Value()).To(Equal(int64(2)))
	})
})
