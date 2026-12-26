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
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	testComment   = "devbox-1"
	testEcho      = "echo hello-from-the-devbox"
	testHello     = "hello-from-the-devbox"
	testUser      = "root"
	testPathEnv   = "PATH=/usr/bin"
	testCoderUser = "coder"
	testDevUser   = "dev"
)

// newSigner returns a throwaway ed25519 key, used for both host keys and
// client identities.
func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	return signer
}

// writeAuthorizedKeys stages a key file exactly as the operator's secret
// projection does.
func writeAuthorizedKeys(t *testing.T, keys ...ssh.PublicKey) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), SSHAuthorizedKeysFile)
	var buf bytes.Buffer
	for _, key := range keys {
		buf.Write(ssh.MarshalAuthorizedKey(key))
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write authorized keys: %v", err)
	}
	return path
}

func TestGenerateHostKeyRoundTrips(t *testing.T) {
	private, public, err := GenerateHostKey(testComment)
	if err != nil {
		t.Fatalf("GenerateHostKey: %v", err)
	}
	if block, _ := pem.Decode(private); block == nil {
		t.Fatal("private key is not PEM encoded")
	}
	signer, err := ParseHostKey(private)
	if err != nil {
		t.Fatalf("ParseHostKey: %v", err)
	}

	line := strings.TrimSpace(string(public))
	if !strings.Contains(line, testComment) {
		t.Errorf("authorized key %q lost its comment", line)
	}
	parsed, err := AuthorizedKeys([]string{line})
	if err != nil {
		t.Fatalf("AuthorizedKeys: %v", err)
	}
	if len(parsed) != 1 || !bytes.Equal(parsed[0].Marshal(), signer.PublicKey().Marshal()) {
		t.Error("the public key does not match the private key it was derived from")
	}
}

func TestAuthorizedKeysRejectsAMalformedLine(t *testing.T) {
	// Silently skipping a bad key would lock the user out of a devbox that
	// reports Running, with nothing in the status to explain why.
	if _, err := AuthorizedKeys([]string{"ssh-ed25519 not-a-key"}); err == nil {
		t.Fatal("expected an error for a malformed key")
	}
}

func TestAuthorizedKeysSkipsBlankLinesAndComments(t *testing.T) {
	signer := newSigner(t)
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	keys, err := AuthorizedKeys([]string{"", "  ", "# a note", line})
	if err != nil {
		t.Fatalf("AuthorizedKeys: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("parsed %d keys, want 1", len(keys))
	}
}

func TestAuthorizedKeysRejectsOpenSSHOptions(t *testing.T) {
	signer := newSigner(t)
	pub := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	for _, opt := range []string{
		`command="/bin/true"`,
		"restrict",
		"no-port-forwarding",
		`no-port-forwarding,permitopen="127.0.0.1:80"`,
	} {
		line := opt + " " + pub
		if _, err := AuthorizedKeys([]string{line}); err == nil {
			t.Errorf("AuthorizedKeys accepted unsupported OpenSSH option %q", opt)
		}
	}
}

// serve starts the server and returns its address plus a stop function.
func serve(t *testing.T, cfg Config) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	addr := make(chan string, 1)
	cfg.Addr = testLoopbackListen
	cfg.Ready = func(a string) { addr <- a }

	var wg sync.WaitGroup
	wg.Go(func() {
		if err := Serve(ctx, cfg); err != nil {
			t.Errorf("Serve: %v", err)
		}
	})

	var bound string
	select {
	case bound = <-addr:
	case <-time.After(5 * time.Second):
		t.Fatal("the server never started listening")
	}
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	return bound
}

func TestServeRunsACommandForAnAuthorizedKey(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)

	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeys:     []ssh.PublicKey{client.PublicKey()},
		AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
	})

	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	session, err := conn.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer func() { _ = session.Close() }()
	var stderr bytes.Buffer
	session.Stderr = &stderr
	out, err := session.Output(testEcho)
	if err != nil {
		t.Fatalf("run command: %v (stderr %q)", err, stderr.String())
	}
	if got := strings.TrimSpace(string(out)); got != testHello {
		t.Errorf("command output = %q, want %q", got, testHello)
	}
}

// `ssh -tt` from a script asks for a terminal but leaves the size at 0x0, so
// the request has to be honoured on its own. Keying off the size instead
// quietly turned such a session into a pipe, where `tty` fails and full screen
// programs refuse to start.
func TestServeHonoursAPTYRequestOfZeroSize(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)

	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
	})

	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	session, err := conn.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer func() { _ = session.Close() }()
	if err := session.RequestPty("xterm", 0, 0, ssh.TerminalModes{}); err != nil {
		t.Fatalf("request pty: %v", err)
	}
	// The client sends no input, so its stdin closes at once. The shell must
	// still run both commands: closing the PTY master on that EOF kills it with
	// a SIGHUP after the first line, which is what made this fail on Linux.
	out, err := session.Output("tty; echo before; echo after")
	if err != nil {
		t.Fatalf("run tty: %v (output %q)", err, out)
	}
	got := string(out)
	// The driver echoes the end-of-file character the server writes when the
	// client's stdin closes, which shows up as "^D\b\b" in the captured bytes.
	for _, want := range []string{"/dev/", "before", "after"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q is missing %q", got, want)
		}
	}
}

func TestServeRefusesAnUnknownKey(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	stranger := newSigner(t)

	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
	})

	// Password auth is not offered at all, so the handshake fails rather than
	// prompting: a devbox must never answer a password guess.
	_, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(stranger)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), //nolint:gosec // the test server's key is throwaway
		Timeout:         5 * time.Second,
	})
	if err == nil {
		t.Fatal("an unauthorized key was accepted")
	}
	if !strings.Contains(err.Error(), "unable to authenticate") {
		t.Errorf("dial error = %v, want an authentication failure", err)
	}
}

// The operator adds a key to the mounted secret without restarting the pod, so
// the server has to pick it up on its own.
func TestServePicksUpAnAddedKey(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	path := writeAuthorizedKeys(t, host.PublicKey())

	addr := serve(t, Config{HostKey: host, AuthorizedKeysPath: path})

	// Adding a key file entry after the server is already up.
	if err := os.WriteFile(path, ssh.MarshalAuthorizedKey(client.PublicKey()), 0o600); err != nil {
		t.Fatalf("rewrite authorized keys: %v", err)
	}

	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial with the newly authorized key: %v", err)
	}
	_ = conn.Close()
}

func TestServeWithoutKeysFails(t *testing.T) {
	if err := Serve(context.Background(), Config{HostKey: newSigner(t)}); err == nil {
		t.Fatal("expected an error with no authorized keys")
	}
}

func TestParseDims(t *testing.T) {
	// columns=120, rows=40 as big-endian uint32, then the pixel fields a
	// terminal leaves at zero.
	payload := []byte{0, 0, 0, 120, 0, 0, 0, 40, 0, 0, 0, 0, 0, 0, 0, 0}
	dims := parseDims(payload)
	if dims == nil || dims.Cols != 120 || dims.Rows != 40 {
		t.Fatalf("dims = %+v, want 120x40", dims)
	}
	if parseDims([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}) != nil {
		t.Error("a zero size must be rejected so the PTY default applies")
	}
	if parseDims(nil) != nil {
		t.Error("a truncated payload must be rejected")
	}
}

// dialTestServer logs in to a server that admits client.
func dialTestServer(t *testing.T, host, client ssh.Signer) *ssh.Client {
	t.Helper()
	addr := serve(t, Config{HostKey: host, AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey())})
	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// `ssh -L` is how editors and notebooks reach a port inside the devbox, so a
// loopback target has to be forwarded end to end.
func TestServeForwardsALoopbackPort(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = echo.Close() }()
	go func() {
		c, acceptErr := echo.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.Copy(c, c)
	}()

	conn := dialTestServer(t, newSigner(t), newSigner(t))
	tunnel, err := conn.Dial("tcp", echo.Addr().String())
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	defer func() { _ = tunnel.Close() }()
	if _, err := tunnel.Write([]byte(testHello)); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(testHello))
	if _, err := io.ReadFull(tunnel, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != testHello {
		t.Errorf("echo = %q, want %q", buf, testHello)
	}
}

// A forward to anything but loopback would turn the devbox into a hop into the
// cluster network, carrying the devbox's network identity.
func TestServeRefusesAForwardOffTheDevBox(t *testing.T) {
	conn := dialTestServer(t, newSigner(t), newSigner(t))
	if _, err := conn.Dial("tcp", "10.0.0.1:80"); err == nil {
		t.Fatal("a forward to a non-loopback address was accepted")
	} else if !strings.Contains(err.Error(), "loopback") {
		t.Errorf("forward error = %v, want a loopback refusal", err)
	}
}

func TestLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		testHostLocalhost: true, "LOCALHOST": true, loopbackIPv4: true, "127.0.0.53": true, testLoopbackIPv6: true,
		testPrivateIPv4: false, testExampleHost: false, "": false, testWildcardIPv4: false,
	} {
		if got := loopbackHost(host); got != want {
			t.Errorf("loopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestServeRunsSessionsConcurrently(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)

	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
	})

	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Concurrent non-PTY exec sessions must not corrupt each other's argv.
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			sess, sessErr := conn.NewSession()
			if sessErr != nil {
				t.Errorf("session %d: %v", i, sessErr)
				return
			}
			defer func() { _ = sess.Close() }()
			want := fmt.Sprintf("concurrent-%d", i)
			out, runErr := sess.Output("echo " + want)
			if runErr != nil {
				t.Errorf("session %d run: %v", i, runErr)
				return
			}
			if got := strings.TrimSpace(string(out)); got != want {
				t.Errorf("session %d output = %q, want %q", i, got, want)
			}
		})
	}
	wg.Wait()

	// Exit status must propagate cleanly.
	exitSess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("exit session: %v", err)
	}
	defer func() { _ = exitSess.Close() }()
	err = exitSess.Run("exit 7")
	var exitErr *ssh.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitStatus() != 7 {
		t.Errorf("exit error = %v, want exit status 7", err)
	}

	// PTY sessions must work cleanly.
	ptySess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("pty session: %v", err)
	}
	defer func() { _ = ptySess.Close() }()
	if err := ptySess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatalf("request pty: %v", err)
	}
	out, err := ptySess.Output("tty; echo pty-concurrent-ok")
	if err != nil {
		t.Fatalf("pty output: %v (%q)", err, out)
	}
	if !strings.Contains(string(out), "/dev/") || !strings.Contains(string(out), "pty-concurrent-ok") {
		t.Errorf("pty output = %q, want tty and marker", string(out))
	}
}

func TestServeEnforcesHandshakeTimeoutAndConnectionLimit(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	addr := serve(t, Config{
		HostKey:          host,
		AuthorizedKeys:   []ssh.PublicKey{client.PublicKey()},
		HandshakeTimeout: 200 * time.Millisecond,
		MaxConnections:   1,
	})

	// Hold the single connection slot with a silent TCP connection.
	slow, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial slow: %v", err)
	}
	defer func() { _ = slow.Close() }()

	// Wait briefly so the server accepts slow before opening a second conn.
	time.Sleep(30 * time.Millisecond)

	// A second connection while the slot is full is rejected immediately.
	second, err := net.Dial("tcp", addr)
	if err == nil {
		defer func() { _ = second.Close() }()
		_ = second.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		buf := make([]byte, 16)
		if _, readErr := second.Read(buf); readErr == nil {
			t.Fatal("expected excess connection to be closed when MaxConnections=1")
		}
	}

	// After HandshakeTimeout, the silent connection is closed and a valid SSH
	// client can connect cleanly.
	time.Sleep(250 * time.Millisecond)
	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         2 * time.Second,
	})
	if err != nil {
		t.Fatalf("expected SSH login to succeed after idle handshake timed out: %v", err)
	}
	_ = conn.Close()
}

func TestServeSFTPActivityAndInteractiveBanner(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	homeDir := t.TempDir()
	var activityCount atomic.Int64

	addr := serve(t, Config{
		HostKey:        host,
		AuthorizedKeys: []ssh.PublicKey{client.PublicKey()},
		Env:            append(os.Environ(), "HOME="+homeDir),
		OnActivity: func() {
			activityCount.Add(1)
		},
		Banner: func() string {
			return "[devbox] Warning: Kernel OOM killer terminated 1 process"
		},
	})

	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// 1. SFTP subsystem supports create, read, stat, and remove relative to HOME.
	sftpClient, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatalf("sftp.NewClient: %v", err)
	}
	defer func() { _ = sftpClient.Close() }()

	f, err := sftpClient.Create("hello.txt")
	if err != nil {
		t.Fatalf("sftp create: %v", err)
	}
	if _, err := f.Write([]byte("sftp-payload")); err != nil {
		t.Fatalf("sftp write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("sftp close: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(homeDir, "hello.txt"))
	if err != nil || string(raw) != "sftp-payload" {
		t.Fatalf("uploaded file mismatch: %q, err=%v", string(raw), err)
	}
	if err := sftpClient.Remove("hello.txt"); err != nil {
		t.Fatalf("sftp remove: %v", err)
	}
	if activityCount.Load() == 0 {
		t.Fatal("expected SFTP traffic to trigger OnActivity")
	}

	// 1b. Closing stdin on an SFTP subsystem must deliver exit-status 0 before
	// closing the SSH channel, otherwise OpenSSH scp exits non-zero after transfer.
	sftpCh, sftpReqs, err := conn.OpenChannel("session", nil)
	if err != nil {
		t.Fatalf("open sftp channel: %v", err)
	}
	defer func() { _ = sftpCh.Close() }()
	ok, err := sftpCh.SendRequest("subsystem", true, ssh.Marshal(struct{ Name string }{"sftp"}))
	if err != nil || !ok {
		t.Fatalf("request sftp subsystem: ok=%v err=%v", ok, err)
	}
	_ = sftpCh.CloseWrite()
	gotExitStatus := false
	for req := range sftpReqs {
		if req.Type == "exit-status" && len(req.Payload) == 4 {
			var status struct{ Code uint32 }
			if err := ssh.Unmarshal(req.Payload, &status); err != nil {
				t.Fatalf("unmarshal exit-status: %v", err)
			}
			if status.Code != 0 {
				t.Fatalf("sftp exit-status = %d, want 0", status.Code)
			}
			gotExitStatus = true
		}
	}
	if !gotExitStatus {
		t.Fatal("sftp channel closed without delivering exit-status 0")
	}

	// 2. Non-interactive exec must NOT include the MOTD banner.
	execSess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("exec session: %v", err)
	}
	defer func() { _ = execSess.Close() }()
	execOut, err := execSess.Output("echo clean-exec")
	if err != nil {
		t.Fatalf("exec output: %v", err)
	}
	if got := strings.TrimSpace(string(execOut)); got != "clean-exec" {
		t.Fatalf("exec output = %q, want clean-exec without banner", got)
	}

	// 3. Interactive PTY shell MUST display the diagnostic banner.
	ptySess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("pty session: %v", err)
	}
	defer func() { _ = ptySess.Close() }()
	if err := ptySess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatalf("request pty: %v", err)
	}
	stdin, err := ptySess.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	var outBuf bytes.Buffer
	ptySess.Stdout = &outBuf
	if err := ptySess.Shell(); err != nil {
		t.Fatalf("shell: %v", err)
	}
	_, _ = io.WriteString(stdin, "exit\n")
	_ = ptySess.Wait()
	if !strings.Contains(outBuf.String(), "Kernel OOM killer terminated 1 process") {
		t.Fatalf("interactive shell output missing diagnostic banner: %q", outBuf.String())
	}
}

type testReapedExitError int

func (e testReapedExitError) Error() string   { return fmt.Sprintf("exit status %d", int(e)) }
func (e testReapedExitError) ExitStatus() int { return int(e) }

// newDirectReapPrepareWait mimics initroot.PrepareCommandWait on both Linux
// and macOS: it enforces that cmd only carries nil or *os.File stdio
// descriptors, reaps the child directly via syscall.Wait4 + Process.Release,
// and never calls cmd.Wait().
func newDirectReapPrepareWait(
	t *testing.T, calls *atomic.Int64,
) func(*exec.Cmd, func() error) (func() error, error) {
	t.Helper()
	isNilOrFile := func(v any) bool {
		if v == nil {
			return true
		}
		_, ok := v.(*os.File)
		return ok
	}
	return func(cmd *exec.Cmd, start func() error) (func() error, error) {
		if !isNilOrFile(cmd.Stdin) || !isNilOrFile(cmd.Stdout) || !isNilOrFile(cmd.Stderr) {
			return nil, errors.New("prepare wait received non-*os.File stdio descriptor")
		}
		if err := start(); err != nil {
			return nil, err
		}
		calls.Add(1)
		pid := cmd.Process.Pid
		return func() error {
			var ws syscall.WaitStatus
			for {
				_, err := syscall.Wait4(pid, &ws, 0, nil)
				if errors.Is(err, syscall.EINTR) {
					continue
				}
				_ = cmd.Process.Release()
				if err != nil {
					return err
				}
				if ws.Signaled() {
					return testReapedExitError(128 + int(ws.Signal()))
				}
				if code := ws.ExitStatus(); code != 0 {
					return testReapedExitError(code)
				}
				return nil
			}
		}, nil
	}
}

func countOpenFDs() (int, bool) {
	for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
		entries, err := os.ReadDir(dir)
		if err == nil {
			return len(entries), true
		}
	}
	return 0, false
}

func waitForResourceCount(t *testing.T, label string, maxAllowed int, sample func() int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var last int
	for {
		runtime.GC()
		last = sample()
		if last <= maxAllowed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s leaked: got %d, want <= %d", label, last, maxAllowed)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestServeNonPTYExecWithPrepareWaitCapturesOutputWithoutLeaks(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	var prepareCalls atomic.Int64

	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
		PrepareWait:        newDirectReapPrepareWait(t, &prepareCalls),
	})

	dial := func() *ssh.Client {
		conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
			User:            testUser,
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
			HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		return conn
	}

	conn := dial()
	defer func() { _ = conn.Close() }()

	// Warm up one session so one-time runtime allocations settle before snapshotting baselines.
	warmSess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("warmup session: %v", err)
	}
	if out, runErr := warmSess.Output("echo warmup"); runErr != nil || strings.TrimSpace(string(out)) != "warmup" {
		_ = warmSess.Close()
		t.Fatalf("warmup exec = (%q, %v), want (warmup, nil)", string(out), runErr)
	}
	_ = warmSess.Close()

	baseGoroutines := runtime.NumGoroutine()
	baseFDs, hasFDs := countOpenFDs()

	// Emit 163,840 bytes (> 64 KiB kernel pipe buffer) on stdout plus stderr to
	// verify pipes drain completely before channel close with no FD/goroutine leaks.
	const largeExecCmd = `s="0123456789abcdef0123456789abcdef"; ` +
		`s="$s$s$s$s"; s="$s$s$s$s"; s="$s$s$s$s"; s="$s$s$s$s"; ` +
		`i=0; while [ "$i" -lt 20 ]; do printf '%s' "$s"; i=$((i+1)); done; ` +
		`printf 'stderr-tail-marker' >&2`
	wantOut := bytes.Repeat([]byte("0123456789abcdef"), 10240)

	for i := range 20 {
		sess, sessErr := conn.NewSession()
		if sessErr != nil {
			t.Fatalf("iter %d new session: %v", i, sessErr)
		}
		var stderr bytes.Buffer
		sess.Stderr = &stderr
		out, runErr := sess.Output(largeExecCmd)
		_ = sess.Close()
		if runErr != nil {
			t.Fatalf("iter %d run: %v (stderr=%q)", i, runErr, stderr.String())
		}
		if !bytes.Equal(out, wantOut) {
			t.Fatalf("iter %d stdout len = %d, want %d (truncated or corrupted)", i, len(out), len(wantOut))
		}
		if stderr.String() != "stderr-tail-marker" {
			t.Fatalf("iter %d stderr = %q, want stderr-tail-marker", i, stderr.String())
		}
	}

	// Non-zero exit code must propagate cleanly through PrepareWait.
	exitSess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("exit session: %v", err)
	}
	err = exitSess.Run("exit 11")
	_ = exitSess.Close()
	if exitErr, ok := errors.AsType[*ssh.ExitError](err); !ok || exitErr.ExitStatus() != 11 {
		t.Fatalf("exit session err = %v, want exit status 11", err)
	}

	// Disconnecting an active exec session must terminate the child via AfterFunc.
	cancelConn := dial()
	cancelSess, err := cancelConn.NewSession()
	if err != nil {
		_ = cancelConn.Close()
		t.Fatalf("cancel session: %v", err)
	}
	cancelStdout, err := cancelSess.StdoutPipe()
	if err != nil {
		_ = cancelSess.Close()
		_ = cancelConn.Close()
		t.Fatalf("cancel stdout pipe: %v", err)
	}
	if err := cancelSess.Start("echo ready; exec sleep 30"); err != nil {
		_ = cancelSess.Close()
		_ = cancelConn.Close()
		t.Fatalf("start sleep: %v", err)
	}
	readyBuf := make([]byte, len("ready"))
	if _, err := io.ReadFull(cancelStdout, readyBuf); err != nil {
		_ = cancelSess.Close()
		_ = cancelConn.Close()
		t.Fatalf("wait for sleep readiness: %v", err)
	}
	_ = cancelSess.Close()
	_ = cancelConn.Close()

	if prepareCalls.Load() < 23 {
		t.Fatalf("PrepareWait calls = %d, want >= 23", prepareCalls.Load())
	}
	waitForResourceCount(t, "goroutines", baseGoroutines+6, runtime.NumGoroutine)
	if hasFDs {
		waitForResourceCount(t, "open file descriptors", baseFDs+6, func() int {
			n, _ := countOpenFDs()
			return n
		})
	}
}

func TestHelperSFTPSubprocess(t *testing.T) {
	if os.Getenv("DEVBOX_TEST_SFTP_HELPER") != "1" {
		return
	}
	if err := ServeSFTPStdio(os.Stdin, os.Stdout, os.Getenv("DEVBOX_TEST_SFTP_DIR")); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestServeSFTPSubprocessWithPrepareWait(t *testing.T) {
	origDrop := shouldDropCredentials
	t.Cleanup(func() { shouldDropCredentials = origDrop })
	shouldDropCredentials = func(Config) bool { return true }

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	workDir := t.TempDir()
	host := newSigner(t)
	client := newSigner(t)
	var prepareCalls atomic.Int64

	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
		WorkDir:            workDir,
		SFTPCommand:        []string{exe, "-test.run=^TestHelperSFTPSubprocess$"},
		Env: append(
			os.Environ(),
			"DEVBOX_TEST_SFTP_HELPER=1",
			"DEVBOX_TEST_SFTP_DIR="+workDir,
		),
		PrepareWait: newDirectReapPrepareWait(t, &prepareCalls),
	})

	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	roundTrip := func(name string, payload []byte) {
		t.Helper()
		cli, cliErr := sftp.NewClient(conn)
		if cliErr != nil {
			t.Fatalf("sftp.NewClient(%s): %v", name, cliErr)
		}
		f, createErr := cli.Create(name)
		if createErr != nil {
			_ = cli.Close()
			t.Fatalf("sftp create %s: %v", name, createErr)
		}
		if _, wErr := f.Write(payload); wErr != nil {
			_ = f.Close()
			_ = cli.Close()
			t.Fatalf("sftp write %s: %v", name, wErr)
		}
		if cErr := f.Close(); cErr != nil {
			_ = cli.Close()
			t.Fatalf("sftp close %s: %v", name, cErr)
		}
		rf, openErr := cli.Open(name)
		if openErr != nil {
			_ = cli.Close()
			t.Fatalf("sftp open %s: %v", name, openErr)
		}
		got, readErr := io.ReadAll(rf)
		_ = rf.Close()
		if readErr != nil || !bytes.Equal(got, payload) {
			_ = cli.Close()
			t.Fatalf("sftp read %s len=%d want=%d err=%v", name, len(got), len(payload), readErr)
		}
		if rmErr := cli.Remove(name); rmErr != nil {
			_ = cli.Close()
			t.Fatalf("sftp remove %s: %v", name, rmErr)
		}
		if closeErr := cli.Close(); closeErr != nil {
			t.Fatalf("sftp client close %s: %v", name, closeErr)
		}
	}

	// Warm up one subprocess session before taking resource baselines.
	roundTrip("warmup.bin", []byte("warmup"))

	baseGoroutines := runtime.NumGoroutine()
	baseFDs, hasFDs := countOpenFDs()

	payload := bytes.Repeat([]byte("sftp-piped-chunk-0123456789abcde"), 4096) // 131,072 bytes
	for i := range 6 {
		roundTrip(fmt.Sprintf("blob-%d.bin", i), payload)
	}

	if prepareCalls.Load() < 7 {
		t.Fatalf("PrepareWait calls = %d, want >= 7", prepareCalls.Load())
	}
	waitForResourceCount(t, "goroutines", baseGoroutines+6, runtime.NumGoroutine)
	if hasFDs {
		waitForResourceCount(t, "open file descriptors", baseFDs+6, func() int {
			n, _ := countOpenFDs()
			return n
		})
	}
}

func TestResolveSessionEnvDeduplicatesKeysAndClientTERMWins(t *testing.T) {
	unknownUID := int64(999995)
	env := resolveSessionEnv(
		[]string{
			testPathEnv,
			"TERM=dumb",
			"HOME=/root",
			"USER=root",
			"LOGNAME=root",
			"SSH_AUTH_SOCK=/stale/agent.sock",
		},
		sessionSpec{
			term:      "alacritty",
			user:      "root",
			pty:       true,
			agentSock: "/run/devbox-state/agent-1234/agent.sock",
		},
		Config{
			RunAsUser: &unknownUID,
			WorkDir:   testWorkDirPath,
		},
	)

	seen := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if prev, dup := seen[k]; dup {
			t.Fatalf("duplicate env key %q in resolveSessionEnv: first=%q second=%q (env=%v)", k, prev, v, env)
		}
		seen[k] = v
	}
	if seen["TERM"] != "alacritty" {
		t.Errorf("TERM = %q, want alacritty (client PTY TERM must win over baseEnv)", seen["TERM"])
	}
	if seen["HOME"] != testWorkDirPath {
		t.Errorf("HOME = %q, want %s (non-root HOME must win over baseEnv /root)", seen["HOME"], testWorkDirPath)
	}
	if seen["SSH_AUTH_SOCK"] != "/run/devbox-state/agent-1234/agent.sock" {
		t.Errorf("SSH_AUTH_SOCK = %q, want fresh agent socket", seen["SSH_AUTH_SOCK"])
	}
	if seen["PATH"] != "/usr/bin" {
		t.Errorf("PATH = %q, want /usr/bin", seen["PATH"])
	}
}

func TestResolveSessionEnvNonRootUserAndLognameNotClobbered(t *testing.T) {
	origLookup := sessionLookupID
	t.Cleanup(func() { sessionLookupID = origLookup })

	baseEnv := []string{
		testPathEnv,
		"HOME=/root",
		"USER=root",
		"LOGNAME=root",
	}

	// 1. Passwd entry found: USER/LOGNAME/HOME use passwd account and beat baseEnv root values,
	// regardless of whether client connected as root or another username.
	sessionLookupID = func(uid string) (*user.User, error) {
		if uid == "1000" {
			return &user.User{Uid: "1000", Gid: "1000", Username: testCoderUser, HomeDir: "/home/coder"}, nil
		}
		return nil, errors.New("not found")
	}
	uid1000 := int64(1000)
	for _, clientUser := range []string{"root", "", "alice"} {
		env := resolveSessionEnv(baseEnv, sessionSpec{user: clientUser}, Config{
			RunAsUser: &uid1000,
			WorkDir:   testWorkDirPath,
		})
		if got := lastEnvValue(env, "USER"); got != testCoderUser {
			t.Errorf("clientUser=%q: USER = %q, want %s", clientUser, got, testCoderUser)
		}
		if got := lastEnvValue(env, "LOGNAME"); got != testCoderUser {
			t.Errorf("clientUser=%q: LOGNAME = %q, want %s", clientUser, got, testCoderUser)
		}
		if got := lastEnvValue(env, "HOME"); got != "/home/coder" {
			t.Errorf("clientUser=%q: HOME = %q, want /home/coder", clientUser, got)
		}
	}

	// 2. Passwd entry missing: non-root spec.user beats PID-1's USER=root/LOGNAME=root.
	uidUnknown := int64(999995)
	envFallback := resolveSessionEnv(baseEnv, sessionSpec{user: testDevUser}, Config{
		RunAsUser: &uidUnknown,
		WorkDir:   testWorkDirPath,
	})
	if got := lastEnvValue(envFallback, "USER"); got != testDevUser {
		t.Errorf("unknown UID with spec.user=%s: USER = %q, want %s", testDevUser, got, testDevUser)
	}
	if got := lastEnvValue(envFallback, "LOGNAME"); got != testDevUser {
		t.Errorf("unknown UID with spec.user=%s: LOGNAME = %q, want %s", testDevUser, got, testDevUser)
	}
}

func TestServeCleanShutdownWithOpenSessionsDoesNotDeadlock(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	var prepareCalls atomic.Int64

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- Serve(ctx, Config{
			Addr:               testLoopbackListen,
			HostKey:            host,
			AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
			Shell:              "/bin/sh",
			PrepareWait:        newDirectReapPrepareWait(t, &prepareCalls),
			Ready:              func(a string) { ready <- a },
		})
	}()

	var addr string
	select {
	case addr = <-ready:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("server never became ready")
	}

	// Open an SSH connection with BOTH an active interactive PTY shell AND a
	// non-PTY exec spawning a child sleep process, plus an idle TCP connection
	// stuck in handshake.
	idleTCP, err := net.Dial("tcp", addr)
	if err != nil {
		cancel()
		t.Fatalf("dial idle tcp: %v", err)
	}
	defer func() { _ = idleTCP.Close() }()

	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		cancel()
		t.Fatalf("ssh dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Active interactive PTY session holding a child process open.
	ptySess, err := conn.NewSession()
	if err != nil {
		cancel()
		t.Fatalf("new pty session: %v", err)
	}
	if err := ptySess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		cancel()
		t.Fatalf("request pty: %v", err)
	}
	ptyOut, err := ptySess.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatalf("pty stdout pipe: %v", err)
	}
	if err := ptySess.Start("echo pty-ready; sleep 60"); err != nil {
		cancel()
		t.Fatalf("start pty: %v", err)
	}
	buf := make([]byte, len("pty-ready"))
	if _, err := io.ReadFull(ptyOut, buf); err != nil {
		cancel()
		t.Fatalf("wait pty ready: %v", err)
	}

	// Active non-PTY exec spawning a child process (no exec) to verify -pid kill.
	execSess, err := conn.NewSession()
	if err != nil {
		cancel()
		t.Fatalf("new exec session: %v", err)
	}
	execOut, err := execSess.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatalf("exec stdout pipe: %v", err)
	}
	if err := execSess.Start("echo exec-ready; sleep 60"); err != nil {
		cancel()
		t.Fatalf("start exec: %v", err)
	}
	ebuf := make([]byte, len("exec-ready"))
	if _, err := io.ReadFull(execOut, ebuf); err != nil {
		cancel()
		t.Fatalf("wait exec ready: %v", err)
	}

	// Cancel ctx WITHOUT closing the client connections; Serve MUST return promptly.
	cancel()
	select {
	case serveErr := <-serveDone:
		if serveErr != nil {
			t.Fatalf("Serve() after cancel = %v, want nil", serveErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve() deadlocked on ctx.Done() with open SSH sessions")
	}
}

func TestNormalizeForwardHostsAndLocalhostDial(t *testing.T) {
	hosts, ok := normalizeForwardHosts("localhost")
	if !ok || len(hosts) != 2 || hosts[0] != loopbackIPv4 || hosts[1] != testLoopbackIPv6 {
		t.Fatalf("normalizeForwardHosts(localhost) = (%v, %v), want ([127.0.0.1 ::1], true)", hosts, ok)
	}
	hosts, ok = normalizeForwardHosts("LOCALHOST")
	if !ok || len(hosts) != 2 || hosts[0] != loopbackIPv4 || hosts[1] != testLoopbackIPv6 {
		t.Fatalf("normalizeForwardHosts(LOCALHOST) = (%v, %v), want ([127.0.0.1 ::1], true)", hosts, ok)
	}
	hosts, ok = normalizeForwardHosts("127.0.0.53")
	if !ok || len(hosts) != 1 || hosts[0] != "127.0.0.53" {
		t.Fatalf("normalizeForwardHosts(127.0.0.53) = (%v, %v), want ([127.0.0.53], true)", hosts, ok)
	}
	if _, ok := normalizeForwardHosts("169.254.169.254"); ok {
		t.Fatal("normalizeForwardHosts accepted metadata IP")
	}

	// End-to-end direct-tcpip with hostname "localhost" reaches a 127.0.0.1 listener.
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = echo.Close() }()
	go func() {
		c, acceptErr := echo.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.Copy(c, c)
	}()

	_, port, err := net.SplitHostPort(echo.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn := dialTestServer(t, newSigner(t), newSigner(t))
	tunnel, err := conn.Dial("tcp", net.JoinHostPort("localhost", port))
	if err != nil {
		t.Fatalf("forward localhost:%s: %v", port, err)
	}
	defer func() { _ = tunnel.Close() }()
	if _, err := tunnel.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(tunnel, got); err != nil || string(got) != "ping" {
		t.Fatalf("localhost forward echo = (%q, %v), want (ping, nil)", string(got), err)
	}
}

func TestAuthorizedKeysCacheFailClosedAndRotation(t *testing.T) {
	host := newSigner(t)
	oldKey := newSigner(t)
	newKey := newSigner(t)
	path := writeAuthorizedKeys(t, oldKey.PublicKey())

	// Pass BOTH AuthorizedKeys (boot-time copy) and AuthorizedKeysPath so any
	// fallback to stale boot-time keys would immediately be caught.
	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeys:     []ssh.PublicKey{oldKey.PublicKey()},
		AuthorizedKeysPath: path,
	})

	dialKey := func(k ssh.Signer) error {
		c, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
			User:            testUser,
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
			HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			return err
		}
		return c.Close()
	}

	// Initial login succeeds and populates cache.
	if err := dialKey(oldKey); err != nil {
		t.Fatalf("initial dial with oldKey: %v", err)
	}

	// Atomic rotation via rename swaps inode + content: newKey works, oldKey rejected.
	tmp := path + ".new"
	if err := os.WriteFile(tmp, ssh.MarshalAuthorizedKey(newKey.PublicKey()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	if err := dialKey(newKey); err != nil {
		t.Fatalf("dial with rotated newKey: %v", err)
	}
	if err := dialKey(oldKey); err == nil {
		t.Fatal("revoked oldKey was still accepted after rotation")
	}

	// Corrupt authorized_keys MUST fail closed (never fall back to stale boot-time AuthorizedKeys).
	tmpCorrupt := path + ".corrupt"
	if err := os.WriteFile(tmpCorrupt, []byte("not-a-valid-ssh-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpCorrupt, path); err != nil {
		t.Fatal(err)
	}
	if err := dialKey(oldKey); err == nil {
		t.Fatal("corrupt authorized_keys fell back to stale boot-time oldKey")
	}
	if err := dialKey(newKey); err == nil {
		t.Fatal("corrupt authorized_keys fell back to cached newKey")
	}

	// 3. OpenSSH key options in rotated file MUST fail closed.
	tmpOpt := path + ".options"
	optLine := "restrict " + string(ssh.MarshalAuthorizedKey(newKey.PublicKey()))
	if err := os.WriteFile(tmpOpt, []byte(optLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpOpt, path); err != nil {
		t.Fatal(err)
	}
	if err := dialKey(newKey); err == nil {
		t.Fatal("authorized_keys with unsupported OpenSSH option was accepted")
	}

	// Deleted authorized_keys MUST fail closed (never fall back to stale boot-time AuthorizedKeys).
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := dialKey(oldKey); err == nil {
		t.Fatal("missing authorized_keys fell back to stale boot-time oldKey")
	}
	if err := dialKey(newKey); err == nil {
		t.Fatal("missing authorized_keys fell back to cached newKey")
	}
}

func TestAuthorizedKeysCacheSameSecondSameSizeAndFutureMtime(t *testing.T) {
	host := newSigner(t)
	keyA := newSigner(t)
	keyB := newSigner(t)
	rawA := ssh.MarshalAuthorizedKey(keyA.PublicKey())
	rawB := ssh.MarshalAuthorizedKey(keyB.PublicKey())
	if len(rawA) != len(rawB) {
		t.Fatalf("expected identical ed25519 key byte lengths, got %d vs %d", len(rawA), len(rawB))
	}

	path := filepath.Join(t.TempDir(), SSHAuthorizedKeysFile)
	sameSec := time.Now().Truncate(time.Second)
	if err := os.WriteFile(path, rawA, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, sameSec, sameSec); err != nil {
		t.Fatal(err)
	}

	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeysPath: path,
	})
	dialKey := func(k ssh.Signer) error {
		c, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
			User:            testUser,
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
			HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			return err
		}
		return c.Close()
	}

	if err := dialKey(keyA); err != nil {
		t.Fatalf("initial dial with keyA: %v", err)
	}

	// In-place overwrite with identical size, inode, and same-second mtime must NEVER serve revoked keyA.
	if err := os.WriteFile(path, rawB, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, sameSec, sameSec); err != nil {
		t.Fatal(err)
	}
	if err := dialKey(keyB); err != nil {
		t.Fatalf("same-second in-place rotated keyB failed: %v", err)
	}
	if err := dialKey(keyA); err == nil {
		t.Fatal("revoked keyA was accepted after same-second same-size in-place rotation")
	}

	// Future mtime (clock skew) must also bypass stat-only caching and pre-marshaled wireKeys must stay fresh.
	cache := newAuthorizedKeysCache(path, nil)
	future := time.Now().Add(30 * time.Second).Truncate(time.Second)
	if err := os.WriteFile(path, rawA, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	_, wireA, err := cache.allowedKeys()
	if err != nil || len(wireA) != 1 || !bytes.Equal(wireA[0], keyA.PublicKey().Marshal()) {
		t.Fatalf("future-mtime read keyA = (%d, %v)", len(wireA), err)
	}
	if err := os.WriteFile(path, rawB, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	_, wireB, err := cache.allowedKeys()
	if err != nil || len(wireB) != 1 || !bytes.Equal(wireB[0], keyB.PublicKey().Marshal()) {
		t.Fatalf("future-mtime rotation to keyB served stale key: err=%v", err)
	}
}

func TestServeMultiplexedSessionCloseCancelsPromptlyAndFreesSlot(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	var prepareCalls atomic.Int64

	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
		MaxChannelsPerConn: 2,
		PrepareWait:        newDirectReapPrepareWait(t, &prepareCalls),
	})

	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Keep session 2 alive for the entire test so connCtx never cancels.
	keepSess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("keep session: %v", err)
	}
	defer func() { _ = keepSess.Close() }()
	keepIn, err := keepSess.StdinPipe()
	if err != nil {
		t.Fatalf("keep stdin: %v", err)
	}
	keepOut, err := keepSess.StdoutPipe()
	if err != nil {
		t.Fatalf("keep stdout: %v", err)
	}
	if err := keepSess.Start("echo keep-ready; read line; echo keep:$line"); err != nil {
		t.Fatalf("start keep session: %v", err)
	}
	keepBuf := make([]byte, len("keep-ready\n"))
	if _, err := io.ReadFull(keepOut, keepBuf); err != nil {
		t.Fatalf("wait keep ready: %v", err)
	}

	// Verify both non-PTY exec and PTY sessions cancel promptly on channel close
	// without closing the multiplexed SSH connection.
	for _, withPTY := range []bool{false, true} {
		// Wait briefly for the previous iteration's closed probeSess to release
		// its server-side channel slot (MaxChannelsPerConn == 2).
		var longSess *ssh.Session
		var sessErr error
		openDeadline := time.Now().Add(3 * time.Second)
		for {
			longSess, sessErr = conn.NewSession()
			if sessErr == nil {
				break
			}
			if time.Now().After(openDeadline) {
				t.Fatalf("long session (pty=%v): %v", withPTY, sessErr)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if withPTY {
			if ptyErr := longSess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); ptyErr != nil {
				_ = longSess.Close()
				t.Fatalf("request pty: %v", ptyErr)
			}
		}
		longOut, outErr := longSess.StdoutPipe()
		if outErr != nil {
			_ = longSess.Close()
			t.Fatalf("long stdout (pty=%v): %v", withPTY, outErr)
		}
		if startErr := longSess.Start("echo long-ready; sleep 60"); startErr != nil {
			_ = longSess.Close()
			t.Fatalf("start long session (pty=%v): %v", withPTY, startErr)
		}
		readyBuf := make([]byte, len("long-ready"))
		if _, readErr := io.ReadFull(longOut, readyBuf); readErr != nil {
			_ = longSess.Close()
			t.Fatalf("wait long ready (pty=%v): %v", withPTY, readErr)
		}

		// Close ONLY longSess on the multiplexed connection.
		_ = longSess.Close()

		// Because MaxChannelsPerConn == 2 and keepSess holds 1 slot, opening a
		// replacement session proves longSess exited and freed its slot promptly.
		deadline := time.Now().Add(3 * time.Second)
		for {
			probeSess, probeErr := conn.NewSession()
			if probeErr == nil {
				out, runErr := probeSess.Output("echo probe-ok")
				_ = probeSess.Close()
				if runErr != nil || strings.TrimSpace(string(out)) != "probe-ok" {
					t.Fatalf("probe session (pty=%v) = (%q, %v), want (probe-ok, nil)", withPTY, string(out), runErr)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("multiplexed session slot did not free after closing session (pty=%v): %v", withPTY, probeErr)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// keepSess on the same SSH connection must still complete normally.
	_, _ = io.WriteString(keepIn, "alive\n")
	_ = keepIn.Close()
	rest, err := io.ReadAll(keepOut)
	if err != nil {
		t.Fatalf("read keep stdout: %v", err)
	}
	if err := keepSess.Wait(); err != nil {
		t.Fatalf("keep wait: %v", err)
	}
	if strings.TrimSpace(string(rest)) != "keep:alive" {
		t.Fatalf("keep output = %q, want keep:alive", string(rest))
	}
}

func TestServeOpenStdinTerminatesWithoutDeadlockAndStopsActivityOnReturn(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	var (
		serveReturned atomic.Bool
		lateActivity  atomic.Int64
	)

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	serveDone := make(chan error, 1)
	go func() {
		err := Serve(ctx, Config{
			Addr:               testLoopbackListen,
			HostKey:            host,
			AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
			OnActivity: func() {
				if serveReturned.Load() {
					lateActivity.Add(1)
				}
			},
			Ready: func(a string) { ready <- a },
		})
		serveReturned.Store(true)
		serveDone <- err
	}()

	var addr string
	select {
	case addr = <-ready:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("server never became ready")
	}

	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		cancel()
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Run both a piped exec and a PTY exec while leaving StdinPipe open so the
	// server's stdin copy goroutine stays blocked in channel.Read until channel.Close.
	for _, withPTY := range []bool{false, true} {
		sess, sessErr := conn.NewSession()
		if sessErr != nil {
			cancel()
			t.Fatalf("new session (pty=%v): %v", withPTY, sessErr)
		}
		if withPTY {
			if ptyErr := sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); ptyErr != nil {
				_ = sess.Close()
				cancel()
				t.Fatalf("request pty: %v", ptyErr)
			}
		}
		// Deliberately keep stdin open without closing it before Wait().
		_, stdinErr := sess.StdinPipe()
		if stdinErr != nil {
			_ = sess.Close()
			cancel()
			t.Fatalf("stdin pipe: %v", stdinErr)
		}
		var out bytes.Buffer
		sess.Stdout = &out
		if startErr := sess.Start("echo open-stdin-ok"); startErr != nil {
			_ = sess.Close()
			cancel()
			t.Fatalf("start (pty=%v): %v", withPTY, startErr)
		}
		if waitErr := sess.Wait(); waitErr != nil {
			_ = sess.Close()
			cancel()
			t.Fatalf("wait (pty=%v): %v", withPTY, waitErr)
		}
		_ = sess.Close()
		if !strings.Contains(out.String(), "open-stdin-ok") {
			cancel()
			t.Fatalf("output (pty=%v) = %q, want open-stdin-ok", withPTY, out.String())
		}
	}

	cancel()
	select {
	case serveErr := <-serveDone:
		if serveErr != nil {
			t.Fatalf("Serve() = %v, want nil", serveErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve() did not exit promptly")
	}
	if lateActivity.Load() != 0 {
		t.Fatalf("OnActivity fired %d times after Serve() returned", lateActivity.Load())
	}
}

func TestServeDirectForwardServerToClientRefreshesActivity(t *testing.T) {
	accepted := make(chan struct{}, 1)
	release := make(chan struct{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		c, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = c.Close() }()
		accepted <- struct{}{}
		<-release
		_, _ = c.Write([]byte("server-to-client-stream"))
	}()

	var activityCount atomic.Int64
	conn := dialWithConfig(t, Config{
		OnActivity: func() { activityCount.Add(1) },
	})
	tunnel, err := conn.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("forward dial: %v", err)
	}
	defer func() { _ = tunnel.Close() }()

	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream never accepted forwarded connection")
	}
	// Reset activity counter AFTER tunnel setup; client writes nothing.
	activityCount.Store(0)
	close(release)

	buf := make([]byte, len("server-to-client-stream"))
	if _, err := io.ReadFull(tunnel, buf); err != nil {
		t.Fatalf("read server->client payload: %v", err)
	}
	if string(buf) != "server-to-client-stream" {
		t.Fatalf("payload = %q", string(buf))
	}
	if activityCount.Load() == 0 {
		t.Fatal("unidirectional server->client direct-tcpip traffic did not refresh OnActivity")
	}
}

func TestServeEnforcesChannelAndDirectForwardConcurrencyLimits(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = echo.Close() }()
	go func() {
		for {
			c, acceptErr := echo.Accept()
			if acceptErr != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}()
		}
	}()

	host := newSigner(t)
	client := newSigner(t)
	addr := serve(t, Config{
		HostKey:                  host,
		AuthorizedKeys:           []ssh.PublicKey{client.PublicKey()},
		MaxChannelsPerConn:       2,
		MaxChannelsGlobal:        3,
		MaxDirectForwardsPerConn: 1,
		MaxDirectForwardsGlobal:  2,
	})

	dialClient := func() *ssh.Client {
		c, dialErr := ssh.Dial("tcp", addr, &ssh.ClientConfig{
			User:            testUser,
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
			HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
			Timeout:         5 * time.Second,
		})
		if dialErr != nil {
			t.Fatalf("dial: %v", dialErr)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	c1 := dialClient()
	c2 := dialClient()

	// 1. Per-conn direct-tcpip limit (1): first succeeds, second rejected.
	fwd1, err := c1.Dial("tcp", echo.Addr().String())
	if err != nil {
		t.Fatalf("first direct forward on c1: %v", err)
	}
	if extraFwd, extraErr := c1.Dial("tcp", echo.Addr().String()); extraErr == nil {
		_ = extraFwd.Close()
		t.Fatal("expected 2nd direct forward on c1 to be rejected (MaxDirectForwardsPerConn=1)")
	}

	// 2. Per-conn channel limit (2): c1 has 1 forward + 1 session = 2, 3rd channel rejected.
	s1, err := c1.NewSession()
	if err != nil {
		t.Fatalf("first session on c1: %v", err)
	}
	if extraSess, extraErr := c1.NewSession(); extraErr == nil {
		_ = extraSess.Close()
		t.Fatal("expected 3rd channel on c1 to be rejected (MaxChannelsPerConn=2)")
	}

	// 3. Global channel limit (3): c2 gets 1 channel (total 3), next rejected globally.
	s2, err := c2.NewSession()
	if err != nil {
		t.Fatalf("first session on c2: %v", err)
	}
	if extraGlobal, extraErr := c2.NewSession(); extraErr == nil {
		_ = extraGlobal.Close()
		t.Fatal("expected 4th global channel to be rejected (MaxChannelsGlobal=3)")
	}

	// Releasing c1's forward frees both direct-forward and channel slots.
	_ = fwd1.Close()
	_ = s1.Close()
	_ = s2.Close()

	deadline := time.Now().Add(2 * time.Second)
	for {
		recovered, recErr := c1.Dial("tcp", echo.Addr().String())
		if recErr == nil {
			_ = recovered.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("direct forward slot did not recover after close: %v", recErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestServeNegotiatesHardenedSSHGWAlgorithms(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	homeDir := t.TempDir()

	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
		Env:                append(os.Environ(), "HOME="+homeDir),
	})

	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		Config: ssh.Config{
			KeyExchanges: []string{
				"mlkem768x25519-sha256",
				"curve25519-sha256",
				"curve25519-sha256@libssh.org",
			},
			Ciphers: []string{
				"aes128-gcm@openssh.com",
				"aes256-gcm@openssh.com",
				"chacha20-poly1305@openssh.com",
			},
			MACs: []string{
				"hmac-sha2-256-etm@openssh.com",
				"hmac-sha2-512-etm@openssh.com",
			},
		},
		User:              testUser,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
		HostKeyCallback:   ssh.FixedHostKey(host.PublicKey()),
		Timeout:           5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial with hardened sshgw config: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// 1. Exec verification.
	execSess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("new exec session: %v", err)
	}
	out, err := execSess.Output("echo hardened-ok")
	_ = execSess.Close()
	if err != nil {
		t.Fatalf("exec hardened-ok: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "hardened-ok" {
		t.Fatalf("exec output = %q, want hardened-ok", got)
	}

	// 2. SFTP subsystem round-trip.
	sftpClient, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatalf("sftp.NewClient: %v", err)
	}
	defer func() { _ = sftpClient.Close() }()

	f, err := sftpClient.Create("hardened.txt")
	if err != nil {
		t.Fatalf("sftp create: %v", err)
	}
	const wantPayload = "hardened-sftp-payload"
	if _, err := f.Write([]byte(wantPayload)); err != nil {
		t.Fatalf("sftp write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("sftp close: %v", err)
	}
	rf, err := sftpClient.Open("hardened.txt")
	if err != nil {
		t.Fatalf("sftp open: %v", err)
	}
	gotBytes, err := io.ReadAll(rf)
	_ = rf.Close()
	if err != nil || string(gotBytes) != wantPayload {
		t.Fatalf("sftp read = %q (err=%v), want %q", string(gotBytes), err, wantPayload)
	}
	if err := sftpClient.Remove("hardened.txt"); err != nil {
		t.Fatalf("sftp remove: %v", err)
	}

	// 3. Two concurrent multiplexed sessions on the same hardened connection.
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			sess, sessErr := conn.NewSession()
			if sessErr != nil {
				t.Errorf("concurrent session %d: %v", i, sessErr)
				return
			}
			defer func() { _ = sess.Close() }()
			want := fmt.Sprintf("mux-%d", i)
			gotOut, runErr := sess.Output("sleep 0.05 && echo " + want)
			if runErr != nil {
				t.Errorf("concurrent session %d run: %v", i, runErr)
				return
			}
			if got := strings.TrimSpace(string(gotOut)); got != want {
				t.Errorf("concurrent session %d output = %q, want %q", i, got, want)
			}
		})
	}
	wg.Wait()
}

func BenchmarkAllowedKeysCache(b *testing.B) {
	var buf bytes.Buffer
	for range 8 {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			b.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(key)
		if err != nil {
			b.Fatal(err)
		}
		buf.Write(ssh.MarshalAuthorizedKey(signer.PublicKey()))
	}
	path := filepath.Join(b.TempDir(), SSHAuthorizedKeysFile)
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}
	// Set mtime > 1s in the past so the benchmark exercises the steady-state cached path.
	stableTime := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(path, stableTime, stableTime); err != nil {
		b.Fatal(err)
	}

	cache := newAuthorizedKeysCache(path, nil)
	if keys, wire, err := cache.allowedKeys(); err != nil || len(keys) != 8 || len(wire) != 8 {
		b.Fatalf("warmup allowedKeys = (%d, %d, %v), want (8, 8, nil)", len(keys), len(wire), err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		keys, wire, err := cache.allowedKeys()
		if err != nil || len(keys) != 8 || len(wire) != 8 {
			b.Fatalf("allowedKeys = (%d, %d, %v)", len(keys), len(wire), err)
		}
	}
}

type slowChunkWriter struct {
	buf   bytes.Buffer
	delay time.Duration
}

func (w *slowChunkWriter) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	return w.buf.Write(p)
}

func TestRunPipedCommandDrainsCompletelyUnderSlowConsumer(t *testing.T) {
	const testPOSIXShell = "/bin/sh"
	// Produce >100 KiB (multiple 32 KiB chunks) and exit immediately while the
	// writer sleeps 75ms per chunk (> old 50ms fixed drain cutoff). Read from a
	// temp file rather than env to stay well below Linux MAX_ARG_STRLEN (128 KiB).
	payload := strings.Repeat("0123456789abcdef", 8192) // 128 KiB
	payloadPath := filepath.Join(t.TempDir(), "payload.txt")
	if err := os.WriteFile(payloadPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	cmd := exec.Command(testPOSIXShell, "-c", `cat "$1"`, "_", payloadPath)
	slowOut := &slowChunkWriter{delay: 75 * time.Millisecond}
	var errBuf bytes.Buffer
	if err := runPipedCommand(context.Background(), cmd, Config{}, bytes.NewReader(nil), slowOut, &errBuf, nil); err != nil {
		t.Fatalf("runPipedCommand: %v", err)
	}
	if slowOut.buf.Len() != len(payload) {
		t.Fatalf("truncated output under slow consumer: got %d bytes, want %d", slowOut.buf.Len(), len(payload))
	}
}

func TestNonPTYShellAndEmptyExecSemantics(t *testing.T) {
	const testPOSIXShell = "/bin/sh"
	host := newSigner(t)
	client := newSigner(t)
	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
		Shell:              testPOSIXShell,
		Banner:             func() string { return "DIAG-BANNER-SHOULD-NOT-APPEAR" },
	})
	conn, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// 1. Empty exec ("") must exit 0 cleanly without spawning an interactive shell or banner.
	sExec, err := conn.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	outExec, err := sExec.CombinedOutput("")
	_ = sExec.Close()
	if err != nil {
		t.Fatalf("empty exec failed: %v (out=%q)", err, string(outExec))
	}
	if strings.Contains(string(outExec), "DIAG-BANNER") {
		t.Fatalf("empty exec printed interactive banner: %q", string(outExec))
	}

	// 2. Non-PTY shell (`ssh -T`) must NOT print banner or allocate a PTY.
	sShell, err := conn.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	sShell.Stdin = strings.NewReader("echo piped-ok\nexit 0\n")
	var stdoutBuf, stderrBuf bytes.Buffer
	sShell.Stdout = &stdoutBuf
	sShell.Stderr = &stderrBuf
	if err := sShell.Shell(); err != nil {
		t.Fatalf("Shell: %v", err)
	}
	if err := sShell.Wait(); err != nil {
		t.Fatalf("Wait non-PTY shell: %v", err)
	}
	_ = sShell.Close()
	if strings.Contains(stdoutBuf.String(), "DIAG-BANNER") {
		t.Fatalf("non-PTY shell leaked banner into stdout: %q", stdoutBuf.String())
	}
	if !strings.Contains(stdoutBuf.String(), "piped-ok") {
		t.Fatalf("non-PTY shell stdout = %q, want piped-ok", stdoutBuf.String())
	}

	// 3. Interactive shell passes "-<shell>" in argv[0] so login shells source /etc/profile.d/*.sh.
	sArgv0, err := conn.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	sArgv0.Stdin = strings.NewReader("printf 'argv0=%s\\n' \"$0\"\nexit 0\n")
	var argv0Out bytes.Buffer
	sArgv0.Stdout = &argv0Out
	if err := sArgv0.Shell(); err != nil {
		t.Fatalf("Shell(argv0): %v", err)
	}
	if err := sArgv0.Wait(); err != nil {
		t.Fatalf("Wait(argv0): %v", err)
	}
	_ = sArgv0.Close()
	if !strings.Contains(argv0Out.String(), "argv0=-sh") {
		t.Fatalf("interactive shell argv[0] = %q, want argv0=-sh", argv0Out.String())
	}
}
