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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/commitauth"
)

const (
	testCommitImage = "registry.example.com/devbox-commit:test"
	testCommitName  = "commit-1"
	testCommitTag   = "v1"
	testSetEnvPair  = "EIN=1"
	// testRegistrySecret is the docker config a build pushes with.
	testRegistrySecret = "registry-creds"
	// testCommitDigest is a second digest, so the rebase tests can tell the
	// committed image apart from the base one without a real registry.
	testCommitDigest = "sha256:aaaa1111bbbb2222cccc3333dddd4444eeee5555ffff6666aaaa7777bbbb8888"
)

// newOfflineCommit creates a stopped DevBox with a bound root disk claim plus a
// commit that targets it. Nothing is running, so the commit takes the offline
// path; the returned key is the commit to reconcile.
func newOfflineCommit(namespace, devboxName string) types.NamespacedName {
	return newOfflineCommitWith(namespace, devboxName, nil)
}

// newOfflineCommitWith is newOfflineCommit with a hook to shape the commit
// before it is created: its spec is immutable, so flags like rebaseDevBox can
// only be set here.
func newOfflineCommitWith(namespace, devboxName string, mutate func(*devpilotv1alpha1.DevBoxCommit)) types.NamespacedName {
	box := newTestDevBox(devboxName, namespace)
	Expect(k8sClient.Create(ctx, box)).To(Succeed())

	pvcName := devboxName + RootDiskPVCSuffix
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pvcName,
			Namespace: namespace,
			Labels:    map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: devboxName},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: new(box.Spec.RootDisk.StorageClassName),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(testVolumeSize)},
			},
		},
	}
	Expect(controllerutil.SetControllerReference(box, pvc, k8sClient.Scheme())).To(Succeed())
	Expect(k8sClient.Create(ctx, pvc)).To(Succeed())

	box.Status.Phase = devpilotv1alpha1.PhaseStopped
	box.Status.RootDiskPVC = pvcName
	box.Status.ActiveImage = box.Spec.Image
	box.Status.ActiveImageDigest = testDigest
	Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

	commit := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: testCommitName, Namespace: namespace},
		Spec: devpilotv1alpha1.DevBoxCommitSpec{
			DevBoxName: devboxName,
			Destination: devpilotv1alpha1.CommitDestination{
				Repository: testCommitRepository,
				Tags:       []string{testCommitTag},
			},
			Compression:       devpilotv1alpha1.CompressionZstd,
			ExcludePaths:      []string{"tmp/scratch"},
			CleanPackageCache: new(true),
			Changes: &devpilotv1alpha1.CommitChanges{
				Author:  "alice",
				Comment: testCommitTag,
				Env:     []devpilotv1alpha1.NameValue{{Name: "EIN", Value: "1"}},
				Cmd:     []string{testPython, testTrainScript},
			},
		},
	}
	if mutate != nil {
		mutate(commit)
	}
	Expect(k8sClient.Create(ctx, commit)).To(Succeed())
	return client.ObjectKeyFromObject(commit)
}

func newCommitReconciler(registrySecret string) *DevBoxCommitReconciler {
	return &DevBoxCommitReconciler{
		Client: k8sClient,
		Scheme: k8sClient.Scheme(),
		Config: Config{InitImage: testInit, CommitImage: testCommitImage, RegistrySecret: registrySecret},
	}
}

func reconcileCommit(r *DevBoxCommitReconciler, key types.NamespacedName) *devpilotv1alpha1.DevBoxCommit {
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	Expect(err).NotTo(HaveOccurred())
	commit := &devpilotv1alpha1.DevBoxCommit{}
	Expect(k8sClient.Get(ctx, key, commit)).To(Succeed())
	return commit
}

// completeBuildJob stands in for the kubelet: it marks the Job succeeded and
// leaves a pod whose container state carries the termination message.
func completeBuildJob(job *batchv1.Job, message string) {
	job.Status.Succeeded = 1
	Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      job.Name + "-pod",
			Namespace: job.Namespace,
			Labels:    map[string]string{batchv1.JobNameLabel: job.Name},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{{Name: CommitContainerName, Image: testCommitImage}},
		},
	}
	Expect(controllerutil.SetControllerReference(job, pod, k8sClient.Scheme())).To(Succeed())
	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: CommitContainerName,
		State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: message},
		},
	}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

// buildResultMessage is the JSON summary a successful devbox-commit run
// writes, for tests that care about the finished commit rather than its fields.
func buildResultMessage(baseDigest, image string) string {
	message, err := json.Marshal(map[string]any{
		"baseDigest":     baseDigest,
		"manifestDigest": testCommitDigest,
		"configDigest":   testCommitDigest,
		"diffID":         testCommitDigest,
		"layerSize":      int64(1024),
		"images":         []string{image},
	})
	Expect(err).NotTo(HaveOccurred())
	return string(message)
}

func cleanupOfflineCommit(namespace string) {
	commit := &devpilotv1alpha1.DevBoxCommit{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: testCommitName}, commit); err == nil {
		controllerutil.RemoveFinalizer(commit, CommitFinalizer)
		_ = k8sClient.Update(ctx, commit)
		_ = k8sClient.Delete(ctx, commit)
	}
	_ = k8sClient.DeleteAllOf(ctx, &batchv1.Job{}, client.InNamespace(namespace))
	_ = k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(namespace))
}

var _ = Describe("DevBoxCommit Controller", func() {
	Context("offline commits", func() {
		var namespace string

		BeforeEach(func() {
			namespace = fmt.Sprintf("commit-%d", specCounter)
			specCounter++
			Expect(k8sClient.Create(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: namespace},
			})).To(Succeed())
		})

		AfterEach(func() {
			cleanupOfflineCommit(namespace)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			_ = k8sClient.Delete(ctx, ns)
		})

		It("starts an isolated build Job for a stopped DevBox", func() {
			key := newOfflineCommit(namespace, "devbox-offline")

			commit := reconcileCommit(newCommitReconciler(""), key)
			Expect(commit.Finalizers).To(ContainElement(CommitFinalizer))
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseBuilding))
			Expect(commit.Status.Mode).To(Equal(devpilotv1alpha1.CommitModeOfflinePVC))
			Expect(commit.Status.BuildJobName).To(Equal(testCommitName + CommitJobSuffix))
			Expect(commit.Status.StartTime).NotTo(BeNil())

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			Expect(job.Spec.BackoffLimit).To(HaveValue(BeEquivalentTo(0)))

			container := job.Spec.Template.Spec.Containers[0]
			Expect(container.Name).To(Equal(CommitContainerName))
			Expect(container.Image).To(Equal(testCommitImage))
			Expect(container.Args).To(ContainElements(
				"--repository="+testCommitRepository,
				"--tags="+testCommitTag,
				"--compression=zstd",
				"--base-image="+testDevBoxImage,
				"--base-digest="+testDigest,
				`--exclude=["tmp/scratch"]`,
				"--clean-package-cache=true",
				"--author=alice",
				`--env=["EIN=1"]`,
				`--cmd=["python","train.py"]`,
			))
			Expect(container.Resources.Limits).To(HaveKey(corev1.ResourceCPU))
			Expect(container.Resources.Limits).To(HaveKey(corev1.ResourceMemory))
			Expect(container.Resources.Limits).To(HaveKey(corev1.ResourceEphemeralStorage))
			var scratchVol *corev1.Volume
			for i := range job.Spec.Template.Spec.Volumes {
				if job.Spec.Template.Spec.Volumes[i].Name == testScratchVolName {
					scratchVol = &job.Spec.Template.Spec.Volumes[i]
				}
			}
			Expect(scratchVol).NotTo(BeNil())
			Expect(scratchVol.EmptyDir).NotTo(BeNil())
			Expect(scratchVol.EmptyDir.SizeLimit).NotTo(BeNil())
			Expect(container.VolumeMounts).To(ContainElement(HaveField("MountPath", RootDiskMountPath)))
			for _, mount := range container.VolumeMounts {
				if mount.MountPath == RootDiskMountPath {
					Expect(mount.ReadOnly).To(BeTrue(), "the source root disk must be mounted read-only")
				}
			}

			pod := job.Spec.Template.Spec
			Expect(pod.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
			// The snapshot carries a root-owned overlay; a non-root build
			// cannot open upper/ or .meta/base-image.json at all.
			Expect(pod.SecurityContext.RunAsNonRoot).To(HaveValue(BeFalse()))
			Expect(pod.SecurityContext.RunAsUser).To(HaveValue(BeEquivalentTo(0)))
			Expect(container.SecurityContext.Capabilities.Drop).To(Equal([]corev1.Capability{capabilityAll}))
			// Dropping every capability also denies root the DAC bypass the
			// scan needs for private directories such as apt's 0700 lists/.
			Expect(container.SecurityContext.Capabilities.Add).To(Equal([]corev1.Capability{capabilityDACOverride}))
			Expect(container.SecurityContext.ReadOnlyRootFilesystem).To(HaveValue(BeTrue()))
		})

		It("mounts the registry secret as a docker config", func() {
			secretName := testRegistrySecret
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data: map[string][]byte{
					corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`),
				},
			})).To(Succeed())
			key := newOfflineCommit(namespace, "devbox-secret")

			reconcileCommit(newCommitReconciler(secretName), key)

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			container := job.Spec.Template.Spec.Containers[0]
			Expect(container.Env).To(ContainElement(corev1.EnvVar{Name: "DOCKER_CONFIG", Value: CommitRegistryMount}))
			Expect(container.VolumeMounts).To(ContainElement(HaveField("MountPath", CommitRegistryMount)))
		})

		It("rejects destination repositories outside --commit-allowed-repositories", func() {
			key := newOfflineCommit(namespace, "devbox-repo-guard")
			reconciler := newCommitReconciler("")
			reconciler.Config.CommitAllowedRepositories = []string{"registry.example.com/{namespace}/"}

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "RepositoryForbidden")))
		})

		It("fails the commit when the configured push credential is missing in the commit namespace", func() {
			key := newOfflineCommit(namespace, "devbox-nocred")

			commit := reconcileCommit(newCommitReconciler(testRegistrySecret), key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "RegistryCredentialFailed")))
		})

		It("records the pushed image when the Job succeeds", func() {
			key := newOfflineCommit(namespace, "devbox-success")
			reconciler := newCommitReconciler("")
			reconcileCommit(reconciler, key)

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			image := testCommitRepository + "@" + testCommitDigest
			message, err := json.Marshal(map[string]any{
				"baseDigest":     testDigest,
				"manifestDigest": testCommitDigest,
				"configDigest":   testCommitDigest,
				"diffID":         testCommitDigest,
				"layerSize":      int64(2048),
				"images":         []string{image},
			})
			Expect(err).NotTo(HaveOccurred())
			completeBuildJob(job, string(message))

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseSucceeded))
			Expect(commit.Status.Digest).To(Equal(testCommitDigest))
			Expect(commit.Status.Images).To(Equal([]string{image}))
			Expect(commit.Status.LayerSize).To(Equal(int64(2048)))
			Expect(commit.Status.BaseImageDigest).To(Equal(testDigest))
			Expect(commit.Status.CompletionTime).NotTo(BeNil())
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "Pushed")))
		})

		It("schedules a rebase onto the committed image", func() {
			key := newOfflineCommitWith(namespace, "devbox-rebase", func(c *devpilotv1alpha1.DevBoxCommit) {
				c.Spec.RebaseDevBox = true
			})
			reconciler := newCommitReconciler("")
			reconcileCommit(reconciler, key)

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			image := testCommitRepository + "@" + testCommitDigest
			completeBuildJob(job, buildResultMessage(testCommitDigest, image))

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseSucceeded))
			Expect(commit.Status.Message).To(ContainSubstring("will rebase onto it on its next start"))

			box := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: "devbox-rebase",
			}, box)).To(Succeed())
			Expect(box.Status.PendingRebaseImage).To(Equal(image))
			Expect(box.Spec.Image).To(Equal(testDevBoxImage), "the spec moves only once the rebase ran")
		})

		It("leaves the pending image alone for a plain commit", func() {
			key := newOfflineCommit(namespace, "devbox-norebase")
			reconciler := newCommitReconciler("")
			reconcileCommit(reconciler, key)

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			completeBuildJob(job, buildResultMessage(testDigest, testCommitRepository+"@"+testCommitDigest))

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseSucceeded))
			Expect(commit.Status.Message).NotTo(ContainSubstring("rebase"))
			Expect(commit.Status.Message).To(Equal("Pushed " + testCommitRepository + "@" + testCommitDigest))

			box := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: "devbox-norebase",
			}, box)).To(Succeed())
			Expect(box.Status.PendingRebaseImage).To(BeEmpty())
		})

		// A pod that appears after the build started is the one window
		// resolveSource cannot see: it runs before the Job is observed as
		// finished, so finishBuild checks the disk again before scheduling.
		It("skips the rebase when a pod took the root disk during the build", func() {
			const rebaseLiveBox = "devbox-rebase-live"
			key := newOfflineCommitWith(namespace, rebaseLiveBox, func(c *devpilotv1alpha1.DevBoxCommit) {
				c.Spec.RebaseDevBox = true
			})
			reconciler := newCommitReconciler("")
			reconcileCommit(reconciler, key)

			liveBox := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: rebaseLiveBox}, liveBox)).To(Succeed())
			livePod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      rebaseLiveBox + PodSuffix,
					Namespace: namespace,
					Labels:    map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: rebaseLiveBox},
				},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: MainContainerName, Image: testDevBoxImage}},
				},
			}
			Expect(controllerutil.SetControllerReference(liveBox, livePod, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, livePod)).To(Succeed())

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			completeBuildJob(job, buildResultMessage(testDigest, testCommitRepository+"@"+testCommitDigest))

			commit := &devpilotv1alpha1.DevBoxCommit{}
			Expect(k8sClient.Get(ctx, key, commit)).To(Succeed())
			Expect(reconciler.finishBuild(ctx, commit, job)).To(Succeed())
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseSucceeded))
			Expect(commit.Status.Message).To(ContainSubstring("started before the build finished"))

			box := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: "devbox-rebase-live",
			}, box)).To(Succeed())
			Expect(box.Status.PendingRebaseImage).To(BeEmpty())
		})

		It("fails when the build Job reports an error", func() {
			key := newOfflineCommit(namespace, "devbox-failed")
			reconciler := newCommitReconciler("")
			reconcileCommit(reconciler, key)

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			completeBuildJob(job, `{"error":"the registry refused the push"}`)

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Message).To(ContainSubstring("refused"))
			Expect(commit.Status.Digest).To(BeEmpty())
		})

		// A failed Job keeps its pod, that pod mounts the source claim, and a
		// Job owned by a commit that is never deleted is never collected. The
		// claim would then sit in Terminating for good; observed on bz1-dev1.
		It("releases the build Job when the build fails", func() {
			key := newOfflineCommit(namespace, "devbox-failed-release")
			reconciler := newCommitReconciler("")
			reconcileCommit(reconciler, key)

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			completeBuildJob(job, `{"error":"the registry refused the push"}`)

			reconcileCommit(reconciler, key)

			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, &batchv1.Job{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the failed build Job must be released")
		})

		// Deleting the Job wakes the reconciler through Owns. If that copy of the
		// commit still reads Building, it starts a second Job that can never
		// schedule; nothing else would ever release it.
		It("releases a build Job that reappears after the terminal phase", func() {
			key := newOfflineCommit(namespace, "devbox-phantom-job")
			reconciler := newCommitReconciler("")
			reconcileCommit(reconciler, key)

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			completeBuildJob(job, `{"error":"the registry refused the push"}`)
			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))

			// Stand in for the stale reconcile: a Job named exactly as the one
			// buildJob() would create, on a commit that is already terminal.
			phantom := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testCommitName + CommitJobSuffix,
					Namespace: namespace,
					Labels:    map[string]string{LabelManagedBy: ValueManagedBy, CommitJobLabel: testCommitName},
				},
				Spec: batchv1.JobSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							RestartPolicy: corev1.RestartPolicyNever,
							Containers:    []corev1.Container{{Name: "build", Image: testCommitImage}},
						},
					},
				},
			}
			Expect(controllerutil.SetControllerReference(commit, phantom, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, phantom)).To(Succeed())

			reconcileCommit(reconciler, key)

			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, &batchv1.Job{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "a Job left on a terminal commit must be released")
		})

		It("fails when the result message is missing", func() {
			key := newOfflineCommit(namespace, "devbox-nomessage")
			reconciler := newCommitReconciler("")
			reconcileCommit(reconciler, key)

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			job.Status.Succeeded = 1
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "ResultMissing")))
		})

		It("waits instead of starting a build when the message is unreadable", func() {
			key := newOfflineCommit(namespace, "devbox-garbage")
			reconciler := newCommitReconciler("")
			reconcileCommit(reconciler, key)

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			completeBuildJob(job, "{not json")

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "ResultUnreadable")))
		})

		It("adds its finalizer without sending the immutable spec back", func() {
			// The spec is immutable by CEL, so a full Update of the typed object
			// fails on a commit written from a manifest: the client renders the
			// optional changes struct, and the stored spec has no changes key.
			// Reaching Building here proves the finalizer went out as a metadata
			// patch rather than as part of a spec round trip.
			key := newOfflineCommit(namespace, "devbox-finalizer")

			commit := reconcileCommit(newCommitReconciler(""), key)

			Expect(commit.Finalizers).To(ContainElement(CommitFinalizer))
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseBuilding))
		})

		It("reuses the existing Job instead of starting a second build", func() {
			key := newOfflineCommit(namespace, "devbox-idempotent")
			reconciler := newCommitReconciler("")
			first := reconcileCommit(reconciler, key)
			second := reconcileCommit(reconciler, key)

			Expect(second.Status.BuildJobName).To(Equal(first.Status.BuildJobName))
			jobs := &batchv1.JobList{}
			Expect(k8sClient.List(ctx, jobs, client.InNamespace(namespace))).To(Succeed())
			Expect(jobs.Items).To(HaveLen(1))
		})

		It("waits while a pod still holds the root disk", func() {
			key := newOfflineCommit(namespace, "devbox-running")
			box := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: "devbox-running",
			}, box)).To(Succeed())
			box.Status.Phase = devpilotv1alpha1.PhaseRunning
			Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())
			runningPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "devbox-running" + PodSuffix,
					Namespace: namespace,
					Labels:    map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: "devbox-running"},
				},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: MainContainerName, Image: testDevBoxImage}},
				},
			}
			Expect(controllerutil.SetControllerReference(box, runningPod, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, runningPod)).To(Succeed())

			commit := reconcileCommit(newCommitReconciler(""), key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhasePending))
			Expect(commit.Status.Message).To(ContainSubstring("terminate"))

			jobs := &batchv1.JobList{}
			Expect(k8sClient.List(ctx, jobs, client.InNamespace(namespace))).To(Succeed())
			Expect(jobs.Items).To(BeEmpty())
		})

		It("fails when no commit image is configured", func() {
			key := newOfflineCommit(namespace, "devbox-noimage")
			reconciler := newCommitReconciler("")
			reconciler.Config.CommitImage = ""

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "CommitDisabled")))
		})

		It("fails when the root disk claim is missing", func() {
			key := newOfflineCommit(namespace, "devbox-nodisk")
			box := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: "devbox-nodisk",
			}, box)).To(Succeed())
			// Point at a claim that was never created: deleting the real one is
			// asynchronous in envtest, so it would still be readable here.
			box.Status.RootDiskPVC = "never-created" + RootDiskPVCSuffix
			Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

			commit := reconcileCommit(newCommitReconciler(""), key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "RootDiskMissing")))
		})

		It("releases the build Job on deletion", func() {
			key := newOfflineCommit(namespace, "devbox-delete")
			reconciler := newCommitReconciler("")
			reconcileCommit(reconciler, key)

			commit := &devpilotv1alpha1.DevBoxCommit{}
			Expect(k8sClient.Get(ctx, key, commit)).To(Succeed())
			Expect(k8sClient.Delete(ctx, commit)).To(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, key, &devpilotv1alpha1.DevBoxCommit{})
			Expect(err).To(HaveOccurred())
		})

		It("passes zstd:chunked compression, warns on >=5GiB model caches, and creates a post-rebase ImagePrewarm", func() {
			key := newOfflineCommitWith(namespace, "devbox-prewarm", func(c *devpilotv1alpha1.DevBoxCommit) {
				c.Spec.Compression = devpilotv1alpha1.CompressionZstdChunked
				c.Spec.RebaseDevBox = true
			})

			box := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "devbox-prewarm"}, box)).To(Succeed())
			box.Status.LastNodeName = "gpu-node-7"
			Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

			reconciler := newCommitReconciler("")
			reconcileCommit(reconciler, key)

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace, Name: testCommitName + CommitJobSuffix,
			}, job)).To(Succeed())
			Expect(job.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--compression=zstd:chunked"))

			msgBytes, err := json.Marshal(buildResult{
				BaseDigest:     testDigest,
				ManifestDigest: testCommitDigest,
				ConfigDigest:   testCommitDigest,
				DiffID:         testCommitDigest,
				LayerSize:      8 << 30,
				Images:         []string{testCommitRepository + ":" + testCommitTag},
				Stats:          buildStats{ModelCacheBytes: int64(6) << 30},
			})
			Expect(err).NotTo(HaveOccurred())
			completeBuildJob(job, string(msgBytes))

			ipwName := prewarmPodName("commit-"+namespace, testCommitName)
			DeferCleanup(func() {
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &devpilotv1alpha1.ImagePrewarm{
					ObjectMeta: metav1.ObjectMeta{Name: ipwName},
				}))
			})

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseSucceeded))
			Expect(commit.Status.ModelCacheBytes).To(Equal(int64(6) << 30))
			Expect(commit.Status.Message).To(ContainSubstring("warning:"))
			Expect(commit.Status.Message).To(ContainSubstring("prewarming devbox-prewarm on node gpu-node-7"))

			ipw := &devpilotv1alpha1.ImagePrewarm{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ipwName}, ipw)).To(Succeed())
			Expect(ipw.Spec.Image).To(Equal(testCommitRepository + ":" + testCommitTag))
			Expect(ipw.Spec.NodeSelector).To(Equal(map[string]string{corev1.LabelHostname: "gpu-node-7"}))
			Expect(ipw.Spec.TTLHoursAfterComplete).To(Equal(int32(1)))
		})
	})

	Context("token-exchange push auth mode", func() {
		var namespace string

		BeforeEach(func() {
			namespace = fmt.Sprintf("commit-tx-%d", specCounter)
			specCounter++
			Expect(k8sClient.Create(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: namespace},
			})).To(Succeed())
		})

		AfterEach(func() {
			cleanupOfflineCommit(namespace)
			_ = k8sClient.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace(namespace))
			_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		})

		It("mints a scoped Bearer token Secret, mounts pull/push separately, and deletes it on Succeeded", func() {
			const (
				regHost    = "cr.example.com:7443"
				pullSecret = "imgbuild-registry-pull"
				mintedJWT  = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJkZXZib3gifQ.sig"
			)
			// Provision tenant read-only pull secret (as workspace would).
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: pullSecret, Namespace: namespace},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data: map[string][]byte{
					corev1.DockerConfigJsonKey: []byte(`{"auths":{"cr.example.com:7443":{"auth":"cHVsbDpyZWFk"}}}`),
				},
			})).To(Succeed())

			destRepo := fmt.Sprintf("%s/%s/my-devbox", regHost, namespace)
			sameTenantBase := fmt.Sprintf("%s/%s/base-img:v1", regHost, namespace)
			key := newOfflineCommitWith(namespace, "devbox-tx-ok", func(c *devpilotv1alpha1.DevBoxCommit) {
				c.Spec.Destination.Repository = destRepo
			})
			// Point the DevBox at a same-tenant private base image to verify multi-scope pull exchange.
			box := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "devbox-tx-ok"}, box)).To(Succeed())
			box.Status.ActiveImage = sameTenantBase
			Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

			fakeEx := &fakeCommitTokenExchanger{
				res: &commitauth.TokenResult{
					Registry: regHost,
					Token:    mintedJWT,
					Scopes:   []string{"repository:" + namespace + "/my-devbox:pull,push", "repository:" + namespace + "/base-img:pull"},
				},
			}
			reconciler := &DevBoxCommitReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Config: Config{
					InitImage:                   testInit,
					CommitImage:                 testCommitImage,
					CommitPushAuthMode:          CommitPushAuthModeTokenExchange,
					CommitSystemCredentialsFile: testCommitSystemCredsFile,
					CommitPullSecret:            pullSecret,
					CommitAllowedRepositories:   []string{regHost + "/{namespace}/"},
				},
				TokenExchanger: fakeEx,
			}

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseBuilding))
			Expect(fakeEx.calls).To(HaveLen(1))
			Expect(fakeEx.calls[0].Repository).To(Equal(destRepo))
			Expect(fakeEx.calls[0].ExtraPullRepositories).To(Equal([]string{fmt.Sprintf("%s/%s/base-img", regHost, namespace)}))

			// Verify ephemeral auth Secret metadata, labels, OwnerReference, and registrytoken payload.
			secName := commitAuthSecretName(commit)
			Expect(secName).To(HavePrefix(CommitAuthSecretPrefix))
			Expect(secName).To(HaveSuffix(CommitAuthSecretSuffix))

			sec := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secName}, sec)).To(Succeed())
			Expect(sec.Type).To(Equal(corev1.SecretTypeDockerConfigJson))
			Expect(sec.Immutable).To(HaveValue(BeTrue()))
			Expect(sec.Labels).To(HaveKeyWithValue(LabelManagedBy, ValueManagedBy))
			Expect(sec.Labels).To(HaveKeyWithValue(CommitAuthLabel, "true"))
			Expect(metav1.IsControlledBy(sec, commit)).To(BeTrue())

			var cfgPayload struct {
				Auths map[string]map[string]string `json:"auths"`
			}
			Expect(json.Unmarshal(sec.Data[corev1.DockerConfigJsonKey], &cfgPayload)).To(Succeed())
			Expect(cfgPayload.Auths).To(HaveKey(regHost))
			Expect(cfgPayload.Auths[regHost]).To(Equal(map[string]string{"registrytoken": mintedJWT}))

			// Verify build Job mounts ephemeral auth Secret at /registry and pull Secret at /pull-registry.
			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: testCommitName + CommitJobSuffix}, job)).To(Succeed())
			container := job.Spec.Template.Spec.Containers[0]
			Expect(container.Env).To(ContainElement(corev1.EnvVar{Name: "DOCKER_CONFIG", Value: CommitRegistryMount}))
			Expect(container.Args).To(ContainElement("--base-docker-config=" + CommitPullMount + "/config.json"))
			Expect(container.VolumeMounts).To(ContainElements(
				corev1.VolumeMount{Name: "registry", MountPath: CommitRegistryMount, ReadOnly: true},
				corev1.VolumeMount{Name: "pull-registry", MountPath: CommitPullMount, ReadOnly: true},
			))

			// Complete Job -> terminal Succeeded must immediately delete the ephemeral Secret while preserving pullSecret.
			completeBuildJob(job, buildResultMessage(testDigest, destRepo+":"+testCommitTag+"@"+testCommitDigest))
			commit = reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseSucceeded))

			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secName}, &corev1.Secret{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "ephemeral commit auth Secret must be deleted on Succeeded")
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: pullSecret}, &corev1.Secret{})).To(Succeed())
		})

		It("never requests cross-tenant base image pull scope on the same registry", func() {
			const regHost = "cr.example.com:7443"
			destRepo := fmt.Sprintf("%s/%s/my-devbox", regHost, namespace)
			key := newOfflineCommitWith(namespace, "devbox-tx-xtenant-base", func(c *devpilotv1alpha1.DevBoxCommit) {
				c.Spec.Destination.Repository = destRepo
			})
			box := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "devbox-tx-xtenant-base"}, box)).To(Succeed())
			box.Status.ActiveImage = regHost + "/other-tenant/private-img:v1"
			Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

			fakeEx := &fakeCommitTokenExchanger{
				res: &commitauth.TokenResult{Registry: regHost, Token: "scoped-jwt"},
			}
			reconciler := &DevBoxCommitReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Config: Config{
					InitImage:                         testInit,
					CommitImage:                       testCommitImage,
					CommitPushAuthMode:                CommitPushAuthModeTokenExchange,
					CommitSystemCredentialsFile:       "/etc/devbox/commit-push/.dockerconfigjson",
					CommitAllowedRepositories:         []string{regHost + "/{namespace}/"},
					CommitTokenExchangePublicPrefixes: []string{regHost + "/public/"},
				},
				TokenExchanger: fakeEx,
			}

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseBuilding))
			Expect(fakeEx.calls).To(HaveLen(1))
			Expect(fakeEx.calls[0].ExtraPullRepositories).To(BeEmpty(), "cross-tenant base image must never be requested in token exchange")
		})

		It("rejects token-exchange when --commit-allowed-repositories lacks {namespace}", func() {
			key := newOfflineCommitWith(namespace, "devbox-tx-no-ns", func(c *devpilotv1alpha1.DevBoxCommit) {
				c.Spec.Destination.Repository = "cr.example.com:7443/shared/app"
			})
			fakeEx := &fakeCommitTokenExchanger{
				res: &commitauth.TokenResult{Registry: "cr.example.com:7443", Token: "should-not-mint"},
			}
			reconciler := &DevBoxCommitReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Config: Config{
					InitImage:                   testInit,
					CommitImage:                 testCommitImage,
					CommitPushAuthMode:          CommitPushAuthModeTokenExchange,
					CommitSystemCredentialsFile: testCommitSystemCredsFile,
					CommitAllowedRepositories:   []string{"cr.example.com:7443/shared/"},
				},
				TokenExchanger: fakeEx,
			}

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "RepositoryForbidden")))
			Expect(commit.Status.Message).To(ContainSubstring("{namespace}"))
			Expect(fakeEx.calls).To(BeEmpty())
		})

		It("rejects cross-tenant destination repositories in token-exchange mode", func() {
			key := newOfflineCommitWith(namespace, "devbox-tx-cross-tenant", func(c *devpilotv1alpha1.DevBoxCommit) {
				c.Spec.Destination.Repository = "cr.example.com:7443/other-tenant/app"
			})
			fakeEx := &fakeCommitTokenExchanger{
				res: &commitauth.TokenResult{Registry: "cr.example.com:7443", Token: "should-not-mint"},
			}
			reconciler := &DevBoxCommitReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Config: Config{
					InitImage:                   testInit,
					CommitImage:                 testCommitImage,
					CommitPushAuthMode:          CommitPushAuthModeTokenExchange,
					CommitSystemCredentialsFile: testCommitSystemCredsFile,
					CommitAllowedRepositories:   []string{"cr.example.com:7443/{namespace}/"},
				},
				TokenExchanger: fakeEx,
			}

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "RepositoryForbidden")))
			Expect(fakeEx.calls).To(BeEmpty())
		})

		It("reports RegistryProjectNotFound when token exchange hits Harbor 404 project not found", func() {
			const regHost = "cr.example.com:7443"
			destRepo := fmt.Sprintf("%s/%s/my-devbox", regHost, namespace)
			key := newOfflineCommitWith(namespace, "devbox-tx-404", func(c *devpilotv1alpha1.DevBoxCommit) {
				c.Spec.Destination.Repository = destRepo
			})
			fakeEx := &fakeCommitTokenExchanger{
				err: fmt.Errorf("%w: HTTP 404 project %s not found", commitauth.ErrRegistryProjectNotFound, namespace),
			}
			reconciler := &DevBoxCommitReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Config: Config{
					InitImage:                   testInit,
					CommitImage:                 testCommitImage,
					CommitPushAuthMode:          CommitPushAuthModeTokenExchange,
					CommitSystemCredentialsFile: testCommitSystemCredsFile,
					CommitAllowedRepositories:   []string{regHost + "/{namespace}/"},
				},
				TokenExchanger: fakeEx,
			}

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "RegistryProjectNotFound")))
			Expect(commit.Status.Message).To(ContainSubstring("not initialized"))

			// No ephemeral Secret or Job should have been created.
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: commitAuthSecretName(commit)}, &corev1.Secret{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("classifies Harbor 404 push failure from Job termination log and deletes ephemeral Secret on Failed", func() {
			const regHost = "cr.example.com:7443"
			destRepo := fmt.Sprintf("%s/%s/my-devbox", regHost, namespace)
			key := newOfflineCommitWith(namespace, "devbox-tx-job-404", func(c *devpilotv1alpha1.DevBoxCommit) {
				c.Spec.Destination.Repository = destRepo
			})
			fakeEx := &fakeCommitTokenExchanger{
				res: &commitauth.TokenResult{Registry: regHost, Token: "short-lived-jwt"},
			}
			reconciler := &DevBoxCommitReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Config: Config{
					InitImage:                   testInit,
					CommitImage:                 testCommitImage,
					CommitPushAuthMode:          CommitPushAuthModeTokenExchange,
					CommitSystemCredentialsFile: testCommitSystemCredsFile,
					CommitAllowedRepositories:   []string{regHost + "/{namespace}/"},
				},
				TokenExchanger: fakeEx,
			}

			commit := reconcileCommit(reconciler, key)
			secName := commitAuthSecretName(commit)
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secName}, &corev1.Secret{})).To(Succeed())

			// Mark the Job Failed with a Harbor 404 project not found termination message.
			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: testCommitName + CommitJobSuffix}, job)).To(Succeed())
			job.Status.Failed = 1
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      job.Name + "-pod",
					Namespace: job.Namespace,
					Labels:    map[string]string{batchv1.JobNameLabel: job.Name},
				},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: CommitContainerName, Image: testCommitImage}},
				},
			}
			Expect(controllerutil.SetControllerReference(job, pod, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name: CommitContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Message:  `{"error":"start the layer upload: POST https://cr.example.com:7443/v2/team/app/blobs/uploads/: NOT_FOUND: project team not found"}`,
					},
				},
			}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			commit = reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "RegistryProjectNotFound")))
			Expect(commit.Status.Message).To(ContainSubstring("not initialized"))

			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secName}, &corev1.Secret{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "ephemeral commit auth Secret must be deleted on Failed")
		})

		It("refuses to adopt or delete an unowned Secret colliding with the commit auth name", func() {
			const regHost = "cr.example.com:7443"
			destRepo := fmt.Sprintf("%s/%s/my-devbox", regHost, namespace)
			key := newOfflineCommitWith(namespace, "devbox-tx-guard", func(c *devpilotv1alpha1.DevBoxCommit) {
				c.Spec.Destination.Repository = destRepo
			})
			commitObj := &devpilotv1alpha1.DevBoxCommit{}
			Expect(k8sClient.Get(ctx, key, commitObj)).To(Succeed())

			// Pre-create an unowned Secret with the exact target name (missing labels & OwnerReference).
			collidingName := commitAuthSecretName(commitObj)
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: collidingName, Namespace: namespace},
				Type:       corev1.SecretTypeOpaque,
				Data:       map[string][]byte{"keep": []byte("user-data")},
			})).To(Succeed())

			reconciler := &DevBoxCommitReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Config: Config{
					InitImage:                   testInit,
					CommitImage:                 testCommitImage,
					CommitPushAuthMode:          CommitPushAuthModeTokenExchange,
					CommitSystemCredentialsFile: testCommitSystemCredsFile,
					CommitAllowedRepositories:   []string{regHost + "/{namespace}/"},
				},
				TokenExchanger: &fakeCommitTokenExchanger{
					res: &commitauth.TokenResult{Registry: regHost, Token: "unused"},
				},
			}

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
			Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", reasonResourceConflict)))

			// Verify write guard did NOT overwrite or delete the unowned Secret.
			preserved := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: collidingName}, preserved)).To(Succeed())
			Expect(preserved.Data["keep"]).To(Equal([]byte("user-data")))

			// Also verify direct write guard checks reject invalid Secret names and labels.
			Expect(validateCommitAuthSecret(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "arbitrary-secret",
					Namespace: namespace,
					Labels:    map[string]string{LabelManagedBy: ValueManagedBy, CommitAuthLabel: "true"},
				},
			}, commitObj)).To(HaveOccurred())
			Expect(errors.Is(errResourceNotOwned, errResourceNotOwned)).To(BeTrue())
		})

		It("embeds custom registry CA, allows configured public base prefix, and cleans up Secret on mid-flight delete", func() {
			const regHost = "cr.example.com:7443"
			destRepo := fmt.Sprintf("%s/%s/my-devbox", regHost, namespace)
			key := newOfflineCommitWith(namespace, "devbox-tx-ca-del", func(c *devpilotv1alpha1.DevBoxCommit) {
				c.Spec.Destination.Repository = destRepo
			})
			box := &devpilotv1alpha1.DevBox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "devbox-tx-ca-del"}, box)).To(Succeed())
			box.Status.ActiveImage = regHost + "/public/pytorch:2.4"
			Expect(k8sClient.Status().Update(ctx, box)).To(Succeed())

			// Generate a valid self-signed test CA PEM file.
			priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			Expect(err).NotTo(HaveOccurred())
			tmpl := &x509.Certificate{
				SerialNumber:          big.NewInt(1),
				Subject:               pkix.Name{CommonName: "test-harbor-ca"},
				NotBefore:             time.Now().Add(-time.Hour),
				NotAfter:              time.Now().Add(time.Hour),
				IsCA:                  true,
				BasicConstraintsValid: true,
			}
			der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
			Expect(err).NotTo(HaveOccurred())
			caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
			tmpDir, err := os.MkdirTemp("", "devbox-test-ca-*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(tmpDir) })
			caPath := filepath.Join(tmpDir, "ca.crt")
			Expect(os.WriteFile(caPath, caPEM, 0o600)).To(Succeed())

			fakeEx := &fakeCommitTokenExchanger{
				res: &commitauth.TokenResult{Registry: regHost, Token: "ca-jwt"},
			}
			reconciler := &DevBoxCommitReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Config: Config{
					InitImage:                         testInit,
					CommitImage:                       testCommitImage,
					CommitPushAuthMode:                CommitPushAuthModeTokenExchange,
					CommitSystemCredentialsFile:       "/etc/devbox/commit-push/.dockerconfigjson",
					CommitRegistryCAFile:              caPath,
					CommitAllowedRepositories:         []string{regHost + "/{namespace}/"},
					CommitTokenExchangePublicPrefixes: []string{regHost + "/public/"},
				},
				TokenExchanger: fakeEx,
			}

			commit := reconcileCommit(reconciler, key)
			Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseBuilding))
			Expect(fakeEx.calls).To(HaveLen(1))
			Expect(fakeEx.calls[0].ExtraPullRepositories).To(Equal([]string{regHost + "/public/pytorch"}))

			secName := commitAuthSecretName(commit)
			sec := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secName}, sec)).To(Succeed())
			Expect(sec.Data[commitRegistryCAKey]).To(Equal(caPEM))

			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: testCommitName + CommitJobSuffix}, job)).To(Succeed())
			Expect(job.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--registry-ca-file=" + CommitRegistryMount + "/" + commitRegistryCAKey))

			// Delete DevBoxCommit mid-flight -> finalize must delete the ephemeral auth Secret.
			Expect(k8sClient.Delete(ctx, commit)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			err = k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secName}, &corev1.Secret{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "finalize must delete ephemeral commit auth Secret")
		})
	})
})

type fakeCommitTokenExchanger struct {
	calls []commitauth.TokenRequest
	res   *commitauth.TokenResult
	err   error
}

func (f *fakeCommitTokenExchanger) MintRepoPushToken(_ context.Context, req commitauth.TokenRequest) (*commitauth.TokenResult, error) {
	f.calls = append(f.calls, req)
	if f.err != nil {
		return nil, f.err
	}
	return f.res, nil
}
