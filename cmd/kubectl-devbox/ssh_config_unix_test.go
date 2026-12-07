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

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSSHConfigUnixNonRegularAndNoFollow(t *testing.T) {
	t.Parallel()

	target := sshTarget{User: testSSHConfigUser, Host: testGWHost, Port: "2222"}

	t.Run("rejects FIFO directly, via symlink, and in readSSHConfigFile without blocking", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		fifoPath := filepath.Join(root, "ssh_fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}

		if err := writeSSHConfigFile(fifoPath, testNS, testBoxName, target); err == nil ||
			!strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("direct FIFO error = %v, want not a regular file", err)
		}

		linkPath := filepath.Join(root, "config-link")
		if err := os.Symlink(fifoPath, linkPath); err != nil {
			t.Fatalf("symlink to FIFO: %v", err)
		}
		if err := writeSSHConfigFile(linkPath, testNS, testBoxName, target); err == nil ||
			!strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("symlink to FIFO error = %v, want not a regular file", err)
		}

		if _, err := readSSHConfigFile(fifoPath); err == nil ||
			!strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("readSSHConfigFile(FIFO) error = %v, want not a regular file", err)
		}
	})

	t.Run("rejects device node /dev/zero via symlink and in readSSHConfigFile", func(t *testing.T) {
		t.Parallel()
		if _, err := os.Stat("/dev/zero"); err != nil {
			t.Skip("/dev/zero not available")
		}
		root := t.TempDir()
		linkPath := filepath.Join(root, "zero-link")
		if err := os.Symlink("/dev/zero", linkPath); err != nil {
			t.Fatalf("symlink to /dev/zero: %v", err)
		}
		if err := writeSSHConfigFile(linkPath, testNS, testBoxName, target); err == nil ||
			!strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("symlink to /dev/zero error = %v, want not a regular file", err)
		}
		if _, err := readSSHConfigFile("/dev/zero"); err == nil ||
			!strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("readSSHConfigFile(/dev/zero) error = %v, want not a regular file", err)
		}
	})

	t.Run("readSSHConfigFile uses O_NOFOLLOW to reject symlink swap", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		realFile := filepath.Join(root, "real")
		if err := os.WriteFile(realFile, []byte("Host secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(root, "swapped-link")
		if err := os.Symlink(realFile, linkPath); err != nil {
			t.Fatal(err)
		}
		if _, err := readSSHConfigFile(linkPath); err == nil {
			t.Fatal("expected readSSHConfigFile to reject symlink via O_NOFOLLOW")
		}
	})
}
