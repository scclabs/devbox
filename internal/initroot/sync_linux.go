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
	"fmt"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"
)

// Sync flushes dirty filesystem pages to backing storage. It is an
// unprivileged syscall and is called on graceful shutdown and by --sync
// before an online CSI VolumeSnapshot.
func Sync() error {
	unix.Sync()
	return nil
}

// VerifyOverlayRoot fails closed if root (e.g. /mnt/.devbox-rootdisk) is still
// mounted inside the container, which means host-side overlay-nri did not
// intercept the container and the container would otherwise run on an ephemeral
// rootfs while leaving the raw persistent volume exposed.
func VerifyOverlayRoot(root string) error {
	target := path.Clean(root)
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return fmt.Errorf("read /proc/self/mountinfo: %w", err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 32*1024), 512*1024)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 5 && fields[4] == target {
			return fmt.Errorf(
				"overlay-nri did not intercept %s (still mounted as raw volume); refusing to start on ephemeral rootfs",
				target)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan /proc/self/mountinfo: %w", err)
	}
	return nil
}
