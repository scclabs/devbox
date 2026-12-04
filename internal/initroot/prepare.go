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
	"path/filepath"
	"time"
)

// DefaultRootDisk is where the kubelet mounts the root disk PVC in the
// devbox-init container.
const DefaultRootDisk = "/mnt/.devbox-rootdisk"

// DefaultCommand keeps the container alive when the image has no long running
// entrypoint of its own.
var DefaultCommand = []string{"sleep", "infinity"}

// OpaqueFlusher publishes overlay metadata the unprivileged commit builder
// cannot read itself. The descriptors it holds stay valid after pivot_root,
// which is why it is opened before the root swap.
type OpaqueFlusher interface {
	Refresh() ([]string, error)
	WriteGeneration(GenerationMeta) error
	Close() error
}

// BootOptions is the fully resolved configuration for one container start.
type BootOptions struct {
	// Root is the root disk mount.
	Root string
	// ImageRef and ImageDigest identify the base image the pod was started
	// from; they are pinned into .meta/base-image.json.
	ImageRef    string
	ImageDigest string
	// Lower is where the initial / is bound read-only.
	Lower string
	// Rebase clears the writable state of the previous base image before the
	// overlay is assembled, so the pod starts on the new digest with an empty
	// upper layer. The operator only sets it on a stopped DevBox whose commit
	// was taken offline; anything else would drop writes made after the commit.
	Rebase bool
	// GracePeriod bounds the shutdown wait for the managed command.
	GracePeriod time.Duration
	// Command is the user process to supervise.
	Command Command
	// SSH serves interactive sessions once the persistent root is in place.
	// Nil leaves the container without a built-in server, which is right when
	// the image runs its own sshd or the user asked for no SSH access.
	SSH *SSHOptions
	// ShmSizePercent remounts /dev/shm with this percentage of the container's
	// cgroup memory limit before the root is assembled. Zero leaves the
	// kubelet's size alone, which is right whenever the operator could already
	// set the emptyDir sizeLimit from a known memory limit.
	ShmSizePercent int
	// Logf receives lifecycle messages; nil discards them.
	Logf LogFunc

	// SetupFn, Starter, OpenSnapshot and SyncFn are injectable for tests.
	SetupFn      func(Paths) error
	Starter      Starter
	OpenSnapshot func(string) (OpaqueFlusher, error)
	// SyncFn flushes dirty pages before the checkpoint. Nil means Sync, which
	// syncs the real root filesystem and therefore never belongs in a test.
	SyncFn func() error
	// ShmFn resizes /dev/shm. Nil means SizeShm, which remounts the real
	// /dev/shm and therefore never belongs in a test.
	ShmFn func(percent int) (current, target int64, resized bool, err error)
}

func (o BootOptions) logf(msg string, kv ...any) {
	if o.Logf != nil {
		o.Logf(msg, kv...)
	}
}

// Boot runs the init sequence: pin the base image, assemble the overlay,
// pivot into it, supervise the user command and checkpoint on exit.
//
// It returns the exit code of the managed command.
func Boot(opts BootOptions) (int, error) {
	if err := validateBootOptions(opts); err != nil {
		return 1, err
	}
	if opts.SetupFn == nil {
		opts.SetupFn = Setup
	}
	if opts.Starter == nil {
		opts.Starter = DefaultStarter
	}
	if opts.OpenSnapshot == nil {
		opts.OpenSnapshot = func(root string) (OpaqueFlusher, error) {
			return OpenOpaqueSnapshot(root)
		}
	}
	if opts.SyncFn == nil {
		opts.SyncFn = Sync
	}
	if opts.Command.Env == nil {
		opts.Command.Env = os.Environ()
	}

	// The digest invariant is checked before anything is mounted: if this pod
	// started from a different base image than the one upper/ was created on,
	// mounting would corrupt every hardlink and .so path inside upper/. A rebase
	// is the sanctioned exception: it discards upper/ and pins the new digest.
	pin := PinBaseImage
	if opts.Rebase {
		pin = RebaseUpper
	}
	meta, err := pin(opts.Root, opts.ImageRef, opts.ImageDigest)
	if err != nil {
		return 1, err
	}
	if err := WriteBaseImageMeta(opts.Root, meta); err != nil {
		return 1, fmt.Errorf("persist base image meta: %w", err)
	}
	opts.logf("Pinned base image", "imageRef", meta.ImageRef, "imageDigest", meta.ImageDigest, "rebaseCount", meta.RebaseCount)

	// The layout has to exist before the snapshot: a fresh root disk has no
	// upper/ or .meta/ yet, and both are opened before any mount happens.
	// Setup creates the same tree again, which is harmless for MkdirAll.
	if err := EnsureLayout(opts.Root); err != nil {
		return 1, err
	}

	// Operators that mounted a persistent /workspace subPath left the user's
	// data beside upper/. It runs after the pin so a pending rebase cannot
	// discard it, and before the mount so upper/ is still offline.
	switch moved, err := MigrateLegacyWorkspace(opts.Root); {
	case errors.Is(err, ErrLegacyWorkspaceConflict):
		opts.logf("Kept legacy workspace in place", "path", LegacyWorkspaceDir, "err", err.Error())
	case err != nil:
		return 1, err
	case moved != "":
		opts.logf("Migrated legacy workspace into the overlay root", "from", LegacyWorkspaceDir, "to", moved)
	}

	generation, prevClean, err := nextGeneration(opts.Root)
	if err != nil {
		return 1, err
	}

	snapshot, err := opts.OpenSnapshot(opts.Root)
	if err != nil {
		return 1, err
	}
	defer func() { _ = snapshot.Close() }()

	if err := snapshot.WriteGeneration(generation); err != nil {
		return 1, err
	}

	// A clean previous unmount means the shutdown flush already published a
	// fresh index, so the boot scan can be skipped; walking a large upper tree
	// would otherwise sit on every container start. Anything else (SIGKILL,
	// node power loss, missing index) rebuilds it before the overlay mounts.
	if !prevClean || !opaqueIndexPresent(opts.Root) {
		dirs, err := snapshot.Refresh()
		if err != nil {
			return 1, fmt.Errorf("refresh opaque index on boot: %w", err)
		}
		opts.logf("Refreshed opaque directory index", "opaqueDirs", len(dirs))
	}

	// Sizing /dev/shm runs before Setup bind-mounts it into the overlay root. A
	// failure only leaves the kubelet's size in place, so it never blocks boot.
	if opts.ShmSizePercent > 0 {
		shmFn := opts.ShmFn
		if shmFn == nil {
			shmFn = SizeShm
		}
		switch current, target, resized, err := shmFn(opts.ShmSizePercent); {
		case err != nil:
			opts.logf("Could not size shared memory", "path", ShmPath, "err", err.Error())
		case resized:
			opts.logf("Resized shared memory", "path", ShmPath, "percent", opts.ShmSizePercent, "from", current, "to", target)
		}
	}

	paths := Paths{Root: opts.Root, Lower: opts.Lower}
	if err := opts.SetupFn(paths); err != nil {
		return 1, err
	}
	opts.logf("Root filesystem assembled", "upper", paths.Upper(), "merged", paths.Merged())

	// After pivot_root the overlay is /, so the opaque scan goes through the
	// descriptor opened above rather than through the (now hidden) root disk.
	//
	// flushed is what the next start gates its boot scan on: only a shutdown
	// that actually republished the index and pushed the writes may be
	// recorded as clean. Marking a failed flush clean would make the following
	// start skip its rebuild and commit a stale opaque-dir index, which drops
	// directory deletions from the image.
	flushed := false
	flush := func() error {
		dirs, err := snapshot.Refresh()
		if err != nil {
			return fmt.Errorf("refresh opaque index: %w", err)
		}
		opts.logf("Refreshed opaque directory index", "opaqueDirs", len(dirs))
		if err := opts.SyncFn(); err != nil {
			return err
		}
		flushed = true
		return nil
	}

	// SSH comes up before the managed command: a session started in the first
	// seconds after the pod is ready must find the persistent root, not the
	// image's empty one. Cancelling on return closes the listener without
	// waiting for sessions to finish.
	accessCtx, stopAccess := context.WithCancel(context.Background())
	defer stopAccess()
	if opts.SSH != nil {
		startSSH(accessCtx, *opts.SSH, opts.logf)
	}

	code, runErr := Run(opts.Command, opts.Starter, ShutdownConfig{
		GracePeriod: opts.GracePeriod,
		EarlySync:   opts.SyncFn,
		Flush:       flush,
		Logf:        opts.Logf,
	})

	generation.CleanUnmount = flushed
	if !flushed {
		opts.logf("Recorded unclean shutdown so the next start rebuilds the opaque index")
	}
	if err := snapshot.WriteGeneration(generation); err != nil {
		opts.logf("Could not record the shutdown checkpoint", "err", err.Error())
	}
	return code, runErr
}

func validateBootOptions(opts BootOptions) error {
	var errs []error
	if !filepath.IsAbs(opts.Root) {
		errs = append(errs, fmt.Errorf("root disk path %q must be absolute", opts.Root))
	}
	if opts.ImageRef == "" {
		errs = append(errs, errors.New("base image reference is required"))
	}
	if opts.ImageDigest == "" {
		errs = append(errs, errors.New("base image digest is required"))
	}
	if opts.Lower == "" {
		errs = append(errs, errors.New("lower mount path is required"))
	}
	return errors.Join(errs...)
}

// nextGeneration reads the previous checkpoint and returns the incremented
// one along with whether the prior run ended cleanly. A missing or unreadable
// file starts a new sequence rather than failing: the checkpoint is
// diagnostics and boot-scan gating, not a correctness requirement.
func nextGeneration(root string) (GenerationMeta, bool, error) {
	current, err := ReadGenerationMeta(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return GenerationMeta{}, false, err
	}
	next := GenerationMeta{MountedAt: time.Now().UTC(), CleanUnmount: false}
	prevClean := false
	if current != nil {
		next.Generation = current.Generation + 1
		prevClean = current.CleanUnmount
	}
	return next, prevClean, nil
}

func opaqueIndexPresent(root string) bool {
	info, err := os.Lstat(filepath.Join(root, MetaDir, OpaqueIndexFile))
	return err == nil && info.Mode().IsRegular()
}
