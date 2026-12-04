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
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// TestFindRootDiskMetaThroughProcfs runs the real lookup against this test
// process's own descriptors, standing in for PID 1's.
func TestFindRootDiskMetaThroughProcfs(t *testing.T) {
	base := t.TempDir()
	var st unix.Statfs_t
	if err := unix.Statfs(base, &st); err != nil {
		t.Fatal(err)
	}
	if int64(st.Type) == overlayFSMagic { //nolint:unconvert // Type is int32 on 32-bit architectures
		t.Skip("the temp dir is on overlayfs, which the lookup deliberately ignores")
	}

	meta := filepath.Join(base, MetaDir)
	mustMkdir(t, meta)
	mustWrite(t, filepath.Join(meta, BaseImageFile))
	held, err := os.Open(meta)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()

	procRoot := filepath.Join(base, "proc")
	mustMkdir(t, procRoot)
	if err := os.Symlink("/proc/self", filepath.Join(procRoot, "1")); err != nil {
		t.Fatal(err)
	}

	f, err := FindRootDiskMeta(procRoot)
	if err != nil {
		t.Fatalf("FindRootDiskMeta() error = %v", err)
	}
	defer func() { _ = f.Close() }()

	var got, want unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &got); err != nil {
		t.Fatal(err)
	}
	if err := unix.Fstat(int(held.Fd()), &want); err != nil {
		t.Fatal(err)
	}
	if got.Dev != want.Dev || got.Ino != want.Ino {
		t.Errorf("FindRootDiskMeta() opened %s, want the held .meta directory", f.Name())
	}
}

func TestRefreshOpaqueIndexAtThroughMetaFD(t *testing.T) {
	base := t.TempDir()
	upper := filepath.Join(base, UpperDir)
	meta := filepath.Join(base, MetaDir)
	opaqueDir := filepath.Join(upper, "etc", "replaced")
	plainDir := filepath.Join(upper, "opt", "plain")
	mustMkdir(t, opaqueDir)
	mustMkdir(t, plainDir)
	mustMkdir(t, meta)

	if err := unix.Setxattr(opaqueDir, "user.overlay.opaque", []byte("y"), 0); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTSUP) {
			t.Skipf("filesystem does not support user xattrs: %v", err)
		}
		t.Fatalf("set user.overlay.opaque: %v", err)
	}

	metaFD, err := unix.Open(meta, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open meta dir: %v", err)
	}
	defer func() { _ = unix.Close(metaFD) }()

	dirs, err := RefreshOpaqueIndexAt(metaFD)
	if err != nil {
		t.Fatalf("RefreshOpaqueIndexAt() error = %v", err)
	}
	want := []string{"etc/replaced"}
	if !slices.Equal(dirs, want) {
		t.Fatalf("RefreshOpaqueIndexAt() = %v, want %v", dirs, want)
	}

	stored, err := ReadOpaqueIndex(base)
	if err != nil {
		t.Fatalf("ReadOpaqueIndex() error = %v", err)
	}
	if !slices.Equal(stored, want) {
		t.Errorf("ReadOpaqueIndex() = %v, want %v", stored, want)
	}

	entries, err := os.ReadDir(meta)
	if err != nil {
		t.Fatalf("read meta dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Errorf("leftover staging file in .meta: %s", entry.Name())
		}
	}
}

// A single OpaqueSnapshot handle is reused across boot and shutdown refreshes.
// Rewinding UpperFD on every scan ensures the second Refresh does not read at
// EOF and wipe opaque-dirs.json back to [].
func TestOpaqueSnapshotRefreshCanBeCalledRepeatedly(t *testing.T) {
	base := t.TempDir()
	mustMkdir(t, filepath.Join(base, UpperDir, "etc", "first"))
	mustMkdir(t, filepath.Join(base, MetaDir))

	if err := unix.Setxattr(filepath.Join(base, UpperDir, "etc", "first"), "user.overlay.opaque", []byte("y"), 0); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTSUP) {
			t.Skipf("filesystem does not support user xattrs: %v", err)
		}
		t.Fatalf("set user.overlay.opaque: %v", err)
	}

	snap, err := OpenOpaqueSnapshot(base)
	if err != nil {
		t.Fatalf("OpenOpaqueSnapshot() error = %v", err)
	}
	defer func() { _ = snap.Close() }()

	first, err := snap.Refresh()
	if err != nil {
		t.Fatalf("first Refresh() error = %v", err)
	}
	if !slices.Equal(first, []string{"etc/first"}) {
		t.Fatalf("first Refresh() = %v, want [etc/first]", first)
	}

	secondDir := filepath.Join(base, UpperDir, "opt", "second")
	mustMkdir(t, secondDir)
	if err := unix.Setxattr(secondDir, "user.overlay.opaque", []byte("y"), 0); err != nil {
		t.Fatalf("set second user.overlay.opaque: %v", err)
	}

	second, err := snap.Refresh()
	if err != nil {
		t.Fatalf("second Refresh() error = %v", err)
	}
	want := []string{"etc/first", "opt/second"}
	if !slices.Equal(second, want) {
		t.Fatalf("second Refresh() = %v, want %v", second, want)
	}
}
