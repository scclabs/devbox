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
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

const (
	testLoopbackListen = "127.0.0.1:0"
	testHomeEnvKey     = "HOME"
	testWorkDirPath    = "/workspace"
	testHostLocalhost  = "localhost"
	testLoopbackIPv6   = "::1"
	testWildcardIPv4   = "0.0.0.0"
	testPrivateIPv4    = "10.0.0.1"
	testExampleHost    = "example.com"
)

func dialWithConfig(t *testing.T, cfg Config) *ssh.Client {
	t.Helper()
	host := newSigner(t)
	client := newSigner(t)
	cfg.HostKey = host
	cfg.AuthorizedKeysPath = writeAuthorizedKeys(t, client.PublicKey())
	addr := serve(t, cfg)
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

func TestServeRejectsAgentForwardingWhenDisabled(t *testing.T) {
	conn := dialWithConfig(t, Config{AllowAgentForwarding: false})

	sess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("open session: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if err := agent.RequestAgentForwarding(sess); err == nil {
		t.Fatal("expected auth-agent-req@openssh.com to be rejected when AllowAgentForwarding=false")
	}

	out, err := sess.Output("printf '%s' \"$SSH_AUTH_SOCK\"")
	if err != nil {
		t.Fatalf("run command: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("SSH_AUTH_SOCK = %q, want empty when agent forwarding is disabled", string(out))
	}
}

func TestServeAgentForwardingEndToEndAndCleanup(t *testing.T) {
	shortBase, err := os.MkdirTemp("/tmp", "dbx-ag-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortBase) })

	var activityCount atomic.Int64
	conn := dialWithConfig(t, Config{
		AllowAgentForwarding: true,
		AgentSocketBaseDir:   shortBase,
		OnActivity: func() {
			activityCount.Add(1)
		},
	})

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate agent key: %v", err)
	}
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: priv, Comment: "devbox-agent-test"}); err != nil {
		t.Fatalf("keyring add: %v", err)
	}
	if err := agent.ForwardToAgent(conn, keyring); err != nil {
		t.Fatalf("ForwardToAgent: %v", err)
	}

	sess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("open agent session: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if err := agent.RequestAgentForwarding(sess); err != nil {
		t.Fatalf("RequestAgentForwarding: %v", err)
	}
	// A duplicate request on the same session must be rejected cleanly.
	if err := agent.RequestAgentForwarding(sess); err == nil {
		t.Fatal("expected duplicate agent forwarding request on same session to be rejected")
	}

	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := sess.Start(`echo "$SSH_AUTH_SOCK"; read dummy || true`); err != nil {
		t.Fatalf("start session: %v", err)
	}

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read SSH_AUTH_SOCK: %v", err)
	}
	sockPath := strings.TrimSpace(line)
	if !strings.HasPrefix(sockPath, shortBase+string(os.PathSeparator)) ||
		filepath.Base(sockPath) != agentSocketFileName {
		t.Fatalf("unexpected SSH_AUTH_SOCK = %q (base %q)", sockPath, shortBase)
	}
	agentDir := filepath.Dir(sockPath)
	if !strings.HasPrefix(filepath.Base(agentDir), agentDirPrefix) {
		t.Fatalf("unexpected agent dir name: %q", agentDir)
	}

	assertAgentSocketPermissions(t, agentDir, sockPath)
	verifyForwardedAgentRoundTrip(t, sockPath)

	_ = stdin.Close()
	if err := sess.Wait(); err != nil {
		t.Fatalf("session wait: %v", err)
	}

	// Socket and its private directory must be removed before session exit completes.
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Errorf("agent socket %q still exists after session exit (err=%v)", sockPath, err)
	}
	if _, err := os.Stat(agentDir); !os.IsNotExist(err) {
		t.Errorf("agent dir %q still exists after session exit (err=%v)", agentDir, err)
	}
	if activityCount.Load() == 0 {
		t.Error("expected agent forwarding traffic to record activity")
	}
}

func assertAgentSocketPermissions(t *testing.T, agentDir, sockPath string) {
	t.Helper()
	dirInfo, err := os.Stat(agentDir)
	if err != nil {
		t.Fatalf("stat agent dir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("agent dir mode = %#o, want 0700", dirInfo.Mode().Perm())
	}
	sockInfo, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat agent socket: %v", err)
	}
	if sockInfo.Mode()&os.ModeSocket == 0 || sockInfo.Mode().Perm() != 0o600 {
		t.Errorf("agent socket mode = %s (%#o), want unix socket 0600", sockInfo.Mode(), sockInfo.Mode().Perm())
	}
}

func verifyForwardedAgentRoundTrip(t *testing.T, sockPath string) {
	t.Helper()
	// Connect to the forwarded Unix socket and verify list + sign round-trip.
	unixConn, err := net.DialTimeout("unix", sockPath, 5*time.Second)
	if err != nil {
		t.Fatalf("dial agent socket: %v", err)
	}
	agClient := agent.NewClient(unixConn)
	keys, err := agClient.List()
	if err != nil {
		_ = unixConn.Close()
		t.Fatalf("agent List: %v", err)
	}
	if len(keys) != 1 || keys[0].Comment != "devbox-agent-test" {
		_ = unixConn.Close()
		t.Fatalf("agent keys = %+v, want 1 key with comment devbox-agent-test", keys)
	}
	challenge := []byte("devbox-agent-forwarding-challenge")
	sig, err := agClient.Sign(keys[0], challenge)
	_ = unixConn.Close()
	if err != nil {
		t.Fatalf("agent Sign: %v", err)
	}

	pubKey, err := ssh.ParsePublicKey(keys[0].Marshal())
	if err != nil {
		t.Fatalf("parse agent pubkey: %v", err)
	}
	if err := pubKey.Verify(challenge, sig); err != nil {
		t.Fatalf("verify agent signature: %v", err)
	}
}

func TestNormalizeReverseBindAddr(t *testing.T) {
	cases := map[string]struct {
		wantAddr string
		wantOK   bool
	}{
		"":                {loopbackIPv4, true},
		testHostLocalhost: {loopbackIPv4, true},
		"LOCALHOST":       {loopbackIPv4, true},
		loopbackIPv4:      {loopbackIPv4, true},
		testLoopbackIPv6:  {testLoopbackIPv6, true},
		testWildcardIPv4:  {"", false},
		"::":              {"", false},
		"*":               {"", false},
		testPrivateIPv4:   {"", false},
		"127.0.0.2":       {"", false},
		testExampleHost:   {"", false},
		"[::1]":           {"", false},
	}
	for input, tc := range cases {
		got, ok := normalizeReverseBindAddr(input)
		if got != tc.wantAddr || ok != tc.wantOK {
			t.Errorf("normalizeReverseBindAddr(%q) = (%q, %v), want (%q, %v)",
				input, got, ok, tc.wantAddr, tc.wantOK)
		}
	}
}

func TestServeRejectsReversePortForwardingWhenDisabled(t *testing.T) {
	conn := dialWithConfig(t, Config{AllowReversePortForwarding: false})

	if ln, err := conn.Listen("tcp", testLoopbackListen); err == nil {
		_ = ln.Close()
		t.Fatal("expected tcpip-forward to be rejected when AllowReversePortForwarding=false")
	}

	ok, _, err := conn.SendRequest(tcpipForwardRequestType, true,
		ssh.Marshal(tcpipForwardPayload{BindAddr: loopbackIPv4, BindPort: 0}))
	if err != nil {
		t.Fatalf("SendRequest: %v", err)
	}
	if ok {
		t.Fatal("expected tcpip-forward request to be denied when disabled")
	}
}

func TestServeReversePortForwardingLoopbackSecurityAndEcho(t *testing.T) {
	var activityCount atomic.Int64
	conn := dialWithConfig(t, Config{
		AllowReversePortForwarding: true,
		OnActivity: func() {
			activityCount.Add(1)
		},
	})

	// Non-loopback and wildcard bind addresses MUST always be rejected.
	for _, badAddr := range []string{testWildcardIPv4, "::", "*", testPrivateIPv4, "192.168.1.5", testExampleHost} {
		ok, _, err := conn.SendRequest(tcpipForwardRequestType, true,
			ssh.Marshal(tcpipForwardPayload{BindAddr: badAddr, BindPort: 0}))
		if err != nil {
			t.Fatalf("SendRequest(%q): %v", badAddr, err)
		}
		if ok {
			t.Fatalf("non-loopback reverse forward %q was accepted", badAddr)
		}
	}

	// End-to-end loopback reverse forward via ssh.Client.Listen.
	revLn, err := conn.Listen("tcp", testLoopbackListen)
	if err != nil {
		t.Fatalf("conn.Listen: %v", err)
	}
	boundAddr := revLn.Addr().String()

	go func() {
		c, acceptErr := revLn.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.Copy(c, c)
	}()

	localConn, err := net.DialTimeout("tcp", boundAddr, 5*time.Second)
	if err != nil {
		_ = revLn.Close()
		t.Fatalf("dial reversed listener %s: %v", boundAddr, err)
	}
	msg := "reverse-forward-payload"
	if _, err := localConn.Write([]byte(msg)); err != nil {
		_ = localConn.Close()
		_ = revLn.Close()
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(localConn, buf); err != nil {
		_ = localConn.Close()
		_ = revLn.Close()
		t.Fatalf("read: %v", err)
	}
	_ = localConn.Close()
	if string(buf) != msg {
		t.Fatalf("echo = %q, want %q", string(buf), msg)
	}
	if activityCount.Load() == 0 {
		t.Error("expected reverse port forward traffic to record activity")
	}

	// Cancelling the listener closes the server-side TCP socket.
	if err := revLn.Close(); err != nil {
		t.Fatalf("revLn.Close: %v", err)
	}
	waitPortClosed(t, boundAddr)
}

func TestServeReversePortForwardingNormalizesEmptyAndLocalhost(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	addr := serve(t, Config{
		HostKey:                    host,
		AuthorizedKeysPath:         writeAuthorizedKeys(t, client.PublicKey()),
		AllowReversePortForwarding: true,
	})

	rawConn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	cConn, chans, reqs, err := ssh.NewClientConn(rawConn, addr, &ssh.ClientConfig{
		User:            testUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
		HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		_ = rawConn.Close()
		t.Fatalf("NewClientConn: %v", err)
	}
	defer func() { _ = cConn.Close() }()
	go ssh.DiscardRequests(reqs)

	for _, bindAddr := range []string{"", testHostLocalhost} {
		ok, reply, err := cConn.SendRequest(tcpipForwardRequestType, true,
			ssh.Marshal(tcpipForwardPayload{BindAddr: bindAddr, BindPort: 0}))
		if err != nil || !ok {
			t.Fatalf("tcpip-forward(%q): ok=%v err=%v", bindAddr, ok, err)
		}
		var bound struct{ Port uint32 }
		if err := ssh.Unmarshal(reply, &bound); err != nil || bound.Port == 0 {
			t.Fatalf("tcpip-forward(%q) reply unmarshal: port=%d err=%v", bindAddr, bound.Port, err)
		}

		target := net.JoinHostPort(loopbackIPv4, strconv.FormatUint(uint64(bound.Port), 10))
		dialErrCh := make(chan error, 1)
		go func() {
			tc, dErr := net.DialTimeout("tcp", target, 5*time.Second)
			if dErr != nil {
				dialErrCh <- dErr
				return
			}
			defer func() { _ = tc.Close() }()
			_, _ = tc.Write([]byte("ping"))
			buf := make([]byte, 4)
			_, rErr := io.ReadFull(tc, buf)
			if rErr != nil {
				dialErrCh <- rErr
				return
			}
			if string(buf) != "pong" {
				dialErrCh <- io.ErrUnexpectedEOF
				return
			}
			dialErrCh <- nil
		}()

		select {
		case newCh := <-chans:
			if newCh.ChannelType() != forwardedTCPIPChannelType {
				t.Fatalf("channel type = %q, want %q", newCh.ChannelType(), forwardedTCPIPChannelType)
			}
			var fp forwardedTCPIPPayload
			if err := ssh.Unmarshal(newCh.ExtraData(), &fp); err != nil {
				t.Fatalf("unmarshal forwarded-tcpip: %v", err)
			}
			if fp.DestAddr != bindAddr || fp.DestPort != bound.Port {
				t.Fatalf("forwarded-tcpip dest = (%q, %d), want (%q, %d)",
					fp.DestAddr, fp.DestPort, bindAddr, bound.Port)
			}
			ch, chReqs, accErr := newCh.Accept()
			if accErr != nil {
				t.Fatalf("accept forwarded-tcpip: %v", accErr)
			}
			go ssh.DiscardRequests(chReqs)
			buf := make([]byte, 4)
			if _, rErr := io.ReadFull(ch, buf); rErr != nil || string(buf) != "ping" {
				_ = ch.Close()
				t.Fatalf("read forwarded-tcpip: %q err=%v", string(buf), rErr)
			}
			_, _ = ch.Write([]byte("pong"))
			_ = ch.Close()
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for forwarded-tcpip channel for %q", bindAddr)
		}

		if dErr := <-dialErrCh; dErr != nil {
			t.Fatalf("local client round-trip for %q: %v", bindAddr, dErr)
		}

		cancelOK, _, cancelErr := cConn.SendRequest(cancelTCPIPForwardRequestType, true,
			ssh.Marshal(tcpipForwardPayload{BindAddr: bindAddr, BindPort: bound.Port}))
		if cancelErr != nil || !cancelOK {
			t.Fatalf("cancel-tcpip-forward(%q, %d): ok=%v err=%v", bindAddr, bound.Port, cancelOK, cancelErr)
		}
		waitPortClosed(t, target)
	}
}

func TestServeReversePortForwardingLimitAndDisconnectCleanup(t *testing.T) {
	conn := dialWithConfig(t, Config{
		AllowReversePortForwarding: true,
		MaxReverseForwards:         3,
	})

	listeners := make([]net.Listener, 0, 3)
	addrs := make([]string, 0, 3)
	for i := range 3 {
		ln, err := conn.Listen("tcp", testLoopbackListen)
		if err != nil {
			t.Fatalf("listen %d: %v", i, err)
		}
		listeners = append(listeners, ln)
		addrs = append(addrs, ln.Addr().String())
	}

	// Exceeding the per-connection limit must be rejected.
	if extra, err := conn.Listen("tcp", testLoopbackListen); err == nil {
		_ = extra.Close()
		t.Fatal("expected 4th reverse port forward to be rejected when MaxReverseForwards=3")
	}

	// Releasing one slot allows creating another forward.
	if err := listeners[0].Close(); err != nil {
		t.Fatalf("close listener 0: %v", err)
	}
	waitPortClosed(t, addrs[0])

	replacement, err := conn.Listen("tcp", testLoopbackListen)
	if err != nil {
		t.Fatalf("replacement listen after cancel: %v", err)
	}
	remainingAddrs := []string{addrs[1], addrs[2], replacement.Addr().String()}

	// Closing the SSH connection must tear down all remaining reverse listeners.
	_ = conn.Close()
	for _, a := range remainingAddrs {
		waitPortClosed(t, a)
	}
}

func waitPortClosed(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return
		}
		_ = c.Close()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("listener %s is still accepting connections after close", addr)
}

func TestServePrefersWorkDirOverHomeAndHonorsCustomShell(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	// Resolve symlinks (macOS /var -> /private/var) so pwd comparison matches.
	realWorkDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		t.Fatal(err)
	}

	conn := dialWithConfig(t, Config{
		Shell:   "/bin/sh",
		WorkDir: workDir,
		Env:     append(os.Environ(), "HOME="+homeDir),
	})

	// 1. Exec session starts in WorkDir instead of HOME.
	sess, err := conn.NewSession()
	if err != nil {
		t.Fatalf("open exec session: %v", err)
	}
	out, err := sess.Output("pwd -P")
	_ = sess.Close()
	if err != nil {
		t.Fatalf("pwd: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != realWorkDir {
		t.Fatalf("exec pwd = %q, want WorkDir %q (not HOME %q)", got, realWorkDir, homeDir)
	}

	// 2. SFTP session starts in WorkDir instead of HOME.
	const sftpTestFile = "in-workdir.txt"
	sftpClient, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatalf("sftp.NewClient: %v", err)
	}
	f, err := sftpClient.Create(sftpTestFile)
	if err != nil {
		_ = sftpClient.Close()
		t.Fatalf("sftp create: %v", err)
	}
	_, _ = f.Write([]byte("ok"))
	_ = f.Close()
	_ = sftpClient.Close()

	if _, err := os.Stat(filepath.Join(workDir, sftpTestFile)); err != nil {
		t.Fatalf("expected SFTP file in WorkDir %q: %v", workDir, err)
	}
	if _, err := os.Stat(filepath.Join(homeDir, sftpTestFile)); !os.IsNotExist(err) {
		t.Fatalf("unexpected SFTP file created in HOME %q", homeDir)
	}

	// 3. Interactive PTY shell honors configured Shell (/bin/sh).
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
	_, _ = io.WriteString(stdin, "pwd -P; exit\n")
	_ = ptySess.Wait()
	if !strings.Contains(outBuf.String(), realWorkDir) {
		t.Fatalf("interactive shell output missing WorkDir %q: %q", realWorkDir, outBuf.String())
	}
}

func TestResolveWorkDirAndNonRootSessionEnv(t *testing.T) {
	homeDir := t.TempDir()
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")

	if got := resolveWorkDir(missingDir, []string{"HOME=" + homeDir}); got != homeDir {
		t.Errorf("resolveWorkDir(missing, home) = %q, want fallback %q", got, homeDir)
	}

	// Unknown non-root UID with HOME=/root falls back to WorkDir, or /tmp when WorkDir is empty.
	unknownUID := int64(999991)
	envWithWorkDir := resolveSessionEnv(
		[]string{testPathEnv, "HOME=" + defaultRootHome},
		sessionSpec{user: testUser, agentSock: "/tmp/ag/agent.sock"},
		Config{RunAsUser: &unknownUID, WorkDir: testWorkDirPath},
	)
	if got := lastEnvValue(envWithWorkDir, testHomeEnvKey); got != testWorkDirPath {
		t.Errorf("non-root HOME with WorkDir = %q, want %s", got, testWorkDirPath)
	}
	if got := lastEnvValue(envWithWorkDir, "SSH_AUTH_SOCK"); got != "/tmp/ag/agent.sock" {
		t.Errorf("SSH_AUTH_SOCK = %q, want /tmp/ag/agent.sock", got)
	}

	envNoWorkDir := resolveSessionEnv(
		[]string{"HOME=" + defaultRootHome},
		sessionSpec{user: testUser},
		Config{RunAsUser: &unknownUID},
	)
	if got := lastEnvValue(envNoWorkDir, testHomeEnvKey); got != fallbackTmpHome {
		t.Errorf("non-root HOME without WorkDir = %q, want %s", got, fallbackTmpHome)
	}

	// Explicit non-root HOME in base env must be preserved.
	envExplicit := resolveSessionEnv(
		[]string{"HOME=/home/custom"},
		sessionSpec{user: testDevUser},
		Config{RunAsUser: &unknownUID, WorkDir: testWorkDirPath},
	)
	if got := lastEnvValue(envExplicit, testHomeEnvKey); got != "/home/custom" {
		t.Errorf("explicit non-root HOME = %q, want /home/custom", got)
	}

	// Serve rejects invalid credential IDs early.
	neg := int64(-1)
	if err := Serve(context.Background(), Config{
		HostKey:        newSigner(t),
		AuthorizedKeys: []ssh.PublicKey{newSigner(t).PublicKey()},
		RunAsUser:      &neg,
	}); err == nil {
		t.Fatal("expected Serve to reject negative RunAsUser")
	}
	maxID := int64(math.MaxUint32)
	if err := validateCredentialIDs(&maxID, nil, nil); err == nil {
		t.Fatal("expected validateCredentialIDs to reject runAsUser == MaxUint32")
	}
	if err := validateCredentialIDs(nil, &maxID, nil); err == nil {
		t.Fatal("expected validateCredentialIDs to reject runAsGroup == MaxUint32")
	}
	if err := validateCredentialIDs(nil, nil, []int64{maxID}); err == nil {
		t.Fatal("expected validateCredentialIDs to reject supplemental group == MaxUint32")
	}
	tooBig := int64(math.MaxUint32) + 1
	if err := validateCredentialIDs(nil, &tooBig, nil); err == nil {
		t.Fatal("expected validateCredentialIDs to reject runAsGroup > MaxUint32")
	}
	if err := validateCredentialIDs(nil, nil, []int64{100, -5}); err == nil {
		t.Fatal("expected validateCredentialIDs to reject negative supplemental group")
	}
	if err := validateCredentialIDs(new(int64(1000)), new(int64(1000)), []int64{100, 200}); err != nil {
		t.Fatalf("unexpected error for valid credential IDs: %v", err)
	}
	if !slices.Contains(agentSocketBaseCandidates("/custom/dir"), "/custom/dir") {
		t.Fatal("expected custom agent socket base dir in candidates")
	}
}

func TestServeSFTPStdio(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.txt"), []byte("stdio-sftp"), 0o600); err != nil {
		t.Fatal(err)
	}

	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()

	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = serverWrite.Close() }()
		errCh <- ServeSFTPStdio(serverRead, serverWrite, dir)
	}()

	cli, err := sftp.NewClientPipe(clientRead, clientWrite)
	if err != nil {
		t.Fatalf("NewClientPipe: %v", err)
	}
	f, err := cli.Open("sample.txt")
	if err != nil {
		_ = cli.Close()
		t.Fatalf("sftp open: %v", err)
	}
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || string(data) != "stdio-sftp" {
		_ = cli.Close()
		t.Fatalf("sftp read = %q, err=%v", string(data), err)
	}
	_ = cli.Close()
	_ = clientWrite.Close()
	_ = clientRead.Close()

	select {
	case srvErr := <-errCh:
		if srvErr != nil {
			t.Fatalf("ServeSFTPStdio error: %v", srvErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeSFTPStdio did not return after client closed")
	}
}

func TestCreateAgentSocketChownsSocketBeforeDirAndPropagatesError(t *testing.T) {
	origChown := agentChownPath
	t.Cleanup(func() { agentChownPath = origChown })

	shortBase, err := os.MkdirTemp("/tmp", "dbx-ag-chown-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortBase) })

	// 1. Socket path must be chowned before its parent directory.
	var calls []string
	agentChownPath = func(target string, _, _ *int64) error {
		calls = append(calls, target)
		return nil
	}
	agentDir, sockPath, ln, err := createAgentSocket(Config{
		AgentSocketBaseDir: shortBase,
		RunAsUser:          new(int64(1000)),
		RunAsGroup:         new(int64(1000)),
	})
	if err != nil {
		t.Fatalf("createAgentSocket: %v", err)
	}
	_ = ln.Close()
	_ = os.RemoveAll(agentDir)

	if want := []string{sockPath, agentDir}; !slices.Equal(calls, want) {
		t.Fatalf("chown order = %v, want %v (socket before dir)", calls, want)
	}

	// 2. Socket chown error must fail closed and clean up agentDir.
	agentChownPath = func(target string, _, _ *int64) error {
		if filepath.Base(target) == agentSocketFileName {
			return errors.New("socket lchown denied")
		}
		return nil
	}
	if dir, sock, gotLn, createErr := createAgentSocket(Config{
		AgentSocketBaseDir: shortBase,
		RunAsUser:          new(int64(1000)),
	}); createErr == nil || !strings.Contains(createErr.Error(), "socket lchown denied") {
		if gotLn != nil {
			_ = gotLn.Close()
		}
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
		t.Fatalf("createAgentSocket(sock chown err) = (%q, %q, %v), want socket lchown denied", dir, sock, createErr)
	}
	if entries, readErr := os.ReadDir(shortBase); readErr != nil || len(entries) != 0 {
		t.Fatalf("leftover entries after socket chown failure: %v (err=%v)", entries, readErr)
	}

	// 3. Directory chown error must also fail closed and clean up agentDir.
	agentChownPath = func(target string, _, _ *int64) error {
		if strings.HasPrefix(filepath.Base(target), agentDirPrefix) {
			return errors.New("dir lchown denied")
		}
		return nil
	}
	if dir, sock, gotLn, createErr := createAgentSocket(Config{
		AgentSocketBaseDir: shortBase,
		RunAsUser:          new(int64(1000)),
	}); createErr == nil || !strings.Contains(createErr.Error(), "dir lchown denied") {
		if gotLn != nil {
			_ = gotLn.Close()
		}
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
		t.Fatalf("createAgentSocket(dir chown err) = (%q, %q, %v), want dir lchown denied", dir, sock, createErr)
	}
	if entries, readErr := os.ReadDir(shortBase); readErr != nil || len(entries) != 0 {
		t.Fatalf("leftover entries after dir chown failure: %v (err=%v)", entries, readErr)
	}
}

type failingAcceptListener struct {
	err    error
	closed atomic.Bool
}

func (l *failingAcceptListener) Accept() (net.Conn, error) { return nil, l.err }
func (l *failingAcceptListener) Close() error {
	l.closed.Store(true)
	return nil
}
func (l *failingAcceptListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP(loopbackIPv4), Port: 12345}
}

func TestReverseForwarderAcceptErrorReleasesListenerAndQuotaSlot(t *testing.T) {
	global := newServerLimits(Config{MaxReverseForwardsGlobal: 1})
	limits := newConnLimits(global, Config{})
	rf := newReverseForwarder(context.Background(), nil, Config{MaxReverseForwards: 1}, limits, nil, func(string, ...any) {})

	// Simulate handleStart having registered the listener and acquired 1 global slot.
	if !global.reverseListeners.tryAcquire() {
		t.Fatal("failed to acquire initial global reverse listener slot")
	}
	ln := &failingAcceptListener{err: errors.New("simulated EMFILE accept failure")}
	key := reverseForwardKey{addr: loopbackIPv4, port: 12345}
	rf.mu.Lock()
	rf.listeners[key] = ln
	rf.mu.Unlock()

	rf.serveListener(key, ln, loopbackIPv4, 12345)

	if !ln.closed.Load() {
		t.Fatal("serveListener did not close listener after non-ErrClosed accept error")
	}
	rf.mu.Lock()
	remaining := len(rf.listeners)
	rf.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("serveListener leaked per-connection listener slot: remaining=%d", remaining)
	}
	if !global.reverseListeners.tryAcquire() {
		t.Fatal("serveListener leaked global reverse listener semaphore slot")
	}
	global.reverseListeners.release()
}

func TestServeReversePortForwardingEnforcesGlobalLimit(t *testing.T) {
	host := newSigner(t)
	client := newSigner(t)
	addr := serve(t, Config{
		HostKey:                    host,
		AuthorizedKeys:             []ssh.PublicKey{client.PublicKey()},
		AllowReversePortForwarding: true,
		MaxReverseForwards:         2,
		MaxReverseForwardsGlobal:   2,
	})

	dialClient := func() *ssh.Client {
		c, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
			User:            testUser,
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(client)},
			HostKeyCallback: ssh.FixedHostKey(host.PublicKey()),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	c1 := dialClient()
	c2 := dialClient()

	ln1, err := c1.Listen("tcp", testLoopbackListen)
	if err != nil {
		t.Fatalf("c1 listen 1: %v", err)
	}
	ln2, err := c1.Listen("tcp", testLoopbackListen)
	if err != nil {
		_ = ln1.Close()
		t.Fatalf("c1 listen 2: %v", err)
	}
	defer func() { _ = ln2.Close() }()

	// Global limit (2) is full, so c2 must be rejected.
	if extra, extraErr := c2.Listen("tcp", testLoopbackListen); extraErr == nil {
		_ = extra.Close()
		_ = ln1.Close()
		t.Fatal("expected c2 reverse forward to be rejected when MaxReverseForwardsGlobal=2 is full")
	}

	// Closing ln1 frees 1 global slot so c2 can bind cleanly.
	addr1 := ln1.Addr().String()
	_ = ln1.Close()
	waitPortClosed(t, addr1)

	ln3, err := c2.Listen("tcp", testLoopbackListen)
	if err != nil {
		t.Fatalf("c2 listen after global slot freed: %v", err)
	}
	_ = ln3.Close()
}

func TestServeAgentForwardingEnforcesBridgeConcurrencyLimit(t *testing.T) {
	shortBase, err := os.MkdirTemp("/tmp", "dbx-ag-lim-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortBase) })

	conn := dialWithConfig(t, Config{
		AllowAgentForwarding:   true,
		AgentSocketBaseDir:     shortBase,
		MaxAgentBridgesPerConn: 1,
		MaxAgentBridgesGlobal:  1,
	})

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: priv, Comment: "limit-test"}); err != nil {
		t.Fatal(err)
	}
	if err := agent.ForwardToAgent(conn, keyring); err != nil {
		t.Fatal(err)
	}

	sess, err := conn.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()
	if err := agent.RequestAgentForwarding(sess); err != nil {
		t.Fatal(err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start(`echo "$SSH_AUTH_SOCK"; read dummy || true`); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	sockPath := strings.TrimSpace(line)

	// Hold the single allowed agent bridge slot open.
	firstConn, err := net.DialTimeout("unix", sockPath, 5*time.Second)
	if err != nil {
		t.Fatalf("first unix dial: %v", err)
	}
	ag1 := agent.NewClient(firstConn)
	if keys, listErr := ag1.List(); listErr != nil || len(keys) != 1 {
		_ = firstConn.Close()
		t.Fatalf("first agent List = (%v, %v), want 1 key", keys, listErr)
	}

	// Second concurrent connection exceeds MaxAgentBridgesPerConn=1 and must be closed.
	secondConn, err := net.DialTimeout("unix", sockPath, 5*time.Second)
	if err == nil {
		defer func() { _ = secondConn.Close() }()
		_ = secondConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 16)
		if _, readErr := secondConn.Read(buf); readErr == nil {
			t.Fatal("expected excess concurrent agent connection to be closed")
		}
	}

	// Closing firstConn releases the slot so a subsequent agent request succeeds.
	_ = firstConn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		thirdConn, dErr := net.DialTimeout("unix", sockPath, 2*time.Second)
		if dErr == nil {
			keys, lErr := agent.NewClient(thirdConn).List()
			_ = thirdConn.Close()
			if lErr == nil && len(keys) == 1 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("agent bridge concurrency slot did not recover after first connection closed")
		}
		time.Sleep(20 * time.Millisecond)
	}

	_ = stdin.Close()
	_ = sess.Wait()
}
