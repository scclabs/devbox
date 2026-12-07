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
	testComment = "devbox-1"
	testEcho    = "echo hello-from-the-devbox"
	testHello   = "hello-from-the-devbox"
	testUser    = "root"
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

func TestServeRunsWrappedSessionsConcurrently(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	// Give wrapper extra spare capacity so a buggy append(wrapper[1:], ...)
	// would overwrite sibling goroutines' commands.
	wrapper := make([]string, 2, 8)
	wrapper[0] = "/usr/bin/env"
	wrapper[1] = "--"

	addr := serve(t, Config{
		HostKey:            host,
		AuthorizedKeysPath: writeAuthorizedKeys(t, client.PublicKey()),
		Wrapper:            wrapper,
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
			want := fmt.Sprintf("wrapped-%d", i)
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

	// Exit status must propagate through the wrapper.
	exitSess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("exit session: %v", err)
	}
	defer func() { _ = exitSess.Close() }()
	err = exitSess.Run("exit 7")
	var exitErr *ssh.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitStatus() != 7 {
		t.Errorf("wrapped exit error = %v, want exit status 7", err)
	}

	// PTY sessions must keep working through the wrapper.
	ptySess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("pty session: %v", err)
	}
	defer func() { _ = ptySess.Close() }()
	if err := ptySess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatalf("request pty: %v", err)
	}
	out, err := ptySess.Output("tty; echo pty-wrapped-ok")
	if err != nil {
		t.Fatalf("pty output: %v (%q)", err, out)
	}
	if !strings.Contains(string(out), "/dev/") || !strings.Contains(string(out), "pty-wrapped-ok") {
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
