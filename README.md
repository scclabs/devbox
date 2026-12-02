# DevBox

面向机器学习平台的 Kubernetes 交互式开发机（DevBox）Operator。

DevBox 聚焦解决 K8s 容器开发机的两大核心工程问题：

1. **关机后全系统修改持久化与跨节点自由调度**：通过块存储 PVC（Ceph RBD / VAST Block）持久化内核态 OverlayFS `upperdir`，由静态注入的 `devbox-init` 完成切根与子挂载迁移。用户通过 `apt`、`conda`、`pip`、源码编译写入 `/usr`、`/etc`、`/opt`、`/root` 的任意变更及文件删除记录（whiteout）在关机或抢占驱逐后完整保留，开机时可调度至任意空闲 GPU 节点秒级恢复。
2. **零宿主机耦合的流式固化镜像（Commit & Push）**：无需挂载宿主机 `containerd.sock`、无需在构建节点拉取几十 GB 基础 CUDA 镜像，`devbox-commit` 将持久化 `upperdir`（支持停机离线提交与基于 CSI `VolumeSnapshot` 的在线热提交）流式转换为标准 OCI 增量层，直接追加到远端镜像仓库（Harbor / GHCR）的基础镜像 Manifest 上。

> 状态：M1–M5 核心功能已完成并在开发集群完成端到端验证；共享存储 `disk.img` 根盘 CSI 驱动已拆分至独立仓库 [`scclabs/loop-csi`](https://github.com/scclabs/loop-csi)（默认驱动名 `loop.csi.scclabs.dev`），DevBox 通过 `--freeze-csi-drivers` 与用户态 `ext4` 解析无缝对接。

## 核心架构

```text
DevBox (devbox.scclabs.dev/v1alpha1)                DevBoxCommit (devbox.scclabs.dev/v1alpha1)
   │  开关机 / 抢占中断 / 闲置停机 / 计量段 / GC         │  停机直读 (Stopped) / CSI 快照克隆 (Running)
   ▼                                                  ▼
┌──────────────────── GPU 节点 ────────────────────┐ ┌────────────── 隔离构建任务 (Commit Job) ──────────────┐
│ DevBox Pod (RuntimeClass: nvidia)                │ │ 非特权 Pod (privileged: false, 无 containerd.sock)    │
│  ├─ initContainer: 注入静态二进制 devbox-init    │ │  ├─ 只读挂载 rootdisk PVC 或快照恢复的临时 PVC          │
│  └─ devbox 容器:                                  │ │  ├─ 扫描 upper/（或用户态只读解析 disk.img）           │
│       1. 校验 .meta/base-image.json 锁定镜像摘要   │ │  ├─ 转换 0:0 whiteout 与 opaque xattr                │
│       2. mount overlay (base / + PVC upper/)     │ │  ├─ 剔除 /tmp、缓存与平台注入密钥，流式压缩 zstd/gzip  │
│       3. rbind 迁移 nvidia-smi / libcuda / 共享盘 │ │  └─ go-containerregistry 远端追加层推送至 Harbor       │
│       4. pivot_root → 拉起 sshd / CMD  │ └──────────────────────────────────────────────────────┘
└────────────────────────┬─────────────────────────┘
                         │ ReadWriteOnce 块存储 (block-nvme / block-vast-cs)
                         │ 或外部 scclabs/loop-csi 共享存储稀疏 disk.img (loop.csi.scclabs.dev)
                         ▼
             rootdisk PVC (upper/ + work/ + .meta/)
```

## 核心特性与平台对齐

| 能力维度 | 设计机制 | 关联生态契约 |
| --- | --- | --- |
| 全盘持久化 | 块存储 PVC 承载 `upper/` + `work/`，内核原生 `overlay` 零 FUSE 元数据损耗；无块存储时可对接独立 [`scclabs/loop-csi`](https://github.com/scclabs/loop-csi) 承载共享盘 `disk.img` | `block-nvme` (Ceph RBD)、`block-vast-cs` (VAST Block)、外部 `loop.csi.scclabs.dev` |
| GPU 驱动兼容 | `pivot_root` 前自动枚举 `/proc/self/mountinfo` 迁移 `nvidia-container-toolkit` 注入的驱动与设备挂载 | `RuntimeClass: nvidia`、HAMi vGPU、RDMA |
| 开关机与抢占 | 声明式 `spec.desiredState` 开关机，关机删 Pod 释放 GPU/CPU/内存；闲置超时与抢占驱逐同样转入 `Stopped`（`status.stopReason` 记录 `UserStopped` / `IdleTimeout` / `Preempted`），抢占时在 SIGKILL 前完成根盘落盘，并保留系统盘与共享盘；连续停机超期（Operator 级 `retention.daysAfterStop`，默认 15 天）自动回收；重启 / 重置系统盘 / 变基通过不可变 `DevBoxOperation` 执行 | 对齐抢占式中断语义与运行段计量台账 |
| 规格与解耦 | `spec.resources` 为标准 `corev1.ResourceRequirements`（只写 `limits` 即 Guaranteed QoS，`nvidia.com/gpu > 0` 自动 `runtimeClassName: nvidia`）；`/dev/shm` 为内存型 `emptyDir`，大小为容器内存上限的百分比（`spec.shmSizePercent`，默认 50） | 与 `workspace` 完全解耦：flavor 由外部 Pod Mutating Webhook 按 `workspace.scclabs.dev/instance-type` 注入 |
| 在线/离线保存镜像 | 离线直读 PVC；在线通过 CSI `VolumeSnapshot` 秒级 COW 快照克隆临时只读卷，不中断 GPU 训练进程；支持可选 Rebase 清空 `upper/` | `csi-rbdplugin-snapclass`、`vast-snapshot-cs`、可选 `loop-csi-snapclass`、Harbor `project-registry` |
| 开发环境接入 | `devbox-init` 在切根后的主容器内拉起内置 Go SSH 服务（直通完整 rootfs 与 GPU，仅公钥认证）；共享 ClusterIP `Service` 声明 `appProtocol`；`access.ssh.authorizedKeys` / `access.ports` 配置即启用，配置接入网关时由 Operator 组装北向路由并发布 `status.endpoints` | `core/v1` Service / Secret 南向契约；`sshgw` `SSHRoute`、Gateway API `HTTPRoute` / `GRPCRoute` (`:7443`) |

## 文档目录

- [用户使用指南与场景示例](docs/user-guide.md) — 从用户视角出发的快速开始、常见场景（GPU/CPU/微调/共享盘/多端口/抢占/Commit & Rebase）与排查指南
- [架构总览与方案选型](docs/architecture.md) — 方案对比、整体拓扑、关键设计决策（D1–D12）与核心工作流
- [持久化与镜像提交机制深潜](docs/persistence-and-commit.md) — `devbox-init` 切根细节、NVIDIA 子挂载迁移、Whiteout 转 OCI 层、CSI 热快照与 Rebase
- [超大基础镜像加速与预热规划](docs/image-acceleration-and-prewarm.md) — 30–100 GB 镜像冷启动瓶颈拆解、节点缓存亲和、`ImagePrewarm`、Spegel P2P 与 `zstd:chunked`/Nydus 懒加载分阶段设计
- [共享存储承载 `disk.img` 根盘：DevBox 对接 loop-csi](docs/shared-storage-disk-img.md) — 通过外部 [`scclabs/loop-csi`](https://github.com/scclabs/loop-csi)（`loop.csi.scclabs.dev`）在 GPFS / VAST Data / CephFS 上承载稀疏 `ext4` 根盘，DevBox 侧的 `--freeze-csi-drivers` 在线冻结与用户态 `ext4` 解析固化（可选，需另行部署 loop-csi）
- [Operator 与 CRD 规范](docs/operator-and-crd.md) — `DevBox`、`DevBoxCommit`、`DevBoxOperation` 与 `ImagePrewarm` 完整字段定义、状态机、计量段与生命周期 GC
- [接入体系与安全边界](docs/access-and-security.md) — SSH 直连、共享 `Service` 南向契约、配置接入网关时由 Operator 自行组装的 `SSHRoute` / `HTTPRoute` / `GRPCRoute` 北向路由（如 `bz1-dev1` 的 `7443` 端口）、最小权限 `SecurityContext` 与凭证隔离
- [北向网关解耦与 `kubeport` 组装落地方案](docs/gateway-decoupling-plan.md) — （已被取代，仅存档）曾计划由 `kubeport` SSA 动态组装北向路由的双仓改造方案；现行方案见接入体系文档
- [演进路线图](docs/roadmap.md) — M0–M8 阶段划分与验证状态

## 发布与安装

打上 `v*` 标签即触发发布流水线，产出三个多架构镜像（`linux/amd64`、`linux/arm64`）和一个 OCI Helm Chart：

- `ghcr.io/scclabs/devbox` — 控制器管理器
- `ghcr.io/scclabs/devbox-init` — 注入 DevBox 的切根 / PID 1 辅助镜像
- `ghcr.io/scclabs/devbox-commit` — `DevBoxCommit` 构建 Job 运行的流式镜像构建器
- `oci://ghcr.io/scclabs/charts/devbox` — 部署 Chart（镜像 tag 默认跟随 Chart 的 `appVersion`）

```bash
helm install devbox oci://ghcr.io/scclabs/charts/devbox \
  --namespace devbox-system --create-namespace --version <version>
```

## 示例清单

- [PyTorch GPU 开发机示例](deploy/examples/devbox-pytorch.yaml)
- [单机多卡模型微调示例](deploy/examples/devbox-finetune.yaml)
- [纯 CPU 按需开发机示例](deploy/examples/devbox-cpu-minimal.yaml)
- [大模型推理与 HTTP/gRPC 多端口调试示例](deploy/examples/devbox-inference-grpc.yaml)
- [在线固化镜像示例](deploy/examples/devbox-commit.yaml)
- [停机离线固化并 Rebase 示例](deploy/examples/devbox-commit-offline-rebase.yaml)
- [集群基础镜像预热示例](deploy/examples/image-prewarm.yaml)

## 许可

Apache License 2.0
