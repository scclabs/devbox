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
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scclabs/devbox/internal/initroot"
)

func captureStdio(t *testing.T, args []string) (int, string, string) {
	t.Helper()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	code := runWithIO(context.Background(), args, outW, errW)
	_ = outW.Close()
	_ = errW.Close()
	outBytes, _ := io.ReadAll(outR)
	errBytes, _ := io.ReadAll(errR)
	_ = outR.Close()
	_ = errR.Close()
	return code, string(outBytes), string(errBytes)
}

func captureStderr(t *testing.T, args []string) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	code := run(args, w)
	_ = w.Close()
	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	_ = r.Close()
	return code, string(buf[:n])
}

func TestRunNoopExitsZero(t *testing.T) {
	code, out := captureStderr(t, []string{"--noop"})
	if code != 0 {
		t.Fatalf("run(--noop) = %d, want 0; out=%s", code, out)
	}
	if !strings.Contains(out, "Noop complete") {
		t.Errorf("unexpected output: %q", out)
	}
}

func TestRunHoldExitsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- runWithContext(ctx, []string{"--hold"}, w)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	code := <-done
	_ = w.Close()
	_ = r.Close()
	if code != 0 {
		t.Fatalf("run(--hold) = %d, want 0", code)
	}
}

func TestRunSyncExitsZero(t *testing.T) {
	for _, flagName := range []string{"--sync", "--flush"} {
		code, out := captureStderr(t, []string{flagName})
		if code != 0 {
			t.Fatalf("run(%s) = %d, want 0; out=%s", flagName, code, out)
		}
		if !strings.Contains(out, "Synced filesystem") {
			t.Errorf("run(%s) output = %q", flagName, out)
		}
	}
}

func TestRunInstallCopiesBinary(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "devbox-init")
	code, out := captureStderr(t, []string{"--install=" + dst})
	if code != 0 {
		t.Fatalf("run(--install) = %d, want 0; out=%s", code, out)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("stat installed binary: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Errorf("installed binary is not executable: mode=%o", info.Mode())
	}
}

func TestRunInvalidFlagExitsOne(t *testing.T) {
	code, _ := captureStderr(t, []string{"--unknown-flag"})
	if code != 1 {
		t.Fatalf("run(--unknown-flag) = %d, want 1", code)
	}
}

func TestRunDockerFailsClosedWhenSocketMissing(t *testing.T) {
	missingRoot := filepath.Join(t.TempDir(), "rootdisk")
	missingDocker := filepath.Join(t.TempDir(), "docker")
	code, out := captureStderr(t, []string{
		"--root=" + missingRoot,
		"--docker",
		"--docker-mount=" + missingDocker,
		"--",
		"true",
	})
	if code != 1 {
		t.Fatalf("run(--docker with missing socket) = %d, want 1; out=%s", code, out)
	}
	if !strings.Contains(out, "docker-nri") {
		t.Fatalf("expected docker-nri error in stderr, got: %s", out)
	}
}

const (
	testTrueCmd         = "true"
	statePathFlagPrefix = "--state-path="
	flagDiagnostics     = "--diagnostics"
	testActiveBySSH     = "ssh"
)

func TestRunDiagnosticsAndCheckIdle(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	now := time.Now().UTC().Truncate(time.Second)
	st := initroot.RuntimeState{
		StartedAt:        now.Add(-10 * time.Minute),
		LastActiveAt:     now.Add(-30 * time.Second),
		LastActiveBy:     testActiveBySSH,
		GPUActive:        true,
		OOMKills:         3,
		MemoryLimitBytes: 16 * 1024 * 1024 * 1024,
		RootDiskPercent:  72,
		RootDiskUsed:     36 * 1024 * 1024 * 1024,
		RootDiskTotal:    50 * 1024 * 1024 * 1024,
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// --diagnostics prints full RuntimeState JSON to stdout and exits 0.
	code, stdout, stderr := captureStdio(t, []string{flagDiagnostics, statePathFlagPrefix + statePath})
	if code != 0 {
		t.Fatalf("run(--diagnostics) = %d, want 0; stderr=%s", code, stderr)
	}
	var gotDiag initroot.RuntimeState
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &gotDiag); err != nil {
		t.Fatalf("unmarshal diagnostics output %q: %v", stdout, err)
	}
	if gotDiag.OOMKills != 3 || gotDiag.RootDiskPercent != 72 || !gotDiag.GPUActive ||
		gotDiag.LastActiveBy != testActiveBySSH || gotDiag.RootDiskUsed != st.RootDiskUsed {
		t.Fatalf("diagnostics mismatch: got=%+v want=%+v", gotDiag, st)
	}

	// Missing state file still succeeds with zero-value RuntimeState JSON.
	missingPath := filepath.Join(dir, "missing.json")
	code, stdout, stderr = captureStdio(t, []string{flagDiagnostics, statePathFlagPrefix + missingPath})
	if code != 0 {
		t.Fatalf("run(--diagnostics missing) = %d, want 0; stderr=%s", code, stderr)
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &gotDiag); err != nil {
		t.Fatalf("unmarshal missing diagnostics output %q: %v", stdout, err)
	}

	// --check-idle stays 100% backwards-compatible.
	code, stdout, stderr = captureStdio(t, []string{"--check-idle=5m", statePathFlagPrefix + statePath})
	if code != 0 {
		t.Fatalf("run(--check-idle) = %d, want 0; stderr=%s", code, stderr)
	}
	var idle initroot.IdleCheckResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &idle); err != nil {
		t.Fatalf("unmarshal check-idle output %q: %v", stdout, err)
	}
	if !idle.Active || idle.Reason != testActiveBySSH || idle.OOMKills != 3 || idle.RootDiskPercent != 72 {
		t.Fatalf("check-idle mismatch: %+v", idle)
	}
}

func TestParseFlagsAndBuildBootOptions(t *testing.T) {
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = errR.Close()
		_ = errW.Close()
	}()

	args := []string{
		"--workdir=/workspace",
		"--run-as-user=1000",
		"--run-as-group=2000",
		"--supplemental-groups=100, 200, 100",
		"--ssh-listen=:2222",
		"--ssh-shell=/bin/zsh",
		"--ssh-allow-agent-forwarding",
		"--ssh-allow-reverse-port-forwarding",
		`--post-create-cmd=["/bin/sh","-c","echo create"]`,
		`--post-start-cmd=["/bin/sh","-c","echo start"]`,
		"--post-create-marker=/tmp/marker",
		"--hook-timeout=45s",
		"--",
		"sleep", "infinity",
	}
	opts, argv, err := parseFlags(args, errW)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	bootOpts, err := buildBootOptions(context.Background(), opts, argv, nil)
	if err != nil {
		t.Fatalf("buildBootOptions: %v", err)
	}
	if bootOpts.WorkDir != "/workspace" {
		t.Errorf("WorkDir = %q, want /workspace", bootOpts.WorkDir)
	}
	if bootOpts.RunAsUser == nil || *bootOpts.RunAsUser != 1000 {
		t.Errorf("RunAsUser = %v, want 1000", bootOpts.RunAsUser)
	}
	if bootOpts.RunAsGroup == nil || *bootOpts.RunAsGroup != 2000 {
		t.Errorf("RunAsGroup = %v, want 2000", bootOpts.RunAsGroup)
	}
	if !slices.Equal(bootOpts.SupplementalGroups, []int64{100, 200}) {
		t.Errorf("SupplementalGroups = %v, want [100 200]", bootOpts.SupplementalGroups)
	}
	if !slices.Equal(bootOpts.PostCreateCommand, []string{"/bin/sh", "-c", "echo create"}) {
		t.Errorf("PostCreateCommand = %v", bootOpts.PostCreateCommand)
	}
	if !slices.Equal(bootOpts.PostStartCommand, []string{"/bin/sh", "-c", "echo start"}) {
		t.Errorf("PostStartCommand = %v", bootOpts.PostStartCommand)
	}
	if bootOpts.PostCreateMarker != "/tmp/marker" || bootOpts.HookTimeout != 45*time.Second {
		t.Errorf("marker=%q timeout=%s", bootOpts.PostCreateMarker, bootOpts.HookTimeout)
	}
	if bootOpts.SSH == nil || bootOpts.SSH.DisableLocalPortForwarding || !bootOpts.SSH.AllowAgentForwarding ||
		!bootOpts.SSH.AllowReversePortForwarding || bootOpts.SSH.Shell != "/bin/zsh" ||
		bootOpts.SSH.WorkDir != "/workspace" {
		t.Fatalf("SSH options mismatch: %+v", bootOpts.SSH)
	}

	// Explicit --run-as-user=0 must be distinguished from omitted (nil).
	zeroOpts, zeroArgv, err := parseFlags([]string{"--run-as-user=0", "--", testTrueCmd}, errW)
	if err != nil {
		t.Fatalf("parseFlags(0): %v", err)
	}
	zeroBoot, err := buildBootOptions(context.Background(), zeroOpts, zeroArgv, nil)
	if err != nil {
		t.Fatalf("buildBootOptions(0): %v", err)
	}
	if zeroBoot.RunAsUser == nil || *zeroBoot.RunAsUser != 0 {
		t.Fatalf("RunAsUser(0) = %v, want non-nil 0", zeroBoot.RunAsUser)
	}
	if zeroBoot.RunAsGroup != nil {
		t.Fatalf("omitted RunAsGroup = %v, want nil", zeroBoot.RunAsGroup)
	}

	// --docker with --run-as-user=1000 must propagate ExpectedSocketUID=1000.
	dockerOpts, dockerArgv, err := parseFlags([]string{"--docker", "--run-as-user=1000", "--", testTrueCmd}, errW)
	if err != nil {
		t.Fatalf("parseFlags(--docker --run-as-user=1000): %v", err)
	}
	dockerBoot, err := buildBootOptions(context.Background(), dockerOpts, dockerArgv, nil)
	if err != nil {
		t.Fatalf("buildBootOptions(--docker): %v", err)
	}
	if dockerBoot.Docker == nil ||
		dockerBoot.Docker.ExpectedSocketUID == nil ||
		*dockerBoot.Docker.ExpectedSocketUID != 1000 {
		t.Fatalf("Docker.ExpectedSocketUID = %+v, want 1000", dockerBoot.Docker)
	}
}

func TestRunRejectsInvalidV09Flags(t *testing.T) {
	badInvocations := [][]string{
		{"--run-as-user=-1", "--", testTrueCmd},
		{"--run-as-user=4294967295", "--", testTrueCmd},
		{"--run-as-group=4294967295", "--", testTrueCmd},
		{"--run-as-group=4294967296", "--", testTrueCmd},
		{"--run-as-user=abc", "--", testTrueCmd},
		{"--supplemental-groups=100,abc", "--", testTrueCmd},
		{"--supplemental-groups=-5", "--", testTrueCmd},
		{"--supplemental-groups=4294967295", "--", testTrueCmd},
		{"--supplemental-groups=100,,200", "--", testTrueCmd},
		{"--post-create-cmd=not-json", "--", testTrueCmd},
		{"--post-create-cmd=[]", "--", testTrueCmd},
		{`--post-start-cmd=[""]`, "--", testTrueCmd},
		{"--check-idle=-1m"},
		{"--check-idle=-1ns", "--noop"},
	}
	for _, args := range badInvocations {
		code, stdout, stderr := captureStdio(t, args)
		if code != 1 {
			t.Errorf("run(%v) = %d, want 1 (stdout=%q stderr=%q)", args, code, stdout, stderr)
		}
	}

	// Negative --check-idle must exit 1 with a flag error and never fall through to Boot.
	code, stdout, stderr := captureStdio(t, []string{"--check-idle=-5s", "--", testTrueCmd})
	if code != 1 || stdout != "" || !strings.Contains(stderr, "--check-idle") {
		t.Fatalf("run(--check-idle=-5s) = (code=%d, stdout=%q, stderr=%q), want (1, \"\", --check-idle error)",
			code, stdout, stderr)
	}
}

func TestSyncFlagHelpAndDevboxStateDirDefault(t *testing.T) {
	// --sync help text must reference syncfs(2), not sync(2).
	code, _, stderr := captureStdio(t, []string{"--help"})
	if code != 1 {
		t.Fatalf("run(--help) = %d, want 1", code)
	}
	if !strings.Contains(stderr, "syncfs(2)") {
		t.Fatalf("--help output missing syncfs(2):\n%s", stderr)
	}
	if strings.Contains(stderr, "with sync(2)") {
		t.Fatalf("--help output still mentions sync(2):\n%s", stderr)
	}

	// DEVBOX_STATE_DIR overrides default --state-path for boot, --diagnostics, and --check-idle.
	stateDir := t.TempDir()
	t.Setenv(initroot.EnvStateDir, stateDir)
	wantStatePath := filepath.Join(stateDir, initroot.DefaultRuntimeStateFile)

	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = errR.Close()
		_ = errW.Close()
	}()
	opts, _, err := parseFlags([]string{"--", testTrueCmd}, errW)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if opts.statePath != wantStatePath {
		t.Fatalf("default statePath with DEVBOX_STATE_DIR = %q, want %q", opts.statePath, wantStatePath)
	}

	now := time.Now().UTC().Truncate(time.Second)
	raw, err := json.Marshal(initroot.RuntimeState{
		StartedAt:    now.Add(-time.Hour),
		LastActiveAt: now.Add(-10 * time.Minute),
		LastActiveBy: testActiveBySSH,
		OOMKills:     2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wantStatePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := captureStdio(t, []string{flagDiagnostics})
	if code != 0 {
		t.Fatalf("run(--diagnostics) = %d, want 0; stderr=%s", code, stderr)
	}
	var diag initroot.RuntimeState
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &diag); err != nil {
		t.Fatalf("unmarshal diagnostics: %v", err)
	}
	if diag.OOMKills != 2 {
		t.Fatalf("diagnostics OOMKills = %d, want 2 (from DEVBOX_STATE_DIR)", diag.OOMKills)
	}

	code, stdout, stderr = captureStdio(t, []string{"--check-idle=5m"})
	if code != 0 {
		t.Fatalf("run(--check-idle) = %d, want 0; stderr=%s", code, stderr)
	}
	var idle initroot.IdleCheckResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &idle); err != nil {
		t.Fatalf("unmarshal check-idle: %v", err)
	}
	if idle.Active || idle.Reason != "idle" || idle.OOMKills != 2 {
		t.Fatalf("check-idle with DEVBOX_STATE_DIR = %+v, want idle with OOMKills=2", idle)
	}
}

func TestParseFlagsLocalPortForwardingDisabled(t *testing.T) {
	t.Parallel()

	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = errR.Close()
		_ = errW.Close()
	}()

	opts, argv, err := parseFlags([]string{
		"--ssh-listen=:2222",
		"--ssh-allow-local-port-forwarding=false",
		"--", testTrueCmd,
	}, errW)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	bootOpts, err := buildBootOptions(context.Background(), opts, argv, nil)
	if err != nil {
		t.Fatalf("buildBootOptions: %v", err)
	}
	if bootOpts.SSH == nil || !bootOpts.SSH.DisableLocalPortForwarding {
		t.Fatalf("expected DisableLocalPortForwarding=true, got %+v", bootOpts.SSH)
	}
}
