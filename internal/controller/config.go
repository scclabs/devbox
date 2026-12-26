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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/policy"
)

// Config carries the operator-wide knobs that are not derived from a DevBox.
// It is populated from manager flags so the same binary can serve clusters
// with different storage backends and image registries.
type Config struct {
	// InitImage is the fully qualified reference of the devbox-init helper
	// binary image, injected as an init container into every DevBox pod.
	InitImage string
	// CommitImage is the fully qualified reference of the devbox-commit image
	// that DevBoxCommit build Jobs run. Empty disables commits.
	CommitImage string
	// RegistrySecret names a docker config secret in the commit namespace. When
	// set, a build Job mounts it and pushes with those credentials.
	RegistrySecret string
	// DefaultRootDiskStorageClass is applied to newly created root disk claims
	// when DevBox.spec.rootDisk.storageClassName is omitted. Existing claims
	// always retain the storage class they were bound with.
	DefaultRootDiskStorageClass string
	// DefaultSnapshotClasses maps a root disk StorageClass to the
	// VolumeSnapshotClass used for online commits.
	DefaultSnapshotClasses map[string]string
	// RetentionDaysAfterStop is the cluster-wide number of days a Stopped
	// DevBox may sit idle before automatic release. Nil defaults to
	// DefaultRetentionDays (15); 0 disables automatic release.
	RetentionDaysAfterStop *int32
	// RetentionReclaim says what happens to a root disk whose DevBox sat out
	// its retention window: ReclaimDelete deletes it with the DevBox (default),
	// and ReclaimTrash labels it for an external recycler such as voltrash.
	// Empty means ReclaimDelete.
	RetentionReclaim string
	// RetentionTrashLabel sets the label key applied to expired PVCs when
	// RetentionReclaim is ReclaimTrash. Empty defaults to LabelExpireAt.
	RetentionTrashLabel string
	// PrewarmNamespace is the namespace where cluster-scoped ImagePrewarm
	// resources create their zero-GPU pre-warm and sentinel Pods. When empty,
	// DEVBOX_NAMESPACE or DefaultPrewarmNamespace is used.
	PrewarmNamespace string
	// AutoPrewarmEnabled turns on automatic LRU ImagePrewarm creation for
	// public large base images once a DevBox starts cleanly on them.
	AutoPrewarmEnabled bool
	// AutoPrewarmMirrorOnly restricts automatic ImagePrewarm creation to images
	// rewritten through RegistryMirrors when true (default true when nil).
	AutoPrewarmMirrorOnly *bool
	// AutoPrewarmMinSizeBytes is the minimum base image manifest size eligible
	// for automatic ImagePrewarm creation. Zero defaults to DefaultAutoPrewarmMinSize.
	AutoPrewarmMinSizeBytes int64
	// AutoPrewarmMaxImages caps the number of auto-managed ImagePrewarm objects
	// retained simultaneously; older entries are evicted by last-used-at LRU.
	AutoPrewarmMaxImages int
	// AutoPrewarmMaxConcurrency caps concurrent prewarm Pods per auto-managed
	// ImagePrewarm object.
	AutoPrewarmMaxConcurrency int32
	// AutoPrewarmTTLHours sets ttlHoursAfterComplete on auto-managed ImagePrewarm
	// objects so idle entries expire automatically.
	AutoPrewarmTTLHours int32
	// AutoPrewarmNodeSelector restricts auto-managed ImagePrewarm Pods to
	// matching nodes.
	AutoPrewarmNodeSelector map[string]string
	// AutoPrewarmTolerations attaches tolerations to auto-managed ImagePrewarm
	// Pods (subject to the same safety checks as manual ImagePrewarm).
	AutoPrewarmTolerations []corev1.Toleration
	// PrepullThresholdBytes is the minimum base image size (sum of manifest
	// layer sizes) that triggers automatic two-phase GPU-free pre-pulling when
	// DevBox.spec.scheduling.prepull is Auto. Zero disables Auto pre-pulling.
	PrepullThresholdBytes int64
	// FreezeCSIDrivers lists CSI driver names whose online commits must
	// promote Sync consistency to Freeze (e.g. loop-backed ext4 images served
	// by scclabs/loop-csi). Nil defaults to DefaultFreezeCSIDrivers.
	FreezeCSIDrivers []string

	// TargetArch sets the default CPU architecture used when resolving OCI
	// base image manifests and running devbox-commit Jobs (e.g. "amd64",
	// "arm64"). Empty defaults to runtime.GOARCH.
	TargetArch string

	// AccessHTTPGateway is the Gateway API Gateway that HTTP and gRPC access
	// ports attach to. When set, the operator owns one HTTPRoute (or
	// GRPCRoute) per access port. Empty leaves HTTP routing to someone else.
	AccessHTTPGateway types.NamespacedName
	// AccessHTTPSection is the listener on AccessHTTPGateway the routes bind
	// to. Empty attaches to every listener that admits them.
	AccessHTTPSection string
	// AccessDomain is the public DNS suffix of the route hostnames,
	// <port>-<devbox>-<namespace>.<domain>. Required with AccessHTTPGateway.
	AccessDomain string
	// AccessScheme is the URL scheme for published HTTP endpoints: https
	// (default) or http, which also switches gRPC endpoints to grpc.
	AccessScheme string
	// AccessPublicPort is the external port used in published URLs. Zero omits
	// the port for the scheme default.
	AccessPublicPort int

	// AccessSSHGateway is the sshgw.scclabs.dev SSHGateway that SSH access
	// attaches to. When set, the operator owns one SSHRoute per DevBox with
	// SSH keys configured. Empty leaves SSH routing to someone else.
	AccessSSHGateway types.NamespacedName
	// AccessSSHSection is the listener (sectionName) on AccessSSHGateway that
	// SSHRoutes bind to. Empty attaches to every compatible listener.
	AccessSSHSection string
	// AccessSSHHost overrides the published SSH address, host[:port]. Empty
	// uses the SSHRoute's reported endpoint or the first address the
	// SSHGateway reports in its status.
	AccessSSHHost string
	// SSHGatewayTrustedKeys names a ConfigMap or Secret whose authorized keys
	// hold the public keys the SSH gateway logs in to backends with. When empty
	// and AccessSSHGateway is set, auto-discovers ConfigMap
	// <AccessSSHGateway.Namespace>/sshgw-trusted-keys first, falling back to
	// Secret <AccessSSHGateway.Namespace>/sshgw-identity.
	SSHGatewayTrustedKeys types.NamespacedName
	// SSHGatewayTrustedKeysKind pins the object kind for SSHGatewayTrustedKeys
	// ("", "ConfigMap", or "Secret"). Empty tries ConfigMap with Secret fallback.
	SSHGatewayTrustedKeysKind string

	// AccessTCPGateway is the Gateway API Gateway that protocol=TCP access ports
	// attach to via TCPRoute. Empty leaves TCP routing unconfigured.
	AccessTCPGateway types.NamespacedName
	// AccessTCPSection is the listener (sectionName) on AccessTCPGateway that
	// TCPRoutes bind to. Empty binds to every compatible listener.
	AccessTCPSection string
	// AccessTCPHost overrides the published host (optionally host:port) for
	// protocol=TCP endpoints. Empty discovers the TCP Gateway's reported address.
	AccessTCPHost string
	// AccessTCPPublicPort is the external port published for protocol=TCP
	// endpoints when AccessTCPHost does not include a port. Zero omits it
	// unless discovered from the TCP Gateway listener.
	AccessTCPPublicPort int

	// WakeBindAddress is the HTTP listen address (e.g. ":8090") for the
	// auto-wake proxy serving DevBoxes with spec.access.autoWake=true. Empty or
	// "0" disables the wake proxy.
	WakeBindAddress string
	// WakeAuthToken optionally requires "Authorization: Bearer <token>" on
	// POST /wake/{namespace}/{name} requests. Empty disables token auth. Since
	// namespace scoping landed (issue #121) this legacy token is accepted only
	// for the namespaces listed in WakeAuthTokenNamespaces.
	WakeAuthToken string
	// WakeAuthTokenNamespaces lists the namespaces WakeAuthToken may wake. The
	// single entry "*" restores cluster-wide behaviour; an empty list means the
	// legacy token authorizes no namespace (fail-closed). Entries must be "*" or
	// DNS1123 labels.
	WakeAuthTokenNamespaces []string
	// WakeScopedTokensSecretName names a Secret whose keys are namespaces and
	// whose values are the bearer tokens authorized to wake DevBoxes in that
	// namespace. Empty disables namespace-scoped credentials.
	WakeScopedTokensSecretName string
	// WakeScopedTokensSecretNamespace is the namespace holding
	// WakeScopedTokensSecretName. Empty makes a configured Secret unreadable,
	// which authorizes nothing (fail-closed).
	WakeScopedTokensSecretNamespace string
	// WakeServiceName, WakeServiceNamespace, and WakeServicePort identify the
	// ClusterIP Service fronting WakeServer. When set alongside WakeBindAddress,
	// HTTPRoutes of non-ready autoWake DevBoxes are routed here so incoming HTTP
	// traffic wakes the instance automatically.
	WakeServiceName      string
	WakeServiceNamespace string
	WakeServicePort      int32

	// DefaultIdleShutdownMinutes is the cluster-wide default idle shutdown
	// duration applied when spec.lifecycle.idleShutdownMinutes is omitted or 0.
	// Zero disables the cluster default.
	DefaultIdleShutdownMinutes int32
	// MaxIdleShutdownMinutes caps spec.lifecycle.idleShutdownMinutes cluster-wide.
	// Zero disables the cap.
	MaxIdleShutdownMinutes int32

	// AllowedImageRegistries optionally restricts DevBox spec.image values to
	// matching registry hosts or repository prefixes (e.g. "nvcr.io",
	// "ghcr.io/scclabs/"). Empty permits any registry.
	AllowedImageRegistries []string
	// AllowedInternalRegistries optionally lists internal registry hosts or
	// wildcards (e.g. "harbor.corp.internal", "registry.devbox.svc:5000")
	// permitted to resolve to RFC1918/ULA private IPs or cluster-internal DNS.
	AllowedInternalRegistries []string
	// RegistryMirrors optionally maps upstream public registry hosts (e.g.
	// "docker.io", "nvcr.io", "ghcr.io") to pull-through mirror prefixes such as
	// an in-cluster Harbor Proxy Cache ("cr.example.com/proxy/nvcr.io").
	// Rewriting is applied transparently during image resolution, Pod/Prewarm
	// pulls, and DevBoxCommit base reads while keeping DevBox.spec.image and
	// status.activeImage unchanged. Private upstream images with explicit
	// user pull credentials for the upstream host bypass mirror rewriting.
	RegistryMirrors map[string]string

	// EnableTenantNetworkPolicy enables operator-managed NetworkPolicy isolation
	// for DevBox workload Pods and isolated Commit build namespaces.
	EnableTenantNetworkPolicy bool
	// TenantNetPolGatewayNamespaces lists namespaces permitted to reach DevBox
	// access ports under tenant NetworkPolicy. When empty, namespaces are
	// auto-derived from configured gateways (plus operator namespace when wake
	// proxy is enabled).
	TenantNetPolGatewayNamespaces []string
	// TenantNetPolGatewayPodSelector optionally narrows gateway Ingress peers
	// to pods carrying all specified labels.
	TenantNetPolGatewayPodSelector map[string]string
	// TenantNetPolBlockedCIDRs lists additional IPv4/IPv6 CIDR blocks excluded
	// from tenant and build-namespace NetworkPolicy egress.
	TenantNetPolBlockedCIDRs []string
	// TenantNetPolAllowedInternalCIDRs lists explicit internal IPv4/IPv6 CIDR
	// blocks permitted for tenant and build-namespace NetworkPolicy egress.
	TenantNetPolAllowedInternalCIDRs []string
	// TenantNetPolAllowedEgressNamespaces lists explicit cluster namespaces
	// permitted for tenant and commit-build NetworkPolicy egress (e.g.
	// ingress-nginx, harbor) so Cilium and other CNI plugins can reach in-cluster
	// registries via namespaceSelector rather than Pod IP CIDRs.
	TenantNetPolAllowedEgressNamespaces []string
	// TenantNetPolSkipNamespaceLabelKeys lists optional Namespace label keys
	// whose presence causes the operator to skip creating (and clean up any
	// owned) per-DevBox tenant NetworkPolicy in that namespace, delegating
	// tenant network isolation to an external namespace policy controller.
	TenantNetPolSkipNamespaceLabelKeys []string

	// AllowedPodLabels lists additional DevBox label keys permitted to propagate
	// onto workload Pods (e.g. "kueue.x-k8s.io/queue-name"). Reserved operator
	// and NRI prefixes are always rejected.
	AllowedPodLabels []string
	// InstanceTypeLabel sets the label/annotation key propagated for external
	// flavor-injection Pod webhooks. Empty defaults to LabelInstanceType.
	InstanceTypeLabel string

	// GPUResources maps extended GPU/accelerator resource names to optional
	// Kubernetes RuntimeClass names (empty string omits RuntimeClassName).
	// Nil defaults to {"nvidia.com/gpu": "nvidia"}.
	GPUResources map[corev1.ResourceName]string

	// EnableRDMA enables RDMA device support (IPC_LOCK capability and RDMA
	// scheduling annotations) for DevBoxes requesting configured RDMAResources.
	EnableRDMA bool
	// RDMAResources lists extended Kubernetes resource names treated as RDMA
	// devices. Nil defaults to ["rdma/hca"].
	RDMAResources []corev1.ResourceName
	// RDMAAllowedNetworks optionally restricts Multus NADs propagated via
	// k8s.v1.cni.cncf.io/networks on RDMA-enabled DevBoxes.
	RDMAAllowedNetworks []string

	// DiagnosticsInterval controls how often the controller samples in-container
	// runtime diagnostics (root disk utilization, OOM kills, GPU activity) into
	// status.diagnostics. Zero disables periodic sampling.
	DiagnosticsInterval time.Duration

	// PingGroupRange configures the pod-level net.ipv4.ping_group_range safe
	// sysctl for DevBox pods so unprivileged ICMP ping works without
	// CAP_NET_RAW. Nil defaults to DefaultPingGroupRange; pointing to "1 0"
	// explicitly disables ICMP echo sockets in the pod netns; pointing to ""
	// omits injecting the sysctl (deferring to node/CRI defaults).
	PingGroupRange *string

	// EnableDocker permits DevBox resources with spec.docker.enabled=true to
	// opt into the host-side docker-nri NRI daemon. False rejects such
	// DevBoxes with Reason=DockerDisabled.
	EnableDocker bool
	// DockerStorageLimit is the per-DevBox writable Docker container/image
	// storage cap advertised to docker-nri (e.g. "50Gi"). Empty defaults to
	// DefaultDockerStorageLimit.
	DockerStorageLimit string
	// DockerNodeSelector optionally constrains Docker-enabled DevBox pods (and
	// their GPU-free prepull pods) to nodes carrying these labels during a
	// staged docker-nri rollout.
	DockerNodeSelector map[string]string

	// EnableResourceView opts DevBox pods into the host-side resview-nri NRI
	// daemon so free, lscpu, iostat, top, and uptime report container-scoped
	// Cgroup v2 resources instead of host hardware.
	EnableResourceView bool

	// EnableKubernetesAccess permits DevBoxes with spec.kubernetesAccess to
	// mount a short-lived projected ServiceAccount token and generate an
	// in-container kubeconfig. Off by default (fail-closed).
	EnableKubernetesAccess bool
	// AllowedKubernetesServiceAccounts optionally restricts
	// spec.kubernetesAccess.serviceAccountName to an explicit allowlist of
	// ServiceAccount names. Empty allows any non-default ServiceAccount that
	// satisfies KubernetesSARequiredLabel (when configured).
	AllowedKubernetesServiceAccounts []string
	// KubernetesSARequiredLabel optionally requires the referenced
	// ServiceAccount in the DevBox namespace to carry this exact "key=value"
	// label (e.g. "workspace.scclabs.dev/pod-mountable-sa=true").
	KubernetesSARequiredLabel string
	// KubernetesAccessAPIServerCIDRs optionally lists API server CIDR blocks
	// permitted on TCP ports 443 and 6443 in operator-managed tenant
	// NetworkPolicies for DevBoxes with spec.kubernetesAccess enabled.
	KubernetesAccessAPIServerCIDRs []string

	// RootDiskAccessMode sets the PVC access mode for newly created root disk
	// and persistent Docker disk claims: ReadWriteOnce (default) or
	// ReadWriteOncePod (for CSI drivers supporting SINGLE_NODE_SINGLE_WRITER).
	RootDiskAccessMode corev1.PersistentVolumeAccessMode

	// CommitPushAuthMode selects how DevBoxCommit Jobs authenticate when pushing
	// images: "namespace-secret" (default, mounts RegistrySecret from the commit
	// namespace) or "token-exchange" (controller exchanges a devbox-system System
	// Robot credential for a short-lived, single-repository OCI Bearer token).
	CommitPushAuthMode string
	// CommitSystemCredentialsFile points to a read-only mounted dockerconfigjson
	// file in devbox-system holding the devbox-commit System Robot credentials
	// (required when CommitPushAuthMode is "token-exchange").
	CommitSystemCredentialsFile string
	// CommitRegistryCAFile optionally points to a PEM CA certificate bundle used
	// to verify private registry TLS certificates during token exchange and
	// devbox-commit pushes.
	CommitRegistryCAFile string
	// CommitPullSecret optionally names a read-only dockerconfigjson Secret in
	// the tenant namespace (for example "imgbuild-registry-pull") mounted into
	// commit Jobs to pull private base images separately from push credentials.
	CommitPullSecret string
	// CommitTokenExchangePublicPrefixes optionally lists same-registry public
	// repository prefixes (for example "cr.example.com/public/" or "public/")
	// permitted to receive a read-only ":pull" scope during token exchange when
	// a DevBoxCommit's base image lives on the same registry as its destination.
	CommitTokenExchangePublicPrefixes []string

	// CommitAllowedRepositories optionally restricts DevBoxCommit destination
	// repositories to matching prefixes. Entries may include "{namespace}",
	// which is expanded to the commit's namespace at reconcile time (for
	// example "cr.example.com/{namespace}/"). Empty allows any valid repository
	// in namespace-secret mode; required with "{namespace}" in every entry when
	// CommitPushAuthMode is "token-exchange".
	CommitAllowedRepositories []string
	// CommitCPURequest, CommitCPULimit, CommitMemoryRequest, CommitMemoryLimit
	// and CommitScratchSizeLimit bound the resources consumed by DevBoxCommit
	// build Jobs so an unqueued helper pod cannot exhaust node CPU, RAM or disk.
	CommitCPURequest       string
	CommitCPULimit         string
	CommitMemoryRequest    string
	CommitMemoryLimit      string
	CommitScratchSizeLimit string
	// CommitOptimize* optionally override DevBoxCommit build Job resources when
	// spec.optimizeBaseLayers is true (re-compressing legacy base layers).
	CommitOptimizeCPURequest       string
	CommitOptimizeCPULimit         string
	CommitOptimizeMemoryRequest    string
	CommitOptimizeMemoryLimit      string
	CommitOptimizeScratchSizeLimit string

	// MeteringSink selects the external metering destination: "none" (default),
	// "webhook", or "event".
	MeteringSink string
	// MeteringCluster optionally tags outbound metering events with a cluster name.
	MeteringCluster string
	// MeteringWebhookURL is the HTTP endpoint for --metering-sink=webhook.
	MeteringWebhookURL string
	// MeteringWebhookToken is an optional static Bearer token for the webhook sink.
	MeteringWebhookToken string
	// MeteringWebhookTokenFile reads the Bearer token from a mounted Secret file.
	MeteringWebhookTokenFile string
	// MeteringWebhookHMACSecret optionally signs webhook payloads with HMAC-SHA256.
	MeteringWebhookHMACSecret string
	// MeteringWebhookTimeout bounds each HTTP delivery attempt.
	MeteringWebhookTimeout time.Duration
	// MeteringWorkers sets the number of async delivery workers (default 4).
	MeteringWorkers int
	// MeteringPendingMax bounds status.pendingSegments outbox size (default 8, max 16).
	MeteringPendingMax int
	// MeteringLegacySegmentsMax controls backward-compatible mirroring into the
	// deprecated status.segments slice during migration. Nil or 0 disables legacy
	// writes and migrates existing DevBox objects off status.segments.
	MeteringLegacySegmentsMax *int
}

// EffectiveMeteringPendingMax returns the bounded outbox cap for pendingSegments.
func (c Config) EffectiveMeteringPendingMax() int {
	if c.MeteringPendingMax <= 0 {
		return defaultPendingSegmentsMax
	}
	if c.MeteringPendingMax > maxPendingSegmentsCap {
		return maxPendingSegmentsCap
	}
	return c.MeteringPendingMax
}

// EffectiveMeteringLegacySegmentsMax returns the retention cap for deprecated
// status.segments (0 means disabled).
func (c Config) EffectiveMeteringLegacySegmentsMax() int {
	if c.MeteringLegacySegmentsMax == nil || *c.MeteringLegacySegmentsMax <= 0 {
		return 0
	}
	if *c.MeteringLegacySegmentsMax > maxUsageSegments {
		return maxUsageSegments
	}
	return *c.MeteringLegacySegmentsMax
}

// NorthboundEnabled reports whether the operator owns any northbound route.
// When it does not, status.endpoints is left alone for whoever does.
func (c Config) NorthboundEnabled() bool {
	return c.AccessHTTPGateway.Name != "" || c.AccessSSHGateway.Name != "" || c.AccessTCPGateway.Name != ""
}

// RetentionDays returns the effective stop retention window in days.
func (c Config) RetentionDays() int32 {
	if c.RetentionDaysAfterStop == nil {
		return DefaultRetentionDays
	}
	return *c.RetentionDaysAfterStop
}

// TrustedKeysKind* identify explicit object kinds for --ssh-gateway-trusted-keys.
const (
	TrustedKeysKindConfigMap = "ConfigMap"
	TrustedKeysKindSecret    = "Secret"
)

// ParseObjectRef parses a "<namespace>/<name>" reference. An empty string is
// the zero value, which disables whatever the reference configures.
func ParseObjectRef(raw string) (types.NamespacedName, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return types.NamespacedName{}, nil
	}
	namespace, name, ok := strings.Cut(raw, "/")
	if !ok || namespace == "" || name == "" || strings.Contains(name, "/") {
		return types.NamespacedName{}, fmt.Errorf("%q is not a <namespace>/<name> reference", raw)
	}
	return types.NamespacedName{Namespace: namespace, Name: name}, nil
}

// ParseTrustedKeysRef parses "[<secret|configmap>/]<namespace>/<name>" into an
// explicit object kind ("" when unprefixed) and NamespacedName. Empty input
// yields ("", zero, nil).
func ParseTrustedKeysRef(raw string) (kind string, ref types.NamespacedName, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", types.NamespacedName{}, nil
	}
	lower := strings.ToLower(trimmed)
	var rest string
	switch {
	case strings.HasPrefix(lower, "secret/"):
		kind = TrustedKeysKindSecret
		rest = trimmed[len("secret/"):]
	case strings.HasPrefix(lower, "configmap/"):
		kind = TrustedKeysKindConfigMap
		rest = trimmed[len("configmap/"):]
	default:
		rest = trimmed
	}
	ref, err = ParseObjectRef(rest)
	if err != nil {
		return "", types.NamespacedName{}, fmt.Errorf("%q is not a [<secret|configmap>/]<namespace>/<name> reference", raw)
	}
	return kind, ref, nil
}

const (
	// LoopCSIDriverName is the standalone scclabs/loop-csi driver name.
	LoopCSIDriverName = "loop.csi.scclabs.dev"
)

// DefaultFreezeCSIDrivers are the CSI drivers that store root disks as ext4
// images and require a filesystem freeze around online snapshots.
var DefaultFreezeCSIDrivers = []string{LoopCSIDriverName}

// DefaultFreezeCSIDriversFlag is the comma-separated CLI default for
// --freeze-csi-drivers.
const DefaultFreezeCSIDriversFlag = LoopCSIDriverName

// ParseCSIDriverList parses a comma-separated list of CSI driver names.
func ParseCSIDriverList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if name := strings.TrimSpace(p); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// RequiresFreeze reports whether online commits on a PV served by driver must
// promote Sync consistency to Freeze.
func (c Config) RequiresFreeze(driver string) bool {
	if driver == "" {
		return false
	}
	drivers := c.FreezeCSIDrivers
	if drivers == nil {
		drivers = DefaultFreezeCSIDrivers
	}
	return slices.Contains(drivers, driver)
}

// The two ways an expired root disk is reclaimed.
const (
	// ReclaimTrash hands the claim to the voltrash recycler.
	ReclaimTrash = "trash"
	// ReclaimDelete deletes the claim together with the DevBox.
	ReclaimDelete = "delete"
)

// DefaultPrewarmNamespace is the fallback namespace for ImagePrewarm pods when
// neither --prewarm-namespace nor DEVBOX_NAMESPACE is set.
const DefaultPrewarmNamespace = "devbox-system"

// DefaultPrepullThreshold is the default CLI threshold for automatic two-phase
// GPU-free pre-pulling.
const DefaultPrepullThreshold = "20Gi"

// Default settings for automatic LRU public-image ImagePrewarm management.
const (
	DefaultAutoPrewarmMinSize              = "5Gi"
	DefaultAutoPrewarmMinSizeBytes   int64 = 5 << 30
	DefaultAutoPrewarmMaxImages            = 15
	DefaultAutoPrewarmMaxConcurrency int32 = 3
	DefaultAutoPrewarmTTLHours       int32 = 168
	maxAutoPrewarmImagesCap                = 200
)

// DefaultDockerStorageLimit is the default per-DevBox Docker storage quota
// enforced by docker-nri when --docker-storage-limit is omitted.
const DefaultDockerStorageLimit = "50Gi"

// CommitPushAuthMode values selecting how DevBoxCommit authenticates pushes.
const (
	// CommitPushAuthModeNamespaceSecret mounts a static dockerconfigjson Secret
	// (--devbox-registry-secret) from the commit namespace (default).
	CommitPushAuthModeNamespaceSecret = "namespace-secret"
	// CommitPushAuthModeTokenExchange exchanges a controller-only System Robot
	// credential in devbox-system for a short-lived, single-repository OCI
	// Bearer JWT written to an ephemeral Secret that is deleted on Job finish.
	CommitPushAuthModeTokenExchange = "token-exchange"
)

// Default resource bounds for DevBoxCommit build Jobs.
const (
	DefaultCommitCPURequest               = "500m"
	DefaultCommitCPULimit                 = "2"
	DefaultCommitMemoryRequest            = "512Mi"
	DefaultCommitMemoryLimit              = "2Gi"
	DefaultCommitScratchSizeLimit         = "64Gi"
	DefaultCommitOptimizeCPURequest       = "1"
	DefaultCommitOptimizeCPULimit         = "4"
	DefaultCommitOptimizeMemoryRequest    = "1Gi"
	DefaultCommitOptimizeMemoryLimit      = "4Gi"
	DefaultCommitOptimizeScratchSizeLimit = "128Gi"
)

// PingGroupRangeSysctl is the Linux network-namespaced safe sysctl that enables
// unprivileged ICMP echo sockets (SOCK_DGRAM / IPPROTO_ICMP) for processes
// whose GID falls within the configured inclusive range.
const PingGroupRangeSysctl = "net.ipv4.ping_group_range"

// DefaultPingGroupRange enables unprivileged ICMP ping for all standard GIDs
// without granting CAP_NET_RAW.
const DefaultPingGroupRange = "0 2147483647"

// DisablePingGroupRange is the canonical Linux kernel sentinel ("1 0", see
// icmp(7)) that disables unprivileged SOCK_DGRAM ICMP echo sockets for every
// GID, even when the container runtime enables them by default.
const DisablePingGroupRange = "1 0"

// ParsePingGroupRange parses an inclusive "<min> <max>" GID range for
// net.ipv4.ping_group_range (plus the kernel's "1 0" disable sentinel). An
// empty or blank string omits injecting the sysctl and returns "", nil.
func ParsePingGroupRange(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	fields := strings.Fields(raw)
	if len(fields) != 2 {
		return "", fmt.Errorf("invalid ping group range %q: want \"<min> <max>\" or empty", raw)
	}
	minGID, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid ping group range %q: min GID %q is not an integer", raw, fields[0])
	}
	maxGID, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid ping group range %q: max GID %q is not an integer", raw, fields[1])
	}
	if minGID == 1 && maxGID == 0 {
		return DisablePingGroupRange, nil
	}
	if minGID < 0 || maxGID < 0 || maxGID > math.MaxInt32 || minGID > maxGID {
		return "", fmt.Errorf("invalid ping group range %q: require 0 <= min <= max <= %d (or %q to disable)", raw, math.MaxInt32, DisablePingGroupRange)
	}
	return fmt.Sprintf("%d %d", minGID, maxGID), nil
}

// EffectivePingGroupRange returns the canonical net.ipv4.ping_group_range value
// applied to DevBox pods, or empty when sysctl injection is disabled or invalid.
func (c Config) EffectivePingGroupRange() string {
	if c.PingGroupRange == nil {
		return DefaultPingGroupRange
	}
	parsed, err := ParsePingGroupRange(*c.PingGroupRange)
	if err != nil {
		return ""
	}
	return parsed
}

// RetentionReclaimMode returns the reclaim behaviour for expired root disks,
// defaulting to immediate deletion alongside the DevBox.
func (c Config) RetentionReclaimMode() string {
	if strings.TrimSpace(c.RetentionReclaim) == "" {
		return ReclaimDelete
	}
	return c.RetentionReclaim
}

// EffectiveRetentionTrashLabel returns the PVC label key applied when
// RetentionReclaimMode is ReclaimTrash.
func (c Config) EffectiveRetentionTrashLabel() string {
	if key := strings.TrimSpace(c.RetentionTrashLabel); key != "" {
		return key
	}
	return devpilotv1alpha1.LabelExpireAt
}

// EffectiveInstanceTypeLabel returns the label/annotation key propagated onto
// workload Pods for external flavor-injection webhooks.
func (c Config) EffectiveInstanceTypeLabel() string {
	if key := strings.TrimSpace(c.InstanceTypeLabel); key != "" {
		return key
	}
	return devpilotv1alpha1.LabelInstanceType
}

// EffectiveArch returns the default target CPU architecture for OCI image
// resolution and devbox-commit Jobs.
func (c Config) EffectiveArch() string {
	if arch := strings.ToLower(strings.TrimSpace(c.TargetArch)); arch != "" {
		return arch
	}
	return runtime.GOARCH
}

var reservedOperatorLabelPrefixes = []string{
	"devbox.scclabs.dev/",
	"overlay.nri.scclabs.dev/",
	"docker.nri.scclabs.dev/",
	"resview.nri.scclabs.dev/",
}

func isReservedOperatorLabelKey(key string) bool {
	if key == LabelManagedBy {
		return true
	}
	for _, prefix := range reservedOperatorLabelPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// AllowedPodLabelSet returns the set of DevBox label keys permitted to
// propagate onto workload Pods.
func (c Config) AllowedPodLabelSet() map[string]struct{} {
	out := make(map[string]struct{}, 1+len(c.AllowedPodLabels))
	if instKey := c.EffectiveInstanceTypeLabel(); instKey != "" && !isReservedOperatorLabelKey(instKey) {
		out[instKey] = struct{}{}
	}
	for _, raw := range c.AllowedPodLabels {
		key := strings.TrimSpace(raw)
		if key == "" || isReservedOperatorLabelKey(key) {
			continue
		}
		out[key] = struct{}{}
	}
	return out
}

// AllowedPodAnnotationSet returns the set of DevBox annotation keys permitted
// to propagate onto workload Pods.
func (c Config) AllowedPodAnnotationSet() map[string]struct{} {
	out := map[string]struct{}{
		AnnotationLastActive: {},
	}
	if instKey := c.EffectiveInstanceTypeLabel(); instKey != "" && !isReservedOperatorLabelKey(instKey) {
		out[instKey] = struct{}{}
	}
	return out
}

// EffectiveAllowedInternalRegistries returns the deduplicated list of operator-
// configured registry hosts permitted to resolve to RFC1918/ULA private IPs or
// cluster-internal DNS in RegistryResolver. Public FQDNs and wildcards from
// AllowedImageRegistries or CommitAllowedRepositories are never trusted for
// internal-IP resolution; only explicit --allowed-internal-registries entries
// (plus unambiguous cluster-local *.svc / *.cluster.local or private IP literal
// hosts from InitImage/CommitImage) are included.
func (c Config) EffectiveAllowedInternalRegistries() []string {
	var out []string
	addHost := func(raw string) {
		h := extractRegistryHostPattern(raw)
		if h == "" || strings.Contains(h, "{") || slices.Contains(out, h) {
			return
		}
		out = append(out, h)
	}
	for _, entry := range c.AllowedInternalRegistries {
		addHost(entry)
	}
	for _, img := range []string{c.InitImage, c.CommitImage} {
		trimmed := strings.TrimSpace(img)
		if trimmed == "" || !strings.Contains(trimmed, "/") {
			continue
		}
		first, _, _ := strings.Cut(trimmed, "/")
		if strings.Contains(first, ".") || strings.Contains(first, ":") {
			if h := extractRegistryHostPattern(first); isUnambiguousInternalRegistryHost(h) {
				addHost(h)
			}
		}
	}
	if len(c.RegistryMirrors) > 0 {
		keys := make([]string, 0, len(c.RegistryMirrors))
		for k := range c.RegistryMirrors {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if h := extractRegistryHostPattern(c.RegistryMirrors[k]); isUnambiguousInternalRegistryHost(h) {
				addHost(h)
			}
		}
	}
	return out
}

func isUnambiguousInternalRegistryHost(hostPattern string) bool {
	if hostPattern == "" || strings.Contains(hostPattern, "*") {
		return false
	}
	host := hostPattern
	if h, _, err := net.SplitHostPort(hostPattern); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	host = strings.ToLower(strings.TrimRight(host, "."))
	if host == "" {
		return false
	}
	if strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".cluster.local") {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return false
		}
		if ip.IsPrivate() {
			return true
		}
		cgnatPrefix := netip.MustParsePrefix("100.64.0.0/10")
		alibabaMeta := netip.MustParseAddr("100.100.100.200")
		return cgnatPrefix.Contains(ip) && ip != alibabaMeta
	}
	return false
}

func extractRegistryHostPattern(raw string) string {
	s := strings.TrimSpace(raw)
	if _, after, ok := strings.Cut(s, "://"); ok {
		s = after
	}
	if before, _, ok := strings.Cut(s, "/"); ok {
		s = before
	}
	s = strings.ToLower(strings.TrimSpace(s))
	if h, p, err := net.SplitHostPort(s); err == nil {
		return net.JoinHostPort(strings.TrimRight(h, "."), p)
	}
	return strings.TrimRight(s, ".")
}

// PrewarmNamespaceOrDefault resolves the namespace for ImagePrewarm pods.
func (c Config) PrewarmNamespaceOrDefault() string {
	if ns := strings.TrimSpace(c.PrewarmNamespace); ns != "" {
		return ns
	}
	if ns := strings.TrimSpace(os.Getenv("DEVBOX_NAMESPACE")); ns != "" {
		return ns
	}
	return DefaultPrewarmNamespace
}

// ParseSnapshotClassMapping parses "storageClass=snapshotClass,..." into a map.
// An empty input yields an empty, non-nil map so callers never have to nil-check.
func ParseSnapshotClassMapping(raw string) (map[string]string, error) {
	out := map[string]string{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out, nil
	}
	for pair := range strings.SplitSeq(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		key, value, found := strings.Cut(pair, "=")
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if !found || key == "" || value == "" {
			return nil, fmt.Errorf("invalid snapshot class mapping %q: want <storageClass>=<snapshotClass>", pair)
		}
		if existing, ok := out[key]; ok && existing != value {
			return nil, fmt.Errorf("conflicting snapshot class mappings for storage class %q: %q and %q", key, existing, value)
		}
		out[key] = value
	}
	return out, nil
}

// SnapshotClass returns the VolumeSnapshotClass configured for storageClass.
func (c Config) SnapshotClass(storageClass string) (string, error) {
	if storageClass == "" {
		return "", errors.New("storage class is empty")
	}
	class, ok := c.DefaultSnapshotClasses[storageClass]
	if !ok {
		return "", fmt.Errorf("no snapshot class configured for storage class %q", storageClass)
	}
	return class, nil
}

// SnapshotClassMapping renders the map back into the canonical flag format,
// sorted by storage class so the output is stable across restarts.
func (c Config) SnapshotClassMapping() string {
	keys := make([]string, 0, len(c.DefaultSnapshotClasses))
	for k := range c.DefaultSnapshotClasses {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, k+"="+c.DefaultSnapshotClasses[k])
	}
	return strings.Join(pairs, ",")
}

// Validate reports configuration problems the manager must not start with.
func (c Config) Validate() error {
	var errs []error
	if strings.TrimSpace(c.InitImage) == "" {
		errs = append(errs, errors.New("devbox init image must be set"))
	}
	if c.RetentionDaysAfterStop != nil && *c.RetentionDaysAfterStop < 0 {
		errs = append(errs, fmt.Errorf("retention days after stop %d must not be negative", *c.RetentionDaysAfterStop))
	}
	if mode := c.RetentionReclaimMode(); mode != ReclaimTrash && mode != ReclaimDelete {
		errs = append(errs, fmt.Errorf("retention reclaim %q must be %q or %q", c.RetentionReclaim, ReclaimTrash, ReclaimDelete))
	}
	if c.PrepullThresholdBytes < 0 {
		errs = append(errs, fmt.Errorf("prepull threshold %d must be non-negative", c.PrepullThresholdBytes))
	}
	errs = append(errs, c.validateAutoPrewarmConfig()...)
	errs = append(errs, c.validateAccessConfig()...)
	errs = append(errs, c.validateStorageAndCommitConfig()...)
	if err := c.validateV090Config(); err != nil {
		errs = append(errs, err)
	}
	if err := c.validateHardeningConfig(); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, c.validateMeteringConfig()...)
	return errors.Join(errs...)
}

func (c Config) validateMeteringConfig() []error {
	var errs []error
	sink := strings.ToLower(strings.TrimSpace(c.MeteringSink))
	switch sink {
	case "", "none", "event":
	case "webhook":
		u := strings.TrimSpace(c.MeteringWebhookURL)
		if u == "" || (!strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://")) {
			errs = append(errs, fmt.Errorf("metering webhook URL %q must be an http:// or https:// URL when metering sink is webhook", c.MeteringWebhookURL))
		}
	default:
		errs = append(errs, fmt.Errorf("metering sink %q must be none, webhook, or event", c.MeteringSink))
	}
	if c.MeteringWebhookTimeout < 0 {
		errs = append(errs, fmt.Errorf("metering webhook timeout %s must not be negative", c.MeteringWebhookTimeout))
	}
	if c.MeteringWorkers < 0 {
		errs = append(errs, fmt.Errorf("metering workers %d must not be negative", c.MeteringWorkers))
	}
	if c.MeteringPendingMax < 0 || c.MeteringPendingMax > maxPendingSegmentsCap {
		errs = append(errs, fmt.Errorf("metering pending max %d must be between 0 and %d", c.MeteringPendingMax, maxPendingSegmentsCap))
	}
	if c.MeteringLegacySegmentsMax != nil && (*c.MeteringLegacySegmentsMax < 0 || *c.MeteringLegacySegmentsMax > maxUsageSegments) {
		errs = append(errs, fmt.Errorf("metering legacy segments max %d must be between 0 and %d", *c.MeteringLegacySegmentsMax, maxUsageSegments))
	}
	return errs
}

func (c Config) validateAccessConfig() []error {
	var errs []error
	switch strings.ToLower(strings.TrimSpace(c.AccessScheme)) {
	case "", accessSchemeHTTP, DefaultAccessScheme:
	default:
		errs = append(errs, fmt.Errorf("access scheme %q must be http or https", c.AccessScheme))
	}
	if c.AccessPublicPort < 0 || c.AccessPublicPort > 65535 {
		errs = append(errs, fmt.Errorf("access public port %d must be between 0 and 65535", c.AccessPublicPort))
	}
	if c.AccessTCPPublicPort < 0 || c.AccessTCPPublicPort > 65535 {
		errs = append(errs, fmt.Errorf("access TCP public port %d must be between 0 and 65535", c.AccessTCPPublicPort))
	}
	if domain := strings.TrimSpace(c.AccessDomain); domain != "" && strings.ContainsAny(domain, "/: ") {
		errs = append(errs, fmt.Errorf("access domain %q must be a bare DNS suffix", c.AccessDomain))
	}
	if host := strings.TrimSpace(c.AccessSSHHost); host != "" && strings.Contains(host, "://") {
		errs = append(errs, fmt.Errorf("access SSH host %q must not carry a URL scheme", c.AccessSSHHost))
	}
	if section := strings.TrimSpace(c.AccessSSHSection); section != "" {
		if msgs := validation.IsDNS1123Label(section); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("access SSH section %q must be a valid DNS-1123 label: %s",
				c.AccessSSHSection, strings.Join(msgs, "; ")))
		}
	}
	switch c.SSHGatewayTrustedKeysKind {
	case "", TrustedKeysKindConfigMap, TrustedKeysKindSecret:
	default:
		errs = append(errs, fmt.Errorf("SSH gateway trusted keys kind %q must be %q, %q, or empty",
			c.SSHGatewayTrustedKeysKind, TrustedKeysKindConfigMap, TrustedKeysKindSecret))
	}
	if host := strings.TrimSpace(c.AccessTCPHost); host != "" && (strings.Contains(host, "://") || policy.HasWhitespaceOrControl(host)) {
		errs = append(errs, fmt.Errorf("access TCP host %q must not carry a URL scheme or whitespace", c.AccessTCPHost))
	}
	if c.AccessHTTPGateway.Name != "" && strings.Trim(strings.TrimSpace(c.AccessDomain), ".") == "" {
		// Route hostnames are <port>-<devbox>-<namespace>.<domain>; without a
		// domain every route would claim the bare label and collide.
		errs = append(errs, errors.New("an access HTTP gateway requires an access domain for route hostnames"))
	}
	return errs
}

func (c Config) validateStorageAndCommitConfig() []error {
	var errs []error
	if c.PingGroupRange != nil {
		if _, err := ParsePingGroupRange(*c.PingGroupRange); err != nil {
			errs = append(errs, err)
		}
	}
	if raw := strings.TrimSpace(c.DockerStorageLimit); raw != "" {
		if err := validatePositiveQuantity("docker storage limit", raw); err != nil {
			errs = append(errs, err)
		}
	}
	switch mode := c.RootDiskAccessMode; mode {
	case "", corev1.ReadWriteOnce, corev1.ReadWriteOncePod:
	default:
		errs = append(errs, fmt.Errorf("root disk access mode %q must be %q or %q",
			mode, corev1.ReadWriteOnce, corev1.ReadWriteOncePod))
	}
	for _, field := range []struct{ name, value string }{
		{"commit CPU request", c.CommitCPURequest},
		{"commit CPU limit", c.CommitCPULimit},
		{"commit memory request", c.CommitMemoryRequest},
		{"commit memory limit", c.CommitMemoryLimit},
		{"commit scratch size limit", c.CommitScratchSizeLimit},
		{"commit optimize CPU request", c.CommitOptimizeCPURequest},
		{"commit optimize CPU limit", c.CommitOptimizeCPULimit},
		{"commit optimize memory request", c.CommitOptimizeMemoryRequest},
		{"commit optimize memory limit", c.CommitOptimizeMemoryLimit},
		{"commit optimize scratch size limit", c.CommitOptimizeScratchSizeLimit},
	} {
		if raw := strings.TrimSpace(field.value); raw != "" {
			if err := validatePositiveQuantity(field.name, raw); err != nil {
				errs = append(errs, err)
			}
		}
	}
	errs = append(errs, c.validateCommitAuthConfig()...)
	return errs
}

func (c Config) validateCommitAuthConfig() []error {
	var errs []error
	mode := c.EffectiveCommitPushAuthMode()
	switch mode {
	case CommitPushAuthModeNamespaceSecret, CommitPushAuthModeTokenExchange:
	default:
		errs = append(errs, fmt.Errorf("commit push auth mode %q must be %q or %q",
			c.CommitPushAuthMode, CommitPushAuthModeNamespaceSecret, CommitPushAuthModeTokenExchange))
	}
	if caFile := strings.TrimSpace(c.CommitRegistryCAFile); caFile != "" && policy.HasControlChar(caFile) {
		errs = append(errs, fmt.Errorf("commit registry CA file %q contains control characters", c.CommitRegistryCAFile))
	}
	if pullSec := strings.TrimSpace(c.CommitPullSecret); pullSec != "" {
		if msgs := validation.IsDNS1123Subdomain(pullSec); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("invalid commit pull secret %q: %s", c.CommitPullSecret, strings.Join(msgs, "; ")))
		} else if policy.IsManagedSecretName(pullSec) {
			errs = append(errs, fmt.Errorf("commit pull secret %q must not reference a managed DevBox secret name", c.CommitPullSecret))
		}
	}
	for _, raw := range c.CommitTokenExchangePublicPrefixes {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "://") || strings.Contains(entry, "..") ||
			strings.Contains(entry, "*") || strings.Contains(entry, "{") ||
			policy.HasWhitespaceOrControl(entry) {
			errs = append(errs, fmt.Errorf("invalid commit token-exchange public prefix %q", raw))
		}
	}
	if mode == CommitPushAuthModeTokenExchange {
		credsFile := strings.TrimSpace(c.CommitSystemCredentialsFile)
		if credsFile == "" {
			errs = append(errs, errors.New("--commit-system-credentials-file is required when --commit-push-auth-mode=token-exchange"))
		} else if policy.HasControlChar(credsFile) {
			errs = append(errs, fmt.Errorf("commit system credentials file %q contains control characters", c.CommitSystemCredentialsFile))
		}
		if err := c.ValidateTokenExchangePolicy(); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// EffectiveCommitPushAuthMode returns the canonical commit push auth mode,
// defaulting to CommitPushAuthModeNamespaceSecret when unset.
func (c Config) EffectiveCommitPushAuthMode() string {
	mode := strings.ToLower(strings.TrimSpace(c.CommitPushAuthMode))
	if mode == "" {
		return CommitPushAuthModeNamespaceSecret
	}
	return mode
}

// ValidateTokenExchangePolicy enforces the fail-closed repository allowlist
// invariant required by token-exchange mode: --commit-allowed-repositories must
// be non-empty and every rule must include "{namespace}" in its repository path
// so a tenant can never mint a push token for another tenant's Harbor project.
func (c Config) ValidateTokenExchangePolicy() error {
	if len(c.CommitAllowedRepositories) == 0 {
		return errors.New("--commit-allowed-repositories must be non-empty and include {namespace} in every entry when --commit-push-auth-mode=token-exchange")
	}
	validCount := 0
	for _, raw := range c.CommitAllowedRepositories {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		validCount++
		if strings.Contains(entry, "://") || strings.Contains(entry, "..") ||
			strings.Contains(entry, "*") || policy.HasWhitespaceOrControl(entry) {
			return fmt.Errorf("invalid --commit-allowed-repositories entry %q for token-exchange mode", raw)
		}
		host, repoPath, hasSlash := strings.Cut(entry, "/")
		if !hasSlash || host == "" || !strings.Contains(repoPath, "{namespace}") {
			return fmt.Errorf("--commit-allowed-repositories entry %q must include a registry host and {namespace} in the repository path when --commit-push-auth-mode=token-exchange", raw)
		}
	}
	if validCount == 0 {
		return errors.New("--commit-allowed-repositories must be non-empty and include {namespace} in every entry when --commit-push-auth-mode=token-exchange")
	}
	return nil
}

func validatePositiveQuantity(label, raw string) error {
	q, err := apiresource.ParseQuantity(raw)
	if err != nil {
		return fmt.Errorf("invalid %s %q: %w", label, raw, err)
	}
	if q.Sign() <= 0 {
		return fmt.Errorf("%s %q must be greater than zero", label, raw)
	}
	return nil
}

func (c Config) validateHardeningConfig() error {
	var errs []error
	if arch := strings.TrimSpace(c.TargetArch); arch != "" {
		if len(arch) > 32 || policy.HasWhitespaceOrControl(arch) || strings.Contains(arch, "/") {
			errs = append(errs, fmt.Errorf("invalid target arch %q", c.TargetArch))
		}
	}
	if key := strings.TrimSpace(c.RetentionTrashLabel); key != "" {
		if msgs := validation.IsQualifiedName(key); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("invalid retention trash label %q: %s", c.RetentionTrashLabel, strings.Join(msgs, "; ")))
		}
	}
	if key := strings.TrimSpace(c.InstanceTypeLabel); key != "" {
		if msgs := validation.IsQualifiedName(key); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("invalid instance type label %q: %s", c.InstanceTypeLabel, strings.Join(msgs, "; ")))
		} else if isReservedOperatorLabelKey(key) {
			errs = append(errs, fmt.Errorf("instance type label %q uses a reserved operator or NRI prefix", c.InstanceTypeLabel))
		}
	}
	for _, raw := range c.AllowedPodLabels {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		if msgs := validation.IsQualifiedName(key); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("invalid allowed pod label %q: %s", raw, strings.Join(msgs, "; ")))
		} else if isReservedOperatorLabelKey(key) {
			errs = append(errs, fmt.Errorf("allowed pod label %q uses a reserved operator or NRI prefix", raw))
		}
	}
	for _, raw := range c.RDMAAllowedNetworks {
		if err := validateAllowedRDMANetworkEntry(raw); err != nil {
			errs = append(errs, err)
		}
	}
	if err := c.validateRegistryMirrors(); err != nil {
		errs = append(errs, err)
	}
	if err := c.validateNetworkPolicyConfig(); err != nil {
		errs = append(errs, err)
	}
	if err := c.validateKubernetesAccessConfig(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// ParseLabelRequirement parses a single "key=value" label requirement string.
// Empty input returns ("", "", false, nil).
func ParseLabelRequirement(raw string) (key, val string, ok bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", false, nil
	}
	k, v, found := strings.Cut(trimmed, "=")
	k = strings.TrimSpace(k)
	v = strings.TrimSpace(v)
	if !found || k == "" || v == "" {
		return "", "", false, fmt.Errorf("invalid label requirement %q: want <key>=<value>", raw)
	}
	if msgs := validation.IsQualifiedName(k); len(msgs) > 0 {
		return "", "", false, fmt.Errorf("invalid label requirement key %q: %s", k, strings.Join(msgs, "; "))
	}
	if msgs := validation.IsValidLabelValue(v); len(msgs) > 0 {
		return "", "", false, fmt.Errorf("invalid label requirement value %q for key %q: %s", v, k, strings.Join(msgs, "; "))
	}
	return k, v, true, nil
}

// KubernetesSARequiredLabelPair returns the parsed required label key/value
// configured via KubernetesSARequiredLabel.
func (c Config) KubernetesSARequiredLabelPair() (key, val string, ok bool) {
	k, v, has, err := ParseLabelRequirement(c.KubernetesSARequiredLabel)
	if err != nil || !has {
		return "", "", false
	}
	return k, v, true
}

func (c Config) validateKubernetesAccessConfig() error {
	var errs []error
	for _, raw := range c.AllowedKubernetesServiceAccounts {
		sa := strings.TrimSpace(raw)
		if sa == "" {
			continue
		}
		if sa == "default" {
			errs = append(errs, errors.New("allowed kubernetes service account list must not contain 'default'"))
			continue
		}
		if msgs := validation.IsDNS1123Subdomain(sa); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("invalid allowed kubernetes service account %q: %s", raw, strings.Join(msgs, "; ")))
		}
	}
	if _, _, _, err := ParseLabelRequirement(c.KubernetesSARequiredLabel); err != nil {
		errs = append(errs, fmt.Errorf("invalid kubernetes SA required label: %w", err))
	}
	for _, raw := range c.KubernetesAccessAPIServerCIDRs {
		if _, err := netip.ParsePrefix(strings.TrimSpace(raw)); err != nil {
			errs = append(errs, fmt.Errorf("invalid kubernetes access API server CIDR %q: %w", raw, err))
		}
	}
	return errors.Join(errs...)
}

func (c Config) validateNetworkPolicyConfig() error {
	var errs []error
	for _, raw := range c.TenantNetPolGatewayNamespaces {
		ns := strings.TrimSpace(raw)
		if ns == "" {
			continue
		}
		if msgs := validation.IsDNS1123Label(ns); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("invalid tenant network policy gateway namespace %q: %s", raw, strings.Join(msgs, "; ")))
		}
	}
	for k, v := range c.TenantNetPolGatewayPodSelector {
		if msgs := validation.IsQualifiedName(k); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("invalid tenant network policy gateway pod selector key %q: %s", k, strings.Join(msgs, "; ")))
		}
		if msgs := validation.IsValidLabelValue(v); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("invalid tenant network policy gateway pod selector value %q for key %q: %s", v, k, strings.Join(msgs, "; ")))
		}
	}
	for _, raw := range c.TenantNetPolBlockedCIDRs {
		if _, err := netip.ParsePrefix(strings.TrimSpace(raw)); err != nil {
			errs = append(errs, fmt.Errorf("invalid tenant network policy blocked CIDR %q: %w", raw, err))
		}
	}
	for _, raw := range c.TenantNetPolAllowedInternalCIDRs {
		if _, err := netip.ParsePrefix(strings.TrimSpace(raw)); err != nil {
			errs = append(errs, fmt.Errorf("invalid tenant network policy allowed internal CIDR %q: %w", raw, err))
		}
	}
	for _, raw := range c.TenantNetPolSkipNamespaceLabelKeys {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		if msgs := validation.IsQualifiedName(key); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("invalid tenant network policy skip namespace label key %q: %s", raw, strings.Join(msgs, "; ")))
		}
	}
	return errors.Join(errs...)
}

func validateAllowedRDMANetworkEntry(raw string) error {
	entry := strings.TrimSpace(raw)
	if entry == "" {
		return errors.New("RDMA allowed network entry must not be empty")
	}
	if strings.ContainsAny(entry, "[]{}\"'@") || policy.HasWhitespaceOrControl(entry) {
		return fmt.Errorf("invalid RDMA allowed network %q: must be [<namespace>/]<name>", raw)
	}
	ns, name, hasSlash := strings.Cut(entry, "/")
	if hasSlash {
		if strings.Contains(name, "/") {
			return fmt.Errorf("invalid RDMA allowed network %q: must be [<namespace>/]<name>", raw)
		}
		if len(validation.IsDNS1123Label(ns)) > 0 {
			return fmt.Errorf("invalid RDMA allowed network %q: namespace %q is not a DNS-1123 label", raw, ns)
		}
		if len(validation.IsDNS1123Label(name)) > 0 {
			return fmt.Errorf("invalid RDMA allowed network %q: name %q is not a DNS-1123 label", raw, name)
		}
		return nil
	}
	if len(validation.IsDNS1123Label(entry)) > 0 {
		return fmt.Errorf("invalid RDMA allowed network %q: name %q is not a DNS-1123 label", raw, entry)
	}
	return nil
}

func (c Config) validateV090Config() error {
	var errs []error
	if c.DefaultIdleShutdownMinutes < 0 {
		errs = append(errs, fmt.Errorf("default idle shutdown minutes %d must not be negative", c.DefaultIdleShutdownMinutes))
	}
	if c.MaxIdleShutdownMinutes < 0 {
		errs = append(errs, fmt.Errorf("max idle shutdown minutes %d must not be negative", c.MaxIdleShutdownMinutes))
	}
	if c.MaxIdleShutdownMinutes > 0 && c.DefaultIdleShutdownMinutes > c.MaxIdleShutdownMinutes {
		errs = append(errs, fmt.Errorf("default idle shutdown minutes %d exceeds max idle shutdown minutes %d",
			c.DefaultIdleShutdownMinutes, c.MaxIdleShutdownMinutes))
	}
	if c.DiagnosticsInterval < 0 {
		errs = append(errs, fmt.Errorf("diagnostics interval %s must not be negative", c.DiagnosticsInterval))
	}
	if addr := strings.TrimSpace(c.WakeBindAddress); addr != "" && addr != "0" {
		_, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			errs = append(errs, fmt.Errorf("invalid wake bind address %q: %w", c.WakeBindAddress, err))
		} else if port, pErr := strconv.Atoi(portStr); pErr != nil || port < 1 || port > 65535 {
			errs = append(errs, fmt.Errorf("invalid wake bind address %q: port must be between 1 and 65535", c.WakeBindAddress))
		}
	}
	if strings.TrimSpace(c.WakeServiceName) != "" && (c.WakeServicePort < 1 || c.WakeServicePort > 65535) {
		errs = append(errs, fmt.Errorf("invalid wake service port %d: must be between 1 and 65535", c.WakeServicePort))
	}
	for i, raw := range c.WakeAuthTokenNamespaces {
		entry := strings.TrimSpace(raw)
		if entry == "*" {
			continue
		}
		if entry == "" {
			errs = append(errs, fmt.Errorf("invalid wake auth token namespace at index %d: entry must not be empty", i))
			continue
		}
		if len(validation.IsDNS1123Label(entry)) > 0 {
			errs = append(errs, fmt.Errorf("invalid wake auth token namespace %q: must be \"*\" or a DNS1123 label", entry))
		}
	}
	if name := strings.TrimSpace(c.WakeScopedTokensSecretName); name != "" {
		if nsErrs := validation.IsDNS1123Subdomain(name); len(nsErrs) > 0 {
			errs = append(errs, fmt.Errorf("invalid wake scoped tokens secret name %q: must be a DNS1123 subdomain", name))
		}
	}
	if ns := strings.TrimSpace(c.WakeScopedTokensSecretNamespace); ns != "" {
		if nsErrs := validation.IsDNS1123Label(ns); len(nsErrs) > 0 {
			errs = append(errs, fmt.Errorf("invalid wake scoped tokens secret namespace %q: must be a DNS1123 label", ns))
		}
	}
	for resName, runtimeClass := range c.GPUResources {
		rName := string(resName)
		if strings.TrimSpace(rName) == "" || strings.ContainsAny(rName, whitespaceChars) {
			errs = append(errs, fmt.Errorf("invalid GPU resource name %q", rName))
		}
		if strings.ContainsAny(runtimeClass, whitespaceChars) {
			errs = append(errs, fmt.Errorf("invalid GPU runtimeClass %q for resource %q", runtimeClass, rName))
		}
	}
	return errors.Join(errs...)
}

// EffectiveRootDiskAccessMode returns the access mode for newly provisioned
// root disk and persistent Docker disk PVCs.
func (c Config) EffectiveRootDiskAccessMode() corev1.PersistentVolumeAccessMode {
	if c.RootDiskAccessMode == corev1.ReadWriteOncePod {
		return corev1.ReadWriteOncePod
	}
	return corev1.ReadWriteOnce
}

// EffectiveCommitScratchSizeLimit returns the sizeLimit applied to a commit
// build Job's /scratch emptyDir and container ephemeral-storage limit.
func (c Config) EffectiveCommitScratchSizeLimit() apiresource.Quantity {
	return c.EffectiveCommitScratchSizeLimitForCommit(false)
}

// EffectiveCommitScratchSizeLimitForCommit returns the /scratch sizeLimit for
// a commit build Job, using the higher optimize-base budget when optimizeBase
// is true.
func (c Config) EffectiveCommitScratchSizeLimitForCommit(optimizeBase bool) apiresource.Quantity {
	if optimizeBase {
		if raw := strings.TrimSpace(c.CommitOptimizeScratchSizeLimit); raw != "" {
			return parseQuantityOrDefault(raw, DefaultCommitOptimizeScratchSizeLimit)
		}
		base := parseQuantityOrDefault(c.CommitScratchSizeLimit, DefaultCommitScratchSizeLimit)
		optDefault := parseQuantityOrDefault("", DefaultCommitOptimizeScratchSizeLimit)
		if base.Cmp(optDefault) > 0 {
			return base
		}
		return optDefault
	}
	return parseQuantityOrDefault(c.CommitScratchSizeLimit, DefaultCommitScratchSizeLimit)
}

// EffectiveCommitResources returns bounded CPU, memory and ephemeral-storage
// requirements for DevBoxCommit build Job containers.
func (c Config) EffectiveCommitResources() corev1.ResourceRequirements {
	return c.EffectiveCommitResourcesForCommit(false)
}

// EffectiveCommitResourcesForCommit returns bounded CPU, memory and
// ephemeral-storage requirements for DevBoxCommit build Job containers, using
// the optimize-base budget when optimizeBase is true.
func (c Config) EffectiveCommitResourcesForCommit(optimizeBase bool) corev1.ResourceRequirements {
	var cpuReq, cpuLim, memReq, memLim apiresource.Quantity
	if optimizeBase {
		cpuReq = maxQuantity(
			parseQuantityOrDefault(c.CommitOptimizeCPURequest, DefaultCommitOptimizeCPURequest),
			parseQuantityOrDefault(c.CommitCPURequest, DefaultCommitCPURequest),
			c.CommitOptimizeCPURequest != "",
		)
		cpuLim = maxQuantity(
			parseQuantityOrDefault(c.CommitOptimizeCPULimit, DefaultCommitOptimizeCPULimit),
			parseQuantityOrDefault(c.CommitCPULimit, DefaultCommitCPULimit),
			c.CommitOptimizeCPULimit != "",
		)
		memReq = maxQuantity(
			parseQuantityOrDefault(c.CommitOptimizeMemoryRequest, DefaultCommitOptimizeMemoryRequest),
			parseQuantityOrDefault(c.CommitMemoryRequest, DefaultCommitMemoryRequest),
			c.CommitOptimizeMemoryRequest != "",
		)
		memLim = maxQuantity(
			parseQuantityOrDefault(c.CommitOptimizeMemoryLimit, DefaultCommitOptimizeMemoryLimit),
			parseQuantityOrDefault(c.CommitMemoryLimit, DefaultCommitMemoryLimit),
			c.CommitOptimizeMemoryLimit != "",
		)
	} else {
		cpuReq = parseQuantityOrDefault(c.CommitCPURequest, DefaultCommitCPURequest)
		cpuLim = parseQuantityOrDefault(c.CommitCPULimit, DefaultCommitCPULimit)
		memReq = parseQuantityOrDefault(c.CommitMemoryRequest, DefaultCommitMemoryRequest)
		memLim = parseQuantityOrDefault(c.CommitMemoryLimit, DefaultCommitMemoryLimit)
	}
	if cpuReq.Cmp(cpuLim) > 0 {
		cpuReq = cpuLim.DeepCopy()
	}
	if memReq.Cmp(memLim) > 0 {
		memReq = memLim.DeepCopy()
	}
	scratchLim := c.EffectiveCommitScratchSizeLimitForCommit(optimizeBase)
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    cpuReq,
			corev1.ResourceMemory: memReq,
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:              cpuLim,
			corev1.ResourceMemory:           memLim,
			corev1.ResourceEphemeralStorage: scratchLim,
		},
	}
}

func maxQuantity(opt, base apiresource.Quantity, explicit bool) apiresource.Quantity {
	if explicit || opt.Cmp(base) >= 0 {
		return opt
	}
	return base
}

func (c Config) validateAutoPrewarmConfig() []error {
	var errs []error
	if c.AutoPrewarmMinSizeBytes < 0 {
		errs = append(errs, fmt.Errorf("auto prewarm min size %d must be non-negative", c.AutoPrewarmMinSizeBytes))
	}
	if c.AutoPrewarmMaxImages < 0 || c.AutoPrewarmMaxImages > maxAutoPrewarmImagesCap {
		errs = append(errs, fmt.Errorf("auto prewarm max images %d must be between 0 and %d", c.AutoPrewarmMaxImages, maxAutoPrewarmImagesCap))
	}
	if c.AutoPrewarmMaxConcurrency < 0 || c.AutoPrewarmMaxConcurrency > 200 {
		errs = append(errs, fmt.Errorf("auto prewarm max concurrency %d must be between 0 and 200", c.AutoPrewarmMaxConcurrency))
	}
	if c.AutoPrewarmTTLHours < 0 {
		errs = append(errs, fmt.Errorf("auto prewarm TTL hours %d must be non-negative", c.AutoPrewarmTTLHours))
	}
	if len(c.AutoPrewarmTolerations) > 0 {
		if err := validatePrewarmTolerations(c.AutoPrewarmTolerations); err != nil {
			errs = append(errs, fmt.Errorf("auto prewarm tolerations: %w", err))
		}
	}
	return errs
}

// EffectiveAutoPrewarmMirrorOnly reports whether automatic ImagePrewarm creation
// is restricted to mirror-rewritten public images (default true).
func (c Config) EffectiveAutoPrewarmMirrorOnly() bool {
	if c.AutoPrewarmMirrorOnly == nil {
		return true
	}
	return *c.AutoPrewarmMirrorOnly
}

// EffectiveAutoPrewarmMinSizeBytes returns the minimum base image size eligible
// for automatic ImagePrewarm creation.
func (c Config) EffectiveAutoPrewarmMinSizeBytes() int64 {
	if c.AutoPrewarmMinSizeBytes > 0 {
		return c.AutoPrewarmMinSizeBytes
	}
	return DefaultAutoPrewarmMinSizeBytes
}

// EffectiveAutoPrewarmMaxImages returns the LRU cap for auto-managed ImagePrewarms.
func (c Config) EffectiveAutoPrewarmMaxImages() int {
	if c.AutoPrewarmMaxImages > 0 {
		return c.AutoPrewarmMaxImages
	}
	return DefaultAutoPrewarmMaxImages
}

// EffectiveAutoPrewarmMaxConcurrency returns per-object prewarm Pod concurrency.
func (c Config) EffectiveAutoPrewarmMaxConcurrency() int32 {
	if c.AutoPrewarmMaxConcurrency > 0 {
		return c.AutoPrewarmMaxConcurrency
	}
	return DefaultAutoPrewarmMaxConcurrency
}

// EffectiveAutoPrewarmTTLHours returns the post-completion TTL for auto-managed
// ImagePrewarm objects.
func (c Config) EffectiveAutoPrewarmTTLHours() int32 {
	if c.AutoPrewarmTTLHours > 0 {
		return c.AutoPrewarmTTLHours
	}
	return DefaultAutoPrewarmTTLHours
}

// ParseTolerations parses either a JSON array of Kubernetes Toleration objects
// or a compact comma-separated list of "key[=value][:effect]" entries (where an
// omitted value uses operator Exists and an explicit "=value" uses Equal).
func ParseTolerations(raw string) ([]corev1.Toleration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var out []corev1.Toleration
		if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
			return nil, fmt.Errorf("parse JSON tolerations: %w", err)
		}
		if len(out) == 0 {
			return nil, nil
		}
		return out, nil
	}
	var out []corev1.Toleration
	for entry := range strings.SplitSeq(trimmed, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		keyVal, effectRaw, hasEffect := strings.Cut(entry, ":")
		keyVal = strings.TrimSpace(keyVal)
		effectRaw = strings.TrimSpace(effectRaw)
		var effect corev1.TaintEffect
		if hasEffect {
			switch corev1.TaintEffect(effectRaw) {
			case corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute:
				effect = corev1.TaintEffect(effectRaw)
			default:
				return nil, fmt.Errorf("invalid toleration %q: unsupported effect %q", entry, effectRaw)
			}
		}
		key, val, hasEq := strings.Cut(keyVal, "=")
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if key == "" {
			return nil, fmt.Errorf("invalid toleration %q: key is required", entry)
		}
		tol := corev1.Toleration{
			Key:    key,
			Effect: effect,
		}
		if hasEq {
			tol.Operator = corev1.TolerationOpEqual
			tol.Value = val
		} else {
			tol.Operator = corev1.TolerationOpExists
		}
		out = append(out, tol)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func parseQuantityOrDefault(raw, fallback string) apiresource.Quantity {
	if s := strings.TrimSpace(raw); s != "" {
		if q, err := apiresource.ParseQuantity(s); err == nil && q.Sign() > 0 {
			return q
		}
	}
	return apiresource.MustParse(fallback)
}

// ParseStringList parses a comma-separated list into trimmed unique entries.
func ParseStringList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if v := strings.TrimSpace(part); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// RepositoryAllowed reports whether repository is permitted for a commit in
// namespace under CommitAllowedRepositories. Each entry may contain
// "{namespace}" and matches either an exact repository or a "/"-delimited
// prefix (so "cr.local/team-a/" never matches "cr.local/team-a-evil/img").
// In token-exchange mode, an empty allowlist fails closed.
func (c Config) RepositoryAllowed(namespace, repository string) bool {
	if len(c.CommitAllowedRepositories) == 0 {
		return c.EffectiveCommitPushAuthMode() != CommitPushAuthModeTokenExchange
	}
	repo := strings.TrimSpace(repository)
	for _, rawPattern := range c.CommitAllowedRepositories {
		pattern := strings.TrimSpace(strings.ReplaceAll(rawPattern, "{namespace}", namespace))
		if pattern == "" {
			continue
		}
		if strings.HasSuffix(pattern, "/") {
			if strings.HasPrefix(repo, pattern) && len(repo) > len(pattern) {
				return true
			}
			continue
		}
		if repo == pattern || strings.HasPrefix(repo, pattern+"/") {
			return true
		}
	}
	return false
}

// TokenExchangePublicPrefixAllowed reports whether a same-registry base image
// repository (registryHost + repoPath) matches an operator-configured entry in
// CommitTokenExchangePublicPrefixes. An empty allowlist fails closed.
func (c Config) TokenExchangePublicPrefixAllowed(registryHost, repoPath string) bool {
	if len(c.CommitTokenExchangePublicPrefixes) == 0 {
		return false
	}
	normHost := policy.NormalizeRegistry(registryHost)
	normPath := strings.ToLower(strings.Trim(strings.TrimSpace(repoPath), "/"))
	if normHost == "" || normPath == "" {
		return false
	}
	for _, raw := range c.CommitTokenExchangePublicPrefixes {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		first, rest, hasSlash := strings.Cut(pat, "/")
		targetPath := pat
		if hasSlash && (strings.ContainsAny(first, ".:") || first == "localhost") {
			if policy.NormalizeRegistry(first) != normHost {
				continue
			}
			targetPath = rest
		}
		if targetPath == "" {
			continue
		}
		if strings.HasSuffix(targetPath, "/") {
			if strings.HasPrefix(normPath, targetPath) && len(normPath) > len(targetPath) {
				return true
			}
			continue
		}
		if normPath == targetPath || strings.HasPrefix(normPath, targetPath+"/") {
			return true
		}
	}
	return false
}

// EffectiveDockerStorageLimit returns the canonical quantity string advertised
// on docker.nri.scclabs.dev/storage-limit.devbox.
func (c Config) EffectiveDockerStorageLimit() string {
	raw := strings.TrimSpace(c.DockerStorageLimit)
	if raw == "" {
		return DefaultDockerStorageLimit
	}
	q, err := apiresource.ParseQuantity(raw)
	if err != nil || q.Sign() <= 0 {
		return DefaultDockerStorageLimit
	}
	return q.String()
}

// ParseNodeSelector parses "k=v[,k=v...]" into a label map. Empty returns nil.
func ParseNodeSelector(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	out := map[string]string{}
	for pair := range strings.SplitSeq(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("invalid node selector %q: want <key>=<value>", pair)
		}
		if prev, dup := out[k]; dup && prev != v {
			return nil, fmt.Errorf("conflicting values for node selector key %q: %q and %q", k, prev, v)
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ParsePrepullThreshold parses a Kubernetes byte quantity string (e.g. "20Gi"
// or "0") into bytes.
func ParsePrepullThreshold(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "0" {
		return 0, nil
	}
	q, err := apiresource.ParseQuantity(raw)
	if err != nil {
		return 0, fmt.Errorf("parse prepull threshold %q: %w", raw, err)
	}
	if q.Sign() < 0 {
		return 0, fmt.Errorf("prepull threshold %q must be non-negative", raw)
	}
	return q.Value(), nil
}

const defaultGPUResourceName corev1.ResourceName = "nvidia.com/gpu"

// Default GPU and RDMA flag values.
const (
	// DefaultGPUResourcesFlag is the CLI default for --gpu-resources.
	DefaultGPUResourcesFlag = "nvidia.com/gpu=nvidia"
	// DefaultRDMAResourcesFlag is the CLI default for --rdma-resources.
	DefaultRDMAResourcesFlag = "rdma/hca"

	defaultGPURuntimeClass = "nvidia"
	whitespaceChars        = " \t\r\n"
)

// DefaultRDMAResources is the default set of extended resource names treated as
// RDMA devices when --rdma-resources is not explicitly overridden.
var DefaultRDMAResources = []corev1.ResourceName{corev1.ResourceName(DefaultRDMAResourcesFlag)}

// ParseGPUResources parses "resourceName[=runtimeClass][,...]" into a map.
// Entries without "=" or with an empty value map the resource to an empty
// RuntimeClassName. An empty input yields an empty, non-nil map.
func ParseGPUResources(raw string) (map[corev1.ResourceName]string, error) {
	out := map[corev1.ResourceName]string{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out, nil
	}
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		resRaw, rcRaw, _ := strings.Cut(entry, "=")
		resRaw = strings.TrimSpace(resRaw)
		rcRaw = strings.TrimSpace(rcRaw)
		if resRaw == "" {
			return nil, fmt.Errorf("invalid GPU resource mapping %q: resource name is empty", entry)
		}
		if strings.ContainsAny(resRaw, whitespaceChars) || strings.ContainsAny(rcRaw, whitespaceChars) {
			return nil, fmt.Errorf("invalid GPU resource mapping %q: whitespace is not allowed", entry)
		}
		key := corev1.ResourceName(resRaw)
		if existing, dup := out[key]; dup && existing != rcRaw {
			return nil, fmt.Errorf("conflicting runtimeClass for GPU resource %q: %q and %q", resRaw, existing, rcRaw)
		}
		out[key] = rcRaw
	}
	return out, nil
}

// ParseResourceNameList parses a comma-separated list of Kubernetes resource
// names into trimmed unique entries. An empty input yields a non-nil empty slice.
func ParseResourceNameList(raw string) []corev1.ResourceName {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []corev1.ResourceName{}
	}
	parts := strings.Split(raw, ",")
	out := make([]corev1.ResourceName, 0, len(parts))
	for _, p := range parts {
		if v := corev1.ResourceName(strings.TrimSpace(p)); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// EffectiveGPUResources returns the configured GPU/accelerator resource map,
// defaulting to {"nvidia.com/gpu": "nvidia"} when GPUResources is nil.
func (c Config) EffectiveGPUResources() map[corev1.ResourceName]string {
	if c.GPUResources == nil {
		return map[corev1.ResourceName]string{defaultGPUResourceName: defaultGPURuntimeClass}
	}
	return c.GPUResources
}

// GPUResourcesMapping renders EffectiveGPUResources into a stable, sorted flag
// string suitable for startup logs.
func (c Config) GPUResourcesMapping() string {
	eff := c.EffectiveGPUResources()
	keys := make([]string, 0, len(eff))
	for k := range eff {
		keys = append(keys, string(k))
	}
	slices.Sort(keys)
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		rc := eff[corev1.ResourceName(k)]
		if rc == "" {
			pairs = append(pairs, k)
		} else {
			pairs = append(pairs, k+"="+rc)
		}
	}
	return strings.Join(pairs, ",")
}

// GPURuntimeClass inspects res against EffectiveGPUResources and reports whether
// any GPU/accelerator resource is requested along with its configured RuntimeClass.
func (c Config) GPURuntimeClass(res corev1.ResourceRequirements) (runtimeClass string, hasGPU bool) {
	eff := c.EffectiveGPUResources()
	if len(eff) == 0 {
		return "", false
	}
	keys := make([]string, 0, len(eff))
	for k := range eff {
		keys = append(keys, string(k))
	}
	slices.Sort(keys)
	for _, k := range keys {
		rn := corev1.ResourceName(k)
		if hasPositiveResource(res, rn) {
			if !hasGPU {
				hasGPU = true
				runtimeClass = eff[rn]
			} else if runtimeClass == "" && eff[rn] != "" {
				runtimeClass = eff[rn]
			}
		}
	}
	return runtimeClass, hasGPU
}

// EffectiveRDMAResources returns the configured RDMA resource names, defaulting
// to DefaultRDMAResources when RDMAResources is nil.
func (c Config) EffectiveRDMAResources() []corev1.ResourceName {
	if c.RDMAResources == nil {
		return DefaultRDMAResources
	}
	return c.RDMAResources
}

// HasRDMARequest reports whether res requests any configured RDMA device resource.
func (c Config) HasRDMARequest(res corev1.ResourceRequirements) bool {
	for _, rn := range c.EffectiveRDMAResources() {
		if hasPositiveResource(res, rn) {
			return true
		}
	}
	return false
}

func hasPositiveResource(res corev1.ResourceRequirements, rn corev1.ResourceName) bool {
	if q, ok := res.Limits[rn]; ok && q.Sign() > 0 {
		return true
	}
	if q, ok := res.Requests[rn]; ok && q.Sign() > 0 {
		return true
	}
	return false
}

// EffectiveIdleShutdownMinutes returns the effective idle shutdown threshold in
// minutes after applying DefaultIdleShutdownMinutes and MaxIdleShutdownMinutes.
func (c Config) EffectiveIdleShutdownMinutes(specMinutes int32) int32 {
	eff := specMinutes
	if eff <= 0 {
		eff = c.DefaultIdleShutdownMinutes
	}
	if c.MaxIdleShutdownMinutes > 0 && eff > c.MaxIdleShutdownMinutes {
		eff = c.MaxIdleShutdownMinutes
	}
	if eff < 0 {
		return 0
	}
	return eff
}

// WakeProxyEnabled reports whether the auto-wake proxy listener is enabled.
func (c Config) WakeProxyEnabled() bool {
	addr := strings.TrimSpace(c.WakeBindAddress)
	return addr != "" && addr != "0"
}

// WakeRouteBackendEnabled reports whether HTTPRoutes of non-ready autoWake
// DevBoxes should be temporarily routed to the WakeServer Service.
func (c Config) WakeRouteBackendEnabled() bool {
	return c.WakeProxyEnabled() &&
		strings.TrimSpace(c.WakeServiceName) != "" &&
		strings.TrimSpace(c.WakeServiceNamespace) != "" &&
		c.WakeServicePort > 0
}

// ImageRegistryAllowed reports whether image is allowed by Config.AllowedImageRegistries.
func (c Config) ImageRegistryAllowed(image string) bool {
	return ImageRegistryAllowed(image, c.AllowedImageRegistries)
}

// ImageRegistryAllowed reports whether image matches at least one allowed
// registry host or repository prefix (empty allowlist permits all images).
// Docker Hub aliases (docker.io, index.docker.io, registry-1.docker.io, and
// bare official images such as "ubuntu:24.04") normalize to "docker.io".
func ImageRegistryAllowed(image string, allowed []string) bool {
	return policy.ValidateImageAllowed(image, allowed) == nil
}
