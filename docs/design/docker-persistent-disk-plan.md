# DevBox 内置 Docker 持久化数据盘（`spec.docker.dataDisk`）与 `docker-nri` 统一命名极简落地方案

> **状态：已落地实施并通过开发集群端到端验证（`scclabs/docker-nri` `v0.2.0` + `scclabs/devbox`）**
> **前置基础**：基于已上线的无状态平级沙箱方案（[docker-in-devbox-plan.md](./docker-in-devbox-plan.md)）演进，并在本次迭代中将宿主机组件及仓库统一更名为 **`scclabs/docker-nri`**（对齐 `scclabs/overlay-nri`、`scclabs/loop-csi` 命名规范）
> **涉及仓库**：`scclabs/docker-nri`（原 `scclabs/docker-broker` 原地更名 + 新增约 95 行持久化块盘代码，`runc` 安全底座零改动）、`scclabs/devbox`（新增约 85 行 PVC 协调与声明代码 + 同步文档/注释中的 `docker-nri` 引用，零新增全局参数）
> **安全红线**：全程保持 Kubernetes **PSA `baseline`**（零 `privileged`、零 `hostPath`、零 `CAP_SYS_ADMIN`），与 `overlay-nri` 及 `DevBoxCommit` 100% 解耦

---

## 1. 目标、命名对齐与极简化裁剪说明

### 1.1 核心目标：双模并存 + 命名规范统一

1. **双存储模式按需选择**：

| 模式 | 触发方式 | 存储后端 | 适用场景与特征 |
| --- | --- | --- | --- |
| **临时极速模式（默认）** | `spec.docker.enabled: true`<br>（不填 `dataDisk`） | 宿主机 `containerd-snapshotter`（`/var/lib/containerd` 独立命名空间） | **零额外 PVC**，秒级零拷贝命中节点已缓存的 20GB+ 基础镜像；关机/重建 Pod 时自动清零回收。 |
| **持久化块盘模式（新增）** | `spec.docker.enabled: true`<br>+ `spec.docker.dataDisk.size: 100Gi` | 独立 RWO 块存储 PVC `<name>-docker` + `dockerd` 原生 `overlay2` | 内层镜像层、构建缓存、容器可写层（`upperdir`）、停止的容器与匿名 `volume` **跨关机、抢占与跨节点迁移 100% 持久保留**；块盘天然硬限额隔离。 |

2. **组件与仓库统一更名为 `scclabs/docker-nri`**：
   - 对齐组织内节点扩展组件 `<能力>-<扩展接口>` 规范（`loop-csi` ↔ `loop.csi.scclabs.dev`、`overlay-nri` ↔ `overlay.nri.scclabs.dev`、**`docker-nri` ↔ `docker.nri.scclabs.dev`**）。
   - `scclabs/devbox` 既有 Pod 注解前缀已是 `docker.nri.scclabs.dev/*`，因此更名对 `DevBox` CRD 与控制器协议**零破坏性变更**。

### 1.2 相比初步设想的 5 项极简化裁剪

1. **API 极简（存在即启用，对称 `rootDisk`）**：
   - 砍掉多层嵌套的 `persistence.enabled` 布尔开关，直接在 `spec.docker` 下提供可选结构 `dataDisk: { size, storageClassName }`（与 `spec.rootDisk` 结构对齐，声明即启用）。
   - `dataDisk.storageClassName` 省略时直接继承该 DevBox 根盘的 `StorageClass`，控制器与 Helm Chart **零新增全局参数**。
   - 启用 `dataDisk` 时不下发 `storage-limit` 软配额注解——底层 `ext4` 块设备容量即内核级硬上限，省去 `docker-nri` 周期性目录扫描。
2. **运维模型极简（不新增 `DevBoxOperation` 枚举）**：
   - 不新增 `ResetDockerDisk` 操作类型。日常清理由用户在容器内执行标准 `docker system prune -af --volumes`；整机重置（`ResetRootDisk`）与停机超期回收（`retention.reclaim: trash | delete`）直接同步联动回收 `<name>-docker` PVC。
3. **NRI 契约极简（仅 1 个新注解，零侵入 `overlay-nri`）**：
   - 仅新增 `docker.nri.scclabs.dev/data-mount.devbox: /mnt/.devbox-docker`。
   - `20-docker-nri` 在 NRI `CreateContainer` 中直接从 `ctr.GetMounts()` 拿到 kubelet 已挂载的宿主机源路径，bind-mount 至宿主机目录后立即 `adjust.RemoveMount("/mnt/.devbox-docker")` 从容器挂载表剥离（用户容器内不可见，也不触发 `overlay-nri` 迁移）。
   - 无需额外传 `instance-key` 注解：检测到 `data-mount` 时，`docker-nri` 自动以确定性的 `p-<sha256(namespace/podName)[:16]>` 作为 `podKey`，使宿主机暂存路径跨 Pod 重建恒定不变。
4. **存储驱动极简（复用 `dockerd` 原生 `overlay2`，砍掉自定义 Mirror / Snapshotter）**：
   - 持久化模式下仅需在生成的 `daemon.json` 中设 `"storage-driver": "overlay2"` 并关闭 `"containerd-snapshotter"`。镜像与容器 `upperdir` 全部自包含在 `<name>-docker` PVC 的原生 `ext4` 文件系统内（叠层深度仅 1 层，不与 DevBox 根盘 OverlayFS 嵌套）；而容器任务进程仍经宿主机 `containerd` + `docker-nri-runc` 拉起，**GPU 隔离、Cgroup/Namespace/Seccomp 防逃逸代码一行不改**。
   - V1 砍掉自定义本地 OCI Registry Mirror：持久化盘仅首次拉取解包一次，后续所有开关机与跨节点漂移均为 **0 秒免拉直接启动**。
5. **防 `EBUSY` 卸载极简闭环**：
   - `docker-nri` 增加订阅 NRI `StopContainer`：当 DevBox 主容器在 `terminationGracePeriodSeconds`（30s）窗口内退出时，提前向专属 `dockerd` 发送 `SIGTERM` 刷盘并 `MNT_DETACH` 卸载宿主机绑定点，确保后续 kubelet 执行 CSI `NodeUnpublishVolume` 时零 `EBUSY` 阻塞。

---

## 2. 组件更名对照表（`docker-broker` → `docker-nri`）

宿主机侧路径与标识彻底去业务化（不硬编码 `devbox` 或 `broker`），与 `overlay-nri` 一样作为通用 Kubernetes 节点组件提供服务；容器内挂载路径仍由工作负载通过 `docker.nri.scclabs.dev/mount.<c>` 注解自由指定（如 DevBox 传 `/run/devbox-docker`）。

| 维度 | 旧名称（过渡期） | 统一后标准名称 | 迁移方式 |
| --- | --- | --- | --- |
| **GitHub 仓库** | `scclabs/docker-broker` | **`scclabs/docker-nri`** | `gh repo rename docker-nri -R scclabs/docker-broker`（保留历史与 Git 重定向） |
| **Go Module / 主入口** | `github.com/scclabs/docker-broker`<br>`cmd/docker-broker` | **`github.com/scclabs/docker-nri`**<br>**`cmd/docker-nri`** | 代码仓内全局重构更新 |
| **镜像与 OCI Chart** | `ghcr.io/scclabs/docker-broker`<br>`oci://ghcr.io/scclabs/charts/docker-broker` | **`ghcr.io/scclabs/docker-nri`**<br>**`oci://ghcr.io/scclabs/charts/docker-nri`** | 发布新公开包，切换完成后删除旧 GHCR 包 |
| **Helm Release / DaemonSet** | `kube-system/docker-broker` | **`kube-system/docker-nri`** | 先 `helm uninstall docker-broker` 再 `helm install docker-nri`（防双插件抢占 NRI 槽位 `20`） |
| **NRI 插件名与健康探针** | `20-docker-broker`、`/tmp/docker-broker.ready` | **`20-docker-nri`**、**`/tmp/docker-nri.ready`** | DaemonSet 启动参数与探针更新 |
| **宿主机二进制与安装目录** | `/opt/docker-broker/bin/{docker-broker,devbox-runc}` | **`/opt/docker-nri/bin/{docker-nri,docker-nri-runc}`** | `docker-nri` 启动自举时幂等清理遗留 `/opt/docker-broker` |
| **宿主机运行时与数据根目录** | `/run/devbox-docker`<br>`/var/lib/devbox-docker` | **`/run/docker-nri`**<br>**`/var/lib/docker-nri`** | 宿主机侧通用化；容器内挂载目标仍按 Pod 注解值（如 `/run/devbox-docker`）注入 |
| **containerd 隔离命名空间** | `devbox-<podKey>` | **`docker-nri-<podKey>`** | 启动 `Synchronize` 时一次性清扫旧 `devbox-*` 遗留孤儿命名空间 |
| **Pod 注解前缀** | `docker.nri.scclabs.dev/*` | **`docker.nri.scclabs.dev/*`（不变）** | 已符合规范，零改动 |

---

## 3. 架构与全生命周期时序

```mermaid
sequenceDiagram
    participant Ctl as DevBox Controller
    participant Kube as Kubelet / CSI
    participant NRI as docker-nri (NRI 20)
    participant Ovl as overlay-nri (OCI Hook)
    participant Dkd as Per-Pod dockerd (overlay2)

    Ctl->>Kube: 1. 创建 RWO PVC <name>-docker 与 Pod (挂载至 /mnt/.devbox-docker)
    Kube->>Kube: 2. CSI NodePublishVolume 格式化并挂载原生 ext4 块盘
    Kube->>NRI: 3. NRI CreateContainer (含 ctr.GetMounts)
    NRI->>NRI: 4. 将 kubelet 块盘源 bind-mount 到 /var/lib/docker-nri/p-<hash><br/>并 adjust.RemoveMount("/mnt/.devbox-docker") 剥离容器内可见挂载
    Kube->>Ovl: 5. OCI CreateContainer Hook 组装根盘 OverlayFS (完全感知不到 /mnt/.devbox-docker)
    Kube->>NRI: 6. NRI PostCreateContainer / StartContainer (获取新 TargetPID)
    NRI->>NRI: 7. 读取 <data-root>/.docker-nri-binds.json<br/>对新 TargetPID 重新 openat2 挂载存量容器引用的 -v 路径
    NRI->>Dkd: 8. 拉起 dockerd (--storage-driver=overlay2 --data-root=/var/lib/docker-nri/p-<hash>)<br/>存量镜像、容器 upperdir、Volume 与 restart=unless-stopped 容器原样恢复
    Note over Kube,Dkd: --- 关机 / 重启 / 抢占迁移 ---
    Kube->>NRI: 9. NRI StopContainer (主容器退出)
    NRI->>Dkd: 10. SIGTERM 优雅停止 dockerd (刷盘落入 PVC，不删除任何数据)
    NRI->>NRI: 11. UnmountSubtree(/var/lib/docker-nri/p-<hash>) 释放块盘引用
    Kube->>Kube: 12. CSI NodeUnpublishVolume 无阻塞摘盘，供下次在任意节点挂载
```

---

## 4. 跨仓通用协议扩展（NRI Pod Annotations）

在现有 `docker.nri.scclabs.dev/*` 注解基础上仅新增 **1 个可选注解**：

| Pod Annotation Key | 示例值 | 语义 |
| --- | --- | --- |
| `docker.nri.scclabs.dev/mount.<container>` | `/run/devbox-docker` | （既有）向容器指定路径注入只读静态客户端与代理 `docker.sock`。 |
| `docker.nri.scclabs.dev/storage-limit.<container>` | `50Gi` | （既有）仅无状态模式生效；设置 `data-mount` 时省略。 |
| `docker.nri.scclabs.dev/data-mount.<container>` | `/mnt/.devbox-docker` | **（新增）** 指定 kubelet 已挂载进该容器的持久化原生 `ext4`/`xfs` 数据卷路径；`docker-nri` 接管作为 `overlay2` `data-root`，并从容器挂载表中剥离。 |

---

## 5. 模块一：`scclabs/docker-nri` 改造细节

### 5.1 仓库重命名与通用化收敛（`cmd/docker-nri`、`internal/nri`、`internal/runcwrap`、`charts/docker-nri`）

1. 执行仓库更名并更新 `go.mod`（`module github.com/scclabs/docker-nri`）、`Dockerfile`、`.github/workflows/{ci,release}.yaml` 及 `charts/docker-nri/`。
2. 多合一静态二进制入口支持 `docker-nri`（主进程）与 `docker-nri-runc`（OCI Runtime Wrapper，同时保留 `runc` / `buildkit-runc` 名称匹配供 BuildKit 调用）。
3. 守护进程启动初始化阶段（`EnsureSharedRuntimeRoot` 后）：若检测到宿主机遗留无活跃进程占用的 `/opt/docker-broker` 或孤儿 `devbox-*` containerd 命名空间，幂等执行清理，确保节点升级后不留历史残余。

### 5.2 确定性 `podKey` 与 `CreateContainer` 块盘接管（`internal/nri/config.go`、`plugin.go`）

1. **解析 `data-mount.<c>`**：
   - 在 `ContainerConfig` 中新增 `DataMountPath string`（校验为规范化绝对路径，且禁止为 `/`、`/usr`、`/var`、`/run` 等系统目录及不能等于 `MountPath`）。
2. **稳定 `podKey` 计算**：
   - 无 `DataMountPath`（临时模式）：保持 `SanitizePodKey(pod.GetUid(), pod.GetId())`（随每次 Pod 重建变化）。
   - 有 `DataMountPath`（持久化模式）：`podKey = "p-" + sha256Hex(pod.GetNamespace() + "/" + pod.GetName())[:16]`。由于同一 `DevBox` 的 Pod 命名空间与名称恒定（`<ns>/<devbox-name>`）且 RWO PVC 保证单实例互斥，宿主机路径 `/run/docker-nri/p-<hash>/...` 与 `/var/lib/docker-nri/p-<hash>` 在任意节点、任意次重启后**完全一致**。
3. **提取宿主机挂载源并剥离容器挂载**：
   - 在 `CreateContainer` 中遍历 `ctr.GetMounts()` 查找 `path.Clean(m.GetDestination()) == cfg.DataMountPath`（未找到则返回明确错误，拒绝残缺启动）。
   - 在宿主机 `/proc/1/ns/mnt` 中执行 `unix.Mount(m.GetSource(), dataDir, "", unix.MS_BIND, "")`（幂等检查 `mountinfo`），将 PVC 挂载到 `dataDir = /var/lib/docker-nri/<podKey>`。
   - 调用 `adjust.RemoveMount(cfg.DataMountPath)`，使该原始块盘路径对用户容器与后续 `overlay-nri` 完全不可见。
   - 在 `Policy` 中记录 `PersistentData: true`。

### 5.3 `dockerd` 切换 `overlay2` 驱动（`internal/nri/daemon_linux.go`）

当 `policy.PersistentData == true` 时，`daemon.json` 仅调整存储配置，其余网络、Cgroup、`docker-nri-runc` 完全不变：

```go
if policy.PersistentData {
    cfg.StorageDriver = "overlay2"
    cfg.Features = map[string]bool{
        "containerd-snapshotter": false,
    }
} else {
    cfg.Features = map[string]bool{
        "containerd-snapshotter": true,
    }
}
```

- **底层兼容性校验**：`SpawnPodDockerd` 启动前调用 `unix.Statfs(policy.DataDir, &st)`，若文件系统魔数为 `OVERLAYFS_SUPER_MAGIC (0x794c7630)` 或 `NFS_SUPER_MAGIC (0x6969)`，立即输出明确错误日志拒绝启动（防误传非块存储 PVC）。

### 5.4 存量容器 `-v` 绑定路径跨重启自愈（`internal/nri/stage_linux.go`、`proxy.go`）

解决用户关机前创建了带 `-v /workspace/app:/app` 的容器（含 `--restart=unless-stopped` 或手动 `docker start`），换节点/换 Pod 重启后宿主机暂存挂载点需预先就绪的问题：

1. **跨节点恒定 `bindKey`**：
   - 在 `StageContainerBind` 中，将 `bindKey` 计算统一改为基于 `openat2(RESOLVE_IN_ROOT)` 解析后的**容器内规范化相对路径** `sha256(canonicalContainerPath)[:12]`（不再依赖跨节点会变化的块设备号 `st.Dev`）。
2. **持久化绑定清单 `<DataDir>/.docker-nri-binds.json`**：
   - 当 `pol.PersistentData == true` 时，`PodProxy` 在每次新增/清理绑定源时原子更新 `<DataDir>/.docker-nri-binds.json`（格式：`{"<bindKey>": "/workspace/app"}`）。
   - 在 `spawnForEntry`（及 DaemonSet 重启 `recoverFromDisk`）拉起 `dockerd` **之前**，读取 `<DataDir>/.docker-nri-binds.json`，对新 Pod 的目标容器 PID 逐条调用 `StageContainerBind` 恢复 `/run/docker-nri/p-<hash>/private/binds/<bindKey>`。若某路径已被用户在根盘中删除，自动在容器根内重建空目录或记录日志跳过，绝不阻塞 `dockerd` 启动。

### 5.5 优雅停机刷盘与防 CSI `EBUSY`（`internal/nri/plugin.go`）

1. **`Configure` 事件掩码新增 `StopContainer`**：
   ```go
   api.ParseEventMask("CreateContainer,PostCreateContainer,StartContainer,PostStartContainer,StopContainer,StopPodSandbox,RemovePodSandbox")
   ```
2. **两阶段停机清理（区分临时模式与持久化模式）**：
   - 当 `StopContainer` 命中目标容器（如 `devbox` 主容器退出）或 `StopPodSandbox` 触发时，立即执行停机回收：
     - `TerminateProcess(dockerdPID, 10*time.Second)`（`StopContainer` 处于 Pod 30s 优雅停机窗口内，等待 `dockerd` 完整刷写 `overlay2` 与 BoltDB 元数据退出）。
     - `CleanupPodCgroups` + `PurgeContainerdNamespace`（仅清理 `docker-nri-<podKey>` 中的运行时 shim 任务记录）。
     - `UnmountSubtree(/run/docker-nri/<podKey>)` 并删除 `/run/docker-nri/<podKey>`。
     - 对 `DataDir`（`/var/lib/docker-nri/<podKey>`）：
       - **`PersistentData == true`**：**仅执行 `UnmountSubtree(DataDir)` 解绑 PVC 挂载点并 `os.Remove(DataDir)` 删除空挂载目录，严禁 `os.RemoveAll` 删除盘内数据**！
       - **`PersistentData == false`**：保持现有逻辑，`UnmountSubtree(DataDir)` + `os.RemoveAll(DataDir)` 清零回收。

---

## 6. 模块二：`scclabs/devbox` 改造细节

### 6.1 CRD 与准入校验（`api/v1alpha1/constants.go`、`devbox_types.go`、`devbox_webhook.go`）

1. **常量（`api/v1alpha1/constants.go`）**：
   - `AnnotationDockerDataMount = "docker.nri.scclabs.dev/data-mount.devbox"`
   - `DefaultDockerDiskSize = "50Gi"`
2. **API 结构（`api/v1alpha1/devbox_types.go`）**：
   ```go
   type DockerSpec struct {
       Enabled  bool            `json:"enabled,omitempty"`
       // dataDisk provisions a dedicated RWO block PVC (<name>-docker) so Docker
       // images, containers, volumes, and build cache persist across stops and nodes.
       // +optional
       DataDisk *DockerDiskSpec `json:"dataDisk,omitempty"`
   }

   // +kubebuilder:validation:XValidation:rule="quantity(self.size).compareTo(quantity('0')) > 0",message="docker.dataDisk.size must be greater than zero"
   // +kubebuilder:validation:XValidation:rule="quantity(self.size).compareTo(quantity(oldSelf.size)) >= 0",message="docker.dataDisk.size may only grow"
   type DockerDiskSpec struct {
       // +optional
       // +kubebuilder:default="50Gi"
       // +kubebuilder:validation:XIntOrString
       Size resource.Quantity `json:"size,omitempty"`
       // storageClassName defaults to the DevBox rootDisk StorageClass when omitted.
       // +optional
       StorageClassName string `json:"storageClassName,omitempty"`
   }
   ```
   - `DevBoxVolume` 保留卷名追加 `'docker-data'`，卷路径保护 CEL 追加 `'/mnt/.devbox-docker'`。
   - `DevBoxStatus` 新增可选观测字段 `DockerDiskPVC string` 与 `DockerDisk *RootDiskStatus`。
3. **Webhook（`internal/webhook/v1alpha1/devbox_webhook.go`）**：
   - 当 `<name>-docker` PVC 已创建（`status.dockerDiskPVC != ""`）时，拒绝移除 `spec.docker.dataDisk` 以及修改 `spec.docker.dataDisk.storageClassName`（需停机执行 `ResetRootDisk` 后方可变更）。

### 6.2 PVC 协调、Pod 构建与生命周期联动（`internal/controller/`）

1. **PVC 创建与在线扩容（`internal/controller/devbox_pod.go`）**：
   - 常量 `DockerDiskPVCSuffix = "-docker"`、`DockerDiskVolumeName = "docker-data"`、`DockerDataMountPath = "/mnt/.devbox-docker"`。
   - 当 `dockerEnabled(box) && box.Spec.Docker.DataDisk != nil` 时，调用 `ensureDockerDisk(ctx, box, rootDiskPVC)`：
     - 若 `<name>-docker` 不存在：创建 `ReadWriteOnce` PVC，`StorageClassName` 优先取 `spec.docker.dataDisk.storageClassName`，为空则继承 `rootDiskPVC.Spec.StorageClassName`（天然保证必为 RWO 块存储或 `loop-csi`），设置指向 `DevBox` 的 Controller `OwnerReference`。
     - 若已存在且 `spec.docker.dataDisk.size` 增大：复用 `growRootDisk` 同款冲突重试逻辑在线扩容 PVC。
2. **Pod 渲染与 `specHash`（`internal/controller/devbox_pod.go`、`devbox_lifecycle.go`）**：
   - 仅当 `dockerPersistent(box)` 为真时：
     - 向 `Pod.Spec.Volumes` 追加 `{Name: "docker-data", PersistentVolumeClaim: {ClaimName: "<name>-docker"}}`；
     - 向主容器 `VolumeMounts` 追加 `{Name: "docker-data", MountPath: "/mnt/.devbox-docker"}`；
     - Pod 注解写入 `docker.nri.scclabs.dev/data-mount.devbox: "/mnt/.devbox-docker"`，且**不写** `storage-limit.devbox`；
     - `specHash` 结构体追加 `DockerPVC string `json:",omitempty"``（未启用持久化时 JSON 序列化完全不变，对现有无状态 Docker 及普通 DevBox **零 `specHash` 变动、零重启**）。
3. **Fail-Closed 检查（`internal/initroot/docker.go`）**：
   - `SetupGuestDocker` 检查 `/mnt/.devbox-docker` 是否仍为挂载点（读取 `/proc/self/mountinfo`）：若仍挂载，说明宿主机 `docker-nri` 未升级支持 `data-mount` 剥离，立即返回明确错误拒绝启动，防止原始 `overlay2` 盘暴露进容器。
4. **重置、超期回收与文档命名同步**：
   - `executeResetRootDisk`（`devboxoperation_controller.go`）：删除 `<name>-rootdisk` 时同步删除 `<name>-docker` PVC 并清空 `status.dockerDiskPVC`。
   - `releaseExpired`（`devbox_retention.go`）：停机超期释放时对 `<name>-docker` 执行与 `<name>-rootdisk` 完全一致的回收策略（`ReclaimDelete` 或 `moveToTrash` 移交 `voltrash`）。
   - 将仓库中所有注释与文档（`README.md`、`docs/crd.md`、`docs/deployment.md`、`docs/security.md`、`docs/design/docker-in-devbox-plan.md`、`charts/devbox/values.yaml` 及 Go 注释）中的 `docker-broker` 引用统一更新为 **`scclabs/docker-nri`**。

---

## 7. 分阶段实施清单（Milestones）

### M1：`scclabs/docker-nri` 更名重构与持久化支持（发布 `v0.2.0`）
1. GitHub 仓库更名：`gh repo rename docker-nri -R scclabs/docker-broker`，本地同步更新远程地址、模块名 `github.com/scclabs/docker-nri`、`cmd/docker-nri`、`charts/docker-nri` 与 GitHub Actions 发布流水线。
2. 实现 `data-mount.<c>` 接管与剥离、确定性 `p-<hash>` `podKey`、`overlay2` 驱动切换、规范化路径哈希 `bindKey` + `.docker-nri-binds.json` 自愈、`StopContainer` 提前优雅停机及遗留 `/opt/docker-broker` 清理。
3. 补齐单测，发布公开镜像 `ghcr.io/scclabs/docker-nri:0.2.0` 与 Chart `oci://ghcr.io/scclabs/charts/docker-nri:0.2.0`。
4. 在开发集群卸载旧 `kube-system/docker-broker` Release，安装 `kube-system/docker-nri` DaemonSet，并清理旧 GHCR 包。

### M2：`scclabs/devbox` 升级与命名同步
1. 修改 `api/v1alpha1/constants.go`、`devbox_types.go` 并执行 `make manifests generate` 更新 CRD。
2. 修改 `internal/controller/devbox_pod.go`、`devbox_lifecycle.go`、`devbox_controller.go`、`devboxoperation_controller.go`、`devbox_retention.go`、`internal/webhook/v1alpha1/devbox_webhook.go` 与 `internal/initroot/docker.go`。
3. 全局同步文档与注释中的 `scclabs/docker-nri` 名称，补齐单测与 envtest，通过 `make manifests generate fmt vet && make helm-lint && make lint && make test`。

### M3：开发集群端到端验收（AC-1 ~ AC-6）

| 编号 | 验收场景 | 通过判据 |
| --- | --- | --- |
| **AC-1** | **`docker-nri` 切换与双模无感兼容** | `kube-system/docker-nri` 全节点就绪且节点无 `/opt/docker-broker` 残留；存量在线 DevBox 零重启；不填 `dataDisk` 的 Docker DevBox 仍走宿主机 `containerd-snapshotter` 极速模式。 |
| **AC-2** | **容器内隐藏与 PSA 合规** | 配置 `dataDisk: { size: 20Gi }` 创建 DevBox：PSA `baseline` 零告警准入；容器内 `ls /mnt/.devbox-docker` 不存在、`mount` 无裸块盘暴露；`docker info` 显示 `Storage Driver: overlay2`。 |
| **AC-3** | **跨关机与跨节点全量持久化** | 内层执行 `docker build -t local/keep:v1`、`docker volume create v1`、`docker run -d --restart=unless-stopped --name web -v /workspace/html:/html ...` 并在另一容器可写层写入文件；执行 `Stopped` 关机再修改 `nodeSelector` **强制跨节点开机**：`local/keep:v1`、`v1`、停止容器中的可写层文件以及自动拉起的 `web` 容器（含 `-v /workspace/html` 绑定）**100% 原样存在且正常工作**。 |
| **AC-4** | **`DevBoxCommit` 与 `Rebase` 隔离** | 在线执行 `DevBoxCommit`：快照与增量层不包含任何 Docker 镜像/容器字节；执行离线 `Rebase` 切换 DevBox 基础镜像后开机，`<name>-docker` 中的镜像与容器依然完整保留。 |
| **AC-5** | **在线扩容与硬配额隔离** | 将 `spec.docker.dataDisk.size` 从 `20Gi` 调大至 `30Gi`，PVC 与内层 `docker info` 可用空间在线扩容生效；写满 `30Gi` 时仅内层报 `no space left on device`，DevBox 自身根盘 `/workspace` 读写正常且不触发 kubelet 驱逐。 |
| **AC-6** | **无 `EBUSY` 停机摘盘与回收联动** | 内层有活跃读写容器时执行 `Stopped`，Pod 在 30s 内干净退出、CSI 卷无 `FailedUnmount`/`EBUSY` 告警；执行 `ResetRootDisk` 时 `<name>-rootdisk` 与 `<name>-docker` 同步清理重建。 |
