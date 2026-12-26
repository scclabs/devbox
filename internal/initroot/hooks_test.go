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
	testWorkDir            = "/workspace"
	testShellBin           = "/bin/sh"
	testTrueBin            = "/bin/true"
	testTrueCmd            = "true"
	testPathEnv            = "PATH=/usr/bin"
	testLDPreloadPrefix    = "LD_PRELOAD="
	testLDAuditPrefix      = "LD_AUDIT="
	testLDOriginPathPrefix = "LD_ORIGIN_PATH="
	testGconvPathPrefix    = "GCONV_PATH="
	testLDLibraryPathEnv   = "LD_LIBRARY_PATH=/usr/local/cuda/lib64"
)

func TestSanitizeEnvAndNonRootHome(t *testing.T) {
	in := []string{
		testPathEnv,
		"LD_PRELOAD=/tmp/evil.so",
		"LD_AUDIT=/tmp/audit.so",
		"LD_ORIGIN_PATH=/tmp/origin",
		"GCONV_PATH=/tmp/gconv",
		testLDLibraryPathEnv,
		"CUDA_VISIBLE_DEVICES=0",
		"HOME=" + defaultRootHome,
	}
	sanitized := SanitizeEnv(in)
	for _, forbidden := range []string{
		testLDPreloadPrefix,
		testLDAuditPrefix,
		testLDOriginPathPrefix,
		testGconvPathPrefix,
	} {
		for _, entry := range sanitized {
			if strings.HasPrefix(entry, forbidden) {
				t.Fatalf("forbidden variable %q survived SanitizeEnv: %v", entry, sanitized)
			}
		}
	}
	for _, kept := range []string{testPathEnv, testLDLibraryPathEnv, "CUDA_VISIBLE_DEVICES=0"} {
		if !slices.Contains(sanitized, kept) {
			t.Fatalf("SanitizeEnv dropped safe variable %q: %v", kept, sanitized)
		}
	}

	// Root or nil RunAsUser leaves HOME=/root untouched.
	rootUID := int64(0)
	if got := ApplyNonRootHomeEnv(sanitized, nil, testWorkDir); lastHomeEnv(got) != defaultRootHome {
		t.Fatalf("nil RunAsUser changed HOME: %v", got)
	}
	if got := ApplyNonRootHomeEnv(sanitized, &rootUID, testWorkDir); lastHomeEnv(got) != defaultRootHome {
		t.Fatalf("UID 0 changed HOME: %v", got)
	}

	// Unknown non-root UID replaces /root with WorkDir, or /tmp when WorkDir is empty.
	nonRoot := int64(999992)
	withWD := ApplyNonRootHomeEnv(sanitized, &nonRoot, testWorkDir)
	if got := lastHomeEnv(withWD); got != testWorkDir {
		t.Fatalf("non-root HOME with WorkDir = %q, want %s", got, testWorkDir)
	}
	withoutWD := ApplyNonRootHomeEnv(sanitized, &nonRoot, "")
	if got := lastHomeEnv(withoutWD); got != fallbackTmpHome {
		t.Fatalf("non-root HOME without WorkDir = %q, want %s", got, fallbackTmpHome)
	}

	// Explicit non-root HOME is preserved.
	explicit := ApplyNonRootHomeEnv([]string{"HOME=/home/dev"}, &nonRoot, testWorkDir)
	if got := lastHomeEnv(explicit); got != "/home/dev" {
		t.Fatalf("explicit non-root HOME = %q, want /home/dev", got)
	}
}

func TestBootLifecycleHooksOrderingMarkerAndEnvSanitization(t *testing.T) {
	dir := realTempDir(t)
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
		testLDLibraryPathEnv,
		"SAFE_FLAG=yes",
	}

	bootOnce := func() (int, Command, error) {
		var gotCmd Command
		code, err := Boot(BootOptions{
			Root:             DefaultRootDisk,
			StatePath:        filepath.Join(dir, "state.json"),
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
				`printf "start:%s:%s\n" "${LD_PRELOAD:-clean}" "${LD_AUDIT:-clean}" >> "$1"`,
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
		return code, gotCmd, err
	}

	// First boot runs postCreateCommand then postStartCommand, and writes marker.
	code, cmd, err := bootOnce()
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
			strings.HasPrefix(entry, testLDAuditPrefix) {
			t.Fatalf("forbidden dynamic loader var leaked to managed command: %q", entry)
		}
	}
	if !slices.Contains(cmd.Env, testLDLibraryPathEnv) {
		t.Fatalf("LD_LIBRARY_PATH was stripped from managed command env: %v", cmd.Env)
	}

	// Second boot skips postCreateCommand (marker exists) but runs postStartCommand.
	code, _, err = bootOnce()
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
	dir := realTempDir(t)
	marker := filepath.Join(dir, ".post-create-done")
	postStartRan := false
	commandStarted := false

	code, err := Boot(BootOptions{
		Root:              DefaultRootDisk,
		StatePath:         filepath.Join(dir, "state.json"),
		PostCreateMarker:  marker,
		PostCreateCommand: []string{testShellBin, "-c", "exit 42"},
		PostStartCommand:  []string{testShellBin, "-c", testTrueCmd},
		HookRunner: func(ctx context.Context, cmd Command) error {
			if len(cmd.Args) >= 2 && cmd.Args[1] == testTrueCmd {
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
	statePath := filepath.Join(t.TempDir(), "state.json")
	started := false
	code, err := Boot(BootOptions{
		Root:             DefaultRootDisk,
		StatePath:        statePath,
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
		StatePath:        statePath,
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

func stageTestSSHKeys(t *testing.T) (string, string) {
	t.Helper()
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
	return hostKey, authKeys
}

func assertPropagatedSSHConfig(t *testing.T, cfg sshhost.Config, want BootOptions) {
	t.Helper()
	if cfg.WorkDir != want.WorkDir || cfg.Shell != want.SSH.Shell ||
		!cfg.AllowAgentForwarding || !cfg.AllowReversePortForwarding {
		t.Fatalf("SSH config missing expected v0.9.0 fields: %+v", cfg)
	}
	if cfg.RunAsUser == nil || *cfg.RunAsUser != *want.RunAsUser ||
		cfg.RunAsGroup == nil || *cfg.RunAsGroup != *want.RunAsGroup ||
		!slices.Equal(cfg.SupplementalGroups, want.SupplementalGroups) {
		t.Fatalf("SSH config missing credentials: %+v", cfg)
	}
	if len(cfg.SFTPCommand) == 0 || cfg.SFTPCommand[0] != "/proc/self/exe" {
		t.Fatalf("SSH config SFTPCommand = %v, want /proc/self/exe helper for non-root SFTP", cfg.SFTPCommand)
	}
	for _, entry := range cfg.Env {
		if strings.HasPrefix(entry, testLDPreloadPrefix) || strings.HasPrefix(entry, testLDAuditPrefix) {
			t.Fatalf("forbidden dynamic loader var leaked to SSH env: %v", cfg.Env)
		}
	}
	if !slices.Contains(cfg.Env, testLDLibraryPathEnv) {
		t.Fatalf("LD_LIBRARY_PATH missing from SSH env: %v", cfg.Env)
	}
}

func TestBootPropagatesWorkDirCredentialsAndSSHFlags(t *testing.T) {
	hostKey, authKeys := stageTestSSHKeys(t)
	uid := int64(1000)
	gid := int64(1000)
	groups := []int64{100, 200}
	workDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var (
		gotCmd  Command
		hookEnv []string
	)
	served := make(chan sshhost.Config, 1)
	bootOpts := BootOptions{
		Root:               DefaultRootDisk,
		StatePath:          filepath.Join(t.TempDir(), "state.json"),
		WorkDir:            workDir,
		RunAsUser:          &uid,
		RunAsGroup:         &gid,
		SupplementalGroups: groups,
		PostStartCommand:   []string{testTrueBin},
		HookRunner: func(_ context.Context, cmd Command) error {
			hookEnv = slices.Clone(cmd.Env)
			return nil
		},
		Command: Command{
			Path: testTrueCmd,
			Env: []string{
				testPathEnv,
				"HOME=" + defaultRootHome,
				"LD_PRELOAD=/bad.so",
				"LD_AUDIT=/bad-audit.so",
				testLDLibraryPathEnv,
			},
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
	}
	code, err := Boot(bootOpts)
	if err != nil || code != 0 {
		t.Fatalf("Boot() = (%d, %v), want (0, nil)", code, err)
	}
	if gotCmd.Dir != workDir || gotCmd.RunAsUser == nil || *gotCmd.RunAsUser != uid ||
		gotCmd.RunAsGroup == nil || *gotCmd.RunAsGroup != gid || !slices.Equal(gotCmd.SupplementalGroups, groups) {
		t.Fatalf("managed Command did not receive WorkDir/credentials: %+v", gotCmd)
	}
	if !slices.Contains(hookEnv, testLDLibraryPathEnv) {
		t.Fatalf("LD_LIBRARY_PATH missing from lifecycle hook env: %v", hookEnv)
	}
	if !slices.Contains(gotCmd.Env, testLDLibraryPathEnv) {
		t.Fatalf("LD_LIBRARY_PATH missing from managed command env: %v", gotCmd.Env)
	}

	select {
	case cfg := <-served:
		assertPropagatedSSHConfig(t, cfg, bootOpts)
	case <-time.After(time.Second):
		t.Fatal("SSH Serve was not called")
	}
}

func TestBootRejectsInvalidCredentialBounds(t *testing.T) {
	// Invalid credential bounds fail fast before starting anything.
	if code, err := Boot(BootOptions{
		Root:         DefaultRootDisk,
		StatePath:    filepath.Join(t.TempDir(), "state.json"),
		RunAsUser:    new(int64(-1)),
		VerifyRootFn: func(string) error { return nil },
	}); err == nil || code != 1 {
		t.Fatalf("Boot(negative RunAsUser) = (%d, %v), want (1, error)", code, err)
	}
	maxID := int64(math.MaxUint32)
	if code, err := Boot(BootOptions{
		Root:         DefaultRootDisk,
		StatePath:    filepath.Join(t.TempDir(), "state.json"),
		RunAsUser:    &maxID,
		VerifyRootFn: func(string) error { return nil },
	}); err == nil || code != 1 {
		t.Fatalf("Boot(MaxUint32 RunAsUser) = (%d, %v), want (1, error)", code, err)
	}
	if err := validateCredentialIDs(&maxID, nil, nil); err == nil {
		t.Fatal("expected error for runAsUser == MaxUint32")
	}
	if err := validateCredentialIDs(nil, &maxID, nil); err == nil {
		t.Fatal("expected error for runAsGroup == MaxUint32")
	}
	if err := validateCredentialIDs(nil, nil, []int64{maxID}); err == nil {
		t.Fatal("expected error for supplemental group == MaxUint32")
	}
	if err := validateCredentialIDs(nil, new(int64(math.MaxUint32)+1), nil); err == nil {
		t.Fatal("expected error for runAsGroup > MaxUint32")
	}
}

func TestWriteMarkerAtomicRejectsSymlinkParentAndTarget(t *testing.T) {
	dir := realTempDir(t)

	// 1. Symlink parent dir must fail closed and leave victim dir untouched.
	victimDir := filepath.Join(dir, "victim-dir")
	if err := os.MkdirAll(victimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "marker-dir-link")
	if err := os.Symlink(victimDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := writeMarkerAtomic(filepath.Join(linkDir, ".post-create-done")); err == nil {
		t.Fatal("writeMarkerAtomic(symlink parent) succeeded, want error")
	}
	if _, statErr := os.Lstat(filepath.Join(victimDir, ".post-create-done")); !os.IsNotExist(statErr) {
		t.Fatalf("marker created inside symlink parent target: err=%v", statErr)
	}

	// 2. Symlink at marker target itself must fail closed and leave victim file untouched.
	victimFile := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victimFile, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkMarker := filepath.Join(dir, ".post-create-done")
	if err := os.Symlink(victimFile, linkMarker); err != nil {
		t.Fatal(err)
	}
	if err := writeMarkerAtomic(linkMarker); err == nil {
		t.Fatal("writeMarkerAtomic(symlink marker) succeeded, want error")
	}
	if raw, err := os.ReadFile(victimFile); err != nil || string(raw) != "untouched" {
		t.Fatalf("victim file modified through symlink marker: %q err=%v", string(raw), err)
	}

	// 3. runLifecycleHooks also refuses a symlink marker rather than skipping postCreateCommand.
	if err := runLifecycleHooks(context.Background(), BootOptions{
		PostCreateCommand: []string{testTrueBin},
		PostCreateMarker:  linkMarker,
	}); err == nil {
		t.Fatal("runLifecycleHooks accepted symlink post-create marker")
	}
}

func TestApplyDockerEnvDefaults(t *testing.T) {
	got := ApplyDockerEnvDefaults([]string{"PATH=/usr/local/bin:/usr/bin"}, DefaultDockerMount)
	var pathVal, hostVal string
	for _, kv := range got {
		if after, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVal = after
		}
		if after, ok := strings.CutPrefix(kv, "DOCKER_HOST="); ok {
			hostVal = after
		}
	}
	if !strings.Contains(pathVal, DefaultDockerMount+"/bin") {
		t.Fatalf("PATH = %q, expected %s/bin appended", pathVal, DefaultDockerMount)
	}
	wantHost := "unix://" + DefaultDockerMount + "/docker.sock"
	if hostVal != wantHost {
		t.Fatalf("DOCKER_HOST = %q, want %q", hostVal, wantHost)
	}

	// Explicit DOCKER_HOST must never be overwritten.
	explicit := ApplyDockerEnvDefaults([]string{"DOCKER_HOST=tcp://127.0.0.1:2375"}, DefaultDockerMount)
	for _, kv := range explicit {
		if kv == "DOCKER_HOST="+wantHost {
			t.Fatalf("ApplyDockerEnvDefaults overwrote explicit DOCKER_HOST: %v", explicit)
		}
	}
}

func TestBootHonorsSignalDuringHooksAndFlushesRootFS(t *testing.T) {
	sigCh := make(chan os.Signal, 1)
	synced := false
	commandStarted := false

	code, err := Boot(BootOptions{
		Root:             DefaultRootDisk,
		StatePath:        filepath.Join(t.TempDir(), "state.json"),
		PostStartCommand: []string{testTrueBin},
		Signals:          sigCh,
		HookRunner: func(ctx context.Context, _ Command) error {
			// Simulate SIGTERM arriving right as the lifecycle hook completes
			// and wait until the signal relay observes it before returning nil.
			sigCh <- os.Interrupt
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
				t.Error("timed out waiting for boot signal relay to cancel hook context")
			}
			return nil
		},
		Command:      Command{Path: testTrueBin},
		VerifyRootFn: func(string) error { return nil },
		Starter: func(Command) (Process, error) {
			commandStarted = true
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error {
			synced = true
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Boot(signal during hook) error = %v, want nil", err)
	}
	if code <= 128 {
		t.Fatalf("Boot(signal during hook) exit code = %d, want 128+sig", code)
	}
	if commandStarted {
		t.Fatal("managed command must not start after shutdown signal arrived during hooks")
	}
	if !synced {
		t.Fatal("expected SyncFn to flush dirty pages when shutdown signal arrived during hooks")
	}
}
