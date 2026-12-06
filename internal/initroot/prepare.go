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
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// DefaultRootDisk is the container mountPath the operator attaches the root
// disk PVC to. Host-side overlay-nri intercepts and removes this mount before
// the container starts; if it is still mounted when devbox-init boots, Boot
// fails closed so the workload never writes silently to an ephemeral rootfs.
const DefaultRootDisk = "/mnt/.devbox-rootdisk"

// DefaultCommand keeps the container alive when the image has no long running
// entrypoint of its own.
var DefaultCommand = []string{"sleep", "infinity"}

// BootOptions is the configuration for one unprivileged container start.
type BootOptions struct {
	// Root is the raw root disk mountPath used for the fail-closed check
	// (defaults to DefaultRootDisk).
	Root string
	// GracePeriod bounds the shutdown wait for the managed command.
	GracePeriod time.Duration
	// Command is the user process to supervise.
	Command Command
	// SSH serves interactive sessions once the container is up. Nil leaves
	// the container without a built-in server.
	SSH *SSHOptions
	// Docker verifies fail-closed that host-side docker-nri mounted the
	// per-Pod socket and sets up login-shell conveniences when non-nil.
	Docker *DockerOptions
	// StatePath overrides where the in-container activity/diagnostics snapshot
	// is persisted (defaults to DefaultRuntimeStatePath under /run/devbox).
	StatePath string
	// Logf receives lifecycle messages; nil discards them.
	Logf LogFunc

	// VerifyRootFn, Starter, and SyncFn are injectable for tests.
	VerifyRootFn func(root string) error
	Starter      Starter
	SyncFn       func() error
}

func (o BootOptions) logf(msg string, kv ...any) {
	if o.Logf != nil {
		o.Logf(msg, kv...)
	}
}

// Boot verifies that host-side overlay-nri intercepted the container (failing
// closed if the raw rootdisk mount is still exposed), starts the built-in SSH
// server if configured, supervises the user command, and syncs dirty pages on
// shutdown.
func Boot(opts BootOptions) (int, error) {
	if opts.Root == "" {
		opts.Root = DefaultRootDisk
	}
	if !filepath.IsAbs(opts.Root) {
		return 1, fmt.Errorf("root disk path %q must be absolute", opts.Root)
	}
	if opts.VerifyRootFn == nil {
		opts.VerifyRootFn = VerifyOverlayRoot
	}
	if opts.Starter == nil {
		opts.Starter = DefaultStarter
	}
	if opts.SyncFn == nil {
		opts.SyncFn = Sync
	}
	if opts.Command.Env == nil {
		opts.Command.Env = os.Environ()
	}
	opts.Command.Env = ApplyCPUThreadEnvDefaults(opts.Command.Env, "")

	if err := opts.VerifyRootFn(opts.Root); err != nil {
		return 1, err
	}
	if opts.Docker != nil {
		if err := SetupDocker(*opts.Docker); err != nil {
			return 1, err
		}
	}

	accessCtx, stopAccess := context.WithCancel(context.Background())
	defer stopAccess()

	monitor := NewMonitor(opts.StatePath)
	monitor.Start(accessCtx)

	if opts.SSH != nil {
		sshOpts := *opts.SSH
		if sshOpts.Env == nil {
			sshOpts.Env = opts.Command.Env
		}
		if sshOpts.OnActivity == nil {
			sshOpts.OnActivity = monitor.RecordSSHActivity
		}
		if sshOpts.Banner == nil {
			sshOpts.Banner = monitor.Banner
		}
		startSSH(accessCtx, sshOpts, opts.logf)
	}

	return Run(opts.Command, opts.Starter, ShutdownConfig{
		GracePeriod: opts.GracePeriod,
		EarlySync: func() error {
			// Stop accepting new SSH connections as soon as shutdown starts.
			stopAccess()
			return opts.SyncFn()
		},
		Flush: opts.SyncFn,
		Logf:  opts.Logf,
	})
}
