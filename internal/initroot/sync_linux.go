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

package initroot

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"
)

// Sync flushes dirty filesystem pages of the container's root OverlayFS
// (upperdir) via syncfs(2), avoiding a host-wide sync(2) that could stall on
// unrelated tenant mounts. Falls back to sync(2) only when syncfs(2) is
// unsupported by the kernel; real writeback errors (EIO, ENOSPC, EDQUOT, EROFS)
// are returned so callers abort online snapshots instead of capturing corrupt state.
func Sync() error {
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open / for syncfs: %w", err)
	}
	syncErr := unix.Syncfs(fd)
	_ = unix.Close(fd)
	if syncErr != nil {
		if errors.Is(syncErr, unix.ENOSYS) || errors.Is(syncErr, unix.EOPNOTSUPP) || errors.Is(syncErr, unix.EINVAL) {
			unix.Sync()
			return nil
		}
		return fmt.Errorf("syncfs /: %w", syncErr)
	}
	return nil
}

// VerifyOverlayRoot fails closed if root (e.g. /mnt/.devbox-rootdisk) is still
// mounted inside the container, which means host-side overlay-nri did not
// intercept the container and the container would otherwise run on an ephemeral
// rootfs while leaving the raw persistent volume exposed.
func VerifyOverlayRoot(root string) error {
	return verifyOverlayRootFromMountInfo(root, "/proc/self/mountinfo")
}

func verifyOverlayRootFromMountInfo(root, mountInfoPath string) error {
	target := path.Clean(root)
	f, err := os.Open(mountInfoPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", mountInfoPath, err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 32*1024), 512*1024)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 5 && path.Clean(strings.ReplaceAll(fields[4], `\040`, " ")) == target {
			return fmt.Errorf(
				"overlay-nri did not intercept %s (still mounted as raw volume); refusing to start on ephemeral rootfs",
				target)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan %s: %w", mountInfoPath, err)
	}
	return nil
}
