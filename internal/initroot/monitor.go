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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// EnvStateDir is the optional environment variable naming a dedicated
	// writable tmpfs directory (e.g. "/run/devbox-state") for devbox-init
	// runtime state and per-session sockets so the controller can mount
	// /run/devbox read-only to protect the devbox-init binary.
	EnvStateDir = "DEVBOX_STATE_DIR"

	// DefaultRuntimeStateFile is the filename stored inside the runtime state directory.
	DefaultRuntimeStateFile = "state.json"

	// DefaultRuntimeStatePath is the legacy fallback state file path used when
	// DEVBOX_STATE_DIR is unset.
	DefaultRuntimeStatePath = "/run/devbox/state.json"

	// DefaultDockerActivityFile is the filename written by host-side docker-nri
	// inside the per-Pod Docker mount directory with sibling cgroup CPU/IO and
	// Docker API activity counters.
	DefaultDockerActivityFile = "activity.json"

	// DefaultRootProbePath is the zero-byte sentinel file inside the operator-owned
	// /var/lib/devbox directory on the persistent OverlayFS upperdir used to detect
	// read-only root disks even when statfs("/") still reports rw.
	DefaultRootProbePath = "/var/lib/devbox/.rw-probe"

	defaultCgroupDir        = "/sys/fs/cgroup"
	defaultDevDir           = "/dev"
	defaultPTSDir           = "/dev/pts"
	defaultMonitorInterval  = 15 * time.Second
	defaultSSHFlushThrottle = 5 * time.Second
	activeCPUCoreThreshold  = 0.20                     // 20% of one core (above IDE heartbeat noise)
	activeIOBytesPerSec     = float64(256*1024) / 15.0 // ~17.1 KiB/s (~1 MiB/min)
	activeNetBytesPerSec    = float64(256*1024) / 15.0 // ~17.1 KiB/s (~1 MiB/min, above probes/heartbeats)
	dockerActivityMaxBytes  = 16 * 1024                // guard PID 1 against malformed huge activity.json
	sshActivityThrottleNS   = int64(time.Second)       // coalesce atomic SSH activity updates to >= 1s
	diskUsedDirtyDeltaBytes = uint64(1 << 20)          // 1 MiB threshold when disk % is unchanged
	rootDiskWarnThreshold   = 90                       // percentage
	activeReasonBoot        = "boot"
	activeReasonGPU         = "gpu"
	activeReasonSSH         = "ssh"
	activeReasonTTY         = "tty"
	activeReasonNet         = "net"
	activeReasonDockerCPU   = "docker-cpu"
	activeReasonDockerIO    = "docker-io"
	activeReasonDockerAPI   = "docker-api"
	stateUnavailableReason  = "state-unavailable"
	amdKFDDevicePath        = "/dev/kfd"
)

// ResolveStateDir returns the cleaned absolute path from DEVBOX_STATE_DIR when
// set to an absolute directory, or "" otherwise.
func ResolveStateDir() string {
	raw := strings.TrimSpace(os.Getenv(EnvStateDir))
	if raw == "" {
		return ""
	}
	clean := filepath.Clean(raw)
	if !filepath.IsAbs(clean) {
		return ""
	}
	return clean
}

// DefaultStatePath returns "$DEVBOX_STATE_DIR/state.json" when DEVBOX_STATE_DIR
// is configured with an absolute path, falling back to DefaultRuntimeStatePath
// ("/run/devbox/state.json") when unset.
func DefaultStatePath() string {
	if dir := ResolveStateDir(); dir != "" {
		return filepath.Join(dir, DefaultRuntimeStateFile)
	}
	return DefaultRuntimeStatePath
}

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
	RootDiskReadOnly bool      `json:"rootDiskReadOnly,omitempty"`
}

// IdleCheckResult is the JSON payload emitted by `devbox-init --check-idle`.
type IdleCheckResult struct {
	Active           bool      `json:"active"`
	Reason           string    `json:"reason,omitempty"`
	LastActiveAt     time.Time `json:"lastActiveAt"`
	GPUActive        bool      `json:"gpuActive"`
	OOMKills         int64     `json:"oomKills"`
	RootDiskPercent  int       `json:"rootDiskPercent"`
	RootDiskReadOnly bool      `json:"rootDiskReadOnly,omitempty"`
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

type ptsSnapshot struct {
	ino   uint64
	atime time.Time
}

// Monitor samples container cgroup activity, Pod network traffic (/proc/net/dev),
// optional sibling docker-nri activity, open GPU device handles, non-SSH PTY
// terminal input (/dev/pts atime), OOM events, and root disk usage in memory.
type Monitor struct {
	StatePath          string
	CgroupDir          string
	ProcDir            string
	DevDir             string
	PTSDir             string
	DockerActivityPath string
	RootPath           string
	RootProbePath      string
	CheckReadOnly      func(rootPath, probePath string) bool
	Interval           time.Duration
	SSHFlushThrottle   time.Duration
	Now                func() time.Time

	lastSSHNS   atomic.Int64
	lastFlushNS atomic.Int64
	flushCh     chan struct{}

	accelOnce sync.Once
	hasAccel  bool

	mu            sync.RWMutex
	writeMu       sync.Mutex
	state         RuntimeState
	lastWritten   RuntimeState
	hasWritten    bool
	prevCPUUsec   int64
	prevIOBytes   uint64
	prevSampleAt  time.Time
	hasPrev       bool
	prevNetBytes  uint64
	hasPrevNet    bool
	prevDockerCPU int64
	prevDockerIO  uint64
	prevDockerAt  time.Time
	hasPrevDocker bool
	prevPTS       map[string]ptsSnapshot
	hasPrevPTS    bool
}

// NewMonitor builds a Monitor initialized to now.
func NewMonitor(statePath string) *Monitor {
	if statePath == "" {
		statePath = DefaultStatePath()
	}
	now := time.Now().UTC()
	return &Monitor{
		StatePath:        statePath,
		CgroupDir:        defaultCgroupDir,
		ProcDir:          "/proc",
		DevDir:           defaultDevDir,
		PTSDir:           defaultPTSDir,
		RootPath:         "/",
		Interval:         defaultMonitorInterval,
		SSHFlushThrottle: defaultSSHFlushThrottle,
		flushCh:          make(chan struct{}, 1),
		state: RuntimeState{
			StartedAt:    now,
			LastActiveAt: now,
			LastActiveBy: activeReasonBoot,
		},
	}
}

func (m *Monitor) sshFlushThrottleNS() int64 {
	if m.SSHFlushThrottle < 0 {
		return 0
	}
	if m.SSHFlushThrottle > 0 {
		return int64(m.SSHFlushThrottle)
	}
	return int64(defaultSSHFlushThrottle)
}

// RecordSSHActivity records interactive SSH/SFTP/port-forward traffic
// lock-free using an atomic timestamp throttled to at most one update per
// second, and requests an out-of-band state flush when enough time has passed
// since the last flush.
func (m *Monitor) RecordSSHActivity() {
	if m == nil {
		return
	}
	nowNS := m.nowUnixNano()
	prev := m.lastSSHNS.Load()
	if prev > 0 && nowNS-prev < sshActivityThrottleNS {
		return
	}
	if !m.lastSSHNS.CompareAndSwap(prev, nowNS) {
		return
	}
	if m.flushCh != nil {
		lastFlush := m.lastFlushNS.Load()
		if lastFlush == 0 || nowNS-lastFlush >= m.sshFlushThrottleNS() {
			select {
			case m.flushCh <- struct{}{}:
			default:
			}
		}
	}
}

func (m *Monitor) hasAcceleratorNodes() bool {
	m.accelOnce.Do(func() {
		devDir := m.DevDir
		if devDir == "" {
			devDir = defaultDevDir
		}
		m.hasAccel = hasAcceleratorDeviceNodes(devDir)
	})
	return m.hasAccel
}

// Start performs an initial sample and runs periodic background sampling until
// ctx is cancelled.
func (m *Monitor) Start(ctx context.Context) {
	m.startTracked(ctx, nil)
}

func (m *Monitor) startTracked(ctx context.Context, wg *sync.WaitGroup) {
	if m == nil {
		return
	}
	m.SampleOnce()
	interval := m.Interval
	if interval <= 0 {
		interval = defaultMonitorInterval
	}
	run := func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.SampleOnce()
			case <-m.flushCh:
				m.SampleOnce()
			}
		}
	}
	if wg != nil {
		wg.Go(run)
		return
	}
	go run()
}

func readPTSSnapshots(ptsDir string) map[string]ptsSnapshot {
	if ptsDir == "" {
		return nil
	}
	entries, err := os.ReadDir(ptsDir)
	if err != nil {
		return nil
	}
	snaps := make(map[string]ptsSnapshot, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !isAllDigits(name) || entry.IsDir() {
			continue
		}
		ino, atime, ok := statPTSEntry(filepath.Join(ptsDir, name))
		if !ok {
			continue
		}
		snaps[name] = ptsSnapshot{ino: ino, atime: atime}
	}
	return snaps
}

func detectPTSInput(prev, cur map[string]ptsSnapshot, prevSampleAt time.Time) bool {
	for name, c := range cur {
		if p, ok := prev[name]; ok {
			if c.ino == p.ino {
				if c.atime.After(p.atime) {
					return true
				}
				continue
			}
			// Reused pts number with a new inode: treat as active if accessed since previous sample.
			if !c.atime.IsZero() && c.atime.After(prevSampleAt) {
				return true
			}
			continue
		}
		// Newly allocated PTY (e.g. Jupyter Terminal or kubectl exec -it):
		// count as active only when its atime is newer than the previous sample.
		if !c.atime.IsZero() && c.atime.After(prevSampleAt) {
			return true
		}
	}
	return false
}

// SampleOnce refreshes all cgroup, GPU, PTY, OOM, and disk metrics and persists
// them atomically to StatePath when state has meaningfully changed.
func (m *Monitor) SampleOnce() {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	now := m.now()
	cpuUsec := readCgroupField(m.CgroupDir, "cpu.stat", "usage_usec")
	ioBytes := readCgroupIOBytes(m.CgroupDir)
	oomKills := readCgroupField(m.CgroupDir, "memory.events", "oom_kill")
	memMax := readCgroupLimit(m.CgroupDir, "memory.max")
	gpuActive := false
	if m.hasAcceleratorNodes() {
		gpuActive = hasActiveGPUProcess(m.ProcDir)
	}
	curPTS := readPTSSnapshots(m.PTSDir)
	netBytes, hasNet := readNetDevBytes(m.ProcDir)
	var dockerAct dockerActivitySnapshot
	hasDockerAct := false
	if m.DockerActivityPath != "" {
		dockerAct, hasDockerAct = readDockerActivity(m.DockerActivityPath)
	}
	diskUsed, diskTotal, diskPct := readDiskUsage(m.RootPath)
	diskReadOnly := m.checkRootDiskReadOnly()

	m.mu.Lock()
	sshUpdated := false
	if sshNS := m.lastSSHNS.Load(); sshNS > 0 {
		sshTime := time.Unix(0, sshNS).UTC()
		if sshTime.After(m.state.LastActiveAt) {
			m.state.LastActiveAt = sshTime
			m.state.LastActiveBy = activeReasonSSH
			sshUpdated = true
		}
	}
	if m.hasPrevPTS {
		if detectPTSInput(m.prevPTS, curPTS, m.prevSampleAt.UTC()) && !sshUpdated {
			m.state.LastActiveAt = now.UTC()
			m.state.LastActiveBy = activeReasonTTY
		}
	}
	m.prevPTS = curPTS
	m.hasPrevPTS = true

	if m.hasPrev {
		elapsedSec := now.Sub(m.prevSampleAt).Seconds()
		if elapsedSec > 0 && cpuUsec >= m.prevCPUUsec {
			coresUsed := float64(cpuUsec-m.prevCPUUsec) / (elapsedSec * 1e6)
			if coresUsed >= activeCPUCoreThreshold {
				m.state.LastActiveAt = now.UTC()
				m.state.LastActiveBy = "cpu"
			}
		}
		if elapsedSec > 0 && ioBytes >= m.prevIOBytes {
			ioRate := float64(ioBytes-m.prevIOBytes) / elapsedSec
			if ioRate >= activeIOBytesPerSec {
				m.state.LastActiveAt = now.UTC()
				m.state.LastActiveBy = "io"
			}
		}
		if hasNet && m.hasPrevNet && elapsedSec > 0 && netBytes >= m.prevNetBytes {
			netRate := float64(netBytes-m.prevNetBytes) / elapsedSec
			if netRate >= activeNetBytesPerSec {
				m.state.LastActiveAt = now.UTC()
				m.state.LastActiveBy = activeReasonNet
			}
		}
	}
	if hasNet {
		m.prevNetBytes = netBytes
		m.hasPrevNet = true
	}
	if hasDockerAct {
		m.applyDockerActivityLocked(dockerAct, now.UTC())
	}
	m.prevCPUUsec = cpuUsec
	m.prevIOBytes = ioBytes
	m.prevSampleAt = now
	m.hasPrev = true

	m.state.GPUActive = gpuActive
	if gpuActive {
		m.state.LastActiveAt = now.UTC()
		m.state.LastActiveBy = activeReasonGPU
	}
	if oomKills > m.state.OOMKills {
		m.state.LastOOMAt = now.UTC()
	}
	m.state.OOMKills = oomKills
	m.state.MemoryLimitBytes = memMax
	m.state.RootDiskUsed = diskUsed
	m.state.RootDiskTotal = diskTotal
	m.state.RootDiskPercent = diskPct
	m.state.RootDiskReadOnly = diskReadOnly
	snap := m.state
	m.mu.Unlock()

	if !m.hasWritten || runtimeStateChanged(m.lastWritten, snap) {
		if err := writeRuntimeState(m.StatePath, snap); err == nil {
			m.lastWritten = snap
			m.hasWritten = true
			m.lastFlushNS.Store(m.nowUnixNano())
		}
	}
}

func runtimeStateChanged(prev, cur RuntimeState) bool {
	if !prev.StartedAt.Equal(cur.StartedAt) ||
		!prev.LastActiveAt.Equal(cur.LastActiveAt) ||
		prev.LastActiveBy != cur.LastActiveBy ||
		prev.GPUActive != cur.GPUActive ||
		prev.OOMKills != cur.OOMKills ||
		prev.MemoryLimitBytes != cur.MemoryLimitBytes ||
		!prev.LastOOMAt.Equal(cur.LastOOMAt) ||
		prev.RootDiskPercent != cur.RootDiskPercent ||
		prev.RootDiskTotal != cur.RootDiskTotal ||
		prev.RootDiskReadOnly != cur.RootDiskReadOnly {
		return true
	}
	var usedDiff uint64
	if cur.RootDiskUsed >= prev.RootDiskUsed {
		usedDiff = cur.RootDiskUsed - prev.RootDiskUsed
	} else {
		usedDiff = prev.RootDiskUsed - cur.RootDiskUsed
	}
	return usedDiff >= diskUsedDirtyDeltaBytes
}

// Banner returns a human-readable warning banner for interactive SSH login
// shells from cached runtime state when recent OOM kills or high root disk
// usage were detected.
func (m *Monitor) Banner() string {
	if m == nil {
		return ""
	}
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
	if st.RootDiskReadOnly {
		lines = append(lines, "[devbox] Warning: Persistent root disk is mounted read-only; writes will fail until the DevBox is restarted.")
	}
	return strings.Join(lines, "\n")
}

// CheckIdle evaluates whether the DevBox had real activity within window using
// the persisted RuntimeState plus a live check of open GPU device handles.
// Missing, unreadable, or corrupt state files fail safe (Active=true) so the
// auto-sleep controller never false-kills a running DevBox.
func CheckIdle(statePath string, window time.Duration) IdleCheckResult {
	return checkIdleWithDev(statePath, "/proc", defaultDevDir, window, time.Now().UTC())
}

func checkIdleWith(statePath, procDir string, window time.Duration, now time.Time) IdleCheckResult {
	return checkIdleWithDev(statePath, procDir, "", window, now)
}

func checkIdleWithDev(statePath, procDir, devDir string, window time.Duration, now time.Time) IdleCheckResult {
	if statePath == "" {
		statePath = DefaultStatePath()
	}
	if window <= 0 {
		window = time.Minute
	}
	var st RuntimeState
	stateOK := false
	if raw, err := os.ReadFile(statePath); err == nil {
		if unmarshalErr := json.Unmarshal(raw, &st); unmarshalErr == nil && !st.LastActiveAt.IsZero() {
			stateOK = true
		}
	}
	liveGPU := false
	if devDir == "" || hasAcceleratorDeviceNodes(devDir) {
		liveGPU = hasActiveGPUProcess(procDir)
	}
	res := IdleCheckResult{
		LastActiveAt:     st.LastActiveAt,
		GPUActive:        liveGPU || st.GPUActive,
		OOMKills:         st.OOMKills,
		RootDiskPercent:  st.RootDiskPercent,
		RootDiskReadOnly: st.RootDiskReadOnly,
	}
	if liveGPU {
		res.Active = true
		res.Reason = activeReasonGPU
		res.LastActiveAt = now
		return res
	}
	if !stateOK {
		// Fail safe: never classify a missing, unreadable, or corrupt state file as idle.
		res.Active = true
		res.Reason = stateUnavailableReason
		return res
	}
	if now.Sub(st.LastActiveAt) < window {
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
// augments it with a live accelerator device FD check when accelerator nodes
// are present.
func ReadDiagnostics(statePath string) RuntimeState {
	return readDiagnosticsWithDev(statePath, "/proc", defaultDevDir, time.Now().UTC())
}

func readDiagnosticsWith(statePath, procDir string, now time.Time) RuntimeState {
	return readDiagnosticsWithDev(statePath, procDir, "", now)
}

func readDiagnosticsWithDev(statePath, procDir, devDir string, now time.Time) RuntimeState {
	if statePath == "" {
		statePath = DefaultStatePath()
	}
	var st RuntimeState
	if raw, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	if (devDir == "" || hasAcceleratorDeviceNodes(devDir)) && hasActiveGPUProcess(procDir) {
		st.GPUActive = true
		if now.After(st.LastActiveAt) {
			st.LastActiveAt = now
			st.LastActiveBy = activeReasonGPU
		}
	}
	return st
}

func (m *Monitor) checkRootDiskReadOnly() bool {
	if m.CheckReadOnly != nil {
		return m.CheckReadOnly(m.RootPath, m.RootProbePath)
	}
	return checkDiskReadOnly(m.RootPath, m.RootProbePath)
}

func (m *Monitor) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	// Preserve the monotonic clock reading for elapsed/idle math; callers that
	// persist timestamps format or convert to UTC at serialization time.
	return time.Now()
}

func (m *Monitor) nowUnixNano() int64 {
	if m.Now != nil {
		return m.Now().UnixNano()
	}
	return time.Now().UnixNano()
}

var stateTmpSeq atomic.Uint64

func writeRuntimeState(dst string, st RuntimeState) error {
	if dst == "" {
		return nil
	}
	dir := filepath.Dir(dst)
	base := filepath.Base(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	tmpName := fmt.Sprintf(".state-%d-%d-%d.tmp", os.Getpid(), time.Now().UnixNano(), stateTmpSeq.Add(1))
	f, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpName)
		}
	}()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmpName, base); err != nil {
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
		rest, ok := strings.CutPrefix(line, key)
		if !ok || len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t') {
			continue
		}
		rest = strings.TrimSpace(rest)
		if sp := strings.IndexAny(rest, " \t"); sp >= 0 {
			rest = rest[:sp]
		}
		v, _ := strconv.ParseInt(rest, 10, 64)
		return v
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

type dockerActivitySnapshot struct {
	CPUUsec        int64  `json:"cpuUsec"`
	IOBytes        uint64 `json:"ioBytes"`
	ActiveRequests int64  `json:"activeRequests"`
	LastAPIAt      string `json:"lastApiAt,omitempty"`
	UpdatedAt      string `json:"updatedAt"`
}

func readDockerActivity(path string) (dockerActivitySnapshot, bool) {
	if path == "" {
		return dockerActivitySnapshot{}, false
	}
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() || fi.Size() <= 0 || fi.Size() > dockerActivityMaxBytes {
		return dockerActivitySnapshot{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return dockerActivitySnapshot{}, false
	}
	var snap dockerActivitySnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return dockerActivitySnapshot{}, false
	}
	return snap, true
}

// dockerActivityMaxStaleness bounds how long an unrefreshed activity.json with
// ActiveRequests > 0 is treated as live API activity (docker-nri refreshes
// activity.json every maintenance tick, default 15s).
const dockerActivityMaxStaleness = 2 * time.Minute

func (m *Monitor) applyDockerActivityLocked(act dockerActivitySnapshot, now time.Time) {
	sampleAt := now
	hasFreshUpdate := false
	if act.UpdatedAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, act.UpdatedAt); err == nil {
			sampleAt = parsed.UTC()
			hasFreshUpdate = now.Sub(sampleAt) <= dockerActivityMaxStaleness
		}
	}

	if act.ActiveRequests > 0 && (act.UpdatedAt == "" || hasFreshUpdate) {
		m.state.LastActiveAt = now
		m.state.LastActiveBy = activeReasonDockerAPI
	} else if act.LastAPIAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, act.LastAPIAt); err == nil {
			t = t.UTC()
			if t.After(now) {
				t = now
			}
			if t.After(m.state.LastActiveAt) {
				m.state.LastActiveAt = t
				m.state.LastActiveBy = activeReasonDockerAPI
			}
		}
	}

	if !m.hasPrevDocker {
		m.prevDockerCPU = act.CPUUsec
		m.prevDockerIO = act.IOBytes
		m.prevDockerAt = sampleAt
		m.hasPrevDocker = true
		return
	}

	// Skip duplicate reads of the same docker-nri snapshot between maintenance ticks.
	if !sampleAt.After(m.prevDockerAt) {
		return
	}
	elapsedSec := sampleAt.Sub(m.prevDockerAt).Seconds()
	if elapsedSec > 0 {
		if act.CPUUsec >= m.prevDockerCPU {
			coresUsed := float64(act.CPUUsec-m.prevDockerCPU) / (elapsedSec * 1e6)
			if coresUsed >= activeCPUCoreThreshold {
				m.state.LastActiveAt = now
				m.state.LastActiveBy = activeReasonDockerCPU
			}
		}
		if act.IOBytes >= m.prevDockerIO {
			ioRate := float64(act.IOBytes-m.prevDockerIO) / elapsedSec
			if ioRate >= activeIOBytesPerSec {
				m.state.LastActiveAt = now
				m.state.LastActiveBy = activeReasonDockerIO
			}
		}
	}
	m.prevDockerCPU = act.CPUUsec
	m.prevDockerIO = act.IOBytes
	m.prevDockerAt = sampleAt
}

// readNetDevBytes sums RX+TX bytes across external Pod network interfaces from
// <procDir>/net/dev, ignoring loopback and local virtual bridge/veth interfaces.
// Because docker-nri shares the Pod network namespace, this captures network
// downloads (e.g. apt, pip, docker pull) initiated both in the main container
// and inside inner Docker containers.
func readNetDevBytes(procDir string) (uint64, bool) {
	if procDir == "" {
		return 0, false
	}
	raw, err := os.ReadFile(filepath.Join(procDir, "net", "dev"))
	if err != nil {
		return 0, false
	}
	var total uint64
	found := false
	lineNum := 0
	for line := range strings.SplitSeq(string(raw), "\n") {
		lineNum++
		if lineNum <= 2 {
			continue
		}
		iface, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name := strings.TrimSpace(iface)
		if name == "" || isIgnoredNetIface(name) {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 9 {
			continue
		}
		rx, err1 := strconv.ParseUint(fields[0], 10, 64)
		tx, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		total += rx + tx
		found = true
	}
	return total, found
}

func isIgnoredNetIface(name string) bool {
	if name == "lo" {
		return true
	}
	for _, prefix := range []string{"docker", "br-", "veth", "tunl", "sit", "ip6tnl"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// hasAcceleratorDeviceNodes probes devDir (normally /dev) once at startup for
// compute accelerator device nodes across supported vendors:
//   - NVIDIA:     /dev/nvidia[0-9]+
//   - AMD ROCm:   /dev/kfd or /dev/dri/renderD[0-9]+
//   - Ascend NPU: /dev/davinci[0-9]+
//
// CPU-only pods have none of these device nodes and skip /proc/*/fd scanning
// completely.
func hasAcceleratorDeviceNodes(devDir string) bool {
	if devDir == "" {
		return false
	}
	if _, err := os.Lstat(filepath.Join(devDir, "kfd")); err == nil {
		return true
	}
	if dirHasMatchingName(devDir, func(name string) bool {
		return hasNumericSuffix(name, "nvidia") || hasNumericSuffix(name, "davinci")
	}) {
		return true
	}
	return dirHasMatchingName(filepath.Join(devDir, "dri"), func(name string) bool {
		return hasNumericSuffix(name, "renderD")
	})
}

func dirHasMatchingName(dir string, match func(string) bool) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(names, match)
}

func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func hasActiveGPUProcess(procDir string) bool {
	if procDir == "" {
		return false
	}
	procF, err := os.Open(procDir)
	if err != nil {
		return false
	}
	pids, err := procF.Readdirnames(-1)
	_ = procF.Close()
	if err != nil {
		return false
	}
	for _, pid := range pids {
		if !isAllDigits(pid) {
			continue
		}
		fdDir := filepath.Join(procDir, pid, "fd")
		fdF, err := os.Open(fdDir)
		if err != nil {
			continue
		}
		fds, err := fdF.Readdirnames(-1)
		_ = fdF.Close()
		if err != nil {
			continue
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(fdDir, fd))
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
