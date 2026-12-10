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
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"golang.org/x/crypto/ssh"
)

const (
	agentForwardRequestType   = "auth-agent-req@openssh.com"
	agentForwardChannelType   = "auth-agent@openssh.com"
	defaultAgentSocketBaseDir = "/run/devbox"
	agentDirPrefix            = "agent-"
	agentSocketFileName       = "agent.sock"
	maxUnixSocketPathLen      = 100
)

var agentChownPath = chownPathIfRoot

// agentForwarder owns one per-session Unix domain socket that bridges local
// ssh-agent clients inside the DevBox back to the SSH client over
// auth-agent@openssh.com channels.
type agentForwarder struct {
	dir        string
	sockPath   string
	listener   net.Listener
	cancel     context.CancelFunc
	acceptDone chan struct{}
	bridgeWG   sync.WaitGroup
	closeOnce  sync.Once
}

func startAgentForwarder(
	ctx context.Context,
	sshConn ssh.Conn,
	cfg Config,
	limits *connLimits,
	logf func(string, ...any),
) (*agentForwarder, error) {
	dir, sockPath, listener, err := createAgentSocket(cfg)
	if err != nil {
		return nil, err
	}

	fwdCtx, cancel := context.WithCancel(ctx)
	fwd := &agentForwarder{
		dir:        dir,
		sockPath:   sockPath,
		listener:   listener,
		cancel:     cancel,
		acceptDone: make(chan struct{}),
	}

	stop := context.AfterFunc(fwdCtx, func() {
		_ = listener.Close()
	})
	go func() {
		defer close(fwd.acceptDone)
		defer stop()
		defer func() { _ = listener.Close() }()
		for {
			localConn, acceptErr := listener.Accept()
			if acceptErr != nil {
				if fwdCtx.Err() != nil || errors.Is(acceptErr, net.ErrClosed) {
					return
				}
				logf("Agent forward accept failed", "err", acceptErr.Error())
				return
			}
			if err := verifyAgentPeerCred(localConn, cfg); err != nil {
				logf("Rejected SSH agent connection: peer credential mismatch", "err", err.Error())
				_ = localConn.Close()
				continue
			}
			var globalBridge, connBridge semaphore
			if limits != nil {
				connBridge = limits.agentBridges
				if limits.global != nil {
					globalBridge = limits.global.agentBridges
				}
			}
			if !tryAcquireBoth(globalBridge, connBridge) {
				logf("Rejected SSH agent connection: concurrency limit reached")
				_ = localConn.Close()
				continue
			}
			fwd.bridgeWG.Go(func() {
				defer releaseBoth(globalBridge, connBridge)
				bridgeAgentConn(fwdCtx, sshConn, localConn, cfg, logf)
			})
		}
	}()
	return fwd, nil
}

func (f *agentForwarder) SocketPath() string {
	if f == nil {
		return ""
	}
	return f.sockPath
}

// Close tears down the listener, cancels active agent bridges, and removes the
// per-session socket and private temp directory.
func (f *agentForwarder) Close() {
	if f == nil {
		return
	}
	f.closeOnce.Do(func() {
		f.cancel()
		_ = f.listener.Close()
		<-f.acceptDone
		f.bridgeWG.Wait()
		_ = os.RemoveAll(f.dir)
	})
}

func createAgentSocket(cfg Config) (string, string, net.Listener, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", nil, fmt.Errorf("generate agent directory suffix: %w", err)
	}
	suffix := agentDirPrefix + hex.EncodeToString(raw[:])

	var lastErr error
	for _, base := range agentSocketBaseCandidates(cfg.AgentSocketBaseDir) {
		agentDir := filepath.Join(base, suffix)
		sockPath := filepath.Join(agentDir, agentSocketFileName)
		if len(sockPath) > maxUnixSocketPathLen {
			lastErr = fmt.Errorf("agent socket path %q exceeds unix socket path limit", sockPath)
			continue
		}
		if err := os.MkdirAll(base, 0o755); err != nil {
			lastErr = err
			continue
		}
		if err := os.Mkdir(agentDir, 0o700); err != nil {
			lastErr = err
			continue
		}
		if err := os.Chmod(agentDir, 0o700); err != nil {
			_ = os.RemoveAll(agentDir)
			lastErr = err
			continue
		}
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			_ = os.RemoveAll(agentDir)
			lastErr = err
			continue
		}
		if err := os.Chmod(sockPath, 0o600); err != nil {
			_ = ln.Close()
			_ = os.RemoveAll(agentDir)
			lastErr = err
			continue
		}
		// Keep agentDir owned by root (0711 when non-root RunAsUser is configured)
		// so the non-root user can traverse agentDir to connect to sockPath (0600,
		// chowned + SO_PEERCRED-enforced) without being able to create files inside
		// /run/devbox-state or rename agentDir.
		dirMode := os.FileMode(0o700)
		if cfg.RunAsUser != nil && *cfg.RunAsUser > 0 {
			dirMode = 0o711
		}
		if err := os.Chmod(agentDir, dirMode); err != nil {
			_ = ln.Close()
			_ = os.RemoveAll(agentDir)
			lastErr = err
			continue
		}
		if err := agentChownPath(sockPath, cfg.RunAsUser, cfg.RunAsGroup); err != nil {
			_ = ln.Close()
			_ = os.RemoveAll(agentDir)
			lastErr = err
			continue
		}
		return agentDir, sockPath, ln, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no writable directory available for agent socket")
	}
	return "", "", nil, fmt.Errorf("create agent socket: %w", lastErr)
}

func agentSocketBaseCandidates(preferred string) []string {
	candidates := make([]string, 0, 3)
	if preferred != "" {
		candidates = append(candidates, preferred)
	}
	// Never consult ambient $TMPDIR (os.TempDir()) when running as UID 0: a
	// user-controlled TMPDIR could redirect agent socket creation into an
	// untrusted symlinked directory. Use only operator-managed paths or /tmp.
	candidates = append(candidates, defaultAgentSocketBaseDir, fallbackTmpHome)
	out := make([]string, 0, len(candidates))
	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		cleaned := filepath.Clean(dir)
		if !slices.Contains(out, cleaned) {
			out = append(out, cleaned)
		}
	}
	return out
}

func bridgeAgentConn(
	ctx context.Context,
	sshConn ssh.Conn,
	localConn net.Conn,
	cfg Config,
	logf func(string, ...any),
) {
	defer func() { _ = localConn.Close() }()
	notifyActivity(cfg)

	channel, reqs, err := sshConn.OpenChannel(agentForwardChannelType, nil)
	if err != nil {
		logf("Could not open SSH agent channel", "err", err.Error())
		return
	}
	defer func() { _ = channel.Close() }()
	go ssh.DiscardRequests(reqs)

	stop := context.AfterFunc(ctx, func() {
		_ = channel.Close()
		_ = localConn.Close()
	})
	defer stop()

	var wg sync.WaitGroup
	wg.Go(func() {
		copyPooled(localConn, wrapActivityReader(channel, cfg))
		if unixConn, ok := localConn.(*net.UnixConn); ok {
			_ = unixConn.CloseWrite()
		}
	})
	wg.Go(func() {
		copyPooled(channel, wrapActivityReader(localConn, cfg))
		_ = channel.CloseWrite()
	})
	wg.Wait()
}
