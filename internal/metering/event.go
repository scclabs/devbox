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
	"fmt"
	"maps"
	"time"

	"k8s.io/apimachinery/pkg/types"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

// EventType identifies the lifecycle transition carried by a metering Event.
type EventType string

const (
	// EventSegmentClosed is emitted when a running usage segment closes.
	EventSegmentClosed EventType = "segment.closed"

	// SchemaVersionV1 is the current JSON schema version of Event payloads.
	SchemaVersionV1 = "v1"
)

// Event is the canonical metering record emitted to external sinks.
// Consumers should deduplicate deliveries using EventID.
type Event struct {
	// EventID is a stable idempotency key: "<devboxUID>:<segmentID>:<type>".
	EventID           string                        `json:"eventId"`
	SchemaVersion     string                        `json:"schemaVersion"`
	Type              EventType                     `json:"type"`
	OccurredAt        time.Time                     `json:"occurredAt"`
	Cluster           string                        `json:"cluster,omitempty"`
	Namespace         string                        `json:"namespace"`
	DevBoxName        string                        `json:"devboxName"`
	DevBoxUID         types.UID                     `json:"devboxUID"`
	Labels            map[string]string             `json:"labels,omitempty"`
	Segment           devpilotv1alpha1.UsageSegment `json:"segment"`
	TotalUsageSeconds int64                         `json:"totalUsageSeconds"`
}

// NewSegmentClosedEvent builds a canonical metering event for a closed usage segment.
func NewSegmentClosedEvent(
	cluster string,
	box *devpilotv1alpha1.DevBox,
	seg devpilotv1alpha1.UsageSegment,
) Event {
	occurredAt := time.Now().UTC()
	if seg.EndTime != nil && !seg.EndTime.IsZero() {
		occurredAt = seg.EndTime.UTC()
	}
	var labels map[string]string
	if len(box.Labels) > 0 {
		labels = maps.Clone(box.Labels)
	}
	uid := box.UID
	if uid == "" {
		uid = types.UID(box.Namespace + "/" + box.Name)
	}
	return Event{
		EventID:           fmt.Sprintf("%s:%d:%s", uid, seg.ID, EventSegmentClosed),
		SchemaVersion:     SchemaVersionV1,
		Type:              EventSegmentClosed,
		OccurredAt:        occurredAt,
		Cluster:           cluster,
		Namespace:         box.Namespace,
		DevBoxName:        box.Name,
		DevBoxUID:         box.UID,
		Labels:            labels,
		Segment:           *seg.DeepCopy(),
		TotalUsageSeconds: box.Status.TotalUsageSeconds,
	}
}
