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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSetupInClusterKubeconfigNoMount(t *testing.T) {
	origDir := serviceAccountDirPath
	t.Cleanup(func() { serviceAccountDirPath = origDir })
	serviceAccountDirPath = filepath.Join(t.TempDir(), "missing")

	statePath := filepath.Join(t.TempDir(), "state.json")
	in := []string{"PATH=/usr/bin"}
	out := SetupInClusterKubeconfig(in, statePath, nil)
	if !slices.Equal(out, in) {
		t.Fatalf("expected env untouched when SA mount absent, got %v", out)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(statePath), DefaultKubeconfigFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected no kubeconfig file when SA mount absent, stat err=%v", err)
	}
}

func TestSetupInClusterKubeconfigWritesReadOnlyTokenFileConfig(t *testing.T) {
	saDir := t.TempDir()
	for name, data := range map[string]string{
		"token":     "jwt-token-value",
		"ca.crt":    "-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----\n",
		"namespace": "team-a\n",
	} {
		if err := os.WriteFile(filepath.Join(saDir, name), []byte(data), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	origDir := serviceAccountDirPath
	t.Cleanup(func() { serviceAccountDirPath = origDir })
	serviceAccountDirPath = saDir

	stateDir := t.TempDir()
	statePath := filepath.Join(stateDir, "state.json")
	env := []string{
		"KUBERNETES_SERVICE_HOST=10.96.0.1",
		"KUBERNETES_SERVICE_PORT=443",
	}
	out := SetupInClusterKubeconfig(env, statePath, nil)

	kubeconfigPath := filepath.Join(stateDir, DefaultKubeconfigFileName)
	if !slices.Contains(out, "KUBECONFIG="+kubeconfigPath) {
		t.Fatalf("expected KUBECONFIG=%s in env, got %v", kubeconfigPath, out)
	}
	info, err := os.Stat(kubeconfigPath)
	if err != nil {
		t.Fatalf("stat kubeconfig: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o444 {
		t.Fatalf("expected mode 0444, got %o", mode)
	}
	raw, err := os.ReadFile(kubeconfigPath)
	if err != nil {
		t.Fatalf("read kubeconfig: %v", err)
	}
	got := string(raw)
	for _, want := range []string{
		`server: "https://10.96.0.1:443"`,
		`namespace: "team-a"`,
		`tokenFile: "` + filepath.Join(saDir, "token") + `"`,
		`certificate-authority: "` + filepath.Join(saDir, "ca.crt") + `"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected kubeconfig to contain %q, got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "jwt-token-value") {
		t.Fatalf("kubeconfig must reference tokenFile rather than inlining the JWT")
	}
}

func TestSetupInClusterKubeconfigIPv6AndFallbackAndUserOverride(t *testing.T) {
	saDir := t.TempDir()
	for name, data := range map[string]string{
		"token":     "tok",
		"ca.crt":    "ca",
		"namespace": "team-v6",
	} {
		if err := os.WriteFile(filepath.Join(saDir, name), []byte(data), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	origDir := serviceAccountDirPath
	t.Cleanup(func() { serviceAccountDirPath = origDir })
	serviceAccountDirPath = saDir

	// 1. IPv6 host + explicit user KUBECONFIG override.
	stateDir := t.TempDir()
	envV6 := []string{
		"KUBERNETES_SERVICE_HOST=fd00::1",
		"KUBERNETES_SERVICE_PORT=6443",
		"KUBECONFIG=/custom/kubeconfig",
	}
	outV6 := SetupInClusterKubeconfig(envV6, filepath.Join(stateDir, "state.json"), nil)
	if !slices.Contains(outV6, "KUBECONFIG=/custom/kubeconfig") {
		t.Fatalf("expected user KUBECONFIG to be preserved, got %v", outV6)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, DefaultKubeconfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `server: "https://[fd00::1]:6443"`) {
		t.Fatalf("expected IPv6 bracketed server URL, got:\n%s", string(raw))
	}

	// 2. Missing KUBERNETES_SERVICE_HOST falls back to kubernetes.default.svc:443.
	stateDir2 := t.TempDir()
	outFallback := SetupInClusterKubeconfig([]string{"PATH=/bin"}, filepath.Join(stateDir2, "state.json"), nil)
	if !slices.Contains(outFallback, "KUBERNETES_SERVICE_HOST=kubernetes.default.svc") ||
		!slices.Contains(outFallback, "KUBERNETES_SERVICE_PORT=443") {
		t.Fatalf("expected fallback KUBERNETES_SERVICE_HOST/PORT env vars, got %v", outFallback)
	}
	raw2, err := os.ReadFile(filepath.Join(stateDir2, DefaultKubeconfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw2), `server: "https://kubernetes.default.svc:443"`) {
		t.Fatalf("expected fallback server URL, got:\n%s", string(raw2))
	}

	// 3. Refuses to overwrite a symlink target.
	stateDir3 := t.TempDir()
	victim := filepath.Join(stateDir3, "victim")
	_ = os.WriteFile(victim, []byte("keep"), 0o600)
	_ = os.Symlink(victim, filepath.Join(stateDir3, DefaultKubeconfigFileName))
	outSym := SetupInClusterKubeconfig([]string{"PATH=/bin"}, filepath.Join(stateDir3, "state.json"), nil)
	if slices.Contains(outSym, "KUBECONFIG="+filepath.Join(stateDir3, DefaultKubeconfigFileName)) {
		t.Fatalf("expected KUBECONFIG not to be set when symlink write fails, got %v", outSym)
	}
	gotVictim, _ := os.ReadFile(victim)
	if string(gotVictim) != "keep" {
		t.Fatalf("symlink target was modified: %q", string(gotVictim))
	}

	// 4. Creates missing state parent directory and replaces empty/unsafe KUBERNETES_SERVICE_HOST/PORT.
	nestedStateDir := filepath.Join(t.TempDir(), "nested", "state")
	outRepair := SetupInClusterKubeconfig([]string{
		"KUBERNETES_SERVICE_HOST=",
		"KUBERNETES_SERVICE_PORT=bad\nport",
	}, filepath.Join(nestedStateDir, "state.json"), nil)
	if !slices.Contains(outRepair, "KUBERNETES_SERVICE_HOST=kubernetes.default.svc") ||
		!slices.Contains(outRepair, "KUBERNETES_SERVICE_PORT=443") {
		t.Fatalf("expected repaired KUBERNETES_SERVICE_HOST/PORT, got %v", outRepair)
	}
	if _, err := os.Stat(filepath.Join(nestedStateDir, DefaultKubeconfigFileName)); err != nil {
		t.Fatalf("expected kubeconfig written inside newly created nested state dir: %v", err)
	}
}
