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
	"context"
	"fmt"
	"os"
	"os/exec"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/scclabs/devbox/test/utils"
)

var (
	// managerImage is the manager image to be built and loaded for Kind testing.
	managerImage = "example.com/devbox:v0.0.1"
	// shouldCleanupCertManager tracks whether CertManager was installed by this suite.
	shouldCleanupCertManager = false
)

// TestE2E runs the e2e test suite to validate DevBox end-to-end.
//
// Execution modes:
//   - Existing cluster mode (default for non-Kind contexts such as bz1-dev1, or E2E_MODE=existing):
//     Strictly non-destructive. Uses the already-deployed operator and webhooks, isolates all
//     test resources inside an ephemeral devbox-e2e-<runID> namespace, and verifies zero orphans
//     after cleanup. Never installs/uninstalls CRDs or touches devbox-system workloads.
//   - Kind mode (default for kind-* contexts, or E2E_MODE=kind):
//     Builds and loads managerImage into the Kind cluster, installs cert-manager if absent,
//     and deploys/undeploys CRDs and controller-manager inside the isolated Kind cluster.
//
// Optional environment overrides:
//   - E2E_MODE=existing|kind
//   - E2E_KUBE_CONTEXT=<context>
//   - E2E_MANAGER_NAMESPACE=devbox-system
//   - E2E_BASE_IMAGE=docker.io/library/debian:12-slim
//   - E2E_REBASE_IMAGE=docker.io/library/debian:12.8-slim
//   - E2E_PREWARM_IMAGE=docker.io/library/busybox:1.37.0
//   - KUBECTL_KUBERC=true
//   - CERT_MANAGER_INSTALL_SKIP=true
func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	_, _ = fmt.Fprintf(GinkgoWriter, "Starting devbox e2e test suite\n")
	RunSpecs(t, "e2e suite")
}

var _ = BeforeSuite(func() {
	configureKubectlKubeRC()

	var err error
	env, err = newE2EEnv(context.Background())
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to initialize E2E environment")

	if env.mode == modeKind {
		By("building the manager image")
		cmd := exec.Command("make", "docker-build", fmt.Sprintf("IMG=%s", managerImage))
		_, err = utils.Run(cmd)
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to build the manager image")

		By("loading the manager image on Kind")
		err = utils.LoadImageToKindClusterWithName(managerImage)
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to load the manager image into Kind")

		setupCertManager()
	} else {
		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"Running non-destructive E2E suite against existing cluster context %q (namespace %q)\n",
			env.kubeCtx, env.testNS,
		)
	}

	By("building kubectl-devbox CLI binary for live E2E checks")
	ExpectWithOffset(1, env.buildCLIBinary()).To(Succeed())

	By("discovering cluster capabilities")
	env.discoverCapabilities()

	By("creating isolated E2E namespace " + env.testNS)
	ExpectWithOffset(1, env.createTestNamespace()).To(Succeed())
})

var _ = AfterSuite(func() {
	if env != nil {
		By("cleaning up all E2E resources and verifying zero orphans")
		env.cleanupAll()
	}
	if env != nil && env.mode == modeKind {
		teardownCertManager()
	}
})

// Disable kubectl kuberc by default for test isolation.
// This prevents local kubectl configurations from affecting test behavior.
// To enable kuberc, set: KUBECTL_KUBERC=true
func configureKubectlKubeRC() {
	if os.Getenv("KUBECTL_KUBERC") != strTrue {
		By("disabling kubectl kuberc for test isolation")
		err := os.Setenv("KUBECTL_KUBERC", "false")
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to disable kubectl kuberc")
		_, _ = fmt.Fprintf(GinkgoWriter,
			"kubectl kuberc disabled for consistent test behavior (override with KUBECTL_KUBERC=true)\n")
	} else {
		_, _ = fmt.Fprintf(GinkgoWriter, "kubectl kuberc enabled (KUBECTL_KUBERC=true)\n")
	}
}

// setupCertManager installs CertManager if needed for webhook tests in Kind mode.
// Skips installation if CERT_MANAGER_INSTALL_SKIP=true or if already present.
func setupCertManager() {
	if os.Getenv("CERT_MANAGER_INSTALL_SKIP") == strTrue {
		_, _ = fmt.Fprintf(GinkgoWriter, "Skipping CertManager installation (CERT_MANAGER_INSTALL_SKIP=true)\n")
		return
	}

	By("checking if CertManager is already installed")
	if utils.IsCertManagerCRDsInstalled() {
		_, _ = fmt.Fprintf(GinkgoWriter, "CertManager is already installed. Skipping installation.\n")
		return
	}

	// Mark for cleanup before installation to handle interruptions and partial installs.
	shouldCleanupCertManager = true

	By("installing CertManager")
	Expect(utils.InstallCertManager()).To(Succeed(), "Failed to install CertManager")
}

// teardownCertManager uninstalls CertManager if it was installed by setupCertManager.
// This ensures we only remove what we installed.
func teardownCertManager() {
	if !shouldCleanupCertManager {
		_, _ = fmt.Fprintf(GinkgoWriter, "Skipping CertManager cleanup (not installed by this suite)\n")
		return
	}

	By("uninstalling CertManager")
	utils.UninstallCertManager()
}
