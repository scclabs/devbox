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
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	defaultWakeTimeout        = 120 * time.Second
	maxWakeTimeout            = 300 * time.Second
	defaultWakePollInterval   = time.Second
	defaultWakeMaxConcurrency = 64
	wakeReadHeaderTimeout     = 10 * time.Second
	wakeShutdownTimeout       = 5 * time.Second
)

// WakeResponse is the JSON payload returned by GET/POST /wake/{namespace}/{name}.
type WakeResponse struct {
	Namespace string                            `json:"namespace,omitempty"`
	Name      string                            `json:"name,omitempty"`
	Phase     devpilotv1alpha1.DevBoxPhase      `json:"phase,omitempty"`
	Ready     bool                              `json:"ready"`
	Endpoints *devpilotv1alpha1.DevBoxEndpoints `json:"endpoints,omitempty"`
	Message   string                            `json:"message,omitempty"`
}

// WakeServer serves the scale-to-zero auto-wake HTTP API (/healthz and
// /wake/{namespace}/{name}) as a controller-runtime manager.Runnable.
type WakeServer struct {
	Client         client.Client
	APIReader      client.Reader
	Addr           string
	PollInterval   time.Duration
	MaxConcurrency int

	semOnce sync.Once
	sem     chan struct{}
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
	if req.Method != http.MethodGet && req.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writeWakeJSON(w, http.StatusMethodNotAllowed, WakeResponse{
			Message: "method not allowed; use GET or POST",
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
	log := logf.Log.WithName("wake-server")
	rdr := s.reader()
	if rdr == nil || s.Client == nil {
		writeWakeJSON(w, http.StatusServiceUnavailable, WakeResponse{
			Namespace: namespace,
			Name:      name,
			Message:   "wake server Kubernetes client is not configured",
		})
		return
	}

	key := client.ObjectKey{Namespace: namespace, Name: name}
	box := &devpilotv1alpha1.DevBox{}
	if err := rdr.Get(ctx, key, box); err != nil {
		if apierrors.IsNotFound(err) {
			writeWakeJSON(w, http.StatusNotFound, WakeResponse{
				Namespace: namespace,
				Name:      name,
				Message:   "devbox not found",
			})
			return
		}
		log.Error(err, "Failed to read DevBox for wake request", "namespace", namespace, "devbox", name)
		writeWakeJSON(w, http.StatusServiceUnavailable, WakeResponse{
			Namespace: namespace,
			Name:      name,
			Message:   "failed to read devbox",
		})
		return
	}

	autoWakeEnabled, tplErr := isAutoWakeAllowed(ctx, rdr, box)
	if tplErr != nil {
		log.Error(tplErr, "Failed to resolve DevBoxTemplate for wake request", "namespace", namespace, "devbox", name)
		writeWakeJSON(w, http.StatusServiceUnavailable, WakeResponse{
			Namespace: namespace,
			Name:      name,
			Phase:     box.Status.Phase,
			Message:   "failed to resolve devbox template",
		})
		return
	}
	if !autoWakeEnabled {
		writeWakeJSON(w, http.StatusForbidden, WakeResponse{
			Namespace: namespace,
			Name:      name,
			Phase:     box.Status.Phase,
			Ready:     isDevBoxReady(box),
			Message:   "auto-wake is disabled for this devbox",
		})
		return
	}

	if !box.DeletionTimestamp.IsZero() {
		writeWakeJSON(w, http.StatusServiceUnavailable, wakeResponseFromBox(box, "devbox is being deleted"))
		return
	}

	now := timeNow()
	if isDevBoxReady(box) {
		if err := patchLastActiveAnnotation(ctx, s.Client, box, now); err != nil {
			log.V(1).Info("Failed to refresh last-active annotation on running DevBox",
				"namespace", namespace, "devbox", name, "err", err.Error())
		}
		writeWakeJSON(w, http.StatusOK, wakeResponseFromBox(box, "devbox is running and ready"))
		return
	}

	if box.Status.Phase == devpilotv1alpha1.PhaseFailed && box.Spec.DesiredState != devpilotv1alpha1.DesiredStateStopped {
		msg := box.Status.Message
		if msg == "" {
			msg = "devbox is in Failed phase"
		}
		writeWakeJSON(w, http.StatusServiceUnavailable, wakeResponseFromBox(box, msg))
		return
	}

	if err := patchLastActiveAnnotation(ctx, s.Client, box, now); err != nil {
		log.Error(err, "Failed to refresh last-active annotation before wake", "namespace", namespace, "devbox", name)
		writeWakeJSON(w, http.StatusServiceUnavailable, wakeResponseFromBox(box, "failed to refresh activity timestamp"))
		return
	}

	if box.Status.Phase == devpilotv1alpha1.PhaseStopped || box.Spec.DesiredState == devpilotv1alpha1.DesiredStateStopped {
		if err := applyDesiredStateRunning(ctx, s.Client, box); err != nil {
			log.Error(err, "Failed to set desiredState=Running for auto-wake", "namespace", namespace, "devbox", name)
			writeWakeJSON(w, http.StatusServiceUnavailable, wakeResponseFromBox(box, "failed to wake devbox"))
			return
		}
		RecordLifecycleEvent(lifecycleEventAutoWake)
		log.Info("Triggered auto-wake for DevBox", "namespace", namespace, "devbox", name)
	}

	if !waitForReady {
		writeWakeJSON(w, http.StatusAccepted, wakeResponseFromBox(box, "devbox is starting"))
		return
	}

	s.waitForDevBoxReady(ctx, w, rdr, key, box, timeout)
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
	rdr client.Reader,
	key client.ObjectKey,
	latest *devpilotv1alpha1.DevBox,
	timeout time.Duration,
) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(s.pollInterval())
	defer ticker.Stop()

	for {
		select {
		case <-waitCtx.Done():
			writeWakeJSON(w, http.StatusServiceUnavailable, wakeResponseFromBox(latest, "timed out waiting for devbox to become ready"))
			return
		case <-ticker.C:
			fresh := &devpilotv1alpha1.DevBox{}
			if err := rdr.Get(waitCtx, key, fresh); err != nil {
				if apierrors.IsNotFound(err) {
					writeWakeJSON(w, http.StatusNotFound, WakeResponse{
						Namespace: key.Namespace,
						Name:      key.Name,
						Message:   "devbox not found",
					})
					return
				}
				continue
			}
			latest = fresh
			if isDevBoxReady(fresh) {
				writeWakeJSON(w, http.StatusOK, wakeResponseFromBox(fresh, "devbox is running and ready"))
				return
			}
			if !fresh.DeletionTimestamp.IsZero() {
				writeWakeJSON(w, http.StatusServiceUnavailable, wakeResponseFromBox(fresh, "devbox is being deleted"))
				return
			}
			if fresh.Status.Phase == devpilotv1alpha1.PhaseFailed {
				msg := fresh.Status.Message
				if msg == "" {
					msg = "devbox entered Failed phase while waking"
				}
				writeWakeJSON(w, http.StatusServiceUnavailable, wakeResponseFromBox(fresh, msg))
				return
			}
		}
	}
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
