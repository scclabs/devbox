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

package commit

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDirSourceReadsUserOverlayXattrs(t *testing.T) {
	upper := t.TempDir()
	opaqueDir := filepath.Join(upper, "etc/replaced")
	if err := os.MkdirAll(opaqueDir, 0o755); err != nil {
		t.Fatalf("mkdir opaque: %v", err)
	}
	if err := unix.Setxattr(opaqueDir, xattrUserOpaque, []byte("y"), 0); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTSUP) {
			t.Skipf("filesystem does not support user.* xattrs: %v", err)
		}
		t.Fatalf("set user.overlay.opaque: %v", err)
	}
	if err := os.WriteFile(filepath.Join(opaqueDir, "new.conf"), []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("write new.conf: %v", err)
	}

	whFile := filepath.Join(upper, "etc/deleted.conf")
	if err := os.WriteFile(whFile, nil, 0o644); err != nil {
		t.Fatalf("write whiteout placeholder: %v", err)
	}
	if err := unix.Setxattr(whFile, xattrUserWhiteout, []byte(""), 0); err != nil {
		t.Fatalf("set user.overlay.whiteout: %v", err)
	}

	var buf bytes.Buffer
	stats, err := WriteLayer(&buf, Options{UpperDir: upper})
	if err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}
	if stats.OpaqueDirs != 1 || stats.Whiteouts != 1 || stats.Files != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	seen := map[string]bool{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		seen[hdr.Name] = true
	}
	for _, want := range []string{"etc/replaced/.wh..wh..opq", "etc/replaced/new.conf", "etc/.wh.deleted.conf"} {
		if !seen[want] {
			t.Errorf("missing expected tar entry %q; seen=%v", want, seen)
		}
	}
	if seen["etc/deleted.conf"] {
		t.Errorf("raw whiteout file etc/deleted.conf leaked into tar")
	}
}

func TestDirSourceOpenRejectsFIFOWithoutHanging(t *testing.T) {
	upper := t.TempDir()
	fifoPath := filepath.Join(upper, "pipe")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	src, err := OpenDirSource(upper)
	if err != nil {
		t.Fatalf("OpenDirSource: %v", err)
	}
	defer func() { _ = src.Close() }()

	if f, err := src.Open("pipe", nil); err == nil {
		_ = f.Close()
		t.Fatal("expected DirSource.Open to reject FIFO")
	}
}

func TestDirSourcePreservesSafeUserXattrs(t *testing.T) {
	upper := t.TempDir()
	filePath := filepath.Join(upper, "note.txt")
	if err := os.WriteFile(filePath, []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}
	if err := unix.Setxattr(filePath, "user.custom.tag", []byte("abc"), 0); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTSUP) {
			t.Skipf("filesystem does not support user.* xattrs: %v", err)
		}
		t.Fatalf("set user.custom.tag: %v", err)
	}

	var buf bytes.Buffer
	if _, err := WriteLayer(&buf, Options{UpperDir: upper}); err != nil {
		t.Fatalf("WriteLayer: %v", err)
	}
	layer := readLayer(t, buf.Bytes())
	entry, ok := layer["note.txt"]
	if !ok {
		t.Fatal("note.txt missing from layer")
	}
	if got := entry.header.PAXRecords["SCHILY.xattr.user.custom.tag"]; got != "abc" {
		t.Errorf("SCHILY.xattr.user.custom.tag = %q, want abc", got)
	}
}

func TestIsOpenat2UnavailableMatchesSeccompEPERMAndENOSYS(t *testing.T) {
	if !isOpenat2Unavailable(syscall.ENOSYS) {
		t.Error("expected ENOSYS to trigger openat2 fallback")
	}
	if !isOpenat2Unavailable(syscall.EPERM) {
		t.Error("expected EPERM (seccomp) to trigger openat2 fallback")
	}
	for _, err := range []error{syscall.EACCES, syscall.ELOOP, syscall.EXDEV, syscall.ENOENT} {
		if isOpenat2Unavailable(err) {
			t.Errorf("did not expect %v to trigger openat2 fallback", err)
		}
	}
}

func TestOpenatBeneathFallbackBlocksSymlinkEscapeAndReadsXattrs(t *testing.T) {
	upper := t.TempDir()
	outside := filepath.Join(t.TempDir(), "host-secret.txt")
	if err := os.WriteFile(outside, []byte("host-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(upper, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, "sub", "ok.txt"), []byte("safe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(upper, "sub", "escape-leaf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(upper, "escape-dir")); err != nil {
		t.Fatal(err)
	}

	h, err := openDirHandle(upper)
	if err != nil {
		t.Fatalf("openDirHandle: %v", err)
	}
	defer func() { _ = h.close() }()

	fd, err := openatBeneathFallback(h, upper, "sub/ok.txt", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW)
	if err != nil {
		t.Fatalf("openatBeneathFallback valid file: %v", err)
	}
	_ = unix.Close(fd)

	if badFD, err := openatBeneathFallback(h, upper, "sub/escape-leaf", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW); err == nil {
		_ = unix.Close(badFD)
		t.Fatal("expected symlink leaf to fail under O_NOFOLLOW")
	}
	if badFD, err := openatBeneathFallback(h, upper, "escape-dir/host-secret.txt", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW); err == nil {
		_ = unix.Close(badFD)
		t.Fatal("expected intermediate directory symlink to fail under openatBeneathFallback")
	}
}
