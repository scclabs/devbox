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
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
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

	name, waiting, err := r.ensureClonePVC(context.Background(), commit, box, testNS, "snap-1", devpilotv1alpha1.CommitModeOnlineSnapshot)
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
