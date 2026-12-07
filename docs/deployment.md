# 部署与配置

## 前置条件

1. Kubernetes ≥ 1.28，节点 containerd 开启 NRI（`/var/run/nri/nri.sock`）并部署 [`scclabs/overlay-nri`](https://github.com/scclabs/overlay-nri) DaemonSet。
2. 一个 `ReadWriteOnce` 块存储 StorageClass（如 Ceph RBD `block-nvme`、VAST Block `block-vast-cs`；或使用 [`scclabs/loop-csi`](https://github.com/scclabs/loop-csi)）。根盘**不能**使用节点本地盘，否则节点回收即数据丢失。
3. 如需在线提交或 `DevBoxOperation` `type: Snapshot` 快照克隆，配置 StorageClass 对应的 `VolumeSnapshotClass`（如 `csi-rbdplugin-snapclass`、`vast-snapshot-cs`）。
4. 如需为开发机提供内置 Docker（`spec.docker.enabled: true`），在节点部署 [`scclabs/docker-nri`](https://github.com/scclabs/docker-nri) DaemonSet 并在 Operator 开启 `docker.enabled: true`（`--enable-docker`）。
5. 如需让开发机内 `free` / `lscpu` / `iostat` / `top` / `uptime` 仅展示本 Pod Cgroup v2 配额与归属块盘，在节点部署 [`scclabs/resview-nri`](https://github.com/scclabs/resview-nri) DaemonSet 并在 Operator 开启 `resourceView.enabled: true`（`--enable-resource-view`）。
6. 如使用 `ImagePrewarm` 或私有镜像，准备 Registry 拉取 Secret；如使用 `DevBoxCommit` 推送，准备 docker config 推送 Secret。

## Helm 安装

```bash
helm upgrade --install devbox oci://ghcr.io/scclabs/charts/devbox \
  --version 0.9.0 \
  --namespace devbox-system --create-namespace \
  --set defaults.rootDiskStorageClass=block-nvme
```

`defaults.rootDiskStorageClass` 必须设置（或每个 `DevBox` / `DevBoxTemplate` 显式写 `rootDisk.storageClassName`），否则根盘创建会以 `RootDiskStorageClassRequired` 失败——Operator 不会静默回退到集群默认 StorageClass。

## Helm values

| Value | 默认 | 对应参数 / 说明 |
| --- | --- | --- |
| `replicaCount` | `2` | 控制器副本数（Leader Election 生效） |
| `image.repository` / `image.tag` | `ghcr.io/scclabs/devbox` / Chart `appVersion` | 管理器镜像 |
| `init.image.repository` / `init.image.tag` | `ghcr.io/scclabs/devbox-init` / Chart `appVersion` | 注入镜像 |
| `commit.image.repository` / `commit.image.tag` | `ghcr.io/scclabs/devbox-commit` / Chart `appVersion` | 构建镜像 |
| `commit.allowedRepositories` | `[]` | `--commit-allowed-repositories`（允许的目标仓库前缀，支持 `{namespace}` 占位符） |
| `commit.resources` | requests `500m/512Mi`、limits `2/2Gi` | `--commit-cpu-*` / `--commit-memory-*`（Commit 构建 Job 资源上下限） |
| `commit.scratchSizeLimit` | `"64Gi"` | `--commit-scratch-size-limit`（`/scratch` emptyDir 与临时存储上限） |
| `build.namespaceSuffix` | `-build` | `--build-namespace-suffix` |
| `retention.daysAfterStop` | `15` | `--retention-days-after-stop`，`0` 关闭 |
| `retention.reclaim` | `trash` | `--retention-reclaim`（`trash` / `delete`） |
| `prewarm.namespace` | `""` | `--prewarm-namespace`；空则 Operator 命名空间 |
| `prepull.threshold` | `20Gi` | `--prepull-threshold`，`0` 关闭 |
| `defaults.rootDiskStorageClass` | `""` | `--default-root-disk-storage-class`；**建议必填** |
| `defaults.rootDiskAccessMode` | `"ReadWriteOnce"` | `--root-disk-access-mode`（`ReadWriteOnce` / `ReadWriteOncePod`） |
| `defaults.snapshotClassByStorageClass` | `block-nvme: csi-rbdplugin-snapclass`、`block-vast-cs: vast-snapshot-cs` | `--registry-default-snapshot-class` |
| `defaults.freezeCSIDrivers` | `loop.csi.scclabs.dev`、`loop.devbox.scclabs.dev` | `--freeze-csi-drivers` |
| `defaults.pingGroupRange` | `"0 2147483647"` | `--devbox-ping-group-range`（`"0 0"` 仅 root，`"1 0"` 显式禁用，`""`/`null` 不注入） |
| `defaults.idleShutdownMinutes` | `0` | `--default-idle-shutdown-minutes`（集群默认闲置关机分钟数，`0` 关闭） |
| `defaults.maxIdleShutdownMinutes` | `0` | `--max-idle-shutdown-minutes`（集群最大允许闲置关机分钟数，`0` 不限制） |
| `defaults.allowedImageRegistries` | `[]` | `--allowed-image-registries`（允许拉取的镜像仓库域名或前缀列表，如 `["nvcr.io","ghcr.io/scclabs/"]`） |
| `defaults.gpuResources` | `"nvidia.com/gpu=nvidia"` | `--gpu-resources`（逗号分隔的 `resourceName[=runtimeClass]` 映射，支持多厂商 GPU/NPU） |
| `docker.enabled` | `false` | `--enable-docker`（需集群已部署 `scclabs/docker-nri`） |
| `docker.storageLimit` | `50Gi` | `--docker-storage-limit`（无状态模式单 Pod 默认内置 Docker 存储配额） |
| `docker.nodeSelector` | `""` | `--docker-node-selector`（`"k=v,..."`；仅对 `spec.docker.enabled: true` 的 Pod 追加节点选择器） |
| `resourceView.enabled` | `false` | `--enable-resource-view`（需集群已部署 `scclabs/resview-nri`） |
| `rdma.enabled` / `rdma.resources` | `false` / `"rdma/hca"` | `--enable-rdma` / `--rdma-resources`（启用后对申请对应资源的 DevBox 授予 `IPC_LOCK` 并透传 `k8s.v1.cni.cncf.io/networks`） |
| `diagnostics.interval` | `""` | `--diagnostics-interval`（周期采样根盘水位、OOM 与 GPU 活跃状态，如 `"5m"`；空或 `"0"` 关闭） |
| `networkPolicy.tenant.enabled` | `false` | `--enable-tenant-network-policy`（为每个 DevBox Pod 托管租户隔离 `NetworkPolicy`，阻断 `169.254.0.0/16`） |
| `wake.enabled` / `wake.port` / `wake.service.port` | `false` / `8082` / `8082` | 启用 Scale-to-Zero 自动唤醒代理（`--wake-bind-address=:8082`）并创建 ClusterIP Service `<fullname>-wake` |
| `admissionPolicy.nri.enabled` / `exemptUsers` | `false` / `[]` | K8s ≥ 1.30 `ValidatingAdmissionPolicy`，禁止非控制器主体在 Pod 上注入 NRI 注解 |
| `access.httpGateway` / `httpSection` | `""` / `""` | `--access-http-gateway` / `--access-http-section` |
| `access.tcpGateway` / `tcpSection` | `""` / `""` | `--access-tcp-gateway` / `--access-tcp-section`（`protocol: TCP` 端口 `TCPRoute` 绑定） |
| `access.sshGateway` / `sshTrustedKeys` | `""` / `""` | `--access-ssh-gateway` / `--ssh-gateway-trusted-keys` |
| `access.domain` / `scheme` / `publicPort` / `sshHost` | `""` / `""` / `0` / `""` | `--access-domain` / `--access-scheme` / `--access-public-port` / `--access-ssh-host` |
| `access.gateway.create` | `false` | 由 Chart 创建 Gateway |
| `access.gateway.name` / `gatewayClassName` / `port` | `devbox` / `agentgateway` / `2233` | Chart 创建的 Gateway |
| `access.gateway.tls.enabled` / `tls.secretName` | `false` / `<name>-tls` | Gateway listener TLS |
| `access.gateway.tls.certManager.enabled` / `issuerRef` / `dnsNames` | `false` / `ClusterIssuer` + 空名 / 由 hostname 推导 | cert-manager 证书 |
| `webhook.enabled` / `port` / `secretName` / `failurePolicy` | `false` / `9443` / `webhook-server-cert` / `Fail` | 内置渲染 Webhook Service、`MutatingWebhookConfiguration` 与 `ValidatingWebhookConfiguration` |
| `webhook.certManager.enabled` / `certificateName` / `issuerRef` / `webhook.caBundle` | `false` / `<fullname>-serving-cert` / `Issuer` + 空名 / `""` | cert-manager 自动注入 CA（填 `issuerRef.name` 时同时创建 `Certificate`）或手工传入 base64 `caBundle` |
| `metrics.enabled` / `metrics.service.port` | `true` / `8443` | metrics HTTPS Service |
| `metrics.serviceMonitor.*` | `enabled: false`、`interval: 30s`、`insecureSkipVerify: true`、`labels: {}` | 内置渲染 Prometheus Operator `ServiceMonitor`（支持 `namespace`、`scrapeTimeout`、`bearerTokenFile`、`serverName`、`tlsConfig`） |
| `rbac.create` / `rbac.memberRoles` | `true` / `true` | 控制器 ClusterRole、项目聚合角色（含 `devboxtemplates` 只读） |
| `leaderElection.enabled` | `true` | `--leader-elect` |
| `controller.kubeAPIQPS` / `kubeAPIBurst` / `maxConcurrentReconciles` | `50` / `100` / `10` | 客户端限流与单控制器最大并发调谐数 |
| `namespaceOverride` | `""` | 运行命名空间 |
| `imagePullSecrets` | `[]` | 控制器拉取凭证 |
| `env` / `extraArgs` | `[]` | 追加环境变量和参数 |
| `resources` | limits 500m/256Mi，requests 50m/128Mi | 控制器资源 |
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
| `--devbox-registry-secret` | 空 | 推送凭证 Secret 名 |
| `--default-root-disk-storage-class` | 空 | 新根盘 PVC 的默认 StorageClass |
| `--root-disk-access-mode` | `ReadWriteOnce` | 新根盘与持久化 Docker PVC 的访问模式（`ReadWriteOnce` / `ReadWriteOncePod`） |
| `--registry-default-snapshot-class` | 空 | `storageClass=snapshotClass,...` |
| `--commit-allowed-repositories` | 空 | 逗号分隔的允许提交目标仓库前缀（支持 `{namespace}` 占位符） |
| `--commit-cpu-request` / `--commit-cpu-limit` | `500m` / `2` | Commit 构建 Job CPU 请求与上限 |
| `--commit-memory-request` / `--commit-memory-limit` | `512Mi` / `2Gi` | Commit 构建 Job 内存请求与上限 |
| `--commit-scratch-size-limit` | `64Gi` | Commit 构建 Job `/scratch` emptyDir 与临时存储上限 |
| `--retention-reclaim` | `trash` | `trash` / `delete` |
| `--retention-days-after-stop` | `15` | `0` 关闭 |
| `--default-idle-shutdown-minutes` | `0` | 集群默认闲置关机分钟数，`0` 关闭 |
| `--max-idle-shutdown-minutes` | `0` | 集群最大允许闲置关机分钟数，`0` 不限制 |
| `--allowed-image-registries` | 空 | 逗号分隔的允许基础镜像仓库域名或前缀（如 `nvcr.io,ghcr.io/scclabs/`） |
| `--enable-tenant-network-policy` | `false` | 为每个 DevBox Pod 托管租户隔离 `NetworkPolicy` |
| `--gpu-resources` | `nvidia.com/gpu=nvidia` | 逗号分隔的 `resourceName[=runtimeClass]` 加速器映射 |
| `--enable-rdma` / `--rdma-resources` | `false` / `rdma/hca` | 开启 RDMA 支持及 RDMA 扩展资源名列表 |
| `--diagnostics-interval` | `0` | 周期性容器内诊断采样间隔（如 `5m`），`0` 关闭 |
| `--wake-bind-address` | 空 | Auto-Wake HTTP 代理监听地址（如 `:8082`），空或 `0` 关闭 |
| `--build-namespace-suffix` | `-build` | 凭证隔离命名空间后缀 |
| `--prewarm-namespace` | 空 | 回退 `DEVBOX_NAMESPACE`，再回退 `devbox-system` |
| `--prepull-threshold` | `20Gi` | `0` 关闭自动预拉取 |
| `--freeze-csi-drivers` | `loop.csi.scclabs.dev,loop.devbox.scclabs.dev` | 支持 `consistency: Freeze` 宿主机冻结的 CSI 驱动 |
| `--commit-freeze-timeout` | `30s` | 兼容保留参数（实际冻结由 CSI 驱动控制） |
| `--devbox-ping-group-range` | `"0 2147483647"` | DevBox Pod 的 `net.ipv4.ping_group_range` 安全 sysctl |
| `--enable-docker` | `false` | 允许创建 `spec.docker.enabled: true` 的 DevBox Pod |
| `--docker-storage-limit` | `50Gi` | 无状态模式单 Pod 默认内置 Docker 存储配额 |
| `--docker-node-selector` | 空 | `key=value,...`，仅对启用内置 Docker 的 DevBox Pod 注入 |
| `--enable-resource-view` | `false` | 为 DevBox Pod 注入 `resview.nri.scclabs.dev/enable.devbox: "true"` 与 `single-process-oom.devbox: "true"` |
| `--kube-api-qps` / `--kube-api-burst` | `50` / `100` | Kubernetes API 客户端 QPS 与 Burst 上限 |
| `--max-concurrent-reconciles` | `10` | 每个控制器的最大并发调谐 worker 数 |
| `--access-http-gateway` / `--access-http-section` / `--access-domain` | 空 | HTTP / gRPC 路由 |
| `--access-tcp-gateway` / `--access-tcp-section` | 空 | TCP 端口 `TCPRoute` 绑定网关与监听器 |
| `--access-scheme` / `--access-public-port` / `--access-ssh-host` | `https` / `0` / 空 | 发布地址 |
| `--access-ssh-gateway` / `--ssh-gateway-trusted-keys` | 空 | SSH 路由与网关公钥 |

另支持 controller-runtime 的 zap 参数（`--zap-log-level`、`--zap-devel` 等）。

## 辅助二进制参数

### `devbox-init` 参数

通常由 Operator 注入，手工排障时才直接调用：

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `--install <path>` | — | 把自身拷到指定路径后退出（initContainer 用） |
| `--root` | `/mnt/.devbox-rootdisk` | Fail-Closed 校验的根盘挂载路径（若仍挂载则拒绝启动） |
| `--grace-period` | `20s` | SIGTERM 后受管命令的退出窗口 |
| `--sync`（兼容别名 `--flush`） | `false` | 执行无特权 `sync(2)` 后退出（在线提交/快照前） |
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
| `--state-path` | `/run/devbox/state.json` | 内存态活跃度与诊断状态文件路径 |
| `--` | — | 其后为受管的用户命令 |

### `devbox-commit` 参数

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `--rootdisk` | `/mnt/.devbox-rootdisk` | 根盘挂载点（读取 `upper/` 与 `.meta/`，或 `disk.img`） |
| `--upper` | 空 | 指定扫描目录（快照克隆） |
| `--base-image` / `--base-digest` | 空 | 覆盖 `.meta/base-image.json` |
| `--repository` / `--tags` | 必填 | 目标仓库（不含 tag）与逗号分隔标签 |
| `--compression` | `zstd` | `zstd` / `zstd:chunked` / `gzip` |
| `--exclude` | 空 | 追加 glob，JSON 数组或逗号分隔 |
| `--clean-package-cache` | `true` | 剔除包缓存 |
| `--scratch-dir` | `$TMPDIR` | 暂存目录 |
| `--username` / `--password` / `--password-file` | 环境变量 / 空 / 空 | 仓库凭证，优先文件 |
| `--plain-http` | `false` | 本地测试仓库 |
| `--author` / `--comment` | 空 | OCI config 元数据 |
| `--env` | 空 | `NAME=VALUE` 列表 |
| `--working-dir` / `--cmd` | 空 | 覆盖 OCI config |
| `--result-file` | kubelet termination message | JSON 结果文件 |
| `--dry-run` | `false` | 只生成层不推送 |
| `--upload-chunk-size` | 内置值 | 分块上传大小，`0` 表示单请求 |

## 启用内置 Webhook、ServiceMonitor、Auto-Wake 与 CRD 升级

- **内置准入 Webhook**：Helm Chart 已内置渲染 `<fullname>-webhook-service`、`MutatingWebhookConfiguration`（`CREATE`/`UPDATE`）与 `ValidatingWebhookConfiguration`（`CREATE`/`UPDATE`/`DELETE`），无需再手工套用 `config/webhook/manifests.yaml`：
  - **推荐（cert-manager）**：设置 `webhook.enabled=true`、`webhook.certManager.enabled=true` 与 `webhook.certManager.issuerRef.name=<issuer>`，Chart 自动创建 `Certificate` 并注入 `cert-manager.io/inject-ca-from`。若集群已提前创建证书，可省略 `issuerRef.name` 并按需指定 `webhook.certManager.certificateName` 与 `webhook.secretName`。
  - **自定义 CA**：保持 `webhook.certManager.enabled=false`，预先创建包含 `tls.crt`/`tls.key` 的 Secret（`webhook.secretName`），并通过 `webhook.caBundle` 传入 base64 编码的 PEM CA。
- **内置 Prometheus `ServiceMonitor`**：开启 `metrics.enabled=true` 与 `metrics.serviceMonitor.enabled=true` 即可渲染 `monitoring.coreos.com/v1` `ServiceMonitor`，可通过 `metrics.serviceMonitor.labels` 匹配 Prometheus 实例的 `serviceMonitorSelector`，生产环境建议将 `insecureSkipVerify` 设为 `false` 并配置 `serverName` 与 `tlsConfig`。
- **内置 Scale-to-Zero Auto-Wake**：开启 `wake.enabled=true` 后，控制器在 `wake.port`（默认 `8082`）启动唤醒代理，Chart 同步创建 ClusterIP Service `<fullname>-wake`（端口 `wake.service.port`，默认 `8082`），供内部网关/入口调用 `/wake/{namespace}/{name}` 与 `/healthz`。
- **CRD 升级**：Chart 把 CRD 放在 `crds/`：Helm 只在首次安装时创建，**升级不会更新，卸载也不会删除**。升级包含 CRD 变更的版本（例如升级至 `0.9.0` 新增 `DevBoxTemplate` 及字段扩展）时，须先执行 `kubectl apply -f config/crd/bases/`（或 `kubectl apply --server-side -f charts/devbox/crds/`）。
- **本地部署**：

```bash
make install                                   # 安装 / 更新 CRD
make deploy IMG=<registry>/devbox:<tag>        # Kustomize 部署控制器
make helm-install VERSION=0.9.0 HELM_EXTRA_ARGS='--set defaults.rootDiskStorageClass=block-nvme'
```

本地运行时 `make run` 使用当前 kubeconfig，需要已安装 CRD，并显式传入 `--devbox-init-image`、`--devbox-commit-image` 与 `--default-root-disk-storage-class`。
