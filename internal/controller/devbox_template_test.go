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
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testTplNS          = "ns-1"
	testTplName        = "gpu-pytorch"
	testTplImage       = "nvcr.io/nvidia/pytorch:25.08-py3"
	testTplBoxImage    = "ghcr.io/team/custom:v1"
	testTplStorageSC   = "block-nvme"
	testTplWorkDir     = "/workspace"
	testTplShellBash   = "/bin/bash"
	testTplShellZsh    = "/bin/zsh"
	testTplStartCron   = "0 9 * * 1-5"
	testTplStopCron    = "0 21 * * 1-5"
	testTplTZShanghai  = "Asia/Shanghai"
	testTplVolumeData  = "/data"
	testTplPullSecretA = "reg-default"
	testTplLabelGPU    = "gpu"
	testTplPortWeb     = "web"
	testTplMem16Gi     = "16Gi"
)

func qtyEqual(got apiresource.Quantity, want string) bool {
	return got.Cmp(apiresource.MustParse(want)) == 0
}

func newTemplateTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sch := runtime.NewScheme()
	if err := devpilotv1alpha1.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}
	return sch
}

func fullTestTemplate() *devpilotv1alpha1.DevBoxTemplate {
	stopAt := metav1.NewTime(time.Date(2026, 8, 1, 20, 0, 0, 0, time.UTC))
	return &devpilotv1alpha1.DevBoxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: testTplName},
		Spec: devpilotv1alpha1.DevBoxTemplateSpec{
			DisplayName: "GPU PyTorch",
			Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
				Image: testTplImage,
				ImagePullSecrets: []corev1.LocalObjectReference{
					{Name: testTplPullSecretA},
					{Name: "reg-shared"},
				},
				Command:    []string{"/usr/bin/python3"},
				Args:       []string{"-m", testHTTPServerModule, "8080"},
				WorkingDir: testTplWorkDir,
				Env: []corev1.EnvVar{
					{Name: "FOO", Value: "from-tpl"},
					{Name: "SHARED", Value: "tpl-val"},
				},
				EnvFrom: []corev1.EnvFromSource{
					{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm-common"}}},
					{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "sec-common"}}},
				},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    apiresource.MustParse("4"),
						corev1.ResourceMemory: apiresource.MustParse(testTplMem16Gi),
						GPUResourceName:       apiresource.MustParse("1"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    apiresource.MustParse("4"),
						corev1.ResourceMemory: apiresource.MustParse(testTplMem16Gi),
						GPUResourceName:       apiresource.MustParse("1"),
					},
				},
				ShmSizePercent: new(int32(60)),
				RootDisk: &devpilotv1alpha1.RootDiskSpec{
					Size:             apiresource.MustParse("200Gi"),
					StorageClassName: testTplStorageSC,
					FromSnapshot:     "base-snap",
				},
				Volumes: []devpilotv1alpha1.DevBoxVolume{
					{
						Name:      "datasets",
						MountPath: testTplVolumeData,
						ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "ds-cfg"}},
					},
					{
						Name:      testScratchVolName,
						MountPath: CommitScratchMount,
						EmptyDir:  &corev1.EmptyDirVolumeSource{},
					},
				},
				Access: &devpilotv1alpha1.DevBoxAccess{
					SSH: &devpilotv1alpha1.SSHAccess{
						AuthorizedKeys:             []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMD tpl@example"},
						Shell:                      testTplShellBash,
						AllowAgentForwarding:       true,
						AllowReversePortForwarding: true,
					},
					Ports: []devpilotv1alpha1.DevBoxPort{
						{Name: testTplPortWeb, Port: 8080, Protocol: devpilotv1alpha1.PortProtocolHTTP, Visibility: devpilotv1alpha1.PortVisibilityPrivate},
						{Name: "tb", Port: 6006, Protocol: devpilotv1alpha1.PortProtocolHTTP, Visibility: devpilotv1alpha1.PortVisibilityPrivate},
					},
					AutoWake: true,
				},
				Docker: &devpilotv1alpha1.DockerSpec{
					Enabled: true,
					DataDisk: &devpilotv1alpha1.DockerDiskSpec{
						Size:             apiresource.MustParse("80Gi"),
						StorageClassName: testTplStorageSC,
					},
				},
				Lifecycle: &devpilotv1alpha1.DevBoxLifecycle{
					IdleShutdownMinutes:   60,
					MaxRunDurationMinutes: 480,
					AutoStopAt:            &stopAt,
					Schedule: &devpilotv1alpha1.DevBoxSchedule{
						StartCron: testTplStartCron,
						StopCron:  testTplStopCron,
						TimeZone:  testTplTZShanghai,
					},
					RetentionExempt:    true,
					DeletionProtection: new(true),
					PostCreateCommand:  []string{testShPath, "-c", "echo init"},
					PostStartCommand:   []string{testShPath, "-c", "echo start"},
				},
				NodeSelector: map[string]string{
					testTplLabelGPU: "h100",
					"pool":          "shared",
				},
				Tolerations: []corev1.Toleration{
					{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
					{Key: testQueueSpot, Operator: corev1.TolerationOpEqual, Value: testBoolTrue, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: new(int64(30))},
				},
				Scheduling: &devpilotv1alpha1.DevBoxScheduling{
					StickyNodeAffinity: new(false),
					Prepull:            devpilotv1alpha1.PrepullPolicyAlways,
					Affinity: &corev1.Affinity{
						NodeAffinity: &corev1.NodeAffinity{},
					},
				},
				Security: &devpilotv1alpha1.DevBoxSecurity{
					RunAsUser:          new(int64(1000)),
					RunAsGroup:         new(int64(1000)),
					FSGroup:            new(int64(2000)),
					SupplementalGroups: []int64{3000, 4000},
				},
				ReadinessProbe: &devpilotv1alpha1.DevBoxProbe{
					HTTPGet:       &corev1.HTTPGetAction{Path: "/readyz", Port: intstr.FromInt32(8080)},
					PeriodSeconds: 5,
				},
				StartupProbe: &devpilotv1alpha1.DevBoxProbe{
					TCPSocket:        &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)},
					FailureThreshold: 30,
				},
			},
		},
	}
}

func TestResolveEffectiveDevBoxNoTemplateAndErrors(t *testing.T) {
	t.Parallel()

	sch := newTemplateTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(sch).Build()

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: testTplNS},
		Spec:       devpilotv1alpha1.DevBoxSpec{Image: testTplBoxImage},
	}
	got, err := ResolveEffectiveDevBox(t.Context(), nil, box)
	if err != nil || got != box {
		t.Fatalf("without templateRef got (%p, %v), want (%p, nil)", got, err, box)
	}

	blankRef := box.DeepCopy()
	blankRef.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: testBlankSpaces}
	got, err = ResolveEffectiveDevBox(t.Context(), nil, blankRef)
	if err != nil || got != blankRef {
		t.Fatalf("with blank templateRef got (%p, %v), want (%p, nil)", got, err, blankRef)
	}

	missingRef := box.DeepCopy()
	missingRef.Spec.TemplateRef = &devpilotv1alpha1.DevBoxTemplateRef{Name: testMissingName}
	_, err = ResolveEffectiveDevBox(t.Context(), c, missingRef)
	if err == nil || !apierrors.IsNotFound(err) || !strings.Contains(err.Error(), testMissingName) {
		t.Fatalf("missing template error = %v, want descriptive NotFound error", err)
	}

	if _, err := ResolveEffectiveDevBox(t.Context(), nil, missingRef); err == nil {
		t.Fatal("nil reader with templateRef should return error")
	}
}

func TestResolveEffectiveDevBoxInheritsAllDefaultsWithoutMutatingOriginal(t *testing.T) {
	t.Parallel()

	sch := newTemplateTestScheme(t)
	tpl := fullTestTemplate()
	c := fake.NewClientBuilder().WithScheme(sch).WithObjects(tpl).Build()

	orig := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "minimal", Namespace: testTplNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: testTplName},
		},
	}
	origSnapshot := orig.DeepCopy()

	eff, err := ResolveEffectiveDevBox(t.Context(), c, orig)
	if err != nil {
		t.Fatalf("ResolveEffectiveDevBox() error = %v", err)
	}
	if eff == orig {
		t.Fatal("expected DeepCopy, got same pointer")
	}

	assertInheritedCoreDefaults(t, eff)
	assertInheritedAccessDockerLifecycle(t, eff)
	assertInheritedSchedulingSecurityProbes(t, eff)

	// Mutating eff must NOT touch original box.
	const mutated = "mutated"
	eff.Spec.NodeSelector[testTplLabelGPU] = mutated
	eff.Spec.Env[0].Value = mutated
	eff.Spec.Lifecycle.PostCreateCommand[0] = mutated
	if !reflect.DeepEqual(orig, origSnapshot) {
		t.Fatalf("original DevBox was mutated:\ngot  %+v\nwant %+v", orig, origSnapshot)
	}
}

func assertInheritedCoreDefaults(t *testing.T, eff *devpilotv1alpha1.DevBox) {
	t.Helper()
	if eff.Spec.Image != testTplImage {
		t.Errorf("Image = %q, want %q", eff.Spec.Image, testTplImage)
	}
	if len(eff.Spec.ImagePullSecrets) != 2 || eff.Spec.ImagePullSecrets[0].Name != testTplPullSecretA {
		t.Errorf("ImagePullSecrets = %+v, want 2 template pull secrets", eff.Spec.ImagePullSecrets)
	}
	if !reflect.DeepEqual(eff.Spec.Command, []string{"/usr/bin/python3"}) ||
		!reflect.DeepEqual(eff.Spec.Args, []string{"-m", testHTTPServerModule, "8080"}) {
		t.Errorf("Command/Args = %v / %v", eff.Spec.Command, eff.Spec.Args)
	}
	if eff.Spec.WorkingDir != testTplWorkDir {
		t.Errorf("WorkingDir = %q, want %q", eff.Spec.WorkingDir, testTplWorkDir)
	}
	if len(eff.Spec.Env) != 2 || len(eff.Spec.EnvFrom) != 2 {
		t.Errorf("Env/EnvFrom lengths = %d/%d, want 2/2", len(eff.Spec.Env), len(eff.Spec.EnvFrom))
	}
	if !qtyEqual(eff.Spec.Resources.Limits[GPUResourceName], "1") {
		t.Errorf("GPU limit = %v, want 1", eff.Spec.Resources.Limits[GPUResourceName])
	}
	if eff.Spec.ShmSizePercent == nil || *eff.Spec.ShmSizePercent != 60 {
		t.Errorf("ShmSizePercent = %v, want 60", eff.Spec.ShmSizePercent)
	}
	if eff.Spec.RootDisk.Size.Cmp(apiresource.MustParse("200Gi")) != 0 ||
		eff.Spec.RootDisk.StorageClassName != testTplStorageSC ||
		eff.Spec.RootDisk.FromSnapshot != "base-snap" {
		t.Errorf("RootDisk = %+v", eff.Spec.RootDisk)
	}
	if len(eff.Spec.Volumes) != 2 {
		t.Errorf("Volumes = %+v, want 2", eff.Spec.Volumes)
	}
}

func assertInheritedAccessDockerLifecycle(t *testing.T, eff *devpilotv1alpha1.DevBox) {
	t.Helper()
	if eff.Spec.Access.SSH == nil || eff.Spec.Access.SSH.Shell != testTplShellBash ||
		!eff.Spec.Access.SSH.AllowAgentForwarding || !eff.Spec.Access.SSH.AllowReversePortForwarding ||
		!eff.Spec.Access.AutoWake || len(eff.Spec.Access.Ports) != 2 {
		t.Errorf("Access = %+v", eff.Spec.Access)
	}
	if eff.Spec.Docker == nil || !eff.Spec.Docker.Enabled || eff.Spec.Docker.DataDisk == nil ||
		eff.Spec.Docker.DataDisk.Size.Cmp(apiresource.MustParse("80Gi")) != 0 {
		t.Errorf("Docker = %+v", eff.Spec.Docker)
	}
	if eff.Spec.Lifecycle.IdleShutdownMinutes != 60 || eff.Spec.Lifecycle.MaxRunDurationMinutes != 480 ||
		eff.Spec.Lifecycle.AutoStopAt == nil || eff.Spec.Lifecycle.Schedule == nil ||
		eff.Spec.Lifecycle.Schedule.StartCron != testTplStartCron ||
		eff.Spec.Lifecycle.Schedule.StopCron != testTplStopCron ||
		eff.Spec.Lifecycle.Schedule.TimeZone != testTplTZShanghai ||
		!eff.Spec.Lifecycle.RetentionExempt || !eff.Spec.Lifecycle.IsDeletionProtected() ||
		len(eff.Spec.Lifecycle.PostCreateCommand) != 3 || len(eff.Spec.Lifecycle.PostStartCommand) != 3 {
		t.Errorf("Lifecycle = %+v", eff.Spec.Lifecycle)
	}
}

func assertInheritedSchedulingSecurityProbes(t *testing.T, eff *devpilotv1alpha1.DevBox) {
	t.Helper()
	if eff.Spec.NodeSelector[testTplLabelGPU] != "h100" || len(eff.Spec.Tolerations) != 2 {
		t.Errorf("NodeSelector/Tolerations = %v / %+v", eff.Spec.NodeSelector, eff.Spec.Tolerations)
	}
	if eff.Spec.Scheduling.StickyNodeAffinity == nil || *eff.Spec.Scheduling.StickyNodeAffinity ||
		eff.Spec.Scheduling.Prepull != devpilotv1alpha1.PrepullPolicyAlways || eff.Spec.Scheduling.Affinity == nil {
		t.Errorf("Scheduling = %+v", eff.Spec.Scheduling)
	}
	if eff.Spec.Security == nil || *eff.Spec.Security.RunAsUser != 1000 || *eff.Spec.Security.FSGroup != 2000 ||
		!reflect.DeepEqual(eff.Spec.Security.SupplementalGroups, []int64{3000, 4000}) {
		t.Errorf("Security = %+v", eff.Spec.Security)
	}
	if eff.Spec.ReadinessProbe == nil || eff.Spec.StartupProbe == nil {
		t.Error("expected ReadinessProbe and StartupProbe to be inherited")
	}
}

func TestResolveEffectiveDevBoxOverridesAndConflictResolution(t *testing.T) {
	t.Parallel()

	sch := newTemplateTestScheme(t)
	tpl := fullTestTemplate()
	c := fake.NewClientBuilder().WithScheme(sch).WithObjects(tpl).Build()

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "override", Namespace: testTplNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: testTplName},
			Image:       testTplBoxImage,
			ImagePullSecrets: []corev1.LocalObjectReference{
				{Name: testTplPullSecretA},
				{Name: "reg-private"},
			},
			// Explicit command clears inherited template args.
			Command:    []string{"sleep", "infinity"},
			WorkingDir: "/home/dev",
			Env: []corev1.EnvVar{
				{Name: "FOO", Value: "from-box"},
				{Name: "EXTRA", Value: "box-only"},
			},
			EnvFrom: []corev1.EnvFromSource{
				{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm-common"}, Optional: new(true)}},
				{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm-box"}}},
			},
			// Lower CPU limit than template request: requests must be clamped <= limits.
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU: apiresource.MustParse("2"),
				},
			},
			ShmSizePercent: new(int32(25)),
			RootDisk: devpilotv1alpha1.RootDiskSpec{
				Size: apiresource.MustParse("500Gi"),
			},
			Volumes: []devpilotv1alpha1.DevBoxVolume{
				// Overrides template's "datasets" by MountPath collision despite different Name!
				{
					Name:      "custom-data",
					MountPath: testTplVolumeData,
					EmptyDir:  &corev1.EmptyDirVolumeSource{},
				},
				{
					Name:      "models",
					MountPath: "/models",
					EmptyDir:  &corev1.EmptyDirVolumeSource{},
				},
			},
			Access: devpilotv1alpha1.DevBoxAccess{
				SSH: &devpilotv1alpha1.SSHAccess{
					Shell: testTplShellZsh,
				},
				Ports: []devpilotv1alpha1.DevBoxPort{
					// Overrides template "web" by name.
					{Name: testTplPortWeb, Port: 9090, Protocol: devpilotv1alpha1.PortProtocolHTTP, Visibility: devpilotv1alpha1.PortVisibilityPublic},
					// Overrides template "tb" by port number collision (6006).
					{Name: "metrics-ui", Port: 6006, Protocol: devpilotv1alpha1.PortProtocolHTTP, Visibility: devpilotv1alpha1.PortVisibilityPublic},
				},
			},
			// Explicit docker opt-out overrides template docker.enabled=true.
			Docker: &devpilotv1alpha1.DockerSpec{Enabled: false},
			Lifecycle: devpilotv1alpha1.DevBoxLifecycle{
				IdleShutdownMinutes: 15,
				Schedule: &devpilotv1alpha1.DevBoxSchedule{
					StopCron: "0 23 * * *",
				},
			},
			NodeSelector: map[string]string{
				testTplLabelGPU: "b200",
				"zone":          "az-1",
			},
			Tolerations: []corev1.Toleration{
				{Key: testQueueSpot, Operator: corev1.TolerationOpEqual, Value: testBoolTrue, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: new(int64(120))},
				{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "ml", Effect: corev1.TaintEffectNoSchedule},
			},
			Security: &devpilotv1alpha1.DevBoxSecurity{
				RunAsUser: new(int64(2000)),
			},
		},
	}

	eff, err := ResolveEffectiveDevBox(t.Context(), c, box)
	if err != nil {
		t.Fatalf("ResolveEffectiveDevBox() error = %v", err)
	}
	assertOverriddenCoreFields(t, eff)
	assertOverriddenRuntimeAndSchedulingFields(t, eff)
}

func assertOverriddenCoreFields(t *testing.T, eff *devpilotv1alpha1.DevBox) {
	t.Helper()
	if eff.Spec.Image != testTplBoxImage {
		t.Errorf("Image = %q, want %q", eff.Spec.Image, testTplBoxImage)
	}
	if len(eff.Spec.Args) != 0 {
		t.Errorf("Args = %v, want empty when box overrides Command", eff.Spec.Args)
	}
	if eff.Spec.WorkingDir != "/home/dev" {
		t.Errorf("WorkingDir = %q, want /home/dev", eff.Spec.WorkingDir)
	}

	// PullSecrets: reg-default, reg-shared, reg-private (3 unique).
	if len(eff.Spec.ImagePullSecrets) != 3 ||
		eff.Spec.ImagePullSecrets[0].Name != testTplPullSecretA ||
		eff.Spec.ImagePullSecrets[1].Name != "reg-shared" ||
		eff.Spec.ImagePullSecrets[2].Name != "reg-private" {
		t.Errorf("ImagePullSecrets = %+v", eff.Spec.ImagePullSecrets)
	}

	// Env: FOO overridden, SHARED inherited, EXTRA appended.
	if len(eff.Spec.Env) != 3 ||
		eff.Spec.Env[0].Value != "from-box" ||
		eff.Spec.Env[1].Name != "SHARED" || eff.Spec.Env[1].Value != "tpl-val" ||
		eff.Spec.Env[2].Name != "EXTRA" {
		t.Errorf("Env = %+v", eff.Spec.Env)
	}

	// EnvFrom: cm-common overridden (Optional=true), sec-common inherited, cm-box appended.
	if len(eff.Spec.EnvFrom) != 3 ||
		eff.Spec.EnvFrom[0].ConfigMapRef == nil || eff.Spec.EnvFrom[0].ConfigMapRef.Optional == nil || !*eff.Spec.EnvFrom[0].ConfigMapRef.Optional ||
		eff.Spec.EnvFrom[1].SecretRef == nil || eff.Spec.EnvFrom[2].ConfigMapRef.Name != "cm-box" {
		t.Errorf("EnvFrom = %+v", eff.Spec.EnvFrom)
	}

	// Resources: CPU limit=2, request clamped to 2 (<= limit), Memory/GPU inherited.
	if !qtyEqual(eff.Spec.Resources.Limits[corev1.ResourceCPU], "2") ||
		!qtyEqual(eff.Spec.Resources.Requests[corev1.ResourceCPU], "2") ||
		!qtyEqual(eff.Spec.Resources.Limits[corev1.ResourceMemory], testTplMem16Gi) ||
		!qtyEqual(eff.Spec.Resources.Limits[GPUResourceName], "1") {
		t.Errorf("Resources = %+v", eff.Spec.Resources)
	}

	// Volumes: custom-data replaces datasets at /data, scratch inherited, models appended.
	if len(eff.Spec.Volumes) != 3 ||
		eff.Spec.Volumes[0].Name != "custom-data" ||
		eff.Spec.Volumes[1].Name != testScratchVolName ||
		eff.Spec.Volumes[2].Name != "models" {
		t.Errorf("Volumes = %+v", eff.Spec.Volumes)
	}
}

func assertOverriddenRuntimeAndSchedulingFields(t *testing.T, eff *devpilotv1alpha1.DevBox) {
	t.Helper()
	// SSH: shell overridden to /bin/zsh, authorizedKeys inherited from template.
	if eff.Spec.Access.SSH.Shell != testTplShellZsh || len(eff.Spec.Access.SSH.AuthorizedKeys) != 1 {
		t.Errorf("SSH = %+v", eff.Spec.Access.SSH)
	}
	// Ports: web overridden (9090 Public), metrics-ui replaces tb on port 6006 (no port collision).
	if len(eff.Spec.Access.Ports) != 2 ||
		eff.Spec.Access.Ports[0].Name != testTplPortWeb || eff.Spec.Access.Ports[0].Port != 9090 ||
		eff.Spec.Access.Ports[1].Name != "metrics-ui" || eff.Spec.Access.Ports[1].Port != 6006 {
		t.Errorf("Ports = %+v", eff.Spec.Access.Ports)
	}

	// Docker: explicit Enabled=false stays false.
	if eff.Spec.Docker == nil || eff.Spec.Docker.Enabled {
		t.Errorf("Docker = %+v, want Enabled=false", eff.Spec.Docker)
	}

	// Lifecycle: idle overridden to 15, schedule stopCron overridden, startCron & timeZone inherited.
	if eff.Spec.Lifecycle.IdleShutdownMinutes != 15 ||
		eff.Spec.Lifecycle.MaxRunDurationMinutes != 480 ||
		eff.Spec.Lifecycle.Schedule.StartCron != testTplStartCron ||
		eff.Spec.Lifecycle.Schedule.StopCron != "0 23 * * *" ||
		eff.Spec.Lifecycle.Schedule.TimeZone != testTplTZShanghai {
		t.Errorf("Lifecycle = %+v", eff.Spec.Lifecycle)
	}

	// NodeSelector: gpu overridden to b200, pool inherited, zone added.
	wantSel := map[string]string{testTplLabelGPU: "b200", "pool": "shared", "zone": "az-1"}
	if !reflect.DeepEqual(eff.Spec.NodeSelector, wantSel) {
		t.Errorf("NodeSelector = %v, want %v", eff.Spec.NodeSelector, wantSel)
	}

	// Tolerations: gpu inherited, spot overridden to 120s, dedicated appended.
	if len(eff.Spec.Tolerations) != 3 ||
		eff.Spec.Tolerations[1].TolerationSeconds == nil || *eff.Spec.Tolerations[1].TolerationSeconds != 120 ||
		eff.Spec.Tolerations[2].Key != "dedicated" {
		t.Errorf("Tolerations = %+v", eff.Spec.Tolerations)
	}

	// Security: RunAsUser overridden to 2000, RunAsGroup/FSGroup/SupplementalGroups inherited.
	if *eff.Spec.Security.RunAsUser != 2000 || *eff.Spec.Security.RunAsGroup != 1000 || *eff.Spec.Security.FSGroup != 2000 {
		t.Errorf("Security = %+v", eff.Spec.Security)
	}
}
