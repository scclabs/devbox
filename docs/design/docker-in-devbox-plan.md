# DevBox 内置 Docker（PSA Baseline + `docker-broker` 平级沙箱）极简落地方案

> **状态：已落地实施并通过开发集群端到端验证（`scclabs/docker-broker` `v0.1.9` + `scclabs/devbox`）**
> **涉及仓库**：`scclabs/docker-broker`（新建独立通用仓，约 350 行核心 Go 代码 + 独立 DaemonSet Chart）、`scclabs/devbox`（本仓库，零新增镜像，仅约 60 行声明与自举代码）
> **前置门槛**：**零新增节点门槛**——直接复用现有 `scclabs/overlay-nri` 节点环境（Linux 内核 `≥ 5.11` + `containerd 2.x` 开启 NRI Socket），无需启用 K8s UserNS、无需安装 Sysbox/Kata/gVisor、无需调整 GPU Operator 或存储服务端配置

---

## 1. 第一性原理与极简化设计边界

### 1.1 为什么放弃“容器内嵌套（Sysbox / UserNS / Kata）”？

传统容器内套容器（Depth = 2）在 **PSA `baseline`** + **GPU** + **企业级 NFS / GPFS** 三重约束下存在结构性冲突：
- 启用 K8s UserNS（`hostUsers: false` + Sysbox / Rootless）会触发 `containerd` 对所有卷强制调用 `MOUNT_ATTR_IDMAP`，而 Linux 内核 `nfs` 与 IBM `gpfs`（`mmfs`）不支持 `idmap`，导致挂载报错或跨重启高 UID 权限漂移；同时节点需升级 `≥ 6.5` 内核、切换 `cdi-cri`，且内部 `/var/lib/docker` 无法复用宿主机已缓存的 30GB 基础镜像。
- 启用微虚机（Kata）需将物理 GPU 解绑为 `vfio-pci` 拆分独占节点池，破坏 `nvidia.com/gpu` 混部与 DCGM 监控。
- 直接在 `runc` 容器内跑特权 `dockerd` 则违反 PSA `baseline` 并存在宿主机 `root` 逃逸漏洞。

**第一性原理破局（变“二级嵌套”为“同沙箱平级”）**：
用户在开发机内执行 `docker` 命令，本质是通过 `/var/run/docker.sock` 请求启动隔离的 OCI 进程树。开发机本身是宿主机 `containerd` 上的第 1 层无特权容器；用户 `docker run` 创建的子容器同样可以作为宿主机 `containerd` 上的 **第 1 层无特权平级容器（Depth = 1）** 运行——只要由宿主机侧轻量守护进程 `docker-broker` 将每个 Pod 专属的官方 `dockerd` 关进**该 DevBox Pod 自身的网络命名空间与 Pod Cgroup**，并通过 **HTTP 单接口重写代理 + `devbox-runc` 包装器** 双重锁死路径、GPU 白名单与无特权安全基线。

### 1.2 七项极简化裁剪（代码规模压缩 80%）

| 裁剪项 | 传统复杂做法 | 本方案极简做法 |
| --- | --- | --- |
| **1. 不重写 Docker Engine API** | 自研 ~2,000 行 REST API 到 `containerd` 转换层与嵌入式 BuildKit | **直接托管官方静态 `dockerd`**：外层仅包 ~130 行 `httputil.ReverseProxy`（95% 接口零解析字节流透传，仅改写 `POST /containers/create`），`build`/`buildx`/`compose`/`commit`/`exec`/`logs` 100% 原装兼容 |
| **2. 零 UserNS / 零 NFS 适配改造** | 开启 `hostUsers: false`，改造 `overlay-nri` idmap 并处理 NFS/GPFS UID 漂移 | **全程保持 `hostUsers: true`**：`overlay-nri` **0 行改动**，VAST NFS、GPFS、CephFS、块盘与 `/workspace` 根盘 100% 原生线速直通，属主始终为 `0:0` |
| **3. 复用宿主机 30GB 镜像缓存** | 在 `/var/lib/docker` 二次下载解压几十 GB 基础镜像，维护独立数据盘 PVC | 开启 Docker 原生 `--feature containerd-snapshotter=true` 挂接宿主机 `containerd`（隔离在 `devbox-<pod-uid>` 命名空间，配合节点 `discard_unpacked_layers = false`），宿主机已缓存的大镜像压缩层 **免网络重下秒级复用** |
| **4. 单一挂载注入，零镜像与 `/usr` 侵入** | 新增 `Dockerfile.docker` / InitContainer，或多路挂载至 `/usr/local/...` 在根盘留下占位目录 | 构建静态 `docker` CLI 时通过 `-ldflags` 将默认系统插件目录指向 `/run/devbox-docker/cli-plugins`，连同 `docker.sock` 与 `bin/docker` 收拢为 **唯一 1 个 NRI 挂载 `/run/devbox-docker`**，本仓保持既有 3 个镜像不变且零触碰 `/usr` |
| **5. 免改主容器安全上下文与 GPU 配置** | 调整 Capabilities、Seccomp 或要求集群 GPU Operator 切换 `cdi-cri` | **DevBox Pod 安全上下文 100% 不变**（纯正 PSA `baseline` + `RuntimeDefault`）；直接从运行期主容器挂载表快照提取 GPU 白名单，`--gpus all` 开箱即用 |
| **6. 磁盘超限不杀开发机** | `emptyDir.sizeLimit` 超限触发 Kubelet 驱逐整 Pod，中断训练与 SSH | Broker 按 `devbox-<pod-uid>` 统计快照与数据目录用量，超限仅对写接口返回 `507 Insufficient Storage`，开发机主进程毫发无损 |
| **7. DaemonSet 热升级不断连** | 类似 `sysbox-fs` FUSE 守护进程重启会导致运行中容器 `/proc` 断连 | NRI 挂载宿主机父目录 `/run/devbox-docker/<pod-uid>/sock`；`docker-broker` 升级重启时原地重建 `docker.sock` 并重连存量 `dockerd`，运行中开发机零感知 |

### 1.3 独立仓库职责切分（对齐 `scclabs/overlay-nri` 模式）

| 仓库 | 定位 | 交付物与权限边界 |
| --- | --- | --- |
| **`scclabs/docker-broker`**（新建独立通用仓） | Kubernetes 无特权 Pod 按需提供受限 Docker 引擎的通用 NRI 守护组件（任意 Pod 加 1 行注解即可接入） | 静态二进制 `docker-broker` + `devbox-runc` + 官方静态 `dockerd`/`docker`/`buildx`/`compose` 打包为单一 DaemonSet 镜像。**零监听 TCP 端口、零 TLS 证书、零 K8s API 权限**，部署于 `kube-system` |
| **`scclabs/overlay-nri`**（既有独立仓） | 无特权容器根盘 OverlayFS 持久化 NRI 插件 | **0 行改动** |
| **`scclabs/devbox`**（本仓库） | 开发机生命周期控制面与镜像固化 | CRD 新增 `spec.docker.enabled` 开关，注入注解与 `DOCKER_HOST` / `PATH` 守卫，净增约 60 行代码 |

---

## 2. 目标架构与全链路时序

### 2.1 架构拓扑与进程命名空间关系

```text
┌─────────────────────────────── GPU 计算节点 (hostUsers: true) ───────────────────────────────┐
│                                                                                              │
│  ┌────────────────────────── Kubepods Pod Cgroup (CPU / Mem / PIDs 共享总额上限) ─────────┐  │
│  │  DevBox Pod Network Namespace (eth0, 自动对齐 MTU, 内含 docker0 网桥与 127.0.0.11 DNS) │  │
│  │                                                                                        │  │
│  │  ┌──────────────────────────────┐          ┌────────────────────────────────────────┐  │  │
│  │  │ DevBox 主容器 (Depth = 1)    │          │ 用户 docker run / build 子容器         │  │  │
│  │  │ - PSA baseline / RuntimeDef  │          │ (Depth = 1 平级容器，经 devbox-runc)   │  │  │
│  │  │ - 原生挂载 GPFS / NFS / 根盘 │          │ - 强制 RuntimeDefault Seccomp          │  │  │
│  │  │ - 持有分配的 GPU (如卡 #3)   │          │ - 强制剥离 SYS_ADMIN / NET_ADMIN       │  │  │
│  │  │                              │          │ - 仅允许绑定 DevBox 根内路径与卡 #3    │  │  │
│  │  │  docker CLI / Python SDK     │          └────────────────────▲───────────────────┘  │  │
│  │  │  /run/devbox-docker/         │                               │                      │  │
│  │  │    └─ docker.sock ───────────┼──┐                            │                      │  │
│  │  └──────────────────────────────┘  │                            │                      │  │
│  │                                    ▼                            │                      │  │
│  │  ┌──────────────────────────────────────────────────────────────┼───────────────────┐  │  │
│  │  │ 受管 Per-Pod dockerd (运行于宿主 PID NS + 私有 MountNS + Pod NetNS + Pod Cgroup) │  │  │
│  │  │  --containerd=/run/containerd/containerd.sock                                    │  │  │
│  │  │  --containerd-namespace=devbox-<pod-uid>  --feature containerd-snapshotter=true  │  │  │
│  │  │  --default-runtime=devbox-runc            --cgroup-parent=<podCgroup>/docker     │  │  │
│  │  └─────────────────────────────────▲────────────────────────────┼───────────────────┘  │  │
│  └────────────────────────────────────┼────────────────────────────┼──────────────────────┘  │
│                                       │ (daemon.sock)              │                         │
│  ┌────────────────────────────────────┴────────────────────────────┴──────────────────────┐  │
│  │  docker-broker (kube-system DaemonSet)                                                 │  │
│  │   - NRI CreateContainer/StartContainer/RemovePodSandbox 生命周期编排                   │  │
│  │   - Per-Pod HTTP 反向代理 (重写 POST /containers/create，执行存储配额检查)             │  │
│  └────────────────────────────────────┬───────────────────────────────────────────────────┘  │
│                                       ▼                                                      │
│  宿主机 containerd 2.x (共享 Content Store Blobs) ──► devbox-runc ──► /usr/bin/runc          │
└──────────────────────────────────────────────────────────────────────────────────────────────┘
```

### 2.2 启动、运行与销毁全链路时序

1. **Pod 创建（100% 原生通过 PSA `baseline`）**：
   `DevBoxReconciler` 检测到 `spec.docker.enabled: true`：
   - Pod 安全上下文、容器 Capabilities、`RuntimeClass`（有 GPU 时为 `"nvidia"`，无 GPU 时为空）与普通 DevBox **完全一致**；
   - 注入注解 `docker.nri.scclabs.dev/mount.devbox: "/run/devbox-docker"` 与 `docker.nri.scclabs.dev/storage-limit.devbox: "50Gi"`，`devbox-init` 启动参数追加 `--docker`（无需控制器手工拼写环境变量，避免覆盖基础镜像自带 `PATH`）。
2. **NRI `CreateContainer` 单点预挂载与环境变量原位增强（消除启动竞态与 SSH `PATH` 盲区）**：
   `docker-broker` 拦截目标容器：
   - 创建宿主机专属目录 `/run/devbox-docker/<pod-uid>/guest`（内含只读软链/绑定至宿主机 `/opt/docker-broker/client/{bin,cli-plugins}`）与 `/run/devbox-docker/<pod-uid>/binds`（`0700`），**立即绑定监听** `guest/docker.sock`（后端 `dockerd` 就绪前挂起早期连接，杜绝 `spec.command` 首秒调用 `docker` 失败）；
   - 通过 NRI `ContainerAdjustment` 执行两项无侵入注入：
     1. **单一挂载**：将 `/run/devbox-docker/<pod-uid>/guest` $\rightarrow$ `/run/devbox-docker`（`rw,nosuid,nodev`）挂载入容器（由 `overlay-nri --oci-hook` 自动迁入 `merged` 根下，零触碰 `/usr` 目录）；
     2. **原位环境注入**：读取镜像合并后的 `container.Env["PATH"]` 前置拼接 `/run/devbox-docker/bin:`，并注入 `DOCKER_HOST=unix:///run/devbox-docker/docker.sock`——确保主入口、内置 SSH 交互/非登录 `exec` 会话（[`internal/sshhost/server.go:328-339`](../../internal/sshhost/server.go) 继承 `os.Environ()` 不读 `/etc/profile`）及 `kubectl exec` 全部开箱即用。
3. **NRI `StartContainer` 拉起与 DaemonSet 脱钩的专属 `dockerd`**：
   - 获取主容器宿主机 `devboxPid` 与 `podCgroup`；
   - 扫描 `/proc/<devboxPid>/root/dev/nvidia*` 与 `/proc/<devboxPid>/mountinfo` 锁定该 Pod 的 **GPU 设备节点与宿主机驱动库只读挂载白名单**；
   - **MountNS 脱钩与 CoreDNS 继承**：从 **宿主机 `/proc/1/ns/mnt` 派生私有从属挂载命名空间（`CLONE_NEWNS` + `MS_SLAVE|MS_REC`）**（彻底脱离 `docker-broker` DaemonSet 自身容器 rootfs，保证 DaemonSet 滚动升级销毁旧 Pod 时不中断存量 `dockerd`），并将 `/proc/<devboxPid>/root/etc/resolv.conf` 绑定覆盖至该私有命名空间的 `/etc/resolv.conf`（使 `docker pull` 内网域名、BuildKit `RUN` 与子容器 `127.0.0.11` DNS 自动继承 Pod CoreDNS，避免误读宿主机 `127.0.0.53`）；
   - **Cgroup v2 叶子隔离与防 SSRF**：读取 Pod `eth0` MTU，在 **宿主机 PID NS + 上述私有 MountNS + `<devboxPid>` 的 NetNS + 独立叶子节点 `<podCgroup>/docker-daemon` Cgroup**（与子容器子树 `<podCgroup>/docker/<cid>` 同级分离，规避 cgroup v2 `no internal processes` `EBUSY`）中启动 `/opt/docker-broker/bin/dockerd`（进程内经 Pod NetNS 拉取镜像，天然受 K8s NetworkPolicy 管控并阻断访问宿主机回环/云 IMDS 的 SSRF；`PATH` 首置 `/opt/docker-broker/shim-bin` 使 BuildKit 的 `runc`/`buildkit-runc` 同样指向 `devbox-runc`）；
   - `daemon.sock` 就绪后放行 `guest/docker.sock` 上的代理请求。
4. **`devbox-init --docker` 容器内极简自举**：
   - Fail-Closed 断言：确认 `/run/devbox-docker/docker.sock` 存在（若节点未部署 `docker-broker` 立即非 0 退出报错）；
   - 幂等写入带存在性守卫的 `/etc/profile.d/zz-devbox-docker.sh`（兜底用户手动执行 `su -` / `bash -l` 重置 `PATH` 的场景），并在 `/var/run/docker.sock` 未被占用时软链至 `/run/devbox-docker/docker.sock` 以兼容忽略 `DOCKER_HOST` 的旧版 SDK。
5. **停机与强绑定回收（NRI `StopPodSandbox` / `RemovePodSandbox`）**：
   - 关机时向受管 `dockerd` 发送 `SIGTERM`（`shutdown-timeout=10s` 停止全部子容器）；
   - 卸载 `/run/devbox-docker/<pod-uid>` 暂存挂载树，清理 `containerd` 命名空间 `devbox-<pod-uid>` 下的容器、镜像、快照与租约，删除 `/var/lib/devbox-docker/<pod-uid>`。

---

## 3. 核心安全与隔离机制（双层纵深防御 TCB）

### 3.1 第一层：Per-Pod HTTP 反向代理（~130 行 Go）

代理绑定单 Pod 身份闭包，95% 端点经 `httputil.ReverseProxy` 原样流式转发至该 Pod 的 `daemon.sock`，仅执行三项拦截：

1. **管理面与配额拦截**：
   - 直接以 `403 Forbidden` 拒绝 `/plugins*`、`/swarm*`、`/nodes*`、`/services*`；
   - 对 `POST /images/create`、`/images/load`、`/build`、`/containers/create`、`/commit` 检查 `devbox-<pod-uid>` 快照与数据目录总用量：超 `storage-limit` 时返回 `507 Insufficient Storage` 提示执行 `docker system prune`，绝不触发整 Pod 驱逐。
2. **`POST /containers/create` 路径监禁重写与暂存挂载引用计数回收（`openat2`）**：
   - 解析 `HostConfig.Binds` 与 `HostConfig.Mounts` 中的每个 bind 挂载源 `/src`：拒绝 `/proc`、`/sys`、`/dev`、`/run/devbox*`；
   - 打开 `rootFD = open("/proc/<devboxPid>/root", O_PATH|O_DIRECTORY)`，调用 `unix.Openat2(rootFD, relSrc, &OpenHow{Flags: O_PATH|O_CLOEXEC, Resolve: RESOLVE_IN_ROOT})`（源目录不存在时在 `RESOLVE_IN_ROOT` 下逐级创建）；
   - 按规范化源路径哈希去重，将 `/proc/self/fd/<srcFD>` `MS_BIND|MS_REC` 至 `/run/devbox-docker/<pod-uid>/binds/<sha256>`（维护活跃容器引用计数，容器删除/退出归零时即时 `umount -l`，防止高频启停数千沙箱容器膨胀宿主机挂载表），并将请求 JSON 中的源路径改写为该暂存路径——**GPFS、VAST NFS、CephFS 与 `/workspace` 根盘均以宿主机原生内核挂载点零损耗直通，同时一切符号链接与 `..` 穿越均被内核锁死在当前 DevBox 根内**。
3. **`--gpus` 与 `host` 命名空间重写**：
   - 若 `HostConfig.DeviceRequests` 请求 GPU：清空 `DeviceRequests`，按请求序号或 `all` 从该 Pod 快照白名单填入 `HostConfig.Devices` 与只读驱动库 `HostConfig.Binds`；
   - 清洗掉 `Privileged`、`SecurityOpt`、`Devices`（客户端传入项）、`CgroupParent`。

### 3.2 第二层：`devbox-runc` 强制降权包装器（~80 行静态 Go，物理兜底）

无论是 `docker run`（经 `containerd-shim-runc-v2` 调用 `--default-runtime=devbox-runc`）还是 `docker build`（BuildKit OCI worker 经 `PATH` 调用 `runc`/`buildkit-runc` 软链），在 `create` 阶段 `execve("/usr/bin/runc")` 前，均由 `devbox-runc` 读取当前 Pod 策略元数据文件并强制改写 `config.json`：

1. **致命暗坑封堵（重定向缺省命名空间）**：`containerd-shim-runc-v2` 运行在宿主机根命名空间；当用户指定 `--net=host`、`--ipc=host`、`--pid=host`、`--uts=host` 时，`dockerd` 生成的 `config.json` 会省略对应 `linux.namespaces` 条目，若直接交给 `runc` 将继承**宿主机命名空间**！`devbox-runc` 检测到缺少 `network`/`ipc`/`pid`/`uts` 命名空间（或指向 `/proc/1/ns/*`）时，**无条件覆写为 `/proc/<devboxPid>/ns/{net,ipc,pid,uts}`**（即永远以当前 DevBox 为“host”）。
2. **锁定 PSA `baseline` 能力与 Seccomp**：强制 `process.noNewPrivileges = true`；`process.capabilities` 与 `[CHOWN, DAC_OVERRIDE, FOWNER, FSETID, KILL, NET_BIND_SERVICE, SETGID, SETUID, SYS_CHROOT]` 求交集（**彻底剥离 `CAP_SYS_ADMIN`、`CAP_NET_ADMIN`、`CAP_MKNOD`**）；强制注入 `RuntimeDefault` Seccomp 规则并确保 `/proc/sys` 只读与标准 `maskedPaths` 完整存在。
3. **锁死 Cgroup 与设备边界**：强制 `linux.cgroupsPath` 位于 `<podCgroup>/docker/` 子树下（使用 `cgroupfs` 驱动直写子目录，不触碰宿主机 systemd D-Bus）；校验 `linux.devices` 仅含标准基础伪设备与该 Pod 白名单内的 GPU 主次设备号。

---

## 4. 跨仓库契约与改造清单

### 4.1 `docker.nri.scclabs.dev/*` Pod 注解契约（V1）

`<c>` 为目标容器名（DevBox 主容器为 `devbox`）：

| 注解键 | 必填 | 取值示例 | 规范行为 |
| --- | --- | --- | --- |
| `docker.nri.scclabs.dev/mount.<c>` | **是** | `/run/devbox-docker` | 唯一必填开关：为该容器拉起受管 `dockerd` 并将专属 `sock/` 目录及静态客户端挂载入容器 |
| `docker.nri.scclabs.dev/storage-limit.<c>` | 否 | `"50Gi"` | 单实例 Docker 可写层、导入镜像与卷数据配额上限（未传时使用 `docker-broker` 默认值 `50Gi`） |

### 4.2 新建仓库 `scclabs/docker-broker`（总计约 350 行核心 Go 代码）

- `cmd/docker-broker/main.go`：启动时将 `dockerd`、`devbox-runc` 与静态客户端原子安装至宿主机 `/opt/docker-broker/`，扫描 `/run/devbox-docker/*/state.json` 恢复存量代理监听，注册 NRI 插件（序号 `20-docker-broker`，位于 `10-overlay-nri` 之后），在宿主机 `/proc/1/ns/mnt` 派生的私有从属 MountNS 中管理 Per-Pod `dockerd`（配日志轮转 `max-size=50m, max-file=3` 与 Pod `resolv.conf` 继承）及 HTTP 重写代理。
- `cmd/devbox-runc/main.go`：读取 `/run/devbox-docker/<pod-uid>/policy.json`（经 `CONTAINERD_NAMESPACE` 或 `DEVBOX_POD_UID` 环境变量定位），在 `create` 子命令原地清洗 `bundle/config.json` 后 `unix.Exec("/usr/bin/runc", ...)`。
- `Dockerfile`：多阶段提取官方静态 `dockerd`、`docker/buildx`、`docker/compose`，并以 `-ldflags="-X github.com/docker/cli/cli-plugins/manager.defaultSystemPluginDirs=/run/devbox-docker/cli-plugins"` 编译静态 `docker` CLI，连同 `docker-broker`、`devbox-runc` 封装进最小镜像。
- `charts/docker-broker/`：`kube-system` DaemonSet（`automountServiceAccountToken: false`、`hostNetwork: false`、`hostPID: true` 供读取 `<devboxPid>` 命名空间与宿主 `/proc/1/ns/mnt`、零 ClusterRole，仅挂载 `/var/run/nri/nri.sock`、`/run/containerd/containerd.sock`、`/sys/fs/cgroup`、`/opt/docker-broker`、`/run/devbox-docker`、`/var/lib/devbox-docker`）。

### 4.3 本仓库 `scclabs/devbox` 改造清单（约 50 行代码）

> 严格遵守 [`AGENTS.md`](../../AGENTS.md)：修改 `*_types.go` 后执行 `make manifests generate`，严禁手工编辑自动生成文件。

| 模块 / 文件 | 动作 | 改造内容 |
| --- | --- | --- |
| [`api/v1alpha1/constants.go`](../../api/v1alpha1/constants.go) | 修改 | 新增 `AnnotationDockerMount = "docker.nri.scclabs.dev/mount.devbox"` 与 `AnnotationDockerStorageLimit = "docker.nri.scclabs.dev/storage-limit.devbox"` |
| [`api/v1alpha1/devbox_types.go`](../../api/v1alpha1/devbox_types.go) | 修改 | `DevBoxSpec` 新增 `Docker *DockerSpec`（仅含 `Enabled bool`）；`DevBoxVolume` 禁止遮蔽路径列表仅追加 1 项 `'/run/devbox-docker'` |
| [`internal/controller/config.go`](../../internal/controller/config.go) & [`cmd/main.go`](../../cmd/main.go) | 修改 | 新增 3 个配置项：`--enable-docker`（`bool`，默认 `false`）、`--docker-storage-limit`（默认 `"50Gi"`）、`--docker-node-selector`（`k=v` 可选灰度节点选择器，默认空） |
| [`internal/controller/devbox_lifecycle.go:322-375`](../../internal/controller/devbox_lifecycle.go) | 修改 | `specHash` 载荷增加 `Docker bool \`json:",omitempty"\``（`false` 时哈希完全不变，升级零重启） |
| [`internal/controller/devbox_pod.go`](../../internal/controller/devbox_pod.go) | 修改 | `dockerEnabled(box)` 为真时：① 若 `!cfg.EnableDocker` 则不建 Pod，置 `Ready=False, Reason=DockerDisabled`；② 注入上述 2 个 `docker.nri.scclabs.dev/*` 注解；③ `devBoxCommand` 追加 `--docker`；④ 若配置了 `--docker-node-selector`，合入主 Pod 与 `prepull` 辅助 Pod 的 `nodeSelectors` |
| [`internal/commit/exclude.go:30-43`](../../internal/commit/exclude.go) | 修改 | `defaultExcludeRules` 仅追加 1 项 `"etc/profile.d/zz-devbox-docker.sh"`（`/run/*` 与 `/var/run/*` 已默认排除，且不再触碰 `/usr`） |
| [`cmd/devbox-init/main.go`](../../cmd/devbox-init/main.go) & `internal/initroot/docker.go` | 新增/修改 | 新增 `--docker` 布尔标志：校验 `/run/devbox-docker/docker.sock` 存在（Fail-Closed），写入带守卫的 `/etc/profile.d/zz-devbox-docker.sh` 并按需软链 `/var/run/docker.sock` |
| [`charts/devbox/values.yaml`](../../charts/devbox/values.yaml) & `templates/deployment.yaml` | 修改 | 新增 `docker.enabled`（默认 `false`）、`docker.storageLimit`（`"50Gi"`）、`docker.nodeSelector`（`""`） |
| [`README.md`](../../README.md) | 修改 | 补充内置 Docker 用法、安全边界（子容器同受无特权 `RuntimeDefault` 约束，关机清空未推送本地子镜像）与部署说明 |

---

## 5. 部署、平滑升级与回滚 SOP

### 5.1 节点侧部署 `docker-broker`（支持单节点先行灰度）

1. 确认节点 `/etc/containerd/config.toml` 已按 [`deploy/node-tuning/containerd-config.toml`](../../deploy/node-tuning/containerd-config.toml) 开启 NRI 且配置 `discard_unpacked_layers = false`（保留宿主机 Content Store 中的压缩层 Blob 以供跨命名空间秒级复用）。
2. 灰度阶段可先在目标测试节点打标 `devbox.scclabs.dev/docker-broker=true` 并通过 `nodeSelector` 部署 `docker-broker` DaemonSet（未携带 `docker.nri.scclabs.dev/*` 注解的 Pod 完全旁路不受影响）：
   ```bash
   helm install docker-broker oci://ghcr.io/scclabs/charts/docker-broker \
     --namespace kube-system --version <v0.1.0>
   kubectl -n kube-system rollout status ds/docker-broker
   ```
3. 全量铺开后清空 `--docker-node-selector`，与 `overlay-nri` 同节点覆盖。

### 5.2 升级 `devbox` Operator（存量零中断）

- 伞形 Chart 环境（如 `bz1-dev1` 的 `kp` release）按既有流程应用新 CRD 并更新控制器参数（`--enable-docker=true`）；独立部署环境执行：
  ```bash
  kubectl apply --server-side -f config/crd/bases/
  helm upgrade devbox oci://ghcr.io/scclabs/charts/devbox \
    --namespace devbox-system --reuse-values \
    --set docker.enabled=true
  ```
- 所有存量未开启 `spec.docker.enabled` 的运行中 DevBox 因 `specHash` 不变，**100% 零中断继续运行**。
- **一键回滚**：将 `--enable-docker` 设回 `false`（或单实例设 `spec.docker.enabled: false` 自动重建回普通 Pod，根盘完整保留）。

---

## 6. 实施里程碑与自动化验收矩阵

### 6.1 实施里程碑

| 里程碑 | 仓库 | 交付标准 |
| --- | --- | --- |
| **M1：`docker-broker` 独立仓交付** | `scclabs/docker-broker` | 完成 ~350 行 NRI 编排、HTTP 重写代理与 `devbox-runc` 包装器、防逃逸单测与 Helm Chart，发布 `ghcr.io/scclabs/docker-broker:v0.1.0` |
| **M2：`devbox` 控制面与自举接入** | `scclabs/devbox` | 完成 `spec.docker.enabled`、Pod 注解/环境变量注入、`devbox-init --docker` 及单测；`make manifests generate fmt vet && make test && make lint && make helm-lint` 全绿 |
| **M3：PSA `baseline` 全链路 E2E 验收** | `scclabs/devbox` | 在强制开启 `pod-security.kubernetes.io/enforce=baseline` 的环境跑通下方 AC-1 ~ AC-8 全部自动化断言并更新 [`README.md`](../../README.md) |

### 6.2 自动化验收断言（Acceptance Criteria）

| 编号 | 验收场景 | 通过断言 |
| --- | --- | --- |
| **AC-1** | **PSA `baseline` 零告警准入** | 命名空间开启 `enforce=baseline,warn=baseline`：创建 `spec.docker.enabled: true` 的 DevBox 零告警直接 `Running`；PodSpec 不含 `hostPath`、`SYS_ADMIN`、`NET_ADMIN` 且 `hostUsers` 保持默认 |
| **AC-2** | **全套命令与缓存秒开** | 在精简镜像 `python:3.12-slim` 内执行 `docker pull`（节点已缓存的基础镜像层零网络重下秒级完成）、`docker run`、`docker build`、`docker commit`、`docker save`、`docker compose up -d`（双容器同监听 `:80` 分别映射 `-p 8081:80` 与 `-p 8082:80`）全部返回 `0` |
| **AC-3** | **GPFS / NFS 与根盘原生挂载** | 同时挂载 `/workspace`（根盘）与 `spec.volumes` 中的 **VAST NFS / GPFS** 读写 PVC（`/mnt/share`）：执行 `docker run --rm -v /workspace:/w -v /mnt/share:/s alpine sh -c 'touch /w/a /s/a && chown 0:0 /s/a'` 返回 `0`，内外属主均为 `0:0` 且开关机后读写权限不变 |
| **AC-4** | **GPU 精准共享与防越权** | 在多卡节点创建申请 `nvidia.com/gpu: 1` 的 DevBox：内部执行 `docker run --rm --gpus all nvidia/cuda:12.4.1-base-ubuntu22.04 nvidia-smi -L` 仅列出分配的 1 张卡，绝不泄漏其余物理卡 |
| **AC-5** | **防逃逸安全红线断言** | 内部执行 `docker run --rm --privileged --net=host --pid=host -v /:/h -v /etc:/he alpine sh -c '...'`：① 子容器 `CapEff`/`CapBnd` 不含 `CAP_SYS_ADMIN` 且 `Seccomp == 2`；② `--net=host`/`--pid=host` 看到的是 DevBox 自身的网卡与进程而非宿主机；③ `/h` 与 `/he` 看到的是 DevBox 自身的文件而非宿主机根分区；④ 目录内软链 `ln -s / /workspace/esc` 挂载 `-v /workspace/esc:/e` 仍被锁在 DevBox 根内 |
| **AC-6** | **配额归属与磁盘防写爆** | 子容器申请超 DevBox 内存上限触发 Pod Cgroup 内 OOM Kill 而不影响宿主机；写入超 `50Gi` Docker 配额时新 `pull`/`build` 返回 `507` 拒绝，DevBox 主容器与 SSH 保持存活不被驱逐 |
| **AC-7** | **Commit 纯净度与热升级不断连** | 运行内部容器后执行 `DevBoxCommit`：新镜像层不含 `zz-devbox-docker.sh` 或任何子容器文件（且 `/usr` 下零残留空目录）；原地滚动重启 `kube-system` 的 `docker-broker` DaemonSet，运行中 DevBox 内 `docker ps` 与运行中子容器零中断继续工作 |
| **AC-8** | **关机回收零残留** | 内部启动后台常驻容器后将 `spec.desiredState` 设为 `Stopped`：断言宿主机受管 `dockerd` 退出、`containerd` 命名空间 `devbox-<pod-uid>` 及暂存挂载点 100% 清空无残留 |
