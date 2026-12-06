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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func TestRegistrySSRFValidation(t *testing.T) {
	for _, host := range []string{
		"localhost",
		"sub.localhost",
		"kubernetes.default.svc",
		"kubernetes.default.svc.cluster.local",
		"foo.cluster.local",
		"metadata.google.internal",
	} {
		if err := validateRegistryHost(host); err == nil {
			t.Errorf("expected host %q to be rejected", host)
		}
	}
	for _, host := range []string{"nvcr.io", "cr.dev1.bz1.paratera.com", "ghcr.io"} {
		if err := validateRegistryHost(host); err != nil {
			t.Errorf("expected host %q to be allowed, got %v", host, err)
		}
	}

	k8sAPI := net.ParseIP("172.23.0.1")
	for _, ipStr := range []string{
		"127.0.0.1",
		"::1",
		"169.254.169.254",
		"fe80::1",
		net.IPv4zero.String(),
		"224.0.0.1",
		"172.23.0.1",
	} {
		if err := validateRegistryIP(net.ParseIP(ipStr), k8sAPI); err == nil {
			t.Errorf("expected IP %s to be rejected", ipStr)
		}
	}
	// Corporate LAN Harbor IP must remain allowed.
	if err := validateRegistryIP(net.ParseIP("10.243.147.247"), k8sAPI); err != nil {
		t.Errorf("expected corporate Harbor LAN IP to be allowed, got %v", err)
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
	if err := validateImageConfigEnv("nvcr.io/nvidia/pytorch:25.08-py3", []string{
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

	// Verify cappedResponseTransport blocks responses exceeding limit even when Content-Length is chunked/unknown.
	capped := &cappedResponseTransport{base: srv.Client().Transport, limit: 32}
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
		t.Fatalf("expected cappedResponseTransport to fail on oversized body, got %v", err)
	}
}

func TestExecFlusherRefusesUnmanagedPod(t *testing.T) {
	flusher := &ExecFlusher{Config: &rest.Config{Host: "https://127.0.0.1:6443"}}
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
				Containers: []corev1.Container{{Name: "app", Image: "busybox"}},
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
})
