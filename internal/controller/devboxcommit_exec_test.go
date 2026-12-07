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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testExecCaseNRI    = "nriPod"
	testExecCaseLegacy = "legacyPod"
	testExecCaseNil    = "nil"
)

func TestDevBoxExecBinary(t *testing.T) {
	t.Parallel()

	nriPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				devpilotv1alpha1.AnnotationOverlayMount: RootDiskMountPath,
			},
		},
	}
	if got := devboxExecBinary(nriPod); got != InitBinaryPath {
		t.Fatalf("devboxExecBinary(%s) = %q, want %q", testExecCaseNRI, got, InitBinaryPath)
	}

	emptyAnnotationPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				devpilotv1alpha1.AnnotationOverlayMount: "",
			},
		},
	}
	for _, tc := range []struct {
		name string
		pod  *corev1.Pod
	}{
		{name: testExecCaseLegacy, pod: &corev1.Pod{}},
		{name: "emptyAnnotationPod", pod: emptyAnnotationPod},
		{name: testExecCaseNil, pod: nil},
	} {
		if got := devboxExecBinary(tc.pod); got != legacySelfExePath {
			t.Fatalf("devboxExecBinary(%s) = %q, want %q", tc.name, got, legacySelfExePath)
		}
	}
}

func TestFlushCommandUsesSyncOnOverlayNRIPodsAndFlushOnLegacyPods(t *testing.T) {
	t.Parallel()

	nriPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				devpilotv1alpha1.AnnotationOverlayMount: RootDiskMountPath,
			},
		},
	}
	if got, want := flushCommand(nriPod), []string{InitBinaryPath, "--sync"}; !slices.Equal(got, want) {
		t.Fatalf("flushCommand(%s) = %v, want %v", testExecCaseNRI, got, want)
	}

	wantLegacy := []string{legacySelfExePath, "--flush"}
	for _, tc := range []struct {
		name string
		pod  *corev1.Pod
	}{
		{name: testExecCaseLegacy, pod: &corev1.Pod{}},
		{name: testExecCaseNil, pod: nil},
	} {
		if got := flushCommand(tc.pod); !slices.Equal(got, wantLegacy) {
			t.Fatalf("flushCommand(%s) = %v, want %v", tc.name, got, wantLegacy)
		}
	}
}

func TestIdleCheckAndDiagnosticsCommandsUsePodExecBinary(t *testing.T) {
	t.Parallel()

	nriPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				devpilotv1alpha1.AnnotationOverlayMount: RootDiskMountPath,
			},
		},
	}
	legacyPod := &corev1.Pod{}

	for _, tc := range []struct {
		name   string
		pod    *corev1.Pod
		binary string
	}{
		{name: testExecCaseNRI, pod: nriPod, binary: InitBinaryPath},
		{name: testExecCaseLegacy, pod: legacyPod, binary: legacySelfExePath},
		{name: testExecCaseNil, pod: nil, binary: legacySelfExePath},
	} {
		if got, want := idleCheckCommand(tc.pod, 15*time.Minute), []string{tc.binary, "--check-idle=15m0s"}; !slices.Equal(got, want) {
			t.Fatalf("idleCheckCommand(%s) = %v, want %v", tc.name, got, want)
		}
		if got, want := diagnosticsCommand(tc.pod), []string{tc.binary, "--diagnostics"}; !slices.Equal(got, want) {
			t.Fatalf("diagnosticsCommand(%s) = %v, want %v", tc.name, got, want)
		}
	}
}
