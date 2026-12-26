# 运维与排障

## 日常检查

```bash
kubectl -n devbox-system get deploy,pods
kubectl get devbox -A -o wide
kubectl get devboxtemplate
kubectl get devboxcommit,devboxoperation -A
kubectl get imageprewarm
kubectl describe devbox <name>            # 事件、Conditions、stopReason、diagnostics
kubectl logs -n devbox-system deploy/devbox-controller-manager -f
```

关键可观测字段：`status.phase` / `startingStep`（启动卡在哪个阶段）、`status.stopReason`、`status.message`、`status.imageCacheState`、`status.diagnostics`（根盘占比、根盘只读状态、OOM 次数、GPU 活跃态）、`AccessReady`、`Preempted`、`RetentionExpiring`、`DiskPressure`、`RootDiskReadOnly`、`OOMKilled`、`DevBoxCommit.status.message`、`DevBoxOperation.status.snapshotName`、`ImagePrewarm.status.{desired,warmed,inProgress,failed}Nodes`。

常见 Event：`Preempted`、`IdleShutdown`、`MaxRunDurationShutdown`、`ScheduledShutdown`、`ScheduledStart`、`ShutdownRetentionExpiring`、`Released`、`LargeModelCache`、`ImageResolutionFailed`、`DiskPressure`、`RootDiskReadOnly`、`OOMKilled`。

## `kubectl-devbox` CLI 常用命令

通过 `make build-cli` 构建 `bin/kubectl-devbox`（放入 `PATH` 即可作为 `kubectl devbox` 插件调用，支持全局 `-n`/`--namespace`、`--kubeconfig`、`--context`、`-o table|json|yaml`）：

| 命令 | 作用 |
| --- | --- |
| `kubectl devbox list [-A] [-l selector] [--chunk-size N]` | 列出 DevBox（别名 `ls`）：`NAME / PHASE / READY / STOP_REASON / NODE / SSH / AGE`；默认分页 `--chunk-size=500`（`0` 关闭分页） |
| `kubectl devbox status <name>` | 查看阶段、镜像摘要、根盘/Docker 盘、端点、诊断、保留期、计量汇总与 Conditions |
| `kubectl devbox start\|stop <name> [--wait]` | 声明式开关机并可选通过 Kubernetes Watch 等待目标状态 |
| `kubectl devbox restart\|rebase\|reset-rootdisk <name> [--wait]` | 创建对应 `DevBoxOperation`（`rebase` 支持 `--image`；`reset-rootdisk` 交互确认或 `--yes`；`--wait` 基于 Watch 零轮询等待） |
| `kubectl devbox snapshot <name> [--name <snap>] [--consistency Sync\|Freeze\|OfflineOnly] [--wait]` | 创建根盘快照并输出 `status.snapshotName` |
| `kubectl devbox restore <name> --snapshot <snap> [--wait]` | 从快照回滚已停机/失败 DevBox 的根盘 |
| `kubectl devbox clone <src> <dst> --snapshot <snap> [--image <img>] [--stopped] [--wait]` | 基于源实例与快照 CoW 克隆新 DevBox，自动锁定 `source.status.activeImageDigest` |
| `kubectl devbox commit <name> --repo <reg/proj/repo> --tag <tag> [--consistency ...] [--rebase] [--wait]` | 发起镜像固化并打印推送摘要与完整镜像地址 |
| `kubectl devbox ssh <name> [--port-forward] [--write-ssh-config] [-- <ssh-args>]` | 通过网关或自动 `port-forward` 登录；`--write-ssh-config` 幂等写入 `~/.ssh/config`（`Host devbox.<namespace>.<name>`）供 VS Code / Cursor / JetBrains Remote-SSH 直连（`--port-forward` 未指定 `--local-port` 时自动写入 `ProxyCommand kubectl devbox ssh-proxy` 免手动起隧道） |
| `kubectl devbox ssh-proxy <name> [--auto-start] [--wait-timeout 2m]` | OpenSSH `ProxyCommand` 隧道助手：按需自动开机后通过临时端口 `port-forward` 将 stdio 桥接至 DevBox SSH 端口 |
| `kubectl devbox port-forward <name> [ports...] [--pod]` | 转发 SSH 与 `access.ports`（别名 `pf`） |
| `kubectl devbox logs <name> [-f] [--tail N] [--since 10m] [-p]` | 查看 DevBox Pod 日志 |

## Prometheus 业务指标与运行时诊断

在 Helm 中启用 `metrics.enabled: true` 与 `metrics.serviceMonitor.enabled: true` 即可自动对接 Prometheus Operator。除 controller-runtime 默认指标外，Operator 暴露以下业务指标（`DevBoxStateCollector` 由 Informer 增量事件驱动维护，单次抓取为 O(series) 零 `List()` / `DeepCopy()`）：

| 指标名 | 类型 | 标签 | 说明 |
| --- | --- | --- | --- |
| `devbox_instances` | Gauge | `namespace`, `phase`, `stop_reason` | 实时按命名空间、阶段与停机原因统计 DevBox 数量（事件驱动维护，无残留） |
| `devbox_allocated_resources` | Gauge | `namespace`, `resource` | `Starting`/`Running` 状态 DevBox 已分配资源总量（CPU 核数、内存字节、GPU 卡数，自动计入 `DevBoxTemplate` 默认资源） |
| `devbox_image_prewarm_nodes` | Gauge | `name`, `state` | `ImagePrewarm` 节点分布（`desired` / `warmed` / `in_progress` / `failed`） |
| `devbox_startup_duration_seconds` | Histogram | `image_cache_state` | DevBox 从启动到 `Running` 耗时分布 |
| `devbox_lifecycle_events_total` | Counter | `event` | 生命周期事件计数（`idle_shutdown` / `max_run_duration` / `scheduled_stop` / `scheduled_start` / `retention_released` / `auto_wake` / `preempted`） |
| `devbox_commit_duration_seconds` | Histogram | `mode`, `status` | `DevBoxCommit` 耗时分布 |
| `devbox_commit_layer_bytes` | Histogram | `mode` | `DevBoxCommit` 生成的增量层体积分布 |
| `devbox_metering_usage_seconds_total` | Counter | `namespace`, `end_reason` | 已闭合计量片段累计运行时长（秒） |
| `devbox_metering_delivery_total` | Counter | `sink`, `result` | 计量外发 Sink 投递成功/失败次数 |
| `devbox_metering_dropped_segments_total` | Counter | `namespace` | `status.pendingSegments` Outbox 溢出丢弃的片段数 |
| `devbox_metering_pending_segments` | Gauge | `namespace` | 当前待外发确认的计量片段数 |

**运行时诊断（`--diagnostics-interval` / Helm `diagnostics.interval`）**：

- 开启周期采样（如 `5m`）或在闲置检查触发时，控制器调用 `devbox-init --diagnostics` 采集根盘使用率、已用/总字节数、根盘只读状态（含 OverlayFS 底层 `upperdir` 只读检测）、Cgroup v2 OOM 击杀计数与多厂商 GPU 活跃状态，写入 `status.diagnostics`。
- 根盘使用率 ≥ 90% 时置 `DiskPressure=True` Condition 并发出 Warning 事件；根盘变为只读时置 `RootDiskReadOnly=True` 并发出 Warning 事件；检测到新子进程 OOM 时置 `OOMKilled=True` 并更新 `lastOOMAt`。

## 容量、存储与安全

- **根盘扩容**：在线扩容依赖 StorageClass `allowVolumeExpansion: true`；缩容不被允许。
- **快照与克隆**：通过 `DevBoxOperation` `type: Snapshot` 创建的 `VolumeSnapshot` 不挂载操作对象的 `OwnerReference`，在 `ttlSecondsAfterFinished` 清理操作记录后仍保留，请按团队策略定期清理过期快照。
- **停机回收**：默认 `retention.reclaim: delete` 会随 DevBox 一并删除过期卷；如需先进入回收站缓冲，须部署 `voltrash` 并显式切换 `retention.reclaim: trash`（标签键可由 `retention.trashLabel` 自定义）。关键实例可设 `spec.lifecycle.retentionExempt: true` 或 `spec.lifecycle.deletionProtection: true` 豁免回收。
- **清空根盘**：`ResetRootDisk` 会永久删除 `<name>-rootdisk` 根盘 PVC 以及任何持久化 `<name>-docker` 数据盘 PVC（清空 `/workspace`、内置持久化 Docker 数据与 `/var/lib/devbox/.post-create-done` 标记，下次开机重新执行 `postCreateCommand`），通过 `spec.volumes` 挂载的共享 PVC 不受影响。
- **推送凭证**：推荐在控制面启用 `token-exchange` 模式（业务命名空间零常驻推送凭证，Job 终态即删短效 Secret）；若使用 `namespace-secret` 模式，推送 Secret 仅置于项目命名空间且不得被用户 DevBox 挂载。
- **HostKey 轮换**：删除 `<name>-hostkey` Secret 会轮换 SSH HostKey，客户端需要清理 `known_hosts`。
- **容器权限**：`overlay-nri` 切根后业务进程与 SSH 会话无 `CAP_SYS_ADMIN`；不要在容器内依赖 `mount`。

## 常见问题排查

**删除 DevBox 被拒绝或一直停在 `Terminating`**
实例自身或其引用的 `DevBoxTemplate` 开启了 `spec.lifecycle.deletionProtection: true`（Webhook 拦截删除，控制器同时持有 `devbox.scclabs.dev/deletion-protection` Finalizer）。确认可删除后先在实例上显式置为 `false`（可覆盖模板默认值）再执行删除：
```bash
kubectl patch devbox <name> --type=merge -p '{"spec":{"lifecycle":{"deletionProtection":false}}}'
kubectl delete devbox <name>
```

**修改 `spec.image` 或 `spec.templateRef` 被拒绝**
根盘已绑定 `status.activeImageDigest`。保留环境切换底座：关机后创建 `rebaseDevBox: true` 的离线 `DevBoxCommit`；只换底座不要旧改动：`DevBoxOperation` `type: Rebase`（可选 `targetImage`）；连根盘也不要：关机后 `type: ResetRootDisk`，再改 `spec.image` 开机。

**`ImageRegistryForbidden`（创建或 Rebase 失败）**
集群启用了 `--allowed-image-registries`（Helm `defaults.allowedImageRegistries`），镜像仓库不在允许列表内。请使用受信任仓库镜像或由管理员更新白名单。

**`fromSnapshot` 克隆开机失败（摘要不匹配）**
快照注解 `devbox.scclabs.dev/base-digest` 记录了制作快照时的基础镜像摘要。如果克隆 DevBox 显式写了 `@sha256:...` 且与快照摘要不一致，控制器会拒绝启动以防 `overlay-nri` 报错；建议使用无摘要标签（控制器会自动锁定快照摘要）或使用 `kubectl devbox clone`。

**`DevBoxOperation` `Snapshot` 失败（`SnapshotClassUnavailable` / `SnapshotAlreadyExists` / `DevBoxNotStopped`）**
- `SnapshotClassUnavailable`：在 `defaults.snapshotClassByStorageClass` 中补充根盘 StorageClass 到 `VolumeSnapshotClass` 的映射。
- `SnapshotAlreadyExists`：同命名空间已存在非本次操作创建的同名 `VolumeSnapshot`，更换 `snapshotName` 或省略由系统生成。
- `DevBoxNotStopped`：`consistency: OfflineOnly` 要求先停机再执行快照。

**`ResetRootDisk` / `RestoreRootDisk` 失败，`DevBoxNotStopped`**
只允许在 `Stopped` / `Failed` 阶段执行。先关机，等 `status.phase` 变为 `Stopped` 后新建一个操作对象（spec 不可变，失败对象不会重试）。

**Pod 启动即 `Failed`（钩子失败或短命令退出）**
查看 `kubectl devbox logs <name>`：(a) 若 `postCreateCommand` 或 `postStartCommand` 返回非零或超出 `--hook-timeout`（默认 `5m`），`devbox-init` 会 fail-visible 退出；(b) 若 `spec.command` 是短命令，请移除短命令或改为长驻进程（如 `sleep infinity`）。

**`DevBoxCommit` 一直 `Pending`**
(a) 同一 DevBox 已有更早的提交在执行；(b) `OfflineOnly` 但 DevBox 未关机；(c) 根盘 StorageClass 没有映射 `VolumeSnapshotClass`，等待停机后离线提交。`kubectl describe devboxcommit` 查看 `status.message`。

**在线提交或在线快照 `FreezeUnsupported`**
`consistency: Freeze` 要求根盘 CSI 驱动位于 `--freeze-csi-drivers`（如 `loop.csi.scclabs.dev`）；普通块存储请使用 `Sync` 或 `OfflineOnly`。

**重新开机卡在 `Starting`**
常见于 RWO 卷尚未 detach（节点被突然回收、或离线 Commit Job 仍持有 PVC）。确认旧 Pod / Job 已结束，必要时等待卷强制 detach。

**`RootDiskStorageClassRequired`**
未设置 `--default-root-disk-storage-class`，且 DevBox / 模板均未写 `rootDisk.storageClassName`。Operator 不会回退到集群默认 StorageClass。

**SSH / SFTP 连不上**
确认 `access.ssh.authorizedKeys` 非空（仅支持 Ed25519、ECDSA、SK 与 2048–8192 位 RSA，无 options/证书/DSA）、Pod 为 `Running`（启用 SSH 时自动带 TCP `:22` 就绪探针）；未配置网关时用 `kubectl devbox ssh <name>` 或 `port-forward svc/<name> 2222:22`。若通过 `sshgw` 接入，检查 `kubectl describe sshroute <name>`（`Accepted`、`ResolvedRefs`、目标命名空间 `SSHAccessPolicy` 与 `<name>-hostkey` 中是否已同步 `sshgw-trusted-keys`/`sshgw-identity` 公钥）及 `NetworkPolicy` 是否放行网关命名空间；经 `sshgw` 使用 `-L` / `-R` / `-A` 转发需由父 `SSHGateway.spec.forwarding` 与 `DevBox.spec.access.ssh.allow*Forwarding` 同时放行，网关禁用转发或运行旧版 CRD 时可改用 `kubectl devbox ssh <name> --port-forward`。HostKey 轮换后客户端需清理 `known_hosts`。开启非 root `spec.security` 后 SFTP 通过独立降权进程运行，需确认目标目录对 `runAsUser`/`fsGroup` 可访问。

**`import torch` 很慢或首次启动很久**
查看 `status.imageCacheState`：`ColdPulling` 说明节点无缓存。按 [大镜像加速落地方案](./image-startup-acceleration-plan.md) 检查：
1. **P0 节点基座**：确认 `/var/lib/containerd` 位于本地 NVMe、已安装 `igzip`（`deploy/node-tuning/install-node-accel.sh --check`）、containerd 开启 `discard_unpacked_layers = false` 与 `max_concurrent_downloads = 10`；
2. **P1 控制器与固化**：确认 `stickyNodeAffinity` 开启、已按需启用 `prewarm.auto.enabled` 自动 LRU 预热；交付推理/训练时使用 `kubectl devbox commit --optimize-base` 洗掉外部老 `gzip` 底座；
3. **P2 Spegel P2P 与 `stargz-snapshotter`**：
   - Spegel 必须严格隔离公共代理与租户私有库：使用 `deploy/node-tuning/harbor-public-proxy-ingress.yaml` 暴露独立只读公共代理域名（仅 `/v2/proxy/*`、`/v2/official/*`、`/service/token`），仅将该域名与公共仓库加入 `deploy/node-tuning/spegel-values.yaml`，**严禁加入存放租户私有 `DevBoxCommit` 镜像的 Harbor 主域名**；
   - 在推理/弹性节点池执行 `deploy/node-tuning/install-node-accel.sh --phase p2` 灰度开启 `stargz-snapshotter`（异常时 `--rollback-stargz` 秒级回退 `overlayfs`，所有标准 OCI `zstd:chunked` 镜像无需重打即可继续运行）；
   - 分布式训练私有大镜像可在作业排队期调用 `kubectl devbox prewarm <image> --node-selector ... --toleration ... --pull-secret ... --concurrency 15 --ttl-hours 24`（或套用 `deploy/examples/image-prewarm-training-pool.yaml`）提前铺底。

**集群没有块存储 CSI**
部署 `scclabs/loop-csi`，使用它的 StorageClass，并把对应 `VolumeSnapshotClass` 加入 `defaults.snapshotClassByStorageClass`，见 [架构与持久化](./architecture.md#共享存储根盘)。

**开发机内 `docker pull` / `docker build` 未命中内网镜像代理、超时或报证书错误**
1. 核对 `kube-system` ConfigMap `docker-nri-config` 中的 `daemon.registryMirrors` 与 `devbox` 的 `defaults.registryMirrors` 是否一致（需使用 map 形态 `<upstreamHost>: <mirrorPrefix>`）。
2. 在开发机内查看 `/run/devbox-docker/status.json` 的 `lastLogTail` 或宿主机 `/run/docker-nri/<podKey>/private/dockerd.log`，确认 `--mirror-proxy` 是否报错或回退上游。
3. 若出现 `x509: certificate signed by unknown authority`，确认私有代理仓库 CA 已同步配置在 `docker-nri` 的 `registryCerts.<mirrorHost>.ca.crt`（内层 Docker 使用）及 `devbox` 的 `commit.registryCAConfigMap`（控制面解析与 Commit 使用）。
4. 若启用了 `networkPolicy.tenant.enabled: true` 且访问内网 Harbor 超时，因 `docker-nri` 的 `dockerd` 与 `--mirror-proxy` 共享 DevBox Pod 网络命名空间，须确认 `networkPolicy.tenant.allowedInternalCIDRs`（VIP/VPC IP）与 `allowedEgressNamespaces`（如 Cilium 下的 `harbor`/`ingress-nginx`）已放行目标代理地址。
5. 若容器内 `~/.docker/config.json` 配置了目标上游仓库的 `docker login` 凭据，或正在执行 `docker push`，`docker-nri` 按设计自动绕过公共代理直连真实上游。
