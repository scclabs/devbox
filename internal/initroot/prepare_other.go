//go:build !unix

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
	"strings"
)

func statOwnerUID(os.FileInfo) (uint32, bool) {
	return 0, false
}

func isReadOnlyFSErr(error) bool {
	return false
}

func defaultFchownEntry(_ int, path string, uid, gid int) error {
	return lchownEntry(path, uid, gid)
}

func verifyNoSymlinkAncestors(clean string, create bool, perm os.FileMode) error {
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("path %q must be absolute", clean)
	}
	vol := filepath.VolumeName(clean)
	rest := strings.TrimPrefix(strings.TrimPrefix(clean, vol), string(filepath.Separator))
	cur := vol + string(filepath.Separator)
	for part := range strings.SplitSeq(rest, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if !create {
				return os.ErrNotExist
			}
			if mkErr := os.Mkdir(cur, perm); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return mkErr
			}
			info, err = os.Lstat(cur)
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path component %s is a symlink: %w", cur, errSymlinkBlocked)
		}
		if !info.IsDir() {
			return fmt.Errorf("path component %s is not a directory", cur)
		}
	}
	return nil
}

func ensureNonRootWorkDirPath(clean string, uid, gid int) error {
	if err := verifyNoSymlinkAncestors(filepath.Dir(clean), true, 0o755); err != nil {
		return fmt.Errorf("verify working directory parent %s: %w", filepath.Dir(clean), err)
	}
	info, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(clean, 0o755); mkErr != nil {
			return fmt.Errorf("create working directory %s: %w", clean, mkErr)
		}
		if chownErr := fchownEntry(-1, clean, uid, gid); chownErr != nil {
			return fmt.Errorf("chown working directory %s: %w", clean, chownErr)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("lstat working directory %s: %w", clean, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	ownerUID, ok := fileOwnerUID(info)
	if !ok || ownerUID != 0 {
		return nil
	}
	f, openErr := os.Open(clean)
	if openErr != nil {
		return fmt.Errorf("open working directory %s: %w", clean, openErr)
	}
	defer func() { _ = f.Close() }()
	empty, emptyErr := isFileDirEmpty(f)
	if emptyErr != nil {
		return fmt.Errorf("read working directory %s: %w", clean, emptyErr)
	}
	if !empty {
		return nil
	}
	if err := fchownEntry(-1, clean, uid, gid); err != nil {
		return fmt.Errorf("chown working directory %s: %w", clean, err)
	}
	return nil
}

func statRegularNoFollow(dst string) error {
	clean := filepath.Clean(dst)
	if err := verifyNoSymlinkAncestors(filepath.Dir(clean), false, 0); err != nil {
		return err
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("file %s is a symlink: %w", clean, errSymlinkBlocked)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("file %s is not a regular file", clean)
	}
	return nil
}

func writeFileAtomicNoFollow(dst string, data []byte, perm os.FileMode, syncFile bool) error {
	clean := filepath.Clean(dst)
	dir := filepath.Dir(clean)
	if err := verifyNoSymlinkAncestors(dir, true, 0o755); err != nil {
		return err
	}
	if info, err := os.Lstat(clean); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("destination %s is a symlink: %w", clean, errSymlinkBlocked)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("destination %s is not a regular file", clean)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".devbox-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if syncFile {
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, clean); err != nil {
		return err
	}
	cleanup = false
	return nil
}
