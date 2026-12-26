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

package sshhost

import (
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

var (
	credGeteuid         = os.Geteuid
	credGetegid         = os.Getegid
	credGetgroups       = os.Getgroups
	credLookupID        = user.LookupId
	credLchown          = os.Lchown
	credPrctlNoNewPrivs = defaultCredPrctlNoNewPrivs
)

func defaultCredPrctlNoNewPrivs() error {
	return unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)
}

// verifyAgentPeerCred checks SO_PEERCRED on an accepted Unix domain socket
// connection so only the expected session UID (or current effective UID) can
// access the forwarded SSH agent socket.
func verifyAgentPeerCred(conn net.Conn, cfg Config) error {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return nil
	}
	rawConn, err := unixConn.SyscallConn()
	if err != nil {
		return fmt.Errorf("inspect agent peer syscall conn: %w", err)
	}
	var (
		ucred    *unix.Ucred
		sockErr  error
		expected uint32
	)
	if cfg.RunAsUser != nil && *cfg.RunAsUser >= 0 {
		expected = uint32(*cfg.RunAsUser)
	} else {
		expected = uint32(credGeteuid())
	}
	if ctrlErr := rawConn.Control(func(fd uintptr) {
		ucred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); ctrlErr != nil {
		return fmt.Errorf("control agent peer socket: %w", ctrlErr)
	}
	if sockErr != nil {
		return fmt.Errorf("getsockopt SO_PEERCRED: %w", sockErr)
	}
	if ucred.Uid != expected {
		return fmt.Errorf("agent socket peer uid %d does not match session uid %d", ucred.Uid, expected)
	}
	return nil
}

func shouldSetNoNewPrivs(runAsUser *int64) bool {
	return (runAsUser != nil && *runAsUser > 0) || credGeteuid() > 0
}

// startWithNoNewPrivs locks the launching OS thread and applies
// PR_SET_NO_NEW_PRIVS before starting non-root child processes so NO_NEW_PRIVS
// is guaranteed even under cgo ENOTSUP fallback or standalone sshhost.Serve.
func startWithNoNewPrivs(cfg Config, start func() error) error {
	if !shouldSetNoNewPrivs(cfg.RunAsUser) {
		return start()
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := credPrctlNoNewPrivs(); err != nil {
		return fmt.Errorf("apply PR_SET_NO_NEW_PRIVS: %w", err)
	}
	return start()
}

// isAccessibleDirForConfig checks whether dir is an existing directory that the
// target session credential can chdir into. When dropping privileges from root
// (which holds CAP_DAC_OVERRIDE), it evaluates POSIX traverse (x) bits along
// every path component against the resolved target (uid, gid, groups) instead
// of relying on os.Open as UID 0.
func isAccessibleDirForConfig(dir string, cfg Config) bool {
	if dir == "" {
		return false
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	cred, credErr := buildCredential(cfg.RunAsUser, cfg.RunAsGroup, cfg.SupplementalGroups)
	if credErr != nil {
		return false
	}
	if cred == nil {
		return unix.Access(dir, unix.X_OK) == nil
	}
	if cred.Uid == 0 {
		return true
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	resolved = filepath.Clean(resolved)
	if !filepath.IsAbs(resolved) {
		abs, absErr := filepath.Abs(resolved)
		if absErr != nil {
			return false
		}
		resolved = abs
	}
	return canTraversePathAs(resolved, cred.Uid, cred.Gid, cred.Groups)
}

func canTraversePathAs(absPath string, uid, gid uint32, groups []uint32) bool {
	cur := "/"
	if !canTraverseDirEntry(cur, uid, gid, groups) {
		return false
	}
	trimmed := strings.TrimPrefix(absPath, "/")
	if trimmed == "" {
		return true
	}
	for part := range strings.SplitSeq(trimmed, "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		if !canTraverseDirEntry(cur, uid, gid, groups) {
			return false
		}
	}
	return true
}

func canTraverseDirEntry(path string, uid, gid uint32, groups []uint32) bool {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return false
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return false
	}
	switch {
	case st.Uid == uid:
		return st.Mode&0o100 != 0
	case st.Gid == gid || slices.Contains(groups, st.Gid):
		return st.Mode&0o010 != 0
	default:
		return st.Mode&0o001 != 0
	}
}

type processCred struct {
	cred *syscall.Credential
}

func buildCredential(runAsUser, runAsGroup *int64, supplementalGroups []int64) (*syscall.Credential, error) {
	if err := validateCredentialIDs(runAsUser, runAsGroup, supplementalGroups); err != nil {
		return nil, err
	}
	if runAsUser == nil && runAsGroup == nil && len(supplementalGroups) == 0 {
		return nil, nil
	}

	curEUID := credGeteuid()
	curEGID := credGetegid()
	uid := uint32(curEUID)
	gid := uint32(curEGID)
	if runAsUser != nil {
		uid = uint32(*runAsUser)
		if runAsGroup == nil {
			if *runAsUser > 0 {
				// Standardize non-root fallback primary GID to uid (never 0 / root group)
				// when /etc/passwd does not contain a matching entry.
				gid = uid
			}
			if acct, err := credLookupID(strconv.FormatInt(*runAsUser, 10)); err == nil {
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
	// without CAP_SETGID, and for root it avoids redundant SFTP subprocess forks.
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
			current, err = credGetgroups()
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
	current, err := credGetgroups()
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

func applyCredential(cmd *exec.Cmd, cfg Config) (*processCred, error) {
	cred, err := buildCredential(cfg.RunAsUser, cfg.RunAsGroup, cfg.SupplementalGroups)
	if err != nil || cred == nil {
		return nil, err
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Credential = cred
	return &processCred{cred: cred}, nil
}

func startPTY(cmd *exec.Cmd, pc *processCred) (*os.File, error) {
	if pc == nil || pc.cred == nil {
		return pty.Start(cmd)
	}
	ptmx, tty, err := pty.Open()
	if err != nil {
		return nil, err
	}
	if credGeteuid() == 0 {
		if pc.cred.Uid == math.MaxUint32 || pc.cred.Gid == math.MaxUint32 {
			_ = tty.Close()
			_ = ptmx.Close()
			return nil, fmt.Errorf("pty ownership uid=%d gid=%d cannot be applied", pc.cred.Uid, pc.cred.Gid)
		}
		if err := tty.Chown(int(pc.cred.Uid), int(pc.cred.Gid)); err != nil {
			_ = tty.Close()
			_ = ptmx.Close()
			return nil, fmt.Errorf("chown pty slave: %w", err)
		}
		if err := tty.Chmod(0o600); err != nil {
			_ = tty.Close()
			_ = ptmx.Close()
			return nil, fmt.Errorf("chmod pty slave: %w", err)
		}
	}
	cmd.Stdin = tty
	cmd.Stdout = tty
	cmd.Stderr = tty
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	cmd.SysProcAttr.Setctty = true
	cmd.SysProcAttr.Setpgid = false
	startErr := cmd.Start()
	_ = tty.Close()
	if startErr != nil {
		_ = ptmx.Close()
		return nil, startErr
	}
	return ptmx, nil
}

func chownPathIfRoot(target string, runAsUser, runAsGroup *int64) error {
	if credGeteuid() != 0 || (runAsUser == nil && runAsGroup == nil) {
		return nil
	}
	uid := -1
	gid := -1
	if runAsUser != nil {
		if *runAsUser < 0 || *runAsUser >= math.MaxUint32 {
			return fmt.Errorf("runAsUser %d cannot be applied with lchown", *runAsUser)
		}
		uid = int(uint32(*runAsUser))
		if runAsGroup == nil {
			if *runAsUser > 0 {
				// Standardize non-root fallback primary GID to uid (never 0 / root group).
				gid = uid
			}
			if acct, err := credLookupID(strconv.FormatInt(*runAsUser, 10)); err == nil {
				if parsed, parseErr := strconv.ParseUint(acct.Gid, 10, 32); parseErr == nil && parsed < math.MaxUint32 && (*runAsUser == 0 || parsed > 0) {
					gid = int(uint32(parsed))
				}
			}
		}
	}
	if runAsGroup != nil {
		if *runAsGroup < 0 || *runAsGroup >= math.MaxUint32 {
			return fmt.Errorf("runAsGroup %d cannot be applied with lchown", *runAsGroup)
		}
		gid = int(uint32(*runAsGroup))
	}
	if uid == -1 && gid == -1 {
		return nil
	}
	return credLchown(target, uid, gid)
}

func needsCredentialDrop(cfg Config) bool {
	if cfg.RunAsUser == nil && cfg.RunAsGroup == nil && len(cfg.SupplementalGroups) == 0 {
		return false
	}
	cred, err := buildCredential(cfg.RunAsUser, cfg.RunAsGroup, cfg.SupplementalGroups)
	if err != nil {
		// Fail closed: do not serve in-process SFTP when credential config is invalid.
		return true
	}
	return cred != nil
}
