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
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkCommitScanAndCompress(b *testing.B) {
	upper := b.TempDir()
	// Populate a representative mixed tree: several multi-megabyte files plus
	// hundreds of small source/config files and excluded temp/cache trees.
	largePayload := bytes.Repeat([]byte("import torch\ndef train_step(x): return x * 2 + 1\n"), 64<<10) // ~3 MiB
	smallPayload := []byte("export PATH=/usr/local/bin:$PATH\n# config line\n")

	for i := range 4 {
		dir := filepath.Join(upper, "opt", "app", fmt.Sprintf("shard-%d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "weights.bin"), largePayload, 0o644); err != nil {
			b.Fatalf("write weights: %v", err)
		}
	}
	for i := range 200 {
		dir := filepath.Join(upper, "usr", "local", "lib", "python3.11", fmt.Sprintf("pkg-%02d", i%10))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("mod_%03d.py", i)), smallPayload, 0o644); err != nil {
			b.Fatalf("write module: %v", err)
		}
	}
	// Excluded subtree should be skipped before lstat.
	tmpSub := filepath.Join(upper, "tmp", "scratch")
	if err := os.MkdirAll(tmpSub, 0o755); err != nil {
		b.Fatalf("mkdir tmp: %v", err)
	}
	for i := range 100 {
		if err := os.WriteFile(filepath.Join(tmpSub, fmt.Sprintf("noise-%03d.log", i)), smallPayload, 0o644); err != nil {
			b.Fatalf("write noise: %v", err)
		}
	}

	scratch := b.TempDir()
	for _, compression := range []string{CompressionZstd, CompressionGzip} {
		b.Run(compression, func(b *testing.B) {
			b.ReportAllocs()
			var totalUncompressed int64
			for b.Loop() {
				layer, err := stageLayer(Options{
					UpperDir:          upper,
					CleanPackageCache: true,
				}, compression, scratch)
				if err != nil {
					b.Fatalf("stageLayer(%s): %v", compression, err)
				}
				totalUncompressed = layer.Stats().UncompressedBytes
				layer.Discard()
			}
			b.SetBytes(totalUncompressed)
		})
	}
}

func BenchmarkExcludeMatcher(b *testing.B) {
	matcher, err := compileExcludes([]string{"workspace/scratch/*", "data/**"}, true)
	if err != nil {
		b.Fatalf("compileExcludes: %v", err)
	}
	paths := []string{
		"usr/lib/python3.11/site-packages/torch/lib/libtorch_cpu.so",
		"opt/conda/envs/ml/bin/python",
		"home/alice/project/train.py",
		"home/alice/.ssh/id_ed25519",
		"home/alice/.cache/uv/archive/wheel.whl",
		"tmp/build/out.log",
		testEtcHosts,
		"var/lib/dpkg/status",
	}
	b.ReportAllocs()
	b.ResetTimer()
	var hits int
	for b.Loop() {
		for _, p := range paths {
			if matcher.matched(p) {
				hits++
			}
		}
	}
	if hits == 0 {
		b.Fatal("expected non-zero exclude hits")
	}
}
