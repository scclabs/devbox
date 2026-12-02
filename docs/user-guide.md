# 用户使用指南与场景示例

本文档从使用者（机器学习研发人员 / 平台用户与运维管理员）视角，汇总 **DevBox** 的公开使用场景、功能操作方法、注意事项与可直接套用的 YAML 示例。

> 若需要深入了解底层切根原理、CRD 字段全表或架构设计，请参阅 [架构总览](architecture.md)、[Operator 与 CRD 规范](operator-and-crd.md)、[持久化与镜像提交机制深潜](persistence-and-commit.md) 与 [接入体系与安全边界](access-and-security.md)。

---

## 目录

- [1. 场景速查与示例清单](#1-场景速查与示例清单)
- [2. 快速开始](#2-快速开始)
- [3. 常见 DevBox 规格与挂载场景](#3-常见-devbox-规格与挂载场景)
- [4. 交互式接入（SSH / HTTP 与 gRPC 端口）](#4-交互式接入ssh--http-与-grpc-端口)
- [5. 开关机、重启、重置系统盘与计量自动化](#5-开关机重启重置系统盘与计量自动化)
- [6. 将开发环境固化为容器镜像（DevBoxCommit 与 Rebase）](#6-将开发环境固化为容器镜像devboxcommit-与-rebase)
- [7. 大镜像启动加速与节点预热（Prepull & ImagePrewarm）](#7-大镜像启动加速与节点预热prepull--imageprewarm)
- [8. 权限体系（RBAC）与安全提示](#8-权限体系rbac与安全提示)
- [9. 单机多卡模型微调实践与场景边界](#9-单机多卡模型微调实践与场景边界)
- [10. 常见问题排查（FAQ）](#10-常见问题排查faq)

---

## 1. 场景速查与示例清单

| 使用场景 | 核心功能点 | 示例文件 |
| --- | --- | --- |
| **GPU 算法开发机（主力场景）** | 单/多卡 GPU、Guaranteed QoS、共享存储 PVC、SSH 网关、TensorBoard、Kueue 抢占队列与运行计量 | [devbox-pytorch.yaml](../deploy/examples/devbox-pytorch.yaml) |
| **单机多卡模型微调（LoRA / SFT）** | 多卡 GPU（如 4×/8×）、大容量 `/dev/shm`、只读底座模型 + 读写 Checkpoint 卷、`HF_HOME` 重定向、TensorBoard、训练不断线固化 | [devbox-finetune.yaml](../deploy/examples/devbox-finetune.yaml) |
| **纯 CPU 调试机 / 按需冷创建** | 不申请 `nvidia.com/gpu`、无 NVIDIA 运行时依赖、初始 `desiredState: Stopped` 预分配系统盘、闲置自动关机 | [devbox-cpu-minimal.yaml](../deploy/examples/devbox-cpu-minimal.yaml) |
| **模型推理与多端口调试（HTTP + gRPC）** | 只读权重共享盘（`readOnly: true`）、同时暴露 HTTP 与 gRPC 服务、可用区（`zone`）与污点容忍 | [devbox-inference-grpc.yaml](../deploy/examples/devbox-inference-grpc.yaml) |
| **运行中在线保存镜像（不中断进程）** | `consistency: Sync`、CSI `VolumeSnapshot`、`zstd` 压缩、包缓存清理、路径排除 | [devbox-commit.yaml](../deploy/examples/devbox-commit.yaml) |
| **停机离线固化并 Rebase 瘦身** | `consistency: OfflineOnly`、`zstd:chunked`、`rebaseDevBox: true`、节点自动预热 `prewarmNode: true` | [devbox-commit-offline-rebase.yaml](../deploy/examples/devbox-commit-offline-rebase.yaml) |
| **集群级热门基础镜像预热（管理员）** | 0 GPU 并发拉取、`pinImage: true` 防止 kubelet GC 清理、新节点自动补齐 | [image-prewarm.yaml](../deploy/examples/image-prewarm.yaml) |
| **Kustomize 基础 Sample** | 开箱可用的 `DevBox` / `DevBoxCommit` / `DevBoxOperation` / `ImagePrewarm` 最小配置 | [config/samples/](../config/samples/) |

---

## 2. 快速开始

### 2.1 前置条件

1. 集群已安装 DevBox Operator 与 CRD。`spec.image` 锁定与 `rootDisk.storageClassName` 不可变保护（见 3.5）还需要注册准入 Webhook：Helm Chart 默认 `webhook.enabled: false` 且不渲染 `ValidatingWebhookConfiguration`，需由平台另行注册（参考 `config/webhook`）。
2. 目标命名空间可用以下基础设施：
   - **块存储 StorageClass**（推荐 `ReadWriteOnce`，如 `block-nvme`），若需运行中在线 Commit 需配套 `VolumeSnapshotClass`（如 `csi-rbdplugin-snapclass`）。
   - 如需保存镜像到仓库，需配置好镜像推送凭证 Secret（或由平台自动注入）。
3. 准备本地 SSH 公钥（例如 `~/.ssh/id_ed25519.pub`）。

### 2.2 创建并连接第一台 DevBox

以 [devbox-pytorch.yaml](../deploy/examples/devbox-pytorch.yaml) 为例：

1. 将文件中的 `spec.access.ssh.authorizedKeys` 替换为你自己的 SSH 公钥，按需调整 `storageClassName`、`resources.limits`、`nodeSelector`（GPU 型号节点标签）与 `volumes`（若暂无共享 PVC 可先删除 `volumes` 段）。
2. 提交创建：

```bash
kubectl apply -f deploy/examples/devbox-pytorch.yaml
```

3. 观察状态推进（`Pending` → `Starting` → `Running`）：

```bash
kubectl get devbox kcs-pytorch-dev -w
```

当 `PHASE` 变为 `Running` 后，查看访问端点与详细信息：

```bash
kubectl get devbox kcs-pytorch-dev -o yaml
```

在 `status.serviceName` 中可以看到稳定后端的 Service 名称（存在接入端口时等于 DevBox 名称）：
- `status.serviceName` 指向同命名空间的 ClusterIP Service，端口带 `appProtocol: ssh/http/grpc`；只要开发机声明了任一接入端口，该 Service 就跨开关机保留。
- 平台为 Operator 配置了接入网关（`--access-http-gateway` / `--access-ssh-gateway`）时，外部 SSH 连接串与自定义端口 URL 发布在 `status.endpoints.ssh` / `status.endpoints.ports`（`kubectl get devbox` 的 `SSH` 列即为前者）；未配置时该字段留给负责路由的其他组件。
- 未部署北向网关的纯净集群，可直接 `kubectl port-forward svc/<name> 2222:22 6006:6006` 访问（按实际声明的端口调整）。

---

## 3. 常见 DevBox 规格与挂载场景

### 3.1 GPU 开发机 vs 纯 CPU 开发机

`spec.resources` 是标准的 Kubernetes `corev1.ResourceRequirements`，通常只需填写 `limits`：

```yaml
spec:
  resources:
    limits:
      cpu: "8"
      memory: 32Gi
      nvidia.com/gpu: "1"
  nodeSelector:
    nvidia.com/gpu.product: RTX-4090   # GPU 型号通过节点标签选择（键名以集群实际标签为准）
```

- **规格默认值**：省略 `requests` 时控制器把 `limits` 镜像为 `requests`（Guaranteed QoS），避免训练过程中因节点内存压力被驱逐；整段 `resources` 留空时，若 DevBox 带有 `workspace.scclabs.dev/instance-type` 注解/标签，容器资源由外部 Pod Mutating Webhook 按 flavor 注入，否则应用 `4 CPU / 8Gi` 默认值。
- **GPU 开发机（`limits` 中 `nvidia.com/gpu > 0`）**：
  - Operator 自动为 Pod 设置 `runtimeClassName: nvidia`。
  - GPU 型号没有专用字段：用 `spec.nodeSelector` 匹配节点标签，需要「多个型号任选其一」时用 `spec.scheduling.affinity` 的 `nodeAffinity` `In` 表达式。
- **`/dev/shm` 共享内存**：始终是内存型 `emptyDir`（`medium: Memory`），防止 PyTorch `DataLoader` 多进程与 NCCL 报错：
  - 大小只由工作负载声明：`spec.shmSizePercent` 为容器内存上限的百分比（1–100，默认 50）。tmpfs 页本就计入容器内存上限，该值只是共享内存可占用的上限，不额外申请内存；`InstanceType` 规格不再携带 `/dev/shm` 大小。
  - 已知 `resources.limits.memory` 时控制器直接写入 `sizeLimit = limits.memory × shmSizePercent%`，Pod YAML 所见即所得；资源由外部 Pod Mutating Webhook 按 `instance-type` 注入（控制器看不到内存上限）时，`devbox-init` 以 `--shm-size-percent` 在启动时按容器 cgroup 内存上限的同一百分比 remount `/dev/shm`。
  - `instance-type` 同时出现在标签与注解时以标签为准（与 workspace Webhook 一致）。
  - 给出 `limits` 时 `devbox-init` 初始化容器镜像主容器的 CPU/内存规格，Pod 保持 Guaranteed QoS。
- **纯 CPU 开发机（不申请 `nvidia.com/gpu`）**：
  - 不要求 GPU 节点，不设置 `nvidia` RuntimeClass，适合代码阅读、数据预处理、CPU 编译测试。
  - 同样拥有完整的 rootfs 持久化、`/dev/shm`、SSH 与自定义端口。参见 [devbox-cpu-minimal.yaml](../deploy/examples/devbox-cpu-minimal.yaml)。

### 3.2 创建时先准备磁盘暂不开机（`desiredState: Stopped`）

创建 `DevBox` 时若将 `spec.desiredState` 设为 `Stopped`：
- 控制器会提前创建好根盘 PVC（`<name>-rootdisk`）与共享 Service，确保后端锚点提前固定；配置了接入网关时北向路由也随之创建；SSH HostKey Secret（`<name>-hostkey`）在首次开机时生成，此后跨开关机保持不变；
- **不会创建 Pod，不会占用 GPU/CPU 算力，也不会开启计量段**；
- 需要使用时再开机（见第 5 节）。

### 3.3 挂载共享存储（数据集 / 模型权重）

通过 `spec.volumes` 可挂载同命名空间下已有的 `ReadWriteMany`（或节点可挂）PVC：

```yaml
spec:
  volumes:
    - name: shared-datasets
      persistentVolumeClaim:
        claimName: team-datasets
      mountPath: /workspace/datasets
      readOnly: false
    - name: model-weights
      persistentVolumeClaim:
        claimName: shared-models
      mountPath: /models
      readOnly: true
```

> **重要特性**：`spec.volumes` 挂载的共享目录是独立子挂载，**不会被 `DevBoxCommit` 打包进容器镜像**。请把代码/数据放在共享卷或独立目录中，只把操作系统库、Conda/Python 依赖等放进根盘。

### 3.3.1 `/workspace` 不再单独挂载

v0.8 起 `spec.rootDisk.persistWorkspace` 与默认的根盘 `/workspace` 子路径挂载一并移除（见 [v0.8 ADR](design/v0.8-api-streamlining.md)）：

- 控制器**不会**为 `/workspace` 做任何额外挂载，它与 `/root`、`/opt` 一样是 OverlayFS 根的一部分（保存在根盘 `upper/` 中）：
  - 停机/开机、重启、换节点均保留；
  - **会**被 `DevBoxCommit` 打包进镜像，如需排除请在 `excludePaths` 中加入 `workspace/**`；
  - Commit + Rebase、`DevBoxOperation` `Rebase` 或 `ResetRootDisk` 时与其他根文件系统改动**一起清空**。
- 需要独立于镜像与根盘生命周期的代码/数据目录（不进镜像、Rebase/重置后仍保留、可多实例共享），请在 `spec.volumes` 中显式挂载 PVC，例如 `mountPath: /workspace`。
- **存量实例迁移**：由旧版本创建、根盘中存在 `workspace/` 子目录的实例，下次开机时 `devbox-init` 会自动把它移入 `upper/workspace`，内容仍出现在 `/workspace`；若此前 `/workspace` 在根文件系统中已有内容，旧数据会出现在 `/workspace/rootdisk-workspace`。

### 3.4 自定义启动命令、环境变量与调度约束

- **`spec.command` / `spec.args`**：留空或镜像默认 CMD 为裸 Shell（如 `/bin/bash`、`sh`、`zsh`）时，DevBox 会自动回退为 `sleep infinity` 以保持容器常驻可连接；若镜像本身需要启动守护进程或自定义训练前初始化脚本，可显式指定 `command`/`args`。
- **`spec.env`**：可注入 `HF_ENDPOINT`、`NCCL_DEBUG` 等环境变量（最多 128 项）。注意：**以 `DEVBOX_` 开头的变量名由系统保留**，CRD 与 Webhook 会拒绝用户覆盖。
- **调度控制**：
  - `spec.zone`：自动映射为 `topology.kubernetes.io/zone`。
  - `spec.nodeSelector`：与 `zone` 合并，冲突时以 `spec.nodeSelector` 优先；GPU 型号即通过它匹配节点标签。
  - `spec.scheduling`：`stickyNodeAffinity`（默认 `true`，优先回到上次节点复用镜像缓存）、`prepull`（`Auto | Always | Never`）与自定义 `affinity`（标准 Kubernetes `Affinity`，如多 GPU 型号的 `nodeAffinity` `In` 表达式，与粘性节点 / 预拉取节点偏好合并）。
  - `spec.tolerations`：透传至 Pod，便于调度到带专用 GPU 污点的节点。

### 3.5 创建后哪些字段可改、哪些不可变？

| 字段 | 创建后能否修改 | 说明 |
| --- | --- | --- |
| `resources` / `shmSizePercent` | 可改 | 修改后会重建 Pod 生效，rootdisk 内容完整保留 |
| `volumes` / `env` / `command` / `nodeSelector` / `tolerations` | 可改 | 修改后重建 Pod 生效 |
| `access.ssh.authorizedKeys` | 可改 | **热更新**：直接刷新 Secret，不重启运行中的 Pod；但从空变为非空（或清空）会开启/关闭 SSH 服务并重建 Pod |
| `access.ports` | 可改 | 修改端口会同步更新共享 Service 的端口与 `appProtocol`，并按需重建 Pod；配置了接入网关时北向路由跟随收敛 |
| `rootDisk.size` | **仅允许扩容** | 不可缩小，支持在线/离线向底层 CSI 扩容 |
| `rootDisk.storageClassName` | **根盘存在期间不可变**（Webhook 校验） | 需先通过 `DevBoxOperation` `ResetRootDisk` 删除根盘后才能更换；已存在的 PVC 始终保持原 StorageClass |
| `spec.image` | **根盘创建后锁定** | 一旦绑定 `status.activeImageDigest`，直接修改会被 Webhook 拒绝，必须通过「Commit + Rebase」或 `DevBoxOperation`（`Rebase` / `ResetRootDisk`）切换；未注册 Webhook 时修改虽能写入，但新镜像摘要与锁定摘要不一致，开机会以 `ImageResolutionFailed` 失败 |

---

## 4. 交互式接入（SSH / HTTP 与 gRPC 端口）

### 4.1 SSH 接入（VS Code / Cursor Remote-SSH）

1. 在 `spec.access.ssh.authorizedKeys` 中填入公钥（非空即启用 SSH，无需额外开关；留空即关闭）：

```yaml
access:
  ssh:
    authorizedKeys:
      - "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI... user@laptop"
    # 外部 SSH 网关路由不在 DevBox 中声明：平台为 Operator 配置了 SSH 网关时，
    # Operator 自动创建 SSHRoute，并在 status.endpoints.ssh 发布连接串。
```

2. **HostKey 持久化**：DevBox 会在同命名空间自动生成 `<name>-hostkey` Secret 并跨关机/迁移节点永久复用，因此再次开机不会出现客户端 `REMOTE HOST IDENTIFICATION HAS CHANGED` 告警。如需主动轮换，直接删除该 Secret 再重调谐即可。
3. **动态增删公钥不中断连接**：向 `authorizedKeys` 追加或删减公钥不会重建 Pod，下一次 SSH 登录即刻生效。
4. **注意**：`devbox-init` 内置的 Go SSH 服务只接受公钥认证（`authorizedKeys`），不提供用户名与密码登录；`direct-tcpip` 本地端口转发（`ssh -L`）只允许转发到回环地址（`localhost` / `127.0.0.0/8` / `::1`），且不实现 SFTP 子系统，依赖 SFTP 的工具（如 VS Code / Cursor Remote-SSH 的文件传输）请改用 `spec.access.ports[]` 暴露的 Web 端口（如 code-server）。

**在本地 `~/.ssh/config` 中配置（结合 SSHGateway 时）**：

```sshconfig
Host my-pytorch-dev
  HostName <gateway-host>
  Port <gateway-port>
  User <网关路由用户名，即 status.endpoints.ssh 中的 <devbox>-<namespace>>
  IdentityFile ~/.ssh/id_ed25519
```

### 4.2 在容器内自行运行 Web 服务

0.5.0 起 DevBox 不再内置托管 JupyterLab。如需使用 JupyterLab，请在镜像或启动命令中自行安装并以 `--ip=0.0.0.0` 启动，再通过 `spec.access.ports` 暴露端口（见 4.3 节）；Token / 密码由镜像或用户进程自行管理。

### 4.3 自定义 HTTP 与 gRPC 调试端口

通过 `spec.access.ports` 最多可暴露 16 个端口（`ssh` 为保留端口名）：

```yaml
access:
  ports:
    - name: tensorboard
      port: 6006
      protocol: HTTP
    - name: triton-grpc
      port: 8001
      protocol: GRPC
```

- 每个端口都会发布到共享 Service 上，并声明标准 `appProtocol`（`HTTP` → `http`，`GRPC` → `grpc`）；配置了 HTTP 网关时 Operator 据此分别生成 `HTTPRoute` / `GRPCRoute`，并在 `status.endpoints.ports` 发布 `https://...` 与 `grpcs://...` 地址。
- **重要细节**：即使 DevBox 处于关机（`Stopped`）状态，Operator 仍会保留 Service 与伴生路由，确保你的域名、SSH 路由用户名与书签长期固定，开机即通。

---

## 5. 开关机、重启、重置系统盘与计量自动化

### 5.1 开关机：修改 `spec.desiredState`

开关机只有一种方式——声明式修改 `spec.desiredState`（适合 Declarative GitOps、脚本或上层平台调用，可重复下发）：

```bash
# 关机（立即释放 Pod/GPU，保留 rootdisk PVC、SSH HostKey 和路由）
kubectl patch devbox kcs-pytorch-dev --type=merge -p '{"spec":{"desiredState":"Stopped"}}'

# 开机（也用于闲置关机或被抢占后恢复）
kubectl patch devbox kcs-pytorch-dev --type=merge -p '{"spec":{"desiredState":"Running"}}'
```

停机后 `status.phase` 为 `Stopped`，`status.stopReason` 说明原因：`UserStopped`（用户关机）、`IdleTimeout`（闲置自动关机）或 `Preempted`（被抢占）。闲置关机与抢占时控制器会把 `spec.desiredState` 一并改写为 `Stopped`，因此 `spec` 与 `status` 始终一致（`kubectl get devbox -o wide` 的 `State` / `StopReason` 列可直接查看）。

### 5.2 重启、重置系统盘与变基：`DevBoxOperation`

重启、重置系统盘与变基属于命令式一次性操作，通过创建不可变的 `DevBoxOperation` CR 触发（每次操作一个新对象，`metadata.generateName` 便于重复下发；可用 `ttlSecondsAfterFinished` 自动清理）：

```bash
# 重启容器（删除并重建 Pod，保留全部根盘数据；要求 desiredState=Running）
kubectl create -f - <<'EOF'
apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBoxOperation
metadata:
  generateName: kcs-pytorch-dev-restart-
spec:
  devBoxName: kcs-pytorch-dev
  type: Restart
  ttlSecondsAfterFinished: 3600
EOF

# 重置系统盘（仅在 Stopped / Failed 状态下允许！）
kubectl create -f - <<'EOF'
apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBoxOperation
metadata:
  generateName: kcs-pytorch-dev-reset-
spec:
  devBoxName: kcs-pytorch-dev
  type: ResetRootDisk
EOF

# 查看操作结果
kubectl get devboxoperation
```

- **`Restart`**：删除并重建 Pod，根盘完整保留；若存在 `status.pendingRebaseImage` 则在本次重启时完成 Rebase。仅对 `Running` / `Failed` 阶段的开发机生效，启动中（`Pending` / `Starting`）会以 `DevBoxNotRunning` 失败。
- 同一开发机上的多个操作按创建顺序串行执行：执行中的操作为 `Running`，排队的操作为 `Pending`。
- **`ResetRootDisk`**：删除 `<name>-rootdisk` PVC（包括 `/workspace` 在内的全部根文件系统改动，见 3.3.1）并清空 `status.activeImageDigest`、`status.pendingRebaseImage` 与 `status.lastNodeName`——这是**不通过 Commit 直接切换 `spec.image` 基础镜像**的途径；DevBox 不处于 `Stopped` / `Failed` 时操作会以 `DevBoxNotStopped` 失败。
- **`Rebase`**：可选 `spec.targetImage`（省略时为当前 `spec.image`），在下次启动时清空 `upper/`（同样清空 `/workspace`，仅 `spec.volumes` 保留）并切换到新底座，完成后控制器把 `spec.image` 改写为该镜像；运行中的开发机会立即重建 Pod 生效。

### 5.3 抢占式（Spot）实例中断行为

DevBox **没有** `spot` / `preemptible` 字段：是否跑在抢占式容量上由平台调度层决定，通常是 Kueue 队列标签 `kueue.x-k8s.io/queue-name: spot`，再由外部 Pod Mutating Webhook 按 `workspace.scclabs.dev/instance-type` 注入 spot 节点的 `nodeSelector` / `tolerations`（也可在 `spec.nodeSelector` / `spec.tolerations` 中直接声明）。控制器对任何队列的回收都一视同仁。

当 DevBox 的 Pod 被抢占或驱逐（`Reason=Preempted|Evicted`、`DisruptionTarget=True`），或所在节点被打上 `node.kubernetes.io/out-of-service:NoExecute` 污点时：
1. kubelet 向容器发送 SIGTERM。`devbox-init` 立即开始把脏页刷到根盘，同时给你的进程 **20 秒**退出；超时后强杀进程组，刷新 opaque 索引并做最终 `syncfs`。Pod 的 `terminationGracePeriodSeconds` 固定为 **30 秒**，保证最终落盘在 kubelet 发出 SIGKILL 之前完成。
2. DevBox 转为 `Stopped`，`status.stopReason: Preempted`，设置 `Preempted=True` Condition 与 `Warning Preempted` Event；控制器同时把 `spec.desiredState` 推进为 `Stopped`。
3. 当前计量段立刻闭合（`endReason: Preempted`），系统盘与共享盘完整保留，并开始停机保留期倒计时。
4. **控制器不会在后台自动拉起被抢占的实例**（避免反复争抢资源或产生非预期占用）；需要继续工作时把 `spec.desiredState` 改回 `Running` 即可在同一块根盘上重新调度。

**使用 Spot 的前提与注意事项**：
- **根盘必须是网络块存储**（如 Ceph RBD `block-nvme`、VAST `block-vast-cs`）。若 `rootDisk.storageClassName` 指向节点本地盘（local PV / hostPath 类 CSI），节点被回收即意味着根盘数据丢失。
- 节点被突然回收（未经过正常驱逐）时，RWO 卷可能需要等待 `out-of-service` 污点或约 6 分钟的强制 detach 后才能挂到新节点，期间重新开机会停留在 `Starting`。
- 只有**文件系统状态**会被保留：内存中的进程（Jupyter kernel、tmux 会话、训练进程）在回收后必然丢失。长时训练请定期把 Checkpoint 写到 `spec.volumes` 挂载的共享 PVC，或改用 `TrainJob`。
- 不响应 SIGTERM 的进程在 20 秒后被强杀，其尚未 `write` 的用户态缓冲数据无法保证落盘。

> Pod 失败、命令退出、镜像解析失败等真实故障不属于停机：`status.phase` 为 `Failed`，`spec.desiredState` 保持 `Running`，现场 Pod 保留供排障，也不计入停机保留期；修复后可通过 `DevBoxOperation` `Restart` 重建。

### 5.4 闲置自动关机与超期数据保留（GC）

- **闲置自动关机（`spec.lifecycle.idleShutdownMinutes`）**：
  - 设置大于 0 的分钟数后，若自开机或最近一次 `devbox.scclabs.dev/last-active` 活跃时间起超过该阈值未活跃，DevBox 会自动将实例关机（`stopReason: IdleTimeout`）并闭合当前计量段（`endReason: IdleTimeout`）。
- **停机后保留期（Operator 级配置，Helm `retention.daysAfterStop` / `--retention-days-after-stop`）**：
  - 由平台管理员统一配置，默认 `15` 天（`0` 表示永久保留不自动清理），`DevBox` 上没有对应字段。
  - 自实例进入 `Stopped`（任意 `stopReason`）起累计连续停机时间（可在 `status.scheduledReleaseTime` 查看预计清理时间）；在到期前 72 小时和 24 小时发送预警（`RetentionExpiring` Condition 与 `ShutdownRetentionExpiring` Event）。
  - 到期后根盘按 Helm `retention.reclaim` 处理：默认 `trash` 移入 voltrash 回收站缓冲期，`delete` 直接删除。
  - 重新开机后会清零停机计时并清除预警。

### 5.5 查看运行段计量明细

DevBox 每次进入 `Running` 都会在 `status.segments[]` 中开启一条计量段，停机/故障时记录闭合时长并累加至 `status.totalUsageSeconds`（纯资源使用时长台账，不含价格或费用，最多保留最近 256 条已闭合计量段）。

```bash
kubectl get devbox kcs-pytorch-dev -o jsonpath='{range .status.segments[*]}{.id}{"\t"}{.startTime}{"\t"}{.endTime}{"\t"}{.durationSeconds}s{"\t"}{.endReason}{"\n"}{end}'
```

---

## 6. 将开发环境固化为容器镜像（DevBoxCommit 与 Rebase）

当你通过 `apt`、`pip`、`conda` 或源码编译安装好了环境，只需提交一个 `DevBoxCommit` CR，即可把根盘增量层（`upper/`）流式打包追加到远端容器镜像，无需在宿主机挂载 Docker/containerd socket，也不必拉取数十 GB 基础镜像。

### 6.1 运行中在线热提交（不中断工作）

参见 [devbox-commit.yaml](../deploy/examples/devbox-commit.yaml)：

```bash
kubectl apply -f deploy/examples/devbox-commit.yaml
kubectl get devboxcommit commit-pytorch-flashattn-v1 -w
```

`consistency` 策略说明：
- **`Sync`（默认推荐）**：在运行中的 Pod 内执行文件系统落盘同步，然后通过 CSI `VolumeSnapshot` 创建临时只读克隆卷交由构建 Job 读取，无需停机。
- **`Freeze`**：通过 `fsfreeze` 短暂冻结根盘文件系统完成极高一致性快照后立即解冻（根盘使用 `--freeze-csi-drivers` 所列驱动、默认 `loop.csi.scclabs.dev` 共享存储时会自动升级为 `Freeze`）。
- **`OfflineOnly`**：仅在 DevBox 关机后构建；若创建时 DevBox 仍在运行，`DevBoxCommit` 会停留在 `Pending` 等待关机后自动开始。

### 6.2 停机离线固化并 Rebase 根盘

如果你在开发机中进行了多次升级安装，或希望把旧增量层压平为新的基础镜像（减少叠加层数并释放空间），建议先关机再使用 `rebaseDevBox: true`（参见 [devbox-commit-offline-rebase.yaml](../deploy/examples/devbox-commit-offline-rebase.yaml)）：

- **`rebaseDevBox: true`**：仅允许在离线 Commit 时使用。推送成功后会在源 DevBox 上标记 `status.pendingRebaseImage`，下次开机时自动将底层镜像切换为新镜像并清空旧 `upper/`，`status.rebaseCount` 加 1。
- **`prewarmNode`**：当 `rebaseDevBox: true` 时默认开启（`true`），在镜像推送成功后立即创建一次 `ImagePrewarm`，提前把新镜像拉回源 DevBox 上次所在节点，减少下次开机的冷启动等待。
- **压缩与裁剪**：
  - `compression`：支持 `zstd`（默认）、`gzip`、`zstd:chunked`。
  - `cleanPackageCache: true`（默认）：自动跳过 apt/pip 下载缓存，减小镜像体积。
  - `excludePaths`：按相对于根盘的 glob 排除不需要打入镜像的临时文件或大模型权重目录（当检测到大容量模型缓存 ≥ 5Gi 时，会发出 `LargeModelCache` 事件提醒）。
  - `changes`：叠加目标镜像的 `author`、`comment`、`env`、`workingDir`、`cmd`。

> **注意**：`DevBoxCommit.spec` 创建后完全不可变；同一台 DevBox 同时发起多个 `DevBoxCommit` 时，控制器会自动排队串行执行。

---

## 7. 大镜像启动加速与节点预热（Prepull & ImagePrewarm）

PyTorch/CUDA 基础镜像通常达到 15–30 GB。DevBox 提供两层机制缩短冷启动等待：

1. **DevBox 级缓存亲和与双阶段无卡预拉取（`spec.scheduling`）**：
   - `stickyNodeAffinity: true`（默认）：关机再开机时优先调度回上次运行节点（`status.lastNodeName`），复用本地镜像缓存。
   - `prepull: Auto`（默认，`Always` 强制 / `Never` 禁用）：当 GPU 开发机需要调度且满足预拉取条件时，先用 **0 GPU** 轻量 Pod 在节点完成基础镜像拉取，确认缓存就绪后再创建正式 GPU Pod，避免拉取镜像的数分钟空占昂贵 GPU 算力。是否为 GPU 开发机按 `spec.resources` 判断；通过 `workspace.scclabs.dev/instance-type` 由 Webhook 注入 GPU 的开发机看不到 GPU 请求，不会触发预拉取。可通过 `status.imageCacheState` 观察本次启动获取镜像的方式（进入 `Running` 后保留不变）。

2. **管理员级集群预热（`ImagePrewarm`）**：
   参见 [image-prewarm.yaml](../deploy/examples/image-prewarm.yaml)。支持对满足 `nodeSelector` / `tolerations` 的节点分批并发（`maxConcurrency`）预拉取指定镜像，且当集群新扩容节点匹配标签时自动补齐；开启 `pinImage: true` 后可运行极轻量（5m CPU / 8Mi 内存 / 0 GPU）哨兵 Pod 防止 kubelet 镜像垃圾回收（GC）误删热门基础镜像。

---

## 8. 权限体系（RBAC）与安全提示

DevBox 提供了两个可被多租户项目体系聚合的标准 `ClusterRole`：

- **`devbox-member-edit`**（开发成员）：允许创建/删除/修改/查看 `devboxes`、`devboxcommits` 与 `devboxoperations`（及读取 `/status`）。
- **`devbox-member-view`**（只读访客）：仅允许查看 `devboxes`、`devboxcommits`、`devboxoperations`（及 `/status`）。

集群级的 `ImagePrewarm` 不在上述两个项目角色中，由集群管理员管理。

在提交 `DevBoxCommit` 时，若平台配置了凭证隔离命名空间（默认 `--build-namespace-suffix=-build`），推送镜像所需 Registry Secret 的持久副本只保存在 `<ns>-build` 命名空间；构建 Job 仍在项目命名空间运行，只挂载按提交临时复制、构建结束即删除的 `<commit>-registry` Secret，开发机容器内不会出现推送凭证。

---

## 9. 单机多卡模型微调实践与场景边界

交互式开发与**单机多卡实验性微调**（如 LoRA / QLoRA / SFT、小规模 DPO、消融实验与梯度/显存调优）是 DevBox 的典型高频使用场景。对应可直接套用的示例清单见 [devbox-finetune.yaml](../deploy/examples/devbox-finetune.yaml)。

### 9.1 推荐实践要点

1. **多卡规格与 `/dev/shm` 配比**：
   - 在 `spec.resources.limits` 中按需申请 `nvidia.com/gpu`（如 `"4"` / `"8"`）、CPU 与内存；省略 `requests` 时控制器自动镜像为 `requests == limits`（Guaranteed QoS），防止微调进程因节点内存压力被驱逐。
   - PyTorch `DDP` / `FSDP` / `DeepSpeed` 多进程 `DataLoader` 与 NCCL 进程间通信强依赖共享内存。`/dev/shm` 默认为容器内存上限的 50%（例如 `memory: 128Gi` 对应 `/dev/shm` `64Gi`）；如需不同大小，请按显存与并发 `num_workers` 设置 `spec.shmSizePercent`（如 `80`）。
2. **存储分层：避免权重与 Checkpoint 撑爆根盘**：
   - **环境放根盘（rootdisk）**：CUDA 工具链、PyTorch、`deepspeed`、`peft`、`flash-attn` 等系统库与 Python 依赖留在根盘，便于跨机保留与 `DevBoxCommit` 固化。
   - **权重与样本放共享 PVC（`spec.volumes`）**：通过只读卷挂载底座权重（如 `/models`，`readOnly: true`），通过读写卷挂载数据集与 Checkpoint 输出目录（如 `/workspace`，`readOnly: false`，见 3.3.1）。
   - **重定向下载缓存环境变量**：在 `spec.env` 中配置 `HF_HOME=/workspace/cache/huggingface` 与 `TORCH_HOME=/workspace/cache/torch`，避免 Hugging Face / TorchHub 权重默认落入 `/root/.cache`，进而在提交镜像时触发 ≥ 5 GiB 的 `LargeModelCache` 体积告警并拖慢推送。注意：`/workspace` 需已通过 `spec.volumes` 挂载共享 PVC，否则缓存仍写入根盘 `upper/` 并会被打包进镜像。
3. **训练不断线导出环境镜像，无缝衔接大规模训练**：
   - 调试跑通单机 4 卡/8 卡微调脚本与超参后，可直接在训练运行中提交 `consistency: Sync` 的 `DevBoxCommit`，无需停掉当前微调实验即可把最终环境固化为 OCI 镜像。
   - 通过 `spec.access.ports` 暴露 TensorBoard（`6006/HTTP`）实时观察 Loss/梯度曲线；若在可抢占队列（如 Kueue `spot`）上跑长时微调，务必将 Checkpoint 定期保存到 `spec.volumes` 挂载的共享 PVC（如 `/workspace`），以便被抢占进入 `Stopped`（`status.stopReason: Preempted`）后重新开机并从最新 Checkpoint 续训（`resume_from_checkpoint`）。

### 9.2 与多机分布式训练（TrainJob）的明确边界

| 能力诉求 | 推荐产品 / 方式 | 原因说明 |
| --- | --- | --- |
| 环境调试、单机 1–8 卡 LoRA / SFT 交互式微调、实时改代码看指标 | **DevBox (`DevBox`)** | 全根盘持久化、SSH/HTTP 直连、TensorBoard 实时观测、支持随时暂停与固化镜像 |
| **多机多卡分布式训练**（跨节点 Gang Scheduling、RDMA 自动注入、多机 AllReduce 容错恢复） | **DevBoxCommit 固化镜像 → 投递 TrainJob (`TrainTask`)** | DevBox 非目标明确不包含跨节点拓扑编排；应在单机 DevBox 验证好依赖与单卡/单机脚本后，通过 `DevBoxCommit` 出包交由 `TrainJob` 无人值守扩机跑全量训练 |
| **长期无人值守周期性微调流水线** | **CI / 工作流编排 + `TrainTask`** | DevBox 面向人机交互式工作区，受 `idleShutdownMinutes` 等交互保护约束 |

---

## 10. 常见问题排查（FAQ）

1. **为什么修改 `spec.image` 时被 Webhook 拒绝？**
   - 当根盘已创建并绑定了 `status.activeImageDigest` 后，强行更换基础镜像会让已有 `upper/` 中的动态库路径与新底层系统错位。
   - **解决**：如果希望保留当前系统环境并切换基础镜像，请先关机后创建 `rebaseDevBox: true` 的 `DevBoxCommit`；如果只想换底座而不需要旧根盘改动，创建 `type: Rebase`（指定 `targetImage`）的 `DevBoxOperation`；如果连旧根盘也不需要，先关机再创建 `type: ResetRootDisk` 的 `DevBoxOperation`（见 5.2），然后再修改 `spec.image` 开机。

2. **`ResetRootDisk` 操作失败，`reason: DevBoxNotStopped`？**
   - 仅支持在 `Stopped` 或 `Failed` 阶段重置根盘。请先关机并等待 `status.phase` 变为 `Stopped` 后，重新创建一个 `DevBoxOperation`（`spec` 不可变，失败的对象不会重试）。

3. **DevBox 启动后很快变为 `Failed`（`the devbox command exited successfully`）？**
   - 镜像自定义的 `spec.command` 执行完即退出（DevBox 需要一个前台常驻进程作为 PID 1 托管目标）。如果只需交互式开发，请移除短命令或改为长驻进程（例如 `sleep infinity`）。

4. **`DevBoxCommit` 一直处于 `Pending`？**
   - 可能原因包括：(a) 同一台 DevBox 上已有更早的 `DevBoxCommit` 正在执行（自动排队互斥）；(b) 设置了 `consistency: OfflineOnly` 但目标 DevBox 尚未关机；(c) 当前节点暂不支持在线 CSI 快照且处于等待中。通过 `kubectl describe devboxcommit <name>` 查看 `status.message` 与 Events 即可确认。

5. **集群只有 GPFS / NFS 等共享文件系统、没有块存储 CSI 怎么办？**
   - 平台管理员可另行部署独立的 [`scclabs/loop-csi`](https://github.com/scclabs/loop-csi) 驱动，以共享存储上的稀疏 `disk.img` 承载根盘，并把 `spec.rootDisk.storageClassName` 指向它的 StorageClass，详见 [共享存储承载 `disk.img` 根盘：DevBox 对接 loop-csi](shared-storage-disk-img.md)。
