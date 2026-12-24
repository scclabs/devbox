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

package v1alpha1

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

const (
	testWebhookAgentNS     = "team-agent-ka"
	testWebhookAgentImage  = "debian:bookworm-slim"
	testWebhookAgentView   = "ws-agent-view"
	testWebhookAgentRunner = "ws-agent-runner"
)

func TestDevBoxValidatorKubernetesAccess(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = devpilotv1alpha1.AddToScheme(scheme)

	baseBox := func(sa string) *devpilotv1alpha1.DevBox {
		return &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: "agent-box", Namespace: testWebhookAgentNS},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image: testWebhookAgentImage,
				RootDisk: devpilotv1alpha1.RootDiskSpec{
					Size: apiresource.MustParse("20Gi"),
				},
				KubernetesAccess: &devpilotv1alpha1.DevBoxKubernetesAccess{
					ServiceAccountName: sa,
				},
			},
		}
	}

	// 1. Disabled by default -> rejected.
	vDisabled := &DevBoxValidator{}
	if _, err := vDisabled.ValidateCreate(ctx, baseBox(testWebhookAgentView)); err == nil {
		t.Fatalf("expected ValidateCreate to reject kubernetesAccess when disabled")
	}

	// 2. Enabled + allowlist + required label checks.
	goodSA := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testWebhookAgentRunner,
			Namespace: testWebhookAgentNS,
			Labels:    map[string]string{"workspace.scclabs.dev/pod-mountable-sa": "true"},
		},
	}
	badLabelSA := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testWebhookAgentView,
			Namespace: testWebhookAgentNS,
		},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(goodSA, badLabelSA).Build()
	v := &DevBoxValidator{
		EnableKubernetesAccess:           true,
		AllowedKubernetesServiceAccounts: []string{testWebhookAgentView, testWebhookAgentRunner},
		KubernetesSARequiredLabel:        "workspace.scclabs.dev/pod-mountable-sa=true",
		Reader:                           reader,
	}

	if _, err := v.ValidateCreate(ctx, baseBox("default")); err == nil {
		t.Fatalf("expected 'default' SA to be rejected")
	}
	if _, err := v.ValidateCreate(ctx, baseBox("other-sa")); err == nil {
		t.Fatalf("expected non-allowlisted SA to be rejected")
	}
	if _, err := v.ValidateCreate(ctx, baseBox(testWebhookAgentView)); err == nil {
		t.Fatalf("expected unlabeled SA to be rejected")
	}
	if _, err := v.ValidateCreate(ctx, baseBox(testWebhookAgentRunner)); err != nil {
		t.Fatalf("expected labeled allowlisted SA to be accepted, got %v", err)
	}

	// 3. DevBoxTemplate validator enforces feature gate & allowlist.
	tv := &DevBoxTemplateCustomValidator{
		EnableKubernetesAccess:           true,
		AllowedKubernetesServiceAccounts: []string{testWebhookAgentView},
	}
	tplOK := &devpilotv1alpha1.DevBoxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-tpl"},
		Spec: devpilotv1alpha1.DevBoxTemplateSpec{
			Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
				Image: testWebhookAgentImage,
				KubernetesAccess: &devpilotv1alpha1.DevBoxKubernetesAccess{
					ServiceAccountName: testWebhookAgentView,
				},
			},
		},
	}
	if _, err := tv.ValidateCreate(ctx, tplOK); err != nil {
		t.Fatalf("expected valid DevBoxTemplate to pass, got %v", err)
	}
	tplBad := tplOK.DeepCopy()
	tplBad.Spec.Defaults.KubernetesAccess.ServiceAccountName = testWebhookAgentRunner
	if _, err := tv.ValidateCreate(ctx, tplBad); err == nil {
		t.Fatalf("expected DevBoxTemplate with non-allowlisted SA to fail")
	}
}
