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
	"bytes"
	"io"
	"os/exec"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func renderDevBoxChartTemplates(extraArgs ...string) ([]*unstructured.Unstructured, string) {
	chartPath := filepath.Join("..", "..", "charts", "devbox")
	args := append([]string{"template", ValueManagedBy, chartPath, "--namespace", DefaultPrewarmNamespace}, extraArgs...)
	cmd := exec.Command("helm", args...)
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "helm template failed: %s", string(out))

	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	var objs []*unstructured.Unstructured
	for {
		u := &unstructured.Unstructured{}
		err := dec.Decode(&u.Object)
		if err == io.EOF {
			break
		}
		Expect(err).NotTo(HaveOccurred())
		if len(u.Object) == 0 || u.GetKind() == "" {
			continue
		}
		objs = append(objs, u)
	}
	return objs, string(out)
}

var _ = Describe("Chart Templates", Ordered, func() {
	It("renders wake, webhook, metrics, and access.httpGateway templates cleanly without removed tenant policies", func() {
		// Default render omits tenant NetworkPolicy, member ClusterRoles, NRI VAP, and Gateway resources.
		defaultObjs, defaultRaw := renderDevBoxChartTemplates()
		for _, obj := range defaultObjs {
			Expect(obj.GetKind()).NotTo(BeElementOf(
				"CiliumClusterwideNetworkPolicy",
				"ValidatingAdmissionPolicy",
				"ValidatingAdmissionPolicyBinding",
				"Gateway",
			))
			Expect(obj.GetName()).NotTo(HaveSuffix("-member-edit"))
			Expect(obj.GetName()).NotTo(HaveSuffix("-member-view"))
		}
		Expect(defaultRaw).NotTo(ContainSubstring("--enable-tenant-network-policy"))
		Expect(defaultRaw).NotTo(ContainSubstring("--allowed-image-registries"))
		Expect(defaultRaw).NotTo(ContainSubstring("networking.k8s.io"))

		// Chart models commit.registrySecret and wake.service.namespace.
		const customWakeNS = "custom-wake-ns"
		wakeObjs, chartRaw := renderDevBoxChartTemplates(
			"--set", "commit.registrySecret=team-push-secret",
			"--set", "wake.enabled=true",
			"--set", "wake.service.namespace="+customWakeNS,
		)
		Expect(chartRaw).To(ContainSubstring("--devbox-registry-secret=team-push-secret"))
		Expect(chartRaw).To(ContainSubstring("--wake-service-namespace=" + customWakeNS))
		var foundWakeRoleInCustomNS, foundWakeSvc bool
		for _, obj := range wakeObjs {
			if obj.GetKind() == "Role" && obj.GetName() == "devbox-wake-referencegrant" && obj.GetNamespace() == customWakeNS {
				foundWakeRoleInCustomNS = true
			}
			if obj.GetKind() == "Service" && obj.GetName() == ValueManagedBy+"-wake" {
				foundWakeSvc = true
			}
		}
		Expect(foundWakeRoleInCustomNS).To(BeTrue(), "expected wake-referencegrant Role in wake.service.namespace")
		Expect(foundWakeSvc).To(BeFalse(), "must not render local wake Service when wake.service.namespace targets another namespace")

		// Pre-existing cert-manager Certificate, metrics TLS, wake.networkPolicy, and access.httpGateway render properly.
		whObjs, whRaw := renderDevBoxChartTemplates(
			"--set", "webhook.enabled=true",
			"--set", "webhook.certManager.enabled=true",
			"--set", "webhook.certManager.certificateName=existing-cert",
			"--set", "metrics.tls.secretName=metrics-cert-secret",
			"--set", "wake.enabled=true",
			"--set", "wake.networkPolicy.enabled=true",
			"--set", "wake.networkPolicy.allowedNamespaces={gateway-system}",
			"--set", "wake.networkPolicy.metricsAllowedNamespaces={monitoring}",
			"--set", "access.httpGateway=gateway-system/shared",
			"--set", "access.httpSection=https",
			"--set", "access.domain=dev.example.com",
			"--set", "defaults.allowedInternalRegistries={registry.devbox.svc:5000}",
		)
		Expect(whRaw).To(ContainSubstring("cert-manager.io/inject-ca-from: devbox-system/existing-cert"))
		Expect(whRaw).To(ContainSubstring("--metrics-cert-path=/tmp/k8s-metrics-server/serving-certs"))
		Expect(whRaw).To(ContainSubstring("kubernetes.io/metadata.name: \"gateway-system\""))
		Expect(whRaw).To(ContainSubstring("kubernetes.io/metadata.name: \"monitoring\""))
		Expect(whRaw).To(ContainSubstring("--access-http-gateway=gateway-system/shared"))
		Expect(whRaw).To(ContainSubstring("--access-http-section=https"))
		Expect(whRaw).To(ContainSubstring("--access-domain=dev.example.com"))
		Expect(whRaw).To(ContainSubstring("--allowed-internal-registries=registry.devbox.svc:5000"))
		var foundWakeNP bool
		for _, obj := range whObjs {
			if obj.GetKind() == "NetworkPolicy" && obj.GetName() == ValueManagedBy+"-wake" {
				foundWakeNP = true
			}
		}
		Expect(foundWakeNP).To(BeTrue(), "expected wake NetworkPolicy to remain supported")

		// wake.service.create=false without wake.service.name omits --wake-service-* and wake-rbac.yaml,
		// and wake.authTokenNamespaces quotes CSV values properly.
		noSvcObjs, noSvcRaw := renderDevBoxChartTemplates(
			"--set", "wake.enabled=true",
			"--set", "wake.service.create=false",
			"--set", "wake.authTokenNamespaces={gateway-system,ssh-gateway}",
		)
		Expect(noSvcRaw).NotTo(ContainSubstring("--wake-service-name="))
		Expect(noSvcRaw).NotTo(ContainSubstring("--wake-service-namespace="))
		Expect(noSvcRaw).To(ContainSubstring("\"--wake-auth-token-namespaces=gateway-system,ssh-gateway\""))
		for _, obj := range noSvcObjs {
			Expect(obj.GetName()).NotTo(Equal("devbox-wake-referencegrant"))
		}

		// Invalid httpGateway without access.domain and webhook metering without URL must fail Helm render.
		chartPath := filepath.Join("..", "..", "charts", "devbox")
		outGW, errGW := exec.Command("helm", "template", ValueManagedBy, chartPath,
			"--set", "access.httpGateway=envoy-gw", "--set", "access.domain=").CombinedOutput()
		Expect(errGW).To(HaveOccurred())
		Expect(string(outGW)).To(ContainSubstring("access.domain is required"))

		outMeter, errMeter := exec.Command("helm", "template", ValueManagedBy, chartPath,
			"--set", "metering.sink=webhook", "--set", "metering.webhook.url=").CombinedOutput()
		Expect(errMeter).To(HaveOccurred())
		Expect(string(outMeter)).To(ContainSubstring("metering.webhook.url must be an http:// or https:// URL"))
	})
})
