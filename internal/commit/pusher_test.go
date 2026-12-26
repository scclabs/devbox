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
	"archive/tar"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

const (
	testCommitTime = "2026-11-12T08:00:00Z"
	testBaseRef    = "example.com/base:1"
	testRepository = "example.com/app"
	testUpperDir   = "/workspace"
	testModelPath  = "opt/app/model.py"
	testAuthor     = "alice"
	testEntrypoint = "/entry"
	testModelBody  = "print(1)\n"
	testLinuxOS    = "linux"
)

// testRegistry serves the in-memory registry over plain HTTP, which
// go-containerregistry addresses as http:// for a loopback host.
func testRegistry(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

// seedBase pushes a one-layer base image that the push tests append to.
func seedBase(t *testing.T, host string) string {
	t.Helper()
	layer, err := random.Layer(1024, types.DockerLayer)
	if err != nil {
		t.Fatalf("create base layer: %v", err)
	}
	image, err := mutate.Append(empty.Image, mutate.Addendum{
		Layer:   layer,
		History: v1.History{CreatedBy: "seed"},
	})
	if err != nil {
		t.Fatalf("append base layer: %v", err)
	}
	config, err := image.ConfigFile()
	if err != nil {
		t.Fatalf("read base config: %v", err)
	}
	config.Architecture = Platform.Architecture
	config.OS = Platform.OS
	config.Created = v1.Time{Time: time.Unix(0, 0)}
	config.Config.Env = []string{"PATH=/usr/local/bin:/usr/bin", "BASE=1"}
	config.Config.Cmd = []string{"/bin/bash"}
	config.Config.WorkingDir = testUpperDir
	image, err = mutate.ConfigFile(image, config)
	if err != nil {
		t.Fatalf("write base config: %v", err)
	}
	image = mutate.MediaType(image, types.OCIManifestSchema1)

	ref := host + "/base/devbox:1"
	tagged, err := name.ParseReference(ref)
	if err != nil {
		t.Fatalf("parse seed reference: %v", err)
	}
	if err := remote.Write(tagged, image); err != nil {
		t.Fatalf("push base image: %v", err)
	}
	return ref
}

// pushIncrement runs the full commit against a seeded registry and returns the
// result together with the image as the registry stored it.
func pushIncrement(t *testing.T) (*PushResult, v1.Image, time.Time) {
	t.Helper()
	host := testRegistry(t)
	base := seedBase(t, host)

	created, err := time.Parse(time.RFC3339, testCommitTime)
	if err != nil {
		t.Fatalf("parse time: %v", err)
	}
	result, err := Push(context.Background(), PushRequest{
		BaseReference: base,
		Repository:    host + "/library/devbox",
		Tags:          []string{"v1", "v2"},
		UpperDir: writeTree(t, map[string]string{
			testModelPath:       testModelBody,
			"root/.cache/pip/x": "cache\n",
		}),
		ExcludePaths:      []string{"root/.cache/**"},
		CleanPackageCache: true,
		Compression:       CompressionZstd,
		Created:           created,
		Changes: Changes{
			Author:     testAuthor,
			Comment:    "install einops",
			Env:        []EnvVar{{Name: "BASE", Value: "2"}, {Name: "NEW", Value: "x"}},
			WorkingDir: "/opt/app",
			Cmd:        []string{testEntrypoint, "--flag"},
		},
	})
	if err != nil {
		t.Fatalf("Push: %v", err)
	}

	ref, err := name.ParseReference(host + "/library/devbox:v1")
	if err != nil {
		t.Fatalf("parse result reference: %v", err)
	}
	pushed, err := remote.Image(ref)
	if err != nil {
		t.Fatalf("read pushed image: %v", err)
	}
	return result, pushed, created
}

func TestPushAppendsAnIncrementLayer(t *testing.T) {
	result, pushed, created := pushIncrement(t)

	assertPushShape(t, result, pushed)
	assertPushConfig(t, pushed.ConfigFile, result, created)

	members := layerMembers(t, pushed)
	if _, ok := members[testModelPath]; !ok {
		t.Errorf("increment layer = %v, want model.py", members)
	}
	for member := range members {
		if strings.HasPrefix(member, "root/.cache/") {
			t.Errorf("%s should have been excluded", member)
		}
	}
}

func assertPushShape(t *testing.T, result *PushResult, pushed v1.Image) {
	t.Helper()
	if len(result.Images) != 2 {
		t.Fatalf("pushed images = %v, want two", result.Images)
	}
	for _, image := range result.Images {
		if !strings.Contains(image, "@sha256:") || !strings.Contains(image, ":v") {
			t.Errorf("image reference %q should carry a tag and a digest", image)
		}
	}
	if result.Stats.Files != 1 {
		t.Errorf("stats = %+v, want only model.py packaged", result.Stats)
	}
	if result.LayerSize == 0 {
		t.Error("staged layer size is zero")
	}
	if media, err := pushed.MediaType(); err != nil || media != types.OCIManifestSchema1 {
		t.Errorf("manifest media type = %v (%v), want the OCI type of the base", media, err)
	}

	manifest, err := pushed.Manifest()
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if len(manifest.Layers) != 2 {
		t.Fatalf("layer count = %d, want base plus increment", len(manifest.Layers))
	}
	if got := manifest.Layers[1].MediaType; got != types.OCILayerZStd {
		t.Errorf("increment media type = %v, want OCILayerZStd", got)
	}
}

func assertPushConfig(t *testing.T, read func() (*v1.ConfigFile, error), result *PushResult, created time.Time) {
	t.Helper()
	config, err := read()
	if err != nil {
		t.Fatalf("read pushed config: %v", err)
	}
	if len(config.RootFS.DiffIDs) != 2 {
		t.Fatalf("diff ids = %v, want base plus increment", config.RootFS.DiffIDs)
	}
	if config.RootFS.DiffIDs[1] != result.DiffID {
		t.Errorf("diff id %s not recorded as the final layer %s", result.DiffID, config.RootFS.DiffIDs[1])
	}
	if got := config.Config.Env; !contains(got, "BASE=2") || !contains(got, "NEW=x") || !contains(got, "PATH=/usr/local/bin:/usr/bin") {
		t.Errorf("env = %v, want the override, the addition and the inherited entry", got)
	}
	if countPrefix(config.Config.Env, "BASE=") != 1 {
		t.Errorf("env = %v, want BASE to be replaced rather than duplicated", config.Config.Env)
	}
	if config.Config.WorkingDir != "/opt/app" {
		t.Errorf("working dir = %q, want /opt/app", config.Config.WorkingDir)
	}
	if len(config.Config.Cmd) != 2 || config.Config.Cmd[0] != testEntrypoint {
		t.Errorf("cmd = %v, want [/entry --flag]", config.Config.Cmd)
	}
	if config.Author != testAuthor {
		t.Errorf("author = %q, want alice", config.Author)
	}
	if !config.Created.Equal(created) {
		t.Errorf("created = %v, want %v so the manifest is reproducible", config.Created.Time, created)
	}

	history := config.History[len(config.History)-1]
	if history.CreatedBy != "devbox-commit" || history.Comment != "install einops" || history.Author != testAuthor {
		t.Errorf("last history = %+v", history)
	}
	if len(config.History) != len(config.RootFS.DiffIDs) {
		t.Errorf("history has %d entries but %d diff ids", len(config.History), len(config.RootFS.DiffIDs))
	}
}

func TestPushRejectsZstdForADockerBase(t *testing.T) {
	host := testRegistry(t)
	base := seedBase(t, host)

	baseRef, err := name.ParseReference(base)
	if err != nil {
		t.Fatalf("parse base: %v", err)
	}
	image, err := remote.Image(baseRef)
	if err != nil {
		t.Fatalf("read base: %v", err)
	}
	docker := mutate.MediaType(image, types.DockerManifestSchema2)
	if err := remote.Write(baseRef, docker); err != nil {
		t.Fatalf("rewrite base as docker: %v", err)
	}

	for _, compression := range []string{CompressionZstd, CompressionZstdChunked} {
		_, err = Push(context.Background(), PushRequest{
			BaseReference: base,
			Repository:    host + "/library/devbox",
			Tags:          []string{"v1"},
			UpperDir:      writeTree(t, map[string]string{testModelPath: testModelBody}),
			Compression:   compression,
		})
		if err == nil || !strings.Contains(err.Error(), "gzip") {
			t.Fatalf("compression %s: err = %v, want a docker manifest refusing it", compression, err)
		}
	}
}

func TestPushZstdChunkedAttachesManifestAnnotations(t *testing.T) {
	host := testRegistry(t)
	base := seedBase(t, host)

	result, err := Push(context.Background(), PushRequest{
		BaseReference: base,
		Repository:    host + "/library/devbox-chunked",
		Tags:          []string{"v1"},
		UpperDir: writeTree(t, map[string]string{
			testModelPath: testModelBody,
			testSSHDPath:  "sshd\n",
		}),
		Compression: CompressionZstdChunked,
	})
	if err != nil {
		t.Fatalf("Push(zstd:chunked): %v", err)
	}
	if len(result.Images) != 1 {
		t.Fatalf("images = %v, want 1", result.Images)
	}

	ref, err := name.ParseReference(host + "/library/devbox-chunked:v1")
	if err != nil {
		t.Fatalf("parse ref: %v", err)
	}
	pushed, err := remote.Image(ref)
	if err != nil {
		t.Fatalf("read pushed image: %v", err)
	}
	manifest, err := pushed.Manifest()
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	layerDesc := manifest.Layers[len(manifest.Layers)-1]
	if layerDesc.MediaType != types.OCILayerZStd {
		t.Errorf("MediaType = %v, want OCILayerZStd", layerDesc.MediaType)
	}
	if layerDesc.Annotations["containerd.io/snapshot/stargz/toc.digest"] == "" {
		t.Errorf("missing stargz toc.digest annotation in %v", layerDesc.Annotations)
	}
	if layerDesc.Annotations["io.containers.zstd-chunked.manifest-checksum"] == "" {
		t.Errorf("missing zstd-chunked manifest-checksum annotation in %v", layerDesc.Annotations)
	}
	members := layerMembers(t, pushed)
	if _, ok := members[testModelPath]; !ok {
		t.Errorf("members = %v, want %s", members, testModelPath)
	}
}

func TestPushUsesTheDockerLayerTypeForADockerBase(t *testing.T) {
	host := testRegistry(t)
	base := seedBase(t, host)

	baseRef, err := name.ParseReference(base)
	if err != nil {
		t.Fatalf("parse base: %v", err)
	}
	image, err := remote.Image(baseRef)
	if err != nil {
		t.Fatalf("read base: %v", err)
	}
	if err := remote.Write(baseRef, mutate.MediaType(image, types.DockerManifestSchema2)); err != nil {
		t.Fatalf("rewrite base as docker: %v", err)
	}

	if _, err := Push(context.Background(), PushRequest{
		BaseReference: base,
		Repository:    host + "/library/devbox",
		Tags:          []string{"v1"},
		UpperDir:      writeTree(t, map[string]string{testModelPath: testModelBody}),
		Compression:   CompressionGzip,
	}); err != nil {
		t.Fatalf("Push: %v", err)
	}

	ref, err := name.ParseReference(host + "/library/devbox:v1")
	if err != nil {
		t.Fatalf("parse result: %v", err)
	}
	pushed, err := remote.Image(ref)
	if err != nil {
		t.Fatalf("read pushed image: %v", err)
	}
	manifest, err := pushed.Manifest()
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if got := manifest.Layers[len(manifest.Layers)-1].MediaType; got != types.DockerLayer {
		t.Errorf("increment media type = %v, want DockerLayer", got)
	}
	if media, err := pushed.MediaType(); err != nil || media != types.DockerManifestSchema2 {
		t.Errorf("manifest media type = %v (%v), want the docker type of the base", media, err)
	}
}

func TestPushAutoCompressionSelectsGzipForDockerAndZstdForOCI(t *testing.T) {
	host := testRegistry(t)
	ociBase := seedBase(t, host)

	// 1. OCI base with CompressionAuto -> zstd OCI layer.
	if _, err := Push(context.Background(), PushRequest{
		BaseReference: ociBase,
		Repository:    host + "/library/devbox-auto-oci",
		Tags:          []string{"v1"},
		UpperDir:      writeTree(t, map[string]string{testModelPath: testModelBody}),
		Compression:   CompressionAuto,
	}); err != nil {
		t.Fatalf("Push(auto, OCI): %v", err)
	}
	ociRef, err := name.ParseReference(host + "/library/devbox-auto-oci:v1")
	if err != nil {
		t.Fatalf("parse oci result: %v", err)
	}
	ociImg, err := remote.Image(ociRef)
	if err != nil {
		t.Fatalf("read oci result: %v", err)
	}
	ociManifest, err := ociImg.Manifest()
	if err != nil {
		t.Fatalf("read oci manifest: %v", err)
	}
	if got := ociManifest.Layers[len(ociManifest.Layers)-1].MediaType; got != types.OCILayerZStd {
		t.Errorf("OCI auto compression media type = %v, want OCILayerZStd", got)
	}

	// 2. Docker Schema 2 base with CompressionAuto (and empty default) -> Docker gzip layer.
	dockerBaseRef, err := name.ParseReference(host + "/library/docker-base:v1")
	if err != nil {
		t.Fatalf("parse docker base: %v", err)
	}
	baseRef, err := name.ParseReference(ociBase)
	if err != nil {
		t.Fatalf("parse oci base: %v", err)
	}
	baseImg, err := remote.Image(baseRef)
	if err != nil {
		t.Fatalf("read base: %v", err)
	}
	if err := remote.Write(dockerBaseRef, mutate.MediaType(baseImg, types.DockerManifestSchema2)); err != nil {
		t.Fatalf("write docker base: %v", err)
	}

	for _, comp := range []string{CompressionAuto, ""} {
		tag := "auto"
		if comp == "" {
			tag = "empty"
		}
		if _, err := Push(context.Background(), PushRequest{
			BaseReference: dockerBaseRef.Name(),
			Repository:    host + "/library/devbox-auto-docker",
			Tags:          []string{tag},
			UpperDir:      writeTree(t, map[string]string{testModelPath: testModelBody}),
			Compression:   comp,
		}); err != nil {
			t.Fatalf("Push(%q, Docker): %v", comp, err)
		}
		ref, err := name.ParseReference(host + "/library/devbox-auto-docker:" + tag)
		if err != nil {
			t.Fatalf("parse result: %v", err)
		}
		pushed, err := remote.Image(ref)
		if err != nil {
			t.Fatalf("read result: %v", err)
		}
		manifest, err := pushed.Manifest()
		if err != nil {
			t.Fatalf("read manifest: %v", err)
		}
		if got := manifest.Layers[len(manifest.Layers)-1].MediaType; got != types.DockerLayer {
			t.Errorf("Docker %q compression media type = %v, want DockerLayer", comp, got)
		}
	}
}

func TestPushRejectsInvalidRequests(t *testing.T) {
	cases := map[string]PushRequest{
		"no base":       {Repository: testRepository, Tags: []string{"v1"}, UpperDir: t.TempDir()},
		"no repository": {BaseReference: testBaseRef, Tags: []string{"v1"}, UpperDir: t.TempDir()},
		"no tags":       {BaseReference: testBaseRef, Repository: testRepository, UpperDir: t.TempDir()},
		"missing upper": {BaseReference: testBaseRef, Repository: testRepository, Tags: []string{"v1"}},
	}
	for label, req := range cases {
		t.Run(label, func(t *testing.T) {
			if _, err := Push(context.Background(), req); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestApplyChangesKeepsUnsetFields(t *testing.T) {
	base := &v1.ConfigFile{
		Config: v1.Config{
			Env:        []string{"A=1", "B=2"},
			WorkingDir: testUpperDir,
			Cmd:        []string{"/bin/bash"},
			Entrypoint: []string{testEntrypoint},
		},
		RootFS: v1.RootFS{Type: "layers", DiffIDs: []v1.Hash{{Algorithm: "sha256", Hex: "00"}}},
	}

	config := applyChanges(base, Changes{Env: []EnvVar{{Name: "A", Value: "9"}}}, time.Unix(0, 0))
	if config.Config.WorkingDir != testUpperDir || len(config.Config.Cmd) != 1 || len(config.Config.Entrypoint) != 1 {
		t.Errorf("unset changes overwrote config: %+v", config.Config)
	}
	if got := config.Config.Env; !contains(got, "A=9") || !contains(got, "B=2") {
		t.Errorf("env = %v", got)
	}
	// mutate.Append records the increment's diffID, so applyChanges must not.
	if len(config.RootFS.DiffIDs) != 1 {
		t.Errorf("diff ids = %v, want the base entry untouched", config.RootFS.DiffIDs)
	}
	if len(base.RootFS.DiffIDs) != 1 {
		t.Error("applyChanges mutated the base config instead of a copy")
	}
}

// layerMembers decodes the final layer of an image into its entry names.
func layerMembers(t *testing.T, image v1.Image) map[string]struct{} {
	t.Helper()
	layers, err := image.Layers()
	if err != nil {
		t.Fatalf("read layers: %v", err)
	}
	reader, err := layers[len(layers)-1].Uncompressed()
	if err != nil {
		t.Fatalf("open final layer: %v", err)
	}
	defer func() { _ = reader.Close() }()

	out := make(map[string]struct{})
	tr := tar.NewReader(reader)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("read layer: %v", err)
		}
		out[hdr.Name] = struct{}{}
	}
}

func contains(values []string, want string) bool {
	return slices.Contains(values, want)
}

func countPrefix(values []string, prefix string) int {
	n := 0
	for _, value := range values {
		if strings.HasPrefix(value, prefix) {
			n++
		}
	}
	return n
}

func TestPushExtraTagsOnlyPutManifestsWithoutExtraBlobChecks(t *testing.T) {
	inner := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	var destBlobHeads atomic.Int32
	var destManifestPuts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v2/library/multi/") {
			if r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/blobs/") {
				destBlobHeads.Add(1)
			}
			if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") {
				destManifestPuts.Add(1)
			}
		}
		inner.ServeHTTP(w, r)
	}))
	defer server.Close()

	host := strings.TrimPrefix(server.URL, "http://")
	base := seedBase(t, host)

	tags := []string{"v1", "v2", "v3", "latest"}
	res, err := Push(context.Background(), PushRequest{
		BaseReference: base,
		Repository:    host + "/library/multi",
		Tags:          tags,
		UpperDir:      writeTree(t, map[string]string{testModelPath: testModelBody}),
		Compression:   CompressionZstd,
	})
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	if len(res.Images) != len(tags) {
		t.Fatalf("pushed images = %d, want %d", len(res.Images), len(tags))
	}
	if puts := destManifestPuts.Load(); puts != int32(len(tags)) {
		t.Errorf("manifest PUT count = %d, want %d", puts, len(tags))
	}
	// First Push HEADs base layer + increment layer + config (3 blobs);
	// extra tags via pusher.Put must NOT re-HEAD blobs per tag (which would be 12).
	if heads := destBlobHeads.Load(); heads > 4 {
		t.Errorf("destination blob HEAD count = %d, want <= 4 (extra tags should PUT manifest directly)", heads)
	}
	for _, tag := range tags {
		ref, err := name.ParseReference(host + "/library/multi:" + tag)
		if err != nil {
			t.Fatalf("parse %s: %v", tag, err)
		}
		img, err := remote.Image(ref)
		if err != nil {
			t.Fatalf("read %s: %v", tag, err)
		}
		digest, err := img.Digest()
		if err != nil || digest != res.ManifestDigest {
			t.Errorf("tag %s digest = %s (%v), want %s", tag, digest, err, res.ManifestDigest)
		}
	}
}

func TestPushIsolatesBaseOptionsFromDestinationCredentials(t *testing.T) {
	baseInner := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	var baseSawAuth atomic.Bool
	baseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			baseSawAuth.Store(true)
		}
		baseInner.ServeHTTP(w, r)
	}))
	defer baseServer.Close()
	baseHost := strings.TrimPrefix(baseServer.URL, "http://")
	baseRef := seedBase(t, baseHost)

	destInner := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	var destSawAuth atomic.Bool
	destServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="dest"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		destSawAuth.Store(true)
		destInner.ServeHTTP(w, r)
	}))
	defer destServer.Close()
	destHost := strings.TrimPrefix(destServer.URL, "http://")

	destAuth := &authn.Basic{Username: "dest-user", Password: "dest-secret-password"}
	_, err := Push(context.Background(), PushRequest{
		BaseReference: baseRef,
		Repository:    destHost + "/team/app",
		Tags:          []string{"v1"},
		UpperDir:      writeTree(t, map[string]string{testModelPath: testModelBody}),
		Compression:   CompressionZstd,
		Options:       []remote.Option{remote.WithAuth(destAuth)},
		BaseOptions:   []remote.Option{remote.WithAuth(authn.Anonymous)},
		Uploader: &RegistryUploader{
			ChunkSize: 1024,
			Auth:      destAuth,
		},
	})
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	if baseSawAuth.Load() {
		t.Fatal("destination credentials leaked to base image registry")
	}
	if !destSawAuth.Load() {
		t.Fatal("expected destination registry to receive destination credentials")
	}
}

func TestPushHonorsPerRequestPlatformOverride(t *testing.T) {
	host := testRegistry(t)

	makeArchImage := func(arch string) v1.Image {
		layer, err := random.Layer(512, types.OCILayer)
		if err != nil {
			t.Fatalf("random layer: %v", err)
		}
		img, err := mutate.Append(empty.Image, mutate.Addendum{Layer: layer})
		if err != nil {
			t.Fatalf("append layer: %v", err)
		}
		cfg, err := img.ConfigFile()
		if err != nil {
			t.Fatalf("config: %v", err)
		}
		cfg.OS = testLinuxOS
		cfg.Architecture = arch
		img, err = mutate.ConfigFile(img, cfg)
		if err != nil {
			t.Fatalf("set config: %v", err)
		}
		return mutate.MediaType(img, types.OCIManifestSchema1)
	}

	amd64Img := makeArchImage("amd64")
	arm64Img := makeArchImage("arm64")
	idx := mutate.AppendManifests(
		mutate.IndexMediaType(empty.Index, types.OCIImageIndex),
		mutate.IndexAddendum{
			Add:        amd64Img,
			Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: testLinuxOS, Architecture: "amd64"}},
		},
		mutate.IndexAddendum{
			Add:        arm64Img,
			Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: testLinuxOS, Architecture: "arm64"}},
		},
	)

	baseRef, err := name.ParseReference(host + "/base/multiarch:1")
	if err != nil {
		t.Fatalf("parse base: %v", err)
	}
	if err := remote.WriteIndex(baseRef, idx); err != nil {
		t.Fatalf("write index: %v", err)
	}

	for _, targetArch := range []string{"amd64", "arm64"} {
		t.Run(targetArch, func(t *testing.T) {
			_, err := Push(context.Background(), PushRequest{
				BaseReference: baseRef.Name(),
				Repository:    host + "/library/arch-" + targetArch,
				Tags:          []string{"v1"},
				Platform:      &v1.Platform{OS: testLinuxOS, Architecture: targetArch},
				UpperDir:      writeTree(t, map[string]string{testModelPath: testModelBody}),
				Compression:   CompressionZstd,
			})
			if err != nil {
				t.Fatalf("Push(%s): %v", targetArch, err)
			}
			ref, _ := name.ParseReference(host + "/library/arch-" + targetArch + ":v1")
			pushed, err := remote.Image(ref)
			if err != nil {
				t.Fatalf("remote.Image(%s): %v", targetArch, err)
			}
			cfg, err := pushed.ConfigFile()
			if err != nil {
				t.Fatalf("ConfigFile: %v", err)
			}
			if cfg.Architecture != targetArch {
				t.Errorf("pushed architecture = %q, want %q", cfg.Architecture, targetArch)
			}
		})
	}
}

func TestPushMetadataCapRejectsOversizedMetadataAndStreamsLargeBaseLayerUncapped(t *testing.T) {
	baseHost := testRegistry(t)
	destHost := testRegistry(t)

	// Build a base image whose layer is 32 KiB (> 8 KiB metadata cap).
	bigBaseLayer, err := random.Layer(32<<10, types.OCILayer)
	if err != nil {
		t.Fatalf("random.Layer: %v", err)
	}
	img, err := mutate.Append(empty.Image, mutate.Addendum{
		Layer:   bigBaseLayer,
		History: v1.History{CreatedBy: "seed"},
	})
	if err != nil {
		t.Fatalf("mutate.Append: %v", err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatalf("ConfigFile: %v", err)
	}
	cfg.OS = Platform.OS
	cfg.Architecture = Platform.Architecture
	img, err = mutate.ConfigFile(img, cfg)
	if err != nil {
		t.Fatalf("mutate.ConfigFile: %v", err)
	}
	img = mutate.MediaType(img, types.OCIManifestSchema1)

	baseRef, err := name.ParseReference(baseHost + "/base/biglayer:1")
	if err != nil {
		t.Fatalf("parse base: %v", err)
	}
	if err := remote.Write(baseRef, img); err != nil {
		t.Fatalf("remote.Write: %v", err)
	}

	// Cross-registry push with 8 KiB metadata cap must succeed streaming the 32 KiB base layer uncapped.
	res, err := Push(context.Background(), PushRequest{
		BaseReference:    baseRef.Name(),
		Repository:       destHost + "/dest/app",
		Tags:             []string{"v1"},
		UpperDir:         writeTree(t, map[string]string{testModelPath: testModelBody}),
		Compression:      CompressionZstd,
		Uploader:         &RegistryUploader{ChunkSize: 4096},
		metadataMaxBytes: 8 << 10,
	})
	if err != nil {
		t.Fatalf("cross-registry Push with 8 KiB metadata cap and 32 KiB layer failed: %v", err)
	}
	if len(res.Images) != 1 {
		t.Fatalf("images = %v, want 1", res.Images)
	}

	// Tiny metadata cap (64 bytes < manifest/config size) must reject during readBase.
	_, err = Push(context.Background(), PushRequest{
		BaseReference:    baseRef.Name(),
		Repository:       destHost + "/dest/app-tiny",
		Tags:             []string{"v1"},
		UpperDir:         writeTree(t, map[string]string{testModelPath: testModelBody}),
		Compression:      CompressionZstd,
		metadataMaxBytes: 64,
	})
	if err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed") {
		t.Fatalf("expected metadata size cap error, got %v", err)
	}
}

func TestPushPreValidatesAndDedupesTags(t *testing.T) {
	// Invalid tag fails upfront before contacting any registry.
	for _, badTag := range []string{"bad tag!", "a/b", "a:b", "a@b", "v1\n"} {
		_, err := Push(context.Background(), PushRequest{
			BaseReference: "127.0.0.1:1/unreachable/base:1",
			Repository:    "127.0.0.1:1/dest/app",
			Tags:          []string{"v1", badTag},
			UpperDir:      t.TempDir(),
		})
		if err == nil || !strings.Contains(err.Error(), "invalid destination tag") {
			t.Errorf("tag %q: expected upfront invalid destination tag error, got %v", badTag, err)
		}
	}

	host := testRegistry(t)
	base := seedBase(t, host)
	res, err := Push(context.Background(), PushRequest{
		BaseReference: base,
		Repository:    host + "/library/dedup",
		Tags:          []string{"v1", " v2 ", "v1", "", "v2"},
		UpperDir:      writeTree(t, map[string]string{testModelPath: testModelBody}),
		Compression:   CompressionZstd,
	})
	if err != nil {
		t.Fatalf("Push with duplicate tags: %v", err)
	}
	if len(res.Images) != 2 {
		t.Fatalf("pushed images = %v, want 2 deduplicated tags", res.Images)
	}
}

func TestUploadBlobsConcurrentDedupesAndReturnsContextErr(t *testing.T) {
	l1 := layerOf(t, []byte("dup-layer-1"))
	l2 := layerOf(t, []byte("unique-layer-2"))
	var calls atomic.Int32
	if err := uploadBlobsConcurrent(
		context.Background(),
		"example.com/repo",
		[]v1.Layer{l1, l1, l2, l1},
		4,
		func(_ context.Context, _ string, _ v1.Layer) error {
			calls.Add(1)
			return nil
		},
	); err != nil {
		t.Fatalf("uploadBlobsConcurrent: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("uploadFn calls = %d, want 2 deduplicated layers", got)
	}

	// Cancelled context must return context.Canceled rather than silent nil.
	for _, conc := range []int{1, 4} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := uploadBlobsConcurrent(
			ctx,
			"example.com/repo",
			[]v1.Layer{l1, l2},
			conc,
			func(_ context.Context, _ string, _ v1.Layer) error { return nil },
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("concurrency=%d cancelled ctx: got %v, want context.Canceled", conc, err)
		}
	}
}

func TestResolveBaseNameOptionsCrossRegistryPlainHTTP(t *testing.T) {
	inClusterDest, err := name.NewRepository("zot.llmdev.svc.cluster.local:5000/team/app", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	// Cross-registry base must NOT inherit destination name.Insecure.
	baseOpts, err := resolveBaseNameOptions(PushRequest{
		BaseReference: "ubuntu:24.04",
		NameOptions:   []name.Option{name.Insecure},
	}, inClusterDest)
	if err != nil {
		t.Fatalf("resolveBaseNameOptions cross-registry: %v", err)
	}
	if nameOptionsAllowHTTP(baseOpts) {
		t.Fatal("cross-registry base must not inherit name.Insecure")
	}

	// Same registry (including canonical Docker Hub aliases & trailing dot) keeps NameOptions.
	dockerDest, err := name.NewRepository("docker.io/team/app", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	sameOpts, err := resolveBaseNameOptions(PushRequest{
		BaseReference: "registry-1.docker.io/library/ubuntu:24.04",
		NameOptions:   []name.Option{name.Insecure},
	}, dockerDest)
	if err != nil {
		t.Fatalf("resolveBaseNameOptions docker alias: %v", err)
	}
	if !nameOptionsAllowHTTP(sameOpts) {
		t.Fatal("expected canonical Docker Hub alias to match same registry")
	}

	dotOpts, err := resolveBaseNameOptions(PushRequest{
		BaseReference: "zot.llmdev.svc.cluster.local.:5000/base/img:1",
		NameOptions:   []name.Option{name.Insecure},
	}, inClusterDest)
	if err != nil {
		t.Fatalf("resolveBaseNameOptions trailing dot: %v", err)
	}
	if !nameOptionsAllowHTTP(dotOpts) {
		t.Fatal("expected trailing-dot host to match same registry")
	}
}

type captureBatchUploader struct {
	mountFrom string
}

func (c *captureBatchUploader) Upload(context.Context, string, v1.Layer) error { return nil }
func (c *captureBatchUploader) UploadBlobs(_ context.Context, _, mountFrom string, _ []v1.Layer) error {
	c.mountFrom = mountFrom
	return nil
}

func TestUploadBlobsMatchesCanonicalDockerHubAliasForMount(t *testing.T) {
	baseRepo, err := name.NewRepository("registry-1.docker.io/library/ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	destRepo, err := name.NewRepository("docker.io/team/ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.Append(empty.Image, mutate.Addendum{Layer: layerOf(t, []byte("x"))})
	if err != nil {
		t.Fatal(err)
	}
	capUploader := &captureBatchUploader{}
	if err := uploadBlobs(context.Background(), PushRequest{
		Repository: "docker.io/team/ubuntu",
		Uploader:   capUploader,
	}, baseRepo, destRepo, img); err != nil {
		t.Fatalf("uploadBlobs: %v", err)
	}
	if capUploader.mountFrom != "library/ubuntu" {
		t.Fatalf("mountFrom = %q, want library/ubuntu", capUploader.mountFrom)
	}
}

type roundTripRecorder struct {
	hits atomic.Int32
	next http.RoundTripper
}

func (r *roundTripRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.hits.Add(1)
	base := r.next
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func TestPushBaseTransportOverridesBaseOptionsTransport(t *testing.T) {
	host := testRegistry(t)
	base := seedBase(t, host)

	otherTransport := &roundTripRecorder{}
	cappedBase := &roundTripRecorder{}

	if _, err := Push(context.Background(), PushRequest{
		BaseReference: base,
		Repository:    host + "/library/transport-precedence",
		Tags:          []string{"v1"},
		UpperDir:      writeTree(t, map[string]string{testModelPath: testModelBody}),
		BaseOptions:   []remote.Option{remote.WithTransport(otherTransport)},
		BaseTransport: cappedBase,
	}); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if cappedBase.hits.Load() == 0 {
		t.Fatal("expected PushRequest.BaseTransport (metadata-capped) to execute for base manifest/config reads")
	}
	if otherTransport.hits.Load() != 0 {
		t.Fatalf("expected BaseTransport to override BaseOptions transport, but BaseOptions transport had %d hits", otherTransport.hits.Load())
	}
}
