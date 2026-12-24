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
		env = setEnvIfMissing(env, "KUBERNETES_SERVICE_HOST", host)
		env = setEnvIfMissing(env, "KUBERNETES_SERVICE_PORT", port)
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
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", errSymlinkBlocked, target)
	}
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".kubeconfig-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o444); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if currentEUID() == 0 {
		_ = lchownEntry(tmpPath, 0, 0)
	}
	if err := os.Rename(tmpPath, target); err != nil {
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

func hasUnsafeKubeconfigChars(s string) bool {
	for _, r := range s {
		if r <= 0x20 || r == 0x7f || r == '"' || r == '\'' || r == '\\' {
			return true
		}
	}
	return false
}
