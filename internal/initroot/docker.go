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
	"strings"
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

	dataMount := opts.DataMountPath
	if dataMount == "" {
		dataMount = DefaultDockerDataMount
	}
	if err := verifyDataMountStripped(dataMount, opts.MountInfoPath); err != nil {
		return err
	}

	sockPath := filepath.Join(mountDir, "docker.sock")
	fi, err := os.Stat(sockPath)
	if err != nil {
		return fmt.Errorf("docker-nri did not mount %s (%w); refusing to start without Docker support", sockPath, err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("docker-nri path %s is not a unix socket (mode %s)", sockPath, fi.Mode())
	}

	profilePath := opts.ProfilePath
	if profilePath == "" {
		profilePath = defaultDockerProfilePath
	}
	binDir := filepath.Join(mountDir, "bin")
	profileScript := fmt.Sprintf(`# Managed by devbox-init; excluded from DevBoxCommit.
if [ -d %q ]; then
  case ":${PATH}:" in
    *:%s:*) ;;
    *) export PATH="%s:${PATH}" ;;
  esac
fi
if [ -S %q ] && [ -z "${DOCKER_HOST:-}" ]; then
  export DOCKER_HOST="unix://%s"
fi
`, binDir, binDir, binDir, sockPath, sockPath)

	if mkErr := os.MkdirAll(filepath.Dir(profilePath), 0o755); mkErr == nil {
		_ = os.WriteFile(profilePath, []byte(profileScript), 0o644)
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

func verifyDataMountStripped(dataMount, customMountInfo string) error {
	target := path.Clean(dataMount)
	mountInfo := customMountInfo
	explicit := mountInfo != ""
	if !explicit {
		mountInfo = "/proc/self/mountinfo"
	}
	f, err := os.Open(mountInfo)
	if err != nil {
		if !explicit && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", mountInfo, err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 32*1024), 512*1024)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 5 && fields[4] == target {
			return fmt.Errorf(
				"docker-nri did not strip %s (still mounted inside container); refusing to start with exposed raw Docker volume",
				target)
		}
	}
	return scanner.Err()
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
