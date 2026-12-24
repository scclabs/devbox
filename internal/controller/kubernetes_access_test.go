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
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testAgentAccessNS   = "team-agent-access"
	testAgentRunnerSA   = "ws-agent-runner"
	testAgentViewSA     = "ws-agent-view"
	testMountableLabelK = "workspace.scclabs.dev/pod-mountable-sa"
	testMountableReq    = testMountableLabelK + "=" + annotationValueTrue
	testK8sInitImg      = "init:v1"
)

func TestConfigKubernetesAccessValidation(t *testing.T) {
	valid := Config{
		InitImage:                        "ghcr.io/scclabs/devbox-init:v0.14.0",
		EnableKubernetesAccess:           true,
		AllowedKubernetesServiceAccounts: []string{testAgentViewSA, testAgentRunnerSA},
		KubernetesSARequiredLabel:        testMountableReq,
		KubernetesAccessAPIServerCIDRs:   []string{"10.96.0.1/32"},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}
	k, v, ok := valid.KubernetesSARequiredLabelPair()
	if !ok || k != testMountableLabelK || v != annotationValueTrue {
		t.Fatalf("unexpected label pair: (%q, %q, %v)", k, v, ok)
	}

	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{
			name: "default SA in allowlist rejected",
			cfg:  Config{InitImage: testK8sInitImg, AllowedKubernetesServiceAccounts: []string{"default"}},
		},
		{
			name: "invalid label format rejected",
			cfg:  Config{InitImage: testK8sInitImg, KubernetesSARequiredLabel: "missing-equals"},
		},
		{
			name: "invalid CIDR rejected",
			cfg:  Config{InitImage: testK8sInitImg, KubernetesAccessAPIServerCIDRs: []string{"not-a-cidr"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestBuildPodKubernetesAccessFailClosedAndProjectedVolume(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = devpilotv1alpha1.AddToScheme(scheme)

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-box", Namespace: testAgentAccessNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			KubernetesAccess: &devpilotv1alpha1.DevBoxKubernetesAccess{
				ServiceAccountName: testAgentRunnerSA,
			},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "agent-box-rootdisk", Namespace: testAgentAccessNS}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: testPodDigest}

	// 1. Disabled by default -> fail closed.
	rDisabled := &DevBoxReconciler{Scheme: scheme, Config: Config{InitImage: testK8sInitImg}}
	if _, err := rDisabled.buildPod(ctx, box, pvc, info, false); !errors.Is(err, errKubernetesAccessDisabled) {
		t.Fatalf("expected errKubernetesAccessDisabled, got %v", err)
	}

	// 2. Enabled with saRequiredLabel -> rejects missing or unlabeled SA.
	unlabeledSA := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: testAgentRunnerSA, Namespace: testAgentAccessNS},
	}
	rUnlabeled := &DevBoxReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(unlabeledSA).Build(),
		Scheme: scheme,
		Config: Config{
			InitImage:                        testK8sInitImg,
			EnableKubernetesAccess:           true,
			AllowedKubernetesServiceAccounts: []string{testAgentViewSA, testAgentRunnerSA},
			KubernetesSARequiredLabel:        testMountableReq,
		},
	}
	if _, err := rUnlabeled.buildPod(ctx, box, pvc, info, false); err == nil {
		t.Fatalf("expected unlabeled SA to be rejected")
	}

	// 3. Properly labeled SA succeeds and builds projected token volume with automount=false.
	labeledSA := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testAgentRunnerSA,
			Namespace: testAgentAccessNS,
			Labels:    map[string]string{testMountableLabelK: annotationValueTrue},
		},
	}
	rOK := &DevBoxReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(labeledSA).Build(),
		Scheme: scheme,
		Config: rUnlabeled.Config,
	}
	pod, err := rOK.buildPod(ctx, box, pvc, info, false)
	if err != nil {
		t.Fatalf("expected labeled SA to succeed, got %v", err)
	}
	if pod.Spec.ServiceAccountName != testAgentRunnerSA {
		t.Fatalf("expected pod ServiceAccountName=%s, got %q", testAgentRunnerSA, pod.Spec.ServiceAccountName)
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatalf("expected AutomountServiceAccountToken=false")
	}
	hasKubeconfigEnv := slices.ContainsFunc(pod.Spec.Containers[0].Env, func(e corev1.EnvVar) bool {
		return e.Name == "KUBECONFIG" && e.Value == KubeconfigStatePath
	})
	if !hasKubeconfigEnv {
		t.Fatalf("expected KUBECONFIG=%s env var on main container", KubeconfigStatePath)
	}
	hasMount := slices.ContainsFunc(pod.Spec.Containers[0].VolumeMounts, func(vm corev1.VolumeMount) bool {
		return vm.Name == KubeAPIAccessVolumeName && vm.MountPath == KubeAPIAccessMountPath && vm.ReadOnly
	})
	if !hasMount {
		t.Fatalf("expected read-only kube-api-access volumeMount at %s", KubeAPIAccessMountPath)
	}
	var projVol *corev1.Volume
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == KubeAPIAccessVolumeName {
			projVol = &pod.Spec.Volumes[i]
			break
		}
	}
	if projVol == nil || projVol.Projected == nil || len(projVol.Projected.Sources) != 3 {
		t.Fatalf("expected projected kube-api-access volume with 3 sources, got %+v", projVol)
	}
	tok := projVol.Projected.Sources[0].ServiceAccountToken
	if tok == nil || tok.ExpirationSeconds == nil || *tok.ExpirationSeconds != devpilotv1alpha1.DefaultKubernetesTokenExpirationSeconds {
		t.Fatalf("expected ServiceAccountToken with default expiration %d, got %+v",
			devpilotv1alpha1.DefaultKubernetesTokenExpirationSeconds, tok)
	}

	// 4. Spec hash changes when kubernetesAccess is toggled or modified, and remains unchanged when nil.
	boxNoKA := box.DeepCopy()
	boxNoKA.Spec.KubernetesAccess = nil
	hNoKA, err := specHashWithConfig(rOK.Config, boxNoKA, pvc.Name, info)
	if err != nil {
		t.Fatal(err)
	}
	hWithKA, err := specHashWithConfig(rOK.Config, box, pvc.Name, info)
	if err != nil {
		t.Fatal(err)
	}
	if hNoKA == hWithKA {
		t.Fatalf("expected spec hash to change when kubernetesAccess is enabled")
	}

	// 5. Template inheritance fills KubernetesAccess when omitted on DevBox.
	tpl := &devpilotv1alpha1.DevBoxTemplate{
		Spec: devpilotv1alpha1.DevBoxTemplateSpec{
			Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
				Image: testUbuntuImage,
				KubernetesAccess: &devpilotv1alpha1.DevBoxKubernetesAccess{
					ServiceAccountName: testAgentViewSA,
				},
			},
		},
	}
	merged := applyDevBoxTemplateDefaults(boxNoKA, &tpl.Spec.Defaults)
	if merged.Spec.KubernetesAccess == nil || merged.Spec.KubernetesAccess.ServiceAccountName != testAgentViewSA {
		t.Fatalf("expected template KubernetesAccess inheritance, got %+v", merged.Spec.KubernetesAccess)
	}

	// 6. Tenant NetworkPolicy adds API server egress rule only when KubernetesAccess is set.
	cfgNetPol := Config{
		EnableTenantNetworkPolicy:      true,
		KubernetesAccessAPIServerCIDRs: []string{"10.96.0.1/32"},
	}
	npNoKA := tenantNetworkPolicy(boxNoKA, cfgNetPol)
	npWithKA := tenantNetworkPolicy(box, cfgNetPol)
	if len(npWithKA.Spec.Egress) != len(npNoKA.Spec.Egress)+1 {
		t.Fatalf("expected 1 extra API server egress rule when kubernetesAccess is set (%d vs %d)",
			len(npWithKA.Spec.Egress), len(npNoKA.Spec.Egress))
	}
}
