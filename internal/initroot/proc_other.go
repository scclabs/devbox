//go:build !linux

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
	"os/exec"
	"syscall"
)

// DefaultStarter is only meaningful on Linux; tests substitute their own.
func DefaultStarter(Command) (Process, error) { return nil, ErrUnsupported }

// PrepareCommandWait falls back to standard exec.Cmd.Wait outside Linux.
func PrepareCommandWait(cmd *exec.Cmd, start func() error) (func() error, error) {
	if err := start(); err != nil {
		return nil, err
	}
	return cmd.Wait, nil
}

// startReaper is a no-op outside Linux.
func startReaper() {}

// drainReaper is a no-op outside Linux.
func drainReaper() {}

// applyNoNewPrivs is a no-op outside Linux.
func applyNoNewPrivs(*int64) error { return nil }

func configureHookCmd(cmd *exec.Cmd, hookCmd Command) error {
	if err := validateCredentialIDs(hookCmd.RunAsUser, hookCmd.RunAsGroup, hookCmd.SupplementalGroups); err != nil {
		return err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return nil
}

func startHookCmd(cmd *exec.Cmd, _ Command) error {
	return cmd.Start()
}

func killProcessGroup(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}
