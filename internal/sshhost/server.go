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
	"strconv"
	"strings"
	"sync"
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

	// defaultHandshakeTimeout bounds how long an unauthenticated TCP connection
	// may hold a server goroutine before completing the SSH handshake.
	defaultHandshakeTimeout = 30 * time.Second
	// defaultMaxConnections caps concurrent SSH connections served per DevBox.
	defaultMaxConnections = 64
	// defaultMaxAuthTries caps authentication attempts per connection.
	defaultMaxAuthTries = 6
)

var shouldDropCredentials = needsCredentialDrop

// Config describes the built-in server. It exists because a devbox image may
// carry no sshd at all (the NVIDIA PyTorch images ship none), and the user must
// still be able to open a session.
type Config struct {
	// Addr is the listen address, e.g. ":22".
	Addr string
	// HostKey signs the server side of the handshake.
	HostKey ssh.Signer
	// AuthorizedKeys are the only identities that may log in.
	AuthorizedKeys []ssh.PublicKey
	// AuthorizedKeysPath, when set, is re-read on every authentication attempt.
	// That is what lets the operator add a key to the mounted secret without
	// replacing a running pod, which would drop every GPU process with it.
	AuthorizedKeysPath string
	// Shell is the interactive login shell, /bin/bash by default.
	Shell string
	// Wrapper, when non-empty, prefixes every spawned shell or exec command
	// (e.g. []string{"/proc/self/exe", "--exec-trimmed", "--"}). It is how the
	// built-in server hands sessions the same trimmed capability set the
	// supervised entrypoint gets.
	Wrapper []string
	// Env is the environment handed to sessions. Callers pass the init
	// process's own environment so the image's PATH is inherited.
	Env []string
	// HandshakeTimeout caps the unauthenticated SSH handshake duration.
	// Non-positive values default to defaultHandshakeTimeout (30s).
	HandshakeTimeout time.Duration
	// MaxConnections caps concurrent SSH connections. Non-positive values
	// default to defaultMaxConnections (64).
	MaxConnections int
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

// allowedKeys returns the keys a connection may authenticate with. A path wins
// over the in-memory list, so a rotated key file takes effect at the next login
// rather than at the next pod restart. A read failure falls back to the copy
// loaded at start: a transient mount problem should not lock the user out.
func (c Config) allowedKeys() ([]ssh.PublicKey, error) {
	if c.AuthorizedKeysPath == "" {
		return c.AuthorizedKeys, nil
	}
	raw, err := os.ReadFile(c.AuthorizedKeysPath)
	if err != nil {
		if len(c.AuthorizedKeys) > 0 {
			return c.AuthorizedKeys, nil
		}
		return nil, fmt.Errorf("read authorized keys: %w", err)
	}
	keys, err := AuthorizedKeys(strings.Split(string(raw), "\n"))
	if err != nil {
		if len(c.AuthorizedKeys) > 0 {
			return c.AuthorizedKeys, nil
		}
		return nil, err
	}
	// An empty file is the operator having removed every key, and refusing every
	// login is the right answer: reviving the keys the pod started with would
	// keep access open after the user asked for it to be closed.
	return keys, nil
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
		cfg.Shell = "/bin/bash"
	}
	logf := logger(cfg)

	server := &ssh.ServerConfig{
		MaxAuthTries: defaultMaxAuthTries,
		// Key only: a password prompt turns the devbox into an unthrottled brute
		// force target, and the operator already distributes public keys.
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			allowed, err := cfg.allowedKeys()
			if err != nil {
				logf("Could not read authorized keys", "err", err.Error())
				return nil, err
			}
			for _, candidate := range allowed {
				if keysEqual(candidate, key) {
					logf("Accepted SSH key", "user", conn.User(), "fingerprint", ssh.FingerprintSHA256(key))
					return nil, nil
				}
			}
			return nil, fmt.Errorf("key %s is not authorized", ssh.FingerprintSHA256(key))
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

	// Cancellation has to unblock the accept loop; nothing else closes the
	// listener while it waits in Accept.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = listener.Close()
		case <-stop:
		}
	}()

	maxConns := cfg.MaxConnections
	if maxConns <= 0 {
		maxConns = defaultMaxConnections
	}
	sem := make(chan struct{}, maxConns)

	var wg sync.WaitGroup
	for {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			if ctx.Err() != nil || errors.Is(acceptErr, net.ErrClosed) {
				wg.Wait()
				return nil
			}
			return fmt.Errorf("accept: %w", acceptErr)
		}
		select {
		case sem <- struct{}{}:
		default:
			logf("Rejected SSH connection: connection limit reached", "remote", conn.RemoteAddr().String(), "limit", maxConns)
			_ = conn.Close()
			continue
		}
		wg.Go(func() {
			defer func() { <-sem }()
			handle(ctx, conn, server, cfg)
		})
	}
}

// handle runs the handshake and then one goroutine per session channel until
// the client goes away.
func handle(ctx context.Context, conn net.Conn, server *ssh.ServerConfig, cfg Config) {
	logf := logger(cfg)
	defer func() { _ = conn.Close() }()

	handshakeTimeout := cfg.HandshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = defaultHandshakeTimeout
	}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	sshConn, chans, reqs, err := ssh.NewServerConn(conn, server)
	if err != nil {
		// Common and not actionable: port scanners, probes and clients that gave
		// up during the handshake all land here.
		logf("SSH handshake failed", "remote", conn.RemoteAddr().String(), "err", err.Error())
		return
	}
	_ = conn.SetDeadline(time.Time{})
	defer func() { _ = sshConn.Close() }()

	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	revFwd := newReverseForwarder(connCtx, sshConn, cfg, logf)
	defer revFwd.CloseAll()
	stopRev := context.AfterFunc(connCtx, revFwd.CloseAll)
	defer stopRev()
	go revFwd.handleGlobalRequests(reqs)

	for newChannel := range chans {
		switch newChannel.ChannelType() {
		case "session":
		case "direct-tcpip":
			go forward(connCtx, newChannel, cfg)
			continue
		default:
			_ = newChannel.Reject(ssh.UnknownChannelType, "only sessions and local port forwarding are supported")
			continue
		}
		channel, requests, acceptErr := newChannel.Accept()
		if acceptErr != nil {
			logf("Could not accept SSH channel", "err", acceptErr.Error())
			continue
		}
		go session(connCtx, sshConn, channel, requests, cfg)
	}
}

// session serves one channel. It keeps reading requests after the shell starts,
// because window-change arrives for the whole life of the session; a session
// that stopped reading would leave resized terminals at their original size.
func session(ctx context.Context, sshConn ssh.Conn, channel ssh.Channel, requests <-chan *ssh.Request, cfg Config) {
	logf := logger(cfg)
	user := sshConn.User()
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
	)
	defer func() { agentFwd.Close() }()

	for {
		select {
		case <-ctx.Done():
			return
		case <-finished:
			// The shell already sent its exit status. Closing the channel here
			// is what the client reads as EOF: without it `ssh host cmd` blocks
			// even though the command is long gone.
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
				fwd, err := startAgentForwarder(ctx, sshConn, cfg, logf)
				if err != nil {
					logf("Could not start SSH agent forwarding", "user", user, "err", err.Error())
					_ = req.Reply(false, nil)
					continue
				}
				agentFwd = fwd
				_ = req.Reply(true, nil)
			case "shell", "exec":
				if started {
					_ = req.Reply(false, nil)
					continue
				}
				started = true
				_ = req.Reply(true, nil)
				notifyActivity(cfg)
				spec = sessionSpec{
					term:      term,
					dims:      dims,
					user:      user,
					pty:       ptyReq,
					agentSock: agentFwd.SocketPath(),
				}
				if req.Type == "exec" {
					spec.command = parseString(req.Payload)
				}
				fwd := agentFwd
				go func() {
					defer close(finished)
					code := runShell(ctx, channel, termFile, spec, cfg, logf)
					fwd.Close()
					_ = sendExitStatus(channel, uint32(code))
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
					code := runSFTP(ctx, channel, user, cfg, logf)
					fwd.Close()
					_ = sendExitStatus(channel, uint32(code))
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
) int {
	shell, args := cfg.Shell, []string(nil)
	if spec.command != "" {
		shell, args = "/bin/sh", []string{"-c", spec.command}
	}

	cmd := sessionCommand(ctx, cfg, shell, args)
	cmd.Env = resolveSessionEnv(cfg.Env, spec, cfg)
	// Sessions start in configured WorkDir when it exists, falling back to the
	// user's home. A missing directory (a distroless image, or the test host)
	// leaves the inherited working directory rather than failing every command.
	cmd.Dir = resolveWorkDir(cfg.WorkDir, cmd.Env)
	cred, credErr := applyCredential(cmd, cfg)
	if credErr != nil {
		logf("Could not configure session credentials", "user", spec.user, "err", credErr.Error())
		return 1
	}

	if !spec.pty && spec.command != "" {
		// No PTY: a plain command run, where stderr stays separate from stdout.
		err := runPipedCommand(ctx, cmd, cfg, wrapActivityReader(channel, cfg), channel, channel.Stderr())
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
	defer func() {
		termFile.attach(nil, nil)
		_ = ptmx.Close()
	}()

	// Print optional diagnostic banner (e.g. recent OOM or full-disk warnings)
	// only on interactive login shells, never on exec or SFTP streams.
	if spec.command == "" && cfg.Banner != nil {
		if msg := strings.TrimSpace(cfg.Banner()); msg != "" {
			formatted := strings.ReplaceAll(msg, "\n", "\r\n") + "\r\n"
			_, _ = io.WriteString(channel, formatted)
		}
	}

	// Client to shell. End of input is the terminal's own end-of-file character
	// rather than closing the master: closing it sends the shell a SIGHUP, which
	// kills a command that has already produced its output — `ssh -tt host cmd`
	// from a script closes its stdin immediately, so the shell must be allowed to
	// run to completion.
	go func() {
		_, _ = io.Copy(ptmx, wrapActivityReader(channel, cfg))
		_, _ = ptmx.Write([]byte{ptyEOF})
	}()
	_, _ = io.Copy(channel, ptmx)

	return exitCode(waitFn(), logf, spec)
}

// runSFTP serves the built-in pure-Go SFTP subsystem over channel so modern
// scp (OpenSSH >= 9.0), sftp, and IDE file transfer work without an image
// sftp-server binary and without writing temp files to a full root disk.
func runSFTP(ctx context.Context, channel ssh.Channel, user string, cfg Config, logf func(string, ...any)) int {
	sftpEnv := resolveSessionEnv(cfg.Env, sessionSpec{user: user}, cfg)
	dir := resolveWorkDir(cfg.WorkDir, sftpEnv)
	if shouldDropCredentials(cfg) {
		return runSFTPSubprocess(ctx, channel, user, dir, sftpEnv, cfg, logf)
	}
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

	go func() {
		_, _ = io.Copy(stdinW, stdin)
		closeStdin()
	}()

	var outWG sync.WaitGroup
	outWG.Go(func() {
		defer closeStdout()
		_, _ = io.Copy(stdout, stdoutR)
	})
	outWG.Go(func() {
		defer closeStderr()
		_, _ = io.Copy(stderr, stderrR)
	})

	outWG.Wait()
	return waitFn()
}

func commandForConfig(ctx context.Context, cfg Config, name string, args ...string) *exec.Cmd {
	if cfg.PrepareWait != nil {
		// PrepareWait bypasses cmd.Wait; avoid exec.CommandContext so os/exec
		// does not start a watchCtx goroutine that only cmd.Wait cleans up.
		return exec.Command(name, args...)
	}
	return exec.CommandContext(ctx, name, args...)
}

func prepareCommandWait(
	ctx context.Context, cfg Config, cmd *exec.Cmd, start func() error,
) (func() error, error) {
	if cfg.PrepareWait == nil {
		if err := start(); err != nil {
			return nil, err
		}
		return cmd.Wait, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	waitFn, err := cfg.PrepareWait(cmd, start)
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
			// Signal by captured PID rather than cmd.Process.Kill so this
			// never races with cmd.Process.Release inside PrepareWait's waitFn.
			_ = syscall.Kill(pid, syscall.SIGKILL)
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

// sessionCommand constructs the session's exec.Cmd, allocating a fresh slice
// when Wrapper is configured so concurrent sessions never mutate shared
// backing arrays.
func sessionCommand(ctx context.Context, cfg Config, shell string, args []string) *exec.Cmd {
	if len(cfg.Wrapper) == 0 {
		return commandForConfig(ctx, cfg, shell, args...)
	}
	wrappedArgs := make([]string, 0, len(cfg.Wrapper)+len(args))
	wrappedArgs = append(wrappedArgs, cfg.Wrapper[1:]...)
	wrappedArgs = append(wrappedArgs, shell)
	wrappedArgs = append(wrappedArgs, args...)
	return commandForConfig(ctx, cfg, cfg.Wrapper[0], wrappedArgs...)
}

// terminal owns the PTY of a running session so a window-change that arrives
// after the shell started still reaches it.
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

// keysEqual compares two public keys by their wire encoding. Comparing the
// marshalled form rather than a string is what makes a certificate differ from
// the plain key it wraps, which is the behaviour we want: the operator lists
// plain keys, and an accepted certificate must name one of them explicitly.
func keysEqual(a, b ssh.PublicKey) bool {
	if a == nil || b == nil {
		return false
	}
	return bytes.Equal(a.Marshal(), b.Marshal())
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
	length := int(payload[0])<<24 | int(payload[1])<<16 | int(payload[2])<<8 | int(payload[3])
	if length < 0 || 4+length > len(payload) {
		return "", nil
	}
	return string(payload[4 : 4+length]), payload[4+length:]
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
// Only loopback targets are dialled, so the devbox's SSH port is not a hop into
// the cluster network with the devbox's network identity.
func forward(ctx context.Context, newChannel ssh.NewChannel, cfg Config) {
	logf := logger(cfg)
	var req directTCPIP
	if err := ssh.Unmarshal(newChannel.ExtraData(), &req); err != nil {
		_ = newChannel.Reject(ssh.ConnectionFailed, "malformed direct-tcpip request")
		return
	}
	if !loopbackHost(req.Host) {
		_ = newChannel.Reject(ssh.Prohibited, "only loopback destinations may be forwarded")
		return
	}
	target := net.JoinHostPort(req.Host, strconv.FormatUint(uint64(req.Port), 10))
	dialer := net.Dialer{Timeout: forwardDialTimeout}
	upstream, err := dialer.DialContext(ctx, "tcp", target)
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
		_, _ = io.Copy(upstream, wrapActivityReader(channel, cfg))
		if tcp, ok := upstream.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	})
	wg.Go(func() {
		_, _ = io.Copy(channel, upstream)
		_ = channel.CloseWrite()
	})
	wg.Wait()
	_ = channel.Close()
	_ = upstream.Close()
}

// loopbackHost reports whether a forward target names this devbox itself.
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
