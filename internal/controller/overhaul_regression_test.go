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
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/initroot"
)

const (
	overhaulNS                  = "team-overhaul"
	overhaulBoxName             = "box-overhaul"
	overhaulDigest              = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	overhaulReasonPullBackOff   = "ImagePullBackOff"
	overhaulGWNamespace         = "gw-ns"
	overhaulFieldAPIVersion     = "apiVersion"
	overhaulFieldKind           = "kind"
	overhaulFieldMetadata       = "metadata"
	overhaulFieldStatus         = "status"
	overhaulFieldParents        = "parents"
	overhaulLabelPool           = "pool"
	overhaulLabelZone           = "zone"
	overhaulEnvNvidiaVisibleDev = "NVIDIA_VISIBLE_DEVICES"
	overhaulNvidiaVoid          = "void"
	overhaulGatewayAPIVersion   = "gateway.networking.k8s.io/v1"
	overhaulTCPGWName           = "tcp-gw"
)

func newOverhaulScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		devpilotv1alpha1.AddToScheme,
		snapshotv1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatalf("add scheme: %v", err)
		}
	}
	return s
}

func TestManagerCacheOptionsAndOptionalObjects(t *testing.T) {
	t.Parallel()

	wantManagedSel := labels.SelectorFromSet(labels.Set{LabelManagedBy: ValueManagedBy}).String()
	opts := ManagerCacheOptions()
	for _, obj := range []client.Object{
		&corev1.Pod{},
		&corev1.PersistentVolumeClaim{},
		&corev1.Service{},
		&networkingv1.NetworkPolicy{},
		&batchv1.Job{},
	} {
		byObj, ok := opts.ByObject[obj]
		if !ok {
			// ByObject keys are pointer identities; locate by concrete type.
			for k, v := range opts.ByObject {
				if fmt.Sprintf("%T", k) == fmt.Sprintf("%T", obj) {
					byObj, ok = v, true
					break
				}
			}
		}
		if !ok || byObj.Label == nil || byObj.Label.String() != wantManagedSel {
			t.Fatalf("ByObject[%T] missing managed-by selector: %+v", obj, byObj)
		}
	}

	disabled := ManagerCacheDisableObjects()
	disabledTypes := make(map[string]bool, len(disabled))
	for _, obj := range disabled {
		disabledTypes[fmt.Sprintf("%T", obj)] = true
	}
	for _, want := range []string{"*v1.PersistentVolume", "*v1.VolumeSnapshotContent", "*v1.Namespace", "*v1.Secret", "*v1.ConfigMap"} {
		if !disabledTypes[want] {
			t.Fatalf("ManagerCacheDisableObjects() missing %s: %v", want, disabledTypes)
		}
	}

	// Empty RESTMapper adds no optional CRD entries (prevents startup crash without snapshot/route CRDs).
	emptyMapper := meta.NewDefaultRESTMapper(nil)
	noOpt := ManagerCacheOptions()
	baseCount := len(noOpt.ByObject)
	AddOptionalCacheObjects(emptyMapper, &noOpt)
	if len(noOpt.ByObject) != baseCount {
		t.Fatalf("AddOptionalCacheObjects(empty) added %d entries, want 0", len(noOpt.ByObject)-baseCount)
	}

	// Populated RESTMapper registers VolumeSnapshot + all 4 unstructured route GVKs with managed-by selector.
	fullMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		snapshotv1.SchemeGroupVersion,
		httpRouteGVK.GroupVersion(),
		tcpRouteGVK.GroupVersion(),
		sshRouteGVK.GroupVersion(),
	})
	fullMapper.Add(snapshotv1.SchemeGroupVersion.WithKind("VolumeSnapshot"), meta.RESTScopeNamespace)
	for _, gvk := range []schema.GroupVersionKind{httpRouteGVK, grpcRouteGVK, tcpRouteGVK, sshRouteGVK} {
		fullMapper.Add(gvk, meta.RESTScopeNamespace)
	}
	withOpt := ManagerCacheOptions()
	AddOptionalCacheObjects(fullMapper, &withOpt)
	if len(withOpt.ByObject) != baseCount+5 {
		t.Fatalf("AddOptionalCacheObjects(full) added %d entries, want 5", len(withOpt.ByObject)-baseCount)
	}

	// TransformPod preserves RestartPolicy, InitContainerStatuses Waiting/Terminated,
	// ContainerStatuses Terminated Reason/ExitCode/Message (Bug #21), and clears LastProbeTime.
	rawPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "pod-1",
			Namespace:   overhaulNS,
			Annotations: map[string]string{corev1.LastAppliedConfigAnnotation: `{"huge":true}`},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers:    []corev1.Container{{Name: MainContainerName, Image: testUbuntuImage}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			Conditions: []corev1.PodCondition{{
				Type:          corev1.PodReady,
				Status:        corev1.ConditionFalse,
				LastProbeTime: metav1.Now(),
			}},
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: InitContainerName,
				State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{Reason: overhaulReasonPullBackOff, Message: "pull failed"},
				},
			}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: MainContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{Reason: reasonOOMKilled, ExitCode: 137},
				},
			}},
		},
	}
	gotPodAny, err := TransformPod(rawPod)
	if err != nil {
		t.Fatalf("TransformPod error = %v", err)
	}
	gotPod := gotPodAny.(*corev1.Pod)
	if gotPod.Spec.RestartPolicy != corev1.RestartPolicyAlways {
		t.Fatalf("RestartPolicy = %q, want Always", gotPod.Spec.RestartPolicy)
	}
	if !gotPod.Status.Conditions[0].LastProbeTime.IsZero() {
		t.Fatal("expected LastProbeTime to be cleared")
	}
	if len(gotPod.Status.InitContainerStatuses) != 1 ||
		gotPod.Status.InitContainerStatuses[0].State.Waiting == nil ||
		gotPod.Status.InitContainerStatuses[0].State.Waiting.Reason != overhaulReasonPullBackOff {
		t.Fatalf("InitContainerStatuses not preserved: %+v", gotPod.Status.InitContainerStatuses)
	}
	if len(gotPod.Status.ContainerStatuses) != 1 ||
		gotPod.Status.ContainerStatuses[0].State.Terminated == nil ||
		gotPod.Status.ContainerStatuses[0].State.Terminated.ExitCode != 137 ||
		gotPod.Status.ContainerStatuses[0].State.Terminated.Reason != reasonOOMKilled {
		t.Fatalf("ContainerStatuses Terminated not preserved: %+v", gotPod.Status.ContainerStatuses)
	}

	// TransformRoute strips last-applied-configuration and ManagedFields on *unstructured.Unstructured.
	route := &unstructured.Unstructured{Object: map[string]any{
		overhaulFieldAPIVersion: overhaulGatewayAPIVersion,
		overhaulFieldKind:       "HTTPRoute",
		overhaulFieldMetadata: map[string]any{
			fieldName:      "box-web",
			fieldNamespace: overhaulNS,
			"annotations":  map[string]any{corev1.LastAppliedConfigAnnotation: `{"big":1}`, AnnotationVisibility: visibilityPrivate},
		},
		fieldSpec:           map[string]any{"hostnames": []any{"web.example.com"}},
		overhaulFieldStatus: map[string]any{overhaulFieldParents: []any{map[string]any{"controllerName": "gw"}}, "extra": "strip-me"},
	}}
	gotRouteAny, err := TransformRoute(route)
	if err != nil {
		t.Fatalf("TransformRoute error = %v", err)
	}
	gotRoute := gotRouteAny.(*unstructured.Unstructured)
	if _, leaked := gotRoute.GetAnnotations()[corev1.LastAppliedConfigAnnotation]; leaked {
		t.Fatal("TransformRoute did not persist deletion of last-applied-configuration")
	}
	if gotRoute.GetAnnotations()[AnnotationVisibility] != visibilityPrivate {
		t.Fatalf("TransformRoute dropped managed annotation: %v", gotRoute.GetAnnotations())
	}
	if _, hasExtra := gotRoute.Object[overhaulFieldStatus].(map[string]any)["extra"]; hasExtra {
		t.Fatal("TransformRoute did not trim extra status fields")
	}
	if _, err := TransformNetworkPolicy(&networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("TransformNetworkPolicy error = %v", err)
	}
}

func TestPodHardeningH4H5H10M3AndSpecHash(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: overhaulBoxName + RootDiskPVCSuffix}}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: overhaulDigest}

	t.Run("H5_H10_M3_nonGPU_and_DockerNodeSelector_precedence", func(t *testing.T) {
		r := &DevBoxReconciler{
			Scheme: s,
			Config: Config{
				InitImage:          testInitImage,
				EnableDocker:       true,
				DockerNodeSelector: map[string]string{overhaulLabelPool: "operator-docker", "docker-nri": annotationValueTrue},
			},
		}
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      overhaulBoxName,
				Namespace: overhaulNS,
				Annotations: map[string]string{
					devpilotv1alpha1.LabelInstanceType: "cpu.medium",
				},
			},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image:        testUbuntuImage,
				NodeSelector: map[string]string{overhaulLabelPool: "user-override", overhaulLabelZone: "us-east"},
				Docker:       &devpilotv1alpha1.DockerSpec{Enabled: true},
				RootDisk:     devpilotv1alpha1.RootDiskSpec{Size: apiresource.MustParse(DefaultPrepullThreshold)},
			},
		}
		pod, err := r.buildPod(t.Context(), box, pvc, info, false)
		if err != nil {
			t.Fatalf("buildPod error = %v", err)
		}

		main := pod.Spec.Containers[0]
		// H5: NVIDIA_VISIBLE_DEVICES=void injected even when instance-type annotation is present.
		if !slices.Contains(main.Env, corev1.EnvVar{Name: overhaulEnvNvidiaVisibleDev, Value: overhaulNvidiaVoid}) {
			t.Fatalf("expected NVIDIA_VISIBLE_DEVICES=void even with instance-type, env=%+v", main.Env)
		}
		// H10: /run/devbox RO, /run/devbox-state RW + DEVBOX_STATE_DIR env.
		if !slices.Contains(main.Env, corev1.EnvVar{Name: initroot.EnvStateDir, Value: StateMountPath}) {
			t.Fatalf("missing %s=%s env, got %+v", initroot.EnvStateDir, StateMountPath, main.Env)
		}
		var foundInitRO, foundStateRW bool
		for _, vm := range main.VolumeMounts {
			if vm.Name == InitVolumeName && vm.MountPath == InitMountPath && vm.ReadOnly {
				foundInitRO = true
			}
			if vm.Name == StateVolumeName && vm.MountPath == StateMountPath && !vm.ReadOnly {
				foundStateRW = true
			}
		}
		if !foundInitRO || !foundStateRW {
			t.Fatalf("expected RO /run/devbox and RW /run/devbox-state mounts, got %+v", main.VolumeMounts)
		}
		// M3: Operator DockerNodeSelector wins over user NodeSelector on collision.
		if pod.Spec.NodeSelector[overhaulLabelPool] != "operator-docker" ||
			pod.Spec.NodeSelector["docker-nri"] != annotationValueTrue ||
			pod.Spec.NodeSelector[overhaulLabelZone] != "us-east" {
			t.Fatalf("unexpected NodeSelector precedence: %+v", pod.Spec.NodeSelector)
		}
	})

	t.Run("H4_Multus_strict_RDMA_gating_and_validation", func(t *testing.T) {
		nonRDMA := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{
				Name:        overhaulBoxName,
				Namespace:   overhaulNS,
				Annotations: map[string]string{AnnotationMultusNetworks: "rdma-net"},
			},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image: testUbuntuImage,
				RootDisk: devpilotv1alpha1.RootDiskSpec{
					Size:             apiresource.MustParse(DefaultPrepullThreshold),
					StorageClassName: testStorageClassNVMe,
				},
			},
		}
		r := &DevBoxReconciler{
			Scheme: s,
			Config: Config{
				InitImage:           testInitImage,
				EnableRDMA:          true,
				RDMAAllowedNetworks: []string{"rdma-net", "kube-system/roce-net"},
			},
		}
		podNoRDMA, err := r.buildPod(t.Context(), nonRDMA, pvc, info, false)
		if err != nil {
			t.Fatalf("buildPod(non-RDMA) error = %v", err)
		}
		if _, leaked := podNoRDMA.Annotations[AnnotationMultusNetworks]; leaked {
			t.Fatal("Multus networks annotation must not propagate when RDMA is not requested")
		}

		rdmaBox := nonRDMA.DeepCopy()
		rdmaBox.Spec.Resources = corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"rdma/hca": apiresource.MustParse("1")},
		}
		// Valid allowlisted NAD with interface suffix passes.
		rdmaBox.Annotations[AnnotationMultusNetworks] = "kube-system/roce-net@rdma0"
		podRDMA, err := r.buildPod(t.Context(), rdmaBox, pvc, info, false)
		if err != nil {
			t.Fatalf("buildPod(allowlisted RDMA NAD) error = %v", err)
		}
		if podRDMA.Annotations[AnnotationMultusNetworks] != "kube-system/roce-net@rdma0" {
			t.Fatalf("unexpected Multus annotation: %q", podRDMA.Annotations[AnnotationMultusNetworks])
		}

		// JSON, cross-namespace unallowed, and disallowed NADs are rejected.
		for _, bad := range []string{
			`[{"name":"evil"}]`,
			"other-ns/secret-net",
			"unlisted-net",
		} {
			badBox := rdmaBox.DeepCopy()
			badBox.Annotations[AnnotationMultusNetworks] = bad
			if _, err := r.buildPod(t.Context(), badBox, pvc, info, false); err == nil {
				t.Fatalf("expected Multus annotation %q to be rejected", bad)
			}
		}
	})

	t.Run("Bug21_specHash_and_pendingStep_and_podFailureMessage", func(t *testing.T) {
		box := &devpilotv1alpha1.DevBox{
			ObjectMeta: metav1.ObjectMeta{Name: overhaulBoxName, Namespace: overhaulNS},
			Spec: devpilotv1alpha1.DevBoxSpec{
				Image:  testUbuntuImage,
				Docker: &devpilotv1alpha1.DockerSpec{Enabled: true},
				Access: devpilotv1alpha1.DevBoxAccess{
					Ports: []devpilotv1alpha1.DevBoxPort{{Name: testHTTPGateway, Port: 8080, Protocol: ProtocolHTTP}},
				},
			},
		}
		h1, err := specHashWithConfig(Config{EnableDocker: true, DockerStorageLimit: DefaultPrepullThreshold}, box, pvc.Name, info)
		if err != nil {
			t.Fatalf("specHashWithConfig(20Gi) error = %v", err)
		}
		h2, err := specHashWithConfig(Config{EnableDocker: true, DockerStorageLimit: "40Gi"}, box, pvc.Name, info)
		if err != nil {
			t.Fatalf("specHashWithConfig(40Gi) error = %v", err)
		}
		if h1 == h2 {
			t.Fatal("specHashWithConfig must change when ephemeral DockerStorageLimit changes")
		}
		box2 := box.DeepCopy()
		box2.Spec.Access.Ports = append(box2.Spec.Access.Ports, devpilotv1alpha1.DevBoxPort{Name: "api", Port: 9090, Protocol: ProtocolHTTP})
		h3, err := specHashWithConfig(Config{EnableDocker: true, DockerStorageLimit: DefaultPrepullThreshold}, box2, pvc.Name, info)
		if err != nil {
			t.Fatalf("specHashWithConfig(ports) error = %v", err)
		}
		if h3 == h1 {
			t.Fatal("specHashWithConfig must change when spec.access.ports changes")
		}

		initPullErrPod := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				InitContainerStatuses: []corev1.ContainerStatus{{
					Name:  InitContainerName,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: overhaulReasonPullBackOff}},
				}},
			},
		}
		if step, _ := pendingStep(initPullErrPod); step != devpilotv1alpha1.StartingStepPullingImage {
			t.Fatalf("pendingStep(init ImagePullBackOff) = %q, want PullingImage", step)
		}

		oomPod := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodFailed,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  MainContainerName,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: reasonOOMKilled, ExitCode: 137}},
				}},
			},
		}
		if msg := podFailureMessage(oomPod); !strings.Contains(msg, reasonOOMKilled) || !strings.Contains(msg, "137") {
			t.Fatalf("podFailureMessage(OOMKilled) = %q, want OOMKilled and exit code 137", msg)
		}
	})
}

func TestConfigHardeningValidation(t *testing.T) {
	t.Parallel()

	if !slices.Equal(DefaultFreezeCSIDrivers, []string{LoopCSIDriverName}) {
		t.Fatalf("DefaultFreezeCSIDrivers = %v, want [%s]", DefaultFreezeCSIDrivers, LoopCSIDriverName)
	}
	if got := (Config{}).RetentionReclaimMode(); got != ReclaimDelete {
		t.Fatalf("default RetentionReclaimMode = %q, want %q", got, ReclaimDelete)
	}

	base := Config{InitImage: testInitImage}
	badConfigs := []struct {
		name   string
		mutate func(*Config)
	}{
		{"reserved devbox prefix in AllowedPodLabels", func(c *Config) { c.AllowedPodLabels = []string{"devbox.scclabs.dev/role"} }},
		{"reserved NRI prefix in AllowedPodLabels", func(c *Config) { c.AllowedPodLabels = []string{"overlay.nri.scclabs.dev/mount"} }},
		{"reserved managed-by in AllowedPodLabels", func(c *Config) { c.AllowedPodLabels = []string{LabelManagedBy} }},
		{"invalid blocked CIDR", func(c *Config) { c.TenantNetPolBlockedCIDRs = []string{"not-a-cidr"} }},
		{"invalid allowed internal CIDR", func(c *Config) { c.TenantNetPolAllowedInternalCIDRs = []string{"999.0.0.1/24"} }},
		{"invalid AccessTCPPublicPort", func(c *Config) { c.AccessTCPPublicPort = 70000 }},
		{"invalid TargetArch", func(c *Config) { c.TargetArch = "mips/bad" }},
		{"invalid RDMA network wildcard", func(c *Config) { c.RDMAAllowedNetworks = []string{"ns/*"} }},
		{"invalid RetentionTrashLabel", func(c *Config) { c.RetentionTrashLabel = "bad label key!" }},
	}
	for _, tc := range badConfigs {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("Validate(%s) = nil, want error", tc.name)
			}
		})
	}
}

func TestEnsureBuildNamespaceNetworkPolicy(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	fc := fake.NewClientBuilder().WithScheme(s).Build()
	cfg := Config{
		EnableTenantNetworkPolicy: true,
		TenantNetPolBlockedCIDRs:  []string{"10.96.0.0/12"},
	}

	buildNS := overhaulNS + BuildNamespaceSuffixDefault
	if err := ensureBuildNamespaceNetworkPolicy(t.Context(), fc, fc, buildNS, cfg); err != nil {
		t.Fatalf("ensureBuildNamespaceNetworkPolicy(create) error = %v", err)
	}
	np := &networkingv1.NetworkPolicy{}
	key := types.NamespacedName{Namespace: buildNS, Name: BuildNamespaceNetworkPolicyName}
	if err := fc.Get(t.Context(), key, np); err != nil {
		t.Fatalf("get build namespace NetworkPolicy: %v", err)
	}
	if len(np.Spec.Ingress) != 0 {
		t.Fatalf("build namespace NetworkPolicy must deny all ingress, got %+v", np.Spec.Ingress)
	}
	if len(np.Spec.Egress) != 3 {
		t.Fatalf("build namespace NetworkPolicy egress rules = %d, want 3 (DNS + IPv4 + IPv6)", len(np.Spec.Egress))
	}
	rvBefore := np.ResourceVersion
	if err := ensureBuildNamespaceNetworkPolicy(t.Context(), fc, fc, buildNS, cfg); err != nil {
		t.Fatalf("ensureBuildNamespaceNetworkPolicy(idempotent) error = %v", err)
	}
	if err := fc.Get(t.Context(), key, np); err != nil {
		t.Fatalf("re-get build namespace NetworkPolicy: %v", err)
	}
	if np.ResourceVersion != rvBefore {
		t.Fatalf("ResourceVersion changed on idempotent build-ns netpol: %s -> %s", rvBefore, np.ResourceVersion)
	}
}

func TestRoutesSteadyStateZeroWritesAndTCPGatewayDiscovery(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		httpRouteGVK.GroupVersion(),
		tcpRouteGVK.GroupVersion(),
	})
	mapper.Add(httpRouteGVK, meta.RESTScopeNamespace)
	mapper.Add(tcpRouteGVK, meta.RESTScopeNamespace)
	mapper.Add(gatewayGVK, meta.RESTScopeNamespace)

	tcpGW := &unstructured.Unstructured{Object: map[string]any{
		overhaulFieldAPIVersion: overhaulGatewayAPIVersion,
		overhaulFieldKind:       "Gateway",
		overhaulFieldMetadata:   map[string]any{fieldName: overhaulTCPGWName, fieldNamespace: overhaulGWNamespace},
		fieldSpec: map[string]any{
			"listeners": []any{
				map[string]any{fieldName: "tcp-main", fieldPort: int64(15432)},
			},
		},
		overhaulFieldStatus: map[string]any{
			"addresses": []any{map[string]any{"value": "tcp.edge.example.com"}},
		},
	}}

	var applyCount atomic.Int64
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithRESTMapper(mapper).
		WithObjects(tcpGW).
		WithInterceptorFuncs(interceptor.Funcs{
			Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				applyCount.Add(1)
				return c.Apply(ctx, obj, opts...)
			},
		}).
		Build()

	r := &DevBoxReconciler{
		Client:    fc,
		APIReader: fc,
		Scheme:    s,
		Config: Config{
			AccessHTTPGateway: types.NamespacedName{Namespace: overhaulGWNamespace, Name: "http-gw"},
			AccessTCPGateway:  types.NamespacedName{Namespace: overhaulGWNamespace, Name: overhaulTCPGWName},
			AccessTCPSection:  "tcp-main",
			AccessDomain:      "dev.example.com",
			AccessPublicPort:  8443,
		},
	}

	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: overhaulBoxName, Namespace: overhaulNS, UID: types.UID("uid-route-1")},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Access: devpilotv1alpha1.DevBoxAccess{
				Ports: []devpilotv1alpha1.DevBoxPort{
					{Name: testHTTPGateway, Port: 8080, Protocol: ProtocolHTTP},
					{Name: "pg", Port: 5432, Protocol: ProtocolTCP},
				},
			},
		},
	}

	if err := r.reconcileRoutes(t.Context(), box); err != nil {
		t.Fatalf("first reconcileRoutes error = %v", err)
	}
	if applyCount.Load() != 2 {
		t.Fatalf("first reconcileRoutes applyCount = %d, want 2", applyCount.Load())
	}
	if box.Status.Endpoints == nil || box.Status.Endpoints.Ports["pg"] != "tcp://tcp.edge.example.com:15432" {
		t.Fatalf("expected TCP Gateway-discovered endpoint tcp://tcp.edge.example.com:15432, got %+v", box.Status.Endpoints)
	}

	// Second reconcile in steady state must issue ZERO SSA Apply writes!
	applyCount.Store(0)
	if err := r.reconcileRoutes(t.Context(), box); err != nil {
		t.Fatalf("second reconcileRoutes error = %v", err)
	}
	if got := applyCount.Load(); got != 0 {
		t.Fatalf("steady-state reconcileRoutes issued %d SSA Apply calls, want 0", got)
	}
}

func TestSSHSecretSteadyStateZeroGetsAndInvalidKeyRejection(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	var secretGets atomic.Int64
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isSec := obj.(*corev1.Secret); isSec {
					secretGets.Add(1)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	r := &DevBoxReconciler{Client: fc, APIReader: fc, Scheme: s}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       overhaulBoxName,
			Namespace:  overhaulNS,
			UID:        types.UID("uid-ssh-1"),
			Generation: 1,
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Access: devpilotv1alpha1.DevBoxAccess{
				SSH: &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{testUserKey}},
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:              devpilotv1alpha1.PhaseRunning,
			ObservedGeneration: 1,
		},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace}}

	if _, err := r.ensureSSHSecretWithPod(t.Context(), box, pod); err != nil {
		t.Fatalf("first ensureSSHSecretWithPod error = %v", err)
	}
	secretGets.Store(0)
	if _, err := r.ensureSSHSecretWithPod(t.Context(), box, pod); err != nil {
		t.Fatalf("steady-state ensureSSHSecretWithPod error = %v", err)
	}
	if got := secretGets.Load(); got != 0 {
		t.Fatalf("steady-state ensureSSHSecretWithPod issued %d Secret GETs, want 0", got)
	}

	// H7: reject malicious OpenSSH key options / newlines in controller defense-in-depth.
	badBox := box.DeepCopy()
	badBox.Generation = 2
	badBox.Spec.Access.SSH.AuthorizedKeys = []string{`command="/bin/sh" ` + testUserKey}
	if _, err := r.ensureSSHSecretWithPod(t.Context(), badBox, nil); err == nil {
		t.Fatal("expected option-prefixed SSH authorized key to be rejected")
	}
}

func TestRetentionM2FutureTimestampAndTemplateDeletionOptOut(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	segStart := metav1.NewTime(now.Add(-2 * time.Hour))
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      overhaulBoxName,
			Namespace: overhaulNS,
			Annotations: map[string]string{
				AnnotationLastActive:          "2099-01-01T00:00:00Z",
				AnnotationLastScheduleTrigger: "2099-01-01T00:00:00Z",
			},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Segments: []devpilotv1alpha1.UsageSegment{{ID: 1, StartTime: segStart}},
		},
	}
	// Forged 2099 last-active timestamp is discarded, falling back to segment StartTime.
	gotLast, ok := lastActivity(box, now)
	if !ok || !gotLast.Equal(segStart.Time) {
		t.Fatalf("lastActivity(forged 2099) = (%v, %v), want segment StartTime %v", gotLast, ok, segStart.Time)
	}
	// Forged 2099 schedule trigger timestamp is discarded.
	if _, ok := lastScheduleTriggerTime(box, now); ok {
		t.Fatal("lastScheduleTriggerTime(forged 2099) should be discarded")
	}
	// Small positive clock skew (30s) is clamped to now.
	box.Annotations[AnnotationLastActive] = now.Add(30 * time.Second).Format(time.RFC3339)
	gotSkew, ok := lastActivity(box, now)
	if !ok || !gotSkew.Equal(now) {
		t.Fatalf("lastActivity(+30s skew) = (%v, %v), want clamped %v", gotSkew, ok, now)
	}

	// Template DeletionProtection: true is inherited when box is nil, overridden by explicit false.
	tpl := &devpilotv1alpha1.DevBoxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "protected-tpl"},
		Spec: devpilotv1alpha1.DevBoxTemplateSpec{
			Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
				Image:     testUbuntuImage,
				Lifecycle: &devpilotv1alpha1.DevBoxLifecycle{DeletionProtection: new(true)},
			},
		},
	}
	inherited := applyDevBoxTemplateDefaults(&devpilotv1alpha1.DevBox{}, &tpl.Spec.Defaults)
	if !inherited.Spec.Lifecycle.IsDeletionProtected() {
		t.Fatal("expected template DeletionProtection=true to be inherited when box is nil")
	}
	optOut := applyDevBoxTemplateDefaults(&devpilotv1alpha1.DevBox{
		Spec: devpilotv1alpha1.DevBoxSpec{
			Lifecycle: devpilotv1alpha1.DevBoxLifecycle{DeletionProtection: new(false)},
		},
	}, &tpl.Spec.Defaults)
	if optOut.Spec.Lifecycle.IsDeletionProtected() {
		t.Fatal("expected explicit box DeletionProtection=false to override template true")
	}
}

func TestRetentionReleaseConflictSafetyAndRollback(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	now := time.Now().UTC()

	for _, mode := range []string{ReclaimDelete, ReclaimTrash} {
		t.Run("conflict_in_"+mode, func(t *testing.T) {
			box := &devpilotv1alpha1.DevBox{
				ObjectMeta: metav1.ObjectMeta{
					Name:            overhaulBoxName,
					Namespace:       overhaulNS,
					UID:             types.UID("uid-ret-1"),
					ResourceVersion: "10",
				},
				Spec: devpilotv1alpha1.DevBoxSpec{
					DesiredState: devpilotv1alpha1.DesiredStateStopped,
					Image:        testUbuntuImage,
				},
				Status: devpilotv1alpha1.DevBoxStatus{
					Phase:       devpilotv1alpha1.PhaseStopped,
					RootDiskPVC: overhaulBoxName + RootDiskPVCSuffix,
				},
			}
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      overhaulBoxName + RootDiskPVCSuffix,
					Namespace: overhaulNS,
				},
			}
			if err := controllerutil.SetControllerReference(box, pvc, s); err != nil {
				t.Fatal(err)
			}
			fc := fake.NewClientBuilder().
				WithScheme(s).
				WithObjects(box, pvc).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if _, isBox := obj.(*devpilotv1alpha1.DevBox); isBox {
							return apierrors.NewConflict(schema.GroupResource{Group: devpilotv1alpha1.GroupVersion.Group, Resource: "devboxes"}, obj.GetName(), errors.New("modified concurrently"))
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).
				Build()
			r := &DevBoxReconciler{
				Client:    fc,
				APIReader: fc,
				Scheme:    s,
				Config:    Config{RetentionReclaim: mode},
			}
			err := r.releaseRetention(t.Context(), box, now)
			if !isConflict(err) {
				t.Fatalf("releaseRetention(%s) on Conflict error = %v, want conflict error", mode, err)
			}
			afterPVC := &corev1.PersistentVolumeClaim{}
			if getErr := fc.Get(t.Context(), client.ObjectKeyFromObject(pvc), afterPVC); getErr != nil {
				t.Fatalf("PVC must survive DevBox Delete conflict in %s mode: %v", mode, getErr)
			}
			if _, hasExpire := afterPVC.Labels[LabelExpireAt]; hasExpire {
				t.Fatalf("expected rolled-back PVC in %s mode to have no trash label, got %v", mode, afterPVC.Labels)
			}
			if !metav1.IsControlledBy(afterPVC, box) {
				t.Fatalf("expected PVC controller reference preserved/restored in %s mode", mode)
			}
		})
	}
}

func TestPreemptionTerminatingPodTransitionsStoppingToStopped(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	now := metav1.Now()
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      overhaulBoxName,
			Namespace: overhaulNS,
			UID:       types.UID("uid-preempt-1"),
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateRunning,
			Image:        testUbuntuImage,
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase:    devpilotv1alpha1.PhaseRunning,
			PodName:  overhaulBoxName,
			Segments: []devpilotv1alpha1.UsageSegment{{ID: 1, StartTime: now}},
		},
	}
	// Pod carries a finalizer so Delete leaves it terminating (simulating real kubelet grace period).
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:       overhaulBoxName,
			Namespace:  overhaulNS,
			Finalizers: []string{"test.scclabs.dev/hold"},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:    corev1.DisruptionTarget,
				Status:  corev1.ConditionTrue,
				Reason:  "PreemptedByKueue",
				Message: "preempted",
			}},
		},
	}
	if err := controllerutil.SetControllerReference(box, pod, s); err != nil {
		t.Fatal(err)
	}
	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(box, pod).WithStatusSubresource(box).Build()
	rec := events.NewFakeRecorder(8)
	r := &DevBoxReconciler{Client: fc, APIReader: fc, Scheme: s, Recorder: rec}

	handled, err := r.handlePreemption(t.Context(), box, pod)
	if err != nil || !handled {
		t.Fatalf("handlePreemption = (%v, %v), want (true, nil)", handled, err)
	}
	if box.Status.Phase != devpilotv1alpha1.PhaseStopping {
		t.Fatalf("Phase while pod still terminating = %q, want Stopping", box.Status.Phase)
	}
	if box.Status.StopReason != devpilotv1alpha1.StopReasonPreempted {
		t.Fatalf("unexpected stopping state: StopReason=%q", box.Status.StopReason)
	}
	if len(rec.Events) != 1 {
		t.Fatalf("expected 1 Preempted event during markPreempting, got %d", len(rec.Events))
	}

	// Now remove finalizer so pod disappears, and reconcileStopped finishes Stopping -> Stopped cleanly.
	curPod := &corev1.Pod{}
	if err := fc.Get(t.Context(), client.ObjectKeyFromObject(pod), curPod); err != nil {
		t.Fatal(err)
	}
	curPod.Finalizers = nil
	if err := fc.Update(t.Context(), curPod); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileStopped(t.Context(), box, nil); err != nil {
		t.Fatalf("reconcileStopped error = %v", err)
	}
	if box.Status.Phase != devpilotv1alpha1.PhaseStopped || box.Status.StoppedAt == nil {
		t.Fatalf("expected PhaseStopped with StoppedAt, got Phase=%q StoppedAt=%v", box.Status.Phase, box.Status.StoppedAt)
	}
	if len(rec.Events) != 1 {
		t.Fatalf("expected no duplicate Preempted event, got %d total", len(rec.Events))
	}
}

func TestPrepullFailedPodRetentionAndNodeImageIndex(t *testing.T) {
	t.Parallel()

	// NodeImageIndex O(1) lookup verification.
	idx := NewNodeImageIndex()
	nodeA := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{testTplLabelGPU: "a100"}},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			Images: []corev1.ContainerImage{{
				Names: []string{testUbuntuImage, "ubuntu@" + overhaulDigest},
			}},
		},
	}
	nodeB := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-b", Labels: map[string]string{testTplLabelGPU: testFlavorGPUType}},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	idx.OnNodeAddOrUpdate(nodeA)
	idx.OnNodeAddOrUpdate(nodeB)

	sum := idx.InspectImageCache(testUbuntuImage, overhaulDigest, "", "node-a", map[string]string{testTplLabelGPU: "a100"}, nil, false)
	if !sum.AnyClusterCached || !sum.AnyEligibleCached || !sum.StickyNodeCached {
		t.Fatalf("InspectImageCache = %+v, want all true", sum)
	}
	eligible, cached := idx.EligibleNodes(nil, nil, testUbuntuImage, overhaulDigest)
	if !slices.Equal(eligible, []string{"node-a", "node-b"}) || !cached["node-a"] || cached["node-b"] {
		t.Fatalf("EligibleNodes = (%v, %v), want ([node-a node-b], {node-a:true})", eligible, cached)
	}
	idx.OnNodeDelete("node-a")
	sumAfter := idx.InspectImageCache(testUbuntuImage, overhaulDigest, "", "", nil, nil, false)
	if sumAfter.AnyClusterCached {
		t.Fatalf("expected AnyClusterCached=false after node-a delete, got %+v", sumAfter)
	}

	// Bug #2: failed prepull pod is retained while spec hash matches, and replaced on spec drift.
	s := newOverhaulScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: overhaulBoxName, Namespace: overhaulNS, UID: types.UID("uid-pp-1")},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image: testUbuntuImage,
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{GPUResourceName: apiresource.MustParse("1")},
			},
			Scheduling: devpilotv1alpha1.DevBoxScheduling{Prepull: devpilotv1alpha1.PrepullPolicyAlways},
		},
	}
	info := ImageInfo{ImageRef: testUbuntuImage, Digest: overhaulDigest, TotalSizeBytes: 50 << 30}
	r := &DevBoxReconciler{Scheme: s, Config: Config{InitImage: testInitImage}}
	failedPrepull, err := r.buildPrepullPod(t.Context(), box, info)
	if err != nil {
		t.Fatal(err)
	}
	failedPrepull.Status.Phase = corev1.PodFailed
	failedPrepull.Status.Message = "manifest unknown"

	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(box, failedPrepull).WithStatusSubresource(box).Build()
	r.Client = fc
	r.APIReader = fc

	ready, _, err := r.reconcilePrepull(t.Context(), box, info, imageCacheSummary{})
	if err != nil || ready {
		t.Fatalf("reconcilePrepull(failed) = (%v, %v), want (false, nil)", ready, err)
	}
	if box.Status.Phase != devpilotv1alpha1.PhaseFailed || box.Status.PrepullPodName != failedPrepull.Name {
		t.Fatalf("expected Failed phase retaining prepull pod, got Phase=%q PrepullPodName=%q", box.Status.Phase, box.Status.PrepullPodName)
	}
	// Pod must still exist (no delete-recreate thrashing loop!).
	if getErr := fc.Get(t.Context(), client.ObjectKeyFromObject(failedPrepull), &corev1.Pod{}); getErr != nil {
		t.Fatalf("expected failed prepull pod to be retained, got %v", getErr)
	}

	// Changing NodeSelector drifts prepull spec hash -> failed pod is deleted and replaced.
	box.Spec.NodeSelector = map[string]string{testTplLabelGPU: testFlavorGPUType}
	if _, _, err := r.reconcilePrepull(t.Context(), box, info, imageCacheSummary{}); err != nil {
		t.Fatalf("reconcilePrepull(drifted) error = %v", err)
	}
	if getErr := fc.Get(t.Context(), client.ObjectKeyFromObject(failedPrepull), &corev1.Pod{}); !apierrors.IsNotFound(getErr) {
		t.Fatalf("expected drifted failed prepull pod to be deleted, got %v", getErr)
	}
}

func TestImagePrewarmC2SecurityPinFlipAndSmartNodeWatch(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	prewarmNS := "devbox-system"
	buildNS := "team-a-build"
	userNS := "team-a"

	buildNamespaceObj := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   buildNS,
			Labels: map[string]string{LabelManagedBy: ValueManagedBy, LabelProjectNS: userNS},
		},
	}
	buildSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "push-cred", Namespace: buildNS},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
	}
	managedSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "normal-name",
			Namespace: userNS,
			Labels:    map[string]string{LabelManagedBy: ValueManagedBy},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
	}
	validSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "team-pull", Namespace: userNS},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"v1":{}}}`)},
	}
	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "pw-node-1"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}

	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(buildNamespaceObj, buildSecret, managedSecret, validSecret, node1).
		WithStatusSubresource(&devpilotv1alpha1.ImagePrewarm{}).
		Build()

	r := &ImagePrewarmReconciler{
		Client:    fc,
		APIReader: fc,
		Scheme:    s,
		Config: Config{
			InitImage:            testInitImage,
			PrewarmNamespace:     prewarmNS,
			BuildNamespaceSuffix: BuildNamespaceSuffixDefault,
		},
		Images: benchImageResolver{info: ImageInfo{ImageRef: testUbuntuImage, Digest: overhaulDigest}},
	}

	// C2: refuse mirroring from build namespace, managed-by secret, and managed secret name suffix.
	for _, ref := range []devpilotv1alpha1.PrewarmSecretReference{
		{Name: "push-cred", Namespace: buildNS},
		{Name: "normal-name", Namespace: userNS},
		{Name: "box-registry", Namespace: userNS},
	} {
		ipw := &devpilotv1alpha1.ImagePrewarm{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-ipw", UID: types.UID("uid-bad")},
			Spec: devpilotv1alpha1.ImagePrewarmSpec{
				Image:            testUbuntuImage,
				ImagePullSecrets: []devpilotv1alpha1.PrewarmSecretReference{ref},
			},
		}
		if _, err := r.syncPrewarmPullSecrets(t.Context(), ipw, prewarmNS); err == nil {
			t.Fatalf("expected syncPrewarmPullSecrets to refuse %+v", ref)
		}
	}

	// C2 + Bug #32: Immutable mirror secret is recreated cleanly, and pruned immediately on Completed (!PinImage).
	ipw := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "good-ipw",
			UID:        types.UID("uid-good"),
			Generation: 1,
			Finalizers: []string{PrewarmFinalizer},
		},
		Spec: devpilotv1alpha1.ImagePrewarmSpec{
			Image:            testUbuntuImage,
			ImagePullSecrets: []devpilotv1alpha1.PrewarmSecretReference{{Name: "team-pull", Namespace: userNS}},
		},
	}
	if err := fc.Create(t.Context(), ipw); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: ipw.Name}}); err != nil {
		t.Fatalf("Reconcile(running) error = %v", err)
	}
	mirrorName := prewarmPodName(ipw.Name+"-pull", userNS+"-team-pull")
	mirrorSec := &corev1.Secret{}
	if err := fc.Get(t.Context(), types.NamespacedName{Namespace: prewarmNS, Name: mirrorName}, mirrorSec); err != nil {
		t.Fatalf("expected mirrored secret %s: %v", mirrorName, err)
	}
	// Mark mirror immutable and rotate source secret -> Bug #32 Delete+Create succeeds.
	mirrorSec.Immutable = new(true)
	if err := fc.Update(t.Context(), mirrorSec); err != nil {
		t.Fatal(err)
	}
	validSecret.Data[corev1.DockerConfigJsonKey] = []byte(`{"auths":{"v2":{}}}`)
	if err := fc.Update(t.Context(), validSecret); err != nil {
		t.Fatal(err)
	}
	if _, err := r.syncPrewarmPullSecrets(t.Context(), ipw, prewarmNS); err != nil {
		t.Fatalf("syncPrewarmPullSecrets(immutable rotate) error = %v", err)
	}

	// Complete the pod -> Completed (!PinImage) immediately prunes mirrored secret.
	podName := prewarmPodName(ipw.Name, node1.Name)
	pwPod := &corev1.Pod{}
	if err := fc.Get(t.Context(), types.NamespacedName{Namespace: prewarmNS, Name: podName}, pwPod); err != nil {
		t.Fatal(err)
	}
	pwPod.Status.Phase = corev1.PodSucceeded
	if err := fc.Status().Update(t.Context(), pwPod); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: ipw.Name}}); err != nil {
		t.Fatalf("Reconcile(completed) error = %v", err)
	}
	if err := fc.Get(t.Context(), types.NamespacedName{Namespace: prewarmNS, Name: mirrorName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected mirrored secret to be pruned on non-pinned Completed, got %v", err)
	}

	// Bug #12: podMatchesSpec detects PinImage flip via RestartPolicy.
	if !podMatchesSpec(pwPod, pinnedImageRef(testUbuntuImage, overhaulDigest), false) {
		t.Fatal("expected noop pod to match PinImage=false")
	}
	if podMatchesSpec(pwPod, pinnedImageRef(testUbuntuImage, overhaulDigest), true) {
		t.Fatal("expected noop pod (RestartPolicyNever) NOT to match PinImage=true")
	}

	// Smart Node Watch: unrelated image churn enqueues 0 ImagePrewarms; matching digest enqueues ipw.
	oldN := node1.DeepCopy()
	unrelatedN := node1.DeepCopy()
	unrelatedN.Status.Images = []corev1.ContainerImage{{Names: []string{"busybox:latest"}}}
	if reqs := r.requestsForNodeUpdate(t.Context(), oldN, unrelatedN); len(reqs) != 0 {
		t.Fatalf("unrelated node image churn enqueued %v, want 0", reqs)
	}
	matchingN := unrelatedN.DeepCopy()
	matchingN.Status.Images = append(matchingN.Status.Images, corev1.ContainerImage{Names: []string{"ubuntu@" + overhaulDigest}})
	if reqs := r.requestsForNodeUpdate(t.Context(), unrelatedN, matchingN); len(reqs) != 1 || reqs[0].Name != ipw.Name {
		t.Fatalf("matching node image update enqueued %v, want [%s]", reqs, ipw.Name)
	}
}

func TestCommitC1C2Bug4Bug10AndMultiArch(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	buildNS := overhaulNS + BuildNamespaceSuffixDefault
	unlabeledBuildNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: buildNS}}

	fc := fake.NewClientBuilder().WithScheme(s).WithObjects(unlabeledBuildNS).Build()
	r := &DevBoxCommitReconciler{
		Client:    fc,
		APIReader: fc,
		Scheme:    s,
		Config: Config{
			CommitImage:          testCommitImage,
			RegistrySecret:       testRegistrySecret,
			BuildNamespaceSuffix: BuildNamespaceSuffixDefault,
			TargetArch:           "arm64",
		},
	}

	// C1: refuse adopting pre-existing unlabeled build namespace.
	if err := r.ensureBuildNamespace(t.Context(), buildNS, overhaulNS); err == nil {
		t.Fatal("expected ensureBuildNamespace to refuse unlabeled existing namespace")
	}

	// C2: postCommitPrewarmPullSecrets never includes buildNS/regSecret.
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: overhaulBoxName, Namespace: overhaulNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "user-pull"}},
		},
	}
	commit := &devpilotv1alpha1.DevBoxCommit{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: overhaulNS},
	}
	refs := r.postCommitPrewarmPullSecrets(t.Context(), commit, box)
	for _, ref := range refs {
		if ref.Namespace == buildNS || ref.Name == testRegistrySecret {
			t.Fatalf("postCommitPrewarmPullSecrets leaked build/push secret: %+v", refs)
		}
	}

	// Multi-arch: commitTargetArch propagates --arch=arm64 to devbox-commit container args.
	args := r.commitContainer(commit, box, "", "arm64").Args
	if !slices.Contains(args, "--arch=arm64") {
		t.Fatalf("expected --arch=arm64 in commit container args, got %v", args)
	}

	// Bug #10: VolumeSnapshot with Status.Error returns errSnapshotFailed.
	errMsg := "CSI backend quota full"
	failedSnap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "c1" + CommitSnapshotSuffix, Namespace: overhaulNS},
		Status:     &snapshotv1.VolumeSnapshotStatus{Error: &snapshotv1.VolumeSnapshotError{Message: &errMsg}},
	}
	if err := controllerutil.SetControllerReference(commit, failedSnap, s); err != nil {
		t.Fatal(err)
	}
	fcSnap := fake.NewClientBuilder().WithScheme(s).WithObjects(commit, failedSnap).WithStatusSubresource(commit).Build()
	rSnap := &DevBoxCommitReconciler{Client: fcSnap, APIReader: fcSnap, Scheme: s}
	if _, _, err := rSnap.ensureSourceSnapshot(t.Context(), commit, box, nil, "snapclass", devpilotv1alpha1.CommitModeOnlineSnapshot); !errors.Is(err, errCommitTerminal) {
		t.Fatalf("ensureSourceSnapshot(Status.Error) = %v, want errCommitTerminal", err)
	}
	if commit.Status.Phase != devpilotv1alpha1.CommitPhaseFailed {
		t.Fatalf("commit phase after snapshot error = %q, want Failed", commit.Status.Phase)
	}
	if cond := meta.FindStatusCondition(commit.Status.Conditions, ConditionReady); cond == nil || cond.Reason != "SnapshotFailed" {
		t.Fatalf("expected SnapshotFailed Ready condition, got %+v", commit.Status.Conditions)
	}

	// Bug #4: empty RESTMapper causes snapshotAPIAvailable=false.
	if snapshotAPIAvailable(meta.NewDefaultRESTMapper(nil)) {
		t.Fatal("snapshotAPIAvailable(empty mapper) = true, want false")
	}
}

func TestOperationBug14Bug31AndWatchMappers(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: overhaulBoxName, Namespace: overhaulNS, UID: types.UID("uid-op-1")},
		Spec: devpilotv1alpha1.DevBoxSpec{
			Image:    testUbuntuImage,
			RootDisk: devpilotv1alpha1.RootDiskSpec{Size: apiresource.MustParse(DefaultPrepullThreshold), StorageClassName: testStorageClassNVMe},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseFailed,
			Conditions: []metav1.Condition{{
				Type:   ConditionRootDiskReady,
				Status: metav1.ConditionTrue,
			}},
		},
	}
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "snap-restore",
			Namespace:   overhaulNS,
			Annotations: map[string]string{annotationSnapshotOperation: "op-snap-1"},
		},
		Status: &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true)},
	}
	pendingRestore := &devpilotv1alpha1.DevBoxOperation{
		ObjectMeta: metav1.ObjectMeta{Name: "op-restore-pending", Namespace: overhaulNS},
		Spec: devpilotv1alpha1.DevBoxOperationSpec{
			DevBoxName:   overhaulBoxName,
			Type:         devpilotv1alpha1.OperationTypeRestoreRootDisk,
			SnapshotName: snap.Name,
		},
		Status: devpilotv1alpha1.DevBoxOperationStatus{Phase: devpilotv1alpha1.OperationPhasePending},
	}

	snapMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{snapshotv1.SchemeGroupVersion})
	snapMapper.Add(snapshotv1.SchemeGroupVersion.WithKind("VolumeSnapshot"), meta.RESTScopeNamespace)

	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithRESTMapper(snapMapper).
		WithObjects(box, snap, pendingRestore).
		WithStatusSubresource(box, pendingRestore).
		Build()

	// Bug #14: Pending RestoreRootDisk blocks ensureRootDisk.
	active, err := hasActiveRestoreOperation(t.Context(), fc, box)
	if err != nil || !active {
		t.Fatalf("hasActiveRestoreOperation(Pending) = (%v, %v), want (true, nil)", active, err)
	}

	// Watch mappers: VolumeSnapshot O(1) annotation lookup + PVC delete lookup.
	if reqs := requestsForOperationSnapshot(t.Context(), snap); len(reqs) != 1 || reqs[0].Name != "op-snap-1" {
		t.Fatalf("requestsForOperationSnapshot = %v, want [op-snap-1]", reqs)
	}
	opRec := &DevBoxOperationReconciler{Client: fc, APIReader: fc, Scheme: s, Config: Config{DefaultRootDiskStorageClass: testStorageClassNVMe}}
	deletedPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      overhaulBoxName + RootDiskPVCSuffix,
			Namespace: overhaulNS,
			Labels:    map[string]string{LabelDevBoxName: overhaulBoxName},
		},
	}
	if reqs := opRec.requestsForDeletedPVC(t.Context(), deletedPVC); len(reqs) != 1 || reqs[0].Name != pendingRestore.Name {
		t.Fatalf("requestsForDeletedPVC = %v, want [%s]", reqs, pendingRestore.Name)
	}

	// Bug #31: RestoreRootDisk on a Failed DevBox resets Phase to PhasePending and clears ConditionRootDiskReady.
	if _, err := opRec.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pendingRestore)}); err != nil {
		t.Fatalf("Reconcile(RestoreRootDisk) error = %v", err)
	}
	afterOp := &devpilotv1alpha1.DevBoxOperation{}
	if err := fc.Get(t.Context(), client.ObjectKeyFromObject(pendingRestore), afterOp); err != nil {
		t.Fatal(err)
	}
	if afterOp.Status.Phase != devpilotv1alpha1.OperationPhaseSucceeded {
		t.Fatalf("RestoreRootDisk op phase = %q (message=%q), want Succeeded", afterOp.Status.Phase, afterOp.Status.Message)
	}
	afterBox := &devpilotv1alpha1.DevBox{}
	if err := fc.Get(t.Context(), client.ObjectKeyFromObject(box), afterBox); err != nil {
		t.Fatal(err)
	}
	if afterBox.Status.Phase != devpilotv1alpha1.PhasePending {
		t.Fatalf("after RestoreRootDisk Phase = %q, want Pending", afterBox.Status.Phase)
	}
	if conditionOf(afterBox, ConditionRootDiskReady) != nil {
		t.Fatalf("expected ConditionRootDiskReady cleared after RestoreRootDisk, got %+v", afterBox.Status.Conditions)
	}
}

func TestEventDrivenDevBoxStateCollectorAndTemplateDefaults(t *testing.T) {
	t.Parallel()

	col := NewEventDrivenDevBoxStateCollector()
	tpl := &devpilotv1alpha1.DevBoxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-tpl"},
		Spec: devpilotv1alpha1.DevBoxTemplateSpec{
			Defaults: devpilotv1alpha1.DevBoxTemplateDefaults{
				Resources: &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:                 apiresource.MustParse("4"),
						corev1.ResourceName("amd.com/gpu"): apiresource.MustParse("1"),
					},
				},
			},
		},
	}
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: "tpl-box", Namespace: overhaulNS},
		Spec: devpilotv1alpha1.DevBoxSpec{
			TemplateRef: &devpilotv1alpha1.DevBoxTemplateRef{Name: tpl.Name},
		},
		Status: devpilotv1alpha1.DevBoxStatus{Phase: devpilotv1alpha1.PhaseRunning},
	}
	ipw := &devpilotv1alpha1.ImagePrewarm{
		ObjectMeta: metav1.ObjectMeta{Name: "warm-1"},
		Status:     devpilotv1alpha1.ImagePrewarmStatus{DesiredNodes: 5, WarmedNodes: 3, InProgressNodes: 2},
	}

	col.OnDevBoxAddOrUpdate(box)
	col.OnTemplateAddOrUpdate(tpl)
	col.OnImagePrewarmAddOrUpdate(ipw)

	want := `
# HELP devbox_allocated_resources Total resources allocated to Running and Starting DevBoxes by namespace and resource.
# TYPE devbox_allocated_resources gauge
devbox_allocated_resources{namespace="team-overhaul",resource="amd.com/gpu"} 1
devbox_allocated_resources{namespace="team-overhaul",resource="cpu"} 4
# HELP devbox_image_prewarm_nodes Current node counts per ImagePrewarm and rollout state.
# TYPE devbox_image_prewarm_nodes gauge
devbox_image_prewarm_nodes{name="warm-1",state="desired"} 5
devbox_image_prewarm_nodes{name="warm-1",state="failed"} 0
devbox_image_prewarm_nodes{name="warm-1",state="in_progress"} 2
devbox_image_prewarm_nodes{name="warm-1",state="warmed"} 3
# HELP devbox_instances Current number of DevBox instances by namespace, phase, and stop reason.
# TYPE devbox_instances gauge
devbox_instances{namespace="team-overhaul",phase="Running",stop_reason=""} 1
`
	if err := testutil.CollectAndCompare(col, strings.NewReader(want)); err != nil {
		t.Fatalf("event-driven CollectAndCompare mismatch:\n%v", err)
	}

	col.OnDevBoxDelete(box)
	col.OnImagePrewarmDelete(ipw.Name)
	if err := testutil.CollectAndCompare(col, strings.NewReader("")); err != nil {
		t.Fatalf("expected zero metrics after delete, got:\n%v", err)
	}
}

func TestDiagnosticsPoolAsyncAndDirtyCheck(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{Name: overhaulBoxName, Namespace: overhaulNS, UID: types.UID("uid-diag-1")},
		Status:     devpilotv1alpha1.DevBoxStatus{Phase: devpilotv1alpha1.PhaseRunning},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: overhaulBoxName, Namespace: overhaulNS},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if err := controllerutil.SetControllerReference(box, pod, s); err != nil {
		t.Fatal(err)
	}

	var statusPatches atomic.Int64
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(box, pod).
		WithStatusSubresource(box).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				statusPatches.Add(1)
				return c.Status().Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	checker := &fakeDiagnosticsChecker{
		state: initroot.RuntimeState{
			RootDiskPercent: 40,
			RootDiskUsed:    40 << 30,
			RootDiskTotal:   100 << 30,
		},
	}
	pool := &DiagnosticsPool{Client: fc, Checker: checker, Workers: 1}
	pool.ensureInit()

	// First sample patches status (initial telemetry).
	pool.processItem(t.Context(), diagnosticsWorkItem{key: client.ObjectKeyFromObject(box), uid: box.UID, pod: pod})
	if statusPatches.Load() != 1 {
		t.Fatalf("first diagnostics sample patches = %d, want 1", statusPatches.Load())
	}

	// Second sample with unchanged metrics (< 64MiB delta) must NOT write to etcd!
	checker.state.RootDiskUsed += 1 << 20
	pool.processItem(t.Context(), diagnosticsWorkItem{key: client.ObjectKeyFromObject(box), uid: box.UID, pod: pod})
	if statusPatches.Load() != 1 {
		t.Fatalf("no-op diagnostics sample should suppress PATCH, got %d patches", statusPatches.Load())
	}

	// Material change (GPUActive toggled) triggers status PATCH.
	checker.state.GPUActive = true
	pool.processItem(t.Context(), diagnosticsWorkItem{key: client.ObjectKeyFromObject(box), uid: box.UID, pod: pod})
	if statusPatches.Load() != 2 {
		t.Fatalf("material diagnostics change patches = %d, want 2", statusPatches.Load())
	}
}

func TestWakeServerAuthCoalescingWatchAndDebounce(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       overhaulBoxName,
			Namespace:  overhaulNS,
			Generation: 1,
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateRunning,
			Image:        testUbuntuImage,
			Access:       devpilotv1alpha1.DevBoxAccess{AutoWake: true},
		},
		Status: devpilotv1alpha1.DevBoxStatus{
			Phase: devpilotv1alpha1.PhaseRunning,
			Conditions: []metav1.Condition{{
				Type:   ConditionReady,
				Status: metav1.ConditionTrue,
			}},
		},
	}

	var patchCount atomic.Int64
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(box).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patchCount.Add(1)
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	srv := NewWakeServer(fc, fc, ":0")
	srv.AuthToken = "super-secret-token"
	h := srv.Handler()
	path := fmt.Sprintf("/wake/%s/%s", overhaulNS, overhaulBoxName)

	// Missing/wrong token returns 401; /healthz remains unauthenticated 200.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /wake = %d, want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unauthenticated GET /healthz = %d, want 200", rec.Code)
	}

	// Authorized request writes AnnotationLastActive once; second request within 2m is debounced!
	req1 := httptest.NewRequest(http.MethodPost, path, nil)
	req1.Header.Set("Authorization", "Bearer super-secret-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req1)
	if rec.Code != http.StatusOK || patchCount.Load() != 1 {
		t.Fatalf("first authorized wake = (%d, patches=%d), want (200, 1)", rec.Code, patchCount.Load())
	}
	req2 := httptest.NewRequest(http.MethodPost, path, nil)
	req2.Header.Set("Authorization", "Bearer super-secret-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req2)
	if rec.Code != http.StatusOK || patchCount.Load() != 1 {
		t.Fatalf("debounced wake = (%d, patches=%d), want (200, 1)", rec.Code, patchCount.Load())
	}

	// Watch broadcaster coalescing: 20 concurrent wait=true requests receive 200 on NotifyKey without polling.
	startingBox := box.DeepCopy()
	startingBox.Name = "waking-box"
	startingBox.ResourceVersion = ""
	startingBox.Status.Phase = devpilotv1alpha1.PhaseStarting
	startingBox.Status.Conditions = nil
	if err := fc.Create(t.Context(), startingBox); err != nil {
		t.Fatal(err)
	}
	watchSrv := NewWakeServer(fc, fc, ":0")
	watchSrv.EnableWatchMode()
	watchSrv.PollInterval = time.Hour // guarantees polling never fires during test
	watchH := watchSrv.Handler()
	watchKey := client.ObjectKeyFromObject(startingBox)
	watchPath := fmt.Sprintf("/wake/%s/%s?wait=true&timeout=5s", startingBox.Namespace, startingBox.Name)

	const waiters = 20
	var wg sync.WaitGroup
	codes := make([]int, waiters)
	wg.Add(waiters)
	for i := range waiters {
		go func(idx int) {
			defer wg.Done()
			w := httptest.NewRecorder()
			watchH.ServeHTTP(w, httptest.NewRequest(http.MethodPost, watchPath, nil))
			codes[idx] = w.Code
		}(i)
	}

	// Wait briefly until waiters subscribe, then mark Ready and broadcast via NotifyKey.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		watchSrv.watchMu.Lock()
		subscribed := len(watchSrv.waiters) > 0
		watchSrv.watchMu.Unlock()
		if subscribed {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cur := &devpilotv1alpha1.DevBox{}
	if err := fc.Get(t.Context(), watchKey, cur); err != nil {
		t.Fatal(err)
	}
	cur.Status.Phase = devpilotv1alpha1.PhaseRunning
	cur.Status.Conditions = []metav1.Condition{{Type: ConditionReady, Status: metav1.ConditionTrue}}
	if err := fc.Update(t.Context(), cur); err != nil {
		t.Fatal(err)
	}
	watchSrv.NotifyKey(watchKey)
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("waiter[%d] status = %d, want 200", i, code)
		}
	}

	// Rate limiter returns 429 once burst is exhausted.
	rlSrv := NewWakeServer(fc, fc, ":0")
	rlSrv.RateLimitPerSecond = 0.01
	rlSrv.RateLimitBurst = 1
	rlH := rlSrv.Handler()
	recA := httptest.NewRecorder()
	rlH.ServeHTTP(recA, httptest.NewRequest(http.MethodPost, path, nil))
	recB := httptest.NewRecorder()
	rlH.ServeHTTP(recB, httptest.NewRequest(http.MethodPost, path, nil))
	if recA.Code != http.StatusOK || recB.Code != http.StatusTooManyRequests {
		t.Fatalf("rate limit codes = (%d, %d), want (200, 429)", recA.Code, recB.Code)
	}
}

func TestDevBoxReconcileFailsOnForeignService(t *testing.T) {
	t.Parallel()

	s := newOverhaulScheme(t)
	box := &devpilotv1alpha1.DevBox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       overhaulBoxName,
			Namespace:  overhaulNS,
			UID:        types.UID("uid-svc-conflict"),
			Generation: 1,
		},
		Spec: devpilotv1alpha1.DevBoxSpec{
			DesiredState: devpilotv1alpha1.DesiredStateRunning,
			Image:        testUbuntuImage,
			RootDisk:     devpilotv1alpha1.RootDiskSpec{Size: apiresource.MustParse("20Gi")},
			Access: devpilotv1alpha1.DevBoxAccess{
				SSH: &devpilotv1alpha1.SSHAccess{AuthorizedKeys: []string{testUserKey}},
			},
		},
	}
	foreignSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "http", Port: 80}}},
	}
	fc := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(box, foreignSvc).
		WithStatusSubresource(box).
		Build()
	r := &DevBoxReconciler{
		Client:    fc,
		APIReader: fc,
		Scheme:    s,
		Config:    Config{InitImage: testInitImage, DefaultRootDiskStorageClass: testStorageClassNVMe},
		Images:    benchImageResolver{info: ImageInfo{ImageRef: testUbuntuImage, Digest: overhaulDigest}},
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}); err != nil {
		t.Fatalf("Reconcile(foreign Service) returned error = %v, want terminal Failed status", err)
	}
	after := &devpilotv1alpha1.DevBox{}
	if err := fc.Get(t.Context(), client.ObjectKeyFromObject(box), after); err != nil {
		t.Fatal(err)
	}
	if after.Status.Phase != devpilotv1alpha1.PhaseFailed || after.Status.ServiceName != "" {
		t.Fatalf("expected PhaseFailed and empty ServiceName, got Phase=%q ServiceName=%q", after.Status.Phase, after.Status.ServiceName)
	}
	readyCond := conditionOf(after, ConditionReady)
	if readyCond == nil || readyCond.Reason != reasonResourceConflict {
		t.Fatalf("expected Ready condition Reason=%s, got %+v", reasonResourceConflict, readyCond)
	}
}
