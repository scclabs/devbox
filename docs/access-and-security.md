# 接入体系与安全边界

机器学习开发机同时面向**终端重度用户**（VS Code / Cursor Remote-SSH、PyCharm 远程解释器、`scp`/`rsync`）与**浏览器交互用户**（JupyterLab、TensorBoard、Gradio/Streamlit 端口预览），且用户默认在容器内拥有 `root` 身份以执行 `apt install` 等系统级包管理。因此，DevBox 必须同时提供顺滑的接入体验与清晰的宿主机隔离防线。

---

## 1. SSH 直连架构（VS Code / Cursor Remote-SSH 完备支持）

### 1.1 为什么采用主容器内 SSH 而非 Sidecar

在 `forgeai` 早期针对 Agent 的 `Sandbox` 模型中，SSH 运行在独立的 `sshd` Sidecar 容器里，只与主容器共享挂载的数据卷。对于机器学习开发机而言，Sidecar 模式有两个致命缺陷：
1. SSH 会话进入的是 Sidecar 镜像，**看不到主容器内安装的 Conda/Python 环境、CUDA 工具链以及持久化 `upper/` 系统盘**；
2. 无法直接查看、调试或 `gdb`/`py-spy` attach 主容器正在跑的训练进程。

在 DevBox 中，`sshd` 直接由 `devbox-init` 在 `pivot_root` **之后的同一容器根文件系统与进程/GPU 命名空间**中拉起：
- 若用户基础镜像已安装 OpenSSH Server（`/usr/sbin/sshd`），`devbox-init` 生成独立配置 `/run/devbox/sshd_config` 启动它，不污染 `/etc/ssh/sshd_config`；
- 若用户基础镜像是未装 `openssh-server` 的极简镜像，`devbox-init` 内置基于 Go `golang.org/x/crypto/ssh` + SFTP + 本地端口转发的内嵌 SSH 服务兜底（确保任意镜像开箱即连，且支持 VS Code Remote Server 下载与连接）。

### 1.2 持久化 HostKey 与登录凭据

1. **HostKey 跨重启不变**：Operator 在创建 `DevBox` 时生成一对 `ed25519` 主机密钥存入 `<devbox>-hostkey` Secret（键 `ssh_host_ed25519_key` 与 `ssh_host_ed25519_key.pub`）。北向网关按 `<backend-service>-hostkey` 契约读取该 Secret 做严格主机密钥校验。开发机无论开关机多少次、跨多少台 GPU 节点重新调度，客户端 `known_hosts` 永不报警。
2. **双认证模式**：
   - 公钥登录：`spec.access.ssh.authorizedKeys`（`+listType=set`）是受管公钥集合。`devbox` 只写入用户声明的公钥；当集群安装了 `sshgw` 时，由 `kubeport` 的投射层以独立 SSA `fieldManager` 把网关身份公钥并入同一集合，关闭网关暴露时仅需移除该 `fieldManager` 的 ownership，用户公钥毫发无损。
   - 可选密码登录：当配置 `passwordSecretRef` 时同步设置目标用户密码哈希，兼容传统控制台展示掩码密码与一键复制 SSH 命令的交互习惯。

### 1.3 南向后端契约与北向网关协同

`devbox` 只负责南向契约，不在集群内投射任何路由：

1. **稳定后端锚点**：Operator 在开发机命名空间创建 ClusterIP `Service/<devbox>`，端口 `ssh`（22）、`jupyter`（默认 8888）与 `spec.access.ports[]` 自定义端口，并分别声明标准 `appProtocol: ssh` / `http` / `grpc`。开发机处于 `Stopped` / `Interrupted` 时该 Service 保留，上层路由的后端引用始终有效。
2. **北向路由由 `kubeport` 动态组装**：`kp-apiserver-projection` 依据 `status.serviceName` 与 Service 的 `appProtocol` 投射伴生 `SSHRoute`、`HTTPRoute` / `GRPCRoute`（无 Gateway API 时回退 `Ingress`），并携带指向 `DevBox` 的 `ownerReferences`；开发机删除时由 Kubernetes GC 级联清理。
3. **独立部署拓扑**：纯净 K8s 集群不安装 `sshgw`、Ingress Controller 或 Gateway API 时，`devbox` 仍可零报错运行，通过 `kubectl port-forward svc/<devbox> 2222:22 8888:8888` 直接访问；也可以自行将 ClusterIP Service 挂到 `LoadBalancer`、`TCPRoute` 或跳板机上。
4. **VS Code Remote-SSH 转发说明**：VS Code / Cursor Remote-SSH 依赖 SSH `direct-tcpip` 本地端口转发与远端 `.vscode-server` 通信。若经 `sshgw` 暴露，建议在开发机使用的 `SSHGateway` 实例上允许回环地址本地转发，或使用独立 Gateway Listener 承载开发机路由。

---

## 2. Web 服务接入（JupyterLab / TensorBoard / 自定义端口）

`devbox` 只把端口发布到共享 ClusterIP Service 并声明 `appProtocol`；子域名与外部 URL 由北向组装层根据集群能力实时合成（例如 `kubeport` 在开发环境集群使用端口 **`7443`** 的 Ingress / Gateway API）：

```text
浏览器 HTTPS https://jupyter-<devbox>-<ns>.<domain>:7443
   │
   ▼
北向组装层：kubeport（HTTPRoute / GRPCRoute，或回退 Ingress；TLS 终止）
   │
   ▼
ClusterIP Service <devbox> (8888 / 6006 / <custom-port>，带 appProtocol)
   │
   ▼
DevBox Pod 内 JupyterLab / TensorBoard / Web 服务
```

1. **JupyterLab 零配置启动**：当 `spec.access.jupyter.enabled: true` 且容器内存在 `jupyter-lab` / `jupyter` 时，`devbox-init` 自动以 `--ServerApp.token=<secret-token> --ServerApp.ip=0.0.0.0 --ServerApp.allow_origin=*` 在后台托管运行，Token 持久化在 `<devbox>-jupyter` Secret 中；访问 URL 由北向组装层实时合成，不再写入 `DevBox.status`。
2. **多端口按需预览**：`spec.access.ports[]` 声明的每个端口都会出现在共享 Service 上，北向组装层据此为每个端口生成对应的子域名路由 `<port-name>-<devbox>-<ns>.<domain>:7443`。当开发机处于 `Stopped` 或 `Interrupted` 时，Service 与伴生路由保留，避免主机名或连接串漂移。
3. **WebSSH 终端**：平台控制台或内置看板可通过 K8s `pods/exec` WebSocket（或连接容器内 SSH）提供浏览器一键 WebSSH，同时定期刷新活跃心跳注解 `devbox.scclabs.dev/last-active` 防止触发闲置关机。

---

## 3. 安全边界与最小权限模型

因为用户需要在容器内以 `root` 执行 `apt`、编译代码，并且 `devbox-init` 需要在启动瞬间挂载内核态 `overlay` 并执行 `pivot_root`，安全边界必须在设计上层层收口：

### 3.1 严禁 `privileged: true`，最小化 Linux Capabilities

| 安全配置项 | DevBox 主容器取值 | 防护作用 |
| --- | --- | --- |
| `privileged` | **`false`（硬性禁止）** | 防止宿主机全部 `/dev/nvme*`、宿主机根盘设备与其他租户的 `/dev/nvidia*` 设备节点暴露进容器（最核心的容器逃逸防线） |
| `hostNetwork` / `hostPID` / `hostIPC` | **`false`** | 隔离宿主机网络栈、进程树与共享内存命名空间 |
| `hostPath` 卷 | **零使用** | 容器只挂载 K8s 受管 PVC、`emptyDir`、Secret/ConfigMap，不接触宿主机任何目录或 `containerd.sock` |
| `capabilities.drop` | `["ALL"]` | 先清空默认能力集 |
| `capabilities.add` | 常规标准集（`CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID`, `KILL`, `SETGID`, `SETUID`, `NET_BIND_SERVICE`）+ 启动切根所需的 `SYS_ADMIN`, `SYS_CHROOT`, `MKNOD` | 支持 `overlay` 挂载、`pivot_root` 与 `apt`/`dpkg` 包解包管理 |
| **切根后能力裁剪（Bounding Set Drop）** | **`devbox-init` 在完成 `pivot_root` 后，拉起 `sshd` 和用户进程前主动通过 `prctl(PR_CAPBSET_DROP)` 移除 `CAP_SYS_ADMIN`！** | **核心安全加固**：用户交互会话及所有子进程（即使 UID=0）的 Capability Bounding Set 中已无 `CAP_SYS_ADMIN`，用户在容器内既不能卸载根盘、也不能手工挂载新文件系统或触发 `CAP_SYS_ADMIN` 相关内核攻击面，而 `apt install`、`conda`、CUDA 训练完全不受影响！ |
| `seccompProfile` | **`Unconfined`（DevBox Pod 级别，显式记录的有意例外）** | 必须如此：`RuntimeDefault` 只在「持有 `CAP_SYS_ADMIN` 且未设置 `no_new_privs`」时才放行 `pivot_root`，而 `allowPrivilegeEscalation: false` 恰好设置了 `no_new_privs`，因此 `pivot_root` 会被 seccomp 以 `EPERM` 拒绝（`bz1-dev1` containerd 2.0.5 实测确认）。安全由 Capability 收口承担：`privileged: false`、`drop: ["ALL"]`、`allowPrivilegeEscalation: false`、切根后立即 `PR_CAPBSET_DROP` 移除 `CAP_SYS_ADMIN`。`DevBoxCommit` 构建 Job 不执行 `pivot_root`，仍保持 `RuntimeDefault` |
| `automountServiceAccountToken` | **`false`** | 开发机容器内部无需调用 K8s API Server，彻底阻断容器内窃取 ServiceAccount Token 横向渗透命名空间的途径 |

> **演进备选（K8s User Namespaces + `userxattr`）**：在 K8s 全面启用 `UserNamespacesSupport`（Linux 内核 >= 5.11 支持 OverlayFS `userxattr` 挂载选项）的环境中，容器内 `root (UID 0)` 将映射为宿主机非特权高段 UID，届时甚至连容器初始启动瞬间的宿主级 `CAP_SYS_ADMIN` 都无需授予。当前「切根后立即从 Bounding Set 永久剥离 `CAP_SYS_ADMIN`」方案在现有 K8s 1.32 + NVIDIA RuntimeClass 生产环境下兼容性最好（当前 `nvidia-container-toolkit` 对 User Namespace 映射仍在演进完善中）且安全性极高。

### 3.2 镜像仓库凭证隔离（对齐 `imgbuild` 契约）

- **拉取凭证（Pull）**：开发机 Pod 通过 `imagePullSecrets` 引用只读拉取密钥，kubelet 在节点侧完成镜像拉取，容器内部文件系统中不存在任何 Docker `config.json`。
- **推送凭证（Push）**：运行 `DevBoxCommit` 时，Commit Job 运行在受控的 `<project>-build`（或 `devbox-system`）命名空间中，普通项目成员对该命名空间的 Secret **零读取权限**，只能通过 `DevBoxCommit.status` 和只读 Job 日志查看构建进度与镜像摘要，确保租户无法提取高权限 Registry Robot Push Token 覆盖他人镜像。

### 3.3 多租户网络与 RBAC 集成

当集群安装了 `workspace.scclabs.dev`（`project` Operator）时：
- DevBox 提供带标签 `workspace.scclabs.dev/aggregate-to-member: "true"` 的聚合 `ClusterRole`（`devbox-member-edit` 与 `devbox-member-view`），使项目成员天然具备自身命名空间下 `DevBox` 与 `DevBoxCommit` 的管理权限；
- 遵循项目命名空间默认 `NetworkPolicy`：不同项目的开发机之间东西向网络默认隔离，仅放行来自北向网关命名空间（如 `sshgw-system` 端口 22）与 Ingress Gateway（HTTP 暴露端口）的入站流量。
- `devbox` 控制器不再申请集群级 `ingresses` / `sshroutes` / `sshgateways` 权限：北向路由的创建与外部地址合成属于 `kubeport`，工作负载控制器只维护 `pods`、`services`、`secrets` 等 `core/v1` 南向资源。
