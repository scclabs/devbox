//go:build !linux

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
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The commit builder runs on cluster nodes, which are Linux. These fallbacks
// keep the package and its tests compiling on a developer workstation while
// enforcing os.OpenRoot confinement; whiteout xattr detection and hardlink
// dedup are inactive outside Linux.

func osStat(name string) (os.FileInfo, error) { return os.Stat(name) }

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

func openRegularInRoot(rootPath, rel string) (*os.File, error) {
	r, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	if err := ensureNoSymlinkAncestors(r, rel); err != nil {
		return nil, err
	}
	if info, err := r.Lstat(rel); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", rel)
	}
	f, err := r.Open(rel)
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

func inodeOf(os.FileInfo) (uint64, bool) { return 0, false }

func hasUserOpaqueXattrInRoot(string, string) bool { return false }

func hasUserWhiteoutXattrInRoot(string, string) bool { return false }
