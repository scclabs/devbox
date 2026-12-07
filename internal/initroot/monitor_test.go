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
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestApplyCPUThreadEnvDefaults(t *testing.T) {
	cg := t.TempDir()
	if err := os.WriteFile(filepath.Join(cg, "cpu.max"), []byte("800000 100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg, "cpuset.cpus.effective"), []byte("0-3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// cpuset (4) is tighter than cpu.max (8), and explicit user OMP_NUM_THREADS=2 must win.
	env := ApplyCPUThreadEnvDefaults([]string{testPathEnv, "OMP_NUM_THREADS=2"}, cg)
	if !slices.Contains(env, "OMP_NUM_THREADS=2") || slices.Contains(env, "OMP_NUM_THREADS=4") {
		t.Fatalf("user OMP_NUM_THREADS was overwritten: %v", env)
	}
	for _, want := range []string{"MKL_NUM_THREADS=4", "OPENBLAS_NUM_THREADS=4", "NUMEXPR_NUM_THREADS=4", "GOMAXPROCS=4"} {
		if !slices.Contains(env, want) {
			t.Errorf("missing %q in %v", want, env)
		}
	}
}

func TestMonitorSamplesCPUOOMGPUAndIdleCheck(t *testing.T) {
	dir := t.TempDir()
	cg := filepath.Join(dir, "cgroup")
	proc := filepath.Join(dir, "proc")
	statePath := filepath.Join(dir, "state.json")
	if err := os.MkdirAll(cg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(proc, "42", "fd"), 0o755); err != nil {
		t.Fatal(err)
	}

	write := func(p, content string) {
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(cg, "cpu.stat"), "usage_usec 1000000\n")
	write(filepath.Join(cg, "io.stat"), "252:96 rbytes=0 wbytes=0\n")
	write(filepath.Join(cg, "memory.events"), "oom_kill 0\n")
	write(filepath.Join(cg, "memory.max"), "34359738368\n")

	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	m := NewMonitor(statePath)
	m.CgroupDir = cg
	m.ProcDir = proc
	m.Now = func() time.Time { return now }
	m.SampleOnce()

	// Advance 30s with 15s of CPU usage (0.5 core > 0.2 threshold) and 1 OOM kill.
	now = now.Add(30 * time.Second)
	write(filepath.Join(cg, "cpu.stat"), "usage_usec 16000000\n")
	write(filepath.Join(cg, "memory.events"), "oom_kill 1\n")
	m.SampleOnce()

	res := checkIdleWith(statePath, proc, 5*time.Minute, now.Add(2*time.Minute))
	if !res.Active || res.Reason != "cpu" || res.OOMKills != 1 {
		t.Fatalf("expected active cpu + 1 oom kill, got %+v", res)
	}

	banner := FormatDiagnosticBanner(RuntimeState{
		OOMKills:         1,
		MemoryLimitBytes: 32 * 1024 * 1024 * 1024,
		LastOOMAt:        now,
		RootDiskPercent:  94,
		RootDiskUsed:     47 * 1024 * 1024 * 1024,
		RootDiskTotal:    50 * 1024 * 1024 * 1024,
	})
	if !strings.Contains(banner, "Kernel OOM killer terminated 1 process(es)") ||
		!strings.Contains(banner, "32.0Gi") ||
		!strings.Contains(banner, "Root disk is 94% full") {
		t.Fatalf("unexpected banner: %q", banner)
	}

	// After 10 minutes of inactivity, checkIdleWith reports idle.
	resIdle := checkIdleWith(statePath, proc, 5*time.Minute, now.Add(10*time.Minute))
	if resIdle.Active || resIdle.Reason != "idle" {
		t.Fatalf("expected idle after 10m, got %+v", resIdle)
	}

	// Simulate an active CUDA process holding /dev/nvidia0 fd.
	if err := os.Symlink("/dev/nvidia0", filepath.Join(proc, "42", "fd", "7")); err != nil {
		t.Fatal(err)
	}
	resGPU := checkIdleWith(statePath, proc, 5*time.Minute, now.Add(10*time.Minute))
	if !resGPU.Active || resGPU.Reason != activeReasonGPU || !resGPU.GPUActive {
		t.Fatalf("expected active gpu when /dev/nvidia0 is open, got %+v", resGPU)
	}
}

func TestIsAcceleratorDevicePath(t *testing.T) {
	cases := map[string]bool{
		"/dev/nvidia0":         true,
		"/dev/nvidia12":        true,
		amdKFDDevicePath:       true,
		"/dev/dri/renderD128":  true,
		"/dev/dri/renderD129":  true,
		"/dev/davinci0":        true,
		"/dev/davinci7":        true,
		"/dev/nvidia":          false,
		"/dev/nvidiactl":       false,
		"/dev/nvidia-uvm":      false,
		"/dev/kfd0":            false,
		"/dev/dri/card0":       false,
		"/dev/dri/renderD":     false,
		"/dev/dri/renderD12a":  false,
		"/dev/davinci":         false,
		"/dev/davinci_manager": false,
		"/dev/null":            false,
	}
	for target, want := range cases {
		if got := isAcceleratorDevicePath(target); got != want {
			t.Errorf("isAcceleratorDevicePath(%q) = %v, want %v", target, got, want)
		}
	}
}

func TestMonitorDetectsMultiVendorAcceleratorsAndReadDiagnostics(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	// Control nodes must not be misclassified as active accelerator workloads.
	ctrlProc := t.TempDir()
	ctrlFD := filepath.Join(ctrlProc, "10", "fd")
	if err := os.MkdirAll(ctrlFD, 0o755); err != nil {
		t.Fatal(err)
	}
	for i, dev := range []string{"/dev/nvidiactl", "/dev/dri/card0", "/dev/davinci_manager"} {
		if err := os.Symlink(dev, filepath.Join(ctrlFD, string(rune('3'+i)))); err != nil {
			t.Fatal(err)
		}
	}
	if hasActiveGPUProcess(ctrlProc) {
		t.Fatal("control device nodes must not report GPUActive=true")
	}

	// Each vendor compute device node must activate both idle check and diagnostics.
	for _, dev := range []string{"/dev/nvidia1", amdKFDDevicePath, "/dev/dri/renderD128", "/dev/davinci0"} {
		dir := t.TempDir()
		proc := filepath.Join(dir, "proc")
		fdDir := filepath.Join(proc, "99", "fd")
		if err := os.MkdirAll(fdDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dev, filepath.Join(fdDir, "4")); err != nil {
			t.Fatal(err)
		}
		statePath := filepath.Join(dir, "state.json")
		persisted := RuntimeState{
			StartedAt:       now.Add(-time.Hour),
			LastActiveAt:    now.Add(-30 * time.Minute),
			LastActiveBy:    "boot",
			GPUActive:       false,
			OOMKills:        2,
			RootDiskPercent: 85,
			RootDiskUsed:    85 * 1024 * 1024,
			RootDiskTotal:   100 * 1024 * 1024,
		}
		if err := writeRuntimeState(statePath, persisted); err != nil {
			t.Fatal(err)
		}

		res := checkIdleWith(statePath, proc, 5*time.Minute, now)
		if !res.Active || res.Reason != activeReasonGPU || !res.GPUActive {
			t.Fatalf("device %s: checkIdleWith = %+v, want active gpu", dev, res)
		}

		diag := readDiagnosticsWith(statePath, proc, now)
		if !diag.GPUActive || diag.LastActiveBy != activeReasonGPU || !diag.LastActiveAt.Equal(now) {
			t.Fatalf("device %s: readDiagnosticsWith = %+v, want live gpu activity", dev, diag)
		}
		if diag.OOMKills != 2 || diag.RootDiskPercent != 85 || diag.RootDiskUsed != persisted.RootDiskUsed {
			t.Fatalf("device %s: readDiagnosticsWith lost persisted fields: %+v", dev, diag)
		}
	}
}

func TestWriteRuntimeStateSymlinkAndConcurrencySafe(t *testing.T) {
	const untouched = "untouched"

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(stateDir, "runtime-state.json")
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte(untouched), 0o600); err != nil {
		t.Fatal(err)
	}

	// A pre-planted symlink at the legacy predictable ".tmp" path must not be followed.
	if err := os.Symlink(victim, statePath+".tmp"); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	if err := writeRuntimeState(statePath, RuntimeState{StartedAt: now, OOMKills: 3}); err != nil {
		t.Fatalf("writeRuntimeState: %v", err)
	}
	if raw, err := os.ReadFile(victim); err != nil || string(raw) != untouched {
		t.Fatalf("victim file modified through .tmp symlink: %q err=%v", string(raw), err)
	}
	info, err := os.Lstat(statePath)
	if err != nil {
		t.Fatalf("lstat state.json: %v", err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("state.json mode = %#o, want 0644", info.Mode().Perm())
	}

	// A symlink at state.json itself is atomically replaced without writing through it.
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, statePath); err != nil {
		t.Fatal(err)
	}
	if err := writeRuntimeState(statePath, RuntimeState{StartedAt: now, OOMKills: 4}); err != nil {
		t.Fatalf("writeRuntimeState over symlink: %v", err)
	}
	if raw, err := os.ReadFile(victim); err != nil || string(raw) != untouched {
		t.Fatalf("victim file modified through state.json symlink: %q err=%v", string(raw), err)
	}
	info, err = os.Lstat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("state.json remained a symlink after atomic rename")
	}

	// Concurrent SampleOnce and Banner calls must not race or leave temp files behind.
	cg := filepath.Join(dir, "cg")
	if err := os.MkdirAll(cg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg, "memory.events"), []byte("oom_kill 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewMonitor(statePath)
	m.CgroupDir = cg
	m.ProcDir = filepath.Join(dir, "empty-proc")
	m.RootPath = ""

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 10 {
				m.SampleOnce()
			}
		})
		wg.Go(func() {
			for range 10 {
				_ = m.Banner()
			}
		})
	}
	wg.Wait()

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json after concurrent sampling: %v", err)
	}
	var got RuntimeState
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("corrupted state.json after concurrent sampling: %v (%q)", err, string(raw))
	}
	if got.OOMKills != 1 {
		t.Fatalf("state.json OOMKills = %d, want 1", got.OOMKills)
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".state-") {
			t.Errorf("leftover temp file in runtime dir: %s", e.Name())
		}
	}
}
