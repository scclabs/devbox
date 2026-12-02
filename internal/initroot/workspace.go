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
	"io"
	"os"
	"path/filepath"
)

const (
	// LegacyWorkspaceDir is the root disk subdirectory older operators mounted
	// at /workspace via a subPath, outside the OverlayFS upper/ directory.
	LegacyWorkspaceDir = "workspace"
	// legacyWorkspaceConflictName is where the legacy directory lands inside
	// upper/workspace when that already holds data of its own.
	legacyWorkspaceConflictName = "rootdisk-workspace"
)

// ErrLegacyWorkspaceConflict reports that neither migration target was free;
// the legacy directory is left untouched rather than merged or overwritten.
var ErrLegacyWorkspaceConflict = errors.New("legacy workspace migration target already exists")

// MigrateLegacyWorkspace moves <root>/workspace, which operators that mounted
// a persistent /workspace subPath left behind, into upper/workspace so the
// data stays visible at /workspace now that the subPath mount is gone. It
// returns the destination relative to the root disk, or "" when there was
// nothing to move.
//
// The rename stays on the root disk filesystem, so it is atomic and copies
// nothing. When upper/workspace already holds data (written before the subPath
// mount existed), the legacy tree is nested under it as rootdisk-workspace
// instead of being merged. It must run before the overlay is mounted: changing
// upper/ under a live overlay is undefined.
func MigrateLegacyWorkspace(root string) (string, error) {
	src := filepath.Join(root, LegacyWorkspaceDir)
	info, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("stat legacy workspace: %w", err)
	}
	if !info.IsDir() {
		return "", nil
	}

	empty, err := dirIsEmpty(src)
	if err != nil {
		return "", err
	}
	if empty {
		if err := os.Remove(src); err != nil {
			return "", fmt.Errorf("remove empty legacy workspace: %w", err)
		}
		return "", nil
	}

	if err := os.MkdirAll(filepath.Join(root, UpperDir), 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", UpperDir, err)
	}
	dst := filepath.Join(UpperDir, LegacyWorkspaceDir)
	dstInfo, err := os.Lstat(filepath.Join(root, dst))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return "", fmt.Errorf("stat %s: %w", dst, err)
	case dstInfo.IsDir():
		dstEmpty, err := dirIsEmpty(filepath.Join(root, dst))
		if err != nil {
			return "", err
		}
		if dstEmpty {
			// An empty upper/workspace is the placeholder the old subPath bind
			// left behind; the legacy tree replaces it.
			if err := os.Remove(filepath.Join(root, dst)); err != nil {
				return "", fmt.Errorf("remove placeholder %s: %w", dst, err)
			}
		} else {
			dst = filepath.Join(dst, legacyWorkspaceConflictName)
			if _, err := os.Lstat(filepath.Join(root, dst)); err == nil {
				return "", fmt.Errorf("%w: %s", ErrLegacyWorkspaceConflict, dst)
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("stat %s: %w", dst, err)
			}
		}
	default:
		return "", fmt.Errorf("%w: %s is not a directory", ErrLegacyWorkspaceConflict, dst)
	}

	if err := os.Rename(src, filepath.Join(root, dst)); err != nil {
		return "", fmt.Errorf("move legacy workspace to %s: %w", dst, err)
	}
	return dst, nil
}

func dirIsEmpty(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(1)
	if len(names) > 0 {
		return false, nil
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	return true, nil
}
