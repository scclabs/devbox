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
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testPodDigest   = "sha256:abc"
	testShell       = "/bin/bash"
	testSleep       = "sleep"
	testInfinity    = "infinity"
	testPython      = "python"
	testTrainScript = "train.py"
	testNvidiaEP    = "/opt/nvidia/nvidia_entrypoint.sh"
	testUbuntuImage = "ubuntu:24.04"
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
			info:     ImageInfo{Entrypoint: []string{"/entry.sh"}, Cmd: []string{testPython, testTrainScript}},
			expected: []string{"/entry.sh", testPython, "train.py"},
		},
		{
			name:     "an explicit spec command wins over the image",
			command:  []string{testPython, "-m", testHTTPServerModule},
			args:     []string{"8080"},
			info:     ImageInfo{Cmd: []string{testShell}},
			expected: []string{testPython, "-m", testHTTPServerModule, "8080"},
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

func TestRootDiskMountsAndMetadataPropagation(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devpilot scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	r := &DevBoxReconciler{
		Scheme: scheme,
		Config: Config{
			AllowedPodLabels: []string{LabelKueueQueueName, LabelKueuePriorityClass},
		},
	}

	const (
		podTestNS           = "team-a"
		podTestIgnoredKey   = "unrelated.example.com/ignored"
		podTestWorkspace    = "/workspace"
		podTestWorkspaceKey = "workspace.scclabs.dev/name"
	)

	baseBox := func() *devpilotv1alpha1.DevBox {
		return &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "box-meta",
				Namespace: podTestNS,
				Labels: map[string]string{
					LabelKueueQueueName:                      "ondemand",
					LabelKueuePriorityClass:                  "standard",
					"kueue.x-k8s.io/workload-priority-class": "forged-high",
					podTestWorkspaceKey:                      podTestNS,
					"devbox.scclabs.dev/custom":              "drop-unlisted",
					podTestIgnoredKey:                        "drop",
					LabelManagedBy:                           "spoofed",
				},
				Annotations: map[string]string{
					AnnotationLastActive:          "2026-01-01T00:00:00Z",
					"kueue.x-k8s.io/pod-group":    "pg-1",
					"workspace.scclabs.dev/quota": "q1",
					"devbox.scclabs.dev/note":     "hello",
					podTestIgnoredKey:             "drop",
				},
			},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image: testUbuntuImage,
				RootDisk: devpilotv1alpha1.RootDiskSpec{
					Size:             apiresource.MustParse("20Gi"),
					StorageClassName: testStorageClassNVMe,
				},
			},
		}
	}

	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "box-meta-rootdisk"}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}

	// The root disk is only mounted at its own path: /workspace is part of the
	// OverlayFS root like any other directory, never a rootdisk subPath mount.
	b1 := baseBox()
	pod1, err := r.buildPod(t.Context(), b1, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod default: %v", err)
	}
	mounts1 := pod1.Spec.Containers[0].VolumeMounts
	for _, m := range mounts1 {
		if m.Name == RootDiskVolumeName && (m.MountPath != RootDiskMountPath || m.SubPath != "") {
			t.Fatalf("unexpected extra rootdisk mount %+v", m)
		}
	}
	if slices.ContainsFunc(mounts1, func(m corev1.VolumeMount) bool { return m.MountPath == podTestWorkspace }) {
		t.Fatalf("unexpected /workspace mount by default, got %+v", mounts1)
	}
	// Label/annotation propagation enforces an explicit allowlist and drops unlisted keys.
	// workspace.scclabs.dev/name is NOT propagated by default (decoupled from workspace CRD).
	if pod1.Labels[LabelKueueQueueName] != "ondemand" || pod1.Labels[LabelKueuePriorityClass] != "standard" ||
		pod1.Labels[LabelManagedBy] != ValueManagedBy {
		t.Fatalf("unexpected pod labels: %+v", pod1.Labels)
	}
	for _, blocked := range []string{
		podTestWorkspaceKey,
		"kueue.x-k8s.io/workload-priority-class",
		"devbox.scclabs.dev/custom",
		podTestIgnoredKey,
	} {
		if _, leaked := pod1.Labels[blocked]; leaked {
			t.Fatalf("unlisted label %q leaked to pod: %+v", blocked, pod1.Labels)
		}
	}
	// With empty AllowedPodLabels (default), even Kueue labels must not propagate.
	defaultRec := &DevBoxReconciler{Scheme: scheme}
	podDefault, err := defaultRec.buildPod(t.Context(), b1, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod with default AllowedPodLabels: %v", err)
	}
	for _, blocked := range []string{LabelKueueQueueName, LabelKueuePriorityClass, podTestWorkspaceKey} {
		if _, leaked := podDefault.Labels[blocked]; leaked {
			t.Fatalf("default config leaked label %q to pod: %+v", blocked, podDefault.Labels)
		}
	}
	if pod1.Annotations[AnnotationLastActive] != "2026-01-01T00:00:00Z" {
		t.Fatalf("expected allowlisted annotation %q, got %+v", AnnotationLastActive, pod1.Annotations)
	}
	for _, blocked := range []string{"kueue.x-k8s.io/pod-group", "workspace.scclabs.dev/quota", "devbox.scclabs.dev/note", podTestIgnoredKey} {
		if _, leaked := pod1.Annotations[blocked]; leaked {
			t.Fatalf("unlisted annotation %q should not propagate to pod: %+v", blocked, pod1.Annotations)
		}
	}
	// CPU-only DevBox without instance-type webhook neutralizes image-baked NVIDIA_VISIBLE_DEVICES.
	if !slices.Contains(pod1.Spec.Containers[0].Env, corev1.EnvVar{Name: "NVIDIA_VISIBLE_DEVICES", Value: "void"}) {
		t.Fatalf("expected NVIDIA_VISIBLE_DEVICES=void on CPU-only pod, got %+v", pod1.Spec.Containers[0].Env)
	}

	// Mutating unrelated dynamic labels/annotations does not alter specHash.
	bMetaMutated := baseBox()
	bMetaMutated.Labels[LabelKueueQueueName] = testQueueSpot
	bMetaMutated.Annotations["workspace.scclabs.dev/quota"] = "q2"
	podMutated, err := r.buildPod(t.Context(), bMetaMutated, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod mutated metadata: %v", err)
	}
	if podMutated.Annotations[AnnotationSpecHash] != pod1.Annotations[AnnotationSpecHash] {
		t.Fatalf("specHash drifted on metadata mutation: %s vs %s", podMutated.Annotations[AnnotationSpecHash], pod1.Annotations[AnnotationSpecHash])
	}

	// A user volume is the only way to put a separate disk at /workspace.
	bVol := baseBox()
	bVol.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
		Name:                  "user-ws",
		MountPath:             podTestWorkspace,
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "custom-pvc"},
	}}
	podVol, err := r.buildPod(t.Context(), bVol, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod custom /workspace volume: %v", err)
	}
	var wsMounts []corev1.VolumeMount
	for _, m := range podVol.Spec.Containers[0].VolumeMounts {
		if m.MountPath == podTestWorkspace {
			wsMounts = append(wsMounts, m)
		}
	}
	if len(wsMounts) != 1 || wsMounts[0].Name != "user-ws" {
		t.Fatalf("expected only the user volume at /workspace, got %+v", wsMounts)
	}
}

func TestContainerResourcesAndInstanceTypePropagation(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devpilot scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	r := &DevBoxReconciler{
		Scheme: scheme,
		Config: Config{
			AllowedPodLabels: []string{LabelKueueQueueName, LabelKueuePriorityClass},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "box-res-rootdisk"}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}

	newBox := func() *devpilotv1alpha1.DevBox {
		return &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "box-res", Namespace: testNamespaceTeamA},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image: testUbuntuImage,
				RootDisk: devpilotv1alpha1.RootDiskSpec{
					Size:             apiresource.MustParse("20Gi"),
					StorageClassName: testStorageClassNVMe,
				},
			},
		}
	}

	// Empty spec.resources without instance-type annotation uses 4 CPU / 8Gi default.
	podDefault, err := r.buildPod(t.Context(), newBox(), pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod default: %v", err)
	}
	defRes := podDefault.Spec.Containers[0].Resources
	if defRes.Limits.Cpu().Cmp(apiresource.MustParse("4")) != 0 ||
		defRes.Limits.Memory().Cmp(apiresource.MustParse("8Gi")) != 0 ||
		defRes.Requests.Cpu().Cmp(apiresource.MustParse("4")) != 0 {
		t.Fatalf("unexpected default resources: %+v", defRes)
	}

	// Empty spec.resources with workspace.scclabs.dev/instance-type leaves container
	// resources empty for a Pod-level mutating webhook and changes specHash.
	bFlavor := newBox()
	bFlavor.Annotations = map[string]string{LabelInstanceType: testInstanceTypeA100}
	podFlavor, err := r.buildPod(t.Context(), bFlavor, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod instance-type annotation: %v", err)
	}
	if podFlavor.Annotations[AnnotationSpecHash] == podDefault.Annotations[AnnotationSpecHash] {
		t.Fatalf("expected specHash to change when %s changes", LabelInstanceType)
	}
	if len(podFlavor.Spec.Containers[0].Resources.Limits) != 0 || len(podFlavor.Spec.Containers[0].Resources.Requests) != 0 {
		t.Fatalf("expected empty container resources when %s is set and spec.resources is empty, got %+v",
			LabelInstanceType, podFlavor.Spec.Containers[0].Resources)
	}
	if podFlavor.Annotations[LabelInstanceType] != testInstanceTypeA100 {
		t.Fatalf("expected %s to propagate to pod annotations, got %+v", LabelInstanceType, podFlavor.Annotations)
	}

	// Standard resources.limits mirror to requests (Guaranteed QoS) and set RuntimeClass for GPU.
	bGPU := newBox()
	bGPU.Spec.Resources = corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    apiresource.MustParse("8"),
			corev1.ResourceMemory: apiresource.MustParse("32Gi"),
			GPUResourceName:       apiresource.MustParse("1"),
		},
	}
	podGPU, err := r.buildPod(t.Context(), bGPU, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod GPU limits: %v", err)
	}
	gpuRes := podGPU.Spec.Containers[0].Resources
	gpuQty := gpuRes.Requests[GPUResourceName]
	if gpuRes.Requests.Cpu().Cmp(apiresource.MustParse("8")) != 0 ||
		gpuRes.Requests.Memory().Cmp(apiresource.MustParse("32Gi")) != 0 ||
		gpuQty.Cmp(apiresource.MustParse("1")) != 0 {
		t.Fatalf("expected limits mirrored to requests, got %+v", gpuRes)
	}
	if podGPU.Spec.RuntimeClassName == nil || *podGPU.Spec.RuntimeClassName != testRuntimeNvidia {
		t.Fatalf("expected RuntimeClassName=%s for GPU pod, got %v", testRuntimeNvidia, podGPU.Spec.RuntimeClassName)
	}
}

func TestDockerConfigKeychainAndImagePullSecrets(t *testing.T) {
	const (
		customPullSecret = "custom-pull"
		regSecretName    = "workspace-registry"
		teamNS           = "team-a"
	)
	harborAuth := base64.StdEncoding.EncodeToString([]byte("robot$e2e:secret-1"))
	overrideAuth := base64.StdEncoding.EncodeToString([]byte("override-user:secret-2"))

	primarySecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: customPullSecret, Namespace: teamNS},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: fmt.Appendf(nil,
				`{"auths":{"https://cr.dev1.example.com:7443/v2/":{"auth":%q},"https://index.docker.io/v1/":{"username":"hubuser","password":"hubpass"}}}`,
				harborAuth),
		},
	}
	fallbackSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: regSecretName, Namespace: teamNS + "-build"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: fmt.Appendf(nil,
				`{"auths":{"cr.dev1.example.com:7443":{"auth":%q},"ghcr.io":{"username":"ghuser","password":"ghpass"}}}`,
				overrideAuth),
		},
	}
	legacySecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-pull", Namespace: teamNS},
		Data: map[string][]byte{
			corev1.DockerConfigKey: []byte(`{"internal.reg.local:5000":{"username":"leg","password":"pw"}}`),
		},
	}

	kc := dockerConfigKeychain(primarySecret, fallbackSecret, legacySecret)

	checkAuth := func(image, wantUser, wantPass string) {
		t.Helper()
		ref, err := name.ParseReference(image)
		if err != nil {
			t.Fatalf("parse ref %s: %v", image, err)
		}
		authenticator, err := kc.Resolve(ref.Context())
		if err != nil {
			t.Fatalf("resolve %s: %v", image, err)
		}
		authCfg, err := authenticator.Authorization()
		if err != nil {
			t.Fatalf("auth %s: %v", image, err)
		}
		if authCfg.Username != wantUser || authCfg.Password != wantPass {
			t.Fatalf("%s resolved (%q, %q), want (%q, %q)", image, authCfg.Username, authCfg.Password, wantUser, wantPass)
		}
	}
	checkAuth("cr.dev1.example.com:7443/team-a/dev:v1", "robot$e2e", "secret-1")
	checkAuth("ubuntu:24.04", "hubuser", "hubpass")
	checkAuth("ghcr.io/scclabs/dev:v1", "ghuser", "ghpass")
	checkAuth("internal.reg.local:5000/app:v1", "leg", "pw")

	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	nsRegistrySecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: regSecretName, Namespace: teamNS},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       primarySecret.Data,
	}
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(primarySecret, nsRegistrySecret, fallbackSecret).Build()
	rec := &DevBoxReconciler{
		Client: fc,
		Scheme: scheme,
		Config: Config{
			InitImage:            "init:test",
			RegistrySecret:       regSecretName,
			BuildNamespaceSuffix: "-build",
		},
	}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "priv-box", Namespace: teamNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:            "cr.dev1.example.com:7443/team-a/dev:v1",
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: customPullSecret}, {Name: customPullSecret}},
			RootDisk: devpilotv1alpha1.RootDiskSpec{
				Size:             apiresource.MustParse("20Gi"),
				StorageClassName: "block-nvme",
			},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "priv-box-rootdisk"}}
	info := ImageInfo{ImageRef: box.Spec.Image, Digest: "sha256:def"}

	pod, err := rec.buildPod(t.Context(), box, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod with pull secrets: %v", err)
	}
	wantPullSecrets := []corev1.LocalObjectReference{{Name: customPullSecret}, {Name: regSecretName}}
	if !slices.Equal(pod.Spec.ImagePullSecrets, wantPullSecrets) {
		t.Fatalf("pod.Spec.ImagePullSecrets = %+v, want %+v", pod.Spec.ImagePullSecrets, wantPullSecrets)
	}
	prepullPod, err := rec.buildPrepullPod(t.Context(), box, info)
	if err != nil {
		t.Fatalf("buildPrepullPod with pull secrets: %v", err)
	}
	if !slices.Equal(prepullPod.Spec.ImagePullSecrets, wantPullSecrets) {
		t.Fatalf("prepullPod.Spec.ImagePullSecrets = %+v, want %+v", prepullPod.Spec.ImagePullSecrets, wantPullSecrets)
	}

	resolvedKC := rec.imageKeychain(t.Context(), box)
	ref, _ := name.ParseReference("cr.dev1.example.com:7443/team-a/dev:v1")
	if auth, rErr := resolvedKC.Resolve(ref.Context()); rErr != nil || auth == authn.Anonymous {
		t.Fatalf("expected non-anonymous auth from imageKeychain, got (%v, %v)", auth, rErr)
	}

	// Changing spec.imagePullSecrets must change specHash.
	boxNoPull := box.DeepCopy()
	boxNoPull.Spec.ImagePullSecrets = nil
	podNoPull, err := rec.buildPod(t.Context(), boxNoPull, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod without spec.imagePullSecrets: %v", err)
	}
	if podNoPull.Annotations[AnnotationSpecHash] == pod.Annotations[AnnotationSpecHash] {
		t.Fatal("specHash must change when spec.imagePullSecrets changes")
	}
}

func TestBuildPodArgsShmSizeAndAffinity(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	rec := &DevBoxReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		Scheme: scheme,
		Config: Config{InitImage: "init:test"},
	}
	userAffinity := &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key:      testGPUNodeLabel,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"A100", "H100"},
					}},
				}},
			},
		},
	}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "ai-box", Namespace: testNamespaceTeamA},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:          testTplImage,
			Args:           []string{"--bind", "0.0.0.0", "8888"},
			ShmSizePercent: new(int32(25)),
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceMemory: apiresource.MustParse("64Gi"),
			}},
			Scheduling: devpilotv1alpha1.DevBoxScheduling{
				Affinity: userAffinity,
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			LastNodeName: "gpu-node-1",
		},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "ai-box-rootdisk"}}
	info := ImageInfo{
		ImageRef:   box.Spec.Image,
		Digest:     "sha256:ai123",
		Entrypoint: []string{"python3", "-m", "uvicorn"},
		Cmd:        []string{"app:main"},
	}

	pod, err := rec.buildPod(t.Context(), box, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod: %v", err)
	}
	// Args without Command should override CMD while preserving ENTRYPOINT.
	cmd := pod.Spec.Containers[0].Command
	wantTail := []string{"python3", "-m", "uvicorn", "--bind", "0.0.0.0", "8888"}
	if len(cmd) < len(wantTail) || !slices.Equal(cmd[len(cmd)-len(wantTail):], wantTail) {
		t.Fatalf("container command = %v, want tail %v", cmd, wantTail)
	}
	// ShmSizePercent of the memory limit becomes the /dev/shm SizeLimit.
	shm := apiresource.MustParse("16Gi")
	var shmVol *corev1.Volume
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == ShmVolumeName {
			shmVol = &pod.Spec.Volumes[i]
			break
		}
	}
	if shmVol == nil || shmVol.EmptyDir == nil || shmVol.EmptyDir.SizeLimit == nil || shmVol.EmptyDir.SizeLimit.Cmp(shm) != 0 {
		t.Fatalf("shm volume = %+v, want SizeLimit %s", shmVol, shm.String())
	}
	// User NodeAffinity should be preserved alongside sticky node preferred term.
	if pod.Spec.Affinity == nil || pod.Spec.Affinity.NodeAffinity == nil {
		t.Fatalf("expected merged NodeAffinity, got %+v", pod.Spec.Affinity)
	}
	if pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		t.Fatal("expected user RequiredDuringSchedulingIgnoredDuringExecution to be preserved")
	}
	if len(pod.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Fatalf("expected 1 sticky preferred term, got %d", len(pod.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution))
	}
}

// TestSpecHashStableForUnsetNewFields guards the operator upgrade path: a DevBox
// that sets neither spec.shmSizePercent nor spec.scheduling.affinity must hash exactly
// as it did before those fields existed, or every running pod is replaced.
func TestSpecHashStableForUnsetNewFields(t *testing.T) {
	box := &devpilotv1alpha1.DevBox{}
	box.Name = "hash-stable"
	box.Spec.Image = testDevBoxImage
	box.Spec.Command = []string{testSleep, testInfinity}
	info := ImageInfo{ImageRef: testDevBoxImage, Digest: testPodDigest}

	legacy := struct {
		Image        string
		Digest       string
		Entrypoint   []string
		Cmd          []string
		Command      []string
		Args         []string
		Env          []corev1.EnvVar
		PullSecrets  []corev1.LocalObjectReference
		Resources    corev1.ResourceRequirements
		InstanceType string
		Volumes      []devpilotv1alpha1.DevBoxVolume
		NodeSelect   map[string]string
		Zone         string
		Tolerations  []corev1.Toleration
		InitImage    string
		PVC          string
		SSH          bool
	}{
		Image:        info.ImageRef,
		Digest:       info.Digest,
		Command:      box.Spec.Command,
		InstanceType: instanceTypeHint(box),
		PVC:          "pvc",
		SSH:          sshEnabled(box),
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	want := hex.EncodeToString(sum[:8])

	got, err := specHash(box, "pvc", info)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("specHash changed for a DevBox without shmSizePercent/affinity: got %s, want %s", got, want)
	}

	box.Spec.ShmSizePercent = new(int32(80))
	withShm, err := specHash(box, "pvc", info)
	if err != nil {
		t.Fatal(err)
	}
	if withShm == want {
		t.Fatal("expected specHash to change when spec.shmSizePercent is set")
	}
}

func TestPodHostnameMatchesDevBoxName(t *testing.T) {
	const (
		boxName = "dev-jupyter"
		testNS  = "hostname-ns"
	)
	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	r := &DevBoxReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		Scheme: scheme,
		Config: Config{InitImage: "ghcr.io/scclabs/devbox-init:latest"},
	}

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: boxName, Namespace: testNS},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: boxName + "-rootdisk", Namespace: testNS}}
	pod, err := r.buildPod(t.Context(), box, pvc, ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}, false)
	if err != nil {
		t.Fatal(err)
	}
	if pod.Name != boxName {
		t.Fatalf("pod.Name = %q, want %q", pod.Name, boxName)
	}
	if pod.Spec.Hostname != boxName {
		t.Fatalf("pod.Spec.Hostname = %q, want %q", pod.Spec.Hostname, boxName)
	}

	for _, raw := range []string{"dev.with.dots", strings.Repeat("a", 80)} {
		got := podHostname(raw)
		if errs := validation.IsDNS1123Label(got); len(errs) != 0 {
			t.Fatalf("podHostname(%q) = %q is not a valid DNS-1123 label: %v", raw, got, errs)
		}
	}
}

func TestFindDevBoxPodLegacyAdoption(t *testing.T) {
	const (
		boxName    = "dev-jupyter"
		testNS     = "hostname-ns"
		legacyName = boxName + legacyPodSuffix
	)
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: boxName, Namespace: testNS},
		Status:     devpilotv1alpha1.DevBoxStatus{PodName: legacyName},
	}
	ownedLabels := map[string]string{LabelManagedBy: ValueManagedBy, LabelDevBoxName: boxName}
	legacyPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: legacyName, Namespace: testNS, Labels: ownedLabels}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacyPod).Build()

	got, err := findDevBoxPod(t.Context(), c, box)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Name != legacyName {
		t.Fatalf("expected legacy pod adoption, got %v", got)
	}

	canonicalPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: boxName, Namespace: testNS, Labels: ownedLabels}}
	if err := c.Create(t.Context(), canonicalPod); err != nil {
		t.Fatal(err)
	}
	got, err = findDevBoxPod(t.Context(), c, box)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Name != boxName {
		t.Fatalf("expected canonical pod preference, got %v", got)
	}

	// An unowned pod at the canonical name must be rejected rather than adopted.
	unownedBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: testForeignName, Namespace: testNS},
	}
	unownedPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: testForeignName, Namespace: testNS}}
	if err := c.Create(t.Context(), unownedPod); err != nil {
		t.Fatal(err)
	}
	if _, err := findDevBoxPod(t.Context(), c, unownedBox); !errors.Is(err, errResourceNotOwned) {
		t.Fatalf("expected errResourceNotOwned for unowned canonical pod, got %v", err)
	}
}

func TestShmSizingAndInitContainerResources(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add devpilot scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	r := &DevBoxReconciler{
		Scheme: scheme,
		Config: Config{
			AllowedPodLabels: []string{LabelKueueQueueName, LabelKueuePriorityClass},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "box-shm-rootdisk"}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}
	newBox := func() *devpilotv1alpha1.DevBox {
		return &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "box-shm", Namespace: "team-shm"},
			Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
		}
	}
	shmOf := func(pod *corev1.Pod) *corev1.EmptyDirVolumeSource {
		for _, v := range pod.Spec.Volumes {
			if v.Name == ShmVolumeName {
				return v.EmptyDir
			}
		}
		t.Fatalf("pod has no %s volume", ShmVolumeName)
		return nil
	}
	build := func(box *devpilotv1alpha1.DevBox) *corev1.Pod {
		pod, err := r.buildPod(t.Context(), box, pvc, info, false)
		if err != nil {
			t.Fatalf("buildPod: %v", err)
		}
		return pod
	}
	shmPercentAnnotation := func(pod *corev1.Pod) string {
		return pod.Annotations[devpilotv1alpha1.AnnotationOverlayShmSizePercent]
	}

	// Default 4 CPU / 8Gi: /dev/shm is capped at 4Gi, the init container
	// carries the same CPU/memory, and overlay-nri leaves the size alone.
	pod := build(newBox())
	if got := shmOf(pod).SizeLimit; got == nil || got.Cmp(apiresource.MustParse("4Gi")) != 0 {
		t.Fatalf("default shm sizeLimit = %v, want 4Gi", got)
	}
	initRes := pod.Spec.InitContainers[0].Resources
	if initRes.Limits.Memory().Cmp(apiresource.MustParse("8Gi")) != 0 || initRes.Limits.Cpu().Cmp(apiresource.MustParse("4")) != 0 ||
		initRes.Requests.Memory().Cmp(apiresource.MustParse("8Gi")) != 0 || initRes.Requests.Cpu().Cmp(apiresource.MustParse("4")) != 0 {
		t.Fatalf("init container resources = %+v, want the main container's 4 CPU / 8Gi", initRes)
	}
	if got := shmPercentAnnotation(pod); got != "" {
		t.Fatalf("unexpected %s=%q with a known memory limit", devpilotv1alpha1.AnnotationOverlayShmSizePercent, got)
	}
	if got := pod.Annotations[devpilotv1alpha1.AnnotationOverlayMount]; got != RootDiskMountPath {
		t.Fatalf("%s = %q, want %q", devpilotv1alpha1.AnnotationOverlayMount, got, RootDiskMountPath)
	}

	// GPUs are not copied onto the init container.
	bGPU := newBox()
	bGPU.Spec.Resources.Limits = corev1.ResourceList{
		corev1.ResourceMemory: apiresource.MustParse("100Gi"),
		GPUResourceName:       apiresource.MustParse("2"),
	}
	podGPU := build(bGPU)
	if _, ok := podGPU.Spec.InitContainers[0].Resources.Limits[GPUResourceName]; ok {
		t.Fatalf("init container must not request GPUs: %+v", podGPU.Spec.InitContainers[0].Resources)
	}
	if got := shmOf(podGPU).SizeLimit; got == nil || got.Value() != 50*(int64(1)<<30) {
		t.Fatalf("gpu shm sizeLimit = %v, want 50Gi", got)
	}

	// An explicit percentage scales the memory limit, up to all of it.
	bExplicit := newBox()
	bExplicit.Spec.ShmSizePercent = new(int32(100))
	podExplicit := build(bExplicit)
	if got := shmOf(podExplicit).SizeLimit; got == nil || got.Cmp(apiresource.MustParse("8Gi")) != 0 {
		t.Fatalf("explicit shm sizeLimit = %v, want 8Gi", got)
	}
	if got := shmPercentAnnotation(podExplicit); got != "" {
		t.Fatalf("unexpected %s=%q with a known memory limit", devpilotv1alpha1.AnnotationOverlayShmSizePercent, got)
	}

	// Webhook-injected flavor: memory is unknown here, so overlay-nri sizes it.
	// Also verify user-supplied overlay.nri.scclabs.dev/* annotations are never propagated.
	bFlavor := newBox()
	bFlavor.Annotations = map[string]string{
		LabelInstanceType:                       testInstanceTypeA100,
		devpilotv1alpha1.AnnotationOverlayReset: testBoolTrue,
		"overlay.nri.scclabs.dev/mount.evil":    "/etc",
	}
	podFlavor := build(bFlavor)
	if got := shmOf(podFlavor).SizeLimit; got != nil {
		t.Fatalf("flavor shm sizeLimit = %v, want nil", got)
	}
	if len(podFlavor.Spec.InitContainers[0].Resources.Limits) != 0 {
		t.Fatalf("flavor init container resources = %+v, want empty", podFlavor.Spec.InitContainers[0].Resources)
	}
	if got := shmPercentAnnotation(podFlavor); got != "50" {
		t.Fatalf("expected %s=50 for webhook-injected resources, got %q", devpilotv1alpha1.AnnotationOverlayShmSizePercent, got)
	}
	if _, leaked := podFlavor.Annotations[devpilotv1alpha1.AnnotationOverlayReset]; leaked {
		t.Fatalf("user-supplied %s must not propagate to pod", devpilotv1alpha1.AnnotationOverlayReset)
	}
	if _, leaked := podFlavor.Annotations["overlay.nri.scclabs.dev/mount.evil"]; leaked {
		t.Fatalf("user-supplied overlay.nri.scclabs.dev/* annotation must not propagate to pod")
	}
	bFlavor.Spec.ShmSizePercent = new(int32(80))
	if podFlavor = build(bFlavor); shmPercentAnnotation(podFlavor) != "80" || shmOf(podFlavor).SizeLimit != nil {
		t.Fatalf("expected %s=80 and no sizeLimit, got %q", devpilotv1alpha1.AnnotationOverlayShmSizePercent, shmPercentAnnotation(podFlavor))
	}
}

// TestInstanceTypeHintPrefersLabel keeps the hashed flavor in line with the
// workspace Pod webhook, which reads the label before the annotation.
func TestInstanceTypeHintPrefersLabel(t *testing.T) {
	box := &devpilotv1alpha1.DevBox{ObjectMeta: metav1.ObjectMeta{
		Labels:      map[string]string{LabelInstanceType: "from-label"},
		Annotations: map[string]string{LabelInstanceType: "from-annotation"},
	}}
	if got := instanceTypeHint(box); got != "from-label" {
		t.Fatalf("instanceTypeHint() = %q, want from-label", got)
	}
	box.Labels = nil
	if got := instanceTypeHint(box); got != "from-annotation" {
		t.Fatalf("instanceTypeHint() = %q, want from-annotation", got)
	}
}

func TestPodSecurityContextPingGroupRange(t *testing.T) {
	t.Parallel()

	defaultSC := podSecurityContext(Config{})
	if len(defaultSC.Sysctls) != 1 ||
		defaultSC.Sysctls[0].Name != PingGroupRangeSysctl ||
		defaultSC.Sysctls[0].Value != DefaultPingGroupRange {
		t.Fatalf("default Sysctls = %+v, want %s=%s", defaultSC.Sysctls, PingGroupRangeSysctl, DefaultPingGroupRange)
	}

	rootOnly := testRootOnlyPingGroupRange
	narrowSC := podSecurityContext(Config{PingGroupRange: &rootOnly})
	if len(narrowSC.Sysctls) != 1 ||
		narrowSC.Sysctls[0].Name != PingGroupRangeSysctl ||
		narrowSC.Sysctls[0].Value != rootOnly {
		t.Fatalf("narrow Sysctls = %+v, want %s=%s", narrowSC.Sysctls, PingGroupRangeSysctl, rootOnly)
	}

	disabled := ""
	disabledSC := podSecurityContext(Config{PingGroupRange: &disabled})
	if len(disabledSC.Sysctls) != 0 {
		t.Fatalf("disabled Sysctls = %+v, want empty", disabledSC.Sysctls)
	}

	sentinel := DisablePingGroupRange
	sentinelSC := podSecurityContext(Config{PingGroupRange: &sentinel})
	if len(sentinelSC.Sysctls) != 1 ||
		sentinelSC.Sysctls[0].Name != PingGroupRangeSysctl ||
		sentinelSC.Sysctls[0].Value != DisablePingGroupRange {
		t.Fatalf("sentinel Sysctls = %+v, want %s=%s", sentinelSC.Sysctls, PingGroupRangeSysctl, DisablePingGroupRange)
	}

	malformed := "invalid"
	if malformedSC := podSecurityContext(Config{PingGroupRange: &malformed}); len(malformedSC.Sysctls) != 0 {
		t.Fatalf("malformed Sysctls = %+v, want empty fail-safe", malformedSC.Sysctls)
	}

	// Changing PingGroupRange must not alter AnnotationSpecHash so operator
	// upgrades or sysctl tightening never mass-evict running DevBox pods.
	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const testPodNamespace = "default"
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "ping-hash", Namespace: testPodNamespace},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "ping-hash-rootdisk", Namespace: testPodNamespace}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}

	rDefault := &DevBoxReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		Scheme: scheme,
		Config: Config{InitImage: testInitImage},
	}
	podDefault, err := rDefault.buildPod(t.Context(), box, pvc, info, false)
	if err != nil {
		t.Fatal(err)
	}
	rDisabled := &DevBoxReconciler{
		Client: rDefault.Client,
		Scheme: scheme,
		Config: Config{InitImage: testInitImage, PingGroupRange: &disabled},
	}
	podDisabled, err := rDisabled.buildPod(t.Context(), box, pvc, info, false)
	if err != nil {
		t.Fatal(err)
	}
	if podDefault.Annotations[AnnotationSpecHash] != podDisabled.Annotations[AnnotationSpecHash] {
		t.Fatalf("specHash changed across PingGroupRange update: %s vs %s",
			podDefault.Annotations[AnnotationSpecHash], podDisabled.Annotations[AnnotationSpecHash])
	}
}

func TestBuildPodDockerIntegrationAndSpecHashInvariance(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const testDockerNS = "ns-docker"
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "docker-box-rootdisk", Namespace: testDockerNS}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}

	plainBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "docker-box", Namespace: testDockerNS},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
	}
	falseDockerBox := plainBox.DeepCopy()
	falseDockerBox.Spec.Docker = &devpilotv1alpha1.DockerSpec{Enabled: false}

	rDisabled := &DevBoxReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		Scheme: scheme,
		Config: Config{InitImage: testInitImage},
	}
	podPlain, err := rDisabled.buildPod(t.Context(), plainBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(plain) error = %v", err)
	}
	podFalse, err := rDisabled.buildPod(t.Context(), falseDockerBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(docker.enabled=false) error = %v", err)
	}
	if podPlain.Annotations[AnnotationSpecHash] != podFalse.Annotations[AnnotationSpecHash] {
		t.Fatalf("specHash changed between nil and false DockerSpec: %s vs %s",
			podPlain.Annotations[AnnotationSpecHash], podFalse.Annotations[AnnotationSpecHash])
	}
	if _, has := podPlain.Annotations[devpilotv1alpha1.AnnotationDockerMount]; has {
		t.Fatalf("unexpected docker mount annotation on non-Docker pod: %v", podPlain.Annotations)
	}

	dockerBox := plainBox.DeepCopy()
	dockerBox.Spec.Docker = &devpilotv1alpha1.DockerSpec{Enabled: true}
	dockerBox.Spec.NodeSelector = map[string]string{testTplLabelGPU: testGPUModelVal}

	if _, err := rDisabled.buildPod(t.Context(), dockerBox, pvc, info, false); err == nil {
		t.Fatal("buildPod(docker.enabled=true) succeeded with EnableDocker=false, want error")
	}

	rEnabled := &DevBoxReconciler{
		Client: rDisabled.Client,
		Scheme: scheme,
		Config: Config{
			InitImage:          testInitImage,
			EnableDocker:       true,
			DockerStorageLimit: "60Gi",
			DockerNodeSelector: map[string]string{testDockerLabelKey: testDockerLabelVal},
		},
	}
	// Plain DevBox hash must remain identical even when operator enables Docker globally.
	podPlainWhenEnabled, err := rEnabled.buildPod(t.Context(), plainBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(plain with EnableDocker=true) error = %v", err)
	}
	if podPlain.Annotations[AnnotationSpecHash] != podPlainWhenEnabled.Annotations[AnnotationSpecHash] {
		t.Fatalf("plain DevBox specHash changed when EnableDocker flipped on: %s vs %s",
			podPlain.Annotations[AnnotationSpecHash], podPlainWhenEnabled.Annotations[AnnotationSpecHash])
	}

	podDocker, err := rEnabled.buildPod(t.Context(), dockerBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(docker.enabled=true) error = %v", err)
	}
	if got := podDocker.Annotations[devpilotv1alpha1.AnnotationDockerMount]; got != DockerMountPath {
		t.Fatalf("AnnotationDockerMount = %q, want %q", got, DockerMountPath)
	}
	if got := podDocker.Annotations[devpilotv1alpha1.AnnotationDockerStorageLimit]; got != "60Gi" {
		t.Fatalf("AnnotationDockerStorageLimit = %q, want 60Gi", got)
	}
	if !slices.Contains(podDocker.Spec.Containers[0].Command, "--docker") {
		t.Fatalf("devbox container command %v missing --docker", podDocker.Spec.Containers[0].Command)
	}
	if podDocker.Spec.NodeSelector[testDockerLabelKey] != testDockerLabelVal || podDocker.Spec.NodeSelector[testTplLabelGPU] != testGPUModelVal {
		t.Fatalf("pod NodeSelector = %v, want merged docker + spec selectors", podDocker.Spec.NodeSelector)
	}
	sc := podDocker.Spec.Containers[0].SecurityContext
	if sc == nil || (sc.Privileged != nil && *sc.Privileged) || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Fatalf("Docker-enabled DevBox must stay unprivileged, got %+v", sc)
	}
	if podDocker.Spec.SecurityContext == nil || podDocker.Spec.SecurityContext.SeccompProfile == nil ||
		podDocker.Spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("Docker-enabled DevBox must keep RuntimeDefault seccomp, got %+v", podDocker.Spec.SecurityContext)
	}

	prepullPod, err := rEnabled.buildPrepullPod(t.Context(), dockerBox, info)
	if err != nil {
		t.Fatalf("buildPrepullPod() error = %v", err)
	}
	if prepullPod.Spec.NodeSelector[testDockerLabelKey] != testDockerLabelVal {
		t.Fatalf("prepull Pod NodeSelector = %v, missing DockerNodeSelector", prepullPod.Spec.NodeSelector)
	}
}

func TestBuildPodPersistentDockerDataDisk(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const testDockerNS = "ns-docker-persist"
	scName := testStorageClassNVMe
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "docker-box-rootdisk", Namespace: testDockerNS},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &scName},
	}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}
	rEnabled := &DevBoxReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		Scheme: scheme,
		Config: Config{InitImage: testInitImage, EnableDocker: true, DockerStorageLimit: "70Gi"},
	}

	ephemeralBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "docker-box", Namespace: testDockerNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:  testUbuntuImage,
			Docker: &devpilotv1alpha1.DockerSpec{Enabled: true},
		},
	}
	podEphemeral, err := rEnabled.buildPod(t.Context(), ephemeralBox, pvc, info, false)
	if err != nil {
		t.Fatal(err)
	}

	persistBox := ephemeralBox.DeepCopy()
	persistBox.Spec.Docker.DataDisk = &devpilotv1alpha1.DockerDiskSpec{
		Size: apiresource.MustParse("30Gi"),
	}
	dockerClaim, err := rEnabled.ensureDockerDisk(t.Context(), persistBox, pvc)
	if err != nil {
		t.Fatalf("ensureDockerDisk(create) error = %v", err)
	}
	if dockerClaim.Name != "docker-box-docker" || dockerClaim.Spec.StorageClassName == nil || *dockerClaim.Spec.StorageClassName != scName {
		t.Fatalf("unexpected Docker claim: %+v", dockerClaim)
	}
	persistBox.Spec.Docker.DataDisk.Size = apiresource.MustParse("45Gi")
	grownClaim, err := rEnabled.ensureDockerDisk(t.Context(), persistBox, pvc)
	if err != nil {
		t.Fatalf("ensureDockerDisk(grow) error = %v", err)
	}
	if got := grownClaim.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(apiresource.MustParse("45Gi")) != 0 {
		t.Fatalf("grown Docker claim size = %s, want 45Gi", got.String())
	}

	podPersist, err := rEnabled.buildPod(t.Context(), persistBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(persistent docker) error = %v", err)
	}
	if got := podPersist.Annotations[devpilotv1alpha1.AnnotationDockerDataMount]; got != DockerDataMountPath {
		t.Fatalf("AnnotationDockerDataMount = %q, want %q", got, DockerDataMountPath)
	}
	if _, hasLimit := podPersist.Annotations[devpilotv1alpha1.AnnotationDockerStorageLimit]; hasLimit {
		t.Fatalf("persistent Docker Pod must not set storage-limit annotation: %v", podPersist.Annotations)
	}
	if podPersist.Annotations[AnnotationSpecHash] == podEphemeral.Annotations[AnnotationSpecHash] {
		t.Fatal("enabling docker.dataDisk must change specHash so Pod mounts the persistent PVC")
	}
	if !slices.ContainsFunc(podPersist.Spec.Volumes, func(v corev1.Volume) bool {
		return v.Name == DockerDiskVolumeName && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == "docker-box-docker"
	}) {
		t.Fatalf("missing %s volume in %+v", DockerDiskVolumeName, podPersist.Spec.Volumes)
	}
	if !slices.ContainsFunc(podPersist.Spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.Name == DockerDiskVolumeName && m.MountPath == DockerDataMountPath
	}) {
		t.Fatalf("missing %s mount in %+v", DockerDataMountPath, podPersist.Spec.Containers[0].VolumeMounts)
	}
}

func newPodTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add devbox scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := snapshotv1.AddToScheme(s); err != nil {
		t.Fatalf("add snapshot scheme: %v", err)
	}
	return s
}

func TestBuildPodVolumesConfigMapEmptyDirAndSubPath(t *testing.T) {
	t.Parallel()

	const (
		cfgVolName     = "cfg"
		scratchVolName = "scratch"
		weightsVolName = "weights"
		cfgSubPath     = "conf/app.yaml"
		weightsSubPath = "models/llama"
	)

	s := newPodTestScheme(t)
	r := &DevBoxReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).Build(),
		Scheme: s,
		Config: Config{InitImage: testInitImage},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "vol-box-rootdisk", Namespace: "team-v"}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}
	scratchCap := apiresource.MustParse("4Gi")

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-box", Namespace: "team-v"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Volumes: []devpilotv1alpha1.DevBoxVolume{
				{
					Name:      cfgVolName,
					MountPath: "/etc/app/app.yaml",
					SubPath:   cfgSubPath,
					ReadOnly:  false, // ConfigMap must always be mounted ReadOnly.
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
					},
				},
				{
					Name:      scratchVolName,
					MountPath: CommitScratchMount,
					EmptyDir:  &corev1.EmptyDirVolumeSource{SizeLimit: &scratchCap},
				},
				{
					Name:                  weightsVolName,
					MountPath:             "/models/llama",
					SubPath:               weightsSubPath,
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared-models"},
				},
			},
		},
	}

	pod, err := r.buildPod(t.Context(), box, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod() error = %v", err)
	}
	volsByName := map[string]corev1.Volume{}
	for _, v := range pod.Spec.Volumes {
		volsByName[v.Name] = v
	}
	if cmVol, ok := volsByName[cfgVolName]; !ok || cmVol.ConfigMap == nil || cmVol.ConfigMap.Name != "app-config" {
		t.Fatalf("missing ConfigMap volume: %+v", volsByName[cfgVolName])
	}
	if edVol, ok := volsByName[scratchVolName]; !ok || edVol.EmptyDir == nil || edVol.EmptyDir.SizeLimit == nil || edVol.EmptyDir.SizeLimit.Cmp(scratchCap) != 0 {
		t.Fatalf("missing EmptyDir volume: %+v", volsByName[scratchVolName])
	}

	mountsByName := map[string]corev1.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		mountsByName[m.Name] = m
	}
	if m := mountsByName[cfgVolName]; !m.ReadOnly || m.SubPath != cfgSubPath || m.MountPath != "/etc/app/app.yaml" {
		t.Fatalf("ConfigMap mount = %+v, want ReadOnly=true SubPath=%s", m, cfgSubPath)
	}
	if m := mountsByName[scratchVolName]; m.ReadOnly || m.SubPath != "" || m.MountPath != CommitScratchMount {
		t.Fatalf("EmptyDir mount = %+v, want writable /scratch", m)
	}
	if m := mountsByName[weightsVolName]; m.SubPath != weightsSubPath {
		t.Fatalf("PVC mount = %+v, want SubPath=%s", m, weightsSubPath)
	}

	// Unsafe subPath values must be rejected.
	for _, bad := range []string{"../escape", "/abs/path", "a//b", "a/./b", "trail/"} {
		badBox := box.DeepCopy()
		badBox.Spec.Volumes[0].SubPath = bad
		if _, buildErr := r.buildPod(t.Context(), badBox, pvc, info, false); buildErr == nil {
			t.Fatalf("buildPod() accepted invalid subPath %q", bad)
		}
	}
}

func TestBuildPodEnvFromValidationAndInjection(t *testing.T) {
	t.Parallel()

	s := newPodTestScheme(t)
	const (
		envNS          = "team-env"
		userSecretName = "app-secrets"
	)
	managedSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "labeled-managed",
			Namespace: envNS,
			Labels:    map[string]string{LabelManagedBy: ValueManagedBy},
		},
	}
	userSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: userSecretName, Namespace: envNS},
	}
	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(managedSec, userSec).Build()
	r := &DevBoxReconciler{
		Client: fc,
		Scheme: s,
		Config: Config{InitImage: testInitImage, RegistrySecret: "custom-reg-pull"},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "env-box-rootdisk", Namespace: envNS}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "env-box", Namespace: envNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			EnvFrom: []corev1.EnvFromSource{
				{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-cfg"}}},
				{Prefix: "APP_", SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: userSecretName}}},
			},
		},
	}
	pod, err := r.buildPod(t.Context(), box, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(valid envFrom) error = %v", err)
	}
	if len(pod.Spec.Containers[0].EnvFrom) != 2 || pod.Spec.Containers[0].EnvFrom[1].Prefix != "APP_" {
		t.Fatalf("unexpected container EnvFrom: %+v", pod.Spec.Containers[0].EnvFrom)
	}

	forbiddenSecrets := []string{"other-hostkey", "team-registry", "custom-reg-pull", "labeled-managed"}
	for _, secName := range forbiddenSecrets {
		badBox := box.DeepCopy()
		badBox.Spec.EnvFrom = []corev1.EnvFromSource{
			{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: secName}}},
		}
		if _, buildErr := r.buildPod(t.Context(), badBox, pvc, info, false); buildErr == nil {
			t.Fatalf("buildPod() accepted managed envFrom secret %q", secName)
		}
	}

	for _, prefix := range []string{"DEVBOX_", "NVIDIA_", "LD_"} {
		badBox := box.DeepCopy()
		badBox.Spec.EnvFrom = []corev1.EnvFromSource{
			{Prefix: prefix, ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-cfg"}}},
		}
		if _, buildErr := r.buildPod(t.Context(), badBox, pvc, info, false); buildErr == nil {
			t.Fatalf("buildPod() accepted reserved envFrom prefix %q", prefix)
		}
	}

	// spec.env[].valueFrom.secretKeyRef must enforce the same managed Secret barrier.
	validEnvBox := box.DeepCopy()
	validEnvBox.Spec.Env = []corev1.EnvVar{
		{
			Name: "APP_TOKEN",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: userSecretName},
					Key:                  "token",
				},
			},
		},
	}
	if _, buildErr := r.buildPod(t.Context(), validEnvBox, pvc, info, false); buildErr != nil {
		t.Fatalf("buildPod(valid env secretKeyRef) error = %v", buildErr)
	}
	for _, secName := range forbiddenSecrets {
		badBox := box.DeepCopy()
		badBox.Spec.Env = []corev1.EnvVar{
			{
				Name: "STOLEN",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: secName},
						Key:                  "key",
					},
				},
			},
		}
		if _, buildErr := r.buildPod(t.Context(), badBox, pvc, info, false); buildErr == nil {
			t.Fatalf("buildPod() accepted managed env secretKeyRef %q", secName)
		}
	}
}

func TestBuildPodEffectiveSecurityValidation(t *testing.T) {
	t.Parallel()

	s := newPodTestScheme(t)
	r := &DevBoxReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).Build(),
		Scheme: s,
		Config: Config{InitImage: testInitImage},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "guard-box-rootdisk", Namespace: "team-guard"}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}

	baseBox := func() *devpilotv1alpha1.DevBox {
		return &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "guard-box", Namespace: "team-guard"},
			Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
		}
	}

	cases := []struct {
		name   string
		mutate func(*devpilotv1alpha1.DevBox)
	}{
		{
			name: "forbidden DEVBOX env",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.Env = []corev1.EnvVar{{Name: "DEVBOX_OVERRIDE", Value: "1"}}
			},
		},
		{
			name: "forbidden NVIDIA env",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.Env = []corev1.EnvVar{{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: "all"}}
			},
		},
		{
			name: "forbidden LD_PRELOAD env",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.Env = []corev1.EnvVar{{Name: "LD_PRELOAD", Value: "/evil.so"}}
			},
		},
		{
			name: "wildcard exists toleration",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
			},
		},
		{
			name: "control-plane toleration",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.Tolerations = []corev1.Toleration{{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists}}
			},
		},
		{
			name: "volume shadowing operator mount",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name: "shadow", MountPath: "/run", EmptyDir: &corev1.EmptyDirVolumeSource{},
				}}
			},
		},
		{
			name: "volume under proc",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{{
					Name: "proc-vol", MountPath: "/proc/custom", EmptyDir: &corev1.EmptyDirVolumeSource{},
				}}
			},
		},
		{
			name: "duplicate volume mountPath",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.Volumes = []devpilotv1alpha1.DevBoxVolume{
					{Name: "v1", MountPath: "/data", EmptyDir: &corev1.EmptyDirVolumeSource{}},
					{Name: "v2", MountPath: "/data", EmptyDir: &corev1.EmptyDirVolumeSource{}},
				}
			},
		},
		{
			name: "non-loopback readinessProbe host",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
					HTTPGet: &corev1.HTTPGetAction{Host: "192.0.2.10", Path: "/", Port: intstr.FromInt32(80)},
				}
			},
		},
		{
			name: "non-loopback startupProbe host",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.StartupProbe = &devpilotv1alpha1.DevBoxProbe{
					TCPSocket: &corev1.TCPSocketAction{Host: "10.0.0.1", Port: intstr.FromInt32(8080)},
				}
			},
		},
		{
			name: "port 22 collision with SSH",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{testUserKey}}
				b.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{Name: "alt", Port: SSHPort}}
			},
		},
		{
			name: "reserved ssh port name",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{{Name: SSHServicePortName, Port: 2222}}
			},
		},
		{
			name: "duplicate access port number",
			mutate: func(b *devpilotv1alpha1.DevBox) {
				b.Spec.Access.Ports = []devpilotv1alpha1.DevBoxPort{
					{Name: testTplPortWeb, Port: 8080},
					{Name: testPortAPI, Port: 8080},
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := baseBox()
			tc.mutate(b)
			if _, err := r.buildPod(t.Context(), b, pvc, info, false); err == nil {
				t.Fatalf("buildPod(%s) succeeded, want validation error", tc.name)
			}
		})
	}
}

func TestBuildPodWorkingDirSecurityLifecycleAndSSHExtensions(t *testing.T) {
	t.Parallel()

	const workDir = "/workspace/app"

	s := newPodTestScheme(t)
	r := &DevBoxReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).Build(),
		Scheme: s,
		Config: Config{InitImage: testInitImage},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "sec-box-rootdisk", Namespace: "team-s"}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "sec-box", Namespace: "team-s"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:      testUbuntuImage,
			WorkingDir: workDir,
			Security: &devpilotv1alpha1.DevBoxSecurity{
				RunAsUser:          new(int64(1000)),
				RunAsGroup:         new(int64(1001)),
				FSGroup:            new(int64(2000)),
				SupplementalGroups: []int64{100, 200},
			},
			Lifecycle: devpilotv1alpha1.DevBoxLifecycle{
				PostCreateCommand: []string{testShPath, "-c", "touch /tmp/created"},
				PostStartCommand:  []string{testShPath, "-c", "echo started"},
			},
			Access: devpilotv1alpha1.DevBoxAccess{
				SSH: &devpilotv1alpha1.SSHAccess{
					AuthorizedKeys:             []string{testUserKey},
					Shell:                      testTplShellZsh,
					AllowAgentForwarding:       true,
					AllowReversePortForwarding: true,
				},
			},
		},
	}

	pod, err := r.buildPod(t.Context(), box, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod() error = %v", err)
	}

	if pod.Spec.SecurityContext.FSGroup == nil || *pod.Spec.SecurityContext.FSGroup != 2000 {
		t.Fatalf("Pod FSGroup = %v, want 2000", pod.Spec.SecurityContext.FSGroup)
	}
	if !slices.Equal(pod.Spec.SecurityContext.SupplementalGroups, []int64{100, 200}) {
		t.Fatalf("Pod SupplementalGroups = %v, want [100 200]", pod.Spec.SecurityContext.SupplementalGroups)
	}

	main := pod.Spec.Containers[0]
	if main.WorkingDir != workDir {
		t.Fatalf("main.WorkingDir = %q, want %s", main.WorkingDir, workDir)
	}
	if main.SecurityContext == nil || main.SecurityContext.RunAsUser == nil || *main.SecurityContext.RunAsUser != 0 {
		t.Fatalf("container RunAsUser must stay 0 for SSH :22 & hostkey, got %+v", main.SecurityContext)
	}

	sepIdx := slices.Index(main.Command, "--")
	if sepIdx < 0 {
		t.Fatalf("command missing '--' separator: %v", main.Command)
	}
	flags := main.Command[:sepIdx]
	for _, wantFlag := range []string{
		"--workdir=" + workDir,
		"--run-as-user=1000",
		"--run-as-group=1001",
		"--supplemental-groups=100,200,2000",
		`--post-create-cmd=["/bin/sh","-c","touch /tmp/created"]`,
		`--post-start-cmd=["/bin/sh","-c","echo started"]`,
		"--ssh-shell=/bin/zsh",
		"--ssh-allow-agent-forwarding",
		"--ssh-allow-reverse-port-forwarding",
	} {
		if !slices.Contains(flags, wantFlag) {
			t.Fatalf("devbox-init flags %v missing %q", flags, wantFlag)
		}
	}

	// FSGroup alone still passes --supplemental-groups=<fsGroup> to devbox-init.
	fsOnly := box.DeepCopy()
	fsOnly.Spec.Security = &devpilotv1alpha1.DevBoxSecurity{
		RunAsUser: new(int64(1000)),
		FSGroup:   new(int64(2000)),
	}
	podFSOnly, err := r.buildPod(t.Context(), fsOnly, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(fsGroup only) error = %v", err)
	}
	if !slices.Contains(podFSOnly.Spec.Containers[0].Command, "--supplemental-groups=2000") {
		t.Fatalf("FSGroup-only command %v missing --supplemental-groups=2000", podFSOnly.Spec.Containers[0].Command)
	}

	// Duplicate FSGroup already listed in SupplementalGroups is not emitted twice.
	dedup := box.DeepCopy()
	dedup.Spec.Security = &devpilotv1alpha1.DevBoxSecurity{
		FSGroup:            new(int64(200)),
		SupplementalGroups: []int64{100, 200},
	}
	podDedup, err := r.buildPod(t.Context(), dedup, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(dedup fsGroup) error = %v", err)
	}
	if !slices.Contains(podDedup.Spec.Containers[0].Command, "--supplemental-groups=100,200") {
		t.Fatalf("dedup FSGroup command %v missing --supplemental-groups=100,200", podDedup.Spec.Containers[0].Command)
	}
}

func TestBuildPodProbesAndAutoSSHReadinessProbe(t *testing.T) {
	t.Parallel()

	s := newPodTestScheme(t)
	r := &DevBoxReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).Build(),
		Scheme: s,
		Config: Config{InitImage: testInitImage},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "probe-box-rootdisk", Namespace: "team-p"}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}

	// Plain box without SSH or probes has nil ReadinessProbe & StartupProbe.
	plain := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "probe-box", Namespace: "team-p"},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
	}
	podPlain, err := r.buildPod(t.Context(), plain, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(plain) error = %v", err)
	}
	if podPlain.Spec.Containers[0].ReadinessProbe != nil || podPlain.Spec.Containers[0].StartupProbe != nil {
		t.Fatalf("expected nil probes on plain DevBox, got readiness=%+v startup=%+v",
			podPlain.Spec.Containers[0].ReadinessProbe, podPlain.Spec.Containers[0].StartupProbe)
	}

	// SSH enabled without explicit ReadinessProbe automatically attaches TCP :22 probe.
	sshBox := plain.DeepCopy()
	sshBox.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{testUserKey}}
	podSSH, err := r.buildPod(t.Context(), sshBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(ssh) error = %v", err)
	}
	rp := podSSH.Spec.Containers[0].ReadinessProbe
	if rp == nil || rp.TCPSocket == nil || rp.TCPSocket.Port != intstr.FromInt32(SSHPort) ||
		rp.InitialDelaySeconds != 1 || rp.PeriodSeconds != 3 || rp.TimeoutSeconds != 2 || rp.FailureThreshold != 3 {
		t.Fatalf("auto SSH ReadinessProbe = %+v, want TCP :22 (1/3/2/3)", rp)
	}

	// Explicit ReadinessProbe and StartupProbe override defaults.
	customBox := sshBox.DeepCopy()
	customBox.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{
		HTTPGet:             &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)},
		InitialDelaySeconds: 5,
		PeriodSeconds:       10,
		TimeoutSeconds:      4,
		SuccessThreshold:    1,
		FailureThreshold:    5,
	}
	customBox.Spec.StartupProbe = &devpilotv1alpha1.DevBoxProbe{
		TCPSocket:        &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)},
		PeriodSeconds:    5,
		FailureThreshold: 30,
	}
	podCustom, err := r.buildPod(t.Context(), customBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(custom probes) error = %v", err)
	}
	crp := podCustom.Spec.Containers[0].ReadinessProbe
	if crp == nil || crp.HTTPGet == nil || crp.HTTPGet.Path != "/healthz" || crp.PeriodSeconds != 10 {
		t.Fatalf("custom ReadinessProbe = %+v", crp)
	}
	csp := podCustom.Spec.Containers[0].StartupProbe
	if csp == nil || csp.TCPSocket == nil || csp.TCPSocket.Port != intstr.FromInt32(8080) || csp.FailureThreshold != 30 {
		t.Fatalf("custom StartupProbe = %+v", csp)
	}
}

func TestBuildPodMultiAcceleratorGPU(t *testing.T) {
	t.Parallel()

	const (
		accelNS      = "team-accel"
		accelBoxName = "accel-box"
	)
	mem16 := apiresource.MustParse("16Gi")

	s := newPodTestScheme(t)
	fc := fake.NewClientBuilder().WithScheme(s).Build()
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: accelBoxName + RootDiskPVCSuffix, Namespace: accelNS}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}

	multiGPUCfg := Config{
		InitImage: testInitImage,
		GPUResources: map[corev1.ResourceName]string{
			GPUResourceName: testRuntimeNvidia,
			testAMDGPU:      "",
			testAscendNPU:   testRuntimeAscend,
		},
	}
	rMulti := &DevBoxReconciler{Client: fc, Scheme: s, Config: multiGPUCfg}

	// AMD GPU with empty runtimeClass omits RuntimeClassName and NVIDIA_VISIBLE_DEVICES=void.
	amdBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: accelBoxName, Namespace: accelNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    apiresource.MustParse("4"),
					corev1.ResourceMemory: mem16,
					testAMDGPU:            apiresource.MustParse("1"),
				},
			},
		},
	}
	if !multiGPUCfg.HasGPURequest(amdBox.Spec.Resources) {
		t.Fatal("HasGPURequest(amd.com/gpu) = false, want true")
	}
	podAMD, err := rMulti.buildPod(t.Context(), amdBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(AMD) error = %v", err)
	}
	if podAMD.Spec.RuntimeClassName != nil {
		t.Fatalf("AMD RuntimeClassName = %q, want nil", *podAMD.Spec.RuntimeClassName)
	}
	if slices.Contains(podAMD.Spec.Containers[0].Env, corev1.EnvVar{Name: "NVIDIA_VISIBLE_DEVICES", Value: "void"}) {
		t.Fatal("AMD GPU pod must not set NVIDIA_VISIBLE_DEVICES=void")
	}

	// Ascend NPU sets configured RuntimeClassName="ascend".
	ascendBox := amdBox.DeepCopy()
	ascendBox.Spec.Resources.Limits = corev1.ResourceList{
		corev1.ResourceCPU:    apiresource.MustParse("4"),
		corev1.ResourceMemory: mem16,
		testAscendNPU:         apiresource.MustParse("1"),
	}
	podAscend, err := rMulti.buildPod(t.Context(), ascendBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(Ascend) error = %v", err)
	}
	if podAscend.Spec.RuntimeClassName == nil || *podAscend.Spec.RuntimeClassName != testRuntimeAscend {
		t.Fatalf("Ascend RuntimeClassName = %v, want ascend", podAscend.Spec.RuntimeClassName)
	}

	// NVIDIA MIG prefix matches HasGPURequest and standalone hasGPURequest and uses nvidia RuntimeClass.
	migBox := amdBox.DeepCopy()
	migBox.Spec.Resources.Limits = corev1.ResourceList{
		corev1.ResourceCPU:      apiresource.MustParse("4"),
		corev1.ResourceMemory:   mem16,
		"nvidia.com/mig-1g.5gb": apiresource.MustParse("1"),
	}
	if !hasGPURequest(migBox.Spec.Resources) || !(Config{}).HasGPURequest(migBox.Spec.Resources) {
		t.Fatal("expected nvidia.com/mig-1g.5gb to be recognized as a GPU request")
	}
	podMIG, err := rMulti.buildPod(t.Context(), migBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(MIG) error = %v", err)
	}
	if podMIG.Spec.RuntimeClassName == nil || *podMIG.Spec.RuntimeClassName != testRuntimeNvidia {
		t.Fatalf("MIG RuntimeClassName = %v, want %s", podMIG.Spec.RuntimeClassName, testRuntimeNvidia)
	}
}

func TestBuildPodRDMAAndMultusPropagation(t *testing.T) {
	t.Parallel()

	const (
		rdmaNS      = "team-rdma"
		rdmaBoxName = "rdma-box"
	)

	s := newPodTestScheme(t)
	fc := fake.NewClientBuilder().WithScheme(s).Build()
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: rdmaBoxName + RootDiskPVCSuffix, Namespace: rdmaNS}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}

	rDisabled := &DevBoxReconciler{Client: fc, Scheme: s, Config: Config{InitImage: testInitImage}}
	rEnabled := &DevBoxReconciler{Client: fc, Scheme: s, Config: Config{InitImage: testInitImage, EnableRDMA: true}}

	// RDMA disabled must neither add IPC_LOCK nor propagate k8s.v1.cni.cncf.io/networks.
	rdmaBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        rdmaBoxName,
			Namespace:   rdmaNS,
			Annotations: map[string]string{AnnotationMultusNetworks: "rdma-sriov-net"},
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    apiresource.MustParse("8"),
					corev1.ResourceMemory: apiresource.MustParse("32Gi"),
					RDMAResourceName:      apiresource.MustParse("1"),
				},
			},
		},
	}
	podRDMADisabled, err := rDisabled.buildPod(t.Context(), rdmaBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(RDMA disabled) error = %v", err)
	}
	if slices.Contains(podRDMADisabled.Spec.Containers[0].SecurityContext.Capabilities.Add, capabilityIPCLock) {
		t.Fatal("IPC_LOCK must not be added when EnableRDMA is false")
	}
	if _, leaked := podRDMADisabled.Annotations[AnnotationMultusNetworks]; leaked {
		t.Fatal("Multus network annotation must not propagate when EnableRDMA is false")
	}

	// RDMA enabled adds IPC_LOCK, propagates Multus annotation, and changes specHash.
	podRDMAEnabled, err := rEnabled.buildPod(t.Context(), rdmaBox, pvc, info, false)
	if err != nil {
		t.Fatalf("buildPod(RDMA enabled) error = %v", err)
	}
	if !slices.Contains(podRDMAEnabled.Spec.Containers[0].SecurityContext.Capabilities.Add, capabilityIPCLock) {
		t.Fatalf("expected IPC_LOCK capability when EnableRDMA=true, got %v",
			podRDMAEnabled.Spec.Containers[0].SecurityContext.Capabilities.Add)
	}
	if got := podRDMAEnabled.Annotations[AnnotationMultusNetworks]; got != "rdma-sriov-net" {
		t.Fatalf("Multus network annotation = %q, want rdma-sriov-net", got)
	}
	if podRDMAEnabled.Annotations[AnnotationSpecHash] == podRDMADisabled.Annotations[AnnotationSpecHash] {
		t.Fatal("enabling RDMA on an RDMA DevBox must update specHash")
	}

	// Enabling RDMA globally must not alter specHash for a non-RDMA DevBox.
	plainBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: rdmaBoxName, Namespace: rdmaNS},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testUbuntuImage},
	}
	plainOff, err := rDisabled.buildPod(t.Context(), plainBox, pvc, info, false)
	if err != nil {
		t.Fatal(err)
	}
	plainOn, err := rEnabled.buildPod(t.Context(), plainBox, pvc, info, false)
	if err != nil {
		t.Fatal(err)
	}
	if plainOff.Annotations[AnnotationSpecHash] != plainOn.Annotations[AnnotationSpecHash] {
		t.Fatalf("non-RDMA DevBox specHash drifted when EnableRDMA flipped on: %s vs %s",
			plainOff.Annotations[AnnotationSpecHash], plainOn.Annotations[AnnotationSpecHash])
	}
}

func TestValidateImageAllowedAndSnapshotPinnedImage(t *testing.T) {
	t.Parallel()

	const (
		snapNS       = "team-clone"
		snapName     = "snap-base"
		baseTag      = "nvcr.io/nvidia/pytorch:25.09-py3"
		snapDigest   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		otherDigest  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		pinnedTarget = "nvcr.io/nvidia/pytorch@" + snapDigest
	)

	if err := validateImageAllowed(Config{}, "any.registry.local/img:v1"); err != nil {
		t.Fatalf("empty allowlist rejected image: %v", err)
	}
	cfg := Config{AllowedImageRegistries: []string{testRegistryNVCR, "ghcr.io/scclabs/"}}
	if err := validateImageAllowed(cfg, baseTag); err != nil {
		t.Fatalf("allowed image rejected: %v", err)
	}
	if err := validateImageAllowed(cfg, "docker.io/library/ubuntu:24.04"); !errors.Is(err, errImageRegistryForbidden) {
		t.Fatalf("disallowed image error = %v, want errImageRegistryForbidden", err)
	}

	s := newPodTestScheme(t)
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapName,
			Namespace: snapNS,
			Annotations: map[string]string{
				devpilotv1alpha1.AnnotationSnapshotBaseImage:  baseTag,
				devpilotv1alpha1.AnnotationSnapshotBaseDigest: snapDigest,
			},
		},
	}
	unannotatedSnap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap-plain", Namespace: snapNS},
	}
	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(snap, unannotatedSnap).Build()

	// Unpinned matching tag is pinned to snapshot's exact digest.
	cloneBox := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "clone-1", Namespace: snapNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:    baseTag,
			RootDisk: devpilotv1alpha1.RootDiskSpec{FromSnapshot: snapName},
		},
	}
	got, err := resolveSnapshotPinnedImage(t.Context(), fc, cloneBox)
	if err != nil || got != pinnedTarget {
		t.Fatalf("resolveSnapshotPinnedImage(unpinned tag) = (%q, %v), want (%q, nil)", got, err, pinnedTarget)
	}

	// Explicit matching digest passes unchanged.
	matchingDigestBox := cloneBox.DeepCopy()
	matchingDigestBox.Spec.Image = pinnedTarget
	got, err = resolveSnapshotPinnedImage(t.Context(), fc, matchingDigestBox)
	if err != nil || got != pinnedTarget {
		t.Fatalf("resolveSnapshotPinnedImage(matching digest) = (%q, %v), want (%q, nil)", got, err, pinnedTarget)
	}

	// Explicit conflicting digest fails with errImageDigestMismatch.
	badDigestBox := cloneBox.DeepCopy()
	badDigestBox.Spec.Image = "nvcr.io/nvidia/pytorch@" + otherDigest
	if _, err := resolveSnapshotPinnedImage(t.Context(), fc, badDigestBox); !errors.Is(err, errImageDigestMismatch) {
		t.Fatalf("resolveSnapshotPinnedImage(mismatched digest) error = %v, want errImageDigestMismatch", err)
	}

	// Unpinned tag for a completely different repo fails with errImageDigestMismatch.
	wrongRepoBox := cloneBox.DeepCopy()
	wrongRepoBox.Spec.Image = testUbuntuImage
	if _, err := resolveSnapshotPinnedImage(t.Context(), fc, wrongRepoBox); !errors.Is(err, errImageDigestMismatch) {
		t.Fatalf("resolveSnapshotPinnedImage(mismatched repo) error = %v, want errImageDigestMismatch", err)
	}

	// Already-pinned DevBox (ActiveImageDigest set) is untouched.
	alreadyPinned := cloneBox.DeepCopy()
	alreadyPinned.Status.ActiveImageDigest = snapDigest
	got, err = resolveSnapshotPinnedImage(t.Context(), fc, alreadyPinned)
	if err != nil || got != baseTag {
		t.Fatalf("resolveSnapshotPinnedImage(already pinned) = (%q, %v), want (%q, nil)", got, err, baseTag)
	}

	// Snapshot without base-digest annotation falls back to spec.image.
	plainSnapBox := cloneBox.DeepCopy()
	plainSnapBox.Spec.RootDisk.FromSnapshot = "snap-plain"
	got, err = resolveSnapshotPinnedImage(t.Context(), fc, plainSnapBox)
	if err != nil || got != baseTag {
		t.Fatalf("resolveSnapshotPinnedImage(unannotated snap) = (%q, %v), want (%q, nil)", got, err, baseTag)
	}
}

func TestSpecHashV090FieldsMutateHash(t *testing.T) {
	t.Parallel()

	const hashPVC = "pvc-v090"

	base := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "hash-v090", Namespace: "team-h"},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Access: devpilotv1alpha1.DevBoxAccess{
				SSH: &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{testUserKey}},
			},
		},
	}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}
	baseHash, err := specHash(base, hashPVC, info)
	if err != nil {
		t.Fatal(err)
	}

	mutations := map[string]func(*devpilotv1alpha1.DevBox){
		"workingDir": func(b *devpilotv1alpha1.DevBox) { b.Spec.WorkingDir = testTplWorkDir },
		"envFrom": func(b *devpilotv1alpha1.DevBox) {
			b.Spec.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm"}}}}
		},
		"readinessProbe": func(b *devpilotv1alpha1.DevBox) {
			b.Spec.ReadinessProbe = &devpilotv1alpha1.DevBoxProbe{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)}}
		},
		"startupProbe": func(b *devpilotv1alpha1.DevBox) {
			b.Spec.StartupProbe = &devpilotv1alpha1.DevBoxProbe{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)}}
		},
		"security": func(b *devpilotv1alpha1.DevBox) {
			b.Spec.Security = &devpilotv1alpha1.DevBoxSecurity{RunAsUser: new(int64(1000))}
		},
		"postCreateCommand": func(b *devpilotv1alpha1.DevBox) { b.Spec.Lifecycle.PostCreateCommand = []string{"/bin/true"} },
		"postStartCommand":  func(b *devpilotv1alpha1.DevBox) { b.Spec.Lifecycle.PostStartCommand = []string{"/bin/true"} },
		"sshShell":          func(b *devpilotv1alpha1.DevBox) { b.Spec.Access.SSH.Shell = testTplShellZsh },
		"sshAgentForward":   func(b *devpilotv1alpha1.DevBox) { b.Spec.Access.SSH.AllowAgentForwarding = true },
		"sshReverseForward": func(b *devpilotv1alpha1.DevBox) { b.Spec.Access.SSH.AllowReversePortForwarding = true },
	}
	for label, mutate := range mutations {
		mutated := base.DeepCopy()
		mutate(mutated)
		got, hashErr := specHash(mutated, hashPVC, info)
		if hashErr != nil {
			t.Fatalf("%s: specHash error = %v", label, hashErr)
		}
		if got == baseHash {
			t.Fatalf("%s: specHash did not change from %s", label, baseHash)
		}
	}
}
