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
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultRuntimeStatePath lives inside the memory-backed /run/devbox
	// emptyDir so activity tracking and diagnostics remain writable even if the
	// persistent root disk reaches 100% capacity.
	DefaultRuntimeStatePath = "/run/devbox/state.json"

	defaultCgroupDir       = "/sys/fs/cgroup"
	defaultMonitorInterval = 15 * time.Second
	activeCPUCoreThreshold = 0.20       // 20% of one core (above IDE heartbeat noise)
	activeIOBytesPerSample = 256 * 1024 // 256 KiB per 15s (~1 MiB/min)
	rootDiskWarnThreshold  = 90         // percentage
	activeReasonGPU        = "gpu"
	amdKFDDevicePath       = "/dev/kfd"
)

var defaultCPUThreadEnvKeys = []string{
	"OMP_NUM_THREADS",
	"MKL_NUM_THREADS",
	"OPENBLAS_NUM_THREADS",
	"NUMEXPR_NUM_THREADS",
	"GOMAXPROCS",
}

// RuntimeState is the in-memory/tmpfs snapshot maintained by PID 1 devbox-init
// for anti-false-kill idle verification and SSH diagnostic banners.
type RuntimeState struct {
	StartedAt        time.Time `json:"startedAt"`
	LastActiveAt     time.Time `json:"lastActiveAt"`
	LastActiveBy     string    `json:"lastActiveBy,omitempty"`
	GPUActive        bool      `json:"gpuActive"`
	OOMKills         int64     `json:"oomKills"`
	MemoryLimitBytes int64     `json:"memoryLimitBytes,omitempty"`
	LastOOMAt        time.Time `json:"lastOomAt,omitempty"`
	RootDiskPercent  int       `json:"rootDiskPercent"`
	RootDiskUsed     uint64    `json:"rootDiskUsedBytes,omitempty"`
	RootDiskTotal    uint64    `json:"rootDiskTotalBytes,omitempty"`
}

// IdleCheckResult is the JSON payload emitted by `devbox-init --check-idle`.
type IdleCheckResult struct {
	Active          bool      `json:"active"`
	Reason          string    `json:"reason,omitempty"`
	LastActiveAt    time.Time `json:"lastActiveAt"`
	GPUActive       bool      `json:"gpuActive"`
	OOMKills        int64     `json:"oomKills"`
	RootDiskPercent int       `json:"rootDiskPercent"`
}

// ApplyCPUThreadEnvDefaults appends default thread-count limits derived from
// cgroup v2 cpu.max / cpuset.cpus.effective for variables not already present
// in env. Works for both explicit spec.resources and webhook-injected flavors.
func ApplyCPUThreadEnvDefaults(env []string, cgroupDir string) []string {
	n := detectCgroupCPUs(cgroupDir)
	if n < 1 {
		return env
	}
	existing := make(map[string]struct{}, len(env))
	for _, entry := range env {
		if k, _, ok := strings.Cut(entry, "="); ok {
			existing[k] = struct{}{}
		}
	}
	val := strconv.Itoa(n)
	out := append([]string(nil), env...)
	for _, key := range defaultCPUThreadEnvKeys {
		if _, present := existing[key]; !present {
			out = append(out, key+"="+val)
		}
	}
	return out
}

func detectCgroupCPUs(cgroupDir string) int {
	if cgroupDir == "" {
		cgroupDir = defaultCgroupDir
	}
	var fromQuota, fromSet int
	if raw, err := os.ReadFile(filepath.Join(cgroupDir, "cpu.max")); err == nil {
		fromQuota = parseCPUMax(string(raw))
	}
	if raw, err := os.ReadFile(filepath.Join(cgroupDir, "cpuset.cpus.effective")); err == nil {
		fromSet = parseCPUSetCount(string(raw))
	}
	switch {
	case fromQuota > 0 && fromSet > 0:
		return min(fromQuota, fromSet)
	case fromQuota > 0:
		return fromQuota
	case fromSet > 0:
		return fromSet
	default:
		return 0
	}
}

func parseCPUMax(raw string) int {
	fields := strings.Fields(raw)
	if len(fields) < 2 || fields[0] == "max" {
		return 0
	}
	quota, err1 := strconv.ParseInt(fields[0], 10, 64)
	period, err2 := strconv.ParseInt(fields[1], 10, 64)
	if err1 != nil || err2 != nil || quota <= 0 || period <= 0 {
		return 0
	}
	return max(int((quota+period-1)/period), 1)
}

func parseCPUSetCount(raw string) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	total := 0
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if loStr, hiStr, ok := strings.Cut(part, "-"); ok {
			lo, err1 := strconv.Atoi(loStr)
			hi, err2 := strconv.Atoi(hiStr)
			if err1 == nil && err2 == nil && hi >= lo {
				total += hi - lo + 1
			}
		} else if _, err := strconv.Atoi(part); err == nil {
			total++
		}
	}
	return total
}

// Monitor samples container cgroup activity, open GPU device handles, OOM
// events, and root disk usage in memory.
type Monitor struct {
	StatePath string
	CgroupDir string
	ProcDir   string
	RootPath  string
	Interval  time.Duration
	Now       func() time.Time

	lastSSHNS atomic.Int64

	mu           sync.RWMutex
	writeMu      sync.Mutex
	state        RuntimeState
	prevCPUUsec  int64
	prevIOBytes  uint64
	prevSampleAt time.Time
	hasPrev      bool
}

// NewMonitor builds a Monitor initialized to now.
func NewMonitor(statePath string) *Monitor {
	if statePath == "" {
		statePath = DefaultRuntimeStatePath
	}
	now := time.Now().UTC()
	return &Monitor{
		StatePath: statePath,
		CgroupDir: defaultCgroupDir,
		ProcDir:   "/proc",
		RootPath:  "/",
		Interval:  defaultMonitorInterval,
		Now:       func() time.Time { return time.Now().UTC() },
		state: RuntimeState{
			StartedAt:    now,
			LastActiveAt: now,
			LastActiveBy: "boot",
		},
	}
}

// RecordSSHActivity records interactive SSH/SFTP/port-forward traffic.
func (m *Monitor) RecordSSHActivity() {
	if m == nil {
		return
	}
	now := m.now()
	m.lastSSHNS.Store(now.UnixNano())
	m.mu.Lock()
	if now.After(m.state.LastActiveAt) {
		m.state.LastActiveAt = now
		m.state.LastActiveBy = "ssh"
	}
	m.mu.Unlock()
}

// Start performs an initial sample and runs periodic background sampling until
// ctx is cancelled.
func (m *Monitor) Start(ctx context.Context) {
	if m == nil {
		return
	}
	m.SampleOnce()
	interval := m.Interval
	if interval <= 0 {
		interval = defaultMonitorInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.SampleOnce()
			}
		}
	}()
}

// SampleOnce refreshes all cgroup, GPU, OOM, and disk metrics and persists
// them atomically to StatePath.
func (m *Monitor) SampleOnce() {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	now := m.now()
	cpuUsec := readCgroupField(m.CgroupDir, "cpu.stat", "usage_usec")
	ioBytes := readCgroupIOBytes(m.CgroupDir)
	oomKills := readCgroupField(m.CgroupDir, "memory.events", "oom_kill")
	memMax := readCgroupLimit(m.CgroupDir, "memory.max")
	gpuActive := hasActiveGPUProcess(m.ProcDir)
	diskUsed, diskTotal, diskPct := readDiskUsage(m.RootPath)

	m.mu.Lock()
	if sshNS := m.lastSSHNS.Load(); sshNS > 0 {
		sshTime := time.Unix(0, sshNS).UTC()
		if sshTime.After(m.state.LastActiveAt) {
			m.state.LastActiveAt = sshTime
			m.state.LastActiveBy = "ssh"
		}
	}
	if m.hasPrev {
		elapsedSec := now.Sub(m.prevSampleAt).Seconds()
		if elapsedSec > 0 && cpuUsec >= m.prevCPUUsec {
			coresUsed := float64(cpuUsec-m.prevCPUUsec) / (elapsedSec * 1e6)
			if coresUsed >= activeCPUCoreThreshold {
				m.state.LastActiveAt = now
				m.state.LastActiveBy = "cpu"
			}
		}
		if ioBytes >= m.prevIOBytes && (ioBytes-m.prevIOBytes) >= activeIOBytesPerSample {
			m.state.LastActiveAt = now
			m.state.LastActiveBy = "io"
		}
	}
	m.prevCPUUsec = cpuUsec
	m.prevIOBytes = ioBytes
	m.prevSampleAt = now
	m.hasPrev = true

	m.state.GPUActive = gpuActive
	if gpuActive {
		m.state.LastActiveAt = now
		m.state.LastActiveBy = activeReasonGPU
	}
	if oomKills > m.state.OOMKills {
		m.state.LastOOMAt = now
	}
	m.state.OOMKills = oomKills
	m.state.MemoryLimitBytes = memMax
	m.state.RootDiskUsed = diskUsed
	m.state.RootDiskTotal = diskTotal
	m.state.RootDiskPercent = diskPct
	snap := m.state
	m.mu.Unlock()

	_ = writeRuntimeState(m.StatePath, snap)
}

// Banner returns a human-readable warning banner for interactive SSH login
// shells when recent OOM kills or high root disk usage are detected.
func (m *Monitor) Banner() string {
	if m == nil {
		return ""
	}
	// Refresh OOM and disk usage synchronously on login so a user reconnecting
	// seconds after an OOM kill sees the warning immediately.
	m.SampleOnce()
	m.mu.RLock()
	snap := m.state
	m.mu.RUnlock()
	return FormatDiagnosticBanner(snap)
}

// FormatDiagnosticBanner builds the optional SSH login warning lines.
func FormatDiagnosticBanner(st RuntimeState) string {
	var lines []string
	if st.OOMKills > 0 {
		limitStr := "unlimited"
		if st.MemoryLimitBytes > 0 {
			limitStr = formatBytesIEC(st.MemoryLimitBytes)
		}
		msg := fmt.Sprintf("[devbox] Warning: Kernel OOM killer terminated %d process(es) (memory limit: %s",
			st.OOMKills, limitStr)
		if !st.LastOOMAt.IsZero() {
			msg += ", last at " + st.LastOOMAt.UTC().Format(time.RFC3339)
		}
		msg += ")."
		lines = append(lines, msg)
	}
	if st.RootDiskPercent >= rootDiskWarnThreshold && st.RootDiskTotal > 0 {
		lines = append(lines, fmt.Sprintf("[devbox] Warning: Root disk is %d%% full (%s / %s); free space or grow spec.rootDisk.size.",
			st.RootDiskPercent, formatBytesIEC(int64(st.RootDiskUsed)), formatBytesIEC(int64(st.RootDiskTotal))))
	}
	return strings.Join(lines, "\n")
}

// CheckIdle evaluates whether the DevBox had real activity within window using
// the persisted RuntimeState plus a live check of open GPU device handles.
func CheckIdle(statePath string, window time.Duration) IdleCheckResult {
	return checkIdleWith(statePath, "/proc", window, time.Now().UTC())
}

func checkIdleWith(statePath, procDir string, window time.Duration, now time.Time) IdleCheckResult {
	if statePath == "" {
		statePath = DefaultRuntimeStatePath
	}
	if window <= 0 {
		window = time.Minute
	}
	var st RuntimeState
	if raw, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	liveGPU := hasActiveGPUProcess(procDir)
	res := IdleCheckResult{
		LastActiveAt:    st.LastActiveAt,
		GPUActive:       liveGPU || st.GPUActive,
		OOMKills:        st.OOMKills,
		RootDiskPercent: st.RootDiskPercent,
	}
	if liveGPU {
		res.Active = true
		res.Reason = activeReasonGPU
		res.LastActiveAt = now
		return res
	}
	if !st.LastActiveAt.IsZero() && now.Sub(st.LastActiveAt) < window {
		res.Active = true
		res.Reason = st.LastActiveBy
		if res.Reason == "" {
			res.Reason = "activity"
		}
		return res
	}
	res.Active = false
	res.Reason = "idle"
	return res
}

// ReadDiagnostics loads the persisted RuntimeState snapshot from statePath and
// augments it with a live accelerator device FD check.
func ReadDiagnostics(statePath string) RuntimeState {
	return readDiagnosticsWith(statePath, "/proc", time.Now().UTC())
}

func readDiagnosticsWith(statePath, procDir string, now time.Time) RuntimeState {
	if statePath == "" {
		statePath = DefaultRuntimeStatePath
	}
	var st RuntimeState
	if raw, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	if hasActiveGPUProcess(procDir) {
		st.GPUActive = true
		if now.After(st.LastActiveAt) {
			st.LastActiveAt = now
			st.LastActiveBy = activeReasonGPU
		}
	}
	return st
}

func (m *Monitor) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now().UTC()
}

func writeRuntimeState(dst string, st RuntimeState) error {
	if dst == "" {
		return nil
	}
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readCgroupField(cgroupDir, file, key string) int64 {
	raw, err := os.ReadFile(filepath.Join(cgroupDir, file))
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == key {
			v, _ := strconv.ParseInt(fields[1], 10, 64)
			return v
		}
	}
	return 0
}

func readCgroupLimit(cgroupDir, file string) int64 {
	raw, err := os.ReadFile(filepath.Join(cgroupDir, file))
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "max" {
		return 0
	}
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}

func readCgroupIOBytes(cgroupDir string) uint64 {
	raw, err := os.ReadFile(filepath.Join(cgroupDir, "io.stat"))
	if err != nil {
		return 0
	}
	var total uint64
	for line := range strings.SplitSeq(string(raw), "\n") {
		for tok := range strings.FieldsSeq(line) {
			if after, ok := strings.CutPrefix(tok, "rbytes="); ok {
				v, _ := strconv.ParseUint(after, 10, 64)
				total += v
			} else if after, ok := strings.CutPrefix(tok, "wbytes="); ok {
				v, _ := strconv.ParseUint(after, 10, 64)
				total += v
			}
		}
	}
	return total
}

func hasActiveGPUProcess(procDir string) bool {
	if procDir == "" {
		return false
	}
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		fdDir := filepath.Join(procDir, e.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				continue
			}
			if isAcceleratorDevicePath(target) {
				return true
			}
		}
	}
	return false
}

// isAcceleratorDevicePath matches compute accelerator device nodes held open
// by active GPU or NPU workloads across vendors:
//   - NVIDIA CUDA: /dev/nvidia[0-9]+ (excluding control nodes like /dev/nvidiactl)
//   - AMD ROCm:    /dev/kfd and /dev/dri/renderD[0-9]+
//   - Ascend NPU:  /dev/davinci[0-9]+ (excluding /dev/davinci_manager)
func isAcceleratorDevicePath(target string) bool {
	return target == amdKFDDevicePath ||
		hasNumericSuffix(target, "/dev/nvidia") ||
		hasNumericSuffix(target, "/dev/dri/renderD") ||
		hasNumericSuffix(target, "/dev/davinci")
}

func hasNumericSuffix(target, prefix string) bool {
	rest, ok := strings.CutPrefix(target, prefix)
	if !ok || len(rest) == 0 {
		return false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

func formatBytesIEC(b int64) string {
	if b < 0 {
		return "0B"
	}
	const (
		ki = 1024
		mi = 1024 * ki
		gi = 1024 * mi
	)
	switch {
	case b >= gi:
		return fmt.Sprintf("%.1fGi", float64(b)/float64(gi))
	case b >= mi:
		return fmt.Sprintf("%.1fMi", float64(b)/float64(mi))
	case b >= ki:
		return fmt.Sprintf("%.1fKi", float64(b)/float64(ki))
	default:
		return fmt.Sprintf("%dB", b)
	}
}
