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
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	// ptyEOF is the terminal driver's end-of-file character (Ctrl-D). Writing it is
	// how a client that has nothing more to send says so without hanging up.
	ptyEOF = 0x04

	sshReqExec = "exec"

	// defaultHandshakeTimeout bounds how long an unauthenticated TCP connection
	// may hold a server goroutine before completing the SSH handshake.
	defaultHandshakeTimeout = 30 * time.Second
	// defaultMaxConnections caps concurrent SSH connections served per DevBox.
	defaultMaxConnections = 64
	// defaultMaxAuthTries caps authentication attempts per connection.
	defaultMaxAuthTries = 6

	// Per-connection and global concurrency defaults (security M5).
	defaultMaxChannelsPerConn       = 64
	defaultMaxChannelsGlobal        = 256
	defaultMaxDirectForwardsPerConn = 32
	defaultMaxDirectForwardsGlobal  = 128
	defaultMaxReverseForwardsGlobal = 64
	defaultMaxReverseConnsPerConn   = 32
	defaultMaxReverseConnsGlobal    = 128
	defaultMaxAgentBridgesPerConn   = 16
	defaultMaxAgentBridgesGlobal    = 64

	// pooledCopyBufSize is the 128 KiB pooled buffer size used for SSH tunnels,
	// PTY streams, and piped SFTP/exec data paths.
	// 32 KiB pooled copy buffers keep steady-state memory 4x lower across
	// thousands of DevBox Pods while remaining optimal for pipe/PTY I/O.
	pooledCopyBufSize = 32 * 1024
)

var (
	shouldDropCredentials = needsCredentialDrop

	copyBufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, pooledCopyBufSize)
			return &buf
		},
	}
)

func copyPooled(dst io.Writer, src io.Reader) {
	bp := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bp)
	_, _ = io.CopyBuffer(dst, src, *bp)
}

type semaphore chan struct{}

func newSemaphore(limit int) semaphore {
	return make(chan struct{}, limit)
}

func (s semaphore) tryAcquire() bool {
	if s == nil {
		return true
	}
	select {
	case s <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s semaphore) release() {
	if s == nil {
		return
	}
	<-s
}

func tryAcquireBoth(global, perConn semaphore) bool {
	if !global.tryAcquire() {
		return false
	}
	if !perConn.tryAcquire() {
		global.release()
		return false
	}
	return true
}

func releaseBoth(global, perConn semaphore) {
	perConn.release()
	global.release()
}

func limitOrDefault(val, def int) int {
	if val > 0 {
		return val
	}
	return def
}

type serverLimits struct {
	channels         semaphore
	directForwards   semaphore
	reverseListeners semaphore
	reverseBridges   semaphore
	agentBridges     semaphore
}

func newServerLimits(cfg Config) *serverLimits {
	return &serverLimits{
		channels:         newSemaphore(limitOrDefault(cfg.MaxChannelsGlobal, defaultMaxChannelsGlobal)),
		directForwards:   newSemaphore(limitOrDefault(cfg.MaxDirectForwardsGlobal, defaultMaxDirectForwardsGlobal)),
		reverseListeners: newSemaphore(limitOrDefault(cfg.MaxReverseForwardsGlobal, defaultMaxReverseForwardsGlobal)),
		reverseBridges:   newSemaphore(limitOrDefault(cfg.MaxReverseConnsGlobal, defaultMaxReverseConnsGlobal)),
		agentBridges:     newSemaphore(limitOrDefault(cfg.MaxAgentBridgesGlobal, defaultMaxAgentBridgesGlobal)),
	}
}

type connLimits struct {
	global         *serverLimits
	channels       semaphore
	directForwards semaphore
	reverseBridges semaphore
	agentBridges   semaphore
}

func newConnLimits(global *serverLimits, cfg Config) *connLimits {
	return &connLimits{
		global:         global,
		channels:       newSemaphore(limitOrDefault(cfg.MaxChannelsPerConn, defaultMaxChannelsPerConn)),
		directForwards: newSemaphore(limitOrDefault(cfg.MaxDirectForwardsPerConn, defaultMaxDirectForwardsPerConn)),
		reverseBridges: newSemaphore(limitOrDefault(cfg.MaxReverseConnsPerConn, defaultMaxReverseConnsPerConn)),
		agentBridges:   newSemaphore(limitOrDefault(cfg.MaxAgentBridgesPerConn, defaultMaxAgentBridgesPerConn)),
	}
}

type connTracker struct {
	mu     sync.Mutex
	closed bool
	conns  map[io.Closer]struct{}
}

func newConnTracker() *connTracker {
	return &connTracker{conns: make(map[io.Closer]struct{})}
}

func (t *connTracker) add(c io.Closer) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.conns[c] = struct{}{}
	return true
}

func (t *connTracker) remove(c io.Closer) {
	t.mu.Lock()
	delete(t.conns, c)
	t.mu.Unlock()
}

func (t *connTracker) closeAll() {
	t.mu.Lock()
	t.closed = true
	closers := make([]io.Closer, 0, len(t.conns))
	for c := range t.conns {
		closers = append(closers, c)
	}
	clear(t.conns)
	t.mu.Unlock()

	for _, c := range closers {
		_ = c.Close()
	}
}

// Config describes the built-in server. It exists because a devbox image may
// carry no sshd at all (the NVIDIA PyTorch images ship none), and the user must
// still be able to open a session.
type Config struct {
	// Addr is the listen address, e.g. ":22".
	Addr string
	// HostKey signs the server side of the handshake.
	HostKey ssh.Signer
	// AuthorizedKeys are the only identities that may log in when
	// AuthorizedKeysPath is empty.
	AuthorizedKeys []ssh.PublicKey
	// AuthorizedKeysPath, when set, is authoritative for authentication
	// (cached by mtime/size/inode and failing closed on read/parse errors).
	// That is what lets the operator add or revoke keys in the mounted secret
	// without replacing a running pod, which would drop every GPU process.
	AuthorizedKeysPath string
	// Shell is the interactive login shell, /bin/bash by default.
	Shell string
	// Env is the environment handed to sessions. Callers pass the init
	// process's own environment so the image's PATH is inherited.
	Env []string
	// HandshakeTimeout caps the unauthenticated SSH handshake duration.
	// Non-positive values default to defaultHandshakeTimeout (30s).
	HandshakeTimeout time.Duration
	// MaxConnections caps concurrent SSH connections. Non-positive values
	// default to defaultMaxConnections (64).
	MaxConnections int
	// MaxChannelsPerConn and MaxChannelsGlobal cap concurrent SSH channels
	// (sessions + direct forwards) per connection and globally.
	MaxChannelsPerConn int
	MaxChannelsGlobal  int
	// MaxDirectForwardsPerConn and MaxDirectForwardsGlobal cap concurrent
	// direct-tcpip port forwards per connection and globally.
	MaxDirectForwardsPerConn int
	MaxDirectForwardsGlobal  int
	// MaxReverseForwardsGlobal caps concurrent tcpip-forward listeners across
	// all SSH connections.
	MaxReverseForwardsGlobal int
	// MaxReverseConnsPerConn and MaxReverseConnsGlobal cap concurrent bridged
	// forwarded-tcpip connections per SSH connection and globally.
	MaxReverseConnsPerConn int
	MaxReverseConnsGlobal  int
	// MaxAgentBridgesPerConn and MaxAgentBridgesGlobal cap concurrent bridged
	// SSH agent connections per SSH connection and globally.
	MaxAgentBridgesPerConn int
	MaxAgentBridgesGlobal  int
	// Logf receives lifecycle messages.
	Logf func(msg string, kv ...any)
	// Ready, when set, receives the bound address once the listener is up.
	// Tests use it to connect to port 0 without racing the accept loop.
	Ready func(addr string)
	// PrepareWait, when set, starts cmd atomically with PID-1 reaper
	// registration and returns a wait closure that reads the reaped exit status
	// instead of racing unix.Wait4(-1) with cmd.Wait().
	PrepareWait func(cmd *exec.Cmd, start func() error) (func() error, error)
	// OnActivity, when set, is called whenever an authenticated session sends
	// interactive input, executes a command, transfers SFTP traffic, or
	// forwards TCP bytes.
	OnActivity func()
	// Banner, when set, returns an optional warning banner printed to
	// interactive PTY login shells (never to exec or SFTP channels).
	Banner func() string
	// DisableLocalPortForwarding disables loopback-only direct-tcpip (-L) local
	// port forwarding on the built-in SSH server when true. Local loopback port
	// forwarding is enabled by default (false).
	DisableLocalPortForwarding bool
	// AllowAgentForwarding enables OpenSSH auth-agent-req@openssh.com agent
	// forwarding on session channels. Defaults to false.
	AllowAgentForwarding bool
	// AllowReversePortForwarding enables loopback-only tcpip-forward and
	// cancel-tcpip-forward reverse port forwarding on SSH connections.
	// Defaults to false.
	AllowReversePortForwarding bool
	// MaxReverseForwards caps concurrent reverse port forwards per SSH
	// connection. Non-positive values default to defaultMaxReverseForwards (16).
	MaxReverseForwards int
	// WorkDir is the preferred starting working directory for shell, exec, and
	// SFTP sessions when it points to an existing directory; otherwise HOME is
	// used.
	WorkDir string
	// RunAsUser, RunAsGroup, and SupplementalGroups optionally switch process
	// credentials on Linux for spawned shell/exec sessions and SFTP helpers.
	RunAsUser          *int64
	RunAsGroup         *int64
	SupplementalGroups []int64
	// SFTPCommand, when set, is executed with dropped credentials to serve SFTP
	// over stdio when RunAsUser/RunAsGroup requires switching identities on
	// Linux (e.g. []string{"/proc/self/exe", "--sftp-server"}).
	SFTPCommand []string
	// AgentSocketBaseDir overrides the preferred base directory for per-session
	// agent forwarding sockets (defaults to /run/devbox with fallback to
	// os.TempDir()).
	AgentSocketBaseDir string
}

// Load fills the key material from disk. The operator writes both files into a
// Secret it owns, so the format is the one sshd itself reads: an OpenSSH private
// key and one authorized key per line.
func (c *Config) Load(privateKeyPath, authorizedKeysPath string) error {
	private, err := os.ReadFile(privateKeyPath)
	if err != nil {
		return fmt.Errorf("read host key %s: %w", privateKeyPath, err)
	}
	signer, err := ParseHostKey(private)
	if err != nil {
		return err
	}
	c.HostKey = signer

	raw, err := os.ReadFile(authorizedKeysPath)
	if err != nil {
		return fmt.Errorf("read authorized keys %s: %w", authorizedKeysPath, err)
	}
	keys, err := AuthorizedKeys(strings.Split(string(raw), "\n"))
	if err != nil {
		return err
	}
	c.AuthorizedKeys = keys
	return nil
}

// authorizedKeysCache caches parsed authorized_keys and their pre-marshaled
// SSH wire bytes by (modTime, size, inode) when AuthorizedKeysPath is
// configured, bypassing stat-only cache hits within the 1-second mtime
// granularity window (or when mtime is in the future) so same-second same-size
// in-place key rotations never serve a revoked key. Always fails closed on
// read/parse errors so revoked keys are never revived from stale boot-time state.
type authorizedKeysCache struct {
	path             string
	fallback         []ssh.PublicKey // used ONLY when path == ""
	fallbackWireKeys [][]byte        // pre-marshaled wire bytes for fallback
	now              func() time.Time

	mu       sync.RWMutex
	valid    bool
	info     os.FileInfo
	modTime  time.Time
	size     int64
	keys     []ssh.PublicKey
	wireKeys [][]byte
}

func newAuthorizedKeysCache(path string, staticKeys []ssh.PublicKey) *authorizedKeysCache {
	return &authorizedKeysCache{
		path:             path,
		fallback:         staticKeys,
		fallbackWireKeys: marshalPublicKeys(staticKeys),
		now:              time.Now,
	}
}

// marshalPublicKeys pre-encodes each key's wire representation once at load time.
// Comparing wire bytes rather than strings keeps SSH certificates distinct from
// the plain public keys they wrap, so an operator listing plain keys never
// accepts an unconfigured certificate.
func marshalPublicKeys(keys []ssh.PublicKey) [][]byte {
	wire := make([][]byte, len(keys))
	for i, k := range keys {
		if k != nil {
			wire[i] = k.Marshal()
		}
	}
	return wire
}

func isStableModTime(now, modTime time.Time) bool {
	return !modTime.After(now) && now.Sub(modTime) > time.Second
}

func (k *authorizedKeysCache) clearLocked() {
	k.valid = false
	k.info = nil
	k.keys = nil
	k.wireKeys = nil
}

func (k *authorizedKeysCache) invalidate() {
	k.mu.Lock()
	k.clearLocked()
	k.mu.Unlock()
}

func (k *authorizedKeysCache) matchesLocked(info os.FileInfo, modTime time.Time, size int64) bool {
	return k.valid && k.size == size && k.modTime.Equal(modTime) && os.SameFile(k.info, info)
}

func (k *authorizedKeysCache) allowedKeys() ([]ssh.PublicKey, [][]byte, error) {
	if k.path == "" {
		return k.fallback, k.fallbackWireKeys, nil
	}
	info, err := os.Stat(k.path)
	if err != nil {
		k.invalidate()
		return nil, nil, fmt.Errorf("read authorized keys: %w", err)
	}
	modTime := info.ModTime()
	size := info.Size()
	now := k.now()
	canCache := isStableModTime(now, modTime)

	if canCache {
		k.mu.RLock()
		if k.matchesLocked(info, modTime, size) {
			keys, wireKeys := k.keys, k.wireKeys
			k.mu.RUnlock()
			return keys, wireKeys, nil
		}
		k.mu.RUnlock()
	}

	k.mu.Lock()
	defer k.mu.Unlock()
	if canCache && k.matchesLocked(info, modTime, size) {
		return k.keys, k.wireKeys, nil
	}
	raw, err := os.ReadFile(k.path)
	if err != nil {
		k.clearLocked()
		return nil, nil, fmt.Errorf("read authorized keys: %w", err)
	}
	postInfo, statErr := os.Stat(k.path)
	keys, err := AuthorizedKeys(strings.Split(string(raw), "\n"))
	if err != nil {
		k.clearLocked()
		return nil, nil, err
	}
	wireKeys := marshalPublicKeys(keys)
	if canCache &&
		statErr == nil &&
		postInfo.Size() == int64(len(raw)) &&
		postInfo.ModTime().Equal(modTime) &&
		os.SameFile(info, postInfo) &&
		isStableModTime(k.now(), postInfo.ModTime()) {
		k.valid = true
		k.info = postInfo
		k.modTime = postInfo.ModTime()
		k.size = postInfo.Size()
		k.keys = keys
		k.wireKeys = wireKeys
	} else {
		k.clearLocked()
	}
	// An empty file is the operator having removed every key, and refusing every
	// login is the right answer: reviving the keys the pod started with would
	// keep access open after the user asked for it to be closed.
	return keys, wireKeys, nil
}

// Serve accepts connections until ctx is cancelled. Every session gets its own
// PTY-backed shell, so line editing, job control and curses programs work the
// way they do over a normal SSH connection.
func Serve(ctx context.Context, cfg Config) error {
	if cfg.HostKey == nil {
		return errors.New("no host key")
	}
	if len(cfg.AuthorizedKeys) == 0 && cfg.AuthorizedKeysPath == "" {
		// Reporting a running server that nobody can log in to is worse than a
		// visible failure: the user would find out only when their key is refused.
		return errors.New("no authorized keys; set spec.access.ssh.authorizedKeys first")
	}
	if err := validateCredentialIDs(cfg.RunAsUser, cfg.RunAsGroup, cfg.SupplementalGroups); err != nil {
		return err
	}
	if cfg.Shell == "" {
		if _, err := exec.LookPath("/bin/bash"); err == nil {
			cfg.Shell = "/bin/bash"
		} else {
			cfg.Shell = "/bin/sh"
		}
	}
	logf := logger(cfg)
	keyCache := newAuthorizedKeysCache(cfg.AuthorizedKeysPath, cfg.AuthorizedKeys)

	server := &ssh.ServerConfig{
		MaxAuthTries: defaultMaxAuthTries,
		// Key only: a password prompt turns the devbox into an unthrottled brute
		// force target, and the operator already distributes public keys.
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if key == nil {
				return nil, errors.New("empty public key")
			}
			_, allowedWire, err := keyCache.allowedKeys()
			if err != nil {
				logf("Could not read authorized keys", "err", err.Error())
				return nil, err
			}
			incomingWire := key.Marshal()
			for _, candidate := range allowedWire {
				if len(candidate) > 0 && bytes.Equal(candidate, incomingWire) {
					return &ssh.Permissions{
						Extensions: map[string]string{
							"pubkey-fp": ssh.FingerprintSHA256(key),
						},
					}, nil
				}
			}
			return nil, fmt.Errorf("key %s is not authorized", ssh.FingerprintSHA256(key))
		},
		AuthLogCallback: func(conn ssh.ConnMetadata, method string, err error) {
			if method == "publickey" && err == nil {
				logf("Accepted SSH key", "user", fmt.Sprintf("%q", conn.User()), "remote", conn.RemoteAddr().String())
			}
		},
	}
	server.AddHostKey(cfg.HostKey)

	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Addr, err)
	}
	defer func() { _ = listener.Close() }()
	logf("Serving SSH", "addr", listener.Addr().String())
	if cfg.Ready != nil {
		cfg.Ready(listener.Addr().String())
	}

	activeConns := newConnTracker()
	globalLimits := newServerLimits(cfg)

	// Cancellation closes both the listener and every tracked active connection
	// so Serve never deadlocks waiting for open handshakes or sessions to exit.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = listener.Close()
			activeConns.closeAll()
		case <-stop:
		}
	}()

	maxConns := limitOrDefault(cfg.MaxConnections, defaultMaxConnections)
	maxPreAuth := min(16, maxConns)
	sem := make(chan struct{}, maxConns)
	preAuthSem := make(chan struct{}, maxPreAuth)

	var wg sync.WaitGroup
	for {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			if ctx.Err() != nil || errors.Is(acceptErr, net.ErrClosed) {
				activeConns.closeAll()
				wg.Wait()
				return nil
			}
			activeConns.closeAll()
			wg.Wait()
			return fmt.Errorf("accept: %w", acceptErr)
		}
		select {
		case preAuthSem <- struct{}{}:
		default:
			logf("Rejected SSH connection: pre-auth handshake limit reached", "remote", conn.RemoteAddr().String(), "limit", maxPreAuth)
			_ = conn.Close()
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			<-preAuthSem
			logf("Rejected SSH connection: connection limit reached", "remote", conn.RemoteAddr().String(), "limit", maxConns)
			_ = conn.Close()
			continue
		}
		wg.Go(func() {
			defer func() { <-sem }()
			preAuthReleased := false
			releasePreAuth := func() {
				if !preAuthReleased {
					preAuthReleased = true
					<-preAuthSem
				}
			}
			defer releasePreAuth()
			handleWithPreAuth(ctx, conn, server, cfg, activeConns, globalLimits, releasePreAuth)
		})
	}
}

func handleWithPreAuth(
	ctx context.Context,
	conn net.Conn,
	server *ssh.ServerConfig,
	cfg Config,
	activeConns *connTracker,
	globalLimits *serverLimits,
	releasePreAuth func(),
) {
	handle(ctx, conn, server, cfg, activeConns, globalLimits, releasePreAuth)
}

// handle runs the handshake and then one goroutine per session channel until
// the client goes away or ctx is cancelled.
func handle(
	ctx context.Context,
	conn net.Conn,
	server *ssh.ServerConfig,
	cfg Config,
	activeConns *connTracker,
	globalLimits *serverLimits,
	releasePreAuth func(),
) {
	logf := logger(cfg)
	defer func() { _ = conn.Close() }()
	if !activeConns.add(conn) {
		return
	}
	defer activeConns.remove(conn)

	handshakeTimeout := cfg.HandshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = defaultHandshakeTimeout
	}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	sshConn, chans, reqs, err := ssh.NewServerConn(conn, server)
	if releasePreAuth != nil {
		releasePreAuth()
	}
	if err != nil {
		// Common and not actionable: port scanners, probes and clients that gave
		// up during the handshake all land here.
		logf("SSH handshake failed", "remote", conn.RemoteAddr().String(), "err", err.Error())
		return
	}
	_ = conn.SetDeadline(time.Time{})
	defer func() { _ = sshConn.Close() }()
	if !activeConns.add(sshConn) {
		return
	}
	defer activeConns.remove(sshConn)

	connCtx, cancelConn := context.WithCancel(ctx)
	limits := newConnLimits(globalLimits, cfg)
	var connWG sync.WaitGroup

	revFwd := newReverseForwarder(connCtx, sshConn, cfg, limits, &connWG, logf)
	stopRev := context.AfterFunc(connCtx, revFwd.CloseAll)
	defer func() {
		cancelConn()
		stopRev()
		revFwd.CloseAll()
		_ = sshConn.Close()
		connWG.Wait()
	}()

	connWG.Go(func() {
		revFwd.handleGlobalRequests(reqs)
	})

	for newChannel := range chans {
		switch newChannel.ChannelType() {
		case "session":
			if !tryAcquireBoth(limits.global.channels, limits.channels) {
				_ = newChannel.Reject(ssh.ResourceShortage, "SSH channel limit reached")
				continue
			}
			channel, requests, acceptErr := newChannel.Accept()
			if acceptErr != nil {
				releaseBoth(limits.global.channels, limits.channels)
				logf("Could not accept SSH channel", "err", acceptErr.Error())
				continue
			}
			connWG.Go(func() {
				defer releaseBoth(limits.global.channels, limits.channels)
				session(connCtx, sshConn, channel, requests, cfg, limits)
			})
		case "direct-tcpip":
			if cfg.DisableLocalPortForwarding {
				_ = newChannel.Reject(ssh.Prohibited, "local port forwarding is disabled")
				continue
			}
			if !tryAcquireBoth(limits.global.channels, limits.channels) {
				_ = newChannel.Reject(ssh.ResourceShortage, "SSH channel limit reached")
				continue
			}
			if !tryAcquireBoth(limits.global.directForwards, limits.directForwards) {
				releaseBoth(limits.global.channels, limits.channels)
				_ = newChannel.Reject(ssh.ResourceShortage, "direct port forward limit reached")
				continue
			}
			connWG.Go(func() {
				defer releaseBoth(limits.global.channels, limits.channels)
				defer releaseBoth(limits.global.directForwards, limits.directForwards)
				forward(connCtx, newChannel, cfg)
			})
		default:
			_ = newChannel.Reject(ssh.UnknownChannelType, "only sessions and local port forwarding are supported")
		}
	}
}

// session serves one channel. It keeps reading requests after the shell starts,
// because window-change arrives for the whole life of the session; a session
// that stopped reading would leave resized terminals at their original size.
func session(
	ctx context.Context,
	sshConn ssh.Conn,
	channel ssh.Channel,
	requests <-chan *ssh.Request,
	cfg Config,
	limits *connLimits,
) {
	logf := logger(cfg)
	user := sshConn.User()
	sessCtx, cancelSess := context.WithCancel(ctx)
	defer cancelSess()
	defer func() { _ = channel.Close() }()

	var (
		term     string
		dims     *pty.Winsize
		ptyReq   bool
		spec     sessionSpec
		started  bool
		agentFwd *agentForwarder
		finished = make(chan struct{})
		termFile = &terminal{}
		stdinWG  sync.WaitGroup
	)
	defer func() {
		cancelSess()
		if started {
			_ = channel.Close()
		}
		agentFwd.Close()
		if started {
			<-finished
		}
	}()

	for {
		select {
		case <-sessCtx.Done():
			return
		case <-finished:
			// The shell already sent its exit status and closed the channel.
			return
		case req, ok := <-requests:
			if !ok {
				return
			}
			switch req.Type {
			case "pty-req":
				// The request itself, not the size, is what asks for a terminal:
				// `ssh -tt` from a script sends 0x0, and treating that as "no
				// PTY" silently downgrades the session to a pipe.
				term, dims = parsePTYRequest(req.Payload)
				ptyReq = true
				_ = req.Reply(true, nil)
			case "env":
				// Accepted so clients do not fail; the server's environment is
				// authoritative and shared by every session.
				_ = req.Reply(true, nil)
			case "window-change":
				if newDims := parseWindowChange(req.Payload); newDims != nil {
					termFile.resize(newDims)
				}
				_ = req.Reply(true, nil)
			case agentForwardRequestType:
				if !cfg.AllowAgentForwarding || started || agentFwd != nil {
					_ = req.Reply(false, nil)
					continue
				}
				fwd, err := startAgentForwarder(sessCtx, sshConn, cfg, limits, logf)
				if err != nil {
					logf("Could not start SSH agent forwarding", "user", user, "err", err.Error())
					_ = req.Reply(false, nil)
					continue
				}
				agentFwd = fwd
				_ = req.Reply(true, nil)
			case "shell", sshReqExec:
				if started {
					_ = req.Reply(false, nil)
					continue
				}
				var execCmd string
				if req.Type == sshReqExec {
					var payload struct {
						Command string
					}
					if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
						_ = req.Reply(false, nil)
						continue
					}
					execCmd = payload.Command
				}
				started = true
				_ = req.Reply(true, nil)
				notifyActivity(cfg)
				spec = sessionSpec{
					exec:      req.Type == sshReqExec,
					command:   execCmd,
					term:      term,
					dims:      dims,
					user:      user,
					pty:       ptyReq,
					agentSock: agentFwd.SocketPath(),
				}
				fwd := agentFwd
				go func() {
					defer close(finished)
					code := runShell(sessCtx, channel, termFile, spec, cfg, logf, &stdinWG)
					fwd.Close()
					_ = sendExitStatus(channel, uint32(code))
					_ = channel.Close()
					stdinWG.Wait()
				}()
			case "subsystem":
				if started || parseString(req.Payload) != "sftp" {
					_ = req.Reply(false, nil)
					continue
				}
				started = true
				_ = req.Reply(true, nil)
				notifyActivity(cfg)
				fwd := agentFwd
				go func() {
					defer close(finished)
					code := runSFTP(sessCtx, channel, user, cfg, logf, &stdinWG)
					fwd.Close()
					_ = sendExitStatus(channel, uint32(code))
					_ = channel.Close()
					stdinWG.Wait()
				}()
			default:
				// X11 and other unsupported session requests are rejected.
				_ = req.Reply(false, nil)
			}
		}
	}
}

// sessionSpec is what the client asked for before the shell started.
type sessionSpec struct {
	exec    bool
	command string
	term    string
	dims    *pty.Winsize
	user    string
	// pty records that the client sent pty-req, which is what makes a session
	// interactive even when it left the size at zero.
	pty bool
	// agentSock is the per-session SSH_AUTH_SOCK path when agent forwarding is enabled.
	agentSock string
}

// runShell starts the shell, pumps bytes both ways and returns the exit status,
// which is what makes `ssh host cmd; echo $?` meaningful.
func runShell(
	ctx context.Context, channel ssh.Channel, termFile *terminal,
	spec sessionSpec, cfg Config, logf func(string, ...any),
	stdinWG *sync.WaitGroup,
) int {
	shell, args := cfg.Shell, []string(nil)
	if spec.exec {
		shell, args = "/bin/sh", []string{"-c", spec.command}
	}

	cmd := commandForConfig(ctx, cfg, shell, args...)
	if !spec.exec && len(cmd.Args) > 0 {
		// Prefix argv[0] with "-" (matching OpenSSH sshd) so interactive shells
		// run as login shells and source /etc/profile + /etc/profile.d/*.sh.
		if base := filepath.Base(shell); base != "" && base != "." && base != "/" {
			cmd.Args[0] = "-" + base
		}
	}
	cmd.Env = resolveSessionEnv(cfg.Env, spec, cfg)
	// Sessions start in configured WorkDir when it is accessible to the target
	// credential, falling back to the user's home (or /tmp). A missing
	// directory leaves the inherited working directory rather than failing.
	cmd.Dir = resolveWorkDirForConfig(cfg, cmd.Env)
	cred, credErr := applyCredential(cmd, cfg)
	if credErr != nil {
		logf("Could not configure session credentials", "user", spec.user, "err", credErr.Error())
		return 1
	}

	if !spec.pty {
		// No PTY: keep stderr separate from stdout and skip the interactive
		// diagnostic banner (covers both non-PTY exec and `ssh -T` shell).
		err := runPipedCommand(ctx, cmd, cfg, wrapActivityReader(channel, cfg), channel, channel.Stderr(), stdinWG)
		return exitCode(err, logf, spec)
	}

	var ptmx *os.File
	waitFn, err := prepareCommandWait(ctx, cfg, cmd, func() error {
		var startErr error
		ptmx, startErr = startPTY(cmd, cred)
		return startErr
	})
	if err != nil {
		logf("Could not start a PTY", "user", spec.user, "err", err.Error())
		return 1
	}
	// A zero size from the client would leave the kernel default of 0x0, which
	// makes the shell's line editor unusable, so fall back to a normal terminal.
	dims := spec.dims
	if dims == nil {
		dims = &pty.Winsize{Cols: 80, Rows: 24}
	}
	termFile.attach(ptmx, dims)
	defer termFile.close()

	// Unblock PTY read/write immediately on shutdown so Serve never deadlocks
	// waiting for an interactive shell whose child still holds the slave TTY.
	stopPTY := context.AfterFunc(ctx, func() {
		termFile.close()
		_ = channel.Close()
	})
	defer stopPTY()

	// Print optional diagnostic banner (e.g. recent OOM or full-disk warnings)
	// only on interactive PTY login shells, never on exec or SFTP streams.
	if spec.pty && !spec.exec && cfg.Banner != nil {
		if msg := strings.TrimSpace(cfg.Banner()); msg != "" {
			formatted := strings.ReplaceAll(msg, "\n", "\r\n") + "\r\n"
			_, _ = io.WriteString(channel, formatted)
		}
	}

	// Client to shell. End of input is the terminal's own end-of-file character
	// rather than closing the master: closing it sends the shell a SIGHUP, which
	// kills a command that has already produced its output — `ssh -tt host cmd`
	// from a script closes its stdin immediately, so the shell must be allowed to
	// run to completion. Tracked via stdinWG so session() closes channel and
	// awaits exit before returning (no leaked pooled buffer or OnActivity call).
	copyStdin := func() {
		copyPooled(ptmx, wrapActivityReader(channel, cfg))
		_, _ = ptmx.Write([]byte{ptyEOF})
	}
	if stdinWG != nil {
		stdinWG.Go(copyStdin)
	} else {
		go copyStdin()
	}
	// Wait for the shell to exit in parallel with draining ptmx -> channel.
	// Use an activity-aware drain so slow consumers / high-RTT links never
	// suffer silent output truncation while still unblocking if a background
	// child holds the slave PTY FD open without producing output.
	var ptyProgress drainProgress
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- waitFn()
	}()
	copyDone := make(chan struct{})
	go func() {
		defer close(copyDone)
		copyPooledTracked(channel, ptmx, &ptyProgress)
	}()

	waitErr := <-waitCh
	waitPostExitDrain(ctx, copyDone, &ptyProgress, termFile.close)
	return exitCode(waitErr, logf, spec)
}

// runSFTP serves the built-in pure-Go SFTP subsystem over channel so modern
// scp (OpenSSH >= 9.0), sftp, and IDE file transfer work without an image
// sftp-server binary and without writing temp files to a full root disk.
func runSFTP(
	ctx context.Context,
	channel ssh.Channel,
	user string,
	cfg Config,
	logf func(string, ...any),
	stdinWG *sync.WaitGroup,
) int {
	sftpEnv := resolveSessionEnv(cfg.Env, sessionSpec{user: user}, cfg)
	dir := resolveWorkDirForConfig(cfg, sftpEnv)
	if shouldDropCredentials(cfg) || len(cfg.SFTPCommand) > 0 {
		return runSFTPSubprocess(ctx, channel, user, dir, sftpEnv, cfg, logf, stdinWG)
	}
	stop := context.AfterFunc(ctx, func() {
		_ = channel.Close()
	})
	defer stop()
	var opts []sftp.ServerOption
	if dir != "" {
		opts = append(opts, sftp.WithServerWorkingDirectory(dir))
	}
	rwc := &activityReadWriteCloser{ReadWriteCloser: channel, onActivity: cfg.OnActivity}
	srv, err := sftp.NewServer(rwc, opts...)
	if err != nil {
		logf("Could not start SFTP subsystem", "err", err.Error())
		return 1
	}
	// Do not call srv.Close() before returning: sftp.Server.Serve() already
	// closes every open file handle, while srv.Close() closes the underlying
	// SSH channel and would prevent session() from sending exit-status 0
	// (which OpenSSH scp requires to exit cleanly).
	if err := srv.Serve(); err != nil && !errors.Is(err, io.EOF) {
		logf("SFTP subsystem stopped with error", "err", err.Error())
		return 1
	}
	return 0
}

func runSFTPSubprocess(
	ctx context.Context,
	channel ssh.Channel,
	user, dir string,
	env []string,
	cfg Config,
	logf func(string, ...any),
	stdinWG *sync.WaitGroup,
) int {
	if len(cfg.SFTPCommand) == 0 {
		logf("Refusing in-process SFTP with dropped credentials and no SFTPCommand configured", "user", user)
		return 1
	}
	cmd := commandForConfig(ctx, cfg, cfg.SFTPCommand[0], cfg.SFTPCommand[1:]...)
	cmd.Env = env
	cmd.Dir = dir
	if _, err := applyCredential(cmd, cfg); err != nil {
		logf("Could not configure SFTP credentials", "user", user, "err", err.Error())
		return 1
	}
	err := runPipedCommand(
		ctx,
		cmd,
		cfg,
		wrapActivityReader(channel, cfg),
		&activityWriter{w: channel, onActivity: cfg.OnActivity},
		channel.Stderr(),
		stdinWG,
	)
	return exitCode(err, logf, sessionSpec{user: user, command: "sftp"})
}

type stdioReadWriteCloser struct {
	io.Reader
	io.WriteCloser
}

// ServeSFTPStdio serves the pure-Go SFTP subsystem over an arbitrary stdio pair.
// Used by `devbox-init --sftp-server` when SFTP runs in a credential-dropped
// child process.
func ServeSFTPStdio(r io.Reader, w io.WriteCloser, workDir string) error {
	var opts []sftp.ServerOption
	if dir := resolveWorkDir(workDir, nil); dir != "" {
		opts = append(opts, sftp.WithServerWorkingDirectory(dir))
	}
	srv, err := sftp.NewServer(&stdioReadWriteCloser{Reader: r, WriteCloser: w}, opts...)
	if err != nil {
		return err
	}
	if err := srv.Serve(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

type activityWriter struct {
	w          io.Writer
	onActivity func()
}

func (a *activityWriter) Write(p []byte) (int, error) {
	n, err := a.w.Write(p)
	if n > 0 && a.onActivity != nil {
		a.onActivity()
	}
	return n, err
}

func notifyActivity(cfg Config) {
	if cfg.OnActivity != nil {
		cfg.OnActivity()
	}
}

func wrapActivityReader(r io.Reader, cfg Config) io.Reader {
	if cfg.OnActivity == nil {
		return r
	}
	return &activityReader{r: r, onActivity: cfg.OnActivity}
}

type activityReader struct {
	r          io.Reader
	onActivity func()
}

func (a *activityReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if n > 0 && a.onActivity != nil {
		a.onActivity()
	}
	return n, err
}

type activityReadWriteCloser struct {
	io.ReadWriteCloser
	onActivity func()
}

func (a *activityReadWriteCloser) Read(p []byte) (int, error) {
	n, err := a.ReadWriteCloser.Read(p)
	if n > 0 && a.onActivity != nil {
		a.onActivity()
	}
	return n, err
}

func (a *activityReadWriteCloser) Write(p []byte) (int, error) {
	n, err := a.ReadWriteCloser.Write(p)
	if n > 0 && a.onActivity != nil {
		a.onActivity()
	}
	return n, err
}

// runPipedCommand connects cmd's stdio through explicit os.Pipe pairs so
// os/exec never allocates internal pipes or copy goroutines that would leak
// when cfg.PrepareWait reaps the child without calling cmd.Wait. Both stdout
// and stderr pipes are drained completely before waitFn returns.
func runPipedCommand(
	ctx context.Context,
	cmd *exec.Cmd,
	cfg Config,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	stdinWG *sync.WaitGroup,
) error {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return err
	}

	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// Put piped commands in their own process group so cancellation kills the
	// entire command tree (not just /bin/sh leaving grandchildren holding pipes).
	cmd.SysProcAttr.Setpgid = true

	waitFn, err := prepareCommandWait(ctx, cfg, cmd, cmd.Start)
	// Close the child ends in the parent immediately so EOF propagates as soon
	// as the child exits (or clean up all ends on start failure).
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()
	if err != nil {
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		return err
	}

	var closeStdinOnce, closeStdoutOnce, closeStderrOnce sync.Once
	closeStdin := func() { closeStdinOnce.Do(func() { _ = stdinW.Close() }) }
	closeStdout := func() { closeStdoutOnce.Do(func() { _ = stdoutR.Close() }) }
	closeStderr := func() { closeStderrOnce.Do(func() { _ = stderrR.Close() }) }
	defer closeStdin()
	defer closeStdout()
	defer closeStderr()

	stopIO := context.AfterFunc(ctx, func() {
		closeStdin()
		closeStdout()
		closeStderr()
	})
	defer stopIO()

	copyStdin := func() {
		copyPooled(stdinW, stdin)
		closeStdin()
	}
	if stdinWG != nil {
		stdinWG.Go(copyStdin)
	} else {
		go copyStdin()
	}

	var outProgress drainProgress
	var outWG sync.WaitGroup
	outWG.Go(func() {
		defer closeStdout()
		copyPooledTracked(stdout, stdoutR, &outProgress)
	})
	outWG.Go(func() {
		defer closeStderr()
		copyPooledTracked(stderr, stderrR, &outProgress)
	})

	waitErr := waitFn()
	outDone := make(chan struct{})
	go func() {
		outWG.Wait()
		close(outDone)
	}()
	waitPostExitDrain(ctx, outDone, &outProgress, func() {
		closeStdout()
		closeStderr()
	})
	return waitErr
}

const postExitIdleDrainWindow = 100 * time.Millisecond

type drainProgress struct {
	activeWrites atomic.Int32
	lastProgress atomic.Int64
}

func (p *drainProgress) markProgress() {
	p.lastProgress.Store(time.Now().UnixNano())
}

// copyPooledTracked copies src to dst using the shared 32 KiB buffer pool while
// updating p whenever bytes are read or actively blocked in dst.Write. This
// distinguishes active SSH channel flow-control backpressure from an idle
// background grandchild holding an output FD open.
func copyPooledTracked(dst io.Writer, src io.Reader, p *drainProgress) {
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	buf := *bufPtr
	for {
		nr, rerr := src.Read(buf)
		if nr > 0 {
			p.markProgress()
			p.activeWrites.Add(1)
			nw, werr := dst.Write(buf[:nr])
			p.activeWrites.Add(-1)
			if nw > 0 {
				p.markProgress()
			}
			if werr != nil || nw != nr {
				return
			}
		}
		if rerr != nil {
			return
		}
	}
}

// waitPostExitDrain waits for copyDone to drain completely after a child exits.
// While data is actively flowing or blocked in SSH channel Write (backpressure),
// it keeps waiting so slow consumers and high-RTT links never lose buffered
// bytes. Only once no write is in flight and no bytes have arrived for
// postExitIdleDrainWindow (e.g. a silent background child holding the FD open)
// does it invoke closeFDs to unblock the reader.
func waitPostExitDrain(ctx context.Context, copyDone <-chan struct{}, p *drainProgress, closeFDs func()) {
	exitAt := time.Now().UnixNano()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-copyDone:
			return
		case <-ctx.Done():
			closeFDs()
			<-copyDone
			return
		case <-ticker.C:
			if p.activeWrites.Load() > 0 {
				continue
			}
			last := max(p.lastProgress.Load(), exitAt)
			if time.Since(time.Unix(0, last)) >= postExitIdleDrainWindow {
				closeFDs()
				<-copyDone
				return
			}
		}
	}
}

func commandForConfig(ctx context.Context, cfg Config, name string, args ...string) *exec.Cmd {
	if cfg.PrepareWait != nil {
		// PrepareWait bypasses cmd.Wait; avoid exec.CommandContext so os/exec
		// does not start a watchCtx goroutine that only cmd.Wait cleans up.
		return exec.Command(name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		if pid > 0 {
			if err := syscall.Kill(-pid, syscall.SIGKILL); err == nil {
				return nil
			}
		}
		return cmd.Process.Kill()
	}
	return cmd
}

func prepareCommandWait(
	ctx context.Context, cfg Config, cmd *exec.Cmd, start func() error,
) (func() error, error) {
	wrappedStart := func() error {
		return startWithNoNewPrivs(cfg, start)
	}
	if cfg.PrepareWait == nil {
		if err := wrappedStart(); err != nil {
			return nil, err
		}
		return cmd.Wait, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	waitFn, err := cfg.PrepareWait(cmd, wrappedStart)
	if err != nil {
		return nil, err
	}
	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	var (
		killMu sync.Mutex
		exited bool
	)
	killDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(killDone)
		killMu.Lock()
		defer killMu.Unlock()
		if !exited && pid > 0 {
			// Signal the child's entire process group (-pid) by captured PID
			// rather than cmd.Process.Kill so grandchildren holding pipes/TTYs
			// are terminated and this never races with cmd.Process.Release.
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	return func() error {
		waitErr := waitFn()
		killMu.Lock()
		exited = true
		killMu.Unlock()
		if !stopCancel() {
			<-killDone
		}
		return waitErr
	}, nil
}

// terminal owns the PTY of a running session so a window-change that arrives
// after the shell started still reaches it and shutdown can close it safely
// without racing pty.Setsize.
type terminal struct {
	mu   sync.Mutex
	ptmx *os.File
}

func (t *terminal) attach(ptmx *os.File, dims *pty.Winsize) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ptmx = ptmx
	if ptmx != nil && dims != nil {
		_ = pty.Setsize(ptmx, dims)
	}
}

func (t *terminal) resize(dims *pty.Winsize) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ptmx != nil {
		_ = pty.Setsize(t.ptmx, dims)
	}
}

func (t *terminal) close() {
	t.mu.Lock()
	f := t.ptmx
	t.ptmx = nil
	t.mu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

// logger returns a non-nil sink so call sites never repeat the nil check.
func logger(cfg Config) func(string, ...any) {
	if cfg.Logf != nil {
		return cfg.Logf
	}
	return func(string, ...any) {}
}

// exitCode turns a Wait result into a status. A session killed by a signal has
// no exit code, and reporting 1 for it is the convention clients expect.
func exitCode(err error, logf func(string, ...any), spec sessionSpec) int {
	if err == nil {
		return 0
	}
	var statusErr interface{ ExitStatus() int }
	if errors.As(err, &statusErr) {
		if code := statusErr.ExitStatus(); code > 0 {
			return code
		}
		return 1
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		if code := exitErr.ExitCode(); code > 0 {
			return code
		}
		return 1
	}
	logf("SSH session failed", "user", spec.user, "command", spec.command, "err", err.Error())
	return 1
}

func sendExitStatus(channel ssh.Channel, code uint32) error {
	_, err := channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
	return err
}

func termOrDefault(term string) string {
	if term == "" {
		return "xterm-256color"
	}
	return term
}

// parsePTYRequest reads the terminal name and the initial size from a pty-req.
func parsePTYRequest(payload []byte) (string, *pty.Winsize) {
	term, rest := parseStringWithRest(payload)
	return strings.TrimSpace(term), parseDims(rest)
}

// parseWindowChange reads a new size from a window-change: columns and rows
// first, then the pixel dimensions that terminals normally leave at zero.
func parseWindowChange(payload []byte) *pty.Winsize {
	return parseDims(payload)
}

// parseDims decodes the four big-endian uint32 fields that follow the terminal
// name in both pty-req and window-change: columns, rows, then the pixel
// dimensions terminals normally leave at zero.
func parseDims(b []byte) *pty.Winsize {
	if len(b) < 16 {
		return nil
	}
	read := func(i int) uint16 {
		return uint16(binary.BigEndian.Uint32(b[i:]))
	}
	dims := &pty.Winsize{Cols: read(0), Rows: read(4), X: read(8), Y: read(12)}
	if dims.Cols == 0 || dims.Rows == 0 {
		// A zero size makes the shell's line editor unusable; the PTY default is
		// better than nothing.
		return nil
	}
	return dims
}

// parseString reads a length-prefixed string at the start of a payload.
func parseString(payload []byte) string {
	s, _ := parseStringWithRest(payload)
	return strings.TrimSpace(s)
}

// parseStringWithRest splits an SSH string off the front of a payload.
func parseStringWithRest(payload []byte) (string, []byte) {
	if len(payload) < 4 {
		return "", nil
	}
	length := binary.BigEndian.Uint32(payload[:4])
	if uint64(length) > uint64(len(payload)-4) {
		return "", nil
	}
	end := 4 + int(length)
	return string(payload[4:end]), payload[end:]
}

// directTCPIP is the payload of a direct-tcpip channel open (RFC 4254 7.2).
type directTCPIP struct {
	Host     string
	Port     uint32
	OrigHost string
	OrigPort uint32
}

// forwardDialTimeout bounds how long a forward waits for its target to answer.
const forwardDialTimeout = 10 * time.Second

// forward serves `ssh -L`: VS Code Remote, a Jupyter tunnel and the like reach a
// port inside the devbox through the session the user already authenticated.
// Only literal loopback IP targets are dialled ("localhost" is normalized to
// 127.0.0.1 with ::1 fallback rather than resolving via /etc/hosts or DNS),
// so the devbox's SSH port is never an SSRF hop into the cluster network.
func forward(ctx context.Context, newChannel ssh.NewChannel, cfg Config) {
	logf := logger(cfg)
	var req directTCPIP
	if err := ssh.Unmarshal(newChannel.ExtraData(), &req); err != nil || req.Port == 0 || req.Port > 65535 {
		_ = newChannel.Reject(ssh.ConnectionFailed, "malformed direct-tcpip request")
		return
	}
	dialHosts, ok := normalizeForwardHosts(req.Host)
	if !ok {
		_ = newChannel.Reject(ssh.Prohibited, "only loopback destinations may be forwarded")
		return
	}
	upstream, err := dialLoopbackTargets(ctx, dialHosts, req.Port)
	if err != nil {
		_ = newChannel.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	channel, requests, err := newChannel.Accept()
	if err != nil {
		_ = upstream.Close()
		logf("Could not accept SSH channel", "err", err.Error())
		return
	}
	go ssh.DiscardRequests(requests)

	notifyActivity(cfg)
	stop := context.AfterFunc(ctx, func() {
		_ = channel.Close()
		_ = upstream.Close()
	})
	defer stop()
	var wg sync.WaitGroup
	wg.Go(func() {
		copyPooled(upstream, wrapActivityReader(channel, cfg))
		if tcp, ok := upstream.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	})
	wg.Go(func() {
		copyPooled(channel, wrapActivityReader(upstream, cfg))
		_ = channel.CloseWrite()
	})
	wg.Wait()
	_ = channel.Close()
	_ = upstream.Close()
}

func dialLoopbackTargets(ctx context.Context, hosts []string, port uint32) (net.Conn, error) {
	portStr := strconv.FormatUint(uint64(port), 10)
	dialer := net.Dialer{Timeout: forwardDialTimeout}
	var lastErr error
	for _, host := range hosts {
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, portStr))
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

// normalizeForwardHosts maps a loopback forward target to literal loopback IPs
// so DialContext never performs DNS or /etc/hosts resolution on "localhost".
func normalizeForwardHosts(host string) ([]string, bool) {
	if strings.EqualFold(host, "localhost") {
		return []string{loopbackIPv4, loopbackIPv6}, true
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return nil, false
	}
	return []string{ip.String()}, true
}

// loopbackHost reports whether a forward target names this devbox itself.
func loopbackHost(host string) bool {
	_, ok := normalizeForwardHosts(host)
	return ok
}
