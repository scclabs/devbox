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
	"errors"
	"fmt"
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

type fakeIdleChecker struct {
	result initroot.IdleCheckResult
	err    error
	calls  int
}

func (f *fakeIdleChecker) CheckIdle(_ context.Context, _ *corev1.Pod, _ time.Duration) (initroot.IdleCheckResult, error) {
	f.calls++
	return f.result, f.err
}

func TestExecIdleCheckerRefusesUnmanagedPod(t *testing.T) {
	checker := &ExecIdleChecker{Config: &rest.Config{Host: testLoopbackAPIServer}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foreign-pod", Namespace: "sec-ns"}}
	if _, err := checker.CheckIdle(context.Background(), pod, time.Minute); !errors.Is(err, errResourceNotOwned) {
		t.Fatalf("expected errResourceNotOwned for unmanaged pod, got %v", err)
	}
}

var _ = Describe("ResourceView, Secret Volumes, Snapshot Clone/Restore, and Idle Verification", func() {
	var (
		namespace string
		r         *DevBoxReconciler
		opRec     *DevBoxOperationReconciler
	)

	BeforeEach(func() {
		specCounter++
		namespace = fmt.Sprintf("features-%d-%d", GinkgoRandomSeed(), specCounter)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
		r = newTestReconciler(newTestResolver())
		opRec = &DevBoxOperationReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Config:    r.Config,
		}
	})

	AfterEach(func() {
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		}))
	})

	It("injects resview.nri.scclabs.dev/enable.devbox when EnableResourceView is enabled without changing specHash", func() {
		box := newTestDevBox("resview-box", namespace)
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: box.Name + RootDiskPVCSuffix, Namespace: namespace}}
		info := ImageInfo{ImageRef: box.Spec.Image, Digest: testDigest}

		r.Config.EnableResourceView = false
		podOff, err := r.buildPod(ctx, box, pvc, info, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(podOff.Annotations).NotTo(HaveKey(devpilotv1alpha1.AnnotationResViewEnable))
		Expect(podOff.Annotations).NotTo(HaveKey(devpilotv1alpha1.AnnotationResViewSingleProcessOOM))

		r.Config.EnableResourceView = true
		podOn, err := r.buildPod(ctx, box, pvc, info, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(podOn.Annotations).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationResViewEnable, testBoolTrue))
		Expect(podOn.Annotations).To(HaveKeyWithValue(devpilotv1alpha1.AnnotationResViewSingleProcessOOM, testBoolTrue))
		Expect(podOn.Annotations[AnnotationSpecHash]).To(Equal(podOff.Annotations[AnnotationSpecHash]))
	})

	It("mounts user Secret volumes read-only and rejects devbox-managed Secrets", func() {
		const userSecretName = "hf-token"
		userSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: userSecretName, Namespace: namespace},
			StringData: map[string]string{"token": "hf_example"},
		}
		Expect(k8sClient.Create(ctx, userSecret)).To(Succeed())

		managedSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "internal-creds",
				Namespace: namespace,
				Labels:    map[string]string{LabelManagedBy: ValueManagedBy},
			},
			StringData: map[string]string{"key": "secret"},
		}
		Expect(k8sClient.Create(ctx, managedSecret)).To(Succeed())

		box := newTestDevBox("secret-vol-box", namespace)
		box.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
			Name:      "hf",
			MountPath: "/run/secrets/hf",
			Secret:    &corev1.SecretVolumeSource{SecretName: userSecretName},
		}}
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: box.Name + RootDiskPVCSuffix, Namespace: namespace}}
		pod, err := r.buildPod(ctx, box, pvc, ImageInfo{ImageRef: box.Spec.Image, Digest: testDigest}, false)
		Expect(err).NotTo(HaveOccurred())

		var foundVol, foundMount bool
		for _, v := range pod.Spec.Volumes {
			if v.Name == "hf" && v.Secret != nil && v.Secret.SecretName == userSecretName {
				foundVol = true
			}
		}
		for _, m := range pod.Spec.Containers[0].VolumeMounts {
			if m.Name == "hf" && m.MountPath == "/run/secrets/hf" && m.ReadOnly {
				foundMount = true
			}
		}
		Expect(foundVol).To(BeTrue())
		Expect(foundMount).To(BeTrue())

		// Reject operator-managed secret even without -hostkey/-registry suffix.
		box.Spec.Volumes[0].Secret.SecretName = "internal-creds"
		_, err = r.buildPod(ctx, box, pvc, ImageInfo{ImageRef: box.Spec.Image, Digest: testDigest}, false)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("devbox-managed Secret"))

		// CEL rejects *-hostkey Secret directly at API admission.
		badBox := newTestDevBox("bad-secret-box", namespace)
		badBox.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
			Name:      "stolen",
			MountPath: "/tmp/stolen",
			Secret:    &corev1.SecretVolumeSource{SecretName: "other-hostkey"},
		}}
		Expect(k8sClient.Create(ctx, badBox)).NotTo(Succeed())
	})

	It("provisions a cloned root disk from fromSnapshot and restores a stopped DevBox via RestoreRootDisk", func() {
		snap := &snapshotv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{Name: "golden-snap", Namespace: namespace},
			Spec: snapshotv1.VolumeSnapshotSpec{
				Source: snapshotv1.VolumeSnapshotSource{
					PersistentVolumeClaimName: new("source-pvc"),
				},
			},
		}
		Expect(k8sClient.Create(ctx, snap)).To(Succeed())
		ready := true
		restoreSize := apiresource.MustParse("20Gi")
		snap.Status = &snapshotv1.VolumeSnapshotStatus{
			ReadyToUse:  &ready,
			RestoreSize: &restoreSize,
		}
		Expect(k8sClient.Status().Update(ctx, snap)).To(Succeed())

		// 1. Clone on creation via spec.rootDisk.fromSnapshot.
		cloned := newTestDevBox("cloned-box", namespace)
		cloned.Spec.RootDisk.FromSnapshot = "golden-snap"
		Expect(k8sClient.Create(ctx, cloned)).To(Succeed())
		_, err := reconcileOnce(r, client.ObjectKeyFromObject(cloned))
		Expect(err).NotTo(HaveOccurred())

		pvc := &corev1.PersistentVolumeClaim{}
		pvcKey := types.NamespacedName{Namespace: namespace, Name: cloned.Name + RootDiskPVCSuffix}
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		Expect(pvc.Spec.DataSource).NotTo(BeNil())
		Expect(pvc.Spec.DataSource.Kind).To(Equal("VolumeSnapshot"))
		Expect(pvc.Spec.DataSource.Name).To(Equal("golden-snap"))

		// 2. RestoreRootDisk on a stopped DevBox replaces the PVC with DataSource pointing to the new snapshot.
		snap2 := &snapshotv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{Name: "rollback-snap", Namespace: namespace},
			Spec: snapshotv1.VolumeSnapshotSpec{
				Source: snapshotv1.VolumeSnapshotSource{
					PersistentVolumeClaimName: new("source-pvc"),
				},
			},
		}
		Expect(k8sClient.Create(ctx, snap2)).To(Succeed())
		snap2.Status = &snapshotv1.VolumeSnapshotStatus{
			ReadyToUse:  &ready,
			RestoreSize: &restoreSize,
		}
		Expect(k8sClient.Status().Update(ctx, snap2)).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cloned), cloned)).To(Succeed())
		cloned.Status.Phase = devpilotv1alpha1.PhaseStopped
		Expect(k8sClient.Status().Update(ctx, cloned)).To(Succeed())

		op := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "restore-op", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName:   cloned.Name,
				Type:         devpilotv1alpha1.OperationTypeRestoreRootDisk,
				SnapshotName: "rollback-snap",
			},
		}
		Expect(k8sClient.Create(ctx, op)).To(Succeed())
		_, err = opRec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(op)})
		Expect(err).NotTo(HaveOccurred())

		// In envtest there is no PVC protection controller to clear
		// kubernetes.io/pvc-protection; verify the operation waits cleanly
		// while the old PVC terminates, DevBoxReconciler does not race to
		// recreate an empty claim while RestoreRootDisk is Running, and the
		// restore completes once the old claim is gone.
		terminating := &corev1.PersistentVolumeClaim{}
		if getErr := k8sClient.Get(ctx, pvcKey, terminating); getErr == nil {
			Expect(terminating.DeletionTimestamp.IsZero()).To(BeFalse())
			terminating.Finalizers = nil
			Expect(k8sClient.Update(ctx, terminating)).To(Succeed())

			// Simulate DevBoxReconciler waking up right after old PVC disappears.
			res, recErr := reconcileOnce(r, client.ObjectKeyFromObject(cloned))
			Expect(recErr).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeNumerically(">", 0))
			Expect(k8sClient.Get(ctx, pvcKey, &corev1.PersistentVolumeClaim{})).ToNot(Succeed())

			_, err = opRec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(op)})
			Expect(err).NotTo(HaveOccurred())
		}

		gotOp := &devpilotv1alpha1.DevBoxOperation{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(op), gotOp)).To(Succeed())
		Expect(gotOp.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseSucceeded))

		restoredPVC := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, pvcKey, restoredPVC)).To(Succeed())
		Expect(restoredPVC.Spec.DataSource).NotTo(BeNil())
		Expect(restoredPVC.Spec.DataSource.Name).To(Equal("rollback-snap"))
	})

	It("defers idle shutdown when IdleChecker reports active GPU/CPU workload and stops once idle", func() {
		checker := &fakeIdleChecker{
			result: initroot.IdleCheckResult{
				Active:    true,
				Reason:    "cpu",
				GPUActive: true,
			},
		}
		r.IdleChecker = checker

		box := newTestDevBox("gpu-train-box", namespace)
		box.Spec.Lifecycle.IdleShutdownMinutes = 10
		Expect(k8sClient.Create(ctx, box)).To(Succeed())
		key := client.ObjectKeyFromObject(box)
		_, err := reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix})
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: box.Name + PodSuffix}, pod)).To(Succeed())
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())

		// Backdate segment start past 10m idle threshold.
		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Status.ActiveSegment).NotTo(BeNil())
		box.Status.ActiveSegment.StartTime = metav1.NewTime(timeNow().Add(-15 * time.Minute))
		Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

		// 1. Active GPU workload -> IdleChecker defers shutdown and refreshes last-active.
		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(checker.calls).To(Equal(1))

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))
		Expect(box.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
		Expect(box.Annotations).To(HaveKey(AnnotationLastActive))

		// 2. Backdate annotation and flip checker to idle -> DevBox stops with IdleTimeout.
		box.Annotations[AnnotationLastActive] = timeNow().Add(-15 * time.Minute).Format(time.RFC3339)
		Expect(k8sClient.Update(ctx, box)).To(Succeed())
		checker.result = initroot.IdleCheckResult{Active: false, Reason: "idle"}

		_, err = reconcileOnce(r, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(checker.calls).To(Equal(2))

		Expect(k8sClient.Get(ctx, key, box)).To(Succeed())
		Expect(box.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateStopped))
		Expect(box.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonIdleTimeout))
	})
})
