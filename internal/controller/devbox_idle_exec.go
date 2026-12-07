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
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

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
	Config  *rest.Config
	Timeout time.Duration

	clients execClientCache
}

func idleCheckCommand(pod *corev1.Pod, window time.Duration) []string {
	return []string{devboxExecBinary(pod), "--check-idle=" + window.String()}
}

// CheckIdle probes the container's PID 1 activity state.
func (c *ExecIdleChecker) CheckIdle(ctx context.Context, pod *corev1.Pod, window time.Duration) (initroot.IdleCheckResult, error) {
	if c == nil || c.Config == nil {
		return initroot.IdleCheckResult{}, errors.New("no rest config for idle check exec")
	}
	if pod == nil || pod.Labels[LabelManagedBy] != ValueManagedBy || pod.Labels[LabelDevBoxName] == "" {
		return initroot.IdleCheckResult{}, fmt.Errorf("%w: refusing to exec idle check on unmanaged pod", errResourceNotOwned)
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultIdleCheckTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	argv := idleCheckCommand(pod, window)
	exec, err := c.clients.executor(c.Config, pod, argv, false)
	if err != nil {
		return initroot.IdleCheckResult{}, fmt.Errorf("open idle check exec: %w", err)
	}
	var stdout, stderr outputBuffer
	if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		return initroot.IdleCheckResult{}, fmt.Errorf("idle check exec on pod %s: %w: %s", pod.Name, err, stderr.String())
	}
	var res initroot.IdleCheckResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &res); err != nil {
		return initroot.IdleCheckResult{}, fmt.Errorf("parse idle check output %q: %w", stdout.String(), err)
	}
	return res, nil
}
