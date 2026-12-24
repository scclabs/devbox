/*
Copyright 2026.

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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

type stubImageResolver struct {
	calls int
	info  ImageInfo
}

func (s *stubImageResolver) Resolve(_ context.Context, _ string) (ImageInfo, error) {
	s.calls++
	return s.info, nil
}

func TestResolvePinnedImagePreservesPerDevBoxImageRef(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	stub := &stubImageResolver{info: ImageInfo{Digest: digest}}
	r := &DevBoxReconciler{Images: stub}

	boxA := &devpilotv1alpha1.DevBox{Spec: devpilotv1alpha1.DevBoxSpec{Image: "registry.example.com/team/dev:v1"}}
	boxB := &devpilotv1alpha1.DevBox{Spec: devpilotv1alpha1.DevBoxSpec{Image: "registry.example.com/team/dev:v2"}}

	infoA, err := r.resolvePinnedImage(context.Background(), boxA, digest)
	if err != nil {
		t.Fatal(err)
	}
	infoB, err := r.resolvePinnedImage(context.Background(), boxB, digest)
	if err != nil {
		t.Fatal(err)
	}
	if infoA.ImageRef != boxA.Spec.Image {
		t.Fatalf("boxA ImageRef = %q, want %q", infoA.ImageRef, boxA.Spec.Image)
	}
	if infoB.ImageRef != boxB.Spec.Image {
		t.Fatalf("boxB ImageRef = %q, want %q", infoB.ImageRef, boxB.Spec.Image)
	}
	if stub.calls != 1 {
		t.Fatalf("expected 1 cached registry lookup, got %d", stub.calls)
	}
}

func TestEnsureClonePVCReturnsErrorWhenCloneFails(t *testing.T) {
	const testNS = "commit-ns"
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := devpilotv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "box-1", Namespace: testNS, UID: "uid-box"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:    testUbuntuImage,
			RootDisk: devpilotv1alpha1.RootDiskSpec{Size: resource.MustParse("10Gi")},
		},
	}
	// PVC exists with StorageClass="" and no storage size -> force clonePVC failure by omitting source size.
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rootDiskClaimName(box),
			Namespace: testNS,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: devpilotv1alpha1.GroupVersion.String(),
				Kind:       "DevBox",
				Name:       box.Name,
				UID:        box.UID,
				Controller: new(true),
			}},
		},
	}
	commit := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: testNS, UID: "uid-c1"},
		Spec: devpilotv1alpha1.DevBoxCommitSpec{
			DevBoxName:  box.Name,
			Destination: devpilotv1alpha1.CommitDestination{Repository: "reg/img", Tags: []string{"v1"}},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&devpilotv1alpha1.DevBoxCommit{}).
		WithObjects(box, pvc, commit).
		Build()
	// Empty Scheme causes clonePVC's SetControllerReference to return an error.
	r := &DevBoxCommitReconciler{Client: cl, Scheme: runtime.NewScheme()}

	name, waiting, err := r.ensureClonePVC(context.Background(), commit, box, "snap-1", devpilotv1alpha1.CommitModeOnlineSnapshot)
	if err == nil {
		t.Fatalf("expected non-nil error when clonePVC fails, got name=%q waiting=%v err=nil", name, waiting)
	}
	if commit.Status.Phase != devpilotv1alpha1.CommitPhaseFailed {
		t.Fatalf("expected CommitPhaseFailed, got %q", commit.Status.Phase)
	}
}

func TestPrewarmPodNameValidDNS1123WhenTruncatedAtDot(t *testing.T) {
	// Construct prewarmName + "-" + nodeName so index 54 (63 - len("-12345678")) lands on '.'.
	prewarm := "pw"
	node := strings.Repeat("a", 50) + ".node.cluster.local"
	got := prewarmPodName(prewarm, node)
	if errs := validation.IsDNS1123Subdomain(got); len(errs) > 0 {
		t.Fatalf("prewarmPodName(%q, %q) = %q is invalid DNS-1123 subdomain: %v", prewarm, node, got, errs)
	}
	if strings.Contains(got, ".-") {
		t.Fatalf("prewarmPodName produced invalid '.-' sequence: %q", got)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestResolveWithKeychainPreservesPointerTransport(t *testing.T) {
	called := false
	tr := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		called = true
		return nil, http.ErrHandlerTimeout
	})
	res := &RegistryResolver{Transport: tr}
	_, _ = resolveWithKeychain(context.Background(), res, "registry.example.com/org/img:v1", func() authn.Keychain {
		return authn.DefaultKeychain
	})
	if !called {
		t.Fatal("expected *RegistryResolver.Transport to be preserved when injecting keychain")
	}
}

func TestOCIPullEmptyRetryTransportRecoversColdMirrorZeroBody(t *testing.T) {
	var blobCalls atomic.Int32
	base := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		n := blobCalls.Add(1)
		switch n {
		case 1:
			// Simulate Harbor Proxy Cache cold-miss Content-Length: 0 response.
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: 0,
				Header:        http.Header{"Content-Length": []string{"0"}},
				Body:          io.NopCloser(bytes.NewReader(nil)),
			}, nil
		case 2:
			// Simulate chunked 0-byte EOF on second probe.
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: -1,
				Header:        http.Header{},
				Body:          io.NopCloser(bytes.NewReader(nil)),
			}, nil
		default:
			payload := []byte(`{"architecture":"amd64","os":"linux","config":{}}`)
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: -1,
				Header:        http.Header{},
				Body:          io.NopCloser(bytes.NewReader(payload)),
			}, nil
		}
	})
	rt := newOCIPullEmptyRetryTransport(base, []time.Duration{time.Millisecond, time.Millisecond})
	req, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodGet,
		"https://cr.example.com/v2/proxy/docker.io/nvidia/cuda/blobs/sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !strings.Contains(string(got), `"architecture":"amd64"`) || blobCalls.Load() != 3 {
		t.Fatalf("got body=%q calls=%d, want valid JSON after 3 attempts", string(got), blobCalls.Load())
	}
}

func TestBuildPodNonRootDockerSocketUIDAndResViewScope(t *testing.T) {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = devpilotv1alpha1.AddToScheme(s)

	uid := int64(1000)
	gid := int64(2000)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "nr-box", Namespace: testNamespaceTeamA, UID: "uid-nr"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:    testUbuntuImage,
			RootDisk: devpilotv1alpha1.RootDiskSpec{Size: resource.MustParse("10Gi")},
			Docker:   &devpilotv1alpha1.DockerSpec{Enabled: true},
			Security: &devpilotv1alpha1.DevBoxSecurity{RunAsUser: &uid, RunAsGroup: &gid},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "nr-box-root", Namespace: testNamespaceTeamA}}
	cl := fake.NewClientBuilder().WithScheme(s).Build()
	r := &DevBoxReconciler{
		Client: cl,
		Scheme: s,
		Config: Config{
			InitImage:          "ghcr.io/scclabs/devbox-init:test",
			EnableDocker:       true,
			EnableResourceView: true,
		},
	}
	pod, err := r.buildPod(context.Background(), box, pvc, ImageInfo{
		ImageRef: testUbuntuImage,
		Digest:   "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}, false)
	if err != nil {
		t.Fatalf("buildPod: %v", err)
	}
	if got := pod.Annotations[devpilotv1alpha1.AnnotationDockerSocketUID]; got != "1000" {
		t.Fatalf("AnnotationDockerSocketUID = %q, want 1000", got)
	}
	if got := pod.Annotations[devpilotv1alpha1.AnnotationDockerSocketGID]; got != "2000" {
		t.Fatalf("AnnotationDockerSocketGID = %q, want 2000", got)
	}
	if got := pod.Annotations[devpilotv1alpha1.AnnotationResViewScope]; got != "pod" {
		t.Fatalf("AnnotationResViewScope = %q, want pod", got)
	}
}

func TestConsumeRebaseClearsOverlayResetAnnotationOnLivePod(t *testing.T) {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = devpilotv1alpha1.AddToScheme(s)

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "rb-box", Namespace: testNamespaceTeamA, UID: "uid-rb"},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: "registry.example.com/team/app:v1"},
		Status: devpilotv1alpha1.DevBoxStatus{
			PendingRebaseImage: "registry.example.com/team/app:v2",
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rb-box",
			Namespace: testNamespaceTeamA,
			Annotations: map[string]string{
				devpilotv1alpha1.AnnotationOverlayMount: RootDiskMountPath,
				devpilotv1alpha1.AnnotationOverlayReset: annotationValueTrue,
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(box).WithObjects(box, pod).Build()
	r := &DevBoxReconciler{Client: cl, Scheme: s}
	info := ImageInfo{
		ImageRef: "registry.example.com/team/app:v2",
		Digest:   "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
	}
	if err := r.consumeRebase(context.Background(), box, pod, info); err != nil {
		t.Fatalf("consumeRebase: %v", err)
	}
	livePod := &corev1.Pod{}
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(pod), livePod); err != nil {
		t.Fatalf("get livePod: %v", err)
	}
	if _, stillSet := livePod.Annotations[devpilotv1alpha1.AnnotationOverlayReset]; stillSet {
		t.Fatalf("expected %s cleared from live Pod after rebase adoption, got %v",
			devpilotv1alpha1.AnnotationOverlayReset, livePod.Annotations)
	}
}

func TestReconstructCompactedCommitImages(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	tags := make([]string, 0, 28)
	for i := range 28 {
		tags = append(tags, fmt.Sprintf("release-2026-12-%02d", i+1))
	}
	got := reconstructCompactedCommitImages("cr.example.com/team-a/pytorch", tags, digest)
	if len(got) != 28 {
		t.Fatalf("len(images) = %d, want 28", len(got))
	}
	if !commitImagesMatchDestination(got, "cr.example.com/team-a/pytorch") {
		t.Fatalf("reconstructed images did not match destination: %v", got[0])
	}
	if wantFirst := "cr.example.com/team-a/pytorch:release-2026-12-01@" + digest; got[0] != wantFirst {
		t.Fatalf("got[0] = %q, want %q", got[0], wantFirst)
	}
}

type failingMirrorResolver struct {
	mirrorPrefix string
	digest       string
}

func (f failingMirrorResolver) Resolve(_ context.Context, image string) (ImageInfo, error) {
	if strings.HasPrefix(image, f.mirrorPrefix) {
		return ImageInfo{}, errors.New("mirror returned 502 Bad Gateway")
	}
	return ImageInfo{ImageRef: image, Digest: f.digest}, nil
}

func TestImagePrewarmRetainsUpstreamPullImageAfterMirrorFallback(t *testing.T) {
	const digest = "sha256:1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff"
	r := &ImagePrewarmReconciler{
		Config: Config{
			InitImage:       "ghcr.io/scclabs/devbox-init:test",
			RegistryMirrors: map[string]string{"index.docker.io": "cr.example.com/proxy/docker.io"},
		},
		Images: failingMirrorResolver{
			mirrorPrefix: "cr.example.com/proxy/docker.io/",
			digest:       digest,
		},
	}
	ipw := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{Name: "cuda-warm", Generation: 1},
		Spec:       devpilotv1alpha1.ImagePrewarmSpec{Image: "nvidia/cuda:12.8.0-base-ubuntu24.04"},
	}
	if err := r.ensureResolvedDigest(context.Background(), ipw, "devbox-system"); err != nil {
		t.Fatalf("ensureResolvedDigest: %v", err)
	}
	if got := r.effectivePrewarmPullImage(context.Background(), ipw, "devbox-system", nil); got != ipw.Spec.Image {
		t.Fatalf("effectivePrewarmPullImage = %q, want upstream %q after mirror fallback", got, ipw.Spec.Image)
	}
}
