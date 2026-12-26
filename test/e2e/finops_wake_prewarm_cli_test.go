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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
)

type wakeRespJSON struct {
	Namespace string                       `json:"namespace"`
	Name      string                       `json:"name"`
	Phase     devpilotv1alpha1.DevBoxPhase `json:"phase"`
	Ready     bool                         `json:"ready"`
	Message   string                       `json:"message"`
}

func doWakeHTTP(
	method, url, bearerToken string,
	timeout time.Duration,
) (int, wakeRespJSON, error) {
	req, err := http.NewRequestWithContext(env.ctx, method, url, nil)
	if err != nil {
		return 0, wakeRespJSON{}, err
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return 0, wakeRespJSON{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, wakeRespJSON{}, err
	}
	var payload wakeRespJSON
	_ = json.Unmarshal(raw, &payload)
	return resp.StatusCode, payload, nil
}

func httpRouteBackendService(ns, routeName string) (string, error) {
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(httpRouteGVK)
	if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: ns, Name: routeName}, route); err != nil {
		return "", err
	}
	rules, found, err := unstructured.NestedSlice(route.Object, "spec", "rules")
	if err != nil || !found || len(rules) == 0 {
		return "", fmt.Errorf("missing spec.rules on HTTPRoute %s/%s", ns, routeName)
	}
	r0, ok := rules[0].(map[string]any)
	if !ok {
		return "", fmt.Errorf("unexpected rule type on HTTPRoute %s/%s", ns, routeName)
	}
	backends, found, err := unstructured.NestedSlice(r0, "backendRefs")
	if err != nil || !found || len(backends) == 0 {
		return "", fmt.Errorf("missing backendRefs on HTTPRoute %s/%s", ns, routeName)
	}
	b0, ok := backends[0].(map[string]any)
	if !ok {
		return "", fmt.Errorf("unexpected backendRef type on HTTPRoute %s/%s", ns, routeName)
	}
	name, _ := b0["name"].(string)
	return name, nil
}

var _ = Describe("FinOps AutoStop, WakeServer Auto-Wake, ImagePrewarm & kubectl-devbox CLI", func() {
	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			env.dumpNamespaceDiagnostics(env.testNS)
		}
	})

	It("should enforce autoStopAt, switch HTTPRoute to WakeServer, and validate Wake API contract", func() {
		env.requireOverlayNRI()
		if !env.hasWakeServer {
			Skip("WakeServer is not enabled on controller-manager")
		}

		wakeBoxName := "e2e-wake-" + randomHex(3)
		noWakeBoxName := "e2e-nowake-" + randomHex(3)
		userStoppedName := "e2e-ustop-" + randomHex(3)

		DeferCleanup(func() {
			env.forceDeleteDevBox(env.testNS, wakeBoxName)
			env.forceDeleteDevBox(env.testNS, noWakeBoxName)
			env.forceDeleteDevBox(env.testNS, userStoppedName)
			env.assertNoDevBoxOrphans(env.testNS, wakeBoxName)
			env.assertNoDevBoxOrphans(env.testNS, noWakeBoxName)
			env.assertNoDevBoxOrphans(env.testNS, userStoppedName)
		})

		By("creating an autoWake=true DevBox with an HTTP port, plus control boxes for 403 and 409 checks")
		wakeBox := env.newMinimalDevBox(wakeBoxName)
		wakeBox.Spec.Access = devpilotv1alpha1.DevBoxAccess{
			AutoWake: true,
			Ports: []devpilotv1alpha1.DevBoxPort{
				{Name: "web", Port: 8080, Protocol: devpilotv1alpha1.PortProtocolHTTP},
			},
		}
		Expect(env.k8sClient.Create(env.ctx, wakeBox)).To(Succeed())

		noWakeBox := env.newMinimalDevBox(noWakeBoxName)
		noWakeBox.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		noWakeBox.Spec.Access.AutoWake = false
		Expect(env.k8sClient.Create(env.ctx, noWakeBox)).To(Succeed())

		userStoppedBox := env.newMinimalDevBox(userStoppedName)
		userStoppedBox.Spec.DesiredState = devpilotv1alpha1.DesiredStateStopped
		userStoppedBox.Spec.Access.AutoWake = true
		Expect(env.k8sClient.Create(env.ctx, userStoppedBox)).To(Succeed())

		env.waitForDevBoxPhase(env.testNS, wakeBoxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)
		env.waitForDevBoxPhase(env.testNS, noWakeBoxName, devpilotv1alpha1.PhaseStopped, false, shortTimeout)
		env.waitForDevBoxPhase(env.testNS, userStoppedName, devpilotv1alpha1.PhaseStopped, false, shortTimeout)

		if env.hasHTTPGateway && env.wakeServiceName != "" {
			By("verifying HTTPRoute targets the DevBox Service while Ready")
			Eventually(func(g Gomega) {
				backend, err := httpRouteBackendService(env.testNS, wakeBoxName+"-web")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(backend).To(Equal(wakeBoxName))
			}, shortTimeout, pollInterval).Should(Succeed())
		}

		By("setting autoStopAt to +10s so FinOps automatically stops the DevBox with StopReason=Scheduled")
		var cur devpilotv1alpha1.DevBox
		Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.testNS, Name: wakeBoxName}, &cur)).To(Succeed())
		orig := cur.DeepCopy()
		stopAt := metav1.NewTime(time.Now().UTC().Add(10 * time.Second))
		cur.Spec.Lifecycle.AutoStopAt = &stopAt
		Expect(env.k8sClient.Patch(env.ctx, &cur, client.MergeFrom(orig))).To(Succeed())

		stopped := env.waitForDevBoxPhase(env.testNS, wakeBoxName, devpilotv1alpha1.PhaseStopped, false, defaultTimeout)
		Expect(stopped.Status.StopReason).To(Equal(devpilotv1alpha1.StopReasonScheduled))

		if env.hasHTTPGateway && env.wakeServiceName != "" {
			By("verifying HTTPRoute switches backend to devbox-wake Service when Stopped")
			Eventually(func(g Gomega) {
				backend, err := httpRouteBackendService(env.testNS, wakeBoxName+"-web")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(backend).To(Equal(env.wakeServiceName))
			}, shortTimeout, pollInterval).Should(Succeed())
		}

		By("port-forwarding to WakeServer and exercising the full HTTP contract")
		mgrPod, err := env.getReadyManagerPod()
		Expect(err).NotTo(HaveOccurred())
		wakeAddr, closePF, err := env.portForwardPod(env.managerNS, mgrPod.Name, 8082)
		Expect(err).NotTo(HaveOccurred())
		defer closePF()

		baseURL := "http://" + wakeAddr
		wakePath := baseURL + "/wake/" + env.testNS + "/"

		// 1. GET /wake/... -> 405 Method Not Allowed
		code, _, err := doWakeHTTP(http.MethodGet, wakePath+wakeBoxName, env.wakeAuthToken, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusMethodNotAllowed))

		// 2. Auth checks (when wake token is configured)
		if env.wakeAuthToken != "" {
			code, _, err = doWakeHTTP(http.MethodPost, wakePath+wakeBoxName, "", 10*time.Second)
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(http.StatusUnauthorized))

			code, _, err = doWakeHTTP(http.MethodPost, wakePath+wakeBoxName, "wrong-token", 10*time.Second)
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(http.StatusUnauthorized))
		}

		// 3. Invalid namespace / name -> 400 Bad Request
		code, _, err = doWakeHTTP(http.MethodPost, baseURL+"/wake/BAD_NS/"+wakeBoxName, env.wakeAuthToken, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusBadRequest))

		// 4. Non-existent DevBox -> 404 Not Found
		code, _, err = doWakeHTTP(http.MethodPost, wakePath+"does-not-exist", env.wakeAuthToken, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusNotFound))

		// 5. autoWake=false -> 403 Forbidden (fail-closed)
		code, _, err = doWakeHTTP(http.MethodPost, wakePath+noWakeBoxName, env.wakeAuthToken, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusForbidden))

		// 6. Manually stopped (UserStopped) -> 409 Conflict
		code, _, err = doWakeHTTP(http.MethodPost, wakePath+userStoppedName, env.wakeAuthToken, 10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusConflict))

		// 7. Stop cooldown -> 503 if still inside 30s window, then wait until past cooldown.
		if stopped.Status.StoppedAt != nil {
			elapsed := time.Since(stopped.Status.StoppedAt.Time)
			if elapsed < 25*time.Second {
				code, respBody, err := doWakeHTTP(
					http.MethodPost,
					wakePath+wakeBoxName,
					env.wakeAuthToken,
					10*time.Second,
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(code).To(Equal(http.StatusServiceUnavailable))
				Expect(respBody.Message).To(ContainSubstring("recently stopped"))
			}
			waitLeft := 32*time.Second - time.Since(stopped.Status.StoppedAt.Time)
			if waitLeft > 0 {
				By(fmt.Sprintf("waiting %s for 30s stop cooldown before concurrent auto-wake", waitLeft.Round(time.Second)))
				time.Sleep(waitLeft)
			}
		}

		// 8. Concurrent 10-way singleflight wake storm -> all 200 OK with Ready=true!
		By("sending 10 concurrent POST /wake?wait=true&timeout=120s requests to verify singleflight deduplication")
		wakeURL := fmt.Sprintf("%s/wake/%s/%s?wait=true&timeout=120s", baseURL, env.testNS, wakeBoxName)
		const concurrency = 10
		codes := make([]int, concurrency)
		payloads := make([]wakeRespJSON, concurrency)
		errs := make([]error, concurrency)
		var wg sync.WaitGroup
		for i := range concurrency {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				codes[idx], payloads[idx], errs[idx] = doWakeHTTP(http.MethodPost, wakeURL, env.wakeAuthToken, 130*time.Second)
			}(i)
		}
		wg.Wait()
		for i := range concurrency {
			Expect(errs[i]).NotTo(HaveOccurred(), "concurrent wake #%d failed", i)
			Expect(codes[i]).To(Equal(http.StatusOK), "concurrent wake #%d msg=%q", i, payloads[i].Message)
			Expect(payloads[i].Ready).To(BeTrue(), "concurrent wake #%d not ready", i)
			Expect(payloads[i].Phase).To(Equal(devpilotv1alpha1.PhaseRunning))
		}

		if env.hasHTTPGateway && env.wakeServiceName != "" {
			By("verifying HTTPRoute switches back from WakeServer to DevBox Service once Ready")
			Eventually(func(g Gomega) {
				backend, err := httpRouteBackendService(env.testNS, wakeBoxName+"-web")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(backend).To(Equal(wakeBoxName))
			}, shortTimeout, pollInterval).Should(Succeed())
		}
	})

	It("should roll out ImagePrewarm (both one-shot and pinImage sentinel) and clean up all pods via finalizer", func() {
		if len(env.workerNodes) == 0 {
			Skip("no untainted Ready worker nodes discovered")
		}
		targetNode := env.workerNodes[0]

		By("creating one-shot ImagePrewarm (pinImage=false) targeting one worker node")
		oneshotName := "devbox-e2e-ipw-" + randomHex(3)
		oneshot := &devpilotv1alpha1.ImagePrewarm{
			ObjectMeta: metav1.ObjectMeta{
				Name:   oneshotName,
				Labels: map[string]string{labelE2E: strTrue, labelE2ERun: env.runID},
			},
			Spec: devpilotv1alpha1.ImagePrewarmSpec{
				Image:          env.prewarmImage,
				NodeSelector:   map[string]string{"kubernetes.io/hostname": targetNode},
				MaxConcurrency: 1,
				PinImage:       false,
			},
		}
		Expect(env.k8sClient.Create(env.ctx, oneshot)).To(Succeed())
		env.trackPrewarm(oneshotName)
		DeferCleanup(func() {
			_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, oneshot))
		})

		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.ImagePrewarm
			g.Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Name: oneshotName}, &cur)).To(Succeed())
			g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.ImagePrewarmPhaseCompleted), "msg=%s", cur.Status.Message)
			g.Expect(cur.Status.DesiredNodes).To(Equal(int32(1)))
			g.Expect(cur.Status.WarmedNodes).To(Equal(int32(1)))
			g.Expect(cur.Status.ResolvedDigest).To(ContainSubstring("sha256:"))
		}, defaultTimeout, pollInterval).Should(Succeed())

		Expect(env.k8sClient.Delete(env.ctx, oneshot)).To(Succeed())
		Eventually(func() bool {
			var cur devpilotv1alpha1.ImagePrewarm
			return apierrors.IsNotFound(env.k8sClient.Get(env.ctx, types.NamespacedName{Name: oneshotName}, &cur))
		}, shortTimeout, pollInterval).Should(BeTrue())

		By("creating pinned ImagePrewarm (pinImage=true) and verifying sentinel pod cleanup on deletion")
		pinnedName := "devbox-e2e-pin-" + randomHex(3)
		pinned := &devpilotv1alpha1.ImagePrewarm{
			ObjectMeta: metav1.ObjectMeta{
				Name:   pinnedName,
				Labels: map[string]string{labelE2E: strTrue, labelE2ERun: env.runID},
			},
			Spec: devpilotv1alpha1.ImagePrewarmSpec{
				Image:          env.prewarmImage,
				NodeSelector:   map[string]string{"kubernetes.io/hostname": targetNode},
				MaxConcurrency: 1,
				PinImage:       true,
			},
		}
		Expect(env.k8sClient.Create(env.ctx, pinned)).To(Succeed())
		env.trackPrewarm(pinnedName)
		DeferCleanup(func() {
			_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, pinned))
		})

		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.ImagePrewarm
			g.Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Name: pinnedName}, &cur)).To(Succeed())
			g.Expect(cur.Status.Phase).To(Equal(devpilotv1alpha1.ImagePrewarmPhaseCompleted), "msg=%s", cur.Status.Message)
			var pods corev1.PodList
			g.Expect(env.k8sClient.List(
				env.ctx, &pods,
				client.InNamespace(env.managerNS),
				client.MatchingLabels{devpilotv1alpha1.LabelImagePrewarm: pinnedName},
			)).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(1))
			g.Expect(pods.Items[0].Status.Phase).To(Equal(corev1.PodRunning))
		}, defaultTimeout, pollInterval).Should(Succeed())

		Expect(env.k8sClient.Delete(env.ctx, pinned)).To(Succeed())
		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.ImagePrewarm
			g.Expect(apierrors.IsNotFound(env.k8sClient.Get(env.ctx, types.NamespacedName{Name: pinnedName}, &cur))).To(BeTrue())
			var pods corev1.PodList
			g.Expect(env.k8sClient.List(
				env.ctx, &pods,
				client.InNamespace(env.managerNS),
				client.MatchingLabels{devpilotv1alpha1.LabelImagePrewarm: pinnedName},
			)).To(Succeed())
			g.Expect(pods.Items).To(BeEmpty(), "all pinned sentinel pods must be cleaned up by PrewarmFinalizer")
		}, defaultTimeout, pollInterval).Should(Succeed())
	})

	It("should drive real lifecycle workflows via compiled kubectl-devbox CLI binary", func() {
		env.requireOverlayNRI()
		boxName := "e2e-cli-" + randomHex(3)
		_, pubKey := generateSSHKeyPair()
		box := env.newMinimalDevBox(boxName)
		box.Spec.Access.SSH = &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{pubKey}}
		Expect(env.k8sClient.Create(env.ctx, box)).To(Succeed())
		DeferCleanup(func() {
			env.forceDeleteDevBox(env.testNS, boxName)
			env.assertNoDevBoxOrphans(env.testNS, boxName)
		})

		env.waitForDevBoxPhase(env.testNS, boxName, devpilotv1alpha1.PhaseRunning, true, defaultTimeout)

		By("testing list (table and json), status (table, json, yaml), and invalid usage exit code")
		stdout, stderr, code := env.runCLI(nil, "list")
		Expect(code).To(Equal(0), "stderr=%s", stderr)
		Expect(stdout).To(ContainSubstring(boxName))

		stdout, stderr, code = env.runCLI(nil, "status", boxName, "-o", "json")
		Expect(code).To(Equal(0), "stderr=%s", stderr)
		var parsed devpilotv1alpha1.DevBox
		Expect(json.Unmarshal([]byte(stdout), &parsed)).To(Succeed())
		Expect(parsed.Name).To(Equal(boxName))
		Expect(parsed.Status.Phase).To(Equal(devpilotv1alpha1.PhaseRunning))

		_, _, badCode := env.runCLI(nil, "nonexistent-subcmd")
		Expect(badCode).To(Equal(2))

		By("testing ssh --write-ssh-config idempotency into an isolated temp HOME")
		tmpHome, err := os.MkdirTemp("", "devbox-e2e-home-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(tmpHome) })

		stdout, stderr, code = env.runCLI([]string{"HOME=" + tmpHome}, "ssh", boxName, "--write-ssh-config")
		Expect(code).To(Equal(0), "stderr=%s stdout=%s", stderr, stdout)
		cfgPath := filepath.Join(tmpHome, ".ssh", "config")
		cfgBytes, err := os.ReadFile(cfgPath)
		Expect(err).NotTo(HaveOccurred())
		hostAlias := fmt.Sprintf("Host devbox.%s.%s", env.testNS, boxName)
		Expect(string(cfgBytes)).To(ContainSubstring(hostAlias))

		// Second invocation must be idempotent (single Host entry).
		_, stderr, code = env.runCLI([]string{"HOME=" + tmpHome}, "ssh", boxName, "--write-ssh-config")
		Expect(code).To(Equal(0), "stderr=%s", stderr)
		cfgBytes2, err := os.ReadFile(cfgPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Count(string(cfgBytes2), hostAlias)).To(Equal(1))

		By("testing stop --wait, start --wait, and restart --wait via kubectl-devbox")
		_, stderr, code = env.runCLI(nil, "stop", boxName, "--wait", "--timeout", "120s")
		Expect(code).To(Equal(0), "stderr=%s", stderr)

		_, stderr, code = env.runCLI(nil, "start", boxName, "--wait", "--timeout", "180s")
		Expect(code).To(Equal(0), "stderr=%s", stderr)

		_, stderr, code = env.runCLI(nil, "restart", boxName, "--wait", "--timeout", "180s")
		Expect(code).To(Equal(0), "stderr=%s", stderr)

		_, stderr, code = env.runCLI(nil, "logs", boxName, "--tail", "10")
		Expect(code).To(Equal(0), "stderr=%s", stderr)

		if len(env.workerNodes) > 0 {
			By("testing kubectl-devbox prewarm --node-selector --concurrency 1 --wait")
			cliPrewarmName := "devbox-e2e-cli-ipw-" + randomHex(3)
			env.trackPrewarm(cliPrewarmName)
			DeferCleanup(func() {
				ipw := &devpilotv1alpha1.ImagePrewarm{ObjectMeta: metav1.ObjectMeta{Name: cliPrewarmName}}
				_ = client.IgnoreNotFound(env.k8sClient.Delete(env.ctx, ipw))
			})

			stdout, stderr, code = env.runCLI(
				nil,
				"prewarm", env.prewarmImage,
				"--name", cliPrewarmName,
				"--node-selector", "kubernetes.io/hostname="+env.workerNodes[0],
				"--concurrency", "1",
				"--wait",
				"--timeout", "180s",
			)
			Expect(code).To(Equal(0), "stderr=%s stdout=%s", stderr, stdout)
			Expect(stdout).To(ContainSubstring(cliPrewarmName))
			Expect(stdout).To(ContainSubstring("completed"))

			var createdIPW devpilotv1alpha1.ImagePrewarm
			Expect(env.k8sClient.Get(env.ctx, types.NamespacedName{Name: cliPrewarmName}, &createdIPW)).To(Succeed())
			Expect(createdIPW.Status.Phase).To(Equal(devpilotv1alpha1.ImagePrewarmPhaseCompleted))
			Expect(createdIPW.Status.WarmedNodes).To(Equal(int32(1)))
			Expect(createdIPW.Status.ResolvedDigest).To(ContainSubstring("sha256:"))

			Expect(env.k8sClient.Delete(env.ctx, &createdIPW)).To(Succeed())
			Eventually(func() bool {
				var cur devpilotv1alpha1.ImagePrewarm
				return apierrors.IsNotFound(env.k8sClient.Get(env.ctx, types.NamespacedName{Name: cliPrewarmName}, &cur))
			}, shortTimeout, pollInterval).Should(BeTrue())
		}
	})
})
