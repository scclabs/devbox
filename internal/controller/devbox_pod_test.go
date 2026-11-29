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
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testShell    = "/bin/bash"
	testSleep    = "sleep"
	testInfinity = "infinity"
	testPython   = "python"
	testNvidiaEP = "/opt/nvidia/nvidia_entrypoint.sh"
)

// A shell as the image command is the common case for dev images, and it exits
// at once with stdin on /dev/null: the pod then goes Finished and the DevBox is
// reported Failed. These cases pin the fallback that keeps it attachable.
func TestStartCommand(t *testing.T) {
	tests := []struct {
		name     string
		command  []string
		args     []string
		info     ImageInfo
		expected []string
	}{
		{
			name:     "image without a command sleeps",
			info:     ImageInfo{},
			expected: []string{testSleep, testInfinity},
		},
		{
			name:     "bare bash in the image command falls back to sleep",
			info:     ImageInfo{Entrypoint: []string{testNvidiaEP}, Cmd: []string{testShell}},
			expected: []string{testSleep, testInfinity},
		},
		{
			// nvcr.io/nvidia/pytorch:25.08-py3 is exactly this: the wrapper
			// exec's an empty argument list and the pod exits at once.
			name:     "an entrypoint without a CMD falls back to sleep",
			info:     ImageInfo{Entrypoint: []string{testNvidiaEP}},
			expected: []string{testSleep, testInfinity},
		},
		{
			name:     "absolute path shell is still bare",
			info:     ImageInfo{Cmd: []string{"/usr/bin/zsh"}},
			expected: []string{testSleep, testInfinity},
		},
		{
			name:     "shell with a script keeps its command",
			info:     ImageInfo{Cmd: []string{"sh", "-c", testPython + " train.py"}},
			expected: []string{"sh", "-c", testPython + " train.py"},
		},
		{
			name:     "a long running image command is inherited",
			info:     ImageInfo{Entrypoint: []string{"/entry.sh"}, Cmd: []string{"jupyter-lab", "--no-browser"}},
			expected: []string{"/entry.sh", "jupyter-lab", "--no-browser"},
		},
		{
			name:     "an explicit spec command wins over the image",
			command:  []string{testPython, "-m", "http.server"},
			args:     []string{"8080"},
			info:     ImageInfo{Cmd: []string{testShell}},
			expected: []string{testPython, "-m", "http.server", "8080"},
		},
		{
			name:     "an explicit shell command is not rewritten",
			command:  []string{testShell},
			info:     ImageInfo{},
			expected: []string{testShell},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			box := &devpilotv1alpha1.DevBox{}
			box.Spec.Command = tc.command
			box.Spec.Args = tc.args
			got := startCommand(box, tc.info)
			if len(got) != len(tc.expected) {
				t.Fatalf("startCommand() = %q, want %q", got, tc.expected)
			}
			for i := range got {
				if got[i] != tc.expected[i] {
					t.Fatalf("startCommand() = %q, want %q", got, tc.expected)
				}
			}
		})
	}
}

func TestPersistWorkspaceMountsAndMetadataPropagation(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devpilot scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	r := &DevBoxReconciler{Scheme: scheme}

	const (
		podTestNS         = "team-a"
		podTestIgnoredKey = "unrelated.example.com/ignored"
	)

	baseBox := func() *devpilotv1alpha1.DevBox {
		return &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "box-meta",
				Namespace: podTestNS,
				Labels: map[string]string{
					"kueue.x-k8s.io/queue-name":  "ondemand",
					"workspace.scclabs.dev/name": podTestNS,
					"devbox.scclabs.dev/custom":  "kept",
					podTestIgnoredKey:            "drop",
					LabelManagedBy:               "spoofed",
				},
				Annotations: map[string]string{
					"kueue.x-k8s.io/pod-group":    "pg-1",
					"workspace.scclabs.dev/quota": "q1",
					"devbox.scclabs.dev/note":     "hello",
					podTestIgnoredKey:             "drop",
					AnnotationAction:              "restart=1",
					AnnotationRebase:              testBoolTrue,
				},
			},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image: "ubuntu:24.04",
				RootDisk: devpilotv1alpha1.RootDiskSpec{
					Size:             apiresource.MustParse("20Gi"),
					StorageClassName: "block-nvme",
				},
			},
		}
	}

	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "box-meta-rootdisk"}}
	info := ImageInfo{ImageRef: "ubuntu:24.04", Digest: "sha256:abc"}

	// Default persistWorkspace=nil -> mounts /workspace subPath="workspace".
	b1 := baseBox()
	pod1, err := r.buildPod(b1, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod default: %v", err)
	}
	mounts1 := pod1.Spec.Containers[0].VolumeMounts
	if !slices.ContainsFunc(mounts1, func(m corev1.VolumeMount) bool {
		return m.Name == RootDiskVolumeName && m.MountPath == WorkspaceMountPath && m.SubPath == WorkspaceSubPath
	}) {
		t.Fatalf("expected /workspace subPath mount by default, got %+v", mounts1)
	}
	// Label/annotation propagation keeps recognized prefixes & drops transient/unrelated keys.
	if pod1.Labels["kueue.x-k8s.io/queue-name"] != "ondemand" || pod1.Labels["workspace.scclabs.dev/name"] != podTestNS ||
		pod1.Labels["devbox.scclabs.dev/custom"] != "kept" || pod1.Labels[LabelManagedBy] != ValueManagedBy {
		t.Fatalf("unexpected pod labels: %+v", pod1.Labels)
	}
	if _, leaked := pod1.Labels[podTestIgnoredKey]; leaked {
		t.Fatalf("unexpected unrelated label leaked to pod: %+v", pod1.Labels)
	}
	if pod1.Annotations["kueue.x-k8s.io/pod-group"] != "pg-1" || pod1.Annotations["workspace.scclabs.dev/quota"] != "q1" ||
		pod1.Annotations["devbox.scclabs.dev/note"] != "hello" {
		t.Fatalf("unexpected pod annotations: %+v", pod1.Annotations)
	}
	for _, forbidden := range []string{AnnotationAction, AnnotationRebase, podTestIgnoredKey} {
		if _, leaked := pod1.Annotations[forbidden]; leaked {
			t.Fatalf("annotation %q should not propagate to pod: %+v", forbidden, pod1.Annotations)
		}
	}

	// Mutating dynamic labels/annotations does not alter specHash.
	bMetaMutated := baseBox()
	bMetaMutated.Labels["kueue.x-k8s.io/queue-name"] = "spot"
	bMetaMutated.Annotations["workspace.scclabs.dev/quota"] = "q2"
	podMutated, err := r.buildPod(bMetaMutated, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod mutated metadata: %v", err)
	}
	if podMutated.Annotations[AnnotationSpecHash] != pod1.Annotations[AnnotationSpecHash] {
		t.Fatalf("specHash drifted on metadata mutation: %s vs %s", podMutated.Annotations[AnnotationSpecHash], pod1.Annotations[AnnotationSpecHash])
	}

	// Explicit persistWorkspace=false skips /workspace mount and changes specHash.
	f := false
	bOff := baseBox()
	bOff.Spec.RootDisk.PersistWorkspace = &f
	podOff, err := r.buildPod(bOff, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod persistWorkspace=false: %v", err)
	}
	for _, m := range podOff.Spec.Containers[0].VolumeMounts {
		if m.MountPath == WorkspaceMountPath {
			t.Fatalf("unexpected /workspace mount when persistWorkspace=false: %+v", m)
		}
	}
	if podOff.Annotations[AnnotationSpecHash] == pod1.Annotations[AnnotationSpecHash] {
		t.Fatal("specHash must change when persistWorkspace toggles")
	}

	// User volume targeting /workspace overrides automatic subPath mount.
	bVol := baseBox()
	bVol.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
		Name:                  "user-ws",
		MountPath:             "/workspace/",
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "custom-pvc"},
	}}
	podVol, err := r.buildPod(bVol, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod custom /workspace volume: %v", err)
	}
	for _, m := range podVol.Spec.Containers[0].VolumeMounts {
		if m.Name == RootDiskVolumeName && m.SubPath == WorkspaceSubPath {
			t.Fatalf("unexpected rootdisk /workspace subPath mount when user volume targets /workspace: %+v", m)
		}
	}
}
