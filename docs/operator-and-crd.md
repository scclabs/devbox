# Operator 与 CRD 规范

API Group：`devbox.scclabs.dev/v1alpha1`（遵循 `*.scclabs.dev` 家族统一约定，由 Kubebuilder v4 脚手架生成）。

本组件引入四个 CRD：
1. **`DevBox`**（Namespaced，简称 `dbox`）：声明一台持久化交互式开发机的计算规格、根盘持久化存储、接入方式、生命周期期望与计量状态。
2. **`DevBoxCommit`**（Namespaced，简称 `dcommit`）：声明一次将指定 `DevBox` 当前根盘修改固化并推送至镜像仓库的不可变构建任务（模型对齐 `imgbuild.scclabs.dev/v1alpha1` `ImageBuild`）。
3. **`DevBoxOperation`**（Namespaced，简称 `dboxop`）：声明一次针对 `DevBox` 的不可变命令式操作（`Restart` / `ResetRootDisk` / `Rebase`）。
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
    kueue.x-k8s.io/queue-name: spot      # 抢占式容量由 Kueue 队列决定，DevBox 本身没有 spot/preemptible 字段
spec:
  displayName: "PyTorch 2.4 FlashAttn 开发机"
  desiredState: Running                  # Running | Stopped

  # 基础镜像（首次启动自动锁定 digest 到 status.activeImageDigest）
  image: cr.example.com/public/pytorch:2.4.0-cuda12.4-ubuntu22.04
  command: []                            # 为空时沿用原镜像 ENTRYPOINT/CMD；无常驻命令时兜底 sleep infinity
  env:
    - name: HF_ENDPOINT
      value: https://hf-mirror.com

  # 计算规格：标准 corev1.ResourceRequirements。只填 limits 时控制器把 requests 镜像为 limits（Guaranteed QoS）；
  # nvidia.com/gpu > 0 时自动设置 runtimeClassName: nvidia。
  # 留空且带 workspace.scclabs.dev/instance-type 注解/标签时，由外部 Pod Mutating Webhook 注入规格；
  # 两者都没有时默认 4 CPU / 8Gi。
  resources:
    limits:
      cpu: "8"
      memory: 32Gi
      nvidia.com/gpu: "1"
  shmSize: 16Gi                          # 可选；/dev/shm 为内存 emptyDir，省略时由 Linux 默认为容器内存上限的 50%
  zone: shandong-1                       # 可选可用区/站点标签约束

  # 调度约束
  nodeSelector:
    scclabs.dev/gpu: RTX-4090
  tolerations: []
  scheduling:
    stickyNodeAffinity: true             # 默认 true：优先调度回 status.lastNodeName 复用本地镜像缓存
    prepull: Auto                        # Auto | Always | Never：GPU 开发机先用 0-GPU Pod 预拉大镜像再申请 GPU
    affinity: {}                         # 可选 corev1.Affinity，与粘性/预拉节点偏好合并

  # 根文件系统持久化盘（OverlayFS upperdir + workdir）
  rootDisk:
    size: 50Gi                           # 默认 100Gi；只允许扩容（StorageClass allowVolumeExpansion=true）
    storageClassName: block-nvme         # 可选，默认取 Helm defaults.rootDiskStorageClass；必须为 RWO 网络块存储
                                         # 快照类由 Helm defaults.snapshotClassByStorageClass 按实际 StorageClass 映射
                                         # 停机保留期由 Helm retention.daysAfterStop 统一配置（默认 15 天）

  # 附加共享数据盘挂载（不进入镜像 Commit）
  volumes:
    - name: shared-data
      persistentVolumeClaim:
        claimName: project-shared-nvme
      mountPath: /root/shared-nvme
      readOnly: false

  # 交互接入配置
  access:                                # 存在即启用：authorizedKeys 非空才开启内置 sshd（22 端口）与 SSHRoute
    ssh:
      authorizedKeys:
        - "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI... user@laptop"
    ports:                               # 自定义 Web 端口暴露（TensorBoard / Gradio / Code-Server）
      - name: tensorboard
        port: 6006
        protocol: HTTP

  # 生命周期自动化策略
  lifecycle:
    idleShutdownMinutes: 0               # 0 关闭；>0 时自开机或 devbox.scclabs.dev/last-active 注解心跳起超过该时长即自动关机

status:
  observedGeneration: 3
  phase: Running                         # Pending | Starting | Running | Stopping | Stopped | Failed（被抢占记为 Stopped + stopReason: Preempted）
  stopReason: ""                         # 仅 Stopped 时：UserStopped | IdleTimeout | Preempted
  startingStep: ""                       # AllocatingResources | MountingStorage | PrepullingImage | PullingImage | StartingContainers
  message: ""

  # 镜像与根盘状态
  activeImage: cr.example.com/public/pytorch:2.4.0-cuda12.4-ubuntu22.04
  activeImageDigest: sha256:8f4e2c9a71b3...
  pendingRebaseImage: ""                 # DevBoxCommit rebaseDevBox=true 完成后写入，下次启动生效
  rootDiskPVC: kcs-mclsrexo-rootdisk
  rootDisk:
    storageClassName: block-nvme         # PVC 实际绑定的 StorageClass
  rebaseCount: 0

  # 运行实例与南向后端契约
  podName: kcs-mclsrexo                  # Pod 与 DevBox 同名（旧版 <name>-pod 会被自动接管）
  nodeName: gn-10-243-145-105
  lastNodeName: gn-10-243-145-105        # 停机后保留，用于粘性调度
  imageCacheState: Cached
  # 稳定 ClusterIP Service 名称（端口带 appProtocol: ssh/http/grpc）。
  serviceName: kcs-mclsrexo
  # 北向地址：仅在配置了 --access-http-gateway / --access-ssh-gateway 时由
  # Operator 单写，且每项都来自它实际 apply 的 HTTPRoute / GRPCRoute / SSHRoute。
  # 未配置网关时 Operator 不碰此字段。
  endpoints:
    ssh: team-a-kcs-mclsrexo@10.243.147.247:2222
    ports:
      tensorboard: https://tensorboard-kcs-mclsrexo-team-a.dev1.bz1.paratera.com:7443/

  # 停机与保留期倒计时
  stoppedAt: null
  nonRunningSince: null                  # 首次进入非运行态的时间，回到 Running 才清空
  scheduledReleaseTime: null             # = nonRunningSince + Helm retention.daysAfterStop × 24h

  # 计量台账（纯资源使用时长记录，不含价格或费用）
  totalUsageSeconds: 7200
  segments:
    - id: 1
      nodeName: gn-10-243-145-105
      startTime: "2026-11-11T08:00:00Z"
      endTime: "2026-11-11T10:00:00Z"
      durationSeconds: 7200
      endReason: UserStopped             # Running 段为空；闭合后为 UserStopped | IdleTimeout | Preempted | NodeFailure | Released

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
                           [Starting] (AllocatingResources → MountingStorage → PullingImage → StartingContainers)
                                │    ╲
                                ▼     ╲ (镜像拉取失败/切根校验失败)
                            [Running]  ▼
                             │  │   [Failed]
   (Pod 被抢占/驱逐或节点      │  │ (desiredState=Stopped 或闲置超时)
    out-of-service 回收)      │  ▼
                             │ [Stopping] (SIGTERM：进程 20s 退出 + syncfs 刷盘，Pod 宽限期 30s；删 Pod detach PVC)
                             │  │
                             ▼  ▼
                           [Stopped] ── stopReason: UserStopped | IdleTimeout | Preempted
                                │      （闲置超时与抢占由控制器把 spec.desiredState 推进为 Stopped）
                                │
                     (连续停机满保留期自动 GC 或用户主动删除)
                                ▼
                            (Deleted)
```

### 1.3 开关机与命令式操作

- 开关机只通过 `spec.desiredState: Running | Stopped`。闲置超时与抢占由控制器以 `fieldManager: devbox-lifecycle` 的 Server-Side Apply 把 `desiredState` 推进为 `Stopped`；真实故障（`Failed`）保持 `desiredState: Running`。
- v0.7 起不再支持 `devbox.scclabs.dev/action` / `devbox.scclabs.dev/rebase` 注解，v0.8 起不再支持 `spec.restartAt`；命令式操作统一使用不可变的 `DevBoxOperation`（见第 3 节）。

### 1.4 准入校验规则（CEL + ValidatingWebhook）

1. **`rootDisk.storageClassName` 不可变**：根盘存在后禁止修改（仅允许把空值回填为 `status.rootDisk.storageClassName`），需要迁移时执行 `DevBoxOperation`（`ResetRootDisk`）。
2. **`rootDisk.size` 单调不减**：只允许扩容（`self.size >= oldSelf.size`），禁止缩容。
3. **`spec.image` 保护**：`status.activeImageDigest` 已锁定后直接修改 `spec.image` 会被拒绝，提示先 `DevBoxCommit`，或执行 `DevBoxOperation`（`ResetRootDisk` / `Rebase`）后再切换基础镜像；控制器自身完成的 Rebase（`spec.image` 等于 `status.pendingRebaseImage`）除外。
4. **保留环境变量名保护**：禁止 `spec.env` 覆盖 `DEVBOX_*` 内部系统变量。
5. **保留卷名与挂载路径**：`spec.volumes[].name` 不得使用 `devbox-init` / `rootdisk` / `shm` / `ssh-hostkey`，`mountPath` 不得覆盖 `/mnt/.devbox-rootdisk`、`/run/devbox`、`/dev/shm`；只支持 `persistentVolumeClaim` 卷。
6. **端口保护**：配置了 SSH 公钥时 22 端口保留给内置 sshd，端口名 `ssh` 保留，端口号不可重复。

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

  # 目标仓库与标签（最终推送为 <registry>/<namespace>/<repository>:<tag>）
  destination:
    repository: devbox/pytorch-flashattn
    tags:
      - v1
      - cuda12.4-latest

  # 在线提交一致性与压缩选项
  consistency: Sync                      # Sync (默认, sync刷盘后打CSI快照) | Freeze (短暂fsfreeze+CSI快照) | OfflineOnly (要求必须Stopped)
  compression: zstd                      # zstd (默认, 解压与构建快) | gzip (最大兼容老旧客户端) | zstd:chunked (支持按需懒加载)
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

  # 提交成功后是否在下次启动时自动将该镜像设为 DevBox 新底座并清空 upper/（仅离线停机提交允许设为 true，防止在线快照后的写入丢失）
  rebaseDevBox: false
  prewarmNode: false                     # 推送成功后为来源开发机的上次节点创建短期 ImagePrewarm；省略时随 rebaseDevBox 取值
  ttlSecondsAfterFinished: 86400         # 可选，终态后自动删除本对象

status:
  phase: Succeeded                       # Pending | Snapshotting | Building | Succeeded | Failed
  mode: OnlineSnapshot                   # OfflinePVC | OnlineSnapshot
  message: ""
  baseImageDigest: sha256:8f4e2c9a71b3...
  layerDiffID: sha256:4a1b90e2c3d4...
  layerSize: 1482910208                  # 压缩后增量层字节数（约 1.38 GiB）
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

1. **同一 `DevBox` 提交串行化**：若同一 `devBoxName` 已有处于 `Snapshotting` / `Building` 阶段的 `DevBoxCommit`，新提交保持在 `Pending`（`reason: WaitingForActiveCommit`），避免并发生成冗余快照。
2. **快照期间防误删锁**：`DevBoxCommit` 添加 Finalizer `devbox.scclabs.dev/commit`。无论构建成功、失败还是中途被用户删除 CR，Operator 都确保构建命名空间中的临时 PVC、跨命名空间或同命名空间的 `VolumeSnapshot` 以及临时凭据被彻底清理，不留存储泄漏。
3. **停机期间提交锁**：当离线提交正在读取 `Stopped` 开发机的 rootdisk PVC 时，若用户此刻点击开机（`desiredState: Running`），`DevBoxReconciler` 检测到存在活跃离线 Commit Job，会在 `Starting`（`MountingStorage`）短暂等待 Commit 读取完毕释放 RWO 卷后再挂载启动，避免 RWO Multi-Attach 错误。

---

## 3. `DevBoxOperation` CRD 定义

`DevBoxOperation` 的 `spec` 整体不可变，每次操作一个对象，失败只记录在自身 `status` 中，不污染 `DevBox.status.phase`。

```yaml
apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBoxOperation
metadata:
  generateName: kcs-mclsrexo-reset-
  namespace: forge-demo
spec:
  devBoxName: kcs-mclsrexo
  type: ResetRootDisk                    # Restart | ResetRootDisk | Rebase
  # targetImage: cr.example.com/...      # 仅 Rebase 可填；省略时重新解析 DevBox 当前 spec.image
  ttlSecondsAfterFinished: 3600          # 可选，终态后自动删除本对象
status:
  phase: Succeeded                       # Pending | Running | Succeeded | Failed
```

| `type` | 允许的 DevBox 状态 | 效果 |
| --- | --- | --- |
| `Restart` | `spec.desiredState: Running`（含 `Failed`） | 删除并重建 Pod，保留根盘 |
| `ResetRootDisk` | `Stopped` / `Failed` | 删除根盘 PVC（`/workspace` 在内的全部根文件系统改动），清空 `status.activeImageDigest`，之后可更换 `spec.image` 或 `rootDisk.storageClassName` |
| `Rebase` | 任意 | 写入 `status.pendingRebaseImage` 并删除当前 Pod；下次启动时把底座切换到 `targetImage` 并清空 `upper/`（运行中的开发机会立即重启） |

`spec.volumes` 挂载的共享 PVC 不受 `ResetRootDisk` / `Rebase` 影响。

---

## 4. 连续停机超期回收（默认 15 天自动释放）

保留期由 Helm `retention.daysAfterStop`（manager 参数 `--retention-days-after-stop`，默认 `15`，`0` 关闭）统一配置，不再是 `DevBox` 字段。
1. 每当 `DevBox` 进入 `Stopped` 状态（无论 `stopReason` 是 `UserStopped`、`IdleTimeout` 还是 `Preempted`）时，若之前未处于非运行态，记录首次进入时间 `nonRunningSince`（停机原因之间切换不重置累计时长；只有真正恢复到 `Running` 才清零该计时器）。
2. 计算 `status.scheduledReleaseTime = nonRunningSince + daysAfterStop × 24h`。
3. 释放前预警：在距离 `scheduledReleaseTime` 剩余 72h、24h 时设置 `RetentionExpiring=True`（`reason: ExpiringIn72h` / `ExpiringIn24h`）并各发一次 Warning Event（`ShutdownRetentionExpiring`），供上层平台发送站内信或邮件。
4. 到期回收：闭合计量段（`endReason: Released`）并发出 `Released` Event；按 Helm `retention.reclaim` 处理根盘：`trash`（默认）为 rootdisk PVC 打上 `voltrash.scclabs.dev/expire-at` 标签移入 `voltrash` 回收站缓冲期，`delete` 随 `DevBox` 一起删除。
