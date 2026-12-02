# 共享存储承载 `disk.img` 根盘：DevBox 对接 loop-csi

> **状态**：CSI 驱动由独立仓库 [`scclabs/loop-csi`](https://github.com/scclabs/loop-csi) 提供，驱动名为 `loop.csi.scclabs.dev`。驱动的单写者围栏、Direct I/O 与 GPFS 防护、快照策略、测试与性能数据，统一以 loop-csi 的 [架构文档](https://github.com/scclabs/loop-csi/blob/main/docs/architecture.md) 和 [测试文档](https://github.com/scclabs/loop-csi/blob/main/docs/testing.md) 为准，本文不再重复。
>
> DevBox 只保留对接所需的三部分：
> - 非特权用户态 `ext4` 解析器（[`internal/ext4`](../internal/ext4)、[`cmd/devbox-commit`](../cmd/devbox-commit/main.go)）
> - 在线 `FIFREEZE` / `FITHAW` 协议（[`cmd/devbox-init`](../cmd/devbox-init/main.go)）
> - 按 CSI 驱动把 Sync 提升为 Freeze 的逻辑（`--freeze-csi-drivers`，见 [`devboxcommit_freeze.go`](../internal/controller/devboxcommit_freeze.go)）

---

## 1. 定位

在只有共享并行文件系统（IBM Storage Scale / GPFS、VAST NFS、CephFS）、没有分布式块存储，或单节点块设备挂载数量受限的集群里，loop-csi 的做法是：

1. 把每个根盘 PVC 存为共享池上的稀疏 `ext4` 镜像 `<pool>/<volume>/disk.img`；
2. 在节点上通过 loop 设备挂载这个镜像；
3. DevBox 容器内照常运行内核态 `overlay`，`upper/`、`work/` 落在这块 `ext4` 上。

相比直接在共享目录上跑 `overlay` 或 `fuse-overlayfs`，这个方案有四点收益：

1. **满足 `overlay` 的文件系统要求**：`trusted.*` xattr、whiteout、`RENAME_WHITEOUT`、硬链接都在本地 `ext4` 上完成，避开了 NFS 的 silly rename 和 `EINVAL` 拒挂。
2. **元数据操作留在本机**：`apt`、`conda`、`pip` 产生的大量小文件操作在节点本机完成，到共享存储侧只剩对单个大文件的块读写。实测元数据吞吐比原生共享目录快数倍到数十倍，数据见 loop-csi 测试文档。
3. **容量与 inode 有硬上限**：由镜像大小决定，不依赖存储侧的目录配额。
4. **删卷是 O(1)**：只需删除卷目录下的少数几个文件。

**选型原则**：集群已有高性能块存储 CSI（Ceph RBD `block-nvme`、VAST Block `block-vast-cs`）时，继续优先用块存储。loop-csi 是纯共享存储集群的补充后端，不是替代品。

---

## 2. 部署与配置

### 2.1 部署 loop-csi

先按 loop-csi 的 [README](https://github.com/scclabs/loop-csi#installation-helm) 用 Helm 部署驱动。DevBox 根盘专用的 StorageClass 有两项必须设置：

- **`readOnlyMode: raw`**：只读发布时不挂载 `ext4`，而是在共享读锁 `F_RDLCK` 下，把卷目录只读 bind mount 给 Pod。Commit Job 用这种方式以非特权身份直接读取 `disk.img`。
- **`snapshotClass.allowLiveCopy: true`**：后端没有 reflink（如 GPFS、VAST NFSv3）时，在线提交要在冻结窗口内做稀疏拷贝。loop-csi 默认拒绝对读写挂载中的卷做非原子拷贝；DevBox 控制器会在 `CreateSnapshot` 前后执行 `FIFREEZE` / `FITHAW`，所以对接 DevBox 时可以开启。

```yaml
# loop-csi values.yaml
pools:
  - name: vast
    path: /mnt/vast/devbox-rootdisks   # 所有节点与 controller 挂载在同一路径
storageClasses:
  - name: devbox-loop-vast
    pool: vast
    directIO: required                 # GPFS 池须设为 "off"（或 preferred）
    readOnlyMode: raw
    trimOnUnmount: true
    mmp: true
snapshotClass:
  create: true
  name: loop-csi-snapclass
  strategy: auto                       # auto | reflink | copy | cephfs-snapdir
  allowLiveCopy: true                  # 由 DevBox 的 Freeze 保证一致性
```

### 2.2 DevBox Chart 配置

```yaml
# charts/devbox values.yaml
defaults:
  snapshotClassByStorageClass:
    block-nvme: csi-rbdplugin-snapclass
    block-vast-cs: vast-snapshot-cs
    devbox-loop-vast: loop-csi-snapclass
  # 默认已包含 loop.csi.scclabs.dev 与旧名 loop.devbox.scclabs.dev
  freezeCSIDrivers:
    - loop.csi.scclabs.dev
    - loop.devbox.scclabs.dev
```

- 用户侧的 `DevBox` 声明和用块存储时完全一样，只需把 `spec.rootDisk.storageClassName` 设为 `devbox-loop-vast`。
- 在线快照类只能在 Operator 级通过 `defaults.snapshotClassByStorageClass` 按 PVC 实际的 StorageClass 映射，`DevBox` 上没有对应字段。
- 如果自定义了 loop-csi 的 `driverName`，要把新名字加入 `freezeCSIDrivers`。
- 默认列表保留了旧的内置驱动名 `loop.devbox.scclabs.dev`，用于兼容存量 PV。
- 从旧的内置驱动迁移时，可以在 loop-csi Chart 中设置 `driverName: loop.devbox.scclabs.dev`，让存量 PV 继续由新驱动服务。

---

## 3. `DevBoxCommit` 与用户态 `ext4` 解析

### 3.1 非特权用户态解析器

Commit Job 挂载的是 `raw` 只读卷：`/mnt/.devbox-rootdisk` 下没有 `upper/`，只有一个只读的 `disk.img`。[`openCommitInput`](../cmd/devbox-commit/main.go) 发现这种布局后，改用 [`ext4.OpenFile`](../internal/ext4) 和 [`Ext4Source`](../internal/commit/ext4source.go) 生成增量层。

- **全程只读、无特权**：直接 `pread` 解析以下结构：
  - 超级块和块组描述符；
  - inode、extent 树和传统间接块；
  - 线性目录与 HTree 目录；
  - `inline_data`、硬链接、符号链接和 xattr。

  Commit Job 保持 `privileged: false`、`capabilities.drop: ["ALL"]`。
- **在内存中重放日志**：镜像残留 `needs_recovery` 时，[`internal/ext4/journal.go`](../internal/ext4/journal.go) 在内存中重放 jbd2 日志，不修改镜像文件。
- **识别 opaque 目录**：直接从 `ext4` xattr 读取 `trusted.overlay.opaque`，再结合 `.meta/opaque-dirs.json` 和 `user.overlay.opaque` 判断。

### 3.2 在线提交：Sync 自动提升为 Freeze

> 不能对正在写入的活盘直接裸读。`raw` 发布申请的 `F_RDLCK` 与运行中 DevBox 持有的 `F_WRLCK` 冲突；即使绕开锁，读到的也可能是被撕裂的结构。

根盘 PV 的 CSI 驱动在 `--freeze-csi-drivers` 列表中时，[`DevBoxCommitReconciler`](../internal/controller/devboxcommit_freeze.go) 的流程如下：

```text
DevBoxCommit (Running, consistency: "" | Sync | Freeze)
  │
  ▼ effectiveConsistency() 发现 PV 的 CSI driver 在 --freeze-csi-drivers 中
  │ 把 Sync 提升为 Freeze（冻结窗口由 --commit-freeze-timeout 控制，默认 30s）
  │
  ├─► 1. ExecFreezer 通过 pods/exec 调用容器内 /proc/1/exe --freeze --freeze-timeout=<window+10s>
  │      devbox-init 执行 syncfs + FIFREEZE，输出 "frozen"，然后阻塞到 stdin 关闭
  ├─► 2. 控制器创建 VolumeSnapshot（由 loop-csi 快照类处理：cephfs-snapdir / reflink / 稀疏 copy）
  ├─► 3. 等待 snapshot 的 Status.CreationTime 或 ReadyToUse == true
  │      - 在窗口内确认切点：关闭 stdin 解冻，helper 须以 exit 0 退出
  │      - 超时、exec 断连或 helper 提前自动解冻（exit 3）：删除快照，commit 标为 FreezeFailed
  ├─► 4. 从快照恢复临时 PVC，以 raw 模式只读挂给 Commit Job
  └─► 5. devbox-commit 解析快照中的 disk.img，生成增量 OCI 层并推送
```

**没有 reflink 的后端**：例如 GPFS、VAST NFSv3。`strategy: auto` 在冻结期间做的是稀疏拷贝，镜像实际数据较大时，拷贝可能超过默认的 30s 冻结窗口，导致 `FreezeFailed`。两种处理方式：

- 按写入量和存储带宽调大 `--commit-freeze-timeout`（通过 Chart 的 `extraArgs` 传入）；
- 先关机，再做离线提交。离线时不需要冻结，原卷直接以 `raw` 只读发布，没有拷贝开销。

---

## 4. 空间回收：Rebase 与 ResetRootDisk

- **`DevBoxCommit.spec.rebaseDevBox: true` 或 `DevBoxOperation` `Rebase`**：
  - 下次开机时，[`initroot.RebaseUpper`](../internal/initroot/baseimage.go) 清空现有 `disk.img` 里的 `upper/`、`work/`、`merged/`，不删除镜像本身。
  - 后端支持打洞（GPFS、CephFS、NFSv4.2）时，之后的一次卸载 `FITRIM` 会归还空间。
  - 后端不支持打洞（NFSv3、NFSv4.1）时，物理占用停留在高水位。
- **`DevBoxOperation` `ResetRootDisk`**：只能在 `Stopped` 或 `Failed` 状态下执行。控制器删除根盘 PVC，下次开机重建一个全新的稀疏 `disk.img`。不支持打洞的后端只能用这种方式把高水位归零。

---

## 5. 上线前检查清单

在真实共享存储集群启用前，先用 loop-csi 自带的 [`hack/loop-csi-cluster-verify.sh`](https://github.com/scclabs/loop-csi/blob/main/hack/loop-csi-cluster-verify.sh) 和 [`hack/loop-csi-bench.sh`](https://github.com/scclabs/loop-csi/blob/main/hack/loop-csi-bench.sh) 在目标池上做功能和性能验证，再完成以下 DevBox 侧检查：

1. **`raw` 只读发布**：对一台已关机 DevBox 的根盘，以离线方式创建 `DevBoxCommit`，确认 Commit Job 能解析 `disk.img`，镜像推送成功。
2. **在线提交**：对运行中的 DevBox 创建 `DevBoxCommit`，确认 status message 显示 Sync 已提升为 Freeze，快照在冻结窗口内确认；然后据实际耗时设置 `--commit-freeze-timeout`。
3. **GPFS**：`directIO` 须为 `"off"`，并确认节点内核不受 IBM APAR `IJ60020` 影响。在 GPFS 上，loop-csi 的随机读性能明显低于原生目录，原因见 loop-csi 测试文档。根盘以元数据负载为主时影响较小；以大量随机读为主的负载应放到 `spec.volumes` 挂载的原生共享目录上。
4. **空间回收**：确认目标池上 `FITRIM` 能否归还空间。不能归还时，在运维指引里写明高水位只能靠 `ResetRootDisk` 清零。
