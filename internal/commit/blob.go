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
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/scclabs/devbox/internal/netutil"
)

// BlobUploader puts a staged blob in the registry before the manifest is
// written.
//
// go-containerregistry v0.20 sends the whole layer in one PATCH. On a real
// increment that is a single request carrying tens of gigabytes and staying
// open for around an hour, which registries behind a reverse proxy cut off
// (a 400 from nginx after ~11 GB in the M4 verification). A caller that knows
// how the registry is reached can hand in an uploader that splits the transfer
// into bounded requests and resumes from whatever the registry acknowledged.
type BlobUploader interface {
	// Upload makes the blob available in repository. It must be idempotent: a
	// blob already present is success, not an error.
	Upload(ctx context.Context, repository string, blob v1.Layer) error
}

// batchBlobUploader is optionally implemented by uploaders (such as
// RegistryUploader) that can share one authenticated transport across all
// layers, attempt cross-repository blob mounts, and upload missing blobs
// concurrently.
type batchBlobUploader interface {
	UploadBlobs(ctx context.Context, repository, mountFromRepo string, layers []v1.Layer) error
}

// ChunkSize is the amount of compressed data one PATCH carries in the default
// uploader.
//
// 64 MiB keeps a request at a few seconds on a slow link, so a proxy timeout
// or a broken connection costs one chunk rather than the whole layer, and it
// stays far below the smallest body limit seen in practice.
const ChunkSize int64 = 64 << 20

const (
	defaultUploadConcurrency  = 4
	maxResumeRetries          = 8
	maxLayerReadRetries       = 4
	defaultReadRetryBackoff   = time.Second
	maxNonSeekableReopenBytes = 256 << 20
)

// RegistryUploader uploads blobs over the OCI distribution protocol in chunks.
type RegistryUploader struct {
	// ChunkSize is the body size of one PATCH; zero means ChunkSize.
	ChunkSize int64
	// Concurrency bounds parallel layer uploads in UploadBlobs; zero means 4.
	Concurrency int
	// Auth is the registry credential. Nil falls back to anonymous auth.
	Auth authn.Authenticator
	// Transport reaches the registry; nil constructs an SSRF-hardened
	// netutil.NewSafeRoundTripper allowing the destination registry host.
	Transport http.RoundTripper
	// NameOptions configure reference parsing of repository.
	NameOptions []name.Option
	// MountFrom optionally names a source repository path on the same registry
	// to attempt cross-repository blob mounts from when Upload is called directly.
	MountFrom string
	// Logf receives progress lines. Nil is silent.
	Logf func(msg string, kv ...any)
	// ReadRetryBackoff sets the initial backoff between retries when opening or
	// reading a remote compressed layer stream fails transiently. Zero defaults
	// to 1s; negative disables sleeping between retries (useful in tests).
	ReadRetryBackoff time.Duration
	// AllowedInternalHosts lists operator-configured internal registry and
	// object-store hosts permitted as upload Location / 307 redirect targets.
	AllowedInternalHosts []string
	// extraAllowedHosts optionally allowlists additional exact host:port targets
	// (used by unit tests that intentionally redirect between two loopback
	// httptest servers without relaxing production AllowLoopback: false).
	extraAllowedHosts []string
}

type uploadSession struct {
	repo       name.Repository
	safeOpts   netutil.SafeTransportOptions
	authClient *http.Client
	anonClient *http.Client
	logMu      sync.Mutex
}

func (s *uploadSession) clientFor(targetURL string) *http.Client {
	if isSameOrigin(s.repo, s.safeOpts, targetURL) {
		return s.authClient
	}
	return s.anonClient
}

// Upload transfers blob to repository in bounded PATCH requests.
func (u *RegistryUploader) Upload(ctx context.Context, repository string, blob v1.Layer) error {
	return u.UploadBlobs(ctx, repository, u.MountFrom, []v1.Layer{blob})
}

// UploadBlobs transfers all unique layers to repository using a single shared
// authenticated transport, attempting cross-repository blob mounts from
// mountFromRepo when non-empty and uploading missing blobs concurrently.
func (u *RegistryUploader) UploadBlobs(
	ctx context.Context, repository, mountFromRepo string, layers []v1.Layer,
) error {
	if len(layers) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	repo, err := name.NewRepository(repository, u.NameOptions...)
	if err != nil {
		return fmt.Errorf("parse destination repository %q: %w", repository, err)
	}

	type layerTask struct {
		idx    int
		layer  v1.Layer
		digest v1.Hash
	}
	seen := make(map[string]struct{}, len(layers))
	tasks := make([]layerTask, 0, len(layers))
	for i, l := range layers {
		digest, derr := l.Digest()
		if derr != nil {
			return fmt.Errorf("read layer %d digest: %w", i, derr)
		}
		key := digest.String()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		tasks = append(tasks, layerTask{idx: i, layer: l, digest: digest})
	}

	sess, effectiveMount, err := u.newSession(ctx, repo, mountFromRepo)
	if err != nil {
		return err
	}

	if len(tasks) == 1 {
		t := tasks[0]
		return u.uploadLayerWithSession(ctx, sess, effectiveMount, t.layer, t.digest)
	}

	workers := u.Concurrency
	if workers <= 0 {
		workers = defaultUploadConcurrency
	}
	workers = min(workers, len(tasks))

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
				if i >= len(tasks) {
					return
				}
				if wctx.Err() != nil {
					return
				}
				t := tasks[i]
				if err := u.uploadLayerWithSession(wctx, sess, effectiveMount, t.layer, t.digest); err != nil {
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

func (u *RegistryUploader) newSession(
	ctx context.Context, repo name.Repository, mountFromRepo string,
) (*uploadSession, string, error) {
	auth := u.Auth
	if auth == nil {
		auth = authn.Anonymous
	}
	safeOpts := safeTransportOptionsForRepo(repo, nameOptionsAllowHTTP(u.NameOptions), u.extraAllowedHosts...)
	if len(u.AllowedInternalHosts) > 0 {
		safeOpts.AllowedInternalHosts = append([]string(nil), u.AllowedInternalHosts...)
	}
	// transport.NewWithContext wraps whatever it is given; a nil inner
	// transport panics on the first request instead of defaulting.
	base := u.Transport
	if base == nil {
		base = netutil.NewSafeRoundTripper(safeOpts)
	}
	if _, alreadyCapped := base.(*metadataCappedTransport); !alreadyCapped {
		base = NewNonHeadCappedTransport(base, MaxRegistryMetadataBytes)
	}

	effectiveMount := strings.Trim(strings.TrimSpace(mountFromRepo), "/")
	if effectiveMount == repo.RepositoryStr() {
		effectiveMount = ""
	}
	scopes := []string{repo.Scope(transport.PushScope)}
	if effectiveMount != "" {
		if srcRepo, err := name.NewRepository(repo.RegistryStr()+"/"+effectiveMount, u.NameOptions...); err == nil {
			scopes = append(scopes, srcRepo.Scope(transport.PullScope))
		} else {
			effectiveMount = ""
		}
	}

	tr, err := transport.NewWithContext(ctx, repo.Registry, auth, base, scopes)
	if err != nil && len(scopes) > 1 {
		// If the token service rejects the additional mount source pull scope,
		// retry with destination push scope only and fall back to chunked upload.
		effectiveMount = ""
		tr, err = transport.NewWithContext(ctx, repo.Registry, auth, base, scopes[:1])
	}
	if err != nil {
		return nil, "", fmt.Errorf("authenticate to %s: %w", repo.RegistryStr(), sanitizeHTTPError(err))
	}

	checkRedirect := netutil.SafeCheckRedirect(safeOpts)
	authClient := &http.Client{Transport: tr, CheckRedirect: checkRedirect}
	// Cross-origin upload URLs (e.g. object-store presigned redirects) must
	// never receive the registry's Authorization header.
	anonClient := &http.Client{Transport: base, CheckRedirect: checkRedirect}
	return &uploadSession{
		repo:       repo,
		safeOpts:   safeOpts,
		authClient: authClient,
		anonClient: anonClient,
	}, effectiveMount, nil
}

func (u *RegistryUploader) uploadLayerWithSession(
	ctx context.Context, sess *uploadSession, mountFrom string, blob v1.Layer, digest v1.Hash,
) error {
	exists, err := u.blobExists(ctx, sess.authClient, sess.repo, sess.safeOpts, digest)
	if err != nil {
		return err
	}
	if exists {
		u.logf(sess, "Layer blob already in the repository",
			"repository", sess.repo.RepositoryStr(), "digest", digest.String())
		return nil
	}

	var location string
	// Newly staged increment layers will never exist in the base repository;
	// only attempt cross-repository mounts for existing/base layers.
	if mountFrom != "" {
		if _, isStaged := blob.(*stagedLayer); !isStaged {
			mounted, loc, mountErr := u.tryMountOrStartUpload(
				ctx, sess.authClient, sess.repo, sess.safeOpts, digest, mountFrom,
			)
			if mountErr != nil {
				return mountErr
			}
			if mounted {
				u.logf(sess, "Mounted layer blob from base repository",
					"repository", sess.repo.RepositoryStr(), "from", mountFrom, "digest", digest.String())
				return nil
			}
			location = loc
		}
	}

	if location == "" {
		var startErr error
		location, startErr = u.startUpload(ctx, sess.authClient, sess.repo, sess.safeOpts)
		if startErr != nil {
			return startErr
		}
	}

	file, err := u.openCompressedWithRetry(ctx, sess, blob, digest)
	if err != nil {
		return fmt.Errorf("read compressed layer: %w", sanitizeHTTPError(err))
	}
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()
	size, err := blob.Size()
	if err != nil {
		return fmt.Errorf("read layer size: %w", err)
	}
	if size < 0 {
		return fmt.Errorf("invalid negative layer size %d", size)
	}

	location, file, err = u.streamLayerChunks(ctx, sess, location, blob, digest, file, size)
	if err != nil {
		return err
	}

	if err := u.commitUpload(ctx, sess.clientFor(location), location, digest); err != nil {
		return err
	}
	// Reporting success without the blob present would let the manifest push
	// fail afterwards with a far less useful message.
	exists, err = u.blobExists(ctx, sess.authClient, sess.repo, sess.safeOpts, digest)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("the registry accepted the upload but does not report blob %s", digest.String())
	}
	return nil
}

func (u *RegistryUploader) retryDelay(attempt int) time.Duration {
	if u.ReadRetryBackoff < 0 {
		return 0
	}
	base := u.ReadRetryBackoff
	if base == 0 {
		base = defaultReadRetryBackoff
	}
	delay := min(base<<min(attempt, 4), 15*time.Second)
	return delay
}

func waitRetryBackoff(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func isRetryableLayerReadError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if diagErr, ok := errors.AsType[*transport.Error](err); ok {
		switch diagErr.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusBadRequest:
			return false
		case http.StatusTooManyRequests, http.StatusRequestTimeout,
			http.StatusInternalServerError, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"timeout",
		"temporary",
		"connection reset",
		"broken pipe",
		"unexpected eof",
		"stream error",
		"client connection lost",
		"tls handshake",
		"http2:",
		"502", "503", "504", "429",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func (u *RegistryUploader) openCompressedWithRetry(
	ctx context.Context, sess *uploadSession, blob v1.Layer, digest v1.Hash,
) (io.ReadCloser, error) {
	var lastErr error
	for attempt := range maxLayerReadRetries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rc, err := blob.Compressed()
		if err == nil {
			return rc, nil
		}
		lastErr = err
		if !isRetryableLayerReadError(err) || attempt+1 >= maxLayerReadRetries {
			return nil, err
		}
		u.logf(sess, "Retrying upstream layer stream open",
			"digest", digest.String(), "attempt", attempt+1, "err", sanitizeHTTPError(err).Error())
		if waitErr := waitRetryBackoff(ctx, u.retryDelay(attempt)); waitErr != nil {
			return nil, waitErr
		}
	}
	return nil, lastErr
}

func (u *RegistryUploader) reopenCompressedAtOffset(
	ctx context.Context, sess *uploadSession, blob v1.Layer, digest v1.Hash, offset int64,
) (io.ReadCloser, error) {
	rc, err := u.openCompressedWithRetry(ctx, sess, blob, digest)
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		if _, err := io.CopyN(io.Discard, rc, offset); err != nil {
			_ = rc.Close()
			return nil, err
		}
	}
	return rc, nil
}

func (u *RegistryUploader) readChunkWithRetry(
	ctx context.Context, sess *uploadSession, blob v1.Layer, digest v1.Hash,
	file io.ReadCloser, seeker io.ReadSeeker, offset int64, buf []byte,
) (int, io.ReadCloser, io.ReadSeeker, error) {
	for attempt := range maxLayerReadRetries {
		n, readErr := io.ReadFull(file, buf)
		if readErr == nil || (readErr == io.ErrUnexpectedEOF && n == len(buf)) {
			return n, file, seeker, nil
		}
		// Callers always clamp len(buf) = min(chunkSize, size-offset) > 0, so
		// both io.EOF (0 bytes at a chunk boundary) and io.ErrUnexpectedEOF
		// indicate a premature upstream close and are retried up to
		// maxLayerReadRetries before reporting a short read.
		if !isRetryableLayerReadError(readErr) || attempt+1 >= maxLayerReadRetries {
			return n, file, seeker, readErr
		}
		if seeker != nil {
			if _, seekErr := seeker.Seek(offset, io.SeekStart); seekErr != nil {
				return n, file, seeker, readErr
			}
		} else {
			if offset > maxNonSeekableReopenBytes {
				return n, file, seeker, readErr
			}
			u.logf(sess, "Retrying upstream layer stream read",
				"digest", digest.String(), "offset", offset, "attempt", attempt+1,
				"err", sanitizeHTTPError(readErr).Error())
			if waitErr := waitRetryBackoff(ctx, u.retryDelay(attempt)); waitErr != nil {
				return n, file, seeker, waitErr
			}
			_ = file.Close()
			reopened, reopenErr := u.reopenCompressedAtOffset(ctx, sess, blob, digest, offset)
			if reopenErr != nil {
				return n, nil, nil, reopenErr
			}
			if ctx.Err() != nil {
				_ = reopened.Close()
				return n, nil, nil, ctx.Err()
			}
			file = reopened
			seeker, _ = file.(io.ReadSeeker)
		}
	}
	return 0, file, seeker, io.ErrUnexpectedEOF
}

func (u *RegistryUploader) streamLayerChunks(
	ctx context.Context, sess *uploadSession, location string, blob v1.Layer, digest v1.Hash,
	file io.ReadCloser, size int64,
) (string, io.ReadCloser, error) {
	if size == 0 {
		return location, file, nil
	}

	// Layers may come from a non-seekable reader (e.g. a remote stream), so
	// seeking is optional: the normal path only reads forward and keeps the
	// chunk it just sent in memory.
	seeker, _ := file.(io.ReadSeeker)

	chunkSize := u.ChunkSize
	if chunkSize <= 0 {
		chunkSize = ChunkSize
	}

	// For multi-chunk non-seekable remote streams, overlap reading chunk N+1
	// from upstream with PATCHing chunk N to the destination registry using
	// two bounded buffers so network download and upload run in parallel.
	if seeker == nil && size > chunkSize {
		return u.streamNonSeekablePipelined(ctx, sess, location, blob, digest, file, size, chunkSize)
	}

	// Size the chunk buffer to min(chunkSize, size) so small layers never
	// allocate a 64 MiB buffer.
	buf := make([]byte, min(chunkSize, size))

	var sent int64
	var seekBackRetries int
	for sent < size {
		want := min(chunkSize, size-sent)
		var n int
		var readErr error
		n, file, seeker, readErr = u.readChunkWithRetry(ctx, sess, blob, digest, file, seeker, sent, buf[:want])
		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				return "", file, fmt.Errorf("short read on layer: read %d of %d bytes", sent+int64(n), size)
			}
			return "", file, fmt.Errorf("read the staged layer at %d: %w", sent, sanitizeHTTPError(readErr))
		}
		if n == 0 {
			break
		}
		start := sent
		end := start + int64(n)

		var err error
		location, sent, seekBackRetries, err = u.sendOrResumeChunk(
			ctx, sess, location, buf[:n], start, end, size, seeker, seekBackRetries,
		)
		if err != nil {
			return "", file, err
		}
	}
	if sent != size {
		return "", file, fmt.Errorf("short read on layer: read %d of %d bytes", sent, size)
	}
	return location, file, nil
}

func (u *RegistryUploader) streamNonSeekablePipelined(
	ctx context.Context, sess *uploadSession, location string, blob v1.Layer, digest v1.Hash,
	file io.ReadCloser, size, chunkSize int64,
) (string, io.ReadCloser, error) {
	type prefetchedChunk struct {
		buf []byte
		n   int
		err error
	}
	readCtx, cancelRead := context.WithCancel(ctx)
	freeBufs := make(chan []byte, 2)
	freeBufs <- make([]byte, chunkSize)
	freeBufs <- make([]byte, chunkSize)
	ready := make(chan prefetchedChunk, 1)

	var fileMu sync.Mutex
	readerFile := file
	setReaderFile := func(f io.ReadCloser) {
		fileMu.Lock()
		readerFile = f
		fileMu.Unlock()
	}
	getReaderFile := func() io.ReadCloser {
		fileMu.Lock()
		defer fileMu.Unlock()
		return readerFile
	}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(ready)
		var readOffset int64
		for readOffset < size {
			var buf []byte
			select {
			case <-readCtx.Done():
				return
			case buf = <-freeBufs:
			}
			want := min(chunkSize, size-readOffset)
			cur := getReaderFile()
			n, nextFile, _, readErr := u.readChunkWithRetry(
				readCtx, sess, blob, digest, cur, nil, readOffset, buf[:want],
			)
			setReaderFile(nextFile)
			if readErr != nil {
				var wrapped error
				if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
					wrapped = fmt.Errorf("short read on layer: read %d of %d bytes", readOffset+int64(n), size)
				} else {
					wrapped = fmt.Errorf("read the staged layer at %d: %w", readOffset, sanitizeHTTPError(readErr))
				}
				select {
				case ready <- prefetchedChunk{buf: buf, n: n, err: wrapped}:
				case <-readCtx.Done():
				}
				return
			}
			if n == 0 {
				return
			}
			readOffset += int64(n)
			select {
			case ready <- prefetchedChunk{buf: buf, n: n}:
			case <-readCtx.Done():
				return
			}
		}
	}()

	finishReader := func(abort bool) io.ReadCloser {
		cancelRead()
		if abort {
			// Close the active non-seekable reader so any blocked io.ReadFull
			// on a stalled upstream HTTP body unblocks immediately.
			if cur := getReaderFile(); cur != nil {
				_ = cur.Close()
			}
		}
		<-readerDone
		return getReaderFile()
	}

	var sent int64
	for chunk := range ready {
		if chunk.err != nil {
			return "", finishReader(true), chunk.err
		}
		start := sent
		end := start + int64(chunk.n)
		var err error
		location, sent, _, err = u.sendOrResumeChunk(
			ctx, sess, location, chunk.buf[:chunk.n], start, end, size, nil, 0,
		)
		if err != nil {
			return "", finishReader(true), err
		}
		select {
		case freeBufs <- chunk.buf:
		case <-readCtx.Done():
		}
	}
	finalFile := finishReader(false)
	if err := ctx.Err(); err != nil {
		return "", finalFile, err
	}
	if sent != size {
		return "", finalFile, fmt.Errorf("short read on layer: read %d of %d bytes", sent, size)
	}
	return location, finalFile, nil
}

func (u *RegistryUploader) sendOrResumeChunk(
	ctx context.Context, sess *uploadSession, location string, chunk []byte,
	start, end, size int64, seeker io.ReadSeeker, seekBackRetries int,
) (string, int64, int, error) {
	sent := end
	// next is only adopted on success: a failed PATCH returns no location,
	// and the session from before it is what a resume has to talk to.
	next, err := u.patchChunk(ctx, sess.clientFor(location), sess.repo, sess.safeOpts, location, chunk, start, end)
	if err == nil {
		location = next
		u.logf(sess, "Uploaded layer chunk", "offset", sent, "total", size)
		return location, sent, seekBackRetries, nil
	}

	// A cut connection is the failure this design exists for: ask the
	// registry how much it kept and continue from there instead of
	// throwing away everything already sent.
	resumed, nextLoc, resumeErr := u.resumeAt(ctx, sess.clientFor(location), sess.repo, sess.safeOpts, location)
	if resumeErr != nil {
		return "", sent, seekBackRetries, fmt.Errorf("%w (and the upload offset could not be recovered: %v)", err, resumeErr)
	}
	location = nextLoc
	u.logf(sess, "Resuming the layer upload", "offset", resumed, "total", size)

	switch {
	case resumed == sent:
		// It stored the chunk; only the answer was lost.
	case resumed > sent:
		return "", sent, seekBackRetries, fmt.Errorf("the registry reports %d bytes of a %d-byte layer, past the %d sent",
			resumed, size, sent)
	case resumed >= start:
		// It kept part (or none, when resumed == start) of this chunk.
		// The rest is still in chunk, so resend from there rather than
		// re-reading the layer.
		resend, resendErr := u.patchChunk(
			ctx, sess.clientFor(location), sess.repo, sess.safeOpts,
			location, chunk[resumed-start:], resumed, sent,
		)
		if resendErr != nil {
			return "", sent, seekBackRetries, resendErr
		}
		location = resend
	default:
		// It kept less than this chunk started with, so those bytes have
		// already been read past and only a seekable layer can supply them.
		seekBackRetries++
		if seekBackRetries > maxResumeRetries {
			return "", sent, seekBackRetries, fmt.Errorf("%w (exceeded maximum resume retries %d)", err, maxResumeRetries)
		}
		if seeker == nil {
			return "", sent, seekBackRetries, fmt.Errorf("%w (and the upload can only be resumed at byte %d, behind a layer that cannot seek)",
				err, resumed)
		}
		if _, seekErr := seeker.Seek(resumed, io.SeekStart); seekErr != nil {
			return "", sent, seekBackRetries, fmt.Errorf("seek the staged layer to %d: %w", resumed, seekErr)
		}
		sent = resumed
	}
	return location, sent, seekBackRetries, nil
}

// blobExists asks the registry whether the digest is already stored.
func (u *RegistryUploader) blobExists(
	ctx context.Context, client *http.Client, repo name.Repository, safeOpts netutil.SafeTransportOptions, digest v1.Hash,
) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead,
		u.url(repo, safeOpts, fmt.Sprintf("/v2/%s/blobs/%s", repo.RepositoryStr(), digest.String())), nil)
	if err != nil {
		return false, sanitizeHTTPError(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("check blob %s: %w", digest.String(), sanitizeHTTPError(err))
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, sanitizeHTTPError(transport.CheckError(resp, http.StatusOK, http.StatusNotFound))
	}
}

// tryMountOrStartUpload issues POST /v2/<dest>/blobs/uploads/?mount=<digest>&from=<src>.
// On 201 Created, the blob was mounted with zero bytes transferred.
// On 202 Accepted, the registry opened a regular upload session whose Location
// is returned so the caller streams chunks without a second POST.
// On non-201/202 responses (e.g. registries that reject mount query parameters),
// it returns (false, "", nil) so the caller falls back to a plain startUpload.
func (u *RegistryUploader) tryMountOrStartUpload(
	ctx context.Context, client *http.Client, repo name.Repository,
	safeOpts netutil.SafeTransportOptions, digest v1.Hash, fromRepo string,
) (mounted bool, location string, err error) {
	q := url.Values{}
	q.Set("mount", digest.String())
	q.Set("from", fromRepo)
	target := u.url(repo, safeOpts, fmt.Sprintf("/v2/%s/blobs/uploads/?%s", repo.RepositoryStr(), q.Encode()))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
	if err != nil {
		return false, "", sanitizeHTTPError(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, "", fmt.Errorf("mount blob %s: %w", digest.String(), sanitizeHTTPError(err))
	}
	defer drain(resp)

	switch resp.StatusCode {
	case http.StatusCreated:
		return true, "", nil
	case http.StatusAccepted:
		loc, locErr := nextLocation(repo, safeOpts, resp)
		if locErr != nil {
			return false, "", fmt.Errorf("start the layer upload: %w", locErr)
		}
		return false, loc, nil
	default:
		// Fall back to a plain upload session without mount parameters.
		return false, "", nil
	}
}

// startUpload opens an upload session and returns its location.
func (u *RegistryUploader) startUpload(
	ctx context.Context, client *http.Client, repo name.Repository, safeOpts netutil.SafeTransportOptions,
) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		u.url(repo, safeOpts, fmt.Sprintf("/v2/%s/blobs/uploads/", repo.RepositoryStr())), nil)
	if err != nil {
		return "", sanitizeHTTPError(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("start the layer upload: %w", sanitizeHTTPError(err))
	}
	defer drain(resp)
	if err := transport.CheckError(resp, http.StatusAccepted); err != nil {
		return "", fmt.Errorf("start the layer upload: %w", sanitizeHTTPError(err))
	}
	location, err := nextLocation(repo, safeOpts, resp)
	if err != nil {
		return "", fmt.Errorf("start the layer upload: %w", err)
	}
	return location, nil
}

// patchChunk sends chunk as bytes [start,end) and returns the location for the
// next one.
func (u *RegistryUploader) patchChunk(
	ctx context.Context, client *http.Client, repo name.Repository, safeOpts netutil.SafeTransportOptions,
	location string, chunk []byte, start, end int64,
) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, location, bytes.NewReader(chunk))
	if err != nil {
		return "", fmt.Errorf("build chunk upload request for %q: %w", netutil.SanitizeURL(location), sanitizeHTTPError(err))
	}
	req.ContentLength = int64(len(chunk))
	// Content-Range is what lets the registry place the bytes when several
	// chunks arrive, and what makes a resumed upload continue rather than
	// restart.
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Range", fmt.Sprintf("%d-%d", start, end-1))

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload bytes %d-%d: %w", start, end-1, sanitizeHTTPError(err))
	}
	defer drain(resp)
	if err := transport.CheckError(resp, http.StatusAccepted, http.StatusNoContent); err != nil {
		return "", fmt.Errorf("upload bytes %d-%d: %w", start, end-1, sanitizeHTTPError(err))
	}
	return locationOf(repo, safeOpts, resp, location)
}

// resumeAt asks the registry how far the upload got and returns the next byte
// offset together with any rotated session Location header. Distribution
// answers GET on the session with a Range header of the bytes it holds; an
// empty 0-byte session is reported as "0-0", which must resume at offset 0.
func (u *RegistryUploader) resumeAt(
	ctx context.Context, client *http.Client, repo name.Repository, safeOpts netutil.SafeTransportOptions,
	location string,
) (int64, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return 0, "", fmt.Errorf("build resume request for %q: %w", netutil.SanitizeURL(location), sanitizeHTTPError(err))
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", sanitizeHTTPError(err)
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("the registry answered %d when asked for the upload offset", resp.StatusCode)
	}
	nextLoc, err := locationOf(repo, safeOpts, resp, location)
	if err != nil {
		return 0, "", err
	}
	// "0-<last byte>" or "0-0" for an empty session; ignore a unit prefix.
	value := strings.TrimSpace(resp.Header.Get("Range"))
	if _, rest, found := strings.Cut(value, "="); found {
		value = strings.TrimSpace(rest)
	}
	start, end, found := strings.Cut(value, "-")
	if !found {
		return 0, "", fmt.Errorf("the registry reported no upload range (%q)", value)
	}
	first, err := strconv.ParseInt(strings.TrimSpace(start), 10, 64)
	if err != nil {
		return 0, "", fmt.Errorf("parse the upload range start %q: %w", start, err)
	}
	last, err := strconv.ParseInt(strings.TrimSpace(end), 10, 64)
	if err != nil {
		return 0, "", fmt.Errorf("parse the upload range end %q: %w", end, err)
	}
	if first < 0 {
		return 0, "", fmt.Errorf("negative upload range start %d", first)
	}
	if last < first || (first == 0 && last == 0) {
		return 0, nextLoc, nil
	}
	return last + 1, nextLoc, nil
}

// commitUpload closes the session with the layer digest.
func (u *RegistryUploader) commitUpload(
	ctx context.Context, client *http.Client, location string, digest v1.Hash,
) error {
	parsed, err := url.Parse(location)
	if err != nil {
		return fmt.Errorf("parse the upload location %q: %w", netutil.SanitizeURL(location), sanitizeHTTPError(err))
	}
	query := parsed.Query()
	query.Set("digest", digest.String())
	parsed.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, parsed.String(), nil)
	if err != nil {
		return fmt.Errorf("build commit upload request for %q: %w", netutil.SanitizeURL(location), sanitizeHTTPError(err))
	}
	req.ContentLength = 0
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("finish the layer upload: %w", sanitizeHTTPError(err))
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("finish the layer upload: %w",
			sanitizeHTTPError(transport.CheckError(resp, http.StatusCreated)))
	}
	return nil
}

// url joins the registry base, the location path and the repository.
func (u *RegistryUploader) url(repo name.Repository, safeOpts netutil.SafeTransportOptions, reqPath string) string {
	return fmt.Sprintf("%s://%s%s", repoScheme(repo, safeOpts), repo.RegistryStr(), reqPath)
}

func repoScheme(repo name.Repository, safeOpts netutil.SafeTransportOptions) string {
	if safeOpts.RequireHTTPS {
		return "https"
	}
	return repo.Scheme()
}

// logf writes one progress line when a logger was supplied.
func (u *RegistryUploader) logf(sess *uploadSession, msg string, kv ...any) {
	if u.Logf == nil {
		return
	}
	if sess != nil {
		sess.logMu.Lock()
		defer sess.logMu.Unlock()
	}
	u.Logf(msg, kv...)
}

// locationOf resolves the Location header of a chunk or status response,
// keeping fallback when the header is absent.
//
// Registries are allowed to answer with a path relative to the registry root,
// which Harbor does on every PATCH. Keeping that verbatim would leave the next
// request with no scheme at all, so it is resolved here rather than assumed
// absolute.
func locationOf(
	repo name.Repository, safeOpts netutil.SafeTransportOptions, resp *http.Response, fallback string,
) (string, error) {
	location := resp.Header.Get("Location")
	if location == "" {
		return fallback, nil
	}
	resolved, err := absoluteWithOpts(repo, safeOpts, location)
	if err != nil {
		return "", fmt.Errorf("parse the upload location %q: %w", netutil.SanitizeURL(location), err)
	}
	return resolved, nil
}

// nextLocation resolves the Location header of a session start.
func nextLocation(repo name.Repository, safeOpts netutil.SafeTransportOptions, resp *http.Response) (string, error) {
	location := resp.Header.Get("Location")
	if location == "" {
		return "", fmt.Errorf("the registry returned no upload location")
	}
	return absoluteWithOpts(repo, safeOpts, location)
}

// absolute resolves a location against the registry base and validates it
// against SSRF and HTTPS-downgrade protections.
func absolute(repo name.Repository, plainHTTP bool, location string) (string, error) {
	return absoluteWithOpts(repo, safeTransportOptionsForRepo(repo, plainHTTP), location)
}

func absoluteWithOpts(repo name.Repository, safeOpts netutil.SafeTransportOptions, location string) (string, error) {
	parsed, err := url.Parse(location)
	if err != nil {
		return "", fmt.Errorf("invalid upload location %q: %w", netutil.SanitizeURL(location), sanitizeHTTPError(err))
	}
	base, err := url.Parse(fmt.Sprintf("%s://%s", repoScheme(repo, safeOpts), repo.RegistryStr()))
	if err != nil {
		return "", sanitizeHTTPError(err)
	}
	resolved := base.ResolveReference(parsed)
	if err := netutil.ValidateTargetURL(resolved.String(), safeOpts); err != nil {
		return "", err
	}
	return resolved.String(), nil
}

func nameOptionsAllowHTTP(opts []name.Option) bool {
	if len(opts) == 0 {
		return false
	}
	probe, err := name.NewRegistry("probe.example.invalid", opts...)
	return err == nil && strings.EqualFold(probe.Scheme(), "http")
}

func safeTransportOptionsForRepo(
	repo name.Repository, plainHTTP bool, extraAllowedHosts ...string,
) netutil.SafeTransportOptions {
	host := repo.RegistryStr()
	allowed := make([]string, 0, 1+len(extraAllowedHosts))
	allowed = append(allowed, host)
	for _, extra := range extraAllowedHosts {
		if extra != "" {
			allowed = append(allowed, extra)
		}
	}
	return netutil.SafeTransportOptions{
		AllowedHosts:  allowed,
		AllowLoopback: false,
		RequireHTTPS:  !plainHTTP && !netutil.IsLoopbackHost(host),
	}
}

func validateUploadTarget(repo name.Repository, plainHTTP bool, target *url.URL) error {
	if target == nil {
		return errors.New("empty upload target URL")
	}
	return netutil.ValidateTargetURL(target.String(), safeTransportOptionsForRepo(repo, plainHTTP))
}

func isSameOrigin(repo name.Repository, safeOpts netutil.SafeTransportOptions, targetURL string) bool {
	parsed, err := url.Parse(targetURL)
	if err != nil {
		return false
	}
	scheme := repoScheme(repo, safeOpts)
	if !strings.EqualFold(parsed.Scheme, scheme) {
		return false
	}
	baseURL, err := url.Parse(fmt.Sprintf("%s://%s", scheme, repo.RegistryStr()))
	if err != nil {
		return false
	}
	return normalizedHostPort(parsed) == normalizedHostPort(baseURL)
}

func normalizedHostPort(u *url.URL) string {
	host := strings.ToLower(strings.TrimRight(u.Hostname(), "."))
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return net.JoinHostPort(host, port)
}

const maxDiagnosticMessageBytes = 512

// sanitizeHTTPError strips embedded userinfo, query parameters (such as S3/OSS
// presigned credentials), fragments, and raw error response bodies from
// *url.Error and *transport.Error values before they are returned or written to
// /dev/termination-log.
func sanitizeHTTPError(err error) error {
	if err == nil {
		return nil
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		cp := *urlErr
		cp.URL = netutil.SanitizeURL(cp.URL)
		if cp.Err != nil {
			cp.Err = sanitizeHTTPError(cp.Err)
		}
		return &cp
	}
	if trErr, ok := errors.AsType[*transport.Error](err); ok {
		var reqCopy *http.Request
		if trErr.Request != nil {
			rc := *trErr.Request
			rc.Header = nil
			if trErr.Request.URL != nil {
				sanitized := netutil.SanitizeURL(trErr.Request.URL.String())
				if cleanURL, parseErr := url.Parse(sanitized); parseErr == nil {
					rc.URL = cleanURL
				} else {
					rc.URL = &url.URL{Opaque: sanitized}
				}
			}
			reqCopy = &rc
		}
		// Build a fresh transport.Error without rawBody so S3/GCS/OSS XML error
		// bodies echoing presigned query parameters or signing strings never
		// leak into logs or /dev/termination-log.
		return &transport.Error{
			Errors:     sanitizeDiagnostics(trErr.Errors),
			StatusCode: trErr.StatusCode,
			Request:    reqCopy,
		}
	}
	return err
}

func sanitizeDiagnostics(diags []transport.Diagnostic) []transport.Diagnostic {
	if len(diags) == 0 {
		return nil
	}
	out := make([]transport.Diagnostic, len(diags))
	for i, d := range diags {
		if len(d.Message) > maxDiagnosticMessageBytes {
			d.Message = d.Message[:maxDiagnosticMessageBytes] + "...(truncated)"
		}
		d.Detail = nil
		out[i] = d
	}
	return out
}

// drain closes the body after reading nothing of interest.
func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
}
