//go:build linux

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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	maxXattrListBytes  = 64 << 10
	maxXattrValueBytes = 64 << 10
)

var (
	globalNoAtimeUnsupported atomic.Bool
	globalOpenat2Unsupported atomic.Bool
)

// dirHandle holds persistent root handles and feature latches for DirSource.
type dirHandle struct {
	rootFD             int
	osRoot             *os.Root
	noAtimeUnsupported atomic.Bool
	openat2Unsupported atomic.Bool
}

func openDirHandle(rootPath string) (*dirHandle, error) {
	rootFD, err := unix.Open(rootPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	osRoot, err := os.OpenRoot(rootPath)
	if err != nil {
		_ = unix.Close(rootFD)
		return nil, err
	}
	return &dirHandle{rootFD: rootFD, osRoot: osRoot}, nil
}

func (h *dirHandle) close() error {
	if h == nil {
		return nil
	}
	var firstErr error
	if h.rootFD >= 0 {
		if err := unix.Close(h.rootFD); err != nil {
			firstErr = err
		}
		h.rootFD = -1
	}
	if h.osRoot != nil {
		if err := h.osRoot.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		h.osRoot = nil
	}
	return firstErr
}

func (h *dirHandle) noAtimeLatch() *atomic.Bool {
	if h != nil {
		return &h.noAtimeUnsupported
	}
	return &globalNoAtimeUnsupported
}

func (h *dirHandle) openat2Latch() *atomic.Bool {
	if h != nil {
		return &h.openat2Unsupported
	}
	return &globalOpenat2Unsupported
}

// osStat is os.Stat, kept behind a wrapper so the scanner's other logic stays
// portable.
func osStat(name string) (os.FileInfo, error) { return os.Stat(name) }

func withOSRoot[T any](h *dirHandle, rootPath string, fn func(*os.Root) (T, error)) (T, error) {
	if h != nil && h.osRoot != nil {
		return fn(h.osRoot)
	}
	r, err := os.OpenRoot(rootPath)
	if err != nil {
		var zero T
		return zero, err
	}
	defer func() { _ = r.Close() }()
	return fn(r)
}

// readlinkInRoot reads a symlink confined to rootPath without traversing
// intermediate symlinks.
func readlinkInRoot(h *dirHandle, rootPath, rel string) (string, error) {
	return withOSRoot(h, rootPath, func(r *os.Root) (string, error) {
		if err := ensureNoSymlinkAncestors(r, rel); err != nil {
			return "", err
		}
		return r.Readlink(rel)
	})
}

// isOpenat2Unavailable reports whether a non-O_NOATIME openat2 error means the
// syscall is unsupported or blocked by a seccomp filter (ENOSYS or EPERM).
// DAC failures, symlink loops, and root escapes return EACCES, ELOOP, and EXDEV
// respectively and must not trigger the os.Root fallback.
func isOpenat2Unavailable(err error) bool {
	return errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EPERM)
}

// openRegularInRoot opens a regular file strictly beneath rootPath using
// openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS) with O_NONBLOCK so neither a
// symlink swap nor a FIFO swap on a live mount can escape upper/ or hang.
func openRegularInRoot(h *dirHandle, rootPath, rel string) (*openedRegularFile, error) {
	openat2Latch := h.openat2Latch()
	if openat2Latch.Load() {
		return openRegularFallback(h, rootPath, rel)
	}

	noAtimeLatch := h.noAtimeLatch()
	baseFlags := uint64(unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC)

	var (
		fd  int
		err error
	)
	if !noAtimeLatch.Load() {
		fd, err = openat2Beneath(h, rootPath, rel, baseFlags|unix.O_NOATIME)
		if errors.Is(err, syscall.EPERM) {
			noAtimeLatch.Store(true)
			fd, err = openat2Beneath(h, rootPath, rel, baseFlags)
		}
	} else {
		fd, err = openat2Beneath(h, rootPath, rel, baseFlags)
	}
	if isOpenat2Unavailable(err) {
		openat2Latch.Store(true)
		return openRegularFallback(h, rootPath, rel)
	}
	if err != nil {
		return nil, err
	}

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("%s is not a regular file", rel)
	}
	return &openedRegularFile{
		File:     os.NewFile(uintptr(fd), filepath.Join(rootPath, rel)),
		uid:      int(st.Uid),
		gid:      int(st.Gid),
		hasOwner: true,
	}, nil
}

func openRegularFallback(h *dirHandle, rootPath, rel string) (*openedRegularFile, error) {
	return withOSRoot(h, rootPath, func(r *os.Root) (*openedRegularFile, error) {
		if err := ensureNoSymlinkAncestors(r, rel); err != nil {
			return nil, err
		}
		f, err := r.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if !info.Mode().IsRegular() {
			_ = f.Close()
			return nil, fmt.Errorf("%s is not a regular file", rel)
		}
		var uid, gid int
		var hasOwner bool
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
			uid, gid, hasOwner = int(st.Uid), int(st.Gid), true
		}
		return &openedRegularFile{
			File:     f,
			uid:      uid,
			gid:      gid,
			hasOwner: hasOwner,
		}, nil
	})
}

func openat2Beneath(h *dirHandle, rootPath, rel string, flags uint64) (int, error) {
	how := &unix.OpenHow{
		Flags:   flags | unix.O_NONBLOCK,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	}
	if h != nil && h.rootFD >= 0 {
		return unix.Openat2(h.rootFD, rel, how)
	}
	rootFD, err := unix.Open(rootPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(rootFD) }()
	return unix.Openat2(rootFD, rel, how)
}

// ensureNoSymlinkAncestors verifies that no parent component of rel inside r is
// a symbolic link.
func ensureNoSymlinkAncestors(r *os.Root, rel string) error {
	clean := filepath.Clean(rel)
	dir := filepath.Dir(clean)
	if dir == "." || dir == "" {
		return nil
	}
	var cur string
	for part := range strings.SplitSeq(filepath.ToSlash(dir), "/") {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		info, err := r.Lstat(cur)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink component %q is forbidden", cur)
		}
	}
	return nil
}

// inodeOf returns the inode number, which identifies hardlinks.
func inodeOf(info os.FileInfo) (uint64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return stat.Ino, true
}

// hasUserOpaqueXattrInRoot reports whether rel beneath rootPath carries
// user.overlay.opaque=y without following any symlink along the path.
func hasUserOpaqueXattrInRoot(h *dirHandle, rootPath, rel string) bool {
	openat2Latch := h.openat2Latch()
	if !openat2Latch.Load() {
		fd, err := openat2Beneath(h, rootPath, rel, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC)
		if err == nil {
			defer func() { _ = unix.Close(fd) }()
			var buf [16]byte
			n, xerr := unix.Fgetxattr(fd, xattrUserOpaque, buf[:])
			return xerr == nil && isOpaqueXattrValue(buf[:n])
		}
		if !isOpenat2Unavailable(err) {
			return false
		}
		openat2Latch.Store(true)
	}
	ok, err := withOSRoot(h, rootPath, func(r *os.Root) (bool, error) {
		if err := ensureNoSymlinkAncestors(r, rel); err != nil {
			return false, err
		}
		var buf [16]byte
		n, xerr := unix.Lgetxattr(filepath.Join(rootPath, rel), xattrUserOpaque, buf[:])
		return xerr == nil && isOpaqueXattrValue(buf[:n]), nil
	})
	return err == nil && ok
}

// hasUserWhiteoutXattrInRoot reports whether rel beneath rootPath carries
// user.overlay.whiteout without following any symlink along the path.
func hasUserWhiteoutXattrInRoot(h *dirHandle, rootPath, rel string) bool {
	openat2Latch := h.openat2Latch()
	if !openat2Latch.Load() {
		fd, err := openat2Beneath(h, rootPath, rel, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC)
		if err == nil {
			defer func() { _ = unix.Close(fd) }()
			_, xerr := unix.Fgetxattr(fd, xattrUserWhiteout, nil)
			return xerr == nil
		}
		if !isOpenat2Unavailable(err) {
			return false
		}
		openat2Latch.Store(true)
	}
	ok, err := withOSRoot(h, rootPath, func(r *os.Root) (bool, error) {
		if err := ensureNoSymlinkAncestors(r, rel); err != nil {
			return false, err
		}
		_, xerr := unix.Lgetxattr(filepath.Join(rootPath, rel), xattrUserWhiteout, nil)
		return xerr == nil, nil
	})
	return err == nil && ok
}

// xattrsFromRegularFile reads safe extended attributes directly from an
// already-open regular file descriptor, avoiding a second openat2/close pair.
func xattrsFromRegularFile(f *os.File, uid int, hasOwner bool) (map[string][]byte, error) {
	if f == nil {
		return nil, nil
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	var (
		out  map[string][]byte
		xerr error
	)
	if cerr := rawConn.Control(func(fd uintptr) {
		out, xerr = xattrsFromFD(int(fd), uid, hasOwner, true)
	}); cerr != nil {
		return nil, cerr
	}
	return out, xerr
}

// xattrsInRoot reads safe extended attributes for a regular file or directory
// beneath rootPath without following symlinks.
func xattrsInRoot(h *dirHandle, rootPath, rel string, info fs.FileInfo, uid int, hasOwner bool) (map[string][]byte, error) {
	isRegular := info.Mode().IsRegular()
	flags := uint64(unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC)
	if info.IsDir() {
		flags |= unix.O_DIRECTORY
	}
	openat2Latch := h.openat2Latch()
	if !openat2Latch.Load() {
		fd, err := openat2Beneath(h, rootPath, rel, flags)
		if err == nil {
			defer func() { _ = unix.Close(fd) }()
			if !info.IsDir() {
				var st unix.Stat_t
				if serr := unix.Fstat(fd, &st); serr == nil {
					uid = int(st.Uid)
					hasOwner = true
					isRegular = st.Mode&unix.S_IFMT == unix.S_IFREG
				}
			}
			return xattrsFromFD(fd, uid, hasOwner, isRegular)
		}
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
			return nil, nil
		}
		if !isOpenat2Unavailable(err) {
			return nil, nil
		}
		openat2Latch.Store(true)
	}
	return withOSRoot(h, rootPath, func(r *os.Root) (map[string][]byte, error) {
		if err := ensureNoSymlinkAncestors(r, rel); err != nil {
			return nil, nil
		}
		return lgetSafeXattrs(filepath.Join(rootPath, rel), uid, hasOwner, isRegular)
	})
}

func xattrsFromFD(fd int, uid int, hasOwner, isRegular bool) (map[string][]byte, error) {
	var stackList [512]byte
	listBuf := stackList[:]
	n, err := unix.Flistxattr(fd, listBuf)
	if errors.Is(err, unix.ERANGE) {
		size, serr := unix.Flistxattr(fd, nil)
		if serr != nil {
			if isIgnorableXattrErr(serr) {
				return nil, nil
			}
			return nil, serr
		}
		if size <= 0 {
			return nil, nil
		}
		if size > maxXattrListBytes {
			return nil, fmt.Errorf("xattr list size %d exceeds maximum %d", size, maxXattrListBytes)
		}
		listBuf = make([]byte, size)
		n, err = unix.Flistxattr(fd, listBuf)
	}
	if err != nil {
		if isIgnorableXattrErr(err) {
			return nil, nil
		}
		return nil, err
	}
	if n <= 0 {
		return nil, nil
	}

	var out map[string][]byte
	var stackVal [256]byte
	rem := listBuf[:n]
	for len(rem) > 0 {
		idx := bytes.IndexByte(rem, 0)
		var rawName []byte
		if idx < 0 {
			rawName = rem
			rem = nil
		} else {
			rawName = rem[:idx]
			rem = rem[idx+1:]
		}
		if len(rawName) == 0 {
			continue
		}
		name := string(rawName)
		if !isSafeCommitXattr(name, uid, hasOwner, isRegular) {
			continue
		}
		val, ok, verr := fgetxattrAlloc(fd, name, stackVal[:])
		if verr != nil {
			return nil, verr
		}
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string][]byte)
		}
		out[name] = val
	}
	return out, nil
}

func fgetxattrAlloc(fd int, name string, scratch []byte) ([]byte, bool, error) {
	buf := scratch
	n, err := unix.Fgetxattr(fd, name, buf)
	if errors.Is(err, unix.ERANGE) {
		size, serr := unix.Fgetxattr(fd, name, nil)
		if serr != nil {
			if isIgnorableXattrErr(serr) {
				return nil, false, nil
			}
			return nil, false, serr
		}
		if size > maxXattrValueBytes {
			return nil, false, fmt.Errorf("xattr %q value size %d exceeds maximum %d", name, size, maxXattrValueBytes)
		}
		buf = make([]byte, size)
		n, err = unix.Fgetxattr(fd, name, buf)
	}
	if err != nil {
		if isIgnorableXattrErr(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	val := make([]byte, n)
	copy(val, buf[:n])
	return val, true, nil
}

func lgetSafeXattrs(fullPath string, uid int, hasOwner, isRegular bool) (map[string][]byte, error) {
	var stackList [512]byte
	listBuf := stackList[:]
	n, err := unix.Llistxattr(fullPath, listBuf)
	if errors.Is(err, unix.ERANGE) {
		size, serr := unix.Llistxattr(fullPath, nil)
		if serr != nil {
			if isIgnorableXattrErr(serr) {
				return nil, nil
			}
			return nil, serr
		}
		if size <= 0 {
			return nil, nil
		}
		if size > maxXattrListBytes {
			return nil, fmt.Errorf("xattr list size %d exceeds maximum %d", size, maxXattrListBytes)
		}
		listBuf = make([]byte, size)
		n, err = unix.Llistxattr(fullPath, listBuf)
	}
	if err != nil {
		if isIgnorableXattrErr(err) {
			return nil, nil
		}
		return nil, err
	}
	if n <= 0 {
		return nil, nil
	}

	var out map[string][]byte
	var stackVal [256]byte
	rem := listBuf[:n]
	for len(rem) > 0 {
		idx := bytes.IndexByte(rem, 0)
		var rawName []byte
		if idx < 0 {
			rawName = rem
			rem = nil
		} else {
			rawName = rem[:idx]
			rem = rem[idx+1:]
		}
		if len(rawName) == 0 {
			continue
		}
		name := string(rawName)
		if !isSafeCommitXattr(name, uid, hasOwner, isRegular) {
			continue
		}
		buf := stackVal[:]
		vn, verr := unix.Lgetxattr(fullPath, name, buf)
		if errors.Is(verr, unix.ERANGE) {
			vsize, serr := unix.Lgetxattr(fullPath, name, nil)
			if serr != nil {
				if isIgnorableXattrErr(serr) {
					continue
				}
				return nil, serr
			}
			if vsize > maxXattrValueBytes {
				return nil, fmt.Errorf("xattr %q value size %d exceeds maximum %d", name, vsize, maxXattrValueBytes)
			}
			buf = make([]byte, vsize)
			vn, verr = unix.Lgetxattr(fullPath, name, buf)
		}
		if verr != nil {
			if isIgnorableXattrErr(verr) {
				continue
			}
			return nil, verr
		}
		val := make([]byte, vn)
		copy(val, buf[:vn])
		if out == nil {
			out = make(map[string][]byte)
		}
		out[name] = val
	}
	return out, nil
}

func isIgnorableXattrErr(err error) bool {
	return errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.EPERM) ||
		errors.Is(err, unix.EACCES) ||
		errors.Is(err, unix.ENODATA) ||
		errors.Is(err, unix.ENOENT)
}
