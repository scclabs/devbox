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

package commit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// fakeRegistry speaks just enough of the OCI distribution upload protocol to
// exercise the chunked uploader: sessions, ranged PATCHes, GET for the offset
// and the digest-checked PUT.
type fakeRegistry struct {
	mu sync.Mutex
	// repositories to uploaded blobs, keyed by digest.
	blobs map[string][]byte
	// sessions to the bytes received so far.
	sessions map[string][]byte
	nextID   int
	// patches counts PATCH requests, including the ones failed on purpose.
	patches int
	// failPATCH makes this PATCH (1-based) answer 500 after taking half its
	// body, which is what a cut connection looks like to the client.
	failPATCH int
	// ranges records the Content-Range header of every PATCH.
	ranges []string
	// maxChunk records the largest body any single PATCH carried.
	maxChunk int64
	// noRangeHeader hides the offset from GET, as a registry that cannot
	// resume would.
	noRangeHeader bool
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{blobs: map[string][]byte{}, sessions: map[string][]byte{}}
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && (path == "/v2/" || path == "/v2"):
		// The transport pings this before its first upload.
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodHead && strings.HasPrefix(path, "/v2/") && strings.Contains(path, "/blobs/"):
		digest := path[strings.LastIndex(path, "/")+1:]
		if _, ok := f.blobs[digest]; ok {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/blobs/uploads/"):
		f.nextID++
		id := strconv.Itoa(f.nextID)
		f.sessions[id] = nil
		w.Header().Set("Location", "/v2/repo/blobs/uploads/"+id)
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPatch && strings.Contains(path, "/blobs/uploads/"):
		f.patches++
		id := path[strings.LastIndex(path, "/")+1:]
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.ranges = append(f.ranges, r.Header.Get("Content-Range"))
		if int64(len(body)) > f.maxChunk {
			f.maxChunk = int64(len(body))
		}
		if f.failPATCH == f.patches {
			// Keep half of what arrived, then drop the connection's answer.
			f.sessions[id] = append(f.sessions[id], body[:len(body)/2]...)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.sessions[id] = append(f.sessions[id], body...)
		w.Header().Set("Location", "/v2/repo/blobs/uploads/"+id)
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodGet && strings.Contains(path, "/blobs/uploads/"):
		id := path[strings.LastIndex(path, "/")+1:]
		held := f.sessions[id]
		if !f.noRangeHeader && len(held) > 0 {
			w.Header().Set("Range", fmt.Sprintf("0-%d", len(held)-1))
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut && strings.Contains(path, "/blobs/uploads/"):
		id := path[strings.LastIndex(path, "/")+1:]
		want := r.URL.Query().Get("digest")
		got := sha256.Sum256(f.sessions[id])
		if want != "sha256:"+hex.EncodeToString(got[:]) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.blobs[want] = f.sessions[id]
		delete(f.sessions, id)
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// layerOf serves arbitrary bytes as a compressed layer.
func layerOf(t *testing.T, data []byte) v1.Layer {
	t.Helper()
	return static.NewLayer(data, types.OCILayer)
}

// uploaderFor builds a chunked uploader with the given chunk size.
func uploaderFor(chunk int64) *RegistryUploader {
	return &RegistryUploader{
		ChunkSize:   chunk,
		NameOptions: []name.Option{name.Insecure},
	}
}

func TestUploadSplitsTheLayerIntoBoundedRequests(t *testing.T) {
	fake := newFakeRegistry()
	server := httptest.NewServer(fake)
	defer server.Close()

	data := []byte(strings.Repeat("devpilot", 1000))
	layer := layerOf(t, data)
	uploader := uploaderFor(1024)

	if err := uploader.Upload(context.Background(), server.Listener.Addr().String()+"/repo", layer); err != nil {
		t.Fatalf("upload: %v", err)
	}
	digest, _ := layer.Digest()
	stored, ok := fake.blobs[digest.String()]
	if !ok {
		t.Fatalf("blob %s not stored; stored: %v", digest, len(fake.blobs))
	}
	if string(stored) != string(data) {
		t.Fatalf("stored %d bytes, want %d", len(stored), len(data))
	}
	if fake.maxChunk > 1024 {
		t.Fatalf("a PATCH carried %d bytes, want at most 1024", fake.maxChunk)
	}
	if want := (len(data) + 1023) / 1024; fake.patches != want {
		t.Fatalf("patches = %d, want %d", fake.patches, want)
	}
	if fake.ranges[0] != "0-1023" {
		t.Fatalf("first range = %q", fake.ranges[0])
	}
	if last := fake.ranges[len(fake.ranges)-1]; !strings.HasSuffix(last, fmt.Sprintf("-%d", len(data)-1)) {
		t.Fatalf("last range = %q, want it to end at %d", last, len(data)-1)
	}
}

func TestUploadResumesFromTheCheckpointAfterAFailedChunk(t *testing.T) {
	fake := newFakeRegistry()
	fake.failPATCH = 2
	server := httptest.NewServer(fake)
	defer server.Close()

	data := []byte(strings.Repeat("x", 4096))
	layer := layerOf(t, data)
	uploader := uploaderFor(1024)

	if err := uploader.Upload(context.Background(), server.Listener.Addr().String()+"/repo", layer); err != nil {
		t.Fatalf("upload: %v", err)
	}
	digest, _ := layer.Digest()
	stored := fake.blobs[digest.String()]
	if string(stored) != string(data) {
		t.Fatalf("resumed upload stored %d bytes, want %d", len(stored), len(data))
	}
	// The second chunk (1024-2047) kept its first 512 bytes, so the retry must
	// resume at 1536 rather than resending from the start of the layer.
	if got, want := fake.ranges[2], "1536-2047"; got != want {
		t.Fatalf("retry range = %q, want %q", got, want)
	}
}

func TestUploadResumesFinalShortChunkWithoutStaleTailBytes(t *testing.T) {
	fake := newFakeRegistry()
	fake.failPATCH = 2
	server := httptest.NewServer(fake)
	defer server.Close()

	// 1500 bytes with 1024-byte chunks: final chunk has n=476 (< 1024).
	data := []byte(strings.Repeat("a", 1024) + strings.Repeat("b", 476))
	layer := layerOf(t, data)
	uploader := uploaderFor(1024)

	if err := uploader.Upload(context.Background(), server.Listener.Addr().String()+"/repo", layer); err != nil {
		t.Fatalf("upload: %v", err)
	}
	digest, _ := layer.Digest()
	stored := fake.blobs[digest.String()]
	if string(stored) != string(data) {
		t.Fatalf("resumed short final chunk stored %d bytes, want %d", len(stored), len(data))
	}
}

func TestUploadSkipsABlobTheRegistryAlreadyHas(t *testing.T) {
	fake := newFakeRegistry()
	server := httptest.NewServer(fake)
	defer server.Close()

	data := []byte("already there")
	layer := layerOf(t, data)
	digest, _ := layer.Digest()
	fake.blobs[digest.String()] = data

	uploader := uploaderFor(1024)
	if err := uploader.Upload(context.Background(), server.Listener.Addr().String()+"/repo", layer); err != nil {
		t.Fatalf("upload: %v", err)
	}
	if fake.patches != 0 {
		t.Fatalf("patches = %d, want 0 for an existing blob", fake.patches)
	}
}

func TestUploadFailsWhenTheRegistryCannotReportTheOffset(t *testing.T) {
	fake := newFakeRegistry()
	fake.failPATCH = 2
	fake.noRangeHeader = true
	server := httptest.NewServer(fake)
	defer server.Close()

	layer := layerOf(t, []byte(strings.Repeat("y", 4096)))
	uploader := uploaderFor(1024)
	err := uploader.Upload(context.Background(), server.Listener.Addr().String()+"/repo", layer)
	if err == nil {
		t.Fatal("upload succeeded even though the offset was unknown")
	}
	if !strings.Contains(err.Error(), "could not be recovered") {
		t.Fatalf("error = %v", err)
	}
}

func TestUploadZeroChunkSendsOneRequest(t *testing.T) {
	fake := newFakeRegistry()
	server := httptest.NewServer(fake)
	defer server.Close()

	data := []byte(strings.Repeat("z", 5000))
	layer := layerOf(t, data)
	uploader := uploaderFor(0)
	if err := uploader.Upload(context.Background(), server.Listener.Addr().String()+"/repo", layer); err != nil {
		t.Fatalf("upload: %v", err)
	}
	if fake.patches != 1 || fake.maxChunk != int64(len(data)) {
		t.Fatalf("patches = %d, max chunk = %d; want 1 and %d", fake.patches, fake.maxChunk, len(data))
	}
}

func TestAbsoluteRejectsDowngradeAndInternalTargets(t *testing.T) {
	repo, err := name.NewRepository("registry.example.com/team-a/app")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := absolute(repo, "/v2/team-a/app/blobs/uploads/123"); err != nil || got != "https://registry.example.com/v2/team-a/app/blobs/uploads/123" {
		t.Fatalf("relative location = %q, err = %v", got, err)
	}
	for _, bad := range []string{
		"http://registry.example.com/v2/team-a/app/blobs/uploads/123",
		"https://169.254.169.254/latest/meta-data/",
		"https://127.0.0.1:8443/secret",
		"https://kubernetes.default.svc.cluster.local/api",
		"https://metadata.google.internal/computeMetadata/v1/",
		"file:///etc/passwd",
	} {
		if got, err := absolute(repo, bad); err == nil {
			t.Errorf("expected location %q to be rejected, got %q", bad, got)
		}
	}
	// External HTTPS storage host (e.g. S3 presigned URL) is permitted, and treated as cross-origin.
	ext := "https://storage.googleapis.com/bucket/upload?sig=abc"
	if got, err := absolute(repo, ext); err != nil || got != ext {
		t.Fatalf("external https location = %q, err = %v", got, err)
	}
	if isSameOrigin(repo, ext) {
		t.Fatal("external storage host must not be classified as same-origin")
	}
}

func TestUploadStripsAuthHeaderOnCrossOriginLocation(t *testing.T) {
	var externalAuth string
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "" {
			externalAuth = auth
		}
		switch r.Method {
		case http.MethodPatch:
			w.Header().Set("Location", "http://"+r.Host+"/upload/ext-1")
			w.WriteHeader(http.StatusAccepted)
		case http.MethodPut:
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer external.Close()

	blobUploaded := false
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			if blobUploaded {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodPost:
			blobUploaded = true
			w.Header().Set("Location", external.URL+"/upload/ext-1")
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer registry.Close()

	uploader := &RegistryUploader{
		ChunkSize: 1024,
		Auth:      &authn.Basic{Username: "robot", Password: "secret-password"},
	}
	layer := layerOf(t, []byte("hello cross-origin"))
	if err := uploader.Upload(context.Background(), registry.Listener.Addr().String()+"/team/app", layer); err != nil {
		t.Fatalf("upload: %v", err)
	}
	if externalAuth != "" {
		t.Fatalf("Authorization header leaked to cross-origin upload host: %q", externalAuth)
	}
}

func TestUploadSSRFBlocked(t *testing.T) {
	remoteRepo, err := name.NewRepository("registry.example.com/team/app")
	if err != nil {
		t.Fatal(err)
	}
	for _, rawURL := range []string{
		"https://169.254.169.254/latest/meta-data/",
		"https://[fd00:ec2::254]/latest/meta-data/",
		"https://100.100.100.200/latest/meta-data/",
		"https://metadata/computeMetadata/v1/",
		"https://metadata.google.internal/computeMetadata/v1/",
		"https://kubernetes.default/api",
		"https://127.0.0.1:5000/v2/blobs",
		"https://localhost:5000/v2/blobs",
		"http://cdn.example.com/upload",
	} {
		parsed, parseErr := url.Parse(rawURL)
		if parseErr != nil {
			t.Fatalf("parse %q: %v", rawURL, parseErr)
		}
		if err := validateUploadTarget(remoteRepo, parsed); err == nil {
			t.Errorf("validateUploadTarget(%q) unexpectedly succeeded", rawURL)
		}
	}

	// Verify resolved-IP dialer rejects loopback/IMDS IPs when allowLoopback=false.
	if err := validateUploadIP(net.ParseIP("127.0.0.1"), nil, false); err == nil {
		t.Error("expected validateUploadIP(127.0.0.1, allowLoopback=false) to fail")
	}
	if err := validateUploadIP(net.ParseIP("fd00:ec2::254"), nil, true); err == nil {
		t.Error("expected validateUploadIP(fd00:ec2::254) to fail even when allowLoopback=true")
	}
	if err := validateUploadIP(net.ParseIP("10.96.0.1"), net.ParseIP("10.96.0.1"), true); err == nil {
		t.Error("expected validateUploadIP to reject Kubernetes API IP")
	}
}
