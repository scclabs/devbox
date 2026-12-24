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
	"math"
	"time"

	"golang.org/x/sys/unix"
)

func statPTSEntry(path string) (ino uint64, atime time.Time, ok bool) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return 0, time.Time{}, false
	}
	return st.Ino, time.Unix(st.Atim.Sec, st.Atim.Nsec).UTC(), true
}

func readDiskUsage(path string) (used, total uint64, percent int) {
	if path == "" {
		return 0, 0, 0
	}
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil || st.Blocks == 0 || st.Bsize <= 0 {
		return 0, 0, 0
	}
	return computeDiskUsage(st.Blocks, st.Bavail, uint64(st.Bsize))
}

func checkDiskReadOnly(rootPath, probePath string) bool {
	if rootPath != "" {
		var st unix.Statfs_t
		if err := unix.Statfs(rootPath, &st); err == nil && st.Flags&unix.ST_RDONLY != 0 {
			return true
		}
	}
	return probePathReadOnly(resolveRootProbePath(rootPath, probePath))
}

func computeDiskUsage(blocks, bavail, bsize uint64) (used, total uint64, percent int) {
	if blocks == 0 || bsize == 0 {
		return 0, 0, 0
	}
	var usedBlocks uint64
	if blocks > bavail {
		usedBlocks = blocks - bavail
	}
	if blocks > math.MaxUint64/bsize {
		total = math.MaxUint64
	} else {
		total = blocks * bsize
	}
	if usedBlocks > math.MaxUint64/bsize {
		used = math.MaxUint64
	} else {
		used = usedBlocks * bsize
	}
	if usedBlocks >= blocks {
		return used, total, 100
	}
	// Use float64 scaling so filesystems above 184 PiB never overflow uint64 in used*100.
	percent = int((float64(usedBlocks) * 100) / float64(blocks))
	return used, total, min(max(percent, 0), 100)
}
