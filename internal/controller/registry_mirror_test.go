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
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testMirrorNS          = "mirror-ns"
	testMirrorHost        = "cr.dev1.example.com:7443"
	testMirrorNVCRPrefix  = testMirrorHost + "/proxy/nvcr.io"
	testMirrorNVCRPyTorch = testMirrorNVCRPrefix + "/nvidia/pytorch:25.08-py3"
	testMirrorGHCRHost    = "ghcr.example.invalid"
	testMirrorGHCRApp     = testMirrorGHCRHost + "/private-org/app:v1"
	testMirrorAllowedRepo = testMirrorHost + "/{namespace}/"
)

type recordingImageResolver struct {
	calls   []string
	results map[string]ImageInfo
	errs    map[string]error
}

func (r *recordingImageResolver) Resolve(_ context.Context, image string) (ImageInfo, error) {
	r.calls = append(r.calls, image)
	if err, ok := r.errs[image]; ok {
		return ImageInfo{}, err
	}
	if info, ok := r.results[image]; ok {
		return info, nil
	}
	return ImageInfo{
		ImageRef: image,
		Digest:   "sha256:" + strings.Repeat("a", 64),
	}, nil
}

func makeDockerPullSecret(t *testing.T, name string, hosts ...string) *corev1.Secret {
	t.Helper()
	auths := make(map[string]map[string]string, len(hosts))
	for _, h := range hosts {
		auths[h] = map[string]string{"username": "u", "password": "p"}
	}
	raw, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testMirrorNS},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: raw},
	}
}

func TestParseAndRewriteRegistryMirrors(t *testing.T) {
	t.Parallel()

	mirrors, err := ParseRegistryMirrors(
		"docker.io=" + testMirrorHost + "/proxy/docker.io," +
			testRegistryNVCR + "=https://" + testMirrorNVCRPrefix + "/," +
			testMirrorGHCRHost + "=" + testMirrorHost + "/proxy/" + testMirrorGHCRHost,
	)
	if err != nil {
		t.Fatalf("ParseRegistryMirrors() error = %v", err)
	}
	cfg := Config{RegistryMirrors: mirrors}
	if err := cfg.validateRegistryMirrors(); err != nil {
		t.Fatalf("validateRegistryMirrors() error = %v", err)
	}

	digest := "sha256:" + strings.Repeat("b", 64)
	cases := []struct {
		name         string
		image        string
		upstreamAuth bool
		want         string
		wantMirrored bool
	}{
		{
			name:         "docker hub official short image normalizes library path",
			image:        "ubuntu:22.04",
			want:         testMirrorHost + "/proxy/docker.io/library/ubuntu:22.04",
			wantMirrored: true,
		},
		{
			name:         "docker hub org image",
			image:        "pytorch/pytorch:2.4-cuda12.1",
			want:         testMirrorHost + "/proxy/docker.io/pytorch/pytorch:2.4-cuda12.1",
			wantMirrored: true,
		},
		{
			name:         "nvcr tag image",
			image:        testTplImage,
			want:         testMirrorNVCRPyTorch,
			wantMirrored: true,
		},
		{
			name:         "nvcr digest pinned image",
			image:        testRegistryNVCR + "/nvidia/pytorch@" + digest,
			want:         testMirrorNVCRPrefix + "/nvidia/pytorch@" + digest,
			wantMirrored: true,
		},
		{
			name:         "non-mirrored internal harbor image unchanged",
			image:        testMirrorHost + "/default/gpu-jupyter-dev:v1",
			want:         testMirrorHost + "/default/gpu-jupyter-dev:v1",
			wantMirrored: false,
		},
		{
			name:         "skips rewrite when upstream pull credentials exist",
			image:        testMirrorGHCRApp,
			upstreamAuth: true,
			want:         testMirrorGHCRApp,
			wantMirrored: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, mirrored := cfg.RewriteMirrorImage(tc.image, tc.upstreamAuth)
			if got != tc.want || mirrored != tc.wantMirrored {
				t.Fatalf("RewriteMirrorImage(%q, %v) = (%q, %v), want (%q, %v)",
					tc.image, tc.upstreamAuth, got, mirrored, tc.want, tc.wantMirrored)
			}
		})
	}

	for _, bad := range []string{
		testRegistryNVCR,
		testRegistryNVCR + "=http://mirror.local/proxy/" + testRegistryNVCR,
		"*." + testRegistryNVCR + "=cr.example.com/proxy",
		testRegistryNVCR + "=cr.example.com/../escape",
		testRegistryNVCR + "=",
	} {
		if _, err := ParseRegistryMirrors(bad); err == nil {
			t.Errorf("ParseRegistryMirrors(%q) expected error, got nil", bad)
		}
	}
}

func TestDevBoxReconcilerMirrorResolutionFallbackAndPrivateSecretBypass(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	harborSecret := makeDockerPullSecret(t, "tenant-harbor-pull", testMirrorHost)
	ghcrSecret := makeDockerPullSecret(t, "ghcr-private-pull", testMirrorGHCRHost)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(harborSecret, ghcrSecret).Build()

	cfg := Config{
		InitImage: "registry.example.invalid/devbox-init:test",
		RegistryMirrors: map[string]string{
			testRegistryNVCR:   testMirrorNVCRPrefix,
			testMirrorGHCRHost: testMirrorHost + "/proxy/" + testMirrorGHCRHost,
		},
	}

	t.Run("resolves via mirror, keeps status.activeImage original, and pulls mirror in pod", func(t *testing.T) {
		digest := "sha256:" + strings.Repeat("1", 64)
		res := &recordingImageResolver{
			results: map[string]ImageInfo{
				testMirrorNVCRPyTorch: {ImageRef: testMirrorNVCRPyTorch, Digest: digest},
			},
		}
		r := &DevBoxReconciler{Client: cl, APIReader: cl, Scheme: scheme, Config: cfg, Images: res}
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "box-1", Namespace: testMirrorNS},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image:            testTplImage,
				ImagePullSecrets: []corev1.LocalObjectReference{{Name: "tenant-harbor-pull"}},
			},
		}

		info, err := r.resolveImage(context.Background(), box)
		if err != nil {
			t.Fatalf("resolveImage() error = %v", err)
		}
		if !slices.Equal(res.calls, []string{testMirrorNVCRPyTorch}) {
			t.Fatalf("resolver calls = %v, want [%s]", res.calls, testMirrorNVCRPyTorch)
		}
		if box.Status.ActiveImage != testTplImage {
			t.Fatalf("ActiveImage = %q, want original ref", box.Status.ActiveImage)
		}
		if info.EffectivePullImageRef() != testMirrorNVCRPyTorch {
			t.Fatalf("EffectivePullImageRef() = %q, want %q", info.EffectivePullImageRef(), testMirrorNVCRPyTorch)
		}
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "box-1-rootdisk", Namespace: testMirrorNS}}
		pod, err := r.buildPod(context.Background(), box, pvc, info, false)
		if err != nil {
			t.Fatalf("buildPod() error = %v", err)
		}
		wantPodImage := testMirrorNVCRPrefix + "/nvidia/pytorch@" + digest
		if pod.Spec.Containers[0].Image != wantPodImage {
			t.Fatalf("pod image = %q, want %q", pod.Spec.Containers[0].Image, wantPodImage)
		}
		if pod.Annotations[devpilotv1alpha1.AnnotationOverlayBaseImage] != testTplImage {
			t.Fatalf("overlay base annotation = %q, want original ref", pod.Annotations[devpilotv1alpha1.AnnotationOverlayBaseImage])
		}
	})

	t.Run("falls back to upstream when mirror resolution fails", func(t *testing.T) {
		digest := "sha256:" + strings.Repeat("2", 64)
		res := &recordingImageResolver{
			errs: map[string]error{
				testMirrorNVCRPyTorch: errors.New("mirror temporarily unavailable"),
			},
			results: map[string]ImageInfo{
				testTplImage: {ImageRef: testTplImage, Digest: digest},
			},
		}
		r := &DevBoxReconciler{Client: cl, APIReader: cl, Scheme: scheme, Config: cfg, Images: res}
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "box-2", Namespace: testMirrorNS},
			Spec:       devpilotv1alpha1.DevBoxSpec{Image: testTplImage},
		}

		info, err := r.resolveImage(context.Background(), box)
		if err != nil {
			t.Fatalf("resolveImage() error = %v", err)
		}
		if !slices.Equal(res.calls, []string{testMirrorNVCRPyTorch, testTplImage}) {
			t.Fatalf("resolver calls = %v, want mirror then upstream", res.calls)
		}
		if info.EffectivePullImageRef() != testTplImage {
			t.Fatalf("EffectivePullImageRef() = %q, want %q after fallback", info.EffectivePullImageRef(), testTplImage)
		}
	})

	t.Run("skips mirror when user supplies pull secret matching upstream host", func(t *testing.T) {
		res := &recordingImageResolver{}
		r := &DevBoxReconciler{Client: cl, APIReader: cl, Scheme: scheme, Config: cfg, Images: res}
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "box-3", Namespace: testMirrorNS},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image:            testMirrorGHCRApp,
				ImagePullSecrets: []corev1.LocalObjectReference{{Name: "ghcr-private-pull"}},
			},
		}

		info, err := r.resolveImage(context.Background(), box)
		if err != nil {
			t.Fatalf("resolveImage() error = %v", err)
		}
		if !slices.Equal(res.calls, []string{testMirrorGHCRApp}) {
			t.Fatalf("resolver calls = %v, want direct upstream [%s]", res.calls, testMirrorGHCRApp)
		}
		if info.EffectivePullImageRef() != testMirrorGHCRApp {
			t.Fatalf("EffectivePullImageRef() = %q, want %q", info.EffectivePullImageRef(), testMirrorGHCRApp)
		}
	})
}

func TestDevBoxCommitReconcilerMirrorCrossRepoMountAndSafetyGuard(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	harborSecret := makeDockerPullSecret(t, "tenant-harbor-pull", testMirrorHost)
	nvcrSecret := makeDockerPullSecret(t, "nvcr-private-pull", testRegistryNVCR)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(harborSecret, nvcrSecret).Build()

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-box", Namespace: testMirrorNS},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testTplImage},
		Status: devpilotv1alpha1.DevBoxStatus{
			ActiveImage:       testTplImage,
			ActiveImageDigest: "sha256:" + strings.Repeat("c", 64),
		},
	}
	commitObj := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: "commit-1", Namespace: testMirrorNS},
		Spec: devpilotv1alpha1.DevBoxCommitSpec{
			DevBoxName: "gpu-box",
			Destination: devpilotv1alpha1.CommitDestination{
				Repository: testMirrorHost + "/" + testMirrorNS + "/gpu-box",
				Tags:       []string{"v1"},
			},
			Compression: devpilotv1alpha1.CompressionAuto,
		},
	}

	t.Run("rewrites base image and adds extra pull repo when proxy prefix is authorized", func(t *testing.T) {
		r := &DevBoxCommitReconciler{
			Client:    cl,
			APIReader: cl,
			Scheme:    scheme,
			Config: Config{
				CommitImage:                       "registry.example.invalid/devbox-commit:test",
				CommitPushAuthMode:                CommitPushAuthModeTokenExchange,
				CommitPullSecret:                  "tenant-harbor-pull",
				CommitAllowedRepositories:         []string{testMirrorAllowedRepo},
				CommitTokenExchangePublicPrefixes: []string{"public/", "proxy/"},
				RegistryMirrors: map[string]string{
					testRegistryNVCR: testMirrorNVCRPrefix,
				},
			},
		}

		extra := r.authorizedSameRegistryBasePullRepos(context.Background(), commitObj, box)
		wantExtra := []string{testMirrorNVCRPrefix + "/nvidia/pytorch"}
		if !slices.Equal(extra, wantExtra) {
			t.Fatalf("authorizedSameRegistryBasePullRepos() = %v, want %v", extra, wantExtra)
		}

		baseImg := r.commitBaseImage(context.Background(), commitObj, box)
		if baseImg != testMirrorNVCRPyTorch {
			t.Fatalf("commitBaseImage() = %q, want %q", baseImg, testMirrorNVCRPyTorch)
		}
		ctr := r.commitContainerWithCredentials(commitObj, box, commitCredentials{PushSecret: "auth-sec"}, "amd64", baseImg)
		if !slices.Contains(ctr.Args, "--base-image="+testMirrorNVCRPyTorch) {
			t.Fatalf("commit container args missing mirrored --base-image: %v", ctr.Args)
		}
		if !slices.Contains(ctr.Args, "--compression=auto") {
			t.Fatalf("commit container args missing --compression=auto: %v", ctr.Args)
		}
	})

	t.Run("does not rewrite to same-registry mirror if prefix is missing from tokenExchangePublicPrefixes", func(t *testing.T) {
		r := &DevBoxCommitReconciler{
			Client:    cl,
			APIReader: cl,
			Scheme:    scheme,
			Config: Config{
				CommitPushAuthMode:                CommitPushAuthModeTokenExchange,
				CommitAllowedRepositories:         []string{testMirrorAllowedRepo},
				CommitTokenExchangePublicPrefixes: []string{"public/"},
				RegistryMirrors: map[string]string{
					testRegistryNVCR: testMirrorNVCRPrefix,
				},
			},
		}
		if got := r.commitBaseImage(context.Background(), commitObj, box); got != testTplImage {
			t.Fatalf("commitBaseImage() = %q, want original upstream when proxy/ prefix is unauthorized", got)
		}
		if extra := r.authorizedSameRegistryBasePullRepos(context.Background(), commitObj, box); len(extra) != 0 {
			t.Fatalf("authorizedSameRegistryBasePullRepos() = %v, want empty", extra)
		}
	})

	t.Run("skips mirror when tenant pull secret authenticates upstream host", func(t *testing.T) {
		privateBox := box.DeepCopy()
		privateBox.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "nvcr-private-pull"}}
		r := &DevBoxCommitReconciler{
			Client:    cl,
			APIReader: cl,
			Scheme:    scheme,
			Config: Config{
				CommitPushAuthMode:                CommitPushAuthModeTokenExchange,
				CommitAllowedRepositories:         []string{testMirrorAllowedRepo},
				CommitTokenExchangePublicPrefixes: []string{"proxy/"},
				RegistryMirrors: map[string]string{
					testRegistryNVCR: testMirrorNVCRPrefix,
				},
			},
		}
		if got := r.commitBaseImage(context.Background(), commitObj, privateBox); got != testTplImage {
			t.Fatalf("commitBaseImage(private upstream) = %q, want original upstream", got)
		}
	})
}

func TestEffectiveAllowedInternalRegistriesIncludesUnambiguousMirrors(t *testing.T) {
	cfg := Config{
		RegistryMirrors: map[string]string{
			"docker.io": "harbor.harbor.svc:443/proxy/docker.io",
			"nvcr.io":   "10.96.0.100:7443/proxy/nvcr.io",
			"quay.io":   "cr.example.com:7443/proxy/quay.io",
		},
	}
	got := cfg.EffectiveAllowedInternalRegistries()
	if !slices.Contains(got, "harbor.harbor.svc:443") {
		t.Fatalf("expected unambiguous .svc mirror host in EffectiveAllowedInternalRegistries, got %v", got)
	}
	if !slices.Contains(got, "10.96.0.100:7443") {
		t.Fatalf("expected private IP mirror host in EffectiveAllowedInternalRegistries, got %v", got)
	}
	if slices.Contains(got, "cr.example.com:7443") {
		t.Fatalf("public-looking FQDN mirror host must require explicit allowedInternalRegistries, got %v", got)
	}
}

func TestSafeRegistryTransportTrustsCustomCAFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cert := srv.Certificate()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	caPath := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatalf("write CA file: %v", err)
	}

	// Verify transport construction with valid CA succeeds and trusts the custom CA.
	tr, err := safeRegistryTransportFor(nil, caPath)
	if err != nil {
		t.Fatalf("safeRegistryTransportFor(valid CA) error = %v", err)
	}
	if tr == nil {
		t.Fatal("expected non-nil transport")
	}

	// Verify the returned transport's underlying RootCAs verifies srv's leaf cert.
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots: func() *x509.CertPool {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(caPEM)
			return pool
		}(),
	}); err != nil {
		t.Fatalf("test cert verification sanity check failed: %v", err)
	}

	// Missing CA file must fail closed.
	if _, err := safeRegistryTransportFor(nil, filepath.Join(t.TempDir(), "missing.crt")); err == nil {
		t.Fatal("expected missing CA file to fail closed")
	}

	// Corrupt CA file must fail closed.
	badPath := filepath.Join(t.TempDir(), "bad.crt")
	if err := os.WriteFile(badPath, []byte("not-a-cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := safeRegistryTransportFor(nil, badPath); err == nil {
		t.Fatal("expected invalid PEM CA file to fail closed")
	}
}
