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
	maxCredentialID = math.MaxUint32 - 1
)

// forbiddenDynamicLoaderEnvKeys are dynamic linker and glibc module-loading
// hooks that DevBox strips so untrusted envFrom ConfigMaps/Secrets cannot
// inject shared objects into managed processes, hooks, or SSH sessions.
// LD_LIBRARY_PATH is explicitly preserved because official GPU/accelerator
// images (CUDA, NCCL, PyTorch, ROCm, Ascend) rely on image-defined library
// search paths.
var forbiddenDynamicLoaderEnvKeys = map[string]struct{}{
	"LD_PRELOAD":        {},
	"LD_AUDIT":          {},
	"LD_ORIGIN_PATH":    {},
	"LD_DEBUG_OUTPUT":   {},
	"LD_PROFILE":        {},
	"LD_PROFILE_OUTPUT": {},
	"GLIBC_TUNABLES":    {},
	"GCONV_PATH":        {},
	"HOSTALIASES":       {},
	"NLSPATH":           {},
}

// SanitizeEnv returns a copy of env with all forbidden dynamic loader and
// glibc module-loading variables (LD_PRELOAD, LD_AUDIT, LD_ORIGIN_PATH,
// LD_DEBUG_OUTPUT, LD_PROFILE, LD_PROFILE_OUTPUT, GLIBC_TUNABLES, GCONV_PATH,
// HOSTALIASES, NLSPATH) removed while preserving LD_LIBRARY_PATH for CUDA/NCCL workloads.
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
	if runAsUser != nil && (*runAsUser < 0 || *runAsUser > maxCredentialID) {
		return fmt.Errorf("runAsUser %d out of range [0, %d]", *runAsUser, uint64(maxCredentialID))
	}
	if runAsGroup != nil && (*runAsGroup < 0 || *runAsGroup > maxCredentialID) {
		return fmt.Errorf("runAsGroup %d out of range [0, %d]", *runAsGroup, uint64(maxCredentialID))
	}
	for _, g := range supplementalGroups {
		if g < 0 || g > maxCredentialID {
			return fmt.Errorf("supplemental group %d out of range [0, %d]", g, uint64(maxCredentialID))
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
