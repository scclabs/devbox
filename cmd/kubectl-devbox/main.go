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

// Command kubectl-devbox is a developer CLI and kubectl plugin for managing
// DevBox resources (devbox.scclabs.dev/v1alpha1).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	outputTable = "table"
	outputJSON  = "json"
	outputYAML  = "yaml"

	flagNamespace   = "namespace"
	flagKubeconfig  = "kubeconfig"
	flagContext     = "context"
	flagOutput      = "output"
	flagWait        = "wait"
	flagTimeout     = "timeout"
	flagConsistency = "consistency"

	subcmdStatus      = "status"
	subcmdRestart     = "restart"
	subcmdRebase      = "rebase"
	subcmdSnapshot    = "snapshot"
	subcmdRestore     = "restore"
	subcmdCommit      = "commit"
	subcmdPrewarm     = "prewarm"
	subcmdPortForward = "port-forward"
	subcmdSSHProxy    = "ssh-proxy"
	subcmdLogs        = "logs"

	defaultNamespace      = "default"
	defaultSSHUser        = "root"
	loopbackAddr          = "127.0.0.1"
	defaultPoll           = 2 * time.Second
	defaultPFReadyTimeout = 15 * time.Second

	kubectlBin = "kubectl"
	sshBin     = "ssh"
	dash       = "-"
)

// version is optionally overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

type globalOptions struct {
	namespace  string
	kubeconfig string
	context    string
	output     string
}

type backgroundProcess interface {
	Wait() error
	Stop() error
}

type commandRunner interface {
	RunInteractive(
		ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer,
	) error
	StartBackground(
		ctx context.Context, name string, args []string, stdout, stderr io.Writer,
	) (backgroundProcess, error)
}

type app struct {
	stdin          io.Reader
	stdout         io.Writer
	stderr         io.Writer
	clientFactory  func(opts globalOptions) (ctrlclient.Client, string, error)
	execRunner     commandRunner
	waitTCP        func(ctx context.Context, addr string, exited <-chan struct{}, getErr func() error) error
	dialTCP        func(ctx context.Context, addr string) (net.Conn, error)
	userHomeDir    func() (string, error)
	now            func() time.Time
	pollInterval   time.Duration
	pfReadyTimeout time.Duration
}

func newDefaultApp() *app {
	return &app{
		stdin:         os.Stdin,
		stdout:        os.Stdout,
		stderr:        os.Stderr,
		clientFactory: loadKubeClient,
		execRunner:    osCommandRunner{},
		waitTCP:       waitForTCPReady,
		dialTCP: func(ctx context.Context, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: 10 * time.Second}
			return d.DialContext(ctx, "tcp", addr)
		},
		userHomeDir:    os.UserHomeDir,
		now:            time.Now,
		pollInterval:   defaultPoll,
		pfReadyTimeout: defaultPFReadyTimeout,
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	code := newDefaultApp().run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}

func (a *app) run(ctx context.Context, args []string) int {
	opts, rest, showHelp, showVersion, err := parseGlobalPrefix(args)
	if err != nil {
		_, _ = fmt.Fprintf(a.stderr, "error: %v\n", err)
		return 2
	}
	if showVersion {
		_, _ = fmt.Fprintf(a.stdout, "kubectl-devbox %s\n", version)
		return 0
	}
	if showHelp || len(rest) == 0 {
		a.printRootUsage()
		return 0
	}

	subcmd := rest[0]
	subArgs := rest[1:]
	if subcmd == "help" {
		if len(subArgs) == 0 {
			a.printRootUsage()
			return 0
		}
		subcmd = subArgs[0]
		subArgs = []string{"--help"}
	}
	if subcmd == "version" {
		_, _ = fmt.Fprintf(a.stdout, "kubectl-devbox %s\n", version)
		return 0
	}

	if err := a.dispatch(ctx, subcmd, opts, subArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(a.stderr, "error: %v\n", err)
		if _, ok := errors.AsType[*usageError](err); ok {
			return 2
		}
		return 1
	}
	return 0
}

type usageError struct {
	err error
}

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

func errUsage(format string, kv ...any) error {
	return &usageError{err: fmt.Errorf(format, kv...)}
}

func (a *app) dispatch(ctx context.Context, subcmd string, opts globalOptions, subArgs []string) error {
	switch subcmd {
	case "list", "ls":
		return a.cmdList(ctx, opts, subArgs)
	case subcmdStatus:
		return a.cmdStatus(ctx, opts, subArgs)
	case "start":
		return a.cmdPower(ctx, opts, subArgs, true)
	case "stop":
		return a.cmdPower(ctx, opts, subArgs, false)
	case subcmdRestart:
		return a.cmdRestart(ctx, opts, subArgs)
	case subcmdRebase:
		return a.cmdRebase(ctx, opts, subArgs)
	case "reset-rootdisk":
		return a.cmdResetRootDisk(ctx, opts, subArgs)
	case subcmdSnapshot:
		return a.cmdSnapshot(ctx, opts, subArgs)
	case subcmdRestore:
		return a.cmdRestore(ctx, opts, subArgs)
	case "clone":
		return a.cmdClone(ctx, opts, subArgs)
	case subcmdCommit:
		return a.cmdCommit(ctx, opts, subArgs)
	case subcmdPrewarm:
		return a.cmdPrewarm(ctx, opts, subArgs)
	case sshBin:
		return a.cmdSSH(ctx, opts, subArgs)
	case subcmdSSHProxy:
		return a.cmdSSHProxy(ctx, opts, subArgs)
	case subcmdPortForward, "pf":
		return a.cmdPortForward(ctx, opts, subArgs)
	case subcmdLogs:
		return a.cmdLogs(ctx, opts, subArgs)
	default:
		return errUsage("unknown command %q (run 'kubectl devbox --help' for usage)", subcmd)
	}
}

func (a *app) printRootUsage() {
	_, _ = fmt.Fprint(a.stdout, `kubectl-devbox - manage DevBox interactive development environments

Usage:
  kubectl devbox [global-flags] <command> [command-flags] [args...]

Commands:
  list, ls          List DevBoxes in a namespace or across all namespaces
  status            Show detailed status of a DevBox
  start             Set desiredState=Running for a DevBox
  stop              Set desiredState=Stopped for a DevBox
  restart           Create a Restart DevBoxOperation
  rebase            Create a Rebase DevBoxOperation
  reset-rootdisk    Create a ResetRootDisk DevBoxOperation (wipes root disk)
  snapshot          Create a Snapshot DevBoxOperation
  restore           Create a RestoreRootDisk DevBoxOperation from a snapshot
  clone             Create a new DevBox cloned from a source DevBox snapshot
  commit            Create a DevBoxCommit to push root disk changes as an image
  prewarm           Create a cluster-scoped ImagePrewarm rollout across matching nodes
  ssh               Connect to a DevBox via SSH or manage ~/.ssh/config
  ssh-proxy         Stdio SSH ProxyCommand tunnel via ephemeral port-forward
  port-forward, pf  Forward local ports to a DevBox Service or Pod
  logs              Stream logs from a DevBox Pod
  version           Print CLI version
  help              Show help for a command

Global Flags:
  -n, --namespace string    Kubernetes namespace (defaults to current kubeconfig context)
      --kubeconfig string   Path to kubeconfig file
      --context string      Kubeconfig context name
  -o, --output string       Output format: table, json, yaml (default "table")
  -h, --help                Show help
      --version             Show CLI version

Run 'kubectl devbox <command> --help' for command-specific flags.
`)
}

// parseGlobalPrefix extracts global flags placed before the subcommand name.
func parseGlobalPrefix(args []string) (globalOptions, []string, bool, bool, error) {
	opts := globalOptions{output: outputTable}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return opts, args[i:], false, false, nil
		}
		if arg == "--" {
			return opts, args[i+1:], false, false, nil
		}
		name, inlineVal, hasInline := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		switch name {
		case "h", "help":
			return opts, nil, true, false, nil
		case "version":
			return opts, nil, false, true, nil
		case "n", flagNamespace, flagKubeconfig, flagContext, "o", flagOutput:
			val := inlineVal
			if !hasInline {
				if i+1 >= len(args) {
					return opts, nil, false, false, fmt.Errorf("flag %s requires a value", arg)
				}
				i++
				val = args[i]
			}
			applyGlobalFlag(&opts, name, val)
		default:
			return opts, nil, false, false, fmt.Errorf("unknown flag %q", arg)
		}
	}
	return opts, nil, true, false, nil
}

func applyGlobalFlag(opts *globalOptions, name, val string) {
	switch name {
	case "n", flagNamespace:
		opts.namespace = val
	case flagKubeconfig:
		opts.kubeconfig = val
	case flagContext:
		opts.context = val
	case "o", flagOutput:
		opts.output = val
	}
}

func (a *app) newFlagSet(name, usage string, opts *globalOptions) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(a.stdout, "Usage:\n  kubectl devbox %s\n\nFlags:\n", usage)
		fs.SetOutput(a.stdout)
		fs.PrintDefaults()
		fs.SetOutput(a.stderr)
	}
	fs.StringVar(&opts.namespace, "n", opts.namespace, "Kubernetes namespace")
	fs.StringVar(&opts.namespace, flagNamespace, opts.namespace, "Kubernetes namespace")
	fs.StringVar(&opts.kubeconfig, flagKubeconfig, opts.kubeconfig, "Path to kubeconfig file")
	fs.StringVar(&opts.context, flagContext, opts.context, "Kubeconfig context name")
	fs.StringVar(&opts.output, "o", opts.output, "Output format: table, json, yaml")
	fs.StringVar(&opts.output, flagOutput, opts.output, "Output format: table, json, yaml")
	return fs
}

// parseSubcommandFlags parses flags regardless of whether they appear before
// or after positional arguments. Everything after "--" is returned separately.
func parseSubcommandFlags(fs *flag.FlagSet, args []string) ([]string, []string, error) {
	flagArgs, posArgs, dashArgs := normalizeFlagArgs(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, nil, flag.ErrHelp
		}
		return nil, nil, &usageError{err: err}
	}
	posArgs = append(posArgs, fs.Args()...)
	return posArgs, dashArgs, nil
}

func normalizeFlagArgs(fs *flag.FlagSet, args []string) ([]string, []string, []string) {
	flagArgs := make([]string, 0, len(args))
	posArgs := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return flagArgs, posArgs, args[i+1:]
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			posArgs = append(posArgs, arg)
			continue
		}
		flagArgs = append(flagArgs, arg)
		if strings.Contains(arg, "=") {
			continue
		}
		name := strings.TrimLeft(arg, "-")
		f := fs.Lookup(name)
		if f == nil || isBoolFlag(f) {
			continue
		}
		if i+1 < len(args) && args[i+1] != "--" {
			i++
			flagArgs = append(flagArgs, args[i])
		}
	}
	return flagArgs, posArgs, nil
}

func isBoolFlag(f *flag.Flag) bool {
	type boolFlagger interface {
		IsBoolFlag() bool
	}
	bf, ok := f.Value.(boolFlagger)
	return ok && bf.IsBoolFlag()
}

func validateOutputFormat(format string) error {
	switch format {
	case "", outputTable, outputJSON, outputYAML:
		return nil
	default:
		return errUsage("invalid --output %q: must be table, json, or yaml", format)
	}
}

func validateWaitTimeout(wait bool, timeout time.Duration) error {
	if wait && timeout <= 0 {
		return errUsage("--timeout must be > 0")
	}
	return nil
}

// stringSliceFlag implements flag.Value for repeatable comma-separated string flags.
type stringSliceFlag struct {
	values []string
}

func (s *stringSliceFlag) String() string {
	return strings.Join(s.values, ",")
}

func (s *stringSliceFlag) Set(raw string) error {
	for part := range strings.SplitSeq(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			s.values = append(s.values, trimmed)
		}
	}
	return nil
}

func (a *app) getNow() time.Time {
	if a != nil && a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *app) getPollInterval() time.Duration {
	if a.pollInterval > 0 {
		return a.pollInterval
	}
	return defaultPoll
}

func (a *app) getPFReadyTimeout() time.Duration {
	if a.pfReadyTimeout > 0 {
		return a.pfReadyTimeout
	}
	return defaultPFReadyTimeout
}
