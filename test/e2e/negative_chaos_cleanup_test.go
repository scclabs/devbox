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
	"fmt"
	"strings"
	"sync"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

var _ = Describe("Negative Inputs, Concurrency Conflicts, Dependency Failures & Interruption Cleanup", func() {
	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			env.dumpNamespaceDiagnostics(env.testNS)
		}
	})

	Context("Admission Validation Matrix (CRD CEL & Validating Webhooks)", func() {
		It("should reject all invalid DevBox specs at admission time", func() {
			_, validPubKey := generateSSHKeyPair()
			zeroLimit := apiresource.MustParse("0")
			_ = zeroLimit

			type badCase struct {
				desc      string
				needsHook bool
				mutate    func(*devpilotv1alpha1.DevBox)
			}

			cases := []badCase{
				{
					desc: "missing both image and templateRef",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Image = ""
						b.Spec.TemplateRef = nil
					},
				},
				{
					desc:      "invalid DNS-1035 name starting with digit",
					needsHook: true,
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Name = "1invalid-" + randomHex(2)
					},
				},
				{
					desc: "forbidden DEVBOX_ env variable",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Env = []corev1.EnvVar{{Name: "DEVBOX_HACK", Value: "1"}}
					},
				},
				{
					desc: "forbidden LD_PRELOAD env variable",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Env = []corev1.EnvVar{{Name: "LD_PRELOAD", Value: "/tmp/evil.so"}}
					},
				},
				{
					desc: "forbidden NVIDIA_ env variable",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Env = []corev1.EnvVar{{Name: "NVIDIA_VISIBLE_DEVICES", Value: "all"}}
					},
				},
				{
					desc: "envFrom referencing managed -hostkey Secret",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.EnvFrom = []corev1.EnvFromSource{{
							SecretRef: &corev1.SecretEnvSource{
								LocalObjectReference: corev1.LocalObjectReference{Name: "other-hostkey"},
							},
						}}
					},
				},
				{
					desc: "envFrom with reserved DEVBOX_ prefix",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.EnvFrom = []corev1.EnvFromSource{{
							Prefix:       "DEVBOX_",
							ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm"}},
						}}
					},
				},
				{
					desc: "wildcard Exists toleration with empty key",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
					},
				},
				{
					desc: "control-plane toleration",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Tolerations = []corev1.Toleration{{
							Key:      "node-role.kubernetes.io/control-plane",
							Operator: corev1.TolerationOpExists,
						}}
					},
				},
				{
					desc: "volume using reserved name rootdisk",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
							Name:      "rootdisk",
							EmptyDir:  &corev1.EmptyDirVolumeSource{},
							MountPath: dataMountPath,
						}}
					},
				},
				{
					desc: "volume shadowing operator path /mnt/.devbox-rootdisk",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
							Name:      "shadow",
							EmptyDir:  &corev1.EmptyDirVolumeSource{},
							MountPath: "/mnt/.devbox-rootdisk",
						}}
					},
				},
				{
					desc: "volume shadowing /etc/profile.d",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
							Name:      "shadow-prof",
							EmptyDir:  &corev1.EmptyDirVolumeSource{},
							MountPath: "/etc/profile.d",
						}}
					},
				},
				{
					desc: "volume subPath path traversal",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
							Name:      "trav",
							ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm"}},
							MountPath: dataMountPath,
							SubPath:   "../escape",
						}}
					},
				},
				{
					desc: "volume referencing managed -rootdisk PVC",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
							Name:                  "steal",
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "victim-rootdisk"},
							MountPath:             dataMountPath,
						}}
					},
				},
				{
					desc: "volume Memory emptyDir without sizeLimit",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
							Name:      "unbounded",
							EmptyDir:  &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory},
							MountPath: "/ram",
						}}
					},
				},
				{
					desc: "relative workingDir",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.WorkingDir = "relative/path"
					},
				},
				{
					desc:      "SSH authorizedKey with command= option",
					needsHook: true,
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{
							AuthorizedKeys: []string{`command="/bin/id" ` + validPubKey},
						}
					},
				},
				{
					desc: "port 22 collision when SSH is enabled",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{validPubKey}}
						b.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{Name: "alt", Port: 22}}
					},
				},
				{
					desc: "reserved port name ssh",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{Name: "ssh", Port: 2222}}
					},
				},
				{
					desc: "auth on TCP port",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{
							Name:     "raw",
							Port:     9000,
							Protocol: devpilotv1alpha1.PortProtocolTCP,
							Auth:     &devpilotv1alpha1.DevBoxPortAuth{Mode: devpilotv1alpha1.PortAuthModeBearer},
						}}
					},
				},
				{
					desc: "readinessProbe with non-empty host (SSRF protection)",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
							HTTPGet: &corev1.HTTPGetAction{
								Host: loopbackIP,
								Path: "/healthz",
								Port: intstr.FromInt32(8080),
							},
						}
					},
				},
				{
					desc: "startupProbe with successThreshold != 1",
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.StartupProbe = &devpilotv1alpha1.DevBoxProbe{
							TCPSocket:        &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)},
							SuccessThreshold: 2,
						}
					},
				},
				{
					desc:      "invalid cron schedule expression",
					needsHook: true,
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Lifecycle.Schedule = &devpilotv1alpha1.DevBoxSchedule{StartCron: "not-a-cron"}
					},
				},
				{
					desc:      "invalid IANA timeZone Local",
					needsHook: true,
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Lifecycle.Schedule = &devpilotv1alpha1.DevBoxSchedule{
							StopCron: "0 22 * * *",
							TimeZone: "Local",
						}
					},
				},
			}

			if env.maxIdleMinutes > 0 {
				cases = append(cases, badCase{
					desc:      "idleShutdownMinutes exceeding cluster max",
					needsHook: true,
					mutate: func(b *devpilotv1alpha1.DevBox) {
						b.Spec.Lifecycle.IdleShutdownMinutes = env.maxIdleMinutes + 100
					},
				})
			}

			for i, tc := range cases {
				if tc.needsHook && !env.hasWebhooks {
					continue
				}
				box := env.newMinimalDevBox(fmt.Sprintf("e2e-bad-%d-%s", i, randomHex(2)))
				tc.mutate(box)
				err := env.k8sClient.Create(env.ctx, box)
				if err == nil {
					_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, box))
				}
				Expect(err).To(HaveOccurred(), "case %q should have been rejected at admission", tc.desc)
			}
		})

		It("should reject invalid DevBoxTemplate, DevBoxOperation, and DevBoxCommit specs", func() {
			if env.hasWebhooks {
				By("verifying DevBoxTemplate validating webhook rejects invalid defaults")
				badTpl := &devpilotv1alpha1.DevBoxTemplate{
					ObjectMeta: metav1.ObjectMeta{Name: "devbox-e2e-badtpl-" + randomHex(3)},
					Spec: devpilotv1alpha1.DevBoxTemplateSpec{
						Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
							ReadinessProbe: &devpilotv1alpha1.DevBoxProbe{
								TCPSocket: &corev1.TCPSocketAction{Host: loopbackIP, Port: intstr.FromInt32(8080)},
							},
						},
					},
				}
				err := env.k8sClient.Create(env.ctx, badTpl)
				if err == nil {
					_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, badTpl))
				}
				Expect(err).To(HaveOccurred(), "DevBoxTemplate with SSRF probe host must be rejected")
			}

			By("verifying DevBoxOperation CEL rules reject cross-field violations")
			badOps := []devpilotv1alpha1.DevBoxOperationSpec{
				{DevBoxName: dummyDevBoxName, Type: devpilotv1alpha1.OperationTypeRestart, TargetImage: env.baseImage},
				{DevBoxName: dummyDevBoxName, Type: devpilotv1alpha1.OperationTypeRestoreRootDisk},
				{
					DevBoxName:  dummyDevBoxName,
					Type:        devpilotv1alpha1.OperationTypeResetRootDisk,
					Consistency: devpilotv1alpha1.ConsistencySync,
				},
			}
			for i, spec := range badOps {
				op := &devpilotv1alpha1.DevBoxOperation{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("e2e-badop-%d-%s", i, randomHex(2)), Namespace: env.testNS},
					Spec:       spec,
				}
				err := env.k8sClient.Create(env.ctx, op)
				if err == nil {
					_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, op))
				}
				Expect(err).To(HaveOccurred(), "bad DevBoxOperation #%d must be rejected", i)
			}

			By("verifying DevBoxCommit CEL rules reject invalid destinations, Freeze+Rebase, and forbidden env")
			const dummyRepo = "registry.example.com/team/app"
			badCommits := []devpilotv1alpha1.DevBoxCommitSpec{
				{
					DevBoxName:  dummyDevBoxName,
					Destination: devpilotv1alpha1.CommitDestination{Repository: dummyRepo + ":v1", Tags: []string{"v1"}},
				},
				{
					DevBoxName:   dummyDevBoxName,
					Destination:  devpilotv1alpha1.CommitDestination{Repository: dummyRepo, Tags: []string{"v1"}},
					Consistency:  devpilotv1alpha1.ConsistencyFreeze,
					RebaseDevBox: true,
				},
				{
					DevBoxName:  dummyDevBoxName,
					Destination: devpilotv1alpha1.CommitDestination{Repository: dummyRepo, Tags: []string{"v1"}},
					Changes: &devpilotv1alpha1.CommitChanges{
						Env: []devpilotv1alpha1.NameValue{{Name: "LD_PRELOAD", Value: "/x.so"}},
					},
				},
			}
			for i, spec := range badCommits {
				c := &devpilotv1alpha1.DevBoxCommit{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("e2e-badc-%d-%s", i, randomHex(2)), Namespace: env.testNS},
					Spec:       spec,
				}
				err := env.k8sClient.Create(env.ctx, c)
				if err == nil {
					_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, c))
				}
				Expect(err).To(HaveOccurred(), "bad DevBoxCommit #%d must be rejected", i)
			}
		})
	})

	Context("Confused-Deputy Ownership Protection & Immutability", func() {
		It("should refuse to adopt or delete pre-existing foreign PVC and Service", func() {
			pvcBoxName := "e2e-ownpvc-" + randomHex(3)
			foreignPVCName := pvcBoxName + "-rootdisk"

			By("pre-creating a foreign unowned PVC with the same name as a DevBox rootdisk")
			sc := env.defaultRootSC
			foreignPVC := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: foreignPVCName, Namespace: env.testNS},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: apiresource.MustParse("1Gi")},
					},
				},
			}
			if sc != "" {
				foreignPVC.Spec.StorageClassName = &sc
			}
			Expect(env.k8sClient.Create(env.ctx, foreignPVC)).To(Succeed())
			DeferCleanup(func() {
				env.forceDeleteDevBox(env.testNS, pvcBoxName)
				_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, foreignPVC))
			})

			box := env.newMinimalDevBox(pvcBoxName)
			Expect(env.k8sClient.Create(env.ctx, box)).To(Succeed())

			By("verifying DevBox enters Failed with ResourceConflict rather than adopting the foreign PVC")
			pvcBoxKey := types.NamespacedName{Namespace: env.testNS, Name: pvcBoxName}
			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.DevBox
				g.Expect(env.k8sClient.Get(env.ctx, pvcBoxKey, &cur)).To(Succeed())
				g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
				cond := meta.FindStatusCondition(cur.Status.Conditions, devpilotv1alpha1.ConditionReady)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Reason).To(Equal("ResourceConflict"))
			}, shortTimeout, pollInterval).Should(Succeed())

			By("deleting DevBox and verifying the foreign PVC was NEVER touched or deleted")
			env.forceDeleteDevBox(env.testNS, pvcBoxName)
			var stillThere corev1.PersistentVolumeClaim
			foreignPVCKey := types.NamespacedName{Namespace: env.testNS, Name: foreignPVCName}
			Expect(env.k8sClient.Get(env.ctx, foreignPVCKey, &stillThere)).To(Succeed())
			Expect(stillThere.OwnerReferences).To(BeEmpty())

			By("pre-creating a foreign unowned Service and verifying DevBox refuses to hijack or delete it")
			svcBoxName := "e2e-ownsvc-" + randomHex(3)
			foreignSvc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: svcBoxName, Namespace: env.testNS},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{{Name: "http", Port: 80}},
				},
			}
			Expect(env.k8sClient.Create(env.ctx, foreignSvc)).To(Succeed())
			DeferCleanup(func() {
				env.forceDeleteDevBox(env.testNS, svcBoxName)
				_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, foreignSvc))
			})

			_, pubKey := generateSSHKeyPair()
			svcBox := env.newMinimalDevBox(svcBoxName)
			svcBox.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{pubKey}}
			Expect(env.k8sClient.Create(env.ctx, svcBox)).To(Succeed())

			svcBoxKey := types.NamespacedName{Namespace: env.testNS, Name: svcBoxName}
			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.DevBox
				g.Expect(env.k8sClient.Get(env.ctx, svcBoxKey, &cur)).To(Succeed())
				g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
			}, shortTimeout, pollInterval).Should(Succeed())

			env.forceDeleteDevBox(env.testNS, svcBoxName)
			var svcStillThere corev1.Service
			Expect(env.k8sClient.Get(env.ctx, svcBoxKey, &svcStillThere)).To(Succeed())
			Expect(svcStillThere.OwnerReferences).To(BeEmpty())
		})
	})

	Context("Concurrency, Immutability, Precondition Isolation & Commit Failure/Interruption Cleanup", Ordered, func() {
		var boxName string

		BeforeAll(func() {
			env.requireOverlayNRI()
			boxName = "e2e-chaos-" + randomHex(3)
			box := env.newMinimalDevBox(boxName)
			Expect(env.k8sClient.Create(env.ctx, box)).To(Succeed())
			env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
		})

		AfterAll(func() {
			if env != nil && boxName != "" {
				env.forceDeleteDevBox(env.testNS, boxName)
				env.assertNoDevBoxOrphans(env.testNS, boxName)
			}
		})

		It("should reject shrinking rootDisk.size and mutating pinned spec.image or storageClassName", func() {
			var cur devpilotv1alpha1.DevBox
			Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur)).To(Succeed())

			By("verifying shrinking rootDisk.size is rejected by CEL")
			shrink := cur.DeepCopy()
			shrink.Spec.RootDisk.Size = apiresource.MustParse("1Gi")
			Expect(env.k8sClient.Update(env.ctx, shrink)).To(HaveOccurred())

			if env.hasWebhooks {
				By("verifying changing spec.image while activeImageDigest is pinned is rejected by Webhook")
				imgMut := cur.DeepCopy()
				imgMut.Spec.Image = env.rebaseImage
				Expect(env.k8sClient.Update(env.ctx, imgMut)).To(HaveOccurred())

				By("verifying changing rootDisk.storageClassName while PVC exists is rejected by Webhook")
				scMut := cur.DeepCopy()
				scMut.Spec.RootDisk.StorageClassName = "nonexistent-other-sc"
				Expect(env.k8sClient.Update(env.ctx, scMut)).To(HaveOccurred())
			}
		})

		It("should isolate failed DevBoxOperation preconditions and handle concurrent patches", func() {
			By("running ResetRootDisk against a Running DevBox -> Failed (DevBoxNotStopped) without hurting DevBox")
			badReset := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: boxName + "-bad-reset", Namespace: env.testNS},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName: boxName,
					Type:       devpilotv1alpha1.OperationTypeResetRootDisk,
				},
			}
			Expect(env.k8sClient.Create(env.ctx, badReset)).To(Succeed())
			failedReset := env.waitForOperationTerminal(
				env.testNS, badReset.Name, devpilotv1alpha1.OperationPhaseFailed, shortTimeout,
			)
			cond := meta.FindStatusCondition(failedReset.Status.Conditions, devpilotv1alpha1.ConditionReady)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("DevBoxNotStopped"))

			By("verifying DevBoxOperation.spec immutability rejects updates")
			mutOp := failedReset.DeepCopy()
			mutOp.Spec.Type = devpilotv1alpha1.OperationTypeRestart
			Expect(env.k8sClient.Update(env.ctx, mutOp)).To(HaveOccurred())

			By("verifying DevBoxOperation targeting a nonexistent DevBox fails with DevBoxNotFound")
			missingOp := &devpilotv1alpha1.DevBoxOperation{
				ObjectMeta: metav1.ObjectMeta{Name: boxName + "-missing-op", Namespace: env.testNS},
				Spec: devpilotv1alpha1.DevBoxOperationSpec{
					DevBoxName: "does-not-exist-box",
					Type:       devpilotv1alpha1.OperationTypeRestart,
				},
			}
			Expect(env.k8sClient.Create(env.ctx, missingOp)).To(Succeed())
			failedMissing := env.waitForOperationTerminal(
				env.testNS, missingOp.Name, devpilotv1alpha1.OperationPhaseFailed, shortTimeout,
			)
			cond = meta.FindStatusCondition(failedMissing.Status.Conditions, devpilotv1alpha1.ConditionReady)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("DevBoxNotFound"))

			if env.hasSnapshots {
				By("verifying Snapshot operation fails with SnapshotAlreadyExists if a foreign VolumeSnapshot has the same name")
				foreignSnapName := boxName + "-foreign-snap"
				foreignSnap := &snapshotv1.VolumeSnapshot{
					ObjectMeta: metav1.ObjectMeta{Name: foreignSnapName, Namespace: env.testNS},
					Spec: snapshotv1.VolumeSnapshotSpec{
						Source: snapshotv1.VolumeSnapshotSource{
							PersistentVolumeClaimName: new("nonexistent-pvc"),
						},
					},
				}
				Expect(env.k8sClient.Create(env.ctx, foreignSnap)).To(Succeed())
				DeferCleanup(func() {
					_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, foreignSnap))
				})

				dupSnapOp := &devpilotv1alpha1.DevBoxOperation{
					ObjectMeta: metav1.ObjectMeta{Name: boxName + "-dup-snap", Namespace: env.testNS},
					Spec: devpilotv1alpha1.DevBoxOperationSpec{
						DevBoxName:   boxName,
						Type:         devpilotv1alpha1.OperationTypeSnapshot,
						SnapshotName: foreignSnapName,
					},
				}
				Expect(env.k8sClient.Create(env.ctx, dupSnapOp)).To(Succeed())
				failedDup := env.waitForOperationTerminal(
					env.testNS, dupSnapOp.Name, devpilotv1alpha1.OperationPhaseFailed, shortTimeout,
				)
				cond = meta.FindStatusCondition(failedDup.Status.Conditions, devpilotv1alpha1.ConditionReady)
				Expect(cond).NotTo(BeNil())
				Expect(cond.Reason).To(Equal("SnapshotAlreadyExists"))
			}

			By("confirming target DevBox remained Running and Ready throughout all failed operations")
			env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseRunning, true, shortTimeout)

			By("applying 6 concurrent optimistic-concurrency annotation patches to the same DevBox")
			var wg sync.WaitGroup
			patchErrs := make([]error, 6)
			for i := range 6 {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					patchErrs[idx] = retry.RetryOnConflict(retry.DefaultRetry, func() error {
						var cur devpilotv1alpha1.DevBox
						if err := env.k8sClient.Get(
							env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur,
						); err != nil {
							return err
						}
						orig := cur.DeepCopy()
						if cur.Annotations == nil {
							cur.Annotations = map[string]string{}
						}
						cur.Annotations[fmt.Sprintf("e2e.devbox.scclabs.dev/k-%d", idx)] = "ok"
						return env.k8sClient.Patch(env.ctx, &cur, client.MergeFrom(orig))
					})
				}(i)
			}
			wg.Wait()
			for i := range 6 {
				Expect(patchErrs[i]).NotTo(HaveOccurred(), "concurrent patch #%d failed", i)
			}

			var cur devpilotv1alpha1.DevBox
			Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur)).To(Succeed())
			for i := range 6 {
				Expect(cur.Annotations).To(HaveKeyWithValue(fmt.Sprintf("e2e.devbox.scclabs.dev/k-%d", i), "ok"))
			}
		})

		It("should handle DevBoxCommit failures, immutability, and mid-flight deletion cleanup", func() {
			allowedRepo := fmt.Sprintf("cr.dev1.bz1.paratera.com:7443/%s/e2e-img", env.testNS)
			if env.commitAllowedRepo != "" {
				firstPrefix, _, _ := strings.Cut(env.commitAllowedRepo, ",")
				firstPrefix = strings.ReplaceAll(strings.TrimSpace(firstPrefix), "{namespace}", env.testNS)
				allowedRepo = strings.TrimRight(firstPrefix, "/") + "/e2e-img"
			}

			By("1. Forbidden destination repository -> Failed (RepositoryForbidden) + zero orphans")
			if env.commitAllowedRepo != "" {
				forbidName := boxName + "-c-forbid"
				forbidCommit := &devpilotv1alpha1.DevBoxCommit{
					ObjectMeta: metav1.ObjectMeta{Name: forbidName, Namespace: env.testNS},
					Spec: devpilotv1alpha1.DevBoxCommitSpec{
						DevBoxName:  boxName,
						Destination: devpilotv1alpha1.CommitDestination{Repository: "evil.example.com/other/img", Tags: []string{"v1"}},
					},
				}
				Expect(env.k8sClient.Create(env.ctx, forbidCommit)).To(Succeed())
				DeferCleanup(func() { _ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, forbidCommit)) })

				forbidKey := types.NamespacedName{Namespace: env.testNS, Name: forbidName}
				Eventually(func(g Gomega) {
					var cur devpilotv1alpha1.DevBoxCommit
					g.Expect(env.k8sClient.Get(env.ctx, forbidKey, &cur)).To(Succeed())
					g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
					cond := meta.FindStatusCondition(cur.Status.Conditions, devpilotv1alpha1.ConditionReady)
					g.Expect(cond).NotTo(BeNil())
					g.Expect(cond.Reason).To(Equal("RepositoryForbidden"))
				}, shortTimeout, pollInterval).Should(Succeed())

				// Also verify DevBoxCommit.spec immutability.
				var curCommit devpilotv1alpha1.DevBoxCommit
				Expect(env.k8sClient.Get(env.ctx, forbidKey, &curCommit)).To(Succeed())
				mut := curCommit.DeepCopy()
				mut.Spec.Destination.Tags = []string{"v2"}
				Expect(env.k8sClient.Update(env.ctx, mut)).To(HaveOccurred())

				env.assertNoCommitOrphans(env.testNS, forbidName)
			}

			By("2. Non-existent DevBox -> Failed (DevBoxNotFound) + zero orphans")
			missingName := boxName + "-c-missing"
			missingCommit := &devpilotv1alpha1.DevBoxCommit{
				ObjectMeta: metav1.ObjectMeta{Name: missingName, Namespace: env.testNS},
				Spec: devpilotv1alpha1.DevBoxCommitSpec{
					DevBoxName:  "nonexistent-devbox",
					Destination: devpilotv1alpha1.CommitDestination{Repository: allowedRepo, Tags: []string{"v1"}},
				},
			}
			Expect(env.k8sClient.Create(env.ctx, missingCommit)).To(Succeed())
			DeferCleanup(func() { _ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, missingCommit)) })

			missingKey := types.NamespacedName{Namespace: env.testNS, Name: missingName}
			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.DevBoxCommit
				g.Expect(env.k8sClient.Get(env.ctx, missingKey, &cur)).To(Succeed())
				g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
				cond := meta.FindStatusCondition(cur.Status.Conditions, devpilotv1alpha1.ConditionReady)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Reason).To(Equal("DevBoxNotFound"))
			}, shortTimeout, pollInterval).Should(Succeed())
			env.assertNoCommitOrphans(env.testNS, missingName)

			By("3. Freeze consistency on non-freeze CSI driver (block-nvme) -> Failed (FreezeUnsupported)")
			freezeName := boxName + "-c-freeze"
			freezeCommit := &devpilotv1alpha1.DevBoxCommit{
				ObjectMeta: metav1.ObjectMeta{Name: freezeName, Namespace: env.testNS},
				Spec: devpilotv1alpha1.DevBoxCommitSpec{
					DevBoxName:  boxName,
					Destination: devpilotv1alpha1.CommitDestination{Repository: allowedRepo, Tags: []string{"v1"}},
					Consistency: devpilotv1alpha1.ConsistencyFreeze,
				},
			}
			Expect(env.k8sClient.Create(env.ctx, freezeCommit)).To(Succeed())
			DeferCleanup(func() { _ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, freezeCommit)) })

			freezeKey := types.NamespacedName{Namespace: env.testNS, Name: freezeName}
			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.DevBoxCommit
				g.Expect(env.k8sClient.Get(env.ctx, freezeKey, &cur)).To(Succeed())
				g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
				cond := meta.FindStatusCondition(cur.Status.Conditions, devpilotv1alpha1.ConditionReady)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Reason).To(Equal("FreezeUnsupported"))
			}, shortTimeout, pollInterval).Should(Succeed())
			env.assertNoCommitOrphans(env.testNS, freezeName)

			By("4. rebaseDevBox=true on Running DevBox -> Failed (RebaseOnLiveCommit)")
			rebaseLiveName := boxName + "-c-rebaselive"
			rebaseLive := &devpilotv1alpha1.DevBoxCommit{
				ObjectMeta: metav1.ObjectMeta{Name: rebaseLiveName, Namespace: env.testNS},
				Spec: devpilotv1alpha1.DevBoxCommitSpec{
					DevBoxName:   boxName,
					Destination:  devpilotv1alpha1.CommitDestination{Repository: allowedRepo, Tags: []string{"v1"}},
					Consistency:  devpilotv1alpha1.ConsistencySync,
					RebaseDevBox: true,
				},
			}
			Expect(env.k8sClient.Create(env.ctx, rebaseLive)).To(Succeed())
			DeferCleanup(func() { _ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, rebaseLive)) })

			rebaseLiveKey := types.NamespacedName{Namespace: env.testNS, Name: rebaseLiveName}
			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.DevBoxCommit
				g.Expect(env.k8sClient.Get(env.ctx, rebaseLiveKey, &cur)).To(Succeed())
				g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
				cond := meta.FindStatusCondition(cur.Status.Conditions, devpilotv1alpha1.ConditionReady)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Reason).To(Equal("RebaseOnLiveCommit"))
			}, shortTimeout, pollInterval).Should(Succeed())
			env.assertNoCommitOrphans(env.testNS, rebaseLiveName)

			By("5. Mid-flight interruption: create pending OfflineOnly commit + online Sync commit and delete abruptly")
			pendingName := boxName + "-c-abort-pending"
			pendingCommit := &devpilotv1alpha1.DevBoxCommit{
				ObjectMeta: metav1.ObjectMeta{Name: pendingName, Namespace: env.testNS},
				Spec: devpilotv1alpha1.DevBoxCommitSpec{
					DevBoxName:  boxName,
					Destination: devpilotv1alpha1.CommitDestination{Repository: allowedRepo, Tags: []string{"v1"}},
					Consistency: devpilotv1alpha1.ConsistencyOfflineOnly,
				},
			}
			Expect(env.k8sClient.Create(env.ctx, pendingCommit)).To(Succeed())

			pendingKey := types.NamespacedName{Namespace: env.testNS, Name: pendingName}
			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.DevBoxCommit
				g.Expect(env.k8sClient.Get(env.ctx, pendingKey, &cur)).To(Succeed())
				g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhasePending))
				g.Expect(cur.Finalizers).To(ContainElement("devbox.scclabs.dev/commit"))
			}, shortTimeout, pollInterval).Should(Succeed())

			// Delete while still pending with CommitFinalizer attached.
			Expect(env.k8sClient.Delete(env.ctx, pendingCommit)).To(Succeed())
			Eventually(func() bool {
				var cur devpilotv1alpha1.DevBoxCommit
				return apierrors.IsNotFound(env.k8sClient.Get(
					env.ctx, types.NamespacedName{Namespace: env.testNS, Name: pendingName}, &cur,
				))
			}, defaultTimeout, pollInterval).Should(BeTrue())
			env.assertNoCommitOrphans(env.testNS, pendingName)

			if env.hasSnapshots {
				By("6. Online Sync commit aborted mid-flight -> CommitFinalizer cleans up ephemeral resources")
				abortOnlineName := boxName + "-c-abort-online"
				abortOnline := &devpilotv1alpha1.DevBoxCommit{
					ObjectMeta: metav1.ObjectMeta{Name: abortOnlineName, Namespace: env.testNS},
					Spec: devpilotv1alpha1.DevBoxCommitSpec{
						DevBoxName:  boxName,
						Destination: devpilotv1alpha1.CommitDestination{Repository: allowedRepo, Tags: []string{"v1"}},
						Consistency: devpilotv1alpha1.ConsistencySync,
					},
				}
				Expect(env.k8sClient.Create(env.ctx, abortOnline)).To(Succeed())

				// Wait until the clone PVC binds (or the commit advances to Building/Failed)
				// before aborting mid-flight. This verifies CommitFinalizer cleans up real
				// VolumeSnapshot + Bound clone PVC (+ Job/auth Secret) without triggering
				// upstream external-snapshotter's mid-create or SnapshotDeletePending stalls.
				abortOnlineKey := types.NamespacedName{Namespace: env.testNS, Name: abortOnlineName}
				clonePVCKey := types.NamespacedName{Namespace: env.testNS, Name: abortOnlineName + "-ro"}
				Eventually(func(g Gomega) {
					var cur devpilotv1alpha1.DevBoxCommit
					g.Expect(env.k8sClient.Get(env.ctx, abortOnlineKey, &cur)).To(Succeed())
					if cur.Status.Phase == devpilotv1alpha1.CommitPhaseBuilding ||
						cur.Status.Phase == devpilotv1alpha1.CommitPhaseFailed {
						return
					}
					var clonePVC corev1.PersistentVolumeClaim
					g.Expect(env.k8sClient.Get(env.ctx, clonePVCKey, &clonePVC)).To(Succeed())
					g.Expect(clonePVC.Status.Phase).To(Equal(corev1.ClaimBound))
				}, defaultTimeout, 500*time.Millisecond).Should(Succeed())

				Expect(env.k8sClient.Delete(env.ctx, abortOnline)).To(Succeed())
				Eventually(func() bool {
					var cur devpilotv1alpha1.DevBoxCommit
					return apierrors.IsNotFound(env.k8sClient.Get(
						env.ctx, types.NamespacedName{Namespace: env.testNS, Name: abortOnlineName}, &cur,
					))
				}, defaultTimeout, pollInterval).Should(BeTrue())
				env.assertNoCommitOrphans(env.testNS, abortOnlineName)
			}
		})
	})

	Context("Dependency Failures & Automatic Recovery", func() {
		It("should surface TemplateNotFound for missing DevBoxTemplate and auto-recover once template is created", func() {
			env.requireOverlayNRI()
			tplName := "devbox-e2e-late-tpl-" + randomHex(3)
			boxName := "e2e-latetpl-" + randomHex(3)

			box := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      boxName,
					Namespace: env.testNS,
					Labels:    map[string]string{labelE2E: strTrue, labelE2ERun: env.runID},
				},
				Spec: devpilotv1alpha1.DevBoxSpec{
					TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: tplName},
				},
			}
			Expect(env.k8sClient.Create(env.ctx, box)).To(Succeed())
			DeferCleanup(func() {
				env.forceDeleteDevBox(env.testNS, boxName)
				env.assertNoDevBoxOrphans(env.testNS, boxName)
				_ = client.IgnoreNotFound(env.k8sClient.Delete(
					env.ctx, &devpilotv1alpha1.DevBoxTemplate{ObjectMeta: metav1.ObjectMeta{Name: tplName}},
				))
			})

			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.DevBox
				g.Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur)).To(Succeed())
				g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
				cond := meta.FindStatusCondition(cur.Status.Conditions, devpilotv1alpha1.ConditionReady)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Reason).To(Equal("TemplateNotFound"))
			}, shortTimeout, pollInterval).Should(Succeed())

			By("creating the missing DevBoxTemplate and verifying DevBox recovers to Running automatically")
			tpl := &devpilotv1alpha1.DevBoxTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:   tplName,
					Labels: map[string]string{labelE2E: strTrue, labelE2ERun: env.runID},
				},
				Spec: devpilotv1alpha1.DevBoxTemplateSpec{
					DisplayName: "Late Template",
					Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
						Image: env.baseImage,
						Resources: &corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    apiresource.MustParse("500m"),
								corev1.ResourceMemory: apiresource.MustParse("512Mi"),
							},
						},
						RootDisk: &devpilotv1alpha1.RootDiskSpec{
							Size: apiresource.MustParse(defaultRootDiskSizeStr),
						},
					},
				},
			}
			Expect(env.k8sClient.Create(env.ctx, tpl)).To(Succeed())
			env.trackTemplate(tplName)

			env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
		})

		It("should enter Failed on broken postCreateCommand (preserving Pod for debugging) and recover once fixed", func() {
			env.requireOverlayNRI()
			boxName := "e2e-badhook-" + randomHex(3)
			box := env.newMinimalDevBox(boxName)
			box.Spec.Lifecycle.PostCreateCommand = []string{shellBin, "-c", "echo hook-failed >&2; exit 42"}
			Expect(env.k8sClient.Create(env.ctx, box)).To(Succeed())
			DeferCleanup(func() {
				env.forceDeleteDevBox(env.testNS, boxName)
				env.assertNoDevBoxOrphans(env.testNS, boxName)
			})

			By("waiting for DevBox to enter Phase=Failed while keeping desiredState=Running and Pod preserved")
			failed := env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseFailed, false, defaultTimeout)
			Expect(failed.Spec.DesiredState).To(Equal(devpilotv1alpha1.DesiredStateRunning))
			Expect(failed.Status.PodName).NotTo(BeEmpty())

			By("fixing postCreateCommand and verifying DevBox automatically recreates Pod and reaches Running")
			var cur devpilotv1alpha1.DevBox
			Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur)).To(Succeed())
			orig := cur.DeepCopy()
			cur.Spec.Lifecycle.PostCreateCommand = []string{
				shellBin, "-c", "mkdir -p /workspace && echo fixed > /workspace/hook.txt",
			}
			Expect(env.k8sClient.Patch(env.ctx, &cur, client.MergeFrom(orig))).To(Succeed())

			recovered := env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
			stdout, stderr, err := env.execInPod(
				env.testNS, recovered.Status.PodName,
				shellBin, "-c", "cat /workspace/hook.txt",
			)
			Expect(err).NotTo(HaveOccurred(), "stderr=%s", stderr)
			Expect(strings.TrimSpace(stdout)).To(Equal("fixed"))
		})

		It("should surface image resolution failure cleanly and delete with zero orphans", func() {
			boxName := "e2e-badimg-" + randomHex(3)
			box := env.newMinimalDevBox(boxName)
			box.Spec.Image = "cr.dev1.bz1.paratera.com:7443/nonexistent-e2e-proj/no-such-img:v999"
			Expect(env.k8sClient.Create(env.ctx, box)).To(Succeed())
			DeferCleanup(func() {
				env.forceDeleteDevBox(env.testNS, boxName)
				env.assertNoDevBoxOrphans(env.testNS, boxName)
			})

			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.DevBox
				g.Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: boxName}, &cur)).To(Succeed())
				g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
				g.Expect(cur.Status.Message).NotTo(BeEmpty())
			}, shortTimeout, pollInterval).Should(Succeed())

			env.forceDeleteDevBox(env.testNS, boxName)
			env.assertNoDevBoxOrphans(env.testNS, boxName)

			By("verifying ImagePrewarm with invalid image enters Degraded and cleans up cleanly")
			ipwName := "devbox-e2e-badipw-" + randomHex(3)
			ipw := &devpilotv1alpha1.ImagePrewarm{
				ObjectMeta: metav1.ObjectMeta{
					Name:   ipwName,
					Labels: map[string]string{labelE2E: strTrue, labelE2ERun: env.runID},
				},
				Spec: devpilotv1alpha1.ImagePrewarmSpec{
					Image: "cr.dev1.bz1.paratera.com:7443/nonexistent-e2e-proj/no-such-img:v999",
				},
			}
			Expect(env.k8sClient.Create(env.ctx, ipw)).To(Succeed())
			env.trackPrewarm(ipwName)

			Eventually(func(g Gomega) {
				var cur devpilotv1alpha1.ImagePrewarm
				g.Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Name: ipwName}, &cur)).To(Succeed())
				g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.ImagePrewarmPhaseDegraded))
			}, shortTimeout, pollInterval).Should(Succeed())

			Expect(env.k8sClient.Delete(env.ctx, ipw)).To(Succeed())
			Eventually(func() bool {
				var cur devpilotv1alpha1.ImagePrewarm
				return apierrors.IsNotFound(env.k8sClient.Get(env.ctx, types.NamespacedName{Name: ipwName}, &cur))
			}, shortTimeout, pollInterval).Should(BeTrue())
		})
	})
})
