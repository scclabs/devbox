# 架构与持久化原理

## 系统架构

```text
DevBoxTemplate (Cluster) ──defaults──▶ DevBox (devbox.scclabs.dev/v1alpha1)        DevBoxCommit (devbox.scclabs.dev/v1alpha1)
                                          │ 开关机 / FinOps 定时&限长 / 抢占 / 诊断     │ 停机直读 (Stopped) / CSI 快照克隆 (Running)
                                          │ Auto-Wake / 路由 / 计量段                   ▼
                                          ▼                                         ┌────────────── 隔离构建任务 (Commit Job) ──────────────┐
┌──────────────────── 算力节点 ────────────────────┐ │ 非特权 Pod (privileged: false，无 containerd.sock)     │
│ overlay-nri (宿主机 NRI + OCI CreateContainer)    │ │  ├─ 只读挂载 rootdisk PVC 或快照恢复的临时 PVC          │
│  ├─ 校验 .meta/base-image.json 锁定镜像摘要        │ │  ├─ 扫描 upper/（直接读 user.overlay.* 或解析 disk.img） │
│  ├─ mount overlay (userxattr + redirect_dir=nofollow) │  ├─ 转换 0:0 whiteout 与 opaque xattr                │
│  └─ openat2 安全 MS_MOVE 迁移 GPU 驱动与卷挂载    │ │  ├─ 剔除 /tmp、缓存与平台注入密钥，流式压缩 zstd/gzip  │
│ DevBox Pod (RuntimeDefault Seccomp, 无 SYS_ADMIN)│ │  └─ go-containerregistry 跨仓库挂载与远端追加推送至 OCI Registry │
│  ├─ initContainer: 注入无特权 devbox-init         │ └──────────────────────────────────────────────────────┘
│  └─ devbox 容器: Fail-Closed → Hooks → SSH / CMD │
└────────────────────────┬─────────────────────────┘
                         │ ReadWriteOnce 块存储 (如 Ceph RBD / Cloud Block / NVMe CSI)
                         │ 或外部 scclabs/loop-csi 共享存储稀疏 disk.img (loop.csi.scclabs.dev)
                         ▼
             rootdisk PVC (upper/ + work/ + .meta/)
```

控制器（默认 2 副本，Leader Election）：

| 组件 / Reconciler | 职责 |
| --- | --- |
| `DevBoxReconciler` | 模板合并（`DevBoxTemplate`）、Pod、rootdisk/docker PVC、SSH HostKey Secret、共享 Service、北向路由（HTTP/gRPC/TCP/SSH）、计量段、FinOps（闲置/最长运行/定时/保留）、删除保护 Finalizer 与运行时诊断 |
| `DevBoxCommitReconciler` | VolumeSnapshot、只读克隆 PVC、隔离构建 Job、可选 Rebase、凭证隔离 |
| `DevBoxOperationReconciler` | 一次性运维操作（`Restart` / `ResetRootDisk` / `Rebase` / `RestoreRootDisk` / `Snapshot`） |
| `ImagePrewarmReconciler` | 集群级 0-GPU 分批镜像预热与哨兵 Pod |
| `WakeServer`（可选） | `--wake-bind-address` 启用的 Scale-to-Zero HTTP 唤醒代理（`GET /healthz` 与 `POST /wake/{namespace}/{name}`，以及网关切后端后命中已发布主机名的自动唤醒路径；支持 Bearer Token 鉴权、限流与 Watch 唤醒） |
| `DevBoxStateCollector` + Metrics | 基于 Informer 增量事件维护的 O(1) Prometheus Collector（抓取零 `List()` / `DeepCopy()`），暴露实例、资源分配（含模板默认值）、预热、启动耗时、生命周期与 Commit 业务指标 |

**选择 OverlayFS + 块存储的原因**：容器初始 `/` 本身已是一层内核 overlay（`s_stack_depth=1`），把容器初始 `/` 作为只读 `lowerdir`、PVC 上的 `upper/` 作为可写层再叠一层，`s_stack_depth=2` 恰好等于 Linux 的 `FILESYSTEM_MAX_STACK_DEPTH`，因此获得内核原生读写与 page cache 性能，无 FUSE 开销、无守护进程单点故障。共享文件系统（NFS / CephFS / VAST NFS）不支持 `trusted.overlay.*` xattr 与 `RENAME_WHITEOUT`，不能作为原生 overlay 的 `upperdir`；只有共享存储的集群可外挂 [loop-csi](#共享存储根盘)。

主要设计约束：

- `upper/` 是相对于锁定基础镜像的增量层，因此基础镜像摘要首次启动即写入 `.meta/base-image.json` 并强校验；切换基础镜像必须走 `Rebase` 或 `ResetRootDisk`。通过 `DevBoxOperation` `type: Snapshot` 生成的快照会自动标注 `devbox.scclabs.dev/base-image` 与 `devbox.scclabs.dev/base-digest`，后续 `rootDisk.fromSnapshot` 克隆首次开机自动锁定该摘要，避免基础镜像 tag 漂移触发校验失败。
- 开发机默认以容器内 `root` 运行（方便 `apt install`），也可通过 `spec.security` 指定非 root `runAsUser`/`runAsGroup`/`fsGroup`/`supplementalGroups` 由 `devbox-init` 对用户进程、生命周期钩子、SSH 与独立 `--sftp-server` 降权执行，并在降权场景自动施加 `PR_SET_NO_NEW_PRIVS` 防止通过 setuid/文件能力回升至 UID 0；安全边界靠 `privileged: false`、Pod 级 `seccompProfile: RuntimeDefault`、`capabilities.drop: ALL`（全程不含 `CAP_SYS_ADMIN` 与 `CAP_MKNOD`）、只读 `/run/devbox` + 独立可写 `/run/devbox-state`、`automountServiceAccountToken: false`、CRD/Webhook 禁配保留变量与越权容忍及零 `hostPath` 共同保证。多租户网络隔离（`NetworkPolicy`）、租户成员 RBAC、集群级 Pod/NRI 准入策略、镜像仓库白名单与共享 HTTP `Gateway` 由平台层（如 `workspace`）统一提供。
- 网关引用、保留期、默认/上限闲置时间、GPU/RDMA 映射与默认 StorageClass 属于集群策略，放在 Helm values / Manager flags 中，不进入 `DevBox` spec；`DevBox` 与 `workspace` 完全解耦，规格由标准 `corev1.ResourceRequirements` 表达。

## 持久化原理

### 根盘布局

```text
/mnt/.devbox-rootdisk/
├── upper/                  # OverlayFS upperdir：所有新增、修改与 whiteout
├── work/                   # OverlayFS workdir：必须与 upper/ 同文件系统
└── .meta/
    └── base-image.json     # 锁定的基础镜像引用、摘要、Rebase 世代与 xattr 命名空间
```

`/workspace` 不是单独的挂载：它与 `/root`、`/opt` 一样位于 `upper/` 中，因此会随 Commit 打包，也会随 Rebase / `ResetRootDisk` 一起清空。需要独立生命周期的目录请通过 `spec.volumes` 挂载 PVC（例如 `mountPath: /workspace`），或按需使用 `configMap`/`secret`/`emptyDir` 与 `subPath`。

### 启动与持久化流程（`overlay-nri` + `devbox-init`）

1. Operator 解析可选 `DevBoxTemplate` 与 `fromSnapshot` 摘要锁定，在 Pod 上声明 `overlay.nri.scclabs.dev/mount.devbox: /mnt/.devbox-rootdisk`、`base-image.devbox`、`base-digest.devbox`（Rebase 时追加 `reset.devbox: "true"`；Webhook 注入内存时追加 `shm-size-percent.devbox`），并通过 `devbox-init` initContainer 注入静态二进制 `/run/devbox/devbox-init`。
2. 宿主机上的 `overlay-nri` 通过 containerd NRI `CreateContainer` 拦截该容器：从容器可见挂载表中移除原始 `/mnt/.devbox-rootdisk`，并注入 OCI `CreateContainer` hook（在 `runc` 执行 `pivot_root`、应用 `RuntimeDefault` Seccomp 与裁剪 capabilities 之前运行）。
3. OCI `CreateContainer` hook 在宿主机侧以 `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)` 校验 `.meta/base-image.json` 镜像摘要（Rebase 时清空旧 `upper/`、`work/`；存量旧卷首次启动自动将 `trusted.overlay.*` 迁移为 `user.overlay.*`），按需调整 `/dev/shm` 大小。
4. hook 将原始镜像 rootfs 只读 bind 作为 `lowerdir`，以 `metacopy=off,index=off,redirect_dir=nofollow,userxattr` 挂载持久化 OverlayFS：
   - `metacopy=off`：`chmod` / `chown` 会把完整文件内容落进 `upper/`，保证后续非特权 `devbox-commit` 打包到完整数据。
   - `index=off`：允许同一块 PVC 在不同节点间迁移，避免跨节点 `ESTALE`。
   - `redirect_dir=nofollow,userxattr`：显式禁止目录重定向，同时启用 `user.overlay.*` 扩展属性命名空间，使非特权 `devbox-commit` 可直接读取 opaque 目录与 whiteout 标记，无需 `CAP_SYS_ADMIN` 维护索引文件。
5. hook 解析 `/proc/self/mountinfo`，通过 `openat2(RESOLVE_IN_ROOT)` 定位并替换冲突符号链接，将 `rootfs` 的直接子挂载（含 GPU 驱动与设备节点、`/dev/shm`、`/etc/hosts`、额外 PVC/ConfigMap/Secret/emptyDir 卷）`MS_MOVE` 至 `merged` 中，再将 `merged` 覆盖到 `rootfs`，交由 `runc` 完成 `pivot_root` 与 `RuntimeDefault` Seccomp 锁定。
6. 容器内 PID 1 启动 `devbox-init`（全程无 `CAP_SYS_ADMIN` / `CAP_MKNOD` 且受 `RuntimeDefault` Seccomp 约束；`/run/devbox` 以只读方式挂载保护二进制，运行时状态与每会话 Agent Socket 隔离至独立可写 tmpfs `/run/devbox-state`，通过 `DEVBOX_STATE_DIR` 传入）：
   - 执行 Fail-Closed 检查（若 `/mnt/.devbox-rootdisk` 仍挂载说明 `overlay-nri` 未生效，立即非零退出），防御性剥离全部 10 个动态链接器与 glibc 注入变量（`LD_PRELOAD` / `LD_AUDIT` / `LD_ORIGIN_PATH` / `LD_DEBUG_OUTPUT` / `LD_PROFILE` / `LD_PROFILE_OUTPUT` / `GLIBC_TUNABLES` / `GCONV_PATH` / `HOSTALIASES` / `NLSPATH`，**保留镜像内置 `LD_LIBRARY_PATH`**，确保 CUDA / NCCL / PyTorch / ROCm / Ascend 动态库路径不受影响）；启用非 root `runAsUser` 时跨线程设置 `PR_SET_NO_NEW_PRIVS`。
   - 若配置了 `postCreateCommand` 且 `/var/lib/devbox/.post-create-done` 不存在，在受限时限内执行并在成功退出后原子落盘标记文件（随 OverlayFS `upper/` 持久化）；随后执行可选 `postStartCommand`。
   - 拉起内置 SSH（支持 Agent / 回环反向转发、自定义 `shell`、`workingDir` 与非 root 降权 + 独立 `--sftp-server`）与受管用户命令，回收僵尸进程并转发信号。

### 优雅停机与刷盘

收到 SIGTERM 后立即执行无特权 `syncfs(2)`（不支持时回退 `sync(2)`），给受管命令 `--grace-period`（默认 20s）退出，超时强杀进程组并执行最终 `syncfs(2)`。Pod 的 `terminationGracePeriodSeconds` 固定为 30s，保证最终刷盘在 kubelet SIGKILL 之前完成。

### Rebase 与清理

- **Rebase**：下次启动时校验新底座镜像就绪，原子清理旧 `upper/`、`work/`、`merged/` 并重写 `.meta/base-image.json`，`status.rebaseCount + 1`。
- **`ResetRootDisk`**：永久删除 `<name>-rootdisk` PVC 与持久化 `<name>-docker` 数据盘 PVC，下次开机重建全新根盘/Docker 数据盘，同时清空 `activeImageDigest`、`lastNodeName`、`pendingRebaseImage`。这是不经过 Commit 更换 `spec.image`、`storageClassName` 或移除 `docker.dataDisk` 的途径。
- `spec.volumes` 挂载的共享 PVC 在两种清理下都不受影响。

## 多厂商加速器（GPU / NPU）与 RDMA

- **通用 GPU / 加速器映射（`--gpu-resources` / Helm `defaults.gpuResources`）**：默认为 `nvidia.com/gpu=nvidia`，支持逗号分隔多厂商资源与可选 `RuntimeClass` 映射（例如 `nvidia.com/gpu=nvidia,amd.com/gpu,huawei.com/Ascend910`，省略 `=runtimeClass` 时不强制设置 `runtimeClassName`，并兼容 `nvidia.com/mig-*`）。未显式申请已配置 GPU 资源时注入 `NVIDIA_VISIBLE_DEVICES=void`（若外部 flavor-injection Webhook 注入 GPU，可由该 Webhook 覆盖）。
- **多厂商闲置/活跃检测**：`devbox-init` 的 `--check-idle` 与 `--diagnostics` 统一检测 NVIDIA（`/dev/nvidia[0-9]+`）、AMD ROCm（`/dev/kfd`、`/dev/dri/renderD[0-9]+`）及华为昇腾 NPU（`/dev/davinci[0-9]+`）设备句柄活跃度，避免误杀异构算力训练任务。
- **按需 RDMA（`--enable-rdma` / `--rdma-resources` / `--rdma-allowed-networks`）**：默认关闭。开启后，**严格仅当** DevBox 请求了 `--rdma-resources`（默认 `rdma/hca`）中的扩展资源时，控制器才为主容器追加 `IPC_LOCK` 能力并透传 Multus 网络注解 `k8s.v1.cni.cncf.io/networks`；配置 `--rdma-allowed-networks` 后仅允许白名单内的 Multus NetworkAttachmentDefinition（`<name>` 或 `<namespace>/<name>`）。

## 共享存储根盘

集群只有 GPFS / VAST NFS / CephFS 等共享并行文件系统、没有块存储 CSI 时，可部署独立仓库 [`scclabs/loop-csi`](https://github.com/scclabs/loop-csi)（驱动名 `loop.csi.scclabs.dev`）。它把根盘存为共享池上的稀疏 ext4 镜像 `disk.img`，在节点上通过 loop 设备挂载，容器内仍是内核态 overlay。

选择原则：已有高性能块存储时优先块存储；`loop-csi` 是纯共享存储集群的补充后端。

DevBox 侧对接要点：

- **非特权用户态 ext4 解析**：Commit Job 以 `readOnlyMode: raw` 只读发布时，`/mnt/.devbox-rootdisk` 下没有 `upper/`，只有 `disk.img`；`devbox-commit` 直接 `pread` 解析超级块、inode、extent、HTree 目录、`inline_data`、xattr，并在内存中重放 jbd2 日志。
- **宿主机侧原生在线冻结**：`loop-csi` 在 `CreateSnapshot` 期间由宿主机节点插件直接对底层 ext4 挂载点执行 `FIFREEZE`/`FITHAW`，开发机容器无需任何 `CAP_SYS_ADMIN` 权限。

Chart 配置示例（`defaults.snapshotClassByStorageClass` 默认为空 `{}`，`defaults.freezeCSIDrivers` 默认为 `["loop.csi.scclabs.dev"]`）：

```yaml
defaults:
  snapshotClassByStorageClass:
    standard-rwo: csi-snapclass
    loop-shared: loop-csi-snapclass
  freezeCSIDrivers:
    - loop.csi.scclabs.dev
```

`loop-csi` StorageClass 需要 `readOnlyMode: raw` 与 `snapshotClass.allowLiveCopy: true`，用户侧只需把 `spec.rootDisk.storageClassName` 设为对应的 `loop-csi` StorageClass（例如 `loop-shared`）。没有 reflink 的后端（GPFS、NFSv3）在冻结窗口内做稀疏拷贝；写入量大时建议关机后离线提交（实际冻结窗口由 CSI 驱动控制）。

自定义 `loop-csi` 驱动名或迁移存量旧驱动（如 `loop.devbox.scclabs.dev`）PV 时，可将其显式加入 `defaults.freezeCSIDrivers`。

## 大镜像加速与预热

PyTorch / CUDA 基础镜像常有 15–30 GB，冷启动瓶颈在下载、解压（gzip 单核）与逐层解包。DevBox 提供三层机制：

1. **节点缓存亲和**：`spec.scheduling.stickyNodeAffinity: true`（默认）把上次运行节点记为 `status.lastNodeName`，开机关机后以软亲和（weight 80）优先回到该节点；两阶段预拉取完成的节点权重为 100。软亲和不会阻塞调度。
2. **两阶段无卡预拉取**：`spec.scheduling.prepull`（默认 `Auto`）在满足条件时先用 0-GPU Pod `<name>-prepull` 拉取镜像，再创建正式 GPU Pod，避免空占 GPU 等镜像。触发条件：`spec.resources` 申请了 GPU、没有可用节点缓存该镜像、镜像大小达到 `--prepull-threshold`（默认 `20Gi`，`0` 关闭）。通过 `workspace.scclabs.dev/instance-type` 注入 GPU 的 DevBox 在 spec 中看不到 GPU 请求，不会触发。`status.imageCacheState` 与 `status.imageSizeBytes` 可观测。
3. **集群级预热**：`ImagePrewarm` 按 `maxConcurrency` 分批拉取，新节点自动补齐；`pinImage: true` 用轻量哨兵 Pod 防止 kubelet GC 清掉热门镜像。

节点侧调优建议（参考 [`deploy/node-tuning/`](../deploy/node-tuning/)）：

- 把 `/var/lib/containerd` 放到独立本地 NVMe（建议 ≥ 2 TB），避免 GC 抖动。
- Kubelet：`imageGCHighThresholdPercent: 85`、`imageGCLowThresholdPercent: 70`、`imageMinimumGCAge: 24h`、`serializeImagePulls: false`、`maxParallelImagePulls: 5`。
- containerd：`discard_unpacked_layers = false`（Spegel P2P 生效前提）、`max_concurrent_downloads = 10`。
- Spegel：`resolveLatestTag: false`（DevBox 已按摘要拉取）。
- 提高 `kube-scheduler` 的 `ImageLocality` 插件权重。
- 可选：部署 `stargz-snapshotter`，用 `devbox-commit --compression=zstd:chunked` 产物做按需懒加载；叠层深度仍为 2，与 `devbox-init` 兼容。

平台规范上，权重与数据集应放在共享 PVC，不要在镜像里塞模型；Commit 检测到 `upper/` 中模型缓存 ≥ 5 GiB 时会发 `LargeModelCache` 事件。
