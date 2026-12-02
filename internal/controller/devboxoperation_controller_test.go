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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

var opTestCounter int

var _ = Describe("DevBoxOperation Controller", func() {
	var (
		namespace string
		boxRec    *DevBoxReconciler
		opRec     *DevBoxOperationReconciler
	)

	BeforeEach(func() {
		opTestCounter++
		namespace = fmt.Sprintf("devboxop-%d-%d", GinkgoRandomSeed(), opTestCounter)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
		boxRec = newTestReconciler(newTestResolver())
		opRec = &DevBoxOperationReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
		}
	})

	AfterEach(func() {
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		}))
	})

	reconcileOp := func(key types.NamespacedName) *devpilotv1alpha1.DevBoxOperation {
		_, err := opRec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		out := &devpilotv1alpha1.DevBoxOperation{}
		ExpectWithOffset(1, k8sClient.Get(ctx, key, out)).To(Succeed())
		return out
	}

	It("fails ResetRootDisk while the DevBox is running without failing the DevBox", func() {
		box := newTestDevBox("running-box", namespace)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		boxKey := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, boxKey, box)).To(Succeed())
		box.Status.Phase = devpilotv1alpha1.PhaseRunning
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		op := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "reset-running", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: box.Name,
				Type:       devpilotv1alpha1.OperationTypeResetRootDisk,
			},
		}
		Expect(k8sClient.Create(ctx, op)).To(Succeed())
		got := reconcileOp(client.ObjectKeyFromObject(op))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(got.Status.CompletionTime).NotTo(BeNil())
		Expect(got.Status.Message).To(ContainSubstring("requires a stopped"))

		By("leaving the healthy DevBox untouched")
		Expect(k8sClient.Get(ctx, boxKey, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
	})

	It("resets the root disk of a stopped DevBox and stays terminal on re-reconcile", func() {
		box := newTestDevBox("stopped-box", namespace)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		boxKey := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())

		pvcKey := types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix}
		Expect(k8sClient.Get(ctx, pvcKey, &corev1.PersistentVolumeClaim{})).To(Succeed())

		Expect(k8sClient.Get(ctx, boxKey, box)).To(Succeed())
		box.Status.Phase = devpilotv1alpha1.PhaseStopped
		box.Status.ActiveImageDigest = testDigest
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		op := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "reset-stopped", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: box.Name,
				Type:       devpilotv1alpha1.OperationTypeResetRootDisk,
			},
		}
		Expect(k8sClient.Create(ctx, op)).To(Succeed())
		got := reconcileOp(client.ObjectKeyFromObject(op))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseSucceeded))
		Expect(got.Status.CompletionTime).NotTo(BeNil())

		Expect(k8sClient.Get(ctx, boxKey, box)).To(Succeed())
		Expect(box.Status.ActiveImageDigest).To(BeEmpty())
		Expect(box.Status.RootDiskPVC).To(BeEmpty())
		Expect(box.Status.RootDisk).To(BeNil())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhasePending))

		// Re-reconciling a terminal operation is a no-op.
		gotAgain := reconcileOp(client.ObjectKeyFromObject(op))
		Expect(gotAgain.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseSucceeded))
	})

	It("schedules a Rebase onto an explicit targetImage and fails cleanly when target DevBox is absent", func() {
		box := newTestDevBox("rebase-target", namespace)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		boxKey := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())

		const newImage = "nvcr.io/nvidia/pytorch:25.10-py3"
		op := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "rebase-explicit", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:  box.Name,
				Type:        devpilotv1alpha1.OperationTypeRebase,
				TargetImage: newImage,
			},
		}
		Expect(k8sClient.Create(ctx, op)).To(Succeed())
		got := reconcileOp(client.ObjectKeyFromObject(op))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseSucceeded))

		Expect(k8sClient.Get(ctx, boxKey, box)).To(Succeed())
		Expect(box.Status.PendingRebaseImage).To(Equal(newImage))

		missingOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "missing-box-op", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: testMissingName,
				Type:       devpilotv1alpha1.OperationTypeResetRootDisk,
			},
		}
		Expect(k8sClient.Create(ctx, missingOp)).To(Succeed())
		missingGot := reconcileOp(client.ObjectKeyFromObject(missingOp))
		Expect(missingGot.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(missingGot.Status.Message).To(ContainSubstring("does not exist"))
	})

	It("restarts a running or failed DevBox pod and rejects Restart on a stopped DevBox", func() {
		box := newTestDevBox("restart-target", namespace)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		boxKey := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		Expect(k8sClient.Get(ctx, podKey, &corev1.Pod{})).To(Succeed())

		By("rejecting Restart while the DevBox is still starting")
		earlyOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "restart-early", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: box.Name,
				Type:       devpilotv1alpha1.OperationTypeRestart,
			},
		}
		Expect(k8sClient.Create(ctx, earlyOp)).To(Succeed())
		early := reconcileOp(client.ObjectKeyFromObject(earlyOp))
		Expect(early.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(early.Status.Message).To(ContainSubstring("running or failed devbox"))

		By("bringing the DevBox to Running")
		livePod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, livePod)).To(Succeed())
		livePod.Status.Phase = corev1.PodRunning
		livePod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, livePod)).To(Succeed())
		_, err = reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, boxKey, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))

		By("executing Restart on a running DevBox and deleting the pod")
		restartOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "restart-live", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: box.Name,
				Type:       devpilotv1alpha1.OperationTypeRestart,
			},
		}
		Expect(k8sClient.Create(ctx, restartOp)).To(Succeed())
		got := reconcileOp(client.ObjectKeyFromObject(restartOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseSucceeded))

		Expect(k8sClient.Get(ctx, boxKey, box)).To(Succeed())
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhasePending))
		Expect(box.Status.PodName).To(BeEmpty())
		readyCond := conditionOf(box, ConditionReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(readyCond.Reason).To(Equal("Restarting"))

		By("rejecting Restart on a Stopped DevBox without modifying the DevBox")
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		_, err = reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())

		badRestart := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "restart-stopped", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: box.Name,
				Type:       devpilotv1alpha1.OperationTypeRestart,
			},
		}
		Expect(k8sClient.Create(ctx, badRestart)).To(Succeed())
		badGot := reconcileOp(client.ObjectKeyFromObject(badRestart))
		Expect(badGot.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(badGot.Status.Message).To(ContainSubstring("desiredState=Running"))
	})

	It("runs operations on one DevBox in creation order", func() {
		box := newTestDevBox("serial-target", namespace)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		_, err := reconcileOnce(boxRec, client.ObjectKeyFromObject(box))
		Expect(err).NotTo(HaveOccurred())

		newOp := func(name string) *devpilotv1alpha1.DevBoxOperation {
			op := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName: box.Name,
					Type:       devpilotv1alpha1.OperationTypeRebase,
				},
			}
			Expect(k8sClient.Create(ctx, op)).To(Succeed())
			return op
		}
		first, second := newOp("serial-a"), newOp("serial-b")

		By("holding the later operation while the earlier one is unfinished")
		got := reconcileOp(client.ObjectKeyFromObject(second))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhasePending))

		By("running the earlier one, then the later one")
		got = reconcileOp(client.ObjectKeyFromObject(first))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseSucceeded))
		got = reconcileOp(client.ObjectKeyFromObject(second))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseSucceeded))
	})

	It("deletes finished operations once ttlSecondsAfterFinished expires", func() {
		ttl := int32(0)
		op := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "expired-op", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:              "missing-box",
				Type:                    devpilotv1alpha1.OperationTypeRestart,
				TTLSecondsAfterFinished: &ttl,
			},
		}
		Expect(k8sClient.Create(ctx, op)).To(Succeed())
		opKey := client.ObjectKeyFromObject(op)

		_, err := opRec.Reconcile(ctx, reconcile.Request{NamespacedName: opKey})
		Expect(err).NotTo(HaveOccurred())

		err = k8sClient.Get(ctx, opKey, &devpilotv1alpha1.DevBoxOperation{})
		Expect(err).To(HaveOccurred())
	})
})
