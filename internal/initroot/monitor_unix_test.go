//go:build unix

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
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestResolveRootProbePath(t *testing.T) {
	t.Parallel()

	if got := resolveRootProbePath("", ""); got != DefaultRootProbePath {
		t.Fatalf("resolveRootProbePath('', '') = %q, want %q", got, DefaultRootProbePath)
	}
	if got := resolveRootProbePath("/", ""); got != DefaultRootProbePath {
		t.Fatalf("resolveRootProbePath('/', '') = %q, want %q", got, DefaultRootProbePath)
	}
	if got := resolveRootProbePath("/tmp/root", ""); got != "/tmp/root/.rw-probe" {
		t.Fatalf("resolveRootProbePath('/tmp/root', '') = %q, want /tmp/root/.rw-probe", got)
	}
	if got := resolveRootProbePath("/", "/custom/probe"); got != "/custom/probe" {
		t.Fatalf("resolveRootProbePath('/', '/custom/probe') = %q, want /custom/probe", got)
	}
}

func TestProbePathReadOnlyWritableAndSymlinkSafety(t *testing.T) {
	t.Parallel()

	realDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir symlinks: %v", err)
	}

	probe := filepath.Join(realDir, "var", "lib", "devbox", ".rw-probe")
	if probePathReadOnly(probe) {
		t.Fatalf("probePathReadOnly(%q) = true on writable directory, want false", probe)
	}
	info1, err := os.Lstat(probe)
	if err != nil {
		t.Fatalf("expected sentinel %q to be created: %v", probe, err)
	}
	if info1.Size() != 0 {
		t.Fatalf("sentinel size = %d, want 0", info1.Size())
	}

	// Second call opens the existing zero-byte sentinel without recreating or modifying it.
	if probePathReadOnly(probe) {
		t.Fatalf("second probePathReadOnly(%q) = true, want false", probe)
	}
	info2, err := os.Lstat(probe)
	if err != nil {
		t.Fatalf("stat sentinel after second probe: %v", err)
	}
	if !os.SameFile(info1, info2) || !info1.ModTime().Equal(info2.ModTime()) {
		t.Fatalf("second probe should not modify sentinel inode or mtime: before=%+v after=%+v", info1, info2)
	}

	// Symlink parent or leaf must fail safe (return false without following or creating victim files).
	victimDir := filepath.Join(realDir, "victim")
	if err := os.MkdirAll(victimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(realDir, "link-dir")
	if err := os.Symlink(victimDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if probePathReadOnly(filepath.Join(linkDir, ".rw-probe")) {
		t.Fatal("symlink parent must not be misreported as read-only")
	}
	if _, err := os.Lstat(filepath.Join(victimDir, ".rw-probe")); !os.IsNotExist(err) {
		t.Fatalf("symlink parent was traversed: err=%v", err)
	}

	victimFile := filepath.Join(victimDir, "target")
	if err := os.WriteFile(victimFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkLeaf := filepath.Join(realDir, "var", "lib", "devbox", ".link-probe")
	if err := os.Symlink(victimFile, linkLeaf); err != nil {
		t.Fatal(err)
	}
	if probePathReadOnly(linkLeaf) {
		t.Fatal("symlink leaf must not be misreported as read-only")
	}

	// Non-absolute and root paths fail safe.
	if probePathReadOnly("") || probePathReadOnly("/") || probePathReadOnly("relative/.rw-probe") {
		t.Fatal("invalid probe paths must return false")
	}

	// A FIFO placed at .rw-probe must NOT block O_WRONLY or deadlock PID 1 boot.
	fifoPath := filepath.Join(realDir, "var", "lib", "devbox", ".fifo-probe")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	done := make(chan bool, 1)
	go func() {
		done <- probePathReadOnly(fifoPath)
	}()
	select {
	case ro := <-done:
		if ro {
			t.Fatal("FIFO probe path must not be misreported as read-only")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probePathReadOnly deadlocked on FIFO .rw-probe")
	}
}
