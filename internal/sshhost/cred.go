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

package sshhost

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

var sessionLookupID = user.LookupId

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

// resolveSessionEnv constructs the deduplicated child process environment for
// an SSH or SFTP session, adjusting HOME/USER/LOGNAME for non-root UIDs,
// applying client PTY TERM, and injecting SSH_AUTH_SOCK when agent forwarding
// is active. Keys are deduplicated last-write-wins preserving order so both
// glibc getenv() and Go os.Getenv() observe the winning values.
func resolveSessionEnv(baseEnv []string, spec sessionSpec, cfg Config) []string {
	env := make([]string, 0, len(baseEnv)+8)
	env = append(env,
		"TERM="+termOrDefault(""),
		"USER="+spec.user,
		"LOGNAME="+spec.user,
		"HOME="+defaultRootHome,
	)
	env = append(env, baseEnv...)

	if spec.term != "" {
		env = append(env, "TERM="+spec.term)
	}

	if cfg.RunAsUser != nil && *cfg.RunAsUser > 0 {
		acct, _ := sessionLookupID(strconv.FormatInt(*cfg.RunAsUser, 10))
		currentHome := lastEnvValue(env, "HOME")
		if currentHome == "" || currentHome == defaultRootHome {
			nonRootHome := fallbackTmpHome
			switch {
			case acct != nil && acct.HomeDir != "" && acct.HomeDir != defaultRootHome:
				nonRootHome = acct.HomeDir
			case cfg.WorkDir != "":
				nonRootHome = cfg.WorkDir
			}
			env = append(env, "HOME="+nonRootHome)
		}
		var resolvedUser string
		switch {
		case acct != nil && acct.Username != "":
			resolvedUser = acct.Username
		case spec.user != "" && spec.user != "root":
			resolvedUser = spec.user
		}
		if resolvedUser != "" {
			env = append(env, "USER="+resolvedUser, "LOGNAME="+resolvedUser)
		}
	}

	if spec.agentSock != "" {
		env = append(env, "SSH_AUTH_SOCK="+spec.agentSock)
	}
	return dedupeEnv(env)
}

// dedupeEnv removes duplicate environment keys using last-write-wins semantics
// while preserving the relative order of first appearance.
func dedupeEnv(env []string) []string {
	out := make([]string, 0, len(env))
	positions := make(map[string]int, len(env))
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		if pos, exists := positions[key]; exists {
			out[pos] = entry
			continue
		}
		positions[key] = len(out)
		out = append(out, entry)
	}
	return out
}

func lastEnvValue(env []string, key string) string {
	prefix := key + "="
	var val string
	for _, entry := range env {
		if after, found := strings.CutPrefix(entry, prefix); found {
			val = after
		}
	}
	return val
}

// resolveWorkDir resolves the directory a session starts in: the configured
// WorkDir when it exists as a directory, then the last HOME entry in env when
// it exists, and "" otherwise so the inherited directory stands.
func resolveWorkDir(preferred string, env []string) string {
	return resolveWorkDirForConfig(Config{WorkDir: preferred}, env)
}

// resolveWorkDirForConfig resolves the starting directory verified against the
// session's target credential (RunAsUser/RunAsGroup/SupplementalGroups) so a
// root PID 1 with CAP_DAC_OVERRIDE never sets cmd.Dir to a directory that the
// dropped non-root child cannot chdir into.
func resolveWorkDirForConfig(cfg Config, env []string) string {
	if isAccessibleDirForConfig(cfg.WorkDir, cfg) {
		return cfg.WorkDir
	}
	home := lastEnvValue(env, "HOME")
	if isAccessibleDirForConfig(home, cfg) {
		return home
	}
	if cfg.RunAsUser != nil && *cfg.RunAsUser > 0 && isAccessibleDirForConfig(fallbackTmpHome, cfg) {
		return fallbackTmpHome
	}
	return ""
}

func isAccessibleDir(dir string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}
