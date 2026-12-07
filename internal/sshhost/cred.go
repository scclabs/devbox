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
)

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

// resolveSessionEnv constructs the child process environment for an SSH or SFTP
// session, adjusting HOME/USER for non-root UIDs and injecting SSH_AUTH_SOCK
// when agent forwarding is active.
func resolveSessionEnv(baseEnv []string, spec sessionSpec, cfg Config) []string {
	env := make([]string, 0, len(baseEnv)+8)
	env = append(env,
		"TERM="+termOrDefault(spec.term),
		"USER="+spec.user,
		"LOGNAME="+spec.user,
		"HOME="+defaultRootHome,
	)
	env = append(env, baseEnv...)

	if cfg.RunAsUser != nil && *cfg.RunAsUser > 0 {
		acct, _ := user.LookupId(strconv.FormatInt(*cfg.RunAsUser, 10))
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
		if acct != nil && acct.Username != "" && (spec.user == "" || spec.user == "root") {
			env = append(env, "USER="+acct.Username, "LOGNAME="+acct.Username)
		}
	}

	if spec.agentSock != "" {
		env = append(env, "SSH_AUTH_SOCK="+spec.agentSock)
	}
	return env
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
	if preferred != "" {
		if info, err := os.Stat(preferred); err == nil && info.IsDir() {
			return preferred
		}
	}
	home := lastEnvValue(env, "HOME")
	if home == "" {
		return ""
	}
	if info, err := os.Stat(home); err == nil && info.IsDir() {
		return home
	}
	return ""
}
