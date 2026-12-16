//go:build e2e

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

package e2e

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/scclabs/devbox/test/utils"
)

// namespace where the project is deployed in
const namespace = "devbox-system"

// metricsServiceName is the default Kustomize name of the metrics service of the project
const metricsServiceName = "devbox-controller-manager-metrics-service"

var _ = Describe("Manager", Ordered, func() {
	var controllerPodName string

	BeforeAll(func() {
		if env.mode == modeKind {
			By("creating manager namespace")
			cmd := exec.Command("kubectl", "create", "ns", namespace)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create namespace")

			By("labeling the namespace to enforce the restricted security policy")
			cmd = exec.Command("kubectl", "label", "--overwrite", "ns", namespace,
				"pod-security.kubernetes.io/enforce=restricted")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to label namespace with restricted policy")

			By("installing CRDs")
			cmd = exec.Command("make", "install")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs")

			By("deploying the controller-manager")
			cmd = exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", managerImage))
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to deploy the controller-manager")

			env.discoverCapabilities()
		}
	})

	AfterAll(func() {
		if env.mode == modeKind {
			By("undeploying the controller-manager")
			cmd := exec.Command("make", "undeploy")
			_, _ = utils.Run(cmd)

			By("uninstalling CRDs")
			cmd = exec.Command("make", "uninstall")
			_, _ = utils.Run(cmd)

			By("removing manager namespace")
			cmd = exec.Command("kubectl", "delete", "ns", namespace)
			_, _ = utils.Run(cmd)
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() && controllerPodName != "" {
			By("Fetching controller manager pod logs on failure")
			if raw, err := env.clientset.CoreV1().Pods(env.managerNS).GetLogs(
				controllerPodName,
				&corev1.PodLogOptions{TailLines: new(int64(80))},
			).DoRaw(env.ctx); err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Controller logs (%s):\n%s\n", controllerPodName, string(raw))
			}
		}
	})

	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)

	Context("Control Plane Health, Webhooks & Metrics", func() {
		It("should have healthy controller-manager pod(s) and active leader lease", func() {
			Eventually(func(g Gomega) {
				pod, err := env.getReadyManagerPod()
				g.Expect(err).NotTo(HaveOccurred())
				controllerPodName = pod.Name
				g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning))
			}, 3*time.Minute, time.Second).Should(Succeed())

			By("verifying leader election lease is actively held when multiple replicas exist")
			var lease coordinationv1.Lease
			if err := env.k8sClient.Get(
				env.ctx,
				types.NamespacedName{Namespace: env.managerNS, Name: "devbox.scclabs.dev"},
				&lease,
			); err == nil {
				Expect(lease.Spec.HolderIdentity).NotTo(BeNil())
				Expect(*lease.Spec.HolderIdentity).NotTo(BeEmpty())
			}
		})

		It("should have webhook certificates, endpoints, and CA bundles configured", func() {
			if !env.hasWebhooks {
				Skip("admission webhooks are not installed in this cluster")
			}

			By("verifying webhook-server-cert Secret exists")
			Eventually(func(g Gomega) {
				var sec corev1.Secret
				g.Expect(env.k8sClient.Get(
					env.ctx,
					types.NamespacedName{Namespace: env.managerNS, Name: "webhook-server-cert"},
					&sec,
				)).To(Succeed())
				g.Expect(sec.Data).To(HaveKey("tls.crt"))
				g.Expect(sec.Data).To(HaveKey("tls.key"))
			}).Should(Succeed())

			By("verifying mutating webhook configuration has CA bundle injected")
			Eventually(func(g Gomega) {
				var mwc admissionregistrationv1.MutatingWebhookConfiguration
				g.Expect(env.k8sClient.Get(
					env.ctx,
					types.NamespacedName{Name: "devbox-mutating-webhook-configuration"},
					&mwc,
				)).To(Succeed())
				g.Expect(mwc.Webhooks).NotTo(BeEmpty())
				for _, wh := range mwc.Webhooks {
					g.Expect(len(wh.ClientConfig.CABundle)).To(BeNumerically(">", 10))
				}
			}).Should(Succeed())

			By("verifying validating webhook configuration has CA bundles injected")
			Eventually(func(g Gomega) {
				var vwc admissionregistrationv1.ValidatingWebhookConfiguration
				g.Expect(env.k8sClient.Get(
					env.ctx,
					types.NamespacedName{Name: "devbox-validating-webhook-configuration"},
					&vwc,
				)).To(Succeed())
				g.Expect(vwc.Webhooks).NotTo(BeEmpty())
				for _, wh := range vwc.Webhooks {
					g.Expect(len(wh.ClientConfig.CABundle)).To(BeNumerically(">", 10))
				}
			}).Should(Succeed())

			// +kubebuilder:scaffold:e2e-metrics-webhooks-readiness
			// +kubebuilder:scaffold:e2e-webhooks-checks
		})

		It("should serve authenticated Prometheus business metrics over HTTPS", func() {
			if env.metricsRoleName == "" {
				Skip("devbox-metrics-reader ClusterRole not found")
			}

			By("creating an ephemeral ServiceAccount and ClusterRoleBinding for metrics scraping")
			saName := "e2e-metrics-" + env.runID
			crbName := "devbox-e2e-metrics-" + env.runID
			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: env.testNS},
			}
			Expect(env.k8sClient.Create(env.ctx, sa)).To(Succeed())
			DeferCleanup(func() {
				_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, sa))
			})

			crb := &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:   crbName,
					Labels: map[string]string{labelE2E: strTrue, labelE2ERun: env.runID},
				},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     env.metricsRoleName,
				},
				Subjects: []rbacv1.Subject{{
					Kind:      rbacv1.ServiceAccountKind,
					Name:      saName,
					Namespace: env.testNS,
				}},
			}
			Expect(env.k8sClient.Create(env.ctx, crb)).To(Succeed())
			env.trackCRB(crbName)
			DeferCleanup(func() {
				_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, crb))
			})

			token, err := env.requestServiceAccountToken(env.testNS, saName)
			Expect(err).NotTo(HaveOccurred())
			Expect(token).NotTo(BeEmpty())

			pod, err := env.getReadyManagerPod()
			Expect(err).NotTo(HaveOccurred())
			controllerPodName = pod.Name

			By("port-forwarding directly to the controller-manager metrics port 8443")
			localAddr, closePF, err := env.portForwardPod(env.managerNS, pod.Name, 8443)
			Expect(err).NotTo(HaveOccurred())
			defer closePF()

			httpClient := &http.Client{
				Timeout: 15 * time.Second,
				Transport: &http.Transport{
					TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
				},
			}

			By("verifying unauthenticated /metrics requests are rejected")
			unauthReq, err := http.NewRequestWithContext(env.ctx, http.MethodGet, "https://"+localAddr+"/metrics", nil)
			Expect(err).NotTo(HaveOccurred())
			unauthResp, err := httpClient.Do(unauthReq)
			Expect(err).NotTo(HaveOccurred())
			_ = unauthResp.Body.Close()
			Expect(unauthResp.StatusCode).To(SatisfyAny(Equal(http.StatusUnauthorized), Equal(http.StatusForbidden)))

			By("verifying authenticated /metrics scrape returns Prometheus business metrics")
			Eventually(func(g Gomega) {
				req, reqErr := http.NewRequestWithContext(env.ctx, http.MethodGet, "https://"+localAddr+"/metrics", nil)
				g.Expect(reqErr).NotTo(HaveOccurred())
				req.Header.Set("Authorization", "Bearer "+token)
				resp, doErr := httpClient.Do(req)
				g.Expect(doErr).NotTo(HaveOccurred())
				defer func() { _ = resp.Body.Close() }()
				body, readErr := io.ReadAll(resp.Body)
				g.Expect(readErr).NotTo(HaveOccurred())
				g.Expect(resp.StatusCode).To(Equal(http.StatusOK), "body=%s", string(body))

				metricsText := string(body)
				g.Expect(metricsText).To(ContainSubstring("controller_runtime_reconcile_total"))
				g.Expect(metricsText).To(ContainSubstring("devbox_instances"))
			}, shortTimeout, pollInterval).Should(Succeed())

			// Also verify metrics Service object exists.
			var svc corev1.Service
			err = env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.managerNS, Name: env.metricsSvcName}, &svc)
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(err)).To(BeFalse())
		})

		It("should serve WakeServer /healthz when auto-wake is enabled", func() {
			if !env.hasWakeServer {
				Skip("WakeServer is not enabled on controller-manager")
			}

			pod, err := env.getReadyManagerPod()
			Expect(err).NotTo(HaveOccurred())
			localAddr, closePF, err := env.portForwardPod(env.managerNS, pod.Name, 8082)
			Expect(err).NotTo(HaveOccurred())
			defer closePF()

			req, err := http.NewRequestWithContext(env.ctx, http.MethodGet, "http://"+localAddr+"/healthz", nil)
			Expect(err).NotTo(HaveOccurred())
			resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(string(body)).To(ContainSubstring("ok"))
		})
	})
})
