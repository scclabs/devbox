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
	"os"
	"sync"

	"github.com/scclabs/devbox/internal/sshhost"
)

// SSHDir is where the operator mounts the per-DevBox host key Secret. It sits
// outside /run/devbox so key material stays isolated from the runtime helper
// binary and state directory.
const SSHDir = "/run/devbox-ssh"

// DefaultSSHListen is the port the built-in server takes. Port 22 rather than a
// high port so an unmodified `ssh <host>` works, and so a northbound gateway
// route can forward to the same service port the user's own sshd would use.
const DefaultSSHListen = ":22"

// SSHOptions configures the built-in SSH server. A nil SSH in BootOptions
// disables it, which is what happens when spec.access.ssh is absent or the
// image is expected to run its own sshd.
type SSHOptions struct {
	// Listen is the address to bind, ":22" by default.
	Listen string
	// HostKeyPath and AuthorizedKeysPath are files inside the Secret mount.
	HostKeyPath        string
	AuthorizedKeysPath string
	// Shell is the interactive login shell; empty means /bin/bash.
	Shell string
	// WorkDir is the preferred starting directory for SSH and SFTP sessions.
	WorkDir string
	// DisableLocalPortForwarding disables loopback-only direct-tcpip local forwarding.
	DisableLocalPortForwarding bool
	// AllowAgentForwarding enables auth-agent-req@openssh.com agent forwarding.
	AllowAgentForwarding bool
	// AllowReversePortForwarding enables loopback-only tcpip-forward reverse forwarding.
	AllowReversePortForwarding bool
	// RunAsUser, RunAsGroup, and SupplementalGroups optionally switch credentials
	// for spawned SSH/SFTP sessions on Linux.
	RunAsUser          *int64
	RunAsGroup         *int64
	SupplementalGroups []int64
	// SFTPCommand overrides the helper argv spawned when dropping credentials
	// for SFTP on Linux; defaults to ["/proc/self/exe", "--sftp-server"].
	SFTPCommand []string
	// Env is the environment sessions inherit. Nil inherits this process's.
	Env []string
	// OnActivity is called on authenticated SSH/SFTP/forward traffic.
	OnActivity func()
	// Banner returns an optional diagnostic warning printed to interactive PTY logins.
	Banner func() string
	// Serve is injectable for tests; nil means sshhost.Serve.
	Serve func(ctx context.Context, cfg sshhost.Config) error
}

// Resolve keeps every default in one place so the flag wiring in main stays a
// straight assignment.
func (o *SSHOptions) Resolve() {
	if o.Listen == "" {
		o.Listen = DefaultSSHListen
	}
	if o.HostKeyPath == "" {
		o.HostKeyPath = SSHDir + "/ssh_host_ed25519_key"
	}
	if o.AuthorizedKeysPath == "" {
		o.AuthorizedKeysPath = SSHDir + "/authorized_keys"
	}
	if o.Env == nil {
		o.Env = os.Environ()
	}
	o.Env = SanitizeEnv(o.Env)
	o.Env = ApplyNonRootHomeEnv(o.Env, o.RunAsUser, o.WorkDir)
}

// startSSH loads the key material and serves in the background.
//
// Host-side overlay-nri has already assembled the persistent root before PID 1
// starts, so every session working directory and path hits the persistent root.
// A failure is logged and otherwise ignored: a broken SSH endpoint must not
// stop the user's own process, which is still reachable through other means.
func startSSH(ctx context.Context, o SSHOptions, logf LogFunc, wg *sync.WaitGroup) {
	o.Resolve()
	serve := o.Serve
	if serve == nil {
		serve = sshhost.Serve
	}

	sftpCmd := o.SFTPCommand
	if len(sftpCmd) == 0 && (o.RunAsUser != nil || o.RunAsGroup != nil || len(o.SupplementalGroups) > 0) {
		sftpCmd = []string{"/proc/self/exe", "--sftp-server"}
	}

	cfg := sshhost.Config{
		Addr:                       o.Listen,
		Shell:                      o.Shell,
		WorkDir:                    o.WorkDir,
		DisableLocalPortForwarding: o.DisableLocalPortForwarding,
		AllowAgentForwarding:       o.AllowAgentForwarding,
		AllowReversePortForwarding: o.AllowReversePortForwarding,
		RunAsUser:                  o.RunAsUser,
		RunAsGroup:                 o.RunAsGroup,
		SupplementalGroups:         o.SupplementalGroups,
		SFTPCommand:                sftpCmd,
		Env:                        o.Env,
		Logf:                       logf,
		AuthorizedKeysPath:         o.AuthorizedKeysPath,
		PrepareWait:                PrepareCommandWait,
		OnActivity:                 o.OnActivity,
		Banner:                     o.Banner,
		AgentSocketBaseDir:         ResolveStateDir(),
	}
	if err := cfg.Load(o.HostKeyPath, o.AuthorizedKeysPath); err != nil {
		logf("Could not load SSH key material; the built-in server stays off", "err", err.Error())
		return
	}

	run := func() {
		if err := serve(ctx, cfg); err != nil {
			logf("SSH server stopped", "err", err.Error())
		}
	}
	if wg != nil {
		wg.Go(run)
		return
	}
	go run()
}
