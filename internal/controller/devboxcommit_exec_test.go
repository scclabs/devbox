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
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

func TestFlushCommandUsesSyncOnOverlayNRIPodsAndFlushOnLegacyPods(t *testing.T) {
	nriPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				devpilotv1alpha1.AnnotationOverlayMount: RootDiskMountPath,
			},
		},
	}
	if got, want := flushCommand(nriPod), []string{selfExePath, "--sync"}; !slices.Equal(got, want) {
		t.Fatalf("flushCommand(nriPod) = %v, want %v", got, want)
	}

	legacyPod := &corev1.Pod{}
	if got, want := flushCommand(legacyPod), []string{selfExePath, "--flush"}; !slices.Equal(got, want) {
		t.Fatalf("flushCommand(legacyPod) = %v, want %v", got, want)
	}
	if got, want := flushCommand(nil), []string{selfExePath, "--flush"}; !slices.Equal(got, want) {
		t.Fatalf("flushCommand(nil) = %v, want %v", got, want)
	}
}
