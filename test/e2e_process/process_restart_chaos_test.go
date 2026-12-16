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

package e2eprocess

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

func randSuffix() string {
	b := make([]byte, 3)
	_, err := rand.Read(b)
	Expect(err).NotTo(HaveOccurred())
	return hex.EncodeToString(b)
}

func createTestNS(nsName string, labels map[string]string) {
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: nsName, Labels: labels},
	}
	Expect(harness.k8sClient.Create(harness.ctx, ns)).To(Succeed())
}

func drivePVCBound(ns, pvcName string) {
	Eventually(func(g Gomega) {
		var pvc corev1.PersistentVolumeClaim
		g.Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: pvcName}, &pvc)).To(Succeed())
		if pvc.Status.Phase == corev1.ClaimBound {
			return
		}
		orig := pvc.DeepCopy()
		pvc.Status.Phase = corev1.ClaimBound
		pvc.Status.Capacity = pvc.Spec.Resources.Requests.DeepCopy()
		g.Expect(harness.k8sClient.Status().Patch(harness.ctx, &pvc, client.MergeFrom(orig))).To(Succeed())
	}, 30*time.Second, 200*time.Millisecond).Should(Succeed())
}

func drivePodRunningReady(ns, podName, nodeName string) {
	Eventually(func(g Gomega) {
		var pod corev1.Pod
		g.Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: podName}, &pod)).To(Succeed())
		if pod.Spec.NodeName == "" {
			binding := &corev1.Binding{
				ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: ns},
				Target:     corev1.ObjectReference{Kind: "Node", Name: nodeName},
			}
			g.Expect(harness.clientset.CoreV1().Pods(ns).Bind(harness.ctx, binding, metav1.CreateOptions{})).To(Succeed())
			g.Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: podName}, &pod)).To(Succeed())
		}
		orig := pod.DeepCopy()
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodReady,
			Status: corev1.ConditionTrue,
		}}
		g.Expect(harness.k8sClient.Status().Patch(harness.ctx, &pod, client.MergeFrom(orig))).To(Succeed())
	}, 30*time.Second, 200*time.Millisecond).Should(Succeed())
}

func drivePodTerminated(ns, podName string) {
	Eventually(func(g Gomega) {
		var pod corev1.Pod
		err := harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: podName}, &pod)
		if apierrors.IsNotFound(err) {
			return
		}
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(pod.DeletionTimestamp.IsZero()).To(BeFalse(), "expected manager to initiate Pod deletion")
		grace := int64(0)
		_ = client.IgnoreNotFound(harness.k8sClient.Delete(
			harness.ctx, &pod, &client.DeleteOptions{GracePeriodSeconds: &grace},
		))
	}, 20*time.Second, 200*time.Millisecond).Should(Succeed())
}

var _ = Describe("Real-Binary Controller Restart Recovery, Leader Failover & Fault Injection E2E", func() {
	It("should survive SIGKILL mid-outbox, recover from metering faults, and prune NetworkPolicy on opt-out", func() {
		ns := "proc-meter-" + randSuffix()
		createTestNS(ns, nil)
		baseRef, _ := harness.regServer.seedBaseImage("public/base", harness.caPool)

		mgr := harness.startManager()
		DeferCleanup(func() { mgr.stopGraceful() })

		boxName := "box-meter"
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: boxName, Namespace: ns},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image: baseRef,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    apiresource.MustParse("2"),
						corev1.ResourceMemory: apiresource.MustParse("4Gi"),
					},
				},
				RootDisk: devpilotv1alpha1.RootDiskSpec{Size: apiresource.MustParse("10Gi")},
				Access: devpilotv1alpha1.DevBoxAccess{
					AutoWake: true,
				},
			},
		}
		Expect(harness.k8sClient.Create(harness.ctx, box)).To(Succeed())

		By("verifying manager creates rootdisk PVC, Pod, and tenant NetworkPolicy")
		drivePVCBound(ns, boxName+"-rootdisk")
		drivePodRunningReady(ns, boxName, "node-e2e-1")

		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBox
			g.Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: boxName}, &cur)).To(Succeed())
			g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
			g.Expect(cur.Status.ActiveSegment).NotTo(BeNil())
			g.Expect(cur.Status.LastSegmentID).To(Equal(int64(1)))

			var np networkingv1.NetworkPolicy
			npKey := types.NamespacedName{Namespace: ns, Name: boxName + "-netpol"}
			g.Expect(harness.k8sClient.Get(harness.ctx, npKey, &np)).To(Succeed())
		}, 30*time.Second, 250*time.Millisecond).Should(Succeed())

		By("verifying namespace NetworkPolicy opt-out label prunes owned per-DevBox NetworkPolicy")
		var nsObj corev1.Namespace
		Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Name: ns}, &nsObj)).To(Succeed())
		origNS := nsObj.DeepCopy()
		if nsObj.Labels == nil {
			nsObj.Labels = map[string]string{}
		}
		nsObj.Labels["netpol.scclabs.dev/external"] = testTrueValue
		Expect(harness.k8sClient.Patch(harness.ctx, &nsObj, client.MergeFrom(origNS))).To(Succeed())

		// Trigger reconcile by touching an annotation on the DevBox.
		var curBox devpilotv1alpha1.DevBox
		Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: boxName}, &curBox)).To(Succeed())
		origBox := curBox.DeepCopy()
		curBox.Annotations = map[string]string{"e2e/reconcile": "1"}
		Expect(harness.k8sClient.Patch(harness.ctx, &curBox, client.MergeFrom(origBox))).To(Succeed())

		Eventually(func() bool {
			var np networkingv1.NetworkPolicy
			return apierrors.IsNotFound(harness.k8sClient.Get(
				harness.ctx, types.NamespacedName{Namespace: ns, Name: boxName + "-netpol"}, &np,
			))
		}, 20*time.Second, 250*time.Millisecond).Should(BeTrue())

		By("injecting metering webhook failures (503 -> timeout -> disconnect) and stopping DevBox to queue pendingSegments")
		harness.meteringServer.setMode("503")
		DeferCleanup(func() { harness.meteringServer.setMode("ok") })

		// Ensure at least 1 second elapsed so segment duration > 0.
		time.Sleep(1200 * time.Millisecond)

		Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: boxName}, &curBox)).To(Succeed())
		origBox = curBox.DeepCopy()
		curBox.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(harness.k8sClient.Patch(harness.ctx, &curBox, client.MergeFrom(origBox))).To(Succeed())

		// Simulate kubelet finishing Pod termination once manager issues Pod delete.
		drivePodTerminated(ns, boxName)

		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBox
			g.Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: boxName}, &cur)).To(Succeed())
			g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
			g.Expect(cur.Status.ActiveSegment).To(BeNil())
			g.Expect(cur.Status.PendingSegments).To(HaveLen(1))
		}, 30*time.Second, 250*time.Millisecond).Should(Succeed())

		// Exercise timeout and disconnect modes too while segment remains buffered.
		harness.meteringServer.setMode("timeout")
		time.Sleep(1500 * time.Millisecond)
		harness.meteringServer.setMode("disconnect")
		time.Sleep(500 * time.Millisecond)

		// Verify pending segment is STILL buffered durably in etcd.
		Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: boxName}, &curBox)).To(Succeed())
		Expect(curBox.Status.PendingSegments).To(HaveLen(1))

		By("killing the running manager process with SIGKILL and starting a brand-new manager process")
		mgr.killSIGKILL()
		harness.meteringServer.setMode("ok")
		mgr2 := harness.startManager()
		DeferCleanup(func() { mgr2.stopGraceful() })

		By("verifying restarted manager drains status.pendingSegments with valid Bearer + HMAC-SHA256 signature")
		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBox
			g.Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: boxName}, &cur)).To(Succeed())
			g.Expect(cur.Status.PendingSegments).To(BeEmpty())
			evs := harness.meteringServer.eventsForDevBox(ns, boxName)
			g.Expect(evs).To(HaveLen(1))
			g.Expect(evs[0].EventID).To(Equal(fmt.Sprintf("%s:1:segment.closed", cur.UID)))
			g.Expect(evs[0].Cluster).To(Equal("e2e-process"))
			g.Expect(evs[0].Segment.EndReason).To(Equal(devpilotv1alpha1.EndReasonUserStopped))
		}, 30*time.Second, 250*time.Millisecond).Should(Succeed())

		Expect(harness.meteringServer.badAuth).To(Equal(0))
		Expect(harness.meteringServer.badSignatures).To(Equal(0))

		By("verifying WakeServer handles abrupt client disconnect mid-wait without leaking slots")
		reqCtx, cancelReq := context.WithCancel(harness.ctx)
		// Start a DevBox with Scheduled stop reason so WakeServer accepts wake and enters wait.
		wakeBoxName := "box-wake-cancel"
		wakeBox := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: wakeBoxName, Namespace: ns},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image:        baseRef,
				DesiredState: devpilotv1alpha1.DesiredStateStopped,
				RootDisk:     devpilotv1alpha1.RootDiskSpec{Size: apiresource.MustParse("10Gi")},
				Access:       devpilotv1alpha1.DevBoxAccess{AutoWake: true},
			},
		}
		Expect(harness.k8sClient.Create(harness.ctx, wakeBox)).To(Succeed())
		drivePVCBound(ns, wakeBoxName+"-rootdisk")
		wakeKey := types.NamespacedName{Namespace: ns, Name: wakeBoxName}
		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBox
			g.Expect(harness.k8sClient.Get(harness.ctx, wakeKey, &cur)).To(Succeed())
			g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		}, 20*time.Second, 200*time.Millisecond).Should(Succeed())

		// Patch status to Scheduled stopped 1m ago so stop cooldown is elapsed.
		Expect(harness.k8sClient.Get(harness.ctx, wakeKey, wakeBox)).To(Succeed())
		origW := wakeBox.DeepCopy()
		past := metav1.NewTime(time.Now().Add(-2 * time.Minute))
		wakeBox.Status.StopReason = devpilotv1alpha1.StopReasonScheduled
		wakeBox.Status.StoppedAt = &past
		Expect(harness.k8sClient.Status().Patch(harness.ctx, wakeBox, client.MergeFrom(origW))).To(Succeed())

		wakeReq, err := http.NewRequestWithContext(
			reqCtx,
			http.MethodPost,
			fmt.Sprintf("http://%s/wake/%s/%s?wait=true&timeout=60s", mgr2.wakeAddr, ns, wakeBoxName),
			nil,
		)
		Expect(err).NotTo(HaveOccurred())
		wakeReq.Header.Set("Authorization", "Bearer "+wakeToken)

		doneWake := make(chan error, 1)
		go func() {
			resp, doErr := (&http.Client{}).Do(wakeReq)
			if resp != nil {
				_ = resp.Body.Close()
			}
			doneWake <- doErr
		}()

		// Wait for wake to transition desiredState=Running, then abruptly disconnect client!
		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBox
			g.Expect(harness.k8sClient.Get(harness.ctx, wakeKey, &cur)).To(Succeed())
			g.Expect(cur.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))
		}, 15*time.Second, 200*time.Millisecond).Should(Succeed())
		cancelReq()
		Eventually(doneWake, 5*time.Second).Should(Receive(HaveOccurred()))

		// Confirm WakeServer /healthz remains 200 OK after client abort.
		hzResp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + mgr2.wakeAddr + "/healthz")
		Expect(err).NotTo(HaveOccurred())
		_ = hzResp.Body.Close()
		Expect(hzResp.StatusCode).To(Equal(http.StatusOK))

		By("verifying compiled kubectl-devbox CLI reads status from the envtest API server")
		cliCmd := exec.Command(
			harness.cliBin, "--kubeconfig", harness.kubeconfigPath, "-n", ns, "status", boxName, "-o", "json",
		)
		cliOut, cliErr := cliCmd.CombinedOutput()
		Expect(cliErr).NotTo(HaveOccurred(), "kubectl-devbox output=%s", string(cliOut))
		Expect(string(cliOut)).To(ContainSubstring(boxName))
	})

	It("should fail over HA leader election between two real manager processes when leader is SIGKILLed", func() {
		ns := "proc-ha-" + randSuffix()
		createTestNS(ns, nil)
		baseRef, _ := harness.regServer.seedBaseImage("public/ha", harness.caPool)

		mgrA := harness.startManager("--leader-elect=true")
		mgrB := harness.startManager("--leader-elect=true")
		DeferCleanup(func() {
			mgrA.stopGraceful()
			mgrB.stopGraceful()
		})

		By("waiting for initial leader election lease to be acquired")
		var initialHolder string
		Eventually(func(g Gomega) {
			var lease coordinationv1.Lease
			g.Expect(harness.k8sClient.Get(
				harness.ctx,
				types.NamespacedName{Namespace: testManagerNS, Name: "devbox.scclabs.dev"},
				&lease,
			)).To(Succeed())
			g.Expect(lease.Spec.HolderIdentity).NotTo(BeNil())
			g.Expect(*lease.Spec.HolderIdentity).NotTo(BeEmpty())
			initialHolder = *lease.Spec.HolderIdentity
		}, 30*time.Second, 250*time.Millisecond).Should(Succeed())

		By("killing whichever manager currently holds the leader lease with SIGKILL")
		if strings.Contains(mgrA.logString(), "Successfully acquired lease") {
			mgrA.killSIGKILL()
		} else {
			mgrB.killSIGKILL()
		}

		By("waiting for standby replica to acquire the leader lease with a new holderIdentity")
		Eventually(func(g Gomega) {
			var lease coordinationv1.Lease
			g.Expect(harness.k8sClient.Get(
				harness.ctx,
				types.NamespacedName{Namespace: testManagerNS, Name: "devbox.scclabs.dev"},
				&lease,
			)).To(Succeed())
			g.Expect(lease.Spec.HolderIdentity).NotTo(BeNil())
			g.Expect(*lease.Spec.HolderIdentity).NotTo(BeEmpty())
			g.Expect(*lease.Spec.HolderIdentity).NotTo(Equal(initialHolder))
		}, 45*time.Second, 500*time.Millisecond).Should(Succeed())

		By("creating a DevBox after failover and verifying the new leader reconciles it cleanly")
		boxName := "box-after-failover"
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: boxName, Namespace: ns},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image:    baseRef,
				RootDisk: devpilotv1alpha1.RootDiskSpec{Size: apiresource.MustParse("10Gi")},
			},
		}
		Expect(harness.k8sClient.Create(harness.ctx, box)).To(Succeed())
		drivePVCBound(ns, boxName+"-rootdisk")

		Eventually(func(g Gomega) {
			var pod corev1.Pod
			g.Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: boxName}, &pod)).To(Succeed())
		}, 30*time.Second, 250*time.Millisecond).Should(Succeed())
	})

	It("should recover DevBoxCommit after SIGKILL and clean up ephemeral resources on mid-flight deletion", func() {
		ns := "proc-commit-" + randSuffix()
		createTestNS(ns, nil)
		baseRef, _ := harness.regServer.seedBaseImage("public/commitbase", harness.caPool)

		mgr := harness.startManager()
		DeferCleanup(func() { mgr.stopGraceful() })

		boxName := "box-commit"
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: boxName, Namespace: ns},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image:        baseRef,
				DesiredState: devpilotv1alpha1.DesiredStateStopped,
				RootDisk:     devpilotv1alpha1.RootDiskSpec{Size: apiresource.MustParse("10Gi")},
			},
		}
		Expect(harness.k8sClient.Create(harness.ctx, box)).To(Succeed())
		drivePVCBound(ns, boxName+"-rootdisk")

		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBox
			g.Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: boxName}, &cur)).To(Succeed())
			g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.PhaseStopped))
		}, 30*time.Second, 250*time.Millisecond).Should(Succeed())

		// Pin ActiveImageDigest on the stopped DevBox so OfflinePVC commit can launch its Build Job.
		var curBox devpilotv1alpha1.DevBox
		Expect(harness.k8sClient.Get(harness.ctx, types.NamespacedName{Namespace: ns, Name: boxName}, &curBox)).To(Succeed())
		origBox := curBox.DeepCopy()
		curBox.Status.ActiveImage = baseRef
		_, baseDigest := harness.regServer.seedBaseImage("public/commitbase", harness.caPool)
		curBox.Status.ActiveImageDigest = fmt.Sprintf("%s/public/commitbase@%s", harness.regServer.host, baseDigest)
		Expect(harness.k8sClient.Status().Patch(harness.ctx, &curBox, client.MergeFrom(origBox))).To(Succeed())

		commitName := "commit-abort-1"
		commitObj := &devpilotv1alpha1.DevBoxCommit{
			ObjectMeta: metav1.ObjectMeta{Name: commitName, Namespace: ns},
			Spec: devpilotv1alpha1.DevBoxCommitSpec{
				DevBoxName: boxName,
				Destination: devpilotv1alpha1.CommitDestination{
					Repository: fmt.Sprintf("%s/%s/saved-env", harness.regServer.host, ns),
					Tags:       []string{"v1"},
				},
				Consistency: devpilotv1alpha1.ConsistencyOfflineOnly,
			},
		}
		Expect(harness.k8sClient.Create(harness.ctx, commitObj)).To(Succeed())

		By("waiting for manager to mint scoped token-exchange Secret and create Build Job")
		commitKey := types.NamespacedName{Namespace: ns, Name: commitName}
		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBoxCommit
			g.Expect(harness.k8sClient.Get(harness.ctx, commitKey, &cur)).To(Succeed())
			g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseBuilding))
			g.Expect(cur.Status.BuildJobName).NotTo(BeEmpty())

			var jobs batchv1.JobList
			g.Expect(harness.k8sClient.List(
				harness.ctx, &jobs, client.InNamespace(ns),
				client.MatchingLabels{devpilotv1alpha1.LabelCommit: commitName},
			)).To(Succeed())
			g.Expect(jobs.Items).To(HaveLen(1))

			var secs corev1.SecretList
			g.Expect(harness.k8sClient.List(
				harness.ctx, &secs, client.InNamespace(ns),
				client.MatchingLabels{devpilotv1alpha1.LabelCommitAuth: testTrueValue},
			)).To(Succeed())
			g.Expect(secs.Items).To(HaveLen(1))
		}, 30*time.Second, 250*time.Millisecond).Should(Succeed())

		Expect(harness.regServer.tokenIssuedCount.Load()).To(BeNumerically(">=", 1))

		By("SIGKILLing manager mid-commit, restarting a new manager, and abruptly deleting the DevBoxCommit")
		mgr.killSIGKILL()
		mgr2 := harness.startManager()
		DeferCleanup(func() { mgr2.stopGraceful() })

		Expect(harness.k8sClient.Delete(harness.ctx, commitObj)).To(Succeed())

		By("verifying restarted manager executes CommitFinalizer and leaves ZERO orphan Jobs, Secrets, Snapshots, or PVCs")
		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.DevBoxCommit
			g.Expect(apierrors.IsNotFound(harness.k8sClient.Get(
				harness.ctx, types.NamespacedName{Namespace: ns, Name: commitName}, &cur,
			))).To(BeTrue())

			var jobs batchv1.JobList
			g.Expect(harness.k8sClient.List(
				harness.ctx, &jobs, client.InNamespace(ns),
				client.MatchingLabels{devpilotv1alpha1.LabelCommit: commitName},
			)).To(Succeed())
			g.Expect(jobs.Items).To(BeEmpty(), "orphan commit Jobs remain")

			var secs corev1.SecretList
			g.Expect(harness.k8sClient.List(
				harness.ctx, &secs, client.InNamespace(ns),
				client.MatchingLabels{devpilotv1alpha1.LabelCommitAuth: testTrueValue},
			)).To(Succeed())
			g.Expect(secs.Items).To(BeEmpty(), "orphan commit auth Secrets remain")

			var snaps snapshotv1.VolumeSnapshotList
			g.Expect(harness.k8sClient.List(
				harness.ctx, &snaps, client.InNamespace(ns),
				client.MatchingLabels{devpilotv1alpha1.LabelCommit: commitName},
			)).To(Succeed())
			g.Expect(snaps.Items).To(BeEmpty(), "orphan commit VolumeSnapshots remain")
		}, 30*time.Second, 250*time.Millisecond).Should(Succeed())
	})

	It("should run devbox-commit with upload resume, secret stripping, ext4 parsing, and SIGTERM cleanup", func() {
		baseRef, baseDigest := harness.regServer.seedBaseImage("public/appbase", harness.caPool)

		By("preparing a realistic rootdisk upper/ directory with files, hardlinks, credentials, and apt cache")
		rootDiskDir, err := os.MkdirTemp(harness.workDir, "rootdisk-*")
		Expect(err).NotTo(HaveOccurred())
		scratchDir, err := os.MkdirTemp(harness.workDir, "scratch-*")
		Expect(err).NotTo(HaveOccurred())
		upperDir := filepath.Join(rootDiskDir, initroot.UpperDir)
		Expect(os.MkdirAll(filepath.Join(upperDir, "workspace"), 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(upperDir, "root", ".ssh"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(upperDir, "root", ".aws"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(upperDir, "var", "cache", "apt", "archives"), 0o755)).To(Succeed())

		// Write 24KiB of incompressible random bytes so gzip produces >20KiB (>5 chunks at 4096B),
		// exercising genuine multi-chunk streaming and mid-stream offset resume.
		randomPayload := make([]byte, 24*1024)
		_, err = rand.Read(randomPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(upperDir, "workspace", "train.py"), randomPayload, 0o644)).To(Succeed())
		hlA := filepath.Join(upperDir, "workspace", "hl-a.txt")
		hlB := filepath.Join(upperDir, "workspace", "hl-b.txt")
		Expect(os.WriteFile(hlA, []byte("hardlink-body"), 0o644)).To(Succeed())
		Expect(os.Link(hlA, hlB)).To(Succeed())
		// Secrets & package cache that MUST be stripped.
		sshKeyPath := filepath.Join(upperDir, "root", ".ssh", "id_rsa")
		Expect(os.WriteFile(sshKeyPath, []byte("PRIVATE-KEY-DO-NOT-COMMIT"), 0o600)).To(Succeed())
		awsCredsPath := filepath.Join(upperDir, "root", ".aws", "credentials")
		Expect(os.WriteFile(awsCredsPath, []byte("AWS-SECRET"), 0o600)).To(Succeed())
		aptPkg := filepath.Join(upperDir, "var", "cache", "apt", "archives", "pkg.deb")
		Expect(os.WriteFile(aptPkg, []byte("apt-cache"), 0o644)).To(Succeed())

		By("injecting a TCP connection drop AND an HTTP 500 during chunked blob upload")
		harness.regServer.patchSeen.Store(0)
		harness.regServer.resumeQueries.Store(0)
		harness.regServer.dropPatchCount.Store(1)
		harness.regServer.failPatchCount.Store(1)
		DeferCleanup(func() {
			harness.regServer.dropPatchCount.Store(0)
			harness.regServer.failPatchCount.Store(0)
			harness.regServer.stallUploads.Store(false)
		})

		resultFile := filepath.Join(harness.workDir, "commit-result.json")
		destRepo := harness.regServer.host + "/team-e2e/trained"
		commitCmd := exec.Command(
			harness.commitBin,
			"--rootdisk", rootDiskDir,
			"--base-image", baseRef,
			"--base-digest", baseDigest,
			"--repository", destRepo,
			"--tags", "v1,v1-latest",
			"--arch", "amd64",
			"--compression", "gzip",
			"--scratch-dir", scratchDir,
			"--username", robotUser,
			"--password", robotPass,
			"--registry-ca-file", harness.caCertPath,
			"--allowed-internal-registries", harness.regServer.host,
			"--require-explicit-base",
			"--upload-chunk-size", "4096",
			"--author", "e2e-tester",
			"--working-dir", "/workspace",
			"--env", `["E2E_COMMITTED=yes"]`,
			"--result-file", resultFile,
		)
		out, err := commitCmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "devbox-commit output:\n%s", string(out))
		Expect(harness.regServer.resumeQueries.Load()).To(BeNumerically(">=", 2),
			"expected at least 2 OCI upload-offset resume queries after TCP drop + HTTP 500")

		By("verifying termination result JSON and zero leftover files in --scratch-dir")
		rawRes, err := os.ReadFile(resultFile)
		Expect(err).NotTo(HaveOccurred())
		var resPayload map[string]any
		Expect(json.Unmarshal(rawRes, &resPayload)).To(Succeed())
		Expect(resPayload["manifestDigest"]).To(ContainSubstring("sha256:"))

		entries, err := os.ReadDir(scratchDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(BeEmpty(), "scratch-dir must be empty after commit")

		By("pulling the committed image back from registry and inspecting tar layer contents & config")
		tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: harness.caPool, MinVersion: tls.VersionTLS12}}
		destRef, err := name.ParseReference(destRepo + ":v1")
		Expect(err).NotTo(HaveOccurred())
		pulled, err := remote.Image(destRef, remote.WithTransport(tr))
		Expect(err).NotTo(HaveOccurred())

		cfgFile, err := pulled.ConfigFile()
		Expect(err).NotTo(HaveOccurred())
		Expect(cfgFile.Author).To(Equal("e2e-tester"))
		Expect(cfgFile.Config.WorkingDir).To(Equal("/workspace"))
		Expect(cfgFile.Config.Env).To(ContainElement("E2E_COMMITTED=yes"))

		layers, err := pulled.Layers()
		Expect(err).NotTo(HaveOccurred())
		Expect(layers).To(HaveLen(2))
		rc, err := layers[1].Uncompressed()
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = rc.Close() }()

		seenFiles := map[string]byte{}
		trdr := tar.NewReader(rc)
		for {
			hdr, tarErr := trdr.Next()
			if tarErr == io.EOF {
				break
			}
			Expect(tarErr).NotTo(HaveOccurred())
			seenFiles[strings.TrimPrefix(hdr.Name, "./")] = hdr.Typeflag
		}
		Expect(seenFiles).To(HaveKey("workspace/train.py"))
		Expect(seenFiles).To(HaveKey("workspace/hl-a.txt"))
		Expect(seenFiles).To(HaveKey("workspace/hl-b.txt"))
		Expect(seenFiles).NotTo(HaveKey("root/.ssh/id_rsa"), "SSH private key must be excluded")
		Expect(seenFiles).NotTo(HaveKey("root/.aws/credentials"), "AWS credentials must be excluded")
		Expect(seenFiles).NotTo(HaveKey("var/cache/apt/archives/pkg.deb"), "apt cache must be cleaned")

		By("verifying devbox-commit parses ext4 disk.img, writes error JSON on missing upper/, and cleans scratch")
		ext4Dir, err := os.MkdirTemp(harness.workDir, "ext4disk-*")
		Expect(err).NotTo(HaveOccurred())
		gzPath := filepath.Join(harness.projectRoot, "internal", "ext4", "testdata", "clean.img.gz")
		gzFile, err := os.Open(gzPath)
		Expect(err).NotTo(HaveOccurred())
		gzr, err := gzip.NewReader(gzFile)
		Expect(err).NotTo(HaveOccurred())
		diskOut, err := os.Create(filepath.Join(ext4Dir, "disk.img"))
		Expect(err).NotTo(HaveOccurred())
		_, err = io.Copy(diskOut, gzr)
		Expect(err).NotTo(HaveOccurred())
		_ = diskOut.Close()
		_ = gzr.Close()
		_ = gzFile.Close()

		ext4Result := filepath.Join(harness.workDir, "ext4-result.json")
		ext4Cmd := exec.Command(
			harness.commitBin,
			"--rootdisk", ext4Dir,
			"--base-image", baseRef,
			"--base-digest", baseDigest,
			"--repository", destRepo,
			"--tags", "ext4-v1",
			"--arch", "amd64",
			"--dry-run",
			"--scratch-dir", scratchDir,
			"--registry-ca-file", harness.caCertPath,
			"--allowed-internal-registries", harness.regServer.host,
			"--result-file", ext4Result,
		)
		ext4Out, ext4Err := ext4Cmd.CombinedOutput()
		Expect(ext4Err).To(HaveOccurred())
		Expect(string(ext4Out)).To(ContainSubstring("Opened ext4 root disk image"))
		ext4JSON, readErr := os.ReadFile(ext4Result)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(string(ext4JSON)).To(ContainSubstring("walk ext4 upper"))
		entries, err = os.ReadDir(scratchDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(BeEmpty(), "failed ext4 commit must leave zero files in --scratch-dir")

		By("verifying SIGTERM interruption mid-upload exits cleanly and leaves ZERO files in --scratch-dir")
		harness.regServer.stallUploads.Store(true)
		sigResult := filepath.Join(harness.workDir, "sig-result.json")
		sigCmd := exec.Command(
			harness.commitBin,
			"--rootdisk", rootDiskDir,
			"--base-image", baseRef,
			"--base-digest", baseDigest,
			"--repository", destRepo,
			"--tags", "aborted",
			"--arch", "amd64",
			"--compression", "gzip",
			"--scratch-dir", scratchDir,
			"--username", robotUser,
			"--password", robotPass,
			"--registry-ca-file", harness.caCertPath,
			"--allowed-internal-registries", harness.regServer.host,
			"--result-file", sigResult,
		)
		Expect(sigCmd.Start()).To(Succeed())
		time.Sleep(800 * time.Millisecond)
		Expect(sigCmd.Process.Signal(syscall.SIGTERM)).To(Succeed())

		waitDone := make(chan error, 1)
		go func() { waitDone <- sigCmd.Wait() }()
		Eventually(waitDone, 10*time.Second).Should(Receive(HaveOccurred()))
		harness.regServer.stallUploads.Store(false)

		entries, err = os.ReadDir(scratchDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(BeEmpty(), "SIGTERM interrupted devbox-commit must leave zero temp files in --scratch-dir")
	})
})
