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

import "golang.org/x/sys/unix"

func readDiskUsage(path string) (used, total uint64, percent int) {
	if path == "" {
		return 0, 0, 0
	}
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil || st.Blocks == 0 {
		return 0, 0, 0
	}
	bsize := uint64(st.Bsize)
	total = st.Blocks * bsize
	avail := st.Bavail * bsize
	if total > avail {
		used = total - avail
	}
	percent = int((used * 100) / total)
	return used, total, percent
}
