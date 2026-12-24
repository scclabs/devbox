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
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport/spdy"
	"sigs.k8s.io/controller-runtime/pkg/client"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/test/utils"
)

const (
	labelE2E    = "devbox.scclabs.dev/e2e"
	labelE2ERun = "devbox.scclabs.dev/e2e-run"

	// Default small Linux images with GNU sleep infinity and /bin/bash that
	// pass strict non-latest tag policies (and resolve fast via registry mirrors).
	defaultBaseImage       = "docker.io/library/debian:12-slim"
	defaultRebaseImage     = "docker.io/library/debian:12.8-slim"
	defaultPrewarmImage    = "docker.io/library/busybox:1.37.0"
	defaultRootDiskSizeStr = "2Gi"

	defaultTimeout = 3 * time.Minute
	shortTimeout   = 60 * time.Second
	pollInterval   = 1 * time.Second

	modeKind     = "kind"
	modeExisting = "existing"

	strTrue         = "true"
	shellBin        = "/bin/sh"
	dataMountPath   = "/data"
	dummyDevBoxName = "dummy"
	devboxContainer = "devbox"
	loopbackIP      = "127.0.0.1"

	httpRouteKind      = "HTTPRoute"
	grpcRouteKind      = "GRPCRoute"
	sshRouteKind       = "SSHRoute"
	referenceGrantKind = "ReferenceGrant"
	gatewayAPIGroup    = "gateway.networking.k8s.io"
	sshgwGroup         = "sshgw.scclabs.dev"
)

var (
	httpRouteGVK      = schema.GroupVersionKind{Group: gatewayAPIGroup, Version: "v1", Kind: httpRouteKind}
	grpcRouteGVK      = schema.GroupVersionKind{Group: gatewayAPIGroup, Version: "v1", Kind: grpcRouteKind}
	referenceGrantGVK = schema.GroupVersionKind{Group: gatewayAPIGroup, Version: "v1beta1", Kind: referenceGrantKind}
	sshRouteGVK       = schema.GroupVersionKind{Group: sshgwGroup, Version: "v1alpha1", Kind: sshRouteKind}
)

// e2eEnv holds clients, run isolation metadata, and auto-discovered cluster
// capabilities for the live E2E suite.
type e2eEnv struct {
	ctx        context.Context
	restCfg    *rest.Config
	k8sClient  client.Client
	clientset  kubernetes.Interface
	scheme     *runtime.Scheme
	kubeCtx    string
	kubeconfig string
	mode       string
	runID      string
	testNS     string
	managerNS  string
	cliBinPath string

	baseImage    string
	rebaseImage  string
	prewarmImage string

	// Discovered control plane & data plane capabilities.
	hasOverlayNRI     bool
	hasDockerNRI      bool
	hasResViewNRI     bool
	hasWebhooks       bool
	hasSnapshots      bool
	hasHTTPGateway    bool
	hasSSHGateway     bool
	hasWakeServer     bool
	wakeAuthToken     string
	wakeServiceName   string
	metricsSvcName    string
	metricsRoleName   string
	defaultRootSC     string
	commitAllowedRepo string
	maxIdleMinutes    int32
	diagnosticsIntv   time.Duration
	workerNodes       []string

	// Cluster-scoped objects created during the suite, guaranteed to be cleaned up.
	createdTemplates []string
	createdPrewarms  []string
	createdCRBs      []string
}

var env *e2eEnv

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, err := rand.Read(b)
	Expect(err).NotTo(HaveOccurred())
	return hex.EncodeToString(b)
}

func detectKubeContext() (string, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := loadingRules.Load()
	if err != nil {
		return "", fmt.Errorf("load kubeconfig: %w", err)
	}
	if ctxOverride := strings.TrimSpace(os.Getenv("E2E_KUBE_CONTEXT")); ctxOverride != "" {
		return ctxOverride, nil
	}
	return cfg.CurrentContext, nil
}

func resolveE2EMode(kubeCtx string) (string, error) {
	explicit := strings.ToLower(strings.TrimSpace(os.Getenv("E2E_MODE")))
	isKindCtx := strings.HasPrefix(kubeCtx, "kind-")
	switch explicit {
	case "":
		if isKindCtx {
			return modeKind, nil
		}
		return modeExisting, nil
	case modeKind:
		if !isKindCtx {
			return "", fmt.Errorf(
				"SAFETY GUARD: E2E_MODE=kind is forbidden against non-Kind context %q; "+
					"use a kind-* context or E2E_MODE=existing",
				kubeCtx,
			)
		}
		return modeKind, nil
	case modeExisting:
		return modeExisting, nil
	default:
		return "", fmt.Errorf("unsupported E2E_MODE %q (expected %q or %q)", explicit, modeExisting, modeKind)
	}
}

func newE2EEnv(ctx context.Context) (*e2eEnv, error) {
	kubeCtx, err := detectKubeContext()
	if err != nil {
		return nil, err
	}
	mode, err := resolveE2EMode(kubeCtx)
	if err != nil {
		return nil, err
	}

	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	kubeconfig := strings.TrimSpace(os.Getenv("KUBECONFIG"))
	if kubeconfig == "" {
		kubeconfig = loadingRules.GetDefaultFilename()
	}
	overrides := &clientcmd.ConfigOverrides{}
	if kubeCtx != "" {
		overrides.CurrentContext = kubeCtx
	}
	restCfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("build rest config for context %q: %w", kubeCtx, err)
	}
	restCfg.QPS = 50
	restCfg.Burst = 100

	sch := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(sch); err != nil {
		return nil, err
	}
	if err := devpilotv1alpha1.AddToScheme(sch); err != nil {
		return nil, err
	}
	if err := snapshotv1.AddToScheme(sch); err != nil {
		return nil, err
	}
	if err := admissionregistrationv1.AddToScheme(sch); err != nil {
		return nil, err
	}
	if err := appsv1.AddToScheme(sch); err != nil {
		return nil, err
	}
	if err := batchv1.AddToScheme(sch); err != nil {
		return nil, err
	}
	if err := coordinationv1.AddToScheme(sch); err != nil {
		return nil, err
	}
	if err := networkingv1.AddToScheme(sch); err != nil {
		return nil, err
	}
	if err := rbacv1.AddToScheme(sch); err != nil {
		return nil, err
	}
	if err := storagev1.AddToScheme(sch); err != nil {
		return nil, err
	}

	k8sClient, err := client.New(restCfg, client.Options{Scheme: sch})
	if err != nil {
		return nil, fmt.Errorf("create controller-runtime client: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("create kubernetes clientset: %w", err)
	}

	runID := randomHex(4)
	managerNS := strings.TrimSpace(os.Getenv("E2E_MANAGER_NAMESPACE"))
	if managerNS == "" {
		managerNS = namespace
	}

	baseImg := strings.TrimSpace(os.Getenv("E2E_BASE_IMAGE"))
	if baseImg == "" {
		baseImg = defaultBaseImage
	}
	rebaseImg := strings.TrimSpace(os.Getenv("E2E_REBASE_IMAGE"))
	if rebaseImg == "" {
		rebaseImg = defaultRebaseImage
	}
	prewarmImg := strings.TrimSpace(os.Getenv("E2E_PREWARM_IMAGE"))
	if prewarmImg == "" {
		prewarmImg = defaultPrewarmImage
	}

	return &e2eEnv{
		ctx:          ctx,
		restCfg:      restCfg,
		k8sClient:    k8sClient,
		clientset:    clientset,
		scheme:       sch,
		kubeCtx:      kubeCtx,
		kubeconfig:   kubeconfig,
		mode:         mode,
		runID:        runID,
		testNS:       "devbox-e2e-" + runID,
		managerNS:    managerNS,
		baseImage:    baseImg,
		rebaseImage:  rebaseImg,
		prewarmImage: prewarmImg,
	}, nil
}

func (e *e2eEnv) discoverCapabilities() {
	e.discoverNRIDaemonSets()
	e.discoverManagerDeploymentFlags()
	e.discoverWebhooksAndServices()
	e.discoverWorkerNodes()
	e.discoverVolumeSnapshotClasses()
	_, _ = fmt.Fprintf(
		GinkgoWriter,
		"[e2e] context=%s mode=%s testNS=%s overlayNRI=%t dockerNRI=%t resviewNRI=%t "+
			"webhooks=%t snapshots=%t httpGW=%t sshGW=%t wake=%t rootSC=%q workers=%d\n",
		e.kubeCtx, e.mode, e.testNS, e.hasOverlayNRI, e.hasDockerNRI, e.hasResViewNRI,
		e.hasWebhooks, e.hasSnapshots, e.hasHTTPGateway, e.hasSSHGateway, e.hasWakeServer,
		e.defaultRootSC, len(e.workerNodes),
	)
}

func (e *e2eEnv) discoverNRIDaemonSets() {
	var dsList appsv1.DaemonSetList
	if err := e.k8sClient.List(e.ctx, &dsList, client.InNamespace("kube-system")); err != nil {
		return
	}
	for i := range dsList.Items {
		ds := &dsList.Items[i]
		if ds.Status.NumberReady <= 0 {
			continue
		}
		switch ds.Name {
		case "overlay-nri":
			e.hasOverlayNRI = true
		case "docker-nri":
			e.hasDockerNRI = true
		case "resview-nri":
			e.hasResViewNRI = true
		}
	}
}

func (e *e2eEnv) discoverManagerDeploymentFlags() {
	var deploy appsv1.Deployment
	if err := e.k8sClient.Get(
		e.ctx,
		types.NamespacedName{Namespace: e.managerNS, Name: "devbox-controller-manager"},
		&deploy,
	); err != nil {
		return
	}
	for _, c := range deploy.Spec.Template.Spec.Containers {
		for _, arg := range c.Args {
			k, v, ok := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
			if !ok {
				continue
			}
			switch k {
			case "default-root-disk-storage-class":
				e.defaultRootSC = v
			case "access-http-gateway":
				e.hasHTTPGateway = v != ""
			case "access-ssh-gateway":
				e.hasSSHGateway = v != ""
			case "wake-bind-address":
				e.hasWakeServer = v != "" && v != "0"
			case "wake-service-name":
				e.wakeServiceName = v
			case "commit-allowed-repositories":
				e.commitAllowedRepo = v
			case "max-idle-shutdown-minutes":
				var parsed int32
				if _, err := fmt.Sscanf(v, "%d", &parsed); err == nil {
					e.maxIdleMinutes = parsed
				}
			case "diagnostics-interval":
				if d, err := time.ParseDuration(v); err == nil {
					e.diagnosticsIntv = d
				}
			}
		}
		for _, ev := range c.Env {
			if ev.Name == "DEVBOX_WAKE_AUTH_TOKEN" && ev.ValueFrom != nil && ev.ValueFrom.SecretKeyRef != nil {
				var sec corev1.Secret
				secKey := types.NamespacedName{
					Namespace: e.managerNS,
					Name:      ev.ValueFrom.SecretKeyRef.Name,
				}
				if err := e.k8sClient.Get(e.ctx, secKey, &sec); err == nil {
					e.wakeAuthToken = strings.TrimSpace(string(sec.Data[ev.ValueFrom.SecretKeyRef.Key]))
				}
			}
		}
	}
}

func (e *e2eEnv) discoverWebhooksAndServices() {
	var vwc admissionregistrationv1.ValidatingWebhookConfiguration
	if err := e.k8sClient.Get(
		e.ctx,
		types.NamespacedName{Name: "devbox-validating-webhook-configuration"},
		&vwc,
	); err == nil && len(vwc.Webhooks) > 0 {
		e.hasWebhooks = true
	}

	var svcList corev1.ServiceList
	if err := e.k8sClient.List(e.ctx, &svcList, client.InNamespace(e.managerNS)); err == nil {
		for i := range svcList.Items {
			name := svcList.Items[i].Name
			switch name {
			case "devbox-metrics", metricsServiceName:
				e.metricsSvcName = name
			case "devbox-wake":
				if e.wakeServiceName == "" {
					e.wakeServiceName = name
				}
			}
		}
	}
	if e.metricsSvcName == "" {
		e.metricsSvcName = metricsServiceName
	}

	// Discover metrics reader ClusterRole name (Helm vs Kustomize).
	for _, candidate := range []string{"devbox-metrics-reader"} {
		var cr rbacv1.ClusterRole
		if err := e.k8sClient.Get(e.ctx, types.NamespacedName{Name: candidate}, &cr); err == nil {
			e.metricsRoleName = candidate
			break
		}
	}
}

func (e *e2eEnv) discoverWorkerNodes() {
	var nodeList corev1.NodeList
	if err := e.k8sClient.List(e.ctx, &nodeList); err != nil {
		return
	}
	for i := range nodeList.Items {
		n := &nodeList.Items[i]
		if !isNodeReady(n) || len(n.Spec.Taints) > 0 {
			continue
		}
		e.workerNodes = append(e.workerNodes, n.Name)
	}
	slices.Sort(e.workerNodes)
}

func isNodeReady(n *corev1.Node) bool {
	for _, cond := range n.Status.Conditions {
		if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func (e *e2eEnv) discoverVolumeSnapshotClasses() {
	var list snapshotv1.VolumeSnapshotClassList
	if err := e.k8sClient.List(e.ctx, &list); err == nil && len(list.Items) > 0 {
		e.hasSnapshots = true
	}
}

func (e *e2eEnv) createTestNamespace() error {
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: e.testNS,
			Labels: map[string]string{
				labelE2E:                             strTrue,
				labelE2ERun:                          e.runID,
				"pod-security.kubernetes.io/enforce": "baseline",
				"pod-security.kubernetes.io/warn":    "baseline",
			},
		},
	}
	if err := e.k8sClient.Create(e.ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create e2e namespace %s: %w", e.testNS, err)
	}
	return nil
}

func (e *e2eEnv) buildCLIBinary() error {
	dir, err := utils.GetProjectDir()
	if err != nil {
		return err
	}
	outPath := filepath.Join(os.TempDir(), fmt.Sprintf("kubectl-devbox-e2e-%s", e.runID))
	cmd := exec.Command("go", "build", "-o", outPath, "./cmd/kubectl-devbox")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build kubectl-devbox: %s: %w", string(out), err)
	}
	e.cliBinPath = outPath
	return nil
}

func (e *e2eEnv) trackTemplate(name string) {
	if !slices.Contains(e.createdTemplates, name) {
		e.createdTemplates = append(e.createdTemplates, name)
	}
}

func (e *e2eEnv) trackPrewarm(name string) {
	if !slices.Contains(e.createdPrewarms, name) {
		e.createdPrewarms = append(e.createdPrewarms, name)
	}
}

func (e *e2eEnv) trackCRB(name string) {
	if !slices.Contains(e.createdCRBs, name) {
		e.createdCRBs = append(e.createdCRBs, name)
	}
}

// forceDeleteDevBox safely clears deletionProtection if set and deletes the DevBox,
// waiting until both the DevBox and all its owned resources are removed.
func (e *e2eEnv) forceDeleteDevBox(ns, name string) {
	key := types.NamespacedName{Namespace: ns, Name: name}
	var box devpilotv1alpha1.DevBox
	if err := e.k8sClient.Get(e.ctx, key, &box); err != nil {
		return
	}
	if box.Spec.Lifecycle.DeletionProtection == nil || *box.Spec.Lifecycle.DeletionProtection {
		falseVal := false
		orig := box.DeepCopy()
		box.Spec.Lifecycle.DeletionProtection = &falseVal
		_ = e.k8sClient.Patch(e.ctx, &box, client.MergeFrom(orig))
	}
	// Wait briefly for deletionProtection finalizer to clear if present.
	Eventually(func(g Gomega) {
		var cur devpilotv1alpha1.DevBox
		err := e.k8sClient.Get(e.ctx, key, &cur)
		if apierrors.IsNotFound(err) {
			return
		}
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(cur.Finalizers).NotTo(ContainElement(devpilotv1alpha1.AnnotationDeletionProtection))
	}, 30*time.Second, 500*time.Millisecond).Should(Succeed())

	_ = client.IgnoreNotFound(e.k8sClient.Delete(e.ctx, &box))
	Eventually(func() bool {
		var cur devpilotv1alpha1.DevBox
		return apierrors.IsNotFound(e.k8sClient.Get(e.ctx, key, &cur))
	}, defaultTimeout, pollInterval).Should(BeTrue(), "DevBox %s/%s should be deleted", ns, name)
}

// pruneWakeReferenceGrant removes the per-namespace ReferenceGrant created for
// e.testNS (devbox-wake-routes-<ns>) and any legacy entry from the shared
// devbox-wake-routes ReferenceGrant so repeated E2E runs leave zero residuals.
func (e *e2eEnv) pruneWakeReferenceGrant() {
	perNS := &unstructured.Unstructured{}
	perNS.SetGroupVersionKind(referenceGrantGVK)
	perNS.SetNamespace(e.managerNS)
	perNS.SetName("devbox-wake-routes-" + e.testNS)
	_ = client.IgnoreNotFound(e.k8sClient.Delete(e.ctx, perNS))

	key := types.NamespacedName{Namespace: e.managerNS, Name: "devbox-wake-routes"}
	for range 3 {
		grant := &unstructured.Unstructured{}
		grant.SetGroupVersionKind(referenceGrantGVK)
		if err := e.k8sClient.Get(e.ctx, key, grant); err != nil {
			return
		}
		fromList, found, _ := unstructured.NestedSlice(grant.Object, "spec", "from")
		if !found {
			return
		}
		filtered := make([]any, 0, len(fromList))
		removed := false
		for _, item := range fromList {
			m, ok := item.(map[string]any)
			if ok && m["namespace"] == e.testNS {
				removed = true
				continue
			}
			filtered = append(filtered, item)
		}
		if !removed {
			return
		}
		if err := unstructured.SetNestedSlice(grant.Object, filtered, "spec", "from"); err != nil {
			return
		}
		if err := e.k8sClient.Update(e.ctx, grant); err == nil || !apierrors.IsConflict(err) {
			return
		}
	}
}

// cleanupAll cleans up every cluster-scoped and namespaced resource created by this E2E run
// and verifies zero orphan resources remain.
func (e *e2eEnv) cleanupAll() {
	if e.cliBinPath != "" {
		_ = os.Remove(e.cliBinPath)
	}

	// 1. Delete any remaining DevBoxes in testNS (clearing deletionProtection first).
	var boxes devpilotv1alpha1.DevBoxList
	if err := e.k8sClient.List(e.ctx, &boxes, client.InNamespace(e.testNS)); err == nil {
		for i := range boxes.Items {
			e.forceDeleteDevBox(e.testNS, boxes.Items[i].Name)
		}
	}

	// 2. Delete any remaining DevBoxCommits, DevBoxOperations, VolumeSnapshots in testNS.
	var commits devpilotv1alpha1.DevBoxCommitList
	if err := e.k8sClient.List(e.ctx, &commits, client.InNamespace(e.testNS)); err == nil {
		for i := range commits.Items {
			_ = client.IgnoreNotFound(e.k8sClient.Delete(e.ctx, &commits.Items[i]))
		}
	}
	var ops devpilotv1alpha1.DevBoxOperationList
	if err := e.k8sClient.List(e.ctx, &ops, client.InNamespace(e.testNS)); err == nil {
		for i := range ops.Items {
			_ = client.IgnoreNotFound(e.k8sClient.Delete(e.ctx, &ops.Items[i]))
		}
	}
	if e.hasSnapshots {
		var snaps snapshotv1.VolumeSnapshotList
		if err := e.k8sClient.List(e.ctx, &snaps, client.InNamespace(e.testNS)); err == nil {
			for i := range snaps.Items {
				_ = client.IgnoreNotFound(e.k8sClient.Delete(e.ctx, &snaps.Items[i]))
			}
		}
	}

	// 3. Delete cluster-scoped ImagePrewarms and verify prewarm sentinel pods are gone.
	for _, name := range e.createdPrewarms {
		ipw := &devpilotv1alpha1.ImagePrewarm{ObjectMeta: metav1.ObjectMeta{Name: name}}
		_ = client.IgnoreNotFound(e.k8sClient.Delete(e.ctx, ipw))
		Eventually(func(g Gomega) {
			var cur devpilotv1alpha1.ImagePrewarm
			g.Expect(apierrors.IsNotFound(e.k8sClient.Get(e.ctx, types.NamespacedName{Name: name}, &cur))).To(BeTrue())
			var pods corev1.PodList
			err := e.k8sClient.List(e.ctx, &pods,
				client.InNamespace(e.managerNS),
				client.MatchingLabels{devpilotv1alpha1.LabelImagePrewarm: name},
			)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pods.Items).To(BeEmpty(), "orphan prewarm pods left for %s", name)
		}, defaultTimeout, pollInterval).Should(Succeed())
	}

	// 4. Delete cluster-scoped DevBoxTemplates and temporary ClusterRoleBindings.
	for _, name := range e.createdTemplates {
		tpl := &devpilotv1alpha1.DevBoxTemplate{ObjectMeta: metav1.ObjectMeta{Name: name}}
		_ = client.IgnoreNotFound(e.k8sClient.Delete(e.ctx, tpl))
	}
	for _, name := range e.createdCRBs {
		crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
		_ = client.IgnoreNotFound(e.k8sClient.Delete(e.ctx, crb))
	}

	// 5. Remove our ephemeral testNS from shared ReferenceGrant/devbox-wake-routes.
	e.pruneWakeReferenceGrant()

	// 6. Delete ephemeral test namespace and wait for full termination.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: e.testNS}}
	_ = client.IgnoreNotFound(e.k8sClient.Delete(e.ctx, ns))
	Eventually(func() bool {
		var cur corev1.Namespace
		return apierrors.IsNotFound(e.k8sClient.Get(e.ctx, types.NamespacedName{Name: e.testNS}, &cur))
	}, defaultTimeout, pollInterval).Should(BeTrue(), "test namespace %s should terminate cleanly", e.testNS)
}

// assertNoDevBoxOrphans verifies that every operator-managed child resource of boxName
// has been completely garbage collected after DevBox deletion.
func (e *e2eEnv) assertNoDevBoxOrphans(ns, boxName string) {
	Eventually(func(g Gomega) {
		lbl := client.MatchingLabels{devpilotv1alpha1.LabelDevBoxName: boxName}

		var pods corev1.PodList
		g.Expect(e.k8sClient.List(e.ctx, &pods, client.InNamespace(ns), lbl)).To(Succeed())
		g.Expect(pods.Items).To(BeEmpty(), "orphan Pods found for %s", boxName)

		var pvcs corev1.PersistentVolumeClaimList
		g.Expect(e.k8sClient.List(e.ctx, &pvcs, client.InNamespace(ns), lbl)).To(Succeed())
		g.Expect(pvcs.Items).To(BeEmpty(), "orphan PVCs found for %s", boxName)

		var svcs corev1.ServiceList
		g.Expect(e.k8sClient.List(e.ctx, &svcs, client.InNamespace(ns), lbl)).To(Succeed())
		g.Expect(svcs.Items).To(BeEmpty(), "orphan Services found for %s", boxName)

		var secs corev1.SecretList
		g.Expect(e.k8sClient.List(e.ctx, &secs, client.InNamespace(ns), lbl)).To(Succeed())
		g.Expect(secs.Items).To(BeEmpty(), "orphan Secrets found for %s", boxName)

		var jobs batchv1.JobList
		g.Expect(e.k8sClient.List(e.ctx, &jobs, client.InNamespace(ns), lbl)).To(Succeed())
		g.Expect(jobs.Items).To(BeEmpty(), "orphan Jobs found for %s", boxName)

		if e.hasHTTPGateway {
			for _, gvk := range []schema.GroupVersionKind{httpRouteGVK, grpcRouteGVK} {
				list := &unstructured.UnstructuredList{}
				list.SetGroupVersionKind(gvk)
				if err := e.k8sClient.List(e.ctx, list, client.InNamespace(ns), lbl); err == nil {
					g.Expect(list.Items).To(BeEmpty(), "orphan %s found for %s", gvk.Kind, boxName)
				}
			}
		}
		if e.hasSSHGateway {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(sshRouteGVK)
			if err := e.k8sClient.List(e.ctx, list, client.InNamespace(ns), lbl); err == nil {
				g.Expect(list.Items).To(BeEmpty(), "orphan SSHRoute found for %s", boxName)
			}
		}
	}, defaultTimeout, pollInterval).Should(Succeed())
}

// assertNoCommitOrphans verifies that a DevBoxCommit leaves no temporary Job,
// VolumeSnapshot, clone PVC, or ephemeral auth Secret behind.
func (e *e2eEnv) assertNoCommitOrphans(ns, commitName string) {
	Eventually(func(g Gomega) {
		lbl := client.MatchingLabels{devpilotv1alpha1.LabelCommit: commitName}

		var jobs batchv1.JobList
		g.Expect(e.k8sClient.List(e.ctx, &jobs, client.InNamespace(ns), lbl)).To(Succeed())
		g.Expect(jobs.Items).To(BeEmpty(), "orphan commit Jobs for %s", commitName)

		var pvcs corev1.PersistentVolumeClaimList
		g.Expect(e.k8sClient.List(e.ctx, &pvcs, client.InNamespace(ns), lbl)).To(Succeed())
		g.Expect(pvcs.Items).To(BeEmpty(), "orphan commit clone PVCs for %s", commitName)

		var secs corev1.SecretList
		g.Expect(e.k8sClient.List(e.ctx, &secs, client.InNamespace(ns), lbl)).To(Succeed())
		g.Expect(secs.Items).To(BeEmpty(), "orphan commit auth Secrets for %s", commitName)

		if e.hasSnapshots {
			var snaps snapshotv1.VolumeSnapshotList
			g.Expect(e.k8sClient.List(e.ctx, &snaps, client.InNamespace(ns), lbl)).To(Succeed())
			g.Expect(snaps.Items).To(BeEmpty(), "orphan commit VolumeSnapshots for %s", commitName)
		}
	}, defaultTimeout, pollInterval).Should(Succeed())
}

// waitForDevBoxPhase waits until a DevBox reaches the target phase (and optionally Ready=True).
func (e *e2eEnv) waitForDevBoxPhase(
	ns, name string,
	phase devpilotv1alpha1.DevBoxPhase,
	requireReady bool,
	timeout time.Duration,
) *devpilotv1alpha1.DevBox {
	var latest devpilotv1alpha1.DevBox
	Eventually(func(g Gomega) {
		g.Expect(e.k8sClient.Get(e.ctx, types.NamespacedName{Namespace: ns, Name: name}, &latest)).To(Succeed())
		g.Expect(latest.Status.Phase).To(Equal(phase),
			"DevBox %s/%s phase=%q step=%q msg=%q", ns, name,
			latest.Status.Phase, latest.Status.StartingStep, latest.Status.Message)
		if requireReady {
			cond := meta.FindStatusCondition(latest.Status.Conditions, devpilotv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil(), "Ready condition missing on %s/%s", ns, name)
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue),
				"Ready=%s reason=%s msg=%s", cond.Status, cond.Reason, cond.Message)
		}
	}, timeout, pollInterval).Should(Succeed())
	return &latest
}

// waitForOperationTerminal waits until a DevBoxOperation reaches the expected terminal phase.
func (e *e2eEnv) waitForOperationTerminal(
	ns, name string,
	wantPhase devpilotv1alpha1.OperationPhase,
	timeout time.Duration,
) *devpilotv1alpha1.DevBoxOperation {
	var latest devpilotv1alpha1.DevBoxOperation
	Eventually(func(g Gomega) {
		g.Expect(e.k8sClient.Get(e.ctx, types.NamespacedName{Namespace: ns, Name: name}, &latest)).To(Succeed())
		g.Expect(latest.Status.Phase).To(Equal(wantPhase),
			"DevBoxOperation %s/%s phase=%q msg=%q", ns, name, latest.Status.Phase, latest.Status.Message)
	}, timeout, pollInterval).Should(Succeed())
	return &latest
}

// execInPod executes a command inside the main devbox container of the target Pod via SPDY pods/exec.
func (e *e2eEnv) execInPod(ns, podName string, command ...string) (string, string, error) {
	req := e.clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(ns).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: devboxContainer,
			Command:   command,
			Stdout:    true,
			Stderr:    true,
		}, clientgoscheme.ParameterCodec)

	execer, err := remotecommand.NewSPDYExecutor(e.restCfg, http.MethodPost, req.URL())
	if err != nil {
		return "", "", fmt.Errorf("create SPDY executor: %w", err)
	}
	var stdout, stderr bytes.Buffer
	err = execer.StreamWithContext(e.ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return stdout.String(), stderr.String(), err
}

// portForwardPod opens an in-process SPDY port-forward to ns/podName:remotePort
// and returns the local bound address ("127.0.0.1:<port>") plus a close function.
func (e *e2eEnv) portForwardPod(ns, podName string, remotePort int) (string, func(), error) {
	transport, upgrader, err := spdy.RoundTripperFor(e.restCfg)
	if err != nil {
		return "", nil, fmt.Errorf("build SPDY round tripper: %w", err)
	}
	url := e.clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(ns).
		Name(podName).
		SubResource("portforward").URL()

	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url)
	stopCh := make(chan struct{})
	readyCh := make(chan struct{})
	errCh := make(chan error, 1)

	var outBuf, errBuf bytes.Buffer
	pf, err := portforward.NewOnAddresses(
		dialer,
		[]string{loopbackIP},
		[]string{fmt.Sprintf("0:%d", remotePort)},
		stopCh,
		readyCh,
		&outBuf,
		&errBuf,
	)
	if err != nil {
		return "", nil, fmt.Errorf("create portforwarder: %w", err)
	}
	go func() {
		errCh <- pf.ForwardPorts()
	}()

	select {
	case <-readyCh:
	case fwdErr := <-errCh:
		return "", nil, fmt.Errorf("portforward exited early (%s): %w", errBuf.String(), fwdErr)
	case <-time.After(30 * time.Second):
		close(stopCh)
		return "", nil, fmt.Errorf("timed out waiting for portforward to %s/%s:%d", ns, podName, remotePort)
	}

	ports, err := pf.GetPorts()
	if err != nil || len(ports) == 0 {
		close(stopCh)
		return "", nil, fmt.Errorf("get forwarded ports: %w", err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", ports[0].Local)
	cleanup := func() {
		close(stopCh)
		select {
		case <-errCh:
		case <-time.After(2 * time.Second):
		}
	}
	return addr, cleanup, nil
}

// generateSSHKeyPair generates an ephemeral Ed25519 keypair for real SSH/SFTP E2E tests.
func generateSSHKeyPair() (ssh.Signer, string) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	signer, err := ssh.NewSignerFromKey(priv)
	Expect(err).NotTo(HaveOccurred())
	sshPub, err := ssh.NewPublicKey(pub)
	Expect(err).NotTo(HaveOccurred())
	authorized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " e2e@devbox"
	return signer, authorized
}

// dialDevBoxSSH opens a real SSH client connection verifying the remote host key
// matches expectedHostPubKey (from the <name>-hostkey Secret).
func dialDevBoxSSH(addr string, signer ssh.Signer, expectedHostPubKey string) (*ssh.Client, error) {
	expectedPub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(expectedHostPubKey)))
	if err != nil {
		return nil, fmt.Errorf("parse expected host public key: %w", err)
	}
	cfg := &ssh.ClientConfig{
		User:            "root",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(expectedPub),
		Timeout:         15 * time.Second,
	}
	return ssh.Dial("tcp", addr, cfg)
}

func sshRunCommand(cli *ssh.Client, command string) (string, error) {
	sess, err := cli.NewSession()
	if err != nil {
		return "", err
	}
	defer func() { _ = sess.Close() }()
	out, err := sess.CombinedOutput(command)
	return string(out), err
}

func sftpRoundTrip(cli *ssh.Client, remotePath, content string) (string, error) {
	sc, err := sftp.NewClient(cli)
	if err != nil {
		return "", fmt.Errorf("new sftp client: %w", err)
	}
	defer func() { _ = sc.Close() }()

	f, err := sc.Create(remotePath)
	if err != nil {
		return "", fmt.Errorf("sftp create %s: %w", remotePath, err)
	}
	if _, err := io.WriteString(f, content); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("sftp write %s: %w", remotePath, err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("sftp close %s: %w", remotePath, err)
	}

	rf, err := sc.Open(remotePath)
	if err != nil {
		return "", fmt.Errorf("sftp open %s: %w", remotePath, err)
	}
	defer func() { _ = rf.Close() }()
	raw, err := io.ReadAll(rf)
	if err != nil {
		return "", fmt.Errorf("sftp read %s: %w", remotePath, err)
	}
	return string(raw), nil
}

// requestServiceAccountToken mints a short-lived TokenRequest JWT via typed clientset.
func (e *e2eEnv) requestServiceAccountToken(ns, saName string) (string, error) {
	exp := int64(600)
	tr, err := e.clientset.CoreV1().ServiceAccounts(ns).CreateToken(
		e.ctx,
		saName,
		&authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{
				ExpirationSeconds: &exp,
			},
		},
		metav1.CreateOptions{},
	)
	if err != nil {
		return "", err
	}
	return tr.Status.Token, nil
}

// dumpNamespaceDiagnostics logs DevBox statuses, Pods, PVCs, and Events in testNS on test failure.
func (e *e2eEnv) dumpNamespaceDiagnostics(ns string) {
	_, _ = fmt.Fprintf(GinkgoWriter, "\n=== E2E Failure Diagnostics (ns=%s) ===\n", ns)
	var boxes devpilotv1alpha1.DevBoxList
	if err := e.k8sClient.List(e.ctx, &boxes, client.InNamespace(ns)); err == nil {
		for i := range boxes.Items {
			b := &boxes.Items[i]
			raw, _ := json.Marshal(b.Status)
			_, _ = fmt.Fprintf(GinkgoWriter, "DevBox %s desired=%s status=%s\n", b.Name, b.Spec.DesiredState, string(raw))
		}
	}
	var pods corev1.PodList
	if err := e.k8sClient.List(e.ctx, &pods, client.InNamespace(ns)); err == nil {
		for i := range pods.Items {
			p := &pods.Items[i]
			_, _ = fmt.Fprintf(GinkgoWriter, "Pod %s phase=%s node=%s\n", p.Name, p.Status.Phase, p.Spec.NodeName)
			if logs, logErr := e.clientset.CoreV1().Pods(ns).GetLogs(p.Name, &corev1.PodLogOptions{
				Container: "devbox",
				TailLines: new(int64(40)),
			}).DoRaw(e.ctx); logErr == nil && len(logs) > 0 {
				_, _ = fmt.Fprintf(GinkgoWriter, "--- logs %s/devbox ---\n%s\n", p.Name, string(logs))
			}
		}
	}
	var evs corev1.EventList
	if err := e.k8sClient.List(e.ctx, &evs, client.InNamespace(ns)); err == nil {
		for i := range evs.Items {
			ev := &evs.Items[i]
			_, _ = fmt.Fprintf(GinkgoWriter, "Event %s/%s reason=%s msg=%s\n",
				ev.InvolvedObject.Kind, ev.InvolvedObject.Name, ev.Reason, ev.Message)
		}
	}
}

func (e *e2eEnv) newMinimalDevBox(name string) *devpilotv1alpha1.DevBox {
	return &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: e.testNS,
			Labels: map[string]string{
				labelE2E:    strTrue,
				labelE2ERun: e.runID,
			},
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DisplayName: "E2E " + name,
			Image:       e.baseImage,
			WorkingDir:  "/workspace",
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    apiresource.MustParse("500m"),
					corev1.ResourceMemory: apiresource.MustParse("512Mi"),
				},
			},
			RootDisk: devpilotv1alpha1.RootDiskSpec{
				Size: apiresource.MustParse(defaultRootDiskSizeStr),
			},
		},
	}
}

func (e *e2eEnv) getReadyManagerPod() (*corev1.Pod, error) {
	var pods corev1.PodList
	if err := e.k8sClient.List(
		e.ctx,
		&pods,
		client.InNamespace(e.managerNS),
		client.MatchingLabels{"control-plane": "controller-manager"},
	); err != nil {
		return nil, err
	}
	var leaderHint string
	var lease coordinationv1.Lease
	if err := e.k8sClient.Get(
		e.ctx,
		types.NamespacedName{Namespace: e.managerNS, Name: "devbox.scclabs.dev"},
		&lease,
	); err == nil && lease.Spec.HolderIdentity != nil {
		leaderHint = *lease.Spec.HolderIdentity
	}
	var fallback *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if !p.DeletionTimestamp.IsZero() || p.Status.Phase != corev1.PodRunning {
			continue
		}
		ready := false
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				ready = true
				break
			}
		}
		if !ready {
			continue
		}
		if leaderHint != "" && strings.HasPrefix(leaderHint, p.Name+"_") {
			return p, nil
		}
		if fallback == nil {
			fallback = p
		}
	}
	if fallback != nil {
		return fallback, nil
	}
	return nil, errors.New("no ready controller-manager pod found")
}

func (e *e2eEnv) runCLI(extraEnv []string, args ...string) (string, string, int) {
	Expect(e.cliBinPath).NotTo(BeEmpty(), "kubectl-devbox binary not built")
	fullArgs := append([]string{"--context", e.kubeCtx, "-n", e.testNS}, args...)
	cmd := exec.Command(e.cliBinPath, fullArgs...)
	envVars := os.Environ()
	if e.kubeconfig != "" {
		envVars = append(envVars, "KUBECONFIG="+e.kubeconfig)
	}
	cmd.Env = append(envVars, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return stdout.String(), stderr.String(), exitCode
}

func (e *e2eEnv) requireOverlayNRI() {
	if !e.hasOverlayNRI {
		Skip("cluster does not have overlay-nri DaemonSet ready")
	}
}
