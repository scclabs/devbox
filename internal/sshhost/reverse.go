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
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
)

const (
	// defaultMaxReverseForwards caps simultaneous tcpip-forward listeners per
	// SSH connection so a single client cannot exhaust local ephemeral ports.
	defaultMaxReverseForwards = 16

	tcpipForwardRequestType       = "tcpip-forward"
	cancelTCPIPForwardRequestType = "cancel-tcpip-forward"
	forwardedTCPIPChannelType     = "forwarded-tcpip"
	loopbackIPv4                  = "127.0.0.1"
	loopbackIPv6                  = "::1"
)

// tcpipForwardPayload is the wire payload of tcpip-forward and
// cancel-tcpip-forward global requests (RFC 4254 Section 7.1).
type tcpipForwardPayload struct {
	BindAddr string
	BindPort uint32
}

// forwardedTCPIPPayload is the wire payload of a forwarded-tcpip channel open
// (RFC 4254 Section 7.2).
type forwardedTCPIPPayload struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

type reverseForwardKey struct {
	addr string
	port uint32
}

// reverseForwarder manages loopback-only reverse port forwards for one SSH
// connection and tears down all listeners when cancelled or disconnected.
type reverseForwarder struct {
	ctx         context.Context
	sshConn     ssh.Conn
	cfg         Config
	limits      *connLimits
	wg          *sync.WaitGroup
	logf        func(string, ...any)
	maxForwards int

	mu        sync.Mutex
	closed    bool
	listeners map[reverseForwardKey]net.Listener
}

func newReverseForwarder(
	ctx context.Context,
	sshConn ssh.Conn,
	cfg Config,
	limits *connLimits,
	wg *sync.WaitGroup,
	logf func(string, ...any),
) *reverseForwarder {
	limit := cfg.MaxReverseForwards
	if limit <= 0 {
		limit = defaultMaxReverseForwards
	}
	return &reverseForwarder{
		ctx:         ctx,
		sshConn:     sshConn,
		cfg:         cfg,
		limits:      limits,
		wg:          wg,
		logf:        logf,
		maxForwards: limit,
		listeners:   make(map[reverseForwardKey]net.Listener),
	}
}

func (r *reverseForwarder) globalListenerSem() semaphore {
	if r.limits == nil || r.limits.global == nil {
		return nil
	}
	return r.limits.global.reverseListeners
}

func (r *reverseForwarder) spawn(fn func()) {
	if r.wg != nil {
		r.wg.Go(fn)
		return
	}
	go fn()
}

func (r *reverseForwarder) handleGlobalRequests(reqs <-chan *ssh.Request) {
	for req := range reqs {
		switch req.Type {
		case tcpipForwardRequestType:
			r.handleStart(req)
		case cancelTCPIPForwardRequestType:
			r.handleCancel(req)
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func (r *reverseForwarder) handleStart(req *ssh.Request) {
	if !r.cfg.AllowReversePortForwarding {
		_ = req.Reply(false, nil)
		return
	}
	var payload tcpipForwardPayload
	if err := ssh.Unmarshal(req.Payload, &payload); err != nil || payload.BindPort > 65535 {
		_ = req.Reply(false, nil)
		return
	}
	bindHost, ok := normalizeReverseBindAddr(payload.BindAddr)
	if !ok {
		r.logf("Rejected non-loopback reverse port forward", "addr", payload.BindAddr, "port", payload.BindPort)
		_ = req.Reply(false, nil)
		return
	}

	r.mu.Lock()
	if r.closed || len(r.listeners) >= r.maxForwards {
		limit := r.maxForwards
		r.mu.Unlock()
		r.logf("Rejected reverse port forward: limit reached", "limit", limit)
		_ = req.Reply(false, nil)
		return
	}
	r.mu.Unlock()

	globalSem := r.globalListenerSem()
	if !globalSem.tryAcquire() {
		r.logf("Rejected reverse port forward: global limit reached")
		_ = req.Reply(false, nil)
		return
	}

	bindTarget := net.JoinHostPort(bindHost, strconv.FormatUint(uint64(payload.BindPort), 10))
	ln, err := net.Listen("tcp", bindTarget)
	if err != nil {
		globalSem.release()
		r.logf("Could not bind reverse port forward", "addr", bindTarget, "err", err.Error())
		_ = req.Reply(false, nil)
		return
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr == nil {
		globalSem.release()
		_ = ln.Close()
		_ = req.Reply(false, nil)
		return
	}
	boundPort := uint32(tcpAddr.Port)
	key := reverseForwardKey{addr: bindHost, port: boundPort}

	r.mu.Lock()
	if r.closed || len(r.listeners) >= r.maxForwards {
		r.mu.Unlock()
		globalSem.release()
		_ = ln.Close()
		_ = req.Reply(false, nil)
		return
	}
	if _, exists := r.listeners[key]; exists {
		r.mu.Unlock()
		globalSem.release()
		_ = ln.Close()
		_ = req.Reply(false, nil)
		return
	}
	r.listeners[key] = ln
	r.mu.Unlock()

	var replyPayload []byte
	if req.WantReply && payload.BindPort == 0 {
		replyPayload = ssh.Marshal(struct{ Port uint32 }{boundPort})
	}
	_ = req.Reply(true, replyPayload)
	notifyActivity(r.cfg)

	r.spawn(func() {
		r.serveListener(key, ln, payload.BindAddr, boundPort)
	})
}

func (r *reverseForwarder) handleCancel(req *ssh.Request) {
	if !r.cfg.AllowReversePortForwarding {
		_ = req.Reply(false, nil)
		return
	}
	var payload tcpipForwardPayload
	if err := ssh.Unmarshal(req.Payload, &payload); err != nil || payload.BindPort == 0 || payload.BindPort > 65535 {
		_ = req.Reply(false, nil)
		return
	}
	bindHost, ok := normalizeReverseBindAddr(payload.BindAddr)
	if !ok {
		_ = req.Reply(false, nil)
		return
	}

	key := reverseForwardKey{addr: bindHost, port: payload.BindPort}
	r.mu.Lock()
	ln, exists := r.listeners[key]
	if exists {
		delete(r.listeners, key)
	}
	r.mu.Unlock()

	if !exists {
		_ = req.Reply(false, nil)
		return
	}
	r.globalListenerSem().release()
	_ = ln.Close()
	_ = req.Reply(true, nil)
}

func (r *reverseForwarder) serveListener(key reverseForwardKey, ln net.Listener, origBindAddr string, boundPort uint32) {
	defer func() {
		// Always close the listener and release its quota slot (both per-conn
		// and global) if this listener is still registered — prevents leaking
		// FDs and quota slots on non-ErrClosed accept errors.
		released := false
		r.mu.Lock()
		if cur, ok := r.listeners[key]; ok && cur == ln {
			delete(r.listeners, key)
			released = true
		}
		r.mu.Unlock()
		if released {
			r.globalListenerSem().release()
		}
		_ = ln.Close()
	}()

	for {
		localConn, err := ln.Accept()
		if err != nil {
			if r.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			r.logf("Reverse port forward accept failed", "port", boundPort, "err", err.Error())
			return
		}
		var globalBridge, connBridge semaphore
		if r.limits != nil {
			connBridge = r.limits.reverseBridges
			if r.limits.global != nil {
				globalBridge = r.limits.global.reverseBridges
			}
		}
		if !tryAcquireBoth(globalBridge, connBridge) {
			r.logf("Rejected reverse port forward connection: concurrency limit reached", "port", boundPort)
			_ = localConn.Close()
			continue
		}
		r.spawn(func() {
			defer releaseBoth(globalBridge, connBridge)
			r.bridgeConn(localConn, origBindAddr, boundPort)
		})
	}
}

func (r *reverseForwarder) bridgeConn(localConn net.Conn, origBindAddr string, boundPort uint32) {
	defer func() { _ = localConn.Close() }()
	notifyActivity(r.cfg)

	originAddr, originPort := tcpOrigin(localConn.RemoteAddr())
	payload := forwardedTCPIPPayload{
		DestAddr:   origBindAddr,
		DestPort:   boundPort,
		OriginAddr: originAddr,
		OriginPort: originPort,
	}
	channel, reqs, err := r.sshConn.OpenChannel(forwardedTCPIPChannelType, ssh.Marshal(payload))
	if err != nil {
		r.logf("Could not open forwarded-tcpip channel", "port", boundPort, "err", err.Error())
		return
	}
	defer func() { _ = channel.Close() }()
	go ssh.DiscardRequests(reqs)

	stop := context.AfterFunc(r.ctx, func() {
		_ = channel.Close()
		_ = localConn.Close()
	})
	defer stop()

	var wg sync.WaitGroup
	wg.Go(func() {
		copyPooled(localConn, wrapActivityReader(channel, r.cfg))
		if tcpConn, ok := localConn.(*net.TCPConn); ok {
			_ = tcpConn.CloseWrite()
		}
	})
	wg.Go(func() {
		copyPooled(channel, wrapActivityReader(localConn, r.cfg))
		_ = channel.CloseWrite()
	})
	wg.Wait()
}

// CloseAll closes every active reverse-forward listener owned by this SSH
// connection and prevents new forwards from being registered.
func (r *reverseForwarder) CloseAll() {
	r.mu.Lock()
	r.closed = true
	toClose := make([]net.Listener, 0, len(r.listeners))
	for _, ln := range r.listeners {
		toClose = append(toClose, ln)
	}
	clear(r.listeners)
	r.mu.Unlock()

	globalSem := r.globalListenerSem()
	for _, ln := range toClose {
		globalSem.release()
		_ = ln.Close()
	}
}

// normalizeReverseBindAddr enforces loopback-only binding for tcpip-forward:
// "", "localhost", "127.0.0.1", and "::1" are accepted (with "" and "localhost"
// normalized to 127.0.0.1), and all wildcard or non-loopback addresses are
// rejected so a reverse forward never exposes a port to the cluster network.
func normalizeReverseBindAddr(addr string) (string, bool) {
	switch {
	case addr == "", strings.EqualFold(addr, "localhost"), addr == loopbackIPv4:
		return loopbackIPv4, true
	case addr == loopbackIPv6:
		return loopbackIPv6, true
	default:
		return "", false
	}
}

func tcpOrigin(addr net.Addr) (string, uint32) {
	if tcpAddr, ok := addr.(*net.TCPAddr); ok && tcpAddr != nil {
		return tcpAddr.IP.String(), uint32(tcpAddr.Port)
	}
	return loopbackIPv4, 0
}
