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

// Package commit turns the OverlayFS upper/ directory of a DevBox root disk
// into an OCI image layer.
//
// upper/ is already a file system diff against the base image, but OverlayFS
// records deletions and directory replacement in ways the OCI layer format does
// not understand: a deleted file is a 0:0 character device and a replaced
// directory carries the overlay.opaque xattr. The scanner rewrites both into
// whiteout entries before anything reaches the tar stream.
package commit

import (
	"archive/tar"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// WhiteoutPrefix marks a deleted entry in an OCI layer, as in .wh.<name>.
const WhiteoutPrefix = ".wh."

// OpaqueMarker replaces every lower entry of its directory, as in
// .wh..wh..opq. The name is what containerd and docker unpack; the kernel
// itself uses the overlay.opaque xattr.
const OpaqueMarker = ".wh..wh..opq"

// whiteoutMode is what the runtime expects of a whiteout entry.
const whiteoutMode fs.FileMode = 0o600

const (
	// maxWalkEntries bounds the number of entries scanned in a single layer
	// build to protect against inode-flood DoS.
	maxWalkEntries = 1 << 21 // 2M entries
	// maxUncompressedBytes bounds total regular file payload bytes packaged
	// into a single layer to protect against sparse-file / disk-fill DoS.
	maxUncompressedBytes int64 = 256 << 30 // 256 GiB

	copyBufferSize = 1 << 20 // 1 MiB reusable copy buffer
	fileBufferSize = 4 << 20 // 4 MiB scratch file writer buffer

	paxSchilyXattrPrefix = "SCHILY.xattr."
	maxTopDirs           = 5
)

// DirUsage summarizes regular file payload bytes grouped under a directory
// bucket (up to two path components deep, e.g. "/opt/conda" or "/workspace").
type DirUsage struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// Options configures one scan.
type Options struct {
	// UpperDir is the directory to package, normally <root>/upper. It is
	// ignored when Source is set.
	UpperDir string
	// Source overrides UpperDir, e.g. with an ext4 image source.
	Source Source
	// OpaqueDirs lists directories whose lower content must be hidden. It is
	// the snapshot devbox-init wrote while it still held CAP_SYS_ADMIN; an
	// unprivileged process cannot read trusted.overlay.opaque itself.
	OpaqueDirs []string
	// ExcludePaths are extra globs to skip, relative to the layer root.
	ExcludePaths []string
	// CleanPackageCache drops downloaded package archives and pip caches.
	CleanPackageCache bool
}

// Stats summarizes what the scan wrote.
type Stats struct {
	// Files is the number of regular entries and symlinks written.
	Files int `json:"files"`
	// Whiteouts is the number of deleted entries represented.
	Whiteouts int `json:"whiteouts"`
	// OpaqueDirs is the number of directory replacements represented.
	OpaqueDirs int `json:"opaqueDirs"`
	// Hardlinks is the number of entries written as links to an earlier path.
	Hardlinks int `json:"hardlinks"`
	// Skipped is the number of paths dropped by an exclude rule.
	Skipped int `json:"skipped"`
	// UncompressedBytes is the sum of regular file bytes packaged into the layer.
	UncompressedBytes int64 `json:"uncompressedBytes,omitempty"`
	// ModelCacheBytes is the sum of regular file bytes detected under common
	// ML model cache directories (HuggingFace, ModelScope, Torch Hub).
	ModelCacheBytes int64 `json:"modelCacheBytes,omitempty"`
	// TopDirs lists the largest directory buckets by regular file bytes in the
	// packaged layer (up to 5 entries, sorted descending by Bytes).
	TopDirs []DirUsage `json:"topDirs,omitempty"`
}

type writeLimits struct {
	maxEntries int
	maxBytes   int64
}

var defaultWriteLimits = writeLimits{
	maxEntries: maxWalkEntries,
	maxBytes:   maxUncompressedBytes,
}

// WriteLayer streams upper/ as an uncompressed OCI layer into w.
//
// Entries are streamed in lexical walk order so repeated commits of an
// unchanged disk produce identical tar streams. Real numeric UID/GID ownership
// and safe extended attributes are preserved, while setuid/setgid bits are
// stripped from non-root entries.
func WriteLayer(w io.Writer, opts Options) (Stats, error) {
	stats, _, err := writeLayer(w, opts, false)
	return stats, err
}

func writeLayer(w io.Writer, opts Options, collectKeptFiles bool) (Stats, []string, error) {
	return writeLayerWithLimits(w, opts, collectKeptFiles, defaultWriteLimits)
}

func writeLayerWithLimits(w io.Writer, opts Options, collectKeptFiles bool, limits writeLimits) (Stats, []string, error) {
	var stats Stats
	src := opts.Source
	var closeSrc func()
	if src == nil {
		if opts.UpperDir == "" {
			return stats, nil, errors.New("upper dir is required")
		}
		dir, err := OpenDirSource(opts.UpperDir)
		if err != nil {
			return stats, nil, err
		}
		src = dir
		closeSrc = func() { _ = dir.Close() }
	} else if dir, ok := src.(*DirSource); ok && dir.handle == nil {
		if err := dir.Check(); err != nil {
			return stats, nil, err
		}
		if err := dir.open(); err != nil {
			return stats, nil, fmt.Errorf("open upper dir %s: %w", dir.Root, err)
		}
		closeSrc = func() { _ = dir.Close() }
	}
	if closeSrc != nil {
		defer closeSrc()
	}

	excludes, err := compileExcludes(opts.ExcludePaths, opts.CleanPackageCache)
	if err != nil {
		return stats, nil, err
	}
	opaque, err := normalizeOpaqueDirs(opts.OpaqueDirs)
	if err != nil {
		return stats, nil, err
	}

	tw := tar.NewWriter(w)
	// Close runs twice by design: the explicit call below reports a write error
	// the caller can act on, while this one still terminates the archive when
	// a writeEntry error returns early. tar.Writer treats the second Close as a
	// no-op, so its error carries no information.
	defer func() { _ = tw.Close() }()

	lw := &layerWriter{
		tw:             tw,
		src:            src,
		opaque:         opaque,
		hardlinks:      make(map[uint64]string),
		excludedInodes: make(map[uint64]struct{}),
		stats:          &stats,
		limits:         limits,
		collectAll:     collectKeptFiles,
	}

	// Pre-collect inodes of excluded regular files (including inside excluded
	// credential directories) BEFORE streaming any tar entries. This prevents
	// hardlinks to excluded secrets from leaking regardless of DirSource vs
	// Ext4Source, lexical path order, or directory SkipDir pruning.
	if err := collectExcludedInodes(src, excludes, lw.excludedInodes, limits.maxEntries); err != nil {
		return stats, nil, err
	}

	var walked int
	checkEntryLimit := func() error {
		walked++
		if limits.maxEntries > 0 && walked > limits.maxEntries {
			return fmt.Errorf("layer entry count exceeds maximum allowed (%d)", limits.maxEntries)
		}
		return nil
	}

	var walkErr error
	if fw, ok := src.(filteredWalker); ok {
		walkErr = fw.WalkFiltered(
			func(rel string, typ fs.FileMode) (bool, bool) {
				if !excludes.matched(rel) {
					return false, false
				}
				return true, typ.IsDir() && excludes.shouldSkipDir(rel)
			},
			func(string) error {
				stats.Skipped++
				return checkEntryLimit()
			},
			func(rel string, info fs.FileInfo) error {
				if err := checkEntryLimit(); err != nil {
					return err
				}
				return lw.writeEntry(entry{rel: rel, info: info})
			},
		)
	} else {
		walkErr = src.Walk(func(rel string, info fs.FileInfo) error {
			if excludes.matched(rel) {
				stats.Skipped++
				if info != nil && info.Mode().IsRegular() {
					if ino, ok := src.Inode(info); ok {
						lw.excludedInodes[ino] = struct{}{}
					}
				}
				if err := checkEntryLimit(); err != nil {
					return err
				}
				if info.IsDir() && excludes.shouldSkipDir(rel) {
					return fs.SkipDir
				}
				return nil
			}
			if err := checkEntryLimit(); err != nil {
				return err
			}
			return lw.writeEntry(entry{rel: rel, info: info})
		})
	}
	if walkErr != nil {
		return stats, nil, walkErr
	}

	if err := tw.Close(); err != nil {
		return stats, nil, fmt.Errorf("close tar stream: %w", err)
	}
	stats.TopDirs = summarizeTopDirs(lw.dirBytes, maxTopDirs)
	return stats, lw.keptFiles, nil
}

// collectExcludedInodes performs a metadata-only pre-pass over src to record
// the inode numbers of all excluded regular files (descending into excluded
// directories such as .kube, .aws, .azure, .config/gcloud, and run/secrets).
// This guarantees hardlinks pointing to excluded secrets are never packaged
// regardless of DirSource vs Ext4Source or lexical walk order.
func collectExcludedInodes(src Source, excludes *excludeMatcher, out map[uint64]struct{}, maxEntries int) error {
	if src == nil || excludes == nil || out == nil {
		return nil
	}
	var (
		walked           int
		excludedPrefixes []string
	)
	return src.Walk(func(rel string, info fs.FileInfo) error {
		if info == nil {
			return nil
		}
		walked++
		if maxEntries > 0 && walked > maxEntries {
			return fmt.Errorf("layer entry count exceeds maximum allowed (%d)", maxEntries)
		}
		for len(excludedPrefixes) > 0 && !strings.HasPrefix(rel, excludedPrefixes[len(excludedPrefixes)-1]) {
			excludedPrefixes = excludedPrefixes[:len(excludedPrefixes)-1]
		}
		underExcludedDir := len(excludedPrefixes) > 0
		if !underExcludedDir && !excludes.matched(rel) {
			return nil
		}
		if info.Mode().IsRegular() {
			if ino, ok := src.Inode(info); ok {
				out[ino] = struct{}{}
			}
			return nil
		}
		// Skip descending into non-credential pseudo/cache subtrees for speed,
		// while descending into excluded credential or user-excluded directories
		// so hardlinks to files inside them (e.g. .kube/config, secrets/key) are caught.
		if info.IsDir() {
			if isFastSkipNonSecretDir(rel) {
				return fs.SkipDir
			}
			if !underExcludedDir && excludes.shouldSkipDir(rel) {
				excludedPrefixes = append(excludedPrefixes, rel+"/")
			}
		}
		return nil
	})
}

func isFastSkipNonSecretDir(rel string) bool {
	switch rel {
	case "proc", "sys", "dev", "tmp", "var/tmp", "var/cache/apt/archives":
		return true
	}
	return strings.HasSuffix(rel, "/.cache/pip") ||
		strings.HasSuffix(rel, "/.cache/uv") ||
		strings.HasSuffix(rel, "/.npm/_cacache")
}

// entry is one path discovered in upper/, in walk (lexical) order.
type entry struct {
	// rel is the slash separated path below upper/.
	rel  string
	info fs.FileInfo
}

type layerWriter struct {
	tw             *tar.Writer
	src            Source
	opaque         map[string]struct{}
	hardlinks      map[uint64]string
	excludedInodes map[uint64]struct{}
	stats          *Stats
	limits         writeLimits
	copyBuf        []byte
	collectAll     bool
	keptFiles      []string
	dirBytes       map[string]int64
}

// writeEntry renders one discovered path: a whiteout, an opaque marker, a
// hardlink, or the file itself.
func writeEntry(
	tw *tar.Writer, src Source, e entry, opaque map[string]struct{},
	hardlinks map[uint64]string, stats *Stats,
) error {
	lw := &layerWriter{
		tw:        tw,
		src:       src,
		opaque:    opaque,
		hardlinks: hardlinks,
		stats:     stats,
		limits:    defaultWriteLimits,
	}
	return lw.writeEntry(e)
}

func (lw *layerWriter) writeEntry(e entry) error {
	mode := e.info.Mode()

	// A 0:0 character device is OverlayFS's way of recording a deletion.
	// Writing it through would make the layer carry a bogus device node, and
	// unpackers without CAP_MKNOD would fail.
	if lw.src.IsWhiteout(e.rel, e.info) {
		if err := lw.tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     path.Join(path.Dir(e.rel), WhiteoutPrefix+path.Base(e.rel)),
			Mode:     int64(whiteoutMode),
			Size:     0,
			ModTime:  e.info.ModTime(),
			Format:   tar.FormatPAX,
		}); err != nil {
			return fmt.Errorf("write whiteout %s: %w", e.rel, err)
		}
		lw.stats.Whiteouts++
		return nil
	}

	// Reject user-created entries already named .wh.* in upper/ or disk.img so
	// an untrusted guest cannot forge OCI whiteouts or opaque markers. When the
	// rejected entry is a directory, skip descending into it so its children are
	// never leaked under a forbidden .wh.* path prefix.
	if strings.HasPrefix(path.Base(e.rel), WhiteoutPrefix) {
		lw.stats.Skipped++
		if mode.IsDir() {
			return fs.SkipDir
		}
		return nil
	}

	uid, gid, hasOwner := lw.src.Owner(e.info)

	if mode.IsDir() {
		xattrs, err := lw.src.Xattrs(e.rel, e.info)
		if err != nil {
			return fmt.Errorf("read xattrs %s: %w", e.rel, err)
		}
		xattrBytes, err := lw.validateXattrBudget(e.rel, 0, xattrs)
		if err != nil {
			return err
		}
		if err := lw.tw.WriteHeader(&tar.Header{
			Typeflag:   tar.TypeDir,
			Name:       e.rel + "/",
			Mode:       tarModeForOwner(mode, uid, hasOwner),
			Uid:        uid,
			Gid:        gid,
			ModTime:    e.info.ModTime(),
			PAXRecords: paxXattrRecords(xattrs),
			Format:     tar.FormatPAX,
		}); err != nil {
			return fmt.Errorf("write directory %s: %w", e.rel, err)
		}
		lw.stats.UncompressedBytes += xattrBytes
		if _, ok := lw.opaque[e.rel]; ok || lw.src.Opaque(e.rel, e.info) {
			if err := lw.tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeReg,
				Name:     path.Join(e.rel, OpaqueMarker),
				Mode:     int64(whiteoutMode),
				Size:     0,
				ModTime:  e.info.ModTime(),
				Format:   tar.FormatPAX,
			}); err != nil {
				return fmt.Errorf("write opaque marker %s: %w", e.rel, err)
			}
			lw.stats.OpaqueDirs++
		}
		return nil
	}

	switch {
	case mode&fs.ModeSymlink != 0:
		target, err := lw.src.Readlink(e.rel, e.info)
		if err != nil {
			return fmt.Errorf("read symlink %s: %w", e.rel, err)
		}
		if err := lw.tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeSymlink,
			Name:     e.rel,
			Linkname: target,
			Mode:     int64(mode.Perm()),
			Uid:      uid,
			Gid:      gid,
			ModTime:  e.info.ModTime(),
			Format:   tar.FormatPAX,
		}); err != nil {
			return fmt.Errorf("write symlink %s: %w", e.rel, err)
		}
		lw.stats.Files++
		return nil
	case mode.IsRegular():
		return lw.writeRegular(e, uid, gid, hasOwner)
	default:
		// FIFOs and sockets have no meaning in an image layer and cannot be
		// created by an unpacker without privileges.
		return nil
	}
}

// writeRegular writes a file, or a link when an earlier path already carried
// the same inode. Conda and npm install trees are full of hardlinks.
func (lw *layerWriter) writeRegular(e entry, uid, gid int, hasOwner bool) error {
	mode := e.info.Mode()
	if ino, ok := lw.src.Inode(e.info); ok {
		if _, excluded := lw.excludedInodes[ino]; excluded {
			lw.stats.Skipped++
			return nil
		}
		if first, seen := lw.hardlinks[ino]; seen {
			if err := lw.tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeLink,
				Name:     e.rel,
				Linkname: first,
				Mode:     tarModeForOwner(mode, uid, hasOwner),
				Uid:      uid,
				Gid:      gid,
				ModTime:  e.info.ModTime(),
				Format:   tar.FormatPAX,
			}); err != nil {
				return fmt.Errorf("write hardlink %s: %w", e.rel, err)
			}
			lw.stats.Hardlinks++
			if lw.collectAll {
				lw.keptFiles = append(lw.keptFiles, e.rel)
			}
			return nil
		}
		lw.hardlinks[ino] = e.rel
	}

	size := e.info.Size()
	if size < 0 {
		return fmt.Errorf("invalid negative size %d for %s", size, e.rel)
	}
	if lw.limits.maxBytes > 0 && size > lw.limits.maxBytes-lw.stats.UncompressedBytes {
		return fmt.Errorf("layer uncompressed size exceeds maximum allowed (%d bytes) at %s",
			lw.limits.maxBytes, e.rel)
	}

	f, err := lw.src.Open(e.rel, e.info)
	if err != nil {
		return fmt.Errorf("open %s: %w", e.rel, err)
	}
	// A read-only close has nothing to flush, and returning it would mask the
	// copy error that already describes the failure.
	defer func() { _ = f.Close() }()

	var (
		xattrs map[string][]byte
		xerr   error
	)
	if opened, ok := f.(*openedRegularFile); ok && isDirSource(lw.src) {
		if opened.hasOwner {
			uid, gid, hasOwner = opened.uid, opened.gid, true
		}
		if st, serr := opened.Stat(); serr == nil && st.Size() >= 0 {
			size = st.Size()
		}
		xattrs, xerr = xattrsFromRegularFile(opened.File, opened.uid, opened.hasOwner)
	} else if osFile, ok := f.(*os.File); ok && isDirSource(lw.src) {
		if st, serr := osFile.Stat(); serr == nil && st.Size() >= 0 {
			size = st.Size()
		}
		xattrs, xerr = xattrsFromRegularFile(osFile, uid, hasOwner)
	} else {
		xattrs, xerr = lw.src.Xattrs(e.rel, e.info)
	}
	if xerr != nil {
		return fmt.Errorf("read xattrs %s: %w", e.rel, xerr)
	}
	xattrBytes, err := lw.validateXattrBudget(e.rel, size, xattrs)
	if err != nil {
		return err
	}

	if err := lw.tw.WriteHeader(&tar.Header{
		Typeflag:   tar.TypeReg,
		Name:       e.rel,
		Mode:       tarModeForOwner(mode, uid, hasOwner),
		Uid:        uid,
		Gid:        gid,
		Size:       size,
		ModTime:    e.info.ModTime(),
		AccessTime: e.info.ModTime(),
		ChangeTime: e.info.ModTime(),
		PAXRecords: paxXattrRecords(xattrs),
		Format:     tar.FormatPAX,
	}); err != nil {
		return fmt.Errorf("write header %s: %w", e.rel, err)
	}

	if size > 0 {
		if lw.copyBuf == nil {
			lw.copyBuf = make([]byte, copyBufferSize)
		}
		n, copyErr := io.CopyBuffer(lw.tw, io.LimitReader(f, size), lw.copyBuf)
		if copyErr != nil {
			return fmt.Errorf("write content of %s: %w", e.rel, copyErr)
		}
		if n != size {
			return fmt.Errorf("write content of %s: short read %d of %d bytes", e.rel, n, size)
		}
	}

	lw.stats.Files++
	lw.stats.UncompressedBytes += size + xattrBytes
	if size > 0 {
		if lw.dirBytes == nil {
			lw.dirBytes = make(map[string]int64)
		}
		lw.dirBytes[topDirBucket(e.rel)] += size
	}
	if isModelCachePath(e.rel) {
		lw.stats.ModelCacheBytes += size
	}
	if lw.collectAll {
		lw.keptFiles = append(lw.keptFiles, e.rel)
	}
	return nil
}

func (lw *layerWriter) validateXattrBudget(rel string, fileSize int64, xattrs map[string][]byte) (int64, error) {
	var xattrBytes int64
	for k, v := range xattrs {
		xattrBytes += int64(len(k) + len(v) + len("SCHILY.xattr."))
	}
	if xattrBytes > 64*1024 {
		return 0, fmt.Errorf("xattr payload for %s exceeds 64 KiB limit (%d bytes)", rel, xattrBytes)
	}
	if lw.limits.maxBytes > 0 && (fileSize > lw.limits.maxBytes-lw.stats.UncompressedBytes || xattrBytes > lw.limits.maxBytes-lw.stats.UncompressedBytes-fileSize) {
		return 0, fmt.Errorf("layer uncompressed size exceeds maximum allowed (%d bytes) at %s",
			lw.limits.maxBytes, rel)
	}
	return xattrBytes, nil
}

func isDirSource(src Source) bool {
	switch src.(type) {
	case DirSource, *DirSource:
		return true
	default:
		return false
	}
}

func paxXattrRecords(xattrs map[string][]byte) map[string]string {
	if len(xattrs) == 0 {
		return nil
	}
	out := make(map[string]string, len(xattrs))
	for k, v := range xattrs {
		out[paxSchilyXattrPrefix+k] = string(v)
	}
	return out
}

// isModelCachePath reports whether rel sits inside a common ML model weight
// cache directory that is normally better kept on a shared PVC or filesystem.
func isModelCachePath(rel string) bool {
	if cacheRel, ok := strings.CutPrefix(rel, "root/.cache/"); ok {
		return isModelCacheSuffix(cacheRel)
	}
	if rest, ok := strings.CutPrefix(rel, "home/"); ok {
		if _, afterUser, found := strings.Cut(rest, "/"); found {
			if cacheRel, ok := strings.CutPrefix(afterUser, ".cache/"); ok {
				return isModelCacheSuffix(cacheRel)
			}
		}
	}
	return false
}

func isModelCacheSuffix(cacheRel string) bool {
	return strings.HasPrefix(cacheRel, "huggingface/") ||
		strings.HasPrefix(cacheRel, "modelscope/") ||
		strings.HasPrefix(cacheRel, "torch/hub/")
}

// prioritizedLandmarkFiles picks regular files in the layer that are read
// during container startup (sshd, python/conda binaries, torch imports, CUDA
// shared libraries) so zstd:chunked places them before the prefetch landmark.
func prioritizedLandmarkFiles(paths []string) []string {
	var prioritized []string
	for _, p := range paths {
		if isLandmarkFile(p) {
			prioritized = append(prioritized, p)
		}
	}
	return prioritized
}

func isLandmarkFile(rel string) bool {
	rel = strings.TrimPrefix(strings.TrimPrefix(rel, "./"), "/")
	switch {
	case strings.HasPrefix(rel, "etc/"),
		strings.HasPrefix(rel, "usr/bin/"),
		rel == "usr/sbin/sshd",
		strings.HasPrefix(rel, "opt/conda/bin/"):
		return true
	case isPythonPackageTree(rel) && hasLandmarkPythonPackage(rel):
		return true
	case isLandmarkSharedLib(rel):
		return true
	default:
		return false
	}
}

func isPythonPackageTree(rel string) bool {
	return strings.HasPrefix(rel, "opt/conda/lib/python") ||
		strings.HasPrefix(rel, "usr/local/lib/python") ||
		strings.HasPrefix(rel, "usr/lib/python")
}

func hasLandmarkPythonPackage(rel string) bool {
	for _, pkg := range []string{
		"torch/",
		"vllm/",
		"sglang/",
		"transformers/",
		"triton/",
		"flash_attn/",
		"accelerate/",
		"deepspeed/",
		"safetensors/",
		"tokenizers/",
		"numpy/",
	} {
		if strings.Contains(rel, "/site-packages/"+pkg) ||
			strings.Contains(rel, "/dist-packages/"+pkg) {
			return true
		}
	}
	return false
}

func isLandmarkSharedLib(rel string) bool {
	for _, lib := range []string{
		"libcudart",
		"libcublas",
		"libcudnn",
		"libnccl",
		"libcuda",
		"libnvidia",
		"libcusparse",
		"libcurand",
	} {
		if strings.Contains(rel, lib) {
			return true
		}
	}
	return false
}

func topDirBucket(rel string) string {
	clean := strings.TrimPrefix(path.Clean(strings.TrimPrefix(rel, "./")), "/")
	if clean == "" || clean == "." {
		return "/"
	}
	first, rest, ok := strings.Cut(clean, "/")
	if !ok {
		return "/"
	}
	second, _, ok := strings.Cut(rest, "/")
	if !ok {
		return "/" + first
	}
	return "/" + first + "/" + second
}

func summarizeTopDirs(dirBytes map[string]int64, limit int) []DirUsage {
	if len(dirBytes) == 0 || limit <= 0 {
		return nil
	}
	out := make([]DirUsage, 0, len(dirBytes))
	for dir, size := range dirBytes {
		if size > 0 {
			out = append(out, DirUsage{Path: dir, Bytes: size})
		}
	}
	slices.SortFunc(out, func(a, b DirUsage) int {
		if c := cmp.Compare(b.Bytes, a.Bytes); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// isZeroDevice reports whether a character device is OverlayFS's deletion
// marker: major and minor are both zero.
//
// The raw device number is compared rather than its decoded halves, because a
// value of 0 decodes to 0:0 under Linux's and Darwin's differing encodings
// alike, and that keeps the check portable.
func isZeroDevice(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	// Rdev is uint64 on Linux and int32 on Darwin; comparing to the untyped
	// constant compiles for both.
	return stat.Rdev == 0
}

// normalizeOpaqueDirs validates the snapshot and returns it as a set of clean
// slash separated paths. A path that escapes the layer is rejected rather than
// silently ignored.
func normalizeOpaqueDirs(dirs []string) (map[string]struct{}, error) {
	out := make(map[string]struct{}, len(dirs))
	for _, dir := range dirs {
		clean := path.Clean(strings.TrimPrefix(filepath.ToSlash(dir), "./"))
		if clean == "." || clean == "" {
			continue
		}
		if clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
			return nil, fmt.Errorf("opaque dir %q escapes the layer", dir)
		}
		out[clean] = struct{}{}
	}
	return out, nil
}

// tarModeForOwner maps io/fs FileMode permissions and special bits to POSIX tar
// header mode bits. Setuid (04000) and setgid (02000) bits are stripped unless
// the entry is explicitly owned by root (uid == 0), preventing non-root files
// from gaining elevated privileges in committed images. Sticky (01000) is kept.
func tarModeForOwner(mode fs.FileMode, uid int, hasOwner bool) int64 {
	m := int64(mode.Perm())
	if hasOwner && uid == 0 {
		if mode&fs.ModeSetuid != 0 {
			m |= 0o4000
		}
		if mode&fs.ModeSetgid != 0 {
			m |= 0o2000
		}
	}
	if mode&fs.ModeSticky != 0 {
		m |= 0o1000
	}
	return m
}
