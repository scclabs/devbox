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
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	wakeReadTimeout           = 15 * time.Second
	wakeWriteTimeout          = maxWakeTimeout + 15*time.Second
	wakeIdleTimeout           = 60 * time.Second
	wakeMaxHeaderBytes        = 16 << 10
	wakeShutdownTimeout       = 5 * time.Second

	wakeLastActiveDebounce   = 2 * time.Minute
	wakeRateLimitLRUCapacity = 4096
	defaultWakeRatePerSecond = 60.0
	defaultWakeRateBurst     = 128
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
	Client         client.Client
	APIReader      client.Reader
	Addr           string
	AuthToken      string
	PollInterval   time.Duration
	MaxConcurrency int
	// RateLimitPerSecond and RateLimitBurst configure per-IP and per-DevBox
	// token-bucket rate limiting (defaults: 60/s, burst 128).
	RateLimitPerSecond float64
	RateLimitBurst     int

	semOnce   sync.Once
	sem       chan struct{}
	limOnce   sync.Once
	ipLimit   *lruRateLimiter
	boxLimit  *lruRateLimiter
	wakeGroup inFlightGroup[wakeTriggerResult]

	watchMu       sync.Mutex
	watchAttached bool
	waiters       map[client.ObjectKey]*wakeWaiter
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
				s.NotifyKey(client.ObjectKeyFromObject(box))
			}
		},
		UpdateFunc: func(_, newObj any) {
			if box, ok := newObj.(*devpilotv1alpha1.DevBox); ok {
				s.NotifyKey(client.ObjectKeyFromObject(box))
			}
		},
		DeleteFunc: func(obj any) {
			if box := unwrapDevBox(obj); box != nil {
				s.NotifyKey(client.ObjectKeyFromObject(box))
			}
		},
	}); err != nil {
		return fmt.Errorf("add WakeServer DevBox event handler: %w", err)
	}
	s.EnableWatchMode()
	return nil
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
		ReadTimeout:       wakeReadTimeout,
		WriteTimeout:      wakeWriteTimeout,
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

// Handler returns the HTTP handler serving /healthz and /wake/{namespace}/{name}.
func (s *WakeServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/wake/{namespace}/{name}", s.handleWake)
	return mux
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

func (s *WakeServer) checkAuth(req *http.Request) bool {
	want := strings.TrimSpace(s.AuthToken)
	if want == "" {
		return true
	}
	authz := req.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(authz) < len(prefix) || !strings.EqualFold(authz[:len(prefix)], prefix) {
		return false
	}
	got := strings.TrimSpace(authz[len(prefix):])
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func callerIP(req *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(req.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(req.RemoteAddr)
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

	// Rate-limit by caller IP before auth so unauthenticated request floods
	// or brute-force probes are bounded.
	ipLim, boxLim := s.limiters()
	now := timeNow()
	if !ipLim.Allow(callerIP(req), now) {
		writeWakeJSON(w, http.StatusTooManyRequests, WakeResponse{
			Message: "wake proxy rate limit reached; retry shortly",
		})
		return
	}

	if !s.checkAuth(req) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="devbox-wake"`)
		writeWakeJSON(w, http.StatusUnauthorized, WakeResponse{
			Message: "unauthorized",
		})
		return
	}

	namespace := req.PathValue("namespace")
	name := req.PathValue("name")
	if len(validation.IsDNS1123Label(namespace)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		writeWakeJSON(w, http.StatusBadRequest, WakeResponse{
			Message: "invalid namespace or devbox name",
		})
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

	if !boxLim.Allow(namespace+"/"+name, now) {
		writeWakeJSON(w, http.StatusTooManyRequests, WakeResponse{
			Namespace: namespace,
			Name:      name,
			Message:   "wake proxy rate limit reached; retry shortly",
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

	s.executeWake(req.Context(), w, namespace, name, waitForReady, timeout)
}

func (s *WakeServer) executeWake(
	ctx context.Context,
	w http.ResponseWriter,
	namespace, name string,
	waitForReady bool,
	timeout time.Duration,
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
		return s.triggerWakeOnce(opCtx, key), nil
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

func (s *WakeServer) triggerWakeOnce(ctx context.Context, key client.ObjectKey) wakeTriggerResult {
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

	if shouldRefreshWakeLastActive(box, now) {
		if err := patchLastActiveAnnotation(ctx, s.Client, box, now); err != nil {
			log.Error(err, "Failed to refresh last-active annotation before wake", "namespace", key.Namespace, "devbox", key.Name)
			return wakeTriggerResult{box: box, statusCode: http.StatusServiceUnavailable, message: "failed to refresh activity timestamp", done: true}
		}
	}

	var targetGen int64
	wasFailed := box.Status.Phase == devpilotv1alpha1.PhaseFailed
	if box.Status.Phase == devpilotv1alpha1.PhaseStopped || box.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped {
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
		log.Info("Triggered auto-wake for DevBox", "namespace", key.Namespace, "devbox", key.Name)
	}
	return wakeTriggerResult{box: box, targetGen: targetGen}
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
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if s.isWatchMode() {
		s.waitWithWatch(waitCtx, w, key, latest, targetGen)
		return
	}

	ticker := time.NewTicker(s.pollInterval())
	defer ticker.Stop()

	for {
		select {
		case <-waitCtx.Done():
			writeWakeJSON(w, http.StatusServiceUnavailable, wakeResponseFromBox(latest, "timed out waiting for devbox to become ready"))
			return
		case <-ticker.C:
			fresh, done := s.checkWaitState(waitCtx, w, key, targetGen)
			if done {
				return
			}
			if fresh != nil {
				latest = fresh
			}
		}
	}
}

func (s *WakeServer) waitWithWatch(
	waitCtx context.Context,
	w http.ResponseWriter,
	key client.ObjectKey,
	latest *devpilotv1alpha1.DevBox,
	targetGen int64,
) {
	for {
		// Subscribe before reading so an event racing with Get is never missed.
		ch, _ := s.subscribe(key)
		fresh, done := s.checkWaitState(waitCtx, w, key, targetGen)
		if done {
			s.unsubscribe(key, ch)
			return
		}
		if fresh != nil {
			latest = fresh
		}
		select {
		case <-waitCtx.Done():
			s.unsubscribe(key, ch)
			writeWakeJSON(w, http.StatusServiceUnavailable, wakeResponseFromBox(latest, "timed out waiting for devbox to become ready"))
			return
		case <-ch:
			s.unsubscribe(key, ch)
		}
	}
}

func (s *WakeServer) checkWaitState(
	ctx context.Context,
	w http.ResponseWriter,
	key client.ObjectKey,
	targetGen int64,
) (*devpilotv1alpha1.DevBox, bool) {
	fresh := &devpilotv1alpha1.DevBox{}
	if err := s.Client.Get(ctx, key, fresh); err != nil {
		if apierrors.IsNotFound(err) {
			writeWakeJSON(w, http.StatusNotFound, WakeResponse{
				Namespace: key.Namespace,
				Name:      key.Name,
				Message:   "devbox not found",
			})
			return nil, true
		}
		return nil, false
	}
	if isDevBoxReady(fresh) {
		writeWakeJSON(w, http.StatusOK, wakeResponseFromBox(fresh, "devbox is running and ready"))
		return fresh, true
	}
	if !fresh.DeletionTimestamp.IsZero() {
		writeWakeJSON(w, http.StatusServiceUnavailable, wakeResponseFromBox(fresh, "devbox is being deleted"))
		return fresh, true
	}
	if fresh.Status.Phase == devpilotv1alpha1.PhaseFailed {
		if targetGen > 0 && fresh.Status.ObservedGeneration < targetGen {
			return fresh, false
		}
		msg := fresh.Status.Message
		if msg == "" {
			msg = "devbox entered Failed phase while waking"
		}
		writeWakeJSON(w, http.StatusServiceUnavailable, wakeResponseFromBox(fresh, msg))
		return fresh, true
	}
	return fresh, false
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
