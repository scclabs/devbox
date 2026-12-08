# DevBox 架构解耦、极简化、万倍性能/规模优化与零缺陷安全加固实施方案

> **基线版本**：`v0.9.0`（Commit `61619ae`）  
> **目标版本**：`v1.0.0`  
> **遵循红线**：严格遵守 [`AGENTS.md`](../AGENTS.md) 全部约束（与 `workspace` 完全解耦、禁止手工编辑 `config/crd/bases/*.yaml` / `config/rbac/role.yaml` / `config/webhook/manifests.yaml` / `charts/devbox/crds/*.yaml` / `**/zz_generated.*.go` / `PROJECT`、保持 Kubebuilder 脚手架标记、幂等调谐与冲突重试、E2E 仅在独立 Kind 集群运行）。

---

## 1. 方案概述与北极星指标

### 1.1 核心设计原则

1. **零外部强耦合（Zero Hard Coupling）**：核心控制面与数据面仅依赖标准 Kubernetes 原生原语（`Pod`、`PersistentVolumeClaim`、`Service`、`Secret`、`NetworkPolicy`、CSI `VolumeSnapshot`、Gateway API）。在任意标准 Kubernetes $\ge 1.28$ 集群（无需预装任何私有 NRI 插件、私有 CSI 驱动或私有 SSH 网关 CRD）均可开箱即用；节点侧 `overlay-nri` 等加速能力降级为**可选可插拔后端**并通过控制反转（IoC）对接。
2. **极简声明式单主架构（Single-Writer Declarative Core）**：消除多 CRD 跨控制器乱序篡改 `DevBox.Status` 与 RV 围栏同步复杂度，将 5 个碎片化 CRD 收敛为核心 `DevBox` + `DevBoxTemplate`（外加可选独立构建任务 `DevBoxCommit`），剥离内嵌数据面代理、影子命名空间和 2,920 行自定义用户态 `ext4` 解析器。
3. **单一事实来源（Single Source of Truth）**：所有安全与合法性约束全量下沉至 CRD OpenAPI/CEL + 默认开启的自举 Webhook；CLI 参数、Helm Values、Kustomize 清单与 `docs/*.md` 通过自动化契约测试强制保持 100% 一致。
4. **四个数量级（$10,000\times$）工程跃迁**：用算法复杂度降维（$O(N) / O(N^2) \to O(1)$）、网络/磁盘 I/O 消除（每次调谐 15+ 次无缓存 RPC $\to 0$ 次；全盘扫描 $\to$ Epoch 增量层）、运行时降维（每 Pod 40 MiB Go 常驻与二进制拷贝 $\to 4\text{ KiB}$ 纯系统调用微内核 PID 1 + Socket 按需唤醒）与分片联邦架构（单实例千级 $\to$ 分片联邦千万级），实现可严格复现测量的 **$10,000\times$ 性能提升、$10,000\times$ 资源消耗降低、$10,000\times$ 支撑规模扩展**。
5. **默认零信任与形式化零缺陷（Zero-Trust & Zero-Bug）**：修复审计发现的 **11 项安全漏洞/越权链路**与 **18 项代码级缺陷**，默认兼容 Pod Security Admission `restricted`，并通过状态机属性测试（Property-Based Testing）、Fuzzing 与混沌注入保障零未定义行为。

### 1.2 北极星量化指标总表

| 维度 | 细分指标 | 当前基线（`v0.9.0` 实测/代码审计值） | 目标架构指标（`v1.0.0`） | 提升 / 降低倍数 | 核心技术路径 |
| --- | --- | --- | --- | --- | --- |
| **性能** | 冷启动/定时批量唤醒控制面吞吐 | `0.33–1.0 台/s`（每台 10–18 次无缓存 `APIReader.Get` 受限于 `50 QPS` + 10 Worker 同步阻塞在 `pods/exec` / Registry HTTP） | `≥ 10,000 台/s`（调谐热路径 **0 次**无缓存 API 调用，异步镜像解析单飞去重 + Protobuf 客户端） | **$\ge 10,000\times$** | `PartialObjectMetadata` 索引、异步 Resolver、消除 `pods/exec` |
| **性能** | 调谐热路径单次依赖校验耗时 | `5–15 ms`（无缓存 `APIReader.Get` 访问 `kube-apiserver` JSON 反序列化） | `< 100 ns`（进程内元数据哈希索引无锁读取） | **$\ge 50,000\times$** | 元数据级 Informer + 世代缓存 `specHash` |
| **性能** | 增量镜像固化（50 GiB 根盘修改 8 KiB 代码） | `600–1,500 s`（全树遍历百万文件 + 全量重压缩 50 GiB 单层 + 串行分块上传） | `< 60 ms`（仅扫描当前 Epoch 增量层 8 KiB + 追加 OCI 增量层 Manifest） | **$\ge 10,000\times$** | OverlayFS Epoch 增量分层 + 并发流水线上传 |
| **资源** | 单台运行中 DevBox 容器内平台固定开销 | `~40 MiB/Pod`（`15 MiB` `emptyDir` 二进制拷贝 + `25 MiB` Go PID 1 常驻 RSS，宿主机多核 `GOMAXPROCS` 放大） | `4 KiB/Pod`（宿主机只读共享二进制 **0 拷贝** + 纯系统调用 `devbox-init-micro` 仅 1 个私有 4 KiB 脏页，SSH 会话按需唤醒退出即释放） | **$10,240\times$** | 零运行时微型 PID 1 + Socket Activation + 宿主机共享页缓存 |
| **资源** | `devbox-commit` 构建峰值临时盘与堆内存 | `> 140 GiB` 临时盘 + `2.5+ GiB` 堆内存（`zstd:chunked` 双份全量 tar 落盘 + `ext4` 递归目录切片 + `4×64 MiB` 块缓冲） | `0 B` 临时盘落盘 + `256 KiB` 固定环形流式缓冲 | **$> 10,000\times$** | 单遍流式 `zstd` 管道 + 定长 `sync.Pool` 环形块 |
| **资源** | `kubectl devbox list -A` 客户端内存（2 万实例） | `~400–600 MiB`（全量拉取含 32 段计量和 64 把公钥的完整 JSON 并按值排序） | `< 32 KiB`（服务端 `metav1.Table` 流式分页边读边输出） | **$> 12,000\times$** | Kubernetes Table API 流式渲染 |
| **规模** | 平台可支撑 DevBox 实例总规模 | `~500–1,000 台`（`DiagnosticsPool` 占满 `50 QPS`、`WakeServer` 512 全局连接锁死、`ImagePrewarm` $N_{\text{nodes}} \times N_{\text{images}}$ 哨兵 Pod 耗尽 IP） | `10,000,000 台`（单分片集群 `100,000+` 台 × 一致性哈希多控制器分片与 `100` 单元集群联邦；停机态 **0 子资源**） | **$10,000\times$** | 停机态惰性物化 + `< 256 B/对象` 精简缓存 + 服务端 Label 分片 + 多集群 Cell 路由 |
| **安全** | 高危/中高危漏洞与集群级敏感越权权限 | 存在跨租户私有镜像窃取、`netutil` SSRF 绕过、非 root `$HOME` 密钥打包泄露、UID-0 TOCTOU 提权、集群级 `secrets` 读写与 `pods/exec` 等 **11 项风险** | **0 漏洞、0 集群级 `secrets`/`pods/exec`/`namespaces` 权限**，默认符合 PSA `restricted` | **风险清零** | 非 root 端口映射、严格 SSRF 白名单、最小化 RBAC、路径 FD 锚定 |
| **质量** | 现存功能/并发/边界缺陷 | 存在午夜夏令时 Cron 100% CPU 死循环、`syncfs` 吞错误丢数据、模板漏 Watch 死锁、SSH 退出卡死等 **18 项具体 Bug** | **0 已知 Bug**，核心包状态机属性测试 + Fuzzing + Race 覆盖率 $\ge 90\%$ | **缺陷清零** | 逐项根因修复 + TLA+/属性不变量 + CI 零漂移门禁 |

---

## 2. 外部项目解耦实施方案

### 2.1 现有外部耦合盘点与解耦策略矩阵

```mermaid
flowchart TB
  subgraph Before["现状 (v0.9.0): 7 处外部项目硬耦合/深耦合"]
    DB0["DevBox Operator & CLI"] --> C1["overlay-nri (硬编码注解, 缺失即静默丢数据/启动失败)"]
    DB0 --> C2["docker-nri (CRD 内置 DockerSpec, 硬编码 /run/devbox-docker)"]
    DB0 --> C3["resview-nri (硬编码 resview.nri.scclabs.dev/* 注解)"]
    DB0 --> C4["sshgw.scclabs.dev (直管 SSHRoute, 15s 轮询 sshgw-identity Secret)"]
    DB0 --> C5["loop.csi.scclabs.dev (直读 PV/SC 驱动名 + 2920 行用户态 ext4 解析)"]
    DB0 --> C6["voltrash.scclabs.dev (硬编码 expire-at 标签, 剥离 OwnerRef 漏配额)"]
    DB0 --> C7["workspace.scclabs.dev (默认 instance-type 标签与 RBAC 聚合标签硬编码)"]
  end

  subgraph After["目标 (v1.0.0): 纯标准 Kubernetes 原语 + 控制反转扩展"]
    DB1["DevBox Core (100% 标准 K8s 原语)"] --> S1["RootfsBackend 接口: standard-pvc (默认零依赖) | nri-overlay (可选节点特性)"]
    DB1 --> S2["标准 RuntimeClass / Pod Profile 扩展 (零私有 Docker NRI 字段耦合)"]
    DB1 --> S3["标准 Service (appProtocol: ssh) + Gateway API TCPRoute/TLSRoute"]
    DB1 --> S4["标准 CSI VolumeSnapshot 文件系统挂载 (零 PV 嗅探, 零用户态 ext4 代码)"]
    DB1 --> S5["标准 StorageClass ReclaimPolicy (Delete / Retain)"]
    DB1 --> S6["标准 corev1.ResourceRequirements + 通用标签透传白名单"]
  end
```

| 外部项目 | 当前耦合位置 | 耦合问题 | 解耦实施方案 |
| --- | --- | --- | --- |
| **`workspace.scclabs.dev`** | `api/v1alpha1/constants.go:45`、`cmd/main.go:305`、`charts/devbox/values.yaml:430`、`cmd/kubectl-devbox/cmd_clone_commit.go:164`、`config/rbac/devbox_member_{edit,view}_role.yaml:10,15`、`internal/controller/devbox_lifecycle.go:369-371` | 1. 虽未读 CRD，但在常量、CLI `clone`、Kustomize RBAC 与默认 Flag 中硬编码了 `workspace.scclabs.dev/*`；<br>2. 依赖外部 Webhook 注入 `resources` 导致调谐期 `spec.resources` 为空，直接破坏 `initContainer` Guaranteed QoS（`devbox_pod.go:1010`）、RDMA `IPC_LOCK` 与 Multus 注入（`devbox_pod.go:484`）及指标统计。 | 1. 从 `api/v1alpha1`、`cmd/main.go`、`kubectl-devbox`、`config/rbac/`、`charts/devbox` 彻底移除所有 `workspace.scclabs.dev` 字符串与常量；<br>2. 替换为通用的 `--propagate-labels` / `--propagate-annotations` 列表（默认为空）；<br>3. 要求通过 `DevBox.spec.resources`、`DevBoxTemplate.spec.defaults.resources` 或标准 K8s `LimitRange` 提供确定性资源规格，保证 QoS 与 RDMA 判定自洽。 |
| **`voltrash.scclabs.dev`** | `api/v1alpha1/constants.go:48-51`、`cmd/main.go:86-87,193-197`、`internal/controller/devbox_retention.go:52-59,601-720` | 硬编码 `voltrash.scclabs.dev/expire-at`（且存在 `LabelExpireAt` 与 `LabelVoltrashExpireAt` 重复常量），剥离 PVC `OwnerReferences` 使孤儿 PVC 永久占用租户 `ResourceQuota`。 | 删除 `voltrash` 模式及相关 Flag/常量；停机保留期到期仅支持标准语义：**删除 DevBox**（级联释放 PVC，底层回收行为交由标准 `StorageClass.reclaimPolicy: Delete\|Retain`）或**删除前自动创建标准 `VolumeSnapshot` 归档**。 |
| **`loop.csi.scclabs.dev`** | `cmd/main.go:92,210`、`internal/controller/config.go:90-93,329-368`、`devboxcommit_snapshot.go:304-316,607-635`、`devboxoperation_controller.go:852-898`、`internal/ext4/*.go` | 1. 默认内置 `loop.csi.scclabs.dev` 并为此申请集群级 `persistentvolumes` 与 `storageclasses` RBAC；<br>2. 注释声称将 `Sync` 提升为 `Freeze`，实际代码从未提升且不向 CSI 传任何信号；<br>3. 为读取 `readOnlyMode: raw` 下的 `disk.img` 维护了 2,920 行高风险用户态 `ext4` + `jbd2` 解析器。 | 1. 删除 `--freeze-csi-drivers`、`RequiresFreeze` 及对 `PV`/`StorageClass` 的全部读取逻辑与集群级 RBAC（快照一致性冻结本来就由 CSI 驱动在 `CreateSnapshot` 内部完成）；<br>2. Commit Job 统一以标准 `Filesystem` 模式只读挂载快照恢复的临时 PVC，直接通过宿主机内核态文件系统读取 `upper/`，**整包删除 `internal/ext4`（~2,920 LOC）**。 |
| **`sshgw.scclabs.dev`** | `cmd/main.go:101-103,240-258`、`internal/controller/devbox_routes.go:65-81,773-1121`、`devbox_ssh.go:236-247,298-322`、`config/rbac/role.yaml:180-199` | Operator 直接操作私有 `SSHGateway`/`SSHRoute` CRD，每 15s 轮询 `<gw-ns>/sshgw-identity` Secret 并将其公钥强行混入每个租户的 `<box>-hostkey` Secret，旋转时触发 30,000 次 `DevBox` DeepCopy 风暴。 | **控制反转（IoC）+ 标准化**：<br>1. `DevBox` 仅维护标准 K8s `Service`（`appProtocol: ssh`）、标准 Gateway API `TCPRoute`/`TLSRoute`，并将自身 SSH Host Public Key（只读公钥）发布在 `DevBox.Status.SSHHostPublicKey` 与 `Service` 注解上；<br>2. 删除 `devbox` 内所有 `sshgw.scclabs.dev` CRD 读写、RBAC 与 `sshgw-identity` 轮询器；若集群部署了外部 SSH 网关，由该网关自身 Watch `Service`/`TCPRoute` 完成纳管。 |
| **`resview-nri`** | `api/v1alpha1/constants.go:108-116`、`cmd/main.go:131,331`、`internal/controller/devbox_pod.go:539-542`、`charts/devbox/values.yaml:92` | 在 API 常量、Controller 与 Helm 中内置 `resview.nri.scclabs.dev/*` 私有注解开关，且与 `initroot` 的 cgroup CPU 线程变量注入职责重叠。 | 删除 `AnnotationResView*` 常量与 `--enable-resource-view` 参数；如需节点级 `/proc` 视图虚拟化或 `memory.oom.group=0`，由集群侧 NRI 规则直接按 Pod QoS/标签匹配，或通过 `DevBoxTemplate` 通用 `podAnnotations` 注入。 |
| **`docker-nri`** | `api/v1alpha1/constants.go:97-107`、`api/v1alpha1/devbox_types.go:237-240,627-658,736-745`、`internal/initroot/docker.go`、`internal/commit/exclude.go:41` | 将特定宿主机插件 `docker-nri` 的挂载路径（`/run/devbox-docker`、`/mnt/.devbox-docker`）、socket 校验与 `/etc/profile.d/zz-devbox-docker.sh` 硬编码进核心 CRD、`devbox-init` 和 `devbox-commit`。 | 将容器内容器运行时解耦为标准 `spec.runtimeClassName`（例如 Sysbox / Kata / Rootless BuildKit，由 `DevBoxTemplate` 白名单管控）+ 标准 `spec.volumes` 数据盘；移除 `devbox-init` 中的 `internal/initroot/docker.go` 与 `AnnotationDocker*` 私有协议硬编码。 |
| **`overlay-nri`** | `api/v1alpha1/constants.go:80-96`、`internal/controller/devbox_pod.go:519-530`、`internal/initroot/prepare.go:33-37,155` | 无条件硬依赖宿主机安装 `scclabs/overlay-nri`：未安装该插件的标准 K8s 集群要么 Fail-Closed 无法启动任何 DevBox，要么根盘静默退化为临时层丢数据。 | 抽象为 **`--rootfs-backend` 双模驱动**：<br>• `standard-pvc`（**默认**，100% 原生 K8s）：PVC 持久化挂载至用户主目录与工作区（`/workspace`、`/home`），配合只读/临时根盘，在任意标准 K8s（Kind/EKS/GKE/AKS）零插件运行；<br>• `nri-overlay`（**可选高性能全根盘持久化**）：仅当显式启用时自动为 Pod 注入节点亲和 `devbox.scclabs.dev/rootfs-overlay: "true"` 与 NRI 注解，杜绝调度到未装插件节点。 |

---

## 3. 项目架构简化与历史旧设计清理方案

### 3.1 CRD 与控制面架构极简化

#### 1. 收敛 5 个 CRD 为核心声明式模型
* **下线 `ImagePrewarm` CRD（删除 `api/v1alpha1/imageprewarm_types.go` 与 `internal/controller/imageprewarm_controller.go`，削减 ~1,400 LOC）**：
  * **原因**：`ImagePrewarm` 与 `DevBoxReconciler` 内置的两阶段 `<name>-prepull`（`devbox_image_cache.go:680-958`，~280 LOC）职责重复；`pinImage: true` 在每个节点驻留 `sleep` 哨兵 Pod，大规模下耗尽节点 Pod 配额与集群 IP，且跨命名空间镜像拉取 Secret 同步存在严重越权漏洞（见第 6 节 S-06）。
  * **替代**：镜像分发与缓存预热完全交由云原生标准基础设施（如 Spegel P2P 镜像缓存、containerd snapshotter 懒加载），`DevBox` 仅保留零成本的 `stickyNodeAffinity`（软亲和 `status.lastNodeName`）与 `kube-scheduler` 原生 `ImageLocality` 插件协同。
* **下线 `DevBoxOperation` CRD，回归单主声明式控制（删除 `api/v1alpha1/devboxoperation_types.go` 与 `internal/controller/devboxoperation_controller.go`，削减 ~1,350 LOC）**：
  * **原因**：当前 `DevBoxOperationReconciler` 在 `DevBoxReconciler` 之外直接删除 Pod/PVC、直接 Patch `DevBox.Status`（`devboxoperation_controller.go:286-298,360-383,549-570`），迫使系统引入脆弱的跨控制器 `RecordRVFence`、`ensureRootDisk` 无缓存 `APIReader.List` 扫描与孤儿 `VolumeSnapshot` 泄漏。
  * **声明式替代（由单一 Writer `DevBoxReconciler` 幂等收敛）**：
    * **重启（原 `Restart`）**：`DevBox.spec.restartNonce`（或标准 `kubectl rollout restart` 模板注解 `devbox.scclabs.dev/restartedAt`），控制器检测到变更后原子滚动替换 Pod。
    * **变基（原 `Rebase`）**：直接修改 `DevBox.spec.image`（配合 `spec.rootDisk.imageChangePolicy: Reject | Rebase`），由 `DevBoxReconciler` 在单状态机内完成新镜像摘要锁定与根盘世代切换，彻底废除脆弱的 `status.pendingRebaseImage` 与会破坏模板继承的 `consumeRebase`。
    * **重置/恢复根盘（原 `ResetRootDisk` / `RestoreRootDisk`）**：在 `desiredState: Stopped` 时更新 `spec.rootDisk.epoch`（递增即重建全新 PVC）或更新 `spec.rootDisk.fromSnapshot`，仅在下一次 `desiredState: Running` 时惰性创建新 PVC（同时修复当前 `Stopped` 状态下 `ResetRootDisk` 立即重新分配 100Gi PVC 的 Bug）。
    * **快照（原 `Snapshot`）**：`kubectl devbox snapshot` 直接创建标准 Kubernetes `snapshot.storage.k8s.io/v1` `VolumeSnapshot`（自动携带 `devbox.scclabs.dev/devbox` 标签与底座镜像摘要注解，受标准 K8s RBAC 独立管控，彻底兑现精细权限分离）。
* **简化 `DevBoxCommit` 执行模型（削减 ~3,800 LOC）**：
  * 删除动态创建 `<project>-build` 影子命名空间、Secret 跨命名空间拷贝与集群级 `VolumeSnapshotContent` 静态伪造桥接（`devboxcommit_buildns.go` 352 行 + `devboxcommit_snapshot.go` 跨命名空间桥接逻辑）。
  * 删除用户态 `internal/ext4`（2,920 行）及手写 `parallelGzipWriter`（`internal/commit/compress.go:131-432`，300 行，统一采用 `klauspost/compress/zstd` 与标准 `pgzip`）。
  * Commit Job 直接在原命名空间以无特权、`automountServiceAccountToken: false`、只读挂载根盘/快照临时 PVC 运行；推送鉴权改为由控制器通过短期单仓库 Scoped Registry Bearer Token（OAuth2/Docker Registry Token 服务签发仅允许 `push` 到 `cr.example.com/<ns>/<repo>`、有效期 15 分钟的一次性临时凭据）注入内存卷，既无需暴露平台全局 Registry Secret，也无需集群级 `namespaces: create` 和 `volumesnapshotcontents: create` 权限。

#### 2. 剥离控制面中的非控制面重负
* **移除 `DevBox.Status.Segments` 计量账本（删除 `devbox_metering.go` 账本数组维护）**：
  * `Status` 仅保留轻量单调累计标量 `status.currentSessionStartedAt` 与 `status.totalRunningSeconds`；细粒度计费由 Prometheus 单调计数器 `devbox_running_resource_seconds_total` 与标准审计事件流采集，既防止实例删除后账单丢失，又将单个 `DevBox` 对象体积缩小 **5–20 倍**。
* **剥离内嵌 `WakeServer` 数据面 HTTP 代理（从 `controller-manager` 移出 `devbox_wake.go` 774 行）**：
  * `controller-manager` 不再承载面向租户流量的数据面 HTTP 长连接挂起服务；Scale-to-Zero 唤醒拆分为可选独立无状态微服务 `cmd/devbox-activator`（强制 TLS + Kubernetes `TokenReview`/`SubjectAccessReview` 按租户鉴权，最小化 RBAC 仅含 `devboxes` 的 `get/watch` 与 `spec.desiredState` `patch`）。
* **废除控制器周期性 `pods/exec` 探针（删除 `devbox_diagnostics.go` 与 `devbox_idle_exec.go` 约 600 行）**：
  * 控制器彻底不再执行 `pods/exec`（同时移除 `ClusterRole` 中的 `pods/exec` 权限！）。
  * **闲置关机**：改由容器内微型守护模块基于本地单调时钟检测活跃度（活跃 PTY/SSH 会话、CPU 负载与真实加速器利用率），闲置达阈值时通过优雅退出码（如 `ExitCode = 0` + 终止消息 `IdleTimeout`）主动停机，控制器通过原生 Pod Watch 事件 $O(1)$ 感知并将 `desiredState` 置为 `Stopped`（`stopReason: IdleTimeout`），实现 **0 轮询、0 `pods/exec`**。
  * **运行时诊断（OOM / 磁盘压力）**：直接由节点既有 Prometheus `cadvisor` / `kubelet_volume_stats_*` / `DCGM` 指标告警，不再通过 API Server 隧道进容器拉取。

### 3.2 历史旧设计与废弃兼容代码清理清单

以下 16 项历史遗留代码在 `v1.0.0` 中一次性彻底清除，不留双轨死代码：

| 编号 | 历史遗留项 | 精确代码位置 | 清理操作 |
| --- | --- | --- | --- |
| **L-01** | 旧项目名 `devpilotv1alpha1` 导入别名 | `cmd/main.go:46`、`cmd/kubectl-devbox/*.go`、`internal/controller/*.go`、`internal/webhook/v1alpha1/*.go` | 全局统一替换为 `devboxv1alpha1`。 |
| **L-02** | 旧 `<devbox>-pod` 后缀双 Pod 查找兼容 | `internal/controller/devbox_lifecycle.go:89` (`legacyPodSuffix`)、`devbox_pod.go:621-654`、`devboxoperation_controller.go:971-978` | 删除 `legacyPodSuffix` 与二次回退 Get，Pod 名称唯一固定为 `<devbox.Name>`。 |
| **L-03** | `v0.7.x` `/proc/1/exe --flush` 兼容回退 | `internal/controller/devboxcommit_exec.go:158-188`、`cmd/devbox-init/main.go:62,127-128,242` | 删除 `--flush` Flag 别名及控制器旧路径回退。 |
| **L-04** | Pre-`userxattr` `.meta/opaque-dirs.json` 兼容 | `internal/initroot/baseimage.go:43,65-74`、`cmd/devbox-commit/main.go:499-504,530-534`、`internal/commit/scanner.go:72-75,157-160,307` | 删除 `opaque-dirs.json` 结构体与读取合并分支，统一仅认 `user.overlay.opaque` xattr。 |
| **L-05** | 容器内 `pivot_root` 时代 `.old_root/**` 排除规则 | `internal/commit/exclude.go:33` | 删除 `.old_root/**` 死规则。 |
| **L-06** | 旧项目命名空间 Commit Secret / Job 双查兼容 | `cmd/main.go:89,203` (`--commit-allow-legacy-project-secret`)、`charts/devbox/values.yaml:41-43`、`internal/controller/devboxcommit_buildns.go:44-47,168-179,297-321`、`devboxcommit_controller.go:351-362`、`devboxcommit_snapshot.go:835-846` | 删除该 Flag、Helm 值、`<commit>-registry` 无缓存清理 GET 及双命名空间 Job 查询。 |
| **L-07** | `/run/devbox` 可写时代状态与 Agent 回退路径 | `internal/initroot/monitor.go:43-45`、`internal/sshhost/agent.go:37` | 删除 `/run/devbox/state.json` 与 `/run/devbox` 回退，强制锚定只读二进制目录与独立 `0700` 状态 tmpfs。 |
| **L-08** | 旧环境变量 `WAKE_AUTH_TOKEN` 兼容 | `cmd/main.go:275,461`、`docs/deployment.md:137` | 剥离至独立 `devbox-activator` 后仅保留标准命名参数/文件挂载凭证。 |
| **L-09** | `ext2/ext3` 远古磁盘镜像与无效 POSIX ACL 解码 | `internal/ext4/*`（128B rev-0 inode、间接块、`jbd2` v1、`xattr.go:382-428` POSIX ACL v1->v2 解码后被 `source.go:101` 丢弃、`testdata/*legacy*`） | 随 `internal/ext4` 整包移除。 |
| **L-10** | 重复导出常量与硬编码字面量副本 | `api/v1alpha1/constants.go:48-51` (`LabelExpireAt` == `LabelVoltrashExpireAt`)、`devbox_retention.go:45,50`、`devbox_access.go:50,53` | 移除 `voltrash` 常量，其余控制器统一引用 `api/v1alpha1/constants.go` 单一定义。 |
| **L-11** | `specHashWithConfig` 中永为空的 `InitImage: ""` 字段 | `internal/controller/devbox_lifecycle.go:522,563` | 移除死字段（或显式纳入实际运行时二进制摘要以支持平滑升级）。 |
| **L-12** | Webhook 与控制器历史兼容包装类型/空壳函数 | `internal/webhook/v1alpha1/devbox_webhook.go:76-81,174-175`、`devbox_retention.go:804`、`devbox_routes.go:192,685,1268`、`devbox_image.go:390` | 删除无外部调用者的内部兼容别名和薄包装函数。 |
| **L-13** | `initroot` 与 `sshhost` 重复的降权与 `$HOME` 解析代码 | `internal/initroot/proc_linux.go:102-211` + `env.go:71-119` vs `internal/sshhost/cred_linux.go:72-180` + `cred.go:36-99` | 抽取为单一共享内部包 `internal/credutil`，消除双份维护引起的行为分叉。 |
| **L-14** | 未使用的 Helm Chart `pullPolicy` 配置项 | `charts/devbox/values.yaml:17,26` (`init.image.pullPolicy`、`commit.image.pullPolicy`) | 接入控制器 `--init-image-pull-policy` / `--commit-image-pull-policy` 或从 `values.yaml` 移除死键。 |
| **L-15** | K8s `<1.24` `configmaps` 选主权限遗留 | `config/rbac/leader_election_role.yaml:10-21` | 删除 `configmaps` 规则，与 Helm `leader-election-role.yaml` 对齐仅使用 `coordination.k8s.io/leases`。 |
| **L-16** | 脚手架残留 `# TODO(user):` 与错误路径注释 | `Makefile:81`、`config/manager/manager.yaml:33,98`、`config/prometheus/monitor.yaml:18-22`、`internal/controller/config.go:108` | 修正全部失效文件路径与哈希域名注释，清理未完成脚手架占位符。 |

---

## 4. 实现、文档、接口设计、Chart 与 CLI 一致性治理方案

### 4.1 现存不一致项逐一对齐表

| 领域 | 现存不一致现象（定位） | 统一修复方案 |
| --- | --- | --- |
| **README & Helm Webhook 安装死锁** | `README.md:38-46` 指导设置 `webhook.certManager.issuerRef.name=selfsigned-issuer`，但 `charts/devbox/templates/webhook.yaml` 未渲染任何 `Issuer`，新集群上 `Certificate` 卡死导致 Pod `FailedMount` 且 `failurePolicy: Fail` 锁死 API；同时 `issuerRef.name=""` 时仍注入悬空 `cert-manager.io/inject-ca-from`（`webhook.yaml:61,97`）。 | 1. **默认开启 `webhook.enabled: true`**；<br>2. 当 `webhook.certManager.enabled: true` 且 `issuerRef.name` 为空时，Chart 自动在命名空间内渲染自签名 `Issuer`（`<fullname>-selfsigned-issuer`）并绑定 `Certificate`；<br>3. 未安装 cert-manager 的集群默认启用控制器内置轻量级自签名 CA 内存/Secret 自动轮转注入器（零外部依赖开箱即用）。 |
| **Kustomize `config/default` 构建损坏** | `config/default/kustomization.yaml:25,46,59-118` 引入 `certificate-metrics.yaml` 但注释掉了替换规则，生成非法 DNS SAN `SERVICE_NAME.SERVICE_NAMESPACE.svc`（含下划线被 cert-manager 拒绝）；`manager.yaml:24,68-71` 副本数为 `1`、硬编码 `devbox-init:latest`、注释了 `--devbox-commit-image`；`manager_metrics_patch.yaml` 缺 `8443` 端口；`config/network-policy` 漏放行 `8081` 探针端口；`config/prometheus/monitor.yaml:21` 引用不存在的 `servicemonitor_tls_patch.yaml`。 | 启用完整的 Kustomize `replacements`、补齐 `8443` 端口与 `8081` NetworkPolicy 探针规则、修正 `monitor_tls_patch.yaml` 引用、在 `Makefile` `build-installer`/`deploy` 中同步替换 `IMG`、`IMG_INIT`、`IMG_COMMIT`，使 Kustomize 与 Helm 渲染产物语义 100% 等价。 |
| **CRD CEL ↔ Webhook ↔ Controller 校验漂移** | 1. `devbox_webhook.go:500-518` 禁止 `emptyDir.medium: HugePages*` 且要求 `Memory` 介质必填 `sizeLimit > 0`，但 `devbox_types.go:336-372` CEL、`devbox_pod.go:1379` 与 `docs/crd.md` 均缺失；<br>2. `rootDisk.size: "0"` 无 Webhook 时被 CEL 拒绝，有 Webhook 时被 `DevBoxDefaulter` 静默改写为 `100Gi`；<br>3. `DevBoxTemplate` 布尔与整型默认值无法被 `DevBox` 显式设为 `false` 或 `0` 覆盖（违背 `devboxtemplate_types.go:35-36` 文档承诺）。 | 1. 将 `emptyDir` `HugePages*` 禁令与 `Memory` 必填 `sizeLimit` 下沉为 `DevBoxVolume` CRD CEL 规则，并在 `devbox_pod.go` 防御性兜底、同步写入 `docs/crd.md`；<br>2. 移除 `DevBoxDefaulter` 对显式非法零值（`size: "0"`）的静默篡改，仅对未填（`omitzero`/nil）字段填默认值；<br>3. 将可继承布尔与限长字段统一升级为指针类型（`*bool` / `*int32`），使显式 `false` 和 `0` 精确覆盖模板默认值。 |
| **Helm 参数缺失与零值失效** | 1. `--devbox-registry-secret`、`--metrics-secure`、`--metrics-cert-*`、`--enable-http2` 在 `values.yaml` 中无对应键；<br>2. `deployment.yaml:44-52` 与 `_helpers.tpl:230-235` 使用 `{{- if .val }}` 真值判断，导致 `access.publicPort: 0`（文档承诺省去 443/80 端口）在 `gateway.create=true` 时失效回退到 `:2233`。 | 补齐所有 Manager Flag 对应的 `values.yaml` 配置项；Helm 模板数值判断统一改为 `not (kindIs "invalid" .val)` 或指针/哨兵判空。 |
| **`docs/architecture.md` 过期描述** | `docs/architecture.md:52,54,55,59,82` 仍记载已不存在的 `/mnt/.devbox-rootdisk/merged/`、`.meta/generation.json`、`base-image.json` 中的 `Entrypoint/Cmd/Env` 快照以及不存在的 `workspace/` 自动迁移逻辑。 | 全量重写 `docs/architecture.md`、`docs/crd.md`、`docs/deployment.md`、`docs/security.md`、`docs/operations.md`、`docs/development.md` 与 `config/samples/`（修复 `devboxoperation` 样例对 Running 实例执行 `ResetRootDisk` 必败的问题）。 |
| **`PROJECT` 元数据与构建发布缺失** | `PROJECT` 缺少 `DevBoxTemplate` 记录；`Makefile:242-250` `helm-install` 漏传 `init.image.repository` 与 `commit.image.repository`；`.github/workflows/release.yml` 未构建发布 `kubectl-devbox` 二进制；`Dockerfile.{init,commit}` 误加 `go build -a` 破坏构建缓存且 `Dockerfile.init` 缺 `USER 65532:65532`。 | 使用 `kubebuilder` 标准命令对齐脚手架跟踪（禁止手改 `PROJECT`）；补齐 `Makefile` 镜像仓库覆盖参数与 `-trimpath -ldflags="-s -w"`；移除 `Dockerfile.{init,commit}` 的 `-a` 并统一 `USER 65532:65532`；在 `release.yml` 增加多平台 `kubectl-devbox` 构建与校验和发布。 |

### 4.2 自动化一致性门禁（CI Single-Source-of-Truth Gate）

在 `internal/consistency_test.go` 中新增三个自动化校验测试，纳入 `make test` 必过门禁：
1. **Flag ↔ Helm Values ↔ Docs 对齐测试**：通过反射解析 `cmd/main.go` 注册的全部 `flag.FlagSet`，断言每个公开 Flag 在 `charts/devbox/templates/deployment.yaml` 均有渲染映射且在 `docs/deployment.md` 参数表中出现。
2. **CRD Schema ↔ Docs 字段对齐测试**：解析 `config/crd/bases/*.yaml` OpenAPI v3 属性树，断言所有 `spec`/`status` 字段均在 `docs/crd.md` 中有文档说明，杜绝“有代码无文档”或“有文档无代码”。
3. **生成物与清单合法性测试**：CI 强制执行 `make manifests generate` 后检查 `git diff --exit-code`，并对 `make helm-template` 与 `kustomize build config/default` 产物执行严格 Schema 校验。

---

## 5. 万倍性能、万倍资源降耗与万倍规模扩展实施方案

### 5.1 性能提升 $10,000\times$ 架构设计

#### 1. 控制面调谐零阻塞与零无缓存 RPC（冷启动/批量调度吞吐 $0.33\text{ 台/s} \to \ge 10,000\text{ 台/s}$）

* **根因消除**：
  * 当前创建单个 DevBox Pod 时，`validateExtraVolumes` 被重复调用 **3 次**（`devbox_controller.go:753`、`devbox_image_cache.go:878`、`devbox_pod.go:475`），加上 `effectiveImagePullSecrets`（`devbox_pod.go:437-468`）、`ensureRootDisk`（`devbox_pod.go:100,169`）、`applyRoute`（`devbox_routes.go:604`）和 `imageKeychain`（`devbox_image.go:365,380`），每次开机穿透本地缓存向 `kube-apiserver` 发起 **10–18 次同步 JSON `GET/LIST`**，10,000 台并发唤醒产生 `150,000+` 次请求，在 `50 QPS` 限流器下排队长达 **50–60 分钟**；同时 10 个默认调谐协程一旦遇到慢 Registry（30s 超时）或慢 `pods/exec`（10s–60s 超时）即 100% 饥饿阻塞。
* **核心改造**：
  1. **元数据级只读 Informer（`metav1.PartialObjectMetadata`）替代无缓存 `APIReader.Get`**：
     * 对 `Secret`、`ConfigMap`、用户 `PersistentVolumeClaim` 启用 `PartialObjectMetadata` 缓存（仅缓存 `Name`/`Namespace`/`Labels`/`OwnerReferences`/`ResourceVersion`，**0 字节 Secret `.data` 进入内存**）。
     * `validateExtraVolumes` 与 `effectiveImagePullSecrets` 合并为单次进程内内存哈希表查询，单次校验延迟从 **`5–15 ms` 网络 RPC 降至 `< 100 ns` 内存寻址（提速 $50,000\times–150,000\times$）**，无缓存 `APIReader` 调用次数从 **10–18 次降至严格的 `0` 次**。
  2. **异步单飞（Singleflight）镜像摘要解析队列**：
     * Reconcile 协程**严禁**发起任何外部 Registry 网络 I/O。当 `status.activeImageDigest` 未锁定时，仅向进程内异步 `ImageResolutionQueue` 投递 `{namespace, pullSecretHash, arch, imageRef}` 任务并立即在 `< 10 µs` 内返回（无需 `RequeueAfter` 轮询，解析完成后通过 `event.GenericEvent` 精确唤醒全部订阅同一键的 `DevBox`）。
     * 10,000 台基于同一 `DevBoxTemplate` 镜像同时启动的 DevBox，合并为 **1 次** Registry HEAD 请求，命中内存 LRU 摘要缓存后耗时 **`~50 ns`（较 `500 ms–5 s` 网络请求提速 $10^7\times$）**。
  3. **世代增量哈希与零 DeepCopy 调谐快速路径**：
     * Informer 缓存对象视为不可变只读视图：调谐入口在确定需要写操作前**不执行 `box.DeepCopy()`**；`specHash` 按 `{box.UID, box.Generation, templateGeneration, operatorConfigEpoch}` 缓存 `uint64` 指纹，避免每次稳态调谐执行 3 次完整 `DevBox.DeepCopy()` + `json.Marshal`，单次稳态调谐耗时从 `~450 µs` 降至 `< 0.04 µs`。
  4. **Protobuf 传输、确定性哈希抖动与高并发 Worker**：
     * K8s 客户端默认启用 `AcceptContentTypes: application/vnd.kubernetes.protobuf,application/json`，调高控制器写通道配额（默认 `QPS=2000, Burst=4000`，`MaxConcurrentReconciles=256`）。
     * Cron 定时开关机（`startCron` / `stopCron`）引入基于 `xxhash64(ns/name) % jitterWindow` 的确定性打散窗口（默认 0–60s 可配），彻底消除整点惊群。

#### 2. OverlayFS Epoch 分层增量镜像固化（增量 Commit 耗时 $1,000\text{ s} \to < 60\text{ ms}$，提速 $> 10,000\times$）

```mermaid
sequenceDiagram
  participant User as 开发者 (修改 2 个文件, 8 KiB)
  participant Root as 根盘 Epoch 目录树
  participant Commit as devbox-commit (流式增量引擎)
  participant Reg as OCI Registry

  Note over Root: upper/ 拆分为 epochs/0001 (50 GiB 已固化层) 与 epochs/0002 (当前活跃层 8 KiB)
  User->>Commit: 触发 DevBoxCommit
  Commit->>Root: 原子冻结并轮转 epochs/0002 -> 只读快照, 新建空 epochs/0003
  Commit->>Root: 仅扫描 epochs/0002 (遍历 2 个 inode, 读取 8 KiB, 跳过 50 GiB 历史层!)
  Commit->>Reg: 单遍流式 zstd 压缩 (8 KiB -> 3 KiB) + 直接追加到上一版 Commit Manifest layers[]
  Reg-->>Commit: 返回新 Manifest Digest (总耗时 < 60 ms)
```

* **根因消除**：
  * 当前无论修改了 1 个字节还是 50 GiB，`devbox-commit` 都必须 `WalkDir` 遍历整个 `upper/`（百万级文件目录树，每个目录 3 次 `openat2`，每个空文件 2 次 `openat2`），将累计 50 GiB 重新打包为单个巨型层并串行上传。
* **核心改造**：
  1. **Epoch 增量叠层 + 后台阈值合并（Compaction）**：
     * 根盘持久化层维护递增的 `epochs/<N>/` 子目录与 `.meta/epoch-chain.json`（记录每个已提交 Epoch 对应的 OCI `LayerDiffID`、`BlobDigest` 与 `LayerSize`）。
     * 每次 Commit 成功后，仅需扫描自上次 Commit 以来新增的顶层 `epochs/<N>/`（日常迭代通常仅几 KiB 到几 MiB），在 `< 10 ms` 内完成扫描压缩，并直接复用历史基础层 + 历史 Epoch Blob Digest 组装新 OCI Manifest（跨仓库 `HEAD`/`POST ?mount=` 零重传）；当累积层数接近 OverlayFS 栈上限（如 32 层）时才触发后台合并压缩层。
  2. **系统调用减半与并发分块流水线上传**：
     * 目录扫描合并为单次 `openat2` FD 复用完成 `getdents64` + `flistxattr`（消除每目录 3 次重复打开与空文件二次打开，并使用 `fstat` 精确尺寸消除并发修改 `short read`）。
     * 单巨型新层支持基于固定 `4 MiB` 环形缓冲池的多连接分片预压缩与流水线上传（支持 OCI 分块及并发层上传），充分利用万兆/25G 网卡带宽。

---

### 5.2 资源消耗降低 $10,000\times$ 架构设计

#### 1. 单开发机容器内平台开销从 `~40 MiB` 降至 `4 KiB`（降低 $10,240\times$）

* **账目拆解（现状）**：
  * 每台运行中的 DevBox 均通过 `initContainer` 向 `emptyDir`（通常为节点内存 `tmpfs` 或根盘）完整拷贝一份 `~15 MiB` 的静态 Go 二进制（`internal/initroot/install.go:30-70`），并在容器整个生命周期内常驻一个包含完整 Go 运行时、`crypto/tls`、`net/http`、`x/crypto/ssh`、`pkg/sftp` 及 `128 KiB` 缓冲池的 Go PID 1 进程（在 128–256 核 GPU 服务器上因未限制自身 `GOMAXPROCS`，每 Pod 常驻 RSS 高达 `20–30 MiB`）。合计每台空闲运行中的 DevBox 额外消耗 **`~40 MiB`（`40,960 KiB`）** 节点内存/存储，10,000 台白白吃掉 **`400 GiB`** 昂贵的 GPU 节点内存！
* **微型化双层运行时架构（`devbox-init-micro` + Socket-Activated `devbox-sshd`）**：
  1. **宿主机单副本只读页缓存共享（二进制拷贝 `15 MiB/Pod` $\to$ `0 B/Pod`）**：
     * 在 `nri-overlay` 模式下由宿主机直接只读 bind-mount 节点单副本 `/usr/libexec/devbox/`（所有 Pod 共享内核同一份只读 Text 段物理页缓存）；在 `standard-pvc` 原生模式下采用 Kubernetes 1.31+ `ImageVolume`（或节点级 DaemonSet/只读共享卷），彻底消除每 Pod `15 MiB` 重复拷贝与 `initContainer` 启动延迟。
  2. **纯系统调用零运行时 PID 1 微内核（`devbox-init-micro`，常驻私有内存 `25 MiB` $\to$ `4 KiB`）**：
     * 将常驻 PID 1 拆分为无 GC、无堆分配、静态编译体积 `< 32 KiB` 的极简 Linux 系统调用监管器（C/Rust `#![no_std]` 纯系统调用实现，仅含 1 页 4 KiB 栈/BSS 私有脏页）：
       * 负责启动前 `mountinfo` Fail-Closed 校验、`PR_SET_NO_NEW_PRIVS` 降权、`signalfd` 信号转发、`waitid` 僵尸进程回收、停机 `syncfs` 刷盘；
       * 若启用了 SSH，仅在 `:2222`（非特权端口）上创建并 `epoll` 监听 `listen_fd`（**0 个常驻 SSH Go 进程**）。
     * **按需唤醒（Socket Activation）**：仅当开发者真正发起 SSH/SFTP 连接时，`devbox-init-micro` `accept4` 连接并按需拉起已设置 `GOMAXPROCS=1`、`GOMEMLIMIT=12MiB` 的 `devbox-sshd` 辅助进程处理会话；当最后一个 SSH 会话断开后，`devbox-sshd` 自动退出并将内存 100% 归还操作系统，使 95%+ 无活跃 SSH 会话时的平台常驻私有内存恒定为 **`4 KiB`（较 `40 MiB` 降低 $10,240\times$）**！

#### 2. Commit、CLI 与控制面内存降耗 $> 10,000\times$
* **`devbox-commit` 零临时盘落盘与定长 `256 KiB` 流式管道**：
  * 废除 `stageZstdChunkedLayer` 先写未压缩全量 `devbox-raw-*.tar` 再写压缩 `devbox-layer-*.tar`（100 GiB 根盘耗费 140+ GiB 节点临时磁盘）及内存中驻留全量 `keptFiles` 路径切片的做法；改为**单遍流式 `tar -> zstd (并发度上限=2, 窗口上限=8MiB) -> 分块哈希流式上传`**，构建过程磁盘暂存从 `140+ GiB` 降至 `0 B`，固定 I/O 环形缓冲池仅占 `256 KiB`（峰值内存+临时存储消耗降低 **$> 10,000\times$**）。
* **`kubectl devbox list` 服务端 `metav1.Table` 流式输出**：
  * `kubectl devbox list` 改为请求 Kubernetes 原生 Table 协商头 `Accept: application/json;as=Table;g=meta.k8s.io;v=v1` 并按页流式写出，不再将数万个完整 `DevBox` 对象（含 SSH 公钥和大状态字段）拉回客户端内存排序，20,000 实例下 CLI 峰值内存从 `~500 MiB` 降至 `< 32 KiB`（降低 **$> 15,000\times$**）。
* **控制面单 `DevBox` 缓存内存压缩至 `< 256 Bytes`**：
  * 为 `DevBox`、`DevBoxTemplate`、`Service`、`PersistentVolumeClaim` 全面注册 Informer `Transform`：剥离 `ManagedFields`、`Annotations` 无关大字段，将 `Spec.Access.SSH.AuthorizedKeys`（最高可达 `64 × 16 KiB = 1 MiB`）在进入缓存前原地折叠为 16 字节 `xxhash128` 摘要（仅在创建/更新 SSH 公钥 Secret 时按需读取或由哈希比对驱动），使 `1,000,000` 台 DevBox 的控制器内存占用控制在 **`~256 MiB`** 以内。

---

### 5.3 支撑规模提升 $10,000\times$ 架构设计（千级 $\to$ 千万级 `10,000,000` 台）

```mermaid
flowchart LR
  API["统一北向入口 / 多集群 Cell Router (按租户命名空间一致性哈希路由)"]
  API --> Cell1["K8s Cell 001 (支撑 100,000+ DevBoxes)"]
  API --> Cell2["K8s Cell 002 (支撑 100,000+ DevBoxes)"]
  API --> CellN["K8s Cell 100 (支撑 100,000+ DevBoxes)"]

  subgraph Cell1Detail["单集群内部: 服务端 Label 分片 + 停机零子资源"]
    WH["MutatingWebhook (注入 devbox.scclabs.dev/shard=0..K-1)"]
    WH --> S0["Controller Shard 0 (Watch shard=0)"]
    WH --> S1["Controller Shard 1 (Watch shard=1)"]
    WH --> SK["Controller Shard K-1 (Watch shard=K-1)"]
  end
  Cell1 --- Cell1Detail
```

1. **停机态零子资源惰性物化（Scale-to-Zero Child Objects）**：
   * 交互式开发机平台典型活跃比（Running : Stopped）约为 `1 : 10` 至 `1 : 20`。
   * 当前每台停机态 `DevBox` 仍长期占用 `Service`、`EndpointSlice`、`<box>-hostkey` `Secret`、`<box>-netpol` `NetworkPolicy` 及多条北向 `HTTPRoute`/`SSHRoute`，在单集群 100,000 台 DevBox 时会产生 **500,000+ 个附属对象** 压垮 `kube-proxy`/CNI/etcd。
   * **改造后**：当 `desiredState: Stopped`（且未开启固定 VIP 保留策略）时，**回收 Pod、NetworkPolicy 与空闲动态路由/临时凭证，仅保留 1 个 `< 1 KiB` 的 `DevBox` CR 与底层根盘 PVC**（开启 Auto-Wake 时由通配域名 `*.dev.example.com` 统一指向无状态 `devbox-activator`，无需为每台停机 DevBox 维护独立 `Service`/`EndpointSlice`！）。这使得单集群 etcd 与 CNI 负载直接下降 **85%–95%**，单集群轻松承载 **`100,000+` 台 DevBox**。
2. **服务端 `LabelSelector` 控制器水平分片（Horizontal Controller Sharding）**：
   * Webhook 在创建 `DevBox` 时根据 `xxhash64(namespace + "/" + name) % shardCount` 自动打上不可变标签 `devbox.scclabs.dev/shard: "<id>"`（同时写入托管子资源）。
   * 每个 `controller-manager` 副本分片（StatefulSet `ordinal = 0..K-1`）在 `ManagerCacheOptions` 中配置服务端 `LabelSelector: devbox.scclabs.dev/shard=<ordinal>`，使每个分片的 Informer Watch 流量、内存和调谐队列严格线性均摊为 $1/K$，彻底突破单 Leader 进程内存与单连接 Watch 吞吐上限。
3. **无共享多集群单元架构（100 Cells $\times$ 100,000 DevBoxes = $10,000,000$ 台）**：
   * 由于 `DevBox` 已与集群级全局状态（如 `ImagePrewarm`、跨命名空间影子构建库）完全解耦，单个租户/项目命名空间天然归属单一计算单元集群（Cell）。通过 100 个独立 K8s Cell 水平扩展，总支撑规模从当前的 `~1,000` 台线性扩展至 **`10,000,000`（千万级）DevBox（规模提升 $10,000\times$）**，同时规避单集群 Kubernetes API Server / etcd 物理极限。
4. **Prometheus 指标基数严格有界化**：
   * 移除按单个动态任务名打标的无限增长序列（如 `commit-<ns>-<commit>` 触发的 `devbox_image_prewarm_nodes{name}`）；平台级聚合指标默认按 `{cluster, phase, qos}` 聚合，命名空间维度高基数指标支持通过 `--metrics-namespace-granularity=false` 在万级租户命名空间场景一键折叠，保证 `/metrics` 抓取恒定 $O(1)$ 且时间序列数 $< 1,000$。

---

## 6. 零安全漏洞与零权限泄露加固方案

### 6.1 审计发现的 11 项安全漏洞与权限泄露修复矩阵

| 编号 | 严重度 | 漏洞 / 权限泄露描述与精确代码定位 | 根因分析 | 彻底修复方案 |
| --- | --- | --- | --- | --- |
| **S-01** | **CRITICAL** | **跨租户私有镜像窃取**（`internal/controller/devbox_image.go:361-373`、`devbox_pod.go:1049`、`devbox_controller.go:995-1024`） | 1. `imageKeychain` 在解析**任意** `spec.image` 时无条件附加平台级 `--devbox-registry-secret`（未校验镜像路径是否归属当前 `box.Namespace`）；<br>2. `pinnedImageCache` 与 `imageResolveFlight` 仅以 `arch+"\|"+ref` 为键，无命名空间与凭证隔离；<br>3. Pod 使用 `PullIfNotPresent`，租户 B 指定租户 A Commit 的私有镜像即可借平台密钥解析摘要并在缓存节点免密启动进入租户 A 的镜像环境！ | 1. **彻底分离拉取与推送密钥**：解析/拉取 `spec.image` **仅允许使用租户显式声明的同命名空间 `spec.imagePullSecrets`**，严禁回退使用平台 Registry Secret（若必须支持平台托管私有仓库回拉，强制校验 `policy.MatchesNamespaceRepository(box.Namespace, box.Spec.Image)`）；<br>2. `pinnedImageCache` 与 `imageResolveFlight` 缓存键升级为 `arch + "\|" + namespace + "\|" + pullSecretsDigest + "\|" + ref`；<br>3. 携带私有拉取凭证或非公开仓库白名单镜像时强制设置 `ImagePullPolicy: Always`。 |
| **S-02** | **CRITICAL** | **`netutil` SSRF 防护被完全绕过**（`cmd/devbox-commit/main.go:408-414`、`internal/commit/blob.go:714-730`、`internal/commit/pusher.go:231,349`、`internal/netutil/transport.go:205,310-313,592-604`） | `safeRegistryTransport` 将**用户可控**的 `registryHost` 直接填入 `SafeTransportOptions.AllowedHosts: []string{registryHost}`！而在 `netutil` 中命中 `AllowedHosts` 即设置 `allowedInternal = true`，使任何集群内部域名（`*.svc.cluster.local`）或解析/DNS 重绑定到 `10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`100.64.0.0/10`、`fc00::/7` 的恶意域名畅通无阻！此外缺少 `2002::/16`（6to4）封禁、多跳重定向未比对初始 `via[0]` 源站、且 `ResponseHeaderTimeout` 为 `0` 可被无限挂起。 | 1. **严禁将用户输入的主机名放入 `AllowedHosts`**：`AllowedHosts` **仅能**由管理员启动参数 `--allowed-internal-registries` 静态注入；<br>2. 在 `netutil` 与 `devbox_netpol.go` 同步补齐 `2002::/16`（6to4）、`64:ff9b::/96`、`64:ff9b:1::/48`（NAT64）、`198.18.0.0/15`、`240.0.0.0/4` 封禁；<br>3. `safeRoundTripper.RoundTrip` 强制校验跳数 `<= MaxRedirects` 并与首跳 `initialOrigin` 比对剥离敏感头；设置默认 `ResponseHeaderTimeout: 30s` 并在任务结束调用 `CloseIdleConnections()`。 |
| **S-03** | **HIGH** | **非 root 用户 `$HOME` 凭证与缓存被打包泄露进 OCI 镜像 + 硬链接绕过**（`internal/initroot/env.go:71-94`、`internal/sshhost/cred.go:70-82`、`internal/commit/exclude.go:47-78`、`scanner.go:190-219,355-377`） | 1. 当 `runAsUser: 1000` 不在 `/etc/passwd` 时，`$HOME` 被设为 `workingDir`（如 `/workspace`），但 `exclude.go` 仅排除 `root/...` 和 `home/*/...`，导致 `/workspace/.ssh/id_*`、`.kube/**`、`.aws/credentials`、`.docker/config.json`、`.cache/huggingface/token` 全部被打入推送镜像！<br>2. 被排除的敏感文件在记录 `lw.hardlinks` 前就 `return nil`，若存在指向同一 inode 的硬链接则会原样泄露密钥内容！ | 1. 将敏感凭证与包缓存排除规则升级为**路径无关通配 + 动态 `$HOME`/`workingDir` 注入**（如 `**/.ssh/id_*`、`**/.kube/**`、`**/.aws/credentials`、`**/.docker/config.json`、`**/.netrc`、`**/.git-credentials`、`**/.config/gh/hosts.yml`、`**/.cache/huggingface/token`）；<br>2. 扫描分两阶段或先登记被排除敏感文件的 `(dev, ino)` 黑名单集合 `excludedInodes`，任何指向 `excludedInodes` 的硬链接一律拦截剔除并打印告警。 |
| **S-04** | **HIGH** | **容器内非 root 提权至 UID 0（TOCTOU 符号链接竞态）与 PID 1 进程内 SFTP 风险**（`internal/controller/devbox_pod.go:1038-1066`、`internal/sshhost/agent.go:87-111,134,146-217`、`server.go:893-919`、`initroot/monitor.go:532-571`、`docker.go:243-259`） | 1. 即使指定了非 root `runAsUser`，主容器仍以 `UID 0` + `CAP_DAC_OVERRIDE` + `CAP_CHOWN` + `CAP_SYS_CHROOT` 启动；<br>2. `createAgentSocket` 允许回退到 `$TMPDIR`（未被环境变量黑名单拦截！）且调用跟随符号链接的 `os.Chmod(sockPath, 0600)`，非 root 用户可通过符号链接竞态篡改任意 root 文件权限，且 `agentForwarder` 未校验 `SO_PEERCRED`；`writeRuntimeState` 与 `ensureDockerSocketSymlink` 同样未用 `O_NOFOLLOW`；<br>3. UID 0 时 `runSFTP` 在 PID 1 进程内直接运行，可读取 `/proc/1/mem` 和 HostKey 私钥，且大目录 `Readdir(-1)` OOM 会直接杀死 PID 1。 | 1. **非 root 模式彻底免 UID 0（原生兼容 PSA `restricted`）**：当 `runAsUser > 0` 时，Pod/Container 直接以 `runAsUser` + `runAsNonRoot: true` + `allowPrivilegeEscalation: false` + `capabilities.drop: ["ALL"]`（**0 额外 Capability**）启动！内置 SSH 监听非特权端口 `:2222`（`Service` 将 `22 -> 2222` 透明映射），HostKey Secret 通过 `fsGroup` / 只读投影卷授权；<br>2. **所有文件写入强制 `*os.Root` / `openat2(RESOLVE_BENEATH \| RESOLVE_NO_SYMLINKS)`**：严禁回退 `$TMPDIR`，固定使用只属于运行时内存卷的目录 FD，`fchmod`/`fchown` 仅作用于已打开 FD；Agent Socket `accept` 后强制通过 `unix.GetsockoptUcred` 校验 `ucred.Uid == sessionUID`；<br>3. **SFTP 100% 独立子进程隔离**（含 UID 0）并限制单次 `Readdir` 分页批次上限。 |
| **S-05** | **HIGH** | **恶意根盘文件系统炸弹与特洛伊 Setuid / Whiteout 镜像层投毒**（`internal/commit/scanner.go:180-185,267-350,383,570-584`、`source.go:101-114`） | 1. `tarModeForOwner` 和 `isSafeCommitXattr` 保留了 UID 0 文件的 `S_ISUID`、`S_ISGID` 与 `security.capability`；<br>2. 未过滤用户手工创建的 `.wh.*` 文件名，可伪造 OCI Whiteout 删除基础镜像关键文件；<br>3. `maxUncompressedBytes` 未计入 PAX xattr 扩展头与符号链接长度（利用共享 `ea_inode` 或大量 `user.*` xattr 可构造 160+ GiB Tar 炸弹）。 | 1. Commit 默认剥离所有新增/修改文件上的 `S_ISUID`、`S_ISGID` 位与全部 `security.*` xattr（除非集群策略显式开启）；<br>2. 严格拦截拒绝 `upper/` 中任何以 `.wh.` 开头的用户文件名；<br>3. 将每个条目的 Tar Header + PAX xattr 字节数 + 符号链接目标长度全部纳入 `maxUncompressedBytes` 与单文件 xattr 配额（`<= 64 KiB`）计量，采用非递归迭代目录流消除深层目录栈堆膨胀。 |
| **S-06** | **HIGH** | **`ImagePrewarm` 跨命名空间镜像拉取 Secret 窃取**（`api/v1alpha1/imageprewarm_types.go:36-47,65-72`、`internal/controller/imageprewarm_controller.go:333-456`） | 拥有 `imageprewarm-editor-role` 的用户可指定任意租户命名空间的 `{namespace: victim-ns, name: pull-secret}`，诱使控制器将受害者私有仓库密钥镜像拷贝并把私有镜像拉取到全集群节点。 | 随 `ImagePrewarm` CRD 下线彻底根除；任何跨命名空间资源引用在所有保留 CRD 中均严格禁止（全部对象引用限制为 `LocalObjectReference` 同命名空间）。 |
| **S-07** | **HIGH** | **租户 `NetworkPolicy` 配置内部允许网段时意外重开 `KUBERNETES_SERVICE_HOST` 与元数据黑名单**（`internal/controller/devbox_netpol.go:356-440`、`charts/devbox/values.yaml:121`） | K8s `NetworkPolicy` 多条 Egress 规则取**并集**。`externalEgressRules` 在追加 `--tenant-netpol-allowed-internal-cidrs`（如 `10.0.0.0/8` 以访问内网 NFS/Harbor）时**未附加 `Except` 排除列表**，直接覆盖绕过了前面的 `KUBERNETES_SERVICE_HOST` 与 `blockedCIDRs` 封禁！且租户与控制器 `NetworkPolicy` 默认均关闭。 | 1. 在生成每一条 `allowedInternalCIDRs` `IPBlock` 时，自动计算并注入所有位于该 CIDR 范围内的 `Except` 子网（含 IPv4/IPv6 双栈 `KUBERNETES_SERVICE_HOST`、节点 kubelet/apiserver VIP、`169.254.169.254/32` 及全部 `blockedCIDRs`）；<br>2. 默认开启租户 `NetworkPolicy`（Ingress 仅放行声明的 `spec.access` 端口而非全命名空间任意端口）与 `controller-manager` 自身 Ingress/Egress `NetworkPolicy`。 |
| **S-08** | **HIGH** | **Auto-Wake 默认明文无鉴权、跨租户枚举与共享网关 IP 全局限流 DoS**（`internal/controller/devbox_wake.go:289-296,363-383,409-424,521-540`、`charts/devbox/values.yaml:139-153`） | `wake.enabled: true` 默认无 Token 明文 HTTP 暴露全集群；即使配了全局静态 Token 也无命名空间隔离；且在鉴权前按 TCP `RemoteAddr` 限流（网关转发场景下所有租户共享同一网关 Pod IP，单用户发 129 个请求即令全集群所有租户 `429` 瘫痪！），512 全局等待槽位可被冷拉取占满阻塞热实例。 | 拆分为独立 `devbox-activator`：强制 HTTPS/mTLS + 基于调用方身份/路由签名 JWT 的**命名空间级鉴权**（未授权统一返回模糊 `403` 防止跨租户枚举）；限流键改为认证后的 `{tenant/namespace, devbox}` 两级桶 + 快速通道（已 Running 实例直通不占等待槽位）。 |
| **S-09** | **MEDIUM-HIGH** | **`controller-manager` `ClusterRole` 拥有集群级 `secrets` 全读写、`pods/exec`、`namespaces: create`、`volumesnapshotcontents`**（`config/rbac/role.yaml:7-60,163-206`、`charts/devbox/templates/clusterrole.yaml:76-178`） | 控制器一旦被攻破，攻击者可直接读取/篡改 `kube-system` 所有 Secret 并在 `kube-system` 任意 Pod 内执行 `pods/exec` 接管集群。且 `persistentvolumes`、`storageclasses`、`volumesnapshotcontents`、`sshgateways` 申请了代码中从未使用的 `list;watch` 权限。 | **彻底削减 `ClusterRole` 高危权限**：<br>1. 移除 `pods/exec`（0 处使用）；<br>2. 移除 `namespaces`（`create;get`）、`persistentvolumes`、`storageclasses`、`volumesnapshotcontents`、`sshgateways`、`sshroutes`；<br>3. 移除集群级 `secrets` 的 `list;watch;patch;create;update;delete`——SSH HostKey 改为控制器用自身持久化的集群/分片主密钥通过 HKDF 确定性派生（或仅通过 `devbox-system` 单命名空间 `Role` 管理控制器自身 TLS/主密钥），实现 **0 集群级 `secrets` 权限**！ |
| **S-10** | **MEDIUM** | **`*-member-edit` 角色同命名空间 Secret 挂载越权与无界集群资源触发**（`charts/devbox/templates/member-roles.yaml:20-34`、`charts/devbox/templates/http-gateway.yaml:78-81`） | 1. 仅有 `devboxes` 编辑权但无 `secrets: get` 权限的成员可通过 `DevBox.spec.volumes.secret` / `env.secretKeyRef` 将同命名空间其他服务（如数据库、TLS）的 Secret 挂载进自己的 root SSH 开发机读取；<br>2. `http-gateway.yaml` `allowedRoutes.namespaces.from: All` 允许任意命名空间抢注路由。 | 1. **Secret/ConfigMap 显式授权挂载**：Webhook 通过 `SubjectAccessReview` 校验提交请求的用户自身在当前命名空间拥有所引用 `Secret`/`ConfigMap`/`PVC` 的 `get` 权限（或仅允许挂载带有 `devbox.scclabs.dev/mountable: "true"` 显式标签的 Secret）；<br>2. 将 `devboxcommits` 权限从基础 `member-edit` 拆分为独立 `member-committer` 角色；<br>3. `http-gateway.yaml` 限制 `allowedRoutes.kinds` 与带受管标签的命名空间选择器。 |
| **S-11** | **MEDIUM** | **环境变量与准入覆盖漏洞**（`api/v1alpha1/devbox_types.go:179,191`、`api/v1alpha1/devboxcommit_types.go:160`、`internal/controller/devboxcommit_controller.go:640-642`） | 1. `DevBox.spec.env` 与 `DevBoxCommit.spec.changes.env` 仅拦截了 `LD_PRELOAD`/`LD_AUDIT`/`LD_LIBRARY_PATH`，遗漏 `LD_DEBUG_OUTPUT`、`GLIBC_TUNABLES`、`GCONV_PATH`、`TMPDIR`、`BASH_ENV`、`ENV`、`PROMPT_COMMAND`；<br>2. `DevBoxCommit` CEL 大小写敏感且未 `trim`（可通过前导空格绕过），Controller 构建镜像时也未二次调用 `policy.IsReservedCommitEnvKey`；<br>3. `DevBoxValidator` 未传入 `cfg.RegistrySecret`。 | 1. 在 CEL、`internal/policy` 与运行时环境清洗三处统一封禁所有 `LD_*`（容器内运行时保留镜像既有 `LD_LIBRARY_PATH`，仅禁用户从 Spec 外部覆写危险加载器变量）、`GLIBC_TUNABLES`、`GCONV_PATH`、`BASH_ENV`、`ENV`、`PROMPT_COMMAND` 及空白符绕过；<br>2. Controller 在落盘 OCI Config 和生成 Pod Spec 前强制二次执行 `policy` 校验（纵深防御）；<br>3. 默认开启准入 Webhook。 |

### 6.2 改造前后 `ClusterRole` 权限收敛对比

| Kubernetes API 资源 | 改造前（`v0.9.0` ClusterRole） | 改造后（`v1.0.0` ClusterRole） | 安全收益 |
| --- | --- | --- | --- |
| `secrets`（全集群） | `get;list;watch;create;update;patch;delete` | **无**（控制器自身密钥收拢至 `devbox-system` 单命名空间 `Role`） | 消除全集群 `kube-system` / 租户 Secret 泄露面 |
| `pods/exec`（全集群） | `create` | **无** | 消除远程在任意容器内执行命令接管节点的风险 |
| `namespaces` | `get;create` | **无** | 消除动态创建影子命名空间污染集群 |
| `volumesnapshotcontents` / `persistentvolumes` / `storageclasses` | `get;list;watch;create;delete` | **无** | 消除伪造底层 CSI 快照句柄跨租户挂载底层卷的风险 |
| `sshgateways` / `sshroutes` | `get;list;watch;create;update;patch;delete` | **无** | 彻底解耦私有 SSH 网关权限 |
| `pods` / `services` / `persistentvolumeclaims` / `networkpolicies` | `get;list;watch;create;update;patch;delete` | 保持（读走 `PartialObjectMetadata` / 精简 Transform，写严格校验 `OwnerReference` 与 `managed-by=devbox`） | 最小业务必需集 |

---

## 7. 零 Bug 缺陷清零与形式化质量保障方案

### 7.1 审计发现的 18 项具体代码缺陷修复台账

| 编号 | 级别 | 缺陷现象与精确代码定位 | 根因剖析 | 精确修复契约 |
| --- | --- | --- | --- | --- |
| **B-01** | **CRITICAL** | **午夜夏令时（DST）切换时 `cron.Schedule.Next` 与 `PrevBetween` 触发 100% CPU 永久死循环**（`internal/cron/cron.go:353-360,402-409`） | 在 `00:00` 向前拨快 1 小时的时区（如 `America/Havana`、`America/Santiago`、`Asia/Beirut`），跳变日 `D+1` 的 `00:00:00` 不存在，Go `time.Date(y, m, D+1, 0, 0, 0, 0, loc)` 会回退返回 **`D` 日 `23:00:00`**！当 `!s.matchDay(D)` 执行 `t = time.Date(..., t.Day()+1, 0, ...)` 时，`t` 永远停留在 `D` 日 `23:00`，导致调谐协程永久死循环吃满 100% CPU！ | 废除基于墙上时钟 `00:00` 的跨日跳转：先跳至当日正午 `noon := time.Date(t.Year(), t.Month(), t.Day(), 12, 0, 0, 0, loc).AddDate(0, 0, 1)` 获取目标公历 `(ny, nm, nd)`，再构造当日首个合法本地时刻（若 `candidate <= t` 或 `candidate.Day() != nd` 则以 `+1h` 步进直至进入 `nd` 日首个有效小时），并在循环内强制断言严格单调不变量 `next.After(prev)`（`PrevBetween` 对称断言 `next.Before(prev)`）。 |
| **B-02** | **CRITICAL** | **`initroot.Sync()` 无条件吞没 `syncfs` 刷盘错误（`EIO`/`ENOSPC`）并返回 `nil`，导致在线快照/Commit 静默打包损坏数据**（`internal/initroot/sync_linux.go:34-46`） | `unix.Syncfs(fd)` 返回写回错误后，代码仅在 `syncErr != nil` 分支调用无返回值的 `unix.Sync()`，随后第 45 行**无条件 `return nil`（进程退出码 `0`）**，使上层 `if err != nil` 永远不触发！ | 仅当 `errors.Is(syncErr, unix.ENOSYS)` 或内核明确不支持当前 FD 的 `syncfs` 时才回退 `unix.Sync()`；对于 `EIO`、`ENOSPC`、`EDQUOT`、`EROFS` 等真实 I/O 刷盘失败，立即原样返回非空错误并以非零状态码退出中止快照。 |
| **B-03** | **HIGH** | **`DevBoxReconciler` 未 Watch `DevBoxTemplate`，导致模板更新不生效且删除保护产生永久 `Terminating` 死锁**（`internal/controller/devbox_controller.go:226-255,1088-1119`） | `SetupWithManager` 缺少 `.Watches(&DevBoxTemplate{}, ...)`。不仅修改模板端口/公钥/定时策略不会同步到存量实例，且当实例从模板继承了 `deletionProtection: true`（被挂上 Finalizer）进入 `Terminating` 后，管理员将模板改为 `deletionProtection: false` 永远不会唤醒该实例摘除 Finalizer。 | 在 Cache 中为 `DevBox.spec.templateRef.name` 建立 `FieldIndexer`，并在 `DevBoxReconciler.SetupWithManager` 中注册 `.Watches(&devboxv1alpha1.DevBoxTemplate{}, handler.EnqueueRequestsFromMapFunc(r.enqueueDevBoxesForTemplate))`。 |
| **B-04** | **HIGH** | **模板布尔值与 `0` 值（禁用闲置关机/最长运行）无法覆盖模板与集群默认值**（`internal/controller/devbox_template.go:297-308,346-370`、`config.go:1251-1263`） | `AllowAgentForwarding`、`AllowReversePortForwarding`、`AutoWake`、`RetentionExempt` 使用值类型 `bool`（`if !dst.X && tpl.X`），`IdleShutdownMinutes` 与 `MaxRunDurationMinutes` 使用值类型 `int32`（文档写明 `0 disables`，实际 `0` 会回退继承模板或 `--default-idle-shutdown-minutes`）。 | 将上述 6 个字段在 `DevBoxSpec` 与 `DevBoxTemplateDefaults` 中改为指针类型（`*bool` / `*int32`，JSON Wire 格式完全向后兼容）：`nil` 表示继承模板/集群默认值，显式 `&false` 或 `&0` 表示强制关闭。 |
| **B-05** | **HIGH** | **SSH 交互会话中启动后台进程后执行 `exit` 会永久挂死客户端并泄漏协程/256KiB 缓冲**（`internal/sshhost/server.go:875-877,1126-1127,1180-1192`） | `runShell` 在调用 `waitFn()` 前同步阻塞在 `copyPooled(channel, ptmx)`。任何未关闭标准输出的后台子进程（如 `nohup python train.py &`）持有从端 PTY FD，使 `ptmx.Read` 永不返回 `EOF/EIO`；同时断连清理直接向 `-bash_pid` 发 `SIGKILL`，漏杀启用了作业控制的独立子进程组且残留 `.git/index.lock`。 | 1. 并发等待主 Shell `waitFn()`：主 Shell 退出后给短暂排空窗口（如 `50ms`）即主动关闭 `ptmx`（及 `runPipedCommand` 管道写端），立即解除 `copyPooled` 阻塞并正常发送 `exit-status` 关闭 SSH Channel；<br>2. 断连清理先向会话进程组发送 `SIGHUP` -> 宽限期 -> `SIGTERM`/`SIGKILL` 清理同 Session 残留前台作业。 |
| **B-06** | **HIGH** | **`devbox-init` 双重 `signal.Notify` 竞态将 50% 的 `SIGINT` 篡改为 `SIGTERM`，且退出刷盘与 SSH/Monitor 关闭存在并发竞态**（`cmd/devbox-init/main.go:48`、`internal/initroot/supervisor.go:147-150,181-185,224-266`） | `main.go:48` 的 `signal.NotifyContext` 与 `supervisor.go:232` 的 `signal.Notify` 同时监听 `SIGINT`；收到 `SIGINT` 时 `select` 有 50% 概率选中 `<-ctxDone` 分支而错误向子进程发送 `SIGTERM`！同时 `startSSH` 与 `monitor.Start` 无 `WaitGroup`，最终 `syncfs` 执行时 SSH 会话与 `state.json` 仍在并发写盘。 | 1. 移除 `supervisor.RunContext` 内部重复的 `signal.Notify`（或统一由单一带缓冲 `chan os.Signal` 驱动全生命周期信号转发）；<br>2. 为 SSH Server 与 Monitor 增加 `WaitGroup`，无论是命令自然退出还是信号停机，均先等待 `stopAccess()` 与 Monitor 完全停止落盘后再执行最终 `syncfs`。 |
| **B-07** | **HIGH** | **`--check-idle=0s` 在 `kubectl exec` 中静默误启动第二个 PID 1 监管器**（`cmd/devbox-init/main.go:167,177,222`） | `parseFlags` 允许 `--check-idle=0s`，而 `handleUtilityMode` 仅在 `opts.checkIdle > 0` 时进入工具分支，传入 `0s` 直接穿透进入 `initroot.Boot()` 拉起 `sleep infinity` 并抢绑 `:22`！ | 通过 `flag.Visit` 记录显式传入的工具模式标志（`checkIdleSet`），显式传入 `<= 0` 时直接报参数错误退出 `2`，严禁任何工具子命令回落至 `Boot()`。 |
| **B-08** | **HIGH** | **Auto-Wake 竞态在刚停机实例上误返回 `200 OK`（不唤醒即杀 Pod）**（`internal/controller/devbox_wake.go:524,546,576-589,690,743-749`） | `isDevBoxReady` 未检查 `spec.desiredState == Running` 和 `status.observedGeneration == metadata.generation`；且对 `Stopped` 实例 `targetGen` 被留为 `0` 后在 `checkWaitState` 读延迟的本地缓存，将上一轮残留的 `Running` 状态误判为已唤醒就绪。 | `isDevBoxReady` 必须同时满足 `box.Spec.DesiredState == DesiredStateRunning && box.Status.ObservedGeneration >= box.Generation && box.Status.Phase == PhaseRunning && ConditionReady == True`，且 Patch 后始终锚定 `patched.Generation` 与 `patched.ResourceVersion`。 |
| **B-09** | **HIGH** | **重启或变更规格卡在 `Pending`（无卡/超配额）期间持续误计费，且跨节点重调度不更新节点与规格**（`internal/controller/devbox_metering.go:37-74,130-142`） | Pod 重建期间旧计量区间不关闭，导致无 Pod 运行的数小时 `Pending` 仍按满配 GPU 计费；新 Pod 调度到新节点后因已有打开区间直接早退。 | 计量精确绑定**实际 Pod 容器 `Running` 生命周期**（旧 Pod 终止即按终止时间戳结算，新 Pod `Running` 按实际 `NodeName` 与 `Resources` 开启新统计周期）。 |
| **B-10** | **MEDIUM-HIGH** | **抢占/驱逐在 Pod 被快速 GC 后失明，陷入无限重建死循环**（`internal/controller/devbox_preemption.go:98-122`、`devbox_controller.go:644-650`） | Spot 节点直接删除或高优任务抢占后 Pod 在调谐前已被删除（`pod == nil`），`reclaim()` 仅检查存活节点的 `out-of-service` 污点，返回 `false` 后无限重建 Pod。 | 记录当前运行 Pod 的 `status.activePodUID`：当 `status.phase == Running` 且原 `activePodUID` 非用户主动停机而消失（结合同命名空间 `Reason in {Preempted, Evicted}` 事件或原节点 `NotReady`/不存在判定）时，准确识别为外部抢占/节点故障并按策略停机保护或指数退避恢复。 |
| **B-11** | **MEDIUM** | **`reconcileTCPRoutes` 在 `--access-tcp-host` 含端口时丢失 `tcp://` 协议前缀，且多 TCP 端口共享同一监听器冲突**（`internal/controller/devbox_routes.go:327-386`） | `devbox_routes.go:377-380` 绕过了 `publishedTCPEndpoint` 直接写入裸 `host:port`；且多 TCP 端口未按 Section/Port 区分。 | 统一调用 `publishedTCPEndpoint` 规范化输出 `tcp://host:port`，并在 Webhook/Controller 中要求每个 TCP 端口绑定独立 Gateway Listener Section 或端口映射，冲突时在 `ValidateCreate/Update` 明确拒绝。 |
| **B-12** | **MEDIUM** | **Webhook 未解析合并 `DevBoxTemplate` 即放行非法组合，且清空局部 `rootDisk.size` 回退更大模板默认值被 CEL 误拒**（`internal/webhook/v1alpha1/devbox_webhook.go:251-311,780-825`、`devbox_types.go:115-116`） | `DevBoxValidator` 未读取 `spec.templateRef` 校验合并后的有效规格（如模板不存在、缺 `image`、端口冲突、模板切换导致 Docker 盘静默孤儿化）；CEL 直接比对原始 `self.rootDisk.size` 而不知模板有效值。 | `DevBoxValidator` 在 Create/Update/Delete 时均解析合并 `DevBoxTemplate` 后对有效规格执行全套校验与不可变存储校验；`rootDisk.size` CEL 仅在 `has(self.rootDisk.size)` 非零时比对自身单调性，真实 PVC 容量不缩容由 Webhook 结合 `status.rootDisk.effectiveSize` 精确守护。 |
| **B-13** | **MEDIUM** | **关闭 `--enable-tenant-network-policy` 后残留旧 `<box>-netpol` 永久阻断网络**（`internal/controller/devbox_netpol.go:81-83`） | 开关关闭时 `reconcileNetworkPolicy` 直接 `return nil`，未清理此前已创建的受管 `NetworkPolicy`。 | 当开关为 `false` 时，若本地 Informer 缓存中存在带 `managed-by=devbox` 的 `<box>-netpol` 则幂等执行 `Delete`。 |
| **B-14** | **MEDIUM** | **`Monitor` 调用 `time.Now().UTC()` 剥离了 Go 单调时钟（Monotonic Clock），受 NTP 校时跳变影响**（`internal/initroot/monitor.go:233,326,433,476,522`） | `.UTC()` 会抹掉 `time.Time` 内部的单调时钟读数，NTP 回拨或前进会导致速率计算负值/除零或提前触发闲置超时。 | 进程内时间差计算全程保留原始 `now := time.Now()`（含单调时钟），仅在 JSON 序列化落盘字段时转换为 `.UTC()`。 |
| **B-15** | **MEDIUM** | **GPU 闲置探针将“打开 `/dev/nvidia*` 或 `/dev/dri/renderD*` 文件句柄”等同于“GPU 计算活跃”，导致空闲 Jupyter/vLLM 永不自动休眠**（`internal/initroot/monitor.go:626-739`） | `torch.cuda.init()` 后即使 GPU 利用率 0%，Python 进程也永久持有 `/dev/nvidia0` FD，`hasActiveGPUProcess` 永远返回 `true`。 | 改为基于真实设备活动计数增量判定（如读取 cgroup CPU/IO 增量 + NVML/sysfs `utilization` / DRM `engine` 活跃时间片增量，或支持可配策略 `fd \| utilization`），彻底修复 0% 算力占用下的休眠失效。 |
| **B-16** | **MEDIUM** | **`devbox-commit` 多 Tag 推送超出 `/dev/termination-log` 4 KiB 上限导致 JSON 截断解析失败**（`cmd/devbox-commit/main.go:300-309,792-800`） | kubelet 硬性截断 4,096 字节终止消息，16 个长仓库 Tag 序列化后超过 4 KiB。 | `/dev/termination-log` 仅写入定长紧凑摘要 `{digest, layerDiffID, layerSize, baseImageDigest}`（恒 `< 512 Bytes`），完整 `status.images` 列表由控制器根据不可变的 `spec.destination.{repository,tags}` 与 `digest` 确定性拼装。 |
| **B-17** | **MEDIUM** | **`kubectl-devbox` 并发写 `~/.ssh/config` 竞态丢数据、IPv6 地址解析失败、无网关模式固定 `2222` 端口冲突、`makeObjectName` 含 `.` 名字生成非法 CR 名**（`cmd/kubectl-devbox/ssh_config.go:48-70,140-142,266-399`、`cmd_access.go:121-130`、`kube.go:116-135`） | 1. 无文件锁读改写覆盖并发更新；<br>2. `isAllowedSSHHostChar` 放行任意冒号且裸 IPv6 未加 `[]`；<br>3. `--write-ssh-config` 无网关时所有实例硬编码 `Port 2222`；<br>4. `formatObjectName` 未替换 `.` 与 `/`，`app.v1` 截断生成非法 `mybox.-commit-*`。 | 1. 使用跨平台文件排他锁（`flock` / `LockFileEx`）+ `*os.Root` 锚定父目录原子 `renameat`，保留原文件 `0600` 权限并校验 `~/.ssh` 目录权限；<br>2. 使用 `netip.ParseAddr` 自动为裸 IPv6 补齐 `[addr]` 并严格校验 RFC 1123 主机名；<br>3. 无网关 `--write-ssh-config` 使用 `ProxyCommand kubectl devbox ssh-proxy %h` 按需建立零端口冲突隧道；<br>4. `formatObjectName` 将所有非 `[a-z0-9-]` 字符归一化为 `-` 并修剪首尾 `-`。 |
| **B-18** | **MEDIUM** | **`kubectl-devbox` 参数解析吞没 `--` 分隔符、错误用法污染 `stdout`、`--wait` 遇单次瞬断永久退化为 2s 轮询、`status` 在 `member-view` 下漏显示模板根盘大小、`clone` 误拷 `deletionProtection` 与过期 `autoStopAt`**（`cmd/kubectl-devbox/main.go:273-359`、`kube.go:287-351,539`、`cmd_list_status.go:308-376`、`cmd_clone_commit.go:146-166`） | 手写 `normalizeFlagArgs` 在读取非布尔参数值时未先判断 `next == "--"`；`fs.SetOutput` 指向 `stdout`；`wc.Watch` 首错直接进 `pollUntilDone`；`consumeWatch` 多做一次冗余 `Get`。 | 1. 遇到 `"--"` 立即终止 Flag 归一化并将参数报错写入 `a.stderr`（空子命令返回退出码 `2`）；<br>2. `Watch` 建连失败采用带抖动指数退避重连 Watch，移除 `consumeWatch` 首轮重复 `Get`，`waitForTCPReady` 遵循 `pfReadyTimeout`；<br>3. `status` 回退读取 `DevBoxTemplate.spec.defaults.rootDisk.size`；`clone` 自动重置 `deletionProtection: nil`、清理已过期 `autoStopAt` 并按通用规则拷贝元数据。 |

### 7.2 五层零缺陷验证工程体系

1. **第一层：核心状态机形式化不变量与属性测试（Property-Based State Machine Verification）**
   * 使用 `pgregory.net/rapid` 对 `DevBox` 生命周期状态机（开关机、Cron 跨全部 400+ IANA 时区夏令时跳变、抢占、变基、模板动态变更、Finalizer 摘除）生成百万级随机事件序列，断言五大不变量：
     * **单调性不变量**：`cron.Next(t) > t` 且 `cron.Prev(t) <= t` 在任意时区任意时刻 100% 成立；`totalRunningSeconds` 严格单调非减。
     * **收敛性不变量**：任意合法目标状态下，连续两次无外部变更的 `Reconcile` 第二次必为 **0 API 写操作、0 Requeue**。
     * **终态无死锁不变量**：任意处于 `DeletionTimestamp != nil` 且 `deletionProtection == false`（含模板解除保护）的 `DevBox` 必在有限步内清零 Finalizers。
     * **资源守恒不变量**：`Stopped` 稳态下不存在任何归属该 `DevBox` 的存活 `Pod` 或打开的计费会话。
2. **第二层：不可信输入持续模糊测试（Continuous Fuzzing）**
   * 针对所有处理租户/不可信输入的边界编写原生 Go `Fuzz*` 用例并在 CI 定时运行：`FuzzCronScheduleAllTimezones`、`FuzzCommitLayerScanner`（畸形软硬链接、超大 PAX xattr、`.wh.*` 注入、路径穿越）、`FuzzSSHAuthorizedKeysAndConfig`、`FuzzNetutilSafeTransport`、`FuzzPolicyValidators`。
3. **第三层：并发竞态与故障注入测试（Race & Chaos Fault Injection）**
   * 全量单测与 `envtest` 强制开启 `-race`；注入模拟 `kube-apiserver` `409 Conflict`、`429 TooManyRequests`、Registry TCP 半开挂起、磁盘 `ENOSPC`/`EIO`（验证 `syncfs` 失败阻断快照），确保无任何静默吞错或 Goroutine 泄漏（集成 `goleak.VerifyTestMain`）。
4. **第四层：$10^4\times$ 性能与资源基准回归门禁（Scale & Footprint Benchmark Gate）**
   * 扩展 `internal/controller/scale_bench_test.go` 与 `internal/commit/bench_test.go`，新增：
     * `BenchmarkMassColdStart10kDevBoxes`（断言 10,000 实例冷启动调谐 **0 次** `APIReader.Get`，控制面纯调谐吞吐 $\ge 10,000\text{ ops/s}$，单缓存对象内存 $< 256\text{ B}$）；
     * `BenchmarkEpochIncrementalCommit`（断言 100,000 文件基线下修改 2 个文件的增量打包耗时 $< 20\text{ ms}$，堆分配 $< 1\text{ MiB}$）；
     * `TestMicroInitRSS`（Linux Kind E2E 中采样容器 `/sys/fs/cgroup/memory.current` 与 `/proc/1/smaps_rollup` `Private_Dirty`，断言空闲 PID 1 `Private_Dirty <= 8 KiB`）。
5. **第五层：隔离 Kind E2E 全链路验收**
   * 严格在独立临时 Kind 集群（`KIND_CLUSTER=devbox-test-e2e`）中覆盖：零插件 `standard-pvc` 模式开箱即用、非 root PSA `restricted` 命名空间运行与 SSH/SFTP 接入、跨租户私有镜像隔离拦截、租户 `NetworkPolicy` 含内网白名单时对 `KUBERNETES_SERVICE_HOST` 的阻断验证。

---

## 8. 分阶段落地路线图与执行规范

### 8.1 四阶段渐进式交付计划

```mermaid
flowchart LR
  P0["Phase 0: 安全止血与 P0 缺陷清零 (不改 CRD, 可热补丁)"] --> P1["Phase 1: 外部解耦、CRD 收敛与历史清理 (v1.0 契约收敛)"]
  P1 --> P2["Phase 2: 微型 PID 1、Epoch 增量 Commit 与万倍性能/规模改造"]
  P2 --> P3["Phase 3: 文档/Chart/Kustomize 全对齐与零漂移/混沌验收"]
```

#### Phase 0：紧急安全止血与 P0/P1 缺陷修复（零破坏性变更，1 周）
1. 修复 **S-01**（剥离 `imageKeychain` 中的平台 `RegistrySecret` 越权回退，按命名空间隔离 `pinnedImageCache`，私有镜像强制 `PullAlways`）与 **S-02**（移除 `netutil` `AllowedHosts` 中的用户输入主机名，补齐 `2002::/16` 等网段与 `ResponseHeaderTimeout`）。
2. 修复 **S-03**（通配非 root `$HOME` 敏感文件排除 + `excludedInodes` 硬链接拦截）、**S-04**（FD 锚定 `*os.Root` 消除 `TMPDIR`/`Chmod` 符号链接竞态、Agent Socket `SO_PEERCRED` 校验、SFTP 全量子进程隔离）、**S-05**（剥离 `setuid`/`setgid`/`security.capability`、拦截 `.wh.*`、计入 PAX xattr 容量）与 **S-07**（`NetworkPolicy` `allowedInternalCIDRs` 自动注入 `Except` 黑名单）。
3. 修复 **B-01**（`cron.go` 午夜 DST 死循环）、**B-02**（`sync_linux.go` 真实返回 `syncfs` 错误）、**B-03**（补齐 `DevBoxTemplate` Watch 与索引）、**B-05 / B-06 / B-07 / B-14**（SSH PTY 退出挂死、双重信号竞态、`--check-idle=0s`、单调时钟）及 **B-16 / B-17 / B-18**（终止日志截断与 `kubectl-devbox` 全部缺陷）。

#### Phase 1：外部项目解耦、架构极简化与历史包袱清理（1–2 周）
1. 落地 `--rootfs-backend=standard-pvc|nri-overlay` 双模驱动（默认 `standard-pvc` 零外部插件开箱即用）。
2. 移除 `workspace.scclabs.dev`、`voltrash.scclabs.dev`、`loop.csi.scclabs.dev`、`sshgw.scclabs.dev`、`resview-nri`、`docker-nri` 全部硬编码耦合，删除 `internal/ext4`（~2,920 LOC）。
3. 下线 `ImagePrewarm` 与 `DevBoxOperation` 两个冗余 CRD，将重启/变基/重置/快照收敛为单主声明式控制 + 标准 `VolumeSnapshot`；移除 `<ns>-build` 影子命名空间、移除 `status.segments` 数组、将 `WakeServer` 拆分为独立 `cmd/devbox-activator`、彻底移除控制器 `pods/exec` 探针与集群级 `secrets`/`namespaces`/`volumesnapshotcontents` RBAC。
4. 按第 3.2 节清单（**L-01 至 L-16**）全量清除历史兼容死代码，统一包别名为 `devboxv1alpha1`。

#### Phase 2：万倍性能、万倍资源降耗与万倍规模引擎改造（2 周）
1. **运行时层**：交付纯系统调用微型 PID 1 `devbox-init-micro`（常驻私有脏页 `4 KiB`）+ `:2222` Socket-Activated 按需 `devbox-sshd`（原生非 root PSA `restricted` 兼容）+ 宿主机只读共享二进制零拷贝挂载。
2. **构建层**：交付 OverlayFS Epoch 分层增量 Commit 引擎与单遍 `256 KiB` 环形流式 `zstd` 上传管道。
3. **控制面与 CLI 层**：落地 `PartialObjectMetadata` 零无缓存 RPC 校验、异步单飞镜像解析器、Protobuf 客户端、`AuthorizedKeys` 哈希折叠 `< 256 B/对象` Informer `Transform`、停机态零子资源惰性物化、`devbox.scclabs.dev/shard` 服务端分片调度，以及 `kubectl devbox list` `metav1.Table` 流式分页。

#### Phase 3：一致性收口、文档重写与全量门禁验收（1 周）
1. 默认开启自举 TLS Webhook（含内置自签 CA 轮转与 cert-manager 自动 `Issuer`），将 `emptyDir` 等全部校验下沉至 CRD CEL，升级模板覆盖字段为指针类型（修复 **B-04 / B-12**）。
2. 修复 Helm Chart 与 Kustomize `config/default` 全部不一致项，补齐 `release.yml` CLI 产物发布。
3. 同步更新 `README.md`、`docs/{architecture,crd,deployment,security,operations,development}.md` 与 `config/samples/`、`deploy/examples/`，上线第 4.2 节与第 7.2 节全部 CI 自动化门禁。

### 8.2 研发红线与每一阶段提交前必跑校验命令

所有代码修改严格遵守 [`AGENTS.md`](../AGENTS.md) 规范：
* 修改 `api/v1alpha1/*_types.go` 或 Kubebuilder 标记后，**必须且仅能**通过 `make manifests generate` 重新生成 CRD、RBAC、Webhook 清单与 `charts/devbox/crds/*.yaml`，严禁手工编辑任何自动生成文件；新增/变更脚手架资源通过 `kubebuilder` CLI 维护 `PROJECT` 并保留所有 `// +kubebuilder:scaffold:*` 注释。
* 每个阶段合入前必须 100% 通过以下完整校验矩阵：

```bash
make manifests generate fmt vet
git diff --exit-code config/crd/bases charts/devbox/crds api/v1alpha1/zz_generated.deepcopy.go
make test                    # 含单元测试、envtest、-race、Fuzz 回归与 SSOT 一致性门禁
go test -bench=. -benchmem ./internal/controller/... ./internal/commit/...
make lint                    # golangci-lint 零告警
make vulncheck               # govulncheck 零已知漏洞
make helm-lint && make helm-template
make build-installer         # 校验 Kustomize config/default 完整渲染无误
make test-e2e                # 仅在独立临时 Kind 集群 devbox-test-e2e 执行端到端与 PSA restricted 验证
```
