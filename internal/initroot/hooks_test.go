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
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/scclabs/devbox/internal/sshhost"
)

const (
	testWorkDir         = "/workspace"
	testShellBin        = "/bin/sh"
	testTrueBin         = "/bin/true"
	testHomeKey         = "HOME"
	testLDPreloadPrefix = "LD_PRELOAD="
)

func TestSanitizeEnvAndNonRootHome(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"LD_PRELOAD=/tmp/evil.so",
		"LD_AUDIT=/tmp/audit.so",
		"LD_LIBRARY_PATH=/tmp/lib",
		"CUDA_VISIBLE_DEVICES=0",
		"HOME=" + defaultRootHome,
	}
	sanitized := SanitizeEnv(in)
	for _, forbidden := range []string{testLDPreloadPrefix, "LD_AUDIT=", "LD_LIBRARY_PATH="} {
		for _, entry := range sanitized {
			if strings.HasPrefix(entry, forbidden) {
				t.Fatalf("forbidden variable %q survived SanitizeEnv: %v", entry, sanitized)
			}
		}
	}
	if !slices.Contains(sanitized, "PATH=/usr/bin") || !slices.Contains(sanitized, "CUDA_VISIBLE_DEVICES=0") {
		t.Fatalf("SanitizeEnv dropped safe variables: %v", sanitized)
	}

	// Root or nil RunAsUser leaves HOME=/root untouched.
	rootUID := int64(0)
	if got := ApplyNonRootHomeEnv(sanitized, nil, testWorkDir); lastEnvValue(got, testHomeKey) != defaultRootHome {
		t.Fatalf("nil RunAsUser changed HOME: %v", got)
	}
	if got := ApplyNonRootHomeEnv(sanitized, &rootUID, testWorkDir); lastEnvValue(got, testHomeKey) != defaultRootHome {
		t.Fatalf("UID 0 changed HOME: %v", got)
	}

	// Unknown non-root UID replaces /root with WorkDir, or /tmp when WorkDir is empty.
	nonRoot := int64(999992)
	withWD := ApplyNonRootHomeEnv(sanitized, &nonRoot, testWorkDir)
	if got := lastEnvValue(withWD, testHomeKey); got != testWorkDir {
		t.Fatalf("non-root HOME with WorkDir = %q, want %s", got, testWorkDir)
	}
	withoutWD := ApplyNonRootHomeEnv(sanitized, &nonRoot, "")
	if got := lastEnvValue(withoutWD, testHomeKey); got != fallbackTmpHome {
		t.Fatalf("non-root HOME without WorkDir = %q, want %s", got, fallbackTmpHome)
	}

	// Explicit non-root HOME is preserved.
	explicit := ApplyNonRootHomeEnv([]string{"HOME=/home/dev"}, &nonRoot, testWorkDir)
	if got := lastEnvValue(explicit, testHomeKey); got != "/home/dev" {
		t.Fatalf("explicit non-root HOME = %q, want /home/dev", got)
	}
}

func TestBootLifecycleHooksOrderingMarkerAndEnvSanitization(t *testing.T) {
	dir := t.TempDir()
	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "state", ".post-create-done")
	logFile := filepath.Join(dir, "events.log")

	baseEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"LD_PRELOAD=/tmp/pwn.so",
		"LD_AUDIT=/tmp/audit.so",
		"LD_LIBRARY_PATH=/tmp/badlib",
		"SAFE_FLAG=yes",
	}

	bootOnce := func() (int, error, Command) {
		var gotCmd Command
		code, err := Boot(BootOptions{
			Root:             DefaultRootDisk,
			WorkDir:          workDir,
			PostCreateMarker: marker,
			HookTimeout:      5 * time.Second,
			PostCreateCommand: []string{
				testShellBin, "-c",
				`printf "create:%s:%s:%s\n" "$(pwd -P)" "${LD_PRELOAD:-clean}" "${SAFE_FLAG:-}" >> "$1"`,
				"sh", logFile,
			},
			PostStartCommand: []string{
				testShellBin, "-c",
				`printf "start:%s:%s\n" "${LD_LIBRARY_PATH:-clean}" "${LD_AUDIT:-clean}" >> "$1"`,
				"sh", logFile,
			},
			Command:      Command{Path: testTrueBin, Env: baseEnv},
			VerifyRootFn: func(string) error { return nil },
			Starter: func(cmd Command) (Process, error) {
				gotCmd = cmd
				p := newFakeProcess()
				p.exits <- 0
				return p, nil
			},
			SyncFn: func() error { return nil },
		})
		return code, err, gotCmd
	}

	// First boot runs postCreateCommand then postStartCommand, and writes marker.
	code, err, cmd := bootOnce()
	if err != nil || code != 0 {
		t.Fatalf("first Boot() = (%d, %v), want (0, nil)", code, err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("expected post-create marker %s after first boot: %v", marker, statErr)
	}
	if cmd.Dir != workDir {
		t.Fatalf("managed Command.Dir = %q, want %q", cmd.Dir, workDir)
	}
	for _, entry := range cmd.Env {
		if strings.HasPrefix(entry, testLDPreloadPrefix) ||
			strings.HasPrefix(entry, "LD_AUDIT=") ||
			strings.HasPrefix(entry, "LD_LIBRARY_PATH=") {
			t.Fatalf("forbidden dynamic loader var leaked to managed command: %q", entry)
		}
	}

	// Second boot skips postCreateCommand (marker exists) but runs postStartCommand.
	code, err, _ = bootOnce()
	if err != nil || code != 0 {
		t.Fatalf("second Boot() = (%d, %v), want (0, nil)", code, err)
	}

	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read events log: %v", err)
	}
	realWorkDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	wantLines := []string{
		"create:" + realWorkDir + ":clean:yes",
		"start:clean:clean",
		"start:clean:clean",
	}
	if !slices.Equal(lines, wantLines) {
		t.Fatalf("hook execution log = %q, want %q", lines, wantLines)
	}
}

func TestBootPostCreateFailureIsFailVisibleWithoutMarker(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, ".post-create-done")
	postStartRan := false
	commandStarted := false

	code, err := Boot(BootOptions{
		Root:              DefaultRootDisk,
		PostCreateMarker:  marker,
		PostCreateCommand: []string{testShellBin, "-c", "exit 42"},
		PostStartCommand:  []string{testShellBin, "-c", "true"},
		HookRunner: func(ctx context.Context, cmd Command) error {
			if len(cmd.Args) >= 2 && cmd.Args[1] == "true" {
				postStartRan = true
				return nil
			}
			return runHookCommand(ctx, "postCreateCommand", cmd, 5*time.Second)
		},
		Command:      Command{Path: testTrueBin},
		VerifyRootFn: func(string) error { return nil },
		Starter: func(Command) (Process, error) {
			commandStarted = true
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error { return nil },
	})
	if err == nil || code != 1 {
		t.Fatalf("Boot(failing postCreate) = (%d, %v), want (1, error)", code, err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("marker %s must not be created when postCreateCommand fails", marker)
	}
	if postStartRan {
		t.Fatal("postStartCommand must not run after postCreateCommand fails")
	}
	if commandStarted {
		t.Fatal("managed command must not start after postCreateCommand fails")
	}
}

func TestBootPostStartFailureAndTimeout(t *testing.T) {
	started := false
	code, err := Boot(BootOptions{
		Root:             DefaultRootDisk,
		PostStartCommand: []string{testShellBin, "-c", "exit 7"},
		Command:          Command{Path: testTrueBin},
		VerifyRootFn:     func(string) error { return nil },
		Starter: func(Command) (Process, error) {
			started = true
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error { return nil },
	})
	if err == nil || code != 1 {
		t.Fatalf("Boot(failing postStart) = (%d, %v), want (1, error)", code, err)
	}
	if started {
		t.Fatal("managed command must not start when postStartCommand fails")
	}

	// Timeout enforcement kills the hook process group promptly.
	start := time.Now()
	code, err = Boot(BootOptions{
		Root:             DefaultRootDisk,
		HookTimeout:      150 * time.Millisecond,
		PostStartCommand: []string{testShellBin, "-c", "sleep 30"},
		Command:          Command{Path: testTrueBin},
		VerifyRootFn:     func(string) error { return nil },
		Starter: func(Command) (Process, error) {
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error { return nil },
	})
	elapsed := time.Since(start)
	if err == nil || code != 1 || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Boot(timed-out postStart) = (%d, %v), want (1, timeout error)", code, err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("timed-out hook took %s, expected prompt process-group kill", elapsed)
	}
}

func TestBootPropagatesWorkDirCredentialsAndSSHFlags(t *testing.T) {
	dir := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	hostKey := filepath.Join(dir, "host_key")
	if err := os.WriteFile(hostKey, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	authKeys := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(authKeys, ssh.MarshalAuthorizedKey(sshPub), 0o600); err != nil {
		t.Fatal(err)
	}

	uid := int64(1000)
	gid := int64(1000)
	groups := []int64{100, 200}
	workDir := filepath.Join(dir, "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var gotCmd Command
	served := make(chan sshhost.Config, 1)
	code, err := Boot(BootOptions{
		Root:               DefaultRootDisk,
		WorkDir:            workDir,
		RunAsUser:          &uid,
		RunAsGroup:         &gid,
		SupplementalGroups: groups,
		Command: Command{
			Path: "true",
			Env:  []string{"PATH=/usr/bin", "HOME=" + defaultRootHome, "LD_PRELOAD=/bad.so"},
		},
		VerifyRootFn: func(string) error { return nil },
		Starter: func(cmd Command) (Process, error) {
			gotCmd = cmd
			p := newFakeProcess()
			go func() {
				time.Sleep(20 * time.Millisecond)
				p.exits <- 0
			}()
			return p, nil
		},
		SyncFn: func() error { return nil },
		SSH: &SSHOptions{
			Listen:                     "127.0.0.1:0",
			HostKeyPath:                hostKey,
			AuthorizedKeysPath:         authKeys,
			Shell:                      "/bin/zsh",
			AllowAgentForwarding:       true,
			AllowReversePortForwarding: true,
			Serve: func(ctx context.Context, cfg sshhost.Config) error {
				served <- cfg
				<-ctx.Done()
				return nil
			},
		},
	})
	if err != nil || code != 0 {
		t.Fatalf("Boot() = (%d, %v), want (0, nil)", code, err)
	}
	if gotCmd.Dir != workDir || gotCmd.RunAsUser == nil || *gotCmd.RunAsUser != uid ||
		gotCmd.RunAsGroup == nil || *gotCmd.RunAsGroup != gid || !slices.Equal(gotCmd.SupplementalGroups, groups) {
		t.Fatalf("managed Command did not receive WorkDir/credentials: %+v", gotCmd)
	}

	select {
	case cfg := <-served:
		if cfg.WorkDir != workDir || cfg.Shell != "/bin/zsh" ||
			!cfg.AllowAgentForwarding || !cfg.AllowReversePortForwarding {
			t.Fatalf("SSH config missing expected v0.9.0 fields: %+v", cfg)
		}
		if cfg.RunAsUser == nil || *cfg.RunAsUser != uid || cfg.RunAsGroup == nil || *cfg.RunAsGroup != gid ||
			!slices.Equal(cfg.SupplementalGroups, groups) {
			t.Fatalf("SSH config missing credentials: %+v", cfg)
		}
		if len(cfg.SFTPCommand) == 0 || cfg.SFTPCommand[0] != "/proc/self/exe" {
			t.Fatalf("SSH config SFTPCommand = %v, want /proc/self/exe helper for non-root SFTP", cfg.SFTPCommand)
		}
		for _, entry := range cfg.Env {
			if strings.HasPrefix(entry, testLDPreloadPrefix) {
				t.Fatalf("LD_PRELOAD leaked to SSH env: %v", cfg.Env)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("SSH Serve was not called")
	}

	// Invalid credential bounds fail fast before starting anything.
	neg := int64(-1)
	if code, err := Boot(BootOptions{
		Root:         DefaultRootDisk,
		RunAsUser:    &neg,
		VerifyRootFn: func(string) error { return nil },
	}); err == nil || code != 1 {
		t.Fatalf("Boot(negative RunAsUser) = (%d, %v), want (1, error)", code, err)
	}
	tooBig := int64(math.MaxUint32) + 1
	if err := validateCredentialIDs(nil, &tooBig, nil); err == nil {
		t.Fatal("expected error for runAsGroup > MaxUint32")
	}
}
