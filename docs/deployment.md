# 部署与配置

## 前置条件

1. Kubernetes ≥ 1.28，节点 containerd 开启 NRI（`/var/run/nri/nri.sock`）并部署 [`scclabs/overlay-nri`](https://github.com/scclabs/overlay-nri) DaemonSet。
2. 一个 `ReadWriteOnce` 块存储 StorageClass（如 Ceph RBD、云厂商 Block CSI，或使用 [`scclabs/loop-csi`](https://github.com/scclabs/loop-csi)）。根盘**不能**使用节点本地盘，否则节点回收即数据丢失。
3. 如需在线提交或 `DevBoxOperation` `type: Snapshot` 快照克隆，配置 StorageClass 对应的 `VolumeSnapshotClass`（并在 `defaults.snapshotClassByStorageClass` 中建立映射）。
4. 如需为开发机提供内置 Docker（`spec.docker.enabled: true`），在节点部署 [`scclabs/docker-nri`](https://github.com/scclabs/docker-nri) DaemonSet 并在 Operator 开启 `docker.enabled: true`（`--enable-docker`）。
5. 如需让开发机及内置 Docker 容器（`docker run` / `compose` / `buildx`）内 `free` / `lscpu` / `iostat` / `top` / `uptime` 仅展示本 Pod（或内层 `-m` / `--cpus` 子配额）Cgroup v2 规格与归属块盘，在节点部署 [`scclabs/resview-nri`](https://github.com/scclabs/resview-nri) DaemonSet 并在 Operator 开启 `resourceView.enabled: true`（`--enable-resource-view`）。
6. 如需通过北向 SSH 网关对外暴露开发机 SSH 接入，在集群部署 [`scclabs/sshgw`](https://github.com/scclabs/sshgw)（含 `SSHGateway` / `SSHRoute` CRD 与网关实例），并在 Operator 配置 `access.sshGateway`（`--access-ssh-gateway=<ns>/<name>`；默认自动发现 `<ssh-gateway-ns>/sshgw-identity` 身份公钥 Secret，也可通过 `access.sshTrustedKeys` 显式指定）。
7. 如使用 `ImagePrewarm` 或私有镜像，准备 Registry 拉取 Secret；如使用 `DevBoxCommit` 推送，准备 docker config 推送 Secret。

## Helm 安装

```bash
helm upgrade --install devbox oci://ghcr.io/scclabs/charts/devbox \
  --namespace devbox-system --create-namespace \
  --set defaults.rootDiskStorageClass=standard-rwo
```

`defaults.rootDiskStorageClass` 必须设置（或每个 `DevBox` / `DevBoxTemplate` 显式写 `rootDisk.storageClassName`），否则根盘创建会以 `RootDiskStorageClassRequired` 失败——Operator 不会静默回退到集群默认 StorageClass。

## Helm values

| Value | 默认 | 对应参数 / 说明 |
| --- | --- | --- |
| `replicaCount` | `2` | 控制器副本数（Leader Election 生效） |
| `image.repository` / `image.tag` | `ghcr.io/scclabs/devbox` / Chart `appVersion` | 管理器镜像 |
| `init.image.repository` / `init.image.tag` | `ghcr.io/scclabs/devbox-init` / Chart `appVersion` | 注入镜像 |
| `commit.image.repository` / `commit.image.tag` | `ghcr.io/scclabs/devbox-commit` / Chart `appVersion` | 构建镜像（`repository` 置空时省略 `--devbox-commit-image` 并禁用提交） |
| `commit.allowedRepositories` | `[]` | `--commit-allowed-repositories`（允许的目标仓库前缀，支持 `{namespace}` 占位符） |
| `commit.allowLegacyProjectSecret` | `false` | `--commit-allow-legacy-project-secret`（为 `false` 时隔离构建命名空间缺 Secret 直接 fail-closed，不回退项目命名空间） |
| `commit.resources` | requests `500m/512Mi`、limits `2/2Gi` | `--commit-cpu-*` / `--commit-memory-*`（Commit 构建 Job 资源上下限） |
| `commit.scratchSizeLimit` | `"64Gi"` | `--commit-scratch-size-limit`（`/scratch` emptyDir 与临时存储上限） |
| `build.namespaceSuffix` | `-build` | `--build-namespace-suffix` |
| `retention.daysAfterStop` | `15` | `--retention-days-after-stop`，`0` 关闭 |
| `retention.reclaim` | `delete` | `--retention-reclaim`（`delete` 默认随 DevBox 删除卷；`trash` 需部署外部回收器如 `voltrash`） |
| `retention.trashLabel` | `""` | `--retention-trash-label`（`reclaim: trash` 时写入 PVC 的标签键；空则默认 `voltrash.scclabs.dev/expire-at`） |
| `prewarm.namespace` | `""` | `--prewarm-namespace`；空则 Operator 命名空间 |
| `prepull.threshold` | `20Gi` | `--prepull-threshold`，`0` 关闭 |
| `defaults.rootDiskStorageClass` | `""` | `--default-root-disk-storage-class`；**建议必填** |
| `defaults.rootDiskAccessMode` | `"ReadWriteOnce"` | `--root-disk-access-mode`（`ReadWriteOnce` / `ReadWriteOncePod`） |
| `defaults.snapshotClassByStorageClass` | `{}` | `--registry-default-snapshot-class`（按集群配置 `<storageClass>: <snapshotClass>` 映射；为空时不传递该参数） |
| `defaults.freezeCSIDrivers` | `["loop.csi.scclabs.dev"]` | `--freeze-csi-drivers`（支持在线冻结的 CSI 驱动列表；设 `[]` 关闭，设 `null` 回退二进制默认） |
| `defaults.targetArch` | `""` | `--target-arch`（OCI 镜像解析与 Commit Job 目标架构如 `amd64`/`arm64`；空则跟随管理器节点架构） |
| `defaults.pingGroupRange` | `"0 2147483647"` | `--devbox-ping-group-range`（`"0 0"` 仅 root，`"1 0"` 显式禁用，`""`/`null` 不注入） |
| `defaults.idleShutdownMinutes` | `0` | `--default-idle-shutdown-minutes`（集群默认闲置关机分钟数，`0` 关闭） |
| `defaults.maxIdleShutdownMinutes` | `0` | `--max-idle-shutdown-minutes`（集群最大允许闲置关机分钟数，`0` 不限制） |
| `defaults.allowedImageRegistries` | `[]` | `--allowed-image-registries`（允许拉取的镜像仓库域名或前缀列表，如 `["nvcr.io","ghcr.io/scclabs/"]`） |
| `defaults.allowedInternalRegistries` | `[]` | `--allowed-internal-registries`（允许解析到私网 IP 或集群内部 DNS 的内部镜像仓库模式，如 `["registry.devbox.svc:5000","*.corp.internal"]`） |
| `defaults.allowedPodLabels` | `[]` | `--allowed-pod-labels`（允许透传至工作负载 Pod 的额外 DevBox 标签键列表，如 `["kueue.x-k8s.io/queue-name"]`；保留前缀始终拒绝） |
| `defaults.instanceTypeLabel` | `""` | `--instance-type-label`（透传至 Pod 供外部 flavor-injection Webhook 读取的标签/注解键；空则默认 `workspace.scclabs.dev/instance-type`） |
| `defaults.gpuResources` | `"nvidia.com/gpu=nvidia"` | `--gpu-resources`（逗号分隔的 `resourceName[=runtimeClass]` 映射，支持多厂商 GPU/NPU） |
| `docker.enabled` | `false` | `--enable-docker`（需集群已部署 `scclabs/docker-nri`） |
| `docker.storageLimit` | `50Gi` | `--docker-storage-limit`（无状态模式单 Pod 默认内置 Docker 存储配额） |
| `docker.nodeSelector` | `""` | `--docker-node-selector`（`"k=v,..."`；仅对 `spec.docker.enabled: true` 的 Pod 追加节点选择器） |
| `resourceView.enabled` | `false` | `--enable-resource-view`（需集群已部署 `scclabs/resview-nri`） |
| `rdma.enabled` / `rdma.resources` / `rdma.allowedNetworks` | `false` / `"rdma/hca"` / `[]` | `--enable-rdma` / `--rdma-resources` / `--rdma-allowed-networks`（启用后严格仅对申请对应资源的 DevBox 授予 `IPC_LOCK` 并按白名单透传 `k8s.v1.cni.cncf.io/networks`） |
| `diagnostics.interval` | `""` | `--diagnostics-interval`（周期采样根盘水位、OOM 与 GPU 活跃状态，如 `"5m"`；空或 `"0"` 关闭） |
| `networkPolicy.tenant.enabled` | `false` | `--enable-tenant-network-policy`（为 DevBox Pod 与隔离 Commit 构建命名空间托管 `NetworkPolicy`：默认阻断 IMDS、回环、RFC 1918/CGNAT/ULA/NAT64/`0.0.0.0/8` 私网段及 K8s API Server IP，限制 DNS 仅访问 `kube-system` CoreDNS/kube-dns，Ingress 严格限定同命名空间与网关命名空间；访问内网仓库/服务需配置 `allowedInternalCIDRs`） |
| `networkPolicy.tenant.gatewayNamespaces` / `gatewayPodSelector` / `blockedCIDRs` / `allowedInternalCIDRs` | `[]` / `{}` / `[]` / `[]` | `--tenant-netpol-gateway-namespaces` / `--tenant-netpol-gateway-pod-selector` / `--tenant-netpol-blocked-cidrs` / `--tenant-netpol-allowed-internal-cidrs` |
| `networkPolicy.tenant.ciliumNodeLocalDNS.enabled` | `false` | 仅在 `networkPolicy.tenant.enabled: true` 且集群具备 `cilium.io/v2` `CiliumClusterwideNetworkPolicy` CRD 时生效；渲染仅放行带 `app.kubernetes.io/managed-by=devbox` 与 `devbox.scclabs.dev/devbox` 标签 Pod 访问本机 `host` 实体 UDP/TCP `53` 端口的策略，以兼容 Cilium + NodeLocal DNSCache（如 `169.254.25.10:53`） |
| `wake.enabled` / `wake.port` / `wake.service.port` | `false` / `8082` / `8082` | 启用 Scale-to-Zero 自动唤醒代理（`--wake-bind-address=:8082`，仅接受 `POST /wake/{namespace}/{name}`）并创建 ClusterIP Service `<fullname>-wake` |
| `wake.authTokenSecretName` / `wake.authTokenSecretKey` | `""` / `"token"` | 从操作命名空间 Secret 注入 `DEVBOX_WAKE_AUTH_TOKEN` 环境变量（不经 CLI 参数暴露）开启 Bearer Token 鉴权 |
| `wake.networkPolicy.enabled` / `allowedNamespaces` | `false` / `[]` | 渲染 `<fullname>-wake` `NetworkPolicy`，仅允许 `allowedNamespaces` 命名空间访问 `wake.port`（空列表时对 `wake.port` fail-closed） |
| `admissionPolicy.nri.enabled` / `exemptUsers` | `false` / `[]` | K8s ≥ 1.30 `ValidatingAdmissionPolicy`，禁止非控制器主体在 Pod 上注入 `overlay/docker/resview.nri.scclabs.dev/*` 注解 |
| `access.httpGateway` / `httpSection` | `""` / `""` | `--access-http-gateway` / `--access-http-section` |
| `access.tcpGateway` / `tcpSection` / `tcpHost` / `tcpPublicPort` | `""` / `""` / `""` / `0` | `--access-tcp-gateway` / `--access-tcp-section` / `--access-tcp-host` / `--access-tcp-public-port`（`tcpHost`/`tcpPublicPort` 留空时自动读取 Gateway 地址与监听器端口） |
| `access.sshGateway` / `sshSection` / `sshTrustedKeys` | `""` / `""` / `""` | `--access-ssh-gateway` / `--access-ssh-section` / `--ssh-gateway-trusted-keys`（支持 `secret/`/`configmap/` 前缀；留空自动发现 `<ssh-gateway-ns>/sshgw-identity` Secret） |
| `access.domain` / `scheme` / `publicPort` / `sshHost` | `""` / `""` / `0` / `""` | `--access-domain`（主机名 `<port>-<devbox>-<namespace>-<hash>.<domain>`）/ `--access-scheme` / `--access-public-port` / `--access-ssh-host`（空则优先取 `SSHRoute` 端点，再回退 `SSHGateway` 地址） |
| `access.gateway.create` | `false` | 由 Chart 创建 Gateway（同时门控 `access.gateway.tls.certManager` 证书渲染） |
| `access.gateway.name` / `gatewayClassName` / `port` | `devbox` / `""` / `2233` | Chart 创建的 Gateway；`create: true` 时**必须显式指定 `gatewayClassName`**（否则 Helm 渲染报错） |
| `access.gateway.tls.enabled` / `tls.secretName` | `false` / `<name>-tls` | Gateway listener TLS |
| `access.gateway.tls.certManager.enabled` / `issuerRef.{kind,name,group}` / `dnsNames` | `false` / `ClusterIssuer` + 空名 + 空组 / 由 hostname 推导 | cert-manager 证书（仅在 `access.gateway.create: true` 时渲染） |
| `webhook.enabled` / `port` / `secretName` / `failurePolicy` | `false` / `9443` / `webhook-server-cert` / `Fail` | 内置渲染 Webhook Service、`MutatingWebhookConfiguration`（`DevBox`）与 `ValidatingWebhookConfiguration`（`DevBox` + `DevBoxTemplate`） |
| `webhook.certManager.enabled` / `certificateName` / `issuerRef.{kind,name,group}` / `webhook.caBundle` | `false` / `<fullname>-serving-cert` / `Issuer` + 空名 + 空组 / `""` | cert-manager 自动注入 CA（填 `issuerRef.name` 时同时创建 `Certificate`）或手工传入 base64 `caBundle` |
| `metrics.enabled` / `metrics.service.port` | `true` / `8443` | metrics HTTPS Service |
| `metrics.serviceMonitor.*` | `enabled: false`、`interval: 30s`、`insecureSkipVerify: null`、`labels: {}` | 内置渲染 Prometheus Operator `ServiceMonitor`；`insecureSkipVerify` 为 `null` 时，若 `tlsConfig` 提供 `ca`/`caFile` 则自动设为 `false`，否则默认 `true`（生产环境配置 `bearerTokenFile` 时强烈建议提供 CA 并校验服务端证书） |
| `rbac.create` / `rbac.memberRoles` / `memberRolesNamePrefix` / `memberRoleLabels` | `true` / `false` / `""`（`<fullname>`）/ `{edit:{},view:{}}` | 控制器最小权限 ClusterRole（`networkpolicies`/HTTP/TCP/SSH 路由权限按功能按需启用）与可选用户聚合角色（默认关闭，无硬编码外部聚合标签） |
| `leaderElection.enabled` | `true` | `--leader-elect` |
| `controller.kubeAPIQPS` / `kubeAPIBurst` / `maxConcurrentReconciles` / `goMemLimit` | `50` / `100` / `10` / `""`（自动 80% 内存上限） | API 限流、单控制器并发与 Go `GOMEMLIMIT`（空值按 `resources.limits.memory` 的 80% 推导为 `MiB`/`MB`，`"off"` 关闭）；大规模集群参考 `values.yaml` 中的 1k / 10k / 100k 档位 |
| `namespaceOverride` | `""` | 运行命名空间 |
| `imagePullSecrets` | `[]` | 控制器拉取凭证 |
| `env` / `extraArgs` | `[]` | 追加环境变量和参数 |
| `resources` | limits 500m/256Mi，requests 50m/128Mi | 控制器资源（默认自动推导 `GOMEMLIMIT=204MiB`；10k 规模建议 `2/1Gi`，100k 规模建议 `4/4Gi`） |
| `nodeSelector` / `tolerations` / `affinity` | 空 | 控制器调度 |

Chart 自身不设置 `--devbox-registry-secret`。使用 `DevBoxCommit` 推送时，需要通过 `extraArgs` 传入，例如：

```yaml
extraArgs:
  - --devbox-registry-secret=devbox-push
```

该 Secret（docker config，键 `.dockerconfigjson`）需存在于项目命名空间或 `<project>-build`。

## Manager 参数

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `--metrics-bind-address` | `0` | `0` 关闭 metrics |
| `--health-probe-bind-address` | `:8081` | 健康检查 |
| `--leader-elect` | `false` | Leader Election（ID `devbox.scclabs.dev`） |
| `--metrics-secure` | `true` | metrics 使用 HTTPS 并做 authn/authz |
| `--webhook-port` | `9443`，`-1` 或 `0` 关闭 | 准入 Webhook 端口 |
| `--webhook-cert-path` / `--webhook-cert-name` / `--webhook-cert-key` | 空 / `tls.crt` / `tls.key` | Webhook 证书 |
| `--metrics-cert-path` / `--metrics-cert-name` / `--metrics-cert-key` | 空 / `tls.crt` / `tls.key` | metrics 证书 |
| `--enable-http2` | `false` | metrics 与 webhook 的 HTTP/2 |
| `--devbox-init-image` | 空 | 注入的 devbox-init 镜像 |
| `--devbox-commit-image` | 空 | 构建 Job 镜像；空则禁用提交 |
| `--devbox-registry-secret` | 空 | 推送凭证 Secret 名；同时用于 `RegistryResolver` 拉取私有基础镜像 Manifest，且在 DevBox 命名空间存在同名 Secret 时自动注入 Pod `imagePullSecrets`（禁止租户通过 `spec.volumes`/`envFrom` 挂载） |
| `--default-root-disk-storage-class` | 空 | 新根盘 PVC 的默认 StorageClass |
| `--root-disk-access-mode` | `ReadWriteOnce` | 新根盘与持久化 Docker PVC 的访问模式（`ReadWriteOnce` / `ReadWriteOncePod`） |
| `--registry-default-snapshot-class` | 空 | `storageClass=snapshotClass,...` |
| `--commit-allowed-repositories` | 空 | 逗号分隔的允许提交目标仓库前缀（支持 `{namespace}` 占位符） |
| `--commit-allow-legacy-project-secret` | `false` | 隔离构建命名空间缺失推送 Secret 时是否回退至项目命名空间（默认 `false` fail-closed） |
| `--commit-cpu-request` / `--commit-cpu-limit` | `500m` / `2` | Commit 构建 Job CPU 请求与上限 |
| `--commit-memory-request` / `--commit-memory-limit` | `512Mi` / `2Gi` | Commit 构建 Job 内存请求与上限 |
| `--commit-scratch-size-limit` | `64Gi` | Commit 构建 Job `/scratch` emptyDir 与临时存储上限 |
| `--retention-reclaim` | `delete` | 停机超期根盘回收策略：`delete`（默认，直接删除）或 `trash`（标注交由外部回收器） |
| `--retention-trash-label` | `voltrash.scclabs.dev/expire-at` | `--retention-reclaim=trash` 时写入过期 PVC 的标签键 |
| `--retention-days-after-stop` | `15` | `0` 关闭 |
| `--default-idle-shutdown-minutes` | `0` | 集群默认闲置关机分钟数，`0` 关闭 |
| `--max-idle-shutdown-minutes` | `0` | 集群最大允许闲置关机分钟数，`0` 不限制 |
| `--allowed-image-registries` | 空 | 逗号分隔的允许基础镜像仓库域名或前缀（如 `nvcr.io,ghcr.io/scclabs/`） |
| `--allowed-internal-registries` | 空 | 逗号分隔的允许解析到私网 IP / 集群内 DNS 的内部镜像仓库模式（如 `registry.devbox.svc:5000,*.corp.internal`） |
| `--allowed-pod-labels` | 空 | 逗号分隔的允许透传至工作负载 Pod 的额外 DevBox 标签键（空则仅透传 `--instance-type-label`） |
| `--instance-type-label` | `workspace.scclabs.dev/instance-type` | 透传至工作负载 Pod 供外部 flavor-injection Webhook 使用的标签/注解键 |
| `--enable-tenant-network-policy` | `false` | 为 DevBox Pod 与隔离 Commit 构建命名空间托管租户隔离 `NetworkPolicy` |
| `--tenant-netpol-gateway-namespaces` | 空 | 租户 `NetworkPolicy` 允许访问接入端口的网关命名空间列表；空则从已配置网关自动推导 |
| `--tenant-netpol-gateway-pod-selector` | 空 | 网关 Ingress 对端 Pod 标签选择器（`k=v[,k=v...]`） |
| `--tenant-netpol-blocked-cidrs` | 空 | 租户与构建命名空间 `NetworkPolicy` 额外屏蔽的 IPv4/IPv6 CIDR 列表 |
| `--tenant-netpol-allowed-internal-cidrs` | 空 | 租户与构建命名空间 `NetworkPolicy` 显式放行的内部 IPv4/IPv6 CIDR 列表（启用租户 NetworkPolicy 时访问集群内镜像仓库或私网服务必填） |
| `--gpu-resources` | `nvidia.com/gpu=nvidia` | 逗号分隔的 `resourceName[=runtimeClass]` 加速器映射 |
| `--enable-rdma` / `--rdma-resources` / `--rdma-allowed-networks` | `false` / `rdma/hca` / 空 | 开启 RDMA 支持、RDMA 扩展资源名列表及允许透传的 Multus NAD 白名单 |
| `--diagnostics-interval` | `0` | 周期性容器内诊断采样间隔（如 `5m`），`0` 关闭 |
| `--wake-bind-address` | 空 | Auto-Wake HTTP 代理监听地址（如 `:8082`），空或 `0` 关闭 |
| `--wake-auth-token` | 空 | 可选 `POST /wake` Bearer Token；为空时回退环境变量 `DEVBOX_WAKE_AUTH_TOKEN`（或 `WAKE_AUTH_TOKEN`）。Helm 通过 `Secret` 环境变量注入，切勿在参数中明文传递 |
| `--build-namespace-suffix` | `-build` | 凭证隔离命名空间后缀 |
| `--prewarm-namespace` | 空 | 回退 `DEVBOX_NAMESPACE`，再回退 `devbox-system` |
| `--prepull-threshold` | `20Gi` | `0` 关闭自动预拉取 |
| `--freeze-csi-drivers` | `loop.csi.scclabs.dev` | 支持 `consistency: Freeze` 宿主机冻结的 CSI 驱动（已移除旧默认 `loop.devbox.scclabs.dev`） |
| `--target-arch` | 空（`runtime.GOARCH`） | OCI 基础镜像 Manifest 解析与 `devbox-commit` Job 的默认目标 CPU 架构（如 `amd64`、`arm64`） |
| `--devbox-ping-group-range` | `"0 2147483647"` | DevBox Pod 的 `net.ipv4.ping_group_range` 安全 sysctl |
| `--enable-docker` | `false` | 允许创建 `spec.docker.enabled: true` 的 DevBox Pod |
| `--docker-storage-limit` | `50Gi` | 无状态模式单 Pod 默认内置 Docker 存储配额 |
| `--docker-node-selector` | 空 | `key=value,...`，仅对启用内置 Docker 的 DevBox Pod 注入 |
| `--enable-resource-view` | `false` | 为 DevBox Pod 注入 `resview.nri.scclabs.dev/enable.devbox: "true"` 与 `single-process-oom.devbox: "true"` |
| `--kube-api-qps` / `--kube-api-burst` | `50` / `100` | Kubernetes API 客户端 QPS 与 Burst 上限 |
| `--max-concurrent-reconciles` | `10` | 每个控制器的最大并发调谐 worker 数 |
| `--access-http-gateway` / `--access-http-section` / `--access-domain` | 空 | HTTP / gRPC 路由 |
| `--access-tcp-gateway` / `--access-tcp-section` | 空 | TCP 端口 `TCPRoute` 绑定网关与监听器 |
| `--access-tcp-host` / `--access-tcp-public-port` | 空 / `0` | 覆盖 `protocol: TCP` 发布的公网地址/端口；为空时自动从 TCP Gateway 状态与监听器发现 |
| `--access-scheme` / `--access-public-port` / `--access-ssh-host` | `https` / `0` / 空 | 发布地址（SSH 空时优先读取 `SSHRoute.status.parents[].endpoint`，再回退 `SSHGateway.status.addresses[0]`） |
| `--access-ssh-gateway` / `--access-ssh-section` / `--ssh-gateway-trusted-keys` | 空 | SSH 路由、监听器 `sectionName` 与网关身份公钥源（支持 `secret/<ns>/<name>`、`configmap/<ns>/<name>`、`ns/name`；留空自动发现 `<ssh-gateway-ns>/sshgw-identity`） |

另支持 controller-runtime 的 zap 参数（`--zap-log-level`、`--zap-devel` 等）。已移除废弃参数 `--commit-freeze-timeout`（在线冻结超时由底层 CSI 驱动控制）。

## 辅助二进制参数

### `devbox-init` 参数

通常由 Operator 注入，手工排障时才直接调用：

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `--install <path>` | — | 把自身拷到指定路径后退出（initContainer 用） |
| `--root` | `/mnt/.devbox-rootdisk` | Fail-Closed 校验的根盘挂载路径（若仍挂载则拒绝启动） |
| `--grace-period` | `20s` | SIGTERM 后受管命令的退出窗口 |
| `--sync`（兼容别名 `--flush`） | `false` | 执行无特权 `syncfs(2)`（不支持时回退 `sync(2)`）后退出（在线提交/快照前） |
| `--noop` | `false` | 立即退出 0（0-GPU 拉取 Pod） |
| `--hold` | `false` | 阻塞到 SIGTERM（ImagePrewarm 哨兵） |
| `--sftp-server` | `false` | 内部 stdio SFTP 子进程模式（用于非 root UID 降权执行 SFTP） |
| `--ssh-listen` | 空 | 内置 SSH 监听地址，如 `:22` |
| `--ssh-host-key` / `--ssh-authorized-keys` / `--ssh-shell` | `<ssh-dir>/…` / `<ssh-dir>/authorized_keys` / `/bin/bash` | SSH 密钥与登录 shell 配置 |
| `--ssh-allow-agent-forwarding` | `false` | 允许 SSH Agent 转发（`auth-agent-req@openssh.com`） |
| `--ssh-allow-reverse-port-forwarding` | `false` | 允许回环 SSH 反向端口转发（`tcpip-forward`） |
| `--workdir` | 空 | 生命周期钩子、主进程与 SSH/SFTP 会话的首选工作目录 |
| `--run-as-user` / `--run-as-group` / `--supplemental-groups` | 空 | 可选非 root UID / GID / 附加 GID（逗号分隔），在 Linux 上对子进程与 SSH/SFTP 降权 |
| `--post-create-cmd` / `--post-start-cmd` | 空 | JSON 字符串数组格式的生命周期钩子命令 |
| `--post-create-marker` / `--hook-timeout` | `/var/lib/devbox/.post-create-done` / `5m` | `postCreateCommand` 原子标记文件路径与单个钩子超时上限 |
| `--docker` | `false` | 校验 `docker-nri` socket 挂载并配置 `/var/run/docker.sock` 与登录 shell PATH |
| `--docker-mount` | `/run/devbox-docker` | `--docker` 启用时由 `docker-nri` 挂载的目录 |
| `--check-idle <duration>` | `0` | 检查容器内活跃度（多厂商 GPU/CPU/IO/SSH）并在 stdout 输出 JSON 后退出 |
| `--diagnostics` | `false` | 读取 tmpfs 诊断状态并结合实时加速器检测，输出 `RuntimeState` JSON 后退出 |
| `--state-path` | `$DEVBOX_STATE_DIR/state.json`（回退 `/run/devbox/state.json`） | 内存态活跃度与诊断状态文件路径（Pod 默认挂载只读 `/run/devbox` 与可写 tmpfs `/run/devbox-state`） |
| `--` | — | 其后为受管的用户命令 |

### `devbox-commit` 参数

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `--rootdisk` | `/mnt/.devbox-rootdisk` | 根盘挂载点（读取 `upper/` 与 `.meta/`，或 `disk.img`） |
| `--upper` | 空 | 指定扫描目录（快照克隆） |
| `--base-image` / `--base-digest` | 空 | 覆盖 `.meta/base-image.json` |
| `--repository` / `--tags` | 必填 | 目标仓库（不含 tag）与逗号分隔标签 |
| `--arch` | `runtime.GOARCH` | 解析多架构基础镜像 Manifest 的目标 CPU 架构（由控制器按 `--target-arch` 透传） |
| `--compression` | `zstd` | `zstd` / `zstd:chunked` / `gzip` |
| `--exclude` | 空 | 追加 glob，JSON 数组或逗号分隔 |
| `--clean-package-cache` | `true` | 剔除包缓存 |
| `--scratch-dir` | `$TMPDIR` | 暂存目录 |
| `--username` / `--password` / `--password-file` | 环境变量 / 空 / 空 | 仓库凭证，优先文件 |
| `--plain-http` | `false` | 本地测试仓库 |
| `--allow-insecure-credentials` | `false` | 允许向非回环明文 HTTP 仓库发送凭证（默认 `false` fail-closed） |
| `--author` / `--comment` | 空 | OCI config 元数据 |
| `--env` | 空 | `NAME=VALUE` 列表 |
| `--working-dir` / `--cmd` | 空 | 覆盖 OCI config |
| `--result-file` | kubelet termination message | JSON 结果文件 |
| `--dry-run` | `false` | 只生成层不推送 |
| `--upload-chunk-size` | `64Mi`（`67108864` 字节） | 分块上传与断点续传块大小（同仓库域支持跨仓库 Blob 挂载），`0` 表示单请求 |

## 启用内置 Webhook、ServiceMonitor、Auto-Wake 与 CRD 升级

- **内置准入 Webhook**：Helm Chart 已内置渲染 `<fullname>-webhook-service`、`MutatingWebhookConfiguration`（`DevBox` `CREATE`/`UPDATE`）与 `ValidatingWebhookConfiguration`（`DevBox` `CREATE`/`UPDATE`/`DELETE` 与 `DevBoxTemplate` `CREATE`/`UPDATE`），无需再手工套用 `config/webhook/manifests.yaml`：
  - **推荐（cert-manager）**：设置 `webhook.enabled=true`、`webhook.certManager.enabled=true` 与 `webhook.certManager.issuerRef.name=<issuer>`（按需填写 `issuerRef.kind` 与 `issuerRef.group`），Chart 自动创建 `Certificate` 并注入 `cert-manager.io/inject-ca-from`。若集群已提前创建证书，可省略 `issuerRef.name` 并按需指定 `webhook.certManager.certificateName` 与 `webhook.secretName`。
  - **自定义 CA**：保持 `webhook.certManager.enabled=false`，预先创建包含 `tls.crt`/`tls.key` 的 Secret（`webhook.secretName`），并通过 `webhook.caBundle` 传入 base64 编码的 PEM CA。
- **内置 Prometheus `ServiceMonitor`**：开启 `metrics.enabled=true` 与 `metrics.serviceMonitor.enabled=true` 即可渲染 `monitoring.coreos.com/v1` `ServiceMonitor`，可通过 `metrics.serviceMonitor.labels` 匹配 Prometheus 实例的 `serviceMonitorSelector`。`insecureSkipVerify` 默认为 `null`：当 `tlsConfig` 提供 `ca` 或 `caFile` 时自动切换为 `false`，否则回退 `true`；生产环境携带 `bearerTokenFile` 时强烈建议配置 CA 证书并校验证书链，避免将 Bearer Token 发送给未经校验的服务端。
- **内置 Scale-to-Zero Auto-Wake**：开启 `wake.enabled=true` 后，控制器在 `wake.port`（默认 `8082`）启动唤醒代理，Chart 同步创建 ClusterIP Service `<fullname>-wake`（端口 `wake.service.port`，默认 `8082`），供内部网关/入口调用 `POST /wake/{namespace}/{name}` 与 `GET /healthz`。生产环境建议同时配置 `wake.authTokenSecretName`（经 `DEVBOX_WAKE_AUTH_TOKEN` 环境变量注入）与 `wake.networkPolicy.enabled=true`（将 `wake.networkPolicy.allowedNamespaces` 限定为网关命名空间）。
- **CRD 升级**：Chart 把 CRD 放在 `crds/`：Helm 只在首次安装时创建，**升级不会更新，卸载也不会删除**。升级包含 CRD 变更的版本时，须先执行 `kubectl apply -f config/crd/bases/`（或 `kubectl apply --server-side -f charts/devbox/crds/`）。
- **本地部署**：

```bash
make install                                   # 安装 / 更新 CRD
make deploy IMG=<registry>/devbox:<tag>        # Kustomize 部署控制器
make helm-install HELM_EXTRA_ARGS='--set defaults.rootDiskStorageClass=standard-rwo'
```

本地运行时 `make run` 使用当前 kubeconfig，需要已安装 CRD，并显式传入 `--devbox-init-image`、`--devbox-commit-image` 与 `--default-root-disk-storage-class`。
