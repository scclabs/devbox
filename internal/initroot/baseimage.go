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

// Package initroot implements the unprivileged PID 1 supervisor for DevBox
// containers (devbox-init) and shared root-disk metadata readers consumed by
// devbox-commit.
//
// Persistent OverlayFS assembly, base-image pinning, rebase resets, and
// /dev/shm sizing are performed on the host by scclabs/overlay-nri before runc
// runs pivot_root and applies RuntimeDefault Seccomp.
package initroot

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const maxMetaFileBytes = 1 << 20

// Directory layout inside the root disk PVC (shared with overlay-nri and devbox-commit).
const (
	UpperDir        = "upper"
	WorkDir         = "work"
	MetaDir         = ".meta"
	BaseImageFile   = "base-image.json"
	OpaqueIndexFile = "opaque-dirs.json"
)

// BaseImageMeta pins the base image the upper layer was created against.
// Written by host-side overlay-nri and read by devbox-commit.
type BaseImageMeta struct {
	ImageRef       string    `json:"imageRef"`
	ImageDigest    string    `json:"imageDigest"`
	CreatedAt      time.Time `json:"createdAt"`
	RebaseCount    int       `json:"rebaseCount"`
	XattrNamespace string    `json:"xattrNamespace,omitempty"`
}

// ReadBaseImageMeta loads .meta/base-image.json from a mounted root disk.
func ReadBaseImageMeta(root string) (*BaseImageMeta, error) {
	var meta BaseImageMeta
	if err := readJSONInRoot(root, filepath.Join(MetaDir, BaseImageFile), &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

// ReadOpaqueIndex loads legacy .meta/opaque-dirs.json when present (written by
// pre-userxattr DevBox volumes). Newer volumes store user.overlay.opaque
// directly on upper/ directories so devbox-commit reads them natively.
func ReadOpaqueIndex(root string) ([]string, error) {
	var dirs []string
	if err := readJSONInRoot(root, filepath.Join(MetaDir, OpaqueIndexFile), &dirs); err != nil {
		return nil, err
	}
	return dirs, nil
}

// readJSONInRoot reads a bounded JSON file confined to root via os.OpenRoot so
// symlinks inside .meta/ cannot escape the root disk volume into container
// secrets such as /registry/config.json.
func readJSONInRoot(rootPath, rel string, v any) error {
	r, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()

	if info, err := r.Lstat(MetaDir); err != nil {
		return err
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s is not a regular directory", MetaDir)
	}
	if info, err := r.Lstat(rel); err != nil {
		return err
	} else if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", rel)
	}

	f, err := r.Open(rel)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxMetaFileBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxMetaFileBytes {
		return fmt.Errorf("%s exceeds maximum metadata size of %d bytes", rel, maxMetaFileBytes)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("parse %s: %w", filepath.Join(rootPath, rel), err)
	}
	return nil
}
