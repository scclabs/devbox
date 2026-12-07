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

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sjson "k8s.io/apimachinery/pkg/runtime/serializer/json"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func writeFormattedObject(w io.Writer, format string, obj runtime.Object) error {
	sch := newScheme()
	ensureObjectGVK(sch, obj)
	switch format {
	case outputJSON:
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(obj)
	case outputYAML:
		ser := k8sjson.NewSerializerWithOptions(
			k8sjson.DefaultMetaFactory, sch, sch,
			k8sjson.SerializerOptions{Yaml: true},
		)
		return ser.Encode(obj, w)
	default:
		return errUsage("unsupported output format %q", format)
	}
}

func ensureObjectGVK(sch *runtime.Scheme, obj runtime.Object) {
	if obj == nil {
		return
	}
	if !obj.GetObjectKind().GroupVersionKind().Empty() {
		return
	}
	gvks, _, err := sch.ObjectKinds(obj)
	if err == nil && len(gvks) > 0 {
		obj.GetObjectKind().SetGroupVersionKind(gvks[0])
	}
}

func readyConditionStatus(conditions []metav1.Condition) string {
	for i := range conditions {
		if conditions[i].Type == devpilotv1alpha1.ConditionReady {
			return string(conditions[i].Status)
		}
	}
	return dash
}

func dashIfEmpty(s string) string {
	if s == "" {
		return dash
	}
	return s
}

func formatAge(created, now time.Time) string {
	if created.IsZero() {
		return dash
	}
	d := max(now.Sub(created), 0)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int64(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int64(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int64(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int64(d.Hours()/24))
	}
}

func formatUsageSeconds(total int64) string {
	if total <= 0 {
		return "0s"
	}
	d := time.Duration(total) * time.Second
	hours := int64(d / time.Hour)
	mins := int64((d % time.Hour) / time.Minute)
	secs := int64((d % time.Minute) / time.Second)
	switch {
	case hours > 0:
		return fmt.Sprintf("%dh%dm%ds", hours, mins, secs)
	case mins > 0:
		return fmt.Sprintf("%dm%ds", mins, secs)
	default:
		return fmt.Sprintf("%ds", secs)
	}
}

func formatBytes(n int64) string {
	if n <= 0 {
		return "0B"
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.2fGiB", float64(n)/float64(gib))
	case n >= mib:
		return fmt.Sprintf("%.2fMiB", float64(n)/float64(mib))
	case n >= kib:
		return fmt.Sprintf("%.1fKiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%dB", n)
	}
}

func sshEndpointOf(box *devpilotv1alpha1.DevBox) string {
	if box == nil || box.Status.Endpoints == nil {
		return ""
	}
	return box.Status.Endpoints.SSH
}
