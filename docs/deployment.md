# 部署与配置

## 前置条件

1. Kubernetes ≥ 1.28，节点 containerd 开启 NRI（`/var/run/nri/nri.sock`）并部署 [`scclabs/overlay-nri`](https://github.com/scclabs/overlay-nri) DaemonSet。
2. 一个 `ReadWriteOnce` 块存储 StorageClass（如 Ceph RBD、云厂商 Block CSI；实验性场景可使用 [`scclabs/loop-csi`](https://github.com/scclabs/loop-csi)，不建议生产环境使用）。根盘**不能**使用节点本地盘，否则节点回收即数据丢失。
3. 如需在线提交或 `DevBoxOperation` `type: Snapshot` 快照克隆，配置 StorageClass 对应的 `VolumeSnapshotClass`（并在 `defaults.snapshotClassByStorageClass` 中建立映射）。
4. 如需为开发机提供内置 Docker（`spec.docker.enabled: true`），在节点部署 [`scclabs/docker-nri`](https://github.com/scclabs/docker-nri) DaemonSet 并在 Operator 开启 `docker.enabled: true`（`--enable-docker`）。
5. 如需让开发机及内置 Docker 容器（`docker run` / `compose` / `buildx`）内 `free` / `lscpu` / `iostat` / `top` / `uptime` 仅展示本 Pod（或内层 `-m` / `--cpus` 子配额）Cgroup v2 规格与归属块盘，在节点部署 [`scclabs/resview-nri`](https://github.com/scclabs/resview-nri) DaemonSet 并在 Operator 开启 `resourceView.enabled: true`（`--enable-resource-view`）。
6. 如需通过北向 SSH 网关对外暴露开发机 SSH 接入，在集群部署 [`scclabs/sshgw`](https://github.com/scclabs/sshgw)（含 `SSHGateway` / `SSHRoute` CRD 与网关实例），并在 Operator 配置 `access.sshGateway`（`--access-ssh-gateway=<ns>/<name>`；默认优先自动发现 `<ssh-gateway-ns>/sshgw-trusted-keys` 公钥 ConfigMap 并回退 `<ssh-gateway-ns>/sshgw-identity` Secret，也可通过 `access.sshTrustedKeys` 显式指定）。
7. 如使用 `ImagePrewarm` 或私有镜像，准备 Registry 拉取 Secret；如使用 `DevBoxCommit` 推送，准备 docker config 推送 Secret。

## Helm 安装

```bash
helm upgrade --install devbox oci://ghcr.io/scclabs/charts/devbox \
  --namespace devbox-system --create-namespace \
  --set defaults.rootDiskStorageClass=standard-rwo
```

`defaults.rootDiskStorageClass` 必须设置（或每个 `DevBox` / `DevBoxTemplate` 显式写 `rootDisk.storageClassName`），否则根盘创建会以 `RootDiskStorageClassRequired` 失败——Operator 不会静默回退到集群默认 StorageClass。包含全部依赖组件的完整生产级配置见下方 [生产环境部署示例](#生产环境部署示例)。

## Helm values

| Value | 默认 | 对应参数 / 说明 |
| --- | --- | --- |
| `replicaCount` | `2` | 控制器副本数（Leader Election 生效） |
| `image.repository` / `image.tag` | `ghcr.io/scclabs/devbox` / Chart `appVersion` | 管理器镜像 |
| `init.image.repository` / `init.image.tag` | `ghcr.io/scclabs/devbox-init` / Chart `appVersion` | 注入镜像 |
| `commit.image.repository` / `commit.image.tag` | `ghcr.io/scclabs/devbox-commit` / Chart `appVersion` | 构建镜像（`repository` 置空时省略 `--devbox-commit-image` 并禁用提交） |
| `commit.pushAuthMode` | `namespace-secret` | `--commit-push-auth-mode`（`namespace-secret` 挂载租户静态 Secret；`token-exchange` 启用控制器独立 System Robot + OCI Distribution v2 Bearer Token Exchange，签发单仓库短效 Token，Job 结束即删） |
| `commit.registrySecret` | `""` | `--devbox-registry-secret`（可选：`namespace-secret` 模式下租户命名空间中的 `kubernetes.io/dockerconfigjson` 推送凭证 Secret 名） |
| `commit.systemCredentialsSecret` | `""` | `token-exchange` 模式必填：控制器命名空间（`devbox-system`）内 `kubernetes.io/dockerconfigjson` Secret 名，只读挂载至 `/etc/devbox/commit-push/.dockerconfigjson`，密码永不离开系统命名空间 |
| `commit.registryCAConfigMap` / `registryCAConfigMapKey` | `""` / `"ca.crt"` | 可选：控制器命名空间内私有仓库 PEM CA ConfigMap 名及键名，通过 `--commit-registry-ca-file` 同时用于控制面镜像解析（含 `defaults.registryMirrors` 私有 CA 代理）、Token Exchange 与 `devbox-commit` TLS 校验 |
| `commit.pullSecret` | `""` | `--commit-pull-secret`（可选：租户命名空间中用于拉取私有基础镜像的只读 pull Secret 名，如 `imgbuild-registry-pull`，与推送凭证隔离挂载） |
| `commit.allowedRepositories` | `[]` | `--commit-allowed-repositories`（允许的目标仓库前缀，支持 `{namespace}` 占位符；`token-exchange` 模式**强制非空且所有规则必须包含 `{namespace}`**） |
| `commit.tokenExchangePublicPrefixes` | `[]` | `--commit-token-exchange-public-prefixes`（可选：允许同仓库域基础镜像在 Token Exchange 中附加只读 `:pull` scope 的公共仓库前缀，如 `["cr.example.com/public/"]`） |
| `commit.resources` | requests `500m/512Mi`、limits `2/2Gi` | `--commit-cpu-*` / `--commit-memory-*`（Commit 构建 Job 资源上下限） |
| `commit.scratchSizeLimit` | `"64Gi"` | `--commit-scratch-size-limit`（`/scratch` emptyDir 与临时存储上限） |
| `commit.optimizeResources` / `commit.optimizeScratchSizeLimit` | 空（默认 `1..4` CPU、`1Gi..4Gi` 内存、`128Gi` scratch） | `--commit-optimize-*`（当 `DevBoxCommit.spec.optimizeBaseLayers: true` 转换旧基础层时的资源与暂存盘上限覆盖） |
| `retention.daysAfterStop` | `15` | `--retention-days-after-stop`，`0` 关闭 |
| `retention.reclaim` | `delete` | `--retention-reclaim`（`delete` 默认随 DevBox 删除卷；`trash` 需部署外部回收器如 `voltrash`） |
| `retention.trashLabel` | `""` | `--retention-trash-label`（`reclaim: trash` 时写入 PVC 的标签键；空则默认 `voltrash.scclabs.dev/expire-at`） |
| `prewarm.namespace` | `""` | `--prewarm-namespace`；空则 Operator 命名空间 |
| `prewarm.auto.*` | `enabled: false`、`mirrorOnly: true`、`minSize: "5Gi"`、`maxImages: 15`、`maxConcurrency: 3`、`ttlHoursAfterComplete: 168` | `--auto-prewarm-*`（opt-in 自动 LRU 预热：公开镜像无任何 `imagePullSecrets` 且达到阈值后首次 Running 自动创建集群级 `auto-*` `ImagePrewarm`，不设 `pinImage`，超上限按 `last-used-at` LRU 淘汰） |
| `prepull.threshold` | `20Gi` | `--prepull-threshold`，`0` 关闭（建议配合镜像加速调低至 `5Gi`） |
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
| `defaults.registryMirrors` | `{}` | `--registry-mirrors`（上游公共仓库到内网拉取代理的映射，如 `docker.io: cr.example.com/proxy/docker.io`；透明作用于镜像解析、Pod/Prewarm 拉取与 `devbox commit` 基础层，带上游私有 `imagePullSecrets` 时自动跳过；配合 `commit.tokenExchangePublicPrefixes` 可在同 Harbor 触发零拷贝 cross-repo blob mount） |
| `defaults.allowedPodLabels` | `[]` | `--allowed-pod-labels`（允许透传至工作负载 Pod 的额外 DevBox 标签键列表，如 `["kueue.x-k8s.io/queue-name"]`；保留前缀始终拒绝） |
| `defaults.instanceTypeLabel` | `""` | `--instance-type-label`（透传至 Pod 供外部 flavor-injection Webhook 读取的标签/注解键；空则默认 `workspace.scclabs.dev/instance-type`） |
| `defaults.gpuResources` | `"nvidia.com/gpu=nvidia"` | `--gpu-resources`（逗号分隔的 `resourceName[=runtimeClass]` 映射，支持多厂商 GPU/NPU） |
| `docker.enabled` | `false` | `--enable-docker`（需集群已部署 `scclabs/docker-nri`） |
| `docker.storageLimit` | `50Gi` | `--docker-storage-limit`（无状态模式单 Pod 默认内置 Docker 存储配额） |
| `docker.nodeSelector` | `""` | `--docker-node-selector`（`"k=v,..."`；仅对 `spec.docker.enabled: true` 的 Pod 追加节点选择器） |
| `resourceView.enabled` | `false` | `--enable-resource-view`（需集群已部署 `scclabs/resview-nri`） |
| `kubernetesAccess.enabled` / `allowedServiceAccounts` / `saRequiredLabel` / `apiServerCIDRs` | `false` / `[]` / `""` / `[]` | `--enable-kubernetes-access` / `--allowed-kubernetes-service-accounts` / `--kubernetes-sa-required-label` / `--kubernetes-access-apiserver-cidrs`（默认关闭 fail-closed；启用后按白名单与 SA 标签放行 `spec.kubernetesAccess`，在独立 `networkPolicy.tenant.enabled` 模式下可选通过 `apiServerCIDRs` 放行 API Server 443/6443） |
| `rdma.enabled` / `rdma.resources` / `rdma.allowedNetworks` | `false` / `"rdma/hca"` / `[]` | `--enable-rdma` / `--rdma-resources` / `--rdma-allowed-networks`（启用后严格仅对申请对应资源的 DevBox 授予 `IPC_LOCK` 并按白名单透传 `k8s.v1.cni.cncf.io/networks`） |
| `diagnostics.interval` | `""` | `--diagnostics-interval`（周期采样根盘水位、OOM 与 GPU 活跃状态，如 `"5m"`；空或 `"0"` 关闭） |
| `networkPolicy.tenant.enabled` | `false` | `--enable-tenant-network-policy`（为 DevBox Pod 托管 `<name>-netpol`：默认阻断 IMDS、回环、RFC 1918/CGNAT/ULA/NAT64/`0.0.0.0/8` 私网段及 K8s API Server IP，限制 DNS 仅访问 `kube-system` CoreDNS/kube-dns，Ingress 严格限定同命名空间与网关命名空间；访问内网仓库/服务需配置 `allowedInternalCIDRs`。若租户命名空间已由外部网络隔离控制器统一管控，建议保持 `false` 避免叠加策略旁路外部白名单） |
| `networkPolicy.tenant.gatewayNamespaces` / `gatewayPodSelector` / `blockedCIDRs` / `allowedInternalCIDRs` / `allowedEgressNamespaces` / `skipNamespaceLabelKeys` | `[]` / `{}` / `[]` / `[]` / `[]` / `[]` | `--tenant-netpol-gateway-namespaces` / `--tenant-netpol-gateway-pod-selector` / `--tenant-netpol-blocked-cidrs` / `--tenant-netpol-allowed-internal-cidrs` / `--tenant-netpol-allowed-egress-namespaces` / `--tenant-netpol-skip-namespace-label-keys`（混合集群中可通过 `skipNamespaceLabelKeys` 指定已由外部网络策略接管的命名空间标签键，控制器将跳过并清理该命名空间下的受管 `<name>-netpol`，同时在 `ciliumNodeLocalDNS` 中排除这些命名空间） |
| `networkPolicy.tenant.ciliumNodeLocalDNS.enabled` | `false` | 仅在 `networkPolicy.tenant.enabled: true` 且集群具备 `cilium.io/v2` `CiliumClusterwideNetworkPolicy` CRD 时生效；渲染仅放行带 `app.kubernetes.io/managed-by=devbox` 与 `devbox.scclabs.dev/devbox` 标签 Pod 访问本机 `host` 实体 UDP/TCP `53` 端口的策略，以兼容 Cilium + NodeLocal DNSCache（如 `169.254.25.10:53`） |
| `wake.enabled` / `wake.port` / `wake.service.{create,name,port,namespace}` | `false` / `8082` / `true` / `""` / `8082` / `""` | 启用 Scale-to-Zero 自动唤醒代理（`--wake-bind-address=:8082`，`--wake-service-name` / `--wake-service-port` / `--wake-service-namespace`）并在同命名空间创建 ClusterIP Service `<fullname>-wake`（当 `service.create: false` 或 `service.namespace` 指向其他命名空间时跳过渲染本地 Service） |
| `wake.authTokenSecretName` / `wake.authTokenSecretKey` | `""` / `"token"` | 从操作命名空间 Secret 注入 `DEVBOX_WAKE_AUTH_TOKEN` 环境变量（不经 CLI 参数暴露）开启 Bearer Token 鉴权；`POST /wake/{namespace}/{name}` 与主机名自动唤醒路径均需该 token（浏览器不携带 `Authorization`，须由前置网关注入，否则自动唤醒 fail-closed 返回 `401`），且该 token 仅对 `wake.authTokenNamespaces` 列出的命名空间生效 |
| `wake.authTokenNamespaces` | `[]` | `--wake-auth-token-namespaces`：旧全局 token 被授权唤醒的命名空间列表。`["*"]` 为显式集群级；**空列表 fail-closed**（升级前仅配置 `authTokenSecretName` 的部署须显式设为 `["*"]` 或改用 scoped Secret 才继续可用） |
| `wake.scopedTokensSecretName` / `wake.scopedTokensSecretNamespace` | `""` / `""` | `--wake-scoped-tokens-secret-name` / `--wake-scoped-tokens-secret-namespace`（命名空间默认 `DEVBOX_NAMESPACE`）：按命名空间 token 的 Secret（键=命名空间，值=token），多租户推荐。与 `authTokenNamespaces` 并用时先判定按命名空间 token，未命中再判定旧全局 token，任一形式授权即放行 |
| `wake.networkPolicy.enabled` / `allowedNamespaces` / `metricsAllowedNamespaces` | `false` / `[]` / `[]` | 渲染 `<fullname>-wake` `NetworkPolicy`，仅允许 `allowedNamespaces` 命名空间访问 `wake.port`（空列表时对 `wake.port` fail-closed）；可选通过 `metricsAllowedNamespaces` 将 `:8443` 指标入站收敛至指定监控命名空间 |
| `admissionPolicy.nri.enabled` / `exemptUsers` / `exemptGroups` | `false` / `[]` / `["system:masters"]` | K8s ≥ 1.30 `ValidatingAdmissionPolicy`，禁止非豁免主体在 Pod `CREATE`/`UPDATE` 中新增、篡改或移除 `overlay/docker/resview.nri.scclabs.dev/*` 注解、篡改 `app.kubernetes.io/managed-by=devbox` 标签或在 `ephemeralContainers` 中挂载内部敏感卷（`rootdisk`/`docker-data`/`ssh-hostkey`/`devbox-init`/`devbox-state`/`kube-api-access`/`registry`/`pull-registry`/`registry-ca`）；`UPDATE` 时若既有 NRI 注解与受管标签保持不变则自动放行 |
| `access.httpGateway` / `httpSection` | `""` / `""` | `--access-http-gateway` / `--access-http-section` |
| `access.tcpGateway` / `tcpSection` / `tcpHost` / `tcpPublicPort` | `""` / `""` / `""` / `0` | `--access-tcp-gateway` / `--access-tcp-section` / `--access-tcp-host` / `--access-tcp-public-port`（`tcpHost`/`tcpPublicPort` 留空时自动读取 Gateway 地址与监听器端口） |
| `access.sshGateway` / `sshSection` / `sshTrustedKeys` | `""` / `""` / `""` | `--access-ssh-gateway` / `--access-ssh-section` / `--ssh-gateway-trusted-keys`（支持 `secret/`/`configmap/` 前缀；留空优先自动发现 `<ssh-gateway-ns>/sshgw-trusted-keys` ConfigMap，回退 `<ssh-gateway-ns>/sshgw-identity` Secret） |
| `access.domain` / `scheme` / `publicPort` / `sshHost` | `""` / `""` / `0` / `""` | `--access-domain`（主机名 `<port>-<devbox>-<namespace>-<hash>.<domain>`）/ `--access-scheme` / `--access-public-port` / `--access-ssh-host`（空则优先取 `SSHRoute` 端点，再回退 `SSHGateway` 地址） |
| `access.gateway.create` | `false` | 由 Chart 创建 Gateway（同时门控 `access.gateway.tls.certManager` 证书渲染） |
| `access.gateway.name` / `gatewayClassName` / `port` | `devbox` / `""` / `2233` | Chart 创建的 Gateway；`create: true` 时**必须显式指定 `gatewayClassName`**（否则 Helm 渲染报错） |
| `access.gateway.tls.enabled` / `tls.secretName` | `false` / `<name>-tls` | Gateway listener TLS |
| `access.gateway.tls.certManager.enabled` / `issuerRef.{kind,name,group}` / `dnsNames` | `false` / `ClusterIssuer` + 空名 + 空组 / 由 hostname 推导 | cert-manager 证书（仅在 `access.gateway.create: true` 时渲染） |
| `webhook.enabled` / `port` / `secretName` / `failurePolicy` | `false` / `9443` / `webhook-server-cert` / `Fail` | 内置渲染 Webhook Service、`MutatingWebhookConfiguration`（`DevBox`）与 `ValidatingWebhookConfiguration`（`DevBox` + `DevBoxTemplate`） |
| `webhook.certManager.enabled` / `certificateName` / `issuerRef.{kind,name,group}` / `webhook.caBundle` | `false` / `<fullname>-serving-cert` / `Issuer` + 空名 + 空组 / `""` | cert-manager 自动注入 CA（填 `issuerRef.name` 时同时创建 `Certificate`）或手工传入 base64 `caBundle` |
| `metrics.enabled` / `metrics.service.port` / `metrics.tls.secretName` | `true` / `8443` / `""` | metrics HTTPS Service；配置 `metrics.tls.secretName` 时挂载证书并传入 `--metrics-cert-path` 替换临时自签证书 |
| `metrics.serviceMonitor.*` | `enabled: false`、`interval: 30s`、`insecureSkipVerify: null`、`labels: {}` | 内置渲染 Prometheus Operator `ServiceMonitor`；`insecureSkipVerify` 为 `null` 时，若 `tlsConfig` 提供 `ca`/`caFile` 则自动设为 `false`，否则默认 `true`（生产环境配置 `bearerTokenFile` 时强烈建议提供 CA 并校验服务端证书） |
| `metering.sink` / `cluster` / `webhook.{url,timeout,secretName}` / `workers` / `pendingMax` / `legacySegmentsMax` | `none` / `""` / `""` / `5s` / `""` / `4` / `8` / `0` | `--metering-sink`（`none` / `webhook` / `event`）、`--metering-cluster`、`--metering-webhook-url` / `timeout`（`secretName` 注入 `DEVBOX_METERING_WEBHOOK_TOKEN` / `HMAC_SECRET`）、`--metering-workers`、`--metering-pending-max`、`--metering-legacy-segments-max` |
| `rbac.create` / `rbac.memberRoles` / `memberRolesNamePrefix` / `memberRoleLabels` | `true` / `false` / `""`（`<fullname>`）/ `{edit:{},view:{}}` | 控制器最小权限 ClusterRole（`networkpolicies`/HTTP/TCP/SSH 路由权限按功能按需启用）与可选用户聚合角色（默认关闭，无硬编码外部聚合标签） |
| `leaderElection.enabled` | `true` | `--leader-elect` |
| `controller.kubeAPIQPS` / `kubeAPIBurst` / `maxConcurrentReconciles` / `goMemLimit` | `50` / `100` / `10` / `""`（自动 80% 内存上限） | API 限流、单控制器并发与 Go `GOMEMLIMIT`（空值按 `resources.limits.memory` 的 80% 推导为 `MiB`/`MB`，`"off"` 关闭）；大规模集群参考 `values.yaml` 中的 1k / 10k / 100k 档位 |
| `namespaceOverride` | `""` | 运行命名空间 |
| `imagePullSecrets` | `[]` | 控制器拉取凭证 |
| `env` / `extraArgs` | `[]` | 追加环境变量和参数 |
| `resources` | limits 500m/256Mi，requests 50m/128Mi | 控制器资源（默认自动推导 `GOMEMLIMIT=204MiB`；10k 规模建议 `2/1Gi`，100k 规模建议 `4/4Gi`） |
| `nodeSelector` / `tolerations` / `affinity` | 空 | 控制器调度 |

Chart 默认采用 `commit.pushAuthMode: namespace-secret`（向后兼容独立部署），不在默认 values 中设置 `--devbox-registry-secret`。推送镜像支持两种模式：

1. **多租户平台推荐（`token-exchange` 模式）**：在 `devbox-system` 创建独立 System Robot（仅 `repository: pull, push` 权限，无 `project: create/delete` 或删除权限）的 `kubernetes.io/dockerconfigjson` Secret，业务命名空间**零常驻推送凭证**：

```yaml
commit:
  pushAuthMode: token-exchange
  systemCredentialsSecret: devbox-commit-robot
  registryCAConfigMap: harbor-ca # 可选，私有 CA 时配置
  pullSecret: imgbuild-registry-pull # 可选，租户只读基础镜像拉取 Secret
  allowedRepositories:
    - cr.example.com/{namespace}/
  tokenExchangePublicPrefixes:
    - cr.example.com/public/
```

2. **独立静态 Secret 模式（`namespace-secret`，默认）**：通过 `commit.registrySecret` 指定业务命名空间内的推送 Secret（类型 `kubernetes.io/dockerconfigjson`）：

```yaml
commit:
  pushAuthMode: namespace-secret
  registrySecret: devbox-push
```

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
| `--commit-push-auth-mode` | `namespace-secret` | `DevBoxCommit` 推送鉴权模式：`namespace-secret`（静态租户 Secret）或 `token-exchange`（OCI Distribution v2 单仓库短效 Bearer Token Exchange） |
| `--commit-system-credentials-file` | 空 | `token-exchange` 模式必填：只读挂载于系统命名空间中的 System Robot `dockerconfigjson` 文件路径（如 `/etc/devbox/commit-push/.dockerconfigjson`） |
| `--commit-registry-ca-file` | 空 | 可选：私有仓库 PEM CA 证书路径，用于 Token Exchange 与构建 Job TLS 校验 |
| `--commit-pull-secret` | 空 | 可选：租户命名空间中用于拉取私有基础镜像的只读 pull Secret 名（如 `imgbuild-registry-pull`） |
| `--commit-token-exchange-public-prefixes` | 空 | 可选：逗号分隔的同仓库域公共基础镜像前缀白名单（如 `cr.example.com/public/`），允许在 Token Exchange 中附加只读 `:pull` scope |
| `--commit-allowed-repositories` | 空 | 逗号分隔的允许提交目标仓库前缀（支持 `{namespace}` 占位符；`token-exchange` 模式下强制非空且所有规则包含 `{namespace}`） |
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
| `--registry-mirrors` | 空 | 逗号分隔的 `<upstreamHost>=<mirrorPrefix>` 映射（如 `docker.io=cr.example.com/proxy/docker.io,nvcr.io=cr.example.com/proxy/nvcr.io`）；透明作用于镜像解析、Pod/Prewarm 拉取与 `devbox commit` 基础层，带上游私有凭据时自动跳过 |
| `--allowed-pod-labels` | 空 | 逗号分隔的允许透传至工作负载 Pod 的额外 DevBox 标签键（空则仅透传 `--instance-type-label`） |
| `--instance-type-label` | `workspace.scclabs.dev/instance-type` | 透传至工作负载 Pod 供外部 flavor-injection Webhook 使用的标签/注解键 |
| `--enable-tenant-network-policy` | `false` | 为 DevBox Pod 与同命名空间 Commit 构建 Job 托管租户隔离 `NetworkPolicy` |
| `--tenant-netpol-gateway-namespaces` | 空 | 租户 `NetworkPolicy` 允许访问接入端口的网关命名空间列表；空则从已配置网关自动推导 |
| `--tenant-netpol-gateway-pod-selector` | 空 | 网关 Ingress 对端 Pod 标签选择器（`k=v[,k=v...]`） |
| `--tenant-netpol-blocked-cidrs` | 空 | 租户 `NetworkPolicy` 额外屏蔽的 IPv4/IPv6 CIDR 列表 |
| `--tenant-netpol-allowed-internal-cidrs` | 空 | 租户 `NetworkPolicy` 显式放行的内部 IPv4/IPv6 CIDR 列表（启用租户 NetworkPolicy 时访问集群内镜像仓库、内网 Docker 镜像代理或私网服务必填） |
| `--tenant-netpol-allowed-egress-namespaces` | 空 | 租户 `NetworkPolicy` 通过 `namespaceSelector` 显式放行的集群命名空间列表（如 `harbor,ingress-nginx`，Cilium 集群上访问集群内 Harbor Proxy Cache 必填） |
| `--tenant-netpol-skip-namespace-label-keys` | 空 | 逗号分隔的命名空间标签键列表；命中的命名空间跳过并清理受管 `<name>-netpol`（适配外部统一网络策略控制器） |
| `--gpu-resources` | `nvidia.com/gpu=nvidia` | 逗号分隔的 `resourceName[=runtimeClass]` 加速器映射 |
| `--enable-rdma` / `--rdma-resources` / `--rdma-allowed-networks` | `false` / `rdma/hca` / 空 | 开启 RDMA 支持、RDMA 扩展资源名列表及允许透传的 Multus NAD 白名单 |
| `--diagnostics-interval` | `0` | 周期性容器内诊断采样间隔（如 `5m`），`0` 关闭 |
| `--wake-bind-address` | 空 | Auto-Wake HTTP 代理监听地址（如 `:8082`），空或 `0` 关闭 |
| `--wake-service-name` / `--wake-service-namespace` / `--wake-service-port` | 空 / `DEVBOX_NAMESPACE` / `8082` | Auto-Wake `HTTPRoute` 后端切换指向的 Wake Service 名称、命名空间与端口 |
| `--wake-auth-token` | 空 | 可选 Bearer Token，作用于所有可触发唤醒的路由（`POST /wake` 与命中已发布主机名的自动唤醒路径；`GET /healthz` 除外）；浏览器导航不携带 `Authorization`，配置后须由前置网关注入。为空时回退环境变量 `DEVBOX_WAKE_AUTH_TOKEN`（或 `WAKE_AUTH_TOKEN`）。Helm 通过 `Secret` 环境变量注入，切勿在参数中明文传递。**该 token 仅对 `--wake-auth-token-namespaces` 列出的命名空间生效** |
| `--wake-auth-token-namespaces` | 空 | 逗号分隔的命名空间列表，限定 `--wake-auth-token` 的授权范围；`*` 为显式集群级（恢复旧行为）；空列表 fail-closed，不授权任何命名空间（唤醒请求一律 403）。主机名路径按 `lookupHost` 解析出的目标命名空间授权 |
| `--wake-scoped-tokens-secret-name` | 空 | 按命名空间 token 的 Secret 名称（`Secret.Data` 键=命名空间，值=Bearer Token）；token 只能唤醒同名键命名空间。多租户推荐，更新 Secret 后最迟 30 秒生效 |
| `--wake-scoped-tokens-secret-namespace` | 空（回退 `DEVBOX_NAMESPACE`） | 承载上述 Secret 的命名空间；为空且 `DEVBOX_NAMESPACE` 未设置时按 fail-closed 处理（不会回退 `devbox-system`） |
| `--metering-sink` / `--metering-cluster` | `none` / 空 | 计量片段外发模式（`none` / `webhook` / `event`）与外发事件携带的集群标识 |
| `--metering-webhook-url` / `--metering-webhook-timeout` / `--metering-webhook-token-file` / `--metering-webhook-hmac-secret-file` | 空 / `5s` / 空 / 空 | Webhook 计量接收地址、请求超时、Bearer Token 文件路径（亦支持环境变量 `DEVBOX_METERING_WEBHOOK_TOKEN`，不提供明文 `--metering-webhook-token` 参数）及 HMAC-SHA256 签名密钥文件路径（亦支持环境变量 `DEVBOX_METERING_WEBHOOK_HMAC_SECRET`） |
| `--metering-workers` / `--metering-pending-max` / `--metering-legacy-segments-max` | `4` / `8` / `0` | 计量异步投递并发 worker 数、`status.pendingSegments` 有界 Outbox 上限（最大 16）与迁移期废弃 `status.segments` 镜像上限 |
| `--prewarm-namespace` | 空 | 回退 `DEVBOX_NAMESPACE`，再回退 `devbox-system` |
| `--auto-prewarm-enabled` / `--auto-prewarm-mirror-only` / `--auto-prewarm-min-size` / `--auto-prewarm-max-images` / `--auto-prewarm-max-concurrency` / `--auto-prewarm-ttl-hours` / `--auto-prewarm-node-selector` / `--auto-prewarm-tolerations` | `false` / `true` / `5Gi` / `15` / `3` / `168` / 空 / 空 | 公开大镜像自动 LRU `ImagePrewarm` 策略参数（仅对无 `imagePullSecrets` 的公开镜像生效，`pinImage` 恒为 `false`） |
| `--commit-optimize-cpu-request` / `--commit-optimize-cpu-limit` / `--commit-optimize-memory-request` / `--commit-optimize-memory-limit` / `--commit-optimize-scratch-size-limit` | 空（默认 `1`/`4`/`1Gi`/`4Gi`/`128Gi`） | `DevBoxCommit.spec.optimizeBaseLayers: true` 时的构建 Job 资源上限覆盖 |
| `--prepull-threshold` | `20Gi` | `0` 关闭自动预拉取 |
| `--freeze-csi-drivers` | `loop.csi.scclabs.dev` | 支持 `consistency: Freeze` 宿主机冻结的 CSI 驱动（已移除旧默认 `loop.devbox.scclabs.dev`） |
| `--target-arch` | 空（`runtime.GOARCH`） | OCI 基础镜像 Manifest 解析与 `devbox-commit` Job 的默认目标 CPU 架构（如 `amd64`、`arm64`） |
| `--devbox-ping-group-range` | `"0 2147483647"` | DevBox Pod 的 `net.ipv4.ping_group_range` 安全 sysctl |
| `--enable-docker` | `false` | 允许创建 `spec.docker.enabled: true` 的 DevBox Pod |
| `--docker-storage-limit` | `50Gi` | 无状态模式单 Pod 默认内置 Docker 存储配额 |
| `--docker-node-selector` | 空 | `key=value,...`，仅对启用内置 Docker 的 DevBox Pod 注入 |
| `--enable-resource-view` | `false` | 为 DevBox Pod 注入 `resview.nri.scclabs.dev/enable.devbox: "true"`、`scope.devbox: "pod"` 与 `single-process-oom.devbox: "true"` |
| `--enable-tenant-network-policy` / `--tenant-netpol-allowed-internal-cidrs` / `--tenant-netpol-allowed-egress-namespaces` / `--tenant-netpol-blocked-cidrs` / `--tenant-netpol-skip-namespace-label-keys` | `false` / 空 / 空 / 空 / 空 | 为 DevBox 与 `DevBoxCommit` 构建 Job 托管租户隔离 `NetworkPolicy`，支持显式放行内网 CIDR、集群内目标命名空间（如 Cilium 下 Harbor/Ingress）与按命名空间标签跳过托管 |
| `--enable-kubernetes-access` / `--allowed-kubernetes-service-accounts` / `--kubernetes-sa-required-label` / `--kubernetes-access-apiserver-cidrs` | `false` / 空 / 空 / 空 | 按需启用 `spec.kubernetesAccess`（短效 Projected SA Token + 只读 `/run/devbox-state/kubeconfig`），限定允许的 SA 名称白名单、必需 `key=value` 标签及可选独立 tenant NetworkPolicy 的 API Server CIDR |
| `--kube-api-qps` / `--kube-api-burst` | `50` / `100` | Kubernetes API 客户端 QPS 与 Burst 上限 |
| `--max-concurrent-reconciles` | `10` | 每个控制器的最大并发调谐 worker 数 |
| `--access-http-gateway` / `--access-http-section` / `--access-domain` | 空 | HTTP / gRPC 路由 |
| `--access-tcp-gateway` / `--access-tcp-section` | 空 | TCP 端口 `TCPRoute` 绑定网关与监听器 |
| `--access-tcp-host` / `--access-tcp-public-port` | 空 / `0` | 覆盖 `protocol: TCP` 发布的公网地址/端口；为空时自动从 TCP Gateway 状态与监听器发现 |
| `--access-scheme` / `--access-public-port` / `--access-ssh-host` | `https` / `0` / 空 | 发布地址（SSH 空时优先读取 `SSHRoute.status.parents[].endpoint`，再回退 `SSHGateway.status.addresses[0]`） |
| `--access-ssh-gateway` / `--access-ssh-section` / `--ssh-gateway-trusted-keys` | 空 | SSH 路由、监听器 `sectionName` 与网关身份公钥源（支持 `secret/<ns>/<name>`、`configmap/<ns>/<name>`、`ns/name`；留空优先自动发现 `<ssh-gateway-ns>/sshgw-trusted-keys` ConfigMap，回退 `<ssh-gateway-ns>/sshgw-identity` Secret） |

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
| `--ssh-allow-local-port-forwarding` | `true` | 允许回环 SSH 本地端口转发（`direct-tcpip`，`ssh -L`） |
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
| `--base-image` / `--base-digest` / `--require-explicit-base` | 空 / 空 / `false` | 覆盖 `.meta/base-image.json`；启用 `--require-explicit-base` 时禁止回退盘内元数据文件 |
| `--repository` / `--tags` | 必填 | 目标仓库（不含 tag）与逗号分隔标签 |
| `--arch` | `runtime.GOARCH` | 解析多架构基础镜像 Manifest 的目标 CPU 架构（由控制器按 `--target-arch` 透传） |
| `--compression` | `auto` | `auto` / `zstd` / `zstd:chunked` / `gzip`（`auto` 遇 Docker Schema 2 基础镜像自动选 `gzip`，OCI 基础镜像选 `zstd`；启用 `--optimize-base` 时升级为 `zstd:chunked`） |
| `--optimize-base` | `false` | 将 Docker Schema 2 底座升级为 OCI 1.0，并将 `>= 64 MiB` 且未分块的旧基础层流式转换为 `zstd:chunked` |
| `--exclude` | 空 | 追加 glob，JSON 数组或逗号分隔 |
| `--clean-package-cache` | `true` | 剔除包缓存 |
| `--scratch-dir` | `$TMPDIR` | 暂存目录 |
| `--username` / `--password` / `--password-file` | 环境变量 / 空 / 空 | 仓库凭证，优先文件 |
| `--base-docker-config` | 空 | 可选：专用于拉取基础镜像的只读 `config.json` 路径，将拉取凭证与推送凭证隔离 |
| `--registry-ca-file` | 空 | 可选：追加至系统信任根的私有仓库 PEM CA 证书路径 |
| `--allowed-internal-registries` | 空 | 逗号分隔的允许访问的内部/私网镜像仓库主机模式（SSRF 白名单） |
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
- **内置 Scale-to-Zero Auto-Wake**：开启 `wake.enabled=true` 后，控制器在 `wake.port`（默认 `8082`）启动唤醒代理，Chart 同步创建 ClusterIP Service `<fullname>-wake`（端口 `wake.service.port`，默认 `8082`），供内部网关/入口调用 `POST /wake/{namespace}/{name}` 与 `GET /healthz`。生产环境建议同时配置唤醒凭证（`wake.authTokenSecretName` + `wake.authTokenNamespaces`，或按命名空间 token 的 `wake.scopedTokensSecretName`）与 `wake.networkPolicy.enabled=true`（将 `wake.networkPolicy.allowedNamespaces` 限定为网关命名空间）。**唤醒凭证按命名空间授权**（issue #121）：旧全局 token 须经 `wake.authTokenNamespaces` 显式授权（空列表 fail-closed，升级须设 `["*"]` 才保持旧行为），多租户请改用 `wake.scopedTokensSecretName` 提供每命名空间 token；未授权返回 403、凭证无效返回 401，且均不泄露目标 DevBox 是否存在。详见 [docs/security.md](./security.md#auto-wake-鉴权与授权作用域issue-121)。
- **Auto-Wake 主机名的浏览器自动唤醒需要网关注入凭据**：DevBox 非就绪时网关会把已发布主机名的路由后端切到 `<fullname>-wake`，该路径与 `POST /wake` 共用同一道门禁（先按 IP 限流、再认证 `Authorization: Bearer`、最后按该主机解析出的目标命名空间授权），凭据不符即 `401`、凭据无权唤醒该命名空间即 `403`，两者都不唤醒实例。浏览器导航、`fetch`/XHR 与 WebSocket 握手都不会自动携带 `Authorization`，因此同时开启 `wake.authTokenSecretName` 与 `spec.access.autoWake` 时，**必须由前置网关在转发至唤醒服务的请求上注入 `Authorization: Bearer <token>`**（网关注入/`ext_authz`，做法与 `sshgw.autoWake.authTokenSecretName` 相同）；否则浏览器自动唤醒会 fail-closed 退化为 `401`，此时应改为不配置 token（用 `wake.networkPolicy` 收敛入站作为补偿控制），或仅经网关/CLI 显式 `POST /wake/{namespace}/{name}` 触发唤醒。`GET /healthz` 不受影响，始终免鉴权。
- **CRD 升级**：Chart 把 CRD 放在 `crds/`：Helm 只在首次安装时创建，**升级不会更新，卸载也不会删除**。升级包含 CRD 变更的版本时，须先执行 `kubectl apply -f config/crd/bases/`（或 `kubectl apply --server-side -f charts/devbox/crds/`）。
- **本地部署**：

```bash
make install                                   # 安装 / 更新 CRD
make deploy IMG=<registry>/devbox:<tag>        # Kustomize 部署控制器
make helm-install HELM_EXTRA_ARGS='--set defaults.rootDiskStorageClass=standard-rwo'
```

本地运行时 `make run` 使用当前 kubeconfig，需要已安装 CRD，并显式传入 `--devbox-init-image`、`--devbox-commit-image` 与 `--default-root-disk-storage-class`。

- **Kustomize 路径的可选 RBAC 按需启用**：`config/default` 只授予 Manager 核心权限与 `metrics` 授权角色（对齐 Helm 默认 `metrics.enabled: true`），租户 NetworkPolicy、HTTP/gRPC、TCP、SSH 路由的集群级写权限改为按特性提供，需在自有 overlay 的 `components:` 中显式声明：

  | 组件 | 对应 Manager 参数 / Helm 门控 |
  | --- | --- |
  | `config/rbac/optional/tenant-netpol` | `--enable-tenant-network-policy` / `networkPolicy.tenant.enabled` |
  | `config/rbac/optional/kubernetes-access` | `--enable-kubernetes-access` / `kubernetesAccess.enabled` |
  | `config/rbac/optional/http-gateway` | `--access-http-gateway` / `access.httpGateway` |
  | `config/rbac/optional/tcp-gateway` | `--access-tcp-gateway` / `access.tcpGateway` |
  | `config/rbac/optional/ssh-gateway` | `--access-ssh-gateway` / `access.sshGateway` |
  | `config/rbac/optional/metrics` | `metrics.enabled`（`config/default` 已默认包含，`--metrics-secure=false` 时可移除） |

  升级后若 Manager 以上述参数启动却未启用对应组件，相关调谐（NetworkPolicy / Route 创建）会因 `Forbidden` 失败并在事件中报错；过渡期可改用 `kustomize build config/rbac-all` 一次性取回升级前的完整权限集。`kustomize build config/default` 与 `helm template charts/devbox` 的集群级三元组现已逐条等价（各 92 条，双向差集为空）。

## 生产环境部署示例

以下配置整理自开发集群全栈验证环境（已脱敏域名、IP 与私有镜像标签，并按生产基线调整副本数与告警策略），展示 `devbox` 与其宿主机 NRI 插件、存储后端、北向 SSH/HTTP 网关及可选回收器的完整协同部署方式。

> **说明**：所有示例中的域名（`dev.example.com` / `ssh.dev.example.com` / `cr.example.com`）、LoadBalancer VIP（`203.0.113.10`）、内网白名单 CIDR（`10.96.0.100/32` 等）、StorageClass / VolumeSnapshotClass 名称与 `ClusterIssuer` 名称均需按实际集群环境替换；生产环境建议在 `helm upgrade --install` 时通过 `--version <chart-version>` 固定各组件 Chart 版本并保持默认 `pullPolicy: IfNotPresent`。

### 组件总览与推荐部署顺序

| 顺序 | 组件 | 命名空间 | 必选/可选 | Chart / 资源 | 作用 |
| --- | --- | --- | --- | --- | --- |
| 1 | `overlay-nri` | `kube-system` | **必选** | `oci://ghcr.io/scclabs/charts/overlay-nri` | 宿主机无特权 OverlayFS 根盘组装 |
| 2 | `docker-nri` | `kube-system` | 可选 | `oci://ghcr.io/scclabs/charts/docker-nri` | Pod 级平级容器沙箱（内置 Docker / Buildx / Compose） |
| 3 | `resview-nri` | `kube-system` | 可选 | `oci://ghcr.io/scclabs/charts/resview-nri` | 容器级 `/proc` 与 `/sys` 资源视图虚拟化 |
| 4 | `loop-csi` | `loop-csi-system` | 可选（**实验性**，不建议生产使用） | `oci://ghcr.io/scclabs/charts/loop-csi` | 无块存储 CSI 时基于共享文件系统提供稀疏 ext4 块盘与在线冻结快照 |
| 5 | `voltrash` | `voltrash-system` | 可选 | `oci://ghcr.io/scclabs/charts/voltrash` | PV 回收站（仅当 `devbox` 开启 `retention.reclaim: trash` 时需要） |
| 6 | `sshgw` + `SSHGateway` | `sshgw-system` | 可选 | `oci://ghcr.io/scclabs/charts/sshgw` | 北向 SSH 网关、会话审计、限流防爆破与 Scale-to-Zero Auto-Wake |
| 7 | HTTP/gRPC `Gateway` | `gateway-system` | 可选 | Gateway API `Gateway`（示例使用 `agentgateway` + `gateway-authz`） | 北向 HTTPS / gRPC 入口与按端口鉴权 |
| 8 | `devbox` | `devbox-system` | **必选** | `oci://ghcr.io/scclabs/charts/devbox` | DevBox Operator（含 Webhook、NRI VAP、租户 NetworkPolicy、Auto-Wake、Metrics） |

### 1. 宿主机 NRI 插件（`kube-system`）

确保工作节点 containerd 已开启 NRI（`/var/run/nri/nri.sock`）。

#### 1.1 `overlay-nri`（必选）

默认配置即可直接用于生产；NRI 注解防注入策略由下方 `devbox` 的 `admissionPolicy.nri.enabled: true` 统一托管（涵盖 `overlay`/`docker`/`resview` 三个前缀）：

```bash
helm upgrade --install overlay-nri oci://ghcr.io/scclabs/charts/overlay-nri \
  --namespace kube-system
```

#### 1.2 `docker-nri`（可选：内置 Docker）

```yaml
# docker-nri-values.yaml
audit:
  enabled: true
lifecycle:
  defaultIdleTimeout: 15m
  defaultLazyStart: true
  maintenanceInterval: 15s
  watchdogMaxRestarts: 5
  watchdogWindow: 5m
logging:
  dockerdLogMaxBytes: 10485760
  dockerdLogTailBytes: 262144
  format: json
  level: info
metrics:
  enabled: true
  port: 9090
  serviceMonitor:
    enabled: true
    interval: 15s
policy:
  allowedHostDevices:
    - /dev/net/tun
    - /dev/fuse
  # 禁止内层 docker 容器反向绑定 DevBox 运行时元数据与原始根盘挂载点
  forbiddenBindPrefixes:
    - /run/devbox
    - /run/devbox-ssh
    - /mnt/.devbox-rootdisk
storage:
  buildkitGCEnabled: true
  defaultLimit: 50Gi
  maxLimit: 200Gi
# 与下方 devbox defaults.registryMirrors 对齐的多上游透明镜像代理（覆盖 docker pull/run/compose/build/buildx）
daemon:
  registryMirrors:
    docker.io: cr.example.com/proxy/docker.io
    nvcr.io: cr.example.com/proxy/nvcr.io
    ghcr.io: cr.example.com/proxy/ghcr.io
    quay.io: cr.example.com/proxy/quay.io
  registryMirrorFallback: true # 纯离线环境可设为 false 快速失败
# 若内网镜像代理使用私有 CA，取消注释配置对应仓库 CA：
# registryCerts:
#   cr.example.com:
#     ca.crt: |
#       -----BEGIN CERTIFICATE-----
#       ...
#       -----END CERTIFICATE-----
```

```bash
helm upgrade --install docker-nri oci://ghcr.io/scclabs/charts/docker-nri \
  --namespace kube-system \
  -f docker-nri-values.yaml
```

#### 1.3 `resview-nri`（可选：Pod 级资源视图虚拟化）

```yaml
# resview-nri-values.yaml
blockDevices:
  # 允许将 DevBox 根盘与持久化 Docker 块盘透出到 Pod 级块设备视图并优先展示
  allowHostRootMounts:
    - /mnt/.devbox-rootdisk
    - /mnt/.devbox-docker
  priorityMounts:
    - /mnt/.devbox-rootdisk
    - /mnt/.devbox-docker
policy:
  # 推荐按需开启模式：将 FUSE 资源视图影响范围收敛至显式 opt-in 的工作负载（由下方 devbox
  # 开启 resourceView.enabled: true 自动注入 enable 与 single-process-oom 注解）；
  # 若集群内还有其他命名空间的非 DevBox 工作负载需要虚拟化视图，可按需配置 includeNamespaces。
  defaultEnabled: false
  defaultScope: pod
  includeNamespaces: []
```

```bash
helm upgrade --install resview-nri oci://ghcr.io/scclabs/charts/resview-nri \
  --namespace kube-system \
  -f resview-nri-values.yaml
```

### 2. 存储后端与可选回收器

#### 2.1 `loop-csi`（可选，实验性：共享文件系统块存储后端）

> **警告（实验性）**：`loop-csi` 当前为**实验性组件，不建议在生产环境使用**。生产环境请优先使用原生块存储 CSI（如 Ceph RBD、VAST Block 或云厂商块存储 CSI）。

仅当非生产/验证集群部分节点只有 GPFS / NFS / CephFS 等共享并行文件系统、没有原生块存储 CSI 时，可参考以下配置部署 `loop-csi` 提供 `readOnlyMode: raw` 块盘与宿主机侧 `FIFREEZE`/`FITHAW` 在线快照：

```yaml
# loop-csi-values.yaml
controller:
  replicas: 2
  pdb:
    enabled: true
    minAvailable: 1
  nodeSelector:
    node-role.kubernetes.io/scale: "true" # 替换为挂载共享文件系统的节点标签
node:
  nodeSelector:
    node-role.kubernetes.io/scale: "true"
enableTopology: true
storageCapacity: true
volumeAttributesClass:
  enabled: false
pools:
  - name: gpfs
    path: /mnt/shared-fs/loop-csi # 宿主机上已挂载的共享文件系统目录
storageClasses:
  - name: devbox-loop-gpfs
    pool: gpfs
    directIO: "off"
    readOnlyMode: raw # DevBox 在线/离线 Commit 只读挂载必需
    trimOnUnmount: true
    volumeBindingMode: Immediate
  - name: shared-loop-gpfs
    pool: gpfs
    directIO: "off"
    trimOnUnmount: true
    volumeBindingMode: Immediate
  - name: shared-loop-gpfs-wffc
    pool: gpfs
    directIO: "off"
    trimOnUnmount: true
    volumeBindingMode: WaitForFirstConsumer
snapshotClasses:
  - name: loop-csi-snapclass
    allowLiveCopy: false
    deletionPolicy: Delete
    strategy: auto
  - name: loop-csi-live-snapclass
    allowLiveCopy: true # 支持 DevBox 运行中在线快照/Commit
    deletionPolicy: Delete
    strategy: auto
metrics:
  enabled: true
  port: 9809
  serviceMonitor:
    enabled: true
    interval: 30s
```

```bash
helm upgrade --install loop-csi oci://ghcr.io/scclabs/charts/loop-csi \
  --namespace loop-csi-system --create-namespace \
  -f loop-csi-values.yaml
```

#### 2.2 `voltrash`（可选：停机超期卷回收站）

当 `devbox` 配置 `retention.reclaim: trash` 时部署，用于将过期释放的 PV 移入回收站缓冲期后再彻底清理：

```yaml
# voltrash-values.yaml
allowPurge: true
defaultRetention: 168h # 7 天回收站保留期
expiringSoonThreshold: 24h
maxRetention: 720h # 最长保留 30 天
pauseExpiry: false
metrics:
  prometheusRule:
    enabled: true
  serviceMonitor:
    enabled: true
```

```bash
helm upgrade --install voltrash oci://ghcr.io/scclabs/charts/voltrash \
  --namespace voltrash-system --create-namespace \
  -f voltrash-values.yaml
```

### 3. 北向接入网关（SSH + HTTP/gRPC）与 Auto-Wake 凭证

#### 3.1 准备 Auto-Wake 共享 Token Secret

开启 Scale-to-Zero Auto-Wake 时，在 `devbox-system` 与 `sshgw-system` 创建同名、同值的 Bearer Token Secret（示例键名 `token`）：

```bash
WAKE_TOKEN="$(openssl rand -hex 32)"
kubectl create namespace devbox-system --dry-run=client -o yaml | kubectl apply -f -
kubectl create namespace sshgw-system --dry-run=client -o yaml | kubectl apply -f -

kubectl create secret generic devbox-wake-token \
  --namespace devbox-system \
  --from-literal=token="${WAKE_TOKEN}" \
  --dry-run=client -o yaml | kubectl apply -f -

kubectl create secret generic devbox-wake-token \
  --namespace sshgw-system \
  --from-literal=token="${WAKE_TOKEN}" \
  --dry-run=client -o yaml | kubectl apply -f -
```

> **作用域（issue #121）**：该 token 只对 `wake.authTokenNamespaces`（等价 `--wake-auth-token-namespaces`）列出的命名空间有效。**升级须显式授权**：原部署仅设置了 `authTokenSecretName` 而未设置 `authTokenNamespaces` 时，唤醒请求将全部返回 403；设 `wake.authTokenNamespaces: ["*"]` 恢复旧集群级行为，或按下方改为列出租户命名空间。

多租户集群（token 只能唤醒本命名空间的 DevBox，支持轮换）：

```bash
kubectl create secret generic devbox-wake-scoped-tokens \
  --namespace devbox-system \
  --from-literal=team-a="$(openssl rand -hex 32)" \
  --from-literal=team-b="$(openssl rand -hex 32)" \
  --dry-run=client -o yaml | kubectl apply -f -
```

```yaml
wake:
  enabled: true
  scopedTokensSecretName: devbox-wake-scoped-tokens
  scopedTokensSecretNamespace: devbox-system # 省略则回退 DEVBOX_NAMESPACE
```

每个键（`team-a`、`team-b`）是一个命名空间，其值是该命名空间允许的唤醒 Bearer Token；网关按租户注入对应 token。更新 Secret 后最迟 30 秒（TTL 过期后的首个请求）生效，无需重启控制器。注意网关自身（如 `SSHGateway.spec.autoWake.authTokenSecretName`）持有的仍是单一 token，会以其自身身份唤醒目标命名空间，因此该 token 对应的命名空间需被授权（或为该网关独享一个 token）。

#### 3.2 `sshgw` 与 `SSHGateway`（可选：北向 SSH 网关）

1. 安装 `sshgw` 控制器：

```yaml
# sshgw-values.yaml
gatewayClass:
  create: true
prometheus:
  enabled: true
  gatewayMonitor:
    enabled: true
rbac:
  helpers:
    enabled: true
```

```bash
helm upgrade --install sshgw oci://ghcr.io/scclabs/charts/sshgw \
  --namespace sshgw-system --create-namespace \
  -f sshgw-values.yaml
```

2. 创建审计存储 PVC 与 `SSHGateway` 实例（对接 `devbox-wake` 实现 SSH 连接自动唤醒，并通过 MetalLB `allow-shared-ip` 与 HTTP 网关共享同一入口 VIP）：

```yaml
# sshgw-main.yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: sshgw-main-audit
  namespace: sshgw-system
spec:
  accessModes:
    - ReadWriteOnce
  storageClassName: block-nvme # 替换为集群 RWO StorageClass（多副本共享审计卷时可改用 RWX）
  resources:
    requests:
      storage: 10Gi
---
apiVersion: sshgw.scclabs.dev/v1alpha1
kind: SSHGateway
metadata:
  name: main
  namespace: sshgw-system
spec:
  gatewayClassName: sshgw
  replicas: 2 # 生产建议 ≥ 2；若使用 RWO 审计 PVC 则设为 1 或切换为 RWX StorageClass
  scaleProfile: Standard
  externalHost: ssh.dev.example.com
  serviceType: LoadBalancer
  loadBalancerIP: 203.0.113.10
  externalTrafficPolicy: Cluster
  serviceAnnotations:
    metallb.universe.tf/address-pool: default
    metallb.universe.tf/allow-shared-ip: devbox-shared-ip
  listeners:
    - name: ssh
      port: 2222
      protocol: SSH
      allowedRoutes:
        namespaces:
          from: All
  bannerText: |
    Authorized access only.
  idleTimeout: 15m
  upstreamDialTimeout: 10s
  terminationGracePeriodSeconds: 300
  logLevel: info
  rateLimit:
    enabled: true
    maxConnections: 20
    maxTrackedIPs: 8192
    window: 1m
  failToBan:
    enabled: true
    maxFailures: 5
    banDuration: 60m
    logOnly: false # 初期灰度可先设为 true 观察误封情况
  audit:
    enabled: true
    format: asciicast
    emptyDirSizeLimit: 256Mi
    maxSessionSize: 16Mi
    persistentVolumeClaimName: sshgw-main-audit
    usernameAsSubdir: true
  autoWake:
    enabled: true
    url: http://devbox-wake.devbox-system.svc:8082
    authTokenSecretName: devbox-wake-token
    authTokenSecretKey: token
    timeout: 150s
  metrics:
    enabled: true
    port: 9000
```

```bash
kubectl apply -f sshgw-main.yaml
```

#### 3.3 HTTP/gRPC 共享网关（可选：`gateway-system/shared`）

以下示例使用 Gateway API（`gatewayClassName: agentgateway`，可按需替换为 Envoy Gateway / Cilium / Istio 等任意支持 Gateway API 的控制器），通过 `AgentgatewayParameters` 与 `SSHGateway` 共享同一 MetalLB IP（HTTPS `2233` 端口与 SSH `2222` 端口互不冲突），并可选通过 `AgentgatewayPolicy` 对接 `scclabs/gateway-authz` 提供 Fail-Closed 的按端口 Basic/Bearer 鉴权。请预先在 `gateway-system` 准备覆盖 `*.dev.example.com` 的 TLS Secret `shared-tls`（如通过 cert-manager DNS-01 签发）：

```yaml
# shared-http-gateway.yaml
apiVersion: v1
kind: Namespace
metadata:
  name: gateway-system
---
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayParameters
metadata:
  name: shared-http-gw
  namespace: gateway-system
spec:
  service:
    metadata:
      annotations:
        metallb.universe.tf/address-pool: default
        metallb.universe.tf/allow-shared-ip: devbox-shared-ip
        metallb.universe.tf/loadBalancerIPs: 203.0.113.10
    spec:
      externalTrafficPolicy: Cluster
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: shared
  namespace: gateway-system
spec:
  gatewayClassName: agentgateway
  infrastructure:
    parametersRef:
      group: agentgateway.dev
      kind: AgentgatewayParameters
      name: shared-http-gw
  listeners:
    - name: https
      hostname: "*.dev.example.com"
      port: 2233
      protocol: HTTPS
      allowedRoutes:
        namespaces:
          from: All
      tls:
        mode: Terminate
        certificateRefs:
          - group: ""
            kind: Secret
            name: shared-tls
---
# 可选：接入 gateway-authz 执行按端口 Basic/Bearer 外部鉴权（FailClosed）
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata:
  name: shared-gateway-authz
  namespace: gateway-system
spec:
  targetRefs:
    - group: gateway.networking.k8s.io
      kind: Gateway
      name: shared
  traffic:
    extAuth:
      backendRef:
        group: ""
        kind: Service
        name: gateway-authz
        port: 8080
      failureMode: FailClosed
      cache:
        key:
          - request.host
          - source.address
          - '"authorization" in request.headers ? request.headers["authorization"] : ""'
          - '"x-api-key" in request.headers ? request.headers["x-api-key"] : ""'
        maxEntries: 4096
        ttl: 5s
      http:
        addRequestHeaders:
          x-client-ip: source.address
          x-forwarded-host: request.host
        allowedRequestHeaders:
          - authorization
          - x-api-key
        allowedResponseHeaders:
          - x-auth-user
          - x-auth-key-id
          - x-auth-namespace
          - x-auth-route
```

```bash
kubectl apply -f shared-http-gateway.yaml
```

> [!NOTE]
> 若开启 `wake.authTokenSecretName` 或 `wake.scopedTokensSecretName` 以启用浏览器主机名直连自动唤醒，前置网关需仅在路由指向 `WakeServer` 时注入唤醒令牌（或在业务 `HTTPRoute` 上剥离网关令牌），避免网关唤醒令牌透传至运行中的租户应用容器。

### 4. DevBox Operator（`devbox-system`）

将上述组件接入 `devbox` Operator，同时启用准入 Webhook（cert-manager 自动签发证书）、NRI 注解防注入 `ValidatingAdmissionPolicy`、租户隔离 `NetworkPolicy`（兼容 Cilium + NodeLocal DNSCache）、Scale-to-Zero Auto-Wake 与 Prometheus `ServiceMonitor`：

```yaml
# devbox-values.yaml
replicaCount: 2

access:
  domain: dev.example.com
  httpGateway: gateway-system/shared
  httpSection: https
  scheme: https
  publicPort: 2233
  sshGateway: sshgw-system/main
  sshSection: ssh
  sshTrustedKeys: "" # 留空自动发现 sshgw-system 下的网关身份公钥并同步轮换

admissionPolicy:
  nri:
    enabled: true # K8s >= 1.30：阻止非控制器主体伪造 overlay/docker/resview NRI 注解

defaults:
  rootDiskStorageClass: block-nvme
  snapshotClassByStorageClass:
    block-nvme: csi-rbdplugin-snapclass
    block-vast-cs: vast-snapshot-cs
    # 仅启用实验性 loop-csi 时取消注释（不建议生产使用）
    # devbox-loop-gpfs: loop-csi-live-snapclass
  allowedInternalRegistries:
    - cr.example.com
    - cr.example.com:7443
  # 与上方 docker-nri daemon.registryMirrors 对齐，加速 DevBox 基础镜像、Prewarm 与 Commit 基础层
  registryMirrors:
    docker.io: cr.example.com/proxy/docker.io
    nvcr.io: cr.example.com/proxy/nvcr.io
    ghcr.io: cr.example.com/proxy/ghcr.io
    quay.io: cr.example.com/proxy/quay.io
  maxIdleShutdownMinutes: 1440 # 最长允许 24 小时无操作后自动关机

diagnostics:
  interval: 30s # 超大规模集群（数千台以上）可按需调大至 2m~5m

docker:
  enabled: true
  storageLimit: 50Gi

# 开启后为 DevBox Pod 注入 resview.nri.scclabs.dev/enable.devbox 与 single-process-oom.devbox
# （即使 resview-nri 开启全局模式，也建议保持此处为 true 以保留单进程 OOM 保护）
resourceView:
  enabled: true

retention:
  daysAfterStop: 15
  reclaim: delete # 启用 voltrash 回收站时改为 trash

networkPolicy:
  tenant:
    enabled: true
    # 启用租户 NetworkPolicy 后，放行集群内镜像仓库、内网 Docker 镜像代理（docker-nri 共享 Pod NetNS）或私网服务
    allowedInternalCIDRs:
      - 10.96.0.100/32
    allowedEgressNamespaces:
      - harbor
      - ingress-nginx
    ciliumNodeLocalDNS:
      enabled: true # Cilium + NodeLocal DNSCache 集群需开启，非 Cilium 集群保持 false

wake:
  enabled: true
  authTokenSecretName: devbox-wake-token
  # 旧全局 token 的授权范围（issue #121）：列出允许该 token 唤醒的租户 DevBox 命名空间
  # （而非网关命名空间），空列表 fail-closed 会让所有唤醒请求返回 403；
  # 若需共享网关 token 唤醒全部租户命名空间，请显式设为 ["*"]。
  authTokenNamespaces:
    - team-a
    - team-b
  # 多租户推荐：改用按命名空间 token 的 Secret（键=命名空间，值=token），并移除上面的全局 token。
  # scopedTokensSecretName: devbox-wake-scoped-tokens
  # scopedTokensSecretNamespace: devbox-system
  networkPolicy:
    enabled: true
    allowedNamespaces:
      - gateway-system
      - sshgw-system

webhook:
  enabled: true
  certManager:
    enabled: true
    issuerRef:
      kind: ClusterIssuer
      name: selfsigned-cluster-issuer

metrics:
  enabled: true
  serviceMonitor:
    enabled: true

# 若改用 namespace-secret 模式推送镜像，可配置 commit.registrySecret 指定项目命名空间中的 dockerconfigjson Secret 名称：
# commit:
#   pushAuthMode: namespace-secret
#   registrySecret: devbox-registry-push
```

```bash
helm upgrade --install devbox oci://ghcr.io/scclabs/charts/devbox \
  --namespace devbox-system --create-namespace \
  -f devbox-values.yaml
```

### 5. 部署后核验

```bash
# 1. 校验控制器与依赖组件 Pod 就绪
kubectl get pods -n devbox-system
kubectl get ds -n kube-system -l 'app.kubernetes.io/name in (overlay-nri,docker-nri,resview-nri)'
kubectl get pods -n sshgw-system
kubectl get pods -n gateway-system

# 2. 校验 Webhook 证书、NRI ValidatingAdmissionPolicy 与 Cilium NodeLocalDNS 策略
kubectl get certificate,networkpolicy,servicemonitor -n devbox-system
kubectl get validatingadmissionpolicy devbox-nri-annotations
kubectl get ciliumclusterwidenetworkpolicy devbox-cilium-nodelocaldns

# 3. 校验北向 Gateway 与 SSHGateway 状态为 Programmed / Ready
kubectl get gateway shared -n gateway-system
kubectl get sshgateway main -n sshgw-system
```

