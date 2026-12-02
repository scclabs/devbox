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
	"testing"
	"time"
)

const gib = int64(1) << 30

func writeCgroupFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadCgroupMemoryLimit(t *testing.T) {
	cases := []struct {
		name  string
		rel   string
		value string
		want  int64
	}{
		{name: "v2 limit", rel: "memory.max", value: "8589934592\n", want: 8 * gib},
		{name: "v2 unlimited", rel: "memory.max", value: "max\n", want: 0},
		{name: "v1 limit", rel: "memory/memory.limit_in_bytes", value: "4294967296\n", want: 4 * gib},
		{name: "v1 unlimited", rel: "memory/memory.limit_in_bytes", value: "9223372036854771712\n", want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeCgroupFile(t, root, tc.rel, tc.value)
			got, err := ReadCgroupMemoryLimit(root)
			if err != nil || got != tc.want {
				t.Fatalf("ReadCgroupMemoryLimit() = (%d, %v), want (%d, nil)", got, err, tc.want)
			}
		})
	}

	t.Run("no memory controller", func(t *testing.T) {
		got, err := ReadCgroupMemoryLimit(t.TempDir())
		if err != nil || got != 0 {
			t.Fatalf("ReadCgroupMemoryLimit() = (%d, %v), want (0, nil)", got, err)
		}
	})
	t.Run("garbage", func(t *testing.T) {
		root := t.TempDir()
		writeCgroupFile(t, root, "memory.max", "lots")
		if _, err := ReadCgroupMemoryLimit(root); err == nil {
			t.Fatal("ReadCgroupMemoryLimit() accepted an unparsable limit")
		}
	})
}

func TestShmTargetSize(t *testing.T) {
	cases := []struct {
		name           string
		limit, current int64
		want           int64
	}{
		{name: "node-sized tmpfs shrinks to half the limit", limit: 8 * gib, current: 1007 * gib, want: 4 * gib},
		{name: "already half", limit: 8 * gib, current: 4 * gib, want: 0},
		{name: "explicit smaller size is kept", limit: 8 * gib, current: 1 * gib, want: 0},
		{name: "no limit", limit: 0, current: 1007 * gib, want: 0},
		{name: "rounded down to pages", limit: 3*shmPageSize + 2, current: 1 * gib, want: shmPageSize},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShmTargetSize(tc.limit, tc.current); got != tc.want {
				t.Fatalf("ShmTargetSize(%d, %d) = %d, want %d", tc.limit, tc.current, got, tc.want)
			}
		})
	}
}

func TestBootSizesShmOnlyWhenAsked(t *testing.T) {
	for _, auto := range []bool{false, true} {
		root := newRootDisk(t)
		h := newBootHarness()
		opts := h.options(root)
		opts.ShmAutoSize = auto
		calls := 0
		opts.ShmFn = func() (int64, int64, bool, error) {
			calls++
			if len(h.setups) != 0 {
				t.Error("/dev/shm was sized after Setup dropped CAP_SYS_ADMIN")
			}
			return 1007 * gib, 4 * gib, true, nil
		}

		done := make(chan runResult, 1)
		go func() {
			code, err := Boot(opts)
			done <- runResult{code: code, err: err}
		}()
		h.child.exits <- 0
		if got := waitResult(t, done); got.err != nil {
			t.Fatalf("Boot() error = %v", got.err)
		}
		want := 0
		if auto {
			want = 1
		}
		if calls != want {
			t.Fatalf("ShmAutoSize=%t: ShmFn called %d times, want %d", auto, calls, want)
		}
	}
}

func TestBootContinuesWhenShmSizingFails(t *testing.T) {
	root := newRootDisk(t)
	h := newBootHarness()
	opts := h.options(root)
	opts.ShmAutoSize = true
	opts.ShmFn = func() (int64, int64, bool, error) { return 0, 0, false, errors.New("EPERM") }

	done := make(chan runResult, 1)
	go func() {
		code, err := Boot(opts)
		done <- runResult{code: code, err: err}
	}()
	select {
	case h.child.exits <- 0:
	case <-time.After(5 * time.Second):
		t.Fatal("Boot never started the command after a /dev/shm sizing failure")
	}
	if got := waitResult(t, done); got.err != nil || got.code != 0 {
		t.Fatalf("Boot() = (%d, %v), want (0, nil)", got.code, got.err)
	}
}
