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

package sshhost

import (
	"net"
	"os"
	"os/exec"

	"github.com/creack/pty"
)

type processCred struct{}

func applyCredential(_ *exec.Cmd, cfg Config) (*processCred, error) {
	if err := validateCredentialIDs(cfg.RunAsUser, cfg.RunAsGroup, cfg.SupplementalGroups); err != nil {
		return nil, err
	}
	return nil, nil
}

func startPTY(cmd *exec.Cmd, _ *processCred) (*os.File, error) {
	return pty.Start(cmd)
}

func chownPathIfRoot(string, *int64, *int64) error { return nil }

func needsCredentialDrop(Config) bool { return false }

func startWithNoNewPrivs(_ Config, start func() error) error { return start() }

func verifyAgentPeerCred(net.Conn, Config) error { return nil }

func isAccessibleDirForConfig(dir string, _ Config) bool {
	if dir == "" {
		return false
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}
