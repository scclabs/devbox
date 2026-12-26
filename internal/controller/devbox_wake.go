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

package controller

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	defaultWakeTimeout        = 120 * time.Second
	maxWakeTimeout            = 300 * time.Second
	defaultWakePollInterval   = time.Second
	defaultWakeMaxConcurrency = 512
	wakeReadHeaderTimeout     = 10 * time.Second
	wakeIdleTimeout           = 60 * time.Second
	wakeMaxHeaderBytes        = 16 << 10
	wakeShutdownTimeout       = 5 * time.Second
	wakeProxyDialRetryTimeout = 8 * time.Second
	wakeProxyDialAttempt      = 2 * time.Second

	wakeLastActiveDebounce   = 2 * time.Minute
	defaultWakeStopCooldown  = 30 * time.Second
	wakeRateLimitLRUCapacity = 4096
	defaultWakeRatePerSecond = 60.0
	defaultWakeRateBurst     = 128
	wakeRateLimitMsg         = "wake proxy rate limit reached; retry shortly"
	wakeSourceAPI            = "wake-api"
	wakeSourceHTTPBrowser    = "http-browser"
	wakeSourceHTTPAPI        = "http-api"

	// wakeAuthWildcardNamespace is the sole allowlist entry that restores the
	// historical cluster-wide meaning of WakeServer.AuthToken.
	wakeAuthWildcardNamespace = "*"
	// defaultScopedTokensRefreshInterval bounds how long a namespace-scoped
	// token Secret read is reused, so rotating the Secret takes effect without
	// restarting the operator.
	defaultScopedTokensRefreshInterval = 30 * time.Second
	// wakeScopedTokensReadTimeout bounds a live namespace-scoped token Secret read.
	wakeScopedTokensReadTimeout = 5 * time.Second
	wakeForbiddenMsg            = "forbidden: wake credential is not authorized for this namespace"
)

// WakeResponse is the JSON payload returned by POST /wake/{namespace}/{name}.
type WakeResponse struct {
	Namespace string                            `json:"namespace,omitempty"`
	Name      string                            `json:"name,omitempty"`
	Phase     devpilotv1alpha1.DevBoxPhase      `json:"phase,omitempty"`
	Ready     bool                              `json:"ready"`
	Endpoints *devpilotv1alpha1.DevBoxEndpoints `json:"endpoints,omitempty"`
	Message   string                            `json:"message,omitempty"`
}

// WakeServer serves the scale-to-zero auto-wake HTTP API (/healthz and
// POST /wake/{namespace}/{name}) as a controller-runtime manager.Runnable.
type WakeServer struct {
	Client client.Client
	// APIReader reads live objects, bypassing any cache. Namespace-scoped wake
	// credentials are read through it so a rotated Secret is picked up promptly.
	APIReader client.Reader
	Addr      string
	// AuthToken is the legacy single wake credential. Since credential scoping
	// landed it is accepted only for the namespaces listed in
	// AuthTokenNamespaces, so a shared token can no longer wake every tenant.
	AuthToken string
	// AuthTokenNamespaces lists the namespaces AuthToken may wake. The single
	// entry "*" restores the historical cluster-wide behaviour; an empty list
	// denies every namespace (fail-closed).
	AuthTokenNamespaces []string
	// ScopedTokensSecretName names a Secret (in ScopedTokensSecretNamespace)
	// whose keys are namespaces and whose values are the bearer tokens
	// authorized to wake DevBoxes in that namespace. Empty disables
	// namespace-scoped credentials.
	ScopedTokensSecretName string
	// ScopedTokensSecretNamespace is the namespace holding
	// ScopedTokensSecretName. Empty fails closed: a configured Secret that
	// cannot be located authorizes nothing.
	ScopedTokensSecretNamespace string
	// ScopedTokensRefreshInterval bounds how long a namespace-scoped token
	// Secret read is reused (default: 30s; <0 reads it on every request, which
	// makes rotations apply immediately).
	ScopedTokensRefreshInterval time.Duration

	PollInterval   time.Duration
	MaxConcurrency int
	// RateLimitPerSecond and RateLimitBurst configure per-IP and per-DevBox
	// token-bucket rate limiting (defaults: 60/s, burst 128).
	RateLimitPerSecond float64
	RateLimitBurst     int
	// AccessDomain is the cluster's published HTTP access domain used to index
	// DevBox HTTP port hostnames for HTTPRoute auto-wake switching.
	AccessDomain string
	// BackendDialTarget optionally overrides the upstream host:port dialed when
	// proxying a woken HTTP request (defaults to "<name>.<namespace>.svc:<port>").
	BackendDialTarget func(namespace, name string, port int32) string
	// StopCooldown suppresses auto-wake immediately after a DevBox stops to prevent
	// residual client reconnect storms from waking it back up (default: 30s; <0 disables).
	StopCooldown time.Duration

	semOnce   sync.Once
	sem       chan struct{}
	limOnce   sync.Once
	ipLimit   *lruRateLimiter
	boxLimit  *lruRateLimiter
	wakeGroup inFlightGroup[wakeTriggerResult]

	scopedMu       sync.Mutex
	scopedTokens   map[string]string
	scopedLoaded   bool
	scopedReadAt   time.Time
	scopedErrUntil time.Time

	watchMu       sync.Mutex
	watchAttached bool
	waiters       map[client.ObjectKey]*wakeWaiter

	hostMu    sync.RWMutex
	hostIndex map[string]wakeHostTarget
	boxHosts  map[client.ObjectKey][]string

	proxyTransportOnce sync.Once
	proxyTransport     *http.Transport
}

type wakeHostTarget struct {
	Namespace string
	Name      string
	PortName  string
	Port      int32
}

type wakeWaiter struct {
	ch   chan struct{}
	refs int
}

type wakeTriggerResult struct {
	box        *devpilotv1alpha1.DevBox
	statusCode int
	message    string
	done       bool
	targetGen  int64
}

type wakeRequestMeta struct {
	Source    string
	Method    string
	Path      string
	RemoteIP  string
	UserAgent string
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

type lruRateLimiter struct {
	mu    sync.Mutex
	rate  float64
	burst float64
	lru   *boundedLRU[string, *tokenBucket]
}

func newLRURateLimiter(capacity int, ratePerSec float64, burst int) *lruRateLimiter {
	if ratePerSec <= 0 {
		ratePerSec = defaultWakeRatePerSecond
	}
	if burst <= 0 {
		burst = defaultWakeRateBurst
	}
	return &lruRateLimiter{
		rate:  ratePerSec,
		burst: float64(burst),
		lru:   newBoundedLRU[string, *tokenBucket](capacity),
	}
}

func (l *lruRateLimiter) Allow(key string, now time.Time) bool {
	if l == nil || key == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.lru.Get(key)
	if !ok {
		b = &tokenBucket{tokens: l.burst, last: now}
		l.lru.Set(key, b)
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(l.burst, b.tokens+elapsed*l.rate)
		b.last = now
	}
	if b.tokens < 1.0 {
		return false
	}
	b.tokens--
	return true
}

var (
	_ manager.Runnable               = (*WakeServer)(nil)
	_ manager.LeaderElectionRunnable = (*WakeServer)(nil)
)

// NewWakeServer constructs a WakeServer bound to addr. When apiReader is nil,
// c is used for reads.
func NewWakeServer(c client.Client, apiReader client.Reader, addr string) *WakeServer {
	if apiReader == nil {
		apiReader = c
	}
	return &WakeServer{
		Client:         c,
		APIReader:      apiReader,
		Addr:           strings.TrimSpace(addr),
		PollInterval:   defaultWakePollInterval,
		MaxConcurrency: defaultWakeMaxConcurrency,
	}
}

// AttachCache subscribes WakeServer to the DevBox informer on c so waiting
// callers are woken immediately on status transitions instead of polling.
func (s *WakeServer) AttachCache(ctx context.Context, c cache.Cache) error {
	if s == nil || c == nil {
		return nil
	}
	inf, err := c.GetInformer(ctx, &devpilotv1alpha1.DevBox{})
	if err != nil {
		return fmt.Errorf("get DevBox informer for WakeServer: %w", err)
	}
	if _, err := inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if box, ok := obj.(*devpilotv1alpha1.DevBox); ok {
				s.SyncDevBoxHostIndex(box)
				s.NotifyKey(client.ObjectKeyFromObject(box))
			}
		},
		UpdateFunc: func(_, newObj any) {
			if box, ok := newObj.(*devpilotv1alpha1.DevBox); ok {
				s.SyncDevBoxHostIndex(box)
				s.NotifyKey(client.ObjectKeyFromObject(box))
			}
		},
		DeleteFunc: func(obj any) {
			if box := unwrapDevBox(obj); box != nil {
				key := client.ObjectKeyFromObject(box)
				s.removeDevBoxHostIndex(key)
				s.NotifyKey(key)
			}
		},
	}); err != nil {
		return fmt.Errorf("add WakeServer DevBox event handler: %w", err)
	}
	if tplInf, err := c.GetInformer(ctx, &devpilotv1alpha1.DevBoxTemplate{}); err == nil {
		syncTemplateBoxes := func(obj any) {
			tpl, ok := obj.(*devpilotv1alpha1.DevBoxTemplate)
			if !ok {
				if tomb, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
					tpl, _ = tomb.Obj.(*devpilotv1alpha1.DevBoxTemplate)
				}
			}
			if tpl == nil || tpl.Name == "" || s.Client == nil {
				return
			}
			list := &devpilotv1alpha1.DevBoxList{}
			if err := s.Client.List(ctx, list); err != nil {
				return
			}
			for i := range list.Items {
				b := &list.Items[i]
				if b.Spec.TemplateRef != nil && strings.TrimSpace(b.Spec.TemplateRef.Name) == tpl.Name {
					s.SyncDevBoxHostIndex(b)
				}
			}
		}
		_, _ = tplInf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
			AddFunc:    syncTemplateBoxes,
			UpdateFunc: func(_, newObj any) { syncTemplateBoxes(newObj) },
			DeleteFunc: syncTemplateBoxes,
		})
	}
	s.EnableWatchMode()
	return nil
}

// SyncDevBoxHostIndex updates the in-memory hostname -> DevBox port index used
// to handle HTTPRoute traffic switched to WakeServer while an instance is not ready.
func (s *WakeServer) SyncDevBoxHostIndex(box *devpilotv1alpha1.DevBox) {
	if s == nil || box == nil {
		return
	}
	key := client.ObjectKeyFromObject(box)
	effectivePorts := s.effectivePortsForHostIndex(box)
	targets, canonicalHosts := collectWakeHostTargets(box, effectivePorts, s.AccessDomain)

	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	if s.hostIndex == nil {
		s.hostIndex = make(map[string]wakeHostTarget)
	}
	if s.boxHosts == nil {
		s.boxHosts = make(map[client.ObjectKey][]string)
	}
	for _, oldHost := range s.boxHosts[key] {
		if cur, ok := s.hostIndex[oldHost]; ok && cur.Namespace == key.Namespace && cur.Name == key.Name {
			delete(s.hostIndex, oldHost)
		}
	}
	if len(targets) == 0 {
		delete(s.boxHosts, key)
		return
	}
	hosts := make([]string, 0, len(targets))
	for host, target := range targets {
		if _, isCanonical := canonicalHosts[host]; !isCanonical {
			if cur, occupied := s.hostIndex[host]; occupied && (cur.Namespace != key.Namespace || cur.Name != key.Name) {
				continue
			}
		}
		s.hostIndex[host] = target
		hosts = append(hosts, host)
	}
	s.boxHosts[key] = hosts
}

func (s *WakeServer) effectivePortsForHostIndex(box *devpilotv1alpha1.DevBox) []devpilotv1alpha1.DevBoxPort {
	if s.Client != nil && box.Spec.TemplateRef != nil && strings.TrimSpace(box.Spec.TemplateRef.Name) != "" {
		if effective, err := ResolveEffectiveDevBox(context.Background(), s.Client, box); err == nil && effective != nil {
			return effective.Spec.Access.Ports
		}
	}
	return box.Spec.Access.Ports
}

func collectWakeHostTargets(
	box *devpilotv1alpha1.DevBox, effectivePorts []devpilotv1alpha1.DevBoxPort, rawDomain string,
) (map[string]wakeHostTarget, map[string]struct{}) {
	targets := make(map[string]wakeHostTarget)
	canonicalHosts := make(map[string]struct{})
	domain := strings.Trim(strings.TrimSpace(rawDomain), ".")
	if domain != "" {
		for _, port := range effectivePorts {
			if port.Protocol == ProtocolTCP || port.Protocol == ProtocolGRPC {
				continue
			}
			host := strings.ToLower(publishedHost(box, port.Name, domain))
			canonicalHosts[host] = struct{}{}
			targets[host] = wakeHostTarget{
				Namespace: box.Namespace,
				Name:      box.Name,
				PortName:  port.Name,
				Port:      port.Port,
			}
		}
	}
	if box.Status.Endpoints != nil {
		for portName, rawURL := range box.Status.Endpoints.Ports {
			u, err := url.Parse(strings.TrimSpace(rawURL))
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
				continue
			}
			host := strings.ToLower(u.Hostname())
			if host == "" {
				continue
			}
			if _, exists := targets[host]; exists {
				continue
			}
			var portNum int32
			for _, p := range effectivePorts {
				if p.Name == portName {
					portNum = p.Port
					break
				}
			}
			targets[host] = wakeHostTarget{
				Namespace: box.Namespace,
				Name:      box.Name,
				PortName:  portName,
				Port:      portNum,
			}
		}
	}
	return targets, canonicalHosts
}

func (s *WakeServer) removeDevBoxHostIndex(key client.ObjectKey) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	for _, oldHost := range s.boxHosts[key] {
		if cur, ok := s.hostIndex[oldHost]; ok && cur.Namespace == key.Namespace && cur.Name == key.Name {
			delete(s.hostIndex, oldHost)
		}
	}
	delete(s.boxHosts, key)
}

func (s *WakeServer) lookupHost(rawHost string) (wakeHostTarget, bool) {
	host := normalizeRequestHost(rawHost)
	if host == "" {
		return wakeHostTarget{}, false
	}
	s.hostMu.RLock()
	target, ok := s.hostIndex[host]
	s.hostMu.RUnlock()
	return target, ok
}

func normalizeRequestHost(rawHost string) string {
	trimmed := strings.TrimSpace(rawHost)
	if trimmed == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(trimmed); err == nil {
		trimmed = h
	}
	trimmed = strings.TrimSuffix(trimmed, ".")
	return strings.ToLower(trimmed)
}

// EnableWatchMode activates event-driven waiter notifications (used by
// AttachCache and unit tests injecting synthetic notifications).
func (s *WakeServer) EnableWatchMode() {
	s.watchMu.Lock()
	s.watchAttached = true
	if s.waiters == nil {
		s.waiters = make(map[client.ObjectKey]*wakeWaiter)
	}
	s.watchMu.Unlock()
}

func (s *WakeServer) isWatchMode() bool {
	s.watchMu.Lock()
	attached := s.watchAttached
	s.watchMu.Unlock()
	return attached
}

// NotifyKey wakes all concurrent callers currently waiting on key.
func (s *WakeServer) NotifyKey(key client.ObjectKey) {
	s.watchMu.Lock()
	if w, ok := s.waiters[key]; ok {
		close(w.ch)
		delete(s.waiters, key)
	}
	s.watchMu.Unlock()
}

func (s *WakeServer) subscribe(key client.ObjectKey) (chan struct{}, bool) {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	if !s.watchAttached {
		return nil, false
	}
	if s.waiters == nil {
		s.waiters = make(map[client.ObjectKey]*wakeWaiter)
	}
	w, ok := s.waiters[key]
	if !ok {
		w = &wakeWaiter{ch: make(chan struct{})}
		s.waiters[key] = w
	}
	w.refs++
	return w.ch, true
}

func (s *WakeServer) unsubscribe(key client.ObjectKey, ch chan struct{}) {
	if ch == nil {
		return
	}
	s.watchMu.Lock()
	if cur, ok := s.waiters[key]; ok && cur.ch == ch {
		cur.refs--
		if cur.refs <= 0 {
			delete(s.waiters, key)
		}
	}
	s.watchMu.Unlock()
}

// NeedLeaderElection returns false so every manager replica behind the wake
// Service can answer /healthz and idempotent wake requests in HA deployments.
func (*WakeServer) NeedLeaderElection() bool {
	return false
}

// Start runs the HTTP server until ctx is cancelled and performs a graceful shutdown.
func (s *WakeServer) Start(ctx context.Context) error {
	log := logf.Log.WithName("wake-server")
	if strings.TrimSpace(s.Addr) == "" || strings.TrimSpace(s.Addr) == "0" {
		return errors.New("wake server listen address is empty or disabled")
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.Addr)
	if err != nil {
		return fmt.Errorf("listen wake server on %s: %w", s.Addr, err)
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: wakeReadHeaderTimeout,
		IdleTimeout:       wakeIdleTimeout,
		MaxHeaderBytes:    wakeMaxHeaderBytes,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("Started DevBox auto-wake HTTP server", "addr", ln.Addr().String())
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), wakeShutdownTimeout)
		defer cancel()
		if shutErr := srv.Shutdown(shutdownCtx); shutErr != nil {
			log.Error(shutErr, "Failed to shut down DevBox auto-wake HTTP server cleanly", "addr", ln.Addr().String())
		}
		log.Info("Stopped DevBox auto-wake HTTP server", "addr", ln.Addr().String())
		return <-errCh
	case serveErr := <-errCh:
		return serveErr
	}
}

// Handler returns the HTTP handler serving /healthz, /wake/{namespace}/{name},
// and host-matched HTTPRoute auto-wake traffic for non-ready DevBoxes. Every
// route that can trigger a wake passes the guardRequester gate (per-caller-IP
// rate limit, then authentication and namespace authorization); only /healthz
// is exempt.
func (s *WakeServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/wake/{namespace}/{name}", s.handleWake)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if target, ok := s.lookupHost(req.Host); ok {
			// Host-matched traffic is forwarded here by the Gateway for published
			// DevBox hostnames, so it must clear the same gate as /wake: a
			// configured AuthToken would otherwise be bypassed by any client able
			// to resolve and reach the hostname, and a credential scoped to one
			// namespace would still wake any other (issue #121). The namespace
			// authorized here is the one lookupHost resolved the host to, not
			// anything taken from the request.
			if !s.guardRequester(w, req, target.Namespace, target.Name) {
				return
			}
			s.handleHTTPWake(w, req, target)
			return
		}
		mux.ServeHTTP(w, req)
	})
}

func (s *WakeServer) reader() client.Reader {
	if s.APIReader != nil {
		return s.APIReader
	}
	return s.Client
}

func (s *WakeServer) pollInterval() time.Duration {
	if s.PollInterval > 0 {
		return s.PollInterval
	}
	return defaultWakePollInterval
}

func (s *WakeServer) stopCooldown() time.Duration {
	if s.StopCooldown < 0 {
		return 0
	}
	if s.StopCooldown > 0 {
		return s.StopCooldown
	}
	return defaultWakeStopCooldown
}

func (s *WakeServer) semaphore() chan struct{} {
	s.semOnce.Do(func() {
		capLimit := s.MaxConcurrency
		if capLimit <= 0 {
			capLimit = defaultWakeMaxConcurrency
		}
		s.sem = make(chan struct{}, capLimit)
	})
	return s.sem
}

func (s *WakeServer) limiters() (*lruRateLimiter, *lruRateLimiter) {
	s.limOnce.Do(func() {
		s.ipLimit = newLRURateLimiter(wakeRateLimitLRUCapacity, s.RateLimitPerSecond, s.RateLimitBurst)
		s.boxLimit = newLRURateLimiter(wakeRateLimitLRUCapacity, s.RateLimitPerSecond, s.RateLimitBurst)
	})
	return s.ipLimit, s.boxLimit
}

// wakeAuthDecision is the outcome of checkAuthAndAuthorize.
type wakeAuthDecision int

const (
	// wakeAuthAllowed means the request presented a credential authorized to
	// wake DevBoxes in the target namespace.
	wakeAuthAllowed wakeAuthDecision = iota
	// wakeAuthUnauthenticated means no configured wake credential matched the
	// presented one (HTTP 401).
	wakeAuthUnauthenticated
	// wakeAuthForbidden means the presented credential is valid for some
	// namespace but not for the target one (HTTP 403).
	wakeAuthForbidden
)

// wakeCredentialScope names the credential class that authorized (or failed to
// authorize) a request, for structured logging only. It never carries a token.
type wakeCredentialScope string

const (
	wakeCredentialScopeNone   wakeCredentialScope = "none"
	wakeCredentialScopeScoped wakeCredentialScope = "namespace-scoped"
	wakeCredentialScopeLegacy wakeCredentialScope = "legacy-global"
)

// bearerToken extracts the bearer credential from an Authorization header.
// A missing header, a non-Bearer scheme, or an empty value reports ok=false.
func bearerToken(req *http.Request) (token string, ok bool) {
	const prefix = "Bearer "
	authz := req.Header.Get("Authorization")
	if len(authz) < len(prefix) || !strings.EqualFold(authz[:len(prefix)], prefix) {
		return "", false
	}
	token = strings.TrimSpace(authz[len(prefix):])
	return token, token != ""
}

func tokenEqual(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// credentialsConfigured reports whether any wake credential is configured at
// all: the legacy AuthToken or a namespace-scoped token Secret.
func (s *WakeServer) credentialsConfigured() bool {
	return strings.TrimSpace(s.AuthToken) != "" || strings.TrimSpace(s.ScopedTokensSecretName) != ""
}

// legacyTokenAllowsNamespace reports whether the legacy AuthToken is authorized
// to wake namespace. An empty AuthTokenNamespaces list matches nothing
// (fail-closed); the single entry "*" matches every namespace.
func (s *WakeServer) legacyTokenAllowsNamespace(namespace string) bool {
	for _, raw := range s.AuthTokenNamespaces {
		entry := strings.TrimSpace(raw)
		if entry == wakeAuthWildcardNamespace || entry == namespace {
			return true
		}
	}
	return false
}

// checkAuthAndAuthorize authenticates the request's bearer credential and then
// authorizes that credential for the target namespace. Authentication and
// authorization both complete before the caller performs any Kubernetes read or
// write, so an unauthorized namespace is decided without touching (and without
// revealing) the target DevBox.
//
// Failure semantics: no credential / unknown credential -> wakeAuthUnauthenticated;
// credential valid elsewhere but not for the target namespace -> wakeAuthForbidden.
//
// Deliberately out of scope here (tracked separately, see issue #121's adjacent
// fail-open variant): when no credential is configured at all the request is
// allowed, preserving the historical behaviour. That branch must not be changed
// as part of namespace scoping.
func (s *WakeServer) checkAuthAndAuthorize(ctx context.Context, req *http.Request, namespace, name string) wakeAuthDecision {
	if !s.credentialsConfigured() {
		return wakeAuthAllowed
	}
	token, ok := bearerToken(req)
	if !ok {
		return wakeAuthUnauthenticated
	}

	scope := wakeCredentialScopeNone
	authorized := false
	for scopedNamespace, scopedToken := range s.scopedTokensFor(ctx) {
		if !tokenEqual(token, scopedToken) {
			continue
		}
		scope = wakeCredentialScopeScoped
		if scopedNamespace == namespace {
			authorized = true
			break
		}
	}
	if !authorized {
		if legacy := strings.TrimSpace(s.AuthToken); legacy != "" && tokenEqual(token, legacy) {
			scope = wakeCredentialScopeLegacy
			authorized = s.legacyTokenAllowsNamespace(namespace)
		}
	}
	if authorized {
		return wakeAuthAllowed
	}
	if scope == wakeCredentialScopeNone {
		return wakeAuthUnauthenticated
	}
	logf.Log.WithName("wake-server").Info(
		"Denied auto-wake for DevBox: wake credential is not authorized for the target namespace",
		"namespace", namespace, "devbox", name, "credentialScope", string(scope),
	)
	return wakeAuthForbidden
}

// scopedTokensFor returns the namespace -> token map read from the configured
// scoped tokens Secret, reusing the last successful read for
// ScopedTokensRefreshInterval (default 30s) so a Secret rotation applies without
// restarting the operator. It returns nil when no Secret is configured or when
// the read fails: an unreadable Secret authorizes nothing (fail-closed).
func (s *WakeServer) scopedTokensFor(ctx context.Context) map[string]string {
	if strings.TrimSpace(s.ScopedTokensSecretName) == "" {
		return nil
	}
	s.scopedMu.Lock()
	defer s.scopedMu.Unlock()

	ttl := s.ScopedTokensRefreshInterval
	if ttl == 0 {
		ttl = defaultScopedTokensRefreshInterval
	}
	now := time.Now()
	if s.scopedLoaded && ttl > 0 && now.Sub(s.scopedReadAt) < ttl {
		return s.scopedTokens
	}
	if !s.scopedLoaded && ttl > 0 && now.Before(s.scopedErrUntil) {
		return nil
	}

	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wakeScopedTokensReadTimeout)
	defer cancel()
	tokens, err := s.readScopedTokens(readCtx)
	if err != nil {
		logf.Log.WithName("wake-server").Error(err, "Failed to read wake namespace-scoped token Secret",
			"secret", strings.TrimSpace(s.ScopedTokensSecretName),
			"secretNamespace", strings.TrimSpace(s.ScopedTokensSecretNamespace),
		)
		s.scopedTokens = nil
		if apierrors.IsNotFound(err) {
			s.scopedLoaded = true
			s.scopedReadAt = time.Now()
			s.scopedErrUntil = time.Time{}
		} else {
			// Fail closed on transient API errors without caching the outage for
			// the full 30s refresh interval; retry after a brief backoff.
			s.scopedLoaded = false
			s.scopedErrUntil = time.Now().Add(2 * time.Second)
		}
		return nil
	}
	s.scopedTokens = tokens
	s.scopedLoaded = true
	s.scopedReadAt = time.Now()
	s.scopedErrUntil = time.Time{}
	return tokens
}

// readScopedTokens reads the scoped tokens Secret, mapping each key (a
// namespace name) to its token value. Empty keys and empty values are ignored
// so a partially filled Secret can never authorize an empty credential.
func (s *WakeServer) readScopedTokens(ctx context.Context) (map[string]string, error) {
	reader := s.reader()
	if reader == nil {
		return nil, errors.New("wake server Kubernetes client is not configured")
	}
	name := strings.TrimSpace(s.ScopedTokensSecretName)
	namespace := strings.TrimSpace(s.ScopedTokensSecretNamespace)
	if namespace == "" {
		return nil, fmt.Errorf("wake namespace-scoped token Secret %q has no namespace configured", name)
	}
	secret := &corev1.Secret{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, secret); err != nil {
		return nil, err
	}
	tokens := make(map[string]string, len(secret.Data))
	for key, raw := range secret.Data {
		scopedNamespace := strings.TrimSpace(key)
		scopedToken := strings.TrimSpace(string(raw))
		if scopedNamespace == "" || scopedToken == "" {
			continue
		}
		tokens[scopedNamespace] = scopedToken
	}
	return tokens, nil
}

func callerIP(req *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(req.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(req.RemoteAddr)
}

// guardRequester applies the gate shared by every wake-triggering route
// (/wake/{namespace}/{name} and host-matched auto-wake traffic). It runs in
// this order:
//
//  1. the per-caller-IP rate limit, so unauthenticated request floods and
//     brute-force probes are bounded before any credential comparison;
//  2. authentication of the presented bearer credential (401 when nothing
//     configured matches it);
//  3. authorization of that credential for the *resolved* target namespace
//     (403 when the credential is valid but not for that namespace).
//
// namespace and name describe where the request actually landed: for /wake
// they come from the already validated URL path, for host-matched traffic from
// lookupHost — never an unvalidated caller-supplied string. Both denials are
// decided before any Kubernetes read or write, so refusing cannot reveal
// whether the target DevBox exists.
//
// It writes the denial response itself and reports whether the request may
// proceed. Routes that must stay reachable without credentials (e.g. /healthz)
// never call it, and callers must not charge the per-caller-IP bucket again.
func (s *WakeServer) guardRequester(w http.ResponseWriter, req *http.Request, namespace, name string) bool {
	ipLim, _ := s.limiters()
	if !ipLim.Allow(callerIP(req), timeNow()) {
		writeWakeJSON(w, http.StatusTooManyRequests, WakeResponse{
			Message: wakeRateLimitMsg,
		})
		return false
	}

	switch s.checkAuthAndAuthorize(req.Context(), req, namespace, name) {
	case wakeAuthUnauthenticated:
		w.Header().Set("WWW-Authenticate", `Bearer realm="devbox-wake"`)
		writeWakeJSON(w, http.StatusUnauthorized, WakeResponse{
			Message: "unauthorized",
		})
		return false
	case wakeAuthForbidden:
		// No WWW-Authenticate here: the credential was accepted as a wake
		// credential, it is simply not authorized for this namespace, so
		// advertising the scheme would invite a pointless retry with the same
		// (or another equally unauthorized) token.
		writeWakeJSON(w, http.StatusForbidden, WakeResponse{
			Namespace: namespace,
			Name:      name,
			Message:   wakeForbiddenMsg,
		})
		return false
	case wakeAuthAllowed:
	}
	return true
}

func (s *WakeServer) handleHealthz(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if req.Method == http.MethodGet {
		_, _ = w.Write([]byte("ok\n"))
	}
}

func (s *WakeServer) handleWake(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeWakeJSON(w, http.StatusMethodNotAllowed, WakeResponse{
			Message: "method not allowed; use POST",
		})
		return
	}

	// Validate the target coordinates first so a malformed path never reaches
	// the credential or authorization decision (nor any Kubernetes read).
	namespace := req.PathValue("namespace")
	name := req.PathValue("name")
	if len(validation.IsDNS1123Label(namespace)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		writeWakeJSON(w, http.StatusBadRequest, WakeResponse{
			Message: "invalid namespace or devbox name",
		})
		return
	}

	// Authenticate the credential *and* authorize it for the target namespace
	// before any side effect; an unauthorized namespace must not touch the
	// DevBox, so it cannot reveal whether that DevBox exists.
	if !s.guardRequester(w, req, namespace, name) {
		return
	}

	waitForReady, timeout, parseErr := parseWakeQuery(req)
	if parseErr != nil {
		writeWakeJSON(w, http.StatusBadRequest, WakeResponse{
			Namespace: namespace,
			Name:      name,
			Message:   parseErr.Error(),
		})
		return
	}

	// Per-DevBox bucket, applied after the caller IP bucket in guardRequester.
	_, boxLim := s.limiters()
	now := timeNow()
	if !boxLim.Allow(namespace+"/"+name, now) {
		writeWakeJSON(w, http.StatusTooManyRequests, WakeResponse{
			Namespace: namespace,
			Name:      name,
			Message:   wakeRateLimitMsg,
		})
		return
	}

	sem := s.semaphore()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	default:
		writeWakeJSON(w, http.StatusTooManyRequests, WakeResponse{
			Namespace: namespace,
			Name:      name,
			Message:   "wake proxy concurrency limit reached; retry shortly",
		})
		return
	}

	meta := wakeRequestMeta{
		Source:    wakeSourceAPI,
		Method:    req.Method,
		Path:      req.URL.Path,
		RemoteIP:  callerIP(req),
		UserAgent: strings.TrimSpace(req.UserAgent()),
	}
	s.executeWake(req.Context(), w, namespace, name, waitForReady, timeout, meta)
}

func (s *WakeServer) executeWake(
	ctx context.Context,
	w http.ResponseWriter,
	namespace, name string,
	waitForReady bool,
	timeout time.Duration,
	meta wakeRequestMeta,
) {
	if s.reader() == nil || s.Client == nil {
		writeWakeJSON(w, http.StatusServiceUnavailable, WakeResponse{
			Namespace: namespace,
			Name:      name,
			Message:   "wake server Kubernetes client is not configured",
		})
		return
	}

	key := client.ObjectKey{Namespace: namespace, Name: name}
	res, err := s.wakeGroup.Do(ctx, key.String(), func() (wakeTriggerResult, error) {
		opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		return s.triggerWakeOnce(opCtx, key, meta), nil
	})
	if err != nil {
		writeWakeJSON(w, http.StatusServiceUnavailable, WakeResponse{
			Namespace: namespace,
			Name:      name,
			Message:   "wake request cancelled",
		})
		return
	}
	if res.done {
		if res.box != nil {
			writeWakeJSON(w, res.statusCode, wakeResponseFromBox(res.box, res.message))
		} else {
			writeWakeJSON(w, res.statusCode, WakeResponse{
				Namespace: namespace,
				Name:      name,
				Message:   res.message,
			})
		}
		return
	}

	if !waitForReady {
		writeWakeJSON(w, http.StatusAccepted, wakeResponseFromBox(res.box, "devbox is starting"))
		return
	}

	s.waitForDevBoxReady(ctx, w, key, res.box, res.targetGen, timeout)
}

func (s *WakeServer) triggerWakeOnce(ctx context.Context, key client.ObjectKey, meta wakeRequestMeta) wakeTriggerResult {
	log := logf.Log.WithName("wake-server")
	box := &devpilotv1alpha1.DevBox{}
	if err := s.reader().Get(ctx, key, box); err != nil {
		if apierrors.IsNotFound(err) {
			return wakeTriggerResult{statusCode: http.StatusNotFound, message: "devbox not found", done: true}
		}
		log.Error(err, "Failed to read DevBox for wake request", "namespace", key.Namespace, "devbox", key.Name)
		return wakeTriggerResult{statusCode: http.StatusServiceUnavailable, message: "failed to read devbox", done: true}
	}

	autoWakeEnabled, tplErr := isAutoWakeAllowed(ctx, s.Client, box)
	if tplErr != nil {
		log.Error(tplErr, "Failed to resolve DevBoxTemplate for wake request", "namespace", key.Namespace, "devbox", key.Name)
		return wakeTriggerResult{statusCode: http.StatusServiceUnavailable, message: "failed to resolve devbox template", done: true}
	}
	if !autoWakeEnabled {
		return wakeTriggerResult{statusCode: http.StatusForbidden, message: "auto-wake is disabled for this devbox", done: true}
	}

	if !box.DeletionTimestamp.IsZero() {
		return wakeTriggerResult{box: box, statusCode: http.StatusServiceUnavailable, message: "devbox is being deleted", done: true}
	}

	now := timeNow()
	if isDevBoxReady(box) {
		if shouldRefreshWakeLastActive(box, now) {
			if err := patchLastActiveAnnotation(ctx, s.Client, box, now); err != nil {
				log.V(1).Info("Failed to refresh last-active annotation on running DevBox",
					"namespace", key.Namespace, "devbox", key.Name, "err", err.Error())
			}
		}
		return wakeTriggerResult{box: box, statusCode: http.StatusOK, message: "devbox is running and ready", done: true}
	}

	if box.Status.Phase == devpilotv1alpha1.PhaseFailed && box.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped {
		if box.Status.ObservedGeneration > 0 && box.Generation > box.Status.ObservedGeneration {
			// A recent wake or spec change has not been observed by the controller yet;
			// wait for the controller to reconcile the newer generation.
			return wakeTriggerResult{box: box, targetGen: box.Generation}
		}
		msg := box.Status.Message
		if msg == "" {
			msg = "devbox is in Failed phase"
		}
		return wakeTriggerResult{box: box, statusCode: http.StatusServiceUnavailable, message: msg, done: true}
	}

	isStopped := box.Status.Phase == devpilotv1alpha1.PhaseStopped || box.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped
	if isStopped {
		if gateRes, blocked := s.checkStoppedWakeGate(box, key, meta, now); blocked {
			return gateRes
		}
	}

	if shouldRefreshWakeLastActive(box, now) {
		if err := patchLastActiveAnnotation(ctx, s.Client, box, now); err != nil {
			log.Error(err, "Failed to refresh last-active annotation before wake", "namespace", key.Namespace, "devbox", key.Name)
			return wakeTriggerResult{box: box, statusCode: http.StatusServiceUnavailable, message: "failed to refresh activity timestamp", done: true}
		}
	}

	var targetGen int64
	wasFailed := box.Status.Phase == devpilotv1alpha1.PhaseFailed
	if isStopped {
		prevGen := box.Generation
		if err := applyDesiredStateRunning(ctx, s.Client, box); err != nil {
			log.Error(err, "Failed to set desiredState=Running for auto-wake", "namespace", key.Namespace, "devbox", key.Name)
			return wakeTriggerResult{box: box, statusCode: http.StatusServiceUnavailable, message: "failed to wake devbox", done: true}
		}
		if wasFailed {
			targetGen = box.Generation
			if targetGen <= prevGen && prevGen > 0 {
				targetGen = prevGen + 1
			}
		}
		RecordLifecycleEvent(lifecycleEventAutoWake)
		log.Info("Triggered auto-wake for DevBox",
			"namespace", key.Namespace, "devbox", key.Name,
			"source", meta.Source, "stopReason", string(box.Status.StopReason),
			"method", meta.Method, "path", meta.Path,
			"remoteIP", meta.RemoteIP, "userAgent", meta.UserAgent)
	}
	return wakeTriggerResult{box: box, targetGen: targetGen}
}

func (s *WakeServer) checkStoppedWakeGate(
	box *devpilotv1alpha1.DevBox, key client.ObjectKey, meta wakeRequestMeta, now time.Time,
) (wakeTriggerResult, bool) {
	log := logf.Log.WithName("wake-server")
	if box.Status.StopReason == devpilotv1alpha1.StopReasonUserStopped {
		log.Info("Skipped auto-wake for manually stopped DevBox",
			"namespace", key.Namespace, "devbox", key.Name,
			"source", meta.Source, "method", meta.Method, "path", meta.Path, "remoteIP", meta.RemoteIP)
		return wakeTriggerResult{
			box:        box,
			statusCode: http.StatusConflict,
			message:    "devbox was manually stopped; start it explicitly to resume",
			done:       true,
		}, true
	}
	cooldown := s.stopCooldown()
	if cooldown <= 0 {
		return wakeTriggerResult{}, false
	}
	if box.Status.Phase == devpilotv1alpha1.PhaseStopping ||
		box.Status.Phase == devpilotv1alpha1.PhaseRunning ||
		box.Status.Phase == devpilotv1alpha1.PhaseStarting {
		remaining := max(1, int((cooldown+time.Second-1)/time.Second))
		log.Info("Deferred auto-wake while DevBox is stopping",
			"namespace", key.Namespace, "devbox", key.Name,
			"source", meta.Source, "remainingSeconds", remaining,
			"method", meta.Method, "path", meta.Path, "remoteIP", meta.RemoteIP)
		return wakeTriggerResult{
			box:        box,
			statusCode: http.StatusServiceUnavailable,
			message:    fmt.Sprintf("devbox is stopping; retry auto-wake in %ds", remaining),
			done:       true,
		}, true
	}
	if box.Status.StoppedAt != nil {
		if elapsed := now.Sub(box.Status.StoppedAt.Time); elapsed >= 0 && elapsed < cooldown {
			remaining := max(1, int((cooldown-elapsed+time.Second-1)/time.Second))
			log.Info("Deferred auto-wake during stop cooldown",
				"namespace", key.Namespace, "devbox", key.Name,
				"source", meta.Source, "remainingSeconds", remaining,
				"method", meta.Method, "path", meta.Path, "remoteIP", meta.RemoteIP)
			return wakeTriggerResult{
				box:        box,
				statusCode: http.StatusServiceUnavailable,
				message:    fmt.Sprintf("devbox recently stopped; retry auto-wake in %ds", remaining),
				done:       true,
			}, true
		}
	}
	return wakeTriggerResult{}, false
}

func shouldRefreshWakeLastActive(box *devpilotv1alpha1.DevBox, now time.Time) bool {
	last, ok := parseBoundedAnnotationTime(box.Annotations[AnnotationLastActive], now)
	if !ok {
		return true
	}
	return now.Sub(last) >= wakeLastActiveDebounce
}

func isAutoWakeAllowed(ctx context.Context, rdr client.Reader, box *devpilotv1alpha1.DevBox) (bool, error) {
	if box.Spec.Access.AutoWake {
		return true, nil
	}
	if box.Spec.TemplateRef == nil || strings.TrimSpace(box.Spec.TemplateRef.Name) == "" {
		return false, nil
	}
	eff, err := ResolveEffectiveDevBox(ctx, rdr, box)
	if err != nil {
		return false, err
	}
	return eff.Spec.Access.AutoWake, nil
}

func (s *WakeServer) waitForDevBoxReady(
	ctx context.Context,
	w http.ResponseWriter,
	key client.ObjectKey,
	latest *devpilotv1alpha1.DevBox,
	targetGen int64,
	timeout time.Duration,
) {
	statusCode, fresh, msg := s.waitForDevBoxReadyResult(ctx, key, latest, targetGen, timeout)
	if fresh != nil {
		writeWakeJSON(w, statusCode, wakeResponseFromBox(fresh, msg))
		return
	}
	writeWakeJSON(w, statusCode, WakeResponse{
		Namespace: key.Namespace,
		Name:      key.Name,
		Message:   msg,
	})
}

func (s *WakeServer) waitForDevBoxReadyResult(
	ctx context.Context,
	key client.ObjectKey,
	latest *devpilotv1alpha1.DevBox,
	targetGen int64,
	timeout time.Duration,
) (int, *devpilotv1alpha1.DevBox, string) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if s.isWatchMode() {
		return s.waitWithWatchResult(waitCtx, key, latest, targetGen)
	}

	ticker := time.NewTicker(s.pollInterval())
	defer ticker.Stop()

	for {
		select {
		case <-waitCtx.Done():
			return http.StatusServiceUnavailable, latest, "timed out waiting for devbox to become ready"
		case <-ticker.C:
			fresh, statusCode, msg, done := s.checkWaitStateResult(waitCtx, key, targetGen)
			if done {
				return statusCode, fresh, msg
			}
			if fresh != nil {
				latest = fresh
			}
		}
	}
}

func (s *WakeServer) waitWithWatchResult(
	waitCtx context.Context,
	key client.ObjectKey,
	latest *devpilotv1alpha1.DevBox,
	targetGen int64,
) (int, *devpilotv1alpha1.DevBox, string) {
	for {
		// Subscribe before reading so an event racing with Get is never missed.
		ch, _ := s.subscribe(key)
		fresh, statusCode, msg, done := s.checkWaitStateResult(waitCtx, key, targetGen)
		if done {
			s.unsubscribe(key, ch)
			return statusCode, fresh, msg
		}
		if fresh != nil {
			latest = fresh
		}
		select {
		case <-waitCtx.Done():
			s.unsubscribe(key, ch)
			return http.StatusServiceUnavailable, latest, "timed out waiting for devbox to become ready"
		case <-ch:
			s.unsubscribe(key, ch)
		}
	}
}

func (s *WakeServer) checkWaitStateResult(
	ctx context.Context,
	key client.ObjectKey,
	targetGen int64,
) (*devpilotv1alpha1.DevBox, int, string, bool) {
	fresh := &devpilotv1alpha1.DevBox{}
	if err := s.Client.Get(ctx, key, fresh); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, http.StatusNotFound, "devbox not found", true
		}
		return nil, 0, "", false
	}
	if isDevBoxReady(fresh) {
		return fresh, http.StatusOK, "devbox is running and ready", true
	}
	if !fresh.DeletionTimestamp.IsZero() {
		return fresh, http.StatusServiceUnavailable, "devbox is being deleted", true
	}
	if fresh.Status.Phase == devpilotv1alpha1.PhaseFailed {
		if targetGen > 0 && fresh.Status.ObservedGeneration < targetGen {
			return fresh, 0, "", false
		}
		msg := fresh.Status.Message
		if msg == "" {
			msg = "devbox entered Failed phase while waking"
		}
		return fresh, http.StatusServiceUnavailable, msg, true
	}
	return fresh, 0, "", false
}

func (s *WakeServer) handleHTTPWake(w http.ResponseWriter, req *http.Request, target wakeHostTarget) {
	if s.reader() == nil || s.Client == nil {
		writeWakeJSON(w, http.StatusServiceUnavailable, WakeResponse{
			Namespace: target.Namespace,
			Name:      target.Name,
			Message:   "wake server Kubernetes client is not configured",
		})
		return
	}

	// The per-caller-IP bucket already ran in guardRequester (before auth);
	// only the per-DevBox bucket is charged here so host-matched traffic is not
	// rate-limited twice for a single request.
	_, boxLim := s.limiters()
	now := timeNow()
	if !boxLim.Allow(target.Namespace+"/"+target.Name, now) {
		writeWakeJSON(w, http.StatusTooManyRequests, WakeResponse{
			Namespace: target.Namespace,
			Name:      target.Name,
			Message:   wakeRateLimitMsg,
		})
		return
	}

	key := client.ObjectKey{Namespace: target.Namespace, Name: target.Name}
	if isBackgroundBrowserRequest(req) {
		// Allow through only if auto-wake is enabled AND the DevBox is already
		// Ready (route switch race); otherwise reject without waking so idle
		// tabs never wake a stopped instance and callers cannot bypass
		// autoWake: false via Sec-Fetch-Mode headers.
		cur := &devpilotv1alpha1.DevBox{}
		if getErr := s.Client.Get(req.Context(), key, cur); getErr == nil {
			allowed, authErr := isAutoWakeAllowed(req.Context(), s.Client, cur)
			if authErr != nil {
				writeWakeJSON(w, http.StatusServiceUnavailable, WakeResponse{
					Namespace: target.Namespace,
					Name:      target.Name,
					Message:   "failed to verify auto-wake policy; retry shortly",
				})
				return
			}
			if !allowed {
				writeWakeJSON(w, http.StatusForbidden, WakeResponse{
					Namespace: target.Namespace,
					Name:      target.Name,
					Message:   "auto-wake is disabled for this devbox",
				})
				return
			}
			if isDevBoxReady(cur) {
				s.proxyToBackend(w, req, target, cur)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		writeWakeJSON(w, http.StatusServiceUnavailable, WakeResponse{
			Namespace: target.Namespace,
			Name:      target.Name,
			Message:   "background browser request will not auto-wake stopped devbox",
		})
		return
	}

	browser := isBrowserHTMLRequest(req)
	source := wakeSourceHTTPAPI
	if browser {
		source = wakeSourceHTTPBrowser
	}
	meta := wakeRequestMeta{
		Source:    source,
		Method:    req.Method,
		Path:      req.URL.Path,
		RemoteIP:  callerIP(req),
		UserAgent: strings.TrimSpace(req.UserAgent()),
	}
	res, err := s.wakeGroup.Do(req.Context(), key.String(), func() (wakeTriggerResult, error) {
		opCtx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), 15*time.Second)
		defer cancel()
		return s.triggerWakeOnce(opCtx, key, meta), nil
	})
	if err != nil {
		writeWakeJSON(w, http.StatusServiceUnavailable, WakeResponse{
			Namespace: target.Namespace,
			Name:      target.Name,
			Message:   "wake request cancelled",
		})
		return
	}
	if res.done {
		if res.statusCode == http.StatusOK && res.box != nil {
			s.proxyToBackend(w, req, target, res.box)
			return
		}
		if browser {
			writeWakeHTML(w, res.statusCode, target.Name, "", res.message, false)
			return
		}
		if res.box != nil {
			writeWakeJSON(w, res.statusCode, wakeResponseFromBox(res.box, res.message))
			return
		}
		writeWakeJSON(w, res.statusCode, WakeResponse{
			Namespace: target.Namespace,
			Name:      target.Name,
			Message:   res.message,
		})
		return
	}

	if browser {
		phase := string(devpilotv1alpha1.PhaseStarting)
		if res.box != nil && res.box.Status.Phase != "" {
			phase = string(res.box.Status.Phase)
		}
		writeWakeHTML(w, http.StatusServiceUnavailable, target.Name, phase, "Waking up DevBox instance, this page will refresh automatically...", true)
		return
	}

	sem := s.semaphore()
	select {
	case sem <- struct{}{}:
	default:
		writeWakeJSON(w, http.StatusTooManyRequests, WakeResponse{
			Namespace: target.Namespace,
			Name:      target.Name,
			Message:   "wake proxy concurrency limit reached; retry shortly",
		})
		return
	}

	statusCode, fresh, msg := s.waitForDevBoxReadyResult(req.Context(), key, res.box, res.targetGen, defaultWakeTimeout)
	// Release the wake concurrency slot as soon as waiting finishes so
	// long-lived proxied HTTP streams / WebSockets cannot exhaust the global
	// wake semaphore.
	<-sem
	if statusCode == http.StatusOK && fresh != nil {
		s.proxyToBackend(w, req, target, fresh)
		return
	}
	if fresh != nil {
		writeWakeJSON(w, statusCode, wakeResponseFromBox(fresh, msg))
		return
	}
	writeWakeJSON(w, statusCode, WakeResponse{
		Namespace: target.Namespace,
		Name:      target.Name,
		Message:   msg,
	})
}

func (s *WakeServer) proxyToBackend(w http.ResponseWriter, req *http.Request, target wakeHostTarget, box *devpilotv1alpha1.DevBox) {
	port := target.Port
	if port <= 0 && box != nil {
		if eff, err := ResolveEffectiveDevBox(req.Context(), s.Client, box); err == nil {
			for _, p := range eff.Spec.Access.Ports {
				if p.Name == target.PortName {
					port = p.Port
					break
				}
			}
		}
	}
	if port <= 0 {
		writeWakeJSON(w, http.StatusBadGateway, WakeResponse{
			Namespace: target.Namespace,
			Name:      target.Name,
			Message:   "unable to resolve devbox target port",
		})
		return
	}

	addr := fmt.Sprintf("%s.%s.svc:%d", target.Name, target.Namespace, port)
	if s.BackendDialTarget != nil {
		addr = s.BackendDialTarget(target.Namespace, target.Name, port)
	}

	origHost := req.Host
	stripWakeAuth := s.credentialsConfigured()
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = addr
			pr.Out.Host = origHost
			if stripWakeAuth {
				// Strip the gateway-injected wake Bearer token before
				// forwarding into an untrusted tenant DevBox container.
				pr.Out.Header.Del("Authorization")
			}
		},
		Transport: s.getProxyTransport(),
		ErrorHandler: func(rw http.ResponseWriter, r *http.Request, proxyErr error) {
			logf.Log.WithName("wake-server").Error(proxyErr, "Failed to proxy request to woken DevBox",
				"namespace", target.Namespace, "devbox", target.Name, "target", addr)
			writeWakeJSON(rw, http.StatusBadGateway, WakeResponse{
				Namespace: target.Namespace,
				Name:      target.Name,
				Message:   "failed to reach woken devbox backend; retry shortly",
			})
		},
	}
	proxy.ServeHTTP(w, req)
}

func (s *WakeServer) getProxyTransport() *http.Transport {
	s.proxyTransportOnce.Do(func() {
		dialer := &net.Dialer{
			Timeout:   wakeProxyDialAttempt,
			KeepAlive: 30 * time.Second,
		}
		s.proxyTransport = &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				deadline := time.Now().Add(wakeProxyDialRetryTimeout)
				backoff := 200 * time.Millisecond
				var lastErr error
				for {
					conn, err := dialer.DialContext(ctx, network, addr)
					if err == nil {
						return conn, nil
					}
					lastErr = err
					if ctx.Err() != nil || !time.Now().Before(deadline) {
						return nil, lastErr
					}
					timer := time.NewTimer(min(backoff, time.Until(deadline)))
					select {
					case <-ctx.Done():
						timer.Stop()
						return nil, ctx.Err()
					case <-timer.C:
					}
					backoff = min(backoff*2, time.Second)
				}
			},
			ForceAttemptHTTP2:     false,
			MaxIdleConns:          128,
			IdleConnTimeout:       60 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
		}
	})
	return s.proxyTransport
}

func isBrowserHTMLRequest(req *http.Request) bool {
	if req.Method != http.MethodGet || isWebSocketUpgrade(req) {
		return false
	}
	accept := strings.ToLower(req.Header.Get("Accept"))
	return strings.Contains(accept, "text/html")
}

func isWebSocketUpgrade(req *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(req.Header.Get("Upgrade")), "websocket") ||
		strings.TrimSpace(req.Header.Get("Sec-WebSocket-Key")) != "" ||
		strings.TrimSpace(req.Header.Get("Sec-WebSocket-Version")) != ""
}

// isBackgroundBrowserRequest reports whether req is a non-navigation browser
// subresource/XHR/fetch/WebSocket request (for example, an open JupyterLab tab
// polling /api/sessions or reconnecting its kernel WebSocket).
func isBackgroundBrowserRequest(req *http.Request) bool {
	if mode := strings.ToLower(strings.TrimSpace(req.Header.Get("Sec-Fetch-Mode"))); mode != "" && mode != "navigate" {
		return true
	}
	if dest := strings.ToLower(strings.TrimSpace(req.Header.Get("Sec-Fetch-Dest"))); dest != "" && dest != "document" && dest != "iframe" {
		return true
	}
	if isWebSocketUpgrade(req) && strings.TrimSpace(req.Header.Get("Origin")) != "" {
		return true
	}
	return false
}

func writeWakeHTML(w http.ResponseWriter, statusCode int, name, phase, message string, autoRefresh bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	var metaRefresh string
	if autoRefresh {
		w.Header().Set("Retry-After", "3")
		metaRefresh = `<meta http-equiv="refresh" content="3">`
	}
	w.WriteHeader(statusCode)
	phaseLine := ""
	if phase != "" {
		phaseLine = fmt.Sprintf("<p>Current status: <strong>%s</strong></p>", html.EscapeString(phase))
	}
	body := fmt.Sprintf(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
%s
<title>Waking %s</title>
<style>body{font-family:system-ui,-apple-system,sans-serif;max-width:480px;margin:15vh auto;padding:0 16px;color:#1f2937}h1{font-size:1.25rem}p{color:#4b5563;line-height:1.5}</style>
</head>
<body>
<h1>DevBox %s</h1>
<p>%s</p>
%s
</body>
</html>
`, metaRefresh, html.EscapeString(name), html.EscapeString(name), html.EscapeString(message), phaseLine)
	_, _ = w.Write([]byte(body))
}

func parseWakeQuery(req *http.Request) (waitForReady bool, timeout time.Duration, err error) {
	q := req.URL.Query()
	if rawWait := strings.TrimSpace(q.Get("wait")); rawWait != "" {
		parsedWait, parseErr := strconv.ParseBool(rawWait)
		if parseErr != nil {
			return false, 0, fmt.Errorf("invalid wait query parameter %q", rawWait)
		}
		waitForReady = parsedWait
	}
	timeout = defaultWakeTimeout
	if rawTimeout := strings.TrimSpace(q.Get("timeout")); rawTimeout != "" {
		parsedTimeout, parseErr := time.ParseDuration(rawTimeout)
		if parseErr != nil || parsedTimeout <= 0 {
			return false, 0, fmt.Errorf("invalid timeout query parameter %q", rawTimeout)
		}
		timeout = min(parsedTimeout, maxWakeTimeout)
	}
	return waitForReady, timeout, nil
}

func isDevBoxReady(box *devpilotv1alpha1.DevBox) bool {
	if box == nil || box.Status.Phase != devpilotv1alpha1.PhaseRunning {
		return false
	}
	if box.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped {
		return false
	}
	if box.Generation > 0 && box.Status.ObservedGeneration > 0 && box.Status.ObservedGeneration < box.Generation {
		return false
	}
	cond := conditionOf(box, ConditionReady)
	return cond != nil && cond.Status == metav1.ConditionTrue
}

func wakeResponseFromBox(box *devpilotv1alpha1.DevBox, message string) WakeResponse {
	resp := WakeResponse{
		Namespace: box.Namespace,
		Name:      box.Name,
		Phase:     box.Status.Phase,
		Ready:     isDevBoxReady(box),
		Message:   message,
	}
	if box.Status.Endpoints != nil {
		resp.Endpoints = box.Status.Endpoints.DeepCopy()
	}
	return resp
}

func writeWakeJSON(w http.ResponseWriter, statusCode int, payload WakeResponse) {
	raw, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, _ = w.Write(append(raw, '\n'))
}
