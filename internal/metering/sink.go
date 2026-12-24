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

package metering

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	neturl "net/url"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/netutil"
)

const (
	// SinkNone disables external metering delivery (status keeps activeSegment and totalUsageSeconds).
	SinkNone = "none"
	// SinkWebhook POSTs canonical JSON metering events to an external HTTP endpoint.
	SinkWebhook = "webhook"
	// SinkEvent emits structured Kubernetes Events for closed usage segments.
	SinkEvent = "event"

	// DefaultWebhookTimeout bounds each HTTP delivery attempt.
	DefaultWebhookTimeout = 5 * time.Second

	// EventReasonSegmentClosed is the Kubernetes Event reason used by EventSink.
	EventReasonSegmentClosed = "UsageSegmentClosed"
)

// Sink delivers closed metering segment events to an external destination.
type Sink interface {
	Name() string
	Emit(ctx context.Context, box *devpilotv1alpha1.DevBox, ev Event) error
}

// NoopSink discards events without error.
type NoopSink struct{}

// Name returns the sink identifier.
func (NoopSink) Name() string { return SinkNone }

// Emit is a no-op.
func (NoopSink) Emit(context.Context, *devpilotv1alpha1.DevBox, Event) error { return nil }

// WebhookSinkConfig configures HTTP webhook delivery for metering events.
type WebhookSinkConfig struct {
	URL             string
	BearerToken     string
	BearerTokenFile string
	HMACSecret      string
	Timeout         time.Duration
	HTTPClient      *http.Client
}

// WebhookSink POSTs JSON Event payloads to an HTTP endpoint.
// HTTP 2xx and 409 Conflict (already deduplicated by the receiver) are treated
// as successful deliveries.
type WebhookSink struct {
	url             string
	bearerToken     string
	bearerTokenFile string
	hmacSecret      string
	client          *http.Client
}

// NewWebhookSink validates cfg and builds a WebhookSink.
func NewWebhookSink(cfg WebhookSinkConfig) (*WebhookSink, error) {
	rawURL := strings.TrimSpace(cfg.URL)
	if rawURL == "" {
		return nil, errors.New("metering webhook URL must not be empty")
	}
	parsed, err := neturl.Parse(rawURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("invalid metering webhook URL %q: must be an http or https URL with host", netutil.SanitizeURL(rawURL))
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultWebhookTimeout
	}
	// Allow the operator-configured host (including cluster-local .svc or
	// private IPs; plus loopback ONLY when the operator explicitly configured a
	// literal loopback host such as a local sidecar or httptest server, never
	// via DNS rebinding of a remote hostname) while unconditionally blocking
	// cloud metadata endpoints, link-local addresses, KUBERNETES_SERVICE_HOST,
	// ambient HTTP_PROXY, and all HTTP redirects.
	safeOpts := netutil.SafeTransportOptions{
		AllowedInternalHosts:  []string{parsed.Host},
		AllowLoopback:         isExplicitLoopbackHost(parsed.Hostname()),
		ResponseHeaderTimeout: timeout,
	}
	if err := netutil.ValidateTargetURL(rawURL, safeOpts); err != nil {
		return nil, fmt.Errorf("metering webhook URL %q rejected: %w", netutil.SanitizeURL(rawURL), err)
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout:   timeout,
			Transport: netutil.NewSafeTransport(safeOpts),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("metering webhook redirects are not permitted")
			},
		}
	}
	return &WebhookSink{
		url:             rawURL,
		bearerToken:     strings.TrimSpace(cfg.BearerToken),
		bearerTokenFile: strings.TrimSpace(cfg.BearerTokenFile),
		hmacSecret:      strings.TrimSpace(cfg.HMACSecret),
		client:          httpClient,
	}, nil
}

// Name returns the sink identifier.
func (*WebhookSink) Name() string { return SinkWebhook }

// Emit serializes ev as JSON and POSTs it to the configured webhook URL.
func (s *WebhookSink) Emit(ctx context.Context, _ *devpilotv1alpha1.DevBox, ev Event) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal metering event %s: %w", ev.EventID, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build metering webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-DevBox-Event-ID", ev.EventID)
	req.Header.Set("X-DevBox-Event-Type", string(ev.Type))

	token, err := s.resolveBearerToken()
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if s.hmacSecret != "" {
		mac := hmac.New(sha256.New, []byte(s.hmacSecret))
		_, _ = mac.Write(payload)
		req.Header.Set("X-DevBox-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("post metering event %s to %s: %w", ev.EventID, netutil.SanitizeURL(s.url), sanitizeURLError(err))
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if (resp.StatusCode >= 200 && resp.StatusCode < 300) || resp.StatusCode == http.StatusConflict {
		return nil
	}
	bodySnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	return fmt.Errorf("metering webhook returned status %d for event %s: %s",
		resp.StatusCode, ev.EventID, strings.TrimSpace(string(bodySnippet)))
}

func (s *WebhookSink) resolveBearerToken() (string, error) {
	if s.bearerTokenFile != "" {
		raw, err := os.ReadFile(s.bearerTokenFile)
		if err != nil {
			return "", fmt.Errorf("read metering webhook token file: %w", err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return s.bearerToken, nil
}

func isExplicitLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(host, ".")))
	if h == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.Unmap().IsLoopback()
}

func sanitizeURLError(err error) error {
	if uErr, ok := errors.AsType[*neturl.Error](err); ok {
		return &neturl.Error{
			Op:  uErr.Op,
			URL: netutil.SanitizeURL(uErr.URL),
			Err: uErr.Err,
		}
	}
	return err
}

// EventSink publishes closed usage segments as Kubernetes Events on the DevBox.
type EventSink struct {
	Recorder events.EventRecorder
}

// Name returns the sink identifier.
func (*EventSink) Name() string { return SinkEvent }

// Emit emits a Normal Kubernetes Event summarizing the closed usage segment.
func (s *EventSink) Emit(_ context.Context, box *devpilotv1alpha1.DevBox, ev Event) error {
	if s.Recorder == nil || box == nil {
		return nil
	}
	seg := ev.Segment
	endStr := ""
	if seg.EndTime != nil {
		endStr = seg.EndTime.UTC().Format(time.RFC3339)
	}
	resStr := formatResourceList(seg.Resources)
	s.Recorder.Eventf(
		box,
		nil,
		corev1.EventTypeNormal,
		EventReasonSegmentClosed,
		EventReasonSegmentClosed,
		"eventId=%s segmentId=%d durationSeconds=%d endReason=%s node=%s start=%s end=%s totalUsageSeconds=%d resources=%s",
		ev.EventID,
		seg.ID,
		seg.DurationSeconds,
		seg.EndReason,
		seg.NodeName,
		seg.StartTime.UTC().Format(time.RFC3339),
		endStr,
		ev.TotalUsageSeconds,
		resStr,
	)
	return nil
}

func formatResourceList(res corev1.ResourceList) string {
	if len(res) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(res))
	for k := range res {
		keys = append(keys, string(k))
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		qty := res[corev1.ResourceName(k)]
		parts = append(parts, fmt.Sprintf("%s=%s", k, qty.String()))
	}
	return strings.Join(parts, ",")
}
