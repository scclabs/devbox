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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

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
		"Idempotently write Host devbox.<namespace>.<name> into SSH config")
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
	autoWake := effectiveAutoWake(ctx, cl, box)

	if writeSSHConfig {
		return a.handleWriteSSHConfig(opts, ns, box, gatewayURI, useGateway, autoWake, localPort, sshUser, sshConfigPath)
	}

	if box.Status.Phase == devpilotv1alpha1.PhaseStopped && (!useGateway || !autoWake) {
		return fmt.Errorf(
			"devbox %s/%s is Stopped; run 'kubectl devbox start -n %s %s --wait' first",
			ns, box.Name, ns, box.Name,
		)
	}
	if !useGateway {
		if box.Status.Phase == devpilotv1alpha1.PhaseFailed {
			msg := strings.TrimSpace(box.Status.Message)
			if msg == "" {
				msg = "devbox is in Failed phase"
			}
			return fmt.Errorf("devbox %s/%s failed: %s", ns, box.Name, msg)
		}
		if box.Status.Phase != "" && box.Status.Phase != devpilotv1alpha1.PhaseRunning {
			key := types.NamespacedName{Namespace: ns, Name: box.Name}
			box, err = a.waitForDevBoxPhase(ctx, cl, key, devpilotv1alpha1.PhaseRunning, box.Generation, 5*time.Minute)
			if err != nil {
				return err
			}
		}
	}

	if useGateway {
		return a.connectSSHGateway(ctx, ns, box.Name, gatewayURI, sshUser, extraSSHArgs)
	}
	return a.connectSSHPortForward(ctx, opts, ns, box, localPort, sshUser, extraSSHArgs)
}

func effectiveAutoWake(ctx context.Context, cl ctrlclient.Client, box *devpilotv1alpha1.DevBox) bool {
	if box == nil {
		return false
	}
	if box.Spec.Access.AutoWake {
		return true
	}
	if !hasTemplateRef(box) || cl == nil {
		return false
	}
	tplName := strings.TrimSpace(box.Spec.TemplateRef.Name)
	if tplName == "" {
		return false
	}
	tpl := &devpilotv1alpha1.DevBoxTemplate{}
	if err := cl.Get(ctx, types.NamespacedName{Name: tplName}, tpl); err != nil {
		return false
	}
	return tpl.Spec.Defaults.Access != nil && tpl.Spec.Defaults.Access.AutoWake
}

func (a *app) handleWriteSSHConfig(
	opts globalOptions,
	ns string,
	box *devpilotv1alpha1.DevBox,
	gatewayURI string,
	useGateway bool,
	autoWake bool,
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
	} else if localPort > 0 {
		target = sshTarget{
			User: defaultSSHUser,
			Host: loopbackAddr,
			Port: strconv.Itoa(localPort),
		}
	} else {
		proxyCmd, proxyErr := buildSSHProxyCommand(opts, ns, box.Name, autoWake)
		if proxyErr != nil {
			return proxyErr
		}
		target = sshTarget{
			User:         defaultSSHUser,
			Host:         loopbackAddr,
			Port:         "22",
			ProxyCommand: proxyCmd,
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

	alias := sshHostAlias(ns, box.Name)
	if target.ProxyCommand != "" {
		_, _ = fmt.Fprintf(
			a.stdout,
			"Updated %s with Host %s (ProxyCommand: %s)\n",
			resolvedPath, alias, target.ProxyCommand,
		)
	} else {
		_, _ = fmt.Fprintf(
			a.stdout,
			"Updated %s with Host %s (%s@%s:%s)\n",
			resolvedPath, alias, target.User, target.Host, target.Port,
		)
	}
	if !useGateway && target.ProxyCommand == "" {
		_, _ = fmt.Fprintf(
			a.stderr,
			"Hint: run 'kubectl devbox port-forward -n %s %s %s:22' before connecting to %s\n",
			ns, box.Name, target.Port, alias,
		)
	}
	return nil
}

func (a *app) cmdSSHProxy(ctx context.Context, opts globalOptions, args []string) error {
	fs := a.newFlagSet(
		subcmdSSHProxy,
		"ssh-proxy <name> [--auto-start] [--wait-timeout 2m]",
		&opts,
	)
	var (
		autoStart   bool
		waitTimeout time.Duration
	)
	fs.BoolVar(&autoStart, "auto-start", false,
		"Automatically start a Stopped DevBox and wait for Running before connecting")
	fs.DurationVar(&waitTimeout, "wait-timeout", 2*time.Minute,
		"Maximum time to wait for a Stopped DevBox to reach Running when --auto-start is set")

	posArgs, dashArgs, err := parseSubcommandFlags(fs, args)
	if err != nil {
		return err
	}
	posArgs = append(posArgs, dashArgs...)
	if len(posArgs) != 1 {
		return errUsage("ssh-proxy requires exactly one DevBox name")
	}
	if waitTimeout <= 0 {
		return errUsage("--wait-timeout must be positive")
	}

	cl, ns, err := a.clientFactory(opts)
	if err != nil {
		return err
	}
	if err := validateDNS1123Label(flagNamespace, ns); err != nil {
		return err
	}
	box, err := getDevBox(ctx, cl, ns, posArgs[0])
	if err != nil {
		return err
	}
	if err := validateDNS1123Subdomain(sshFieldDevBoxName, box.Name); err != nil {
		return err
	}

	box, err = a.ensureSSHProxyDevBoxRunning(ctx, cl, ns, box, autoStart, waitTimeout)
	if err != nil {
		return err
	}

	svcName := box.Status.ServiceName
	if svcName == "" {
		svcName = box.Name
	}
	if err := validateDNS1123Subdomain("service name", svcName); err != nil {
		return err
	}

	portWatcher := newPortForwardPortWatcher()
	pfArgs := buildKubectlBaseArgs(opts, ns)
	pfArgs = append(pfArgs, subcmdPortForward, "--address="+loopbackAddr, "--", "svc/"+svcName, ":22")
	var pfStderr lockedBuffer
	bg, err := a.execRunner.StartBackground(ctx, kubectlBin, pfArgs, portWatcher, &pfStderr)
	if err != nil {
		return fmt.Errorf("start kubectl port-forward for %s/%s: %w", ns, box.Name, err)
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

	lp, err := waitForPortForwardPort(ctx, a.getPFReadyTimeout(), portWatcher.readyCh, bgExited, getBGErr)
	if err != nil {
		if detail := strings.TrimSpace(pfStderr.String()); detail != "" {
			return fmt.Errorf("%w: %s", err, detail)
		}
		return err
	}

	dial := a.dialTCP
	if dial == nil {
		dial = func(dctx context.Context, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: 10 * time.Second}
			return d.DialContext(dctx, "tcp", addr)
		}
	}
	addr := net.JoinHostPort(loopbackAddr, strconv.Itoa(lp))
	conn, err := dial(ctx, addr)
	if err != nil {
		if detail := strings.TrimSpace(pfStderr.String()); detail != "" {
			return fmt.Errorf("connect to forwarded SSH port %s: %w: %s", addr, err, detail)
		}
		return fmt.Errorf("connect to forwarded SSH port %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()

	stopClose := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopClose()

	go func() {
		_, _ = io.Copy(conn, a.stdin)
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()

	_, copyErr := io.Copy(a.stdout, conn)
	if ctx.Err() != nil {
		return nil
	}
	if copyErr != nil && !errors.Is(copyErr, net.ErrClosed) {
		if detail := strings.TrimSpace(pfStderr.String()); detail != "" {
			return fmt.Errorf("%w: %s", copyErr, detail)
		}
		return copyErr
	}
	if detail := strings.TrimSpace(pfStderr.String()); detail != "" {
		select {
		case <-bgExited:
			if exitErr := getBGErr(); exitErr != nil {
				_, _ = fmt.Fprintf(a.stderr, "%s\n", detail)
			}
		default:
		}
	}
	return nil
}

func (a *app) ensureSSHProxyDevBoxRunning(
	ctx context.Context,
	cl ctrlclient.Client,
	ns string,
	box *devpilotv1alpha1.DevBox,
	autoStart bool,
	waitTimeout time.Duration,
) (*devpilotv1alpha1.DevBox, error) {
	key := types.NamespacedName{Namespace: ns, Name: box.Name}
	if box.Status.Phase == devpilotv1alpha1.PhaseStopped || box.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped {
		if !autoStart {
			return nil, fmt.Errorf(
				"devbox %s/%s is Stopped; run 'kubectl devbox start -n %s %s --wait' or pass --auto-start",
				ns, box.Name, ns, box.Name,
			)
		}
		_, _ = fmt.Fprintf(a.stderr, "DevBox %s/%s is Stopped; starting...\n", ns, box.Name)
		patchBytes := fmt.Appendf(nil, `{"spec":{"desiredState":%q}}`, devpilotv1alpha1.DesiredStateRunning)
		if err := cl.Patch(ctx, box, ctrlclient.RawPatch(types.MergePatchType, patchBytes)); err != nil {
			return nil, fmt.Errorf("start devbox %s/%s: %w", ns, box.Name, err)
		}
		return a.waitForDevBoxPhase(ctx, cl, key, devpilotv1alpha1.PhaseRunning, box.Generation, waitTimeout)
	}
	if box.Status.Phase != devpilotv1alpha1.PhaseRunning {
		if !autoStart && box.Status.Phase == devpilotv1alpha1.PhaseFailed {
			msg := strings.TrimSpace(box.Status.Message)
			if msg == "" {
				msg = "devbox is in Failed phase"
			}
			return nil, fmt.Errorf("devbox %s/%s failed: %s", ns, box.Name, msg)
		}
		if autoStart {
			return a.waitForDevBoxPhase(ctx, cl, key, devpilotv1alpha1.PhaseRunning, box.Generation, waitTimeout)
		}
	}
	return box, nil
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
	ctx context.Context, ns, boxName, gatewayURI, userOverride string, extraSSHArgs []string,
) error {
	if err := validateDNS1123Label(flagNamespace, ns); err != nil {
		return err
	}
	if err := validateDNS1123Subdomain(sshFieldDevBoxName, boxName); err != nil {
		return err
	}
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
	sshArgs := make([]string, 0, 6+len(sshOpts)+len(remoteCmd))
	sshArgs = append(sshArgs,
		"-p", target.Port,
		"-o", "HostKeyAlias="+sshHostAlias(ns, boxName),
	)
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

	portSpec := ":22"
	if localPort > 0 {
		portSpec = fmt.Sprintf("%d:22", localPort)
	}
	// Always watch kubectl port-forward's stdout bind confirmation for both
	// ephemeral (:22) and explicit (--local-port N) binds so EADDRINUSE against
	// an existing unrelated listener on 127.0.0.1:N fails instead of silently
	// connecting SSH to the wrong local endpoint.
	portWatcher := newPortForwardPortWatcher()
	pfStdout := io.Writer(portWatcher)

	pfArgs := buildKubectlBaseArgs(opts, ns)
	pfArgs = append(
		pfArgs,
		subcmdPortForward, "--address="+loopbackAddr,
		"--", "svc/"+svcName, portSpec,
	)
	var pfStderr lockedBuffer
	if localPort > 0 {
		_, _ = fmt.Fprintf(
			a.stderr,
			"Forwarding %s:%d -> svc/%s:22 in namespace %s...\n",
			loopbackAddr, localPort, svcName, ns,
		)
	}
	bg, err := a.execRunner.StartBackground(ctx, kubectlBin, pfArgs, pfStdout, &pfStderr)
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

	lp, err := waitForPortForwardPort(ctx, a.getPFReadyTimeout(), portWatcher.readyCh, bgExited, getBGErr)
	if err != nil {
		if detail := strings.TrimSpace(pfStderr.String()); detail != "" {
			return fmt.Errorf("%w: %s", err, detail)
		}
		return err
	}
	if localPort > 0 && lp != localPort {
		return fmt.Errorf("kubectl port-forward bound local port %d, expected requested --local-port %d", lp, localPort)
	}
	if localPort == 0 {
		_, _ = fmt.Fprintf(
			a.stderr,
			"Forwarding %s:%d -> svc/%s:22 in namespace %s...\n",
			loopbackAddr, lp, svcName, ns,
		)
	} else {
		addr := fmt.Sprintf("%s:%d", loopbackAddr, lp)
		if err := a.waitTCP(ctx, addr, bgExited, getBGErr); err != nil {
			if detail := strings.TrimSpace(pfStderr.String()); detail != "" {
				return fmt.Errorf("%w: %s", err, detail)
			}
			return err
		}
	}

	sshOpts, remoteCmd := splitSSHExtraArgs(extraSSHArgs)
	sshArgs := make([]string, 0, 6+len(sshOpts)+len(remoteCmd))
	sshArgs = append(sshArgs,
		"-p", strconv.Itoa(lp),
		"-o", "HostKeyAlias="+sshHostAlias(ns, box.Name),
	)
	sshArgs = append(sshArgs, sshOpts...)
	sshArgs = append(sshArgs, "--", user+"@"+loopbackAddr)
	sshArgs = append(sshArgs, remoteCmd...)
	runErr := a.execRunner.RunInteractive(ctx, sshBin, sshArgs, a.stdin, a.stdout, a.stderr)
	if runErr != nil {
		if detail := strings.TrimSpace(pfStderr.String()); detail != "" {
			_, _ = fmt.Fprintf(a.stderr, "%s\n", detail)
		}
	}
	return runErr
}

type portForwardPortWatcher struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	found   bool
	readyCh chan int
}

func newPortForwardPortWatcher() *portForwardPortWatcher {
	return &portForwardPortWatcher{
		readyCh: make(chan int, 1),
	}
}

func (w *portForwardPortWatcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.found {
		return len(p), nil
	}
	_, _ = w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := string(data[:idx])
		w.buf.Next(idx + 1)
		if port, ok := parsePortForwardLine(line); ok {
			w.found = true
			w.buf.Reset()
			w.readyCh <- port
			break
		}
	}
	if !w.found && w.buf.Len() > maxLockedBufferBytes {
		w.buf.Reset()
	}
	return len(p), nil
}

func parsePortForwardLine(line string) (int, bool) {
	trimmed := strings.TrimSpace(line)
	rest, ok := strings.CutPrefix(trimmed, "Forwarding from ")
	if !ok {
		return 0, false
	}
	addrPart, remotePart, ok := strings.Cut(rest, " -> ")
	if !ok {
		return 0, false
	}
	if _, ok := parseValidPort(strings.TrimSpace(remotePart)); !ok {
		return 0, false
	}
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addrPart))
	if err != nil || host != loopbackAddr {
		return 0, false
	}
	return parseValidPort(portStr)
}

func waitForPortForwardPort(
	ctx context.Context,
	timeout time.Duration,
	readyCh <-chan int,
	exited <-chan struct{},
	getErr func() error,
) (int, error) {
	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	select {
	case port := <-readyCh:
		select {
		case <-exited:
			return 0, formatPFExitedError(getErr())
		default:
			return port, nil
		}
	case <-exited:
		return 0, formatPFExitedError(getErr())
	case <-deadlineCtx.Done():
		return 0, fmt.Errorf("timed out waiting for port-forward local port: %w", deadlineCtx.Err())
	}
}

func formatPFExitedError(exitErr error) error {
	if exitErr != nil {
		return fmt.Errorf("port-forward exited before becoming ready: %w", exitErr)
	}
	return errors.New("port-forward exited unexpectedly before becoming ready")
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
		ports, err = defaultForwardPorts(ctx, cl, box)
		if err != nil {
			return err
		}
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

func defaultForwardPorts(
	ctx context.Context,
	cl ctrlclient.Client,
	box *devpilotv1alpha1.DevBox,
) ([]string, error) {
	sshEnabled := box.Spec.Access.SSH != nil && len(box.Spec.Access.SSH.AuthorizedKeys) > 0
	accessPorts := box.Spec.Access.Ports

	if hasTemplateRef(box) && cl != nil {
		tplName := strings.TrimSpace(box.Spec.TemplateRef.Name)
		if tplName != "" {
			tpl := &devpilotv1alpha1.DevBoxTemplate{}
			if err := cl.Get(ctx, types.NamespacedName{Name: tplName}, tpl); err == nil &&
				tpl.Spec.Defaults.Access != nil {
				tplAccess := tpl.Spec.Defaults.Access
				if !sshEnabled && tplAccess.SSH != nil && len(tplAccess.SSH.AuthorizedKeys) > 0 {
					sshEnabled = true
				}
				accessPorts = mergeAccessPorts(accessPorts, tplAccess.Ports)
			}
		}
	}
	if !sshEnabled && strings.TrimSpace(sshEndpointOf(box)) != "" {
		sshEnabled = true
	}

	portSpecs := make([]string, 0, len(accessPorts))
	usedLocalPorts := make(map[int]struct{}, len(accessPorts))
	for i := range accessPorts {
		p := int(accessPorts[i].Port)
		if p < 1 || p > 65535 {
			continue
		}
		if _, dup := usedLocalPorts[p]; dup {
			continue
		}
		usedLocalPorts[p] = struct{}{}
		portSpecs = append(portSpecs, fmt.Sprintf("%d:%d", p, p))
	}

	if !sshEnabled && len(portSpecs) == 0 {
		return nil, fmt.Errorf(
			"devbox %s/%s has no SSH or access ports configured; "+
				"specify explicit ports (e.g. 'kubectl devbox port-forward -n %s %s 8080:8080')",
			box.Namespace, box.Name, box.Namespace, box.Name,
		)
	}

	if !sshEnabled {
		return portSpecs, nil
	}

	localSSH := defaultLocalSSHPort
	for {
		if _, collision := usedLocalPorts[localSSH]; !collision {
			break
		}
		localSSH++
		if localSSH > 65535 {
			return nil, fmt.Errorf("no available local SSH port for devbox %s/%s", box.Namespace, box.Name)
		}
	}
	out := make([]string, 0, 1+len(portSpecs))
	out = append(out, fmt.Sprintf("%d:22", localSSH))
	out = append(out, portSpecs...)
	return out, nil
}

func mergeAccessPorts(
	boxPorts, tplPorts []devpilotv1alpha1.DevBoxPort,
) []devpilotv1alpha1.DevBoxPort {
	if len(tplPorts) == 0 {
		return boxPorts
	}
	byName := make(map[string]devpilotv1alpha1.DevBoxPort, len(boxPorts))
	byPort := make(map[int32]string, len(boxPorts))
	for _, p := range boxPorts {
		byName[p.Name] = p
		byPort[p.Port] = p.Name
	}
	emitted := make(map[string]struct{}, len(boxPorts)+len(tplPorts))
	out := make([]devpilotv1alpha1.DevBoxPort, 0, len(tplPorts)+len(boxPorts))
	for _, tp := range tplPorts {
		if bp, ok := byName[tp.Name]; ok {
			if _, done := emitted[bp.Name]; !done {
				out = append(out, bp)
				emitted[bp.Name] = struct{}{}
			}
			continue
		}
		if ownerName, conflict := byPort[tp.Port]; conflict {
			if _, done := emitted[ownerName]; !done {
				out = append(out, byName[ownerName])
				emitted[ownerName] = struct{}{}
			}
			continue
		}
		if _, done := emitted[tp.Name]; !done {
			out = append(out, tp)
			emitted[tp.Name] = struct{}{}
		}
	}
	for _, bp := range boxPorts {
		if _, done := emitted[bp.Name]; !done {
			out = append(out, bp)
			emitted[bp.Name] = struct{}{}
		}
	}
	return out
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
