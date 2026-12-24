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

// Command devbox-init is the unprivileged PID 1 supervisor of a DevBox pod.
// Persistent OverlayFS root assembly is handled on the host by overlay-nri
// before the container starts; devbox-init verifies fail-closed isolation,
// runs optional lifecycle hooks, optionally starts the built-in SSH server,
// supervises the user command, reaps orphans, and syncs dirty pages on
// shutdown or when invoked with --sync.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/scclabs/devbox/internal/initroot"
	"github.com/scclabs/devbox/internal/sshhost"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr *os.File) int {
	// Do not wrap the root context in signal.NotifyContext for PID 1 Boot():
	// supervisor.RunContext installs its own signal.Notify for SIGTERM/SIGINT/
	// SIGQUIT/SIGHUP, and a duplicate NotifyContext races on SIGINT and
	// converts it to SIGTERM ~50% of the time. Utility modes like --hold
	// install their own signal handler inside handleUtilityMode.
	return runWithContext(context.Background(), args, stderr)
}

func runWithContext(ctx context.Context, args []string, stderr *os.File) int {
	return runWithIO(ctx, args, os.Stdout, stderr)
}

type cliOptions struct {
	root                   string
	installPath            string
	gracePeriod            time.Duration
	syncOnly               bool
	flushAlias             bool
	noop                   bool
	hold                   bool
	sftpServer             bool
	sshListen              string
	sshHostKey             string
	sshAuthKeys            string
	sshShell               string
	sshAllowLocalForward   bool
	sshAllowAgentForward   bool
	sshAllowReverseForward bool
	workDir                string
	runAsUser              optionalIDFlag
	runAsGroup             optionalIDFlag
	supplementalGroupsRaw  string
	postCreateCmdRaw       string
	postStartCmdRaw        string
	postCreateMarker       string
	hookTimeout            time.Duration
	docker                 bool
	dockerMount            string
	checkIdle              time.Duration
	checkIdleSet           bool
	diagnostics            bool
	statePath              string
}

type optionalIDFlag struct {
	val *int64
}

func (f *optionalIDFlag) String() string {
	if f == nil || f.val == nil {
		return ""
	}
	return strconv.FormatInt(*f.val, 10)
}

const maxCredentialID = math.MaxUint32 - 1

func (f *optionalIDFlag) Set(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		f.val = nil
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 || v > maxCredentialID {
		return fmt.Errorf("invalid ID %q: must be an integer in [0, %d]", s, uint64(maxCredentialID))
	}
	f.val = &v
	return nil
}

func parseFlags(args []string, stderr *os.File) (cliOptions, []string, error) {
	fs := flag.NewFlagSet("devbox-init", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts cliOptions
	fs.StringVar(&opts.installPath, "install", "",
		"Copy this binary to the given path and exit; used by the init container.")
	fs.StringVar(&opts.root, "root", initroot.DefaultRootDisk,
		"Mount path of the raw root disk volume checked for fail-closed overlay-nri interception.")
	fs.DurationVar(&opts.gracePeriod, "grace-period", initroot.DefaultGracePeriod,
		"How long the managed command gets to exit after SIGTERM before its process group is killed.")
	fs.BoolVar(&opts.syncOnly, "sync", false,
		"Flush dirty filesystem pages with syncfs(2) and exit; used before an online commit snapshot.")
	fs.BoolVar(&opts.flushAlias, "flush", false,
		"Deprecated alias for --sync.")
	fs.BoolVar(&opts.noop, "noop", false,
		"Exit 0 immediately; used by one-shot image pre-pull and pre-warm Pods.")
	fs.BoolVar(&opts.hold, "hold", false,
		"Sleep until SIGTERM/SIGINT; used by pinned ImagePrewarm sentinel Pods.")
	fs.BoolVar(&opts.sftpServer, "sftp-server", false,
		"Serve SFTP over stdio in --workdir and exit; internal helper for non-root SFTP.")
	fs.StringVar(&opts.sshListen, "ssh-listen", "",
		"Address the built-in SSH server binds, e.g. \":22\"; empty disables it.")
	fs.StringVar(&opts.sshHostKey, "ssh-host-key", "",
		"Path to the OpenSSH private host key; defaults to <ssh-dir>/ssh_host_ed25519_key.")
	fs.StringVar(&opts.sshAuthKeys, "ssh-authorized-keys", "",
		"Path to the authorized_keys file; defaults to <ssh-dir>/authorized_keys.")
	fs.StringVar(&opts.sshShell, "ssh-shell", "",
		"Login shell for SSH sessions; empty means /bin/bash.")
	fs.BoolVar(&opts.sshAllowLocalForward, "ssh-allow-local-port-forwarding", true,
		"Enable loopback-only SSH local port forwarding (direct-tcpip) on the built-in SSH server.")
	fs.BoolVar(&opts.sshAllowAgentForward, "ssh-allow-agent-forwarding", false,
		"Enable SSH agent forwarding (auth-agent-req@openssh.com) on the built-in SSH server.")
	fs.BoolVar(&opts.sshAllowReverseForward, "ssh-allow-reverse-port-forwarding", false,
		"Enable loopback-only SSH reverse port forwarding (tcpip-forward) on the built-in SSH server.")
	fs.StringVar(&opts.workDir, "workdir", "",
		"Preferred working directory for lifecycle hooks, the managed command, and SSH/SFTP sessions.")
	fs.Var(&opts.runAsUser, "run-as-user",
		"Optional non-negative UID for managed processes, hooks, and SSH/SFTP sessions on Linux.")
	fs.Var(&opts.runAsGroup, "run-as-group",
		"Optional non-negative GID for managed processes, hooks, and SSH/SFTP sessions on Linux.")
	fs.StringVar(&opts.supplementalGroupsRaw, "supplemental-groups", "",
		"Optional comma-separated supplemental GIDs for managed processes, hooks, and SSH sessions.")
	fs.StringVar(&opts.postCreateCmdRaw, "post-create-cmd", "",
		"Optional JSON string array executed once per persistent root disk before the managed command.")
	fs.StringVar(&opts.postStartCmdRaw, "post-start-cmd", "",
		"Optional JSON string array executed on every boot after post-create and before the managed command.")
	fs.StringVar(&opts.postCreateMarker, "post-create-marker", initroot.DefaultPostCreateMarker,
		"Marker file created atomically after --post-create-cmd succeeds.")
	fs.DurationVar(&opts.hookTimeout, "hook-timeout", initroot.DefaultHookTimeout,
		"Maximum execution duration for each lifecycle hook (--post-create-cmd / --post-start-cmd).")
	fs.BoolVar(&opts.docker, "docker", false,
		"Verify host-side docker-nri socket mount and configure Docker CLI login-shell paths.")
	fs.StringVar(&opts.dockerMount, "docker-mount", initroot.DefaultDockerMount,
		"Mount path populated by host-side docker-nri when --docker is set.")
	fs.DurationVar(&opts.checkIdle, "check-idle", 0,
		"Inspect in-container activity within this duration, emit JSON on stdout, and exit 0.")
	fs.BoolVar(&opts.diagnostics, "diagnostics", false,
		"Read tmpfs diagnostics state plus live accelerator activity, emit JSON on stdout, and exit 0.")
	fs.StringVar(&opts.statePath, "state-path", initroot.DefaultStatePath(),
		"Path to the tmpfs activity/diagnostics state file.")

	if err := fs.Parse(args); err != nil {
		return opts, nil, err
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "check-idle" {
			opts.checkIdleSet = true
		}
	})
	if opts.checkIdleSet && opts.checkIdle <= 0 {
		err := fmt.Errorf("invalid --check-idle %s: must be positive", opts.checkIdle)
		_, _ = fmt.Fprintln(stderr, err)
		return opts, nil, err
	}
	return opts, fs.Args(), nil
}

func runWithIO(ctx context.Context, args []string, stdout, stderr *os.File) int {
	logf := func(msg string, kv ...any) {
		_, _ = fmt.Fprintf(stderr, "devbox-init: %s\n", initroot.FormatMessage(msg, kv...))
	}

	opts, argv, err := parseFlags(args, stderr)
	if err != nil {
		return 1
	}

	if code, handled := handleUtilityMode(ctx, opts, stdout, logf); handled {
		return code
	}

	// Bound PID 1 Go runtime overhead on high-core-count GPU nodes so per-P
	// mcache/GC arenas stay minimal across thousands of running DevBox Pods.
	if runtime.GOMAXPROCS(0) > 2 {
		runtime.GOMAXPROCS(2)
	}
	debug.SetMemoryLimit(24 << 20)

	bootOpts, err := buildBootOptions(ctx, opts, argv, logf)
	if err != nil {
		logf("Invalid startup configuration", "err", err.Error())
		return 1
	}

	code, err := initroot.Boot(bootOpts)
	if err != nil {
		logf("Startup failed", "err", err.Error())
		return 1
	}
	return code
}

func handleUtilityMode(
	ctx context.Context,
	opts cliOptions,
	stdout *os.File,
	logf initroot.LogFunc,
) (int, bool) {
	if opts.diagnostics {
		return writeJSONLine(stdout, initroot.ReadDiagnostics(opts.statePath), "diagnostics", logf), true
	}
	if opts.checkIdle > 0 {
		return writeJSONLine(stdout, initroot.CheckIdle(opts.statePath, opts.checkIdle), "idle status", logf), true
	}
	if opts.sftpServer {
		if err := sshhost.ServeSFTPStdio(os.Stdin, stdout, opts.workDir); err != nil {
			logf("SFTP server failed", "err", err.Error())
			return 1, true
		}
		return 0, true
	}
	if opts.noop {
		logf("Noop complete")
		return 0, true
	}
	if opts.hold {
		holdCtx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		logf("Holding sentinel pod until signal")
		<-holdCtx.Done()
		logf("Released sentinel hold")
		return 0, true
	}
	if opts.syncOnly || opts.flushAlias {
		if err := initroot.Sync(); err != nil {
			logf("Could not sync filesystem", "err", err.Error())
			return 1, true
		}
		logf("Synced filesystem")
		return 0, true
	}
	if opts.installPath != "" {
		if err := initroot.Install(opts.installPath); err != nil {
			logf("Could not install devbox-init", "err", err.Error())
			return 1, true
		}
		logf("Installed devbox-init", "path", opts.installPath)
		return 0, true
	}
	return 0, false
}

func writeJSONLine(stdout *os.File, value any, label string, logf initroot.LogFunc) int {
	raw, err := json.Marshal(value)
	if err != nil {
		logf("Could not encode "+label, "err", err.Error())
		return 1
	}
	_, _ = fmt.Fprintln(stdout, string(raw))
	return 0
}

func buildBootOptions(
	ctx context.Context,
	opts cliOptions,
	argv []string,
	logf initroot.LogFunc,
) (initroot.BootOptions, error) {
	suppGroups, err := parseSupplementalGroups(opts.supplementalGroupsRaw)
	if err != nil {
		return initroot.BootOptions{}, err
	}
	postCreateCmd, err := parseJSONStringArray(opts.postCreateCmdRaw, "--post-create-cmd")
	if err != nil {
		return initroot.BootOptions{}, err
	}
	postStartCmd, err := parseJSONStringArray(opts.postStartCmdRaw, "--post-start-cmd")
	if err != nil {
		return initroot.BootOptions{}, err
	}
	if len(argv) == 0 {
		argv = initroot.DefaultCommand
	}

	var sshOptions *initroot.SSHOptions
	if opts.sshListen != "" {
		sshOptions = &initroot.SSHOptions{
			Listen:                     opts.sshListen,
			HostKeyPath:                opts.sshHostKey,
			AuthorizedKeysPath:         opts.sshAuthKeys,
			Shell:                      opts.sshShell,
			WorkDir:                    opts.workDir,
			DisableLocalPortForwarding: !opts.sshAllowLocalForward,
			AllowAgentForwarding:       opts.sshAllowAgentForward,
			AllowReversePortForwarding: opts.sshAllowReverseForward,
			RunAsUser:                  opts.runAsUser.val,
			RunAsGroup:                 opts.runAsGroup.val,
			SupplementalGroups:         suppGroups,
		}
	}

	var dockerOptions *initroot.DockerOptions
	if opts.docker {
		var expectedUID *uint32
		if opts.runAsUser.val != nil && *opts.runAsUser.val >= 0 {
			u := uint32(*opts.runAsUser.val)
			expectedUID = &u
		}
		dockerOptions = &initroot.DockerOptions{
			MountDir:          opts.dockerMount,
			ExpectedSocketUID: expectedUID,
		}
	}

	return initroot.BootOptions{
		Context:            ctx,
		Root:               opts.root,
		GracePeriod:        opts.gracePeriod,
		Command:            initroot.Command{Path: argv[0], Args: argv[1:]},
		WorkDir:            opts.workDir,
		RunAsUser:          opts.runAsUser.val,
		RunAsGroup:         opts.runAsGroup.val,
		SupplementalGroups: suppGroups,
		PostCreateCommand:  postCreateCmd,
		PostStartCommand:   postStartCmd,
		PostCreateMarker:   opts.postCreateMarker,
		HookTimeout:        opts.hookTimeout,
		SSH:                sshOptions,
		Docker:             dockerOptions,
		StatePath:          opts.statePath,
		Logf:               logf,
	}, nil
}

func parseJSONStringArray(raw, flagName string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("parse %s: %w", flagName, err)
	}
	if len(out) == 0 || out[0] == "" {
		return nil, fmt.Errorf("%s must be a non-empty JSON string array", flagName)
	}
	return out, nil
}

func parseSupplementalGroups(raw string) ([]int64, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	groups := make([]int64, 0, strings.Count(raw, ",")+1)
	for part := range strings.SplitSeq(raw, ",") {
		tok := strings.TrimSpace(part)
		v, err := strconv.ParseInt(tok, 10, 64)
		if err != nil || v < 0 || v > maxCredentialID {
			return nil, fmt.Errorf("invalid supplemental group %q: must be an integer in [0, %d]",
				tok, uint64(maxCredentialID))
		}
		if !slices.Contains(groups, v) {
			groups = append(groups, v)
		}
	}
	return groups, nil
}
