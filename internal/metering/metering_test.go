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
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func sampleBoxAndSegment() (*devpilotv1alpha1.DevBox, devpilotv1alpha1.UsageSegment) {
	start := metav1.NewTime(time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC))
	end := metav1.NewTime(time.Date(2026, 4, 15, 11, 0, 0, 0, time.UTC))
	seg := devpilotv1alpha1.UsageSegment{
		ID:              3,
		NodeName:        "gpu-node-1",
		StartTime:       start,
		EndTime:         &end,
		DurationSeconds: 3600,
		EndReason:       devpilotv1alpha1.EndReasonIdleTimeout,
		Resources: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
		},
	}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ml-box",
			Namespace: "team-a",
			UID:       types.UID("uid-1234"),
			Labels:    map[string]string{"owner": "alice"},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			LastSegmentID:     3,
			TotalUsageSeconds: 7200,
			PendingSegments:   []devpilotv1alpha1.UsageSegment{seg},
		},
	}
	return box, seg
}

func TestWebhookSink_SuccessHeadersAndSignature(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	hmacSecret := "my-hmac-key"

	var gotAuth, gotEventID, gotSig string
	var gotEvent Event
	var rawBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotEventID = r.Header.Get("X-DevBox-Event-ID")
		gotSig = r.Header.Get("X-DevBox-Signature")
		rawBody, _ = io.ReadAll(r.Body)
		_ = json.Unmarshal(rawBody, &gotEvent)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	sink, err := NewWebhookSink(WebhookSinkConfig{
		URL:             srv.URL,
		BearerTokenFile: tokenFile,
		HMACSecret:      hmacSecret,
	})
	if err != nil {
		t.Fatalf("NewWebhookSink: %v", err)
	}

	box, seg := sampleBoxAndSegment()
	ev := NewSegmentClosedEvent("bz1-dev1", box, seg)
	if err := sink.Emit(context.Background(), box, ev); err != nil {
		t.Fatalf("Emit: %v", err)
	}

	if gotAuth != "Bearer secret-token" {
		t.Fatalf("unexpected Authorization header: %q", gotAuth)
	}
	if gotEventID != "uid-1234:3:segment.closed" {
		t.Fatalf("unexpected X-DevBox-Event-ID: %q", gotEventID)
	}
	mac := hmac.New(sha256.New, []byte(hmacSecret))
	_, _ = mac.Write(rawBody)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if gotSig != wantSig {
		t.Fatalf("unexpected signature: got %q want %q", gotSig, wantSig)
	}
	if gotEvent.Cluster != "bz1-dev1" || gotEvent.Segment.DurationSeconds != 3600 {
		t.Fatalf("unexpected decoded event: %+v", gotEvent)
	}
}

func TestWebhookSink_ConflictTreatedAsSuccessAnd500Fails(t *testing.T) {
	var code atomic.Int32
	code.Store(http.StatusConflict)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(code.Load()))
		_, _ = w.Write([]byte("duplicate"))
	}))
	defer srv.Close()

	sink, err := NewWebhookSink(WebhookSinkConfig{URL: srv.URL})
	if err != nil {
		t.Fatalf("NewWebhookSink: %v", err)
	}
	box, seg := sampleBoxAndSegment()
	ev := NewSegmentClosedEvent("", box, seg)

	if err := sink.Emit(context.Background(), box, ev); err != nil {
		t.Fatalf("expected 409 Conflict to succeed idempotently, got %v", err)
	}

	code.Store(http.StatusInternalServerError)
	if err := sink.Emit(context.Background(), box, ev); err == nil {
		t.Fatal("expected 500 to fail")
	}
}

func TestEventSink_EmitsStructuredEvent(t *testing.T) {
	rec := events.NewFakeRecorder(4)
	sink := &EventSink{Recorder: rec}
	box, seg := sampleBoxAndSegment()
	ev := NewSegmentClosedEvent("", box, seg)

	if err := sink.Emit(context.Background(), box, ev); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	select {
	case msg := <-rec.Events:
		if !strings.Contains(msg, EventReasonSegmentClosed) ||
			!strings.Contains(msg, "segmentId=3") ||
			!strings.Contains(msg, "durationSeconds=3600") ||
			!strings.Contains(msg, "cpu=4") {
			t.Fatalf("unexpected event message: %s", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("expected event to be recorded")
	}
}

type flakySink struct {
	failFirst int32
	calls     atomic.Int32
	delivered []int64
}

func (f *flakySink) Name() string { return "flaky" }
func (f *flakySink) Emit(_ context.Context, _ *devpilotv1alpha1.DevBox, ev Event) error {
	n := f.calls.Add(1)
	if n <= f.failFirst {
		return errors.New("temporary outage")
	}
	f.delivered = append(f.delivered, ev.Segment.ID)
	return nil
}

func TestDispatcher_DrainsAndAcksPendingSegments(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	box, seg := sampleBoxAndSegment()
	seg2 := *seg.DeepCopy()
	seg2.ID = 4
	box.Status.PendingSegments = []devpilotv1alpha1.UsageSegment{seg, seg2}

	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
		WithObjects(box).
		Build()

	sink := &flakySink{failFirst: 1}
	var patchedCount atomic.Int32
	disp := &Dispatcher{
		Client:  cl,
		Sink:    sink,
		Cluster: "bz1-dev1",
		Workers: 1,
		OnStatusPatched: func(*devpilotv1alpha1.DevBox) {
			patchedCount.Add(1)
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- disp.Start(ctx) }()

	key := types.NamespacedName{Namespace: box.Namespace, Name: box.Name}
	disp.Enqueue(key)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var latest devpilotv1alpha1.DevBox
		if err := cl.Get(ctx, key, &latest); err == nil && len(latest.Status.PendingSegments) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	var latest devpilotv1alpha1.DevBox
	if err := cl.Get(ctx, key, &latest); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(latest.Status.PendingSegments) != 0 {
		t.Fatalf("expected pendingSegments to be cleared, still have %d", len(latest.Status.PendingSegments))
	}
	if patchedCount.Load() == 0 {
		t.Fatal("expected OnStatusPatched to be invoked")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Dispatcher.Start returned error: %v", err)
	}
}

func TestDispatcher_FlushBoxClearsDelivered(t *testing.T) {
	box, seg := sampleBoxAndSegment()
	sink := &flakySink{}
	disp := &Dispatcher{Sink: sink}

	if err := disp.FlushBox(context.Background(), box); err != nil {
		t.Fatalf("FlushBox: %v", err)
	}
	if len(box.Status.PendingSegments) != 0 {
		t.Fatalf("expected PendingSegments cleared, got %d", len(box.Status.PendingSegments))
	}
	if len(sink.delivered) != 1 || sink.delivered[0] != seg.ID {
		t.Fatalf("unexpected delivered IDs: %v", sink.delivered)
	}
}

func TestDispatcher_UsesAPIReaderOverStaleClientCache(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	freshBox, seg := sampleBoxAndSegment()
	staleBox := freshBox.DeepCopy()
	staleBox.Status.PendingSegments = nil

	// Client sees a stale cached copy with empty PendingSegments; APIReader sees the live object.
	staleClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
		WithObjects(staleBox).
		Build()
	liveReader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
		WithObjects(freshBox).
		Build()

	sink := &flakySink{}
	disp := &Dispatcher{
		Client:    staleClient,
		APIReader: liveReader,
		Sink:      sink,
	}
	key := types.NamespacedName{Namespace: freshBox.Namespace, Name: freshBox.Name}
	if err := disp.processOne(context.Background(), key); err != nil {
		t.Fatalf("processOne: %v", err)
	}
	if len(sink.delivered) != 1 || sink.delivered[0] != seg.ID {
		t.Fatalf("expected APIReader to deliver segment %d, got %v", seg.ID, sink.delivered)
	}
}

func TestWebhookSink_BlocksMetadataRedirectsAndSanitizesURLSecrets(t *testing.T) {
	if _, err := NewWebhookSink(WebhookSinkConfig{URL: "http://169.254.169.254/latest/meta-data"}); err == nil {
		t.Fatal("expected NewWebhookSink to reject cloud metadata IP")
	}

	var targetHit atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	sink, err := NewWebhookSink(WebhookSinkConfig{
		URL:         redirector.URL + "/hook?api_key=TOPSECRET",
		BearerToken: "bearer-secret",
	})
	if err != nil {
		t.Fatalf("NewWebhookSink: %v", err)
	}
	box, seg := sampleBoxAndSegment()
	err = sink.Emit(context.Background(), box, NewSegmentClosedEvent("bz1-dev1", box, seg))
	if err == nil {
		t.Fatal("expected redirect to be rejected")
	}
	if targetHit.Load() {
		t.Fatal("redirect target was contacted despite redirect prohibition")
	}
	if strings.Contains(err.Error(), "TOPSECRET") {
		t.Fatalf("error leaked URL query secret: %v", err)
	}
}

func TestDispatcher_SeedsExistingPendingSegmentsOnStart(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	box, seg := sampleBoxAndSegment()
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&devpilotv1alpha1.DevBox{}).
		WithObjects(box).
		Build()

	sink := &flakySink{}
	disp := &Dispatcher{Client: cli, APIReader: cli, Sink: sink, Workers: 1}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- disp.Start(ctx)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var cur devpilotv1alpha1.DevBox
		if err := cli.Get(context.Background(), types.NamespacedName{Namespace: box.Namespace, Name: box.Name}, &cur); err == nil {
			if len(cur.Status.PendingSegments) == 0 {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Dispatcher.Start: %v", err)
	}
	if len(sink.delivered) != 1 || sink.delivered[0] != seg.ID {
		t.Fatalf("expected startup scan to deliver pre-existing pending segment %d, got %v", seg.ID, sink.delivered)
	}
}
