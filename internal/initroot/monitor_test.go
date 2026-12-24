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
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

func TestMonitorSkipsProcScanOnCPUOnlyPod(t *testing.T) {
	dir := t.TempDir()
	proc := filepath.Join(dir, "proc")
	fdDir := filepath.Join(proc, "77", "fd")
	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Plant an open /dev/nvidia0 symlink inside proc; a CPU-only pod must NOT
	// scan /proc/*/fd at all.
	if err := os.Symlink("/dev/nvidia0", filepath.Join(fdDir, "3")); err != nil {
		t.Fatal(err)
	}
	cpuDev := filepath.Join(dir, "dev-cpu")
	if err := os.MkdirAll(cpuDev, 0o755); err != nil {
		t.Fatal(err)
	}
	// Control-only nodes (nvidiactl, dri/card0, davinci_manager) still count as CPU-only.
	if err := os.MkdirAll(filepath.Join(cpuDev, "dri"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"nvidiactl", "davinci_manager", filepath.Join("dri", "card0")} {
		if err := os.WriteFile(filepath.Join(cpuDev, rel), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	statePath := filepath.Join(dir, "state-cpu.json")
	m := NewMonitor(statePath)
	m.CgroupDir = filepath.Join(dir, "no-cg")
	m.ProcDir = proc
	m.DevDir = cpuDev
	m.RootPath = ""
	m.SampleOnce()

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var st RuntimeState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if st.GPUActive {
		t.Fatal("CPU-only monitor scanned /proc and reported GPUActive=true")
	}

	// Each real accelerator device node enables /proc/*/fd scanning.
	for _, devRel := range []string{"nvidia0", "kfd", filepath.Join("dri", "renderD128"), "davinci0"} {
		gpuDev := filepath.Join(dir, "dev-"+strings.ReplaceAll(devRel, string(filepath.Separator), "_"))
		full := filepath.Join(gpuDev, devRel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		gpuState := filepath.Join(dir, "state-"+filepath.Base(devRel)+".json")
		gm := NewMonitor(gpuState)
		gm.CgroupDir = filepath.Join(dir, "no-cg")
		gm.ProcDir = proc
		gm.DevDir = gpuDev
		gm.RootPath = ""
		gm.SampleOnce()

		raw, err := os.ReadFile(gpuState)
		if err != nil {
			t.Fatal(err)
		}
		var gst RuntimeState
		if err := json.Unmarshal(raw, &gst); err != nil {
			t.Fatal(err)
		}
		if !gst.GPUActive {
			t.Fatalf("GPU monitor with %s did not detect open accelerator fd", devRel)
		}
	}
}

func TestMonitorDirtyCheckAndBannerCachedState(t *testing.T) {
	dir := t.TempDir()
	cg := filepath.Join(dir, "cg")
	if err := os.MkdirAll(cg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg, "memory.events"), []byte("oom_kill 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "state.json")
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	m := NewMonitor(statePath)
	m.CgroupDir = cg
	m.DevDir = filepath.Join(dir, "empty-dev")
	m.RootPath = ""
	m.Now = func() time.Time { return now }
	m.SampleOnce()

	// Backdate mtime to prove unchanged SampleOnce skips temp-file+chmod+rename.
	oldTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(statePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	now = now.Add(15 * time.Second)
	m.SampleOnce()
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(oldTime) {
		t.Fatalf("unchanged SampleOnce rewrote state.json: mtime=%v want=%v", info.ModTime(), oldTime)
	}

	// Mutate cgroup OOM kills on disk; Banner() must read cached state without
	// synchronously running SampleOnce or rewriting state.json.
	if err := os.WriteFile(filepath.Join(cg, "memory.events"), []byte("oom_kill 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if banner := m.Banner(); banner != "" {
		t.Fatalf("Banner() triggered synchronous SampleOnce: got %q, want empty cached state", banner)
	}
	info, err = os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(oldTime) {
		t.Fatalf("Banner() unexpectedly wrote state.json: mtime=%v want=%v", info.ModTime(), oldTime)
	}

	// Next SampleOnce detects OOMKills change, persists state.json, and Banner reflects it.
	now = now.Add(15 * time.Second)
	m.SampleOnce()
	info, err = os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Equal(oldTime) {
		t.Fatal("dirty SampleOnce did not persist updated state.json")
	}
	if banner := m.Banner(); !strings.Contains(banner, "terminated 2 process(es)") {
		t.Fatalf("Banner() after SampleOnce = %q, want OOM warning for 2 processes", banner)
	}
}

func TestMonitorIOActivityUsesBytesPerSecondRate(t *testing.T) {
	dir := t.TempDir()
	cg := filepath.Join(dir, "cg")
	if err := os.MkdirAll(cg, 0o755); err != nil {
		t.Fatal(err)
	}
	writeIO := func(bytes uint64) {
		line := "252:96 rbytes=" + strings.TrimSpace(strconv.FormatUint(bytes, 10)) + " wbytes=0\n"
		if err := os.WriteFile(filepath.Join(cg, "io.stat"), []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	statePath := filepath.Join(dir, "state.json")
	m := NewMonitor(statePath)
	m.CgroupDir = cg
	m.DevDir = filepath.Join(dir, "empty-dev")
	m.RootPath = ""
	m.Now = func() time.Time { return now }

	writeIO(0)
	m.SampleOnce()

	// 256 KiB spread over 60s is ~4.3 KiB/s (< ~17.1 KiB/s) -> must NOT count as active I/O.
	now = now.Add(60 * time.Second)
	writeIO(256 * 1024)
	m.SampleOnce()
	if m.state.LastActiveBy == "io" {
		t.Fatalf("256 KiB over 60s falsely marked active io: %+v", m.state)
	}

	// 20 KiB over 1s is 20 KiB/s (>= ~17.1 KiB/s) -> MUST count as active I/O even though delta < 256 KiB.
	now = now.Add(1 * time.Second)
	writeIO(256*1024 + 20*1024)
	m.SampleOnce()
	if m.state.LastActiveBy != "io" || !m.state.LastActiveAt.Equal(now) {
		t.Fatalf("20 KiB over 1s should mark active io, got %+v", m.state)
	}
}

func TestCheckIdleFailsSafeOnMissingUnreadableOrCorruptState(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	emptyProc := filepath.Join(dir, "empty-proc")

	// 1. Missing state.json must NOT be treated as idle.
	resMissing := checkIdleWith(filepath.Join(dir, "does-not-exist.json"), emptyProc, 5*time.Minute, now)
	if !resMissing.Active || resMissing.Reason != stateUnavailableReason {
		t.Fatalf("checkIdleWith(missing) = %+v, want Active=true Reason=%s", resMissing, stateUnavailableReason)
	}

	// 2. Unreadable state path (directory) must NOT be treated as idle.
	unreadableDir := filepath.Join(dir, "as-dir")
	if err := os.MkdirAll(unreadableDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resUnreadable := checkIdleWith(unreadableDir, emptyProc, 5*time.Minute, now)
	if !resUnreadable.Active || resUnreadable.Reason != stateUnavailableReason {
		t.Fatalf("checkIdleWith(unreadable) = %+v, want Active=true Reason=%s", resUnreadable, stateUnavailableReason)
	}

	// 3. Corrupt JSON must NOT be treated as idle.
	corruptPath := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	resCorrupt := checkIdleWith(corruptPath, emptyProc, 5*time.Minute, now)
	if !resCorrupt.Active || resCorrupt.Reason != stateUnavailableReason {
		t.Fatalf("checkIdleWith(corrupt) = %+v, want Active=true Reason=%s", resCorrupt, stateUnavailableReason)
	}

	// 4. Empty JSON object with zero LastActiveAt must NOT be treated as idle.
	zeroPath := filepath.Join(dir, "zero.json")
	if err := os.WriteFile(zeroPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	resZero := checkIdleWith(zeroPath, emptyProc, time.Minute, now)
	if !resZero.Active || resZero.Reason != stateUnavailableReason {
		t.Fatalf("checkIdleWith(zero timestamp) = %+v, want Active=true Reason=%s", resZero, stateUnavailableReason)
	}
}

func TestMonitorRecordSSHActivityLockFreeThrottleAndStateDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(EnvStateDir, dir)
	if got, want := DefaultStatePath(), filepath.Join(dir, DefaultRuntimeStateFile); got != want {
		t.Fatalf("DefaultStatePath() = %q, want %q", got, want)
	}
	t.Setenv(EnvStateDir, "relative/path")
	if got := DefaultStatePath(); got != DefaultRuntimeStatePath {
		t.Fatalf("DefaultStatePath(relative) = %q, want fallback %q", got, DefaultRuntimeStatePath)
	}
	t.Setenv(EnvStateDir, dir)

	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	m := NewMonitor("")
	m.state.StartedAt = now
	m.state.LastActiveAt = now
	m.CgroupDir = filepath.Join(dir, "no-cg")
	m.DevDir = filepath.Join(dir, "no-dev")
	m.RootPath = ""
	m.Now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	if m.StatePath != filepath.Join(dir, DefaultRuntimeStateFile) {
		t.Fatalf("NewMonitor(\"\").StatePath = %q, want under DEVBOX_STATE_DIR", m.StatePath)
	}

	// First SSH activity records t0; a call 500ms later is throttled; a call at +1s updates.
	t0 := now.Add(10 * time.Second)
	nowMu.Lock()
	now = t0
	nowMu.Unlock()
	m.RecordSSHActivity()
	if got := m.lastSSHNS.Load(); got != t0.UnixNano() {
		t.Fatalf("lastSSHNS after first call = %d, want %d", got, t0.UnixNano())
	}

	nowMu.Lock()
	now = t0.Add(500 * time.Millisecond)
	nowMu.Unlock()
	m.RecordSSHActivity()
	if got := m.lastSSHNS.Load(); got != t0.UnixNano() {
		t.Fatalf("lastSSHNS updated within 1s throttle window: got %d, want %d", got, t0.UnixNano())
	}

	t1 := t0.Add(time.Second)
	nowMu.Lock()
	now = t1
	nowMu.Unlock()
	m.RecordSSHActivity()
	if got := m.lastSSHNS.Load(); got != t1.UnixNano() {
		t.Fatalf("lastSSHNS did not update after 1s: got %d, want %d", got, t1.UnixNano())
	}

	m.SampleOnce()
	raw, err := os.ReadFile(m.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	var st RuntimeState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if st.LastActiveBy != activeReasonSSH || !st.LastActiveAt.Equal(t1) {
		t.Fatalf("persisted state after SSH activity = %+v, want ssh @ %v", st, t1)
	}
}

func BenchmarkMonitorRecordSSHActivity(b *testing.B) {
	m := NewMonitor(filepath.Join(b.TempDir(), "state.json"))
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			m.RecordSSHActivity()
		}
	})
}

func BenchmarkMonitorSampleCPUOnly(b *testing.B) {
	dir := b.TempDir()
	cg := filepath.Join(dir, "cg")
	if err := os.MkdirAll(cg, 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg, "cpu.stat"), []byte("usage_usec 1000000\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg, "io.stat"), []byte("252:96 rbytes=0 wbytes=0\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg, "memory.events"), []byte("oom_kill 0\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg, "memory.max"), []byte("34359738368\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	emptyDev := filepath.Join(dir, "empty-dev")
	if err := os.MkdirAll(emptyDev, 0o755); err != nil {
		b.Fatal(err)
	}

	m := NewMonitor(filepath.Join(dir, "state.json"))
	m.CgroupDir = cg
	m.DevDir = emptyDev
	m.RootPath = ""
	// Warm initial write + startup accelerator probe so the benchmark measures
	// steady-state idle sampling on CPU-only pods.
	m.SampleOnce()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		m.SampleOnce()
	}
}

func TestMonitorPTSActivityDetectsInputAndIgnoresOutputOnly(t *testing.T) {
	dir := t.TempDir()
	ptsDir := filepath.Join(dir, "pts")
	cg := filepath.Join(dir, "cgroup")
	proc := filepath.Join(dir, "proc")
	statePath := filepath.Join(dir, "state.json")
	for _, p := range []string{ptsDir, cg, proc} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"cpu.stat":      "usage_usec 1000000\n",
		"io.stat":       "252:96 rbytes=0 wbytes=0\n",
		"memory.events": "oom_kill 0\n",
		"memory.max":    "34359738368\n",
	} {
		if err := os.WriteFile(filepath.Join(cg, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	pts0 := filepath.Join(ptsDir, "0")
	ptmx := filepath.Join(ptsDir, "ptmx")
	if err := os.WriteFile(pts0, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ptmx, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(pts0, t0, t0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(ptmx, t0, t0); err != nil {
		t.Fatal(err)
	}

	now := t0
	m := NewMonitor(statePath)
	m.CgroupDir = cg
	m.ProcDir = proc
	m.DevDir = filepath.Join(dir, "empty-dev")
	m.PTSDir = ptsDir
	m.RootPath = ""
	m.Now = func() time.Time { return now }
	m.state.StartedAt = t0
	m.state.LastActiveAt = t0
	m.state.LastActiveBy = "boot"
	m.SampleOnce()

	// 1. Output-only terminal activity (mtime advances, atime unchanged) + ptmx change must NOT count as active.
	now = t0.Add(10 * time.Minute)
	if err := os.Chtimes(pts0, t0, now); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(ptmx, now, now); err != nil {
		t.Fatal(err)
	}
	m.SampleOnce()
	if res := checkIdleWith(statePath, proc, 5*time.Minute, now); res.Active || res.Reason != "idle" {
		t.Fatalf("output-only PTY / ptmx update should remain idle, got %+v", res)
	}

	// 2. Interactive keyboard input on /dev/pts/0 (atime advances) MUST mark active with reason="tty".
	now = t0.Add(11 * time.Minute)
	if err := os.Chtimes(pts0, now, now); err != nil {
		t.Fatal(err)
	}
	m.SampleOnce()
	if res := checkIdleWith(statePath, proc, 5*time.Minute, now.Add(time.Minute)); !res.Active || res.Reason != activeReasonTTY {
		t.Fatalf("expected active reason=tty after pts/0 atime advance, got %+v", res)
	}

	// 3. Newly opened PTY /dev/pts/1 with atime after previous sample (e.g. Jupyter Terminal / kubectl exec -it)
	// MUST mark active with reason="tty".
	now = t0.Add(20 * time.Minute)
	pts1 := filepath.Join(ptsDir, "1")
	if err := os.WriteFile(pts1, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(pts1, now, now); err != nil {
		t.Fatal(err)
	}
	m.SampleOnce()
	if res := checkIdleWith(statePath, proc, 5*time.Minute, now.Add(time.Minute)); !res.Active || res.Reason != activeReasonTTY {
		t.Fatalf("expected active reason=tty for newly opened pts/1, got %+v", res)
	}

	// 4. When both SSH activity and PTS atime advance in the same window, reason stays "ssh".
	now = t0.Add(21 * time.Minute)
	m.RecordSSHActivity()
	if err := os.Chtimes(pts1, now, now); err != nil {
		t.Fatal(err)
	}
	m.SampleOnce()
	if res := checkIdleWith(statePath, proc, 5*time.Minute, now.Add(time.Minute)); !res.Active || res.Reason != activeReasonSSH {
		t.Fatalf("expected reason=ssh when SSH activity coincides with PTY atime, got %+v", res)
	}
}

func TestMonitorRecordSSHActivityTriggersImmediateFlush(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	emptyDir := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	m := NewMonitor(statePath)
	m.CgroupDir = emptyDir
	m.ProcDir = emptyDir
	m.DevDir = emptyDir
	m.PTSDir = emptyDir
	m.RootPath = ""
	m.Interval = time.Hour // disable periodic tick so only flushCh can persist
	m.SSHFlushThrottle = 20 * time.Millisecond

	m.Start(t.Context())

	// Wait past SSHFlushThrottle so RecordSSHActivity triggers an immediate flush.
	time.Sleep(30 * time.Millisecond)
	m.RecordSSHActivity()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(statePath)
		if err == nil {
			var st RuntimeState
			if json.Unmarshal(raw, &st) == nil && st.LastActiveBy == activeReasonSSH {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	raw, _ := os.ReadFile(statePath)
	t.Fatalf("expected RecordSSHActivity to trigger immediate state.json flush with reason=ssh, got %s", string(raw))
}

func writeProcNetDev(t *testing.T, procDir string, loBytes, dockerBytes, ethRx, ethTx uint64) {
	t.Helper()
	netDir := filepath.Join(procDir, "net")
	if err := os.MkdirAll(netDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "Inter-|   Receive                                                |  Transmit\n" +
		" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n" +
		fmt.Sprintf("    lo: %d 100 0 0 0 0 0 0 %d 100 0 0 0 0 0 0\n", loBytes, loBytes) +
		fmt.Sprintf("docker0: %d 50 0 0 0 0 0 0 %d 50 0 0 0 0 0 0\n", dockerBytes, dockerBytes) +
		fmt.Sprintf("veth1a2b: %d 50 0 0 0 0 0 0 %d 50 0 0 0 0 0 0\n", dockerBytes, dockerBytes) +
		fmt.Sprintf("  eth0: %d 1000 0 0 0 0 0 0 %d 800 0 0 0 0 0 0\n", ethRx, ethTx)
	if err := os.WriteFile(filepath.Join(netDir, "dev"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMonitorDetectsPodNetworkTraffic(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	procDir := filepath.Join(dir, "proc")
	emptyDir := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	m := NewMonitor(statePath)
	m.CgroupDir = emptyDir
	m.ProcDir = procDir
	m.DevDir = emptyDir
	m.PTSDir = emptyDir
	m.RootPath = ""
	m.Now = func() time.Time { return now }
	m.state.StartedAt = now
	m.state.LastActiveAt = now
	m.state.LastActiveBy = activeReasonBoot

	// Baseline sample.
	writeProcNetDev(t, procDir, 1000, 1000, 100000, 50000)
	m.SampleOnce()

	// Huge lo/docker0/veth traffic + tiny eth0 probe noise (4 KiB over 15s) must stay idle.
	now = now.Add(15 * time.Second)
	writeProcNetDev(t, procDir, 1000+10<<20, 1000+10<<20, 100000+2048, 50000+2048)
	m.SampleOnce()
	if st := m.state; st.LastActiveBy != activeReasonBoot {
		t.Fatalf("expected lo/docker0/probe noise to be ignored, got LastActiveBy=%q", st.LastActiveBy)
	}

	// Real download traffic on eth0 (512 KiB over 15s >= 256 KiB/15s) must trigger reason=net.
	now = now.Add(15 * time.Second)
	writeProcNetDev(t, procDir, 1000+10<<20, 1000+10<<20, 100000+2048+512*1024, 50000+2048)
	m.SampleOnce()
	st := m.state
	if st.LastActiveBy != activeReasonNet || !st.LastActiveAt.Equal(now) {
		t.Fatalf("expected LastActiveBy=%q at %v, got %q at %v", activeReasonNet, now, st.LastActiveBy, st.LastActiveAt)
	}
}

func TestMonitorDetectsDockerActivity(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	dockerActPath := filepath.Join(dir, DefaultDockerActivityFile)
	emptyDir := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	m := NewMonitor(statePath)
	m.CgroupDir = emptyDir
	m.ProcDir = emptyDir
	m.DevDir = emptyDir
	m.PTSDir = emptyDir
	m.DockerActivityPath = dockerActPath
	m.RootPath = ""
	m.Now = func() time.Time { return now }
	m.state.StartedAt = now
	m.state.LastActiveAt = now
	m.state.LastActiveBy = activeReasonBoot

	// Missing activity.json degrades gracefully.
	m.SampleOnce()
	if st := m.state; st.LastActiveBy != activeReasonBoot {
		t.Fatalf("missing activity.json should not mark active, got %q", st.LastActiveBy)
	}

	writeAct := func(act dockerActivitySnapshot) {
		t.Helper()
		raw, err := json.Marshal(act)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dockerActPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Baseline snapshot establishes prevDockerCPU/IO without triggering activity.
	now = now.Add(15 * time.Second)
	writeAct(dockerActivitySnapshot{
		CPUUsec:   1_000_000,
		IOBytes:   1_000_000,
		UpdatedAt: now.Format(time.RFC3339Nano),
	})
	m.SampleOnce()
	if st := m.state; st.LastActiveBy != activeReasonBoot {
		t.Fatalf("baseline docker snapshot should not mark active, got %q", st.LastActiveBy)
	}

	// 2. Sibling docker cgroup CPU burst (+5s over 15s = 0.33 cores >= 0.20) -> docker-cpu.
	now = now.Add(15 * time.Second)
	writeAct(dockerActivitySnapshot{
		CPUUsec:   6_000_000,
		IOBytes:   1_001_000,
		UpdatedAt: now.Format(time.RFC3339Nano),
	})
	m.SampleOnce()
	if st := m.state; st.LastActiveBy != activeReasonDockerCPU || !st.LastActiveAt.Equal(now) {
		t.Fatalf("expected docker-cpu at %v, got %q at %v", now, st.LastActiveBy, st.LastActiveAt)
	}

	// 3. Duplicate read of same snapshot (same updatedAt) must NOT advance LastActiveAt.
	prevActiveAt := now
	now = now.Add(10 * time.Second)
	m.SampleOnce()
	if st := m.state; !st.LastActiveAt.Equal(prevActiveAt) {
		t.Fatalf("duplicate read should not advance LastActiveAt: got %v, want %v", st.LastActiveAt, prevActiveAt)
	}

	// 4. Sibling docker cgroup IO burst (+1 MiB over 15s) -> docker-io.
	now = now.Add(15 * time.Second)
	writeAct(dockerActivitySnapshot{
		CPUUsec:   6_100_000,
		IOBytes:   1_001_000 + 1<<20,
		UpdatedAt: now.Format(time.RFC3339Nano),
	})
	m.SampleOnce()
	if st := m.state; st.LastActiveBy != activeReasonDockerIO || !st.LastActiveAt.Equal(now) {
		t.Fatalf("expected docker-io at %v, got %q at %v", now, st.LastActiveBy, st.LastActiveAt)
	}

	// 5. Counter reset after dockerd restart must NOT produce a false spike.
	prevActiveAt = now
	now = now.Add(15 * time.Second)
	writeAct(dockerActivitySnapshot{
		CPUUsec:   100_000,
		IOBytes:   10_000,
		UpdatedAt: now.Format(time.RFC3339Nano),
	})
	m.SampleOnce()
	if st := m.state; !st.LastActiveAt.Equal(prevActiveAt) {
		t.Fatalf("counter reset should not mark active: got %v, want %v", st.LastActiveAt, prevActiveAt)
	}

	// 6. Active in-flight Docker API request (e.g. docker exec / docker run -it) -> docker-api.
	now = now.Add(15 * time.Second)
	writeAct(dockerActivitySnapshot{
		CPUUsec:        100_000,
		IOBytes:        10_000,
		ActiveRequests: 1,
		UpdatedAt:      now.Format(time.RFC3339Nano),
	})
	m.SampleOnce()
	if st := m.state; st.LastActiveBy != activeReasonDockerAPI || !st.LastActiveAt.Equal(now) {
		t.Fatalf("expected docker-api at %v, got %q at %v", now, st.LastActiveBy, st.LastActiveAt)
	}

	// 7. Stale ActiveRequests > 0 left behind after dockerd idle-stop/crash (>2m old) must NOT keep refreshing LastActiveAt.
	prevActiveAt = now
	now = now.Add(5 * time.Minute)
	m.SampleOnce()
	if st := m.state; !st.LastActiveAt.Equal(prevActiveAt) {
		t.Fatalf("stale ActiveRequests>0 should not advance LastActiveAt: got %v, want %v", st.LastActiveAt, prevActiveAt)
	}
}

func TestMonitorRootDiskReadOnlyDiagnosticsAndBanner(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	proc := filepath.Join(dir, "proc")
	if err := os.MkdirAll(proc, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 24, 12, 18, 0, 0, time.UTC)
	readOnly := false
	m := NewMonitor(statePath)
	m.CgroupDir = filepath.Join(dir, "cgroup")
	m.ProcDir = proc
	m.DevDir = filepath.Join(dir, "dev")
	m.PTSDir = filepath.Join(dir, "pts")
	m.Now = func() time.Time { return now }
	m.CheckReadOnly = func(_, _ string) bool { return readOnly }

	m.SampleOnce()
	diag := readDiagnosticsWith(statePath, proc, now)
	if diag.RootDiskReadOnly {
		t.Fatalf("expected RootDiskReadOnly=false initially, got %+v", diag)
	}
	if banner := m.Banner(); strings.Contains(banner, "read-only") {
		t.Fatalf("unexpected read-only banner when writable: %q", banner)
	}

	// Simulate underlying root disk remounting read-only while state.json remains writable.
	readOnly = true
	now = now.Add(15 * time.Second)
	m.SampleOnce()

	diag = readDiagnosticsWith(statePath, proc, now)
	if !diag.RootDiskReadOnly {
		t.Fatalf("expected RootDiskReadOnly=true after transition, got %+v", diag)
	}
	idleRes := checkIdleWith(statePath, proc, 5*time.Minute, now.Add(time.Minute))
	if !idleRes.RootDiskReadOnly {
		t.Fatalf("expected CheckIdle to propagate RootDiskReadOnly=true, got %+v", idleRes)
	}
	if banner := m.Banner(); !strings.Contains(banner, "Persistent root disk is mounted read-only") {
		t.Fatalf("expected read-only warning banner, got %q", banner)
	}

	// Transition back to writable must persist and clear banner.
	readOnly = false
	now = now.Add(15 * time.Second)
	m.SampleOnce()

	diag = readDiagnosticsWith(statePath, proc, now)
	if diag.RootDiskReadOnly {
		t.Fatalf("expected RootDiskReadOnly=false after recovery, got %+v", diag)
	}
	if banner := m.Banner(); strings.Contains(banner, "read-only") {
		t.Fatalf("expected read-only banner cleared after recovery, got %q", banner)
	}
}
