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
	"bufio"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
)

const (
	// DefaultDockerMount is the container directory where host-side docker-nri
	// mounts the per-Pod docker.sock, static docker CLI, and CLI plugins.
	DefaultDockerMount = "/run/devbox-docker"
	// DefaultDockerDataMount is the temporary mountPath for the persistent
	// <name>-docker PVC; docker-nri adopts it on the host and strips it from
	// the container mount table before start.
	DefaultDockerDataMount = "/mnt/.devbox-docker"

	defaultDockerProfilePath = "/etc/profile.d/zz-devbox-docker.sh"
	defaultVarRunDockerSock  = "/var/run/docker.sock"
)

// DockerOptions configures fail-closed verification and shell setup for
// in-container Docker support backed by host-side docker-nri.
type DockerOptions struct {
	// MountDir is the directory mounted by docker-nri (defaults to DefaultDockerMount).
	MountDir string
	// DataMountPath is the raw persistent Docker PVC path that must be stripped
	// by docker-nri before container start (defaults to DefaultDockerDataMount).
	DataMountPath string
	// MountInfoPath overrides /proc/self/mountinfo in tests.
	MountInfoPath string
	// ProfilePath overrides /etc/profile.d/zz-devbox-docker.sh in tests.
	ProfilePath string
	// LegacySocketPath overrides /var/run/docker.sock in tests.
	LegacySocketPath string
	// ExpectedSocketUID overrides the required socket owner UID (defaults to 0 when euid == 0).
	ExpectedSocketUID *uint32
}

// SetupDocker verifies fail-closed that docker-nri mounted docker.sock into
// MountDir and stripped any raw persistent data-mount PVC, writes a guarded
// /etc/profile.d script for login shells (su - / bash -l), and creates a
// best-effort /var/run/docker.sock convenience symlink for clients that ignore DOCKER_HOST.
func SetupDocker(opts DockerOptions) error {
	mountDir := opts.MountDir
	if mountDir == "" {
		mountDir = DefaultDockerMount
	}
	if !filepath.IsAbs(mountDir) {
		return fmt.Errorf("docker mount path %q must be absolute", mountDir)
	}
	if strings.ContainsAny(mountDir, "\r\n\x00$`\"'\\;&|<>() \t*?[]{}!#") {
		return fmt.Errorf("docker mount path %q contains disallowed characters", mountDir)
	}

	dataMount := opts.DataMountPath
	if dataMount == "" {
		dataMount = DefaultDockerDataMount
	}
	if err := verifyDockerMountSafety(mountDir, dataMount, opts.MountInfoPath); err != nil {
		return err
	}

	sockPath := filepath.Join(mountDir, "docker.sock")
	fi, err := os.Lstat(sockPath)
	if err != nil {
		return fmt.Errorf("docker-nri did not mount %s (%w); refusing to start without Docker support", sockPath, err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("docker-nri path %s is not a unix socket (mode %s)", sockPath, fi.Mode())
	}
	perm := fi.Mode().Perm()
	if perm != 0o600 && perm != 0o660 {
		return fmt.Errorf("docker-nri socket %s has unsafe mode %#o (require 0600 or 0660); refusing to start", sockPath, perm)
	}
	if err := verifySocketOwner(sockPath, fi, opts.ExpectedSocketUID); err != nil {
		return err
	}

	profilePath := opts.ProfilePath
	if profilePath == "" {
		profilePath = defaultDockerProfilePath
	}
	binDir := filepath.Join(mountDir, "bin")
	quotedBin := shellSingleQuote(binDir)
	quotedSock := shellSingleQuote(sockPath)
	quotedHost := shellSingleQuote("unix://" + sockPath)
	profileScript := fmt.Sprintf(`# Managed by devbox-init; excluded from DevBoxCommit.
if [ -d %s ]; then
  case ":${PATH}:" in
    *:%s:*) ;;
    *) export PATH=%s:"${PATH}" ;;
  esac
fi
if [ -S %s ] && [ -w %s ] && [ -z "${DOCKER_HOST:-}" ]; then
  export DOCKER_HOST=%s
fi
`, quotedBin, quotedBin, quotedBin, quotedSock, quotedSock, quotedHost)

	if err := writeFileAtomicNoFollow(profilePath, []byte(profileScript), 0o644, false); err != nil {
		if errors.Is(err, errSymlinkBlocked) {
			return fmt.Errorf("write docker profile %s: %w", profilePath, err)
		}
	}

	legacySock := opts.LegacySocketPath
	if legacySock == "" {
		legacySock = defaultVarRunDockerSock
	}
	if legacySock != sockPath {
		ensureDockerSocketSymlink(sockPath, legacySock)
	}
	return nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type mountRecord struct {
	mountPoint string
	vfsOptions []string
}

func verifyDockerMountSafety(mountDir, dataMount, customMountInfo string) error {
	cleanMount := path.Clean(mountDir)
	cleanData := path.Clean(dataMount)
	mountInfo := customMountInfo
	explicit := mountInfo != ""
	if !explicit {
		mountInfo = "/proc/self/mountinfo"
	}
	f, err := os.Open(mountInfo)
	if err != nil {
		if !explicit && runtime.GOOS != "linux" && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", mountInfo, err)
	}
	defer func() { _ = f.Close() }()

	var mounts []mountRecord
	hasMountDirEntry := false
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 32*1024), 512*1024)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 6 {
			continue
		}
		mp := path.Clean(strings.ReplaceAll(fields[4], `\040`, " "))
		if mp == cleanData {
			return fmt.Errorf(
				"docker-nri did not strip %s (still mounted inside container); refusing to start with exposed raw Docker volume",
				cleanData)
		}
		opts := strings.Split(fields[5], ",")
		mounts = append(mounts, mountRecord{mountPoint: mp, vfsOptions: opts})
		if mp == cleanMount || strings.HasPrefix(mp, cleanMount+"/") {
			hasMountDirEntry = true
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if !hasMountDirEntry {
		return fmt.Errorf(
			"docker-nri did not mount %s in %s; refusing to start without verified Docker mounts",
			cleanMount, mountInfo)
	}
	for _, sub := range []string{"bin", "cli-plugins"} {
		subPath := path.Join(cleanMount, sub)
		rec, ok := deepestCoveringMount(mounts, subPath)
		if !ok || !slices.Contains(rec.vfsOptions, "ro") {
			return fmt.Errorf(
				"docker-nri client mount %s is not read-only in mountinfo; refusing to start with writable shared client binaries",
				subPath)
		}
	}
	return nil
}

func deepestCoveringMount(mounts []mountRecord, target string) (mountRecord, bool) {
	var best mountRecord
	found := false
	for _, m := range mounts {
		if m.mountPoint == target || m.mountPoint == "/" || strings.HasPrefix(target, m.mountPoint+"/") {
			if !found || len(m.mountPoint) >= len(best.mountPoint) {
				best = m
				found = true
			}
		}
	}
	return best, found
}

func verifySocketOwner(sockPath string, fi os.FileInfo, expectedUIDOverride *uint32) error {
	var wantUID uint32
	checkUID := false
	if expectedUIDOverride != nil {
		wantUID = *expectedUIDOverride
		checkUID = true
	} else if os.Geteuid() == 0 {
		wantUID = 0
		checkUID = true
	}
	if !checkUID {
		return nil
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if st.Uid != wantUID {
		return fmt.Errorf("docker-nri socket %s is owned by uid %d (want %d); refusing to start", sockPath, st.Uid, wantUID)
	}
	return nil
}

func ensureDockerSocketSymlink(targetSock, linkPath string) {
	if info, err := os.Lstat(linkPath); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return
		}
		if dest, readErr := os.Readlink(linkPath); readErr == nil && dest == targetSock {
			return
		}
		_ = os.Remove(linkPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return
	}
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		return
	}
	_ = os.Symlink(targetSock, linkPath)
}
