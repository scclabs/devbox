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
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/containerd/stargz-snapshotter/estargz"
	"github.com/containerd/stargz-snapshotter/estargz/zstdchunked"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/klauspost/compress/flate"
)

// containerd decompresses the uploaded blob and compares its digest against
// rootfs.diff_ids, so a diffID hashed over the compressed stream is refused at
// pull time with "wrong diff id calculated on extraction". Observed on
// bz1-dev1; nothing here could fail while compression was "none".
func TestStageLayerDiffIDIsTheTarDigest(t *testing.T) {
	upper := writeTree(t, map[string]string{
		testMarker:        testKeepMe,
		"opt/app/main.py": testScript,
	})

	layer, err := stageLayer(Options{UpperDir: upper}, CompressionGzip, t.TempDir())
	if err != nil {
		t.Fatalf("stageLayer: %v", err)
	}
	defer layer.Discard()

	digest, err := layer.Digest()
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	diffID, err := layer.DiffID()
	if err != nil {
		t.Fatalf("diff id: %v", err)
	}
	if diffID == digest {
		t.Fatalf("diff id %s equals the compressed digest, so it was hashed after compression", diffID)
	}

	blob, err := os.Open(layer.path)
	if err != nil {
		t.Fatalf("open staged blob: %v", err)
	}
	defer func() { _ = blob.Close() }()
	gz, err := gzip.NewReader(blob)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	// This mirrors an image store pulling the layer back.
	raw := sha256.New()
	if _, err := io.Copy(raw, gz); err != nil {
		t.Fatalf("decompress staged blob: %v", err)
	}
	want := hex.EncodeToString(raw.Sum(nil))
	if diffID.Hex != want {
		t.Fatalf("diff id = %s, want the decompressed digest %s", diffID.Hex, want)
	}
}

func TestStageLayerZstdChunkedDiffIDAndTOC(t *testing.T) {
	upper := writeTree(t, map[string]string{
		"etc/ld.so.cache": "cache\n",
		testSSHDPath:      "sshd-bin\n",
		"opt/conda/lib/python3.11/site-packages/torch/__init__.py": "print('torch')\n",
		"usr/local/cuda/lib64/libcudart.so.12":                     "elf\n",
		"workspace/data.bin":                                       "payload\n",
	})

	layer, err := stageLayer(Options{UpperDir: upper}, CompressionZstdChunked, t.TempDir())
	if err != nil {
		t.Fatalf("stageLayer: %v", err)
	}
	defer layer.Discard()

	if media, err := layer.MediaType(); err != nil || media != types.OCILayerZStd {
		t.Fatalf("MediaType = %v (%v), want OCILayerZStd", media, err)
	}
	anns := layer.Annotations()
	for _, key := range []string{
		estargz.TOCJSONDigestAnnotation,
		estargz.StoreUncompressedSizeAnnotation,
		zstdchunked.ManifestChecksumAnnotation,
		zstdchunked.ManifestPositionAnnotation,
	} {
		if anns[key] == "" {
			t.Errorf("missing zstd:chunked annotation %q in %v", key, anns)
		}
	}

	uncompressed, err := layer.Uncompressed()
	if err != nil {
		t.Fatalf("Uncompressed: %v", err)
	}
	defer func() { _ = uncompressed.Close() }()
	raw := sha256.New()
	if _, err := io.Copy(raw, uncompressed); err != nil {
		t.Fatalf("read uncompressed: %v", err)
	}
	diffID, err := layer.DiffID()
	if err != nil {
		t.Fatalf("DiffID: %v", err)
	}
	if want := hex.EncodeToString(raw.Sum(nil)); diffID.Hex != want {
		t.Fatalf("diff id = %s, want %s", diffID.Hex, want)
	}

	blob, err := os.Open(layer.path)
	if err != nil {
		t.Fatalf("open blob: %v", err)
	}
	defer func() { _ = blob.Close() }()
	size, _ := layer.Size()
	reader, err := estargz.Open(
		io.NewSectionReader(blob, 0, size),
		estargz.WithDecompressors(&zstdchunked.Decompressor{}),
	)
	if err != nil {
		t.Fatalf("estargz.Open: %v", err)
	}
	for _, path := range []string{
		estargz.PrefetchLandmark,
		"etc/ld.so.cache",
		testSSHDPath,
		"opt/conda/lib/python3.11/site-packages/torch/__init__.py",
		"workspace/data.bin",
	} {
		if _, ok := reader.Lookup(path); !ok {
			t.Errorf("TOC missing %q", path)
		}
	}
}

func TestStageLayerZstdChunkedEmptyUpper(t *testing.T) {
	layer, err := stageLayer(Options{UpperDir: t.TempDir()}, CompressionZstdChunked, t.TempDir())
	if err != nil {
		t.Fatalf("stageLayer empty upper: %v", err)
	}
	defer layer.Discard()
	if size, err := layer.Size(); err != nil || size == 0 {
		t.Fatalf("Size = %d (%v), want > 0", size, err)
	}
}

func TestParallelGzipSingleMemberRoundTripAndDeterminism(t *testing.T) {
	const blockSize = 64 << 10
	randomData := make([]byte, blockSize*3+12345)
	if _, err := rand.Read(randomData); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	compressible := bytes.Repeat([]byte("devbox-commit-parallel-gzip-test-line\n"), 8000)

	cases := map[string][]byte{
		"empty":           nil,
		"small":           []byte("hello parallel gzip\n"),
		"exact-two-block": bytes.Repeat([]byte("A"), blockSize*2),
		"compressible":    compressible,
		"incompressible":  randomData,
		"mixed":           append(append([]byte{}, compressible...), randomData...),
	}

	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			compressOnce := func() []byte {
				var out bytes.Buffer
				w := newParallelGzipWriter(&out, flate.DefaultCompression, blockSize, 4)
				// Write in uneven chunks to exercise buffering across boundaries.
				for off := 0; off < len(input); {
					step := min(len(input)-off, 17321)
					n, err := w.Write(input[off : off+step])
					if err != nil || n != step {
						t.Fatalf("Write: n=%d err=%v", n, err)
					}
					off += step
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				// Second Close must be idempotent.
				if err := w.Close(); err != nil {
					t.Fatalf("second Close: %v", err)
				}
				return out.Bytes()
			}

			first := compressOnce()
			second := compressOnce()
			if !bytes.Equal(first, second) {
				t.Fatal("parallelGzipWriter output is not deterministic")
			}

			// Verify single-member RFC 1952 compliance with stdlib compress/gzip Multistream(false).
			zr, err := gzip.NewReader(bytes.NewReader(first))
			if err != nil {
				t.Fatalf("gzip.NewReader: %v", err)
			}
			zr.Multistream(false)
			decoded, err := io.ReadAll(zr)
			if err != nil {
				t.Fatalf("decompress: %v", err)
			}
			if err := zr.Close(); err != nil {
				t.Fatalf("close reader: %v", err)
			}
			if !bytes.Equal(decoded, input) {
				t.Fatalf("decoded len = %d, want %d", len(decoded), len(input))
			}

			// Also verify via newDecompressor (klauspost/compress/gzip).
			dec, err := newDecompressor(bytes.NewReader(first), CompressionGzip)
			if err != nil {
				t.Fatalf("newDecompressor: %v", err)
			}
			decoded2, err := io.ReadAll(dec)
			_ = dec.Close()
			if err != nil || !bytes.Equal(decoded2, input) {
				t.Fatalf("klauspost decompress err=%v len=%d", err, len(decoded2))
			}
		})
	}
}

type failingWriter struct {
	limit int
	n     int
	err   error
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.n+len(p) > f.limit {
		return 0, f.err
	}
	f.n += len(p)
	return len(p), nil
}

func TestParallelGzipPropagatesWriteErrorsWithoutLeak(t *testing.T) {
	wantErr := errors.New("disk full")
	fw := &failingWriter{limit: 64, err: wantErr}
	w := newParallelGzipWriter(fw, flate.DefaultCompression, 32<<10, 4)
	payload := bytes.Repeat([]byte("0123456789abcdef"), 16<<10) // 256 KiB
	_, writeErr := w.Write(payload)
	closeErr := w.Close()
	if !errors.Is(writeErr, wantErr) && !errors.Is(closeErr, wantErr) {
		t.Fatalf("expected %v from Write (%v) or Close (%v)", wantErr, writeErr, closeErr)
	}
}

func TestParallelGzipTinyWriteAvoidsFullBlockAllocation(t *testing.T) {
	var out bytes.Buffer
	w := newParallelGzipWriter(&out, flate.BestSpeed, pgzipBlockSize, 4)
	pgw, ok := w.(*parallelGzipWriter)
	if !ok {
		t.Fatalf("expected *parallelGzipWriter, got %T", w)
	}
	payload := []byte("tiny sync-path payload\n")
	if _, err := pgw.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if cap(pgw.buf) >= pgzipBlockSize {
		t.Fatalf("tiny write allocated %d-byte buffer, want < %d", cap(pgw.buf), pgzipBlockSize)
	}
	if err := pgw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(out.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	decoded, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil || !bytes.Equal(decoded, payload) {
		t.Fatalf("decoded = %q, err = %v", decoded, err)
	}
}
