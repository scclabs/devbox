# CRD 参考与生命周期（`devbox.scclabs.dev/v1alpha1`）

| CRD | Scope | 简称 | 用途 |
| --- | --- | --- | --- |
| `DevBox` | Namespaced | `dbox` | 一台持久化交互式开发机 |
| `DevBoxTemplate` | Cluster | `dboxtpl` | 集群级可复用开发机默认模板 |
| `DevBoxCommit` | Namespaced | `dcommit` | 一次不可变的镜像固化任务 |
| `DevBoxOperation` | Namespaced | `dboxop` | 一次不可变的运维操作 |
| `ImagePrewarm` | Cluster | `ipw` | 集群级 0-GPU 镜像预热 |

---

## DevBox

### spec 字段

| 字段 | 类型 / 取值 | 默认 | 说明 |
| --- | --- | --- | --- |
| `metadata.name` | DNS-1035 label，≤63 | — | 必须以小写字母开头、小写字母或数字结尾（仅含 `[a-z0-9-]`），最长 63 字符（同时作为共享 `Service` 名与子资源 `devbox.scclabs.dev/devbox` 标签值；CRD CEL 与 Webhook 双重校验） |
| `displayName` | string，≤128 | — | 控制台展示名 |
| `templateRef.name` | string，1–253 | — | 引用集群级 `DevBoxTemplate`，以模板 `defaults` 填充本对象省略字段（显式字段始终优先） |
| `desiredState` | `Running` \| `Stopped` | `Running` | 声明式开关机。闲置超时、最长运行限制、定时停机与抢占也会由控制器以独立 fieldManager（`devbox-lifecycle`）改写为 `Stopped`；定时开机与 Auto-Wake 改写为 `Running` |
| `image` | string | — | 基础镜像（当设置了 `templateRef.name` 且模板提供 `defaults.image` 时可省略）。首次启动把解析出的不可变摘要写入 `status.activeImageDigest`；若集群配置了 `--allowed-image-registries`，须满足仓库白名单 |
| `imagePullSecrets` | []LocalObjectReference，≤16 | — | 同命名空间拉取凭证；名称非空且禁止引用受管 `*-hostkey`、`*-registry`、`*-auth`、`devbox-commit-*` 及 `--devbox-registry-secret` / `--commit-pull-secret` Secret |
| `command` / `args` | []string，≤64 / ≤128 | — | 覆盖镜像 ENTRYPOINT/CMD；无常驻命令时兜底 `sleep infinity` |
| `workingDir` | string，≤512 | — | 主容器进程、生命周期钩子与交互式 SSH/SFTP 会话的默认工作目录；须为规范化绝对路径 |
| `env` | []EnvVar，≤128 | — | 追加环境变量；`DEVBOX_*`、`NVIDIA_*`、`LD_PRELOAD`、`LD_AUDIT`、`LD_LIBRARY_PATH`、`LD_ORIGIN_PATH`、`LD_DEBUG_OUTPUT`、`LD_PROFILE`、`LD_PROFILE_OUTPUT`、`GLIBC_TUNABLES`、`GCONV_PATH`、`HOSTALIASES`、`NLSPATH` 为保留/禁用名，且 `secretKeyRef` 禁止引用受管 Secret |
| `envFrom` | []EnvFromSource，≤16 | — | 从同命名空间 `ConfigMap` 或 `Secret` 批量注入环境变量；每项须二选一且名称非空，禁止引用受管 `*-hostkey`、`*-registry`、`*-auth`、`devbox-commit-*` 及 `--devbox-registry-secret` / `--commit-pull-secret` Secret，禁止 `DEVBOX_`、`NVIDIA_`、`LD_` 前缀（控制器亦实时校验被引用 `ConfigMap`/`Secret` 的键名，`devbox-init` 运行时另防御性剥离全部 10 个动态链接器/glibc 注入变量，同时保留镜像内置 `LD_LIBRARY_PATH` 供 CUDA/NCCL 使用） |
| `resources` | `corev1.ResourceRequirements` | 见说明 | 只写 `limits` 时自动镜像为 `requests`（Guaranteed QoS）；根据 `--gpu-resources`（默认 `nvidia.com/gpu=nvidia`）自动匹配加速器 `RuntimeClass`（支持 NVIDIA MIG 及 AMD/昇腾等自定义扩展资源）；开启 `--enable-rdma` 且申请 `--rdma-resources`（默认 `rdma/hca`）时授予 `IPC_LOCK` 并按可选 `--rdma-allowed-networks` 白名单透传 `k8s.v1.cni.cncf.io/networks`；整段留空时：带 `--instance-type-label`（默认 `workspace.scclabs.dev/instance-type`）注解/标签则留给外部 Pod Mutating Webhook 注入，否则应用 `4 CPU / 8Gi` |
| `shmSizePercent` | int，1–100 | `50` | 内存型 `emptyDir` `/dev/shm` 占容器内存上限的百分比。已知内存上限时写入 `sizeLimit`；由 Webhook 注入内存时通过 `overlay.nri.scclabs.dev/shm-size-percent.devbox` 调整 |
| `zone` | string | — | 映射为 `topology.kubernetes.io/zone`，与 `nodeSelector` 合并，冲突以 `nodeSelector` 为准 |
| `rootDisk.size` | Quantity | `100Gi`（未引用模板时） | 根盘大小；引用 `templateRef` 时可省略（CEL 允许子结构 `>= 0` 以便继承模板，其余须 `> 0`），只允许单调扩容（CEL） |
| `rootDisk.storageClassName` | string | Operator 默认值 | 必须为 RWO 块存储；根盘 PVC 存在期间不可变（需 Webhook） |
| `rootDisk.fromSnapshot` | string，≤253 | — | 可选：首次创建根盘 PVC 时从同命名空间已就绪的 `VolumeSnapshot` 秒级 CoW 克隆。若快照携带 `devbox.scclabs.dev/base-digest` 注解，首次开机自动锁定该摘要防止 `overlay-nri` 摘要漂移（若 `spec.image` 显式指定了不同摘要则报错） |
| `volumes` | []DevBoxVolume，≤32 | — | 额外挂载（`persistentVolumeClaim` / `secret` / `configMap` / `emptyDir` 四选一，可选相对路径 `subPath`），**不进入 Commit**；`secret` 与 `configMap` 始终只读；名称不得为 `devbox-init`、`devbox-state`、`rootdisk`、`docker-data`、`shm`、`ssh-hostkey`、`kube-api-access`；禁止引用受管 PVC（`*-rootdisk`/`*-docker`/`managed-by=devbox`）与受管 Secret（`*-hostkey`/`*-registry`/`managed-by=devbox` 及 `--devbox-registry-secret`）；`mountPath` 须为规范化非根绝对路径、不可重复、不可遮蔽 `/mnt/.devbox-rootdisk`、`/mnt/.devbox-docker`、`/run/devbox`、`/run/devbox-state`、`/run/devbox-ssh`、`/run/devbox-docker`、`/var/lib/devbox`、`/var/run/secrets/kubernetes.io`、`/etc/profile.d`、`/dev/shm`、`/proc`、`/sys`、`/dev` |
| `kubernetesAccess` | `{serviceAccountName, expirationSeconds, audience}` | `nil`（默认关闭） | 可选的命名空间内 Kubernetes API 受控访问（需 Operator 开启 `--enable-kubernetes-access`）：Pod 始终保持 `automountServiceAccountToken=false`，开启后由控制器以显式 Projected Volume 挂载短效 Token（`expirationSeconds` 默认 `1800`，范围 `600–3600`）、集群 CA 与 `namespace`，`devbox-init` 在 `/run/devbox-state/kubeconfig` 自动生成基于 `tokenFile` 的只读 kubeconfig 并注入 `KUBECONFIG` 环境变量；禁止 `serviceAccountName: default`，并受 `--allowed-kubernetes-service-accounts` 与 `--kubernetes-sa-required-label` 约束 |
| `docker.enabled` | bool | `false` | 按需启用内置 Pod 级 Docker Engine（需集群部署 `scclabs/docker-nri` 且开启 `--enable-docker`）；未开启时 `Ready=False (Reason=DockerDisabled)` |
| `docker.dataDisk.size` | Quantity | `50Gi`（未引用模板且声明 `dataDisk` 时） | 可选持久化 Docker 数据块盘（`<name>-docker` PVC，`overlay2` 驱动，跨关机与跨节点持久保留镜像、容器与 Volume）；引用 `templateRef` 且省略 `size` 时自动继承模板的 `docker.dataDisk.size`；仅允许扩容（CEL）。省略整段 `dataDisk` 时走无状态宿主机 `containerd` 极速模式 |
| `docker.dataDisk.storageClassName` | string | 继承根盘 StorageClass | 必须为 RWO 块存储；`<name>-docker` PVC 存在期间不可变（需 Webhook） |
| `access.ssh.authorizedKeys` | []string，≤64 | — | 非空即启用内置 SSH（22 端口）；留空关闭。Webhook 校验合法 OpenSSH 公钥语法并拒绝 `command=`、`restrict` 等前缀选项 |
| `access.ssh.shell` | string，≤256 | `/bin/bash` | 覆盖内置 SSH 登录 shell（如 `/bin/zsh`），须为规范化非根绝对路径 |
| `access.ssh.allowLocalPortForwarding` | *bool | `true`（省略时） | 启用回环本地端口转发（`ssh -L` / `direct-tcpip`）并将 `forwarding.local: LoopbackOnly` 下发至托管 `SSHRoute`（受父 `SSHGateway.spec.forwarding` 上限约束）；显式设为 `false` 可关闭 |
| `access.ssh.allowAgentForwarding` | bool | `false` | 按需启用 SSH Agent 转发（`auth-agent-req@openssh.com`）并同步下发至托管 `SSHRoute`，每会话在 `/run/devbox-state` 下独占 `0600` Unix Socket 并在退出时自动清理 |
| `access.ssh.allowReversePortForwarding` | bool | `false` | 按需启用 SSH 反向端口转发（`ssh -R`）并同步下发至托管 `SSHRoute`，强制仅允许回环绑定（`127.0.0.1` / `::1`）且单连接限流 16 条 |
| `access.ports` | []DevBoxPort，≤16 | — | 额外暴露端口：`name` ≤15 字符且不得为 `ssh`，端口号唯一；`protocol` 为 `HTTP`（默认）、`GRPC` 或 `TCP`；`visibility` 为 `Private`（默认）或 `Public`；可选 `auth`（仅 HTTP/gRPC）：设置 `auth.mode`（`Basic` 或 `Bearer`）即启用网关私有鉴权，通过 `auth.scclabs.dev/mode`、`auth.scclabs.dev/secret`、`auth.scclabs.dev/strip-authorization` 下发至路由（`auth.stripAuthorization` 为 `*bool`，`Bearer` 默认 `true`、`Basic` 默认 `false`）；省略 `auth.secretRef` 时控制器自动生成同命名空间随机凭据 Secret（`<devbox>-port-<portName>-auth`） |
| `access.autoWake` | bool | `false` | 允许自动唤醒代理（`--wake-bind-address`）在收到流量时将 `Stopped` DevBox 唤醒为 `Running`，并在 Service 与路由上标注 `devbox.scclabs.dev/auto-wake: "true"` |
| `security.runAsUser` / `runAsGroup` | *int64，0–2147483647 | —（容器内 root） | 可选非 root UID/GID；`devbox-init` 仍在容器 UID 0 监听 22 端口并读取 `0600` HostKey，对用户主进程、生命周期钩子、SSH 会话及独立 `--sftp-server` 子进程自动降权并施加 `PR_SET_NO_NEW_PRIVS` |
| `security.fsGroup` / `supplementalGroups` | *int64 / []int64（≤64，0–2147483647） | — | 下发至 Pod 级 `SecurityContext`，使挂载卷对非 root 组可写 |
| `readinessProbe` / `startupProbe` | *DevBoxProbe | 见说明 | 仅支持 `httpGet` 或 `tcpSocket` 二选一；`host` **必须为空**（kubelet 始终探测 Pod IP，阻断探针 SSRF）；`startupProbe.successThreshold` 须为 1。未配置 `readinessProbe` 且启用 SSH 时，控制器自动附加 TCP `:22` 就绪探针 |
| `lifecycle.idleShutdownMinutes` | int，≥0 | `0`（受集群默认/上限约束） | 超过该时长无活跃则自动关机；`0` 表示跟随 `--default-idle-shutdown-minutes`（默认 `0` 关闭），超过 `--max-idle-shutdown-minutes` 时由 Webhook 拒绝且运行时自动钳制 |
| `lifecycle.maxRunDurationMinutes` | int，≥0 | `0` | 单次连续运行最长分钟数，到期自动关机（`stopReason: MaxRunDuration`）；`0` 关闭 |
| `lifecycle.autoStopAt` | *metav1.Time | — | 一次性自动关机时间点（RFC 3339），到期自动关机（`stopReason: Scheduled`）；超过该时间后手动重新开机不会重复触发 |
| `lifecycle.schedule` | `{startCron, stopCron, timeZone}` | — | 周期性定时开关机：标准 5 段 Cron（至少填一项）+ IANA 时区（默认 `UTC`，禁止 `Local`）；手动开关机覆盖当前周期直至下一个 Cron 触发点 |
| `lifecycle.retentionExempt` | bool | `false` | 豁免停机保留期自动回收（清除 `scheduledReleaseTime` 与 `RetentionExpiring`）；`deletionProtection: true` 同样自动豁免停机回收 |
| `lifecycle.deletionProtection` | *bool | `nil`（继承模板；否则等价于 `false`） | 防止误删并自动豁免停机保留回收：三态指针支持显式设为 `false` 以覆盖模板中的 `deletionProtection: true`；为 `true` 时 Webhook `ValidateDelete`（含模板继承感知）返回 `Forbidden`，控制器同时维护 `devbox.scclabs.dev/deletion-protection` Finalizer 双重兜底 |
| `lifecycle.postCreateCommand` | []string，≤64 | — | 根盘首次初始化后在主进程前执行一次，退出码 0 后在 OverlayFS 上层原子写入 `/var/lib/devbox/.post-create-done`；失败则显式报错中止启动 |
| `lifecycle.postStartCommand` | []string，≤64 | — | 每次开机在 `postCreateCommand` 之后、主进程之前执行（受 `--hook-timeout` 约束，默认 `5m`） |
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
| `stopReason` | 仅在 `Stopped` 时：`UserStopped` / `IdleTimeout` / `Preempted` / `MaxRunDuration` / `Scheduled` |
| `startingStep` | 仅在 `Starting` 时：`AllocatingResources` / `MountingStorage` / `PrepullingImage` / `PullingImage` / `StartingContainers` |
| `message` | 当前阶段或失败原因的可读摘要说明 |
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
| `endpoints.ssh` / `endpoints.ports` | 北向访问地址（含 `tcp://`）；仅在 Operator 配置了网关时由它单写 |
| `stoppedAt` / `nonRunningSince` / `scheduledReleaseTime` | 停机时间、连续非运行起点、预计回收时间 |
| `activeSegment` / `lastSegmentID` / `pendingSegments[]` / `totalUsageSeconds` | 计量状态：`activeSegment` 记录当前运行段，`lastSegmentID` 单调递增，`totalUsageSeconds` 累计已闭合时长；启用外部 Sink（`--metering-sink=webhook\|event`）时，未确认的闭合段暂存 `pendingSegments[]`（有界 Outbox，投递确认后立即清空）。历史字段 `segments[]` 与 `archivedUsageSeconds` 已废弃（仅在 `--metering-legacy-segments-max > 0` 迁移过渡期写入） |
| `diagnostics` | 周期性运行时诊断快照：`rootDiskPercent`、`rootDiskUsedBytes`、`rootDiskTotalBytes`、`rootDiskReadOnly`、`oomKills`、`lastOOMAt`、`gpuActive`、`sampledAt` |
| `conditions[]` | `Ready`、`RootDiskReady`、`AccessReady`（仅配置网关时）、`Preempted`、`RetentionExpiring`、`DiskPressure`（根盘 ≥ 90%）、`RootDiskReadOnly`（根盘变为只读）、`OOMKilled`（检测到子进程 OOM） |

`kubectl get devbox` 默认输出 `Phase`、`Ready`、`Reason`、`SSH`；`-o wide` 另显示 `State`、`StopReason`、`Node`、`Image`、`Ports`。

### 创建后可变性

| 字段 | 可变性 | 说明 |
| --- | --- | --- |
| `resources` / `shmSizePercent` / `env` / `envFrom` / `command` / `args` / `workingDir` | 可改 | 重建 Pod 生效，根盘保留 |
| `volumes` / `docker` / `security` / `kubernetesAccess` / `readinessProbe` / `startupProbe` / `lifecycle.post*Command` / `nodeSelector` / `tolerations` / `scheduling` / `zone` | 可改 | 重建 Pod 生效 |
| `access.ssh.authorizedKeys` | 可改 | 热更新 Secret；从空到非空（或反向）或修改 `shell`/`allowLocalPortForwarding`/`allowAgentForwarding`/`allowReversePortForwarding` 会重建 Pod |
| `access.ports` / `access.autoWake` | 可改 | `access.ports` 会同步更新 Service、路由与 Pod 容器端口（端口变更以及集群 `--docker-storage-limit` 变更均触发 Pod 重建）；`access.autoWake` 在线更新注解 |
| `lifecycle.idleShutdownMinutes` / `maxRunDurationMinutes` / `autoStopAt` / `schedule` / `retentionExempt` / `deletionProtection` | 可改 | 控制器在线生效，不重建 Pod |
| `rootDisk.size` / `docker.dataDisk.size` | 仅扩容 | CEL 拒绝缩容；需 StorageClass `allowVolumeExpansion` |
| `rootDisk.storageClassName` / `docker.dataDisk.storageClassName` / `docker.enabled`（当 `<name>-docker` 已存在） | 卷存在期间不可变 | 需 Webhook 校验；先停机执行 `ResetRootDisk` 才能更换 StorageClass、移除 `dataDisk` 或关闭 `docker.enabled` |
| `image` / `templateRef`（当 `spec.image` 为空） | 绑定摘要后锁定 | 需 Webhook 校验；先 Commit + Rebase、`Rebase` 或 `ResetRootDisk` |

未启用 Webhook 时，涉及 `status` 对比的锁定规则不生效，但 `rootDisk.size` 单调性等 CEL 规则与 `deletionProtection` Finalizer 仍始终生效。

---

## DevBoxTemplate

集群级资源（简称 `dboxtpl`），用于沉淀团队统一的基础镜像、资源规格、端口、挂载、安全与生命周期默认值。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `spec.displayName` | string，≤128 | 模板展示名称 |
| `spec.description` | string，≤1024 | 模板用途与工具链说明 |
| `spec.defaults` | `DevBoxTemplateDefaults` | 可选默认项：`image`、`imagePullSecrets`、`command`、`args`、`workingDir`、`env`、`envFrom`、`resources`、`shmSizePercent`、`rootDisk`、`volumes`、`access`、`docker`、`lifecycle`、`nodeSelector`、`tolerations`、`scheduling`、`security`、`kubernetesAccess`、`readinessProbe`、`startupProbe` |

**合并规则**：控制器在调谐 `DevBox` 时于内存中解析 `spec.templateRef.name`（不回写用户 `DevBox.spec`），DevBox 显式设置的字段始终覆盖模板默认值；`nodeSelector` 按 key 合并，`env` / `envFrom` / `volumes` / `ports` / `imagePullSecrets` / `tolerations` 按键或名称合并且 DevBox 条目优先。`DevBoxTemplate` 本身亦由准入 Webhook `vdevboxtemplate-v1alpha1.kb.io` 在创建/更新时校验默认字段合法性。

---

## DevBoxCommit

`spec` 整体不可变（`self == oldSelf`），每次提交都是一个独立、可审计的构建记录。`upper/` 天然是相对基础镜像的增量文件系统层，`devbox-commit` 只需要读取几 KB 的 Manifest/Config，流式生成一层 tar 并追加。

| 字段 | 取值 | 默认 | 说明 |
| --- | --- | --- | --- |
| `devBoxName` | string，必填 | — | 同命名空间源 DevBox |
| `destination.repository` | string，必填 | — | `registry/project/repo`，不得带 tag 或 digest |
| `destination.tags` | []string，1–16 | — | 推送标签，匹配 `^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$` |
| `consistency` | `Sync` \| `Freeze` \| `OfflineOnly` | `Sync` | `Sync`：容器内 `syncfs` 刷盘后打 CSI 快照；`Freeze`：仅限支持宿主机侧快照冻结的 CSI 驱动（如 `loop.csi.scclabs.dev`）；`OfflineOnly`：等 DevBox 停机后离线构建 |
| `compression` | `auto` \| `zstd` \| `gzip` \| `zstd:chunked` | `auto` | `auto` 按基础镜像 Manifest 类型自动选 `zstd`（OCI）或 `gzip`（Docker Schema 2）；docker 基础镜像显式指定 `zstd` 会报错（除非开启 `optimizeBaseLayers`） |
| `optimizeBaseLayers` | bool | `false` | 将 Docker Schema 2 基础镜像升级为标准 OCI 1.0，并将 `>= 64 MiB` 且未分块的旧基础层流式转换为 `zstd:chunked` 供下游 `stargz-snapshotter` 全层懒加载；仅允许与 `compression: auto` 或 `zstd:chunked` 组合 |
| `cleanPackageCache` | *bool | `true` | 剔除 apt archives 与 pip / uv / npm 缓存 |
| `excludePaths` | []string，≤128 | — | 追加的 upper 相对 glob |
| `changes` | object | — | 覆盖 OCI config：`author`、`comment`、`env`、`workingDir`、`cmd`；禁配 `DEVBOX_*`、`NVIDIA_*`、`LD_PRELOAD`、`LD_AUDIT`、`LD_LIBRARY_PATH` |
| `rebaseDevBox` | bool | `false` | 推送成功后清空 `upper/` 并切换底座；仅允许离线提交，且不能与 `consistency: Freeze` 组合 |
| `prewarmNode` | *bool | 随 `rebaseDevBox` | 推送成功后为源 DevBox 上次所在节点创建一次短期 `ImagePrewarm` |
| `ttlSecondsAfterFinished` | *int32，≥0 | — | 终态后自动删除本对象 |

`status`：`phase`（`Pending` / `Snapshotting` / `Building` / `Succeeded` / `Failed`）、`mode`（`OfflinePVC` / `OnlineSnapshot`）、`message`、`baseImageDigest`、`layerDiffID`、`layerSize`、`modelCacheBytes`、`optimizedBaseLayers`、`digest`、`images[]`、`snapshotName`、`buildJobName`、`startTime`、`completionTime`、`conditions[]`。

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

- **默认排除**：
  - 运行时与平台注入：`tmp/**`、`var/tmp/**`、`run/**`、`var/run/**`、`proc/**`、`sys/**`、`dev/**`、`etc/hosts`、`etc/hostname`、`etc/resolv.conf`、`etc/profile.d/zz-devbox-docker.sh`、`etc/ssh/ssh_host_*_key*`、`run/secrets/**`、`var/run/secrets/**`、`var/lib/devbox/**`。
  - 用户凭证（`**/...` 任意目录深度匹配，覆盖 `/root`、`/home/*` 及自定义工作目录）：`**/.ssh/{id_*,*.pem,*.key,authorized_keys}`、`**/.kube/**`、`**/.docker/config.json`、`**/.netrc`、`**/.npmrc`、`**/.pypirc`、`**/.pgpass`、`**/.git-credentials`、`**/.aws/{credentials,sso/cache/**}`、`**/.config/gh/hosts.yml`、`**/.config/gcloud/**`、`**/.azure/**`、`**/.vault-token`、`**/.cache/huggingface/{token,stored_tokens}`。
  - 包管理缓存（`cleanPackageCache: true` 时）：`var/cache/apt/archives/**`、`{root,home/*}/.cache/pip/**`、`{root,home/*}/.cache/uv/**`、`{root,home/*}/.npm/_cacache/**`。
  - 扫描器保留文件真实数字 UID/GID 属主，自动剥离非 root/未知属主文件的 `setuid`/`setgid` 位与 `security.capability` 扩展属性；推送时在同仓库域优先执行跨仓库 Blob 挂载（cross-repo mount）并按 `64Mi` 并发断点续传。
- **Rebase 与并发约束**：同一 DevBox 串行提交；Rebase 仅离线允许（在线提交若有 Pod 持有根盘以 `RebaseOnLiveCommit` 失败）；`consistency: Freeze` 遇到不在 `--freeze-csi-drivers` 的驱动以 `FreezeUnsupported` 失败；模型缓存 ≥ 5 GiB 发出 `LargeModelCache` Warning 事件，未压缩增量层 ≥ 10 GiB 发出 `LargeUpperLayer` Warning 事件并列出 Top 目录提示排查 Copy-Up；离线提交期间请勿开机，以免 RWO Multi-Attach 阻塞。
- **推送凭证**：构建 Job、在线快照与克隆 PVC 均运行在 `DevBoxCommit` 所在的租户命名空间。默认 `namespace-secret` 模式直接挂载同命名空间下的 `--devbox-registry-secret`（`kubernetes.io/dockerconfigjson`）；推荐的 `token-exchange` 模式由控制器用 `devbox-system` 独立 System Robot 换取单仓库短效 Bearer JWT，写入绑定 `OwnerReference` 的临时 Secret `devbox-commit-<hash>-auth`（终态立即删除），并可配合 `--commit-pull-secret` 分离基础镜像只读拉取凭证。

---

## DevBoxOperation

`spec` 整体不可变，用于命令式操作，便于审计和单独授权。

| `type` | 前置条件 | 行为 |
| --- | --- | --- |
| `Restart` | `desiredState: Running` 且阶段为 `Running` / `Failed` | 删除并重建 Pod，根盘完整保留；存在 `status.pendingRebaseImage` 时一并完成 Rebase |
| `ResetRootDisk` | 阶段为 `Stopped` / `Failed` | 永久删除 `<name>-rootdisk` PVC 及任何持久化 `<name>-docker` 数据盘 PVC，清空 `activeImageDigest`、`lastNodeName`、`pendingRebaseImage` 与运行时诊断状态；下次开机按当前 `spec.image` 重建全新卷 |
| `Rebase` | 无（受 `--allowed-image-registries` 校验） | 把 `status.pendingRebaseImage` 设为 `targetImage`（省略时为当前 `spec.image`），下次启动清空 `upper/` 并切换底座；运行中的 DevBox 立即重建 Pod |
| `RestoreRootDisk` | 阶段为 `Stopped` / `Failed` | 校验同命名空间 `snapshotName` `VolumeSnapshot` 就绪后，删除旧 `<name>-rootdisk` PVC 并以该快照为 `DataSource` 原名重建根盘实现秒级回滚 |
| `Snapshot` | `OfflineOnly` 要求已停机；`Sync`/`Freeze` 支持在线 | 在线时先执行 `devbox-init --sync`（`Freeze` 需驱动在 `--freeze-csi-drivers` 中），创建独立 `VolumeSnapshot`（省略 `snapshotName` 时生成 `<devbox>-snap-<op>` 并写入 `status.snapshotName`），并附加 `devbox.scclabs.dev/base-image` 与 `devbox.scclabs.dev/base-digest` 注解以便 CoW 克隆防漂移；快照不挂 `OwnerReference`，不会随 `ttlSecondsAfterFinished` 被级联删除 |

- `spec` 字段：`devBoxName`（必填）、`type`（必填）、`targetImage`（仅允许 `type: Rebase`）、`snapshotName`（`RestoreRootDisk` 必填、`Snapshot` 可选、其余禁止）、`consistency`（`Sync` | `Freeze` | `OfflineOnly`，控制器默认 `Sync`，仅允许 `type: Snapshot`）、`ttlSecondsAfterFinished`（`*int32`，`>= 0`）；同一 DevBox 上的操作按创建顺序串行执行（`Running` / `Pending`）。
- `status` 字段：`observedGeneration`、`phase`（`Pending` / `Running` / `Succeeded` / `Failed`）、`message`、`snapshotName`、`startTime`、`completionTime`、`conditions[]`。
- 前置条件不满足时直接进入 `Failed`（`DevBoxNotRunning` / `DevBoxNotStopped` / `DevBoxNotFound` / `SnapshotClassUnavailable` / `SnapshotAlreadyExists` / `FreezeUnsupported` / `ImageRegistryForbidden`），不污染 `DevBox.status.phase`。

```yaml
apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBoxOperation
metadata:
  generateName: pytorch-dev-snap-
spec:
  devBoxName: pytorch-dev
  type: Snapshot
  snapshotName: pytorch-dev-checkpoint-v1
  consistency: Sync
  ttlSecondsAfterFinished: 86400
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

1. `spec.image` 与 `spec.templateRef.name` 至少设置其一。
2. `rootDisk.size`、`docker.dataDisk.size`：引用 `templateRef` 时子结构允许 `>= 0`（以便继承模板默认大小），否则须 `> 0`；更新时单调不减。
3. `spec.env` 禁止覆盖 `DEVBOX_*`、`NVIDIA_*`、`LD_PRELOAD`、`LD_AUDIT`、`LD_LIBRARY_PATH`、`LD_ORIGIN_PATH`、`LD_DEBUG_OUTPUT`、`LD_PROFILE`、`LD_PROFILE_OUTPUT`、`GLIBC_TUNABLES`、`GCONV_PATH`、`HOSTALIASES`、`NLSPATH`；`spec.envFrom` 禁止引用 `*-hostkey`/`*-registry`/`*-auth`/`devbox-commit-*` Secret 及 `DEVBOX_`/`NVIDIA_`/`LD_` 前缀。
4. `tolerations` 禁止空 key `Exists` 及 `control-plane`/`master` 污点容忍。
5. `volumes[]` 保留名（含 `devbox-state`、`kube-api-access`）、`mountPath` 规范化与唯一性、不得遮蔽 Operator 与系统路径（含 `/run/devbox-state`、`/var/lib/devbox`、`/etc/profile.d`、`/var/run/secrets/kubernetes.io`）；`persistentVolumeClaim`/`secret`/`configMap`/`emptyDir` 四选一（`emptyDir.medium: Memory` 须指定正数 `sizeLimit`），`subPath` 须为规范化相对路径，并禁止引用受管 PVC 与受管 Secret。
6. `workingDir` 与 `access.ssh.shell` 须为规范化绝对路径；`access.ports[]` 名称不为 `ssh`、端口唯一、配置 `authorizedKeys` 时不得占用 22、`protocol` 为 `HTTP`/`GRPC`/`TCP`、`visibility` 为 `Private`/`Public`。
7. `readinessProbe` / `startupProbe` 须在 `httpGet` 与 `tcpSocket` 二选一且 **`host` 必须为空**，`startupProbe.successThreshold` 须为 1；`security.*` ID 须在 `0–2147483647` 范围内；`kubernetesAccess.serviceAccountName` 不得为 `default`；`imagePullSecrets` 禁止空名与受管 `*-hostkey`/`*-registry`/`*-auth`/`devbox-commit-*` Secret；`lifecycle.schedule` 至少填一个 Cron；`shmSizePercent` 取值 1–100。
8. `DevBoxCommit.spec`、`DevBoxOperation.spec` 不可变；`rebaseDevBox` 不能与 `Freeze` 组合；`targetImage` 仅限 `Rebase`；`snapshotName` 在 `RestoreRootDisk` 必填、`Snapshot` 可选、其余禁止；`consistency` 仅限 `Snapshot`。

Admission Webhook 额外执行（由 Helm Chart `webhook.enabled: true` 一键部署，同时注册 `DevBox` 与 `DevBoxTemplate` 准入配置）：

1. **DevBox Mutating（Defaulter）**：补齐默认 `desiredState`、`prepull`、`rootDisk.size`、`docker.dataDisk.size`（引用 `templateRef` 时保留零值以便继承模板）、端口默认 `protocol: HTTP` / `visibility: Private`，并在未引用 `templateRef` 且省略 `idleShutdownMinutes` 时填充 `--default-idle-shutdown-minutes`。
2. **DevBox Validating（Create / Update）**：校验 `--allowed-image-registries`、`idleShutdownMinutes <= --max-idle-shutdown-minutes`、OpenSSH 公钥语法（拒绝 `command=`、`restrict` 等 key options）、探针空 `host`、5 段 Cron 表达式与 IANA `timeZone`、`kubernetesAccess` 特性开关与 SA 白名单/标签校验、`rootDisk.storageClassName` / `docker.dataDisk` 存在期间不可变、已绑定 `status.activeImageDigest` 时锁定 `spec.image`（及无显式 `image` 时的 `templateRef`）。
3. **DevBox Validating（Delete）**：模板感知 `ValidateDelete`——当实例自身或其引用的 `DevBoxTemplate` 开启 `deletionProtection: true`（且实例未显式设为 `deletionProtection: false`）时返回 `Forbidden` 阻断删除。
4. **DevBoxTemplate Validating（Create / Update，`vdevboxtemplate-v1alpha1.kb.io`）**：校验模板 `spec.defaults` 中的镜像仓库白名单、最大闲置时间、工作目录、挂载路径、`kubernetesAccess` 策略校验、探针空 `host`、OpenSSH 公钥与 Cron/时区合法性。

---

## 生命周期与计量

### 状态机

```text
创建 (desiredState=Running)
        │
        ▼
    [Pending]（解析模板、创建/等待 rootdisk PVC、HostKey Secret、Service、可选 NetworkPolicy）
        │
        ▼
   [Starting]（AllocatingResources → MountingStorage → PrepullingImage → PullingImage → StartingContainers）
   ╱    │    ╲
  ╱     │     ╲ 真实故障（Pod 失败/退出、镜像解析失败、钩子失败）
 ╱      ▼      ▼
抢占、  [Running]  [Failed]（desiredState 保持 Running，保留现场 Pod）
驱逐、    │
节点下线  │ desiredState=Stopped / 闲置超时 / 最长运行时间 / 定时停机
 ╲        ▼
  ╲   [Stopping]（SIGTERM：进程 20s 退出 + syncfs 刷盘，Pod 宽限期 30s）
   ╲      │
    ▼     ▼
     [Stopped]（stopReason: UserStopped | IdleTimeout | Preempted | MaxRunDuration | Scheduled）
        │  ▲
        │  └─ desiredState=Running / schedule.startCron / Auto-Wake 重新开机
        ▼
  连续停机满 retention.daysAfterStop（默认 15 天，未设 retentionExempt / deletionProtection）→ 自动释放
```

### FinOps 自动化、防误删与计量

```bash
kubectl devbox stop pytorch-dev --wait
kubectl devbox start pytorch-dev --wait
```

- **闲置关机（含集群默认与上限）**：有效阈值由 `spec.lifecycle.idleShutdownMinutes`、`--default-idle-shutdown-minutes` 与 `--max-idle-shutdown-minutes` 共同决定。达到阈值后控制器单次执行 `devbox-init --check-idle` 检查多厂商加速器占用（NVIDIA `/dev/nvidia[0-9]+`、AMD ROCm `/dev/kfd` & `/dev/dri/renderD*`、Ascend `/dev/davinci[0-9]+`）、Cgroup CPU/IO 活跃度与 SSH/SFTP 交互时间，同时顺带刷新 `status.diagnostics`；若仍有后台训练或交互则自动刷新 `devbox.scclabs.dev/last-active` 推迟关机，否则自动停机（`stopReason: IdleTimeout`）。
- **最长运行限制与定时开关机**：
  - `maxRunDurationMinutes`：当前打开的运行计量段持续超过上限即自动关机（`stopReason: MaxRunDuration`，Event `MaxRunDurationShutdown`）。
  - `autoStopAt`：到达指定时间点且当前会话早于该时间点启动时自动关机（`stopReason: Scheduled`，Event `ScheduledShutdown`）。
  - `schedule`（`startCron` / `stopCron` / `timeZone`）：按 IANA 时区计算最近触发点，支持工作日早开晚关；手动干预后不会在当前周期内被反向拉回。
- **Scale-to-Zero Auto-Wake**：开启 `--wake-bind-address`（Helm `wake.enabled: true`）且 DevBox（或其模板）设置 `spec.access.autoWake: true` 时，外部网关或入口发送 `POST /wake/{namespace}/{name}?wait=true&timeout=120s`（仅允许 `POST`，`GET` 返回 `405`；支持可选 `Authorization: Bearer` 令牌鉴权、按 IP/实例限流、并发去重及 Informer Watch 唤醒）即可自动唤醒已停机实例并刷新 `last-active`（未开启 `autoWake` 的实例 fail-closed 返回 `403`）。实例非就绪时，网关会把该实例已发布主机名的路由后端切到唤醒服务，因此浏览器直接访问主机名也会触发唤醒——该路径与 `POST /wake` 共用同一套限流与 Bearer Token 鉴权，鉴权失败返回 `401` 且不唤醒实例；浏览器不会自动携带 `Authorization`，配置 `wake.authTokenSecretName` 时须由前置网关注入凭据（详见 [security.md](./security.md)）。
- **抢占与故障**：抢占/驱逐以 `fieldManager: devbox-lifecycle` 改写 `desiredState=Stopped` 并记 `Preempted=True`；真实故障保持 `desiredState=Running` 与 `Phase=Failed` 并闭合计量段（`NodeFailure`），保留现场 Pod 供排障。
- **停机保留与豁免**：由 `--retention-days-after-stop`（默认 15 天，`0` 关闭）控制；`retentionExempt: true` 或 `deletionProtection: true` 均可豁免单台实例自动释放。到期前 72h / 24h 发出 `RetentionExpiring=True` 预警，到期后按 `retention.reclaim` 默认直接删除卷（`delete`），或按需开启 `trash`（通过 `--retention-trash-label` 标注交由外部 `voltrash` 回收站处理）。
- **删除保护**：`deletionProtection` 为 `*bool`（三态，可显式置 `false` 覆盖模板默认值）；生效为 `true` 时同时启用模板感知 Webhook `ValidateDelete` 拦截与控制器 `devbox.scclabs.dev/deletion-protection` Finalizer，即使未部署 Webhook 也能防止实例被误删并豁免停机自动释放。
- **计量台账**：每次进入 `Running` 开启 `status.activeSegment` 并递增 `status.lastSegmentID`，停机/故障/释放时闭合，记录 `nodeName`、`startTime`、`endTime`、`durationSeconds`、`endReason`（`UserStopped` / `IdleTimeout` / `Preempted` / `MaxRunDuration` / `Scheduled` / `NodeFailure` / `Released`）与资源快照，并严格单调累加至 `status.totalUsageSeconds` 及 Prometheus 指标 `devbox_metering_usage_seconds_total`。默认不再将历史段堆积在 `status.segments[]` 中以节省 etcd 空间；配置 `--metering-sink=webhook`（支持 Bearer Token 与 HMAC-SHA256 签名，幂等键 `eventId=<uid>:<segmentID>:segment.closed`）或 `--metering-sink=event` 后，闭合段通过 `status.pendingSegments[]` 有界 Outbox 异步可靠投递，确认后自动清空。过渡期如需兼容旧消费者，可设置 `--metering-legacy-segments-max=4`。

```bash
kubectl get devbox pytorch-dev -o jsonpath='total={.status.totalUsageSeconds}s lastId={.status.lastSegmentID} active={.status.activeSegment.startTime} pending={.status.pendingSegments}{"\n"}'
```
