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
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupDockerFailsClosedWhenSocketMissingOrNotSocket(t *testing.T) {
	dir := t.TempDir()
	if err := SetupDocker(DockerOptions{
		MountDir:         filepath.Join(dir, "missing"),
		ProfilePath:      filepath.Join(dir, "profile.sh"),
		LegacySocketPath: filepath.Join(dir, "docker.sock"),
	}); err == nil || !strings.Contains(err.Error(), "did not mount") {
		t.Fatalf("SetupDocker(missing) = %v, want fail-closed missing socket error", err)
	}

	regFileDir := filepath.Join(dir, "not-a-sock")
	if err := os.MkdirAll(regFileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regFileDir, "docker.sock"), []byte("plain"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetupDocker(DockerOptions{
		MountDir:         regFileDir,
		ProfilePath:      filepath.Join(dir, "profile.sh"),
		LegacySocketPath: filepath.Join(dir, "docker.sock"),
	}); err == nil || !strings.Contains(err.Error(), "not a unix socket") {
		t.Fatalf("SetupDocker(regular file) = %v, want non-socket error", err)
	}
}

func TestSetupDockerFailsClosedWhenRawDataMountExposed(t *testing.T) {
	shortDir, err := os.MkdirTemp("/tmp", "dbx-dm-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })

	mountDir := filepath.Join(shortDir, "m")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(mountDir, "docker.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	fakeMountInfo := filepath.Join(shortDir, "mountinfo")
	const rawLine = "901 899 253:1 / /mnt/.devbox-docker rw,relatime - ext4 /dev/rbd1 rw\n"
	if err := os.WriteFile(fakeMountInfo, []byte(rawLine), 0o600); err != nil {
		t.Fatal(err)
	}

	err = SetupDocker(DockerOptions{
		MountDir:         mountDir,
		MountInfoPath:    fakeMountInfo,
		ProfilePath:      filepath.Join(shortDir, "profile.sh"),
		LegacySocketPath: filepath.Join(shortDir, "docker.sock"),
	})
	if err == nil || !strings.Contains(err.Error(), "did not strip /mnt/.devbox-docker") {
		t.Fatalf("SetupDocker(exposed data-mount) = %v, want fail-closed error", err)
	}
}

func TestSetupDockerWritesProfileAndLegacySymlink(t *testing.T) {
	// Short /tmp prefix stays well within Darwin's 104-byte sockaddr_un limit.
	shortDir, err := os.MkdirTemp("/tmp", "dbx-sock-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })

	mountDir := filepath.Join(shortDir, "m")
	if err := os.MkdirAll(filepath.Join(mountDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(mountDir, "docker.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if err := os.Chmod(sockPath, 0o660); err != nil {
		t.Fatal(err)
	}

	fakeMountInfo := filepath.Join(shortDir, "mountinfo")
	roMountInfo := strings.Join([]string{
		"33467 33554 0:24 /docker-nri/p-1/guest " + mountDir + " rw,nosuid,nodev,noexec,relatime - tmpfs tmpfs rw",
		"33468 33467 8:2 /opt/docker-nri/client/bin " + filepath.Join(mountDir, "bin") + " ro,nosuid,nodev,relatime - ext4 /dev/sda2 rw",
		"33469 33467 8:2 /opt/docker-nri/client/cli-plugins " + filepath.Join(mountDir, "cli-plugins") + " ro,nosuid,nodev,relatime - ext4 /dev/sda2 rw",
	}, "\n") + "\n"
	if err := os.WriteFile(fakeMountInfo, []byte(roMountInfo), 0o600); err != nil {
		t.Fatal(err)
	}

	profilePath := filepath.Join(shortDir, "etc", "profile.d", "zz-devbox-docker.sh")
	legacySock := filepath.Join(shortDir, "var", "run", "docker.sock")
	if err := SetupDocker(DockerOptions{
		MountDir:         mountDir,
		MountInfoPath:    fakeMountInfo,
		ProfilePath:      profilePath,
		LegacySocketPath: legacySock,
	}); err != nil {
		t.Fatalf("SetupDocker() error = %v", err)
	}

	rawProfile, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatalf("read profile script: %v", err)
	}
	script := string(rawProfile)
	if !strings.Contains(script, "if [ -S") || !strings.Contains(script, "[ -w") || !strings.Contains(script, "DOCKER_HOST=") {
		t.Fatalf("profile script missing write-guarded DOCKER_HOST export:\n%s", script)
	}

	dest, err := os.Readlink(legacySock)
	if err != nil {
		t.Fatalf("readlink %s: %v", legacySock, err)
	}
	if dest != sockPath {
		t.Fatalf("legacy symlink = %q, want %q", dest, sockPath)
	}
}

func TestBootFailsClosedWhenDockerSocketMissing(t *testing.T) {
	started := false
	code, err := Boot(BootOptions{
		Root:         DefaultRootDisk,
		VerifyRootFn: func(string) error { return nil },
		Docker: &DockerOptions{
			MountDir: filepath.Join(t.TempDir(), "unmounted-docker"),
		},
		Starter: func(Command) (Process, error) {
			started = true
			p := newFakeProcess()
			p.exits <- 0
			return p, nil
		},
		SyncFn: func() error { return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "docker-nri") {
		t.Fatalf("Boot() err = %v, want docker-nri fail-closed error", err)
	}
	if code != 1 {
		t.Fatalf("Boot() code = %d, want 1", code)
	}
	if started {
		t.Fatal("managed command must not start when Docker fail-closed check fails")
	}
}

func TestSetupDockerFailsClosedOnWorldWritableSocketOrWritableClientMount(t *testing.T) {
	shortDir, err := os.MkdirTemp("/tmp", "dbx-sec-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })

	mountDir := filepath.Join(shortDir, "m")
	if err := os.MkdirAll(filepath.Join(mountDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(mountDir, "docker.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	// 1. M-1 / N-5 regression: 0666, 0664, and 0662 sockets must all fail closed (only 0600/0660 allowed).
	for _, badMode := range []os.FileMode{0o666, 0o664, 0o662} {
		if err := os.Chmod(sockPath, badMode); err != nil {
			t.Fatal(err)
		}
		err = SetupDocker(DockerOptions{
			MountDir:         mountDir,
			ProfilePath:      filepath.Join(shortDir, "profile.sh"),
			LegacySocketPath: filepath.Join(shortDir, "docker.sock"),
		})
		if err == nil || !strings.Contains(err.Error(), "unsafe mode") {
			t.Fatalf("SetupDocker(%#o socket) = %v, want unsafe mode fail-closed error", badMode, err)
		}
	}

	// 1b. N-5 regression: unexpected socket owner UID must fail closed.
	if err := os.Chmod(sockPath, 0o660); err != nil {
		t.Fatal(err)
	}
	wrongUID := uint32(os.Geteuid() + 1)
	err = SetupDocker(DockerOptions{
		MountDir:          mountDir,
		ProfilePath:       filepath.Join(shortDir, "profile.sh"),
		LegacySocketPath:  filepath.Join(shortDir, "docker.sock"),
		ExpectedSocketUID: &wrongUID,
	})
	if err == nil || !strings.Contains(err.Error(), "owned by uid") {
		t.Fatalf("SetupDocker(wrong owner uid) = %v, want owner uid fail-closed error", err)
	}

	// 2. H-2 regression: rw client bin mount must fail closed.
	if err := os.Chmod(sockPath, 0o660); err != nil {
		t.Fatal(err)
	}
	rwMountInfo := filepath.Join(shortDir, "mountinfo-rw")
	rwLines := strings.Join([]string{
		"33467 33554 0:24 /docker-nri/p-1/guest " + mountDir + " rw,nosuid,nodev,relatime - tmpfs tmpfs rw",
		"33468 33467 8:2 /opt/docker-nri/client/bin " + filepath.Join(mountDir, "bin") + " rw,relatime - ext4 /dev/sda2 rw",
		"33469 33467 8:2 /opt/docker-nri/client/cli-plugins " + filepath.Join(mountDir, "cli-plugins") + " ro,relatime - ext4 /dev/sda2 rw",
	}, "\n") + "\n"
	if err := os.WriteFile(rwMountInfo, []byte(rwLines), 0o600); err != nil {
		t.Fatal(err)
	}
	err = SetupDocker(DockerOptions{
		MountDir:         mountDir,
		MountInfoPath:    rwMountInfo,
		ProfilePath:      filepath.Join(shortDir, "profile.sh"),
		LegacySocketPath: filepath.Join(shortDir, "docker.sock"),
	})
	if err == nil || !strings.Contains(err.Error(), "not read-only") {
		t.Fatalf("SetupDocker(rw client mount) = %v, want read-only fail-closed error", err)
	}
}

func TestSetupDockerRejectsShellInjectionMountDir(t *testing.T) {
	shortDir := filepath.Join("/tmp", fmt.Sprintf("dbx-inj-%d", os.Getpid()))
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
	if err := os.MkdirAll(shortDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`/tmp/evil";id;#`,
		"/tmp/$(whoami)",
		"/tmp/`id`",
		"/tmp/dir\necho pwned",
		"/tmp/with space",
	} {
		err := SetupDocker(DockerOptions{
			MountDir:    bad,
			ProfilePath: filepath.Join(shortDir, "profile.sh"),
		})
		if err == nil || !strings.Contains(err.Error(), "disallowed characters") {
			t.Fatalf("SetupDocker(%q) = %v, want disallowed characters error", bad, err)
		}
	}
}
