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

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	devpilotv1alpha1 "github.com/scclabs/devbox/api/v1alpha1"
	"github.com/scclabs/devbox/internal/commitauth"
	"github.com/scclabs/devbox/internal/controller"
	"github.com/scclabs/devbox/internal/metering"
	webhookv1alpha1 "github.com/scclabs/devbox/internal/webhook/v1alpha1"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(devpilotv1alpha1.AddToScheme(scheme))
	// VolumeSnapshot is the only external type the commit/operation controllers write.
	utilruntime.Must(snapshotv1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

type managerFlags struct {
	metricsAddr          string
	metricsCertPath      string
	metricsCertName      string
	metricsCertKey       string
	webhookCertPath      string
	webhookCertName      string
	webhookCertKey       string
	webhookPort          int
	enableLeaderElection bool
	probeAddr            string
	secureMetrics        bool
	enableHTTP2          bool

	initImage                   string
	commitImage                 string
	registrySecret              string
	defaultRootDiskStorageClass string
	snapshotClassMapping        string
	retentionReclaim            string
	retentionTrashLabel         string
	retentionDaysAfterStop      int
	prewarmNamespace            string
	autoPrewarmEnabled          bool
	autoPrewarmMirrorOnly       bool
	autoPrewarmMinSize          string
	autoPrewarmMaxImages        int
	autoPrewarmMaxConcurrency   int
	autoPrewarmTTLHours         int
	autoPrewarmNodeSelector     string
	autoPrewarmTolerations      string
	prepullThreshold            string
	freezeCSIDrivers            string
	targetArch                  string

	accessDomain                    string
	accessScheme                    string
	accessPublicPort                int
	accessSSHHost                   string
	accessHTTPGateway               string
	accessHTTPSection               string
	accessSSHGateway                string
	accessSSHSection                string
	sshGatewayTrustedKeys           string
	accessTCPGateway                string
	accessTCPSection                string
	accessTCPHost                   string
	accessTCPPublicPort             int
	wakeBindAddress                 string
	wakeAuthToken                   string
	wakeAuthTokenNamespaces         string
	wakeScopedTokensSecretName      string
	wakeScopedTokensSecretNamespace string
	wakeServiceName                 string
	wakeServiceNamespace            string
	wakeServicePort                 int

	defaultIdleShutdownMinutes          int
	maxIdleShutdownMinutes              int
	allowedImageRegistries              string
	allowedInternalRegistries           string
	registryMirrors                     string
	enableTenantNetworkPolicy           bool
	tenantNetPolGatewayNamespaces       string
	tenantNetPolGatewayPodSelector      string
	tenantNetPolBlockedCIDRs            string
	tenantNetPolAllowedInternal         string
	tenantNetPolAllowedEgressNamespaces string
	tenantNetPolSkipNamespaceLabelKeys  string
	allowedPodLabels                    string
	instanceTypeLabel                   string
	gpuResources                        string
	enableRDMA                          bool
	rdmaResources                       string
	rdmaAllowedNetworks                 string
	diagnosticsInterval                 time.Duration
	pingGroupRange                      string
	enableDocker                        bool
	dockerStorageLimit                  string
	dockerNodeSelector                  string
	enableResourceView                  bool
	enableKubernetesAccess              bool
	allowedKubernetesServiceAccounts    string
	kubernetesSARequiredLabel           string
	kubernetesAccessAPIServerCIDRs      string
	rootDiskAccessMode                  string
	commitPushAuthMode                  string
	commitSystemCredentialsFile         string
	commitRegistryCAFile                string
	commitPullSecret                    string
	commitTokenExchangePublicPrefixes   string
	commitAllowedRepositories           string
	commitCPURequest                    string
	commitCPULimit                      string
	commitMemoryRequest                 string
	commitMemoryLimit                   string
	commitScratchSizeLimit              string
	commitOptimizeCPURequest            string
	commitOptimizeCPULimit              string
	commitOptimizeMemoryRequest         string
	commitOptimizeMemoryLimit           string
	commitOptimizeScratchSizeLimit      string
	meteringSink                        string
	meteringCluster                     string
	meteringWebhookURL                  string
	meteringWebhookTokenFile            string
	meteringWebhookHMACSecret           string
	meteringWebhookTimeout              time.Duration
	meteringWorkers                     int
	meteringPendingMax                  int
	meteringLegacySegmentsMax           int
	kubeAPIQPS                          float64
	kubeAPIBurst                        int
	maxConcurrentReconciles             int
}

func (f *managerFlags) bind(fs *flag.FlagSet) {
	f.bindServerFlags(fs)
	f.bindStorageAndCommitFlags(fs)
	f.bindAccessFlags(fs)
	f.bindRuntimeAndHardeningFlags(fs)
}

func (f *managerFlags) bindServerFlags(fs *flag.FlagSet) {
	fs.StringVar(&f.metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	fs.StringVar(&f.probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	fs.BoolVar(&f.enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	fs.BoolVar(&f.secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	fs.StringVar(&f.webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	fs.StringVar(&f.webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	fs.StringVar(&f.webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	fs.IntVar(&f.webhookPort, "webhook-port", 9443, "Port the webhook server listens on. "+
		"Defaults to 9443. Set 0 or negative to disable the webhook server.")
	fs.StringVar(&f.metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	fs.StringVar(&f.metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	fs.StringVar(&f.metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	fs.BoolVar(&f.enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	fs.Float64Var(&f.kubeAPIQPS, "kube-api-qps", 50,
		"Maximum sustained QPS for the Kubernetes API client.")
	fs.IntVar(&f.kubeAPIBurst, "kube-api-burst", 100,
		"Maximum burst for the Kubernetes API client.")
	fs.IntVar(&f.maxConcurrentReconciles, "max-concurrent-reconciles", controller.DefaultMaxConcurrentReconciles,
		"Maximum number of concurrent reconciles per controller worker pool.")
}

func (f *managerFlags) bindStorageAndCommitFlags(fs *flag.FlagSet) {
	fs.StringVar(&f.initImage, "devbox-init-image", "",
		"Fully qualified reference of the devbox-init helper image injected into DevBox pods.")
	fs.StringVar(&f.defaultRootDiskStorageClass, "default-root-disk-storage-class", "",
		"Default RWO block StorageClass applied to newly created DevBox root disk claims "+
			"when spec.rootDisk.storageClassName is omitted.")
	fs.StringVar(&f.snapshotClassMapping, "registry-default-snapshot-class", "",
		"Default VolumeSnapshotClass per root disk StorageClass, formatted as "+
			"storageClass=snapshotClass[,storageClass=snapshotClass...].")
	fs.StringVar(&f.commitImage, "devbox-commit-image", "",
		"Fully qualified reference of the devbox-commit image that DevBoxCommit build Jobs run.")
	fs.StringVar(&f.registrySecret, "devbox-registry-secret", "",
		"Name of a docker config secret used to push committed images in the build namespace, "+
			"resolve private base images, and auto-inject into Pod imagePullSecrets when present.")
	fs.StringVar(&f.retentionReclaim, "retention-reclaim", controller.ReclaimDelete,
		"What happens to a root disk whose DevBox sat out its retention window: "+
			"delete removes it with the DevBox (default), trash labels it for an external recycler.")
	fs.StringVar(&f.retentionTrashLabel, "retention-trash-label", controller.LabelExpireAt,
		"Label key applied to expired PVCs when --retention-reclaim=trash.")
	fs.IntVar(&f.retentionDaysAfterStop, "retention-days-after-stop", int(controller.DefaultRetentionDays),
		"Number of days a stopped DevBox is retained before automatic release. 0 disables automatic release.")
	fs.StringVar(&f.prewarmNamespace, "prewarm-namespace", "",
		"Namespace where ImagePrewarm zero-GPU Pods run. Defaults to DEVBOX_NAMESPACE or devbox-system.")
	fs.BoolVar(&f.autoPrewarmEnabled, "auto-prewarm-enabled", false,
		"Automatically create LRU cluster-scoped ImagePrewarm objects for public large base images "+
			"once a DevBox starts cleanly.")
	fs.BoolVar(&f.autoPrewarmMirrorOnly, "auto-prewarm-mirror-only", true,
		"Restrict automatic ImagePrewarm creation to public images rewritten via --registry-mirrors.")
	fs.StringVar(&f.autoPrewarmMinSize, "auto-prewarm-min-size", controller.DefaultAutoPrewarmMinSize,
		"Minimum base image manifest size eligible for automatic ImagePrewarm creation (e.g. 5Gi).")
	fs.IntVar(&f.autoPrewarmMaxImages, "auto-prewarm-max-images", controller.DefaultAutoPrewarmMaxImages,
		"Maximum number of auto-managed ImagePrewarm objects retained simultaneously (oldest evicted by LRU).")
	fs.IntVar(&f.autoPrewarmMaxConcurrency, "auto-prewarm-max-concurrency",
		int(controller.DefaultAutoPrewarmMaxConcurrency),
		"Maximum concurrent pre-warm Pods per auto-managed ImagePrewarm.")
	fs.IntVar(&f.autoPrewarmTTLHours, "auto-prewarm-ttl-hours", int(controller.DefaultAutoPrewarmTTLHours),
		"ttlHoursAfterComplete set on auto-managed ImagePrewarm objects.")
	fs.StringVar(&f.autoPrewarmNodeSelector, "auto-prewarm-node-selector", "",
		"Optional comma-separated node selector (key=value,...) applied to auto-managed ImagePrewarm objects.")
	fs.StringVar(&f.autoPrewarmTolerations, "auto-prewarm-tolerations", "",
		"Optional tolerations for auto-managed ImagePrewarm objects (JSON array or comma-separated key[=value][:effect]).")
	fs.StringVar(&f.prepullThreshold, "prepull-threshold", controller.DefaultPrepullThreshold,
		"Minimum base image manifest size that triggers automatic two-phase GPU-free pre-pulling "+
			"(e.g. 20Gi). Set to 0 to disable automatic pre-pulling.")
	fs.StringVar(&f.freezeCSIDrivers, "freeze-csi-drivers", controller.DefaultFreezeCSIDriversFlag,
		"Comma-separated CSI driver names whose ext4 root disks support host-side filesystem freeze around online snapshots.")
	fs.StringVar(&f.targetArch, "target-arch", "",
		"Default CPU architecture for OCI image resolution and devbox-commit Jobs (e.g. amd64, arm64). "+
			"Empty defaults to the manager host architecture.")
	fs.StringVar(&f.rootDiskAccessMode, "root-disk-access-mode", string(corev1.ReadWriteOnce),
		"PVC access mode for newly created DevBox root disk and persistent Docker claims: ReadWriteOnce or ReadWriteOncePod.")
	fs.StringVar(&f.commitPushAuthMode, "commit-push-auth-mode", controller.CommitPushAuthModeNamespaceSecret,
		"Push credential mode for DevBoxCommit Jobs: namespace-secret (default) or token-exchange.")
	fs.StringVar(&f.commitSystemCredentialsFile, "commit-system-credentials-file", "",
		"Path to a read-only mounted dockerconfigjson file in devbox-system holding the devbox-commit "+
			"System Robot credentials (required when --commit-push-auth-mode=token-exchange).")
	fs.StringVar(&f.commitRegistryCAFile, "commit-registry-ca-file", "",
		"Optional path to a PEM CA certificate bundle for private registry TLS verification "+
			"during token exchange and commits.")
	fs.StringVar(&f.commitPullSecret, "commit-pull-secret", "",
		"Optional read-only pull Secret name in tenant namespaces (e.g. imgbuild-registry-pull) "+
			"used to pull private base images separately from push credentials.")
	fs.StringVar(&f.commitTokenExchangePublicPrefixes, "commit-token-exchange-public-prefixes", "",
		"Optional comma-separated same-registry public repository prefixes (e.g. cr.example.com/public/ "+
			"or public/) permitted to receive a read-only :pull scope during token exchange.")
	fs.StringVar(&f.commitAllowedRepositories, "commit-allowed-repositories", "",
		"Optional comma-separated allowed destination repository prefixes for DevBoxCommit "+
			"(supports {namespace}, e.g. cr.example.com/{namespace}/). Empty permits any valid repository in "+
			"namespace-secret mode; required with {namespace} in every entry when "+
			"--commit-push-auth-mode=token-exchange.")
	fs.StringVar(&f.commitCPURequest, "commit-cpu-request", controller.DefaultCommitCPURequest,
		"CPU request for DevBoxCommit build Job containers.")
	fs.StringVar(&f.commitCPULimit, "commit-cpu-limit", controller.DefaultCommitCPULimit,
		"CPU limit for DevBoxCommit build Job containers.")
	fs.StringVar(&f.commitMemoryRequest, "commit-memory-request", controller.DefaultCommitMemoryRequest,
		"Memory request for DevBoxCommit build Job containers.")
	fs.StringVar(&f.commitMemoryLimit, "commit-memory-limit", controller.DefaultCommitMemoryLimit,
		"Memory limit for DevBoxCommit build Job containers.")
	fs.StringVar(&f.commitScratchSizeLimit, "commit-scratch-size-limit", controller.DefaultCommitScratchSizeLimit,
		"Size limit for the DevBoxCommit build Job /scratch emptyDir and ephemeral-storage limit.")
	fs.StringVar(&f.commitOptimizeCPURequest, "commit-optimize-cpu-request", "",
		"Optional CPU request override for DevBoxCommit Jobs with optimizeBaseLayers=true.")
	fs.StringVar(&f.commitOptimizeCPULimit, "commit-optimize-cpu-limit", "",
		"Optional CPU limit override for DevBoxCommit Jobs with optimizeBaseLayers=true.")
	fs.StringVar(&f.commitOptimizeMemoryRequest, "commit-optimize-memory-request", "",
		"Optional memory request override for DevBoxCommit Jobs with optimizeBaseLayers=true.")
	fs.StringVar(&f.commitOptimizeMemoryLimit, "commit-optimize-memory-limit", "",
		"Optional memory limit override for DevBoxCommit Jobs with optimizeBaseLayers=true.")
	fs.StringVar(&f.commitOptimizeScratchSizeLimit, "commit-optimize-scratch-size-limit", "",
		"Optional /scratch size limit override for DevBoxCommit Jobs with optimizeBaseLayers=true.")
}

func (f *managerFlags) bindAccessFlags(fs *flag.FlagSet) {
	fs.StringVar(&f.accessHTTPGateway, "access-http-gateway", "",
		"Gateway API Gateway, as <namespace>/<name>, that DevBox HTTP and gRPC access ports attach to. "+
			"When set the operator owns one HTTPRoute or GRPCRoute per port and publishes its URL in "+
			"status.endpoints. Empty leaves HTTP routing to another component.")
	fs.StringVar(&f.accessHTTPSection, "access-http-section", "",
		"Listener (sectionName) on --access-http-gateway the routes bind to. Empty binds to every listener.")
	fs.StringVar(&f.accessSSHGateway, "access-ssh-gateway", "",
		"sshgw SSHGateway, as <namespace>/<name>, that DevBox SSH attaches to. When set the operator "+
			"owns one SSHRoute per DevBox with SSH enabled. Empty leaves SSH routing to another component.")
	fs.StringVar(&f.accessSSHSection, "access-ssh-section", "",
		"Listener (sectionName) on --access-ssh-gateway that SSHRoutes bind to. Empty binds to every compatible listener.")
	fs.StringVar(&f.sshGatewayTrustedKeys, "ssh-gateway-trusted-keys", "",
		"Gateway backend identity public keys as secret/<ns>/<name>, configmap/<ns>/<name>, or <ns>/<name> "+
			"(ConfigMap with Secret fallback). Empty auto-discovers ConfigMap <ssh-gateway-namespace>/sshgw-trusted-keys "+
			"first, falling back to Secret <ssh-gateway-namespace>/sshgw-identity when --access-ssh-gateway is set.")
	fs.StringVar(&f.accessDomain, "access-domain", "",
		"Public DNS suffix of HTTP/gRPC route hostnames, <port>-<devbox>-<namespace>-<hash>.<domain> "+
			"(for example dev.example.com). Required with --access-http-gateway.")
	fs.StringVar(&f.accessScheme, "access-scheme", controller.DefaultAccessScheme,
		"URL scheme for published HTTP endpoints: https or http (which also switches gRPC to grpc).")
	fs.IntVar(&f.accessPublicPort, "access-public-port", 0,
		"External port used in published HTTP/gRPC endpoint URLs. 0 omits the port for the scheme default.")
	fs.StringVar(&f.accessSSHHost, "access-ssh-host", "",
		"Public SSH gateway address, optionally with port (for example gw.example.com:2222), "+
			"published in status.endpoints.ssh. Empty uses the first address the SSHGateway reports.")
	fs.StringVar(&f.accessTCPGateway, "access-tcp-gateway", "",
		"Gateway API Gateway, as <namespace>/<name>, that DevBox protocol=TCP ports attach to "+
			"via TCPRoute. Empty disables operator-managed TCP routing.")
	fs.StringVar(&f.accessTCPSection, "access-tcp-section", "",
		"Listener (sectionName) on --access-tcp-gateway that TCPRoutes bind to. "+
			"Empty binds to every compatible listener.")
	fs.StringVar(&f.accessTCPHost, "access-tcp-host", "",
		"Public host (optionally host:port) published for protocol=TCP endpoints. "+
			"Empty discovers the TCP Gateway's reported address.")
	fs.IntVar(&f.accessTCPPublicPort, "access-tcp-public-port", 0,
		"External port published for protocol=TCP endpoints when --access-tcp-host omits a port. "+
			"0 uses the TCP Gateway listener port if available.")
	fs.StringVar(&f.wakeBindAddress, "wake-bind-address", "",
		"HTTP listen address for the DevBox auto-wake proxy (e.g. :8082). "+
			"Empty or 0 disables the wake proxy.")
	fs.StringVar(&f.wakeAuthToken, "wake-auth-token", "",
		"Optional bearer token required on every wake-triggering route: POST /wake requests "+
			"and host-matched published-hostname traffic (GET /healthz stays unauthenticated). "+
			"Browsers never send Authorization on navigation, so with a token configured the "+
			"fronting gateway must inject it. Falls back to DEVBOX_WAKE_AUTH_TOKEN "+
			"(or WAKE_AUTH_TOKEN) when empty. Empty disables token authentication. This token "+
			"is authorized only for the namespaces in --wake-auth-token-namespaces.")
	fs.StringVar(&f.wakeAuthTokenNamespaces, "wake-auth-token-namespaces", "",
		"Optional comma-separated namespaces --wake-auth-token (or DEVBOX_WAKE_AUTH_TOKEN) may wake. "+
			"The single entry \"*\" restores cluster-wide behaviour. Empty authorizes no namespace "+
			"(fail-closed); configure --wake-scoped-tokens-secret-name for per-namespace credentials.")
	fs.StringVar(&f.wakeScopedTokensSecretName, "wake-scoped-tokens-secret-name", "",
		"Optional Secret name whose keys are namespaces and values are the bearer tokens allowed to wake "+
			"DevBoxes in that namespace. Empty disables namespace-scoped wake credentials.")
	fs.StringVar(&f.wakeScopedTokensSecretNamespace, "wake-scoped-tokens-secret-namespace", "",
		"Namespace of --wake-scoped-tokens-secret-name. Defaults to DEVBOX_NAMESPACE when empty.")
	fs.StringVar(&f.wakeServiceName, "wake-service-name", "",
		"ClusterIP Service name fronting the auto-wake proxy for HTTPRoute auto-wake switching. "+
			"Empty disables automatic HTTPRoute switching.")
	fs.StringVar(&f.wakeServiceNamespace, "wake-service-namespace", "",
		"Namespace of --wake-service-name. Defaults to DEVBOX_NAMESPACE when empty.")
	fs.IntVar(&f.wakeServicePort, "wake-service-port", 8082,
		"Service port of --wake-service-name for HTTPRoute auto-wake switching.")
}

func (f *managerFlags) bindRuntimeAndHardeningFlags(fs *flag.FlagSet) {
	fs.IntVar(&f.defaultIdleShutdownMinutes, "default-idle-shutdown-minutes", 0,
		"Cluster-wide default idle shutdown threshold in minutes when "+
			"spec.lifecycle.idleShutdownMinutes is omitted. 0 disables.")
	fs.IntVar(&f.maxIdleShutdownMinutes, "max-idle-shutdown-minutes", 0,
		"Cluster-wide maximum allowed spec.lifecycle.idleShutdownMinutes. 0 disables the cap.")
	fs.StringVar(&f.allowedImageRegistries, "allowed-image-registries", "",
		"Optional comma-separated allowed registry hosts or repository prefixes for DevBox "+
			"base images (e.g. nvcr.io,ghcr.io/scclabs/). Empty permits any registry.")
	fs.StringVar(&f.allowedInternalRegistries, "allowed-internal-registries", "",
		"Optional comma-separated internal registry host patterns (e.g. registry.devbox.svc:5000,*.corp.internal) "+
			"permitted to resolve to private IPs or cluster-internal DNS during manifest inspection.")
	fs.StringVar(&f.registryMirrors, "registry-mirrors", "",
		"Optional comma-separated upstream registry mirror mappings (<host>=<mirror>, e.g. "+
			"docker.io=cr.example.com/proxy/docker.io,nvcr.io=cr.example.com/proxy/nvcr.io) for transparent "+
			"pull-through caching and same-registry commit blob mounting.")
	fs.BoolVar(&f.enableTenantNetworkPolicy, "enable-tenant-network-policy", false,
		"Manage a tenant isolation NetworkPolicy for each DevBox workload Pod and isolated build namespace.")
	fs.StringVar(&f.tenantNetPolGatewayNamespaces, "tenant-netpol-gateway-namespaces", "",
		"Optional comma-separated namespaces permitted to reach DevBox access ports under tenant NetworkPolicy. "+
			"Empty auto-derives namespaces from configured gateways.")
	fs.StringVar(&f.tenantNetPolGatewayPodSelector, "tenant-netpol-gateway-pod-selector", "",
		"Optional pod label selector (key=value[,key=value...]) narrowing gateway Ingress peers "+
			"in tenant NetworkPolicies.")
	fs.StringVar(&f.tenantNetPolBlockedCIDRs, "tenant-netpol-blocked-cidrs", "",
		"Optional comma-separated IPv4/IPv6 CIDR blocks additionally excluded from tenant NetworkPolicy egress.")
	fs.StringVar(&f.tenantNetPolAllowedInternal, "tenant-netpol-allowed-internal-cidrs", "",
		"Optional comma-separated internal IPv4/IPv6 CIDR blocks explicitly permitted in tenant NetworkPolicy egress.")
	fs.StringVar(&f.tenantNetPolAllowedEgressNamespaces, "tenant-netpol-allowed-egress-namespaces", "",
		"Optional comma-separated cluster namespaces explicitly permitted in tenant NetworkPolicy egress "+
			"(e.g. ingress-nginx,harbor).")
	fs.StringVar(&f.tenantNetPolSkipNamespaceLabelKeys, "tenant-netpol-skip-namespace-label-keys", "",
		"Optional comma-separated Namespace label keys indicating an external network policy controller "+
			"manages tenant isolation; DevBox skips creating (and removes any owned) per-DevBox NetworkPolicy "+
			"in namespaces carrying any listed key.")
	fs.StringVar(&f.allowedPodLabels, "allowed-pod-labels", "",
		"Optional comma-separated DevBox label keys permitted to propagate onto workload Pods "+
			"(e.g. kueue.x-k8s.io/queue-name). Empty propagates only the instance-type label.")
	fs.StringVar(&f.instanceTypeLabel, "instance-type-label", devpilotv1alpha1.LabelInstanceType,
		"Label/annotation key propagated onto workload Pods for external flavor-injection webhooks.")
	fs.StringVar(&f.gpuResources, "gpu-resources", controller.DefaultGPUResourcesFlag,
		"Comma-separated GPU/accelerator resource to RuntimeClass mappings "+
			"(resourceName[=runtimeClass], e.g. nvidia.com/gpu=nvidia,amd.com/gpu).")
	fs.BoolVar(&f.enableRDMA, "enable-rdma", false,
		"Enable RDMA support for DevBoxes requesting configured --rdma-resources.")
	fs.StringVar(&f.rdmaResources, "rdma-resources", controller.DefaultRDMAResourcesFlag,
		"Comma-separated extended Kubernetes resource names treated as RDMA devices.")
	fs.StringVar(&f.rdmaAllowedNetworks, "rdma-allowed-networks", "",
		"Optional comma-separated Multus NetworkAttachmentDefinition names (<name> or <namespace>/<name>) "+
			"permitted on RDMA-enabled DevBoxes.")
	fs.DurationVar(&f.diagnosticsInterval, "diagnostics-interval", 0,
		"Interval for periodic in-container runtime diagnostics sampling (e.g. 5m). "+
			"0 disables periodic diagnostics.")
	fs.StringVar(&f.pingGroupRange, "devbox-ping-group-range", controller.DefaultPingGroupRange,
		"Inclusive GID range (\"<min> <max>\") set on DevBox pods via the net.ipv4.ping_group_range safe sysctl "+
			"so ping works without CAP_NET_RAW. Narrow to \"0 0\" for root-only ping, \"1 0\" to explicitly "+
			"disable ICMP echo sockets, or empty to omit injecting the sysctl.")
	fs.BoolVar(&f.enableDocker, "enable-docker", false,
		"Allow DevBoxes with spec.docker.enabled=true to opt into the host-side docker-nri NRI daemon.")
	fs.StringVar(&f.dockerStorageLimit, "docker-storage-limit", controller.DefaultDockerStorageLimit,
		"Per-DevBox writable Docker container and image storage limit advertised to docker-nri (e.g. 50Gi).")
	fs.StringVar(&f.dockerNodeSelector, "docker-node-selector", "",
		"Optional node selector (key=value[,key=value...]) merged onto Docker-enabled DevBox pods "+
			"during staged docker-nri rollout.")
	fs.BoolVar(&f.enableResourceView, "enable-resource-view", false,
		"Opt DevBox pods into host-side resview-nri for container-scoped free/lscpu/iostat resource views.")
	fs.BoolVar(&f.enableKubernetesAccess, "enable-kubernetes-access", false,
		"Allow DevBoxes with spec.kubernetesAccess to mount a short-lived projected "+
			"ServiceAccount token and in-container kubeconfig.")
	fs.StringVar(&f.allowedKubernetesServiceAccounts, "allowed-kubernetes-service-accounts", "",
		"Optional comma-separated allowlist of ServiceAccount names permitted in "+
			"DevBox spec.kubernetesAccess.serviceAccountName.")
	fs.StringVar(&f.kubernetesSARequiredLabel, "kubernetes-sa-required-label", "",
		"Optional key=value label required on the target ServiceAccount when spec.kubernetesAccess is enabled.")
	fs.StringVar(&f.kubernetesAccessAPIServerCIDRs, "kubernetes-access-apiserver-cidrs", "",
		"Optional comma-separated API server CIDR blocks allowed on TCP 443/6443 in "+
			"operator-managed tenant NetworkPolicies when spec.kubernetesAccess is enabled.")
	fs.StringVar(&f.meteringSink, "metering-sink", metering.SinkNone,
		"External metering sink for closed usage segments: none (default), webhook, or event.")
	fs.StringVar(&f.meteringCluster, "metering-cluster", "",
		"Optional cluster identifier attached to outbound metering events.")
	fs.StringVar(&f.meteringWebhookURL, "metering-webhook-url", "",
		"HTTP/HTTPS endpoint receiving canonical JSON metering events when --metering-sink=webhook.")
	fs.StringVar(&f.meteringWebhookTokenFile, "metering-webhook-token-file", "",
		"Optional file path containing a Bearer token for --metering-sink=webhook (or set DEVBOX_METERING_WEBHOOK_TOKEN).")
	fs.StringVar(&f.meteringWebhookHMACSecret, "metering-webhook-hmac-secret", "",
		"Optional HMAC-SHA256 signing secret for --metering-sink=webhook (or set DEVBOX_METERING_WEBHOOK_HMAC_SECRET).")
	fs.DurationVar(&f.meteringWebhookTimeout, "metering-webhook-timeout", metering.DefaultWebhookTimeout,
		"Per-request timeout for --metering-sink=webhook deliveries.")
	fs.IntVar(&f.meteringWorkers, "metering-workers", metering.DefaultWorkers,
		"Number of asynchronous background workers draining status.pendingSegments.")
	fs.IntVar(&f.meteringPendingMax, "metering-pending-max", 8,
		"Maximum number of unacknowledged closed segments retained in status.pendingSegments (max 16).")
	fs.IntVar(&f.meteringLegacySegmentsMax, "metering-legacy-segments-max", 0,
		"Deprecated status.segments retention cap during migration (0 disables legacy writes and clears old segments).")
}

func (f *managerFlags) buildOperatorConfig() (controller.Config, error) {
	snapshotClasses, err := controller.ParseSnapshotClassMapping(f.snapshotClassMapping)
	if err != nil {
		return controller.Config{}, fmt.Errorf("parse --registry-default-snapshot-class: %w", err)
	}
	prepullThresholdBytes, err := controller.ParsePrepullThreshold(f.prepullThreshold)
	if err != nil {
		return controller.Config{}, fmt.Errorf("parse --prepull-threshold: %w", err)
	}
	autoPrewarmMinSizeBytes, err := controller.ParsePrepullThreshold(f.autoPrewarmMinSize)
	if err != nil {
		return controller.Config{}, fmt.Errorf("parse --auto-prewarm-min-size: %w", err)
	}
	parsedAutoPrewarmNodeSelector, err := controller.ParseNodeSelector(f.autoPrewarmNodeSelector)
	if err != nil {
		return controller.Config{}, fmt.Errorf("parse --auto-prewarm-node-selector: %w", err)
	}
	parsedAutoPrewarmTolerations, err := controller.ParseTolerations(f.autoPrewarmTolerations)
	if err != nil {
		return controller.Config{}, fmt.Errorf("parse --auto-prewarm-tolerations: %w", err)
	}
	gatewayRefs, err := parseGatewayRefs(
		f.accessHTTPGateway, f.accessSSHGateway, f.accessTCPGateway,
	)
	if err != nil {
		return controller.Config{}, err
	}
	trustedKeysKind, trustedKeysRef, err := controller.ParseTrustedKeysRef(f.sshGatewayTrustedKeys)
	if err != nil {
		return controller.Config{}, fmt.Errorf("parse --ssh-gateway-trusted-keys: %w", err)
	}
	parsedPingGroupRange, err := controller.ParsePingGroupRange(f.pingGroupRange)
	if err != nil {
		return controller.Config{}, fmt.Errorf("parse --devbox-ping-group-range: %w", err)
	}
	parsedDockerNodeSelector, err := controller.ParseNodeSelector(f.dockerNodeSelector)
	if err != nil {
		return controller.Config{}, fmt.Errorf("parse --docker-node-selector: %w", err)
	}
	parsedGatewayPodSelector, err := controller.ParseNodeSelector(f.tenantNetPolGatewayPodSelector)
	if err != nil {
		return controller.Config{}, fmt.Errorf("parse --tenant-netpol-gateway-pod-selector: %w", err)
	}
	parsedGPUResources, err := controller.ParseGPUResources(f.gpuResources)
	if err != nil {
		return controller.Config{}, fmt.Errorf("parse --gpu-resources: %w", err)
	}
	parsedRegistryMirrors, err := controller.ParseRegistryMirrors(f.registryMirrors)
	if err != nil {
		return controller.Config{}, fmt.Errorf("parse --registry-mirrors: %w", err)
	}

	retentionDays := int32(f.retentionDaysAfterStop)
	cfg := controller.Config{
		InitImage:                           f.initImage,
		CommitImage:                         f.commitImage,
		RegistrySecret:                      f.registrySecret,
		DefaultRootDiskStorageClass:         f.defaultRootDiskStorageClass,
		DefaultSnapshotClasses:              snapshotClasses,
		RetentionReclaim:                    f.retentionReclaim,
		RetentionTrashLabel:                 f.retentionTrashLabel,
		RetentionDaysAfterStop:              &retentionDays,
		PrewarmNamespace:                    f.prewarmNamespace,
		AutoPrewarmEnabled:                  f.autoPrewarmEnabled,
		AutoPrewarmMirrorOnly:               new(f.autoPrewarmMirrorOnly),
		AutoPrewarmMinSizeBytes:             autoPrewarmMinSizeBytes,
		AutoPrewarmMaxImages:                f.autoPrewarmMaxImages,
		AutoPrewarmMaxConcurrency:           int32(f.autoPrewarmMaxConcurrency),
		AutoPrewarmTTLHours:                 int32(f.autoPrewarmTTLHours),
		AutoPrewarmNodeSelector:             parsedAutoPrewarmNodeSelector,
		AutoPrewarmTolerations:              parsedAutoPrewarmTolerations,
		PrepullThresholdBytes:               prepullThresholdBytes,
		FreezeCSIDrivers:                    controller.ParseCSIDriverList(f.freezeCSIDrivers),
		TargetArch:                          f.targetArch,
		AccessDomain:                        f.accessDomain,
		AccessScheme:                        f.accessScheme,
		AccessPublicPort:                    f.accessPublicPort,
		AccessSSHHost:                       f.accessSSHHost,
		AccessHTTPGateway:                   gatewayRefs[0],
		AccessHTTPSection:                   f.accessHTTPSection,
		AccessSSHGateway:                    gatewayRefs[1],
		AccessSSHSection:                    f.accessSSHSection,
		SSHGatewayTrustedKeys:               trustedKeysRef,
		SSHGatewayTrustedKeysKind:           trustedKeysKind,
		AccessTCPGateway:                    gatewayRefs[2],
		AccessTCPSection:                    f.accessTCPSection,
		AccessTCPHost:                       f.accessTCPHost,
		AccessTCPPublicPort:                 f.accessTCPPublicPort,
		WakeBindAddress:                     f.wakeBindAddress,
		WakeAuthToken:                       resolveWakeAuthToken(f.wakeAuthToken),
		WakeAuthTokenNamespaces:             controller.ParseStringList(f.wakeAuthTokenNamespaces),
		WakeScopedTokensSecretName:          strings.TrimSpace(f.wakeScopedTokensSecretName),
		WakeScopedTokensSecretNamespace:     resolveWakeServiceNamespace(f.wakeScopedTokensSecretNamespace),
		WakeServiceName:                     strings.TrimSpace(f.wakeServiceName),
		WakeServiceNamespace:                resolveWakeServiceNamespace(f.wakeServiceNamespace),
		WakeServicePort:                     int32(f.wakeServicePort),
		DefaultIdleShutdownMinutes:          int32(f.defaultIdleShutdownMinutes),
		MaxIdleShutdownMinutes:              int32(f.maxIdleShutdownMinutes),
		AllowedImageRegistries:              controller.ParseStringList(f.allowedImageRegistries),
		AllowedInternalRegistries:           controller.ParseStringList(f.allowedInternalRegistries),
		RegistryMirrors:                     parsedRegistryMirrors,
		EnableTenantNetworkPolicy:           f.enableTenantNetworkPolicy,
		TenantNetPolGatewayNamespaces:       controller.ParseStringList(f.tenantNetPolGatewayNamespaces),
		TenantNetPolGatewayPodSelector:      parsedGatewayPodSelector,
		TenantNetPolBlockedCIDRs:            controller.ParseStringList(f.tenantNetPolBlockedCIDRs),
		TenantNetPolAllowedInternalCIDRs:    controller.ParseStringList(f.tenantNetPolAllowedInternal),
		TenantNetPolAllowedEgressNamespaces: controller.ParseStringList(f.tenantNetPolAllowedEgressNamespaces),
		TenantNetPolSkipNamespaceLabelKeys:  controller.ParseStringList(f.tenantNetPolSkipNamespaceLabelKeys),
		AllowedPodLabels:                    controller.ParseStringList(f.allowedPodLabels),
		InstanceTypeLabel:                   f.instanceTypeLabel,
		GPUResources:                        parsedGPUResources,
		EnableRDMA:                          f.enableRDMA,
		RDMAResources:                       controller.ParseResourceNameList(f.rdmaResources),
		RDMAAllowedNetworks:                 controller.ParseStringList(f.rdmaAllowedNetworks),
		DiagnosticsInterval:                 f.diagnosticsInterval,
		PingGroupRange:                      &parsedPingGroupRange,
		EnableDocker:                        f.enableDocker,
		DockerStorageLimit:                  f.dockerStorageLimit,
		DockerNodeSelector:                  parsedDockerNodeSelector,
		EnableResourceView:                  f.enableResourceView,
		EnableKubernetesAccess:              f.enableKubernetesAccess,
		AllowedKubernetesServiceAccounts:    controller.ParseStringList(f.allowedKubernetesServiceAccounts),
		KubernetesSARequiredLabel:           strings.TrimSpace(f.kubernetesSARequiredLabel),
		KubernetesAccessAPIServerCIDRs:      controller.ParseStringList(f.kubernetesAccessAPIServerCIDRs),
		RootDiskAccessMode:                  corev1.PersistentVolumeAccessMode(f.rootDiskAccessMode),
		CommitPushAuthMode:                  strings.ToLower(strings.TrimSpace(f.commitPushAuthMode)),
		CommitSystemCredentialsFile:         strings.TrimSpace(f.commitSystemCredentialsFile),
		CommitRegistryCAFile:                strings.TrimSpace(f.commitRegistryCAFile),
		CommitPullSecret:                    strings.TrimSpace(f.commitPullSecret),
		CommitTokenExchangePublicPrefixes:   controller.ParseStringList(f.commitTokenExchangePublicPrefixes),
		CommitAllowedRepositories:           controller.ParseStringList(f.commitAllowedRepositories),
		CommitCPURequest:                    f.commitCPURequest,
		CommitCPULimit:                      f.commitCPULimit,
		CommitMemoryRequest:                 f.commitMemoryRequest,
		CommitMemoryLimit:                   f.commitMemoryLimit,
		CommitScratchSizeLimit:              f.commitScratchSizeLimit,
		CommitOptimizeCPURequest:            f.commitOptimizeCPURequest,
		CommitOptimizeCPULimit:              f.commitOptimizeCPULimit,
		CommitOptimizeMemoryRequest:         f.commitOptimizeMemoryRequest,
		CommitOptimizeMemoryLimit:           f.commitOptimizeMemoryLimit,
		CommitOptimizeScratchSizeLimit:      f.commitOptimizeScratchSizeLimit,
		MeteringSink:                        strings.ToLower(strings.TrimSpace(f.meteringSink)),
		MeteringCluster:                     strings.TrimSpace(f.meteringCluster),
		MeteringWebhookURL:                  strings.TrimSpace(f.meteringWebhookURL),
		MeteringWebhookToken:                strings.TrimSpace(os.Getenv("DEVBOX_METERING_WEBHOOK_TOKEN")),
		MeteringWebhookTokenFile:            strings.TrimSpace(f.meteringWebhookTokenFile),
		MeteringWebhookHMACSecret:           resolveMeteringHMACSecret(f.meteringWebhookHMACSecret),
		MeteringWebhookTimeout:              f.meteringWebhookTimeout,
		MeteringWorkers:                     f.meteringWorkers,
		MeteringPendingMax:                  f.meteringPendingMax,
		MeteringLegacySegmentsMax:           new(f.meteringLegacySegmentsMax),
	}
	if err := cfg.Validate(); err != nil {
		return controller.Config{}, fmt.Errorf("validate operator configuration: %w", err)
	}
	return cfg, nil
}

func parseGatewayRefs(httpGW, sshGW, tcpGW string) ([3]types.NamespacedName, error) {
	var refs [3]types.NamespacedName
	for i, item := range []struct{ flagName, value string }{
		{"--access-http-gateway", httpGW},
		{"--access-ssh-gateway", sshGW},
		{"--access-tcp-gateway", tcpGW},
	} {
		parsed, err := controller.ParseObjectRef(item.value)
		if err != nil {
			return refs, fmt.Errorf("parse %s: %w", item.flagName, err)
		}
		refs[i] = parsed
	}
	return refs, nil
}

func resolveWakeAuthToken(flagVal string) string {
	if tok := strings.TrimSpace(flagVal); tok != "" {
		return tok
	}
	if tok := strings.TrimSpace(os.Getenv("DEVBOX_WAKE_AUTH_TOKEN")); tok != "" {
		return tok
	}
	return strings.TrimSpace(os.Getenv("WAKE_AUTH_TOKEN"))
}

func resolveWakeServiceNamespace(flagVal string) string {
	if ns := strings.TrimSpace(flagVal); ns != "" {
		return ns
	}
	return strings.TrimSpace(os.Getenv("DEVBOX_NAMESPACE"))
}

func logOperatorConfig(cfg controller.Config) {
	setupLog.Info("Loaded operator configuration",
		"initImage", cfg.InitImage,
		"commitImage", cfg.CommitImage,
		"commitPushAuthMode", cfg.EffectiveCommitPushAuthMode(),
		"commitPullSecret", cfg.CommitPullSecret,
		"defaultRootDiskStorageClass", cfg.DefaultRootDiskStorageClass,
		"retentionReclaim", cfg.RetentionReclaimMode(),
		"retentionTrashLabel", cfg.EffectiveRetentionTrashLabel(),
		"retentionDaysAfterStop", cfg.RetentionDays(),
		"prewarmNamespace", cfg.PrewarmNamespaceOrDefault(),
		"prepullThresholdBytes", cfg.PrepullThresholdBytes,
		"defaultSnapshotClasses", cfg.SnapshotClassMapping(),
		"registryMirrors", cfg.RegistryMirrorsMapping(),
		"targetArch", cfg.EffectiveArch(),
		"accessDomain", cfg.AccessDomain,
		"accessScheme", cfg.AccessScheme,
		"accessPublicPort", cfg.AccessPublicPort,
		"accessHTTPGateway", cfg.AccessHTTPGateway.String(),
		"accessSSHGateway", cfg.AccessSSHGateway.String(),
		"accessSSHSection", cfg.AccessSSHSection,
		"accessTCPGateway", cfg.AccessTCPGateway.String(),
		"accessTCPHost", cfg.AccessTCPHost,
		"accessTCPPublicPort", cfg.AccessTCPPublicPort,
		"sshGatewayTrustedKeys", cfg.SSHGatewayTrustedKeys.String(),
		"sshGatewayTrustedKeysKind", cfg.SSHGatewayTrustedKeysKind,
		"wakeBindAddress", cfg.WakeBindAddress,
		"wakeAuthEnabled", cfg.WakeAuthToken != "",
		"wakeAuthTokenNamespaces", cfg.WakeAuthTokenNamespaces,
		"wakeScopedTokensSecretName", cfg.WakeScopedTokensSecretName,
		"wakeScopedTokensSecretNamespace", cfg.WakeScopedTokensSecretNamespace,
		"wakeRouteBackend", cfg.WakeRouteBackendEnabled(),
		"defaultIdleShutdownMinutes", cfg.DefaultIdleShutdownMinutes,
		"maxIdleShutdownMinutes", cfg.MaxIdleShutdownMinutes,
		"enableTenantNetworkPolicy", cfg.EnableTenantNetworkPolicy,
		"instanceTypeLabel", cfg.EffectiveInstanceTypeLabel(),
		"gpuResources", cfg.GPUResourcesMapping(),
		"enableRDMA", cfg.EnableRDMA,
		"diagnosticsInterval", cfg.DiagnosticsInterval.String(),
		"pingGroupRange", cfg.EffectivePingGroupRange(),
		"enableDocker", cfg.EnableDocker,
		"dockerStorageLimit", cfg.EffectiveDockerStorageLimit(),
		"enableResourceView", cfg.EnableResourceView,
		"enableKubernetesAccess", cfg.EnableKubernetesAccess,
		"allowedKubernetesServiceAccounts", cfg.AllowedKubernetesServiceAccounts,
		"kubernetesSARequiredLabel", cfg.KubernetesSARequiredLabel,
		"meteringSink", cfg.MeteringSink,
		"meteringCluster", cfg.MeteringCluster,
		"meteringPendingMax", cfg.EffectiveMeteringPendingMax(),
		"meteringLegacySegmentsMax", cfg.EffectiveMeteringLegacySegmentsMax())
	if cfg.EnableDocker && cfg.EnableTenantNetworkPolicy && len(cfg.RegistryMirrors) > 0 &&
		len(cfg.TenantNetPolAllowedInternalCIDRs) == 0 && len(cfg.TenantNetPolAllowedEgressNamespaces) == 0 {
		setupLog.Info("Detected Docker and tenant NetworkPolicy with registryMirrors but no internal egress allowlist",
			"registryMirrors", cfg.RegistryMirrorsMapping(),
			"hint", "configure allowedInternalCIDRs or allowedEgressNamespaces for in-DevBox mirror pulls")
	}
}

func resolveMeteringHMACSecret(flagVal string) string {
	if s := strings.TrimSpace(flagVal); s != "" {
		return s
	}
	return strings.TrimSpace(os.Getenv("DEVBOX_METERING_WEBHOOK_HMAC_SECRET"))
}

func buildTLSOpts(enableHTTP2 bool) []func(*tls.Config) {
	if enableHTTP2 {
		return nil
	}
	// Disable HTTP/2 by default to mitigate Stream Cancellation and Rapid Reset CVEs
	// (GHSA-qppj-fm5r-hxr3 and GHSA-4374-p667-p6c8).
	return []func(*tls.Config){
		func(c *tls.Config) {
			setupLog.Info("Disabled HTTP/2")
			c.NextProtos = []string{"http/1.1"}
		},
	}
}

func (f *managerFlags) buildWebhookServer(tlsOpts []func(*tls.Config)) (webhook.Server, bool) {
	if os.Getenv("ENABLE_WEBHOOKS") == "false" || f.webhookPort <= 0 {
		return nil, false
	}
	opts := webhook.Options{
		TLSOpts: tlsOpts,
		Port:    f.webhookPort,
	}
	if f.webhookCertPath != "" {
		setupLog.Info("Initialized webhook certificate watcher",
			"webhookCertPath", f.webhookCertPath,
			"webhookCertName", f.webhookCertName,
			"webhookCertKey", f.webhookCertKey)
		opts.CertDir = f.webhookCertPath
		opts.CertName = f.webhookCertName
		opts.KeyName = f.webhookCertKey
	}
	return webhook.NewServer(opts), true
}

func (f *managerFlags) buildMetricsOptions(tlsOpts []func(*tls.Config)) metricsserver.Options {
	opts := metricsserver.Options{
		BindAddress:   f.metricsAddr,
		SecureServing: f.secureMetrics,
		TLSOpts:       tlsOpts,
	}
	if f.secureMetrics {
		opts.FilterProvider = filters.WithAuthenticationAndAuthorization
	}
	if f.metricsCertPath != "" {
		setupLog.Info("Initialized metrics certificate watcher",
			"metricsCertPath", f.metricsCertPath,
			"metricsCertName", f.metricsCertName,
			"metricsCertKey", f.metricsCertKey)
		opts.CertDir = f.metricsCertPath
		opts.CertName = f.metricsCertName
		opts.KeyName = f.metricsCertKey
	}
	return opts
}

func registerControllers(
	ctx context.Context,
	mgr ctrl.Manager,
	cfg controller.Config,
	maxConcurrent int,
	enableWebhooks bool,
) error {
	if err := controller.RegisterFieldIndexes(ctx, mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("register field indexes: %w", err)
	}
	if err := controller.RegisterCachedDevBoxMetrics(ctx, mgr.GetCache()); err != nil {
		return fmt.Errorf("register cached DevBox metrics: %w", err)
	}

	nodeIndex := controller.NewNodeImageIndex()
	if err := nodeIndex.AttachCache(ctx, mgr.GetCache()); err != nil {
		return fmt.Errorf("attach NodeImageIndex to cache: %w", err)
	}
	sharedExec := controller.NewSharedPodExecutor(mgr.GetConfig())

	devBoxRec := &controller.DevBoxReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		Config:                  cfg,
		IdleChecker:             &controller.ExecIdleChecker{Executor: sharedExec},
		DiagnosticsChecker:      &controller.PodDiagnosticsChecker{Executor: sharedExec},
		NodeIndex:               nodeIndex,
		MaxConcurrentReconciles: maxConcurrent,
	}
	if cfg.DiagnosticsInterval > 0 {
		diagPool := &controller.DiagnosticsPool{
			Client:          mgr.GetClient(),
			Checker:         devBoxRec.DiagnosticsChecker,
			Recorder:        mgr.GetEventRecorder("devbox-diagnostics"),
			Workers:         max(16, maxConcurrent),
			OnStatusPatched: devBoxRec.RecordRVFence,
		}
		devBoxRec.DiagnosticsPool = diagPool
		if err := mgr.Add(diagPool); err != nil {
			return fmt.Errorf("register diagnostics worker pool: %w", err)
		}
	}
	meteringSink, err := buildMeteringSink(cfg, mgr)
	if err != nil {
		return fmt.Errorf("configure metering sink: %w", err)
	}
	if meteringSink != nil && meteringSink.Name() != metering.SinkNone {
		meteringDispatcher := &metering.Dispatcher{
			Client:          mgr.GetClient(),
			APIReader:       mgr.GetAPIReader(),
			Sink:            meteringSink,
			Cluster:         cfg.MeteringCluster,
			Workers:         cfg.MeteringWorkers,
			OnStatusPatched: devBoxRec.RecordRVFence,
			OnDelivery:      controller.RecordMeteringDelivery,
		}
		devBoxRec.MeteringDispatcher = meteringDispatcher
		if err := mgr.Add(meteringDispatcher); err != nil {
			return fmt.Errorf("register metering dispatcher: %w", err)
		}
	}
	if err := devBoxRec.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("create devbox controller: %w", err)
	}
	var commitTokenExchanger commitauth.Exchanger
	if cfg.EffectiveCommitPushAuthMode() == controller.CommitPushAuthModeTokenExchange {
		ex, err := commitauth.NewTokenExchanger(commitauth.ExchangeOptions{
			CredentialsFile:      cfg.CommitSystemCredentialsFile,
			CAFile:               cfg.CommitRegistryCAFile,
			AllowedInternalHosts: cfg.EffectiveAllowedInternalRegistries(),
		})
		if err != nil {
			return fmt.Errorf("configure commit token exchanger: %w", err)
		}
		commitTokenExchanger = ex
	}
	if err := (&controller.DevBoxCommitReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		Config:                  cfg,
		Flusher:                 &controller.ExecFlusher{Executor: sharedExec},
		OnDevBoxPatched:         devBoxRec.RecordRVFence,
		TokenExchanger:          commitTokenExchanger,
		MaxConcurrentReconciles: maxConcurrent,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("create devboxcommit controller: %w", err)
	}
	if err := (&controller.ImagePrewarmReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		Config:                  cfg,
		NodeIndex:               nodeIndex,
		MaxConcurrentReconciles: maxConcurrent,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("create imageprewarm controller: %w", err)
	}
	if err := (&controller.DevBoxOperationReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		Config:                  cfg,
		Flusher:                 &controller.ExecFlusher{Executor: sharedExec},
		OnDevBoxPatched:         devBoxRec.RecordRVFence,
		MaxConcurrentReconciles: maxConcurrent,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("create devboxoperation controller: %w", err)
	}
	if enableWebhooks {
		webhookOpts := webhookv1alpha1.WebhookOptions{
			AllowedImageRegistries:           cfg.AllowedImageRegistries,
			DefaultIdleShutdownMinutes:       cfg.DefaultIdleShutdownMinutes,
			MaxIdleShutdownMinutes:           cfg.MaxIdleShutdownMinutes,
			RegistrySecret:                   cfg.RegistrySecret,
			CommitPullSecret:                 cfg.CommitPullSecret,
			EnableKubernetesAccess:           cfg.EnableKubernetesAccess,
			AllowedKubernetesServiceAccounts: cfg.AllowedKubernetesServiceAccounts,
			KubernetesSARequiredLabel:        cfg.KubernetesSARequiredLabel,
		}
		if err := webhookv1alpha1.SetupDevBoxWebhookWithOptions(mgr, webhookOpts); err != nil {
			return fmt.Errorf("create DevBox webhook: %w", err)
		}
		if err := webhookv1alpha1.SetupDevBoxTemplateWebhookWithManager(mgr, webhookOpts); err != nil {
			return fmt.Errorf("create DevBoxTemplate webhook: %w", err)
		}
	}
	if cfg.WakeProxyEnabled() {
		// Credential scoping (issue #121) is fail-closed: warn loudly whenever the
		// configured credentials authorize nothing, so the migration is not silent.
		switch {
		case cfg.WakeAuthToken == "" && cfg.WakeScopedTokensSecretName == "":
			setupLog.Info(
				"WARNING: Wake proxy started without authentication; set DEVBOX_WAKE_AUTH_TOKEN or --wake-auth-token",
				"wakeBindAddress", cfg.WakeBindAddress,
			)
		case cfg.WakeAuthToken != "" && len(cfg.WakeAuthTokenNamespaces) == 0:
			setupLog.Info(
				"WARNING: Wake proxy legacy token is authorized for no namespace and every wake request will be "+
					"rejected with 403; set --wake-auth-token-namespaces to the namespaces it may wake "+
					"(\"*\" restores the previous cluster-wide behaviour) or configure "+
					"--wake-scoped-tokens-secret-name with per-namespace tokens",
				"wakeBindAddress", cfg.WakeBindAddress,
				"wakeAuthTokenConfigured", true,
				"wakeAuthTokenNamespaces", cfg.WakeAuthTokenNamespaces,
			)
		case cfg.WakeScopedTokensSecretName != "" && cfg.WakeScopedTokensSecretNamespace == "":
			setupLog.Info(
				"WARNING: Wake proxy namespace-scoped token Secret has no namespace and cannot be read, "+
					"so it authorizes nothing; set --wake-scoped-tokens-secret-namespace or DEVBOX_NAMESPACE",
				"wakeBindAddress", cfg.WakeBindAddress,
				"wakeScopedTokensSecretName", cfg.WakeScopedTokensSecretName,
			)
		}
		wakeServer := controller.NewWakeServer(
			mgr.GetClient(), mgr.GetAPIReader(), cfg.WakeBindAddress,
		)
		wakeServer.AuthToken = cfg.WakeAuthToken
		wakeServer.AuthTokenNamespaces = cfg.WakeAuthTokenNamespaces
		wakeServer.ScopedTokensSecretName = cfg.WakeScopedTokensSecretName
		wakeServer.ScopedTokensSecretNamespace = cfg.WakeScopedTokensSecretNamespace
		wakeServer.AccessDomain = cfg.AccessDomain
		if err := wakeServer.AttachCache(ctx, mgr.GetCache()); err != nil {
			return fmt.Errorf("attach wake server to cache: %w", err)
		}
		if err := mgr.Add(wakeServer); err != nil {
			return fmt.Errorf("register auto-wake server: %w", err)
		}
	}
	// +kubebuilder:scaffold:builder
	return nil
}

func main() {
	var flags managerFlags
	flags.bind(flag.CommandLine)

	zapOpts := zap.Options{Development: false}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))

	operatorConfig, err := flags.buildOperatorConfig()
	if err != nil {
		setupLog.Error(err, "Failed to load operator configuration")
		os.Exit(1)
	}
	logOperatorConfig(operatorConfig)

	tlsOpts := buildTLSOpts(flags.enableHTTP2)
	webhookServer, enableWebhooks := flags.buildWebhookServer(tlsOpts)
	metricsServerOptions := flags.buildMetricsOptions(tlsOpts)

	restCfg := ctrl.GetConfigOrDie()
	// Prefer binary Protobuf for built-in K8s types (Pods, PVCs, Nodes, Services)
	// with automatic JSON fallback for CRDs, cutting controller CPU & allocations.
	if restCfg.AcceptContentTypes == "" {
		restCfg.AcceptContentTypes = "application/vnd.kubernetes.protobuf,application/json"
	}
	if flags.kubeAPIQPS > 0 {
		restCfg.QPS = float32(flags.kubeAPIQPS)
	}
	if flags.kubeAPIBurst > 0 {
		restCfg.Burst = flags.kubeAPIBurst
	}

	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsServerOptions,
		WebhookServer:           webhookServer,
		HealthProbeBindAddress:  flags.probeAddr,
		LeaderElection:          flags.enableLeaderElection,
		LeaderElectionID:        "devbox.scclabs.dev",
		LeaderElectionNamespace: resolveLeaderElectionNamespace(),
		Cache:                   controller.ManagerCacheOptions(),
		NewCache:                controller.NewManagerCache,
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor:   controller.ManagerCacheDisableObjects(),
				Unstructured: true,
			},
		},
	})
	if err != nil {
		setupLog.Error(err, "Failed to create manager")
		os.Exit(1)
	}

	rootCtx := ctrl.SetupSignalHandler()
	if err := registerControllers(
		rootCtx, mgr, operatorConfig, flags.maxConcurrentReconciles, enableWebhooks,
	); err != nil {
		setupLog.Error(err, "Failed to register controllers and servers")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(rootCtx); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

func buildMeteringSink(cfg controller.Config, mgr ctrl.Manager) (metering.Sink, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.MeteringSink)) {
	case "", metering.SinkNone:
		return metering.NoopSink{}, nil
	case metering.SinkEvent:
		return &metering.EventSink{
			Recorder: mgr.GetEventRecorder("devbox-metering"),
		}, nil
	case metering.SinkWebhook:
		return metering.NewWebhookSink(metering.WebhookSinkConfig{
			URL:             cfg.MeteringWebhookURL,
			BearerToken:     cfg.MeteringWebhookToken,
			BearerTokenFile: cfg.MeteringWebhookTokenFile,
			HMACSecret:      cfg.MeteringWebhookHMACSecret,
			Timeout:         cfg.MeteringWebhookTimeout,
		})
	default:
		return nil, fmt.Errorf("unsupported metering sink %q", cfg.MeteringSink)
	}
}

func resolveLeaderElectionNamespace() string {
	return strings.TrimSpace(os.Getenv("DEVBOX_NAMESPACE"))
}
