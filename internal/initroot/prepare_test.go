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
	"math"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/scclabs/devbox/internal/sshhost"
)

func TestBootFailsClosedWhenOverlayNotIntercepted(t *testing.T) {
	started := false
	code, err := Boot(BootOptions{
		Root:      DefaultRootDisk,
		StatePath: filepath.Join(t.TempDir(), "state.json"),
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
		StatePath:    filepath.Join(t.TempDir(), "state.json"),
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

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval symlinks for temp dir: %v", err)
	}
	return dir
}

func TestBootStartsSSH(t *testing.T) {
	dir := realTempDir(t)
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
		StatePath:    filepath.Join(dir, "state.json"),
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
		if cfg.AuthorizedKeysPath != authKeys {
			t.Fatalf("SSH AuthorizedKeysPath = %q, want %q", cfg.AuthorizedKeysPath, authKeys)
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
	origFchown := fchownEntry
	origOwnerUID := fileOwnerUID
	origLookup := lookupUserID
	t.Cleanup(func() {
		currentEUID = origEUID
		lchownEntry = origLchown
		fchownEntry = origFchown
		fileOwnerUID = origOwnerUID
		lookupUserID = origLookup
	})

	var calls []testChownCall
	euid := 0
	ownerUID := uint32(0)
	currentEUID = func() int { return euid }
	lookupUserID = func(string) (*user.User, error) { return nil, errors.New("not found") }
	lchownEntry = func(path string, uid, gid int) error {
		t.Errorf("unexpected path-based lchownEntry(%q, %d, %d); expected FD-based fchownEntry", path, uid, gid)
		return nil
	}
	fchownEntry = func(fd int, path string, uid, gid int) error {
		if runtime.GOOS != "windows" && fd < 0 {
			t.Errorf("fchownEntry(%q, %d, %d) received invalid fd=%d", path, uid, gid, fd)
		}
		calls = append(calls, testChownCall{path: path, uid: uid, gid: gid})
		return nil
	}
	fileOwnerUID = func(os.FileInfo) (uint32, bool) { return ownerUID, true }
	return &calls, &ownerUID, &euid
}

func TestEnsureNonRootWorkDirCreationAndOwnership(t *testing.T) {
	calls, ownerUID, _ := stubWorkDirSyscalls(t)
	base := realTempDir(t)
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
	base := realTempDir(t)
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
		"/etc/cron.d",
		"/usr/local/work",
		"/var/spool/work",
		"/root/.ssh",
		"/bin/sub",
		"/sbin/sub",
		"/lib/sub",
		"/lib64/sub",
		"/opt/app",
		"/boot/grub",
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
	origFchown := fchownEntry
	origOwnerUID := fileOwnerUID
	origLookup := lookupUserID
	t.Cleanup(func() {
		runtimeDirPath = origDir
		currentEUID = origEUID
		lchownEntry = origLchown
		fchownEntry = origFchown
		fileOwnerUID = origOwnerUID
		lookupUserID = origLookup
	})

	dir := realTempDir(t)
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
	lookupUserID = func(string) (*user.User, error) { return nil, errors.New("not found") }
	lchownEntry = func(path string, _, _ int) error {
		if path == rtDir {
			events = append(events, "harden")
		}
		return nil
	}
	fchownEntry = func(fd int, path string, uid, gid int) error {
		if runtime.GOOS != "windows" && fd < 0 {
			t.Errorf("fchownEntry(%q) received invalid fd=%d", path, fd)
		}
		if path == workDir && uid == 1000 && gid == 2000 {
			events = append(events, "workdir")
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

func TestEnsureNonRootWorkDirRejectsSymlinkAncestor(t *testing.T) {
	calls, ownerUID, _ := stubWorkDirSyscalls(t)
	base := realTempDir(t)
	uid := new(int64(1000))
	*ownerUID = 0

	victimRoot := filepath.Join(base, "victim-sys")
	existingEmpty := filepath.Join(victimRoot, "existing-empty")
	if err := os.MkdirAll(existingEmpty, 0o755); err != nil {
		t.Fatal(err)
	}

	workspace := filepath.Join(base, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	linkSub := filepath.Join(workspace, "sub")
	if err := os.Symlink(victimRoot, linkSub); err != nil {
		t.Fatal(err)
	}

	// 1. Missing subdir through symlink ancestor must NEVER create or chown inside victimRoot.
	err := ensureNonRootWorkDir(filepath.Join(linkSub, "created-via-link"), uid, nil)
	if !errors.Is(err, errSymlinkBlocked) {
		t.Fatalf("ensureNonRootWorkDir(symlink ancestor missing) err = %v, want errSymlinkBlocked", err)
	}
	if _, statErr := os.Lstat(filepath.Join(victimRoot, "created-via-link")); !os.IsNotExist(statErr) {
		t.Fatalf("directory created inside symlink ancestor target: err=%v", statErr)
	}

	// 2. Existing empty root-owned subdir through symlink ancestor must NEVER be chowned.
	err = ensureNonRootWorkDir(filepath.Join(linkSub, "existing-empty"), uid, nil)
	if !errors.Is(err, errSymlinkBlocked) {
		t.Fatalf("ensureNonRootWorkDir(symlink ancestor existing) err = %v, want errSymlinkBlocked", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("symlink ancestor caused lchown calls: %+v", *calls)
	}
}

func TestBootAppliesNoNewPrivsAndHardensStateDirIgnoringEROFS(t *testing.T) {
	origDir := runtimeDirPath
	origEUID := currentEUID
	origLchown := lchownEntry
	origNoNewPrivs := noNewPrivsFn
	t.Cleanup(func() {
		runtimeDirPath = origDir
		currentEUID = origEUID
		lchownEntry = origLchown
		noNewPrivsFn = origNoNewPrivs
	})

	dir := realTempDir(t)
	rtDir := filepath.Join(dir, "run-ro")
	stateDir := filepath.Join(dir, "run-state")
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvStateDir, stateDir)

	var (
		nnpUIDs []int64
		logged  []string
		chowned []string
	)
	runtimeDirPath = rtDir
	currentEUID = func() int { return 0 }
	lchownEntry = func(path string, _, _ int) error {
		chowned = append(chowned, path)
		if path == rtDir {
			return syscall.EROFS
		}
		return nil
	}
	noNewPrivsFn = func(runAsUser *int64) error {
		if runAsUser != nil {
			nnpUIDs = append(nnpUIDs, *runAsUser)
		}
		return nil
	}

	uid := int64(1000)
	code, err := Boot(BootOptions{
		Root:         DefaultRootDisk,
		StatePath:    filepath.Join(stateDir, "state.json"),
		RunAsUser:    &uid,
		Command:      Command{Path: testTrueBin},
		VerifyRootFn: func(string) error { return nil },
		Starter: func(Command) (Process, error) {
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error { return nil },
		Logf: func(msg string, kv ...any) {
			logged = append(logged, FormatMessage(msg, kv...))
		},
	})
	if err != nil || code != 0 {
		t.Fatalf("Boot() = (%d, %v), want (0, nil)", code, err)
	}
	if !slices.Equal(nnpUIDs, []int64{1000}) {
		t.Fatalf("noNewPrivsFn called with %v, want [1000]", nnpUIDs)
	}
	if !slices.Contains(chowned, stateDir) {
		t.Fatalf("expected DEVBOX_STATE_DIR %s to be hardened; chowned=%v", stateDir, chowned)
	}
	for _, line := range logged {
		if strings.Contains(line, "Could not chown runtime path") {
			t.Fatalf("EROFS on read-only runtime dir should not log error: %s", line)
		}
	}

	// Failing noNewPrivsFn must fail closed before starting the managed command.
	noNewPrivsFn = func(*int64) error { return errors.New("prctl denied") }
	started := false
	code, err = Boot(BootOptions{
		Root:         DefaultRootDisk,
		StatePath:    filepath.Join(stateDir, "state-fail.json"),
		RunAsUser:    &uid,
		Command:      Command{Path: testTrueBin},
		VerifyRootFn: func(string) error { return nil },
		Starter: func(Command) (Process, error) {
			started = true
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error { return nil },
	})
	if err == nil || code != 1 || started {
		t.Fatalf("Boot(noNewPrivs error) = (%d, %v, started=%v), want (1, err, false)", code, err, started)
	}
}

func TestEnsureNonRootWorkDirPasswdGIDAndBounds(t *testing.T) {
	calls, _, _ := stubWorkDirSyscalls(t)
	base := realTempDir(t)

	// 1. When runAsGroup is nil, passwd primary GID is used (aligned with proc_linux/cred_linux).
	lookupUserID = func(uid string) (*user.User, error) {
		if uid == "1000" {
			return &user.User{Uid: "1000", Gid: "2345"}, nil
		}
		return nil, errors.New("not found")
	}
	wdPasswd := filepath.Join(base, "passwd-gid-wd")
	if err := ensureNonRootWorkDir(wdPasswd, new(int64(1000)), nil); err != nil {
		t.Fatalf("ensureNonRootWorkDir(passwd gid): %v", err)
	}
	want := []testChownCall{{path: wdPasswd, uid: 1000, gid: 2345}}
	if !slices.Equal(*calls, want) {
		t.Fatalf("fchown calls = %+v, want %+v", *calls, want)
	}

	// 2. Corrupt passwd GID == MaxUint32 falls back safely to uid (never 0 or MaxUint32).
	*calls = nil
	lookupUserID = func(string) (*user.User, error) {
		return &user.User{Uid: "1000", Gid: "4294967295"}, nil
	}
	wdFallback := filepath.Join(base, "corrupt-gid-wd")
	if err := ensureNonRootWorkDir(wdFallback, new(int64(1000)), nil); err != nil {
		t.Fatalf("ensureNonRootWorkDir(corrupt passwd gid): %v", err)
	}
	want = []testChownCall{{path: wdFallback, uid: 1000, gid: 1000}}
	if !slices.Equal(*calls, want) {
		t.Fatalf("fchown fallback calls = %+v, want %+v", *calls, want)
	}

	// 3. MaxUint32 UID/GID fails closed without touching the filesystem.
	*calls = nil
	maxID := int64(math.MaxUint32)
	if err := ensureNonRootWorkDir(filepath.Join(base, "bad-uid"), &maxID, nil); err == nil {
		t.Fatal("ensureNonRootWorkDir(uid=MaxUint32) succeeded, want error")
	}
	if err := ensureNonRootWorkDir(filepath.Join(base, "bad-gid"), new(int64(1000)), &maxID); err == nil {
		t.Fatal("ensureNonRootWorkDir(gid=MaxUint32) succeeded, want error")
	}
	if len(*calls) != 0 {
		t.Fatalf("out-of-range IDs unexpectedly invoked fchown: %+v", *calls)
	}
}

func TestBootNoNewPrivsIncludesSSHRunAsUserAndHonorsContextCancellation(t *testing.T) {
	origNoNewPrivs := noNewPrivsFn
	t.Cleanup(func() { noNewPrivsFn = origNoNewPrivs })

	var gotNNP *int64
	noNewPrivsFn = func(u *int64) error {
		gotNNP = u
		return nil
	}

	// 1. Pre-cancelled bootCtx MUST NOT launch opts.Starter (fixes lost-SIGTERM race)
	// and SSH.RunAsUser must still propagate to noNewPrivsFn even when BootOptions.RunAsUser is nil.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	sshUID := int64(1001)
	started := false
	code, err := Boot(BootOptions{
		Context:      preCtx,
		Root:         DefaultRootDisk,
		StatePath:    filepath.Join(t.TempDir(), "pre-cancel-state.json"),
		Command:      Command{Path: testTrueBin},
		VerifyRootFn: func(string) error { return nil },
		SSH:          &SSHOptions{RunAsUser: &sshUID},
		Starter: func(Command) (Process, error) {
			started = true
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error { return nil },
	})
	if err == nil || !errors.Is(err, context.Canceled) || code != 1 {
		t.Fatalf("Boot(pre-cancelled ctx) = (%d, %v), want (1, context.Canceled)", code, err)
	}
	if started {
		t.Fatal("Boot(pre-cancelled ctx) started managed command despite cancelled context")
	}
	if gotNNP == nil || *gotNNP != 1001 {
		t.Fatalf("noNewPrivsFn received %v, want SSH.RunAsUser=1001", gotNNP)
	}

	// 2. Cancelling opts.Context while managed command is running forwards SIGTERM via RunContext.
	ctx, cancel := context.WithCancel(context.Background())
	child := newFakeProcess()
	childStarted := make(chan struct{})
	resCh := make(chan runResult, 1)
	go func() {
		c, bootErr := Boot(BootOptions{
			Context:      ctx,
			Root:         DefaultRootDisk,
			StatePath:    filepath.Join(t.TempDir(), "cancel-running-state.json"),
			GracePeriod:  2 * time.Second,
			Command:      Command{Path: testSleepBin},
			VerifyRootFn: func(string) error { return nil },
			Starter: func(Command) (Process, error) {
				close(childStarted)
				return child, nil
			},
			SyncFn: func() error { return nil },
		})
		resCh <- runResult{code: c, err: bootErr}
	}()

	select {
	case <-childStarted:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("managed command did not start")
	}

	cancel()
	deadline := time.Now().Add(3 * time.Second)
	for !containsSignal(child.signals(), syscall.SIGTERM) {
		if time.Now().After(deadline) {
			t.Fatal("Boot context cancellation did not forward SIGTERM via RunContext")
		}
		time.Sleep(5 * time.Millisecond)
	}
	child.exits <- 143
	got := waitResult(t, resCh)
	if got.err != nil || got.code != 143 {
		t.Fatalf("Boot(cancelled running) = (%d, %v), want (143, nil)", got.code, got.err)
	}
}
