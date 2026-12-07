//go:build unix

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

package initroot

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func statOwnerUID(info os.FileInfo) (uint32, bool) {
	if info == nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return st.Uid, true
}

func isReadOnlyFSErr(err error) bool {
	return errors.Is(err, syscall.EROFS)
}

func defaultFchownEntry(fd int, _ string, uid, gid int) error {
	return unix.Fchown(fd, uid, gid)
}

// walkDirNoFollow descends cleanDir from "/" one component at a time using
// Fstatat(AT_SYMLINK_NOFOLLOW) and Openat(O_DIRECTORY|O_NOFOLLOW). When create
// is true, missing directory components are created via Mkdirat without ever
// traversing a symlink. The caller must close the returned FD.
func walkDirNoFollow(cleanDir string, create bool, perm os.FileMode) (int, error) {
	if !filepath.IsAbs(cleanDir) {
		return -1, fmt.Errorf("path %q must be absolute", cleanDir)
	}
	curFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open /: %w", err)
	}
	if cleanDir == "/" {
		return curFD, nil
	}

	curPath := "/"
	for part := range strings.SplitSeq(strings.TrimPrefix(cleanDir, "/"), "/") {
		if part == "" || part == "." {
			continue
		}
		curPath = filepath.Join(curPath, part)
		nextFD, stepErr := stepDirNoFollow(curFD, part, curPath, create, perm)
		if stepErr != nil {
			_ = unix.Close(curFD)
			return -1, stepErr
		}
		_ = unix.Close(curFD)
		curFD = nextFD
	}
	return curFD, nil
}

func stepDirNoFollow(parentFD int, part, fullPath string, create bool, perm os.FileMode) (int, error) {
	var st unix.Stat_t
	statErr := unix.Fstatat(parentFD, part, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(statErr, unix.ENOENT) {
		if !create {
			return -1, fmt.Errorf("directory %s: %w", fullPath, os.ErrNotExist)
		}
		if mkErr := unix.Mkdirat(parentFD, part, uint32(perm.Perm())); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
			return -1, fmt.Errorf("create directory %s: %w", fullPath, mkErr)
		}
		statErr = unix.Fstatat(parentFD, part, &st, unix.AT_SYMLINK_NOFOLLOW)
	}
	if statErr != nil {
		return -1, fmt.Errorf("lstat %s: %w", fullPath, statErr)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return -1, fmt.Errorf("path component %s is a symlink: %w", fullPath, errSymlinkBlocked)
	case unix.S_IFDIR:
	default:
		return -1, fmt.Errorf("path component %s is not a directory", fullPath)
	}
	fd, openErr := unix.Openat(parentFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if openErr != nil {
		if errors.Is(openErr, unix.ELOOP) {
			return -1, fmt.Errorf("path component %s is a symlink: %w", fullPath, errSymlinkBlocked)
		}
		return -1, fmt.Errorf("open directory %s: %w", fullPath, openErr)
	}
	return fd, nil
}

func ensureNonRootWorkDirPath(clean string, uid, gid int) error {
	parentDir := filepath.Dir(clean)
	leaf := filepath.Base(clean)

	parentFD, err := walkDirNoFollow(parentDir, true, 0o755)
	if err != nil {
		return fmt.Errorf("verify working directory parent %s: %w", parentDir, err)
	}
	defer func() { _ = unix.Close(parentFD) }()

	var st unix.Stat_t
	statErr := unix.Fstatat(parentFD, leaf, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(statErr, unix.ENOENT) {
		if mkErr := unix.Mkdirat(parentFD, leaf, 0o755); mkErr != nil {
			return fmt.Errorf("create working directory %s: %w", clean, mkErr)
		}
		leafFD, openErr := unix.Openat(parentFD, leaf, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			return fmt.Errorf("verify created working directory %s: %w", clean, openErr)
		}
		defer func() { _ = unix.Close(leafFD) }()
		if chownErr := fchownEntry(leafFD, clean, uid, gid); chownErr != nil {
			return fmt.Errorf("chown working directory %s: %w", clean, chownErr)
		}
		return nil
	}
	if statErr != nil {
		return fmt.Errorf("lstat working directory %s: %w", clean, statErr)
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil
	}

	leafFD, openErr := unix.Openat(parentFD, leaf, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if openErr != nil {
		if errors.Is(openErr, unix.ELOOP) || errors.Is(openErr, unix.ENOTDIR) {
			return nil
		}
		return fmt.Errorf("open working directory %s: %w", clean, openErr)
	}
	leafFile := os.NewFile(uintptr(leafFD), clean)
	defer func() { _ = leafFile.Close() }()

	info, infoErr := leafFile.Stat()
	if infoErr != nil {
		return fmt.Errorf("stat working directory %s: %w", clean, infoErr)
	}
	ownerUID, ok := fileOwnerUID(info)
	if !ok || ownerUID != 0 {
		return nil
	}
	empty, emptyErr := isFileDirEmpty(leafFile)
	if emptyErr != nil {
		return fmt.Errorf("read working directory %s: %w", clean, emptyErr)
	}
	if !empty {
		return nil
	}
	if err := fchownEntry(leafFD, clean, uid, gid); err != nil {
		return fmt.Errorf("chown working directory %s: %w", clean, err)
	}
	return nil
}

// statRegularNoFollow checks whether dst exists as a regular file without
// traversing any symlink in dst or any of its ancestor directories.
func statRegularNoFollow(dst string) error {
	clean := filepath.Clean(dst)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("path %q must be absolute", dst)
	}
	dirFD, err := walkDirNoFollow(filepath.Dir(clean), false, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirFD) }()

	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, filepath.Base(clean), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return os.ErrNotExist
		}
		return err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return fmt.Errorf("file %s is a symlink: %w", clean, errSymlinkBlocked)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("file %s is not a regular file", clean)
	}
	return nil
}

// writeFileAtomicNoFollow atomically writes data to dst with perm using a
// verified O_NOFOLLOW directory descriptor, O_CREAT|O_EXCL|O_NOFOLLOW temp
// file, FD-based chmod/sync, and renameat so UID-0 writes can never follow a
// symlink ancestor or overwrite through a symlink target.
func writeFileAtomicNoFollow(dst string, data []byte, perm os.FileMode, syncFile bool) error {
	clean := filepath.Clean(dst)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("path %q must be absolute", dst)
	}
	base := filepath.Base(clean)
	if base == "" || base == "." || base == "/" {
		return fmt.Errorf("invalid destination file path %q", dst)
	}

	dirFD, err := walkDirNoFollow(filepath.Dir(clean), true, 0o755)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirFD) }()

	var st unix.Stat_t
	if statErr := unix.Fstatat(dirFD, base, &st, unix.AT_SYMLINK_NOFOLLOW); statErr == nil {
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return fmt.Errorf("destination %s is a symlink: %w", clean, errSymlinkBlocked)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return fmt.Errorf("destination %s is not a regular file", clean)
		}
	} else if !errors.Is(statErr, unix.ENOENT) {
		return statErr
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("generate temp filename: %w", err)
	}
	tmpName := ".devbox-tmp-" + hex.EncodeToString(rnd[:])

	tmpFD, err := unix.Openat(
		dirFD,
		tmpName,
		unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC,
		uint32(perm.Perm()),
	)
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", filepath.Dir(clean), err)
	}
	tmpFile := os.NewFile(uintptr(tmpFD), filepath.Join(filepath.Dir(clean), tmpName))
	cleanup := true
	defer func() {
		if cleanup {
			_ = unix.Unlinkat(dirFD, tmpName, 0)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Chmod(perm); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if syncFile {
		if err := tmpFile.Sync(); err != nil {
			_ = tmpFile.Close()
			return err
		}
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := unix.Renameat(dirFD, tmpName, dirFD, base); err != nil {
		return err
	}
	cleanup = false
	return nil
}
