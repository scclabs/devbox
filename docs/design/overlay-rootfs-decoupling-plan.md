# DevBox 无特权化演进与独立 `overlay-nri` 落地方案（极简定稿版）

> **状态：待实施（Finalized Minimalist Plan）**
> **涉及仓库**：`scclabs/overlay-nri`（新建独立通用 NRI 仓库，约 350 行无状态核心代码）、`scclabs/devbox`（本仓库，零特权控制面，净删约 2,000 行旧特权代码）、`scclabs/loop-csi`（本地快照冻结约 25 行增强）
> **节点门槛**：Linux 内核 `≥ 5.11`（Ubuntu 22.04 / Rocky 9 默认内核开箱即用）+ `containerd` 开启 NRI Socket

---

## 1. 背景痛点与仓库解耦边界

### 1.1 现行架构（v0.7.x）的核心安全与维护痛点

1. **`pods/exec` 通道存在无 0day 直接宿主机逃逸风险（高危）**：主容器持有宿主机初始命名空间的 `CAP_SYS_ADMIN`、`CAP_MKNOD`（[`internal/controller/devbox_pod.go:397-408`](../../internal/controller/devbox_pod.go)），Pod 级 Seccomp 设为 `Unconfined`（[`internal/controller/devbox_pod.go:281-284`](../../internal/controller/devbox_pod.go)）。一旦外层项目角色或 Web 终端向租户开放 `pods/exec`（[`charts/devbox/templates/member-roles.yaml:3-6`](../../charts/devbox/templates/member-roles.yaml)），派生进程将绕过 `--exec-trimmed` 直持初始命名空间 `CAP_SYS_ADMIN` + `Unconfined`，在无强制容器 LSM 的节点上可直接通过重挂载 `/proc/sys`、挂载 `binfmt_misc`/`tracefs` 或操作 cgroup 逃逸至宿主机 root。
2. **`SeccompProfile: Unconfined` 敞开宿主机内核攻击面（中高危）**：为放行容器内 `pivot_root` 而对全 Pod 关闭 Seccomp（[`internal/controller/devbox_pod.go:252-258`](../../internal/controller/devbox_pod.go)），使普通 SSH 会话也可直接调用 `unshare(CLONE_NEWUSER)`、`io_uring_*`、`bpf`、`userfaultfd` 等高危系统调用。
3. **环境变量与控制面污点容忍未收口（中高危）**：`spec.env` 仅拦截了 `DEVBOX_*`（[`api/v1alpha1/devbox_types.go:150`](../../api/v1alpha1/devbox_types.go)），未拦截 `NVIDIA_*`（可致跨卡越权）与 `LD_*`；`spec.tolerations` 未拦截 `control-plane` 污点（[`internal/controller/devbox_pod.go:264`](../../internal/controller/devbox_pod.go)）。
4. **容器内切根包袱沉重**：重启迁移子挂载存在跟随用户 `upper/` 符号链接的隐患（[`internal/initroot/setup_linux.go:108-148`](../../internal/initroot/setup_linux.go)），且为扫描 `trusted.overlay.opaque` 与远程 `FIFREEZE` 维护了近 2,000 行复杂的跨进程 fd 与流式冻结代码。

### 1.2 独立仓库职责切分（对齐 `scclabs/loop-csi` 模式）

| 仓库 | 定位 | 交付物与权限边界 |
| --- | --- | --- |
| **`scclabs/overlay-nri`**（新建独立通用仓） | Kubernetes 通用无特权容器全系统根盘持久化 NRI 插件（任意 `StatefulSet` / Notebook / Agent 沙箱只需 1 行注解即可接入） | 单一静态二进制 `overlay-nri`（NRI 守护 + `--oci-hook` 自举，仅实现 `CreateContainer` 一个无状态函数）+ 独立 Helm Chart。**零监听端口、零 TLS 证书、零 K8s API 权限**，由集群管理员统一部署于 `kube-system` |
| **`scclabs/devbox`**（本仓库） | 面向 ML 平台的开发机生命周期控制面与流式镜像固化 | 保持 `devbox`、`devbox-init`、`devbox-commit` 三个镜像；**全仓组件零宿主机特权、无 DaemonSet**，所有工作负载 Pod 统一运行于 `SeccompProfile: RuntimeDefault` 且不含 `CAP_SYS_ADMIN` / `CAP_MKNOD` |
| **`scclabs/loop-csi`**（既有独立仓） | 共享存储稀疏 `disk.img` CSI 驱动 | 在 Node 插件执行本地快照拷贝前后直接完成宿主机 `syncfs` + `FIFREEZE` / `FITHAW` |

> **远期迭代切分**：Kubernetes User Namespaces（`hostUsers: false`，依赖 Linux `≥ 6.3` + NVIDIA 驱动适配）不纳入本期阻塞范围；本期通过宿主机 NRI 挂载剥离 `CAP_SYS_ADMIN`/`CAP_MKNOD` 并恢复 `RuntimeDefault` Seccomp，即可覆盖 100% CPU 与 GPU 开发机。若未来第三方用户也需要独立镜像导出工具，可随时将本仓已对 K8s 零依赖的 `cmd/devbox-commit` + `internal/commit` + `internal/ext4` 平移至通用仓。

---

## 2. 目标架构与全链路时序

### 2.1 容器无特权启动时序（无状态 NRI + OCI `createContainer` Hook）

```text
DevBoxReconciler (scclabs/devbox)
  │ 创建无特权 Pod:
  │  - SeccompProfile: RuntimeDefault
  │  - Capabilities: Drop ALL, Add [CHOWN, DAC_OVERRIDE, FOWNER, FSETID, KILL, NET_BIND_SERVICE, SETGID, SETUID, SYS_CHROOT]
  │    (彻底移除 SYS_ADMIN 与 MKNOD)
  │  - initContainer: 保持既有 devbox-init --install=/run/devbox/devbox-init (兼容 prepull 与 ImagePrewarm 零改动)
  │  - Annotations: overlay.nri.scclabs.dev/mount.devbox = "/mnt/.devbox-rootdisk"
  ▼
kubelet ──► containerd 2.x ──► NRI Socket (/var/run/nri/nri.sock)
                                 │
                                 ▼
                       overlay-nri (kube-system DaemonSet, 无状态单函数 CreateContainer, 零磁盘 I/O < 1ms)
                         1. 解析注解与镜像摘要 (优先 base-image/base-digest 注解, 兼容 containerd 2.0 NRI v0.8):
                            - 从容器 Mounts 列表提取宿主机源路径并移除 /mnt/.devbox-rootdisk (裸盘对容器不可见)
                            - 若带 shm-size-percent 注解，按 Linux.Resources.Memory.Limit 计算页对齐 --shm-bytes
                            - 注入 OCI createContainer Hook: /opt/overlay-nri/bin/overlay-nri --oci-hook ...
                                 │
                                 ▼
                       runc 标准初始化序列:
                         2. prepareRootfs: 挂载镜像 rootfs、CDI 设备、/dev/shm、/run/devbox、SSH Secret、共享 PVC
                         3. Prestart / CreateRuntime Hooks: 兼容 nvidia-container-runtime-hook 注入 GPU 驱动
                         4. CreateContainer Hook (overlay-nri --oci-hook, pivot_root 前在容器 mntns 执行):
                            - openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS) 校验/Rebase .meta/base-image.json，不匹配立即报错中止创建
                            - (可选) 页对齐 remount /dev/shm size=<bytes>；存量旧卷一次性将 trusted.overlay.* 迁移为 user.overlay.*
                            - 非递归只读绑定 <bundle>/rootfs 作为纯净 lowerdir
                            - mount overlay (metacopy=off,index=off,redirect_dir=nofollow,userxattr)
                            - openat2(RESOLVE_IN_ROOT) 替换冲突符号链接并安全 MS_MOVE 全部直接子挂载
                            - MS_MOVE 覆盖 <bundle>/rootfs 并卸载临时目录
                         5. runc 原生执行 pivot_root + finalizeRootfs (/proc/sys 只读与 maskedPaths)
                         6. runc 丢弃 Capabilities + 设置 no_new_privs + 加载 RuntimeDefault Seccomp
                                 │
                                 ▼
                       devbox-init (PID 1, 纯无特权进程):
                         7. Fail-Closed 断言: 若 /proc/self/mountinfo 中仍挂载 /mnt/.devbox-rootdisk 说明 NRI 未生效，立即非 0 退出
                         8. 启动内置公钥 SSH 服务 + 托管业务入口进程 + SIGTERM 时执行无特权 sync(2)
```

### 2.2 容器镜像固化与推送（Commit & Push）数据流

```text
[1. 日常运行落盘]
  无特权容器写入/删除 ──► 宿主机挂载的 userxattr OverlayFS 实时落入 rootdisk PVC upper/:
   ├─ 新增/修改文件: 完整文件落入 upper/ (metacopy=off 保证无 0 字节空壳)
   ├─ 删除底层文件: upper/ 生成 0:0 字符设备或 user.overlay.whiteout
   └─ 替换底层目录: upper/ 目录直接携带非特权可读的 user.overlay.opaque=y (彻底淘汰 opaque-dirs.json 扫描与 generation.json)

[2. DevBoxCommit 切点准备]
   ├─ 停机提交 (OfflinePVC) ─────────────────────────► 直接以 readOnly: true 挂载源 rootdisk PVC
   └─ 在线提交 (OnlineSnapshot):
        ├─ 块存储 (Ceph RBD / VAST Block):
        │    执行无特权 /proc/1/exe --sync (仅 syncfs("/")) ──► CSI VolumeSnapshot ──► 恢复只读克隆 PVC <commit>-ro
        └─ 共享存储稀疏盘 (scclabs/loop-csi):
             loop-csi Node 在 CreateSnapshot 内部本地执行 syncfs + FIFREEZE ──► 稀疏快照/reflink ──► FITHAW

[3. 非特权流式构层与推仓 (0-GPU CPU 节点运行 Job/<commit>-build)]
  devbox-commit (RuntimeDefault, Drop ALL + Add DAC_READ_SEARCH, 只读挂载源卷):
   ├─ 读取 .meta/base-image.json 获取开机锁定的底座 repo@sha256:...
   ├─ DirSource (lgetxattr 直读 user.overlay.*) 或 Ext4Source (用户态解析 disk.img + jbd2 重放) 单遍扫描 upper/
   ├─ 流式转为标准 OCI Tar (.wh.* / .wh..wh..opq) ──► zstd / gzip / zstd:chunked 压缩暂存 /scratch
   └─ 挂载 <commit>-registry 临时凭证，仅拉几 KB 底座 Manifest/Config ──► 64 MiB 分片断点续传推层与 Manifest

[4. Rebase 闭环]
  离线提交启用 rebaseDevBox=true: 写 DevBox.status.pendingRebaseImage + 创建 ImagePrewarm
   ──► 下次开机 Pod 携带 overlay.nri.scclabs.dev/reset.devbox="true"，由 overlay-nri 原子清空旧 upper/ 切换新底座
```

---

## 3. 跨仓库极简契约规范（V1 Contract）

### 3.1 `overlay.nri.scclabs.dev/*` Pod 注解契约（日常仅 1 个必填键）

`<c>` 为目标容器名（DevBox 主容器为 `devbox`）：

| 注解键 | 必填 | 取值示例 | 规范行为 |
| --- | --- | --- | --- |
| `overlay.nri.scclabs.dev/mount.<c>` | **是** | `/mnt/.devbox-rootdisk` | 唯一必填开关：指定承载持久化 `upper/` 的卷在容器内的挂载路径。`overlay-nri` 提取宿主机源路径，随后从容器可见 `Mounts` 中移除该路径 |
| `overlay.nri.scclabs.dev/base-image.<c>` / `base-digest.<c>` | 否（containerd < 2.1 推荐） | `repo@sha256:...` / `sha256:...` | 显式传入底座镜像与摘要（用于 containerd 2.0.x NRI v0.8 未填充 `Container.Image` 的场景；未传入时自动回退至 NRI `Container.Image` 与 CRI `io.kubernetes.cri.image-name`） |
| `overlay.nri.scclabs.dev/reset.<c>` | 否 | `"true"` | 仅在 Rebase / 环境重置时注入：挂载前原子清空 `upper/` 与 `work/`，递增 `rebaseCount` 并锁定新镜像摘要 |
| `overlay.nri.scclabs.dev/shm-size-percent.<c>` | 否 | `"50"`（`1`–`100`） | 仅在内存上限由外部 Mutating Webhook 注入时附加：读取 `container.Linux.Resources.Memory.Limit` 在 OCI hook 中按页对齐 remount `/dev/shm` `size=<bytes>` |

### 3.2 磁盘目录契约与零成本 Fail-Closed 机制

1. **持久化卷目录结构**：仅维护 `<root>/upper/`、`<root>/work/` 与 `<root>/.meta/base-image.json`（含 `imageRef`、`imageDigest`、`createdAt`、`rebaseCount`、`xattrNamespace: "user"`），不再维护 `generation.json` 与运行期 `opaque-dirs.json`。
2. **零额外挂载的 Fail-Closed 检测**：
   - 控制器始终在 `PodSpec` 中将根盘 PVC 挂载至 `/mnt/.devbox-rootdisk`；
   - 若节点 `overlay-nri` 正常工作，`/mnt/.devbox-rootdisk` 已被其从容器挂载表剥离（容器内该路径不存在）；若摘要不匹配或 Hook 挂载失败，`containerd`/`runc` 直接拒绝创建容器；
   - 若某节点漏装或未开启 NRI，kubelet 原始挂载 `/mnt/.devbox-rootdisk` 将原样暴露在容器内，`devbox-init` 启动首步检测到 `os.Stat("/mnt/.devbox-rootdisk") == nil` 立即报错退出（Exit Code `1`），**无需任何自定义印记文件即可 100% 阻断静默写入临时层**。

---

## 4. 不可再减的 4 条物理安全红线

1. **OCI `CreateContainer` Hook 时序不可省**：NRI `ContainerAdjustment` 仅能增删子挂载而不能替换 `/`；必须在 `nvidia-container-runtime` Prestart 注入驱动之后、`runc` 执行 `pivot_root`、`finalizeRootfs` 与加载 `RuntimeDefault` Seccomp 之前，在容器 Mount Namespace 内完成 OverlayFS 组装与子挂载迁移。
2. **`openat2` 防符号链接穿越不可省**：`upper/` 受容器内 `root` 控制，宿主机特权进程 `overlay-nri` 读写 `.meta/`、清空 `upper/` 及迁移子挂载时严禁使用跟随符号链接的路径字符串函数，必须全程使用 `unix.Openat2`（`RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS` 与 `RESOLVE_IN_ROOT | RESOLVE_NO_SYMLINKS`）；遇到 `upper/` 同名恶意符号链接时先 `Unlinkat` 再创建挂载占位符，通过 `/proc/self/fd/<fd>` 执行 `MS_MOVE`。
3. **在线块存储快照前无特权 `--sync` 不可省**：在块存储 CSI 切 `VolumeSnapshot` 前必须通过 `/proc/1/exe --sync` 调用无需特权的 `syncfs("/")` 刷写内核页缓存脏页，防止刚写入未落盘的包文件损坏。
4. **高危环境变量与控制面污点拦截不可省**：CRD CEL 与 Validating Webhook 必须拦截 `spec.env` 中的 `DEVBOX_*`、`NVIDIA_*`、`LD_PRELOAD`、`LD_AUDIT`、`LD_LIBRARY_PATH`，并拒绝 `spec.tolerations` 中空 Key `Exists` 全匹配及 `node-role.kubernetes.io/{control-plane,master}` 容忍。

---

## 5. 分仓库代码改造清单

### 5.1 新建仓库 `scclabs/overlay-nri`（总计约 350 行核心 Go 代码）

- `cmd/overlay-nri/main.go`：单一 `CGO_ENABLED=0` 静态二进制入口：
  - 默认模式：启动时将自身原子安装至宿主机 `/opt/overlay-nri/bin/overlay-nri`，连接 `/var/run/nri/nri.sock` 注册无状态 `CreateContainer` 插件；
  - `--oci-hook` 模式：读取 stdin OCI `HookState` 与命令行/临时参数，完成可选存量 `trusted.*` $\rightarrow$ `user.*` 迁移、`userxattr` OverlayFS 挂载与 `openat2` 子挂载 `MS_MOVE`；
  - `--health-check` 模式：供 DaemonSet 本地探针检查 NRI 连接健康度。
- `charts/overlay-nri/`：最小特权 DaemonSet（`automountServiceAccountToken: false`、`hostNetwork: false`、零端口、零 ClusterRole，仅挂载 `/var/run/nri/nri.sock`、`/opt/overlay-nri/bin` 与 `/var/lib/kubelet/pods`）。

### 5.2 本仓库 `scclabs/devbox` 改造清单

> 严格遵守 [`AGENTS.md`](../../AGENTS.md)：严禁手工修改 `config/crd/bases/*.yaml`、`config/rbac/role.yaml`、`config/webhook/manifests.yaml`、`charts/devbox/crds/*.yaml`、`**/zz_generated.*.go`、`PROJECT`；修改源码后执行 `make manifests generate`。

| 模块 / 路径 | 动作 | 具体内容 |
| --- | --- | --- |
| [`internal/commit/source.go:118-125`](../../internal/commit/source.go) & [`internal/commit/fs_linux.go`](../../internal/commit/fs_linux.go) | 修改 | `DirSource.Opaque()` 与 `DirSource.IsWhiteout()` 增加 `unix.Lgetxattr` 直读 `user.overlay.opaque` 与 0 字节 `user.overlay.whiteout`（约 20 行） |
| [`api/v1alpha1/constants.go`](../../api/v1alpha1/constants.go) | 修改 | 新增 `overlay.nri.scclabs.dev/{mount,reset,shm-size-percent}.devbox` 注解常量 |
| [`api/v1alpha1/devbox_types.go:150,208`](../../api/v1alpha1/devbox_types.go) & [`internal/webhook/v1alpha1/devbox_webhook.go:123-148`](../../internal/webhook/v1alpha1/devbox_webhook.go) | 修改 | `spec.env` CEL + Webhook 禁 `NVIDIA_*` / `LD_*`；`spec.tolerations` 禁空 Key `Exists` 与 `control-plane` / `master` 污点 |
| [`internal/controller/devbox_pod.go:236-525`](../../internal/controller/devbox_pod.go) | 修改 | Pod 注入 `overlay.nri.scclabs.dev/*` 注解；`podSecurityContext` 改为 `SeccompProfileTypeRuntimeDefault`；`mainContainer` 移除 `SYS_ADMIN` 与 `MKNOD`；`devBoxCommand` 仅保留 `--grace-period`、SSH 参数与 `--` 业务命令（`initContainer` 注入机制保持原样不动，零改动兼容 `prepull` 与 `ImagePrewarm`） |
| [`internal/controller/devboxcommit_exec.go`](../../internal/controller/devboxcommit_exec.go) & [`internal/controller/devboxcommit_freeze.go`](../../internal/controller/devboxcommit_freeze.go) | 删减 | `ExecFlusher` 改为调用无特权 `/proc/1/exe --sync`；删除 `ExecFreezer` 远程流式冻结代码 |
| [`cmd/devbox-init/main.go`](../../cmd/devbox-init/main.go) & [`internal/initroot/`](../../internal/initroot/) | 大幅瘦身 | 仅保留 `--install`、`--noop`、`--hold`、`--sync` 与默认 PID 1 监管（首步 `os.Stat("/mnt/.devbox-rootdisk")` Fail-Closed 断言 + 内置 SSH + 僵尸回收/信号转发/停机 `syncfs`）；**净删** `setup_linux.go`（切根挂载）、`opaque_fd_linux.go`、`mountinfo.go`、`shm*.go`、`freeze*.go`、`overlay.go`、`workspace.go` 等约 2,000 行旧特权代码 |
| [`deploy/node-tuning/`](../../deploy/node-tuning/containerd-config.toml) | 修改 | 补充 `containerd-config.toml` NRI 开启配置与 `nvidia-container-runtime` 安全基线说明 |

### 5.3 `scclabs/loop-csi` 配套微调（约 25 行）

在 `loop-csi` 执行在线快照拷贝 `disk.img` 时，若该卷在当前节点处于活跃 loop 挂载状态，在本地拷贝/reflink 前后对宿主机挂载点执行 `unix.Syncfs` + `ioctl(FIFREEZE)` 与 `defer ioctl(FITHAW)`。

---

## 6. 平滑升级与回滚 SOP

1. **节点准备与安装独立 `overlay-nri`**：
   - 确认节点内核 `≥ 5.11`、`/etc/containerd/config.toml` 开启 `[plugins."io.containerd.nri.v1.nri"] disable = false`、GPU 节点配置 `accept-nvidia-visible-devices-envvar-when-unprivileged = false`，且外层项目角色未向普通成员开放 `pods/exec`。
   - 部署 `overlay-nri`（未打注解的存量 Pod 完全旁路不受影响）：
     ```bash
     helm install overlay-nri oci://ghcr.io/scclabs/charts/overlay-nri --namespace kube-system --version <v0.1.0>
     kubectl -n kube-system rollout status ds/overlay-nri
     ```
2. **升级 `devbox` Operator**：
   ```bash
   kubectl apply -f config/crd/bases/
   helm upgrade devbox oci://ghcr.io/scclabs/charts/devbox --namespace devbox-system --reuse-values --version <v0.8.0>
   ```
   - 因 [`specHash`](../../internal/controller/devbox_lifecycle.go) 未变，**所有正在运行的 GPU / CPU DevBox Pod 零中断继续运行**；新建或重启的 Pod 自动进入无特权 `RuntimeDefault` 模式。
3. **一键回滚**：遇任何异常直接执行 `helm rollback devbox -n devbox-system` 即可秒级回退控制器版本。

---

## 7. 实施里程碑与自动化验收矩阵

### 7.1 三步实施里程碑

| 里程碑 | 仓库 | 核心产出与门槛 |
| --- | --- | --- |
| **M1：`overlay-nri` 独立仓交付** | `scclabs/overlay-nri` | 完成 ~350 行无状态 `CreateContainer` + `--oci-hook` 实现、单测与 Chart，发布 `ghcr.io/scclabs/overlay-nri:v0.1.0`（`loop-csi` 本地快照自冻结可并行推进） |
| **M2：`devbox` 瘦身与无特权切换** | `scclabs/devbox` | 完成 `spec.env`/`spec.tolerations` 准入拦截、`DirSource` 直读 `user.overlay.*`、`devbox-init` 瘦身与 `devbox_pod.go` 无特权切换；`make manifests generate fmt vet && make test && make lint && make helm-lint` 全绿 |
| **M3：Kind E2E 全链路安全回归** | `scclabs/devbox` | `make test-e2e` 在专用 Kind 集群部署 `overlay-nri` + `devbox`，跑通下方 AC-1 ~ AC-7 全部自动化断言并更新 [`README.md`](../../README.md) |

### 7.2 端到端防逃逸与功能验收矩阵

| 编号 | 验收项 | 自动化测试断言 |
| --- | --- | --- |
| **AC-1** | **零高危 Capability** | 经内置 SSH 与 `kubectl exec` 读取 `/proc/1/status` 与 `/proc/self/status`：断言 `CapEff`、`CapPrm`、`CapBnd` 均不含 `CAP_SYS_ADMIN` 与 `CAP_MKNOD`，且 `NoNewPrivs == 1` |
| **AC-2** | **Seccomp 强制拦截** | 断言 `/proc/1/status` 与会话进程 `Seccomp == 2`；调用 `mount(2)`、`pivot_root(2)`、`io_uring_setup(2)`、`bpf(2)` 均返回 `EPERM` |
| **AC-3** | **裸盘彻底隐藏** | 断言容器内 `/proc/self/mountinfo` 不含 `/mnt/.devbox-rootdisk`，且 `/proc/1/fd/*` 无任何指向底层裸 `upper/` 或 `.meta/` 的句柄 |
| **AC-4** | **Fail-Closed 断路保护** | 暂停节点 `overlay-nri` 后创建 DevBox Pod，断言 `devbox-init` 检测到未消费的 `/mnt/.devbox-rootdisk` 立即非 0 退出报错，绝不静默写入临时容器层 |
| **AC-5** | **符号链接抗穿越** | 在容器内将 `/etc/hosts`、`/dev/shm` 等路径替换为指向敏感目录的符号链接后执行 `DevBoxOperation(Restart)`，断言重启正常且宿主机与卷外目录零污染 |
| **AC-6** | **高危入参准入拦截** | 提交含 `NVIDIA_VISIBLE_DEVICES=all`、`LD_PRELOAD=/x.so` 或 `control-plane` 污点容忍的 `DevBox` CR，断言被 CRD CEL 与 Webhook 立即拒绝 |
| **AC-7** | **持久化、Commit 与 Rebase 闭环** | 无特权容器内执行包安装、删除底座文件、删除并重建底座目录（生成 `user.overlay.opaque`），完成在线快照 Commit 与停机 `rebaseDevBox: true` Commit，拉起新镜像验证新增、`.wh.*` 删除与 `.wh..wh..opq` 目录替换 100% 准确还原 |
