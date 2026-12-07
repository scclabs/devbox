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
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const (
	// DefaultPostCreateMarker is persisted inside the OverlayFS upperdir so
	// postCreateCommand runs once per root disk across pod restarts and stops,
	// and re-runs automatically after Rebase or ResetRootDisk.
	DefaultPostCreateMarker = "/var/lib/devbox/.post-create-done"

	// DefaultHookTimeout bounds each lifecycle hook execution.
	DefaultHookTimeout = 5 * time.Minute
)

// HookRunner executes one lifecycle hook command. Nil uses runHookCommand.
type HookRunner func(ctx context.Context, cmd Command) error

func runLifecycleHooks(ctx context.Context, opts BootOptions) error {
	timeout := opts.HookTimeout
	if timeout <= 0 {
		timeout = DefaultHookTimeout
	}
	marker := opts.PostCreateMarker
	if marker == "" {
		marker = DefaultPostCreateMarker
	}

	if len(opts.PostCreateCommand) > 0 {
		if opts.PostCreateCommand[0] == "" {
			return errors.New("postCreateCommand executable path is empty")
		}
		_, statErr := os.Stat(marker)
		switch {
		case statErr == nil:
			opts.logf("Skipped postCreateCommand because marker exists", "marker", marker)
		case errors.Is(statErr, os.ErrNotExist):
			opts.logf("Running postCreateCommand", "path", opts.PostCreateCommand[0])
			if err := execLifecycleHook(ctx, "postCreateCommand", opts.PostCreateCommand, timeout, opts); err != nil {
				opts.logf("PostCreateCommand failed", "err", err.Error())
				return err
			}
			if err := writeMarkerAtomic(marker); err != nil {
				return fmt.Errorf("write post-create marker %s: %w", marker, err)
			}
			opts.logf("Completed postCreateCommand", "marker", marker)
		default:
			return fmt.Errorf("stat post-create marker %s: %w", marker, statErr)
		}
	}

	if len(opts.PostStartCommand) > 0 {
		if opts.PostStartCommand[0] == "" {
			return errors.New("postStartCommand executable path is empty")
		}
		opts.logf("Running postStartCommand", "path", opts.PostStartCommand[0])
		if err := execLifecycleHook(ctx, "postStartCommand", opts.PostStartCommand, timeout, opts); err != nil {
			opts.logf("PostStartCommand failed", "err", err.Error())
			return err
		}
		opts.logf("Completed postStartCommand", "path", opts.PostStartCommand[0])
	}
	return nil
}

func execLifecycleHook(
	ctx context.Context,
	name string,
	argv []string,
	timeout time.Duration,
	opts BootOptions,
) error {
	hookCmd := Command{
		Path:               argv[0],
		Args:               argv[1:],
		Env:                opts.Command.Env,
		Dir:                opts.WorkDir,
		RunAsUser:          opts.RunAsUser,
		RunAsGroup:         opts.RunAsGroup,
		SupplementalGroups: opts.SupplementalGroups,
	}
	hookCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if opts.HookRunner != nil {
		if err := opts.HookRunner(hookCtx, hookCmd); err != nil {
			return fmt.Errorf("%s hook failed: %w", name, err)
		}
		return nil
	}
	return runHookCommand(hookCtx, name, hookCmd, timeout)
}

func runHookCommand(ctx context.Context, name string, hookCmd Command, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s hook cancelled: %w", name, err)
	}
	cmd := exec.Command(hookCmd.Path, hookCmd.Args...)
	cmd.Env = hookCmd.Env
	cmd.Dir = resolveExistingDir(hookCmd.Dir)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := configureHookCmd(cmd, hookCmd); err != nil {
		return fmt.Errorf("configure %s hook: %w", name, err)
	}

	waitFn, err := PrepareCommandWait(cmd, cmd.Start)
	if err != nil {
		return fmt.Errorf("start %s hook %q: %w", name, hookCmd.Path, err)
	}
	pid := cmd.Process.Pid

	done := make(chan error, 1)
	go func() {
		done <- waitFn()
	}()

	select {
	case waitErr := <-done:
		if waitErr != nil {
			return fmt.Errorf("%s hook failed: %w", name, waitErr)
		}
		return nil
	case <-ctx.Done():
		killProcessGroup(pid)
		<-done
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%s hook timed out after %s: %w", name, timeout, ctx.Err())
		}
		return fmt.Errorf("%s hook cancelled: %w", name, ctx.Err())
	}
}

func writeMarkerAtomic(marker string) error {
	dir := filepath.Dir(marker)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".post-create-*.tmp")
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
	if _, err := tmp.WriteString(time.Now().UTC().Format(time.RFC3339) + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, marker); err != nil {
		return err
	}
	cleanup = false
	return nil
}
