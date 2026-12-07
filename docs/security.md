# 接入、北向路由与安全边界

## SSH 接入

- 内置 Go SSH 服务在切根后的主容器内运行，直通完整 rootfs、CUDA 环境与所有进程；不依赖镜像自带的 `sshd`，精简镜像开箱可连。
- 仅公钥认证；用户名任意，登录 shell 默认 `/bin/bash`，可通过 `spec.access.ssh.shell` 覆盖；首选工作目录可通过 `spec.workingDir` 指定。
- HostKey 持久化在 `<name>-hostkey` Secret（`ssh_host_ed25519_key` / `.pub`），跨开关机与跨节点不变，客户端 `known_hosts` 不会报警。删除该 Secret 即可轮换。
- 配置 SSH 网关时，网关自身的身份公钥由 `--ssh-gateway-trusted-keys` 指向的 ConfigMap（键 `authorized_keys`）提供，Operator 只把它渲染进 Secret 的 `authorized_keys`，从不写入用户的 `spec`；轮换后无需重建 Pod。
- **内置功能与安全约束**：
  - 交互式 Shell、`exec` 与内置纯 Go **SFTP 子系统**（开箱兼容现代 OpenSSH `scp` / `sftp` 与 VS Code / Cursor / JetBrains Remote-SSH 文件传输，驻留内存卷 `/run/devbox`，根盘 100% 写满时仍可登录删文件自救）。
  - **非 root 降权**：配置 `spec.security.runAsUser` / `runAsGroup` / `supplementalGroups` 时，容器内 `devbox-init` 仅以 UID 0 监听 22 端口与读取 `0600` HostKey，所有受管进程、生命周期钩子、SSH Shell/Exec 及独立子进程 `--sftp-server` 均以目标 UID/GID 降权运行（SFTP 永不以 root 进程内执行）。
  - **本地端口转发（`ssh -L`）**：默认支持 `direct-tcpip`，转发目标仅限回环地址（`localhost` / `127.0.0.0/8` / `::1`）。
  - **SSH Agent 转发（可选）**：默认关闭；设置 `spec.access.ssh.allowAgentForwarding: true` 后处理 `auth-agent-req@openssh.com`，为每会话在 `/run/devbox/agent-<rand>/agent.sock` 创建 `0700`/`0600`（按需 chown 至 `runAsUser`）Unix Socket 并注入 `SSH_AUTH_SOCK`，会话退出前彻底删除；不实现 X11 转发。
  - **SSH 反向端口转发（可选）**：默认关闭；设置 `spec.access.ssh.allowReversePortForwarding: true` 后处理 `tcpip-forward` / `cancel-tcpip-forward`，强制仅允许回环绑定（`""`/`localhost` 归一化为 `127.0.0.1` 或 `::1`，拒绝 `0.0.0.0`/`::`/非回环地址），单连接上限 16 条，断连或取消时自动关闭监听。
  - 交互式登录首屏自动提示近期子进程 Cgroup OOM 与根盘高水位诊断告警（不污染 `exec` / SFTP 流）。
  - 当启用 SSH 且未自定义 `spec.readinessProbe` 时，控制器自动附加 TCP `:22` 就绪探针，确保 Pod 就绪即可连入。

## HTTP / gRPC / TCP 端口、可见性与北向路由

`spec.access.ports` 的每个端口都会发布到共享 ClusterIP `Service/<devbox>`，并声明 `appProtocol`（`http` / `grpc` / `tcp`）。

- **HTTP / gRPC**：配置 `--access-http-gateway` 后，Operator 为每个端口创建 `HTTPRoute` 或 `GRPCRoute`，主机名为 `<port>-<devbox>-<namespace>-<hash>.<domain>`（附加基于 `namespace\0name\0port` 的 8 位确定性短哈希，防跨命名空间连字符命名碰撞且兼容单级泛域名 TLS 证书），并在 `status.endpoints.ports` 发布 URL。
- **TCP 端口**：配置 `--access-tcp-gateway`（可选 `--access-tcp-section`）后，Operator 为 `protocol: TCP` 端口创建 Gateway API `v1alpha2` `TCPRoute`，并在 `status.endpoints.ports` 发布 `tcp://<host>[:<port>]`。
- **端口可见性（`visibility`）**：每个端口支持 `Private`（默认）或 `Public`，控制器将小写值写入对应路由的 `devbox.scclabs.dev/visibility` 注解，供外部网关/鉴权策略区分需鉴权私有端口与公开分享端口。
- **Scale-to-Zero Auto-Wake**：当 `spec.access.autoWake: true` 时，控制器在共享 Service 及所有生成的 `HTTPRoute`/`GRPCRoute`/`TCPRoute`/`SSHRoute` 上写入 `devbox.scclabs.dev/auto-wake: "true"`。启用 `--wake-bind-address`（Helm `wake.enabled: true`）后，管理器对外暴露内部唤醒服务 `<fullname>-wake`：
  - `GET /healthz`：存活探针。
  - `GET|POST /wake/{namespace}/{name}[?wait=true&timeout=120s]`（超时上限钳制至 `300s`，并发受限）：对未开启 `autoWake` 的实例严格 fail-closed 返回 `403`；对已停机实例通过 SSA 置为 `Running` 并刷新 `devbox.scclabs.dev/last-active`，返回 `200`（Ready）/ `202`（Starting）/ `503`（Failed 或超时）JSON 响应。

DevBox 不内置 JupyterLab 或任何 Web 服务；镜像或启动命令自行启动的服务只要监听 `0.0.0.0` 并通过 `access.ports` 暴露即可访问。Token / 密码由用户进程自行管理。

网关与唤醒选择通过 Manager 参数 / Helm values 配置：

| 参数 | Helm values | 作用 |
| --- | --- | --- |
| `--access-http-gateway=<ns>/<name>` | `access.httpGateway` | 每个 HTTP / gRPC 端口生成一条路由 |
| `--access-http-section` | `access.httpSection` | HTTP / gRPC 绑定的 listener（`sectionName`）；空则绑定所有 |
| `--access-tcp-gateway=<ns>/<name>` | `access.tcpGateway` | 每个 `protocol: TCP` 端口生成一条 `TCPRoute` |
| `--access-tcp-section` | `access.tcpSection` | TCP 绑定的 listener（`sectionName`）；空则绑定所有 |
| `--access-domain` | `access.domain` | 路由主机名后缀，配置 HTTP 网关时必填 |
| `--access-scheme` / `--access-public-port` | `access.scheme` / `access.publicPort` | 发布 URL 的协议与外部端口（如 `7443`） |
| `--access-ssh-gateway=<ns>/<name>` | `access.sshGateway` | 每个配置了公钥的 DevBox 生成一条 `sshgw` `SSHRoute`，用户名 `<devbox>-<namespace>-<hash>` |
| `--access-ssh-host` | `access.sshHost` | 覆盖发布的 SSH 地址；空则取 `SSHGateway.status.addresses[0]` |
| `--ssh-gateway-trusted-keys=<ns>/<name>` | `access.sshTrustedKeys` | 网关身份公钥 ConfigMap |
| `--wake-bind-address=:8082` | `wake.enabled` / `wake.port` | 启动 Scale-to-Zero Auto-Wake 代理与 `<fullname>-wake` Service |

- 路由以 SSA（`fieldManager: devbox`）写入，带指向 DevBox 的 controller OwnerReference 与 `devbox.scclabs.dev/devbox` 标签；删除端口或关闭 SSH 时只清理自有路由。
- 配置了任一网关时，Operator 是 `status.endpoints` 的唯一写者，且每个地址都来自它实际 apply 成功的路由；未配置网关时完全不碰该字段。
- `AccessReady` 汇总各路由的 `Accepted` 与 `ResolvedRefs`，原因：`RoutesAccepted`、`RoutePending`、`RouteRejected`、`RouteAPIUnavailable`、`RouteApplyFailed`、`NoAuthorizedKeys`。路由失败只影响 Condition，30 秒后重试，不阻塞工作负载。
- 未安装 Gateway API 或 `sshgw` 时保持默认关闭即可零报错运行，使用 `kubectl devbox ssh` / `kubectl devbox port-forward` 直连。
- Chart 可选创建自己的 Gateway（`access.gateway.create: true`，默认 `gatewayClassName: agentgateway`、端口 `2233`），并可经 cert-manager 签发 TLS 证书。

## 安全边界

| 配置 | 取值 | 作用 |
| --- | --- | --- |
| `privileged` | `false` | 不暴露宿主机设备节点 |
| `hostNetwork` / `hostPID` / `hostIPC` | 全部 `false` | 隔离宿主机命名空间 |
| `hostPath` 卷 | 零使用 | 只挂载受管 PVC、emptyDir、Secret/ConfigMap |
| `capabilities.drop` | `["ALL"]` | 清空默认能力集 |
| `capabilities.add` | `CHOWN`、`DAC_OVERRIDE`、`FOWNER`、`FSETID`、`KILL`、`SETGID`、`SETUID`、`NET_BIND_SERVICE`、`SYS_CHROOT`（仅在 `--enable-rdma` 且请求 RDMA 资源时追加 `IPC_LOCK`） | 仅保留包管理、内置 SSH 与按需 RDMA 所需的最小能力集；**全程不含 `CAP_SYS_ADMIN` 与 `CAP_MKNOD`**（涵盖 PID 1、SSH 与 `kubectl exec`） |
| `seccompProfile` | Pod 级 `RuntimeDefault` | OverlayFS 组装下沉至宿主机 `overlay-nri`，容器全生命周期受 `RuntimeDefault` Seccomp 约束，`mount` / `pivot_root` / `unshare` 等高危系统调用均被内核拦截 |
| 准入收敛（CRD CEL + Webhook + 控制器 + `devbox-init`） | 禁止 `spec.env` / `envFrom` 覆盖 `DEVBOX_*`、`NVIDIA_*`、`LD_PRELOAD`、`LD_AUDIT`、`LD_LIBRARY_PATH`（`devbox-init` 亦在进程启动前防御性剥离 `LD_*`）；无 GPU DevBox 显式注入 `NVIDIA_VISIBLE_DEVICES=void`；禁止 `spec.volumes` / `envFrom` 引用受管 `-rootdisk` / `-docker` / `-hostkey` / `-registry` / `managed-by=devbox` 对象；`subPath` 禁止路径穿越；禁止通配 `Exists` 与 `control-plane`/`master` toleration；可选 `--allowed-image-registries` 仓库白名单同时在 Webhook 与控制器解析/Rebase 生效 | 阻断运行时环境变量劫持、跨 DevBox 篡改根盘/窃取密钥、调度至控制面节点及未授权镜像拉取 |
| 可选租户 `NetworkPolicy` | `--enable-tenant-network-policy`（Helm `networkPolicy.tenant.enabled: true`） | 为每个 DevBox Pod 托管 `<name>-netpol`：Ingress 放行同命名空间及 DevBox 接入端口（22 + `access.ports`）；Egress 放行 DNS（53）、同命名空间与 `0.0.0.0/0` 并**显式排除 `169.254.0.0/16`**，阻断云元数据服务（IMDS）与链路本地访问 |
| `sysctls` | `net.ipv4.ping_group_range: "0 2147483647"`（可由 `--devbox-ping-group-range` 收敛或禁用） | Kubernetes Safe Sysctl，允许容器内通过无特权 `SOCK_DGRAM` ICMP 套接字执行 `ping`，无需 `CAP_NET_RAW` |
| `automountServiceAccountToken` | `false` | 容器内无 ServiceAccount Token |
| 防误删双保险 | `spec.lifecycle.deletionProtection: true` | Webhook `ValidateDelete` 返回 `Forbidden` + 控制器 Finalizer `devbox.scclabs.dev/deletion-protection` 兜底 |
| 资源归属防混同代理人 | 控制器对 Pod / PVC 的接管、打标、扩容、`pods/exec`、回收与删除均强制校验 `OwnerReference` 与 `managed-by=devbox` 归属 | 防止受限项目成员驱使控制器越权操作同命名空间非受管 Pod / PVC |
| 镜像解析与传输防护 | 控制器侧 `RegistryResolver` 拦截回环、链路本地/IMDS、集群内 `.svc`/`.cluster.local` 及 K8s API Server IP，限制 Config Blob ≤ 4 MiB；分片上传器跨域重定向自动剥离认证头 | 阻断控制面 SSRF、超大 Config Blob 触发 OOM DoS 与推送凭证外泄 |

Commit Job 全程 `privileged: false`、`capabilities.drop: ALL`、`capabilities.add: ["DAC_OVERRIDE"]`、`seccompProfile: RuntimeDefault`、只读挂载源卷，不接触 `containerd.sock`，也不执行 `pivot_root`，并施加默认 CPU / 内存 / `/scratch` `emptyDir.sizeLimit` 上限（可由 `commit.resources` / `commit.scratchSizeLimit` 调整）：

- **凭证命名空间完全隔离**：启用 `--build-namespace-suffix`（默认 `-build`）与 `--devbox-registry-secret` 时，控制器通过 `DeletionPolicy: Retain` 静态 `VolumeSnapshotContent` 将只读快照桥接至 `<project>-build` 命名空间，克隆 PVC 与构建 Job 均在 `<project>-build` 内执行并直接挂载隔离推送 Secret，**不在租户命名空间落盘任何推送凭证**；同时支持 `--commit-allowed-repositories`（含 `{namespace}` 占位符）约束目标推送仓库前缀。
- **防根盘篡改与凭证打包**：控制器向 `devbox-commit` 显式传入可信 `--base-image` / `--base-digest`（优先于盘内 `.meta/base-image.json`）；扫描器通过 `openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS)` / `os.OpenRoot` 防中间目录软链逃逸，并默认剔除 `~/.ssh/id_*`、`~/.kube/**`、`~/.docker/config.json`、`~/.netrc`、`~/.git-credentials`、`~/.aws/credentials`、`~/.cache/huggingface/token` 等常见用户个人凭证。
- **多租户 P2P 镜像分发提示**：若集群启用 Spegel，**严禁**将私有租户固化镜像仓库加入 Spegel `registries`，仅限公共基础镜像库。
- **可选 NRI 准入策略**：Chart 提供 `admissionPolicy.nri.enabled: true`（Kubernetes ≥ 1.30 `ValidatingAdmissionPolicy`），禁止除 DevBox 控制器外的任何主体在裸 Pod 上写入 `overlay.nri.scclabs.dev/*`、`docker.nri.scclabs.dev/*` 与 `resview.nri.scclabs.dev/*` 注解。

启用 `spec.docker.enabled: true` 时，DevBox Pod 本身仍完全满足 PSA `baseline`（零 `privileged`、零 `hostPath`、零 `CAP_SYS_ADMIN`）；内层容器由宿主机 [`scclabs/docker-nri`](https://github.com/scclabs/docker-nri) 通过 API 重写与强制 `docker-nri-runc` OCI Wrapper 双重收敛在所属 Pod 的 Cgroup 配额、父容器 `CapBnd` 能力子集、父容器硬 `rlimit` 与 OOM 优先级下限、网络/PID/IPC 命名空间、白名单 GPU 设备及 `openat2(RESOLVE_IN_ROOT)` 容器内视图之内；客户端二进制目录以只读（`ro`）挂载、`docker.sock` 严格限制为 `root` 属主且仅允许 `0600`/`0660`，并由 `devbox-init` 启动时做 fail-closed 校验。

## RBAC

Chart 创建：

- `devbox-member-edit`：项目成员可创建 / 修改 / 删除 / 查看 `devboxes`、`devboxcommits`、`devboxoperations`（`/status` 子资源仅授予 `get` 只读权限，不可篡改状态），并对集群级 `devboxtemplates` 具有**只读**权限（`get` / `list` / `watch`）。
- `devbox-member-view`：只读 `devboxes`、`devboxcommits`、`devboxoperations`、`devboxtemplates` 及对应 `/status`。
- 两者带 `workspace.scclabs.dev/aggregate-to-member: edit|view` 标签，由 `workspace` 项目 Operator 聚合；集群没有该 Operator 时可设 `rbac.memberRoles: false`。

`DevBoxTemplate`（写操作）与 `ImagePrewarm` 均为集群级资源，由集群管理员统一管理。控制器 ClusterRole 另包含 `devboxtemplates`（只读）、`networking.k8s.io/networkpolicies`、`gateway.networking.k8s.io/{httproutes,grpcroutes,tcproutes}`、`storage.k8s.io/storageclasses`（只读）与 `snapshot.storage.k8s.io/volumesnapshots`。
