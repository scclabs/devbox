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
	"math"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strconv"
	"syscall"

	"github.com/creack/pty"
)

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

	// If the container runtime already started devbox-init as the requested
	// non-root UID/GID, omit Credential so Go does not invoke setgroups(2)
	// without CAP_SETGID.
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
	if os.Geteuid() == 0 {
		_ = tty.Chown(int(pc.cred.Uid), int(pc.cred.Gid))
		_ = tty.Chmod(0o600)
	}
	cmd.Stdin = tty
	cmd.Stdout = tty
	cmd.Stderr = tty
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	cmd.SysProcAttr.Setctty = true
	startErr := cmd.Start()
	_ = tty.Close()
	if startErr != nil {
		_ = ptmx.Close()
		return nil, startErr
	}
	return ptmx, nil
}

func chownPathIfRoot(target string, runAsUser, runAsGroup *int64) error {
	if os.Geteuid() != 0 || (runAsUser == nil && runAsGroup == nil) {
		return nil
	}
	uid := -1
	gid := -1
	if runAsUser != nil && *runAsUser >= 0 && *runAsUser <= math.MaxInt32 {
		uid = int(*runAsUser)
		if runAsGroup == nil {
			if acct, err := user.LookupId(strconv.FormatInt(*runAsUser, 10)); err == nil {
				if parsed, parseErr := strconv.ParseInt(acct.Gid, 10, 32); parseErr == nil && parsed >= 0 {
					gid = int(parsed)
				}
			}
		}
	}
	if runAsGroup != nil && *runAsGroup >= 0 && *runAsGroup <= math.MaxInt32 {
		gid = int(*runAsGroup)
	}
	if uid == -1 && gid == -1 {
		return nil
	}
	return os.Lchown(target, uid, gid)
}

func needsCredentialDrop(cfg Config) bool {
	cred, err := buildCredential(cfg.RunAsUser, cfg.RunAsGroup, cfg.SupplementalGroups)
	return err == nil && cred != nil
}
