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
	"errors"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func resolveRootProbePath(rootPath, probePath string) string {
	if probePath != "" {
		return probePath
	}
	if rootPath == "" || rootPath == "/" {
		return DefaultRootProbePath
	}
	return filepath.Join(rootPath, ".rw-probe")
}

// probePathReadOnly verifies whether the filesystem backing probePath rejects
// write-intent opens with EROFS without traversing symlinks or issuing steady-state
// disk writes. On OverlayFS containers whose upperdir block device remounted
// read-only (e.g. ext4 errors=remount-ro), statfs("/") still reports rw; opening
// a zero-byte upperdir sentinel with O_WRONLY (without O_TRUNC or write) forces
// the kernel VFS/overlayfs write check on the real upper inode in memory.
func probePathReadOnly(probePath string) bool {
	if probePath == "" {
		return false
	}
	clean := filepath.Clean(probePath)
	if !filepath.IsAbs(clean) || clean == "/" {
		return false
	}
	dir := filepath.Dir(clean)
	leaf := filepath.Base(clean)

	dirFD, err := walkDirNoFollow(dir, true, 0o755)
	if err != nil {
		return isReadOnlyFSErr(err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	fd, err := unix.Openat(dirFD, leaf, unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		_ = unix.Close(fd)
		return false
	}
	if isReadOnlyFSErr(err) {
		return true
	}
	if !errors.Is(err, unix.ENOENT) {
		return false
	}

	fd, createErr := unix.Openat(dirFD, leaf, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if createErr == nil {
		_ = unix.Close(fd)
		return false
	}
	if isReadOnlyFSErr(createErr) {
		return true
	}
	if errors.Is(createErr, unix.EEXIST) {
		fd, retryErr := unix.Openat(dirFD, leaf, unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if retryErr == nil {
			_ = unix.Close(fd)
			return false
		}
		return isReadOnlyFSErr(retryErr)
	}
	return false
}
