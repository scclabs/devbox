# Operator 与 CRD 规范

API Group：`devbox.scclabs.dev/v1alpha1`（遵循 `*.scclabs.dev` 家族统一约定，由 Kubebuilder v4 脚手架生成）。

本组件引入四个 CRD：
1. **`DevBox`**（Namespaced，简称 `dbox`）：声明一台持久化交互式开发机的计算规格、根盘持久化存储、接入方式、生命周期期望与计量状态。
2. **`DevBoxCommit`**（Namespaced，简称 `dcommit`）：声明一次将指定 `DevBox` 当前根盘修改固化并推送至镜像仓库的不可变构建任务（模型对齐 `imgbuild.scclabs.dev/v1alpha1` `ImageBuild`）。
3. **`DevBoxOperation`**（Namespaced，简称 `dboxop`）：声明一次针对指定 `DevBox` 的不可变、可审计的一次性运维操作（`Restart` / `ResetRootDisk` / `Rebase`），见 1.3。
4. **`ImagePrewarm`**（Cluster-scoped，简称 `ipw`）：声明集群级 0-GPU 分批镜像预热任务。

---

## 1. `DevBox` CRD 定义

### 1.1 示例清单与全量字段结构

```yaml
apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBox
metadata:
  name: kcs-mclsrexo
  namespace: forge-demo
  labels:
    workspace.scclabs.dev/project: demo
    kueue.x-k8s.io/queue-name: spot      # 可选：抢占语义由 Kueue 队列 / PriorityClass 决定，DevBox 无抢占开关
spec:
  displayName: "PyTorch 2.4 FlashAttn 开发机"
  desiredState: Running                  # Running（默认）| Stopped；闲置超时与抢占也会由控制器改写为 Stopped

  # 基础镜像（首次启动自动锁定 digest 到 status.activeImageDigest）
  image: cr.example.com/public/pytorch:2.4.0-cuda12.4-ubuntu22.04
  imagePullSecrets:                      # 可选：同命名空间拉取凭证，用于解析摘要与拉取私有镜像（最多 16 个）
    - name: harbor-pull
  command: []                            # 为空时沿用原镜像 ENTRYPOINT/CMD；无常驻命令（或仅为裸 Shell）时兜底 sleep infinity
  args: []                               # 可选：覆盖镜像 CMD（或作为 command 的参数），语义同 Container.args
  env:
    - name: HF_ENDPOINT
      value: https://hf-mirror.com

  # 计算规格：标准 corev1.ResourceRequirements
  # - 只写 limits 即可，省略 requests 时控制器镜像为 requests（Guaranteed QoS）
  # - nvidia.com/gpu > 0 时自动设置 runtimeClassName: nvidia
  # - 整段留空时：带 workspace.scclabs.dev/instance-type 注解/标签则交由外部 Pod Mutating Webhook 注入，
  #   否则应用 4 CPU / 8Gi 默认值
  resources:
    limits:
      cpu: "8"
      memory: 32Gi
      nvidia.com/gpu: "1"
  shmSizePercent: 50                     # 可选：/dev/shm（内存型 emptyDir）占容器内存上限的百分比（1-100），默认 50

  # 调度约束：GPU 型号通过节点标签选择，无专用 GPU 型号字段
  zone: shandong-1                       # 可选，映射为 topology.kubernetes.io/zone
  nodeSelector:
    nvidia.com/gpu.product: RTX-4090
  tolerations: []
  scheduling:
    stickyNodeAffinity: true             # 默认 true：优先调度回 status.lastNodeName 复用本地镜像缓存
    prepull: Auto                        # Auto | Always | Never：spec.resources 申请 GPU 的开发机先用 0-GPU Pod 预拉大镜像再申请 GPU（instance-type Webhook 注入的 GPU 不可见，不触发）
    # affinity: {...}                    # 可选：多 GPU 型号 In 表达式等自定义亲和，与粘性/预拉取节点偏好合并

  # 根文件系统持久化盘（OverlayFS upperdir + workdir，含 /workspace 在内的整个根文件系统）
  rootDisk:
    size: 50Gi                           # 可选，默认 100Gi；支持在线扩容（StorageClass allowVolumeExpansion=true）
    storageClassName: block-nvme         # 可选，必须为 RWO 块存储；省略时使用 Operator 的 defaults.rootDiskStorageClass
                                         # 快照类按 Helm defaults.snapshotClassByStorageClass 映射；停机保留期为 Operator 级 retention.daysAfterStop

  # 附加共享数据盘挂载（不进入镜像 Commit）
  volumes:
    - name: shared-data
      persistentVolumeClaim:
        claimName: project-shared-nvme
      mountPath: /root/shared-nvme
      readOnly: false

  # 交互接入配置（存在即启用）
  access:
    ssh:
      authorizedKeys:                    # 非空即启用内置 SSH 服务（22 端口）；配置了 SSH 网关时同时生成 SSHRoute；留空即关闭 SSH
        - "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI... user@laptop"
    ports:                               # 非空即暴露自定义 Web 端口（TensorBoard / Gradio / Code-Server）
      - name: tensorboard
        port: 6006
        protocol: HTTP

  # 生命周期自动化策略
  lifecycle:
    idleShutdownMinutes: 0               # 0 关闭；>0 时自 devbox.scclabs.dev/last-active 心跳（或本次开机）起超时即自动关机

status:
  observedGeneration: 3
  phase: Running                         # Pending | Starting | Running | Stopping | Stopped | Failed
  stopReason: ""                         # 仅 Stopped 时有值：UserStopped | IdleTimeout | Preempted
  startingStep: ""                       # 仅 Starting 阶段有值：AllocatingResources | MountingStorage | PrepullingImage | PullingImage | StartingContainers
  message: ""

  # 镜像与根盘状态
  activeImage: cr.example.com/public/pytorch:2.4.0-cuda12.4-ubuntu22.04
  activeImageDigest: sha256:8f4e2c9a71b3...
  pendingRebaseImage: ""                 # DevBoxCommit rebaseDevBox=true 或 DevBoxOperation Rebase 后写入，下次启动生效
  rootDiskPVC: kcs-mclsrexo-rootdisk
  rootDisk:
    storageClassName: block-nvme         # 根盘 PVC 实际绑定的 StorageClass
  rebaseCount: 0

  # 运行实例与南向后端契约
  podName: kcs-mclsrexo                  # Pod 与 DevBox 同名（旧版 <name>-pod 会被自动接管）
  nodeName: gn-10-243-145-105
  lastNodeName: gn-10-243-145-105        # 跨停机保留，用于粘性节点缓存亲和；ResetRootDisk 时清空
  imageCacheState: CacheHit              # 本次启动获取镜像的方式：CacheHit | P2PPulling | Prepulling | ColdPulling；进入 Running 后保留不变
  imageSizeBytes: 21474836480            # 镜像 Manifest 各层压缩大小之和，用于判定是否两阶段预拉取
  prepullPodName: ""                     # 两阶段无卡预拉取期间的临时 0-GPU Pod（<name>-prepull）
  prepulledNode: ""                      # 已完成预拉取的节点，GPU Pod 优先调度到该节点
  # 稳定 ClusterIP Service 名称（端口带 appProtocol: ssh/http/grpc）。
  serviceName: kcs-mclsrexo              # 共享访问 Service，selector 为 devbox.scclabs.dev/devbox=<name> + devbox.scclabs.dev/role=workload
  # 北向地址：仅在配置了 --access-http-gateway / --access-ssh-gateway 时由
  # Operator 单写，且每项都来自它实际 apply 的 HTTPRoute / GRPCRoute / SSHRoute。
  # 未配置网关时 Operator 不碰此字段。
  endpoints:
    ssh: ssh://kcs-mclsrexo-forge-demo@10.243.147.247:2222
    ports:
      tensorboard: https://tensorboard-kcs-mclsrexo-forge-demo.dev1.bz1.paratera.com:7443/

  # 停机与保留期倒计时
  stoppedAt: null
  nonRunningSince: null                  # 本轮连续 Stopped 的起点，恢复 Running 后清空
  scheduledReleaseTime: null             # 进入 Stopped 后 = nonRunningSince + Operator retention.daysAfterStop

  # 计量台账（纯资源使用时长记录，不含价格或费用）
  archivedUsageSeconds: 0                # 超出 256 条窗口后被裁剪的已闭合段时长累计
  totalUsageSeconds: 7200                # = archivedUsageSeconds + 已闭合段时长之和
  segments:
    - id: 1
      nodeName: gn-10-243-145-105
      startTime: "2026-11-11T08:00:00Z"
      endTime: "2026-11-11T10:00:00Z"
      durationSeconds: 7200
      endReason: UserStopped             # Running 段为空；闭合后为 UserStopped | IdleTimeout | Preempted | NodeFailure | Released
      resources:                         # 该段生效的容器资源 limits（无 limits 时为 requests）快照
        cpu: "8"
        memory: 32Gi
        nvidia.com/gpu: "1"

  conditions:
    - type: RootDiskReady
      status: "True"
      reason: Bound
      lastTransitionTime: "2026-11-11T07:59:50Z"
    - type: Ready
      status: "True"
      reason: PodReady
      lastTransitionTime: "2026-11-11T08:00:00Z"
    - type: AccessReady                    # 仅在 Operator 拥有北向路由时出现
      status: "True"
      reason: RoutesAccepted               # 汇总各路由在网关上的 Accepted / ResolvedRefs
      lastTransitionTime: "2026-11-11T08:00:02Z"
```

### 1.2 状态机与流转规则

```text
                    创建 (desiredState=Running)
                                │
                                ▼
                            [Pending] (创建 PVC / HostKey Secret)
                                │
                                ▼
                           [Starting] (AllocatingResources → MountingStorage → PrepullingImage → PullingImage → StartingContainers)
                           ╱    │    ╲
 (Starting/Running 中被抢占、 ╱     │     ╲ (镜像解析失败/Pod 失败或退出等真实故障)
  驱逐或节点下线)          ╱       ▼      ▼
                       ╱    [Running] [Failed] (desiredState 保持 Running，保留现场 Pod)
                      ╱       │
                     ╱        │ (desiredState=Stopped 或闲置超时)
                    ╱         ▼
                   ╱     [Stopping] (SIGTERM：进程 20s 退出 + syncfs 刷盘，Pod 宽限期 30s；删 Pod detach PVC)
                  ╱           │
                 ▼            ▼
                    [Stopped] (stopReason: UserStopped | IdleTimeout | Preempted)
                        │   ▲
                        │   └── (desiredState=Running 重新开机 → Pending/Starting)
                        │
         (连续停机满 retention.daysAfterStop 天（默认 15）自动释放，或用户主动删除)
                        ▼
                    (Deleted)
```

- **`desiredState` 与 `phase` 保持一致**：闲置超时（`IdleTimeout`）与抢占（`Preempted`，由 Pod Eviction/Preemption/`DisruptionTarget` 或节点 `node.kubernetes.io/out-of-service:NoExecute` 污点判定）都会由控制器以独立 `fieldManager: devbox-lifecycle` 的 Server-Side Apply 把 `spec.desiredState` 改写为 `Stopped`，并在 `status.stopReason` 中记录原因；被抢占时额外设置 `Preempted=True` Condition 与 `Warning Preempted` Event。
- **真实故障不改写 `desiredState`**：`PodFailed`、`PodExited`、`ImageResolutionFailed` 等故障保持 `spec.desiredState: Running`、`status.phase: Failed`，闭合计量段（`endReason: NodeFailure`），保留现场 Pod 供排障，且不计入停机保留倒计时。
- 抢占后控制器**不会自动拉起**：用户把 `spec.desiredState` 改回 `Running` 即可重新调度。

### 1.3 一次性运维操作（`DevBoxOperation`）

开关机统一通过声明式的 `spec.desiredState`（`Running` / `Stopped`）完成；重启、重置系统盘、变基等命令式操作则拆分为独立的不可变 CR `DevBoxOperation`，便于审计并可单独授权：

```yaml
apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBoxOperation
metadata:
  name: kcs-mclsrexo-reset-20261111
  namespace: forge-demo
spec:
  devBoxName: kcs-mclsrexo               # 同命名空间的目标 DevBox
  type: ResetRootDisk                    # Restart | ResetRootDisk | Rebase
  # targetImage: cr.example.com/...      # 仅 type=Rebase 时允许；省略时重新解析目标 DevBox 当前 spec.image
  ttlSecondsAfterFinished: 3600          # 可选：进入 Succeeded/Failed 后 N 秒自动删除本对象
status:
  phase: Succeeded                       # Pending | Running | Succeeded | Failed
  message: "Deleted root disk kcs-mclsrexo-rootdisk of devbox kcs-mclsrexo"
  startTime: "2026-11-11T09:00:00Z"
  completionTime: "2026-11-11T09:00:01Z"
```

| `type` | 前置条件 | 行为 |
| --- | --- | --- |
| `Restart` | `spec.desiredState: Running`（`Running` 或 `Failed` 阶段） | 删除并重建开发机 Pod，根盘内容完整保留；若存在 `status.pendingRebaseImage`，则在本次重建时完成 Rebase |
| `ResetRootDisk` | `status.phase` 为 `Stopped` 或 `Failed` | 删除 `<name>-rootdisk` PVC（含 `/workspace` 在内的全部根文件系统改动），清空 `status.activeImageDigest`、`status.lastNodeName` 与 `status.pendingRebaseImage`；下次开机按当前 `spec.image` 重建根盘。这是**不经 Commit 直接更换 `spec.image` 或 `rootDisk.storageClassName`** 的途径 |
| `Rebase` | 无 | 将 `status.pendingRebaseImage` 设为 `targetImage`（省略时为当前 `spec.image`），下次启动时清空 `upper/`（`/workspace` 一并清空，仅 `spec.volumes` 保留）并切换底座，变基完成后控制器把 `spec.image` 改写为该镜像、`status.rebaseCount` 加 1；若开发机正在运行则立即重建 Pod 生效 |

- `spec` 整体不可变；同一 `DevBox` 上的多个 `DevBoxOperation` 按创建时间（同一时刻按名称）串行执行：控制器先把 `status.phase` 写为 `Running` 再动 `DevBox`，后来者在前序操作结束前保持 `Pending` 等待。
- `Restart` 只接受 `Running` / `Failed` 阶段，`Pending` / `Starting` 中的开发机会以 `DevBoxNotRunning` 失败。
- 失败只记录在 `DevBoxOperation` 自身 `status` 中，不污染 `DevBox.status.phase`；`spec.volumes` 挂载的共享 PVC 不受 `ResetRootDisk` / `Rebase` 影响。
- v0.7 起不再支持 `devbox.scclabs.dev/action` / `devbox.scclabs.dev/rebase` 注解，v0.8 起不再支持 `spec.restartAt`；命令式操作统一使用 `DevBoxOperation`。
- 前置条件不满足时操作直接进入 `Failed`（如 `DevBoxNotRunning`、`DevBoxNotStopped`、`DevBoxNotFound`），可通过 `status.message` 与 `Ready` Condition 查看原因。

### 1.4 准入校验规则（CEL + ValidatingWebhook）

> 第 1、3 条只由 Validating Webhook 执行（两者都要读取 `status`，CEL 无法表达）。Helm Chart 默认 `webhook.enabled: false`，且 Chart 目前不渲染 `ValidatingWebhookConfiguration`；未注册 Webhook 的集群中这两条保护不生效，需按 `config/webhook` 另行注册。其余规则由 CRD 内置 CEL 保证，始终生效。

1. **`rootDisk.storageClassName` 不可变**：根盘 PVC 存在期间禁止修改（仅允许把省略的值回填为 `status.rootDisk.storageClassName`），防止孤儿数据卷；如需更换，先执行 `ResetRootDisk`。
2. **`rootDisk.size` 单调不减**：只允许在线扩容（`self.size >= oldSelf.size`），禁止缩容。
3. **`spec.image` 保护**：当 `DevBox` 已绑定 `status.activeImageDigest` 时，直接修改 `spec.image` 会被 Webhook 拒绝并提示先通过 `DevBoxCommit` 保存镜像，或执行 `DevBoxOperation`（`ResetRootDisk` / `Rebase`）后再切换基础镜像；控制器自身完成的 Rebase（`spec.image` 等于 `status.pendingRebaseImage`）除外。
4. **保留环境变量名保护**：禁止 `spec.env` 覆盖 `DEVBOX_*` 内部系统变量。
5. **接入端口与卷校验**：`access.ports[].name` 不得为 `ssh`、端口号唯一，且配置了 `authorizedKeys` 时不得占用 22 端口；`volumes[]` 不得使用保留卷名（`devbox-init`、`rootdisk`、`shm`、`ssh-hostkey`），`mountPath` 须为规范化的非根绝对路径、彼此唯一，且不得遮蔽 `/mnt/.devbox-rootdisk`、`/run/devbox`、`/dev/shm`；只支持 `persistentVolumeClaim` 卷。
6. **`shmSizePercent` 取值 1–100**（设置时）。

---

## 2. `DevBoxCommit` CRD 定义

### 2.1 示例清单与全量字段结构

`DevBoxCommit` 的 `spec` 为**不可变（Immutable）**——每一次镜像保存都是一个独立的构建记录对象（对齐 `ImageBuild` 的 `+kubebuilder:validation:XValidation:rule="self == oldSelf"` 设计）。

```yaml
apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBoxCommit
metadata:
  name: commit-pytorch-flashattn-v1
  namespace: forge-demo
spec:
  # 来源开发机（位于同一 namespace）
  devBoxName: kcs-mclsrexo

  # 目标仓库与标签：repository 为完整的 registry/project/repo（不含 tag 或 digest），按原样推送为 <repository>:<tag>
  destination:
    repository: cr.example.com/forge-demo/devbox/pytorch-flashattn
    tags:                                # 至少 1 个、最多 16 个，每个须匹配 ^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$
      - v1
      - cuda12.4-latest

  # 在线提交一致性与压缩选项
  consistency: Sync                      # Sync (默认, sync刷盘后打CSI快照) | Freeze (短暂fsfreeze+CSI快照) | OfflineOnly (要求必须Stopped)
  compression: zstd                      # zstd (默认, 解压与构建快) | gzip (最大兼容老旧客户端) | zstd:chunked
  cleanPackageCache: true                # 默认清理 /var/cache/apt/archives/*.deb 与 pip http 缓存
  excludePaths:                          # 在默认排除规则外追加排除的相对根路径 glob
    - "root/scratch/**"

  # 可选镜像配置覆盖（追加到基础镜像 Config 上）
  changes:
    author: "alice@example.com"
    comment: "Installed flash-attn 2.7.0 and transformers 4.48"
    env:
      - name: CONDA_DEFAULT_ENV
        value: llm
    workingDir: /root

  # 提交成功后是否在下次启动时自动将该镜像设为 DevBox 新底座并清空 upper/（仅离线停机提交允许设为 true，防止在线快照后的写入丢失：
  # CEL 拒绝与 consistency: Freeze 组合；若构建开始时 DevBox 仍有 Pod 持有根盘，提交以 RebaseOnLiveCommit 失败）
  rebaseDevBox: false
  prewarmNode: false                     # 推送成功后在源 DevBox 上次所在节点预热新镜像；省略时随 rebaseDevBox 取值
  ttlSecondsAfterFinished: 86400         # 可选：进入 Succeeded/Failed 后 N 秒自动删除本对象

status:
  phase: Succeeded                       # Pending | Snapshotting | Building | Succeeded | Failed
  mode: OnlineSnapshot                   # OfflinePVC | OnlineSnapshot
  message: ""
  baseImageDigest: sha256:8f4e2c9a71b3...
  layerDiffID: sha256:4a1b90e2c3d4...
  layerSize: 1482910208                  # 压缩后增量层字节数（约 1.38 GiB）
  modelCacheBytes: 0                     # upper/ 中检测到的模型缓存（如 ~/.cache/huggingface）未压缩字节数；≥ 5 GiB 时发出 LargeModelCache Warning Event
  digest: sha256:e9c1778a02f4...         # 新镜像 Manifest Digest
  images:
    - cr.example.com/forge-demo/devbox/pytorch-flashattn:v1
    - cr.example.com/forge-demo/devbox/pytorch-flashattn:cuda12.4-latest
  snapshotName: ""                       # 构建期间创建的临时 VolumeSnapshot，结束后已清理
  buildJobName: commit-pytorch-flashattn-v1-8x9k
  startTime: "2026-11-11T09:30:00Z"
  completionTime: "2026-11-11T09:31:12Z"
  conditions:
    - type: Ready
      status: "True"
      reason: Pushed
      lastTransitionTime: "2026-11-11T09:31:12Z"
```

### 2.2 并发互斥与垃圾回收（GC）

1. **同一 `DevBox` 提交串行化**：若同一 `devBoxName` 已有处于 `Snapshotting` / `Building` 阶段的 `DevBoxCommit`，新提交保持在 `Pending`（`status.message` 为 `Waiting for an earlier commit of <devbox> to finish`），避免并发生成冗余快照。
2. **快照期间防误删锁**：`DevBoxCommit` 添加 Finalizer `devbox.scclabs.dev/commit`。无论构建成功、失败还是中途被用户删除 CR，Operator 都确保项目命名空间中的临时 `VolumeSnapshot`（`<commit>-snapshot`）、快照恢复的只读 PVC（`<commit>-ro`）以及临时凭据副本（`<commit>-registry`）被彻底清理，不留存储泄漏。
3. **离线提交期间开机**：`DevBoxReconciler` 目前**不会**检测活跃的离线 Commit Job。离线提交正在只读挂载 `Stopped` 开发机的 rootdisk PVC 时若重新开机，开发机 Pod 只能依赖 RWO 卷的 Multi-Attach 限制停留在 `Starting`（跨节点时），直到 Commit Job 结束释放卷；为保证镜像一致，离线提交完成前请勿开机。提交结束时若开发机已有 Pod，`rebaseDevBox` 不会写入 `status.pendingRebaseImage`（原因记录在 `status.message`）。

---

## 3. `ImagePrewarm` CRD 定义

`ImagePrewarm` 为集群级（Cluster-scoped）资源，用 0-GPU Pod 按并发上限在匹配节点上预拉取镜像，新加入的匹配节点会自动补齐。

```yaml
apiVersion: devbox.scclabs.dev/v1alpha1
kind: ImagePrewarm
metadata:
  name: official-pytorch-25-08-py3
spec:
  image: nvcr.io/nvidia/pytorch:25.08-py3    # 必填
  nodeSelector:                              # 可选：只预热标签匹配的节点
    nvidia.com/gpu.present: "true"
  tolerations:                               # 可选：容忍 GPU 污点（最多 64 条）
    - key: nvidia.com/gpu
      operator: Exists
  imagePullSecrets:                          # 可选（最多 16 个）：namespace 省略时取 Operator 的预热命名空间；
    - name: harbor-pull                      # 其他命名空间的 Secret 会在本对象存续期间临时同步到预热命名空间
      namespace: team-a
  maxConcurrency: 5                          # 默认 5，取值 1–200：同时拉取的节点数上限
  pinImage: true                             # 每节点保留 5m CPU / 8Mi 内存 / 0 GPU 的 sleep 哨兵 Pod，防止 kubelet 镜像 GC
  ttlHoursAfterComplete: 0                   # Completed 后 N 小时自动删除本对象，0 表示不过期
status:
  phase: Completed                           # Pending | Running | Completed | Degraded
  resolvedDigest: sha256:8f4e2c9a71b3...
  desiredNodes: 32
  warmedNodes: 32
  inProgressNodes: 0
  failedNodes: 0
  message: ""
  completedAt: "2026-11-11T10:00:00Z"
```

- 预热 Pod 运行在 Manager 参数 `--prewarm-namespace`（Helm `prewarm.namespace`，默认 Operator 所在命名空间）中，带 `devbox.scclabs.dev/imageprewarm=<name>`、`devbox.scclabs.dev/workload-role=helper` 标签，目标节点记录在注解 `devbox.scclabs.dev/prewarm-node`。
- `DevBoxCommit` 的 `prewarmNode` 会在推送成功后自动创建一个针对源 DevBox 上次所在节点的短期 `ImagePrewarm`。

---

## 4. 连续停机超期回收（默认 15 天自动释放）

对齐 `ai-prd` §3.1 与 §6.2 规则。保留期是 Operator 级集群策略，不在 `DevBox` spec 中声明：由 Manager 参数 `--retention-days-after-stop`（Helm `retention.daysAfterStop`，默认 `15`，`0` 关闭自动释放）与 `--retention-reclaim`（Helm `retention.reclaim`，`trash` | `delete`，默认 `trash`）配置。

1. 每当 `DevBox` 进入 `Stopped` 状态（无论 `stopReason` 为 `UserStopped`、`IdleTimeout` 还是 `Preempted`）时，若之前未处于停机态，记录首次进入时间 `status.nonRunningSince`；`Stopped` 期间原因变化不重置累计时长，只有真正恢复到 `Running` 才清零该计时器。`Failed`（`desiredState` 仍为 `Running`）、`Starting`、`Stopping` 不计入倒计时。
2. 计算 `status.scheduledReleaseTime = nonRunningSince + retention.daysAfterStop * 24h`（默认 15 天）。
3. 释放前预警：在距离 `scheduledReleaseTime` 剩余 72h、24h 时设置 `RetentionExpiring=True` Condition（`reason: ExpiringIn72h` / `ExpiringIn24h`）并各发出一次标准 K8s Warning Event（`ShutdownRetentionExpiring`），供上层平台消费发送站内信或邮件。
4. 到期回收：到达 `scheduledReleaseTime` 后，Operator 闭合计量段（`endReason: Released`）并发出 `Released` Event 后删除 `DevBox`；rootdisk PVC 按 `retention.reclaim` 处理——`trash`（默认）为其打上 `voltrash.scclabs.dev/expire-at` 标签并解除 OwnerReference 移入 `voltrash` 回收站缓冲期，`delete` 则直接删除。
