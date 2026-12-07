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
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	ociref "github.com/google/go-containerregistry/pkg/name"
	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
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
	// its retention window: ReclaimTrash labels it for the voltrash
	// recycler so the data can be recovered for the buffer period, and
	// ReclaimDelete deletes it at once. Empty means ReclaimTrash.
	RetentionReclaim string
	// BuildNamespaceSuffix turns on credential isolation: the push credential
	// is copied into <project><suffix> and the build Job mounts it from there,
	// so project members cannot read a token that pushes to the registry.
	// Empty keeps the credential in the project namespace.
	BuildNamespaceSuffix string
	// PrewarmNamespace is the namespace where cluster-scoped ImagePrewarm
	// resources create their zero-GPU pre-warm and sentinel Pods. When empty,
	// DEVBOX_NAMESPACE or DefaultPrewarmNamespace is used.
	PrewarmNamespace string
	// PrepullThresholdBytes is the minimum base image size (sum of manifest
	// layer sizes) that triggers automatic two-phase GPU-free pre-pulling when
	// DevBox.spec.scheduling.prepull is Auto. Zero disables Auto pre-pulling.
	PrepullThresholdBytes int64
	// CommitFreezeTimeout bounds how long an online commit keeps the root disk
	// frozen while it waits for the CSI driver to cut the snapshot. Zero means
	// DefaultCommitFreezeTimeout.
	CommitFreezeTimeout time.Duration
	// FreezeCSIDrivers lists CSI driver names whose online commits must
	// promote Sync consistency to Freeze (e.g. loop-backed ext4 images served
	// by scclabs/loop-csi). Nil defaults to DefaultFreezeCSIDrivers.
	FreezeCSIDrivers []string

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
	// AccessSSHHost overrides the published SSH address, host[:port]. Empty
	// uses the first address the SSHGateway reports in its status.
	AccessSSHHost string
	// SSHGatewayTrustedKeys names a ConfigMap whose authorized_keys entry holds
	// the public keys the SSH gateway logs in to backends with.
	SSHGatewayTrustedKeys types.NamespacedName

	// AccessTCPGateway is the Gateway API Gateway that protocol=TCP access ports
	// attach to via TCPRoute. Empty leaves TCP routing unconfigured.
	AccessTCPGateway types.NamespacedName
	// AccessTCPSection is the listener (sectionName) on AccessTCPGateway that
	// TCPRoutes bind to. Empty binds to every compatible listener.
	AccessTCPSection string

	// WakeBindAddress is the HTTP listen address (e.g. ":8090") for the
	// auto-wake proxy serving DevBoxes with spec.access.autoWake=true. Empty or
	// "0" disables the wake proxy.
	WakeBindAddress string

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

	// EnableTenantNetworkPolicy enables operator-managed NetworkPolicy isolation
	// for DevBox workload Pods.
	EnableTenantNetworkPolicy bool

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

	// RootDiskAccessMode sets the PVC access mode for newly created root disk
	// and persistent Docker disk claims: ReadWriteOnce (default) or
	// ReadWriteOncePod (for CSI drivers supporting SINGLE_NODE_SINGLE_WRITER).
	RootDiskAccessMode corev1.PersistentVolumeAccessMode

	// CommitAllowedRepositories optionally restricts DevBoxCommit destination
	// repositories to matching prefixes. Entries may include "{namespace}",
	// which is expanded to the commit's namespace at reconcile time (for
	// example "cr.example.com/{namespace}/"). Empty allows any valid repository.
	CommitAllowedRepositories []string
	// CommitCPURequest, CommitCPULimit, CommitMemoryRequest, CommitMemoryLimit
	// and CommitScratchSizeLimit bound the resources consumed by DevBoxCommit
	// build Jobs so an unqueued helper pod cannot exhaust node CPU, RAM or disk.
	CommitCPURequest       string
	CommitCPULimit         string
	CommitMemoryRequest    string
	CommitMemoryLimit      string
	CommitScratchSizeLimit string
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

// DefaultCommitFreezeTimeout is kept for CLI flag compatibility (--commit-freeze-timeout
// is a deprecated no-op; host-side filesystem freeze is now owned natively by the CSI driver).
const (
	// LoopCSIDriverName is the standalone scclabs/loop-csi driver name.
	LoopCSIDriverName = "loop.csi.scclabs.dev"
	// LegacyLoopCSIDriverName is the former bundled loop CSI driver name.
	LegacyLoopCSIDriverName = "loop.devbox.scclabs.dev"

	// DefaultCommitFreezeTimeout is kept for CLI flag compatibility.
	DefaultCommitFreezeTimeout = 30 * time.Second
)

// DefaultFreezeCSIDrivers are the CSI drivers that store root disks as ext4
// images and require a filesystem freeze around online snapshots. Includes both
// the standalone scclabs/loop-csi driver name and the legacy bundled name.
var DefaultFreezeCSIDrivers = []string{LoopCSIDriverName, LegacyLoopCSIDriverName}

// DefaultFreezeCSIDriversFlag is the comma-separated CLI default for
// --freeze-csi-drivers.
const DefaultFreezeCSIDriversFlag = LoopCSIDriverName + "," + LegacyLoopCSIDriverName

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

// CommitFreezeWindow returns the effective freeze window.
func (c Config) CommitFreezeWindow() time.Duration {
	if c.CommitFreezeTimeout <= 0 {
		return DefaultCommitFreezeTimeout
	}
	return c.CommitFreezeTimeout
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

// DefaultDockerStorageLimit is the default per-DevBox Docker storage quota
// enforced by docker-nri when --docker-storage-limit is omitted.
const DefaultDockerStorageLimit = "50Gi"

// Default resource bounds for DevBoxCommit build Jobs.
const (
	DefaultCommitCPURequest       = "500m"
	DefaultCommitCPULimit         = "2"
	DefaultCommitMemoryRequest    = "512Mi"
	DefaultCommitMemoryLimit      = "2Gi"
	DefaultCommitScratchSizeLimit = "64Gi"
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
// defaulting to the recycler.
func (c Config) RetentionReclaimMode() string {
	if strings.TrimSpace(c.RetentionReclaim) == "" {
		return ReclaimTrash
	}
	return c.RetentionReclaim
}

// BuildNamespaceSuffixMode returns the suffix of the per-project build
// namespace, or empty when the operator leaves credentials in the project
// namespace. The default isolates them.
func (c Config) BuildNamespaceSuffixMode() string {
	if strings.TrimSpace(c.BuildNamespaceSuffix) == "" {
		return ""
	}
	return c.BuildNamespaceSuffix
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
	if suffix := c.BuildNamespaceSuffix; suffix != "" && !validBuildNamespaceSuffix(suffix) {
		errs = append(errs, fmt.Errorf("build namespace suffix %q must be a bare DNS suffix such as -build", suffix))
	}
	if c.PrepullThresholdBytes < 0 {
		errs = append(errs, fmt.Errorf("prepull threshold %d must be non-negative", c.PrepullThresholdBytes))
	}
	if c.CommitFreezeTimeout < 0 {
		errs = append(errs, fmt.Errorf("commit freeze timeout %s must not be negative", c.CommitFreezeTimeout))
	}
	switch strings.ToLower(strings.TrimSpace(c.AccessScheme)) {
	case "", accessSchemeHTTP, DefaultAccessScheme:
	default:
		errs = append(errs, fmt.Errorf("access scheme %q must be http or https", c.AccessScheme))
	}
	if c.AccessPublicPort < 0 || c.AccessPublicPort > 65535 {
		errs = append(errs, fmt.Errorf("access public port %d must be between 0 and 65535", c.AccessPublicPort))
	}
	if domain := strings.TrimSpace(c.AccessDomain); domain != "" && strings.ContainsAny(domain, "/: ") {
		errs = append(errs, fmt.Errorf("access domain %q must be a bare DNS suffix", c.AccessDomain))
	}
	if host := strings.TrimSpace(c.AccessSSHHost); host != "" && strings.Contains(host, "://") {
		errs = append(errs, fmt.Errorf("access SSH host %q must not carry a URL scheme", c.AccessSSHHost))
	}
	if c.AccessHTTPGateway.Name != "" && strings.Trim(strings.TrimSpace(c.AccessDomain), ".") == "" {
		// Route hostnames are <port>-<devbox>-<namespace>.<domain>; without a
		// domain every route would claim the bare label and collide.
		errs = append(errs, errors.New("an access HTTP gateway requires an access domain for route hostnames"))
	}
	if c.PingGroupRange != nil {
		if _, err := ParsePingGroupRange(*c.PingGroupRange); err != nil {
			errs = append(errs, err)
		}
	}
	if raw := strings.TrimSpace(c.DockerStorageLimit); raw != "" {
		q, err := apiresource.ParseQuantity(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("invalid docker storage limit %q: %w", raw, err))
		} else if q.Sign() <= 0 {
			errs = append(errs, fmt.Errorf("docker storage limit %q must be greater than zero", raw))
		}
	}
	switch mode := c.RootDiskAccessMode; mode {
	case "", corev1.ReadWriteOnce, corev1.ReadWriteOncePod:
	default:
		errs = append(errs, fmt.Errorf("root disk access mode %q must be %q or %q",
			mode, corev1.ReadWriteOnce, corev1.ReadWriteOncePod))
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"commit CPU request", c.CommitCPURequest},
		{"commit CPU limit", c.CommitCPULimit},
		{"commit memory request", c.CommitMemoryRequest},
		{"commit memory limit", c.CommitMemoryLimit},
		{"commit scratch size limit", c.CommitScratchSizeLimit},
	} {
		if raw := strings.TrimSpace(field.value); raw != "" {
			q, err := apiresource.ParseQuantity(raw)
			if err != nil {
				errs = append(errs, fmt.Errorf("invalid %s %q: %w", field.name, raw, err))
			} else if q.Sign() <= 0 {
				errs = append(errs, fmt.Errorf("%s %q must be greater than zero", field.name, raw))
			}
		}
	}
	if err := c.validateV090Config(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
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
	return parseQuantityOrDefault(c.CommitScratchSizeLimit, DefaultCommitScratchSizeLimit)
}

// EffectiveCommitResources returns bounded CPU, memory and ephemeral-storage
// requirements for DevBoxCommit build Job containers.
func (c Config) EffectiveCommitResources() corev1.ResourceRequirements {
	cpuReq := parseQuantityOrDefault(c.CommitCPURequest, DefaultCommitCPURequest)
	cpuLim := parseQuantityOrDefault(c.CommitCPULimit, DefaultCommitCPULimit)
	if cpuReq.Cmp(cpuLim) > 0 {
		cpuReq = cpuLim.DeepCopy()
	}
	memReq := parseQuantityOrDefault(c.CommitMemoryRequest, DefaultCommitMemoryRequest)
	memLim := parseQuantityOrDefault(c.CommitMemoryLimit, DefaultCommitMemoryLimit)
	if memReq.Cmp(memLim) > 0 {
		memReq = memLim.DeepCopy()
	}
	scratchLim := c.EffectiveCommitScratchSizeLimit()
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
func (c Config) RepositoryAllowed(namespace, repository string) bool {
	if len(c.CommitAllowedRepositories) == 0 {
		return true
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

// Default GPU and RDMA flag values.
const (
	// DefaultGPUResourcesFlag is the CLI default for --gpu-resources.
	DefaultGPUResourcesFlag = "nvidia.com/gpu=nvidia"
	// DefaultRDMAResourcesFlag is the CLI default for --rdma-resources.
	DefaultRDMAResourcesFlag = "rdma/hca"

	defaultGPUResourceName corev1.ResourceName = "nvidia.com/gpu"
	defaultGPURuntimeClass                     = "nvidia"
	canonicalDockerIO                          = "docker.io"
	whitespaceChars                            = " \t\r\n"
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

// ImageRegistryAllowed reports whether image is allowed by Config.AllowedImageRegistries.
func (c Config) ImageRegistryAllowed(image string) bool {
	return ImageRegistryAllowed(image, c.AllowedImageRegistries)
}

// ImageRegistryAllowed reports whether image matches at least one allowed
// registry host or repository prefix (empty allowlist permits all images).
// Docker Hub aliases (docker.io, index.docker.io, registry-1.docker.io, and
// bare official images such as "ubuntu:24.04") normalize to "docker.io".
func ImageRegistryAllowed(image string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	ref, err := ociref.ParseReference(strings.TrimSpace(image))
	if err != nil {
		return false
	}
	reg := canonicalRegistryHost(ref.Context().RegistryStr())
	repo := strings.ToLower(ref.Context().RepositoryStr())

	for _, rawPattern := range allowed {
		pat := strings.TrimSpace(rawPattern)
		if _, after, ok := strings.Cut(pat, "://"); ok {
			pat = after
		}
		pat = strings.TrimRight(strings.ToLower(strings.TrimSpace(pat)), "/")
		if pat == "" {
			continue
		}
		patHost, patPath, hasPath := strings.Cut(pat, "/")
		patHost = canonicalRegistryHost(patHost)
		if reg != patHost {
			continue
		}
		if !hasPath {
			return true
		}
		if repo == patPath || strings.HasPrefix(repo, patPath+"/") {
			return true
		}
		if patHost == canonicalDockerIO && !strings.Contains(patPath, "/") && repo == "library/"+patPath {
			return true
		}
	}
	return false
}

func canonicalRegistryHost(raw string) string {
	host := strings.ToLower(strings.TrimSpace(raw))
	switch host {
	case "", canonicalDockerIO, "index.docker.io", "registry-1.docker.io":
		return canonicalDockerIO
	default:
		return host
	}
}
