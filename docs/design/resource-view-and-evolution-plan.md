# DevBox 资源视图隔离（`free` / `lscpu` / `iostat`）与核心能力演进极简落地方案

> **状态**：已全部落地并在 `bz1-dev1` 集群完成 AC-1 ~ AC-10 端到端实测验证（对齐 `scclabs/overlay-nri`、`scclabs/docker-nri` 架构规范与 [`AGENTS.md`](../../AGENTS.md) 研发红线）
> **涉及仓库**：
> - [`scclabs/resview-nri`](https://github.com/scclabs/resview-nri)（`v0.1.3`，通用节点 NRI 插件 + 单进程 OOM 隔离 + DaemonSet Chart）
> - `scclabs/devbox`（本仓库，零新增镜像、零新增 CRD）
> **安全与架构底线**：全程保持 Kubernetes **PSA `baseline`**（Pod 零 `privileged`、零 `hostPath`、零 `CAP_SYS_ADMIN`、`automountServiceAccountToken: false`、`RuntimeDefault` Seccomp），与 `workspace.scclabs.dev` 完全解耦。

---

## 1. 第一性原理与十项极简化裁剪

针对初步建议中的资源视图虚拟化与周边功能清单，按 **“能用内核原生机制就不建状态、能下沉 NRI/PID 1 就不拉外部监控链路、能复用 K8s 标准对象就不造新 CRD”** 的原则执行十项裁剪，砍掉约 70% 工程复杂度：

| 裁剪维度 | 传统重型做法 | 优化后的极简做法 |
| --- | --- | --- |
| **1. 零 `hostPath` / 零 Webhook 注入视图** | 部署社区 LXCFS + MutatingWebhook 向业务 Pod 注入十余个 `hostPath` VolumeMount（破坏 PSA `baseline` 与零 `hostPath` 红线） | 新建宿主机插件 **`05-resview-nri`**，通过 Pod 单行注解按需拦截并在 NRI `CreateContainer` 追加只读挂载，业务 PodSpec **100% 纯净** |
| **2. 动静分离视图（砍掉目录树 FUSE）** | 用复杂 FUSE 模拟整棵 `/sys/devices/system/cpu` 与 `/sys/block` 目录树 | **静态拓扑走宿主机 `tmpfs` 只读绑定**（`sys-cpu`、`sys-block`、`swaps`，守护进程重启也永不失效）；**动态指标仅 5 个只读单文件走 FUSE**（`meminfo`、`cpuinfo`、`stat`、`uptime`、`diskstats`） |
| **3. 单实例全局 FUSE（零每 Pod FUSE 进程）** | 为每个 Pod 启动独立 FUSE 实例或生成独立挂载目录 | 利用 Linux FUSE 请求头原生携带调用方宿主机 `fuse_in_header.pid` 的特性，全节点仅挂载 **1 个只读 FUSE 目录（5 个文件）**，按读者 `pid -> /proc/<pid>/cgroup` 实时计算，闲置时 **0% CPU 开销**，且天然兼容 `InPlacePodVerticalScaling` 原地变配与 `docker-nri` 子容器 |
| **4. `/dev/fuse` 句柄移交热升级** | FUSE DaemonSet 重启导致存量容器读 `/proc/meminfo` 报 `ENOTCONN` | 新进程启动时通过 Unix Socket `SCM_RIGHTS` 从旧进程接管打开的 `/dev/fuse` fd（内核引用计数不断零），实现滚动升级 **0 断连** |
| **5. 免配置自动发现 `iostat` 归属块盘** | 手工标注存储设备或依赖特定 CSI 驱动元数据 | 将插件槽位定为 **`05-resview-nri`**（排在 `10-overlay-nri` 与 `20-docker-nri` 剥离挂载点之前），直接对 `ctr.GetMounts()` 挂载源执行 `stat(2)` 提取底层 `st_dev (major:minor)`，结合本 Pod Cgroup v2 `io.stat` 合成专属 `vda`/`vdb` 指标 |
| **6. 兼容 Webhook 注入规格的线程收敛** | 在控制器拼写 `OMP_NUM_THREADS`（遇 `workspace.scclabs.dev/instance-type` 延迟注入时失效，且改动 `specHash` 引发存量 Pod 重启） | 下沉至容器内 PID 1 **`devbox-init`** 启动时直读 `/sys/fs/cgroup/cpu.max` 计算核数，仅在用户未显式设置时补齐 `OMP_NUM_THREADS` 等默认值，**升级零重启且 100% 兼容外部 flavor Webhook** |
| **7. 零二进制依赖的内置 SFTP 与满盘自救** | 要求基础镜像预装 `openssh-sftp-server` | 在 `devbox-init` 内置 SSH 服务中直接集成纯 Go `github.com/pkg/sftp`（约 100 行代码）；`devbox-init` 驻留内存 `emptyDir`，根盘 100% 写满（`ENOSPC`）时仍可连入 SSH/SFTP 删文件 |
| **8. 免 Prometheus/DCGM 的防误杀闲置检测** | 控制器跨组件查询 Prometheus + DCGM Exporter 算活跃度（外部依赖重、断连易误杀） | `devbox-init` 在内存维护最近活跃摘要（Cgroup CPU/IO 增量、`/proc/*/fd` 是否持有 `/dev/nvidia*` 句柄、SSH/SFTP 真实字节流时间）；控制器**平时零轮询**，仅在 `idleShutdownMinutes` 到期瞬间执行 1 次 `/proc/1/exe --check-idle` 复核 |
| **9. 零新增 CRD 实现快照回滚与克隆** | 新增 `DevBoxSnapshot` / `DevBoxRestore` / `DevBoxClone` 等多个 CRD | 直接复用 K8s 标准 `VolumeSnapshot`：`RootDiskSpec` 增 `fromSnapshot` 支持秒级 CoW 克隆，`DevBoxOperation` 增 `RestoreRootDisk` 支持秒级回滚 |
| **10. 严守控制面边界（外置网关与编排职责）** | 在 `DevBox` CRD 中堆砌 Web 鉴权、唤醒、Dotfiles、转训练任务字段 | HTTP 鉴权交由 Gateway API `ext_authz`、连接唤醒交由 `sshgw`/网关、无卡切换与转训练 Job 交由控制台编排组合既有 API，保持 `DevBox` 核心模型收敛 |

---

## 2. 专题一：资源视图隔离（`free` / `lscpu` / `iostat`）落地方案

### 2.1 三大命令内核路径与虚拟化映射表

| 目标命令 / 运行时 | 容器内目标挂载路径 | 承载介质 | 数据来源与合成规则 |
| --- | --- | --- | --- |
| **`free`** / `top` / `vmstat` / JVM / `psutil` | `/proc/meminfo` | 全局只读 FUSE | 读取读者所属 Pod/容器 Cgroup v2：`MemTotal = min(memory.max, HostMemTotal)`；从 `memory.stat` 提取 `anon`、`file`、`shmem`、`slab_reclaimable`、`slab_unreclaimable`；`MemFree = max(0, MemTotal - memory.current)`；**`MemAvailable = max(0, MemTotal - anon - slab_unreclaimable)`**（防止大文件 Page Cache 误导用户以为内存耗尽） |
| **`free`** / `swapon -s` | `/proc/swaps` | 静态 `tmpfs` 文件 | 读取 `memory.swap.max`：为 `0` 时仅输出表头（隐藏宿主机 Swap 分区） |
| **`uptime`** / `top` | `/proc/uptime` | 全局只读 FUSE | 第一列 `now - podStartTime`，第二列由 Cgroup 空闲时长折算 |
| **`top`** / `htop` / `mpstat` | `/proc/stat` | 全局只读 FUSE | 汇总 `cpu` 行与 `cpu0 .. cpu(N-1)` 共 $N$ 行（$N = \lceil \text{quota}/\text{period} \rceil$ 或绑核数），将 Cgroup v2 `cpu.stat` 的 `user_usec`、`system_usec`、`usage_usec` 折算为 `USER_HZ (100Hz)` tick |
| **`lscpu`** / `/proc/cpuinfo` 读者 | `/proc/cpuinfo` | 全局只读 FUSE | 截取宿主机 `/proc/cpuinfo` 模板生成 `processor : 0 .. N-1` 共 $N$ 段，重写 `siblings` 与 `cpu cores` 为 $N$ |
| **`lscpu`** / glibc `_SC_NPROCESSORS_ONLN` | `/sys/devices/system/cpu` | 静态 Per-Pod `tmpfs` 目录树 | 写入单行文件 `online`、`present`、`possible`（内容均为 `0-(N-1)`，`N=1` 时为 `0`）、`offline`（空）、`kernel_max`（`N-1`）；目录内仅创建 `cpu0 .. cpu(N-1)` 并只读 bind-mount 宿主机真实 `/sys/devices/system/cpu/cpu<k>`（保留真实 L1/L2/L3 Cache 与指令集拓扑，彻底隐藏多余核目录）；同步提供单节点 `node0` 掩码 |
| **`iostat`** / `sar -d` / `iotop` | `/proc/diskstats`<br>`/sys/block` | 全局只读 FUSE +<br>静态 Per-Pod `tmpfs` | `CreateContainer` 阶段提取本容器挂载卷底层块设备 `(major, minor)` 映射为 `vda`（`rootdisk`）、`vdb`（`docker-data`）、`vdc+`（`spec.volumes` 块存储 PVC）；`diskstats` 读取本 Pod Cgroup v2 `io.stat`（`rios`/`rbytes`/`wios`/`wbytes`/`dios`/`dbytes`）合成标准 20 列格式；`/sys/block` 仅暴露 `vda`/`vdb`... 及其 `size`、`queue/hw_sector_size`，彻底屏蔽宿主机 `nvme*` 与他租户 `rbd*`/`loop*` |
| **PyTorch / NumPy / Go / OpenMP** | 容器默认环境变量 | `devbox-init` 启动注入 | 读取 `/sys/fs/cgroup/cpu.max` 计算 $N$，当环境变量未设置时注入 `OMP_NUM_THREADS=N`、`MKL_NUM_THREADS=N`、`OPENBLAS_NUM_THREADS=N`、`NUMEXPR_NUM_THREADS=N`、`GOMAXPROCS=N`；GPU 节点配合 Kubelet `cpuManagerPolicy: static` 使 Guaranteed Pod 的 `nproc`（`sched_getaffinity`）同步精确返回 $N$ |

### 2.2 NRI 流水线协同拓扑（零冲突串联 `overlay-nri` 与 `docker-nri`）

Containerd 按字典序依次调用节点 NRI 插件：

```text
Kubelet 创建容器 (已完成 CSI 卷挂载与 Pod Mutating Webhook 资源注入)
   │
   ▼
[05-resview-nri]  NRI CreateContainer
   ├─ 1. 检查注解 resview.nri.scclabs.dev/enable.<c> == "true"
   ├─ 2. 从 ctr.GetLinux().GetResources() 读取实际 CPU 配额 N (天然包含 instance-type Webhook 注入值)
   ├─ 3. 遍历此时尚未被剥离的 ctr.GetMounts() (/mnt/.devbox-rootdisk, /mnt/.devbox-docker, 额外块盘 PVC)
   │     调用 stat(m.Source) 提取底层块设备 (major, minor)，登记 podUID -> [vda, vdb, ...]
   ├─ 4. 在 /run/resview-nri/pods/<podKey>/ 构造静态只读 tmpfs 拓扑 (sys-cpu/, sys-block/, swaps)
   └─ 5. 注入 OCI CreateContainer Hook (`resview-nri --oci-hook`)，在 runc 挂载 `/proc` 与 `/sys` 之后、
         `10-overlay-nri` 切根之前直接只读 bind-mount 10 项视图（避开 runc v1.2+ 对 `spec.Mounts` `/proc` 的安全限制）：
         - /run/resview-nri/fuse/{meminfo,cpuinfo,stat,uptime,diskstats} -> /proc/{...}
         - /run/resview-nri/pods/<podKey>/{swaps,partitions,sys-cpu,sys-node,sys-block} -> /proc/{swaps,partitions}, /sys/{devices/system/cpu,devices/system/node,block}
   │
   ▼
[10-overlay-nri]  NRI CreateContainer + OCI CreateContainer Hook
   ├─ CreateContainer 剥离原始 /mnt/.devbox-rootdisk
   └─ OCI Hook 挂载持久化 OverlayFS，并将 rootfs/proc 与 rootfs/sys 整棵挂载子树
      (连同其下的 resview 子挂载) 原子 MS_MOVE 至 merged/proc 与 merged/sys
   │
   ▼
[20-docker-nri]   NRI CreateContainer / StartContainer (启用 spec.docker.enabled 时)
   └─ 剥离 /mnt/.devbox-docker，注入 /run/devbox-docker，拉起受管 Per-Pod dockerd
   │
   ▼
[runc]            pivot_root -> 应用 RuntimeDefault Seccomp -> 裁剪 Capabilities -> 启动 PID 1 devbox-init
```

### 2.3 新建独立仓 `scclabs/resview-nri` 实现清单（约 320 行 Go）

1. **Pod 注解契约（V1）**：
   - `resview.nri.scclabs.dev/enable.<container>: "true"`：唯一开关，不带此注解的 Pod 完全旁路。
2. **目录与核心文件结构**：
   - `cmd/resview-nri/main.go`（~70 行）：初始化 `/run/resview-nri/{fuse,pods,state}`，执行 `/dev/fuse` `SCM_RIGHTS` 热升级交接或新挂载只读 FUSE，扫描 `state/*.json` 恢复存量 Pod 块盘映射表，注册 NRI 插件 `05-resview-nri`。
   - `internal/fusefs/fs_linux.go`（~140 行）：基于 `github.com/hanwen/go-fuse/v2/fuse` 实现 5 个虚拟只读文件（`Attr` 返回 `mode=0444, size=0` 匹配内核 `procfs` 行为，`Open` 标记 `FOPEN_DIRECT_IO` 确保每次 `read` 实时拉取最新值）。通过 `inHeader.Pid` 读取 `/proc/<pid>/cgroup`（带 `(pid, startTime)` 1s 短缓存），定位 `/sys/fs/cgroup/<relPath>` 渲染指标。
   - `internal/nri/plugin_linux.go`（~110 行）：
     - `CreateContainer`：生成静态 `sys-cpu`（绑定 `cpu0..cpu(N-1)` 真实目录）与 `sys-block`、保存 `state/<podUID>.json`、返回只读 `Mounts`。
     - `UpdateContainerResources`（对接 K8s 原地扩缩容）：当 CPU 核数 $N$ 变化时，原地增删 `sys-cpu/cpu*` 绑定并原子更新 `online`/`present` 文本。
     - `RemovePodSandbox`：卸载 `pods/<podKey>/sys-cpu/cpu*` 子绑定，清理 `pods/<podKey>` 与 `state/<podUID>.json`。
3. **DaemonSet 安全基线（`charts/resview-nri/`）**：
   - 部署于 `kube-system`，`hostPID: true`（使 FUSE `inHeader.Pid` 直接解析为宿主机 PID）、`hostNetwork: false`、`automountServiceAccountToken: false`、零 K8s RBAC，仅挂载 `/var/run/nri/nri.sock`、`/sys/fs/cgroup`（`ro`）、`/sys/devices/system/cpu`（`ro`）、`/dev/fuse` 与 `/run/resview-nri`（`Bidirectional` 传播供热升级维持挂载）。

### 2.4 本仓库 `scclabs/devbox` 对接改动（约 45 行 Go）

- [`api/v1alpha1/constants.go`](../../api/v1alpha1/constants.go)：新增 `AnnotationResViewEnable = "resview.nri.scclabs.dev/enable.devbox"`。
- [`internal/controller/config.go`](../../internal/controller/config.go) & [`cmd/main.go`](../../cmd/main.go) & [`charts/devbox/values.yaml`](../../charts/devbox/values.yaml)：新增集群级开关 `--enable-resource-view`（Helm `resourceView.enabled`，默认 `false`，集群部署 `resview-nri` 后开启；不入 `specHash`，开启或关闭不影响存量运行中 Pod）。
- [`internal/controller/devbox_pod.go`](../../internal/controller/devbox_pod.go)：当 `r.Config.EnableResourceView` 为真时，在主 Pod `annotations` 写入 `resview.nri.scclabs.dev/enable.devbox: "true"`。
- [`internal/initroot/prepare.go`](../../internal/initroot/prepare.go)：`Boot()` 启动阶段读取 `/sys/fs/cgroup/cpu.max`（及 `cpuset.cpus.effective` 取较小值）推导整数并发核数 $N \ge 1$，为未显式声明的 `OMP_NUM_THREADS`、`MKL_NUM_THREADS`、`OPENBLAS_NUM_THREADS`、`NUMEXPR_NUM_THREADS`、`GOMAXPROCS` 填充默认环境（同步传给受管主进程与内置 SSH `Config.Env`）。

---

## 3. 专题二：`scclabs/devbox` 本仓四项核心体验演进方案

### 3.1 模块 M1：内置纯 Go SFTP 子系统与满盘急救保障（~100 行，零 CRD 改动）

- **目标**：原生支持 OpenSSH ≥ 9.0 默认 `scp`、SFTP 客户端、JetBrains / VS Code 文件传输；并在根盘写满 `100% (ENOSPC)` 时保障 SSH/SFTP 仍可连入删文件。
- **改造点**：
  1. `go.mod` 引入纯 Go 库 `github.com/pkg/sftp`（无 CGO、无外部二进制依赖）。
  2. [`cmd/devbox-init/main.go`](../../cmd/devbox-init/main.go)：新增内部子命令标志 `--sftp-server`——调用 `sftp.NewServer(os.Stdin, ...)` 在标准输入输出上运行 SFTP 协议循环（工作目录默认 `/root` 或 `$HOME`）。
  3. [`internal/sshhost/server.go`](../../internal/sshhost/server.go#L307-L343)：在 `session()` 的 `switch req.Type` 中新增 `case "subsystem":`，解析 payload 为 `"sftp"` 时复用现有 `sessionCommand(ctx, cfg.Wrapper, "/proc/self/exe", []string{"--sftp-server"})`（无 PTY 管道模式）启动子进程处理流并回传 exit-status。
  4. **安全与急救特性**：通过现有 `cfg.Wrapper` 启动，SFTP 子进程自动继承与交互式 Shell **完全一致的裁剪后 Capabilities 与 PID-1 僵尸进程回收机制**；由于 `/run/devbox/devbox-init` 位于内存卷且不写根盘临时文件，根盘 `0` 字节可用时用户仍可执行 `ssh` / `sftp` `rm` 自救。

### 3.2 模块 M2：PID 1 多维防误杀闲置检测 + OOM / 满盘自诊断（~140 行，零 CRD 改动）

- **目标**：解决 `tmux` 后台跑 GPU/CPU 训练被 `idleShutdownMinutes` 误杀、VS Code 空挂后台心跳导致不关机、以及子进程被 Cgroup OOM Kill 后用户排查无门三大痛点。
- **改造点**：
  1. **容器内内存态轻量采样器（`internal/initroot/monitor_linux.go`）**：
     - `devbox-init` 启动后台协程（每 30s 采样一次，纯内存/tmpfs 操作）：
       - **SSH 真实交互时间**：在 [`internal/sshhost/server.go`](../../internal/sshhost/server.go) 的交互式 PTY stdin、SFTP 请求与 `direct-tcpip` 转发流上原子更新 `lastIOUnixNano`（区分真实操作与空闲连接）。
       - **计算活跃度**：对比 `/sys/fs/cgroup/cpu.stat` `usage_usec` 速率（> `0.2` 核视为活跃计算）、`/sys/fs/cgroup/io.stat` 读写增量（> `1 MiB/min` 视为活跃 IO），并扫描 `/proc/[0-9]*/fd/*` 软链目标是否匹配 `/dev/nvidia[0-9]*`（存在任一进程打开 GPU 设备句柄即视为 **GPU 占用中**，零 NVML/驱动库耦合）。
       - **OOM 与满盘诊断**：读取 `/sys/fs/cgroup/memory.events` 中的 `oom_kill` 累计次数与 `memory.max`，以及 `unix.Statfs("/")` 根盘使用率；将诊断状态原子写入内存文件 `/run/devbox/state.json`，且当 `oom_kill > 0` 或根盘使用率 `>= 90%` 时生成 `/run/devbox/motd`（SSH 交互式登录建立 PTY 后首屏输出一行醒目告警）。
  2. **到期按需复核机制（`cmd/devbox-init/main.go` + `internal/controller/devbox_controller.go`）**：
     - `devbox-init` 新增 `--check-idle=<duration>`：读取 `/run/devbox/state.json`，若当前持有 GPU 句柄或距最近一次真实活跃未满 `<duration>`，打印剩余活跃秒数并以退出码 `0` 返回 `active=true`；否则返回 `active=false`。
     - `DevBoxReconciler` 在 `idleShutdownMinutes` 计时**尚未到期前执行 0 次 `exec`**；仅当 `now - max(startTime, lastActive) >= idleTimeout` 准备关机时，复用现有 [`ExecFlusher`](../../internal/controller/devboxcommit_exec.go#L39-L90) 通道调用一次 `/proc/1/exe --check-idle=<window>`：若容器内仍在跑训练/有活跃输入，则自动刷新 `devbox.scclabs.dev/last-active` 注解推迟关机；若确认闲置（或 `exec` 超时失败不阻塞关机策略），则按既有逻辑切为 `Stopped (StopReason=IdleTimeout)`。

### 3.3 模块 M3：复用原生 `VolumeSnapshot` 实现根盘秒级回滚与克隆（~90 行，零新增 CRD）

- **目标**：环境装坏时免推拉大镜像秒级恢复根盘，以及基于快照秒级 CoW 克隆新开发机。
- **API 最小增量**（修改后执行 `make manifests generate`）：
  1. [`api/v1alpha1/devbox_types.go`](../../api/v1alpha1/devbox_types.go#L264-L277) `RootDiskSpec` 新增可选字段 `FromSnapshot string`（仅在首次创建 `<name>-rootdisk` PVC 时写入 `pvc.Spec.DataSource = TypedLocalObjectReference{APIGroup: "snapshot.storage.k8s.io", Kind: "VolumeSnapshot", Name: fromSnapshot}`；校验目标 `VolumeSnapshot` 非平台隔离命名空间对象）。
  2. [`api/v1alpha1/devboxoperation_types.go`](../../api/v1alpha1/devboxoperation_types.go#L25-L68)：
     - `OperationType` 枚举新增 `RestoreRootDisk`（前置条件同 `ResetRootDisk`：`DevBox` 必须处于 `Stopped` 或 `Failed`）。
     - `DevBoxOperationSpec` 新增 `SnapshotName string`（CEL 约束：`self.type == 'RestoreRootDisk' ? size(self.snapshotName) > 0 : !has(self.snapshotName) || size(self.snapshotName) == 0`）。
  3. [`internal/controller/devboxoperation_controller.go`](../../internal/controller/devboxoperation_controller.go)：校验同命名空间 `VolumeSnapshot` 已 `ReadyToUse` 且容量不大于 `spec.rootDisk.size` $\rightarrow$ 删除旧 `<name>-rootdisk` PVC $\rightarrow$ 以该 `VolumeSnapshot` 为 `DataSource` 原名重建 `<name>-rootdisk` PVC（新盘启动时 `overlay-nri` 自动校验盘内 `.meta/base-image.json` 与 `activeImageDigest` 一致性）。

### 3.4 模块 M4：零落盘个人凭证只读挂载（~50 行）

- **目标**：让 Git/SSH 私钥、HuggingFace / WandB Token、私有源 `pip.conf` 以内存 `tmpfs` 挂载入容器，既跨 `Rebase` / `ResetRootDisk` 自动保留，又物理隔绝在 `upper/` 之外，100% 杜绝 `DevBoxCommit` 误打包个人密钥。
- **改造点**：
  1. [`api/v1alpha1/devbox_types.go`](../../api/v1alpha1/devbox_types.go#L280-L307) `DevBoxVolume`：
     - 新增可选字段 `Secret *corev1.SecretVolumeSource`；
     - 将卷源 CEL 升级为互斥二选一：`(has(self.persistentVolumeClaim) ? 1 : 0) + (has(self.secret) ? 1 : 0) == 1`；
     - CEL 拦截受管 Secret 后缀：`!has(self.secret) || (!self.secret.secretName.endsWith('-hostkey') && !self.secret.secretName.endsWith('-registry'))`。
  2. [`internal/controller/devbox_pod.go`](../../internal/controller/devbox_pod.go#L483-L508)：
     - `validateExtraVolumes()` 对 `Secret` 源强制读取同命名空间 `Secret` 并拒绝带有 `app.kubernetes.io/managed-by=devbox` 标签的平台内部 Secret（防租户挂载平台 SSH HostKey 或构建凭证）；
     - `volumes()` 与 `volumeMounts()` 始终以 **`ReadOnly: true`** 挂载 Secret 卷。

---

## 4. 平台协同职责边界（本仓零代码改动项）

以下能力直接利用 `DevBox` 现有声明式契约在网关或控制台层闭合，不在 Operator 内重复造轮子：

| 场景需求 | 推荐承载层 | 对接方式（`scclabs/devbox` 零改动） |
| --- | --- | --- |
| **HTTP 暴露端口（TensorBoard / Gradio）防裸奔鉴权** | 北向 Gateway API（如 Envoy Gateway / AgentGateway） | 对带 `app.kubernetes.io/managed-by=devbox` 标签的 `HTTPRoute` 统一绑定网关级 `SecurityPolicy (ext_authz)` 校验平台 Cookie/OIDC；用户开启公开分享时由控制台签发豁免策略 |
| **SSH / Web 连接即唤醒（Scale-to-Zero Wake-on-Connect）** | `sshgw` / 北向网关层 | 网关检测到目标 `DevBox.status.phase == Stopped` 时，以平台身份 Patch `spec.desiredState: Running` 并挂起连接（HTTP 返回启动进度等待页，SSH 等待端口就绪后透传握手） |
| **无卡编辑模式（0-GPU Mode）与原地扩缩容** | 控制台 / Kubelet | 切换无卡只需 Patch `spec.resources` 移除 `nvidia.com/gpu`（根盘 100% 保留）；纯 CPU/内存调优在开启 K8s `InPlacePodVerticalScaling` 的集群直接 Patch Pod `resize` 子资源，配合 `resview-nri` 动态生效 |
| **开发机一键转分布式训练任务（Dev-to-Job）** | 训练平台控制台 / CLI | 调用 `DevBoxCommit` 生成不可变镜像摘要 `status.digest`，直接填入 `PyTorchJob` / `RayJob` 的 `image` 并复用相同的 `spec.volumes` 数据集 PVC |

---

## 5. 分阶段实施路线与平滑升级 SOP

### 5.1 三阶段里程碑（独立可交付、随时可回滚）

| 阶段 | 范围 | 预计代码量 | 交付价值与风险特征 |
| --- | --- | --- | --- |
| **Phase 1（本仓快赢）** | M1 内置 SFTP + `devbox-init` CPU 线程环境变量自动收敛 + M2 防误杀闲置探针与 OOM/满盘 MOTD | `scclabs/devbox` ~260 行 | **零 CRD 变更、零新增节点组件**；升级 `devbox` 与 `devbox-init` 后新建/重启实例即刻获得 SFTP、`scp`、OpenMP 防卡死、防误杀后台训练与 OOM 提示 |
| **Phase 2（视图隔离）** | 交付 `scclabs/resview-nri` DaemonSet + 本仓 `--enable-resource-view` 开关 | `resview-nri` ~320 行 + `devbox` ~45 行 | 支持按单节点标签先行灰度 `05-resview-nri`，验证通过后开启 `--enable-resource-view=true`；**存量运行中 DevBox `specHash` 不变、零重启** |
| **Phase 3（存储与安全演进）** | M3 快照秒级回滚/克隆 + M4 Secret 零落盘只读卷 | `scclabs/devbox` ~140 行 | 执行 `make manifests generate fmt vet && make test && make lint && make helm-lint`，通过 `--server-side` 平滑升级 CRD |

### 5.2 节点调优配套建议（零代码提升 `nproc` 精度）

对于独占整卡/多卡的 GPU 计算节点，建议在 Kubelet 配置中开启静态绑核：

```yaml
# KubeletConfiguration (GPU 计算节点)
cpuManagerPolicy: static
reservedSystemCPUs: "0-1"
```

由于 `DevBox` 默认将 `limits` 镜像为 `requests` 且 `devBoxInitContainer` 对齐了 CPU/Memory 规格（[`devbox_pod.go:557-573`](../../internal/controller/devbox_pod.go#L557-L573)），申请整数核的 DevBox 天然属于 `Guaranteed` QoS，开启后内核 `sched_getaffinity(2)`（即 `nproc`、`os.sched_getaffinity(0)`、NUMA 亲和）原生精确返回分配核数。

---

## 6. 自动化验收矩阵（Acceptance Criteria）

| 编号 | 验收项 | 验收命令与通过断言 |
| --- | --- | --- |
| **AC-1** | **PSA `baseline` 零特权保持** | 在 `pod-security.kubernetes.io/enforce=baseline` 命名空间创建开启资源视图与 Secret 卷的 DevBox：零告警进入 `Running`，PodSpec 无 `hostPath`、无 `privileged`、无 `CAP_SYS_ADMIN` |
| **AC-2** | **`free` 与 Page Cache 水位准确性** | 创建 `limits.memory: 16Gi` 的 DevBox：执行 `free -b` 断言 `MemTotal == 17179869184`、`SwapTotal == 0`；在容器内写入 `8Gi` 文件产生 Page Cache 后，断言 `MemAvailable > 12Gi`（不误报内存耗尽） |
| **AC-3** | **`lscpu` 与 AI 框架线程数一致性** | 创建 `limits.cpu: "8"`（宿主机 > 16 核）的 DevBox：执行 `lscpu -p=CPU` 仅输出 `0..7` 共 8 行且 stderr 无报错；`python3 -c "import os; print(os.environ['OMP_NUM_THREADS'])"` 输出 `8` |
| **AC-4** | **`iostat` 专属盘隔离与 IO 统计** | 创建带 50Gi `rootDisk` 与 50Gi `docker.dataDisk` 的 DevBox：执行 `iostat -dx` 仅显示 `vda`、`vdb`（无宿主机 `nvme*` 及其他 Pod 的 `loop*`/`rbd*`）；执行 `dd if=/dev/zero of=/root/t bs=1M count=256 conv=fdatasync` 后 `vda` 的 `wkB/s` 显著增长 |
| **AC-5** | **`resview-nri` 热升级零断连** | 在运行中 DevBox 内持续循环执行 `free -m && lscpu && iostat` 期间，滚动重启 `kube-system/resview-nri` DaemonSet：全程退出码均为 `0`，零 `Transport endpoint is not connected` 错误 |
| **AC-6** | **内置 SFTP 与满盘急救** | 镜像内无 `/usr/lib/openssh/sftp-server` 时，宿主机执行现代 `scp` 上传下载文件及 `sftp` `ls`/`rm` 返回 `0`；将根盘写满至 `df` `100%` 后，新开 SSH 与 SFTP 删除占位大文件恢复成功 |
| **AC-7** | **后台任务防误杀闲置关机** | 设 `idleShutdownMinutes: 5`，断开所有 SSH 连接但后台保留 1 个打开 `/dev/nvidia0` 或单核满载计算进程：满 6 分钟后 DevBox 仍保持 `Running` 且 `last-active` 自动顺延；终止该后台进程后再满 5 分钟，自动进入 `Stopped (IdleTimeout)` |
| **AC-8** | **子进程 OOM 自诊断提示** | 在容器内触发一次子进程 Cgroup OOM（主进程存活）：新开 SSH 会话登录首屏输出包含 `OOM killer terminated 1 process` 与内存上限的告警提示 |
| **AC-9** | **快照秒级回滚与克隆** | 修改根盘文件后创建 `VolumeSnapshot`，继续破坏 `/usr` 文件并关机，提交 `DevBoxOperation (type: RestoreRootDisk)`：开机后环境精确回到快照时间点；用 `rootDisk.fromSnapshot` 创建新 DevBox 数据完整一致 |
| **AC-10** | **Secret 卷零落盘防泄密** | 通过 `spec.volumes[].secret` 挂载 Token 至 `/run/secrets/hf` 后执行 `DevBoxCommit`：新镜像解包层中不存在 `/run/secrets/hf`；尝试在 `spec.volumes[].secret` 引用 `<devbox>-hostkey` 被 CEL / 控制器明确拒绝 |
