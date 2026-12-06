# 运维与排障

## 日常检查

```bash
kubectl -n devbox-system get deploy,pods
kubectl get devbox -A -o wide
kubectl get devboxcommit,devboxoperation -A
kubectl get imageprewarm
kubectl describe devbox <name>            # 事件、Conditions、stopReason
kubectl logs -n devbox-system deploy/devbox-controller-manager -f
```

关键可观测字段：`status.phase` / `startingStep`（启动卡在哪个阶段）、`status.message`、`status.imageCacheState`、`AccessReady`、`Preempted`、`RetentionExpiring`、`DevBoxCommit.status.message`、`ImagePrewarm.status.{desired,warmed,inProgress,failed}Nodes`。

常见 Event：`Preempted`、`IdleShutdown`、`ShutdownRetentionExpiring`、`Released`、`LargeModelCache`、`ImageResolutionFailed`。

## 容量、存储与安全

- **根盘扩容**：在线扩容依赖 StorageClass `allowVolumeExpansion: true`；缩容不被允许。
- **停机回收**：到期前确认 `voltrash` 回收站是否已部署；`retention.reclaim: delete` 会直接删除卷。
- **清空根盘**：`ResetRootDisk` 会清空整个根盘，包括 `/workspace`，通过 `spec.volumes` 挂载的共享 PVC 不受影响。
- **推送凭证**：只应存在于 `<project>-build` 或项目命名空间；构建结束临时副本 `<commit>-registry` 会自动删除。
- **HostKey 轮换**：删除 `<name>-hostkey` Secret 会轮换 SSH HostKey，客户端需要清理 `known_hosts`。
- **容器权限**：`overlay-nri` 切根后业务进程与 SSH 会话无 `CAP_SYS_ADMIN`；不要在容器内依赖 `mount`。

## 常见问题排查

**修改 `spec.image` 被拒绝**
根盘已绑定 `status.activeImageDigest`。保留环境切换底座：关机后创建 `rebaseDevBox: true` 的离线 `DevBoxCommit`；只换底座不要旧改动：`DevBoxOperation` `type: Rebase`（可选 `targetImage`）；连根盘也不要：关机后 `type: ResetRootDisk`，再改 `spec.image` 开机。

**`ResetRootDisk` 失败，`DevBoxNotStopped`**
只允许在 `Stopped` / `Failed` 阶段执行。先关机，等 `status.phase` 变为 `Stopped` 后新建一个操作对象（spec 不可变，失败对象不会重试）。

**Pod 很快 `Failed`，`the devbox command exited successfully`**
镜像的 `spec.command` 是短命令，DevBox 需要一个前台常驻 PID 1。移除短命令或改为长驻进程（如 `sleep infinity`）。

**`DevBoxCommit` 一直 `Pending`**
(a) 同一 DevBox 已有更早的提交在执行；(b) `OfflineOnly` 但 DevBox 未关机；(c) 根盘 StorageClass 没有映射 `VolumeSnapshotClass`，等待停机后离线提交。`kubectl describe devboxcommit` 查看 `status.message`。

**在线提交 `FreezeUnsupported`**
`consistency: Freeze` 要求根盘 CSI 驱动位于 `--freeze-csi-drivers`（如 `loop.csi.scclabs.dev`）；普通块存储请使用 `Sync` 或 `OfflineOnly`。

**重新开机卡在 `Starting`**
常见于 RWO 卷尚未 detach（节点被突然回收、或离线 Commit Job 仍持有 PVC）。确认旧 Pod / Job 已结束，必要时等待卷强制 detach。

**`RootDiskStorageClassRequired`**
未设置 `--default-root-disk-storage-class`，且 DevBox 未写 `spec.rootDisk.storageClassName`。Operator 不会回退到集群默认 StorageClass。

**SSH / SFTP 连不上**
确认 `access.ssh.authorizedKeys` 非空、Pod 为 `Running`；未配置网关时用 `port-forward svc/<name> 2222:22`。HostKey 轮换后客户端需清理 `known_hosts`。内置 SSH 服务已原生集成纯 Go SFTP 子系统与本地端口转发（`ssh -L`，仅限回环），开箱兼容现代 `scp` / `sftp` 与 VS Code / Cursor / JetBrains 文件传输，根盘 100% 写满时仍可登录删文件自救。

**`import torch` 很慢或首次启动很久**
查看 `status.imageCacheState`：`ColdPulling` 说明节点无缓存。确认 `stickyNodeAffinity` 开启、节点 containerd 保留压缩层（`discard_unpacked_layers = false`）、`ImagePrewarm` 已覆盖常用底座、镜像体积达到阈值时 `prepull` 生效。

**集群没有块存储 CSI**
部署 `scclabs/loop-csi`，使用它的 StorageClass，并把对应 `VolumeSnapshotClass` 加入 `defaults.snapshotClassByStorageClass`，见 [架构与持久化](./architecture.md#共享存储根盘)。
