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
	"fmt"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	// DefaultWorkers is the default number of concurrent metering delivery workers.
	DefaultWorkers = 4
	// DefaultFlushTimeout bounds synchronous flush attempts before DevBox deletion.
	DefaultFlushTimeout = 2 * time.Second
)

// Dispatcher drains DevBox status.pendingSegments asynchronously into a Sink
// and clears acknowledged segments from status.
type Dispatcher struct {
	Client client.Client
	// APIReader bypasses the informer cache when reading pendingSegments so an
	// item enqueued immediately after Status().Patch never observes stale cache
	// state. Falls back to Client when nil.
	APIReader       client.Reader
	Sink            Sink
	Cluster         string
	Workers         int
	OnStatusPatched func(*devpilotv1alpha1.DevBox)
	OnDelivery      func(sinkName string, err error)

	queueOnce sync.Once
	queue     workqueue.TypedRateLimitingInterface[types.NamespacedName]
}

func (d *Dispatcher) reader() client.Reader {
	if d.APIReader != nil {
		return d.APIReader
	}
	return d.Client
}

func (d *Dispatcher) workQueue() workqueue.TypedRateLimitingInterface[types.NamespacedName] {
	d.queueOnce.Do(func() {
		d.queue = workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[types.NamespacedName](),
			workqueue.TypedRateLimitingQueueConfig[types.NamespacedName]{
				Name: "devbox-metering",
			},
		)
	})
	return d.queue
}

// Enabled reports whether the dispatcher has a real external sink configured.
func (d *Dispatcher) Enabled() bool {
	if d == nil || d.Sink == nil {
		return false
	}
	return d.Sink.Name() != SinkNone
}

// Enqueue schedules a DevBox for asynchronous pendingSegments delivery.
func (d *Dispatcher) Enqueue(key types.NamespacedName) {
	if !d.Enabled() {
		return
	}
	d.workQueue().Add(key)
}

// Start runs the background delivery workers until ctx is canceled.
func (d *Dispatcher) Start(ctx context.Context) error {
	if !d.Enabled() {
		<-ctx.Done()
		return nil
	}
	q := d.workQueue()
	workers := d.Workers
	if workers <= 0 {
		workers = DefaultWorkers
	}

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			d.runWorker(ctx, q)
		})
	}
	wg.Go(func() {
		d.seedExistingPendingSegments(ctx)
	})

	<-ctx.Done()
	q.ShutDown()
	wg.Wait()
	return nil
}

// seedExistingPendingSegments scans existing DevBoxes once after startup or
// leader election so any undelivered status.pendingSegments stranded across a
// restart are queued without waiting for the next DevBox reconcile.
func (d *Dispatcher) seedExistingPendingSegments(ctx context.Context) {
	if d.reader() == nil {
		return
	}
	backoff := 200 * time.Millisecond
	for range 5 {
		if ctx.Err() != nil {
			return
		}
		var list devpilotv1alpha1.DevBoxList
		if err := d.reader().List(ctx, &list); err != nil {
			logf.FromContext(ctx).V(1).Info("Retrying startup scan for pending DevBox metering segments", "err", err.Error())
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff = min(backoff*2, 5*time.Second)
			continue
		}
		for i := range list.Items {
			box := &list.Items[i]
			if len(box.Status.PendingSegments) > 0 {
				d.Enqueue(client.ObjectKeyFromObject(box))
			}
		}
		return
	}
}

// NeedLeaderElection ensures only the leader dispatches metering events.
func (*Dispatcher) NeedLeaderElection() bool { return true }

// FlushBox attempts to synchronously deliver all pendingSegments on box before
// it is deleted. It clears delivered entries in-place on box and returns the
// first delivery error, if any.
func (d *Dispatcher) FlushBox(ctx context.Context, box *devpilotv1alpha1.DevBox) error {
	if !d.Enabled() || box == nil || len(box.Status.PendingSegments) == 0 {
		return nil
	}
	flushCtx, cancel := context.WithTimeout(ctx, DefaultFlushTimeout)
	defer cancel()

	var acked int
	var firstErr error
	for _, seg := range box.Status.PendingSegments {
		ev := NewSegmentClosedEvent(d.Cluster, box, seg)
		err := d.Sink.Emit(flushCtx, box, ev)
		d.recordDelivery(err)
		if err != nil {
			firstErr = err
			break
		}
		acked++
	}
	if acked > 0 {
		remaining := box.Status.PendingSegments[acked:]
		if len(remaining) == 0 {
			box.Status.PendingSegments = nil
		} else {
			box.Status.PendingSegments = append([]devpilotv1alpha1.UsageSegment(nil), remaining...)
		}
	}
	return firstErr
}

func (d *Dispatcher) runWorker(
	ctx context.Context,
	q workqueue.TypedRateLimitingInterface[types.NamespacedName],
) {
	for {
		key, shutdown := q.Get()
		if shutdown {
			return
		}
		err := d.processOne(ctx, key)
		if err != nil {
			logf.FromContext(ctx).Error(err, "Failed to deliver DevBox metering segments",
				"namespace", key.Namespace, "devbox", key.Name, "sink", d.Sink.Name())
			q.AddRateLimited(key)
		} else {
			q.Forget(key)
		}
		q.Done(key)
	}
}

func (d *Dispatcher) processOne(ctx context.Context, key types.NamespacedName) error {
	var box devpilotv1alpha1.DevBox
	if err := d.reader().Get(ctx, key, &box); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get DevBox %s: %w", key, err)
	}
	if len(box.Status.PendingSegments) == 0 {
		return nil
	}

	var maxAckedID int64
	var deliverErr error
	for _, seg := range box.Status.PendingSegments {
		ev := NewSegmentClosedEvent(d.Cluster, &box, seg)
		err := d.Sink.Emit(ctx, &box, ev)
		d.recordDelivery(err)
		if err != nil {
			deliverErr = err
			break
		}
		if seg.ID > maxAckedID {
			maxAckedID = seg.ID
		}
	}

	if maxAckedID > 0 {
		if err := d.ackPendingSegments(ctx, key, maxAckedID); err != nil {
			return err
		}
	}
	return deliverErr
}

func (d *Dispatcher) ackPendingSegments(
	ctx context.Context,
	key types.NamespacedName,
	maxAckedID int64,
) error {
	for attempt := range 3 {
		var latest devpilotv1alpha1.DevBox
		if err := d.reader().Get(ctx, key, &latest); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("get latest DevBox %s before metering ack: %w", key, err)
		}
		if len(latest.Status.PendingSegments) == 0 {
			return nil
		}

		original := latest.DeepCopy()
		var remaining []devpilotv1alpha1.UsageSegment
		for _, seg := range latest.Status.PendingSegments {
			if seg.ID > maxAckedID {
				remaining = append(remaining, seg)
			}
		}
		if len(remaining) == len(latest.Status.PendingSegments) {
			return nil
		}
		latest.Status.PendingSegments = remaining

		if err := d.Client.Status().Patch(ctx, &latest,
			client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			if apierrors.IsConflict(err) && attempt < 2 {
				continue
			}
			return fmt.Errorf("patch DevBox %s pendingSegments: %w", key, err)
		}
		if d.OnStatusPatched != nil {
			d.OnStatusPatched(&latest)
		}
		logf.FromContext(ctx).V(1).Info("Acknowledged DevBox metering segments",
			"namespace", key.Namespace, "devbox", key.Name, "maxSegmentID", maxAckedID, "remaining", len(remaining))
		return nil
	}
	return fmt.Errorf("patch DevBox %s pendingSegments: exceeded optimistic lock retries", key)
}

func (d *Dispatcher) recordDelivery(err error) {
	if d.OnDelivery != nil && d.Sink != nil {
		d.OnDelivery(d.Sink.Name(), err)
	}
}
