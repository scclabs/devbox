# 接入体系与安全边界

机器学习开发机同时面向**终端重度用户**（VS Code / Cursor Remote-SSH、PyCharm 远程解释器、`scp`/`rsync`）与**浏览器交互用户**（TensorBoard、Gradio/Streamlit 端口预览），且用户默认在容器内拥有 `root` 身份以执行 `apt install` 等系统级包管理。因此，DevBox 必须同时提供顺滑的接入体验与清晰的宿主机隔离防线。

---

## 1. SSH 直连架构（VS Code / Cursor Remote-SSH 完备支持）

### 1.1 为什么采用主容器内 SSH 而非 Sidecar

在 `forgeai` 早期针对 Agent 的 `Sandbox` 模型中，SSH 运行在独立的 `sshd` Sidecar 容器里，只与主容器共享挂载的数据卷。对于机器学习开发机而言，Sidecar 模式有两个致命缺陷：
1. SSH 会话进入的是 Sidecar 镜像，**看不到主容器内安装的 Conda/Python 环境、CUDA 工具链以及持久化 `upper/` 系统盘**；
2. 无法直接查看、调试或 `gdb`/`py-spy` attach 主容器正在跑的训练进程。

在 DevBox 中，SSH 服务直接由 `devbox-init` 在 `pivot_root` **之后的同一容器根文件系统与进程/GPU 命名空间**中拉起：
- `devbox-init` 始终运行内置的 Go SSH 服务（`golang.org/x/crypto/ssh`），不探测也不复用镜像自带的 `/usr/sbin/sshd`，因此任意基础镜像（含未装 `openssh-server` 的极简镜像）开箱即连，且无需污染 `/etc/ssh/sshd_config`；
- 内置服务当前提供交互式 Shell、`exec` 通道与仅限回环地址的 `direct-tcpip` 本地端口转发（见 1.3 第 6 条），**不支持 SFTP 子系统与 agent/X11 转发**。依赖 SFTP 的客户端功能请改用 `spec.access.ports[]` 暴露 Web 端口、或经北向网关提供。

### 1.2 持久化 HostKey 与登录凭据

1. **HostKey 跨重启不变**：Operator 在创建 `DevBox` 时生成一对 `ed25519` 主机密钥存入 `<devbox>-hostkey` Secret（键 `ssh_host_ed25519_key` 与 `ssh_host_ed25519_key.pub`）。北向网关按 `<backend-service>-hostkey` 契约读取该 Secret 做严格主机密钥校验。开发机无论开关机多少次、跨多少台 GPU 节点重新调度，客户端 `known_hosts` 永不报警。
2. **公钥认证**：
   - `spec.access.ssh.authorizedKeys`（`+listType=set`）只存放用户公钥。启用 SSH 网关时，网关登录后端所用的身份公钥由 `--ssh-gateway-trusted-keys` 指向的 ConfigMap（键 `authorized_keys`）提供，Operator 只把它渲染进 `<devbox>-hostkey` Secret 的 `authorized_keys`，**从不写入用户 spec**；网关轮换公钥只需更新该 ConfigMap，下次调谐即热生效（Secret 卷传播后无需重建 Pod）。
   - 内置服务只接受公钥认证，不提供密码登录。

### 1.3 北向接入：devbox 自持路由，kubeport 瘦网关

北向路由由 `devbox` Operator 按集群级配置自行组装，`kubeport` 只做认证、鉴权与转发，不再投射路由、不写 `status.endpoints`：

1. **稳定后端锚点**：Operator 在开发机命名空间创建 ClusterIP `Service/<devbox>`，端口 `ssh`（22）与 `spec.access.ports[]` 自定义端口，并分别声明标准 `appProtocol: ssh` / `http` / `grpc`。开发机处于 `Stopped`（任意 `stopReason`）时该 Service 与路由保留，地址不漂移。`ssh` 端口仅在 `spec.access.ssh.authorizedKeys` 非空时出现，自定义端口仅在 `spec.access.ports` 非空时出现（存在即启用，无 `enabled` 开关）。
2. **路由由 Operator 拥有（默认关闭）**：网关选择是集群策略而非用户意图，因此通过 Manager 参数 / Chart values 配置，不进入 `DevBox` spec：

   | 参数 | Chart values | 作用 |
   | --- | --- | --- |
   | `--access-http-gateway=<ns>/<name>` | `access.httpGateway` | 每个 HTTP / gRPC 端口生成一条 `HTTPRoute` / `GRPCRoute`，主机名 `<port>-<devbox>-<ns>.<domain>` |
   | `--access-http-section` | `access.httpSection` | 绑定的 Gateway listener（`sectionName`） |
   | `--access-domain` | `access.domain` | 路由主机名后缀；配置 HTTP 网关时必填 |
   | `--access-scheme` / `--access-public-port` | `access.scheme` / `access.publicPort` | 发布 URL 的协议与外部端口（如 `bz1-dev1` 的 `7443`） |
   | `--access-ssh-gateway=<ns>/<name>` | `access.sshGateway` | 每个配置了 `authorizedKeys` 的开发机生成一条 `sshgw` `SSHRoute`，用户名 `<devbox>-<ns>`（与 HTTP 主机名 `<port>-<devbox>-<ns>` 顺序一致），后端 `Service/<devbox>:22` 的 `root` |
   | `--access-ssh-host` | `access.sshHost` | 覆盖发布的 SSH 地址；为空时取 `SSHGateway.status.addresses[0]` |
   | `--ssh-gateway-trusted-keys=<ns>/<name>` | `access.sshTrustedKeys` | 网关身份公钥 ConfigMap，见 1.2 |

   路由以 Server-Side Apply（`fieldManager: devbox`，强制接管）写入，带指向 `DevBox` 的 controller `ownerReference` 与 `app.kubernetes.io/managed-by=devbox`、`devbox.scclabs.dev/devbox=<name>` 标签；端口移除或关闭 SSH 时只清理带这两个标签的自有路由，删除开发机时由 GC 级联回收。命名与 `kubeport` 旧投射一致（`<devbox>-<port>`、`<devbox>`），可原地接管存量路由，连接串不变。
3. **`status.endpoints` 单写者**：配置了任一网关时，Operator 是 `status.endpoints` 的唯一写者，且每个地址都来自它实际 apply 成功的路由；未配置网关时 Operator 完全不碰路由与该字段，留给其他组件。`SSHRoute` 要求至少一个客户端公钥，用户未配置公钥时不创建 SSHRoute、不发布 SSH 地址。
4. **`AccessReady` Condition**：汇总所有自有路由在对应网关上的 `Accepted` 与 `ResolvedRefs`。原因依次为 `RoutesAccepted`、`RoutePending`（网关尚未回写状态）、`RouteRejected`、`RouteAPIUnavailable`（集群未安装 Gateway API / sshgw CRD）、`RouteApplyFailed`、`NoAuthorizedKeys`；需要人工处理的原因优先于 `RoutePending` 展示。路由失败只影响该 Condition 并 30 秒后重试，不阻塞工作负载。
5. **独立部署拓扑**：纯净 K8s 集群不安装 `sshgw` 或 Gateway API 时，保持默认关闭即可零报错运行，通过 `kubectl port-forward svc/<devbox> 2222:22` 直接访问。
6. **SSH 本地端口转发**：内置 SSH 服务支持 `direct-tcpip`（`ssh -L`），但**只允许转发到回环地址**（`localhost` / `127.0.0.0/8` / `::1`），避免开发机成为以其网络身份进入集群网络的跳板。VS Code / Cursor Remote-SSH 的端口转发据此可用；SFTP 仍未实现。

---

## 2. Web 服务接入（TensorBoard / 自定义端口）

`devbox` 把端口发布到共享 ClusterIP Service 并声明 `appProtocol`；配置了 `--access-http-gateway` 时，Operator 为每个端口创建 `HTTPRoute` / `GRPCRoute` 并在 `status.endpoints.ports` 发布外部 URL（例如开发环境集群通过 Gateway API 使用端口 **`7443`**）：

```text
浏览器 HTTPS https://tensorboard-<devbox>-<ns>.<domain>:7443
   │
   ▼
Gateway API Gateway（devbox 自有 HTTPRoute / GRPCRoute；TLS 终止）
   │
   ▼
ClusterIP Service <devbox> (6006 / <custom-port>，带 appProtocol)
   │
   ▼
DevBox Pod 内 TensorBoard / Web 服务
```

1. **用户自行托管的 Web 服务**：DevBox 不再内置 JupyterLab 等交互式 Web 服务。镜像或启动命令自行启动的服务（JupyterLab、TensorBoard、Gradio、Code-Server 等）只要监听 `0.0.0.0` 并通过 `spec.access.ports[]` 暴露，即可获得发布的访问 URL；Token / 密码由镜像或用户进程自行管理。
2. **多端口按需预览**：`spec.access.ports[]` 声明的每个端口都会出现在共享 Service 上，Operator 据此为每个端口生成对应的子域名路由 `<port-name>-<devbox>-<ns>.<domain>:7443`。当开发机处于 `Stopped`（无论 `stopReason` 为 `UserStopped`、`IdleTimeout` 还是 `Preempted`）时，Service 与伴生路由保留，避免主机名或连接串漂移。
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
- **推送凭证（Push）**：推送凭证（`--devbox-registry-secret`）的持久副本保存在受控的 `<project>-build` 命名空间（`--build-namespace-suffix`，Helm `build.namespaceSuffix`，默认 `-build`），普通项目成员对该命名空间的 Secret **零读取权限**。Commit Job 必须与源 PVC 同命名空间，因此在项目命名空间运行，并只挂载一份按提交临时复制的 `<commit>-registry` Secret（由 `DevBoxCommit` 拥有，构建结束即删除）；成员通过 `DevBoxCommit.status` 与 Job 日志查看构建进度与镜像摘要。后缀设为空时凭证直接从项目命名空间读取，仅适用于成员无法读取该命名空间 Secret 的集群。

### 3.3 多租户网络与 RBAC 集成

当集群安装了 `workspace.scclabs.dev`（`project` Operator）时：
- DevBox 提供带标签 `workspace.scclabs.dev/aggregate-to-member`（取值 `edit` / `view`）的聚合 `ClusterRole`（`devbox-member-edit` 与 `devbox-member-view`），使项目成员天然具备自身命名空间下 `DevBox`、`DevBoxCommit` 与 `DevBoxOperation` 的管理权限；
- 遵循项目命名空间默认 `NetworkPolicy`：不同项目的开发机之间东西向网络默认隔离，仅放行来自北向网关命名空间（如 `sshgw-system` 端口 22）与 Gateway API Gateway（HTTP 暴露端口）的入站流量。
- `devbox` 控制器不申请 `ingresses` 权限，也不读取 `workspace.scclabs.dev` 的任何 CRD；只为 1.3 节的自有路由申请 `httproutes` / `grpcroutes` / `sshroutes` 写权限及 `sshgateways` 只读权限，未配置网关时这些路由与 `status.endpoints` 完全不受影响。
