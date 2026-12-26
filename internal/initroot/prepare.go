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
	"io"
	"math"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// DefaultRootDisk is the container mountPath the operator attaches the root
// disk PVC to. Host-side overlay-nri intercepts and removes this mount before
// the container starts; if it is still mounted when devbox-init boots, Boot
// fails closed so the workload never writes silently to an ephemeral rootfs.
const DefaultRootDisk = "/mnt/.devbox-rootdisk"

// DefaultCommand keeps the container alive when the image has no long running
// entrypoint of its own.
var DefaultCommand = []string{"sleep", "infinity"}

const devboxInitBinaryName = "devbox-init"

var (
	runtimeDirPath    = "/run/devbox"
	currentEUID       = os.Geteuid
	lchownEntry       = os.Lchown
	fchownEntry       = defaultFchownEntry
	fileOwnerUID      = statOwnerUID
	lookupUserID      = user.LookupId
	noNewPrivsFn      = applyNoNewPrivs
	errSymlinkBlocked = errors.New("refusing to traverse or overwrite symlink")
)

// BootOptions is the configuration for one unprivileged container start.
type BootOptions struct {
	// Context optionally bounds pre-supervision steps such as lifecycle hooks;
	// nil defaults to context.Background().
	Context context.Context
	// Root is the raw root disk mountPath used for the fail-closed check
	// (defaults to DefaultRootDisk).
	Root string
	// GracePeriod bounds the shutdown wait for the managed command.
	GracePeriod time.Duration
	// Command is the user process to supervise.
	Command Command
	// WorkDir is the preferred working directory for hooks, the managed command,
	// and built-in SSH/SFTP sessions.
	WorkDir string
	// RunAsUser, RunAsGroup, and SupplementalGroups optionally switch the
	// credentials of hooks, the managed command, and SSH/SFTP sessions on Linux.
	RunAsUser          *int64
	RunAsGroup         *int64
	SupplementalGroups []int64
	// PostCreateCommand executes once per persistent root disk (guarded by
	// PostCreateMarker) before the managed command starts.
	PostCreateCommand []string
	// PostStartCommand executes on every boot after PostCreateCommand and before
	// the managed command starts.
	PostStartCommand []string
	// PostCreateMarker overrides the persistent marker path written after
	// PostCreateCommand exits 0 (defaults to DefaultPostCreateMarker).
	PostCreateMarker string
	// HookTimeout bounds each lifecycle hook execution (defaults to 5m).
	HookTimeout time.Duration
	// SSH serves interactive sessions once the container is up. Nil leaves
	// the container without a built-in server.
	SSH *SSHOptions
	// Docker verifies fail-closed that host-side docker-nri mounted the
	// per-Pod socket and sets up login-shell conveniences when non-nil.
	Docker *DockerOptions
	// StatePath overrides where the in-container activity/diagnostics snapshot
	// is persisted (defaults to DefaultRuntimeStatePath under /run/devbox).
	StatePath string
	// Logf receives lifecycle messages; nil discards them.
	Logf LogFunc

	// VerifyRootFn, Starter, SyncFn, HookRunner, and Signals are injectable for tests.
	VerifyRootFn func(root string) error
	Starter      Starter
	SyncFn       func() error
	HookRunner   HookRunner
	Signals      <-chan os.Signal
}

func (o BootOptions) logf(msg string, kv ...any) {
	if o.Logf != nil {
		o.Logf(msg, kv...)
	}
}

// Boot verifies that host-side overlay-nri intercepted the container (failing
// closed if the raw rootdisk mount is still exposed), runs optional lifecycle
// hooks, starts the built-in SSH server if configured, supervises the user
// command, and syncs dirty pages on shutdown.
func Boot(opts BootOptions) (int, error) {
	if opts.Root == "" {
		opts.Root = DefaultRootDisk
	}
	if !filepath.IsAbs(opts.Root) {
		return 1, fmt.Errorf("root disk path %q must be absolute", opts.Root)
	}
	if err := validateBootCredentials(opts); err != nil {
		return 1, err
	}
	if opts.VerifyRootFn == nil {
		opts.VerifyRootFn = VerifyOverlayRoot
	}
	if opts.Starter == nil {
		opts.Starter = DefaultStarter
	}
	if opts.SyncFn == nil {
		opts.SyncFn = Sync
	}
	if opts.Command.Env == nil {
		opts.Command.Env = os.Environ()
	}
	opts.Command.Env = SanitizeEnv(opts.Command.Env)
	opts.Command.Env = ApplyNonRootHomeEnv(opts.Command.Env, opts.RunAsUser, opts.WorkDir)
	opts.Command.Env = ApplyCPUThreadEnvDefaults(opts.Command.Env, "")

	if opts.Command.Dir == "" {
		opts.Command.Dir = opts.WorkDir
	}
	if opts.Command.RunAsUser == nil {
		opts.Command.RunAsUser = opts.RunAsUser
	}
	if opts.Command.RunAsGroup == nil {
		opts.Command.RunAsGroup = opts.RunAsGroup
	}
	if len(opts.Command.SupplementalGroups) == 0 && len(opts.SupplementalGroups) > 0 {
		opts.Command.SupplementalGroups = opts.SupplementalGroups
	}

	bootCtx := opts.Context
	if bootCtx == nil {
		bootCtx = context.Background()
	}

	relay, stopSignals := startBootSignalRelay(bootCtx, opts.Signals)
	defer stopSignals()
	preCtx := relay.preCtx
	supSigs := relay.supSigs

	if err := opts.VerifyRootFn(opts.Root); err != nil {
		return 1, err
	}
	hardenRuntimeDir(opts.logf)
	opts.Command.Env = SetupInClusterKubeconfig(opts.Command.Env, opts.StatePath, opts.logf)
	if err := ensureNonRootWorkDir(opts.WorkDir, opts.RunAsUser, opts.RunAsGroup); err != nil {
		opts.logf("Could not prepare non-root working directory", "path", opts.WorkDir, "err", err.Error())
	}
	if opts.Docker != nil {
		if err := SetupDocker(*opts.Docker); err != nil {
			return 1, err
		}
		opts.Command.Env = ApplyDockerEnvDefaults(opts.Command.Env, opts.Docker.MountDir)
	}
	if err := noNewPrivsFn(resolveNoNewPrivsUser(opts)); err != nil {
		return 1, fmt.Errorf("apply PR_SET_NO_NEW_PRIVS: %w", err)
	}

	if code, signaled := relay.abortIfSignaled(opts.SyncFn, opts.logf); signaled {
		return code, nil
	}
	hookErr := runLifecycleHooks(preCtx, opts)
	if code, signaled := relay.abortIfSignaled(opts.SyncFn, opts.logf); signaled {
		return code, nil
	}
	if hookErr != nil {
		return 1, hookErr
	}
	if err := bootCtx.Err(); err != nil {
		return 1, fmt.Errorf("boot cancelled before starting managed command: %w", err)
	}

	var accessWG sync.WaitGroup
	accessCtx, stopAccess := context.WithCancel(bootCtx)
	var quiesced atomic.Bool
	defer func() {
		stopAccess()
		if !quiesced.Load() {
			quiesceBootAccess(stopAccess, &accessWG, opts.GracePeriod, opts.logf)
		}
	}()

	monitor := NewMonitor(opts.StatePath)
	if opts.Docker != nil {
		mountDir := opts.Docker.MountDir
		if mountDir == "" {
			mountDir = DefaultDockerMount
		}
		monitor.DockerActivityPath = filepath.Join(mountDir, DefaultDockerActivityFile)
	}
	monitor.startTracked(accessCtx, &accessWG)

	if opts.SSH != nil {
		startSSH(accessCtx, buildBootSSHOptions(opts, monitor), opts.logf, &accessWG)
	}

	if !relay.handOffToSupervisor() {
		quiesced.Store(true)
		quiesceBootAccess(stopAccess, &accessWG, opts.GracePeriod, opts.logf)
		code, _ := relay.abortIfSignaled(opts.SyncFn, opts.logf)
		return code, nil
	}

	if err := bootCtx.Err(); err != nil {
		return 1, fmt.Errorf("boot cancelled before starting managed command: %w", err)
	}

	return RunContext(bootCtx, opts.Command, opts.Starter, ShutdownConfig{
		GracePeriod: opts.GracePeriod,
		Signals:     supSigs,
		EarlySync: func() error {
			// Stop accepting new SSH connections and begin draining active
			// sessions as soon as shutdown starts.
			stopAccess()
			return opts.SyncFn()
		},
		Flush: func() error {
			// Wait for sshhost.Serve (and all active SSH/SFTP sessions) plus
			// the monitor goroutine to finish before issuing the final syncfs,
			// so writes in flight during SIGTERM or managed-command exit are
			// flushed to the persistent root disk.
			quiesced.Store(true)
			quiesceBootAccess(stopAccess, &accessWG, opts.GracePeriod, opts.logf)
			return opts.SyncFn()
		},
		Logf: opts.Logf,
	})
}

type bootSignalRelay struct {
	preCtx    context.Context
	cancelPre context.CancelFunc
	srcSigs   <-chan os.Signal
	supSigs   chan os.Signal

	caughtMu  sync.Mutex
	caughtSig os.Signal

	handOffMu sync.Mutex
	handedOff bool
}

func startBootSignalRelay(bootCtx context.Context, injected <-chan os.Signal) (*bootSignalRelay, func()) {
	var osSigs chan os.Signal
	srcSigs := injected
	if srcSigs == nil {
		osSigs = make(chan os.Signal, 8)
		signal.Notify(osSigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGHUP)
		srcSigs = osSigs
	}
	preCtx, cancelPre := context.WithCancel(bootCtx)
	r := &bootSignalRelay{
		preCtx:    preCtx,
		cancelPre: cancelPre,
		srcSigs:   srcSigs,
		supSigs:   make(chan os.Signal, 8),
	}
	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stopCh:
				return
			case sig, ok := <-srcSigs:
				if !ok {
					return
				}
				if r.recordPreSignal(sig) {
					continue
				}
				select {
				case r.supSigs <- sig:
				case <-stopCh:
					return
				}
			}
		}
	})
	cleanup := func() {
		cancelPre()
		if osSigs != nil {
			signal.Stop(osSigs)
		}
		close(stopCh)
		wg.Wait()
	}
	return r, cleanup
}

func (r *bootSignalRelay) recordPreSignalLocked(sig os.Signal) {
	switch sig {
	case syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT:
		r.caughtMu.Lock()
		if r.caughtSig == nil {
			r.caughtSig = sig
		}
		r.caughtMu.Unlock()
		r.cancelPre()
	}
}

func (r *bootSignalRelay) drainPreSignalsLocked() {
	if r.handedOff || r.srcSigs == nil {
		return
	}
	for {
		select {
		case sig, ok := <-r.srcSigs:
			if !ok {
				return
			}
			r.recordPreSignalLocked(sig)
		default:
			return
		}
	}
}

func (r *bootSignalRelay) recordPreSignal(sig os.Signal) bool {
	r.handOffMu.Lock()
	defer r.handOffMu.Unlock()
	if r.handedOff {
		return false
	}
	r.recordPreSignalLocked(sig)
	return true
}

func (r *bootSignalRelay) handOffToSupervisor() bool {
	r.handOffMu.Lock()
	defer r.handOffMu.Unlock()
	r.drainPreSignalsLocked()
	r.caughtMu.Lock()
	preSignaled := r.caughtSig != nil
	r.caughtMu.Unlock()
	if !preSignaled {
		r.handedOff = true
	}
	return !preSignaled
}

func (r *bootSignalRelay) abortIfSignaled(syncFn func() error, logf LogFunc) (int, bool) {
	r.handOffMu.Lock()
	r.drainPreSignalsLocked()
	r.handOffMu.Unlock()

	r.caughtMu.Lock()
	sig := r.caughtSig
	r.caughtMu.Unlock()
	if sig == nil {
		return 0, false
	}
	if syncFn != nil {
		if syncErr := syncFn(); syncErr != nil && logf != nil {
			logf("Could not flush the root filesystem after shutdown signal", "err", syncErr.Error())
		}
	}
	if sysSig, ok := sig.(syscall.Signal); ok {
		return 128 + int(sysSig), true
	}
	return 1, true
}

// ApplyDockerEnvDefaults prepends <mountDir>/bin to PATH (when absent) and sets
// DOCKER_HOST=unix://<mountDir>/docker.sock (when unset) so non-login processes
// (postCreateCommand, postStartCommand, supervised command, and SSH exec) locate
// the per-Pod Docker CLI and socket without relying on /etc/profile.d.
func ApplyDockerEnvDefaults(env []string, mountDir string) []string {
	if mountDir == "" {
		mountDir = DefaultDockerMount
	}
	binDir := filepath.Join(mountDir, "bin")
	sockURI := "unix://" + filepath.Join(mountDir, "docker.sock")

	out := make([]string, 0, len(env)+2)
	pathIdx := -1
	pathVal := ""
	hasDockerHost := false
	for _, entry := range env {
		key, val, hasEq := strings.Cut(entry, "=")
		if hasEq && key == "PATH" {
			pathIdx = len(out)
			pathVal = val
		} else if hasEq && key == "DOCKER_HOST" && strings.TrimSpace(val) != "" {
			hasDockerHost = true
		}
		out = append(out, entry)
	}
	if pathIdx >= 0 {
		hasBin := false
		for p := range strings.SplitSeq(pathVal, string(os.PathListSeparator)) {
			if p == binDir {
				hasBin = true
				break
			}
		}
		if !hasBin {
			if pathVal == "" {
				out[pathIdx] = "PATH=" + binDir
			} else {
				out[pathIdx] = "PATH=" + binDir + string(os.PathListSeparator) + pathVal
			}
		}
	} else {
		out = append(out, "PATH="+binDir+":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	if !hasDockerHost {
		out = append(out, "DOCKER_HOST="+sockURI)
	}
	return out
}

func quiesceBootAccess(stopAccess context.CancelFunc, accessWG *sync.WaitGroup, grace time.Duration, logf LogFunc) {
	stopAccess()
	done := make(chan struct{})
	go func() {
		accessWG.Wait()
		close(done)
	}()
	quiesceTimeout := grace / 2
	if quiesceTimeout <= 0 || quiesceTimeout > 5*time.Second {
		quiesceTimeout = 5 * time.Second
	}
	timer := time.NewTimer(quiesceTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		logf("Timed out waiting for SSH/monitor shutdown before final sync", "timeout", quiesceTimeout.String())
	}
	drainReaper()
}

func buildBootSSHOptions(opts BootOptions, monitor *Monitor) SSHOptions {
	sshOpts := *opts.SSH
	if sshOpts.Env == nil {
		sshOpts.Env = opts.Command.Env
	}
	if sshOpts.WorkDir == "" {
		sshOpts.WorkDir = opts.WorkDir
	}
	if sshOpts.RunAsUser == nil {
		sshOpts.RunAsUser = opts.RunAsUser
	}
	if sshOpts.RunAsGroup == nil {
		sshOpts.RunAsGroup = opts.RunAsGroup
	}
	if len(sshOpts.SupplementalGroups) == 0 && len(opts.SupplementalGroups) > 0 {
		sshOpts.SupplementalGroups = opts.SupplementalGroups
	}
	if sshOpts.OnActivity == nil {
		sshOpts.OnActivity = monitor.RecordSSHActivity
	}
	if sshOpts.Banner == nil {
		sshOpts.Banner = monitor.Banner
	}
	return sshOpts
}

func validateBootCredentials(opts BootOptions) error {
	if err := validateCredentialIDs(opts.RunAsUser, opts.RunAsGroup, opts.SupplementalGroups); err != nil {
		return err
	}
	if err := validateCredentialIDs(
		opts.Command.RunAsUser, opts.Command.RunAsGroup, opts.Command.SupplementalGroups,
	); err != nil {
		return err
	}
	if opts.SSH != nil {
		if err := validateCredentialIDs(
			opts.SSH.RunAsUser, opts.SSH.RunAsGroup, opts.SSH.SupplementalGroups,
		); err != nil {
			return err
		}
	}
	return nil
}

func resolveNoNewPrivsUser(opts BootOptions) *int64 {
	if opts.RunAsUser != nil && *opts.RunAsUser > 0 {
		return opts.RunAsUser
	}
	if opts.Command.RunAsUser != nil && *opts.Command.RunAsUser > 0 {
		return opts.Command.RunAsUser
	}
	if opts.SSH != nil && opts.SSH.RunAsUser != nil && *opts.SSH.RunAsUser > 0 {
		return opts.SSH.RunAsUser
	}
	return opts.RunAsUser
}

// hardenRuntimeDir resets /run/devbox, /run/devbox/devbox-init, and any
// dedicated DEVBOX_STATE_DIR to 0:0 0755 when running as UID 0 so kubelet's
// fsGroup (2775) cannot leave the shared emptyDir or installed init binary
// writable by non-root user processes. Read-only mounts (EROFS) are silently
// ignored because they already enforce stronger immutability.
func hardenRuntimeDir(logf LogFunc) {
	if currentEUID() != 0 || runtimeDirPath == "" {
		return
	}
	targets := []string{runtimeDirPath, filepath.Join(runtimeDirPath, devboxInitBinaryName)}
	if stateDir := ResolveStateDir(); stateDir != "" &&
		stateDir != runtimeDirPath &&
		stateDir != "/" &&
		stateDir != fallbackTmpHome &&
		stateDir != "/var/tmp" &&
		stateDir != "/run" {
		targets = append(targets, stateDir)
	}
	for _, target := range targets {
		info, err := os.Lstat(target)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if err := lchownEntry(target, 0, 0); err != nil && !isReadOnlyFSErr(err) && logf != nil {
			logf("Could not chown runtime path", "path", target, "err", err.Error())
		}
		if err := os.Chmod(target, 0o755); err != nil && !isReadOnlyFSErr(err) && logf != nil {
			logf("Could not chmod runtime path", "path", target, "err", err.Error())
		}
	}
}

// protectedWorkDirPaths lists system directories that ensureNonRootWorkDir
// must never chown. Entries mapped to true also protect every nested path
// beneath them.
var protectedWorkDirPaths = map[string]bool{
	"/":             false,
	"/bin":          true,
	"/sbin":         true,
	"/lib":          true,
	"/lib64":        true,
	"/usr":          true,
	"/etc":          true,
	"/var":          true,
	"/proc":         true,
	"/sys":          true,
	"/dev":          true,
	"/run":          true,
	fallbackTmpHome: false,
	defaultRootHome: true,
	"/boot":         true,
	"/opt":          true,
}

func isProtectedWorkDir(clean string) bool {
	if _, exact := protectedWorkDirPaths[clean]; exact {
		return true
	}
	for prefix, recursive := range protectedWorkDirPaths {
		if recursive && strings.HasPrefix(clean, prefix+"/") {
			return true
		}
	}
	return false
}

// ensureNonRootWorkDir ensures a non-root user's working directory exists and
// is owned by runAsUser when containerd auto-created an empty root-owned
// WorkingDir. System directories, symlink ancestors, leaf symlinks, non-empty
// directories, and non-root-owned directories are never chowned.
func ensureNonRootWorkDir(workDir string, runAsUser, runAsGroup *int64) error {
	if currentEUID() != 0 || workDir == "" || runAsUser == nil || *runAsUser <= 0 {
		return nil
	}
	if err := validateCredentialIDs(runAsUser, runAsGroup, nil); err != nil {
		return err
	}
	clean := filepath.Clean(workDir)
	if !filepath.IsAbs(clean) || isProtectedWorkDir(clean) {
		return nil
	}

	uid := int(uint32(*runAsUser))
	gid := uid
	if runAsGroup != nil {
		gid = int(uint32(*runAsGroup))
	} else if acct, err := lookupUserID(strconv.FormatInt(*runAsUser, 10)); err == nil {
		if parsed, parseErr := strconv.ParseUint(acct.Gid, 10, 32); parseErr == nil && parsed > 0 && parsed < math.MaxUint32 {
			gid = int(uint32(parsed))
		}
	}

	return ensureNonRootWorkDirPath(clean, uid, gid)
}

func isFileDirEmpty(f *os.File) (bool, error) {
	names, err := f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return len(names) == 0, nil
}
