# DevBox

面向机器学习平台的 Kubernetes 交互式开发机 Operator。API Group：`devbox.scclabs.dev/v1alpha1`。

DevBox 解决 K8s 容器开发机的两个核心问题：

1. **关机后全系统修改持久化、跨节点自由调度**：块存储 PVC 承载内核态 OverlayFS `upperdir`，静态注入的 `devbox-init` 完成子挂载迁移与 `pivot_root`。通过 `apt`、`conda`、`pip`、源码编译写入 `/usr`、`/etc`、`/opt`、`/root`、`/workspace` 的任何修改与删除记录（whiteout）都会在关机、抢占或换节点后保留。
2. **与宿主机运行时解耦的镜像固化**：`devbox-commit` 把持久化的 `upper/` 流式转换为 OCI 增量层，追加到远端基础镜像 Manifest 上（Harbor / GHCR）。无需挂载 `containerd.sock`，无需在构建节点拉取几十 GB 的基础镜像，支持停机离线提交与基于 CSI `VolumeSnapshot` 的在线热提交。

组件由三个镜像组成：

| 镜像 | 构建来源 | 职责 |
| --- | --- | --- |
| `ghcr.io/scclabs/devbox` | `cmd/main.go` | 控制器管理器（四个 Reconciler + 可选准入 Webhook） |
| `ghcr.io/scclabs/devbox-init` | `cmd/devbox-init` | 注入开发机 Pod 的静态二进制：OverlayFS 挂载、子挂载迁移、`pivot_root`、PID 1 托管、内置 SSH |
| `ghcr.io/scclabs/devbox-commit` | `cmd/devbox-commit` | 非特权 Commit Job 中读取 `upper/` 或 `disk.img`，转换元数据并推送 OCI 增量层 |

## 目录

- [架构](#架构)
- [快速开始](#快速开始)
- [CRD 参考](#crd-参考)
- [生命周期与计量](#生命周期与计量)
- [持久化原理](#持久化原理)
- [镜像固化](#镜像固化)
- [接入与安全](#接入与安全)
- [大镜像加速与预热](#大镜像加速与预热)
- [共享存储根盘](#共享存储根盘)
- [部署与配置](#部署与配置)
- [运维](#运维)
- [开发、测试与发布](#开发测试与发布)
- [排障](#排障)
- [许可](#许可)

## 架构

```text
DevBox (devbox.scclabs.dev/v1alpha1)                DevBoxCommit (devbox.scclabs.dev/v1alpha1)
   │  开关机 / 抢占中断 / 闲置停机 / 计量段 / GC         │  停机直读 (Stopped) / CSI 快照克隆 (Running)
   ▼                                                  ▼
┌──────────────────── GPU 节点 ────────────────────┐ ┌────────────── 隔离构建任务 (Commit Job) ──────────────┐
│ DevBox Pod (RuntimeClass: nvidia)                │ │ 非特权 Pod (privileged: false，无 containerd.sock)     │
│  ├─ initContainer: 注入静态二进制 devbox-init    │ │  ├─ 只读挂载 rootdisk PVC 或快照恢复的临时 PVC          │
│  └─ devbox 容器:                                  │ │  ├─ 扫描 upper/（或用户态只读解析 disk.img）           │
│       1. 校验 .meta/base-image.json 锁定镜像摘要   │ │  ├─ 转换 0:0 whiteout 与 opaque xattr                │
│       2. mount overlay (base / + PVC upper/)     │ │  ├─ 剔除 /tmp、缓存与平台注入密钥，流式压缩 zstd/gzip  │
│       3. rbind 迁移 nvidia-smi / libcuda / 共享盘 │ │  └─ go-containerregistry 远端追加层推送至 Harbor       │
│       4. pivot_root → 拉起 SSH 服务 / CMD         │ └──────────────────────────────────────────────────────┘
└────────────────────────┬─────────────────────────┘
                         │ ReadWriteOnce 块存储 (block-nvme / block-vast-cs)
                         │ 或外部 scclabs/loop-csi 共享存储稀疏 disk.img (loop.csi.scclabs.dev)
                         ▼
             rootdisk PVC (upper/ + work/ + merged/ + .meta/)
```

控制器（默认 2 副本，Leader Election）：

| Reconciler | 协调对象 |
| --- | --- |
| `DevBoxReconciler` | Pod、rootdisk PVC、SSH HostKey Secret、共享 Service、可选北向路由、计量段、闲置关机、保留期回收 |
| `DevBoxCommitReconciler` | VolumeSnapshot、只读克隆 PVC、隔离构建 Job、可选 Rebase、凭证隔离 |
| `DevBoxOperationReconciler` | 一次性运维操作（`Restart` / `ResetRootDisk` / `Rebase`） |
| `ImagePrewarmReconciler` | 集群级 0-GPU 分批镜像预热与哨兵 Pod |

**选择 OverlayFS + 块存储而非其他路线的原因**：容器初始 `/` 本身已是一层内核 overlay（`s_stack_depth=1`），把容器初始 `/` 作为只读 `lowerdir`、PVC 上的 `upper/` 作为可写层再叠一层，`s_stack_depth=2` 恰好等于 Linux 的 `FILESYSTEM_MAX_STACK_DEPTH`，因此获得内核原生读写与 page cache 性能，无 FUSE 开销、无守护进程单点故障。共享文件系统（NFS / CephFS / VAST NFS）不支持 `trusted.overlay.*` xattr 与 `RENAME_WHITEOUT`，不能作为原生 overlay 的 `upperdir`；只有共享存储的集群可外挂 [loop-csi](#共享存储根盘)。

主要设计约束：

- `upper/` 是相对于锁定基础镜像的增量层，因此基础镜像摘要首次启动即写入 `.meta/base-image.json` 并强校验；切换基础镜像必须走 Rebase 或 `ResetRootDisk`。
- 开发机以容器内 `root` 运行是用户需求（`apt install`），安全边界靠 `privileged: false`、`capabilities.drop: ALL`、切根后剥离 `CAP_SYS_ADMIN`、`automountServiceAccountToken: false` 与零 `hostPath` 共同保证，而不是禁止 root。
- 网关选择、保留期、默认 StorageClass 等是集群策略，放在 Helm values / Manager flags 中，不进入 `DevBox` spec；`DevBox` 与 `workspace` 完全解耦，规格由标准 `corev1.ResourceRequirements` 表达。

## 快速开始

### 前置条件

1. Kubernetes ≥ 1.28，可运行特权无关的普通 Pod。
2. 一个 `ReadWriteOnce` 块存储 StorageClass（如 Ceph RBD `block-nvme`、VAST Block `block-vast-cs`）。根盘**不能**使用节点本地盘，否则节点回收即数据丢失。
3. 如需在线提交，StorageClass 对应的 `VolumeSnapshotClass`（如 `csi-rbdplugin-snapclass`、`vast-snapshot-cs`）。
4. 如使用 `ImagePrewarm` 或私有镜像，准备 Registry 拉取 Secret；如使用 `DevBoxCommit` 推送，准备 docker config 推送 Secret。

### 安装 Operator

```bash
helm install devbox oci://ghcr.io/scclabs/charts/devbox \
  --namespace devbox-system --create-namespace \
  --version <version> \
  --set defaults.rootDiskStorageClass=block-nvme
```

`defaults.rootDiskStorageClass` 必须设置（或每个 `DevBox` 显式写 `spec.rootDisk.storageClassName`），否则根盘创建会以 `RootDiskStorageClassRequired` 失败——Operator 不会静默回退到集群默认 StorageClass。

从源码安装与本地调试见 [部署与配置](#部署与配置)。

### 创建第一台 DevBox

```yaml
apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBox
metadata:
  name: pytorch-dev
  namespace: default
spec:
  displayName: "PyTorch 开发机"
  image: nvcr.io/nvidia/pytorch:25.08-py3
  resources:
    limits:
      cpu: "8"
      memory: 32Gi
      nvidia.com/gpu: "1"
  rootDisk:
    size: 50Gi
    storageClassName: block-nvme
  access:
    ssh:
      authorizedKeys:
        - "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI... user@laptop"
    ports:
      - name: tensorboard
        port: 6006
        protocol: HTTP
```

```bash
kubectl apply -f devbox.yaml
kubectl get devbox pytorch-dev -w        # PHASE: Pending → Starting → Running
kubectl get devbox pytorch-dev -o yaml   # 查看 status.endpoints / status.serviceName
```

接入方式：

- 配置了 SSH 网关时，`status.endpoints.ssh`（即 `kubectl get devbox` 的 `SSH` 列）为可直接使用的连接串。
- 配置了 HTTP 网关时，`status.endpoints.ports.<name>` 为公开 URL。
- 未部署网关的纯净集群：`kubectl port-forward svc/pytorch-dev 2222:22 6006:6006`。

可套用的完整示例见 [`deploy/examples/`](deploy/examples/)：

| 场景 | 文件 |
| --- | --- |
| GPU 算法开发机 | [`devbox-pytorch.yaml`](deploy/examples/devbox-pytorch.yaml) |
| 单机多卡微调（LoRA / SFT） | [`devbox-finetune.yaml`](deploy/examples/devbox-finetune.yaml) |
| 纯 CPU 开发机 / 预分配系统盘 | [`devbox-cpu-minimal.yaml`](deploy/examples/devbox-cpu-minimal.yaml) |
| 推理调试（HTTP + gRPC 多端口） | [`devbox-inference-grpc.yaml`](deploy/examples/devbox-inference-grpc.yaml) |
| 运行中在线固化镜像 | [`devbox-commit.yaml`](deploy/examples/devbox-commit.yaml) |
| 停机离线固化并 Rebase | [`devbox-commit-offline-rebase.yaml`](deploy/examples/devbox-commit-offline-rebase.yaml) |
| 集群基础镜像预热 | [`image-prewarm.yaml`](deploy/examples/image-prewarm.yaml) |

最小 CR 样例另见 [`config/samples/`](config/samples/)。

## CRD 参考

四个 CRD：

| CRD | Scope | 简称 | 用途 |
| --- | --- | --- | --- |
| `DevBox` | Namespaced | `dbox` | 一台持久化交互式开发机 |
| `DevBoxCommit` | Namespaced | `dcommit` | 一次不可变的镜像固化任务 |
| `DevBoxOperation` | Namespaced | `dboxop` | 一次不可变的运维操作 |
| `ImagePrewarm` | Cluster | `ipw` | 集群级 0-GPU 镜像预热 |

### DevBox

#### DevBox spec

| 字段 | 类型 / 取值 | 默认 | 说明 |
| --- | --- | --- | --- |
| `displayName` | string，≤128 | — | 控制台展示名 |
| `desiredState` | `Running` \| `Stopped` | `Running` | 声明式开关机。闲置超时与抢占也会由控制器以独立 fieldManager 改写为 `Stopped` |
| `image` | string，必填 | — | 基础镜像。首次启动把解析出的不可变摘要写入 `status.activeImageDigest` |
| `imagePullSecrets` | []LocalObjectReference，≤16 | — | 同命名空间拉取凭证 |
| `command` / `args` | []string，≤64 / ≤128 | — | 覆盖镜像 ENTRYPOINT/CMD；无常驻命令时兜底 `sleep infinity` |
| `env` | []EnvVar，≤128 | — | 追加环境变量；`DEVBOX_*` 为保留名，CEL 拒绝 |
| `resources` | `corev1.ResourceRequirements` | 见说明 | 只写 `limits` 时自动镜像为 `requests`（Guaranteed QoS）；`nvidia.com/gpu > 0` 自动 `runtimeClassName: nvidia`；整段留空时：带 `workspace.scclabs.dev/instance-type` 注解/标签则留给外部 Pod Mutating Webhook 注入，否则应用 `4 CPU / 8Gi` |
| `shmSizePercent` | int，1–100 | `50` | 内存型 `emptyDir` `/dev/shm` 占容器内存上限的百分比。已知内存上限时写入 `sizeLimit`；由 Webhook 注入内存时 `devbox-init` 按 cgroup 上限 remount |
| `zone` | string | — | 映射为 `topology.kubernetes.io/zone`，与 `nodeSelector` 合并，冲突以 `nodeSelector` 为准 |
| `rootDisk.size` | Quantity | `100Gi` | 根盘大小；只允许扩容（CEL） |
| `rootDisk.storageClassName` | string | Operator 默认值 | 必须为 RWO 块存储；根盘 PVC 存在期间不可变（需 Webhook） |
| `volumes` | []DevBoxVolume，≤32 | — | 额外 PVC 挂载，**不进入 Commit**；名称不得为 `devbox-init`、`rootdisk`、`shm`、`ssh-hostkey`；`mountPath` 必须为规范化绝对路径、不可重复、不可遮蔽 `/mnt/.devbox-rootdisk`、`/run/devbox`、`/dev/shm` |
| `access.ssh.authorizedKeys` | []string，≤64 | — | 非空即启用内置 SSH（22 端口）；留空关闭 |
| `access.ports` | []DevBoxPort，≤16 | — | 额外 HTTP/gRPC 端口；`name` ≤15 字符且不得为 `ssh`，端口号唯一，`protocol` 为 `HTTP`（默认）或 `GRPC` |
| `lifecycle.idleShutdownMinutes` | int，≥0 | `0` | 超过该时长无活跃心跳则自动关机；`0` 关闭 |
| `nodeSelector` | map | — | 透传给 Pod，也是选择 GPU 型号的方式 |
| `tolerations` | []Toleration，≤64 | — | 透传给 Pod |
| `scheduling.stickyNodeAffinity` | *bool | `true` | 优先调度回 `status.lastNodeName`（软亲和，weight 80）复用节点镜像缓存 |
| `scheduling.prepull` | `Auto` \| `Always` \| `Never` | `Auto` | GPU 开发机在申请 GPU 前先用 0-GPU Pod 预拉大镜像 |
| `scheduling.affinity` | *corev1.Affinity | — | 自定义亲和；与粘性 / 预拉取节点偏好合并 |

`access` 采用存在即启用语义：没有 `ssh.enabled` / `http.enabled` 开关，也没有多网关 profile。外部网关路由属于集群配置，不在 `DevBox` spec 中声明。

#### DevBox status

| 字段 | 说明 |
| --- | --- |
| `phase` | `Pending` / `Starting` / `Running` / `Stopping` / `Stopped` / `Failed` |
| `stopReason` | 仅在 `Stopped` 时：`UserStopped` / `IdleTimeout` / `Preempted` |
| `startingStep` | 仅在 `Starting` 时：`AllocatingResources` / `MountingStorage` / `PrepullingImage` / `PullingImage` / `StartingContainers` |
| `activeImage` / `activeImageDigest` | 当前使用的基础镜像与锁定的不可变摘要 |
| `pendingRebaseImage` | 下次启动时生效的 Rebase 目标镜像 |
| `rootDiskPVC` / `rootDisk.storageClassName` | 根盘 PVC 名与实际绑定的 StorageClass |
| `rebaseCount` | 已完成的 Rebase 次数 |
| `podName` / `nodeName` / `lastNodeName` | 当前 Pod、当前节点、上次运行节点（跨停机保留，`ResetRootDisk` 时清空） |
| `imageCacheState` | `CacheHit` / `P2PPulling` / `Prepulling` / `ColdPulling`，进入 `Running` 后保留不变 |
| `imageSizeBytes` | 基础镜像 Manifest 各层压缩大小之和 |
| `prepullPodName` / `prepulledNode` | 两阶段预拉取期间的临时 Pod 与已完成预拉取的节点 |
| `serviceName` | 共享 ClusterIP Service 名（有接入端口时等于 DevBox 名），跨开关机保留 |
| `endpoints.ssh` / `endpoints.ports` | 北向访问地址；仅在 Operator 配置了网关时由它单写 |
| `stoppedAt` / `nonRunningSince` / `scheduledReleaseTime` | 停机时间、连续非运行起点、预计回收时间 |
| `archivedUsageSeconds` / `totalUsageSeconds` / `segments[]` | 计量台账；`segments` 最多 256 条，超出部分归档到 `archivedUsageSeconds` |
| `conditions[]` | `Ready`、`RootDiskReady`、`AccessReady`（仅配置网关时）、`Preempted`、`RetentionExpiring` |

`kubectl get devbox` 默认输出 `Phase`、`Ready`、`SSH`；`-o wide` 另显示 `State`、`StopReason`、`Node`、`Image`、`Ports`。

#### 创建后可变性

| 字段 | 可变性 | 说明 |
| --- | --- | --- |
| `resources` / `shmSizePercent` / `env` / `command` / `args` | 可改 | 重建 Pod 生效，根盘保留 |
| `volumes` / `nodeSelector` / `tolerations` / `scheduling` / `zone` | 可改 | 重建 Pod 生效 |
| `access.ssh.authorizedKeys` | 可改 | 热更新 Secret；从空到非空（或反向）会重建 Pod |
| `access.ports` | 可改 | 同步更新 Service 与路由，必要时重建 Pod |
| `rootDisk.size` | 仅扩容 | CEL 拒绝缩容；需 StorageClass `allowVolumeExpansion` |
| `rootDisk.storageClassName` | 根盘存在期间不可变 | 需 Webhook 校验；先 `ResetRootDisk` 才能更换 |
| `image` | 绑定摘要后锁定 | 需 Webhook 校验；先 Commit + Rebase、`Rebase` 或 `ResetRootDisk` |

未启用 Webhook 时，最后两项由 CRD CEL 无法覆盖的保护不生效（`rootDisk.size` 单调性与其余 CEL 规则始终生效）。

### DevBoxCommit

`spec` 整体不可变（`self == oldSelf`），每次提交都是一个独立、可审计的构建记录。

| 字段 | 取值 | 默认 | 说明 |
| --- | --- | --- | --- |
| `devBoxName` | string，必填 | — | 同命名空间源 DevBox |
| `destination.repository` | string，必填 | — | `registry/project/repo`，不得带 tag 或 digest |
| `destination.tags` | []string，1–16 | — | 推送标签，匹配 `^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$` |
| `consistency` | `Sync` \| `Freeze` \| `OfflineOnly` | `Sync` | `Sync`：容器内刷盘后打 CSI 快照；`Freeze`：`FIFREEZE` 后打快照；`OfflineOnly`：等 DevBox 停机后离线构建 |
| `compression` | `zstd` \| `gzip` \| `zstd:chunked` | `zstd` | docker 基础镜像只接受 `gzip` |
| `cleanPackageCache` | *bool | `true` | 剔除 apt archives 与 pip / uv / npm 缓存 |
| `excludePaths` | []string，≤128 | — | 追加的 upper 相对 glob |
| `changes` | object | — | 覆盖 OCI config：`author`、`comment`、`env`、`workingDir`、`cmd`；`DEVBOX_*` 为保留名 |
| `rebaseDevBox` | bool | `false` | 推送成功后清空 `upper/` 并切换底座；仅允许离线提交，且不能与 `consistency: Freeze` 组合 |
| `prewarmNode` | *bool | 随 `rebaseDevBox` | 推送成功后为源 DevBox 上次所在节点创建一次短期 `ImagePrewarm` |
| `ttlSecondsAfterFinished` | *int32，≥0 | — | 终态后自动删除本对象 |

`status`：`phase`（`Pending` / `Snapshotting` / `Building` / `Succeeded` / `Failed`）、`mode`（`OfflinePVC` / `OnlineSnapshot`）、`message`、`baseImageDigest`、`layerDiffID`、`layerSize`、`modelCacheBytes`、`digest`、`images[]`、`snapshotName`、`buildJobName`、`startTime`、`completionTime`、`conditions[]`。

行为：

- 同一 DevBox 的提交串行执行；已有 `Snapshotting` / `Building` 的提交时，新的提交停留在 `Pending`。
- Finalizer `devbox.scclabs.dev/commit` 保证临时 `VolumeSnapshot`（`<commit>-snapshot`）、克隆 PVC（`<commit>-ro`）与临时凭证（`<commit>-registry`）在成功、失败或被删除时都被清理。
- 在线提交需要根盘 StorageClass 在 `defaults.snapshotClassByStorageClass` 中有映射；没有映射时提交流程会等待 DevBox 停机后走离线路径。
- 根盘 CSI 驱动出现在 `--freeze-csi-drivers` 中时，在线 `Sync` 会自动升级为 `Freeze`，冻结窗口由 `--commit-freeze-timeout`（默认 30s）限定；窗口内未确认切点的快照被丢弃，提交以 `FreezeFailed` 失败。
- `upper/` 中检测到的模型缓存（如 `~/.cache/huggingface`）≥ 5 GiB 时发出 `LargeModelCache` Warning 事件，提示把权重移到共享 PVC。
- 离线提交期间请勿开机：构建 Job 正在只读挂载源 PVC，重新开机会因 RWO 卷 Multi-Attach 限制卡在 `Starting`。

### DevBoxOperation

`spec` 整体不可变，用于命令式操作，便于审计和单独授权。

| `type` | 前置条件 | 行为 |
| --- | --- | --- |
| `Restart` | `desiredState: Running` 且阶段为 `Running` / `Failed` | 删除并重建 Pod，根盘完整保留；存在 `status.pendingRebaseImage` 时一并完成 Rebase |
| `ResetRootDisk` | 阶段为 `Stopped` / `Failed` | 删除 `<name>-rootdisk` PVC，清空 `activeImageDigest`、`lastNodeName`、`pendingRebaseImage`；下次开机按当前 `spec.image` 重建根盘 |
| `Rebase` | 无 | 把 `status.pendingRebaseImage` 设为 `targetImage`（省略时为当前 `spec.image`），下次启动清空 `upper/` 并切换底座；运行中的 DevBox 立即重建 Pod |

- `targetImage` 仅允许 `type: Rebase`。
- 同一 DevBox 上的操作按创建顺序串行执行；执行中为 `Running`，排队为 `Pending`。
- 前置条件不满足时直接进入 `Failed`，原因在 `status.message`：`DevBoxNotRunning`、`DevBoxNotStopped`、`DevBoxNotFound`。
- 失败只记录在操作自身 `status`，不污染 `DevBox.status.phase`；`spec.volumes` 挂载的共享 PVC 不受影响。

```yaml
apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBoxOperation
metadata:
  generateName: pytorch-dev-restart-
spec:
  devBoxName: pytorch-dev
  type: Restart
  ttlSecondsAfterFinished: 3600
```

### ImagePrewarm

集群级资源，用 0-GPU Pod 在匹配节点上按并发上限预拉镜像。

| 字段 | 取值 | 默认 | 说明 |
| --- | --- | --- | --- |
| `image` | string，必填 | — | 要预拉的镜像 |
| `nodeSelector` | map | — | 只预热匹配节点 |
| `tolerations` | []Toleration，≤64 | — | 容忍 GPU 污点 |
| `imagePullSecrets` | []{name, namespace}，≤16 | — | `namespace` 省略时用预热命名空间；其他命名空间的 Secret 会在对象存续期间临时镜像过来 |
| `maxConcurrency` | int，1–200 | `5` | 同时拉取的节点数 |
| `pinImage` | bool | `false` | 每节点保留 5m CPU / 8Mi 内存 / 0 GPU 的哨兵 Pod，防 kubelet 镜像 GC |
| `ttlHoursAfterComplete` | int，≥0 | `0` | `Completed` 后 N 小时自动删除；`0` 不过期 |

`status`：`phase`（`Pending` / `Running` / `Completed` / `Degraded`）、`resolvedDigest`、`desiredNodes`、`warmedNodes`、`inProgressNodes`、`failedNodes`、`message`、`completedAt`、`conditions[]`。

预热 Pod 运行在 `--prewarm-namespace`（Helm `prewarm.namespace`；空则 `DEVBOX_NAMESPACE`，再空则 `devbox-system`），带 `devbox.scclabs.dev/imageprewarm=<name>`、`devbox.scclabs.dev/workload-role=helper` 标签，目标节点记录在注解 `devbox.scclabs.dev/prewarm-node`。新加入的匹配节点会自动补齐。

### 准入校验

CEL 规则（始终生效）：

1. `rootDisk.size` 大于 0 且单调不减。
2. `DEVBOX_*` 环境变量（`spec.env`、`changes.env`）不得被覆盖。
3. `volumes[]` 保留名、`mountPath` 规范化与唯一性、不得遮蔽 Operator 路径；只支持 `persistentVolumeClaim`。
4. `access.ports[]` 名称不为 `ssh`、端口唯一；配置 `authorizedKeys` 时不得占用 22。
5. `shmSizePercent` 取值 1–100。
6. `DevBoxCommit.spec`、`DevBoxOperation.spec` 不可变；`rebaseDevBox` 不能与 `Freeze` 组合；`targetImage` 只允许 `Rebase`。

Validating Webhook 额外执行（读取 `status`，CEL 无法表达）：

1. `rootDisk.storageClassName` 在根盘 PVC 存在期间不可变（允许把省略值回填为 `status.rootDisk.storageClassName`）。
2. 已绑定 `status.activeImageDigest` 时拒绝直接修改 `spec.image`；控制器自身的 Rebase 除外。

Helm Chart 默认 `webhook.enabled: false`，且不渲染 `ValidatingWebhookConfiguration`。启用方式见 [部署与配置](#部署与配置)。

## 生命周期与计量

### 状态机

```text
创建 (desiredState=Running)
        │
        ▼
    [Pending]（创建/等待 rootdisk PVC、HostKey Secret、Service）
        │
        ▼
   [Starting]（AllocatingResources → MountingStorage → PrepullingImage → PullingImage → StartingContainers）
   ╱    │    ╲
  ╱     │     ╲ 真实故障（Pod 失败/退出、镜像解析失败）
 ╱      ▼      ▼
抢占、  [Running]  [Failed]（desiredState 保持 Running，保留现场 Pod）
驱逐、    │
节点下线  │ desiredState=Stopped 或闲置超时
 ╲        ▼
  ╲   [Stopping]（SIGTERM：进程 20s 退出 + syncfs 刷盘，Pod 宽限期 30s）
   ╲      │
    ▼     ▼
     [Stopped]（stopReason: UserStopped | IdleTimeout | Preempted）
        │  ▲
        │  └─ desiredState=Running 重新开机
        ▼
  连续停机满 retention.daysAfterStop（默认 15 天）→ 自动释放
```

- 闲置超时与抢占会以独立 `fieldManager: devbox-lifecycle` 的 Server-Side Apply 把 `spec.desiredState` 改写为 `Stopped`，`status.stopReason` 记录原因；被抢占时另设 `Preempted=True` Condition 与 `Warning Preempted` Event。`spec` 与 `status` 始终一致。
- 真实故障不改写 `desiredState`：阶段为 `Failed`，闭合计量段（`NodeFailure`），保留现场 Pod 供排障，不计入停机保留倒计时。
- 控制器不会自动拉起被抢占的实例；把 `spec.desiredState` 改回 `Running` 即可在同一块根盘上重新调度。

### 开关机

```bash
kubectl patch devbox pytorch-dev --type=merge -p '{"spec":{"desiredState":"Stopped"}}'
kubectl patch devbox pytorch-dev --type=merge -p '{"spec":{"desiredState":"Running"}}'
```

关机立即删除 Pod 释放 GPU/CPU/内存，保留 rootdisk PVC、HostKey Secret、Service 与路由。

### 抢占式实例

DevBox 没有 `spot` / `preemptible` 字段：是否跑在抢占式容量上由 Kueue 队列标签（如 `kueue.x-k8s.io/queue-name: spot`）或外部 Webhook 注入的调度约束决定，控制器对任何队列的回收一视同仁。

Pod 被抢占或驱逐（`Reason=Preempted|Evicted`、`DisruptionTarget=True`）或节点带 `node.kubernetes.io/out-of-service:NoExecute` 污点时：

1. kubelet 发 SIGTERM；`devbox-init` 开始刷盘，给进程 20 秒退出，随后强杀进程组并做最终 `syncfs`。Pod 宽限期固定 30 秒。
2. DevBox 转为 `Stopped`，`stopReason: Preempted`，设置 `Preempted=True` 与 `Warning Preempted` Event，并把 `spec.desiredState` 推进为 `Stopped`。
3. 当前计量段立即闭合（`endReason: Preempted`），系统盘与共享盘完整保留。
4. 只有文件系统状态保留：内存中的进程、Jupyter kernel、tmux 会话必然丢失；长时训练请定期把 Checkpoint 写到 `spec.volumes`。

使用抢占式容量的前提：根盘必须是网络块存储；节点被突然回收时 RWO 卷可能需要等待强制 detach，期间重新开机会停留在 `Starting`。

### 闲置关机与停机保留

- `spec.lifecycle.idleShutdownMinutes > 0`：自开机或最近一次 `devbox.scclabs.dev/last-active` 心跳起超过阈值未活跃，自动关机（`stopReason: IdleTimeout`，计量段 `endReason: IdleTimeout`）。控制台 / WebSSH 应定期刷新该 RFC 3339 注解。
- 保留期是集群策略：`--retention-days-after-stop` / Helm `retention.daysAfterStop`，默认 15 天，`0` 关闭自动释放。`DevBox` 上没有对应字段。
- `status.scheduledReleaseTime = nonRunningSince + retention`；到期前 72h、24h 分别设置 `RetentionExpiring=True`（`ExpiringIn72h` / `ExpiringIn24h`）并发出 `Warning ShutdownRetentionExpiring` Event。
- 到期后闭合计量段（`endReason: Released`）、发出 `Released` Event 并删除 DevBox；根盘按 `retention.reclaim` 处理：`trash`（默认）打上 `voltrash.scclabs.dev/expire-at` 标签并解除 OwnerReference 交给 voltrash 回收站，`delete` 立即删除。
- 重新开机清零停机计时并清除预警。

### 计量台账

每次进入 `Running` 开启一条 `status.segments[]`，停机 / 故障 / 释放时闭合，记录 `nodeName`、`startTime`、`endTime`、`durationSeconds`、`endReason`（`UserStopped` / `IdleTimeout` / `Preempted` / `NodeFailure` / `Released`）与该段生效的资源快照。`totalUsageSeconds` 严格单调递增；只记录时长，不含价格或费用。

```bash
kubectl get devbox pytorch-dev -o jsonpath='{range .status.segments[*]}{.id}{"\t"}{.startTime}{"\t"}{.endTime}{"\t"}{.durationSeconds}s{"\t"}{.endReason}{"\n"}{end}'
```

## 持久化原理

### 根盘布局

```text
/mnt/.devbox-rootdisk/
├── upper/                  # OverlayFS upperdir：所有新增、修改与 whiteout
├── work/                   # OverlayFS workdir：必须与 upper/ 同文件系统
├── merged/                 # 组装后的新根，切根后成为 /
└── .meta/
    ├── base-image.json     # 锁定的基础镜像摘要与原始 Entrypoint/Cmd/Env 快照
    ├── generation.json     # 最近挂载时间、Rebase 世代与 cleanUnmount 标记
    └── opaque-dirs.json    # 关机/快照前刷新的 opaque 目录清单
```

`/workspace` 不是单独的挂载：它与 `/root`、`/opt` 一样位于 `upper/` 中，因此会随 Commit 打包，也会随 Rebase / `ResetRootDisk` 一起清空。需要独立生命周期的目录请通过 `spec.volumes` 挂载 PVC（例如 `mountPath: /workspace`）。旧版本根盘遗留的 `workspace/` 会在下次开机时自动迁移到 `upper/workspace`。

### devbox-init 启动流程

1. Operator 注入 `devbox-init` initContainer，把静态二进制拷到内存卷 `/run/devbox/devbox-init`，并把主容器 `command` 改写为 `["/run/devbox/devbox-init", "--", <原 entrypoint 与 cmd>]`。
2. 校验 `.meta/base-image.json`：当 `upper/` 非空时，Pod 的实际基础镜像摘要必须与锁定摘要一致，否则拒绝挂载。这防止底层 `lowerdir` inode 变化破坏 `upper/` 中的硬链接与动态库符号。
3. 创建私有挂载传播（`MS_PRIVATE|MS_REC`），把容器初始 `/` 只读 bind 到 `/run/devbox/base-lower`。
4. 挂载 overlay：`lowerdir=/run/devbox/base-lower,upperdir=<rootdisk>/upper,workdir=<rootdisk>/work,metacopy=off,index=off,redirect_dir=off`。
   - `metacopy=off`：`chmod` / `chown` 会把完整文件内容落进 `upper/`，保证后续非特权 `devbox-commit` 打包到的是完整数据而不是 0 字节空壳。
   - `index=off`：允许同一块 PVC 在不同节点间迁移，避免跨节点 `ESTALE`。
   - `redirect_dir=off`：显式禁止目录重定向，避免重命名底层目录时只在 `upper/` 写 `trusted.overlay.redirect` 而丢掉目录内容；代价是对底层目录调用 `rename(2)` / `link(2)` 会返回 `EXDEV`（`mv`、Python `shutil.move` 等会自动回退为拷贝+删除）。
5. 解析 `/proc/self/mountinfo`，把初始 `/` 下、不属于 `/mnt/.devbox-rootdisk` 与 `/run/devbox` 的子挂载按路径深度升序 `MS_BIND|MS_REC` 迁入 `merged`。这一步覆盖 `nvidia-container-toolkit` 注入的 `nvidia-smi`、`libcuda.so.*`、`/dev/nvidia*`、`/proc/driver/nvidia`，以及 `/dev/shm`、`/etc/hosts`、ServiceAccount 与共享存储 PVC。OverlayFS 的 `lowerdir` 不会穿透子挂载，缺少这一步会导致容器内找不到 GPU 驱动。
6. `pivot_root` 到 `merged`，懒卸载旧根并删除 `/.old_root`。此后用户无法直接访问 `upper/` 裸目录，避免误删 `.meta/` 或篡改 `workdir`。
7. `devbox-init` 继续作为 PID 1：启动受管进程（内置 SSH、用户命令），回收僵尸进程，转发信号。
8. 业务入口与内置 SSH 会话经 `devbox-init --exec-trimmed`，在 `no_new_privs` 下清除 `CAP_SYS_ADMIN`（保留 `SETUID`、`SETGID`、`SYS_CHROOT` 等包管理能力；bounding set 未收敛），业务进程既无法挂载文件系统，也无法通过 `/proc/1/fd` 读取裸盘；PID 1 保留 `CAP_SYS_ADMIN`，仅用于异常重启后的启动、在线 `--flush` / `--freeze` 与停机时刷新 `.meta/opaque-dirs.json`。

### 优雅停机与刷盘

收到 SIGTERM 后立即开始 `syncfs`，给受管命令 `--grace-period`（默认 20s）退出，超时强杀进程组，刷新 `.meta/opaque-dirs.json` 并做最终落盘。Pod 的 `terminationGracePeriodSeconds` 固定为 30s，保证最终刷盘在 kubelet SIGKILL 之前完成。

### Rebase 与清理

- **Rebase**：下次启动时校验新底座镜像就绪，原子清理旧 `upper/`、`work/`、`merged/` 并重写 `.meta/base-image.json`，`status.rebaseCount + 1`。
- **`ResetRootDisk`**：删除 PVC，下次开机重建全新根盘，同时清空 `activeImageDigest`、`lastNodeName`、`pendingRebaseImage`。这是不经过 Commit 更换 `spec.image` 或 `storageClassName` 的途径。
- `spec.volumes` 挂载的共享 PVC 在两种清理下都不受影响。

## 镜像固化

`upper/` 天然就是相对基础镜像的增量文件系统层，因此 `devbox-commit` 不需要拉取基础镜像层，只需要读取几 KB 的 Manifest/Config，流式生成一层 tar 并追加。

### 两种来源

```text
A（OfflinePVC）：DevBox Stopped
   rootdisk PVC（只读挂载）──────────────────────────────► Commit Job ──► Registry

B（OnlineSnapshot）：DevBox Running
   1. devbox-init 刷盘（Freeze 模式先 FIFREEZE）
   2. 创建 VolumeSnapshot <commit>-snapshot
   3. 等待切点确认（Freeze 模式随后解冻）
   4. 恢复只读临时 PVC <commit>-ro
   5. Commit Job（可调度到任意 CPU 节点）流式打包推送
   6. 删除临时 PVC、快照与凭证副本
```

### OverlayFS 元数据转换

| 场景 | `upper/` 物理表现 | OCI 层输出 |
| --- | --- | --- |
| 新增 / 修改文件 | 普通文件，完整内容与 mode/uid/gid | 普通 tar 条目 |
| 删除底层文件 | 字符设备 `major=0, minor=0` | 空文件 `.wh.<name>` |
| 删除底层目录并重建 | 目录带 `trusted.overlay.opaque=y` 或 `user.overlay.opaque=y` | 目录条目 + `.wh..wh..opq` |
| 硬链接 | 相同 `(dev, ino)` 且 `nlink > 1` | 首个路径写文件，其余写硬链接条目 |

`trusted.overlay.opaque` 只有持 `CAP_SYS_ADMIN` 的进程能读，因此 `devbox-init` 在异常恢复启动、在线 `--flush` / `--freeze` 刷盘与优雅停机时刷新 `.meta/opaque-dirs.json`，非特权的 `devbox-commit` 结合该清单与 `user.overlay.opaque` 判断。共享存储 `disk.img` 模式下，Commit Job 直接以用户态只读解析器读取 ext4（含内存中 jbd2 日志重放），不需要挂载块设备。

### 默认排除

- 运行时与临时目录：`tmp/**`、`var/tmp/**`、`run/**`、`var/run/**`、`proc/**`、`sys/**`、`dev/**`、`.old_root/**`
- 子挂载占位文件：`etc/hosts`、`etc/hostname`、`etc/resolv.conf`，以及 `nvidia-container-toolkit` 注入产生的 0 字节驱动占位文件
- 平台凭证：`etc/ssh/ssh_host_*_key*`、`run/secrets/**`、`var/run/secrets/**`，以及 `root/.ssh/authorized_keys` 中带 `# managed-by:devbox` 标记的行
- `cleanPackageCache: true` 时：`var/cache/apt/archives/*.deb` 及 pip / uv / npm 缓存

用户可通过 `excludePaths` 追加。

### Rebase 的约束

Rebase 只在离线提交时允许：在线快照之后用户继续写入的文件不在镜像里，清空 `upper/` 会静默丢失这些修改。若提交开始时 DevBox 仍有 Pod 持有根盘，提交以 `RebaseOnLiveCommit` 失败；CEL 同时拒绝 `rebaseDevBox` 与 `consistency: Freeze` 组合。

### 推送凭证隔离

成员对自身命名空间的 Secret 有读权限，因此推送凭证不能长期留在项目命名空间：

- 持久副本保存在 `<project>-build`（`--build-namespace-suffix`，Helm `build.namespaceSuffix`，默认 `-build`），成员无读取权限。
- Job 必须与源 PVC 同命名空间，因此每次构建只临时复制一份 `<commit>-registry`，构建结束即删除。
- 后缀设为空时凭证直接从项目命名空间读取，仅适用于成员无法读取该命名空间 Secret 的集群。

## 接入与安全

### SSH

- 内置 Go SSH 服务在切根后的主容器内运行，直通完整 rootfs、CUDA 环境与所有进程；不依赖镜像自带的 `sshd`，精简镜像开箱可连。
- 仅公钥认证；用户名任意，登录 shell 默认 `/bin/bash`（可由 `--ssh-shell` 覆盖）。
- HostKey 持久化在 `<name>-hostkey` Secret（`ssh_host_ed25519_key` / `.pub`），跨开关机与跨节点不变，客户端 `known_hosts` 不会报警。删除该 Secret 即可轮换。
- 配置 SSH 网关时，网关自身的身份公钥由 `--ssh-gateway-trusted-keys` 指向的 ConfigMap（键 `authorized_keys`）提供，Operator 只把它渲染进 Secret 的 `authorized_keys`，从不写入用户的 `spec`；轮换后无需重建 Pod。
- 支持交互式 Shell、`exec` 与 `direct-tcpip` 本地端口转发（`ssh -L`），但转发目标只允许回环地址（`localhost` / `127.0.0.0/8` / `::1`）；不实现 SFTP 与 agent/X11 转发。依赖 SFTP 的客户端请改用 `access.ports` 暴露 Web 端口（如 code-server）。

### HTTP / gRPC 端口

`spec.access.ports` 的每个端口都会发布到共享 ClusterIP `Service/<devbox>`，并声明 `appProtocol`（`http` / `grpc`）。配置了 HTTP 网关时，Operator 为每个端口创建 `HTTPRoute` 或 `GRPCRoute`，主机名为 `<port>-<devbox>-<namespace>.<domain>`，并在 `status.endpoints.ports` 发布 URL。

DevBox 不内置 JupyterLab 或任何 Web 服务；镜像或启动命令自行启动的服务只要监听 `0.0.0.0` 并通过 `access.ports` 暴露即可访问。Token / 密码由用户进程自行管理。

### 北向路由

网关选择是集群策略，通过 Manager 参数 / Helm values 配置：

| 参数 | Helm values | 作用 |
| --- | --- | --- |
| `--access-http-gateway=<ns>/<name>` | `access.httpGateway` | 每个 HTTP / gRPC 端口生成一条路由 |
| `--access-http-section` | `access.httpSection` | 绑定的 listener（`sectionName`）；空则绑定所有 |
| `--access-domain` | `access.domain` | 路由主机名后缀，配置 HTTP 网关时必填 |
| `--access-scheme` / `--access-public-port` | `access.scheme` / `access.publicPort` | 发布 URL 的协议与外部端口（如 `7443`） |
| `--access-ssh-gateway=<ns>/<name>` | `access.sshGateway` | 每个配置了公钥的 DevBox 生成一条 `sshgw` `SSHRoute`，用户名 `<devbox>-<namespace>` |
| `--access-ssh-host` | `access.sshHost` | 覆盖发布的 SSH 地址；空则取 `SSHGateway.status.addresses[0]` |
| `--ssh-gateway-trusted-keys=<ns>/<name>` | `access.sshTrustedKeys` | 网关身份公钥 ConfigMap |

- 路由以 SSA（`fieldManager: devbox`）写入，带指向 DevBox 的 controller OwnerReference 与 `devbox.scclabs.dev/devbox` 标签；删除端口或关闭 SSH 时只清理自有路由。
- 配置了任一网关时，Operator 是 `status.endpoints` 的唯一写者，且每个地址都来自它实际 apply 成功的路由；未配置网关时完全不碰该字段。
- `AccessReady` 汇总各路由的 `Accepted` 与 `ResolvedRefs`，原因：`RoutesAccepted`、`RoutePending`、`RouteRejected`、`RouteAPIUnavailable`（未安装 Gateway API / sshgw CRD）、`RouteApplyFailed`、`NoAuthorizedKeys`。路由失败只影响 Condition，30 秒后重试，不阻塞工作负载。
- 未安装 Gateway API 或 sshgw 时保持默认关闭即可零报错运行，使用 `kubectl port-forward` 直连。
- Chart 可选创建自己的 Gateway（`access.gateway.create: true`，默认 `gatewayClassName: agentgateway`、端口 `2233`），并可经 cert-manager 签发 TLS 证书。

### 安全边界

| 配置 | 取值 | 作用 |
| --- | --- | --- |
| `privileged` | `false` | 不暴露宿主机设备节点 |
| `hostNetwork` / `hostPID` / `hostIPC` | 全部 `false` | 隔离宿主机命名空间 |
| `hostPath` 卷 | 零使用 | 只挂载受管 PVC、emptyDir、Secret/ConfigMap |
| `capabilities.drop` | `["ALL"]` | 清空默认能力集 |
| `capabilities.add` | `CHOWN`、`DAC_OVERRIDE`、`FOWNER`、`FSETID`、`KILL`、`SETGID`、`SETUID`、`NET_BIND_SERVICE`、`SYS_ADMIN`、`SYS_CHROOT`、`MKNOD` | 支持 overlay 挂载、`pivot_root` 与包管理 |
| 切根后能力裁剪 | 业务入口与 SSH 会话经 `--exec-trimmed` 在 `no_new_privs` 下清除 `CAP_SYS_ADMIN`（保留 `SETUID`、`SETGID`、`SYS_CHROOT`；bounding set 未收敛） | 用户会话与业务子进程无法再挂载文件系统或经 `/proc/1/fd` 访问裸盘；PID 1 与 `kubectl exec` 进程仍保留容器级 `CAP_SYS_ADMIN` |
| `seccompProfile` | Pod 级 `Unconfined`、`initContainer` 单独 `RuntimeDefault` | `RuntimeDefault` 会以 `EPERM` 拒绝 `pivot_root`（`allowPrivilegeEscalation: false` 设置了 `no_new_privs`）；安全由能力收口承担。`initContainer` 与 Commit Job 不切根，保持 `RuntimeDefault` |
| `sysctls` | `net.ipv4.ping_group_range: "0 2147483647"`（可由 `--devbox-ping-group-range` 收敛为 `"0 0"`、设为 `"1 0"` 显式禁用或置空不注入） | Kubernetes Safe Sysctl，允许容器内通过无特权 `SOCK_DGRAM` ICMP 套接字执行 `ping`，无需授予 `CAP_NET_RAW` |
| `automountServiceAccountToken` | `false` | 容器内无 ServiceAccount Token |

Commit Job 全程 `privileged: false`、`capabilities.drop: ALL`、`seccompProfile: RuntimeDefault`、只读挂载源卷，不接触 `containerd.sock`，也不执行 `pivot_root`。

### RBAC

Chart 创建：

- `devbox-member-edit`：项目成员可创建 / 修改 / 删除 / 查看 `devboxes`、`devboxcommits`、`devboxoperations`（含 `/status`）。
- `devbox-member-view`：只读上述资源。
- 两者带 `workspace.scclabs.dev/aggregate-to-member: edit|view` 标签，由 `workspace` 项目 Operator 聚合；集群没有该 Operator 时可设 `rbac.memberRoles: false`。

`ImagePrewarm` 是集群级资源，不在项目角色内，由集群管理员管理。

## 大镜像加速与预热

PyTorch / CUDA 基础镜像常有 15–30 GB，冷启动瓶颈在下载、解压（gzip 单核）与逐层解包。DevBox 提供三层机制：

1. **节点缓存亲和**：`spec.scheduling.stickyNodeAffinity: true`（默认）把上次运行节点记为 `status.lastNodeName`，开机关机后以软亲和（weight 80）优先回到该节点；两阶段预拉取完成的节点权重为 100。软亲和不会阻塞调度。
2. **两阶段无卡预拉取**：`spec.scheduling.prepull`（默认 `Auto`）在满足条件时先用 0-GPU Pod `<name>-prepull` 拉取镜像，再创建正式 GPU Pod，避免空占 GPU 等镜像。触发条件：`spec.resources` 申请了 GPU、没有可用节点缓存该镜像、镜像大小达到 `--prepull-threshold`（默认 `20Gi`，`0` 关闭）。通过 `workspace.scclabs.dev/instance-type` 注入 GPU 的 DevBox 在 spec 中看不到 GPU 请求，不会触发。`status.imageCacheState` 与 `status.imageSizeBytes` 可观测。
3. **集群级预热**：`ImagePrewarm` 按 `maxConcurrency` 分批拉取，新节点自动补齐；`pinImage: true` 用轻量哨兵 Pod 防止 kubelet GC 清掉热门镜像。

节点侧建议（参考 [`deploy/node-tuning/`](deploy/node-tuning/)）：

- 把 `/var/lib/containerd` 放到独立本地 NVMe（建议 ≥ 2 TB），避免 GC 抖动。
- Kubelet：`imageGCHighThresholdPercent: 85`、`imageGCLowThresholdPercent: 70`、`imageMinimumGCAge: 24h`、`serializeImagePulls: false`、`maxParallelImagePulls: 5`。
- containerd：`discard_unpacked_layers = false`（Spegel P2P 生效前提）、`max_concurrent_downloads = 10`。
- Spegel：`resolveLatestTag: false`（DevBox 已按摘要拉取）。
- 提高 `kube-scheduler` 的 `ImageLocality` 插件权重。
- 可选：部署 `stargz-snapshotter`，用 `devbox-commit --compression=zstd:chunked` 产物做按需懒加载；叠层深度仍为 2，与 `devbox-init` 兼容。

平台规范上，权重与数据集应放在共享 PVC，不要在镜像里塞模型；Commit 检测到 `upper/` 中模型缓存 ≥ 5 GiB 时会发 `LargeModelCache` 事件。

## 共享存储根盘

集群只有 GPFS / VAST NFS / CephFS 等共享并行文件系统、没有块存储 CSI 时，可部署独立仓库 [`scclabs/loop-csi`](https://github.com/scclabs/loop-csi)（驱动名 `loop.csi.scclabs.dev`）。它把根盘存为共享池上的稀疏 ext4 镜像 `disk.img`，在节点上通过 loop 设备挂载，容器内仍是内核态 overlay。

选择原则：已有高性能块存储时优先块存储；loop-csi 是纯共享存储集群的补充后端。

DevBox 侧只需要三部分对接：

- **非特权用户态 ext4 解析**：Commit Job 以 `readOnlyMode: raw` 只读发布时，`/mnt/.devbox-rootdisk` 下没有 `upper/`，只有 `disk.img`；`devbox-commit` 直接 `pread` 解析超级块、inode、extent、HTree 目录、`inline_data`、xattr，并在内存中重放 jbd2 日志。
- **在线冻结协议**：`devbox-init --freeze` 执行 `syncfs` + `FIFREEZE`，配合 loop-csi 在冻结窗口内切快照。
- **Sync 自动升级为 Freeze**：根盘 PV 的 CSI 驱动在 `--freeze-csi-drivers` 中时（默认包含 `loop.csi.scclabs.dev` 与旧名 `loop.devbox.scclabs.dev`），在线 `Sync` 提交自动按 `Freeze` 执行。

Chart 配置：

```yaml
defaults:
  snapshotClassByStorageClass:
    block-nvme: csi-rbdplugin-snapclass
    block-vast-cs: vast-snapshot-cs
    devbox-loop-vast: loop-csi-snapclass
  freezeCSIDrivers:
    - loop.csi.scclabs.dev
    - loop.devbox.scclabs.dev
```

loop-csi StorageClass 需要 `readOnlyMode: raw` 与 `snapshotClass.allowLiveCopy: true`，用户侧只需把 `spec.rootDisk.storageClassName` 设为 `devbox-loop-vast`。没有 reflink 的后端（GPFS、NFSv3）在冻结窗口内做稀疏拷贝，写入量大时需要调大 `--commit-freeze-timeout`（经 `extraArgs`），或直接关机后离线提交。

旧的内置驱动名 `loop.devbox.scclabs.dev` 保留用于兼容存量 PV；自定义 loop-csi 驱动名时需同步加入 `freezeCSIDrivers`。

## 部署与配置

### 仓库结构与构建

```text
cmd/main.go                    Manager 入口（四个控制器 + 可选 Webhook）
cmd/devbox-init/               切根与 PID 1 辅助程序
cmd/devbox-commit/             流式 OCI 层构建器
api/v1alpha1/*_types.go        CRD Schema（含 kubebuilder 标记）
internal/controller/           Reconciler
internal/initroot/             overlay、子挂载、freeze、SSH 等
internal/ext4/                 非特权只读 ext4 解析
internal/commit/               层压缩与 OCI 推送
internal/webhook/v1alpha1/     准入校验与默认值
charts/devbox/                 Helm Chart（crds/ 由 make manifests 同步）
config/                        Kustomize 清单
deploy/examples/               示例 CR
deploy/node-tuning/            节点调优参考
test/e2e/                      Kind e2e
```

常用命令：

```bash
make build              # 构建 bin/manager（会先生成 manifests 与 deepcopy）
make build-init         # 静态编译 devbox-init（默认 linux/amd64）
make build-commit       # 静态编译 devbox-commit
make run                # 用当前 kubeconfig 在本地运行控制器
make docker-build IMG=<img>          # 管理器镜像
make docker-build-init IMG_INIT=<img>
make docker-build-commit IMG_COMMIT=<img>
```

三个镜像都必须构建为 `linux/amd64`（或目标集群架构），`GOARCH` 可覆盖。

### Helm values

| Value | 默认 | 对应参数 / 说明 |
| --- | --- | --- |
| `replicaCount` | `2` | 控制器副本数（Leader Election 生效） |
| `image.repository` / `image.tag` | `ghcr.io/scclabs/devbox` / Chart `appVersion` | 管理器镜像 |
| `init.image.repository` / `init.image.tag` | `ghcr.io/scclabs/devbox-init` / `appVersion` | 注入镜像 |
| `commit.image.repository` / `commit.image.tag` | `ghcr.io/scclabs/devbox-commit` / `appVersion` | 构建镜像 |
| `build.namespaceSuffix` | `-build` | `--build-namespace-suffix` |
| `retention.daysAfterStop` | `15` | `--retention-days-after-stop`，`0` 关闭 |
| `retention.reclaim` | `trash` | `--retention-reclaim`（`trash` / `delete`） |
| `prewarm.namespace` | `""` | `--prewarm-namespace`；空则 Operator 命名空间 |
| `prepull.threshold` | `20Gi` | `--prepull-threshold`，`0` 关闭 |
| `defaults.rootDiskStorageClass` | `""` | `--default-root-disk-storage-class`；**建议必填** |
| `defaults.snapshotClassByStorageClass` | `block-nvme: csi-rbdplugin-snapclass`、`block-vast-cs: vast-snapshot-cs` | `--registry-default-snapshot-class` |
| `defaults.freezeCSIDrivers` | `loop.csi.scclabs.dev`、`loop.devbox.scclabs.dev` | `--freeze-csi-drivers` |
| `defaults.pingGroupRange` | `"0 2147483647"` | `--devbox-ping-group-range`（`"0 0"` 仅 root，`"1 0"` 显式禁用，`""`/`null` 不注入；仅对新建/重启 Pod 生效） |
| `access.httpGateway` | `""` | `--access-http-gateway` |
| `access.httpSection` | `""` | `--access-http-section` |
| `access.sshGateway` | `""` | `--access-ssh-gateway` |
| `access.sshTrustedKeys` | `""` | `--ssh-gateway-trusted-keys` |
| `access.domain` | `""` | `--access-domain` |
| `access.scheme` | `https`（`access.gateway.create` 时随 TLS） | `--access-scheme` |
| `access.publicPort` | `0`（`gateway.create` 时为 `gateway.port`） | `--access-public-port` |
| `access.sshHost` | `""` | `--access-ssh-host` |
| `access.gateway.create` | `false` | 由 Chart 创建 Gateway |
| `access.gateway.name` / `gatewayClassName` / `port` | `devbox` / `agentgateway` / `2233` | Chart 创建的 Gateway |
| `access.gateway.tls.enabled` / `tls.secretName` | `false` / `<name>-tls` | Gateway listener TLS |
| `access.gateway.tls.certManager.enabled` / `issuerRef` / `dnsNames` | `false` / `ClusterIssuer` + 空名 / 由 hostname 推导 | cert-manager 证书 |
| `webhook.enabled` / `webhook.port` / `webhook.secretName` | `false` / `9443` / `webhook-server-cert` | 准入 Webhook |
| `metrics.enabled` / `metrics.service.port` | `true` / `8443` | metrics Service |
| `rbac.create` / `rbac.memberRoles` | `true` / `true` | 控制器 ClusterRole、项目聚合角色 |
| `leaderElection.enabled` | `true` | `--leader-elect` |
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

### Manager 参数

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
| `--registry-default-snapshot-class` | 空 | `storageClass=snapshotClass,...` |
| `--retention-reclaim` | `trash` | `trash` / `delete` |
| `--retention-days-after-stop` | `15` | `0` 关闭 |
| `--build-namespace-suffix` | `-build` | 凭证隔离命名空间后缀 |
| `--prewarm-namespace` | 空 | 回退 `DEVBOX_NAMESPACE`，再回退 `devbox-system` |
| `--prepull-threshold` | `20Gi` | `0` 关闭自动预拉取 |
| `--commit-freeze-timeout` | `30s` | 在线冻结窗口 |
| `--freeze-csi-drivers` | `loop.csi.scclabs.dev,loop.devbox.scclabs.dev` | 需要冻结的 CSI 驱动 |
| `--devbox-ping-group-range` | `"0 2147483647"` | DevBox Pod 的 `net.ipv4.ping_group_range` 安全 sysctl（`"0 0"` 仅 root，`"1 0"` 禁用，`""` 不注入） |
| `--access-http-gateway` / `--access-http-section` / `--access-domain` | 空 | HTTP / gRPC 路由 |
| `--access-scheme` / `--access-public-port` / `--access-ssh-host` | `https` / `0` / 空 | 发布地址 |
| `--access-ssh-gateway` / `--ssh-gateway-trusted-keys` | 空 | SSH 路由与网关公钥 |

另支持 controller-runtime 的 zap 参数（`--zap-log-level`、`--zap-devel` 等）。

### devbox-init 参数

通常由 Operator 注入，手工排障时才直接调用。

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `--install <path>` | — | 把自身拷到指定路径后退出（initContainer 用） |
| `--root` | `/mnt/.devbox-rootdisk` | 根盘挂载点 |
| `--image-ref` / `--image-digest` | 环境变量 `DEVBOX_BASE_IMAGE` / `DEVBOX_BASE_IMAGE_DIGEST` | 记录并校验基础镜像 |
| `--lower` | `/run/devbox/base-lower` | 只读 lowerdir |
| `--grace-period` | `20s` | SIGTERM 后受管命令的退出窗口 |
| `--rebase` | `false` | 清空 `upper/` 并锁定新底座 |
| `--shm-size-percent` | `0` | 按 cgroup 内存上限 remount `/dev/shm` |
| `--shm-auto-size` | `false` | 已废弃，等价于 `--shm-size-percent=50` |
| `--flush` | `false` | 刷盘后退出（在线提交前） |
| `--noop` | `false` | 立即退出 0（0-GPU 拉取 Pod） |
| `--hold` | `false` | 阻塞到 SIGTERM（ImagePrewarm 哨兵） |
| `--freeze` / `--thaw` | `false` | `FIFREEZE` / `FITHAW`；`--freeze` 打印 `frozen` 并阻塞到 stdin 关闭 |
| `--freeze-timeout` | `60s` | 自动解冻上限 |
| `--ssh-listen` | 空 | 内置 SSH 监听地址，如 `:22` |
| `--ssh-host-key` / `--ssh-authorized-keys` / `--ssh-shell` | `<ssh-dir>/…` / `<ssh-dir>/authorized_keys` / `/bin/bash` | SSH 配置 |
| `--` | — | 其后为受管的用户命令 |

`--freeze` 退出码：`0` 经 stdin 正常释放；`2` 从未冻结；`3` 被超时或信号提前解冻（快照无效）；`4` 解冻失败。

### devbox-commit 参数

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

### 启用准入 Webhook

Chart 只在 `webhook.enabled: true` 时让管理器提供 Webhook 服务，并挂载 `webhook.secretName` 指向的 TLS Secret（`tls.crt` / `tls.key`）。`ValidatingWebhookConfiguration` / `MutatingWebhookConfiguration` 需按集群实际服务名与命名空间从 [`config/webhook/manifests.yaml`](config/webhook/manifests.yaml) 自行注册（cert-manager 可负责证书注入）。未启用时，镜像锁定与 `storageClassName` 不可变这两条保护不生效。

### 升级与 CRD

- Chart 把 CRD 放在 `crds/`：Helm 只在首次安装时创建，**升级不会更新，卸载也不会删除**。升级包含 CRD 变更的版本时，需要手工 `kubectl apply -f config/crd/bases/`（或对应的渲染产物）。
- 管理器支持多副本；升级过程中 Leader 切换由 controller-runtime 处理。
- 删除 DevBox 会级联删除其 Pod、PVC、Secret、Service 与路由（根盘在保留期回收时除外）。

## 运维

日常检查：

```bash
kubectl -n devbox-system get deploy,pods
kubectl get devbox -A -o wide
kubectl get devboxcommit,devboxoperation -A
kubectl get imageprewarm
kubectl describe devbox <name>            # 事件、Conditions、stopReason
kubectl logs -n devbox-system deploy/devbox-controller-manager -f
```

关键可观测字段：`status.phase` / `startingStep`（启动卡在哪个阶段）、`status.message`、`status.imageCacheState`、`AccessReady`、`Preempted`、`RetentionExpiring`、`DevBoxCommit.status.message`、`ImagePrewarm.status.{desired,warmed,in_progress,failed}Nodes`。

常见 Event：`Preempted`、`IdleShutdown`、`ShutdownRetentionExpiring`、`Released`、`LargeModelCache`、`ImageResolutionFailed`。

容量与存储：

- 根盘在线扩容依赖 StorageClass `allowVolumeExpansion: true`；缩容不被允许。
- 停机保留期到期前确认 voltrash 回收站是否已部署；`retention.reclaim: delete` 会直接删除卷。
- `ResetRootDisk` 会清空整个根盘，包括 `/workspace`，共享 PVC 不受影响。

安全与凭证：

- 推送凭证只应存在于 `<project>-build` 或项目命名空间；构建结束临时副本会自动删除。
- 删除 `<name>-hostkey` Secret 会轮换 SSH HostKey，客户端需要清理 `known_hosts`。
- `devbox-init` 切根后业务进程与 SSH 会话无 `CAP_SYS_ADMIN`；不要在容器内依赖 `mount`（`kubectl exec` 进程不受此限制）。

## 开发、测试与发布

### 修改代码后的标准动作

```bash
make manifests        # 重新生成 CRD / RBAC，并同步到 charts/devbox/crds/
make generate         # 重新生成 DeepCopy
make fmt && make vet
make test             # 单元测试 + envtest（真实 API Server + etcd）
make lint             # golangci-lint
make lint-fix         # 自动修复
make helm-lint        # helm lint charts/devbox
make helm-template    # 渲染到 dist/helm.yaml
```

- 测试基于 Ginkgo + Gomega，配置见 `suite_test.go`；`make test` 需要 envtest 二进制（`make setup-envtest` 会下载）。
- e2e 测试需要 Kind：`make test-e2e`（自动创建并清理 `devbox-test-e2e` 集群），不要在开发或生产集群运行破坏性测试。
- 以下文件是生成物，禁止手工编辑：`config/crd/bases/*.yaml`、`config/rbac/role.yaml`、`config/webhook/manifests.yaml`、`charts/devbox/crds/*.yaml`、`**/zz_generated.*.go`、`PROJECT`。
- 新增 API / Webhook 使用 `kubebuilder create api` / `create webhook`，不要手写脚手架；不要删除 `// +kubebuilder:scaffold:*` 标记。
- 状态条件统一用 `metav1.Condition`，时间字段用 `metav1.Time`；控制器保持幂等，更新前重新 `Get`，为子资源设置 OwnerReference，用 `.Owns()` / `.Watches()` 触发调谐。

### 本地部署

```bash
make install                                   # 安装 CRD
make deploy IMG=<registry>/devbox:<tag>        # Kustomize 部署控制器
make helm-install VERSION=<tag> HELM_EXTRA_ARGS='--set defaults.rootDiskStorageClass=block-nvme'
```

本地运行时 `make run` 使用当前 kubeconfig，需要已安装 CRD，并显式传入 `--devbox-init-image`、`--devbox-commit-image` 与 `--default-root-disk-storage-class`。

### 发布

打 `v*` 标签触发流水线，产出 `linux/amd64`、`linux/arm64` 三个镜像与 OCI Chart：

- `ghcr.io/scclabs/devbox`
- `ghcr.io/scclabs/devbox-init`
- `ghcr.io/scclabs/devbox-commit`
- `oci://ghcr.io/scclabs/charts/devbox`

## 排障

**修改 `spec.image` 被拒绝**
根盘已绑定 `status.activeImageDigest`。保留环境切换底座：关机后创建 `rebaseDevBox: true` 的离线 `DevBoxCommit`；只换底座不要旧改动：`DevBoxOperation` `type: Rebase`（可选 `targetImage`）；连根盘也不要：关机后 `type: ResetRootDisk`，再改 `spec.image` 开机。

**`ResetRootDisk` 失败，`DevBoxNotStopped`**
只允许在 `Stopped` / `Failed` 阶段执行。先关机，等 `status.phase` 变为 `Stopped` 后新建一个操作对象（spec 不可变，失败对象不会重试）。

**Pod 很快 `Failed`，`the devbox command exited successfully`**
镜像的 `spec.command` 是短命令，DevBox 需要一个前台常驻 PID 1。移除短命令或改为长驻进程（如 `sleep infinity`）。

**`DevBoxCommit` 一直 `Pending`**
(a) 同一 DevBox 已有更早的提交在执行；(b) `OfflineOnly` 但 DevBox 未关机；(c) 根盘 StorageClass 没有映射 `VolumeSnapshotClass`，等待停机后离线提交。`kubectl describe devboxcommit` 查看 `status.message`。

**在线提交 `FreezeFailed`**
冻结窗口内未确认快照切点。调大 `--commit-freeze-timeout`（`extraArgs`），或关机后离线提交。检查根盘 CSI 驱动是否应加入 `--freeze-csi-drivers`。

**重新开机卡在 `Starting`**
常见于 RWO 卷尚未 detach（节点被突然回收、或离线 Commit Job 仍持有 PVC）。确认旧 Pod / Job 已结束，必要时等待卷强制 detach。

**`RootDiskStorageClassRequired`**
未设置 `--default-root-disk-storage-class`，且 DevBox 未写 `spec.rootDisk.storageClassName`。Operator 不会回退到集群默认 StorageClass。

**SSH 连不上**
确认 `access.ssh.authorizedKeys` 非空、Pod 为 `Running`；未配置网关时用 `port-forward svc/<name> 2222:22`。HostKey 轮换后客户端需清理 `known_hosts`。VS Code / Cursor 的文件传输依赖 SFTP，本内置服务不提供，请用 `access.ports` 暴露 code-server 等 Web 端口。

**`import torch` 很慢或首次启动很久**
查看 `status.imageCacheState`：`ColdPulling` 说明节点无缓存。确认 `stickyNodeAffinity` 开启、节点 containerd 保留压缩层（`discard_unpacked_layers = false`）、`ImagePrewarm` 已覆盖常用底座、镜像体积达到阈值时 `prepull` 生效。

**集群没有块存储 CSI**
部署 `scclabs/loop-csi`，使用它的 StorageClass，并把对应 `VolumeSnapshotClass` 加入 `defaults.snapshotClassByStorageClass`，见 [共享存储根盘](#共享存储根盘)。

## 许可

Apache License 2.0
