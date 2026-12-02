# 架构总览与方案选型

## 1. 背景、目标与非目标

### 1.1 背景

机器学习研发高度依赖交互式开发机（DevBox）：算法工程师在 GPU 容器中通过 VS Code Remote-SSH 调试代码，期间频繁执行 `apt install` 安装系统库（如 `ffmpeg`、`libgl1`、`ninja-build`）、通过 `conda`/`uv`/`pip` 构建 Python 环境、编译自定义 CUDA 算子（如 FlashAttention），并在确认环境可用后希望将其保存为容器镜像，直接用于后续多机分布式训练（如 `TrainJob` `TrainTask`）。

标准 Kubernetes 工作负载（`Deployment` / `StatefulSet` / `Sandbox`）在停止并删除 Pod 释放 GPU 时，容器可写层（containerd ephemeral snapshot）会随 Pod 销毁；若仅将 `/root` 或 `/workspace` 挂载到 PVC，则 `/usr`、`/etc`、`/opt` 中的系统包与动态链接库全部丢失，也无法将这些分散修改直接提交为完整镜像。

### 1.2 设计目标

- **全根文件系统（Rootfs）修改关机持久化**：容器内任意目录（除显式挂载的临时内存盘与共享盘外）的新增、修改、权限变更与文件删除（whiteout）在停机或被抢占驱逐后 100% 保留。
- **停机零算力占用与自由跨节点调度**：关机或中断后立即删除 Pod 释放 GPU/CPU/内存并停止算力计量；再次启动时无需绑定原宿主机，可在集群任意空闲 GPU 节点秒级拉起。
- **不耦合宿主机运行时的镜像固化（Commit & Push）**：无需在每个 GPU 节点运行挂载 `/run/containerd/containerd.sock` 的特权 DaemonSet；支持停机离线提交与运行中在线热提交（基于 CSI `VolumeSnapshot`），无需拉取几十 GB 基础镜像即可秒级流式追加新层推送到 Harbor。
- **原生契合现有 AI 平台生态**：独立自包含运行（不强依赖外部 API Server），同时提供 `core/v1` 南向契约（共享 `Service` / 凭据 `Secret`），并可按集群级网关参数由 Operator 自行组装 `SSHRoute` / Gateway API 路由（`kubeport` 作为瘦网关只做认证、鉴权与转发）；与 `workspace`（多租户项目与 Harbor 凭证）、`trainjob`（固化后的镜像无缝投递训练任务，对齐抢占式中断与运行段计量语义）原生兼容。

### 1.3 非目标（v1）

- **不做虚拟机级内核热迁移（CRIU / Live Migration）**：关机与抢占持久化针对文件系统状态（磁盘持久化），内存中的进程状态在关机后不保留。
- **不在开发机内提供 Docker-in-Docker 守护进程**：构建 Dockerfile 交由独立的 `imgbuild` Operator（rootless BuildKit）负责，开发机专注于交互式编码调试与环境固化。
- **不内置多机分布式训练编排**：多机 Gang Scheduling、RDMA 自动注入与故障自愈由 `trainjob` 负责。

---

## 2. 技术路线对比与选型依据

在 K8s 上实现「容器关机持久化 + 提交镜像推送」主要有四条技术路线：

| 对比维度 | 路线 A：PVC 持久化 OverlayFS `upperdir` + 流式 OCI 层追加（**本项目采用**） | 路线 B：节点 DaemonSet 调 `containerd.sock` 执行 `commit`（如 Sealos DevBox 类方案） | 路线 C：仅挂载 `/root`、`/workspace` PVC + Dockerfile 重建 | 路线 D：KubeVirt 虚拟机开发机 |
| --- | --- | --- | --- | --- |
| `apt`/`/usr`/`/etc` 系统修改保留 | **完整保留**（OverlayFS 覆盖全根文件系统） | 完整保留（停机前自动 commit 为快照镜像） | **丢失**（仅保留挂载目录） | 完整保留（整块 VM 根盘） |
| 关机速度 | **秒级**（直接卸载 PVC，无需打包上传整盘） | **慢**（每次关机都需扫描整个 rootfs 打包推仓库，动辄数分钟） | 秒级 | 秒级 |
| 跨节点重新调度启动速度 | **秒级**（基础镜像节点已有缓存/Spegel P2P + 块存储 PVC 直接 attach） | **慢**（新节点需重新拉取上一次关机临时生成的巨大快照镜像） | 秒级 | 较快，但有 Guest OS 内核启动开销 |
| 提交为标准 OCI 容器镜像 | **天然支持**（`upperdir` 本身就是相对于基础镜像的精确增量层，直接流式转 OCI 层追加） | 支持（节点 agent 调 `ctr/nerdctl commit` 并 push） | 无法捕获手工交互式修改 | **不支持**（VM 磁盘镜像无法直接作为容器镜像跑 `TrainTask`） |
| 宿主机安全边界 | **干净**（无需挂载宿主机 `containerd.sock`，无需节点特权 Agent，Commit Job 完全非特权） | **重**（需全节点高权限 DaemonSet 直连 containerd socket） | 最轻 | 需 KVM 虚拟化栈支持 |
| PyTorch / CUDA I/O 性能 | **原生内核级**（内核态 `overlay` + NVMe 块存储，零 FUSE 开销） | 原生内核级 | 原生内核级 | 存在 Virtio 虚拟化损耗 |

**结论**：结合 `bz1-dev1` 集群已具备高性能分布式块存储（Ceph RBD `block-nvme`、VAST Block `block-vast-cs`）及其对应的 CSI `VolumeSnapshotClass`（`csi-rbdplugin-snapclass`、`vast-snapshot-cs`），**路线 A** 同时兼顾了关机速度、跨节点调度弹性、I/O 性能、OCI 镜像直出能力与集群安全边界，是最契合机器学习平台的架构。

> **为什么不用「共享文件系统（NFS / VAST NFS / CephFS）+ `fuse-overlayfs`」承载根盘？**
> 1. **内核 `overlay` 协议硬约束**：NFSv3/v4（含 VAST NFS `shared-vast-cs`）不支持 `trusted.overlay.*` xattr 与内核 `RENAME_WHITEOUT`，Linux 内核直接拒绝将其作为原生 `overlay` 的 `upperdir`（`EINVAL`），若强用共享存储只能退化到用户态 `fuse-overlayfs`。
> 2. **守护进程单点故障（SPOF）**：`fuse-overlayfs` 是运行在容器内的用户态守护进程，一旦用户训练/预处理打满容器内存 Cgroup 触发 OOM 波及该进程或发生崩溃，整个容器根盘立即报 `Transport endpoint is not connected` 彻底瘫痪且无法恢复。
> 3. **NFS 语义冲突与元数据延迟放大**：NFSv3 删除打开中的文件会产生 `.nfsXXXX`（silly rename）残留，导致 `pip`/`conda`/`apt` 删除非空目录时偶发 `EBUSY / Directory not empty`；同时 `import torch` 数万次串行 `stat()` 经由 FUSE 上下文切换叠加网络 RTT 会导致启动与 IDE 索引显著变慢。
>
> 因此职责划分非常清晰：**根盘（`rootdisk`）坚持采用 `ReadWriteOnce` 块存储格式化 `ext4/xfs` 跑内核态 `overlay`**；海量数据集与多机共享目录则挂载 `ReadWriteMany` 共享文件系统（`shared-vast-cs` / `shared-juice`）。针对仅有 GPFS、VAST NFS 或 CephFS 而无独立块存储 CSI 的智算/超算集群，可另行部署外部 [`scclabs/loop-csi`](https://github.com/scclabs/loop-csi) 驱动（`loop.csi.scclabs.dev`）以共享存储上的稀疏 `disk.img` 承载根盘——详见 [共享存储承载 `disk.img` 根盘：DevBox 对接 loop-csi](shared-storage-disk-img.md)。

---

## 3. 组件与部署拓扑

```text
┌──────────────────────────────────── devbox-system ────────────────────────────────────┐
│  devbox-controller-manager (Deployment, 2 replicas, leader election)                  │
│   ├─ DevBoxReconciler      协调 Pod、rootdisk PVC、共享 Service（appProtocol）、计量段     │
│   ├─ DevBoxCommitReconciler 协调 VolumeSnapshot、克隆 PVC、隔离 Commit Job、可选 Rebase │
│   ├─ DevBoxOperationReconciler 执行一次性操作（Restart / ResetRootDisk / Rebase）     │
│   ├─ ImagePrewarmReconciler 0-GPU 分批镜像预热与哨兵 Pod                             │
│   └─ WebhookServer         可选准入校验与默认值填充（规格合法性、镜像锁定、不可变字段） │
└──────────────────┬───────────────────────────────────────────────────┬──────────────────┘
                   │                                                   │
                   ▼                                                   ▼
┌──────────────────── 用户/项目命名空间 (<ns>) ────────────────────┐ ┌──── 凭证命名空间 (<ns>-build) ────┐
│  DevBox CR: pytorch-dev                                          │ │  Secret: 推送凭证持久副本          │
│   ├─ PVC: pytorch-dev-rootdisk (RWO, block-nvme)                 │ │  （项目成员不可读，按提交临时复制） │
│   ├─ Pod: pytorch-dev (RuntimeClass: nvidia)                     │ └────────────────────────────────────┘
│   │   ├─ init: devbox-init 注入 /run/devbox                      │
│   │   └─ main: overlay 切根 + 内置 SSH 服务 + CMD                │
│   ├─ Secret: pytorch-dev-ssh-hostkey (持久化主机密钥)│
│   ├─ Service: pytorch-dev (22 / 6006, appProtocol)               │
│   ├─ 可选 SSHRoute / HTTPRoute / GRPCRoute (配置网关时)          │
│   └─ DevBoxCommit: commit-xxx                                    │
│       ├─ VolumeSnapshot commit-xxx-snapshot → PVC commit-xxx-ro  │
│       ├─ Secret: commit-xxx-registry (构建结束即删除的凭证副本)  │
│       └─ Job: commit-xxx-build                                   │
│           └─ devbox-commit (drop ALL, 只读挂载) ──► 推送 Harbor / GHCR │
└──────────────────────────────────────────────────────────────────┘
```

### 仓库交付物规划（M1+）

| 二进制 / 镜像 | 构建来源 | 职责 |
| --- | --- | --- |
| `devbox-manager` | `cmd/main.go` | Operator 控制器与 Webhook，发布为 `ghcr.io/scclabs/devbox:<ver>` |
| `devbox-init` | `cmd/devbox-init`（`CGO_ENABLED=0` 静态编译） | 注入到用户开发机 Pod 内执行 OverlayFS 挂载、NVIDIA/PVC 子挂载迁移、`pivot_root` 及进程托管，零动态库依赖（兼容 Ubuntu/CentOS/Alpine 任意基础镜像） |
| `devbox-commit` | `cmd/devbox-commit` | 在非特权 Commit Job 中读取 `upper/`、转换 whiteout/opaque、通过 `go-containerregistry` 远端追加层推送到镜像仓库 |

---

## 4. 关键设计决策（D1–D12）

| # | 决策 | 理由 | 代价与约束 |
| --- | --- | --- | --- |
| **D1** | 使用内核态 `overlay` 而非 `fuse-overlayfs` | ML 场景 import PyTorch/Transformers 与编译算子涉及数十万次 `stat`/`open`，内核态 `overlay` 无用户态上下文切换损耗 | 容器需授予受控的 `CAP_SYS_ADMIN`（限制在私有 mount namespace 且禁止 `privileged` 与 `hostPath`） |
| **D2** | 直接以容器初始 `/` 作为 `lowerdir`，不依赖 K8s `ImageVolume` | 实测 `bz1-dev1`（K8s 1.32.5）中 `ImageVolume` 仍处于未启用的 Alpha 门控；利用容器自身 `/` 零集群配置依赖，且 Linux 4.19+ 原生支持栈深 `s_stack_depth = 2` | `devbox-init` 必须在 `pivot_root` 前处理好初始 `/` 上的子挂载迁移 |
| **D3** | `pivot_root` 前自动扫描 `/proc/self/mountinfo` 递归 `rbind` 子挂载 | `RuntimeClass: nvidia` 的 OCI prestart hook 会将 `nvidia-smi`、`libcuda.so.*` bind-mount 到初始 `/`；OverlayFS `lowerdir` 不会透传子挂载，显式 `rbind` 才能保证 GPU 驱动与共享存储 PVC 100% 可见 | `devbox-init` 需严格按挂载路径父子深度排序迁移，并排除 `/mnt/rootdisk` 本身防止循环挂载 |
| **D4** | 首次启动将基础镜像解析为不可变 `repo@sha256:...` 写入 `.meta/base-image.json` | 若底层基础镜像 tag（如 `:latest`）被覆盖更新，重启后 `lowerdir` 改变会导致已有 `upper/` 出现 OverlayFS 未定义行为或动态库损坏 | 用户若想升级基础镜像，必须先 Commit 再切换，或通过 `DevBoxOperation`（`Rebase` / `ResetRootDisk`）清空根盘改动 |
| **D5** | rootdisk PVC 强制使用 `ReadWriteOnce` 块存储（如 `block-nvme` / `block-vast-cs`） | OverlayFS 的 `upperdir` 与 `workdir` 要求底层文件系统完整支持 POSIX `rename`、`RENAME_WHITEOUT`（字符设备 `0:0`）及 `xattr`，NFS/部分共享文件系统不满足或元数据延迟高；块存储完美匹配单实例独占语义 | 在线热提交不能跨节点多挂读写，需借助 CSI `VolumeSnapshot` 克隆临时只读卷 |
| **D6** | 在线热提交采用 `sync` + CSI `VolumeSnapshot` → 临时只读 PVC → 独立 Commit Job | `bz1-dev1` 的 Ceph RBD 与 VAST Block 均已配置 `VolumeSnapshotClass`；COW 快照秒级完成，Commit Job 可调度到任意普通 CPU 节点并发压缩上传，完全不抢占 GPU 节点 CPU/内存与磁盘带宽 | 若根盘 StorageClass 未在 `defaults.snapshotClassByStorageClass` 中映射 `VolumeSnapshotClass`，在线提交保持 `Pending`，等开发机停机后自动走离线提交 |
| **D7** | 镜像提交采用 `go-containerregistry` 远端 Manifest 追加而非本地 `docker/nerdctl commit` | 无需拉取动辄 15–30 GB 的 PyTorch/CUDA 基础镜像层，仅流式上传增量 `upper/` tar 流（通常几百 MB 到数 GB）并重写几 KB 的 Manifest/Config JSON，速度快一个数量级且无需特权 | 若多次反复 Commit 且不压缩，镜像层数会递增（通过可选 `rebaseDevBox` 压平控制） |
| **D8** | 推送凭证的持久副本放在隔离命名空间（`<ns>-build`，`--build-namespace-suffix`），Commit Job 本身在项目命名空间运行 | 项目成员可读自身命名空间的 Secret，持久凭证不能留在那里；Pod 只能挂载同命名空间 Secret，而 Job 必须与源 PVC 同命名空间，因此每次提交只临时复制一份 `<commit>-registry` 凭证，构建结束即删除 | 凭证副本在构建期间短暂出现在项目命名空间；后缀为空时凭证直接从项目命名空间读取，仅在成员无法读取 Secret 时安全 |
| **D9** | `sshd` 运行在切根后的主容器内部，而非独立 Sidecar 容器 | `forgeai` 现有 Sandbox 的 `sshd` Sidecar 只能看到共享 PVC，看不到主容器内的 Python 环境、GPU 和正在运行的进程；开发机的核心诉求是 VS Code Remote-SSH 直连完整开发环境 | `devbox-init` 负责在无 `sshd` 的精简镜像中兜底或按需托管内置轻量 SSH 服务，并将 HostKey 持久化在 K8s Secret 中保证重启不触发客户端 `WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED` |
| **D10** | 停机统一为 `Stopped` 一个阶段，用 `status.stopReason`（`UserStopped` / `IdleTimeout` / `Preempted`）区分原因；闲置超时与抢占同步把 `spec.desiredState` 改写为 `Stopped`；不提供 `spot` / `preemptible` 字段 | 是否使用抢占式容量由 Kueue 队列与外部 Webhook 注入的调度约束决定（单一事实来源）；控制器对任意队列的回收都保留 rootdisk PVC 与共享盘，截断计量段并记录回收原因，累计连续停机时长（默认 15 天自动清理，Operator 级 `retention.daysAfterStop`）；`spec` 与 `status` 始终一致，平台无需区分「期望运行但被中断」的中间态 | 不自动拉起被回收实例，恢复需用户或上层平台把 `desiredState` 改回 `Running`；控制器需以独立 `fieldManager`（`devbox-lifecycle`）SSA 写 `spec.desiredState`；真实故障（`Failed`）不改写 `desiredState` |
| **D11** | 纯计量运行段台账（`status.segments[]` 与 `totalUsageSeconds`），不内置价格或费用计算 | 价格策略、折扣与余额结算属于上层计费平台职责；Operator 只忠实记录每次 `Running` 至停机/抢占/故障/释放的起止时间、所在节点、时长秒数与结束原因，供外部平台消费 | CRD Status 需限制历史段最大保留条数（默认 256），防止超过 etcd 1.5MB 限制 |
| **D12** | 生态松耦合：核心 CRD 零外部强依赖，北向路由按集群级参数可选开启 | 既可在纯净 K8s 集群一键 Helm 安装使用（不安装 `sshgw` / Gateway API 也能 `kubectl port-forward` 直连），也能在多租户智算平台上通过 `--access-http-gateway` / `--access-ssh-gateway` 让 Operator 自动创建 `SSHRoute` / `HTTPRoute` / `GRPCRoute` 并发布 `status.endpoints`；与 `workspace` 完全解耦，规格 flavor 由外部 Pod Mutating Webhook 按 `workspace.scclabs.dev/instance-type` 注入 | 网关选择是集群策略而非用户意图，不进入 `DevBox` spec；未配置网关时控制器不碰路由与 `status.endpoints` |

---

## 5. 核心生命周期流程

### 5.1 创建与首次启动

1. 用户提交 `DevBox` CR（指定镜像、标准 `resources`（GPU/CPU/内存 `limits`）、系统盘大小与 StorageClass、共享存储 PVC、SSH 公钥与 Web 端口——配置即启用）。
2. `DevBoxReconciler`：
   - 解析并锁定初始镜像摘要（若未指定 `@sha256:...`，通过仓库或首次 Pod `containerStatuses[0].imageID` 固化到 `status.activeImageDigest`）；
   - 创建专属 rootdisk PVC（`<name>-rootdisk`，`ReadWriteOnce`，带 OwnerReference 随 `DevBox` 删除而回收，或配置进回收站）；
   - 生成持久化 SSH HostKey Secret（`<name>-hostkey`，整个 `DevBox` 生命周期不变）；
   - 创建共享 ClusterIP Service（`ssh` / 自定义端口，带标准 `appProtocol`）并写入 `status.serviceName`；Service 只选择带 `devbox.scclabs.dev/role=workload` 标签的开发机 Pod，同样带 `devbox.scclabs.dev/devbox` 标签的预拉取 Pod 与 Commit 构建 Pod 不会接收流量。DevBox 上 `kueue.x-k8s.io/`、`workspace.scclabs.dev/`、`devbox.scclabs.dev/` 前缀的标签会透传到 Pod，但 Operator 自有的 `managed-by`、`devbox`、`role`、`workload-role`、`commit`、`imageprewarm` 键不会被用户值覆盖；配置了接入网关时同时创建北向路由并发布 `status.endpoints`；
   - 创建开发机 Pod，`status.phase` 推进至 `Starting` → `Running`，开启首条计量段。

### 5.2 主动关机与跨节点再启动

1. 用户将 `spec.desiredState` 设为 `Stopped`（或触发闲置自动关机 `idleShutdownMinutes`，此时控制器以 `devbox-lifecycle` fieldManager 将 `spec.desiredState` 改写为 `Stopped`）。
2. `DevBoxReconciler` 将阶段置为 `Stopping`，优雅终止 Pod（Pod 显式设置 `terminationGracePeriodSeconds: 30`；`devbox-init` 收到 SIGTERM 后立即开始 `syncfs`，给用户进程 20 秒退出，再刷新 opaque 索引并做最终落盘，确保在 SIGKILL 之前完成），闭合当前计量段（`endReason: UserStopped` 或 `IdleTimeout`）。
3. Pod 删除后块存储 PVC 自动 detach，`status.phase` 变为 `Stopped`、`status.stopReason` 记录 `UserStopped` 或 `IdleTimeout`，记录 `status.stoppedAt` 与 `status.nonRunningSince`（启动默认 15 天的停机保留倒计时）。
4. 用户改回 `spec.desiredState: Running`：Operator 使用锁定的 `status.activeImageDigest` 重新创建 Pod，调度器挑选任意空闲 GPU 节点，PVC 重新挂载，`devbox-init` 挂载 `upper/` 恢复全部环境，开启新计量段并清零连续停机计时。

### 5.3 抢占式（Spot）实例被回收

1. 开发机通过 Kueue 队列（如 `kueue.x-k8s.io/queue-name: spot`）或注入的调度约束落在抢占式容量上；当 Pod 被抢占或驱逐（`Reason=Preempted|Evicted`、`DisruptionTarget=True`），或节点被打上 `node.kubernetes.io/out-of-service:NoExecute` 污点时：
2. kubelet 发送 SIGTERM，`devbox-init` 按 5.2 的流程在 30 秒宽限期内完成落盘（回收通知窗口通常也只有约 30 秒，这是宽限期取 30 秒、进程退出窗口取 20 秒的原因）。
3. Operator 不会原地无限拉起，而是闭合计量段（`endReason: Preempted`），转为 `Stopped` 并记录 `status.stopReason: Preempted`、`Preempted=True` Condition 与 `Warning Preempted` Event，同时通过 `devbox-lifecycle` fieldManager 把 `spec.desiredState` 推进为 `Stopped`。
4. rootdisk PVC 与共享盘完整保留；用户或上层平台把 `spec.desiredState` 改回 `Running` 时，若集群有空闲容量则恢复 `Running`，否则停留在 `Starting` 等待调度。
5. 前提：rootdisk 必须是网络块存储（D5）；若使用节点本地盘，节点回收即根盘丢失。
6. 真实故障（Pod 失败或退出、镜像解析失败等）不同于抢占：阶段为 `Failed`、`spec.desiredState` 保持 `Running`，闭合计量段（`endReason: NodeFailure`）并保留现场 Pod，可通过 `DevBoxOperation` `Restart` 重建。

### 5.4 提交环境为新镜像（Commit & Push）

1. 用户创建 `DevBoxCommit` CR，指向目标 `DevBox` 并填写目标镜像仓库与 Tag（如 `pytorch-2.4-flashattn:v1`）。
2. 若 `DevBox` 处于 `Stopped`：Operator 直接将 rootdisk PVC 只读挂载给 Commit Job。
3. 若 `DevBox` 处于 `Running`：Operator 先在容器内触发文件系统 `sync`，随后创建 CSI `VolumeSnapshot`，待 `readyToUse` 后恢复出临时只读 PVC 挂载给 Commit Job。
4. `devbox-commit` 流式扫描 `upper/`、转换 whiteout、过滤临时文件与密钥、上传增量层并追加 Manifest 到 Harbor，回写 `status.digest` 与 `status.images`。
5. 若设置了 `spec.rebaseDevBox: true`，Operator 在镜像推送成功后标记 `DevBox` 待 Rebase（`status.pendingRebaseImage`）：在下一次启动时自动把底层镜像切换为新镜像 digest 并清空 `upper/`（`/workspace` 属于根文件系统，一并清空；仅 `spec.volumes` 保留）。不经 Commit 直接变基可创建 `type: Rebase` 的 `DevBoxOperation`。
