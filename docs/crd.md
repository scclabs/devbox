# CRD 参考与生命周期（`devbox.scclabs.dev/v1alpha1`）

| CRD | Scope | 简称 | 用途 |
| --- | --- | --- | --- |
| `DevBox` | Namespaced | `dbox` | 一台持久化交互式开发机 |
| `DevBoxCommit` | Namespaced | `dcommit` | 一次不可变的镜像固化任务 |
| `DevBoxOperation` | Namespaced | `dboxop` | 一次不可变的运维操作 |
| `ImagePrewarm` | Cluster | `ipw` | 集群级 0-GPU 镜像预热 |

---

## DevBox

### spec 字段

| 字段 | 类型 / 取值 | 默认 | 说明 |
| --- | --- | --- | --- |
| `displayName` | string，≤128 | — | 控制台展示名 |
| `desiredState` | `Running` \| `Stopped` | `Running` | 声明式开关机。闲置超时与抢占也会由控制器以独立 fieldManager 改写为 `Stopped` |
| `image` | string，必填 | — | 基础镜像。首次启动把解析出的不可变摘要写入 `status.activeImageDigest` |
| `imagePullSecrets` | []LocalObjectReference，≤16 | — | 同命名空间拉取凭证 |
| `command` / `args` | []string，≤64 / ≤128 | — | 覆盖镜像 ENTRYPOINT/CMD；无常驻命令时兜底 `sleep infinity` |
| `env` | []EnvVar，≤128 | — | 追加环境变量；`DEVBOX_*`、`NVIDIA_*`、`LD_PRELOAD`、`LD_AUDIT`、`LD_LIBRARY_PATH` 为保留/禁用名 |
| `resources` | `corev1.ResourceRequirements` | 见说明 | 只写 `limits` 时自动镜像为 `requests`（Guaranteed QoS）；`nvidia.com/gpu > 0` 自动 `runtimeClassName: nvidia`；整段留空时：带 `workspace.scclabs.dev/instance-type` 注解/标签则留给外部 Pod Mutating Webhook 注入，否则应用 `4 CPU / 8Gi` |
| `shmSizePercent` | int，1–100 | `50` | 内存型 `emptyDir` `/dev/shm` 占容器内存上限的百分比。已知内存上限时写入 `sizeLimit`；由 Webhook 注入内存时通过 `overlay.nri.scclabs.dev/shm-size-percent.devbox` 调整 |
| `zone` | string | — | 映射为 `topology.kubernetes.io/zone`，与 `nodeSelector` 合并，冲突以 `nodeSelector` 为准 |
| `rootDisk.size` | Quantity | `100Gi` | 根盘大小；只允许扩容（CEL） |
| `rootDisk.storageClassName` | string | Operator 默认值 | 必须为 RWO 块存储；根盘 PVC 存在期间不可变（需 Webhook） |
| `rootDisk.fromSnapshot` | string | — | 可选：首次创建根盘 PVC 时从同命名空间已就绪的 `VolumeSnapshot` 秒级 CoW 克隆 |
| `volumes` | []DevBoxVolume，≤32 | — | 额外挂载（`persistentVolumeClaim` 或只读内存 `secret` 二选一），**不进入 Commit**；名称不得为 `devbox-init`、`rootdisk`、`docker-data`、`shm`、`ssh-hostkey`；禁止引用受管 PVC（`*-rootdisk`/`*-docker`/`managed-by=devbox`）与受管 Secret（`*-hostkey`/`*-registry`/`managed-by=devbox`）；`mountPath` 必须为规范化绝对路径、不可重复、不可遮蔽 `/mnt/.devbox-rootdisk`、`/mnt/.devbox-docker`、`/run/devbox`、`/run/devbox-ssh`、`/run/devbox-docker`、`/dev/shm`、`/proc`、`/sys`、`/dev` |
| `docker.enabled` | bool | `false` | 按需启用内置 Pod 级 Docker Engine（需集群部署 `scclabs/docker-nri` 且开启 `--enable-docker`）；未开启时 `Ready=False (Reason=DockerDisabled)`。内层容器禁用 `--device-cgroup-rule`、带 `DriverOpts` 的 volume 与外部日志驱动（仅支持 `json-file`/`local`/`none`），`--oom-score-adj < 0`、`--ulimit`、`--shm-size` 与 `docker update` 自动钳制在当前 Pod 边界内 |
| `docker.dataDisk.size` | Quantity | `50Gi`（声明 `dataDisk` 时） | 可选持久化 Docker 数据块盘（`<name>-docker` PVC，采用 `overlay2` 驱动，跨关机与跨节点持久保留镜像、容器 `upperdir` 与 Volume）；仅允许扩容（CEL）。省略整段 `dataDisk` 时走无状态宿主机 `containerd` 极速模式 |
| `docker.dataDisk.storageClassName` | string | 继承根盘 StorageClass | 必须为 RWO 块存储；`<name>-docker` PVC 存在期间不可变（需 Webhook） |
| `access.ssh.authorizedKeys` | []string，≤64 | — | 非空即启用内置 SSH（22 端口）；留空关闭 |
| `access.ports` | []DevBoxPort，≤16 | — | 额外 HTTP/gRPC 端口；`name` ≤15 字符且不得为 `ssh`，端口号唯一，`protocol` 为 `HTTP`（默认）或 `GRPC` |
| `lifecycle.idleShutdownMinutes` | int，≥0 | `0` | 超过该时长无活跃心跳则自动关机；`0` 关闭 |
| `nodeSelector` | map | — | 透传给 Pod，也是选择 GPU 型号的方式 |
| `tolerations` | []Toleration，≤64 | — | 透传给 Pod（禁止空 key `Exists` 及 `control-plane`/`master` 容忍） |
| `scheduling.stickyNodeAffinity` | *bool | `true` | 优先调度回 `status.lastNodeName`（软亲和，weight 80）复用节点镜像缓存 |
| `scheduling.prepull` | `Auto` \| `Always` \| `Never` | `Auto` | GPU 开发机在申请 GPU 前先用 0-GPU Pod 预拉大镜像 |
| `scheduling.affinity` | *corev1.Affinity | — | 自定义亲和；与粘性 / 预拉取节点偏好合并 |

`access` 采用存在即启用语义：没有 `ssh.enabled` / `http.enabled` 开关，也没有多网关 profile。外部网关路由属于集群配置，不在 `DevBox` spec 中声明。

### status 字段

| 字段 | 说明 |
| --- | --- |
| `phase` | `Pending` / `Starting` / `Running` / `Stopping` / `Stopped` / `Failed` |
| `stopReason` | 仅在 `Stopped` 时：`UserStopped` / `IdleTimeout` / `Preempted` |
| `startingStep` | 仅在 `Starting` 时：`AllocatingResources` / `MountingStorage` / `PrepullingImage` / `PullingImage` / `StartingContainers` |
| `activeImage` / `activeImageDigest` | 当前使用的基础镜像与锁定的不可变摘要 |
| `pendingRebaseImage` | 下次启动时生效的 Rebase 目标镜像 |
| `rootDiskPVC` / `rootDisk.storageClassName` | 根盘 PVC 名与实际绑定的 StorageClass |
| `dockerDiskPVC` / `dockerDisk.storageClassName` | 持久化 Docker 数据盘 PVC 名（`<name>-docker`）与实际绑定的 StorageClass |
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

### 创建后可变性

| 字段 | 可变性 | 说明 |
| --- | --- | --- |
| `resources` / `shmSizePercent` / `env` / `command` / `args` | 可改 | 重建 Pod 生效，根盘保留 |
| `volumes` / `docker` / `nodeSelector` / `tolerations` / `scheduling` / `zone` | 可改 | 重建 Pod 生效 |
| `access.ssh.authorizedKeys` | 可改 | 热更新 Secret；从空到非空（或反向）会重建 Pod |
| `access.ports` | 可改 | 同步更新 Service 与路由，必要时重建 Pod |
| `rootDisk.size` / `docker.dataDisk.size` | 仅扩容 | CEL 拒绝缩容；需 StorageClass `allowVolumeExpansion` |
| `rootDisk.storageClassName` / `docker.dataDisk.storageClassName` | 卷存在期间不可变 | 需 Webhook 校验；先 `ResetRootDisk` 才能更换或移除 `dataDisk` |
| `image` | 绑定摘要后锁定 | 需 Webhook 校验；先 Commit + Rebase、`Rebase` 或 `ResetRootDisk` |

未启用 Webhook 时，最后两项由 CRD CEL 无法覆盖的保护不生效（`rootDisk.size` 单调性与其余 CEL 规则始终生效）。

---

## DevBoxCommit

`spec` 整体不可变（`self == oldSelf`），每次提交都是一个独立、可审计的构建记录。`upper/` 天然是相对基础镜像的增量文件系统层，`devbox-commit` 只需要读取几 KB 的 Manifest/Config，流式生成一层 tar 并追加。

| 字段 | 取值 | 默认 | 说明 |
| --- | --- | --- | --- |
| `devBoxName` | string，必填 | — | 同命名空间源 DevBox |
| `destination.repository` | string，必填 | — | `registry/project/repo`，不得带 tag 或 digest |
| `destination.tags` | []string，1–16 | — | 推送标签，匹配 `^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$` |
| `consistency` | `Sync` \| `Freeze` \| `OfflineOnly` | `Sync` | `Sync`：容器内 `syncfs` 刷盘后打 CSI 快照；`Freeze`：仅限支持宿主机侧快照冻结的 CSI 驱动（如 `loop.csi.scclabs.dev`）；`OfflineOnly`：等 DevBox 停机后离线构建 |
| `compression` | `zstd` \| `gzip` \| `zstd:chunked` | `zstd` | docker 基础镜像只接受 `gzip` |
| `cleanPackageCache` | *bool | `true` | 剔除 apt archives 与 pip / uv / npm 缓存 |
| `excludePaths` | []string，≤128 | — | 追加的 upper 相对 glob |
| `changes` | object | — | 覆盖 OCI config：`author`、`comment`、`env`、`workingDir`、`cmd`；禁配 `DEVBOX_*`、`NVIDIA_*`、`LD_PRELOAD`、`LD_AUDIT`、`LD_LIBRARY_PATH` |
| `rebaseDevBox` | bool | `false` | 推送成功后清空 `upper/` 并切换底座；仅允许离线提交，且不能与 `consistency: Freeze` 组合 |
| `prewarmNode` | *bool | 随 `rebaseDevBox` | 推送成功后为源 DevBox 上次所在节点创建一次短期 `ImagePrewarm` |
| `ttlSecondsAfterFinished` | *int32，≥0 | — | 终态后自动删除本对象 |

`status`：`phase`（`Pending` / `Snapshotting` / `Building` / `Succeeded` / `Failed`）、`mode`（`OfflinePVC` / `OnlineSnapshot`）、`message`、`baseImageDigest`、`layerDiffID`、`layerSize`、`modelCacheBytes`、`digest`、`images[]`、`snapshotName`、`buildJobName`、`startTime`、`completionTime`、`conditions[]`。

### 镜像固化工作流与规则

- **两种来源**：
  - `OfflinePVC`（DevBox `Stopped`）：只读挂载 rootdisk PVC 直接执行 Commit Job 推送至 Registry。
  - `OnlineSnapshot`（DevBox `Running`）：① `devbox-init --sync` 无特权落盘 → ② 创建 `VolumeSnapshot` `<commit>-snapshot`（`loop-csi` 在宿主机侧执行 `FIFREEZE`/`FITHAW`） → ③ 恢复只读临时 PVC `<commit>-ro` → ④ Commit Job 流式打包推送 → ⑤ 删除临时 PVC、快照与凭证副本。
- **OverlayFS 元数据转换**：

| 场景 | `upper/` 物理表现 | OCI 层输出 |
| --- | --- | --- |
| 新增 / 修改文件 | 普通文件，完整内容与 mode/uid/gid | 普通 tar 条目 |
| 删除底层文件 | 字符设备 `major=0, minor=0` 或带 `user.overlay.whiteout` 的空文件 | 空文件 `.wh.<name>` |
| 删除底层目录并重建 | 目录带 `user.overlay.opaque=y`（或旧卷 `trusted.overlay.opaque=y`） | 目录条目 + `.wh..wh..opq` |
| 硬链接 | 相同 `(dev, ino)` 且 `nlink > 1` | 首个路径写文件，其余写硬链接条目 |

- **默认排除**：`tmp/**`、`var/tmp/**`、`run/**`、`var/run/**`、`proc/**`、`sys/**`、`dev/**`、`.old_root/**`、`etc/hosts`、`etc/hostname`、`etc/resolv.conf`、`etc/profile.d/zz-devbox-docker.sh`、`etc/ssh/ssh_host_*_key*`、`run/secrets/**`、`var/run/secrets/**`，以及 `cleanPackageCache: true` 时的 `var/cache/apt/archives/*.deb` 及 pip / uv / npm 缓存。
- **Rebase 与并发约束**：同一 DevBox 串行提交；Rebase 仅离线允许（在线提交若有 Pod 持有根盘以 `RebaseOnLiveCommit` 失败）；`consistency: Freeze` 遇到不在 `--freeze-csi-drivers` 的驱动以 `FreezeUnsupported` 失败；模型缓存 ≥ 5 GiB 发出 `LargeModelCache` Warning 事件；离线提交期间请勿开机，以免 RWO Multi-Attach 阻塞。
- **推送凭证隔离**：持久副本保存在 `<project>-build`（`--build-namespace-suffix`，默认 `-build`），成员无读取权限；构建时临时复制到同命名空间 `<commit>-registry`，结束即删除。

---

## DevBoxOperation

`spec` 整体不可变，用于命令式操作，便于审计和单独授权。

| `type` | 前置条件 | 行为 |
| --- | --- | --- |
| `Restart` | `desiredState: Running` 且阶段为 `Running` / `Failed` | 删除并重建 Pod，根盘完整保留；存在 `status.pendingRebaseImage` 时一并完成 Rebase |
| `ResetRootDisk` | 阶段为 `Stopped` / `Failed` | 删除 `<name>-rootdisk` PVC，清空 `activeImageDigest`、`lastNodeName`、`pendingRebaseImage`；下次开机按当前 `spec.image` 重建根盘 |
| `Rebase` | 无 | 把 `status.pendingRebaseImage` 设为 `targetImage`（省略时为当前 `spec.image`），下次启动清空 `upper/` 并切换底座；运行中的 DevBox 立即重建 Pod |
| `RestoreRootDisk` | 阶段为 `Stopped` / `Failed` | 校验同命名空间 `snapshotName` `VolumeSnapshot` 就绪后，删除旧 `<name>-rootdisk` PVC 并以该快照为 `DataSource` 原名重建根盘实现秒级回滚 |

- `targetImage` 仅允许 `type: Rebase`；`snapshotName` 仅允许且必填于 `type: RestoreRootDisk`；同一 DevBox 上的操作按创建顺序串行执行（`Running` / `Pending`）。
- 前置条件不满足时直接进入 `Failed`（`DevBoxNotRunning` / `DevBoxNotStopped` / `DevBoxNotFound`），不污染 `DevBox.status.phase`。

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

---

## ImagePrewarm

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

---

## 准入校验

CEL 规则（始终生效）：

1. `rootDisk.size` 大于 0 且单调不减。
2. `DEVBOX_*`、`NVIDIA_*`、`LD_PRELOAD`、`LD_AUDIT`、`LD_LIBRARY_PATH` 环境变量不得被覆盖。
3. `tolerations` 禁止空 key `Exists` 及 `control-plane`/`master` 污点容忍。
4. `volumes[]` 保留名、`mountPath` 规范化与唯一性、不得遮蔽 Operator 路径；支持 `persistentVolumeClaim` 或只读 `secret` 二选一，并禁止引用受管 PVC 与受管 Secret。
5. `access.ports[]` 名称不为 `ssh`、端口唯一；配置 `authorizedKeys` 时不得占用 22。
6. `shmSizePercent` 取值 1–100。
7. `DevBoxCommit.spec`、`DevBoxOperation.spec` 不可变；`rebaseDevBox` 不能与 `Freeze` 组合；`targetImage` 只允许 `Rebase`；`snapshotName` 仅允许且必填于 `RestoreRootDisk`。

Validating Webhook 额外执行（读取 `status`）：

1. `rootDisk.storageClassName` 在根盘 PVC 存在期间不可变（允许把省略值回填为 `status.rootDisk.storageClassName`）。
2. `docker.dataDisk` 在 `<name>-docker` PVC 存在期间不可移除，且 `docker.dataDisk.storageClassName` 不可变（支持把省略值回填为 `status.dockerDisk.storageClassName`）；需先停机执行 `ResetRootDisk`。
3. 已绑定 `status.activeImageDigest` 时拒绝直接修改 `spec.image`；控制器自身的 Rebase 除外。

---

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

### 开关机、抢占与保留期

```bash
kubectl patch devbox pytorch-dev --type=merge -p '{"spec":{"desiredState":"Stopped"}}'
kubectl patch devbox pytorch-dev --type=merge -p '{"spec":{"desiredState":"Running"}}'
```

- **闲置超时与抢占**：以独立 `fieldManager: devbox-lifecycle` 的 SSA 把 `spec.desiredState` 改写为 `Stopped`，`status.stopReason` 记录原因；被抢占时另设 `Preempted=True` Condition 与 `Warning Preempted` Event。控制器不会自动拉起被抢占的实例。
- **真实故障**：不改写 `desiredState`，保持 `Failed` 并闭合计量段（`NodeFailure`），保留现场 Pod 供排障，不计入停机保留倒计时。
- **闲置关机**：`spec.lifecycle.idleShutdownMinutes > 0` 时，自开机或最近一次 `devbox.scclabs.dev/last-active`（RFC 3339）心跳起超过阈值触发复核：控制器单次调用 `devbox-init --check-idle` 检查容器内 GPU 设备占用（`/dev/nvidia[0-9]*`）、Cgroup CPU/IO 活跃度与 SSH/SFTP 交互时间，若仍有后台训练或交互则自动刷新 `last-active` 推迟关机，确认闲置后自动关机。
- **停机保留**：由 `--retention-days-after-stop`（默认 15 天，`0` 关闭）控制；到期前 72h / 24h 设置 `RetentionExpiring=True` 并发出预警 Event；到期后按 `retention.reclaim` 处理根盘（`trash` 打上 `voltrash.scclabs.dev/expire-at` 并解除 OwnerReference 交给 `voltrash` 回收站；`delete` 直接删除）。
- **计量台账**：每次进入 `Running` 开启一条 `status.segments[]`，停机/故障/释放时闭合，记录 `nodeName`、`startTime`、`endTime`、`durationSeconds`、`endReason`（`UserStopped` / `IdleTimeout` / `Preempted` / `NodeFailure` / `Released`）与资源快照。`segments` 最多 256 条，超出归档至 `archivedUsageSeconds`，`totalUsageSeconds` 严格单调递增。

```bash
kubectl get devbox pytorch-dev -o jsonpath='{range .status.segments[*]}{.id}{"\t"}{.startTime}{"\t"}{.endTime}{"\t"}{.durationSeconds}s{"\t"}{.endReason}{"\n"}{end}'
```
