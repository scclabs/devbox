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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// The commit builder runs on cluster nodes, which are Linux. These fallbacks
// keep the package and its tests compiling on a developer workstation while
// enforcing os.OpenRoot confinement; whiteout/PAX xattr detection and hardlink
// dedup are inactive outside Linux.

type dirHandle struct {
	osRoot *os.Root
}

func openDirHandle(rootPath string) (*dirHandle, error) {
	r, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	return &dirHandle{osRoot: r}, nil
}

func (h *dirHandle) close() error {
	if h == nil || h.osRoot == nil {
		return nil
	}
	err := h.osRoot.Close()
	h.osRoot = nil
	return err
}

func osStat(name string) (os.FileInfo, error) { return os.Stat(name) }

func withOSRoot[T any](h *dirHandle, rootPath string, fn func(*os.Root) (T, error)) (T, error) {
	if h != nil && h.osRoot != nil {
		return fn(h.osRoot)
	}
	r, err := os.OpenRoot(rootPath)
	if err != nil {
		var zero T
		return zero, err
	}
	defer func() { _ = r.Close() }()
	return fn(r)
}

func readlinkInRoot(h *dirHandle, rootPath, rel string) (string, error) {
	return withOSRoot(h, rootPath, func(r *os.Root) (string, error) {
		if err := ensureNoSymlinkAncestors(r, rel); err != nil {
			return "", err
		}
		return r.Readlink(rel)
	})
}

func openRegularInRoot(h *dirHandle, rootPath, rel string) (*openedRegularFile, error) {
	return withOSRoot(h, rootPath, func(r *os.Root) (*openedRegularFile, error) {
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
		var uid, gid int
		var hasOwner bool
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
			uid, gid, hasOwner = int(st.Uid), int(st.Gid), true
		}
		return &openedRegularFile{
			File:     f,
			uid:      uid,
			gid:      gid,
			hasOwner: hasOwner,
		}, nil
	})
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

func hasUserOpaqueXattrInRoot(*dirHandle, string, string) bool { return false }

func hasUserWhiteoutXattrInRoot(*dirHandle, string, string) bool { return false }

func xattrsInRoot(*dirHandle, string, string, fs.FileInfo, int, bool) (map[string][]byte, error) {
	return nil, nil
}

func xattrsFromRegularFile(*os.File, int, bool) (map[string][]byte, error) {
	return nil, nil
}
