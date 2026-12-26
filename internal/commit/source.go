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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// openedRegularFile wraps an open *os.File with the ownership observed via
// fstat on the open descriptor so xattr and mode checks apply to the exact
// opened inode rather than a potentially stale walk lstat.
type openedRegularFile struct {
	*os.File
	uid      int
	gid      int
	hasOwner bool
}

const (
	xattrTrustedOpaque        = "trusted.overlay.opaque"
	xattrUserOpaque           = "user.overlay.opaque"
	xattrTrustedWhiteout      = "trusted.overlay.whiteout"
	xattrUserWhiteout         = "user.overlay.whiteout"
	xattrTrustedOverlayPrefix = "trusted.overlay."
	xattrUserOverlayPrefix    = "user.overlay."
	xattrUserPrefix           = "user."
	xattrSecurityCapability   = "security.capability"
	xattrSystemData           = "system.data"
)

// Source is the read-only overlay upper tree WriteLayer packages. The
// directory source reads a mounted root disk; the ext4 image source parses a
// disk.img from a shared-filesystem root disk without mounting it.
type Source interface {
	// Walk calls fn for every entry below the root, parents before
	// children and siblings in lexical order. Returning fs.SkipDir for a
	// directory skips its contents. Entries that vanish during the walk are
	// skipped.
	Walk(fn func(rel string, info fs.FileInfo) error) error
	// Readlink returns the target of a symlink found by Walk.
	Readlink(rel string, info fs.FileInfo) (string, error)
	// Open returns the content of a regular file found by Walk.
	Open(rel string, info fs.FileInfo) (io.ReadCloser, error)
	// Inode identifies the file for hardlink detection.
	Inode(info fs.FileInfo) (uint64, bool)
	// Owner returns the numeric uid and gid of the entry when available.
	Owner(info fs.FileInfo) (uid, gid int, ok bool)
	// IsWhiteout reports an OverlayFS deletion marker.
	IsWhiteout(rel string, info fs.FileInfo) bool
	// Opaque reports whether a directory carries the overlay.opaque xattr.
	// DirSource reads user.overlay.opaque directly (unprivileged); legacy
	// volumes may also supply Options.OpaqueDirs.
	Opaque(rel string, info fs.FileInfo) bool
	// Xattrs returns safe extended attributes to preserve in PAX tar headers.
	// OverlayFS internal xattrs (trusted.overlay.*, user.overlay.*), ext4
	// inline data (system.data), and non-root security.capability attributes
	// are excluded.
	Xattrs(rel string, info fs.FileInfo) (map[string][]byte, error)
}

// filteredWalker is optionally implemented by sources (such as DirSource) that
// can filter excluded paths using directory entry metadata before issuing an
// lstat / de.Info() call.
type filteredWalker interface {
	WalkFiltered(
		exclude func(rel string, typ fs.FileMode) (matched, skipDir bool),
		onSkipped func(rel string) error,
		fn func(rel string, info fs.FileInfo) error,
	) error
}

// isSafeCommitXattr reports whether an extended attribute should be copied into
// a committed OCI tar layer for an entry owned by (uid, hasOwner).
//
// OverlayFS bookkeeping (trusted.overlay.*, user.overlay.*), ext4 internal
// inline storage (system.data), and unknown/privileged namespaces are skipped.
// security.capability is preserved ONLY for root-owned regular files
// (isRegular && hasOwner && uid == 0), and safe user.* attributes (outside
// user.overlay.*) are preserved.
func isSafeCommitXattr(name string, uid int, hasOwner, isRegular bool) bool {
	if name == "" || strings.ContainsAny(name, "=\x00") {
		return false
	}
	if strings.HasPrefix(name, xattrTrustedOverlayPrefix) ||
		strings.HasPrefix(name, xattrUserOverlayPrefix) ||
		name == xattrSystemData {
		return false
	}
	if name == xattrSecurityCapability {
		return isRegular && hasOwner && uid == 0
	}
	return strings.HasPrefix(name, xattrUserPrefix)
}

// isOpaqueXattrValue reports whether an overlay.opaque attribute value equals
// "y", avoiding allocations for the common 1-byte case.
func isOpaqueXattrValue(val []byte) bool {
	if len(val) == 1 && val[0] == 'y' {
		return true
	}
	return strings.TrimSpace(string(val)) == "y"
}

// DirSource reads upper/ from a mounted directory.
//
// Construct with OpenDirSource (and defer Close) to keep persistent root
// handles (rootFD on Linux, *os.Root on all platforms) and an atomic
// O_NOATIME fallback latch across the scan. Zero-initialized value structs
// DirSource{Root: path} remain supported via lazy per-call fallback.
type DirSource struct {
	Root   string
	handle *dirHandle
}

// OpenDirSource validates root and opens persistent directory handles for
// scanning upper/. Callers must call Close when done.
func OpenDirSource(root string) (*DirSource, error) {
	d := &DirSource{Root: root}
	if err := d.Check(); err != nil {
		return nil, err
	}
	if err := d.open(); err != nil {
		return nil, fmt.Errorf("open upper dir %s: %w", root, err)
	}
	return d, nil
}

func (d *DirSource) open() error {
	if d.handle != nil {
		return nil
	}
	h, err := openDirHandle(d.Root)
	if err != nil {
		return err
	}
	d.handle = h
	return nil
}

// Close releases any persistent root file descriptors held by d. It is safe to
// call multiple times or on a DirSource without persistent handles.
func (d *DirSource) Close() error {
	if d == nil || d.handle == nil {
		return nil
	}
	err := d.handle.close()
	d.handle = nil
	return err
}

// Check validates the root.
func (d DirSource) Check() error {
	info, err := osStat(d.Root)
	if err != nil {
		return fmt.Errorf("stat upper dir: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("upper dir %s is not a directory", d.Root)
	}
	return nil
}

// Walk walks the directory without following symlinks.
func (d DirSource) Walk(fn func(rel string, info fs.FileInfo) error) error {
	return d.WalkFiltered(nil, nil, fn)
}

// WalkFiltered walks d.Root without following symlinks, invoking exclude on
// the slash-separated relative path and DirEntry type before calling de.Info()
// (avoiding lstat syscalls on excluded files and subtrees).
func (d DirSource) WalkFiltered(
	exclude func(rel string, typ fs.FileMode) (matched, skipDir bool),
	onSkipped func(rel string) error,
	fn func(rel string, info fs.FileInfo) error,
) error {
	rootClean := filepath.Clean(d.Root)
	prefix := rootClean
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}

	err := filepath.WalkDir(rootClean, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			// Entries deleted while the scan runs (tmp files, logs) are not
			// worth failing a commit over.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if p == rootClean {
			return nil
		}
		rel := strings.TrimPrefix(p, prefix)
		if filepath.Separator != '/' {
			rel = filepath.ToSlash(rel)
		}

		typ := de.Type()
		if exclude != nil {
			if matched, skipDir := exclude(rel, typ); matched {
				if onSkipped != nil {
					if err := onSkipped(rel); err != nil {
						return err
					}
				}
				if typ.IsDir() && skipDir {
					return fs.SkipDir
				}
				return nil
			}
		}

		info, err := de.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		return fn(rel, info)
	})
	if err != nil {
		return fmt.Errorf("walk upper dir: %w", err)
	}
	return nil
}

// Readlink reads a symlink confined to d.Root without traversing intermediate symlinks.
func (d DirSource) Readlink(rel string, _ fs.FileInfo) (string, error) {
	return readlinkInRoot(d.handle, d.Root, filepath.FromSlash(rel))
}

// Open opens a regular file confined to d.Root without following any symlink
// component along the path.
func (d DirSource) Open(rel string, _ fs.FileInfo) (io.ReadCloser, error) {
	return openRegularInRoot(d.handle, d.Root, filepath.FromSlash(rel))
}

// Inode returns the inode number from the stat data.
func (d DirSource) Inode(info fs.FileInfo) (uint64, bool) {
	if info == nil || info.Sys() == nil {
		return 0, false
	}
	return inodeOf(info)
}

// Owner returns the numeric uid and gid from syscall.Stat_t.
func (d DirSource) Owner(info fs.FileInfo) (int, int, bool) {
	if info == nil {
		return 0, 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return 0, 0, false
	}
	return int(stat.Uid), int(stat.Gid), true
}

// IsWhiteout reports a 0:0 character device or a zero-byte regular file with
// the user.overlay.whiteout extended attribute (OverlayFS userxattr mode).
func (d DirSource) IsWhiteout(rel string, info fs.FileInfo) bool {
	if info == nil {
		return false
	}
	if info.Mode()&fs.ModeCharDevice != 0 && isZeroDevice(info) {
		return true
	}
	if info.Mode().IsRegular() && info.Size() == 0 {
		return hasUserWhiteoutXattrInRoot(d.handle, d.Root, filepath.FromSlash(rel))
	}
	return false
}

// Opaque reports whether the directory carries user.overlay.opaque=y.
// Under OverlayFS userxattr mode, unprivileged processes can read user.*
// xattrs directly without CAP_SYS_ADMIN.
func (d DirSource) Opaque(rel string, info fs.FileInfo) bool {
	if info == nil || !info.IsDir() {
		return false
	}
	return hasUserOpaqueXattrInRoot(d.handle, d.Root, filepath.FromSlash(rel))
}

// Xattrs returns safe extended attributes (root-only security.capability and
// non-overlay user.*) for regular files and directories under d.Root.
func (d DirSource) Xattrs(rel string, info fs.FileInfo) (map[string][]byte, error) {
	if info == nil {
		return nil, nil
	}
	mode := info.Mode()
	if !mode.IsRegular() && !mode.IsDir() {
		return nil, nil
	}
	uid, _, hasOwner := d.Owner(info)
	return xattrsInRoot(d.handle, d.Root, filepath.FromSlash(rel), info, uid, hasOwner)
}
