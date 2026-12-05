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
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func captureStderr(t *testing.T, args []string) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	code := run(args, w)
	_ = w.Close()
	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	_ = r.Close()
	return code, string(buf[:n])
}

func TestRunNoopExitsZero(t *testing.T) {
	code, out := captureStderr(t, []string{"--noop"})
	if code != 0 {
		t.Fatalf("run(--noop) = %d, want 0; out=%s", code, out)
	}
	if !strings.Contains(out, "Noop complete") {
		t.Errorf("unexpected output: %q", out)
	}
}

func TestRunHoldExitsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- runWithContext(ctx, []string{"--hold"}, w)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	code := <-done
	_ = w.Close()
	_ = r.Close()
	if code != 0 {
		t.Fatalf("run(--hold) = %d, want 0", code)
	}
}

func TestRunSyncExitsZero(t *testing.T) {
	for _, flagName := range []string{"--sync", "--flush"} {
		code, out := captureStderr(t, []string{flagName})
		if code != 0 {
			t.Fatalf("run(%s) = %d, want 0; out=%s", flagName, code, out)
		}
		if !strings.Contains(out, "Synced filesystem") {
			t.Errorf("run(%s) output = %q", flagName, out)
		}
	}
}

func TestRunInstallCopiesBinary(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "devbox-init")
	code, out := captureStderr(t, []string{"--install=" + dst})
	if code != 0 {
		t.Fatalf("run(--install) = %d, want 0; out=%s", code, out)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("stat installed binary: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Errorf("installed binary is not executable: mode=%o", info.Mode())
	}
}

func TestRunInvalidFlagExitsOne(t *testing.T) {
	code, _ := captureStderr(t, []string{"--unknown-flag"})
	if code != 1 {
		t.Fatalf("run(--unknown-flag) = %d, want 1", code)
	}
}

func TestRunDockerFailsClosedWhenSocketMissing(t *testing.T) {
	missingRoot := filepath.Join(t.TempDir(), "rootdisk")
	missingDocker := filepath.Join(t.TempDir(), "docker")
	code, out := captureStderr(t, []string{
		"--root=" + missingRoot,
		"--docker",
		"--docker-mount=" + missingDocker,
		"--",
		"true",
	})
	if code != 1 {
		t.Fatalf("run(--docker with missing socket) = %d, want 1; out=%s", code, out)
	}
	if !strings.Contains(out, "docker-broker") {
		t.Fatalf("expected docker-broker error in stderr, got: %s", out)
	}
}
