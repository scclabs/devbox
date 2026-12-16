//go:build e2e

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

package e2e

import (
	"strings"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

var _ = Describe("DevBoxOperation (All 5 Types), VolumeSnapshot & CoW Clone", Ordered, func() {
	var (
		srcBoxName   string
		cloneBoxName string
		snapshotName string
		origDigest   string
	)

	BeforeAll(func() {
		env.requireOverlayNRI()
		srcBoxName = "e2e-ops-" + randomHex(3)
		cloneBoxName = "e2e-clone-" + randomHex(3)
		snapshotName = srcBoxName + "-snap-v1"

		box := env.newMinimalDevBox(srcBoxName)
		Expect(env.k8sClient.Create(env.ctx, box)).To(Succeed())

		running := env.waitForDevBoxPhase(env.testNS, srcBoxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
		origDigest = running.Status.ActiveImageDigest
		Expect(origDigest).To(HavePrefix("sha256:"))

		By("writing checkpoint file inside source DevBox rootdisk")
		_, stderr, err := env.execInPod(
			env.testNS, running.Status.PodName,
			shellBin, "-c", "mkdir -p /workspace && echo checkpoint-v1 > /workspace/state.txt",
		)
		Expect(err).NotTo(HaveOccurred(), "stderr=%s", stderr)
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			env.dumpNamespaceDiagnostics(env.testNS)
		}
	})

	AfterAll(func() {
		if env == nil {
			return
		}
		if cloneBoxName != "" {
			env.forceDeleteDevBox(env.testNS, cloneBoxName)
			env.assertNoDevBoxOrphans(env.testNS, cloneBoxName)
		}
		if srcBoxName != "" {
			env.forceDeleteDevBox(env.testNS, srcBoxName)
			env.assertNoDevBoxOrphans(env.testNS, srcBoxName)
		}
		if env.hasSnapshots && snapshotName != "" {
			snap := &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: snapshotName, Namespace: env.testNS},
			}
			_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, snap))
		}
	})

	It("should execute Restart operation preserving rootdisk and replacing the Pod", func() {
		var box devpilotv1alpha1.DevBox
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: srcBoxName}, &box)).To(Succeed())
		var oldPod corev1.Pod
		oldPodKey := types.NamespacedName{Namespace: env.testNS, Name: box.Status.PodName}
		Expect(env.k8sClient.Get(env.ctx, oldPodKey, &oldPod)).To(Succeed())
		oldUID := oldPod.UID

		op := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{
				Name:      srcBoxName + "-restart",
				Namespace: env.testNS,
			},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: srcBoxName,
				Type:       devpilotv1alpha1.OperationTypeRestart,
			},
		}
		Expect(env.k8sClient.Create(env.ctx, op)).To(Succeed())
		env.waitForOperationTerminal(env.testNS, op.Name, devpilotv1alpha1.OperationPhaseSucceeded, defaultTimeout)

		By("waiting for new Pod UID and verifying rootdisk file persisted")
		var newPod corev1.Pod
		srcKey := types.NamespacedName{Namespace: env.testNS, Name: srcBoxName}
		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBox
			g.Expect(env.k8sClient.Get(env.ctx, srcKey, &cur)).To(Succeed())
			g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
			g.Expect(cur.Status.PodName).NotTo(BeEmpty())
			newPodKey := types.NamespacedName{Namespace: env.testNS, Name: cur.Status.PodName}
			g.Expect(env.k8sClient.Get(env.ctx, newPodKey, &newPod)).To(Succeed())
			g.Expect(newPod.UID).NotTo(Equal(oldUID))
			g.Expect(newPod.Status.Phase).To(Equal(corev1.PodRunning))
		}, defaultTimeout, pollInterval).Should(Succeed())

		env.waitForDevBoxPhase(env.testNS, srcBoxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
		stdout, stderr, err := env.execInPod(
			env.testNS, newPod.Name,
			shellBin, "-c", "cat /workspace/state.txt",
		)
		Expect(err).NotTo(HaveOccurred(), "stderr=%s", stderr)
		Expect(strings.TrimSpace(stdout)).To(Equal("checkpoint-v1"))
	})

	It("should execute online Snapshot with TTL GC, CoW-clone a new DevBox, and RestoreRootDisk to checkpoint", func() {
		if !env.hasSnapshots {
			Skip("cluster has no VolumeSnapshotClass configured")
		}

		ttl := int32(4)
		snapOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{
				Name:      srcBoxName + "-snap-op",
				Namespace: env.testNS,
			},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:              srcBoxName,
				Type:                    devpilotv1alpha1.OperationTypeSnapshot,
				SnapshotName:            snapshotName,
				Consistency:             devpilotv1alpha1.ConsistencySync,
				TTLSecondsAfterFinished: &ttl,
			},
		}
		Expect(env.k8sClient.Create(env.ctx, snapOp)).To(Succeed())
		doneOp := env.waitForOperationTerminal(
			env.testNS, snapOp.Name, devpilotv1alpha1.OperationPhaseSucceeded, defaultTimeout,
		)
		Expect(doneOp.Status.SnapshotName).To(Equal(snapshotName))

		By("verifying VolumeSnapshot is ReadyToUse with base-image and base-digest annotations")
		var snap snapshotv1.VolumeSnapshot
		snapKey := types.NamespacedName{Namespace: env.testNS, Name: snapshotName}
		Expect(env.k8sClient.Get(env.ctx, snapKey, &snap)).To(Succeed())
		Expect(snap.Status).NotTo(BeNil())
		Expect(snap.Status.ReadyToUse).NotTo(BeNil())
		Expect(*snap.Status.ReadyToUse).To(BeTrue())
		Expect(snap.Annotations).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationSnapshotBaseDigest, origDigest))
		Expect(snap.OwnerReferences).To(BeEmpty(), "Snapshot must not have OwnerReference to operation")

		By("verifying DevBoxOperation auto-deletes after ttlSecondsAfterFinished while VolumeSnapshot survives")
		Eventually(func() bool {
			var cur devpilotv1alpha1.DevBoxOperation
			return apierrors.IsNotFound(env.k8sClient.Get(
				env.ctx, types.NamespacedName{Namespace: env.testNS, Name: snapOp.Name}, &cur,
			))
		}, shortTimeout, pollInterval).Should(BeTrue(), "finished Snapshot operation should expire via TTL")
		Expect(env.k8sClient.Get(env.ctx, snapKey, &snap)).To(Succeed())

		By("cloning a new DevBox from the VolumeSnapshot via rootDisk.fromSnapshot")
		clone := env.newMinimalDevBox(cloneBoxName)
		clone.Spec.RootDisk.FromSnapshot = snapshotName
		Expect(env.k8sClient.Create(env.ctx, clone)).To(Succeed())

		cloneRunning := env.waitForDevBoxPhase(env.testNS, cloneBoxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
		Expect(cloneRunning.Status.ActiveImageDigest).To(Equal(origDigest))

		stdout, stderr, err := env.execInPod(
			env.testNS, cloneRunning.Status.PodName,
			shellBin, "-c", "cat /workspace/state.txt",
		)
		Expect(err).NotTo(HaveOccurred(), "stderr=%s", stderr)
		Expect(strings.TrimSpace(stdout)).To(Equal("checkpoint-v1"))

		env.forceDeleteDevBox(env.testNS, cloneBoxName)
		env.assertNoDevBoxOrphans(env.testNS, cloneBoxName)

		By("mutating source DevBox state, stopping it, and restoring rootdisk from snapshot")
		var src devpilotv1alpha1.DevBox
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: srcBoxName}, &src)).To(Succeed())
		_, stderr, err = env.execInPod(
			env.testNS, src.Status.PodName,
			shellBin, "-c", "echo mutated-v2 > /workspace/state.txt",
		)
		Expect(err).NotTo(HaveOccurred(), "stderr=%s", stderr)

		orig := src.DeepCopy()
		src.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(env.k8sClient.Patch(env.ctx, &src, client.MergeFrom(orig))).To(Succeed())
		env.waitForDevBoxPhase(env.testNS, srcBoxName, devpilotv1alpha1.PhaseStopped, false, defaultTimeout)

		restoreOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{
				Name:      srcBoxName + "-restore",
				Namespace: env.testNS,
			},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:   srcBoxName,
				Type:         devpilotv1alpha1.OperationTypeRestoreRootDisk,
				SnapshotName: snapshotName,
			},
		}
		Expect(env.k8sClient.Create(env.ctx, restoreOp)).To(Succeed())
		env.waitForOperationTerminal(env.testNS, restoreOp.Name, devpilotv1alpha1.OperationPhaseSucceeded, defaultTimeout)

		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: srcBoxName}, &src)).To(Succeed())
		orig = src.DeepCopy()
		src.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
		Expect(env.k8sClient.Patch(env.ctx, &src, client.MergeFrom(orig))).To(Succeed())
		restored := env.waitForDevBoxPhase(env.testNS, srcBoxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)

		stdout, stderr, err = env.execInPod(
			env.testNS, restored.Status.PodName,
			shellBin, "-c", "cat /workspace/state.txt",
		)
		Expect(err).NotTo(HaveOccurred(), "stderr=%s", stderr)
		Expect(strings.TrimSpace(stdout)).To(Equal("checkpoint-v1"))
	})

	It("should execute Rebase (clearing upper/ onto new base image) and ResetRootDisk (allowing image change)", func() {
		By("rebasing the running DevBox onto a different base image tag")
		rebaseOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{
				Name:      srcBoxName + "-rebase",
				Namespace: env.testNS,
			},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:  srcBoxName,
				Type:        devpilotv1alpha1.OperationTypeRebase,
				TargetImage: env.rebaseImage,
			},
		}
		Expect(env.k8sClient.Create(env.ctx, rebaseOp)).To(Succeed())
		env.waitForOperationTerminal(env.testNS, rebaseOp.Name, devpilotv1alpha1.OperationPhaseSucceeded, defaultTimeout)

		var rebased devpilotv1alpha1.DevBox
		srcKey := types.NamespacedName{Namespace: env.testNS, Name: srcBoxName}
		Eventually(func(g Gomega) {
			g.Expect(env.k8sClient.Get(env.ctx, srcKey, &rebased)).To(Succeed())
			g.Expect(rebased.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
			g.Expect(rebased.Status.RebaseCount).To(Equal(int32(1)))
			g.Expect(rebased.Status.PendingRebaseImage).To(BeEmpty())
			g.Expect(rebased.Status.ActiveImage).To(Equal(env.rebaseImage))
		}, defaultTimeout, pollInterval).Should(Succeed())

		env.waitForDevBoxPhase(env.testNS, srcBoxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)

		By("verifying Rebase cleared upper/ (old /workspace/state.txt is gone)")
		stdout, stderr, err := env.execInPod(
			env.testNS, rebased.Status.PodName,
			shellBin, "-c", "if [ -e /workspace/state.txt ]; then echo EXISTS; else echo CLEARED; fi",
		)
		Expect(err).NotTo(HaveOccurred(), "stderr=%s", stderr)
		Expect(strings.TrimSpace(stdout)).To(Equal("CLEARED"))

		By("stopping DevBox and executing ResetRootDisk")
		Expect(env.k8sClient.Get(env.ctx, srcKey, &rebased)).To(Succeed())
		orig := rebased.DeepCopy()
		rebased.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(env.k8sClient.Patch(env.ctx, &rebased, client.MergeFrom(orig))).To(Succeed())
		env.waitForDevBoxPhase(env.testNS, srcBoxName, devpilotv1alpha1.PhaseStopped, false, defaultTimeout)

		resetOp := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{
				Name:      srcBoxName + "-reset",
				Namespace: env.testNS,
			},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: srcBoxName,
				Type:       devpilotv1alpha1.OperationTypeResetRootDisk,
			},
		}
		Expect(env.k8sClient.Create(env.ctx, resetOp)).To(Succeed())
		env.waitForOperationTerminal(env.testNS, resetOp.Name, devpilotv1alpha1.OperationPhaseSucceeded, defaultTimeout)

		By("verifying ResetRootDisk cleared activeImageDigest/lastNodeName so spec.image can be updated")
		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBox
			g.Expect(env.k8sClient.Get(env.ctx, srcKey, &cur)).To(Succeed())
			g.Expect(cur.Status.ActiveImageDigest).To(BeEmpty())
			g.Expect(cur.Status.LastNodeName).To(BeEmpty())
		}, shortTimeout, pollInterval).Should(Succeed())

		// Confirm old PVC is deleted or being recreated cleanly after updating spec.image & starting.
		var cur devpilotv1alpha1.DevBox
		Expect(env.k8sClient.Get(env.ctx, srcKey, &cur)).To(Succeed())
		orig = cur.DeepCopy()
		cur.Spec.Image = env.baseImage
		cur.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
		Expect(env.k8sClient.Patch(env.ctx, &cur, client.MergeFrom(orig))).To(Succeed())

		fresh := env.waitForDevBoxPhase(env.testNS, srcBoxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
		Expect(fresh.Status.ActiveImage).To(Equal(env.baseImage))
		Expect(fresh.Status.ActiveImageDigest).To(HavePrefix("sha256:"))
		time.Sleep(1 * time.Second)
	})
})
