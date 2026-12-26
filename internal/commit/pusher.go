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
	"fmt"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/stargz-snapshotter/estargz"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/scclabs/devbox/internal/netutil"
	"github.com/scclabs/devbox/internal/policy"
)

// MaxRegistryMetadataBytes caps HTTP response bodies for registry metadata
// operations (manifests, image indexes, config blobs, token exchanges, and push
// API responses) to protect against OOM from malicious or misconfigured servers.
// Layer blob streaming remains uncapped.
const MaxRegistryMetadataBytes int64 = 32 << 20

// Platform is the default base image platform to resolve when the reference is
// a multi-platform index. Defaults to linux/<runtime.GOARCH>; individual Push
// calls may override it via PushRequest.Platform.
var Platform = v1.Platform{OS: "linux", Architecture: runtime.GOARCH}

// EnvVar is one environment entry in Changes.
type EnvVar struct {
	Name  string
	Value string
}

// Changes overlays image config metadata, mirroring DevBoxCommit.spec.changes.
type Changes struct {
	Author     string
	Comment    string
	Env        []EnvVar
	WorkingDir string
	Cmd        []string
}

// PushRequest is one commit.
type PushRequest struct {
	// BaseReference is the repository and tag the root disk was built from.
	BaseReference string
	// BaseDigest pins the exact base image the upper layer belongs to. It
	// normally comes from .meta/base-image.json, whose digest the devbox booted
	// from; anything else risks a layer that no longer matches its parent.
	BaseDigest string
	// Repository is registry/project/repo to push to, without a tag.
	Repository string
	// Tags are pushed for the resulting manifest.
	Tags []string
	// Platform optionally overrides the target platform when resolving a
	// multi-platform base image index. Nil defaults to Platform.
	Platform *v1.Platform
	// UpperDir is the scanned overlay upper/ directory.
	UpperDir string
	// Source replaces UpperDir, e.g. with the upper/ tree of a disk.img.
	Source Source
	// OpaqueDirs is the snapshot from .meta/opaque-dirs.json.
	OpaqueDirs []string
	// ExcludePaths are extra globs.
	ExcludePaths []string
	// CleanPackageCache drops package manager caches.
	CleanPackageCache bool
	// Compression is CompressionAuto, CompressionZstd, CompressionGzip, or
	// CompressionZstdChunked. Empty defaults to CompressionAuto.
	Compression string
	// OptimizeBaseLayers upgrades Docker Schema 2 base manifests to OCI 1.0 and
	// converts legacy non-chunked base layers (>= OptimizeBaseMinLayerBytes) to
	// zstd:chunked so the full image supports lazy pulling. Requires Compression
	// to be empty, CompressionAuto, or CompressionZstdChunked.
	OptimizeBaseLayers bool
	// OptimizeBaseMinLayerBytes overrides DefaultOptimizeBaseLayerMinBytes
	// (64 MiB) when positive.
	OptimizeBaseMinLayerBytes int64
	// Changes are config overlays.
	Changes Changes
	// ScratchDir holds the staged layer; defaults to the OS temp dir.
	ScratchDir string
	// DryRun stages the layer and computes digests without uploading blobs or
	// writing destination tags to the remote registry.
	DryRun bool
	// Created stamps the config and the new history entry. A zero value means
	// now. Tests and reproducible rebuilds set it explicitly.
	Created time.Time
	// Options are passed to destination registry requests, and also to base
	// image requests when BaseOptions is nil.
	Options []remote.Option
	// BaseOptions optionally overrides Options for reading the base image so
	// destination push credentials are never sent to a different base registry.
	BaseOptions []remote.Option
	// BaseTransport optionally supplies the underlying SSRF-hardened transport
	// used for reading the base image. Push wraps it in a metadata size cap
	// while reading manifests/configs and switches to the uncapped transport
	// before streaming base layers.
	BaseTransport http.RoundTripper
	// NameOptions configure reference parsing for the destination repository
	// and tags, for example name.Insecure for a plain HTTP registry.
	NameOptions []name.Option
	// BaseNameOptions optionally overrides NameOptions when parsing BaseReference.
	// When nil, NameOptions are inherited for BaseReference unless NameOptions
	// enable plain HTTP and the base image belongs to a different registry.
	BaseNameOptions []name.Option
	// Uploader transfers the increment layer before the manifest is written.
	// Nil sends it through remote.Pusher, which is correct but puts the whole
	// layer in one request; see BlobUploader.
	Uploader BlobUploader
	// metadataMaxBytes optionally overrides MaxRegistryMetadataBytes in tests.
	metadataMaxBytes int64
}

// PushResult reports what was published.
type PushResult struct {
	BaseDigest          string
	BaseMediaType       types.MediaType
	ConfigDigest        v1.Hash
	ManifestDigest      v1.Hash
	DiffID              v1.Hash
	LayerSize           int64
	OptimizedBaseLayers int
	// Images are the pushed references in repo:tag@digest form.
	Images []string
	Stats  Stats
}

type preparedPush struct {
	destRepo      name.Repository
	tagRefs       []name.Tag
	baseRef       name.Reference
	baseNameOpts  []name.Option
	compression   string
	platform      v1.Platform
	metaLimit     int64
	basePlainHTTP bool
	destPlainHTTP bool
}

func preparePush(req PushRequest) (*preparedPush, error) {
	if req.BaseReference == "" {
		return nil, fmt.Errorf("base image reference is required")
	}
	if req.Repository == "" {
		return nil, fmt.Errorf("destination repository is required")
	}
	if len(req.Tags) == 0 {
		return nil, fmt.Errorf("at least one destination tag is required")
	}
	for _, raw := range req.Tags {
		if policy.HasControlChar(raw) {
			return nil, fmt.Errorf("invalid destination tag %q: contains control characters", raw)
		}
	}
	tags := cleanTags(req.Tags)
	if len(tags) == 0 {
		return nil, fmt.Errorf("no destination tag was usable")
	}
	compression := req.Compression
	if compression == "" {
		compression = CompressionAuto
	}
	if req.OptimizeBaseLayers && compression != CompressionAuto && compression != CompressionZstdChunked {
		return nil, fmt.Errorf("optimize base layers requires compression %q or %q, got %q",
			CompressionAuto, CompressionZstdChunked, compression)
	}

	destRepo, err := name.NewRepository(req.Repository, req.NameOptions...)
	if err != nil {
		return nil, fmt.Errorf("parse destination repository %q: %w", req.Repository, err)
	}
	tagRefs, err := validateTags(destRepo, tags, req.NameOptions)
	if err != nil {
		return nil, err
	}
	baseNameOpts, err := resolveBaseNameOptions(req, destRepo)
	if err != nil {
		return nil, err
	}
	baseRef, err := parseBaseRef(req, baseNameOpts)
	if err != nil {
		return nil, err
	}

	platform := Platform
	if req.Platform != nil {
		platform = *req.Platform
	}
	metaLimit := req.metadataMaxBytes
	if metaLimit <= 0 {
		metaLimit = MaxRegistryMetadataBytes
	}

	return &preparedPush{
		destRepo:      destRepo,
		tagRefs:       tagRefs,
		baseRef:       baseRef,
		baseNameOpts:  baseNameOpts,
		compression:   compression,
		platform:      platform,
		metaLimit:     metaLimit,
		basePlainHTTP: nameOptionsAllowHTTP(baseNameOpts),
		destPlainHTTP: nameOptionsAllowHTTP(req.NameOptions),
	}, nil
}

// Push builds the increment layer and appends it to the base image manifest.
//
// Base layer blobs are already in the registry when an earlier commit used the
// same base, and they are then only referenced by digest. A repository that has
// never been written to lacks them; when base and destination share a registry
// host, the uploader attempts cross-repository blob mounts before falling back
// to chunked parallel transfers.
func Push(ctx context.Context, req PushRequest) (*PushResult, error) {
	prep, err := preparePush(req)
	if err != nil {
		return nil, err
	}

	baseRT := req.BaseTransport
	if baseRT == nil {
		baseRT = netutil.NewSafeRoundTripper(safeTransportOptionsForRepo(prep.baseRef.Context(), prep.basePlainHTTP))
	}
	baseMetaTransport := newMetadataCappedTransport(baseRT, prep.metaLimit)
	baseOpts := []remote.Option{
		remote.WithContext(ctx),
		remote.WithPlatform(prep.platform),
	}
	if req.BaseTransport == nil {
		baseOpts = append(baseOpts, remote.WithTransport(baseMetaTransport))
	}
	if req.BaseOptions != nil {
		baseOpts = append(baseOpts, req.BaseOptions...)
	} else {
		baseOpts = append(baseOpts, req.Options...)
	}
	if req.BaseTransport != nil {
		baseOpts = append(baseOpts, remote.WithTransport(baseMetaTransport))
	}

	base, err := readBase(prep.baseRef, baseOpts)
	if err != nil {
		return nil, err
	}
	// Manifest, index, and config have been fetched under the metadata response
	// cap; switch to the uncapped safe RoundTripper so streaming large base
	// layers during cross-registry pushes is not truncated.
	baseMetaTransport.allowStreaming()

	targetMedia := base.media
	docker := base.media == types.DockerManifestSchema2
	effectiveCompression := resolveCompression(prep.compression, docker)
	if req.OptimizeBaseLayers {
		effectiveCompression = CompressionZstdChunked
		targetMedia = types.OCIManifestSchema1
		docker = false
	}
	media, err := layerMediaType(effectiveCompression, docker)
	if err != nil {
		return nil, err
	}
	if err := checkLayerMedia(docker, media, base.ref, effectiveCompression); err != nil {
		return nil, err
	}

	baseImg := base.image
	baseCfg := base.config
	var (
		optimizedBaseCount int
		stagedBaseLayers   []*stagedLayer
	)
	defer func() {
		for _, sl := range stagedBaseLayers {
			sl.Discard()
		}
	}()
	if req.OptimizeBaseLayers {
		minBytes := req.OptimizeBaseMinLayerBytes
		if minBytes <= 0 {
			minBytes = DefaultOptimizeBaseLayerMinBytes
		}
		var optErr error
		baseImg, baseCfg, optimizedBaseCount, stagedBaseLayers, optErr = optimizeBaseImage(base, req.ScratchDir, minBytes)
		if optErr != nil {
			return nil, optErr
		}
	}

	layer, err := stageLayer(Options{
		UpperDir:          req.UpperDir,
		Source:            req.Source,
		OpaqueDirs:        req.OpaqueDirs,
		ExcludePaths:      req.ExcludePaths,
		CleanPackageCache: req.CleanPackageCache,
	}, effectiveCompression, req.ScratchDir)
	if err != nil {
		return nil, err
	}
	defer layer.Discard()
	layer.mediaType = media

	diffID, err := layer.DiffID()
	if err != nil {
		return nil, fmt.Errorf("read layer diff id: %w", err)
	}

	created := req.Created
	if created.IsZero() {
		created = time.Now()
	}
	created = created.Truncate(time.Second)
	config := applyChanges(baseCfg, req.Changes, created)

	image, err := mutate.ConfigFile(baseImg, config)
	if err != nil {
		return nil, fmt.Errorf("apply config: %w", err)
	}
	image, err = mutate.Append(image, mutate.Addendum{
		Layer:       layer,
		Annotations: layer.Annotations(),
		History: v1.History{
			Author:    req.Changes.Author,
			Comment:   req.Changes.Comment,
			Created:   v1.Time{Time: created},
			CreatedBy: "devbox-commit",
		},
	})
	if err != nil {
		return nil, fmt.Errorf("append layer: %w", err)
	}
	// The manifest format follows the base image unless optimizeBaseLayers
	// explicitly upgrades a Docker Schema 2 base to OCI 1.0 for zstd:chunked.
	image = mutate.MediaType(image, targetMedia)
	if targetMedia == types.DockerManifestSchema2 {
		image = mutate.ConfigMediaType(image, types.DockerConfigJSON)
	} else if req.OptimizeBaseLayers {
		image = mutate.ConfigMediaType(image, types.OCIConfigJSON)
	}

	configDigest, err := image.ConfigName()
	if err != nil {
		return nil, fmt.Errorf("compute config digest: %w", err)
	}
	manifestDigest, err := image.Digest()
	if err != nil {
		return nil, fmt.Errorf("compute manifest digest: %w", err)
	}
	size, err := layer.Size()
	if err != nil {
		return nil, fmt.Errorf("read layer size: %w", err)
	}

	result := &PushResult{
		BaseDigest:          base.digest.String(),
		BaseMediaType:       base.media,
		ConfigDigest:        configDigest,
		ManifestDigest:      manifestDigest,
		DiffID:              diffID,
		LayerSize:           size,
		OptimizedBaseLayers: optimizedBaseCount,
		Images:              make([]string, 0, len(prep.tagRefs)),
		Stats:               layer.Stats(),
	}

	if req.DryRun {
		for _, ref := range prep.tagRefs {
			result.Images = append(result.Images, ref.Name()+"@"+manifestDigest.String())
		}
		return result, nil
	}

	if req.Uploader != nil {
		if err := uploadBlobs(ctx, req, base.ref.Context(), prep.destRepo, image); err != nil {
			return nil, err
		}
	}

	destSafeRT := netutil.NewSafeRoundTripper(safeTransportOptionsForRepo(prep.destRepo, prep.destPlainHTTP))
	destOpts := make([]remote.Option, 0, 3+len(req.Options))
	destOpts = append(destOpts,
		remote.WithContext(ctx),
		remote.WithPlatform(prep.platform),
		remote.WithTransport(NewNonHeadCappedTransport(destSafeRT, prep.metaLimit)),
	)
	destOpts = append(destOpts, req.Options...)

	images, err := pushImageTags(ctx, prep.tagRefs, image, manifestDigest, destOpts)
	if err != nil {
		return nil, err
	}
	result.Images = images
	return result, nil
}

// pushImageTags pushes the full image (config + any remaining blobs + manifest)
// once for the first tag, then PUTs each additional tag directly without
// re-HEADing blobs.
func pushImageTags(
	ctx context.Context,
	tagRefs []name.Tag,
	image v1.Image,
	manifestDigest v1.Hash,
	destOpts []remote.Option,
) ([]string, error) {
	pusher, err := remote.NewPusher(destOpts...)
	if err != nil {
		return nil, fmt.Errorf("create registry pusher: %w", sanitizeHTTPError(err))
	}
	images := make([]string, 0, len(tagRefs))
	firstRef := tagRefs[0]
	if err := pusher.Push(ctx, firstRef, image); err != nil {
		return nil, fmt.Errorf("push %s: %w", firstRef, sanitizeHTTPError(err))
	}
	// repo:tag@digest is the form that survives a tag being moved later.
	images = append(images, firstRef.Name()+"@"+manifestDigest.String())

	for _, ref := range tagRefs[1:] {
		if err := pusher.Put(ctx, ref, image); err != nil {
			return nil, fmt.Errorf("tag %s: %w", ref, sanitizeHTTPError(err))
		}
		images = append(images, ref.Name()+"@"+manifestDigest.String())
	}
	return images, nil
}

func cleanTags(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func validateTags(destRepo name.Repository, tags []string, nameOpts []name.Option) ([]name.Tag, error) {
	refs := make([]name.Tag, 0, len(tags))
	for _, tag := range tags {
		if strings.ContainsAny(tag, "/:@") {
			return nil, fmt.Errorf("invalid destination tag %q", tag)
		}
		ref, err := name.NewTag(destRepo.Name()+":"+tag, nameOpts...)
		if err != nil {
			return nil, fmt.Errorf("invalid destination tag %q: %w", tag, err)
		}
		if ref.TagStr() != tag || ref.Context().Name() != destRepo.Name() {
			return nil, fmt.Errorf("invalid destination tag %q", tag)
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

type metadataCappedTransport struct {
	uncapped     http.RoundTripper
	capped       http.RoundTripper
	metadataOnly atomic.Bool
}

func newMetadataCappedTransport(base http.RoundTripper, maxBytes int64) *metadataCappedTransport {
	t := &metadataCappedTransport{
		uncapped: base,
		capped:   netutil.NewCappedTransport(base, maxBytes),
	}
	t.metadataOnly.Store(true)
	return t
}

// NewNonHeadCappedTransport wraps base with netutil.NewCappedTransport for
// non-HEAD requests. HTTP HEAD responses carry the target resource's full
// Content-Length (e.g. a multi-GB blob) with an empty body and must not be
// rejected by a response-body cap.
func NewNonHeadCappedTransport(base http.RoundTripper, maxBytes int64) http.RoundTripper {
	return newMetadataCappedTransport(base, maxBytes)
}

func (t *metadataCappedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.metadataOnly.Load() && (req == nil || req.Method != http.MethodHead) {
		return t.capped.RoundTrip(req)
	}
	return t.uncapped.RoundTrip(req)
}

func (t *metadataCappedTransport) allowStreaming() {
	t.metadataOnly.Store(false)
}

func (t *metadataCappedTransport) CloseIdleConnections() {
	if closer, ok := t.uncapped.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// baseImage is the image being extended, with its descriptor and config already
// read under the metadata response size cap.
//
// No layer blob is fetched: the digest, media type and config all live in the
// manifest and config JSON, which are small metadata documents.
type baseImage struct {
	ref    name.Reference
	image  v1.Image
	digest v1.Hash
	media  types.MediaType
	config *v1.ConfigFile
}

func resolveBaseNameOptions(req PushRequest, destRepo name.Repository) ([]name.Option, error) {
	if req.BaseNameOptions != nil {
		return req.BaseNameOptions, nil
	}
	if !nameOptionsAllowHTTP(req.NameOptions) {
		return req.NameOptions, nil
	}
	baseRef, err := name.ParseReference(req.BaseReference)
	if err != nil {
		return nil, fmt.Errorf("parse base reference %q: %w", req.BaseReference, err)
	}
	if policy.NormalizeRegistry(baseRef.Context().RegistryStr()) == policy.NormalizeRegistry(destRepo.RegistryStr()) {
		return req.NameOptions, nil
	}
	return nil, nil
}

func parseBaseRef(req PushRequest, nameOpts []name.Option) (name.Reference, error) {
	ref, err := name.ParseReference(req.BaseReference, nameOpts...)
	if err != nil {
		return nil, fmt.Errorf("parse base reference %q: %w", req.BaseReference, err)
	}
	// Pinning the digest keeps the pushed manifest built on exactly the image
	// the caller based its filesystem on, even if the tag moves meanwhile.
	if req.BaseDigest != "" {
		digest, err := v1.NewHash(req.BaseDigest)
		if err != nil {
			return nil, fmt.Errorf("parse base digest %q: %w", req.BaseDigest, err)
		}
		ref = ref.Context().Digest(digest.String())
	}
	return ref, nil
}

// readBase resolves the base reference and reads its descriptor and config.
func readBase(ref name.Reference, opts []remote.Option) (*baseImage, error) {
	image, err := remote.Image(ref, opts...)
	if err != nil {
		return nil, fmt.Errorf("read base image %s: %w", ref, sanitizeHTTPError(err))
	}
	digest, err := image.Digest()
	if err != nil {
		return nil, fmt.Errorf("read base digest: %w", sanitizeHTTPError(err))
	}
	media, err := image.MediaType()
	if err != nil {
		return nil, fmt.Errorf("read base media type: %w", sanitizeHTTPError(err))
	}
	config, err := image.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("read base config: %w", sanitizeHTTPError(err))
	}
	return &baseImage{ref: ref, image: image, digest: digest, media: media, config: config}, nil
}

// checkLayerMedia rejects a layer a docker manifest cannot describe.
func checkLayerMedia(docker bool, media types.MediaType, ref name.Reference, compression string) error {
	if !docker {
		return nil
	}
	if media == types.DockerLayer || media == types.DockerUncompressedLayer {
		return nil
	}
	return fmt.Errorf("base image %s uses a docker manifest, which cannot carry a %s layer; commit with gzip compression",
		ref, compression)
}

// uploadBlobs sends every blob of the finished image before the manifest.
//
// pusher.Push skips blobs already present in the destination repository by
// digest. When base and destination share the same registry host, UploadBlobs
// first attempts cross-repository blob mounts (zero bytes uploaded on 201
// Created) and transfers remaining blobs concurrently in bounded chunks.
func uploadBlobs(
	ctx context.Context, req PushRequest, baseRepo, destRepo name.Repository, image v1.Image,
) error {
	layers, err := image.Layers()
	if err != nil {
		return fmt.Errorf("read image layers: %w", err)
	}
	var mountFrom string
	if policy.NormalizeRegistry(baseRepo.RegistryStr()) == policy.NormalizeRegistry(destRepo.RegistryStr()) &&
		baseRepo.RepositoryStr() != destRepo.RepositoryStr() {
		mountFrom = baseRepo.RepositoryStr()
	}
	if batch, ok := req.Uploader.(batchBlobUploader); ok {
		return batch.UploadBlobs(ctx, req.Repository, mountFrom, layers)
	}
	return uploadBlobsConcurrent(ctx, req.Repository, layers, defaultUploadConcurrency, req.Uploader.Upload)
}

func uploadBlobsConcurrent(
	ctx context.Context,
	repository string,
	layers []v1.Layer,
	concurrency int,
	uploadFn func(context.Context, string, v1.Layer) error,
) error {
	if len(layers) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	type layerTask struct {
		idx    int
		layer  v1.Layer
		digest v1.Hash
	}
	seen := make(map[string]struct{}, len(layers))
	tasks := make([]layerTask, 0, len(layers))
	for i, l := range layers {
		digest, err := l.Digest()
		if err != nil {
			return fmt.Errorf("read layer %d digest: %w", i, err)
		}
		key := digest.String()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		tasks = append(tasks, layerTask{idx: i, layer: l, digest: digest})
	}

	if len(tasks) == 1 || concurrency <= 1 {
		for _, t := range tasks {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := uploadFn(ctx, repository, t.layer); err != nil {
				return fmt.Errorf("upload layer %d of %d (%s) to %s: %w",
					t.idx+1, len(layers), t.digest.String(), repository, err)
			}
		}
		return ctx.Err()
	}

	workers := min(concurrency, len(tasks))
	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var next atomic.Int64
	var wg sync.WaitGroup
	var errOnce sync.Once
	var firstErr error

	for range workers {
		wg.Go(func() {
			for {
				i := int(next.Add(1) - 1)
				if i >= len(tasks) || wctx.Err() != nil {
					return
				}
				t := tasks[i]
				if err := uploadFn(wctx, repository, t.layer); err != nil {
					wrapped := fmt.Errorf("upload layer %d of %d (%s) to %s: %w",
						t.idx+1, len(layers), t.digest.String(), repository, err)
					errOnce.Do(func() {
						firstErr = wrapped
						cancel(wrapped)
					})
					return
				}
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// optimizeBaseImage upgrades a Docker Schema 2 base manifest to OCI 1.0 and
// re-compresses eligible legacy non-chunked base layers (>= minBytes) into
// seekable zstd:chunked layers. Small or already-chunked layers are kept by
// digest so same-registry pushes still mount them without re-uploading.
func optimizeBaseImage(
	base *baseImage, scratchDir string, minBytes int64,
) (v1.Image, *v1.ConfigFile, int, []*stagedLayer, error) {
	baseLayers, err := base.image.Layers()
	if err != nil {
		return nil, nil, 0, nil, fmt.Errorf("read base layers for optimization: %w", err)
	}
	baseManifest, err := base.image.Manifest()
	if err != nil {
		return nil, nil, 0, nil, fmt.Errorf("read base manifest for optimization: %w", err)
	}

	convertMask := make([]bool, len(baseLayers))
	toConvert := 0
	for i, bl := range baseLayers {
		var desc v1.Descriptor
		if i < len(baseManifest.Layers) {
			desc = baseManifest.Layers[i]
		}
		need, checkErr := needsBaseLayerOptimization(desc, bl, minBytes)
		if checkErr != nil {
			return nil, nil, 0, nil, fmt.Errorf("inspect base layer %d: %w", i, checkErr)
		}
		if need {
			convertMask[i] = true
			toConvert++
		}
	}

	if toConvert == 0 && base.media != types.DockerManifestSchema2 {
		return base.image, base.config, 0, nil, nil
	}

	rebuilt := mutate.MediaType(empty.Image, types.OCIManifestSchema1)
	rebuilt = mutate.ConfigMediaType(rebuilt, types.OCIConfigJSON)
	seedCfg := base.config.DeepCopy()
	seedCfg.RootFS = v1.RootFS{Type: "layers"}
	seedCfg.History = nil
	rebuilt, err = mutate.ConfigFile(rebuilt, seedCfg)
	if err != nil {
		return nil, nil, 0, nil, fmt.Errorf("seed optimized OCI config: %w", err)
	}

	staged := make([]*stagedLayer, 0, toConvert)
	cleanup := func() {
		for _, sl := range staged {
			sl.Discard()
		}
	}
	addenda := make([]mutate.Addendum, 0, len(baseLayers))
	for i, bl := range baseLayers {
		if convertMask[i] {
			conv, convErr := convertLayerToZstdChunked(bl, scratchDir)
			if convErr != nil {
				cleanup()
				return nil, nil, 0, nil, fmt.Errorf("convert base layer %d to zstd:chunked: %w", i, convErr)
			}
			staged = append(staged, conv)
			addenda = append(addenda, mutate.Addendum{
				Layer:       conv,
				MediaType:   types.OCILayerZStd,
				Annotations: conv.Annotations(),
			})
			continue
		}
		var desc v1.Descriptor
		if i < len(baseManifest.Layers) {
			desc = baseManifest.Layers[i]
		}
		mt := desc.MediaType
		if mt == "" {
			if lmt, mtErr := bl.MediaType(); mtErr == nil {
				mt = lmt
			}
		}
		addenda = append(addenda, mutate.Addendum{
			Layer:       bl,
			MediaType:   ociLayerMediaType(mt),
			Annotations: maps.Clone(desc.Annotations),
		})
	}

	rebuilt, err = mutate.Append(rebuilt, addenda...)
	if err != nil {
		cleanup()
		return nil, nil, 0, nil, fmt.Errorf("assemble optimized base image: %w", err)
	}
	rebuilt = mutate.MediaType(rebuilt, types.OCIManifestSchema1)
	rebuilt = mutate.ConfigMediaType(rebuilt, types.OCIConfigJSON)

	rebuiltCfg, err := rebuilt.ConfigFile()
	if err != nil {
		cleanup()
		return nil, nil, 0, nil, fmt.Errorf("read optimized base config: %w", err)
	}
	rebuiltCfg = rebuiltCfg.DeepCopy()
	rebuiltCfg.History = slices.Clone(base.config.History)
	return rebuilt, rebuiltCfg, toConvert, staged, nil
}

func needsBaseLayerOptimization(desc v1.Descriptor, layer v1.Layer, minBytes int64) (bool, error) {
	if desc.Annotations != nil && desc.Annotations[estargz.TOCJSONDigestAnnotation] != "" {
		return false, nil
	}
	mt := desc.MediaType
	if mt == "" {
		var err error
		mt, err = layer.MediaType()
		if err != nil {
			return false, err
		}
	}
	switch mt {
	case types.DockerLayer, types.OCILayer, types.OCILayerZStd:
	default:
		return false, nil
	}
	size := desc.Size
	if size <= 0 {
		var err error
		size, err = layer.Size()
		if err != nil {
			return false, err
		}
	}
	return size >= minBytes, nil
}

func ociLayerMediaType(mt types.MediaType) types.MediaType {
	switch mt {
	case types.DockerLayer:
		return types.OCILayer
	case types.DockerUncompressedLayer:
		return types.OCIUncompressedLayer
	case types.DockerForeignLayer:
		return types.OCILayer
	default:
		return mt
	}
}

// applyChanges clones the base config and overlays the requested metadata.
//
// rootfs.diff_ids and history are deliberately left alone: mutate.Append writes
// both from the layer it is given, so doing it here as well would duplicate the
// increment's diffID and put history out of step with the layer count.
func applyChanges(base *v1.ConfigFile, changes Changes, created time.Time) *v1.ConfigFile {
	config := base.DeepCopy()
	if config.RootFS.Type == "" {
		config.RootFS.Type = "layers"
	}
	config.Created = v1.Time{Time: created}
	if changes.Author != "" {
		config.Author = changes.Author
	}
	if changes.WorkingDir != "" {
		config.Config.WorkingDir = changes.WorkingDir
	}
	if len(changes.Cmd) > 0 {
		config.Config.Cmd = append([]string{}, changes.Cmd...)
	}
	for _, env := range changes.Env {
		config.Config.Env = setEnv(config.Config.Env, env)
	}
	return config
}

// setEnv replaces an existing entry in place, matching how ENV behaves in a
// Dockerfile: a later assignment wins but does not move the variable.
func setEnv(env []string, entry EnvVar) []string {
	prefix := entry.Name + "="
	for i, current := range env {
		if strings.HasPrefix(current, prefix) {
			updated := make([]string, len(env))
			copy(updated, env)
			updated[i] = prefix + entry.Value
			return updated
		}
	}
	return append(append([]string{}, env...), prefix+entry.Value)
}
