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
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func TestCmdSSHProxyBridgesStdioAndAutoStart(t *testing.T) {
	const flagAutoStart = "--auto-start"
	t.Parallel()

	t.Run("bridges stdin and stdout over ephemeral port-forward", func(t *testing.T) {
		t.Parallel()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()
		port := ln.Addr().(*net.TCPAddr).Port

		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			in, _ := io.ReadAll(c)
			_, _ = c.Write([]byte("echo:" + string(in)))
		}()

		box := sampleRunningDevBox(testNS, testBoxName)
		h := newTestHarness(t, box)
		h.app.stdin = strings.NewReader("SSH-2.0-client\n")
		h.runner.onStartBG = func(_ string, _ []string, stdout, _ io.Writer) (backgroundProcess, error) {
			_, _ = fmt.Fprintf(stdout, "Forwarding from 127.0.0.1:%d -> 22\n", port)
			return newFakeBGProcess(), nil
		}

		code := h.app.run(context.Background(), []string{subcmdSSHProxy, testBoxName})
		if code != 0 {
			t.Fatalf("ssh-proxy exit=%d stderr=%s", code, h.stderr.String())
		}
		if got := h.stdout.String(); got != "echo:SSH-2.0-client\n" {
			t.Fatalf("stdout = %q, want echo:SSH-2.0-client\\n", got)
		}
		if len(h.runner.background) != 1 {
			t.Fatalf("expected 1 background port-forward, got %d", len(h.runner.background))
		}
	})

	t.Run("refuses stopped devbox without --auto-start and starts with --auto-start", func(t *testing.T) {
		t.Parallel()
		stopped := sampleRunningDevBox(testNS, testBoxName)
		stopped.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		stopped.Status.Phase = devpilotv1alpha1.PhaseStopped

		hNoStart := newTestHarness(t, stopped.DeepCopy())
		if code := hNoStart.app.run(context.Background(), []string{subcmdSSHProxy, testBoxName}); code == 0 {
			t.Fatal("expected ssh-proxy to fail for Stopped DevBox without --auto-start")
		}
		if !strings.Contains(hNoStart.stderr.String(), "--auto-start") {
			t.Fatalf("expected --auto-start hint in stderr, got: %s", hNoStart.stderr.String())
		}

		// With --auto-start: patches desiredState=Running, waits for Running, keeps stdout pure wire traffic.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()
		port := ln.Addr().(*net.TCPAddr).Port
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			_, _ = c.Write([]byte("SSH-2.0-devbox\r\n"))
		}()

		hStart := newTestHarness(t, stopped.DeepCopy())
		hStart.app.stdin = bytes.NewReader(nil)
		hStart.app.pollInterval = 10 * time.Millisecond
		hStart.runner.onStartBG = func(_ string, _ []string, stdout, _ io.Writer) (backgroundProcess, error) {
			_, _ = fmt.Fprintf(stdout, "Forwarding from 127.0.0.1:%d -> 22\n", port)
			return newFakeBGProcess(), nil
		}

		go func() {
			key := types.NamespacedName{Namespace: testNS, Name: testBoxName}
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				cur := &devpilotv1alpha1.DevBox{}
				if err := hStart.cl.Get(context.Background(), key, cur); err == nil &&
					cur.Spec.DesiredState == devpilotv1alpha1.DesiredStateRunning {
					cur.Status.Phase = devpilotv1alpha1.PhaseRunning
					cur.Status.ObservedGeneration = cur.Generation
					_ = hStart.cl.Status().Update(context.Background(), cur)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()

		code := hStart.app.run(context.Background(), []string{
			subcmdSSHProxy, testBoxName, flagAutoStart, "--wait-timeout", "3s",
		})
		if code != 0 {
			t.Fatalf("ssh-proxy --auto-start exit=%d stderr=%s", code, hStart.stderr.String())
		}
		if got := hStart.stdout.String(); got != "SSH-2.0-devbox\r\n" {
			t.Fatalf("stdout polluted or mismatch: %q", got)
		}
		if !strings.Contains(hStart.stderr.String(), "starting...") {
			t.Fatalf("expected startup notice on stderr, got: %s", hStart.stderr.String())
		}
	})
}

func TestBuildSSHProxyCommandAndConfigRendering(t *testing.T) {
	t.Parallel()

	cmd, err := buildSSHProxyCommand(globalOptions{
		kubeconfig: "/Users/me/my configs/dev.yaml",
		context:    "bz1-dev1",
	}, testNS, testBoxName, true)
	if err != nil {
		t.Fatalf("buildSSHProxyCommand: %v", err)
	}
	want := "kubectl devbox ssh-proxy --kubeconfig '/Users/me/my configs/dev.yaml'" +
		" --context bz1-dev1 -n ml-team --auto-start -- pytorch"
	if cmd != want {
		t.Fatalf("ProxyCommand = %q, want %q", cmd, want)
	}

	block, err := renderSSHConfigBlock(testNS, testBoxName, sshTarget{
		User:         defaultSSHUser,
		Host:         loopbackAddr,
		Port:         "22",
		ProxyCommand: cmd,
	})
	if err != nil {
		t.Fatalf("renderSSHConfigBlock: %v", err)
	}
	if !strings.Contains(block, "  ProxyCommand "+want) {
		t.Fatalf("missing ProxyCommand line in block:\n%s", block)
	}

	// Reject control characters / newline injection in kubeconfig or ProxyCommand.
	badOpts := globalOptions{kubeconfig: "/tmp/a\nProxyCommand evil"}
	if _, err := buildSSHProxyCommand(badOpts, testNS, testBoxName, false); err == nil {
		t.Fatal("expected control character in kubeconfig to be rejected")
	}
	if _, err := renderSSHConfigBlock(testNS, testBoxName, sshTarget{
		User:         defaultSSHUser,
		Host:         loopbackAddr,
		Port:         "22",
		ProxyCommand: "ok\nLocalCommand evil",
	}); err == nil {
		t.Fatal("expected newline in ProxyCommand to be rejected")
	}

	// Explicit --local-port retains static loopback port + namespace-scoped hint.
	boxPF := sampleRunningDevBox(testNS, testBoxName)
	boxPF.Status.Endpoints = nil
	cfgPath := filepath.Join(t.TempDir(), "ssh_config")
	hStatic := newTestHarness(t, boxPF)
	if code := hStatic.app.run(context.Background(), []string{
		sshBin, testBoxName, testFlagWriteSSHConfig, "--local-port", "2222", "--ssh-config-path=" + cfgPath,
	}); code != 0 {
		t.Fatalf("ssh --write-ssh-config (pf static) exit=%d stderr=%s", code, hStatic.stderr.String())
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read static ssh config: %v", err)
	}
	if strings.Contains(string(raw), "ProxyCommand") || !strings.Contains(string(raw), "Port 2222") {
		t.Fatalf("unexpected static ssh config:\n%s", string(raw))
	}
	if !strings.Contains(hStatic.stderr.String(), "before connecting to "+testHostAlias) {
		t.Errorf("expected namespace-scoped hint in stderr, got: %s", hStatic.stderr.String())
	}

	// ssh-proxy --auto-start waits when DevBox is already Starting (DesiredState=Running)
	// and fails fast when Phase=Failed.
	startingBox := sampleRunningDevBox(testNS, "waking-box")
	startingBox.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
	startingBox.Status.Phase = devpilotv1alpha1.PhaseStarting
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port
	go func() {
		if c, acceptErr := ln.Accept(); acceptErr == nil {
			_, _ = c.Write([]byte("SSH-2.0-ready\r\n"))
			_ = c.Close()
		}
	}()
	hWaking := newTestHarness(t, startingBox)
	hWaking.app.stdin = bytes.NewReader(nil)
	hWaking.app.pollInterval = 10 * time.Millisecond
	hWaking.runner.onStartBG = func(_ string, _ []string, stdout, _ io.Writer) (backgroundProcess, error) {
		_, _ = fmt.Fprintf(stdout, "Forwarding from 127.0.0.1:%d -> 22\n", port)
		return newFakeBGProcess(), nil
	}
	go func() {
		time.Sleep(25 * time.Millisecond)
		var cur devpilotv1alpha1.DevBox
		wakingKey := types.NamespacedName{Namespace: testNS, Name: "waking-box"}
		if getErr := hWaking.cl.Get(context.Background(), wakingKey, &cur); getErr == nil {
			cur.Status.Phase = devpilotv1alpha1.PhaseRunning
			_ = hWaking.cl.Status().Update(context.Background(), &cur)
		}
	}()
	const flagAutoStart = "--auto-start"
	if code := hWaking.app.run(context.Background(), []string{subcmdSSHProxy, flagAutoStart, "waking-box"}); code != 0 {
		t.Fatalf(
			"expected ssh-proxy --auto-start on Starting DevBox to wait for Running, got code=%d stderr=%s",
			code, hWaking.stderr.String(),
		)
	}

	failedBox := sampleRunningDevBox(testNS, "failed-box")
	failedBox.Spec.DesiredState = devpilotv1alpha1.DesiredStateRunning
	failedBox.Status.Phase = devpilotv1alpha1.PhaseFailed
	failedBox.Status.Message = "hook postCreateCommand exited 1"
	hFailed := newTestHarness(t, failedBox)
	hFailed.app.pollInterval = 10 * time.Millisecond
	if code := hFailed.app.run(context.Background(), []string{subcmdSSHProxy, flagAutoStart, "failed-box"}); code == 0 {
		t.Fatal("expected ssh-proxy --auto-start to fail fast on Phase=Failed")
	}
	if !strings.Contains(hFailed.stderr.String(), "Failed") {
		t.Fatalf("expected Failed phase error message, got %s", hFailed.stderr.String())
	}
}
