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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	// Enable exec, OIDC, and cloud auth plugins from kubeconfig.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func newScheme() *runtime.Scheme {
	sch := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(sch))
	utilruntime.Must(devpilotv1alpha1.AddToScheme(sch))
	return sch
}

func loadKubeClient(opts globalOptions) (ctrlclient.Client, string, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if opts.kubeconfig != "" {
		loadingRules.ExplicitPath = opts.kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if opts.context != "" {
		overrides.CurrentContext = opts.context
	}
	if opts.namespace != "" {
		overrides.Context.Namespace = opts.namespace
	}
	clientCfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides)

	restCfg, err := clientCfg.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("load kubeconfig: %w", err)
	}
	ns := opts.namespace
	if ns == "" {
		resolved, _, nsErr := clientCfg.Namespace()
		if nsErr != nil || resolved == "" {
			ns = defaultNamespace
		} else {
			ns = resolved
		}
	}

	cl, err := ctrlclient.New(restCfg, ctrlclient.Options{Scheme: newScheme()})
	if err != nil {
		return nil, "", fmt.Errorf("create kubernetes client: %w", err)
	}
	return cl, ns, nil
}

func buildKubectlBaseArgs(opts globalOptions, namespace string) []string {
	args := make([]string, 0, 3)
	if opts.kubeconfig != "" {
		args = append(args, "--kubeconfig="+opts.kubeconfig)
	}
	if opts.context != "" {
		args = append(args, "--context="+opts.context)
	}
	if namespace != "" {
		args = append(args, "--namespace="+namespace)
	}
	return args
}

// makeObjectName produces a valid DNS-1123 label name bounded to 63 chars:
// <truncated-devbox>-<kind>-<random-hex>.
func makeObjectName(devboxName, kind string) string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	suffix := hex.EncodeToString(buf[:])
	return formatObjectName(devboxName, kind, suffix)
}

func formatObjectName(devboxName, kind, suffix string) string {
	tail := "-" + kind + "-" + suffix
	maxPrefix := 63 - len(tail)
	prefix := strings.ToLower(devboxName)
	if len(prefix) > maxPrefix {
		prefix = prefix[:maxPrefix]
	}
	prefix = strings.TrimRight(prefix, "-")
	if prefix == "" {
		prefix = "devbox"
	}
	return prefix + tail
}

type osCommandRunner struct{}

func (osCommandRunner) RunInteractive(
	ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer,
) error {
	binPath, err := exec.LookPath(name)
	if err != nil {
		return fmt.Errorf("%s not found in PATH: %w", name, err)
	}
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s exited with error: %w", name, err)
	}
	return nil
}

func (osCommandRunner) StartBackground(
	ctx context.Context, name string, args []string, stderr io.Writer,
) (backgroundProcess, error) {
	binPath, err := exec.LookPath(name)
	if err != nil {
		return nil, fmt.Errorf("%s not found in PATH: %w", name, err)
	}
	childCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(childCtx, binPath, args...)
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	return &osBackgroundProcess{cmd: cmd, cancel: cancel}, nil
}

type osBackgroundProcess struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
}

func (p *osBackgroundProcess) Wait() error {
	return p.cmd.Wait()
}

func (p *osBackgroundProcess) Stop() error {
	p.cancel()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Signal(os.Interrupt)
	}
	return nil
}

func getDevBox(
	ctx context.Context, cl ctrlclient.Client, namespace, name string,
) (*devpilotv1alpha1.DevBox, error) {
	box := &devpilotv1alpha1.DevBox{}
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if err := cl.Get(ctx, key, box); err != nil {
		return nil, fmt.Errorf("get devbox %s/%s: %w", namespace, name, err)
	}
	return box, nil
}

func (a *app) pollUntil(
	ctx context.Context,
	timeout time.Duration,
	check func(pollCtx context.Context) (bool, error),
	onTimeout func(err error) error,
) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(a.getPollInterval())
	defer ticker.Stop()

	for {
		done, err := check(waitCtx)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return onTimeout(waitCtx.Err())
		case <-ticker.C:
		}
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func pickFreeLocalPort() (int, error) {
	ln, err := net.Listen("tcp", loopbackAddr+":0")
	if err != nil {
		return 0, fmt.Errorf("allocate local port: %w", err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	_ = ln.Close()
	if !ok {
		return 0, errors.New("unexpected listener address type")
	}
	return tcpAddr.Port, nil
}

func waitForTCPReady(
	ctx context.Context, addr string, exited <-chan struct{}, getErr func() error,
) error {
	deadlineCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	dialer := &net.Dialer{Timeout: 250 * time.Millisecond}
	for {
		conn, err := dialer.DialContext(deadlineCtx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		select {
		case <-exited:
			if exitErr := getErr(); exitErr != nil {
				return fmt.Errorf("port-forward exited before becoming ready: %w", exitErr)
			}
			return errors.New("port-forward exited unexpectedly before becoming ready")
		case <-deadlineCtx.Done():
			return fmt.Errorf("timed out waiting for port-forward on %s: %w", addr, deadlineCtx.Err())
		case <-ticker.C:
		}
	}
}
