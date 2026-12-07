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
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/scclabs/devbox/internal/sshhost"
)

func TestBootFailsClosedWhenOverlayNotIntercepted(t *testing.T) {
	started := false
	code, err := Boot(BootOptions{
		Root: DefaultRootDisk,
		VerifyRootFn: func(root string) error {
			return errors.New("overlay-nri did not intercept " + root)
		},
		Starter: func(Command) (Process, error) {
			started = true
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error { return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "overlay-nri") {
		t.Fatalf("Boot() err = %v, want fail-closed error", err)
	}
	if code != 1 {
		t.Fatalf("Boot() code = %d, want 1", code)
	}
	if started {
		t.Fatal("managed command must not start when fail-closed check fails")
	}
}

func TestBootSupervisesCommandAndSyncs(t *testing.T) {
	syncCalls := 0
	var gotCmd Command
	code, err := Boot(BootOptions{
		Root:         DefaultRootDisk,
		GracePeriod:  time.Second,
		Command:      Command{Path: "/bin/sleep", Args: []string{"10"}},
		VerifyRootFn: func(string) error { return nil },
		Starter: func(cmd Command) (Process, error) {
			gotCmd = cmd
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error {
			syncCalls++
			return nil
		},
	})
	if err != nil || code != 0 {
		t.Fatalf("Boot() = (%d, %v), want (0, nil)", code, err)
	}
	if gotCmd.Path != "/bin/sleep" || len(gotCmd.Args) != 1 || gotCmd.Args[0] != "10" {
		t.Fatalf("started command = %+v", gotCmd)
	}
	if syncCalls == 0 {
		t.Fatalf("expected SyncFn to run on exit, got %d calls", syncCalls)
	}
}

func TestBootStartsSSHWithoutWrapper(t *testing.T) {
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

	served := make(chan sshhost.Config, 1)
	code, err := Boot(BootOptions{
		Root:         DefaultRootDisk,
		Command:      Command{Path: testTrueCmd},
		VerifyRootFn: func(string) error { return nil },
		Starter: func(Command) (Process, error) {
			p := newFakeProcess()
			go func() {
				// Let startSSH goroutine invoke Serve before Boot exits.
				time.Sleep(20 * time.Millisecond)
				p.exits <- 0
			}()
			return p, nil
		},
		SyncFn: func() error { return nil },
		SSH: &SSHOptions{
			Listen:             "127.0.0.1:0",
			HostKeyPath:        hostKey,
			AuthorizedKeysPath: authKeys,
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
	select {
	case cfg := <-served:
		if len(cfg.Wrapper) != 0 {
			t.Fatalf("SSH Wrapper = %v, want empty (container has no CAP_SYS_ADMIN)", cfg.Wrapper)
		}
	case <-time.After(time.Second):
		t.Fatal("SSH Serve was not called")
	}
}

func TestBootHardensRuntimeDirWhenRoot(t *testing.T) {
	origDir := runtimeDirPath
	origEUID := currentEUID
	origLchown := lchownEntry
	t.Cleanup(func() {
		runtimeDirPath = origDir
		currentEUID = origEUID
		lchownEntry = origLchown
	})

	dir := t.TempDir()
	binPath := filepath.Join(dir, devboxInitBinaryName)
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, os.ModeSetgid|0o775); err != nil {
		t.Fatal(err)
	}

	type chownCall struct {
		path string
		uid  int
		gid  int
	}
	var calls []chownCall
	runtimeDirPath = dir
	currentEUID = func() int { return 0 }
	lchownEntry = func(path string, uid, gid int) error {
		calls = append(calls, chownCall{path: path, uid: uid, gid: gid})
		return nil
	}

	code, err := Boot(BootOptions{
		Root:         DefaultRootDisk,
		StatePath:    filepath.Join(dir, "boot-state.json"),
		Command:      Command{Path: testTrueBin},
		VerifyRootFn: func(string) error { return nil },
		Starter: func(Command) (Process, error) {
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error { return nil },
	})
	if err != nil || code != 0 {
		t.Fatalf("Boot() = (%d, %v), want (0, nil)", code, err)
	}

	wantCalls := []chownCall{
		{path: dir, uid: 0, gid: 0},
		{path: binPath, uid: 0, gid: 0},
	}
	if !slices.Equal(calls, wantCalls) {
		t.Fatalf("lchown calls = %+v, want %+v", calls, wantCalls)
	}
	for _, target := range []string{dir, binPath} {
		info, statErr := os.Lstat(target)
		if statErr != nil {
			t.Fatalf("lstat %s: %v", target, statErr)
		}
		if got := info.Mode() & (os.ModePerm | os.ModeSetgid); got != 0o755 {
			t.Fatalf("%s mode = %v (%#o), want 0755 without setgid", target, info.Mode(), got)
		}
	}

	// Symlinks inside runtime dir must never be followed.
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(binPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, binPath); err != nil {
		t.Fatal(err)
	}
	calls = nil
	hardenRuntimeDir(nil)
	if !slices.Equal(calls, []chownCall{{path: dir, uid: 0, gid: 0}}) {
		t.Fatalf("symlink devbox-init should be skipped; calls = %+v", calls)
	}
	victimInfo, err := os.Stat(victim)
	if err != nil {
		t.Fatal(err)
	}
	if victimInfo.Mode().Perm() != 0o600 {
		t.Fatalf("symlink target mode changed to %#o, want 0600", victimInfo.Mode().Perm())
	}

	// Non-root execution must skip hardening cleanly.
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	calls = nil
	currentEUID = func() int { return 1000 }
	hardenRuntimeDir(nil)
	if len(calls) != 0 {
		t.Fatalf("non-root hardenRuntimeDir unexpectedly called lchown: %+v", calls)
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o775 {
		t.Fatalf("non-root hardenRuntimeDir altered dir mode to %#o, want 0775", dirInfo.Mode().Perm())
	}
}

type testChownCall struct {
	path string
	uid  int
	gid  int
}

func stubWorkDirSyscalls(t *testing.T) (*[]testChownCall, *uint32, *int) {
	t.Helper()
	origEUID := currentEUID
	origLchown := lchownEntry
	origOwnerUID := fileOwnerUID
	t.Cleanup(func() {
		currentEUID = origEUID
		lchownEntry = origLchown
		fileOwnerUID = origOwnerUID
	})

	var calls []testChownCall
	euid := 0
	ownerUID := uint32(0)
	currentEUID = func() int { return euid }
	lchownEntry = func(path string, uid, gid int) error {
		calls = append(calls, testChownCall{path: path, uid: uid, gid: gid})
		return nil
	}
	fileOwnerUID = func(os.FileInfo) (uint32, bool) { return ownerUID, true }
	return &calls, &ownerUID, &euid
}

func TestEnsureNonRootWorkDirCreationAndOwnership(t *testing.T) {
	calls, ownerUID, _ := stubWorkDirSyscalls(t)
	base := t.TempDir()
	uid := new(int64(1000))
	gid := new(int64(2000))
	gidZero := new(int64(0))

	// Missing directory is created and chowned to uid:uid when runAsGroup is nil.
	missingDefault := filepath.Join(base, "missing-wd", "sub")
	if err := ensureNonRootWorkDir(missingDefault+"/", uid, nil); err != nil {
		t.Fatalf("ensureNonRootWorkDir(missing default gid): %v", err)
	}
	if info, err := os.Lstat(missingDefault); err != nil || !info.IsDir() {
		t.Fatalf("missing workDir not created: info=%v err=%v", info, err)
	}
	want := []testChownCall{{path: missingDefault, uid: 1000, gid: 1000}}
	if !slices.Equal(*calls, want) {
		t.Fatalf("lchown calls = %+v, want %+v", *calls, want)
	}

	// Missing directory honors explicit runAsGroup (including GID 0).
	*calls = nil
	missingExplicit := filepath.Join(base, "nested-wd")
	if err := ensureNonRootWorkDir(missingExplicit, uid, gid); err != nil {
		t.Fatalf("ensureNonRootWorkDir(missing explicit gid): %v", err)
	}
	missingZeroGID := filepath.Join(base, "zero-gid-wd")
	if err := ensureNonRootWorkDir(missingZeroGID, uid, gidZero); err != nil {
		t.Fatalf("ensureNonRootWorkDir(missing gid 0): %v", err)
	}
	want = []testChownCall{
		{path: missingExplicit, uid: 1000, gid: 2000},
		{path: missingZeroGID, uid: 1000, gid: 0},
	}
	if !slices.Equal(*calls, want) {
		t.Fatalf("lchown calls = %+v, want %+v", *calls, want)
	}

	// Existing empty root-owned directory (containerd auto-created WorkingDir) is chowned.
	*calls = nil
	emptyDir := filepath.Join(base, "empty-wd")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	*ownerUID = 0
	if err := ensureNonRootWorkDir(emptyDir, uid, gid); err != nil {
		t.Fatalf("ensureNonRootWorkDir(empty root dir): %v", err)
	}
	want = []testChownCall{{path: emptyDir, uid: 1000, gid: 2000}}
	if !slices.Equal(*calls, want) {
		t.Fatalf("empty root dir calls = %+v, want %+v", *calls, want)
	}

	// Existing empty directory already owned by a non-root UID is left untouched.
	*calls = nil
	*ownerUID = 2000
	if err := ensureNonRootWorkDir(emptyDir, uid, gid); err != nil {
		t.Fatalf("ensureNonRootWorkDir(non-root dir): %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("non-root dir unexpectedly chowned: %+v", *calls)
	}

	// Non-empty root-owned directories (regular file or dotfile) are preserved.
	*ownerUID = 0
	for _, entry := range []string{"README.md", ".gitkeep"} {
		populated := filepath.Join(base, "populated-"+entry)
		if err := os.MkdirAll(populated, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(populated, entry), []byte("populated-content"), 0o644); err != nil {
			t.Fatal(err)
		}
		*calls = nil
		if err := ensureNonRootWorkDir(populated, uid, nil); err != nil {
			t.Fatalf("ensureNonRootWorkDir(%s): %v", populated, err)
		}
		if len(*calls) != 0 {
			t.Fatalf("non-empty dir %s unexpectedly chowned: %+v", populated, *calls)
		}
	}

	// Verify real statOwnerUID works on Unix platforms and handles nil safely.
	if got, ok := statOwnerUID(nil); ok || got != 0 {
		t.Fatalf("statOwnerUID(nil) = (%d, %v), want (0, false)", got, ok)
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		info, err := os.Lstat(base)
		if err != nil {
			t.Fatal(err)
		}
		gotUID, ok := statOwnerUID(info)
		if !ok || gotUID != uint32(os.Getuid()) {
			t.Fatalf("statOwnerUID(%s) = (%d, %v), want (%d, true)", base, gotUID, ok, os.Getuid())
		}
	}
}

func TestEnsureNonRootWorkDirSafetyGuards(t *testing.T) {
	calls, ownerUID, euid := stubWorkDirSyscalls(t)
	base := t.TempDir()
	uid := new(int64(1000))
	*ownerUID = 0

	// Symlink to an empty root-owned directory must never be chowned or followed.
	targetDir := filepath.Join(base, "real-empty")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkDir := filepath.Join(base, "link-wd")
	if err := os.Symlink(targetDir, symlinkDir); err != nil {
		t.Fatal(err)
	}
	if err := ensureNonRootWorkDir(symlinkDir, uid, nil); err != nil {
		t.Fatalf("ensureNonRootWorkDir(symlink): %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("symlink workDir unexpectedly chowned: %+v", *calls)
	}

	// Dangling symlink must never be chowned or replaced.
	danglingLink := filepath.Join(base, "dangling-wd")
	if err := os.Symlink(filepath.Join(base, "does-not-exist"), danglingLink); err != nil {
		t.Fatal(err)
	}
	if err := ensureNonRootWorkDir(danglingLink, uid, nil); err != nil {
		t.Fatalf("ensureNonRootWorkDir(dangling symlink): %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("dangling symlink unexpectedly chowned: %+v", *calls)
	}

	// Regular file at workDir must never be chowned.
	regularFile := filepath.Join(base, "file-wd")
	if err := os.WriteFile(regularFile, []byte("file-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureNonRootWorkDir(regularFile, uid, nil); err != nil {
		t.Fatalf("ensureNonRootWorkDir(regular file): %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("regular file workDir unexpectedly chowned: %+v", *calls)
	}

	// Every protected system directory, uncleaned variant, nested pseudo-fs,
	// and relative path must be rejected.
	for sysDir := range protectedWorkDirPaths {
		if err := ensureNonRootWorkDir(sysDir, uid, nil); err != nil {
			t.Fatalf("ensureNonRootWorkDir(%q): %v", sysDir, err)
		}
	}
	extraBlocked := []string{
		"/etc/",
		"/bin/../etc",
		"//",
		"/proc/self",
		"/sys/fs",
		"/dev/shm",
		"/run/devbox-sub",
		"relative/workdir",
	}
	for _, blocked := range extraBlocked {
		if err := ensureNonRootWorkDir(blocked, uid, nil); err != nil {
			t.Fatalf("ensureNonRootWorkDir(%q): %v", blocked, err)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("protected/relative paths unexpectedly chowned: %+v", *calls)
	}

	// Preconditions: empty workDir, nil/root runAsUser, and non-root EUID skip work.
	missingDir := filepath.Join(base, "should-not-create")
	if err := ensureNonRootWorkDir("", uid, nil); err != nil {
		t.Fatalf("empty workDir error: %v", err)
	}
	if err := ensureNonRootWorkDir(missingDir, nil, nil); err != nil {
		t.Fatalf("nil runAsUser error: %v", err)
	}
	if err := ensureNonRootWorkDir(missingDir, new(int64(0)), nil); err != nil {
		t.Fatalf("root runAsUser error: %v", err)
	}
	*euid = 1000
	if err := ensureNonRootWorkDir(missingDir, uid, nil); err != nil {
		t.Fatalf("non-root EUID error: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("skipped preconditions unexpectedly chowned: %+v", *calls)
	}
	if _, err := os.Lstat(missingDir); !os.IsNotExist(err) {
		t.Fatalf("missing dir %s should not have been created when skipped: err=%v", missingDir, err)
	}
}

func TestBootEnsuresNonRootWorkDirBeforeHooks(t *testing.T) {
	origDir := runtimeDirPath
	origEUID := currentEUID
	origLchown := lchownEntry
	origOwnerUID := fileOwnerUID
	t.Cleanup(func() {
		runtimeDirPath = origDir
		currentEUID = origEUID
		lchownEntry = origLchown
		fileOwnerUID = origOwnerUID
	})

	dir := t.TempDir()
	rtDir := filepath.Join(dir, "runtime-wd")
	workDir := filepath.Join(dir, "boot-wd")
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var events []string
	runtimeDirPath = rtDir
	currentEUID = func() int { return 0 }
	fileOwnerUID = func(os.FileInfo) (uint32, bool) { return 0, true }
	lchownEntry = func(path string, uid, gid int) error {
		switch path {
		case rtDir:
			events = append(events, "harden")
		case workDir:
			if uid == 1000 && gid == 2000 {
				events = append(events, "workdir")
			}
		}
		return nil
	}

	code, err := Boot(BootOptions{
		Root:              DefaultRootDisk,
		WorkDir:           workDir,
		RunAsUser:         new(int64(1000)),
		RunAsGroup:        new(int64(2000)),
		PostCreateMarker:  filepath.Join(dir, ".boot-post-create-done"),
		PostCreateCommand: []string{testTrueBin, "create"},
		PostStartCommand:  []string{testTrueBin, "start"},
		StatePath:         filepath.Join(dir, "boot-workdir-state.json"),
		Command:           Command{Path: testTrueBin},
		VerifyRootFn:      func(string) error { return nil },
		HookRunner: func(_ context.Context, cmd Command) error {
			if len(cmd.Args) > 0 {
				events = append(events, "hook:"+cmd.Args[0])
			}
			return nil
		},
		Starter: func(Command) (Process, error) {
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error { return nil },
	})
	if err != nil || code != 0 {
		t.Fatalf("Boot() = (%d, %v), want (0, nil)", code, err)
	}
	wantEvents := []string{"harden", "workdir", "hook:create", "hook:start"}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("boot event order = %v, want %v", events, wantEvents)
	}
}
