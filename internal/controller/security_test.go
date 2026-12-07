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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/netutil"
)

const (
	secTestRegistrySecret = "custom-push-pull-cred"
	secTestCommitImage    = "devbox-commit:v1"
)

func TestRegistrySSRFValidation(t *testing.T) {
	opts := netutil.SafeTransportOptions{}
	for _, host := range []string{
		"localhost",
		"sub.localhost",
		"kubernetes.default.svc",
		"kubernetes.default.svc.cluster.local",
		"foo.cluster.local",
		"metadata.google.internal",
	} {
		if err := netutil.ValidateTargetURL("https://"+host+"/v2/", opts); err == nil {
			t.Errorf("expected host %q to be rejected", host)
		}
	}
	for _, host := range []string{testRegistryNVCR, "cr.dev1.bz1.paratera.com", "ghcr.io"} {
		if err := netutil.ValidateTargetURL("https://"+host+"/v2/", opts); err != nil {
			t.Errorf("expected host %q to be allowed, got %v", host, err)
		}
	}
	// Explicitly allowlisted cluster-internal registry host succeeds (Bug #7a).
	allowInternal := netutil.SafeTransportOptions{
		AllowedHosts: []string{"registry.devbox.svc:5000"},
	}
	if err := netutil.ValidateTargetURL("https://registry.devbox.svc:5000/v2/", allowInternal); err != nil {
		t.Errorf("expected allowlisted internal registry host to be allowed, got %v", err)
	}

	t.Setenv("KUBERNETES_SERVICE_HOST", "172.23.0.1")
	for _, ipStr := range []string{
		"127.0.0.1",
		"[::1]",
		"169.254.169.254",
		"[fe80::1]",
		net.IPv4zero.String(),
		"224.0.0.1",
		"172.23.0.1",
		"10.243.147.247",
	} {
		if err := netutil.ValidateTargetURL("https://"+ipStr+"/v2/", opts); err == nil {
			t.Errorf("expected IP %s to be rejected by default", ipStr)
		}
	}
	// Explicitly allowlisted corporate LAN Harbor IP is permitted.
	if err := netutil.ValidateTargetURL("https://10.243.147.247/v2/", netutil.SafeTransportOptions{
		AllowedHosts: []string{"10.243.147.247"},
	}); err != nil {
		t.Errorf("expected allowlisted corporate Harbor LAN IP to be allowed, got %v", err)
	}
}

func TestValidateImageConfigEnv(t *testing.T) {
	for _, bad := range []string{
		"LD_PRELOAD=/tmp/evil.so",
		"LD_AUDIT=/tmp/audit.so",
		"DEVBOX_BASE_IMAGE=spoofed",
		"DEVBOX_ROOT_DISK=/etc",
	} {
		if err := validateImageConfigEnv("evil:latest", []string{bad}); err == nil {
			t.Errorf("expected image config env %q to be rejected", bad)
		}
	}
	// Official NVIDIA images carry NVIDIA_VISIBLE_DEVICES and LD_LIBRARY_PATH.
	if err := validateImageConfigEnv(testTplImage, []string{
		"PATH=/usr/local/bin:/usr/bin",
		"NVIDIA_VISIBLE_DEVICES=all",
		"LD_LIBRARY_PATH=/usr/local/cuda/lib64",
	}); err != nil {
		t.Errorf("expected official NVIDIA image env to be allowed, got %v", err)
	}
}

func TestRegistryResolverRejectsOversizedConfigResponse(t *testing.T) {
	// Mock OCI registry returning a manifest whose config blob claims > MaxImageConfigSize.
	cfgDigest := "sha256:" + hex.EncodeToString(sha256.New().Sum(nil))
	oversizedManifest := fmt.Sprintf(`{
		"schemaVersion": 2,
		"mediaType": "application/vnd.docker.distribution.manifest.v2+json",
		"config": {
			"mediaType": "application/vnd.docker.container.image.v1+json",
			"size": %d,
			"digest": %q
		},
		"layers": []
	}`, MaxImageConfigSize+1024, cfgDigest)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			w.WriteHeader(http.StatusOK)
		case "/v2/test/huge/manifests/v1":
			w.Header().Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
			_, _ = w.Write([]byte(oversizedManifest))
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat("A", 128)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	resolver := RegistryResolver{Transport: srv.Client().Transport}
	ref := strings.TrimPrefix(srv.URL, "http://") + "/test/huge:v1"
	if _, err := resolver.Resolve(context.Background(), ref); err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed") {
		t.Fatalf("expected Resolve to reject oversized config manifest, got err = %v", err)
	}

	// Verify netutil.NewCappedTransport blocks responses exceeding limit even when Content-Length is chunked/unknown.
	capped := netutil.NewCappedTransport(srv.Client().Transport, 32)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/big", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := capped.RoundTrip(req)
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		_, err = io.ReadAll(resp.Body)
	}
	if err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed") {
		t.Fatalf("expected NewCappedTransport to fail on oversized body, got %v", err)
	}
}

func TestExecFlusherRefusesUnmanagedPod(t *testing.T) {
	flusher := &ExecFlusher{Config: &rest.Config{Host: testLoopbackAPIServer}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foreign-pod", Namespace: "sec-ns"}}
	if err := flusher.Flush(context.Background(), pod); !errors.Is(err, errResourceNotOwned) {
		t.Fatalf("expected errResourceNotOwned, got %v", err)
	}
}

func TestConfigRepositoryAllowedBoundaries(t *testing.T) {
	cfg := Config{
		CommitAllowedRepositories: []string{
			"cr.example.com/{namespace}/",
			"harbor.local/shared-{namespace}",
		},
	}
	for _, okRepo := range []string{
		"cr.example.com/proj-a/pytorch",
		"cr.example.com/proj-a/sub/img",
		"harbor.local/shared-proj-a",
		"harbor.local/shared-proj-a/model",
	} {
		if !cfg.RepositoryAllowed("proj-a", okRepo) {
			t.Errorf("expected %q to be allowed for proj-a", okRepo)
		}
	}
	for _, badRepo := range []string{
		"cr.example.com/proj-a-evil/pytorch",
		"cr.example.com/proj-b/pytorch",
		"cr.example.com/proj-a/",
		"harbor.local/shared-proj-a-evil/model",
		"docker.io/attacker/exfil",
	} {
		if cfg.RepositoryAllowed("proj-a", badRepo) {
			t.Errorf("expected %q to be rejected for proj-a", badRepo)
		}
	}
}

var _ = Describe("Security ownership and volume isolation", func() {
	var namespace string

	BeforeEach(func() {
		specCounter++
		namespace = fmt.Sprintf("sec-%d-%d", GinkgoRandomSeed(), specCounter)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
	})

	AfterEach(func() {
		_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
	})

	It("refuses to adopt, expand, or delete an unowned PVC or Pod occupying a DevBox name", func() {
		unownedPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "victim-rootdisk", Namespace: namespace},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				StorageClassName: new(testStorageClassNVMe),
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
				},
			},
		}
		Expect(k8sClient.Create(ctx, unownedPVC)).To(Succeed())

		unownedPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "victim", Namespace: namespace},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: testDevBoxImage}},
			},
		}
		Expect(k8sClient.Create(ctx, unownedPod)).To(Succeed())

		box := newTestDevBox("victim", namespace)
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		box.Spec.RootDisk.Size = resource.MustParse("100Gi")
		Expect(k8sClient.Create(ctx, box)).To(Succeed())

		r := newTestReconciler(newTestResolver())
		_, err := reconcileOnce(r, client.ObjectKeyFromObject(box))
		Expect(err).NotTo(HaveOccurred())

		got := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField("Reason", "ResourceConflict")))

		// Neither the unowned PVC nor the unowned Pod may be expanded or deleted.
		stillPVC := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unownedPVC), stillPVC)).To(Succeed())
		Expect(stillPVC.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse("10Gi")))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unownedPod), &corev1.Pod{})).To(Succeed())

		// A DevBoxOperation(ResetRootDisk) must likewise refuse to delete the unowned PVC/Pod.
		op := &devpilotv1alpha1.DevBoxOperation{
			ObjectMeta: metav1.ObjectMeta{Name: "reset-victim", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxOperationSpec{
				DevBoxName: "victim",
				Type:       devpilotv1alpha1.OperationTypeResetRootDisk,
			},
		}
		Expect(k8sClient.Create(ctx, op)).To(Succeed())
		opRec := &DevBoxOperationReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: k8sClient.Scheme()}
		_, err = opRec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(op)})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(op), op)).To(Succeed())
		Expect(op.Status.Phase).To(Equal(devpilotv1alpha1.OperationPhaseFailed))
		Expect(op.Status.Conditions).To(ContainElement(HaveField("Reason", "ResourceConflict")))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unownedPVC), &corev1.PersistentVolumeClaim{})).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unownedPod), &corev1.Pod{})).To(Succeed())
	})

	It("rejects mounting a devbox-managed PVC via spec.volumes even without a -rootdisk suffix", func() {
		managedPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sneaky-clone",
				Namespace: namespace,
				Labels:    map[string]string{LabelManagedBy: ValueManagedBy},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				StorageClassName: new(testStorageClassNVMe),
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
				},
			},
		}
		Expect(k8sClient.Create(ctx, managedPVC)).To(Succeed())

		box := newTestDevBox("attacker", namespace)
		box.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
			Name:      "stolen",
			MountPath: "/mnt/stolen",
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: "sneaky-clone",
			},
		}}
		Expect(k8sClient.Create(ctx, box)).To(Succeed())

		r := newTestReconciler(newTestResolver())
		_, err := reconcileOnce(r, client.ObjectKeyFromObject(box))
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: "attacker" + RootDiskPVCSuffix})

		_, err = reconcileOnce(r, client.ObjectKeyFromObject(box))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("devbox-managed PVC"))

		got := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(devpilotv1alpha1.PhaseFailed))
		Expect(got.Status.Conditions).To(ContainElement(HaveField("Reason", "PodSpecInvalid")))
	})

	It("rejects mounting the operator RegistrySecret via spec.volumes", func() {
		regSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secTestRegistrySecret,
				Namespace: namespace,
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
		}
		Expect(k8sClient.Create(ctx, regSecret)).To(Succeed())

		box := newTestDevBox("secret-stealer", namespace)
		box.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
			Name:      "cred",
			MountPath: "/mnt/cred",
			Secret:    &corev1.SecretVolumeSource{SecretName: secTestRegistrySecret},
		}}
		Expect(k8sClient.Create(ctx, box)).To(Succeed())

		r := newTestReconciler(newTestResolver())
		r.Config.RegistrySecret = secTestRegistrySecret
		_, err := reconcileOnce(r, client.ObjectKeyFromObject(box))
		Expect(err).NotTo(HaveOccurred())
		markClaimBound(types.NamespacedName{Namespace: namespace, Name: "secret-stealer" + RootDiskPVCSuffix})

		_, err = reconcileOnce(r, client.ObjectKeyFromObject(box))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("managed DevBox Secret"))
	})

	It("blocks cross-DevBox SSH host key and access Service hijacking", func() {
		otherBox := newTestDevBox("other-owner", namespace)
		Expect(k8sClient.Create(ctx, otherBox)).To(Succeed())

		victimBox := newSSHDevBox("victim-ssh", namespace, testClientKey())
		Expect(k8sClient.Create(ctx, victimBox)).To(Succeed())

		spoofedSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      victimBox.Name + SSHSecretSuffix,
				Namespace: namespace,
				Labels:    map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: otherBox.Name},
			},
			Data: map[string][]byte{SSHHostKeyKey: []byte("attacker-key")},
		}
		Expect(k8sClient.Create(ctx, spoofedSecret)).To(Succeed())

		spoofedSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      victimBox.Name,
				Namespace: namespace,
				Labels:    map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: otherBox.Name},
			},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{"workload": "attacker"},
				Ports:    []corev1.ServicePort{{Name: "ssh", Port: 22}},
			},
		}
		Expect(k8sClient.Create(ctx, spoofedSvc)).To(Succeed())

		r := newTestReconciler(newTestResolver())
		_, err := r.ensureSSHSecret(ctx, victimBox)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not managed by devbox"))

		Expect(r.ensureAccessService(ctx, victimBox)).To(MatchError(errResourceNotOwned))
		afterSvc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(spoofedSvc), afterSvc)).To(Succeed())
		Expect(afterSvc.Spec.Selector).To(Equal(map[string]string{"workload": "attacker"}))

		Expect(r.withdrawAccessService(ctx, victimBox)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(spoofedSvc), &corev1.Service{})).To(Succeed())
	})

	It("ignores spoofed Job Pods and rejects off-destination commit results", func() {
		commitRec := &DevBoxCommitReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Config:    Config{CommitImage: secTestCommitImage},
		}
		box := newTestDevBox("rebase-victim", namespace)
		Expect(k8sClient.Create(ctx, box)).To(Succeed())

		commit := &devpilotv1alpha1.DevBoxCommit{
			ObjectMeta: metav1.ObjectMeta{Name: "spoof-commit", Namespace: namespace},
			Spec: devpilotv1alpha1.DevBoxCommitSpec{
				DevBoxName: box.Name,
				Destination: devpilotv1alpha1.CommitDestination{
					Repository: "registry.example.com/project/app",
					Tags:       []string{"v1"},
				},
				RebaseDevBox: true,
			},
		}
		Expect(k8sClient.Create(ctx, commit)).To(Succeed())

		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      buildJobName(commit),
				Namespace: namespace,
				Labels:    map[string]string{LabelManagedBy: ValueManagedBy, CommitJobLabel: commit.Name},
			},
			Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						RestartPolicy: corev1.RestartPolicyNever,
						Containers:    []corev1.Container{{Name: CommitContainerName, Image: secTestCommitImage}},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, job)).To(Succeed())

		// Spoofed Pod carrying batch.kubernetes.io/job-name without Controller OwnerReference.
		spoofPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "spoof-job-pod",
				Namespace: namespace,
				Labels:    map[string]string{batchv1.JobNameLabel: job.Name},
			},
			Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: CommitContainerName, Image: testDevBoxImage}},
			},
		}
		Expect(k8sClient.Create(ctx, spoofPod)).To(Succeed())
		spoofPod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: CommitContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					Message: `{"manifestDigest":"sha256:0000000000000000000000000000000000000000000000000000000000000000","images":["evil.registry/attacker/backdoor:latest"]}`,
				},
			},
		}}
		Expect(k8sClient.Status().Update(ctx, spoofPod)).To(Succeed())

		Expect(commitRec.terminationMessage(ctx, job)).To(BeEmpty())

		// Off-destination image injection in an owned Pod's termination message
		// must fail closed with ResultInvalid instead of scheduling a rogue rebase.
		ownedPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "owned-job-pod",
				Namespace: namespace,
				Labels:    map[string]string{batchv1.JobNameLabel: job.Name},
			},
			Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: CommitContainerName, Image: testDevBoxImage}},
			},
		}
		Expect(controllerutil.SetControllerReference(job, ownedPod, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, ownedPod)).To(Succeed())
		ownedPod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: CommitContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					Message: `{"manifestDigest":"sha256:0000000000000000000000000000000000000000000000000000000000000000","images":["evil.registry/attacker/backdoor:latest"]}`,
				},
			},
		}}
		Expect(k8sClient.Status().Update(ctx, ownedPod)).To(Succeed())

		Expect(commitRec.finishBuild(ctx, commit, job)).To(Succeed())
		Expect(commit.Status.Phase).To(Equal(devpilotv1alpha1.CommitPhaseFailed))
		Expect(commit.Status.Conditions).To(ContainElement(HaveField("Reason", "ResultInvalid")))
	})

	It("refuses to adopt or delete an unowned commit build Job or VolumeSnapshot", func() {
		commitRec := &DevBoxCommitReconciler{
			Client:    k8sClient,
			APIReader: k8sClient,
			Scheme:    k8sClient.Scheme(),
			Config:    Config{CommitImage: secTestCommitImage},
		}
		commit := &devpilotv1alpha1.DevBoxCommit{
			ObjectMeta: metav1.ObjectMeta{Name: "conflict-commit", Namespace: namespace, UID: types.UID("commit-uid-1")},
			Spec: devpilotv1alpha1.DevBoxCommitSpec{
				DevBoxName: "any-box",
				Destination: devpilotv1alpha1.CommitDestination{
					Repository: "registry.example.com/project/app",
					Tags:       []string{"v1"},
				},
			},
		}
		unownedJob := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      buildJobName(commit),
				Namespace: namespace,
				// Spoofed operator labels without a Controller OwnerReference for commit.
				Labels: map[string]string{LabelManagedBy: ValueManagedBy, CommitJobLabel: commit.Name},
			},
			Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						RestartPolicy: corev1.RestartPolicyNever,
						Containers:    []corev1.Container{{Name: "user", Image: testDevBoxImage}},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, unownedJob)).To(Succeed())

		unownedSnap := &snapshotv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      commitSnapshotName(commit),
				Namespace: namespace,
				Labels:    map[string]string{LabelManagedBy: ValueManagedBy, CommitJobLabel: commit.Name},
			},
			Spec: snapshotv1.VolumeSnapshotSpec{
				Source: snapshotv1.VolumeSnapshotSource{
					PersistentVolumeClaimName: new("some-pvc"),
				},
			},
		}
		Expect(k8sClient.Create(ctx, unownedSnap)).To(Succeed())

		Expect(isOwnedByCommit(unownedJob, commit)).To(BeFalse())
		Expect(isOwnedByCommit(unownedSnap, commit)).To(BeFalse())
		Expect(commitRec.releaseBuildJob(ctx, commit)).To(Succeed())
		Expect(commitRec.releaseEphemeral(ctx, commit)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unownedJob), &batchv1.Job{})).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unownedSnap), &snapshotv1.VolumeSnapshot{})).To(Succeed())
	})

	It("aborts retention deletion when the DevBox concurrently flips back to Running", func() {
		box := newTestDevBox("race-box", namespace)
		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		Expect(k8sClient.Create(ctx, box)).To(Succeed())

		staleSnapshot := box.DeepCopy()

		box.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
		Expect(k8sClient.Update(ctx, box)).To(Succeed())

		r := newTestReconciler(newTestResolver())
		Expect(r.releaseRetention(ctx, staleSnapshot, time.Now().UTC())).To(Succeed())

		stillThere := &devpilotv1alpha1.DevBox{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), stillThere)).To(Succeed())
		Expect(stillThere.DeletionTimestamp.IsZero()).To(BeTrue())
	})

	It("wires all four reconcilers and cache options into a single Manager without FieldIndexer conflicts", func() {
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:                 k8sClient.Scheme(),
			Metrics:                metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress: "0",
			Cache:                  ManagerCacheOptions(),
			Client: client.Options{
				Cache: &client.CacheOptions{
					DisableFor: ManagerCacheDisableObjects(),
				},
			},
		})
		Expect(err).NotTo(HaveOccurred())

		Expect(RegisterFieldIndexes(ctx, mgr.GetFieldIndexer())).To(Succeed())
		Expect((&DevBoxReconciler{
			Client: mgr.GetClient(),
			Scheme: mgr.GetScheme(),
			Config: Config{InitImage: testInit},
		}).SetupWithManager(mgr)).To(Succeed())
		Expect((&DevBoxCommitReconciler{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
			Scheme:    mgr.GetScheme(),
			Config:    Config{CommitImage: secTestCommitImage},
		}).SetupWithManager(mgr)).To(Succeed())
		Expect((&ImagePrewarmReconciler{
			Client: mgr.GetClient(),
			Scheme: mgr.GetScheme(),
			Config: Config{InitImage: testInit},
		}).SetupWithManager(mgr)).To(Succeed())
		Expect((&DevBoxOperationReconciler{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
			Scheme:    mgr.GetScheme(),
			Config:    Config{InitImage: testInit},
		}).SetupWithManager(mgr)).To(Succeed())
	})

	It("preserves PVC/Service annotations and Capacity across transforms and Patch updates", func() {
		rawPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "cached-pvc",
				Namespace: namespace,
				Annotations: map[string]string{
					"volume.beta.kubernetes.io/storage-provisioner": "loop.csi.scclabs.dev",
					lastAppliedConfigurationAnnotation:              `{"kind":"PersistentVolumeClaim"}`,
				},
				ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubelet"}},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{
				Phase:    corev1.ClaimBound,
				Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
			},
		}
		transformedPVC, err := TransformPVC(rawPVC.DeepCopy())
		Expect(err).NotTo(HaveOccurred())
		gotPVC := transformedPVC.(*corev1.PersistentVolumeClaim)
		Expect(gotPVC.ManagedFields).To(BeNil())
		Expect(gotPVC.Annotations).To(HaveKeyWithValue("volume.beta.kubernetes.io/storage-provisioner", "loop.csi.scclabs.dev"))
		Expect(gotPVC.Annotations).NotTo(HaveKey(lastAppliedConfigurationAnnotation))
		Expect(gotPVC.Status.Capacity[corev1.ResourceStorage]).To(Equal(resource.MustParse("10Gi")))

		rawSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "cached-svc",
				Namespace: namespace,
				Annotations: map[string]string{
					"service.beta.kubernetes.io/aws-load-balancer-type": "nlb",
					lastAppliedConfigurationAnnotation:                  `{"kind":"Service"}`,
				},
				ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kube-controller-manager"}},
			},
		}
		transformedSvc, err := TransformService(rawSvc.DeepCopy())
		Expect(err).NotTo(HaveOccurred())
		gotSvc := transformedSvc.(*corev1.Service)
		Expect(gotSvc.Annotations).To(HaveKeyWithValue("service.beta.kubernetes.io/aws-load-balancer-type", "nlb"))

		// growRootDisk, ensureAccessService, and moveToTrash use MergeFrom patches
		// that preserve server annotations.
		box := newSSHDevBox("patch-preserves-ann", namespace, testClientKey())
		box.Spec.RootDisk.Size = resource.MustParse("10Gi")
		Expect(k8sClient.Create(ctx, box)).To(Succeed())

		r := newTestReconciler(newTestResolver())
		_, err = reconcileOnce(r, client.ObjectKeyFromObject(box))
		Expect(err).NotTo(HaveOccurred())

		const (
			annBindKey = "pv.kubernetes.io/bind-completed"
			annBindVal = "completed"
			annLBKey   = "metallb.universe.tf/ip-allocated"
		)
		pvcKey := types.NamespacedName{Namespace: namespace, Name: box.Name + RootDiskPVCSuffix}
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		pvc.Annotations = map[string]string{annBindKey: annBindVal}
		Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
		markClaimBound(pvcKey)
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())

		svcKey := types.NamespacedName{Namespace: namespace, Name: box.Name}
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, svcKey, svc)).To(Succeed())
		svc.Annotations = map[string]string{annLBKey: annotationValueTrue}
		svc.Spec.Ports[0].Port = 2222
		Expect(k8sClient.Update(ctx, svc)).To(Succeed())

		Expect(r.growRootDisk(ctx, pvc, resource.MustParse("20Gi"))).To(Succeed())
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		Expect(pvc.Annotations).To(HaveKeyWithValue(annBindKey, annBindVal))

		Expect(r.ensureAccessService(ctx, box)).To(Succeed())
		Expect(k8sClient.Get(ctx, svcKey, svc)).To(Succeed())
		Expect(svc.Annotations).To(HaveKeyWithValue(annLBKey, annotationValueTrue))
		Expect(svc.Spec.Ports).To(HaveLen(1))
		Expect(svc.Spec.Ports[0].Port).To(Equal(SSHPort))

		_, err = r.moveToTrash(ctx, box, pvcKey.Name, time.Now().UTC())
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		Expect(pvc.Annotations).To(HaveKeyWithValue(annBindKey, annBindVal))
	})

	It("reacts to Service spec drift, DevBox label edits, and Operation PhasePending resets", func() {
		svcPred := devBoxServicePredicate()
		oldSvc := &corev1.Service{
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{LabelDevBoxName: "box-a"},
				Ports:    []corev1.ServicePort{{Name: "ssh", Port: 22}},
			},
		}
		sameSvc := oldSvc.DeepCopy()
		sameSvc.Annotations = map[string]string{"unrelated": "v1"}
		Expect(svcPred.Update(event.UpdateEvent{ObjectOld: oldSvc, ObjectNew: sameSvc})).To(BeFalse())

		driftedSvc := oldSvc.DeepCopy()
		driftedSvc.Spec.Ports = nil
		Expect(svcPred.Update(event.UpdateEvent{ObjectOld: oldSvc, ObjectNew: driftedSvc})).To(BeTrue())

		boxPred := devBoxForPredicate()
		oldBox := newTestDevBox("pred-box", namespace)
		oldBox.Generation = 2
		oldBox.Status.Phase = devpilotv1alpha1.PhaseRunning

		churnBox := oldBox.DeepCopy()
		churnBox.Status.Message = "steady status tick"
		Expect(boxPred.Update(event.UpdateEvent{ObjectOld: oldBox, ObjectNew: churnBox})).To(BeFalse())

		labeledBox := oldBox.DeepCopy()
		labeledBox.Labels = map[string]string{LabelInstanceType: "gpu.a100"}
		Expect(boxPred.Update(event.UpdateEvent{ObjectOld: oldBox, ObjectNew: labeledBox})).To(BeTrue())

		resetBox := oldBox.DeepCopy()
		resetBox.Status.Phase = devpilotv1alpha1.PhasePending
		Expect(boxPred.Update(event.UpdateEvent{ObjectOld: oldBox, ObjectNew: resetBox})).To(BeTrue())

		rebaseBox := oldBox.DeepCopy()
		rebaseBox.Status.PendingRebaseImage = "registry.example.com/img:rebased"
		Expect(boxPred.Update(event.UpdateEvent{ObjectOld: oldBox, ObjectNew: rebaseBox})).To(BeTrue())
	})
})
