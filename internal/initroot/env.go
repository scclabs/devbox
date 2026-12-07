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
	"math"
	"os"
	"os/user"
	"strconv"
	"strings"
)

const (
	defaultRootHome = "/root"
	fallbackTmpHome = "/tmp"
)

// forbiddenDynamicLoaderEnvKeys are dynamic linker preload/audit hooks that
// DevBox forbids so untrusted envFrom ConfigMaps/Secrets cannot inject shared
// objects into managed processes, hooks, or SSH sessions. LD_LIBRARY_PATH is
// preserved because official GPU/accelerator images (CUDA, PyTorch, ROCm,
// Ascend) rely on image-defined library search paths.
var forbiddenDynamicLoaderEnvKeys = map[string]struct{}{
	"LD_PRELOAD": {},
	"LD_AUDIT":   {},
}

// SanitizeEnv returns a copy of env with forbidden dynamic loader variables
// (LD_PRELOAD, LD_AUDIT) removed while preserving LD_LIBRARY_PATH.
func SanitizeEnv(env []string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, hasEq := strings.Cut(entry, "=")
		if !hasEq {
			key = entry
		}
		if _, blocked := forbiddenDynamicLoaderEnvKeys[key]; blocked {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// ApplyNonRootHomeEnv replaces a missing or "/root" HOME entry when runAsUser
// specifies a non-root UID, preferring the user's passwd home directory, then
// workDir, then "/tmp". Explicit non-root HOME values in env are preserved.
func ApplyNonRootHomeEnv(env []string, runAsUser *int64, workDir string) []string {
	if runAsUser == nil || *runAsUser <= 0 {
		return env
	}
	currentHome := lastHomeEnv(env)
	if currentHome != "" && currentHome != defaultRootHome {
		return env
	}
	home := fallbackTmpHome
	if acct, err := user.LookupId(strconv.FormatInt(*runAsUser, 10)); err == nil &&
		acct.HomeDir != "" && acct.HomeDir != defaultRootHome {
		home = acct.HomeDir
	} else if workDir != "" {
		home = workDir
	}
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if k, _, ok := strings.Cut(entry, "="); ok && k == "HOME" {
			continue
		}
		out = append(out, entry)
	}
	return append(out, "HOME="+home)
}

func lastHomeEnv(env []string) string {
	var val string
	for _, entry := range env {
		if after, found := strings.CutPrefix(entry, "HOME="); found {
			val = after
		}
	}
	return val
}

func validateCredentialIDs(runAsUser, runAsGroup *int64, supplementalGroups []int64) error {
	if runAsUser != nil && (*runAsUser < 0 || *runAsUser > math.MaxUint32) {
		return fmt.Errorf("runAsUser %d out of range [0, %d]", *runAsUser, uint64(math.MaxUint32))
	}
	if runAsGroup != nil && (*runAsGroup < 0 || *runAsGroup > math.MaxUint32) {
		return fmt.Errorf("runAsGroup %d out of range [0, %d]", *runAsGroup, uint64(math.MaxUint32))
	}
	for _, g := range supplementalGroups {
		if g < 0 || g > math.MaxUint32 {
			return fmt.Errorf("supplemental group %d out of range [0, %d]", g, uint64(math.MaxUint32))
		}
	}
	return nil
}

func resolveExistingDir(dir string) string {
	if dir == "" {
		return ""
	}
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return dir
	}
	return ""
}
