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
	"fmt"

	"golang.org/x/sys/unix"
)

// shmKeptFlags are the per-mount flags a remount must repeat, or the kernel
// clears them. statfs reports them with the same bit values as MS_*.
const shmKeptFlags = unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC |
	unix.MS_SYNCHRONOUS | unix.MS_MANDLOCK | unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_RELATIME

// SizeShm remounts the /dev/shm tmpfs with percent of the container's cgroup
// memory limit. The operator only asks for it when the limit was injected by a
// Pod-level webhook, so the emptyDir carries no sizeLimit and kubelet mounted
// it at the whole Pod memory limit. It returns the old and new sizes in bytes,
// with resized=false when nothing had to change. It needs CAP_SYS_ADMIN, so it
// runs before Setup drops it.
func SizeShm(percent int) (current, target int64, resized bool, err error) {
	limit, err := ReadCgroupMemoryLimit(CgroupRoot)
	if err != nil {
		return 0, 0, false, err
	}
	var st unix.Statfs_t
	if err := unix.Statfs(ShmPath, &st); err != nil {
		return 0, 0, false, fmt.Errorf("statfs %s: %w", ShmPath, err)
	}
	if st.Type != unix.TMPFS_MAGIC {
		return 0, 0, false, nil
	}
	current = int64(st.Blocks) * int64(st.Bsize) //nolint:unconvert // Bsize is int32 on some arches
	target = ShmTargetSize(limit, current, percent)
	if target == 0 {
		return current, current, false, nil
	}
	flags := uintptr(st.Flags)&shmKeptFlags | unix.MS_REMOUNT
	if err := unix.Mount("", ShmPath, "", flags, fmt.Sprintf("size=%d", target)); err != nil {
		return current, 0, false, fmt.Errorf("remount %s with size=%d: %w", ShmPath, target, err)
	}
	return current, target, true, nil
}
