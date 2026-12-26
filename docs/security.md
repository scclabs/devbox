# 接入、北向路由与安全边界

## SSH 接入

- 内置 Go SSH 服务在切根后的主容器内运行，直通完整 rootfs、CUDA 环境与所有进程；不依赖镜像自带的 `sshd`，精简镜像开箱可连。
- 仅公钥认证；用户名任意，登录 shell 默认 `/bin/bash`，可通过 `spec.access.ssh.shell` 覆盖；首选工作目录可通过 `spec.workingDir` 指定。准入与控制器严格对齐 `sshgw` 公钥基线（仅接受 Ed25519、ECDSA、SK 与 2048–8192 位 RSA，拒绝 `command=`/`restrict` 等选项、SSH 证书及 DSA）。
- HostKey 持久化在 `<name>-hostkey` Secret（`ssh_host_ed25519_key` / `.pub`），跨开关机与跨节点不变，客户端 `known_hosts` 不会报警。删除该 Secret 即可轮换。
- 配置 `sshgw` 网关时：
  - Operator 自动在 `SSHRoute` 上内联 `spec.rules[0].backendRefs[0].hostKey`（取自 `<name>-hostkey` 的公钥），无需 `sshgw` 读取 DevBox 命名空间的私钥 Secret。
  - 网关后端身份公钥默认优先自动发现 `<ssh-gateway-namespace>/sshgw-trusted-keys` 公钥 ConfigMap（`sshgw >= v0.6.5`），不存在时回退 `<ssh-gateway-namespace>/sshgw-identity` Secret（优先读取 `authorized-publickeys` 以无缝同步三阶段无损轮换 `prepare` → `promote` → `finalize`，回退 `ssh-publickey`），也可通过 `--ssh-gateway-trusted-keys` 显式指定 `secret/<ns>/<name>`、`configmap/<ns>/<name>` 或 `<ns>/<name>`。Operator 只把网关公钥渲染进 Pod 挂载的 Secret `authorized_keys`，从不写入用户的 `spec`；后台轮询检测到身份密钥轮换后会自动热更新现有 DevBox 的 `authorized_keys` Secret，全程无需重建 Pod。
  - 经 `sshgw` 接入时，控制器自动将 `spec.access.ssh` 的转发策略（`allowLocalPortForwarding` 默认 `true`、`allowReversePortForwarding`、`allowAgentForwarding`）同步到 `SSHRoute.spec.rules[0].forwarding`（旧版 `sshgw` CRD 不支持该字段时自动回退无转发写入）；实际放行策略由父 `SSHGateway.spec.forwarding` 上限与路由策略取交集决定，网关层默认 fail-closed 且严格限制 loopback-only（杜绝非回环 SSRF 与 X11 转发）。无需经过网关或网关禁用转发时，也可通过 `kubectl devbox ssh --port-forward --write-ssh-config`（基于 `ProxyCommand kubectl devbox ssh-proxy`）直连 Pod Service。
- **内置功能与安全约束**：
  - 交互式 Shell、`exec` 与内置纯 Go **SFTP 子系统**（开箱兼容现代 OpenSSH `scp` / `sftp` 与 VS Code / Cursor / JetBrains Remote-SSH 文件传输；`devbox-init` 二进制位于只读内存卷 `/run/devbox`，运行时状态与会话套接字位于独立可写内存卷 `/run/devbox-state`，根盘 100% 写满时仍可登录删文件自救）。
  - **非 root 降权与 `NO_NEW_PRIVS`**：配置 `spec.security.runAsUser` / `runAsGroup` / `supplementalGroups` 时，容器内 `devbox-init` 仅以 UID 0 监听 22 端口与读取 `0600` HostKey，对所有受管进程、生命周期钩子、SSH Shell/Exec 及独立子进程 `--sftp-server` 降权运行（SFTP 永不以 root 进程内执行），并施加 `PR_SET_NO_NEW_PRIVS` 防止子进程通过 setuid-root 二进制或文件能力提权回 UID 0。
  - **本地端口转发（`ssh -L`）**：默认开启（`spec.access.ssh.allowLocalPortForwarding` 省略时为 `true`，可显式设为 `false` 关闭），处理 `direct-tcpip` 且转发目标严格仅限回环地址（`localhost` / `127.0.0.0/8` / `::1`）。
  - **SSH Agent 转发（可选）**：默认关闭；设置 `spec.access.ssh.allowAgentForwarding: true` 后处理 `auth-agent-req@openssh.com`，为每会话在 `/run/devbox-state/agent-<rand>/agent.sock` 创建 `0700`/`0600`（按需 chown 至 `runAsUser`）Unix Socket 并注入 `SSH_AUTH_SOCK`，会话退出前彻底删除；不实现 X11 转发。
  - **SSH 反向端口转发（可选）**：默认关闭；设置 `spec.access.ssh.allowReversePortForwarding: true` 后处理 `tcpip-forward` / `cancel-tcpip-forward`，强制仅允许回环绑定（`""`/`localhost` 归一化为 `127.0.0.1` 或 `::1`，拒绝 `0.0.0.0`/`::`/非回环地址），单连接上限 16 条，断连或取消时自动关闭监听。
  - 交互式登录首屏自动提示近期子进程 Cgroup OOM 与根盘高水位诊断告警（不污染 `exec` / SFTP 流）。
  - 当启用 SSH 且未自定义 `spec.readinessProbe` 时，控制器自动附加 TCP `:22` 就绪探针，确保 Pod 就绪即可连入。

## HTTP / gRPC / TCP 端口、可见性与北向路由

`spec.access.ports` 的每个端口都会发布到共享 ClusterIP `Service/<devbox>`，并声明 `appProtocol`（`http` / `grpc` / `tcp`）。

- **HTTP / gRPC**：配置 `--access-http-gateway` 后，Operator 为每个端口创建 `HTTPRoute` 或 `GRPCRoute`，主机名为 `<port>-<devbox>-<namespace>-<hash>.<domain>`（附加基于 `namespace\0name\0port` 的 8 位确定性短哈希，防跨命名空间连字符命名碰撞且兼容单级泛域名 TLS 证书），并在 `status.endpoints.ports` 发布 URL。
- **TCP 端口**：配置 `--access-tcp-gateway`（可选 `--access-tcp-section`）后，Operator 为 `protocol: TCP` 端口创建 Gateway API `v1alpha2` `TCPRoute`，并通过 `--access-tcp-host` / `--access-tcp-public-port`（留空时自动读取对应 `Gateway` 对象的 `status.addresses[0]` 与匹配监听器端口，仍为空时按需回退至 `access.domain` 派生主机名）在 `status.endpoints.ports` 发布 `tcp://<host>[:<port>]`。
- **端口可见性与网关鉴权（`visibility` / `auth`）**：每个 HTTP/gRPC 端口支持通过 `access.ports[].auth.mode`（`Basic` 或 `Bearer`）按需启用网关私有鉴权（存在即启用），控制器自动下发 `auth.scclabs.dev/mode`、`auth.scclabs.dev/secret`、`auth.scclabs.dev/strip-authorization` 至对应 `HTTPRoute`/`GRPCRoute`（省略 `secretRef` 时自动生成每端口独立的受管随机凭据 Secret `<devbox>-port-<portName>-auth`），供外部网关 `ext_authz`（如 `scclabs/gateway-authz`）以跨网关一致的方式执行鉴权；同时继续透传 `devbox.scclabs.dev/visibility` 注解以兼容既有网关策略。
- **Scale-to-Zero Auto-Wake**：当 `spec.access.autoWake: true`（或由 `DevBoxTemplate` 继承）时，控制器在共享 Service 及所有生成的 `HTTPRoute`/`GRPCRoute`/`TCPRoute`/`SSHRoute` 上写入 `devbox.scclabs.dev/auto-wake: "true"`。启用 `--wake-bind-address`（Helm `wake.enabled: true`）后，管理器对外暴露内部唤醒服务 `<fullname>-wake`：
  - `GET /healthz`：存活探针，是唤醒服务上**唯一免鉴权**的路由。
  - **`POST /wake/{namespace}/{name}[?wait=true&timeout=120s]`**（严格仅接受 `POST`，`GET` 返回 `405 Method Not Allowed`；超时上限钳制至 `300s`，支持可选 Bearer Token 鉴权（`DEVBOX_WAKE_AUTH_TOKEN` 或按命名空间 token）、按 IP/实例令牌桶限流、并发去重 singleflight 与 Informer Watch 就绪唤醒）：对未开启 `autoWake` 的实例严格 fail-closed 返回 `403`；对已停机实例通过 SSA 置为 `Running` 并刷新 `devbox.scclabs.dev/last-active`，返回 `200`（Ready）/ `202`（Starting）/ `503`（Failed 或超时）JSON 响应。生产环境建议开启唤醒凭证（`wake.authTokenSecretName` + `wake.authTokenNamespaces`，或 `wake.scopedTokensSecretName`）与 `wake.networkPolicy.enabled=true` 将入站严格收敛至网关命名空间；凭证授权范围见 [Auto-Wake 鉴权与授权作用域](#auto-wake-鉴权与授权作用域issue-121)。
  - **主机名路径（HTTPRoute Auto-Wake，浏览器/客户端直连）**：DevBox 非就绪或停机时，控制器把已发布主机名 `<port>-<devbox>-<namespace>-<hash>.<domain>` 的 `HTTPRoute` 后端切到 `<fullname>-wake`（gRPC `GRPCRoute` 不切到 HTTP 唤醒代理），因此直接访问 HTTP 主机名的流量同样落到唤醒服务并触发唤醒。该路径与 `/wake` **共用同一道门禁**：先按调用方 IP 令牌桶限流，再认证 `Authorization: Bearer <token>`，最后**按域名解析出的目标命名空间**做授权（与 `/wake` 使用同一份凭证作用域配置）；凭据缺失或不符时返回 `401`（附 `WWW-Authenticate: Bearer realm="devbox-wake"`），凭据有效但无权唤醒该主机对应的命名空间时返回 `403`（不附 `WWW-Authenticate`），两种拒绝都**不触发任何唤醒**（`spec.desiredState` 保持不变，实例仍为 `Stopped`），既不返回唤醒页也不回显实例状态。`wake.enabled` 默认 `false`，未部署网关时该路径不存在。
  - **运维前提：浏览器不会携带 `Authorization` 头。** HTTP 导航、`fetch`/XHR 与 WebSocket 握手都不会自动附带凭据，因此同时启用 `wake.authTokenSecretName` 与 `spec.access.autoWake: true` 时，**前置网关必须负责在转发至 `<fullname>-wake` 的请求上注入 `Authorization: Bearer <token>`**（由网关注入而非用户浏览器提供，例如网关侧凭据注入/`ext_authz` 插件，与 `sshgw` 通过 `autoWake.authTokenSecretName` 注入头部的做法一致）。否则自动唤醒会按 fail-closed 退化为 `401`，用户看到的是未授权响应而非自动刷新唤醒页——即「配了 token 就没有浏览器自动唤醒」。若没有可注入凭据的网关，应二选一：不设置 `wake.authTokenSecretName`（依赖 `wake.networkPolicy.enabled=true` 把入站收敛到网关命名空间作为补偿控制），或接受唤醒仅能经网关/CLI 显式 `POST /wake/{namespace}/{name}` 触发。

DevBox 不内置 JupyterLab 或任何 Web 服务；镜像或启动命令自行启动的服务只要监听 `0.0.0.0` 并通过 `access.ports` 暴露即可访问。Token / 密码由用户进程自行管理。

网关与唤醒选择通过 Manager 参数 / Helm values 配置：

| 参数 | Helm values | 作用 |
| --- | --- | --- |
| `--access-http-gateway=<ns>/<name>` | `access.httpGateway` | 每个 HTTP / gRPC 端口生成一条路由 |
| `--access-http-section` | `access.httpSection` | HTTP / gRPC 绑定的 listener（`sectionName`）；空则绑定所有 |
| `--access-tcp-gateway=<ns>/<name>` | `access.tcpGateway` | 每个 `protocol: TCP` 端口生成一条 `TCPRoute` |
| `--access-tcp-section` | `access.tcpSection` | TCP 绑定的 listener（`sectionName`）；空则绑定所有 |
| `--access-tcp-host` / `--access-tcp-public-port` | `access.tcpHost` / `access.tcpPublicPort` | 覆盖 `protocol: TCP` 发布地址/端口；空则从 TCP Gateway 自动发现 |
| `--access-domain` | `access.domain` | 路由主机名后缀（`<port>-<devbox>-<namespace>-<hash>.<domain>`），配置 HTTP 网关时必填 |
| `--access-scheme` / `--access-public-port` | `access.scheme` / `access.publicPort` | 发布 URL 的协议与外部端口（如 `7443`） |
| `--access-ssh-gateway=<ns>/<name>` | `access.sshGateway` | 每个配置了公钥的 DevBox 生成一条 `sshgw` `SSHRoute`，用户名 `<devbox>-<namespace>-<hash>` 并内联 `backendRefs[].hostKey` |
| `--access-ssh-section` | `access.sshSection` | SSH 绑定的 `SSHGateway` listener（`sectionName`）；空则绑定所有兼容监听器 |
| `--access-ssh-host` | `access.sshHost` | 覆盖发布的 SSH 地址；空则优先取 `SSHRoute.status.parents[].endpoint`，再回退 `SSHGateway.status.addresses[0]` |
| `--ssh-gateway-trusted-keys` | `access.sshTrustedKeys` | 网关身份公钥源（`secret/<ns>/<name>`、`configmap/<ns>/<name>` 或 `<ns>/<name>`）；留空时优先自动发现 `<ssh-gateway-ns>/sshgw-trusted-keys` ConfigMap，回退 `<ssh-gateway-ns>/sshgw-identity` Secret 并同步轮换 |
| `--wake-bind-address=:8082` / `DEVBOX_WAKE_AUTH_TOKEN` | `wake.enabled` / `wake.port` / `wake.authTokenSecretName` / `wake.authTokenNamespaces` / `wake.scopedTokensSecretName` / `wake.networkPolicy` | 启动 Auto-Wake 代理（`POST /wake/{namespace}/{name}` 与主机名路径，仅 `/healthz` 免鉴权）、按命名空间授权的 Bearer Token 鉴权（由 Secret 环境变量注入，或按命名空间 token Secret；主机名路径同样认证并按解析出的目标命名空间授权）与可选 `<fullname>-wake` NetworkPolicy |

- 路由以 SSA（`fieldManager: devbox`）写入，带指向 DevBox 的 controller OwnerReference 与 `devbox.scclabs.dev/devbox` 标签；删除端口或关闭 SSH 时只清理自有路由。
- 配置了任一网关时，Operator 是 `status.endpoints` 的唯一写者，且每个地址都来自它实际 apply 成功的路由；未配置网关时完全不碰该字段。
- `AccessReady` 汇总各路由的 `Accepted` 与 `ResolvedRefs`，原因：`RoutesAccepted`、`RoutePending`、`RouteRejected`、`RouteAPIUnavailable`、`RouteApplyFailed`、`NoAuthorizedKeys`。路由失败只影响 Condition，30 秒后重试，不阻塞工作负载。
- 未安装 Gateway API 或 `sshgw` 时保持默认关闭即可零报错运行，使用 `kubectl devbox ssh` / `kubectl devbox port-forward` 直连。
- Chart 可选创建自己的 Gateway（`access.gateway.create: true`，须显式指定 `access.gateway.gatewayClassName`，默认端口 `2233`），并可经 cert-manager 签发 TLS 证书（证书仅在 `access.gateway.create: true` 时渲染）。

## 安全边界

| 配置 | 取值 | 作用 |
| --- | --- | --- |
| `privileged` | `false` | 不暴露宿主机设备节点 |
| `hostNetwork` / `hostPID` / `hostIPC` | 全部 `false` | 隔离宿主机命名空间 |
| `hostPath` 卷 | 零使用 | 只挂载受管 PVC、emptyDir、Secret/ConfigMap |
| `capabilities.drop` | `["ALL"]` | 清空默认能力集 |
| `capabilities.add` | `CHOWN`、`DAC_OVERRIDE`、`FOWNER`、`FSETID`、`KILL`、`SETGID`、`SETUID`、`NET_BIND_SERVICE`、`SYS_CHROOT`（仅在 `--enable-rdma` 且请求 RDMA 资源时追加 `IPC_LOCK`） | 仅保留包管理、内置 SSH 与按需 RDMA 所需的最小能力集；**全程不含 `CAP_SYS_ADMIN` 与 `CAP_MKNOD`**（涵盖 PID 1、SSH 与 `kubectl exec`） |
| `seccompProfile` | Pod 级 `RuntimeDefault` | OverlayFS 组装下沉至宿主机 `overlay-nri`，容器全生命周期受 `RuntimeDefault` Seccomp 约束，`mount` / `pivot_root` / `unshare` 等高危系统调用均被内核拦截 |
| 准入收敛（CRD CEL + `DevBox`/`DevBoxTemplate` Webhook + 控制器 + `devbox-init`） | 禁止 `spec.env` / `envFrom` 覆盖 `DEVBOX_*`、`NVIDIA_*`、`LD_PRELOAD`、`LD_AUDIT`、`LD_LIBRARY_PATH`、`LD_ORIGIN_PATH`、`LD_DEBUG_OUTPUT`、`LD_PROFILE`、`LD_PROFILE_OUTPUT`、`GLIBC_TUNABLES`、`GCONV_PATH`、`HOSTALIASES`、`NLSPATH`（`devbox-init` 运行时防御性剥离动态链接器注入变量，保留镜像内置 `LD_LIBRARY_PATH` 供 CUDA/NCCL 使用）；只读挂载 `/run/devbox` 保护 `devbox-init`，状态与 Agent Socket 隔离于 `/run/devbox-state`；非 root `runAsUser` 强制施加 `PR_SET_NO_NEW_PRIVS`；探针 `host` 必须为空；Webhook 严格校验 OpenSSH 公钥语法并拒绝 `command=`/`restrict` 等选项；禁止 `spec.volumes` 遮蔽 `/var/lib/devbox`、`/etc/profile.d`、`/run/devbox-state` 等路径或引用受管 `-rootdisk`/`-docker`/`-hostkey`/`-registry`/`-auth`/`devbox-commit-*`/`--devbox-registry-secret` 对象；禁止通配 `Exists` 与 `control-plane`/`master` toleration；Pod 标签透传收敛为 `--instance-type-label` + 可选 `--allowed-pod-labels`；Multus NAD 严格绑定 RDMA 请求并支持 `--rdma-allowed-networks` 白名单；可选 `--allowed-image-registries` 同时在 `DevBox` / `DevBoxTemplate` Webhook 与控制器解析/Rebase 生效 | 阻断动态链接器劫持、探针/SSH 注入、非 root 回升提权、跨 DevBox 篡改根盘/窃取密钥、越权网络接入与未授权镜像拉取 |
| 可选租户 `NetworkPolicy` | `--enable-tenant-network-policy`（Helm `networkPolicy.tenant.enabled: true`） | 为每个 DevBox Pod 托管 `<name>-netpol` 并为同命名空间 `DevBoxCommit` 构建 Job 托管独立的 `<commit>-build-netpol`（即使源 DevBox 在构建期间被删除也保持出网策略完整）：DevBox Ingress 仅放行同命名空间与显式/自动推导的网关命名空间（支持 `--tenant-netpol-gateway-namespaces` / `--tenant-netpol-gateway-pod-selector`，永不使用通配命名空间）；DNS Egress 限定 `kube-system` CoreDNS/kube-dns（53/5353，在 Cilium + NodeLocal DNSCache 集群上可同时开启 `networkPolicy.tenant.ciliumNodeLocalDNS.enabled: true` 仅放行本机 `host` 实体的 UDP/TCP 53 端口）；IPv4 `0.0.0.0/0` 与 IPv6 `::/0` 默认排除 `169.254.0.0/16`、`100.100.100.200/32`、`127.0.0.0/8`、`0.0.0.0/8`、RFC 1918（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`）、CGNAT（`100.64.0.0/10`）、`198.18.0.0/15`、`240.0.0.0/4`、`fe80::/10`、`fc00::/7`、`fd00:ec2::254/128`、`2002::/16`、`64:ff9b::/96`、`64:ff9b:1::/48`、`::1/128`、K8s API Server IP 与 `--tenant-netpol-blocked-cidrs`（访问集群内/私网镜像仓库或内网服务须通过 `--tenant-netpol-allowed-internal-cidrs` 或 `--tenant-netpol-allowed-egress-namespaces` 显式放行；开启 `kubernetesAccess` 时可通过 `--kubernetes-access-apiserver-cidrs` 显式放行 API Server） | 阻断 IPv4/IPv6 云元数据服务（IMDS）、API Server、节点 Kubelet 与跨租户/内网横移，同时覆盖 Commit 构建 Job 网络 |
| `sysctls` | `net.ipv4.ping_group_range: "0 2147483647"`（可由 `--devbox-ping-group-range` 收敛或禁用） | Kubernetes Safe Sysctl，允许容器内通过无特权 `SOCK_DGRAM` ICMP 套接字执行 `ping`，无需 `CAP_NET_RAW` |
| `automountServiceAccountToken` | `false` | 默认容器内零 ServiceAccount Token；仅当 Operator 显式开启 `--enable-kubernetes-access` 且 `DevBox.spec.kubernetesAccess` 通过 SA 白名单与标签校验时，才以显式 Projected Volume 挂载短效（默认 30m）Token 并生成只读 `/run/devbox-state/kubeconfig`（`tokenFile` 模式，不内联 JWT，`ephemeralContainers` 禁止挂载 `kube-api-access`） |
| 防误删双保险 | `spec.lifecycle.deletionProtection: true`（支持模板继承与显式 `false` 覆盖） | 模板感知 Webhook `ValidateDelete` 返回 `Forbidden` + 控制器 Finalizer `devbox.scclabs.dev/deletion-protection` 兜底，并自动豁免停机保留回收 |
| 资源归属防混同代理人 | 控制器对 Pod / PVC 的接管、打标、扩容、`pods/exec`、回收与删除均强制校验 `OwnerReference` 与 `managed-by=devbox` 归属 | 防止受限项目成员驱使控制器越权操作同命名空间非受管 Pod / PVC |
| Auto-Wake 凭证作用域 | `--wake-auth-token-namespaces`（Helm `wake.authTokenNamespaces`）与 `--wake-scoped-tokens-secret-name`（Helm `wake.scopedTokensSecretName`） | 唤醒凭证按命名空间授权：旧全局 token 仅对显式列出的命名空间生效（`"*"` 为显式集群级，空则 fail-closed），每命名空间 token 只能唤醒本命名空间的 DevBox；授权判定先于任何 Kubernetes 读写，拒绝（401 未认证 / 403 已认证但无权）不泄露目标 DevBox 是否存在。详见 [Auto-Wake 鉴权与授权作用域](#auto-wake-鉴权与授权作用域issue-121) |
| 镜像解析与传输防护 | 控制器 `RegistryResolver` 与 `devbox-commit` 全链路使用 SSRF 加固 `netutil.SafeRoundTripper`（拦截回环、链路本地/IMDS、未白名单私网 IP 与集群内 `.svc`/`.cluster.local`，合法内部仓库经 `--allowed-internal-registries` 显式放行）；限制 Config Blob ≤ 4 MiB；URL/错误日志凭证脱敏；分片上传器跨域重定向自动剥离认证头；`devbox-commit` 默认禁止向非回环明文 HTTP 仓库发送凭证 | 阻断控制面与构建侧 SSRF、超大 Config Blob OOM DoS 与推送凭证外泄 |

Commit Job 全程 `privileged: false`、`capabilities.drop: ALL`、`capabilities.add: ["DAC_OVERRIDE"]`、`seccompProfile: RuntimeDefault`、只读挂载源卷，不接触 `containerd.sock`，也不执行 `pivot_root`，并施加默认 CPU / 内存 / `/scratch` `emptyDir.sizeLimit` 上限（可由 `commit.resources` / `commit.scratchSizeLimit` 调整）：

- **推送凭证与仓库前缀约束**：`DevBoxCommit` 的构建 Job、在线快照与克隆 PVC 均运行在 `DevBoxCommit` 所在的租户命名空间，支持两种推送鉴权模式：
  - `namespace-secret`（默认兼容）：挂载同命名空间下的 `--devbox-registry-secret`（类型为 `kubernetes.io/dockerconfigjson`）；
  - `token-exchange`（多租户推荐）：`devbox-controller` 持有独立 System Robot 凭据（仅 `repository: pull, push`，由 Pod 只读挂载自 `devbox-system`，密码永不离开系统命名空间），启动与调谐期强制 Fail-Closed 校验 `--commit-allowed-repositories` 非空且所有规则含 `{namespace}`；每次提交经标准 OCI Distribution v2 `/v2/` 探测与同源 HTTPS Bearer Token Exchange（禁止 HTTP 降级与跨主机重定向，经 `netutil` SSRF 校验）换取仅限该单一目标仓库（及经授权的同租户/显式公共前缀基础镜像只读 `:pull`）的短效 Bearer JWT，通过控制器名称/标签/属主写守卫写入临时只读 Secret `devbox-commit-<commitNameHash>-auth`（`registrytoken` 字段，带 `OwnerReference`、`app.kubernetes.io/managed-by=devbox`、`devbox.scclabs.dev/commit-auth=true` 标签且禁止用户 DevBox 挂载），Job 进入终态或删除时立即显式删除；支持 `--commit-pull-secret` 将租户只读基础镜像拉取凭证与推送凭证分离；遇 Harbor 404 / 项目未初始化仅返回清晰错误提示，绝不自建 Harbor Project。
- **防根盘篡改、凭证打包与提权残留**：控制器向 `devbox-commit` 显式传入可信 `--base-image` / `--base-digest`（优先于盘内 `.meta/base-image.json`）与 `--arch`；扫描器通过 `openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS)` 与基于目录描述符 `openat(O_NOFOLLOW)` 的降级路径严格阻断中间目录与末端符号链接逃逸，保留文件真实数字 UID/GID 属主的同时自动剥离非 root/未知属主文件的 `setuid`/`setgid` 位与 `security.capability` 扩展属性，并默认按 `**/` 任意深度剔除 `var/lib/devbox/**` 以及 `**/.ssh/{id_*,*.pem,*.key,authorized_keys}`、`**/.kube/**`、`**/.docker/config.json`、`**/.netrc`、`**/.npmrc`、`**/.pypirc`、`**/.pgpass`、`**/.git-credentials`、`**/.aws/{credentials,sso/cache/**}`、`**/.config/gh/hosts.yml`、`**/.config/gcloud/**`、`**/.azure/**`、`**/.vault-token`、`**/.cache/huggingface/{token,stored_tokens}` 等用户个人凭证（含指向被排除目录内文件的硬链接拦截）。
- **多租户 P2P 镜像分发提示**：若集群启用 Spegel，**严禁**将私有租户固化镜像仓库加入 Spegel `registries`，仅限公共基础镜像库。
- **可选 NRI 准入策略**：Chart 提供 `admissionPolicy.nri.enabled: true`（Kubernetes ≥ 1.30 `ValidatingAdmissionPolicy`），禁止除 DevBox 控制器及豁免主体外的任何调用方在 Pod `CREATE`/`UPDATE` 中新增、修改或移除 `overlay.nri.scclabs.dev/*`、`docker.nri.scclabs.dev/*` 与 `resview.nri.scclabs.dev/*` 注解；当系统控制器（如 Kueue 清除 `schedulingGates`、VPA 等）对 Pod 执行 `UPDATE` 且既有 NRI 注解完全未变更时自动放行。

启用 `spec.docker.enabled: true` 时，DevBox Pod 本身仍完全满足 PSA `baseline`（零 `privileged`、零 `hostPath`、零 `CAP_SYS_ADMIN`）；内层容器由宿主机 [`scclabs/docker-nri`](https://github.com/scclabs/docker-nri) 通过 API 重写与强制 `docker-nri-runc` OCI Wrapper 双重收敛在所属 Pod 的 Cgroup 配额（含 `cpuset` 绑核与单进程 OOM 传递）、父容器 `CapBnd` 能力子集、父容器硬 `rlimit` 与 OOM 优先级下限、网络/PID/IPC 命名空间、白名单 GPU 设备及 `openat2(RESOLVE_IN_ROOT)` 容器内视图之内；同时当节点部署 [`scclabs/resview-nri`](https://github.com/scclabs/resview-nri) 时，`docker-nri-runc` 通过防软链逃逸的 OCI `CreateContainer` Hook 自动将外层生效的 `/proc` 与 `/sys` 资源视图继承至所有内层 `docker run` / `compose` / `buildx` 容器并尊重内层 `-m` / `--cpus` 子配额；客户端二进制目录以只读（`ro`）挂载、`docker.sock` 严格校验预期属主 UID（默认 `root` `UID 0`；当配置非 root `spec.security.runAsUser > 0` 时通过 `docker.nri.scclabs.dev/socket-uid.devbox` / `socket-gid.devbox` 委派给降权后的业务 UID/GID）且仅允许 `0600`/`0660`，并由 `devbox-init` 启动时做 fail-closed 校验。

## RBAC

- **用户聚合角色（默认关闭，按需启用）**：Chart 默认 `rbac.memberRoles: false`（不硬编码外部项目 Operator 标签），开启后渲染 `<prefix>-member-edit` 与 `<prefix>-member-view`（前缀由 `rbac.memberRolesNamePrefix` 控制，默认 `<fullname>`；设为 `"devbox"` 兼容旧名）：
  - `*-member-edit`：可创建 / 修改 / 删除 / 查看 `devboxes`、`devboxcommits`、`devboxoperations`（`/status` 子资源仅授予 `get` 只读权限，不可篡改状态），并对集群级 `devboxtemplates` 具有**只读**权限（`get` / `list` / `watch`）。
  - `*-member-view`：只读 `devboxes`、`devboxcommits`、`devboxoperations`、`devboxtemplates` 及对应 `/status`。
  - 聚合标签由 `rbac.memberRoleLabels.{edit,view}` 自由配置（如 Kubernetes 内置 `rbac.authorization.k8s.io/aggregate-to-edit: "true"` 或外部项目角色聚合标签）。
- **管理辅助角色**：`DevBoxTemplate`（写操作）与 `ImagePrewarm` 均为集群级资源，由集群管理员统一管理；`config/rbac/` 为所有 CRD（含 `devboxtemplate_{admin,editor,viewer}_role.yaml`）提供标准最小权限辅助角色。
- **控制器最小权限 ClusterRole**：
  - 核心权限：`devbox.scclabs.dev` 资源（`devboxes`、`devboxcommits`、`devboxoperations`、`imageprewarms`、`devboxtemplates` 只读及对应 `/status` 与在用 `/finalizers`）、`pods`、`pods/exec`（`create`）、`services`、`secrets`、`persistentvolumeclaims`、`configmaps`（`get`）、`nodes` 与 `persistentvolumes`（只读）、`batch/jobs`、`storage.k8s.io/storageclasses`（只读）、`snapshot.storage.k8s.io/volumesnapshots` 及 `volumesnapshots/status`（`get`）、`events`。
  - 按功能门控的可选权限：`networking.k8s.io/networkpolicies`（仅 `networkPolicy.tenant.enabled: true`；若同时配置 `networkPolicy.tenant.skipNamespaceLabelKeys` 则追加只读 `namespaces: get`）、`serviceaccounts: get`（仅 `kubernetesAccess.enabled: true`，用于校验 `kubernetesAccess.saRequiredLabel`）、`gateway.networking.k8s.io/{httproutes,grpcroutes}`（仅启用 HTTP 网关）、`gateway.networking.k8s.io/{tcproutes,gateways(get)}`（仅配置 `access.tcpGateway`）、`sshgw.scclabs.dev/{sshroutes,sshgateways}`（仅配置 `access.sshGateway`）、`tokenreviews`/`subjectaccessreviews`（仅 `metrics.enabled: true`）。Leader Election Role 授予命名空间级 `coordination.k8s.io/leases`（含 `delete`）与 `events`（`create`/`patch`）。
  - **两条安装路径权限等价**：`kustomize build config/default` 与 `helm template charts/devbox`（默认 values）授予 Manager ServiceAccount 的集群级 `(group,resource,verb)` 三元组逐条一致（92 / 92，双向差集均为 0）；可选权限在两侧由同一组门控提供——Helm 侧为 `networkPolicy.tenant.enabled` / `kubernetesAccess.enabled` / `access.{http,tcp,ssh}Gateway` / `metrics.enabled`，kustomize 侧为 `config/rbac/optional/<feature>` 组件（详见[部署与配置](./deployment.md)）。kustomize 部署者升级后需按 Manager 参数显式启用对应组件，否则相关调谐会因 `Forbidden` 失败。
  - **Wake `ReferenceGrant` 收紧为命名空间级**：`internal/controller/devbox_routes.go` 的 `ensureWakeReferenceGrant` 只会向 `Config.WakeServiceNamespace` 写入 `ReferenceGrant`，故该权限由集群级 ClusterRole 改为该命名空间内的 Role（与 Chart `templates/wake-rbac.yaml` 一致），不再随安装扩散至全集群。

## Auto-Wake 鉴权与授权作用域（issue #121）

自动唤醒代理的**全部唤醒入口**——`POST /wake/{namespace}/{name}` 与主机名路径（HTTPRoute Auto-Wake，经 `lookupHost` 解析出目标 DevBox）——都在**同一次判定**内完成鉴权与授权，授权通过前不发生任何 Kubernetes 读写：

- **401 Unauthorized**：未提供凭证、凭证格式非法（如缺少 `Bearer` 前缀）或凭证未匹配任何已配置 token；响应同时返回 `WWW-Authenticate: Bearer`（两条路径一致）。
- **403 Forbidden**：凭证有效（已认证），但**未授权**唤醒目标命名空间。响应体固定为 `forbidden: wake credential is not authorized for this namespace`，与目标 DevBox 是否存在、是否可唤醒无关；按 403 语义**不返回** `WWW-Authenticate`（凭据已被接受）。
- **授权目标是解析后的命名空间**：`/wake` 用路径中已通过 DNS1123 校验的 namespace；主机名路径用 `lookupHost` 解析出的目标 namespace，从不采用请求中其他可伪造字段。
- **存在性不泄露**：401 仅取决于客户端凭证与请求路径语法；403 在授权判定阶段直接返回，不读取 `DevBox` 对象。因此对已存在与不存在的目标，401 / 403 的状态码、响应体与耗时路径一致（「已授权但不存在的目标」才返回 404）。
- **400 先于 401/403**：目标命名空间/名称不满足 DNS1123 时先返回 400，再进入凭证判定，因此参与授权比较与被记录的目标坐标始终是合法值。这是本次修复引入的**唯一 HTTP 契约变化**：此前这类请求在未携带凭证时返回 401。主机名路径无路径参数，不受该顺序影响。
- **限流顺序不变**：按调用方 IP 令牌桶限流在鉴权之前执行且每次请求只计一次（主机名路径不在后续处理中重复计费）。

凭证形态（可单独配置，也可并用；并用时先判定按命名空间 token，未命中再判定旧全局 token，任一形授权即放行）：

| 形态 | 配置 | 语义 |
| --- | --- | --- |
| 每命名空间 token（多租户推荐） | `--wake-scoped-tokens-secret-name`（+ `--wake-scoped-tokens-secret-namespace`，默认 `DEVBOX_NAMESPACE`） | `Secret.Data` 的键为命名空间、值为该命名空间允许的 Bearer Token；token 只能唤醒**同名键命名空间**的 DevBox。可通过更新 Secret 轮换：代理对 Secret 做 30 秒 TTL 的进程内缓存，轮换最迟在 TTL 过期后的首个唤醒请求上生效（无后台轮询，Secret 不可读时按 fail-closed 处理）。Secret 缺失、不可读、未配置命名空间或键值为空 → 按没有可用 token fail-closed（401） |
| 旧全局 token（兼容） | `--wake-auth-token` / `DEVBOX_WAKE_AUTH_TOKEN` + `--wake-auth-token-namespaces` | 仅对显式列出的命名空间生效；`"*"` 表示显式恢复集群级语义；**列表为空 = 不授权任何命名空间（fail-closed）** |

启动期结构化告警（仅记录配置元数据，永不记录 token 值）：旧全局 token 未配置命名空间列表时输出 `WARNING`，并在其中给出 `--wake-auth-token-namespaces=*`（恢复原集群级行为）与 `--wake-scoped-tokens-secret-name`（迁移到按命名空间 token）两条路径；已配置 scoped Secret 名称但缺少命名空间时同样输出 `WARNING`，提示该 Secret 无法读取且不授权任何目标。

**迁移路径（破坏性变更）**：升级到本版本后，仅配置了 `--wake-auth-token`（或经 Helm 注入 `DEVBOX_WAKE_AUTH_TOKEN`）而未配置 `--wake-auth-token-namespaces` 的部署，唤醒请求将全部返回 403。二选一恢复：

- Helm：`wake.authTokenNamespaces: ["*"]`（或列出具体网关/租户命名空间）；
- CLI：`--wake-auth-token-namespaces='*'`；
- 或迁移到 `wake.scopedTokensSecretName` + 每命名空间 token 的 Secret（推荐，可轮换且无跨租户越权）。

**未覆盖的相邻缺陷（另案）**：当**完全未配置任何唤醒凭证**（既无 `--wake-auth-token` 也无 scoped Secret）时，代理仍按原有 fail-open 行为放行请求并输出启动 `WARNING`。本版本只把 token 非空时的鉴权/授权语义做对，该分支属于 issue #121 记录的相邻缺陷，未在本次变更中调整。（主机名路径同样遵循：完全未配置凭证时按 #123 留下的 fail-open 行为放行。）
