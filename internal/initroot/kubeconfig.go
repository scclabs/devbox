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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

const (
	// DefaultKubeconfigFileName is the read-only kubeconfig generated inside
	// the DevBox runtime state directory when a projected ServiceAccount token
	// volume is mounted.
	DefaultKubeconfigFileName = "kubeconfig"

	defaultKubernetesServiceHost = "kubernetes.default.svc"
	defaultKubernetesServicePort = "443"
)

var serviceAccountDirPath = "/var/run/secrets/kubernetes.io/serviceaccount"

// SetupInClusterKubeconfig detects a mounted Kubernetes projected
// ServiceAccount volume (/var/run/secrets/kubernetes.io/serviceaccount) and
// writes a read-only kubeconfig referencing tokenFile (so kubelet automatic
// token rotation works seamlessly) into the runtime state directory.
//
// When no ServiceAccount token volume is mounted, env is returned untouched.
func SetupInClusterKubeconfig(env []string, statePath string, logf LogFunc) []string {
	saDir := serviceAccountDirPath
	if saDir == "" {
		return env
	}
	tokenPath := filepath.Join(saDir, "token")
	caPath := filepath.Join(saDir, "ca.crt")
	nsPath := filepath.Join(saDir, "namespace")

	for _, p := range []string{tokenPath, caPath, nsPath} {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			return env
		}
	}

	rawNS, err := os.ReadFile(nsPath)
	if err != nil {
		if logf != nil {
			logf("Could not read mounted ServiceAccount namespace", "path", nsPath, "err", err.Error())
		}
		return env
	}
	namespace := strings.TrimSpace(string(rawNS))
	if namespace == "" || hasUnsafeKubeconfigChars(namespace) {
		if logf != nil {
			logf("Skipping kubeconfig generation due to invalid namespace value", "path", nsPath)
		}
		return env
	}

	host := lastEnvValue(env, "KUBERNETES_SERVICE_HOST")
	port := lastEnvValue(env, "KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" || hasUnsafeKubeconfigChars(host) || hasUnsafeKubeconfigChars(port) {
		host = defaultKubernetesServiceHost
		port = defaultKubernetesServicePort
		env = setEnvValue(env, "KUBERNETES_SERVICE_HOST", host)
		env = setEnvValue(env, "KUBERNETES_SERVICE_PORT", port)
	}
	serverURL := "https://" + net.JoinHostPort(host, port)

	stateDir := resolveKubeconfigStateDir(statePath)
	if stateDir == "" {
		return env
	}
	kubeconfigPath := filepath.Join(stateDir, DefaultKubeconfigFileName)

	content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: in-cluster
  cluster:
    certificate-authority: %q
    server: %q
contexts:
- name: in-cluster
  context:
    cluster: in-cluster
    namespace: %q
    user: devbox-sa
current-context: in-cluster
users:
- name: devbox-sa
  user:
    tokenFile: %q
`, caPath, serverURL, namespace, tokenPath)

	if err := writeReadOnlyStateFile(kubeconfigPath, []byte(content)); err != nil {
		if logf != nil {
			logf("Could not write in-cluster kubeconfig", "path", kubeconfigPath, "err", err.Error())
		}
		return env
	}
	if logf != nil {
		logf("Configured in-cluster kubeconfig", "path", kubeconfigPath, "namespace", namespace, "server", serverURL)
	}
	return setEnvIfMissing(env, "KUBECONFIG", kubeconfigPath)
}

func resolveKubeconfigStateDir(statePath string) string {
	if s := strings.TrimSpace(statePath); s != "" {
		return filepath.Dir(filepath.Clean(s))
	}
	if dir := ResolveStateDir(); dir != "" {
		return dir
	}
	return filepath.Dir(DefaultRuntimeStatePath)
}

func writeReadOnlyStateFile(target string, data []byte) error {
	clean := filepath.Clean(target)
	dir := filepath.Dir(clean)
	base := filepath.Base(clean)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if info, statErr := root.Lstat(base); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", errSymlinkBlocked, clean)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("destination %s is not a regular file", clean)
		}
	} else if !os.IsNotExist(statErr) {
		return statErr
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("generate temp kubeconfig name: %w", err)
	}
	tmpName := ".kubeconfig-" + hex.EncodeToString(rnd[:])
	f, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o444)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpName)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o444); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if currentEUID() == 0 {
		_ = lchownEntry(filepath.Join(dir, tmpName), 0, 0)
	}
	if err := root.Rename(tmpName, base); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func lastEnvValue(env []string, key string) string {
	prefix := key + "="
	var val string
	for _, entry := range env {
		if after, ok := strings.CutPrefix(entry, prefix); ok {
			val = after
		}
	}
	return strings.TrimSpace(val)
}

func setEnvIfMissing(env []string, key, value string) []string {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return env
		}
	}
	return append(env, prefix+value)
}

func setEnvValue(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				out = append(out, prefix+value)
				replaced = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

func hasUnsafeKubeconfigChars(s string) bool {
	for _, r := range s {
		if r <= 0x20 || r == 0x7f || r == '"' || r == '\'' || r == '\\' {
			return true
		}
	}
	return false
}
