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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"

	"github.com/scclabs/devbox/internal/initroot"
)

const defaultIdleCheckTimeout = 10 * time.Second

// IdleChecker verifies whether a running DevBox container still has live CPU,
// GPU, IO, or SSH activity before idleShutdownMinutes stops it.
type IdleChecker interface {
	CheckIdle(ctx context.Context, pod *corev1.Pod, window time.Duration) (initroot.IdleCheckResult, error)
}

// ExecIdleChecker invokes `devbox-init --check-idle=<window>` (via
// InitBinaryPath on overlay-nri pods, or /proc/1/exe on legacy pre-NRI pods)
// inside the DevBox container over pods/exec (only once when the idle timer
// expires).
type ExecIdleChecker struct {
	Config   *rest.Config
	Executor *SharedPodExecutor
	Timeout  time.Duration

	fallbackOnce sync.Once
	fallbackExec *SharedPodExecutor
}

func (c *ExecIdleChecker) podExecutor() *SharedPodExecutor {
	if c.Executor != nil {
		return c.Executor
	}
	c.fallbackOnce.Do(func() {
		if c.Config != nil {
			c.fallbackExec = NewSharedPodExecutor(c.Config)
		}
	})
	return c.fallbackExec
}

func idleCheckCommand(pod *corev1.Pod, window time.Duration) []string {
	return []string{devboxExecBinary(pod), "--check-idle=" + window.String()}
}

// CheckIdle probes the container's PID 1 activity state.
func (c *ExecIdleChecker) CheckIdle(ctx context.Context, pod *corev1.Pod, window time.Duration) (initroot.IdleCheckResult, error) {
	if c == nil {
		return initroot.IdleCheckResult{}, errors.New("no rest config for idle check exec")
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultIdleCheckTimeout
	}
	stdout, _, err := c.podExecutor().Run(ctx, pod, idleCheckCommand(pod, window), timeout, "idle check")
	if err != nil {
		return initroot.IdleCheckResult{}, err
	}
	var res initroot.IdleCheckResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &res); err != nil {
		return initroot.IdleCheckResult{}, fmt.Errorf("parse idle check output %q: %w", stdout, err)
	}
	return res, nil
}
