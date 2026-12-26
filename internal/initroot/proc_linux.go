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
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// Child processes are started with Setpgid so one signal reaches the whole
// tree, and reaped here rather than through exec.Cmd.Wait: PID 1 must reap
// orphans, and a wait4(-1) racing exec.Cmd.Wait would steal the managed
// child's exit status. Instead every spawned pid is registered, and the
// reaper routes its status to a per-pid channel that Wait reads.
var (
	reapMu                      sync.Mutex
	reapWaiters                 = map[int]chan unix.WaitStatus{}
	reapOnce                    sync.Once
	wait4Fn                     = unix.Wait4
	currentEGID                 = os.Getegid
	currentGroups               = os.Getgroups
	noNewPrivsAllThreads        atomic.Bool
	allThreadsPrctlNoNewPrivsFn = defaultAllThreadsPrctlNoNewPrivs
	threadPrctlNoNewPrivsFn     = defaultThreadPrctlNoNewPrivs
)

// DefaultStarter spawns the managed command directly in its own process group.
// The container already runs without CAP_SYS_ADMIN (overlay-nri assembles the
// rootfs on the host), so no capability-trimming exec wrapper is needed.
func DefaultStarter(cmd Command) (Process, error) {
	if cmd.Path == "" {
		return nil, errors.New("managed command path is empty")
	}
	binPath, err := exec.LookPath(cmd.Path)
	if err != nil {
		return nil, err
	}
	cred, err := buildCredential(cmd.RunAsUser, cmd.RunAsGroup, cmd.SupplementalGroups)
	if err != nil {
		return nil, err
	}
	argv := make([]string, 0, 1+len(cmd.Args))
	argv = append(argv, binPath)
	argv = append(argv, cmd.Args...)

	startReaper()
	var (
		pid    int
		status chan unix.WaitStatus
	)
	err = withThreadNoNewPrivs(cmd.RunAsUser, func() error {
		reapMu.Lock()
		defer reapMu.Unlock()
		proc, startErr := os.StartProcess(binPath, argv, &os.ProcAttr{
			Dir:   resolveExistingDir(cmd.Dir),
			Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
			Env:   cmd.Env,
			Sys:   &syscall.SysProcAttr{Setpgid: true, Credential: cred},
		})
		if startErr != nil {
			return startErr
		}
		pid = proc.Pid
		status = make(chan unix.WaitStatus, 1)
		reapWaiters[pid] = status
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &osProcess{pid: pid, status: status}, nil
}

func buildCredential(runAsUser, runAsGroup *int64, supplementalGroups []int64) (*syscall.Credential, error) {
	if err := validateCredentialIDs(runAsUser, runAsGroup, supplementalGroups); err != nil {
		return nil, err
	}
	if runAsUser == nil && runAsGroup == nil && len(supplementalGroups) == 0 {
		return nil, nil
	}

	curEUID := currentEUID()
	curEGID := currentEGID()
	uid := uint32(curEUID)
	gid := uint32(curEGID)
	if runAsUser != nil {
		uid = uint32(*runAsUser)
		if runAsGroup == nil {
			if *runAsUser > 0 {
				// Standardize non-root fallback primary GID to uid (never 0 / root group)
				// when /etc/passwd does not contain an entry for runAsUser.
				gid = uid
			}
			if acct, err := lookupUserID(strconv.FormatInt(*runAsUser, 10)); err == nil {
				if parsed, parseErr := strconv.ParseUint(acct.Gid, 10, 32); parseErr == nil &&
					parsed < math.MaxUint32 && (*runAsUser == 0 || parsed > 0) {
					gid = uint32(parsed)
				}
			}
		}
	}
	if runAsGroup != nil {
		gid = uint32(*runAsGroup)
	}

	groups := make([]uint32, 0, len(supplementalGroups))
	for _, g := range supplementalGroups {
		g32 := uint32(g)
		if !slices.Contains(groups, g32) {
			groups = append(groups, g32)
		}
	}

	// Skip Credential when the current process already runs with the requested
	// UID, GID, and group set: for non-root this avoids EPERM from setgroups(2)
	// without CAP_SETGID, and for root (including CAP_SETUID/CAP_SETGID-dropped
	// UID-0 containers) it avoids redundant credential syscalls.
	if uint32(curEUID) == uid && uint32(curEGID) == gid {
		if curEUID != 0 && currentProcessHasGroups(groups, gid) {
			return nil, nil
		}
		if curEUID == 0 && currentProcessGroupsMatch(groups, gid) {
			return nil, nil
		}
	}
	return &syscall.Credential{
		Uid:    uid,
		Gid:    gid,
		Groups: groups,
	}, nil
}

func currentProcessHasGroups(want []uint32, primaryGID uint32) bool {
	if len(want) == 0 {
		return true
	}
	var current []int
	loaded := false
	for _, g := range want {
		if g == primaryGID {
			continue
		}
		if !loaded {
			var err error
			current, err = currentGroups()
			if err != nil {
				return false
			}
			loaded = true
		}
		if !slices.ContainsFunc(current, func(c int) bool { return c >= 0 && uint32(c) == g }) {
			return false
		}
	}
	return true
}

func currentProcessGroupsMatch(want []uint32, primaryGID uint32) bool {
	current, err := currentGroups()
	if err != nil {
		return false
	}
	wantSet := make(map[uint32]struct{}, len(want)+1)
	wantSet[primaryGID] = struct{}{}
	for _, g := range want {
		wantSet[g] = struct{}{}
	}
	curSet := make(map[uint32]struct{}, len(current)+1)
	curSet[primaryGID] = struct{}{}
	for _, g := range current {
		if g >= 0 {
			curSet[uint32(g)] = struct{}{}
		}
	}
	if len(curSet) != len(wantSet) {
		return false
	}
	for g := range wantSet {
		if _, ok := curSet[g]; !ok {
			return false
		}
	}
	return true
}

func configureHookCmd(cmd *exec.Cmd, hookCmd Command) error {
	cred, err := buildCredential(hookCmd.RunAsUser, hookCmd.RunAsGroup, hookCmd.SupplementalGroups)
	if err != nil {
		return err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:    true,
		Credential: cred,
	}
	return nil
}

func startHookCmd(cmd *exec.Cmd, hookCmd Command) error {
	return withThreadNoNewPrivs(hookCmd.RunAsUser, cmd.Start)
}

func killProcessGroup(pid int) {
	if pid > 0 {
		_ = unix.Kill(-pid, unix.SIGKILL)
	}
}

type osProcess struct {
	pid    int
	status chan unix.WaitStatus

	once sync.Once
	code int
	err  error
}

func (p *osProcess) Pid() int { return p.pid }

// SignalGroup signals the whole group, so sshd and anything a shell
// forked all receive it; signalling only the leader would leave them holding
// the root disk.
func (p *osProcess) SignalGroup(sig os.Signal) error {
	unixSig, ok := sig.(syscall.Signal)
	if !ok {
		return fmt.Errorf("unsupported signal %v", sig)
	}
	return unix.Kill(-p.pid, unixSig)
}

func (p *osProcess) Wait() (int, error) {
	p.once.Do(func() {
		status, ok := <-p.status
		if !ok {
			p.code, p.err = 1, errors.New("managed process status was lost")
			return
		}
		p.code = waitStatusExitCode(status)
	})
	return p.code, p.err
}

func waitStatusExitCode(status unix.WaitStatus) int {
	if status.Signaled() {
		return 128 + int(status.Signal())
	}
	return status.ExitStatus()
}

type reapedExitError int

func (e reapedExitError) Error() string   { return fmt.Sprintf("exit status %d", int(e)) }
func (e reapedExitError) ExitStatus() int { return int(e) }

// PrepareCommandWait starts cmd while holding reapMu and registers its PID in
// reapWaiters so PID 1's wait4(-1) orphan reaper never steals the exit status
// from built-in SSH sessions (avoiding spurious ECHILD errors).
//
// Because PrepareCommandWait reaps the child via wait4(-1) instead of calling
// cmd.Wait, callers must construct cmd with exec.Command (not CommandContext)
// and only attach nil or *os.File stdio descriptors so os/exec does not create
// internal pipes or watchCtx goroutines that would never be drained.
func PrepareCommandWait(cmd *exec.Cmd, start func() error) (func() error, error) {
	if cmd == nil {
		return nil, errors.New("command is nil")
	}
	if !isNilOrOSFile(cmd.Stdin) || !isNilOrOSFile(cmd.Stdout) || !isNilOrOSFile(cmd.Stderr) {
		return nil, errors.New("prepare command wait requires nil or *os.File stdio descriptors")
	}
	startReaper()
	reapMu.Lock()
	if err := start(); err != nil {
		reapMu.Unlock()
		return nil, err
	}
	if cmd.Process == nil {
		reapMu.Unlock()
		return nil, errors.New("started command has no process")
	}
	pid := cmd.Process.Pid
	ch := make(chan unix.WaitStatus, 1)
	reapWaiters[pid] = ch
	reapMu.Unlock()

	return func() error {
		status, ok := <-ch
		_ = cmd.Process.Release()
		if !ok {
			return errors.New("reaped child status was lost")
		}
		code := waitStatusExitCode(status)
		if code == 0 {
			return nil
		}
		return reapedExitError(code)
	}, nil
}

func isNilOrOSFile(v any) bool {
	if v == nil {
		return true
	}
	_, ok := v.(*os.File)
	return ok
}

func defaultAllThreadsPrctlNoNewPrivs() error {
	_, _, errno := syscall.AllThreadsSyscall6(
		unix.SYS_PRCTL,
		unix.PR_SET_NO_NEW_PRIVS,
		1, 0, 0, 0, 0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}

func defaultThreadPrctlNoNewPrivs() error {
	return unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)
}

func shouldSetNoNewPrivs(runAsUser *int64) bool {
	return (runAsUser != nil && *runAsUser > 0) || currentEUID() > 0
}

// applyNoNewPrivs sets PR_SET_NO_NEW_PRIVS across all OS threads whenever PID 1
// runs as non-root (currentEUID > 0) or launches non-root workloads
// (runAsUser > 0). Because NO_NEW_PRIVS is inherited across fork/execve while
// CAP_SETUID/CAP_SETGID remain intact in UID-0 PID 1, child processes still
// drop to Credential cleanly but can never escalate back to UID 0 via
// setuid-root binaries or file capabilities.
func applyNoNewPrivs(runAsUser *int64) error {
	if !shouldSetNoNewPrivs(runAsUser) {
		return nil
	}
	if err := allThreadsPrctlNoNewPrivsFn(); err != nil {
		if errors.Is(err, syscall.ENOTSUP) {
			// Fallback for cgo-linked binaries (e.g. go test -race on Linux):
			// set NO_NEW_PRIVS on this thread now and enforce per-thread
			// LockOSThread + prctl in withThreadNoNewPrivs at child launch.
			return threadPrctlNoNewPrivsFn()
		}
		return err
	}
	noNewPrivsAllThreads.Store(true)
	return nil
}

// withThreadNoNewPrivs locks the OS thread and sets PR_SET_NO_NEW_PRIVS before
// launching a non-root child process whenever process-wide AllThreadsSyscall6
// has not already applied it (e.g. cgo ENOTSUP fallback or direct callers).
func withThreadNoNewPrivs(runAsUser *int64, fn func() error) error {
	if !shouldSetNoNewPrivs(runAsUser) || noNewPrivsAllThreads.Load() {
		return fn()
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := threadPrctlNoNewPrivsFn(); err != nil {
		return fmt.Errorf("apply PR_SET_NO_NEW_PRIVS: %w", err)
	}
	return fn()
}

// startReaper drains children reparented to PID 1 so the container never
// accumulates zombies. It installs a SIGCHLD handler synchronously, performs
// an immediate startup drain, and then wakes strictly on SIGCHLD (0 idle
// wakeups/sec).
func startReaper() {
	reapOnce.Do(func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, unix.SIGCHLD)
		go func() {
			for {
				reapOnceAll()
				<-sigCh
			}
		}()
	})
}

// drainReaper performs a synchronous fallback reap pass on shutdown so no
// reparented child is ever missed before PID 1 exits.
func drainReaper() {
	reapOnceAll()
}

// reapOnceAll reaps every child that has exited, returning whether it did any
// work. The lock is held across wait4 and registration so a pid cannot exit
// between being spawned and being registered.
func reapOnceAll() bool {
	reapedAny := false
	for {
		var status unix.WaitStatus
		reapMu.Lock()
		pid, err := wait4Fn(-1, &status, unix.WNOHANG, nil)
		if err == nil && pid > 0 {
			switch {
			case status.Exited() || status.Signaled():
				if ch, ok := reapWaiters[pid]; ok {
					delete(reapWaiters, pid)
					ch <- status
				}
				reapedAny = true
			case status.Stopped():
				// A child attempting ptrace(PTRACE_TRACEME) reports stopped
				// states to wait4 even without WUNTRACED; detach so it cannot
				// hang in TASK_TRACED or masquerade as exit status -1.
				_ = unix.PtraceDetach(pid)
			}
		}
		reapMu.Unlock()

		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			// Return on any non-EINTR error including unix.ECHILD so an
			// empty child table never spinlocks PID 1 at 100% CPU.
			return reapedAny
		case pid <= 0:
			return reapedAny
		}
	}
}
