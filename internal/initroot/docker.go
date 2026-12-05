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
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const (
	// DefaultDockerMount is the container directory where host-side docker-broker
	// mounts the per-Pod docker.sock, static docker CLI, and CLI plugins.
	DefaultDockerMount = "/run/devbox-docker"

	defaultDockerProfilePath = "/etc/profile.d/zz-devbox-docker.sh"
	defaultVarRunDockerSock  = "/var/run/docker.sock"
)

// DockerOptions configures fail-closed verification and shell setup for
// in-container Docker support backed by host-side docker-broker.
type DockerOptions struct {
	// MountDir is the directory mounted by docker-broker (defaults to DefaultDockerMount).
	MountDir string
	// ProfilePath overrides /etc/profile.d/zz-devbox-docker.sh in tests.
	ProfilePath string
	// LegacySocketPath overrides /var/run/docker.sock in tests.
	LegacySocketPath string
}

// SetupDocker verifies fail-closed that docker-broker mounted docker.sock into
// MountDir, writes a guarded /etc/profile.d script for login shells (su - / bash -l),
// and creates a best-effort /var/run/docker.sock convenience symlink for clients
// that ignore DOCKER_HOST.
func SetupDocker(opts DockerOptions) error {
	mountDir := opts.MountDir
	if mountDir == "" {
		mountDir = DefaultDockerMount
	}
	if !filepath.IsAbs(mountDir) {
		return fmt.Errorf("docker mount path %q must be absolute", mountDir)
	}

	sockPath := filepath.Join(mountDir, "docker.sock")
	fi, err := os.Stat(sockPath)
	if err != nil {
		return fmt.Errorf("docker-broker did not mount %s (%w); refusing to start without Docker support", sockPath, err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("docker-broker path %s is not a unix socket (mode %s)", sockPath, fi.Mode())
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
