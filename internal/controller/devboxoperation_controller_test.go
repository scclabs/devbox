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
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const opFieldReason = "Reason"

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
		// In envtest there is no kube-controller-manager to clear
		// kubernetes.io/pvc-protection; verify ResetRootDisk waits until the
		// old PVC disappears, then completes cleanly once it is gone.
		terminating := &corev1.PersistentVolumeClaim{}
		if getErr := k8sClient.Get(ctx, pvcKey, terminating); getErr == nil {
			Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseRunning))
			Expect(terminating.DeletionTimestamp.IsZero()).To(BeFalse())
			terminating.Finalizers = nil
			Expect(k8sClient.Update(ctx, terminating)).To(Succeed())
			got = reconcileOp(client.ObjectKeyFromObject(op))
		}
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

	It("rejects Rebase onto a disallowed image registry without mutating the DevBox", func() {
		const allowedRebaseImage = "nvcr.io/nvidia/pytorch:25.11-py3"
		box := newTestDevBox("rebase-reg-guard", namespace)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		boxKey := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())

		opRec.Config.AllowedImageRegistries = []string{testRegistryNVCR, "ghcr.io/scclabs/"}

		badOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "rebase-blocked", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:  box.Name,
				Type:        devpilotv1alpha1.OperationTypeRebase,
				TargetImage: "docker.io/library/ubuntu:24.04",
			},
		}
		Expect(k8sClient.Create(ctx, badOp)).To(Succeed())
		got := reconcileOp(client.ObjectKeyFromObject(badOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField(opFieldReason, reasonImageRegistryForbidden)))

		Expect(k8sClient.Get(ctx, boxKey, box)).To(Succeed())
		Expect(box.Status.PendingRebaseImage).To(BeEmpty())

		goodOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "rebase-allowed", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:  box.Name,
				Type:        devpilotv1alpha1.OperationTypeRebase,
				TargetImage: allowedRebaseImage,
			},
		}
		Expect(k8sClient.Create(ctx, goodOp)).To(Succeed())
		goodGot := reconcileOp(client.ObjectKeyFromObject(goodOp))
		Expect(goodGot.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseSucceeded))

		Expect(k8sClient.Get(ctx, boxKey, box)).To(Succeed())
		Expect(box.Status.PendingRebaseImage).To(Equal(allowedRebaseImage))
	})

	It("creates a durable root disk VolumeSnapshot with Sync flush once and survives operation TTL", func() {
		box := newTestDevBox("snap-sync-box", namespace)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		boxKey := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())

		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		_, err = reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())

		flusher := &fakeFlusher{}
		opRec.Flusher = flusher
		opRec.Config.DefaultSnapshotClasses = map[string]string{testStorageClassNVMe: testSnapshotClass}

		ttl := int32(0)
		op := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "snap-op-1", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:              box.Name,
				Type:                    devpilotv1alpha1.OperationTypeSnapshot,
				TTLSecondsAfterFinished: &ttl,
			},
		}
		Expect(k8sClient.Create(ctx, op)).To(Succeed())
		opKey := client.ObjectKeyFromObject(op)

		By("flushing once and creating the VolumeSnapshot without OwnerReferences")
		res, err := opRec.Reconcile(ctx, reconcile.Request{NamespacedName: opKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())
		Expect(flusher.calls).To(Equal(1))

		got := &devpilotv1alpha1.DevBoxOperation{}
		Expect(k8sClient.Get(ctx, opKey, got)).To(Succeed())
		wantSnapName := box.Name + "-snap-" + op.Name
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseRunning))
		Expect(got.Status.SnapshotName).To(Equal(wantSnapName))

		snapKey := types.NamespacedName{Namespace: namespace, Name: wantSnapName}
		snap := &snapshotv1.VolumeSnapshot{}
		Expect(k8sClient.Get(ctx, snapKey, snap)).To(Succeed())
		Expect(snap.OwnerReferences).To(BeEmpty())
		Expect(snap.Labels).To(HaveKeyWithValue(LabelManagedBy, ValueManagedBy))
		Expect(snap.Labels).To(HaveKeyWithValue(LabelDevBoxName, box.Name))
		Expect(snap.Annotations).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationSnapshotBaseImage, testDevBoxImage))
		Expect(snap.Annotations).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationSnapshotBaseDigest, testDigest))
		Expect(snap.Annotations).To(HaveKeyWithValue(annotationSnapshotOperation, op.Name))
		Expect(snap.Annotations).To(HaveKeyWithValue(annotationSnapshotOperationUID, string(got.UID)))
		Expect(snap.Spec.VolumeSnapshotClassName).To(HaveValue(Equal(testSnapshotClass)))
		Expect(snap.Spec.Source.PersistentVolumeClaimName).To(HaveValue(Equal(box.Name + RootDiskPVCSuffix)))

		By("waiting without re-flushing while ReadyToUse is not yet true")
		res, err = opRec.Reconcile(ctx, reconcile.Request{NamespacedName: opKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())
		Expect(flusher.calls).To(Equal(1))

		By("succeeding once ReadyToUse becomes true and preserving the snapshot after TTL deletes the operation")
		snap.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true)}
		Expect(k8sClient.Status().Update(ctx, snap)).To(Succeed())

		_, err = opRec.Reconcile(ctx, reconcile.Request{NamespacedName: opKey})
		Expect(err).NotTo(HaveOccurred())

		err = k8sClient.Get(ctx, opKey, &devpilotv1alpha1.DevBoxOperation{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expired Snapshot operation should be deleted by TTL")

		Expect(k8sClient.Get(ctx, snapKey, snap)).To(Succeed(), "VolumeSnapshot must outlive expired DevBoxOperation")
	})

	It("enforces Snapshot consistency modes, snapshot class mapping, collision detection, and error handling", func() {
		const offlineSnapName = "offline-snap"
		box := newTestDevBox("snap-err-box", namespace)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		boxKey := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())

		By("failing with SnapshotClassUnavailable when StorageClass is unmapped")
		noClassOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "snap-no-class", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: box.Name,
				Type:       devpilotv1alpha1.OperationTypeSnapshot,
			},
		}
		Expect(k8sClient.Create(ctx, noClassOp)).To(Succeed())
		got := reconcileOp(client.ObjectKeyFromObject(noClassOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField(opFieldReason, "SnapshotClassUnavailable")))

		opRec.Config.DefaultSnapshotClasses = map[string]string{testStorageClassNVMe: testSnapshotClass}

		By("failing OfflineOnly while a pod is still present")
		offlineFailOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "snap-offline-live", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:  box.Name,
				Type:        devpilotv1alpha1.OperationTypeSnapshot,
				Consistency: devpilotv1alpha1.ConsistencyOfflineOnly,
			},
		}
		Expect(k8sClient.Create(ctx, offlineFailOp)).To(Succeed())
		got = reconcileOp(client.ObjectKeyFromObject(offlineFailOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField(opFieldReason, reasonDevBoxNotStopped)))

		By("failing Freeze on a non-freeze CSI driver")
		freezeFailOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "snap-freeze-unsupported", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:  box.Name,
				Type:        devpilotv1alpha1.OperationTypeSnapshot,
				Consistency: devpilotv1alpha1.ConsistencyFreeze,
			},
		}
		Expect(k8sClient.Create(ctx, freezeFailOp)).To(Succeed())
		got = reconcileOp(client.ObjectKeyFromObject(freezeFailOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField(opFieldReason, "FreezeUnsupported")))

		By("failing with FlushFailed when Sync flusher returns an error")
		podKey := types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		pod.Status.Phase = corev1.PodRunning
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		opRec.Flusher = &fakeFlusher{err: errors.New("exec timeout")}
		flushFailOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "snap-flush-err", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: box.Name,
				Type:       devpilotv1alpha1.OperationTypeSnapshot,
			},
		}
		Expect(k8sClient.Create(ctx, flushFailOp)).To(Succeed())
		got = reconcileOp(client.ObjectKeyFromObject(flushFailOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField(opFieldReason, "FlushFailed")))
		opRec.Flusher = nil

		By("failing with SnapshotAlreadyExists on name collision with an unrelated VolumeSnapshot")
		Expect(k8sClient.Create(ctx, &snapshotv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{Name: "taken-snap", Namespace: namespace},
			Spec: snapshotv1.VolumeSnapshotSpec{
				VolumeSnapshotClassName: new(testSnapshotClass),
				Source:                  snapshotv1.VolumeSnapshotSource{PersistentVolumeClaimName: new("other-pvc")},
			},
		})).To(Succeed())
		collisionOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "snap-collision", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:   box.Name,
				Type:         devpilotv1alpha1.OperationTypeSnapshot,
				SnapshotName: "taken-snap",
			},
		}
		Expect(k8sClient.Create(ctx, collisionOp)).To(Succeed())
		got = reconcileOp(client.ObjectKeyFromObject(collisionOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField(opFieldReason, reasonSnapshotAlreadyExists)))

		By("failing with SnapshotFailed when the CSI snapshot controller reports status.error")
		errSnapOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "snap-csi-err", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:   box.Name,
				Type:         devpilotv1alpha1.OperationTypeSnapshot,
				SnapshotName: "failing-snap",
			},
		}
		Expect(k8sClient.Create(ctx, errSnapOp)).To(Succeed())
		_ = reconcileOp(client.ObjectKeyFromObject(errSnapOp))

		failingSnap := &snapshotv1.VolumeSnapshot{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "failing-snap"}, failingSnap)).To(Succeed())
		failingSnap.Status = &snapshotv1.VolumeSnapshotStatus{
			ReadyToUse: new(false),
			Error:      &snapshotv1.VolumeSnapshotError{Message: new("backend pool full")},
		}
		Expect(k8sClient.Status().Update(ctx, failingSnap)).To(Succeed())

		got = reconcileOp(client.ObjectKeyFromObject(errSnapOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField(opFieldReason, "SnapshotFailed")))
		Expect(got.Status.Message).To(ContainSubstring("backend pool full"))

		By("succeeding with OfflineOnly once the pod is deleted")
		Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
		offlineOKOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "snap-offline-ok", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:   box.Name,
				Type:         devpilotv1alpha1.OperationTypeSnapshot,
				SnapshotName: offlineSnapName,
				Consistency:  devpilotv1alpha1.ConsistencyOfflineOnly,
			},
		}
		Expect(k8sClient.Create(ctx, offlineOKOp)).To(Succeed())
		_ = reconcileOp(client.ObjectKeyFromObject(offlineOKOp))

		offlineSnap := &snapshotv1.VolumeSnapshot{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: offlineSnapName}, offlineSnap)).To(Succeed())
		offlineSnap.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true)}
		Expect(k8sClient.Status().Update(ctx, offlineSnap)).To(Succeed())

		got = reconcileOp(client.ObjectKeyFromObject(offlineOKOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseSucceeded))
		Expect(got.Status.SnapshotName).To(Equal(offlineSnapName))
	})

	It("allows Freeze Snapshot on a freeze-capable CSI StorageClass", func() {
		const freezeSnapName = "freeze-snap"
		loopSCName := namespace + "-loop-sc"
		Expect(k8sClient.Create(ctx, &storagev1.StorageClass{
			ObjectMeta:  metav1.ObjectMeta{Name: loopSCName},
			Provisioner: LoopCSIDriverName,
		})).To(Succeed())
		DeferCleanup(func() {
			_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: loopSCName},
			}))
		})

		box := newTestDevBox("snap-freeze-box", namespace)
		box.Spec.RootDisk.StorageClassName = loopSCName
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		_, err := reconcileOnce(boxRec, client.ObjectKeyFromObject(box))
		Expect(err).NotTo(HaveOccurred())

		opRec.Config.DefaultSnapshotClasses = map[string]string{loopSCName: testSnapshotClass}
		freezeOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "snap-freeze-ok", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:   box.Name,
				Type:         devpilotv1alpha1.OperationTypeSnapshot,
				SnapshotName: freezeSnapName,
				Consistency:  devpilotv1alpha1.ConsistencyFreeze,
			},
		}
		Expect(k8sClient.Create(ctx, freezeOp)).To(Succeed())
		got := reconcileOp(client.ObjectKeyFromObject(freezeOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseRunning))
		Expect(got.Status.SnapshotName).To(Equal(freezeSnapName))

		snap := &snapshotv1.VolumeSnapshot{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: freezeSnapName}, snap)).To(Succeed())
		snap.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true)}
		Expect(k8sClient.Status().Update(ctx, snap)).To(Succeed())

		got = reconcileOp(client.ObjectKeyFromObject(freezeOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseSucceeded))
		Expect(got.Status.SnapshotName).To(Equal(freezeSnapName))
	})

	It("rejects reused Snapshot operation names, mismatched RestoreRootDisk digests, and resolves template image on Rebase", func() {
		By("refusing to adopt a VolumeSnapshot whose operation UID or DevBox label does not match")
		box := newTestDevBox("uid-guard-box", namespace)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		boxKey := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(boxRec, boxKey)
		Expect(err).NotTo(HaveOccurred())

		opRec.Config.DefaultSnapshotClasses = map[string]string{testStorageClassNVMe: testSnapshotClass}
		staleSnap := &snapshotv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "reused-snap",
				Namespace: namespace,
				Labels:    map[string]string{LabelDevBoxName: box.Name},
				Annotations: map[string]string{
					annotationSnapshotOperation:    "reused-op-name",
					annotationSnapshotOperationUID: "old-operation-uid",
				},
			},
			Spec: snapshotv1.VolumeSnapshotSpec{
				VolumeSnapshotClassName: new(testSnapshotClass),
				Source:                  snapshotv1.VolumeSnapshotSource{PersistentVolumeClaimName: new(box.Name + RootDiskPVCSuffix)},
			},
		}
		Expect(k8sClient.Create(ctx, staleSnap)).To(Succeed())
		reusedOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "reused-op-name", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:   box.Name,
				Type:         devpilotv1alpha1.OperationTypeSnapshot,
				SnapshotName: "reused-snap",
			},
		}
		Expect(k8sClient.Create(ctx, reusedOp)).To(Succeed())
		got := reconcileOp(client.ObjectKeyFromObject(reusedOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField(opFieldReason, reasonSnapshotAlreadyExists)))

		By("failing RestoreRootDisk with SnapshotBaseImageMismatch when snapshot base-digest differs from activeImageDigest")
		Expect(k8sClient.Get(ctx, boxKey, box)).To(Succeed())
		box.Status.Phase = devpilotv1alpha1.PhaseStopped
		box.Status.ActiveImageDigest = testDigest
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		mismatchSnap := &snapshotv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mismatch-snap",
				Namespace: namespace,
				Annotations: map[string]string{
					devpilotv1alpha1.AnnotationSnapshotBaseDigest: "sha256:9999999999999999999999999999999999999999999999999999999999999999",
				},
			},
			Spec: snapshotv1.VolumeSnapshotSpec{
				VolumeSnapshotClassName: new(testSnapshotClass),
				Source:                  snapshotv1.VolumeSnapshotSource{PersistentVolumeClaimName: new(box.Name + RootDiskPVCSuffix)},
			},
		}
		Expect(k8sClient.Create(ctx, mismatchSnap)).To(Succeed())
		mismatchSnap.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true)}
		Expect(k8sClient.Status().Update(ctx, mismatchSnap)).To(Succeed())

		restoreOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "restore-mismatch", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:   box.Name,
				Type:         devpilotv1alpha1.OperationTypeRestoreRootDisk,
				SnapshotName: "mismatch-snap",
			},
		}
		Expect(k8sClient.Create(ctx, restoreOp)).To(Succeed())
		got = reconcileOp(client.ObjectKeyFromObject(restoreOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField(opFieldReason, "SnapshotBaseImageMismatch")))

		By("resolving DevBoxTemplate defaults.image when Rebase omits targetImage on a templated DevBox")
		tplName := fmt.Sprintf("op-rebase-tpl-%d", opTestCounter)
		const tplImage = "nvcr.io/nvidia/pytorch:25.12-py3"
		tpl := &devpilotv1alpha1.DevBoxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: tplName},
			Spec: devpilotv1alpha1.DevBoxTemplateSpec{
				Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{Image: tplImage},
			},
		}
		Expect(k8sClient.Create(ctx, tpl)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, tpl))).To(Succeed())
		})

		tplBox := newTestDevBox("tpl-rebase-box", namespace)
		tplBox.Spec.Image = ""
		tplBox.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: tplName}
		Expect(k8sClient.Create(ctx, tplBox)).To(Succeed())
		tplBoxKey := client.ObjectKeyFromObject(tplBox)

		tplRebaseOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "rebase-from-tpl", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: tplBox.Name,
				Type:       devpilotv1alpha1.OperationTypeRebase,
			},
		}
		Expect(k8sClient.Create(ctx, tplRebaseOp)).To(Succeed())
		got = reconcileOp(client.ObjectKeyFromObject(tplRebaseOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseSucceeded))
		Expect(k8sClient.Get(ctx, tplBoxKey, tplBox)).To(Succeed())
		Expect(tplBox.Status.PendingRebaseImage).To(Equal(tplImage))

		By("failing with TargetImageRequired when neither targetImage, spec.image, template, nor activeImage is set")
		emptyTplName := fmt.Sprintf("op-empty-tpl-%d", opTestCounter)
		emptyTpl := &devpilotv1alpha1.DevBoxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: emptyTplName},
		}
		Expect(k8sClient.Create(ctx, emptyTpl)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, emptyTpl))).To(Succeed())
		})

		noImgBox := newTestDevBox("no-img-rebase-box", namespace)
		noImgBox.Spec.Image = ""
		noImgBox.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: emptyTplName}
		Expect(k8sClient.Create(ctx, noImgBox)).To(Succeed())

		emptyRebaseOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "rebase-empty-img", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: noImgBox.Name,
				Type:       devpilotv1alpha1.OperationTypeRebase,
			},
		}
		Expect(k8sClient.Create(ctx, emptyRebaseOp)).To(Succeed())
		got = reconcileOp(client.ObjectKeyFromObject(emptyRebaseOp))
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField(opFieldReason, "TargetImageRequired")))
	})
})
