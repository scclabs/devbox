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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	xattrUserOpaque   = "user.overlay.opaque"
	xattrUserWhiteout = "user.overlay.whiteout"
)

// osStat is os.Stat, kept behind a wrapper so the scanner's other logic stays
// portable.
func osStat(name string) (os.FileInfo, error) { return os.Stat(name) }

// readlinkInRoot reads a symlink confined to rootPath without traversing
// intermediate symlinks.
func readlinkInRoot(rootPath, rel string) (string, error) {
	r, err := os.OpenRoot(rootPath)
	if err != nil {
		return "", err
	}
	defer func() { _ = r.Close() }()
	if err := ensureNoSymlinkAncestors(r, rel); err != nil {
		return "", err
	}
	return r.Readlink(rel)
}

// openRegularInRoot opens a regular file strictly beneath rootPath using
// openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS) so neither the target nor any
// intermediate directory can be swapped with a symlink to escape upper/.
func openRegularInRoot(rootPath, rel string) (*os.File, error) {
	fd, err := openat2Beneath(rootPath, rel, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NOATIME|unix.O_CLOEXEC)
	if errors.Is(err, syscall.EPERM) {
		fd, err = openat2Beneath(rootPath, rel, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	}
	if errors.Is(err, syscall.ENOSYS) {
		return openRegularFallback(rootPath, rel)
	}
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), filepath.Join(rootPath, rel))
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%s is not a regular file", rel)
	}
	return f, nil
}

func openRegularFallback(rootPath, rel string) (*os.File, error) {
	r, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	if err := ensureNoSymlinkAncestors(r, rel); err != nil {
		return nil, err
	}
	f, err := r.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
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
	return f, nil
}

func openat2Beneath(rootPath, rel string, flags uint64) (int, error) {
	rootFD, err := unix.Open(rootPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(rootFD) }()

	how := &unix.OpenHow{
		Flags:   flags,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	}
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
func hasUserOpaqueXattrInRoot(rootPath, rel string) bool {
	fd, err := openat2Beneath(rootPath, rel, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	if err != nil {
		if errors.Is(err, syscall.ENOSYS) {
			var buf [16]byte
			n, xerr := unix.Lgetxattr(filepath.Join(rootPath, rel), xattrUserOpaque, buf[:])
			return xerr == nil && strings.TrimSpace(string(buf[:n])) == "y"
		}
		return false
	}
	defer func() { _ = unix.Close(fd) }()

	var buf [16]byte
	n, err := unix.Fgetxattr(fd, xattrUserOpaque, buf[:])
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(buf[:n])) == "y"
}

// hasUserWhiteoutXattrInRoot reports whether rel beneath rootPath carries
// user.overlay.whiteout without following any symlink along the path.
func hasUserWhiteoutXattrInRoot(rootPath, rel string) bool {
	fd, err := openat2Beneath(rootPath, rel, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	if err != nil {
		if errors.Is(err, syscall.ENOSYS) {
			_, xerr := unix.Lgetxattr(filepath.Join(rootPath, rel), xattrUserWhiteout, nil)
			return xerr == nil
		}
		return false
	}
	defer func() { _ = unix.Close(fd) }()

	_, err = unix.Fgetxattr(fd, xattrUserWhiteout, nil)
	return err == nil
}
