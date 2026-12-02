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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// ShmPath is the memory-backed shared memory mount sized at boot.
	ShmPath = "/dev/shm"
	// CgroupRoot is where the container's own cgroup is mounted.
	CgroupRoot = "/sys/fs/cgroup"

	// shmPageSize rounds the tmpfs size down to whole pages.
	shmPageSize = 4096
	// cgroupV1Unlimited is the smallest memory.limit_in_bytes cgroup v1
	// reports for "no limit" (PAGE_COUNTER_MAX rounded to the page size).
	cgroupV1Unlimited = int64(1) << 62
)

// ReadCgroupMemoryLimit returns the memory limit of the cgroup mounted at
// root in bytes, or 0 when there is none. Both cgroup v2 (memory.max) and v1
// (memory/memory.limit_in_bytes) layouts are understood.
func ReadCgroupMemoryLimit(root string) (int64, error) {
	raw, err := os.ReadFile(filepath.Join(root, "memory.max"))
	if errors.Is(err, os.ErrNotExist) {
		raw, err = os.ReadFile(filepath.Join(root, "memory", "memory.limit_in_bytes"))
	}
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read cgroup memory limit: %w", err)
	}
	value := strings.TrimSpace(string(raw))
	if value == "max" {
		return 0, nil
	}
	limit, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse cgroup memory limit %q: %w", value, err)
	}
	if limit <= 0 || limit >= cgroupV1Unlimited {
		return 0, nil
	}
	return limit, nil
}

// ShmTargetSize returns the size /dev/shm must shrink to so it holds at most
// half of the container's memory limit, or 0 when it already does or no limit
// is known. It never grows /dev/shm: an explicit smaller sizeLimit wins.
func ShmTargetSize(memoryLimit, current int64) int64 {
	if memoryLimit <= 0 {
		return 0
	}
	target := memoryLimit / 2 / shmPageSize * shmPageSize
	if target <= 0 || current <= target {
		return 0
	}
	return target
}
