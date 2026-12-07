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
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strconv"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// Child processes are started with Setpgid so one signal reaches the whole
// tree, and reaped here rather than through exec.Cmd.Wait: PID 1 must reap
// orphans, and a wait4(-1) racing exec.Cmd.Wait would steal the managed
// child's exit status. Instead every spawned pid is registered, and the
// reaper routes its status to a per-pid channel that Wait reads.
var (
	reapMu      sync.Mutex
	reapWaiters = map[int]chan unix.WaitStatus{}
	reapOnce    sync.Once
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

	reapMu.Lock()
	defer reapMu.Unlock()

	proc, err := os.StartProcess(binPath, argv, &os.ProcAttr{
		Dir:   resolveExistingDir(cmd.Dir),
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
		Env:   cmd.Env,
		Sys:   &syscall.SysProcAttr{Setpgid: true, Credential: cred},
	})
	if err != nil {
		return nil, err
	}
	status := make(chan unix.WaitStatus, 1)
	reapWaiters[proc.Pid] = status
	return &osProcess{pid: proc.Pid, status: status}, nil
}

func buildCredential(runAsUser, runAsGroup *int64, supplementalGroups []int64) (*syscall.Credential, error) {
	if err := validateCredentialIDs(runAsUser, runAsGroup, supplementalGroups); err != nil {
		return nil, err
	}
	if runAsUser == nil && runAsGroup == nil && len(supplementalGroups) == 0 {
		return nil, nil
	}

	uid := uint32(os.Geteuid())
	gid := uint32(os.Getegid())
	if runAsUser != nil {
		uid = uint32(*runAsUser)
		if runAsGroup == nil {
			if acct, err := user.LookupId(strconv.FormatInt(*runAsUser, 10)); err == nil {
				if parsed, parseErr := strconv.ParseUint(acct.Gid, 10, 32); parseErr == nil {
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

	if os.Geteuid() != 0 && uint32(os.Geteuid()) == uid && uint32(os.Getegid()) == gid && currentProcessHasGroups(groups) {
		return nil, nil
	}
	return &syscall.Credential{
		Uid:    uid,
		Gid:    gid,
		Groups: groups,
	}, nil
}

func currentProcessHasGroups(want []uint32) bool {
	if len(want) == 0 {
		return true
	}
	current, err := os.Getgroups()
	if err != nil {
		return false
	}
	for _, g := range want {
		if !slices.Contains(current, int(g)) {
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

// startReaper drains children reparented to PID 1 so the container never
// accumulates zombies. It runs once per process lifetime.
func startReaper() {
	reapOnce.Do(func() {
		go func() {
			idle := unix.Timespec{Nsec: 100 * 1000 * 1000}
			for {
				reaped := reapOnceAll()
				if !reaped {
					_ = unix.Nanosleep(&idle, nil)
				}
			}
		}()
	})
}

// reapOnceAll reaps every child that has exited, returning whether it did any
// work. The lock is held across wait4 and registration so a pid cannot exit
// between being spawned and being registered.
func reapOnceAll() bool {
	reapedAny := false
	for {
		var status unix.WaitStatus
		reapMu.Lock()
		pid, err := unix.Wait4(-1, &status, unix.WNOHANG, nil)
		if err == nil && pid > 0 {
			if ch, ok := reapWaiters[pid]; ok {
				delete(reapWaiters, pid)
				ch <- status
			}
			reapedAny = true
		}
		reapMu.Unlock()

		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil && !errors.Is(err, unix.ECHILD):
			return reapedAny
		case err == nil && pid <= 0:
			return reapedAny
		}
	}
}
