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
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/stargz-snapshotter/estargz"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

func makeGzipTarLayer(t *testing.T, files map[string][]byte, mt types.MediaType) v1.Layer {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	writtenDirs := make(map[string]struct{})
	for _, k := range keys {
		dir := filepath.Dir(k)
		if dir != "." && dir != "/" {
			parts := strings.Split(filepath.ToSlash(dir), "/")
			cur := ""
			for _, p := range parts {
				if cur == "" {
					cur = p
				} else {
					cur += "/" + p
				}
				if _, seen := writtenDirs[cur]; !seen {
					writtenDirs[cur] = struct{}{}
					if err := tw.WriteHeader(&tar.Header{
						Typeflag: tar.TypeDir,
						Name:     cur + "/",
						Mode:     0o755,
					}); err != nil {
						t.Fatalf("write tar dir %s: %v", cur, err)
					}
				}
			}
		}
		data := files[k]
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     k,
			Mode:     0o644,
			Size:     int64(len(data)),
		}); err != nil {
			t.Fatalf("write tar header %s: %v", k, err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("write tar body %s: %v", k, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	if _, err := gw.Write(raw.Bytes()); err != nil {
		t.Fatalf("gzip tar: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	gzBytes := gz.Bytes()
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(gzBytes)), nil
	}, tarball.WithMediaType(mt))
	if err != nil {
		t.Fatalf("build gzip layer: %v", err)
	}
	return layer
}

type seededLegacyBase struct {
	ref         string
	digest      v1.Hash
	smallDigest v1.Hash
	smallSize   int64
}

func seedLegacyDockerBaseImage(t *testing.T, host string) seededLegacyBase {
	t.Helper()
	smallLayer := makeGzipTarLayer(t, map[string][]byte{
		"etc/tiny.conf": []byte("tiny=1\n"),
	}, types.DockerLayer)
	smallDigest, err := smallLayer.Digest()
	if err != nil {
		t.Fatalf("small layer digest: %v", err)
	}
	smallSize, err := smallLayer.Size()
	if err != nil {
		t.Fatalf("small layer size: %v", err)
	}

	largeData := bytes.Repeat([]byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"), 256)
	for i := range largeData {
		largeData[i] = byte((i*31 + 17) % 251)
	}
	largeLayer := makeGzipTarLayer(t, map[string][]byte{
		"data/bulk.bin": largeData,
		"opt/conda/lib/python3.11/site-packages/vllm/app.py": []byte("import torch\n"),
		"usr/lib/x86_64-linux-gnu/libcuda.so.1":              []byte("ELF-cuda-stub"),
	}, types.DockerLayer)
	largeSize, err := largeLayer.Size()
	if err != nil {
		t.Fatalf("large layer size: %v", err)
	}
	if largeSize <= smallSize {
		t.Fatalf("expected largeSize (%d) > smallSize (%d)", largeSize, smallSize)
	}

	baseImg := mutate.MediaType(empty.Image, types.DockerManifestSchema2)
	baseImg = mutate.ConfigMediaType(baseImg, types.DockerConfigJSON)
	baseImg, err = mutate.Append(baseImg,
		mutate.Addendum{Layer: smallLayer, History: v1.History{CreatedBy: "layer-small"}},
		mutate.Addendum{Layer: largeLayer, History: v1.History{CreatedBy: "layer-large"}},
	)
	if err != nil {
		t.Fatalf("append base layers: %v", err)
	}
	cfg, err := baseImg.ConfigFile()
	if err != nil {
		t.Fatalf("read base config: %v", err)
	}
	cfg.Architecture = Platform.Architecture
	cfg.OS = Platform.OS
	cfg.History = append(cfg.History, v1.History{CreatedBy: "ENV FOO=bar", EmptyLayer: true})
	baseImg, err = mutate.ConfigFile(baseImg, cfg)
	if err != nil {
		t.Fatalf("set base config: %v", err)
	}
	baseImg = mutate.MediaType(baseImg, types.DockerManifestSchema2)
	baseImg = mutate.ConfigMediaType(baseImg, types.DockerConfigJSON)

	baseRefStr := host + "/proxy/legacy-pytorch:1.0"
	baseRef, err := name.ParseReference(baseRefStr, name.Insecure)
	if err != nil {
		t.Fatalf("parse base ref: %v", err)
	}
	if err := remote.Write(baseRef, baseImg); err != nil {
		t.Fatalf("seed base image: %v", err)
	}
	baseDigest, err := baseImg.Digest()
	if err != nil {
		t.Fatalf("base digest: %v", err)
	}
	return seededLegacyBase{
		ref:         baseRefStr,
		digest:      baseDigest,
		smallDigest: smallDigest,
		smallSize:   smallSize,
	}
}

func readTarEntryOrder(t *testing.T, layer v1.Layer) []string {
	t.Helper()
	rc, err := layer.Uncompressed()
	if err != nil {
		t.Fatalf("uncompress layer: %v", err)
	}
	defer func() { _ = rc.Close() }()
	tr := tar.NewReader(rc)
	var out []string
	for {
		hdr, terr := tr.Next()
		if terr == io.EOF {
			return out
		}
		if terr != nil {
			t.Fatalf("read tar: %v", terr)
		}
		out = append(out, hdr.Name)
	}
}

func TestPushOptimizeBaseLayersConvertsDockerGzipToOCIZstdChunked(t *testing.T) {
	host := testRegistry(t)
	seeded := seedLegacyDockerBaseImage(t, host)

	upper := t.TempDir()
	writeFile(t, filepath.Join(upper, "opt/conda/pkg.bin"), bytes.Repeat([]byte("a"), 4096))
	writeFile(t, filepath.Join(upper, "workspace/train.py"), bytes.Repeat([]byte("b"), 1024))
	writeFile(t, filepath.Join(upper, "root/note.txt"), []byte("hi"))

	result, err := Push(context.Background(), PushRequest{
		BaseReference:             seeded.ref,
		BaseDigest:                seeded.digest.String(),
		Repository:                host + "/team-a/vllm-prod",
		Tags:                      []string{"v1"},
		UpperDir:                  upper,
		Compression:               CompressionAuto,
		OptimizeBaseLayers:        true,
		OptimizeBaseMinLayerBytes: seeded.smallSize + 1,
		ScratchDir:                t.TempDir(),
		Created:                   time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
		NameOptions:               []name.Option{name.Insecure},
	})
	if err != nil {
		t.Fatalf("Push(OptimizeBaseLayers=true) failed: %v", err)
	}
	if result.OptimizedBaseLayers != 1 {
		t.Fatalf("OptimizedBaseLayers = %d, want 1", result.OptimizedBaseLayers)
	}
	if len(result.Stats.TopDirs) < 2 ||
		result.Stats.TopDirs[0].Path != "/opt/conda" ||
		result.Stats.TopDirs[0].Bytes != 4096 ||
		result.Stats.TopDirs[1].Path != "/workspace" ||
		result.Stats.TopDirs[1].Bytes != 1024 {
		t.Fatalf("unexpected TopDirs = %+v", result.Stats.TopDirs)
	}

	assertOptimizedOCIImage(t, host+"/team-a/vllm-prod:v1", seeded.smallDigest)
}

func assertOptimizedOCIImage(t *testing.T, destRefStr string, smallDigest v1.Hash) {
	t.Helper()
	destRef, err := name.ParseReference(destRefStr, name.Insecure)
	if err != nil {
		t.Fatalf("parse dest ref: %v", err)
	}
	pushedImg, err := remote.Image(destRef)
	if err != nil {
		t.Fatalf("read pushed image: %v", err)
	}
	if pushedMedia, err := pushedImg.MediaType(); err != nil || pushedMedia != types.OCIManifestSchema1 {
		t.Fatalf("pushed manifest mediaType = %q (err=%v), want %q", pushedMedia, err, types.OCIManifestSchema1)
	}
	manifest, err := pushedImg.Manifest()
	if err != nil {
		t.Fatalf("pushed manifest: %v", err)
	}
	if manifest.Config.MediaType != types.OCIConfigJSON || len(manifest.Layers) != 3 {
		t.Fatalf("unexpected config media=%q layers=%d", manifest.Config.MediaType, len(manifest.Layers))
	}
	if manifest.Layers[0].Digest != smallDigest || manifest.Layers[0].MediaType != types.OCILayer {
		t.Fatalf("layer 0 mismatch: digest=%s media=%q", manifest.Layers[0].Digest, manifest.Layers[0].MediaType)
	}
	if manifest.Layers[1].MediaType != types.OCILayerZStd ||
		manifest.Layers[1].Annotations[estargz.TOCJSONDigestAnnotation] == "" {
		t.Fatalf("layer 1 not zstd:chunked: media=%q anns=%+v", manifest.Layers[1].MediaType, manifest.Layers[1].Annotations)
	}
	if manifest.Layers[2].MediaType != types.OCILayerZStd ||
		manifest.Layers[2].Annotations[estargz.TOCJSONDigestAnnotation] == "" {
		t.Fatalf("upper layer not zstd:chunked: media=%q anns=%+v", manifest.Layers[2].MediaType, manifest.Layers[2].Annotations)
	}

	layers, err := pushedImg.Layers()
	if err != nil {
		t.Fatalf("read pushed layers: %v", err)
	}
	entryOrder := readTarEntryOrder(t, layers[1])
	landmarkIdx := slices.Index(entryOrder, estargz.PrefetchLandmark)
	vllmIdx := slices.Index(entryOrder, "opt/conda/lib/python3.11/site-packages/vllm/app.py")
	cudaIdx := slices.Index(entryOrder, "usr/lib/x86_64-linux-gnu/libcuda.so.1")
	bulkIdx := slices.Index(entryOrder, "data/bulk.bin")
	if landmarkIdx < 0 || vllmIdx < 0 || cudaIdx < 0 || bulkIdx < 0 {
		t.Fatalf("missing expected entries in converted layer: %v", entryOrder)
	}
	if vllmIdx >= landmarkIdx || cudaIdx >= landmarkIdx || landmarkIdx >= bulkIdx {
		t.Fatalf("expected landmarks (vllm=%d, cuda=%d) before PrefetchLandmark (%d) and bulk (%d) after",
			vllmIdx, cudaIdx, landmarkIdx, bulkIdx)
	}

	pushedCfg, err := pushedImg.ConfigFile()
	if err != nil {
		t.Fatalf("pushed config: %v", err)
	}
	if len(pushedCfg.RootFS.DiffIDs) != 3 || len(pushedCfg.History) != 4 {
		t.Fatalf("unexpected diffIDs=%d history=%d", len(pushedCfg.RootFS.DiffIDs), len(pushedCfg.History))
	}
	if pushedCfg.History[2].CreatedBy != "ENV FOO=bar" || !pushedCfg.History[2].EmptyLayer {
		t.Fatalf("base empty-layer history not preserved: %+v", pushedCfg.History[2])
	}
}

func TestPreparePushRejectsOptimizeBaseWithIncompatibleCompression(t *testing.T) {
	_, err := preparePush(PushRequest{
		BaseReference:      testBaseRef,
		Repository:         testRepository,
		Tags:               []string{"v1"},
		Compression:        CompressionGzip,
		OptimizeBaseLayers: true,
	})
	if err == nil || !strings.Contains(err.Error(), "optimize base layers") {
		t.Fatalf("expected incompatible compression error, got %v", err)
	}
}

func TestIsLandmarkFileInferenceAndTrainingPackages(t *testing.T) {
	wantTrue := []string{
		"opt/conda/lib/python3.11/site-packages/vllm/engine/llm_engine.py",
		"./usr/local/lib/python3.10/dist-packages/sglang/srt/server.py",
		"/usr/lib/python3/dist-packages/transformers/modeling_utils.py",
		"opt/conda/lib/python3.12/site-packages/triton/runtime/jit.py",
		"opt/conda/lib/python3.11/site-packages/flash_attn/flash_attn_interface.py",
		"usr/lib/x86_64-linux-gnu/libcuda.so.1",
		"usr/lib/x86_64-linux-gnu/libcusparse.so.12",
	}
	for _, p := range wantTrue {
		if !isLandmarkFile(p) {
			t.Errorf("isLandmarkFile(%q) = false, want true", p)
		}
	}
	wantFalse := []string{
		"workspace/weights.safetensors",
		"data/imagenet/train/0001.jpg",
		"opt/conda/lib/python3.11/site-packages/some_random_pkg/foo.py",
	}
	for _, p := range wantFalse {
		if isLandmarkFile(p) {
			t.Errorf("isLandmarkFile(%q) = true, want false", p)
		}
	}
}

func writeFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}
