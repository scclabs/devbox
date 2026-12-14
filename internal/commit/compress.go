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
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/klauspost/compress/flate"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

// Compression names the layer encodings devbox-commit can produce.
const (
	// CompressionAuto picks CompressionGzip for Docker Schema 2 base manifests
	// (which forbid zstd layers) and CompressionZstd for OCI base manifests.
	CompressionAuto = "auto"
	// CompressionNone writes the tar through unchanged. It exists for tests;
	// registries reject an uncompressed layer whose media type claims gzip.
	CompressionNone = "none"
	// CompressionGzip is the universally accepted encoding.
	CompressionGzip = "gzip"
	// CompressionZstd is smaller and about an order of magnitude faster to
	// compress, and is what containerd and Harbor both accept.
	CompressionZstd = "zstd"
	// CompressionZstdChunked produces a seekable OCI zstd:chunked layer with an
	// embedded eStargz TOC so lazy-pulling snapshotters can fetch files on demand
	// while remaining compatible with standard OCI zstd consumers.
	CompressionZstdChunked = "zstd:chunked"

	pgzipBlockSize = 1 << 20  // 1 MiB per parallel DEFLATE block
	pgzipDictSize  = 32 << 10 // 32 KiB sliding-window preset dictionary
)

// resolveCompression maps CompressionAuto (or empty) to the concrete layer
// encoding compatible with the base manifest format.
func resolveCompression(compression string, docker bool) string {
	switch compression {
	case "", CompressionAuto:
		if docker {
			return CompressionGzip
		}
		return CompressionZstd
	default:
		return compression
	}
}

// layerMediaType reports the OCI media type for a compressed layer. The layer
// format follows the manifest format of the image it is appended to, because a
// Docker schema 2 manifest may only carry docker layer types.
func layerMediaType(compression string, docker bool) (types.MediaType, error) {
	switch compression {
	case CompressionZstd, CompressionZstdChunked:
		// There is no docker zstd layer type; an OCI layer type inside a docker
		// manifest is rejected, which the caller reports as a base image that
		// cannot take a zstd layer.
		return types.OCILayerZStd, nil
	case CompressionGzip:
		if docker {
			return types.DockerLayer, nil
		}
		return types.OCILayer, nil
	case CompressionNone:
		if docker {
			return types.DockerUncompressedLayer, nil
		}
		return types.OCIUncompressedLayer, nil
	default:
		return "", fmt.Errorf("unknown compression %q", compression)
	}
}

// newCompressor wraps w and returns a closer that flushes the stream. The
// returned writer must be closed before the underlying digest is read.
func newCompressor(w io.Writer, compression string) (io.WriteCloser, error) {
	switch compression {
	case CompressionZstd:
		conc := min(max(runtime.GOMAXPROCS(0), 1), 4)
		enc, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(conc))
		if err != nil {
			return nil, fmt.Errorf("create zstd encoder: %w", err)
		}
		return enc, nil
	case CompressionGzip:
		return newParallelGzipWriter(w, flate.DefaultCompression, pgzipBlockSize, runtime.GOMAXPROCS(0)), nil
	case CompressionNone:
		return nopWriteCloser{w}, nil
	default:
		return nil, fmt.Errorf("unknown compression %q", compression)
	}
}

// newDecompressor mirrors newCompressor so a staged layer can be re-read, as
// the v1.Layer contract requires.
func newDecompressor(r io.Reader, compression string) (io.ReadCloser, error) {
	switch compression {
	case CompressionZstd, CompressionZstdChunked:
		dec, err := zstd.NewReader(r)
		if err != nil {
			return nil, fmt.Errorf("create zstd decoder: %w", err)
		}
		return dec.IOReadCloser(), nil
	case CompressionGzip:
		zr, err := gzip.NewReader(r)
		if err != nil {
			return nil, fmt.Errorf("create gzip reader: %w", err)
		}
		return zr, nil
	case CompressionNone:
		return io.NopCloser(r), nil
	default:
		return nil, fmt.Errorf("unknown compression %q", compression)
	}
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// parallelGzipWriter produces a deterministic, single-member RFC 1952 gzip
// stream by compressing independent fixed-size DEFLATE blocks in parallel using
// github.com/klauspost/compress/flate (with 32 KiB sliding-window preset
// dictionaries carried across adjacent blocks) and emitting them in strict
// sequential order. Small streams (< blockSize) compress synchronously without
// spawning goroutines.
type parallelGzipWriter struct {
	dst         io.Writer
	level       int
	blockSize   int
	concurrency int

	crc    uint32
	size   uint32
	closed bool
	err    error

	buf      []byte
	prevTail []byte

	started   bool
	failed    atomic.Bool
	results   chan chan gzipBlockResult
	writerErr chan error
	sem       chan struct{}
	wg        sync.WaitGroup
	flatePool sync.Pool
	bufPool   sync.Pool
}

type gzipBlockResult struct {
	data []byte
	err  error
}

var gzipHeader = [10]byte{0x1f, 0x8b, 0x08, 0x00, 0, 0, 0, 0, 0, 0xff}

func newParallelGzipWriter(w io.Writer, level, blockSize, concurrency int) io.WriteCloser {
	if blockSize <= 0 {
		blockSize = pgzipBlockSize
	}
	if concurrency <= 1 {
		gw, err := gzip.NewWriterLevel(w, level)
		if err == nil {
			return gw
		}
		return gzip.NewWriter(w)
	}
	return &parallelGzipWriter{
		dst:         w,
		level:       level,
		blockSize:   blockSize,
		concurrency: concurrency,
	}
}

func (g *parallelGzipWriter) borrowBuf() []byte {
	if v := g.bufPool.Get(); v != nil {
		if b, ok := v.(*[]byte); ok && cap(*b) >= g.blockSize {
			return (*b)[:0]
		}
	}
	return make([]byte, 0, g.blockSize)
}

func (g *parallelGzipWriter) returnBuf(b []byte) {
	if cap(b) == g.blockSize {
		b = b[:0]
		g.bufPool.Put(&b)
	}
}

func (g *parallelGzipWriter) appendToBuf(src []byte) {
	if g.buf == nil {
		if g.started || len(src) >= g.blockSize {
			g.buf = g.borrowBuf()
		} else {
			initCap := min(g.blockSize, max(len(src), 4<<10))
			g.buf = make([]byte, 0, initCap)
		}
	} else if len(g.buf)+len(src) > cap(g.buf) {
		if cap(g.buf)*2 >= g.blockSize || len(g.buf)+len(src) >= g.blockSize {
			next := g.borrowBuf()
			next = append(next, g.buf...)
			g.buf = next
		}
	}
	g.buf = append(g.buf, src...)
}

func (g *parallelGzipWriter) Write(p []byte) (int, error) {
	if g.closed {
		return 0, errors.New("gzip: write after close")
	}
	if g.err != nil {
		return 0, g.err
	}
	if len(p) == 0 {
		return 0, nil
	}

	g.crc = crc32.Update(g.crc, crc32.IEEETable, p)
	g.size += uint32(len(p))

	total := len(p)
	for len(p) > 0 {
		if g.failed.Load() {
			return total - len(p), g.drainPipelineError()
		}
		space := g.blockSize - len(g.buf)
		take := min(len(p), space)
		g.appendToBuf(p[:take])
		p = p[take:]

		if len(g.buf) == g.blockSize {
			block := g.buf
			g.buf = nil
			dict := g.prevTail
			g.prevTail = copyDictTail(block)
			if err := g.submitBlock(block, dict, false); err != nil {
				g.err = err
				return total - len(p), err
			}
		}
	}
	return total, nil
}

func (g *parallelGzipWriter) startPipeline() error {
	if g.started {
		return nil
	}
	if _, err := g.dst.Write(gzipHeader[:]); err != nil {
		return err
	}
	g.started = true
	g.results = make(chan chan gzipBlockResult, g.concurrency)
	g.sem = make(chan struct{}, g.concurrency)
	g.writerErr = make(chan error, 1)

	go func() {
		var werr error
		for ch := range g.results {
			res := <-ch
			if werr != nil {
				continue
			}
			if res.err != nil {
				werr = res.err
				g.failed.Store(true)
				continue
			}
			if len(res.data) > 0 {
				if _, err := g.dst.Write(res.data); err != nil {
					werr = err
					g.failed.Store(true)
				}
			}
		}
		g.writerErr <- werr
	}()
	return nil
}

func (g *parallelGzipWriter) submitBlock(block, dict []byte, isFinal bool) error {
	if err := g.startPipeline(); err != nil {
		g.returnBuf(block)
		return err
	}
	resCh := make(chan gzipBlockResult, 1)
	g.results <- resCh
	g.sem <- struct{}{}
	g.wg.Add(1)

	go func(in, prev []byte, final bool, out chan<- gzipBlockResult) {
		defer func() {
			g.returnBuf(in)
			<-g.sem
			g.wg.Done()
		}()
		var dst bytes.Buffer
		if len(in) > 0 {
			dst.Grow(len(in)/2 + 64)
		}
		fw, err := g.acquireFlateWriter(&dst, prev)
		if err != nil {
			out <- gzipBlockResult{err: err}
			return
		}
		if len(in) > 0 {
			_, err = fw.Write(in)
		}
		if err == nil {
			if final {
				err = fw.Close()
			} else {
				err = fw.Flush()
			}
		}
		g.releaseFlateWriter(fw)
		out <- gzipBlockResult{data: dst.Bytes(), err: err}
	}(block, dict, isFinal, resCh)
	return nil
}

func (g *parallelGzipWriter) acquireFlateWriter(dst io.Writer, dict []byte) (*flate.Writer, error) {
	if v := g.flatePool.Get(); v != nil {
		fw := v.(*flate.Writer)
		fw.ResetDict(dst, dict)
		return fw, nil
	}
	return flate.NewWriterDict(dst, g.level, dict)
}

func (g *parallelGzipWriter) releaseFlateWriter(fw *flate.Writer) {
	fw.Reset(nil)
	g.flatePool.Put(fw)
}

func (g *parallelGzipWriter) drainPipelineError() error {
	if !g.started || g.closed {
		return g.err
	}
	g.closed = true
	close(g.results)
	werr := <-g.writerErr
	g.wg.Wait()
	if g.err == nil {
		g.err = werr
	}
	return g.err
}

func (g *parallelGzipWriter) Close() error {
	if g.closed {
		return g.err
	}
	if !g.started {
		g.closed = true
		if g.err != nil {
			return g.err
		}
		gw, err := gzip.NewWriterLevel(g.dst, g.level)
		if err != nil {
			g.err = err
			return err
		}
		if len(g.buf) > 0 {
			if _, err := gw.Write(g.buf); err != nil {
				g.err = err
				return err
			}
		}
		g.buf = nil
		if err := gw.Close(); err != nil {
			g.err = err
			return err
		}
		return nil
	}

	tail := g.buf
	g.buf = nil
	dict := g.prevTail
	g.prevTail = nil
	if err := g.submitBlock(tail, dict, true); err != nil {
		g.closed = true
		close(g.results)
		<-g.writerErr
		g.wg.Wait()
		if g.err == nil {
			g.err = err
		}
		return g.err
	}

	g.closed = true
	close(g.results)
	werr := <-g.writerErr
	g.wg.Wait()
	if g.err != nil {
		return g.err
	}
	if werr != nil {
		g.err = werr
		return werr
	}

	var trailer [8]byte
	binary.LittleEndian.PutUint32(trailer[0:4], g.crc)
	binary.LittleEndian.PutUint32(trailer[4:8], g.size)
	if _, err := g.dst.Write(trailer[:]); err != nil {
		g.err = err
		return err
	}
	return nil
}

func copyDictTail(block []byte) []byte {
	if len(block) == 0 {
		return nil
	}
	n := min(len(block), pgzipDictSize)
	tail := make([]byte, n)
	copy(tail, block[len(block)-n:])
	return tail
}
