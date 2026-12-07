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
	"os"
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
	"github.com/scclabs/devbox/internal/controller"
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
	// VolumeSnapshot is the only external type the commit controller writes.
	utilruntime.Must(snapshotv1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var webhookPort int
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var initImage string
	var commitImage string
	var registrySecret string
	var defaultRootDiskStorageClass string
	var snapshotClassMapping string
	var retentionReclaim string
	var retentionDaysAfterStop int
	var buildNamespaceSuffix string
	var prewarmNamespace string
	var prepullThreshold string
	var commitFreezeTimeout time.Duration
	var freezeCSIDrivers string
	var accessDomain string
	var accessScheme string
	var accessPublicPort int
	var accessSSHHost string
	var accessHTTPGateway string
	var accessHTTPSection string
	var accessSSHGateway string
	var sshGatewayTrustedKeys string
	var accessTCPGateway string
	var accessTCPSection string
	var wakeBindAddress string
	var defaultIdleShutdownMinutes int
	var maxIdleShutdownMinutes int
	var allowedImageRegistries string
	var enableTenantNetworkPolicy bool
	var gpuResources string
	var enableRDMA bool
	var rdmaResources string
	var diagnosticsInterval time.Duration
	var pingGroupRange string
	var enableDocker bool
	var dockerStorageLimit string
	var dockerNodeSelector string
	var enableResourceView bool
	var rootDiskAccessMode string
	var commitAllowedRepositories string
	var commitCPURequest string
	var commitCPULimit string
	var commitMemoryRequest string
	var commitMemoryLimit string
	var commitScratchSizeLimit string
	var kubeAPIQPS float64
	var kubeAPIBurst int
	var maxConcurrentReconciles int
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "Port the webhook server listens on. "+
		"Defaults to 9443. Set -1 to disable the webhook server.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.StringVar(&initImage, "devbox-init-image", "",
		"Fully qualified reference of the devbox-init helper image injected into DevBox pods.")
	flag.StringVar(&defaultRootDiskStorageClass, "default-root-disk-storage-class", "",
		"Default RWO block StorageClass applied to newly created DevBox root disk claims "+
			"when spec.rootDisk.storageClassName is omitted.")
	flag.StringVar(&snapshotClassMapping, "registry-default-snapshot-class", "",
		"Default VolumeSnapshotClass per root disk StorageClass, formatted as "+
			"storageClass=snapshotClass[,storageClass=snapshotClass...].")
	flag.StringVar(&commitImage, "devbox-commit-image", "",
		"Fully qualified reference of the devbox-commit image that DevBoxCommit build Jobs run.")
	flag.StringVar(&registrySecret, "devbox-registry-secret", "",
		"Name of a docker config secret in the build namespace used to push committed images.")
	flag.StringVar(&retentionReclaim, "retention-reclaim", controller.ReclaimTrash,
		"What happens to a root disk whose DevBox sat out its retention window: "+
			"trash hands it to the voltrash recycler, delete removes it at once.")
	flag.IntVar(&retentionDaysAfterStop, "retention-days-after-stop", int(controller.DefaultRetentionDays),
		"Number of days a stopped DevBox is retained before automatic release. 0 disables automatic release.")
	flag.StringVar(&buildNamespaceSuffix, "build-namespace-suffix", controller.BuildNamespaceSuffixDefault,
		"Suffix of the per-project namespace that holds the copied push credential, "+
			"e.g. -build. Empty keeps the credential in the project namespace.")
	flag.StringVar(&prewarmNamespace, "prewarm-namespace", "",
		"Namespace where ImagePrewarm zero-GPU Pods run. Defaults to DEVBOX_NAMESPACE or devbox-system.")
	flag.StringVar(&prepullThreshold, "prepull-threshold", controller.DefaultPrepullThreshold,
		"Minimum base image manifest size that triggers automatic two-phase GPU-free pre-pulling "+
			"(e.g. 20Gi). Set to 0 to disable automatic pre-pulling.")
	flag.DurationVar(&commitFreezeTimeout, "commit-freeze-timeout", controller.DefaultCommitFreezeTimeout,
		"Deprecated no-op flag kept for compatibility; host-side snapshot freeze is now owned by the CSI driver.")
	flag.StringVar(&freezeCSIDrivers, "freeze-csi-drivers", controller.DefaultFreezeCSIDriversFlag,
		"Comma-separated CSI driver names whose ext4 root disks support host-side filesystem freeze around online snapshots.")
	flag.StringVar(&accessHTTPGateway, "access-http-gateway", "",
		"Gateway API Gateway, as <namespace>/<name>, that DevBox HTTP and gRPC access ports attach to. "+
			"When set the operator owns one HTTPRoute or GRPCRoute per port and publishes its URL in "+
			"status.endpoints. Empty leaves HTTP routing to another component.")
	flag.StringVar(&accessHTTPSection, "access-http-section", "",
		"Listener (sectionName) on --access-http-gateway the routes bind to. Empty binds to every listener.")
	flag.StringVar(&accessSSHGateway, "access-ssh-gateway", "",
		"sshgw SSHGateway, as <namespace>/<name>, that DevBox SSH attaches to. When set the operator "+
			"owns one SSHRoute per DevBox with SSH enabled. Empty leaves SSH routing to another component.")
	flag.StringVar(&sshGatewayTrustedKeys, "ssh-gateway-trusted-keys", "",
		"ConfigMap, as <namespace>/<name>, whose authorized_keys entry holds the public keys the SSH "+
			"gateway logs in to DevBoxes with. They are added to every DevBox's authorized_keys file.")
	flag.StringVar(&accessDomain, "access-domain", "",
		"Public DNS suffix of route hostnames, <port>-<devbox>-<namespace>.<domain> "+
			"(for example dev.example.com). Required with --access-http-gateway.")
	flag.StringVar(&accessScheme, "access-scheme", controller.DefaultAccessScheme,
		"URL scheme for published HTTP endpoints: https or http (which also switches gRPC to grpc).")
	flag.IntVar(&accessPublicPort, "access-public-port", 0,
		"External port used in published endpoint URLs. 0 omits the port for the scheme default.")
	flag.StringVar(&accessSSHHost, "access-ssh-host", "",
		"Public SSH gateway address, optionally with port (for example gw.example.com:2222), "+
			"published in status.endpoints.ssh. Empty uses the first address the SSHGateway reports.")
	flag.StringVar(&accessTCPGateway, "access-tcp-gateway", "",
		"Gateway API Gateway, as <namespace>/<name>, that DevBox protocol=TCP ports attach to "+
			"via TCPRoute. Empty disables operator-managed TCP routing.")
	flag.StringVar(&accessTCPSection, "access-tcp-section", "",
		"Listener (sectionName) on --access-tcp-gateway that TCPRoutes bind to. "+
			"Empty binds to every compatible listener.")
	flag.StringVar(&wakeBindAddress, "wake-bind-address", "",
		"HTTP listen address for the DevBox auto-wake proxy (e.g. :8090). "+
			"Empty or 0 disables the wake proxy.")
	flag.IntVar(&defaultIdleShutdownMinutes, "default-idle-shutdown-minutes", 0,
		"Cluster-wide default idle shutdown threshold in minutes when "+
			"spec.lifecycle.idleShutdownMinutes is omitted. 0 disables.")
	flag.IntVar(&maxIdleShutdownMinutes, "max-idle-shutdown-minutes", 0,
		"Cluster-wide maximum allowed spec.lifecycle.idleShutdownMinutes. 0 disables the cap.")
	flag.StringVar(&allowedImageRegistries, "allowed-image-registries", "",
		"Optional comma-separated allowed registry hosts or repository prefixes for DevBox "+
			"base images (e.g. nvcr.io,ghcr.io/scclabs/). Empty permits any registry.")
	flag.BoolVar(&enableTenantNetworkPolicy, "enable-tenant-network-policy", false,
		"Manage a tenant isolation NetworkPolicy for each DevBox workload Pod.")
	flag.StringVar(&gpuResources, "gpu-resources", controller.DefaultGPUResourcesFlag,
		"Comma-separated GPU/accelerator resource to RuntimeClass mappings "+
			"(resourceName[=runtimeClass], e.g. nvidia.com/gpu=nvidia,amd.com/gpu).")
	flag.BoolVar(&enableRDMA, "enable-rdma", false,
		"Enable RDMA support for DevBoxes requesting configured --rdma-resources.")
	flag.StringVar(&rdmaResources, "rdma-resources", controller.DefaultRDMAResourcesFlag,
		"Comma-separated extended Kubernetes resource names treated as RDMA devices.")
	flag.DurationVar(&diagnosticsInterval, "diagnostics-interval", 0,
		"Interval for periodic in-container runtime diagnostics sampling (e.g. 5m). "+
			"0 disables periodic diagnostics.")
	flag.StringVar(&pingGroupRange, "devbox-ping-group-range", controller.DefaultPingGroupRange,
		"Inclusive GID range (\"<min> <max>\") set on DevBox pods via the net.ipv4.ping_group_range safe sysctl "+
			"so ping works without CAP_NET_RAW. Narrow to \"0 0\" for root-only ping, \"1 0\" to explicitly "+
			"disable ICMP echo sockets, or empty to omit injecting the sysctl.")
	flag.BoolVar(&enableDocker, "enable-docker", false,
		"Allow DevBoxes with spec.docker.enabled=true to opt into the host-side docker-nri NRI daemon.")
	flag.StringVar(&dockerStorageLimit, "docker-storage-limit", controller.DefaultDockerStorageLimit,
		"Per-DevBox writable Docker container and image storage limit advertised to docker-nri (e.g. 50Gi).")
	flag.StringVar(&dockerNodeSelector, "docker-node-selector", "",
		"Optional node selector (key=value[,key=value...]) merged onto Docker-enabled DevBox pods "+
			"during staged docker-nri rollout.")
	flag.BoolVar(&enableResourceView, "enable-resource-view", false,
		"Opt DevBox pods into host-side resview-nri for container-scoped free/lscpu/iostat resource views.")
	flag.StringVar(&rootDiskAccessMode, "root-disk-access-mode", string(corev1.ReadWriteOnce),
		"PVC access mode for newly created DevBox root disk and persistent Docker claims: ReadWriteOnce or ReadWriteOncePod.")
	flag.StringVar(&commitAllowedRepositories, "commit-allowed-repositories", "",
		"Optional comma-separated allowed destination repository prefixes for DevBoxCommit "+
			"(supports {namespace}, e.g. cr.example.com/{namespace}/). Empty permits any valid repository.")
	flag.StringVar(&commitCPURequest, "commit-cpu-request", controller.DefaultCommitCPURequest,
		"CPU request for DevBoxCommit build Job containers.")
	flag.StringVar(&commitCPULimit, "commit-cpu-limit", controller.DefaultCommitCPULimit,
		"CPU limit for DevBoxCommit build Job containers.")
	flag.StringVar(&commitMemoryRequest, "commit-memory-request", controller.DefaultCommitMemoryRequest,
		"Memory request for DevBoxCommit build Job containers.")
	flag.StringVar(&commitMemoryLimit, "commit-memory-limit", controller.DefaultCommitMemoryLimit,
		"Memory limit for DevBoxCommit build Job containers.")
	flag.StringVar(&commitScratchSizeLimit, "commit-scratch-size-limit", controller.DefaultCommitScratchSizeLimit,
		"Size limit for the DevBoxCommit build Job /scratch emptyDir and ephemeral-storage limit.")
	flag.Float64Var(&kubeAPIQPS, "kube-api-qps", 50,
		"Maximum sustained QPS for the Kubernetes API client.")
	flag.IntVar(&kubeAPIBurst, "kube-api-burst", 100,
		"Maximum burst for the Kubernetes API client.")
	flag.IntVar(&maxConcurrentReconciles, "max-concurrent-reconciles", controller.DefaultMaxConcurrentReconciles,
		"Maximum number of concurrent reconciles per controller worker pool.")
	opts := zap.Options{
		Development: false,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	snapshotClasses, err := controller.ParseSnapshotClassMapping(snapshotClassMapping)
	if err != nil {
		setupLog.Error(err, "Failed to parse --registry-default-snapshot-class")
		os.Exit(1)
	}
	prepullThresholdBytes, err := controller.ParsePrepullThreshold(prepullThreshold)
	if err != nil {
		setupLog.Error(err, "Failed to parse --prepull-threshold")
		os.Exit(1)
	}
	var gatewayRefs [4]types.NamespacedName
	for i, ref := range []struct{ flag, value string }{
		{"--access-http-gateway", accessHTTPGateway},
		{"--access-ssh-gateway", accessSSHGateway},
		{"--ssh-gateway-trusted-keys", sshGatewayTrustedKeys},
		{"--access-tcp-gateway", accessTCPGateway},
	} {
		parsed, parseErr := controller.ParseObjectRef(ref.value)
		if parseErr != nil {
			setupLog.Error(parseErr, "Failed to parse "+ref.flag)
			os.Exit(1)
		}
		gatewayRefs[i] = parsed
	}
	parsedPingGroupRange, err := controller.ParsePingGroupRange(pingGroupRange)
	if err != nil {
		setupLog.Error(err, "Failed to parse --devbox-ping-group-range")
		os.Exit(1)
	}
	parsedDockerNodeSelector, err := controller.ParseNodeSelector(dockerNodeSelector)
	if err != nil {
		setupLog.Error(err, "Failed to parse --docker-node-selector")
		os.Exit(1)
	}
	parsedGPUResources, err := controller.ParseGPUResources(gpuResources)
	if err != nil {
		setupLog.Error(err, "Failed to parse --gpu-resources")
		os.Exit(1)
	}
	retentionDays := int32(retentionDaysAfterStop)
	operatorConfig := controller.Config{
		InitImage:                   initImage,
		CommitImage:                 commitImage,
		RegistrySecret:              registrySecret,
		DefaultRootDiskStorageClass: defaultRootDiskStorageClass,
		DefaultSnapshotClasses:      snapshotClasses,
		RetentionReclaim:            retentionReclaim,
		RetentionDaysAfterStop:      &retentionDays,
		BuildNamespaceSuffix:        buildNamespaceSuffix,
		PrewarmNamespace:            prewarmNamespace,
		PrepullThresholdBytes:       prepullThresholdBytes,
		CommitFreezeTimeout:         commitFreezeTimeout,
		FreezeCSIDrivers:            controller.ParseCSIDriverList(freezeCSIDrivers),
		AccessDomain:                accessDomain,
		AccessScheme:                accessScheme,
		AccessPublicPort:            accessPublicPort,
		AccessSSHHost:               accessSSHHost,
		AccessHTTPGateway:           gatewayRefs[0],
		AccessHTTPSection:           accessHTTPSection,
		AccessSSHGateway:            gatewayRefs[1],
		SSHGatewayTrustedKeys:       gatewayRefs[2],
		AccessTCPGateway:            gatewayRefs[3],
		AccessTCPSection:            accessTCPSection,
		WakeBindAddress:             wakeBindAddress,
		DefaultIdleShutdownMinutes:  int32(defaultIdleShutdownMinutes),
		MaxIdleShutdownMinutes:      int32(maxIdleShutdownMinutes),
		AllowedImageRegistries:      controller.ParseStringList(allowedImageRegistries),
		EnableTenantNetworkPolicy:   enableTenantNetworkPolicy,
		GPUResources:                parsedGPUResources,
		EnableRDMA:                  enableRDMA,
		RDMAResources:               controller.ParseResourceNameList(rdmaResources),
		DiagnosticsInterval:         diagnosticsInterval,
		PingGroupRange:              &parsedPingGroupRange,
		EnableDocker:                enableDocker,
		DockerStorageLimit:          dockerStorageLimit,
		DockerNodeSelector:          parsedDockerNodeSelector,
		EnableResourceView:          enableResourceView,
		RootDiskAccessMode:          corev1.PersistentVolumeAccessMode(rootDiskAccessMode),
		CommitAllowedRepositories:   controller.ParseStringList(commitAllowedRepositories),
		CommitCPURequest:            commitCPURequest,
		CommitCPULimit:              commitCPULimit,
		CommitMemoryRequest:         commitMemoryRequest,
		CommitMemoryLimit:           commitMemoryLimit,
		CommitScratchSizeLimit:      commitScratchSizeLimit,
	}
	if err := operatorConfig.Validate(); err != nil {
		setupLog.Error(err, "Invalid operator configuration")
		os.Exit(1)
	}
	setupLog.Info("Loaded operator configuration",
		"initImage", operatorConfig.InitImage,
		"commitImage", operatorConfig.CommitImage,
		"defaultRootDiskStorageClass", operatorConfig.DefaultRootDiskStorageClass,
		"retentionDaysAfterStop", operatorConfig.RetentionDays(),
		"prewarmNamespace", operatorConfig.PrewarmNamespaceOrDefault(),
		"prepullThresholdBytes", operatorConfig.PrepullThresholdBytes,
		"defaultSnapshotClasses", operatorConfig.SnapshotClassMapping(),
		"commitFreezeTimeout", operatorConfig.CommitFreezeWindow().String(),
		"accessDomain", operatorConfig.AccessDomain,
		"accessScheme", operatorConfig.AccessScheme,
		"accessPublicPort", operatorConfig.AccessPublicPort,
		"accessHTTPGateway", operatorConfig.AccessHTTPGateway.String(),
		"accessSSHGateway", operatorConfig.AccessSSHGateway.String(),
		"accessTCPGateway", operatorConfig.AccessTCPGateway.String(),
		"sshGatewayTrustedKeys", operatorConfig.SSHGatewayTrustedKeys.String(),
		"wakeBindAddress", operatorConfig.WakeBindAddress,
		"defaultIdleShutdownMinutes", operatorConfig.DefaultIdleShutdownMinutes,
		"maxIdleShutdownMinutes", operatorConfig.MaxIdleShutdownMinutes,
		"enableTenantNetworkPolicy", operatorConfig.EnableTenantNetworkPolicy,
		"gpuResources", operatorConfig.GPUResourcesMapping(),
		"enableRDMA", operatorConfig.EnableRDMA,
		"diagnosticsInterval", operatorConfig.DiagnosticsInterval.String(),
		"pingGroupRange", operatorConfig.EffectivePingGroupRange(),
		"enableDocker", operatorConfig.EnableDocker,
		"dockerStorageLimit", operatorConfig.EffectiveDockerStorageLimit(),
		"enableResourceView", operatorConfig.EnableResourceView)

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	enableWebhooks := os.Getenv("ENABLE_WEBHOOKS") != "false" && webhookPort > 0
	var webhookServer webhook.Server
	if enableWebhooks {
		// Initial webhook TLS options
		webhookTLSOpts := tlsOpts
		webhookServerOptions := webhook.Options{
			TLSOpts: webhookTLSOpts,
			Port:    webhookPort,
		}

		if len(webhookCertPath) > 0 {
			setupLog.Info("Initializing webhook certificate watcher using provided certificates",
				"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

			webhookServerOptions.CertDir = webhookCertPath
			webhookServerOptions.CertName = webhookCertName
			webhookServerOptions.KeyName = webhookCertKey
		}

		webhookServer = webhook.NewServer(webhookServerOptions)
	}

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	restCfg := ctrl.GetConfigOrDie()
	if kubeAPIQPS > 0 {
		restCfg.QPS = float32(kubeAPIQPS)
	}
	if kubeAPIBurst > 0 {
		restCfg.Burst = kubeAPIBurst
	}

	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "devbox.scclabs.dev",
		Cache:                  controller.ManagerCacheOptions(),
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: controller.ManagerCacheDisableObjects(),
			},
		},
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	if err := controller.RegisterFieldIndexes(context.Background(), mgr.GetFieldIndexer()); err != nil {
		setupLog.Error(err, "Failed to register field indexes")
		os.Exit(1)
	}
	controller.RegisterDevBoxMetrics(mgr.GetClient())

	if err := (&controller.DevBoxReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		Config:                  operatorConfig,
		IdleChecker:             &controller.ExecIdleChecker{Config: mgr.GetConfig()},
		DiagnosticsChecker:      &controller.PodDiagnosticsChecker{Config: mgr.GetConfig()},
		MaxConcurrentReconciles: maxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "devbox")
		os.Exit(1)
	}
	if err := (&controller.DevBoxCommitReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		Config:                  operatorConfig,
		Flusher:                 &controller.ExecFlusher{Config: mgr.GetConfig()},
		MaxConcurrentReconciles: maxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "devboxcommit")
		os.Exit(1)
	}
	// nolint:goconst
	if enableWebhooks {
		if err := webhookv1alpha1.SetupDevBoxWebhookWithOptions(mgr, webhookv1alpha1.DevBoxWebhookOptions{
			AllowedImageRegistries:     operatorConfig.AllowedImageRegistries,
			DefaultIdleShutdownMinutes: operatorConfig.DefaultIdleShutdownMinutes,
			MaxIdleShutdownMinutes:     operatorConfig.MaxIdleShutdownMinutes,
		}); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "DevBox")
			os.Exit(1)
		}
	}
	if err := (&controller.ImagePrewarmReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		Config:                  operatorConfig,
		MaxConcurrentReconciles: maxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "imageprewarm")
		os.Exit(1)
	}
	if err := (&controller.DevBoxOperationReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		Config:                  operatorConfig,
		Flusher:                 &controller.ExecFlusher{Config: mgr.GetConfig()},
		MaxConcurrentReconciles: maxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "devboxoperation")
		os.Exit(1)
	}
	if operatorConfig.WakeProxyEnabled() {
		wakeServer := controller.NewWakeServer(
			mgr.GetClient(), mgr.GetAPIReader(), operatorConfig.WakeBindAddress,
		)
		if err := mgr.Add(wakeServer); err != nil {
			setupLog.Error(err, "Failed to register auto-wake server",
				"wakeBindAddress", operatorConfig.WakeBindAddress)
			os.Exit(1)
		}
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}
