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
// optionally starts the built-in SSH server, supervises the user command,
// reaps orphans, and syncs dirty pages on shutdown or when invoked with --sync.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/scclabs/devbox/internal/initroot"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr *os.File) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return runWithContext(ctx, args, stderr)
}

func runWithContext(ctx context.Context, args []string, stderr *os.File) int {
	logf := func(msg string, kv ...any) {
		_, _ = fmt.Fprintf(stderr, "devbox-init: %s\n", initroot.FormatMessage(msg, kv...))
	}

	fs := flag.NewFlagSet("devbox-init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		root        string
		installPath string
		gracePeriod time.Duration
		syncOnly    bool
		flushAlias  bool
		noop        bool
		hold        bool
		sshListen   string
		sshHostKey  string
		sshAuthKeys string
		sshShell    string
		docker      bool
		dockerMount string
		checkIdle   time.Duration
		statePath   string
	)
	fs.StringVar(&installPath, "install", "",
		"Copy this binary to the given path and exit; used by the init container that populates the shared volume.")
	fs.StringVar(&root, "root", initroot.DefaultRootDisk,
		"Mount path of the raw root disk volume checked for fail-closed overlay-nri interception.")
	fs.DurationVar(&gracePeriod, "grace-period", initroot.DefaultGracePeriod,
		"How long the managed command gets to exit after SIGTERM before its process group is killed.")
	fs.BoolVar(&syncOnly, "sync", false,
		"Flush dirty filesystem pages with sync(2) and exit; used before an online commit snapshot.")
	fs.BoolVar(&flushAlias, "flush", false,
		"Deprecated alias for --sync.")
	fs.BoolVar(&noop, "noop", false,
		"Exit 0 immediately; used by one-shot image pre-pull and pre-warm Pods after the kubelet pulls the image.")
	fs.BoolVar(&hold, "hold", false,
		"Sleep until SIGTERM/SIGINT; used by pinned ImagePrewarm sentinel Pods to prevent kubelet image GC.")
	fs.StringVar(&sshListen, "ssh-listen", "",
		"Address the built-in SSH server binds, e.g. \":22\"; empty disables it.")
	fs.StringVar(&sshHostKey, "ssh-host-key", "",
		"Path to the OpenSSH private host key; defaults to <ssh-dir>/ssh_host_ed25519_key.")
	fs.StringVar(&sshAuthKeys, "ssh-authorized-keys", "",
		"Path to the authorized_keys file; defaults to <ssh-dir>/authorized_keys.")
	fs.StringVar(&sshShell, "ssh-shell", "",
		"Login shell for SSH sessions; empty means /bin/bash.")
	fs.BoolVar(&docker, "docker", false,
		"Verify host-side docker-nri socket mount and configure Docker CLI login-shell paths.")
	fs.StringVar(&dockerMount, "docker-mount", initroot.DefaultDockerMount,
		"Mount path populated by host-side docker-nri when --docker is set.")
	fs.DurationVar(&checkIdle, "check-idle", 0,
		"Inspect in-container activity within this duration, emit JSON on stdout, and exit 0.")
	fs.StringVar(&statePath, "state-path", initroot.DefaultRuntimeStatePath,
		"Path to the tmpfs activity/diagnostics state file.")
	if err := fs.Parse(args); err != nil {
		return 1
	}

	if checkIdle > 0 {
		res := initroot.CheckIdle(statePath, checkIdle)
		raw, err := json.Marshal(res)
		if err != nil {
			logf("Could not encode idle status", "err", err.Error())
			return 1
		}
		_, _ = fmt.Fprintln(os.Stdout, string(raw))
		return 0
	}

	if noop {
		logf("Noop complete")
		return 0
	}

	if hold {
		logf("Holding sentinel pod until signal")
		<-ctx.Done()
		logf("Released sentinel hold")
		return 0
	}

	if syncOnly || flushAlias {
		if err := initroot.Sync(); err != nil {
			logf("Could not sync filesystem", "err", err.Error())
			return 1
		}
		logf("Synced filesystem")
		return 0
	}

	if installPath != "" {
		if err := initroot.Install(installPath); err != nil {
			logf("Could not install devbox-init", "err", err.Error())
			return 1
		}
		logf("Installed devbox-init", "path", installPath)
		return 0
	}

	argv := fs.Args()
	if len(argv) == 0 {
		argv = initroot.DefaultCommand
	}

	var sshOptions *initroot.SSHOptions
	if sshListen != "" {
		sshOptions = &initroot.SSHOptions{
			Listen:             sshListen,
			HostKeyPath:        sshHostKey,
			AuthorizedKeysPath: sshAuthKeys,
			Shell:              sshShell,
		}
	}

	var dockerOptions *initroot.DockerOptions
	if docker {
		dockerOptions = &initroot.DockerOptions{
			MountDir: dockerMount,
		}
	}

	code, err := initroot.Boot(initroot.BootOptions{
		Root:        root,
		GracePeriod: gracePeriod,
		Command:     initroot.Command{Path: argv[0], Args: argv[1:]},
		SSH:         sshOptions,
		Docker:      dockerOptions,
		StatePath:   statePath,
		Logf:        logf,
	})
	if err != nil {
		logf("Startup failed", "err", err.Error())
		return 1
	}
	return code
}
