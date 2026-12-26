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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/scclabs/devbox/internal/netutil"
)

const testV2PingPath = "/v2/"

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
	case r.Method == http.MethodGet && (path == testV2PingPath || path == "/v2"):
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
	if got, err := absolute(repo, false, "/v2/team-a/app/blobs/uploads/123"); err != nil || got != "https://registry.example.com/v2/team-a/app/blobs/uploads/123" {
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
		if got, err := absolute(repo, false, bad); err == nil {
			t.Errorf("expected location %q to be rejected, got %q", bad, got)
		}
	}
	// External HTTPS storage host (e.g. S3 presigned URL) is permitted, and treated as cross-origin.
	ext := "https://storage.googleapis.com/bucket/upload?sig=abc"
	if got, err := absolute(repo, false, ext); err != nil || got != ext {
		t.Fatalf("external https location = %q, err = %v", got, err)
	}
	if isSameOrigin(repo, safeTransportOptionsForRepo(repo, false), ext) {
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
		case r.Method == http.MethodGet && r.URL.Path == testV2PingPath:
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
		ChunkSize:         1024,
		Auth:              &authn.Basic{Username: "robot", Password: "secret-password"},
		extraAllowedHosts: []string{external.Listener.Addr().String()},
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
		if err := validateUploadTarget(remoteRepo, false, parsed); err == nil {
			t.Errorf("validateUploadTarget(%q) unexpectedly succeeded", rawURL)
		}
	}

	// Verify in-cluster *.local registry requires HTTPS unless plainHTTP/name.Insecure is explicitly requested.
	inClusterHTTPSRepo, err := name.NewRepository("zot.llmdev.svc.cluster.local:5000/team/app")
	if err != nil {
		t.Fatal(err)
	}
	selfHTTPURL, _ := url.Parse("http://zot.llmdev.svc.cluster.local:5000/v2/team/app/blobs/uploads/1")
	selfHTTPSURL, _ := url.Parse("https://zot.llmdev.svc.cluster.local:5000/v2/team/app/blobs/uploads/1")
	if err := validateUploadTarget(inClusterHTTPSRepo, false, selfHTTPURL); err == nil {
		t.Error("expected *.local registry without plainHTTP to reject http:// upload target")
	}
	if err := validateUploadTarget(inClusterHTTPSRepo, false, selfHTTPSURL); err != nil {
		t.Errorf("expected *.local registry without plainHTTP to allow https:// self target: %v", err)
	}
	if got, err := absolute(inClusterHTTPSRepo, false, "/v2/team/app/blobs/uploads/1"); err != nil || got != selfHTTPSURL.String() {
		t.Errorf("absolute(*.local, plainHTTP=false) = %q, err = %v; want %q", got, err, selfHTTPSURL.String())
	}

	// Verify in-cluster registry with plainHTTP=true is allowed for itself while cross-origin
	// cluster-internal, private RFC1918, loopback, and metadata targets remain blocked.
	inClusterRepo, err := name.NewRepository("zot.llmdev.svc.cluster.local:5000/team/app", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateUploadTarget(inClusterRepo, true, selfHTTPURL); err != nil {
		t.Errorf("in-cluster registry self URL unexpectedly rejected: %v", err)
	}
	if got, err := absolute(inClusterRepo, true, "/v2/team/app/blobs/uploads/1"); err != nil || got != selfHTTPURL.String() {
		t.Errorf("absolute(*.local, plainHTTP=true) = %q, err = %v; want %q", got, err, selfHTTPURL.String())
	}
	for _, cross := range []string{
		"http://other.llmdev.svc.cluster.local:5000/v2/blobs",
		"http://10.96.0.1:443/api",
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/admin",
		"http://[fd00:ec2::254]/latest/meta-data/",
	} {
		parsed, parseErr := url.Parse(cross)
		if parseErr != nil {
			t.Fatalf("parse %q: %v", cross, parseErr)
		}
		if err := validateUploadTarget(inClusterRepo, true, parsed); err == nil {
			t.Errorf("validateUploadTarget(%q) unexpectedly succeeded for in-cluster repo", cross)
		}
	}

	// Verify a loopback registry on 127.0.0.1:5000 cannot redirect to a different loopback port.
	loopbackRepo, err := name.NewRepository("127.0.0.1:5000/team/app", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	loopbackOpts := safeTransportOptionsForRepo(loopbackRepo, true)
	if loopbackOpts.AllowLoopback {
		t.Fatal("safeTransportOptionsForRepo must keep AllowLoopback=false and scope via AllowedHosts")
	}
	if err := validateUploadTarget(loopbackRepo, true, mustParseURL(t, "http://127.0.0.1:5000/v2/team/app/blobs/uploads/1")); err != nil {
		t.Errorf("same loopback host:port unexpectedly rejected: %v", err)
	}
	for _, otherLoopback := range []string{
		"http://127.0.0.1:8080/admin",
		"http://localhost:5000/v2/blobs",
		"http://[::1]:5000/v2/blobs",
	} {
		if err := validateUploadTarget(loopbackRepo, true, mustParseURL(t, otherLoopback)); err == nil {
			t.Errorf("loopback registry unexpectedly allowed cross-port/host target %q", otherLoopback)
		}
	}

	// Verify NewSafeTransport itself enforces IMDS/loopback blocks at dial time.
	tr := netutil.NewSafeTransport(safeTransportOptionsForRepo(remoteRepo, false))
	if _, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1:80"); err == nil {
		t.Error("expected safe transport to reject dialing 127.0.0.1 for non-loopback repo")
	}
	if _, err := tr.DialContext(context.Background(), "tcp", "[fd00:ec2::254]:80"); err == nil {
		t.Error("expected safe transport to reject dialing AWS IPv6 IMDS")
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func TestUploadCrossRepoBlobMount201(t *testing.T) {
	var postMount, postFrom string
	var patches, puts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testV2PingPath:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
			postMount = r.URL.Query().Get("mount")
			postFrom = r.URL.Query().Get("from")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPatch:
			patches++
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut:
			puts++
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	layer := layerOf(t, []byte("base-layer-bytes"))
	digest, _ := layer.Digest()
	u := uploaderFor(1024)
	if err := u.UploadBlobs(context.Background(), server.Listener.Addr().String()+"/dest/app", "base/img", []v1.Layer{layer}); err != nil {
		t.Fatalf("UploadBlobs: %v", err)
	}
	if postMount != digest.String() || postFrom != "base/img" {
		t.Fatalf("mount query = (%q, %q), want (%q, %q)", postMount, postFrom, digest.String(), "base/img")
	}
	if patches != 0 || puts != 0 {
		t.Fatalf("expected 0 PATCHes and 0 PUTs on 201 mount, got patches=%d puts=%d", patches, puts)
	}
}

func TestUploadCrossRepoBlobMount202ContinuesChunked(t *testing.T) {
	var posts int
	var stored []byte
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testV2PingPath:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			if stored != nil {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
			posts++
			w.Header().Set("Location", "/v2/dest/app/blobs/uploads/session-from-mount")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPatch:
			body, _ := io.ReadAll(r.Body)
			stored = append(stored, body...)
			w.Header().Set("Location", r.URL.Path)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut:
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	data := []byte("chunked-after-202-mount")
	layer := layerOf(t, data)
	u := uploaderFor(1024)
	if err := u.UploadBlobs(context.Background(), server.Listener.Addr().String()+"/dest/app", "base/img", []v1.Layer{layer}); err != nil {
		t.Fatalf("UploadBlobs: %v", err)
	}
	if posts != 1 {
		t.Fatalf("posts = %d, want 1 (reuse 202 Location without second POST)", posts)
	}
	if !bytes.Equal(stored, data) {
		t.Fatalf("stored = %q, want %q", stored, data)
	}
}

func TestUploadCrossRepoBlobMount400FallsBack(t *testing.T) {
	var plainPosts int
	var stored []byte
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testV2PingPath:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			if stored != nil {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
			if r.URL.Query().Get("mount") != "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			plainPosts++
			w.Header().Set("Location", "/v2/dest/app/blobs/uploads/plain-1")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPatch:
			body, _ := io.ReadAll(r.Body)
			stored = append(stored, body...)
			w.Header().Set("Location", r.URL.Path)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut:
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	data := []byte("fallback-after-400")
	layer := layerOf(t, data)
	u := uploaderFor(1024)
	if err := u.UploadBlobs(context.Background(), server.Listener.Addr().String()+"/dest/app", "base/img", []v1.Layer{layer}); err != nil {
		t.Fatalf("UploadBlobs: %v", err)
	}
	if plainPosts != 1 || !bytes.Equal(stored, data) {
		t.Fatalf("plainPosts=%d stored=%q", plainPosts, stored)
	}
}

func TestUploadBlobsReusesOneTransportAndUploadsInParallel(t *testing.T) {
	fake := newFakeRegistry()
	var v2Pings atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && (r.URL.Path == testV2PingPath || r.URL.Path == "/v2") {
			v2Pings.Add(1)
		}
		fake.ServeHTTP(w, r)
	}))
	defer server.Close()

	layers := make([]v1.Layer, 6)
	for i := range layers {
		layers[i] = layerOf(t, []byte(fmt.Sprintf("layer-%d-%s", i, strings.Repeat("p", 2048))))
	}
	u := uploaderFor(1024)
	u.Concurrency = 4
	if err := u.UploadBlobs(context.Background(), server.Listener.Addr().String()+"/repo", "", layers); err != nil {
		t.Fatalf("UploadBlobs: %v", err)
	}
	if pings := v2Pings.Load(); pings != 1 {
		t.Fatalf("expected 1 shared /v2/ auth ping across 6 layers, got %d", pings)
	}
	if len(fake.blobs) != len(layers) {
		t.Fatalf("stored blobs = %d, want %d", len(fake.blobs), len(layers))
	}
}

func TestUploadResumeHandlesEmptyRange00AndRotatedLocation(t *testing.T) {
	var mu sync.Mutex
	var patchCount int
	var sawRotatedPatch, sawRotatedPut bool
	var stored []byte

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testV2PingPath:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			if stored != nil {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodPost:
			w.Header().Set("Location", "/v2/repo/blobs/uploads/sess?_state=s1")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPatch:
			patchCount++
			if patchCount == 1 {
				// Fail the very first PATCH without storing any bytes.
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if r.URL.Query().Get("_state") == "rotated-s2" {
				sawRotatedPatch = true
			}
			if got := r.Header.Get("Content-Range"); got != "0-511" {
				t.Errorf("resumed first chunk Content-Range = %q, want 0-511 (must not advance Range 0-0 to 1)", got)
			}
			body, _ := io.ReadAll(r.Body)
			stored = append(stored, body...)
			w.Header().Set("Location", "/v2/repo/blobs/uploads/sess?_state=rotated-s3")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/uploads/"):
			// CNCF Distribution / Harbor reports 0-0 for an empty 0-byte upload session
			// and rotates the _state token in Location.
			w.Header().Set("Range", "0-0")
			w.Header().Set("Location", "/v2/repo/blobs/uploads/sess?_state=rotated-s2")
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut:
			if r.URL.Query().Get("_state") == "rotated-s3" {
				sawRotatedPut = true
			}
			got := sha256.Sum256(stored)
			if r.URL.Query().Get("digest") != "sha256:"+hex.EncodeToString(got[:]) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	data := bytes.Repeat([]byte("A"), 512)
	u := uploaderFor(512)
	if err := u.Upload(context.Background(), server.Listener.Addr().String()+"/repo", layerOf(t, data)); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if !sawRotatedPatch || !sawRotatedPut {
		t.Fatalf("rotated Location not propagated: patch=%v put=%v", sawRotatedPatch, sawRotatedPut)
	}
}

func TestUploadCapsSeekBackResumeRetries(t *testing.T) {
	var mu sync.Mutex
	var patches int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testV2PingPath:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost:
			w.Header().Set("Location", "/v2/repo/blobs/uploads/hostile")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPatch:
			patches++
			// Accept chunk 0, then always fail chunk 1 while GET claims offset 0,
			// forcing repeated seek-back to byte 0.
			if r.Header.Get("Content-Range") == "0-511" {
				w.Header().Set("Location", "/v2/repo/blobs/uploads/hostile")
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/uploads/"):
			w.Header().Set("Range", "0-0")
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// Use a seekable layer (stagedLayer over a temp file) so seek-back retries actually loop.
	upper := writeTree(t, map[string]string{"a.bin": strings.Repeat("x", 2048)})
	staged, err := stageLayer(Options{UpperDir: upper}, CompressionNone, t.TempDir())
	if err != nil {
		t.Fatalf("stageLayer: %v", err)
	}
	defer staged.Discard()

	u := uploaderFor(512)
	err = u.Upload(context.Background(), server.Listener.Addr().String()+"/repo", staged)
	if err == nil || !strings.Contains(err.Error(), "exceeded maximum resume retries") {
		t.Fatalf("expected max resume retries error, got %v", err)
	}
}

func TestUploadSanitizesPresignedURLCredentialsInErrors(t *testing.T) {
	const secretSig = "TOPSECRET_AMZ_SIGNATURE_VALUE"
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<Error><Code>SignatureDoesNotMatch</Code><AWSAccessKeyId>AKIASECRET</AWSAccessKeyId><SignatureProvided>" + secretSig + "</SignatureProvided></Error>"))
	}))
	defer external.Close()

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testV2PingPath:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost:
			w.Header().Set("Location", external.URL+"/bucket/obj?X-Amz-Signature="+secretSig+"&X-Amz-Credential=AKIASECRET")
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer registry.Close()

	u := uploaderFor(1024)
	u.extraAllowedHosts = []string{external.Listener.Addr().String()}
	err := u.Upload(context.Background(), registry.Listener.Addr().String()+"/repo", layerOf(t, []byte("secret-test")))
	if err == nil {
		t.Fatal("expected upload error on 403")
	}
	if strings.Contains(err.Error(), secretSig) || strings.Contains(err.Error(), "AKIASECRET") || strings.Contains(err.Error(), "X-Amz-") {
		t.Fatalf("presigned URL query credentials or S3 XML body leaked in error: %v", err)
	}
}

func TestUploadBlocksCrossPortLoopbackRedirectByDefault(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer other.Close()

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testV2PingPath:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost:
			w.Header().Set("Location", other.URL+"/upload/evil")
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer registry.Close()

	u := uploaderFor(1024)
	err := u.Upload(context.Background(), registry.Listener.Addr().String()+"/repo", layerOf(t, []byte("test")))
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected cross-port loopback Location to be rejected, got %v", err)
	}
}

func TestSanitizeHTTPErrorRedactsMalformedURLsAndTransportRawBody(t *testing.T) {
	const secret = "SUPER_SECRET_SIG_999"
	malformed := "https://user:pass@storage.example.com/upload\x7f?X-Amz-Signature=" + secret

	repo, err := name.NewRepository("registry.example.com/team/app")
	if err != nil {
		t.Fatal(err)
	}
	safeOpts := safeTransportOptionsForRepo(repo, false)
	u := &RegistryUploader{}

	// Verify all request/URL-parse error paths redact raw *url.Error credentials.
	if _, err := absoluteWithOpts(repo, safeOpts, malformed); err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "pass") {
		t.Fatalf("absoluteWithOpts leaked secret or succeeded: %v", err)
	}
	if _, err := u.patchChunk(context.Background(), http.DefaultClient, repo, safeOpts, malformed, []byte("x"), 0, 1); err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "pass") {
		t.Fatalf("patchChunk leaked secret or succeeded: %v", err)
	}
	if _, _, err := u.resumeAt(context.Background(), http.DefaultClient, repo, safeOpts, malformed); err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "pass") {
		t.Fatalf("resumeAt leaked secret or succeeded: %v", err)
	}
	if err := u.commitUpload(context.Background(), http.DefaultClient, malformed, v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("a", 64)}); err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "pass") {
		t.Fatalf("commitUpload leaked secret or succeeded: %v", err)
	}

	// Verify transport.Error with S3 XML rawBody and unparseable URL fallback to Opaque.
	resp := &http.Response{
		StatusCode: http.StatusForbidden,
		Request: &http.Request{
			Method: http.MethodPatch,
			URL: &url.URL{
				Scheme:   "http",
				Host:     "bad host:port",
				Path:     "/bucket/key",
				RawQuery: "X-Amz-Signature=" + secret,
			},
		},
		Body: io.NopCloser(strings.NewReader("<Error><Message>denied " + secret + "</Message></Error>")),
	}
	rawErr := transport.CheckError(resp, http.StatusAccepted)
	cleaned := sanitizeHTTPError(rawErr)
	if cleaned == nil {
		t.Fatal("expected non-nil sanitized error")
	}
	if strings.Contains(cleaned.Error(), secret) || strings.Contains(cleaned.Error(), "<Error>") {
		t.Fatalf("sanitizeHTTPError leaked secret or raw XML body: %v", cleaned)
	}
}

func TestUploadBlobsReturnsContextErrOnCancel(t *testing.T) {
	fake := newFakeRegistry()
	server := httptest.NewServer(fake)
	defer server.Close()

	layers := []v1.Layer{
		layerOf(t, []byte("layer-a")),
		layerOf(t, []byte("layer-b")),
		layerOf(t, []byte("layer-c")),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	u := uploaderFor(1024)
	u.Concurrency = 2
	err := u.UploadBlobs(ctx, server.Listener.Addr().String()+"/repo", "", layers)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("UploadBlobs(cancelled ctx) = %v, want context.Canceled", err)
	}
}

type shortReadLayer struct {
	v1.Layer
	claimedSize int64
	actual      []byte
}

func (l shortReadLayer) Size() (int64, error) { return l.claimedSize, nil }
func (l shortReadLayer) Compressed() (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(l.actual)), nil
}

func TestStreamLayerChunksRejectsShortRead(t *testing.T) {
	fake := newFakeRegistry()
	server := httptest.NewServer(fake)
	defer server.Close()

	base := layerOf(t, bytes.Repeat([]byte("a"), 1024))
	badLayer := shortReadLayer{
		Layer:       base,
		claimedSize: 1024,
		actual:      bytes.Repeat([]byte("a"), 100),
	}
	u := uploaderFor(512)
	u.ReadRetryBackoff = -1
	err := u.Upload(context.Background(), server.Listener.Addr().String()+"/repo", badLayer)
	if err == nil || !strings.Contains(err.Error(), "short read on layer: read 100 of 1024 bytes") {
		t.Fatalf("expected short read error, got %v", err)
	}
}

type flakyOpenLayer struct {
	v1.Layer
	data           []byte
	failOpenCount  int
	openErr        error
	dropAfterBytes int
	opens          atomic.Int32
}

func (l *flakyOpenLayer) Size() (int64, error) { return int64(len(l.data)), nil }
func (l *flakyOpenLayer) Compressed() (io.ReadCloser, error) {
	n := int(l.opens.Add(1))
	if n <= l.failOpenCount {
		return nil, l.openErr
	}
	// First successful open optionally drops mid-stream to exercise reopen+skip recovery.
	if l.dropAfterBytes > 0 && n == l.failOpenCount+1 {
		return &dropMidStreamReader{data: l.data, failAt: l.dropAfterBytes}, nil
	}
	// Wrap in struct{ io.Reader } so it is non-seekable and exercises pipelined streaming.
	type readerOnly struct{ io.Reader }
	return io.NopCloser(readerOnly{bytes.NewReader(l.data)}), nil
}

type dropMidStreamReader struct {
	data   []byte
	pos    int
	failAt int
}

func (r *dropMidStreamReader) Read(p []byte) (int, error) {
	if r.pos >= r.failAt {
		return 0, errors.New("http2: client connection lost")
	}
	remain := min(r.failAt-r.pos, len(p))
	n := copy(p[:remain], r.data[r.pos:r.pos+remain])
	r.pos += n
	if r.pos >= r.failAt {
		return n, errors.New("http2: client connection lost")
	}
	return n, nil
}

func (r *dropMidStreamReader) Close() error { return nil }

func TestUploadRetriesTransientOpenAndMidStreamReadWithPipelining(t *testing.T) {
	fake := newFakeRegistry()
	server := httptest.NewServer(fake)
	defer server.Close()

	payload := bytes.Repeat([]byte("0123456789abcdef"), 256) // 4 KiB
	base := layerOf(t, payload)
	flaky := &flakyOpenLayer{
		Layer:          base,
		data:           payload,
		failOpenCount:  2,
		openErr:        errors.New("http2: timeout awaiting response headers"),
		dropAfterBytes: 1500, // drops during chunk 2 of 4 (chunkSize=1024)
	}

	u := uploaderFor(1024)
	u.ReadRetryBackoff = -1
	if err := u.Upload(context.Background(), server.Listener.Addr().String()+"/repo", flaky); err != nil {
		t.Fatalf("Upload(flaky) failed: %v", err)
	}
	if got := flaky.opens.Load(); got != 4 {
		t.Fatalf("opens = %d, want 4 (2 open retries + 1 mid-stream drop + 1 recovery)", got)
	}
	digest, err := base.Digest()
	if err != nil {
		t.Fatal(err)
	}
	stored, ok := fake.blobs[digest.String()]
	if !ok || !bytes.Equal(stored, payload) {
		t.Fatalf("stored blob mismatch: ok=%v len=%d want=%d", ok, len(stored), len(payload))
	}
}

func TestUploadDoesNotRetryNonRetryableOpenError(t *testing.T) {
	fake := newFakeRegistry()
	server := httptest.NewServer(fake)
	defer server.Close()

	payload := []byte("hello-non-retryable")
	base := layerOf(t, payload)
	flaky := &flakyOpenLayer{
		Layer:         base,
		data:          payload,
		failOpenCount: 10,
		openErr:       &transport.Error{StatusCode: http.StatusUnauthorized},
	}

	u := uploaderFor(1024)
	u.ReadRetryBackoff = -1
	if err := u.Upload(context.Background(), server.Listener.Addr().String()+"/repo", flaky); err == nil {
		t.Fatal("expected error for 401 open failure, got nil")
	}
	if got := flaky.opens.Load(); got != 1 {
		t.Fatalf("opens = %d, want 1 (must not retry 401)", got)
	}
}

func TestRegistryUploaderPropagatesAllowedInternalHosts(t *testing.T) {
	repo, err := name.NewRepository("registry.example.com/team/app")
	if err != nil {
		t.Fatal(err)
	}
	u := &RegistryUploader{
		Transport:            http.DefaultTransport,
		AllowedInternalHosts: []string{"10.243.10.20:9000", "registry.example.com"},
	}
	allowHTTP := nameOptionsAllowHTTP(u.NameOptions)
	safeOpts := safeTransportOptionsForRepo(repo, allowHTTP, u.extraAllowedHosts...)
	safeOpts.AllowedInternalHosts = append([]string(nil), u.AllowedInternalHosts...)

	// Allowlisted internal object-store IP literal must pass upload Location validation.
	if _, err := absoluteWithOpts(repo, safeOpts, "https://10.243.10.20:9000/bucket/upload-1"); err != nil {
		t.Fatalf("expected allowlisted internal IP redirect to pass, got %v", err)
	}
	// Unlisted internal IP literal must still be blocked.
	if _, err := absoluteWithOpts(repo, safeOpts, "https://10.243.99.99:9000/bucket/upload-1"); err == nil {
		t.Fatal("expected unlisted internal IP redirect to be rejected")
	}
}

type boundaryEOFLayer struct {
	v1.Layer
	data     []byte
	opens    atomic.Int32
	eofOnTry int32
}

func (l *boundaryEOFLayer) Size() (int64, error) { return int64(len(l.data)), nil }
func (l *boundaryEOFLayer) Compressed() (io.ReadCloser, error) {
	n := l.opens.Add(1)
	if n <= l.eofOnTry {
		// Return exactly 0 bytes (io.EOF) on first attempt to simulate a clean
		// premature upstream close right at a chunk boundary.
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	return io.NopCloser(bytes.NewReader(l.data)), nil
}

func TestReadChunkWithRetryRetriesBoundaryEOF(t *testing.T) {
	fake := newFakeRegistry()
	server := httptest.NewServer(fake)
	defer server.Close()

	payload := bytes.Repeat([]byte("b"), 2048)
	base := layerOf(t, payload)
	layer := &boundaryEOFLayer{Layer: base, data: payload, eofOnTry: 1}

	u := uploaderFor(1024)
	u.ReadRetryBackoff = -1
	if err := u.Upload(context.Background(), server.Listener.Addr().String()+"/repo", layer); err != nil {
		t.Fatalf("Upload after boundary io.EOF failed: %v", err)
	}
	if got := layer.opens.Load(); got < 2 {
		t.Fatalf("expected reopen retry on premature io.EOF, opens=%d", got)
	}
}

func TestRegistryUploaderCapsOversizedMetadataResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case http.MethodPost:
			w.WriteHeader(http.StatusInternalServerError)
			// Write more than MaxRegistryMetadataBytes + 4096 so the capped body trips.
			chunk := bytes.Repeat([]byte("E"), 64*1024)
			for written := 0; written < int(MaxRegistryMetadataBytes)+64*1024; written += len(chunk) {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u := uploaderFor(1024)
	err := u.Upload(context.Background(), srv.Listener.Addr().String()+"/team/app", layerOf(t, []byte("payload")))
	if err == nil || !strings.Contains(err.Error(), "response body exceeds maximum allowed") {
		t.Fatalf("expected oversized registry metadata cap error, got %v", err)
	}
}
