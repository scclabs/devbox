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

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const defaultLocalSSHPort = 2222

func (a *app) cmdSSH(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(
		sshBin,
		"ssh <name> [--port-forward] [--write-ssh-config] [--ssh-config-path <path>] [-- <extra-ssh-args>]",
		&opts,
	)
	var (
		portForward    bool
		writeSSHConfig bool
		sshConfigPath  string
		localPort      int
		sshUser        string
	)
	fs.BoolVar(&portForward, subcmdPortForward, false,
		"Connect through kubectl port-forward instead of gateway endpoint")
	fs.BoolVar(&writeSSHConfig, "write-ssh-config", false,
		"Idempotently write Host devbox-<name> into SSH config")
	fs.StringVar(&sshConfigPath, "ssh-config-path", "",
		"SSH config path for --write-ssh-config (default ~/.ssh/config)")
	fs.IntVar(&localPort, "local-port", 0,
		"Local loopback port for --port-forward (0 picks an ephemeral port)")
	fs.StringVar(&sshUser, sshFieldUser, "", "Override SSH login username")
	fs.StringVar(&sshUser, "u", "", "Override SSH login username")

	posArgs, extraSSHArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	if len(posArgs) != 1 {
		return errUsage("ssh requires exactly one DevBox name")
	}
	if localPort < 0 || localPort > 65535 {
		return errUsage("--local-port must be between 0 and 65535")
	}

	cl, ns, err := a.clientFactory(opts)
	if err != nil {
		return err
	}
	box, err := getDevBox(ctx, cl, ns, posArgs[0])
	if err != nil {
		return err
	}

	gatewayURI := strings.TrimSpace(sshEndpointOf(box))
	useGateway := !portForward && gatewayURI != ""

	if writeSSHConfig {
		return a.handleWriteSSHConfig(ns, box, gatewayURI, useGateway, localPort, sshUser, sshConfigPath)
	}

	if box.Status.Phase == devpilotv1alpha1.PhaseStopped {
		return fmt.Errorf(
			"devbox %s/%s is Stopped; run 'kubectl devbox start -n %s %s --wait' first",
			ns, box.Name, ns, box.Name,
		)
	}

	if useGateway {
		return a.connectSSHGateway(ctx, gatewayURI, sshUser, extraSSHArgs)
	}
	return a.connectSSHPortForward(ctx, opts, ns, box, localPort, sshUser, extraSSHArgs)
}

func (a *app) handleWriteSSHConfig(
	ns string,
	box *devpilotv1alpha1.DevBox,
	gatewayURI string,
	useGateway bool,
	localPort int,
	userOverride string,
	cfgPath string,
) error {
	var target sshTarget
	var err error
	if useGateway {
		target, err = parseSSHEndpoint(gatewayURI)
		if err != nil {
			return err
		}
	} else {
		p := localPort
		if p == 0 {
			p = defaultLocalSSHPort
		}
		target = sshTarget{
			User: defaultSSHUser,
			Host: loopbackAddr,
			Port: strconv.Itoa(p),
		}
	}
	if userOverride != "" {
		if err := validateSSHToken(sshFieldUser, userOverride); err != nil {
			return err
		}
		target.User = userOverride
	}

	resolvedPath, err := a.resolveSSHConfigPath(cfgPath)
	if err != nil {
		return err
	}
	if err := writeSSHConfigFile(resolvedPath, ns, box.Name, target); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(
		a.stdout,
		"Updated %s with Host devbox-%s (%s@%s:%s)\n",
		resolvedPath, box.Name, target.User, target.Host, target.Port,
	)
	if !useGateway {
		_, _ = fmt.Fprintf(
			a.stderr,
			"Hint: run 'kubectl devbox port-forward -n %s %s %s:22' before connecting to devbox-%s\n",
			ns, box.Name, target.Port, box.Name,
		)
	}
	return nil
}

func (a *app) resolveSSHConfigPath(cfgPath string) (string, error) {
	if cfgPath == "" {
		home, err := a.userHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory for ~/.ssh/config: %w", err)
		}
		return filepath.Join(home, ".ssh", "config"), nil
	}
	if rel, ok := strings.CutPrefix(cfgPath, "~/"); ok {
		home, err := a.userHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		return filepath.Join(home, rel), nil
	}
	return cfgPath, nil
}

func (a *app) connectSSHGateway(
	ctx context.Context, gatewayURI, userOverride string, extraSSHArgs []string,
) error {
	target, err := parseSSHEndpoint(gatewayURI)
	if err != nil {
		return err
	}
	if userOverride != "" {
		if err := validateSSHToken(sshFieldUser, userOverride); err != nil {
			return err
		}
		target.User = userOverride
	}
	sshOpts, remoteCmd := splitSSHExtraArgs(extraSSHArgs)
	sshArgs := make([]string, 0, 4+len(sshOpts)+len(remoteCmd))
	sshArgs = append(sshArgs, "-p", target.Port)
	sshArgs = append(sshArgs, sshOpts...)
	sshArgs = append(sshArgs, "--", target.User+"@"+target.Host)
	sshArgs = append(sshArgs, remoteCmd...)
	return a.execRunner.RunInteractive(ctx, sshBin, sshArgs, a.stdin, a.stdout, a.stderr)
}

func (a *app) connectSSHPortForward(
	ctx context.Context,
	opts globalOptions,
	ns string,
	box *devpilotv1alpha1.DevBox,
	localPort int,
	userOverride string,
	extraSSHArgs []string,
) error {
	user := defaultSSHUser
	if userOverride != "" {
		if err := validateSSHToken(sshFieldUser, userOverride); err != nil {
			return err
		}
		user = userOverride
	}
	if err := validateDNS1123Label(flagNamespace, ns); err != nil {
		return err
	}
	if err := validateDNS1123Subdomain(sshFieldDevBoxName, box.Name); err != nil {
		return err
	}
	svcName := box.Status.ServiceName
	if svcName == "" {
		svcName = box.Name
	}
	if err := validateDNS1123Subdomain("service name", svcName); err != nil {
		return err
	}

	lp := localPort
	if lp == 0 {
		var err error
		lp, err = a.pickPort()
		if err != nil {
			return err
		}
	}

	pfArgs := buildKubectlBaseArgs(opts, ns)
	pfArgs = append(
		pfArgs,
		subcmdPortForward, "--address="+loopbackAddr,
		"--", "svc/"+svcName, fmt.Sprintf("%d:22", lp),
	)
	var pfStderr lockedBuffer
	_, _ = fmt.Fprintf(a.stderr, "Forwarding %s:%d -> svc/%s:22 in namespace %s...\n", loopbackAddr, lp, svcName, ns)
	bg, err := a.execRunner.StartBackground(ctx, kubectlBin, pfArgs, &pfStderr)
	if err != nil {
		return fmt.Errorf(
			"start kubectl port-forward (%v); run manually: kubectl -n %s port-forward svc/%s 2222:22",
			err, ns, svcName,
		)
	}

	var (
		bgMu     sync.Mutex
		bgErr    error
		bgExited = make(chan struct{})
	)
	go func() {
		waitErr := bg.Wait()
		bgMu.Lock()
		bgErr = waitErr
		bgMu.Unlock()
		close(bgExited)
	}()
	defer func() {
		_ = bg.Stop()
		<-bgExited
	}()

	getBGErr := func() error {
		bgMu.Lock()
		defer bgMu.Unlock()
		return bgErr
	}

	addr := fmt.Sprintf("%s:%d", loopbackAddr, lp)
	if err := a.waitTCP(ctx, addr, bgExited, getBGErr); err != nil {
		if detail := strings.TrimSpace(pfStderr.String()); detail != "" {
			return fmt.Errorf("%w: %s", err, detail)
		}
		return err
	}

	sshOpts, remoteCmd := splitSSHExtraArgs(extraSSHArgs)
	sshArgs := make([]string, 0, 6+len(sshOpts)+len(remoteCmd))
	sshArgs = append(sshArgs,
		"-p", strconv.Itoa(lp),
		"-o", "HostKeyAlias=devbox-"+ns+"-"+box.Name,
	)
	sshArgs = append(sshArgs, sshOpts...)
	sshArgs = append(sshArgs, "--", user+"@"+loopbackAddr)
	sshArgs = append(sshArgs, remoteCmd...)
	return a.execRunner.RunInteractive(ctx, sshBin, sshArgs, a.stdin, a.stdout, a.stderr)
}

func (a *app) cmdPortForward(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(
		subcmdPortForward,
		"port-forward <name> [ports...] [--address 127.0.0.1] [--pod]",
		&opts,
	)
	var (
		address string
		usePod  bool
	)
	fs.StringVar(&address, "address", loopbackAddr, "Local address(es) to listen on")
	fs.BoolVar(&usePod, "pod", false, "Forward directly to the DevBox Pod instead of its Service")

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) < 1 {
		return errUsage("port-forward requires a DevBox name")
	}

	cl, ns, err := a.clientFactory(opts)
	if err != nil {
		return err
	}
	box, err := getDevBox(ctx, cl, ns, posArgs[0])
	if err != nil {
		return err
	}

	target, err := resolvePortForwardTarget(ns, box, usePod)
	if err != nil {
		return err
	}
	ports := posArgs[1:]
	if len(ports) == 0 {
		ports = defaultForwardPorts(box)
	}
	for _, p := range ports {
		if err := validatePortForwardSpec(p); err != nil {
			return err
		}
	}

	kubectlArgs := buildKubectlBaseArgs(opts, ns)
	kubectlArgs = append(kubectlArgs, subcmdPortForward, "--address="+address, "--", target)
	kubectlArgs = append(kubectlArgs, ports...)
	return a.execRunner.RunInteractive(ctx, kubectlBin, kubectlArgs, a.stdin, a.stdout, a.stderr)
}

func validatePortForwardSpec(spec string) error {
	localStr, remoteStr, hasColon := strings.Cut(spec, ":")
	if !hasColon {
		remoteStr = localStr
		localStr = ""
	}
	if !isAllASCIIDigits(remoteStr) || (hasColon && !isAllASCIIDigits(localStr)) {
		return errUsage("invalid port-forward spec %q: must match ^([0-9]+:)?[0-9]+$", spec)
	}
	remotePort, err := strconv.Atoi(remoteStr)
	if err != nil || remotePort < 1 || remotePort > 65535 {
		return errUsage("invalid port-forward remote port in %q: must be 1-65535", spec)
	}
	if hasColon {
		localPort, err := strconv.Atoi(localStr)
		if err != nil || localPort < 0 || localPort > 65535 {
			return errUsage("invalid port-forward local port in %q: must be 0-65535", spec)
		}
	}
	return nil
}

func resolvePortForwardTarget(ns string, box *devpilotv1alpha1.DevBox, usePod bool) (string, error) {
	if usePod {
		podName := box.Status.PodName
		if podName == "" {
			if box.Status.Phase == devpilotv1alpha1.PhaseStopped {
				return "", fmt.Errorf("devbox %s/%s is Stopped and has no Pod", ns, box.Name)
			}
			podName = box.Name
		}
		if err := validateDNS1123Subdomain("pod name", podName); err != nil {
			return "", err
		}
		return "pod/" + podName, nil
	}
	svcName := box.Status.ServiceName
	if svcName == "" {
		svcName = box.Name
	}
	if err := validateDNS1123Subdomain("service name", svcName); err != nil {
		return "", err
	}
	return "svc/" + svcName, nil
}

func defaultForwardPorts(box *devpilotv1alpha1.DevBox) []string {
	var ports []string
	if box.Spec.Access.SSH != nil && len(box.Spec.Access.SSH.AuthorizedKeys) > 0 {
		ports = append(ports, fmt.Sprintf("%d:22", defaultLocalSSHPort))
	}
	for i := range box.Spec.Access.Ports {
		p := box.Spec.Access.Ports[i].Port
		if p > 0 {
			ports = append(ports, fmt.Sprintf("%d:%d", p, p))
		}
	}
	if len(ports) == 0 {
		ports = []string{fmt.Sprintf("%d:22", defaultLocalSSHPort)}
	}
	return ports
}

func (a *app) cmdLogs(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(
		subcmdLogs,
		"logs <name> [-f] [--tail N] [--since 10m] [-p] [-c container]",
		&opts,
	)
	var (
		follow     bool
		previous   bool
		timestamps bool
		tail       int64
		since      string
		container  string
	)
	fs.BoolVar(&follow, "f", false, "Stream log output")
	fs.BoolVar(&follow, "follow", false, "Stream log output")
	fs.BoolVar(&previous, "p", false, "Print logs for the previous container instance")
	fs.BoolVar(&previous, "previous", false, "Print logs for the previous container instance")
	fs.BoolVar(&timestamps, "timestamps", false, "Include RFC3339 timestamps on each log line")
	fs.Int64Var(&tail, "tail", -1, "Lines of recent log file to display (-1 for all)")
	fs.StringVar(&since, "since", "", "Only return logs newer than a relative duration (for example 5m)")
	fs.StringVar(&container, "c", "", "Container name inside the DevBox Pod")
	fs.StringVar(&container, "container", "", "Container name inside the DevBox Pod")

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 1 {
		return errUsage("logs requires exactly one DevBox name")
	}

	cl, ns, err := a.clientFactory(opts)
	if err != nil {
		return err
	}
	box, err := getDevBox(ctx, cl, ns, posArgs[0])
	if err != nil {
		return err
	}

	podName := box.Status.PodName
	if podName == "" {
		if box.Status.Phase == devpilotv1alpha1.PhaseStopped {
			return fmt.Errorf("devbox %s/%s is Stopped and has no Pod", ns, box.Name)
		}
		podName = box.Name
	}
	if err := validateDNS1123Subdomain("pod name", podName); err != nil {
		return err
	}

	kubectlArgs := buildKubectlBaseArgs(opts, ns)
	kubectlArgs = append(kubectlArgs, subcmdLogs)
	if container != "" {
		kubectlArgs = append(kubectlArgs, "--container="+container)
	}
	if follow {
		kubectlArgs = append(kubectlArgs, "-f")
	}
	if previous {
		kubectlArgs = append(kubectlArgs, "--previous")
	}
	if timestamps {
		kubectlArgs = append(kubectlArgs, "--timestamps")
	}
	if tail >= 0 {
		kubectlArgs = append(kubectlArgs, fmt.Sprintf("--tail=%d", tail))
	}
	if since != "" {
		kubectlArgs = append(kubectlArgs, "--since="+since)
	}
	kubectlArgs = append(kubectlArgs, "--", podName)
	return a.execRunner.RunInteractive(ctx, kubectlBin, kubectlArgs, a.stdin, a.stdout, a.stderr)
}
