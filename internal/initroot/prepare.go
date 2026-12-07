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

const devboxInitBinaryName = "devbox-init"

var (
	runtimeDirPath = "/run/devbox"
	currentEUID    = os.Geteuid
	lchownEntry    = os.Lchown
)

// BootOptions is the configuration for one unprivileged container start.
type BootOptions struct {
	// Context optionally bounds pre-supervision steps such as lifecycle hooks;
	// nil defaults to context.Background().
	Context context.Context
	// Root is the raw root disk mountPath used for the fail-closed check
	// (defaults to DefaultRootDisk).
	Root string
	// GracePeriod bounds the shutdown wait for the managed command.
	GracePeriod time.Duration
	// Command is the user process to supervise.
	Command Command
	// WorkDir is the preferred working directory for hooks, the managed command,
	// and built-in SSH/SFTP sessions.
	WorkDir string
	// RunAsUser, RunAsGroup, and SupplementalGroups optionally switch the
	// credentials of hooks, the managed command, and SSH/SFTP sessions on Linux.
	RunAsUser          *int64
	RunAsGroup         *int64
	SupplementalGroups []int64
	// PostCreateCommand executes once per persistent root disk (guarded by
	// PostCreateMarker) before the managed command starts.
	PostCreateCommand []string
	// PostStartCommand executes on every boot after PostCreateCommand and before
	// the managed command starts.
	PostStartCommand []string
	// PostCreateMarker overrides the persistent marker path written after
	// PostCreateCommand exits 0 (defaults to DefaultPostCreateMarker).
	PostCreateMarker string
	// HookTimeout bounds each lifecycle hook execution (defaults to 5m).
	HookTimeout time.Duration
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

	// VerifyRootFn, Starter, SyncFn, and HookRunner are injectable for tests.
	VerifyRootFn func(root string) error
	Starter      Starter
	SyncFn       func() error
	HookRunner   HookRunner
}

func (o BootOptions) logf(msg string, kv ...any) {
	if o.Logf != nil {
		o.Logf(msg, kv...)
	}
}

// Boot verifies that host-side overlay-nri intercepted the container (failing
// closed if the raw rootdisk mount is still exposed), runs optional lifecycle
// hooks, starts the built-in SSH server if configured, supervises the user
// command, and syncs dirty pages on shutdown.
func Boot(opts BootOptions) (int, error) {
	if opts.Root == "" {
		opts.Root = DefaultRootDisk
	}
	if !filepath.IsAbs(opts.Root) {
		return 1, fmt.Errorf("root disk path %q must be absolute", opts.Root)
	}
	if err := validateCredentialIDs(opts.RunAsUser, opts.RunAsGroup, opts.SupplementalGroups); err != nil {
		return 1, err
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
	opts.Command.Env = SanitizeEnv(opts.Command.Env)
	opts.Command.Env = ApplyNonRootHomeEnv(opts.Command.Env, opts.RunAsUser, opts.WorkDir)
	opts.Command.Env = ApplyCPUThreadEnvDefaults(opts.Command.Env, "")

	if opts.Command.Dir == "" {
		opts.Command.Dir = opts.WorkDir
	}
	if opts.Command.RunAsUser == nil {
		opts.Command.RunAsUser = opts.RunAsUser
	}
	if opts.Command.RunAsGroup == nil {
		opts.Command.RunAsGroup = opts.RunAsGroup
	}
	if len(opts.Command.SupplementalGroups) == 0 && len(opts.SupplementalGroups) > 0 {
		opts.Command.SupplementalGroups = opts.SupplementalGroups
	}

	if err := opts.VerifyRootFn(opts.Root); err != nil {
		return 1, err
	}
	hardenRuntimeDir(opts.logf)
	if opts.Docker != nil {
		if err := SetupDocker(*opts.Docker); err != nil {
			return 1, err
		}
	}

	bootCtx := opts.Context
	if bootCtx == nil {
		bootCtx = context.Background()
	}
	if err := runLifecycleHooks(bootCtx, opts); err != nil {
		return 1, err
	}

	accessCtx, stopAccess := context.WithCancel(bootCtx)
	defer stopAccess()

	monitor := NewMonitor(opts.StatePath)
	monitor.Start(accessCtx)

	if opts.SSH != nil {
		sshOpts := *opts.SSH
		if sshOpts.Env == nil {
			sshOpts.Env = opts.Command.Env
		}
		if sshOpts.WorkDir == "" {
			sshOpts.WorkDir = opts.WorkDir
		}
		if sshOpts.RunAsUser == nil {
			sshOpts.RunAsUser = opts.RunAsUser
		}
		if sshOpts.RunAsGroup == nil {
			sshOpts.RunAsGroup = opts.RunAsGroup
		}
		if len(sshOpts.SupplementalGroups) == 0 && len(opts.SupplementalGroups) > 0 {
			sshOpts.SupplementalGroups = opts.SupplementalGroups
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

// hardenRuntimeDir resets /run/devbox and /run/devbox/devbox-init to 0:0 0755
// when running as UID 0 so kubelet's fsGroup (2775) cannot leave the shared
// emptyDir or installed init binary writable by non-root user processes.
func hardenRuntimeDir(logf LogFunc) {
	if currentEUID() != 0 || runtimeDirPath == "" {
		return
	}
	for _, target := range []string{runtimeDirPath, filepath.Join(runtimeDirPath, devboxInitBinaryName)} {
		info, err := os.Lstat(target)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if err := lchownEntry(target, 0, 0); err != nil && logf != nil {
			logf("Could not chown runtime path", "path", target, "err", err.Error())
		}
		if err := os.Chmod(target, 0o755); err != nil && logf != nil {
			logf("Could not chmod runtime path", "path", target, "err", err.Error())
		}
	}
}
