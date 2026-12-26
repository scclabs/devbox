# DevBox 及其依赖项目：零安全漏洞、零权限泄露与零缺陷实施方案

> [!NOTE]
> 本文档为早期安全加固阶段的历史实施方案归档；最新 CRD 字段、Helm 默认值、CLI 参数与部署契约请以 [crd.md](./crd.md)、[deployment.md](./deployment.md) 与 [security.md](./security.md) 为准。

> **审计基线**：
> - `scclabs/devbox`：`main`（Commit `3ce16be`，含 `#99`–`#103`）
> - 宿主机节点插件依赖：`scclabs/overlay-nri`（`v0.1.2` / `9737a1b`）、`scclabs/docker-nri`（`a879ba8`）、`scclabs/resview-nri`（`b3aa542`）、`scclabs/loop-csi`（`e46e508`）
> - 北向接入与鉴权网关依赖：`scclabs/gateway-authz`（`2e62730` / `c63f410`）、`scclabs/sshgw`（`v0.6.4` / `b8438fd`）
> - 平台解耦协同组件：`scclabs/workspace`（`d5cf45d`）、`scclabs/voltrash`（`v0.6.0` / `822fbb4`）、`scclabs/metering`（`v0.5.0` / `6a3c6f7`）
>
> **研发红线约束**：严格遵守 [`AGENTS.md`](../AGENTS.md) 全部红线——`devbox` 与 `workspace` 完全解耦（不引入或读取 `workspace.scclabs.dev` CRD）；严禁手工编辑 `config/crd/bases/*.yaml`、`config/rbac/role.yaml`、`config/webhook/manifests.yaml`、`charts/devbox/crds/*.yaml`、`**/zz_generated.*.go` 与 `PROJECT`（统一经 `make manifests generate` 生成）；控制器保持幂等、`Update`/`Patch` 前重新 `Get` 并加乐观并发锁；E2E 破坏性测试仅在隔离 Kind 集群执行。

---

## 1. 总体架构信任边界与问题全景

### 1.1 全栈信任边界与依赖拓扑

```mermaid
flowchart TB
    subgraph Northbound["北向公网 / 租户客户端（不可信流量与不可信凭据）"]
        CLI["kubectl-devbox / OpenSSH / IDE"]
        Browser["HTTP / gRPC / TCP 客户端"]
    end

    subgraph Gateways["北向网关信任域（跨租户共享数据面）"]
        SSHGW["scclabs/sshgw (v0.6.4+)\nSSHGateway / SSHRoute / SSHAccessPolicy"]
        Envoy["Gateway API 数据面 (Envoy / agentgateway)"]
        GWAuthz["scclabs/gateway-authz\next_authz + HTTPAccessPolicy"]
        Envoy <-->|"ext_authz"| GWAuthz
    end

    subgraph ControlPlane["集群控制面信任域（高权限 ServiceAccount）"]
        DevBoxMgr["scclabs/devbox Manager\nReconcilers + Webhooks + WakeServer"]
        Platform["解耦平台组件\nworkspace (PodMutator) / voltrash (PV 回收) / metering"]
    end

    subgraph TenantNS["租户命名空间（多用户共享或单租户隔离，不可信租户）"]
        DevBoxPod["DevBox Pod (PSA baseline)\ndevbox-init (PID 1) + sshhost + 用户进程"]
        CommitJob["DevBoxCommit Build Job\ndevbox-commit + ext4 解析 + OCI 推送"]
    end

    subgraph HostTCB["宿主机可信计算基 TCB（root / privileged / 内核态）"]
        OverlayNRI["scclabs/overlay-nri\nNRI + OCI CreateContainer Hook"]
        DockerNRI["scclabs/docker-nri\nPer-Pod dockerd + PodProxy + docker-nri-runc"]
        ResviewNRI["scclabs/resview-nri\nFUSE /proc & /sys 资源视图"]
        LoopCSI["scclabs/loop-csi\n稀疏 ext4 disk.img + FIFREEZE/FITHAW"]
    end

    CLI -->|"SSH :2222"| SSHGW -->|"HostKey 钉扎 + Identity"| DevBoxPod
    Browser -->|"HTTPS / gRPC / TCP"| Envoy --> DevBoxPod
    SSHGW -.->|"POST /wake (待补齐)"| DevBoxMgr
    Envoy -.->|"POST /wake"| DevBoxMgr
    DevBoxMgr -->|"调谐 Pod/PVC/Secret/Route/NetPol"| TenantNS
    Platform -.->|"Pod Webhook / PV Released / OwnerRef"| TenantNS
    OverlayNRI -->|"MS_MOVE + userxattr overlay"| DevBoxPod
    DockerNRI -->|"docker.sock 代理 + runc 沙箱"| DevBoxPod
    ResviewNRI -->|"只读 FUSE bind"| DevBoxPod
    LoopCSI -->|"RWO loop / raw disk.img"| TenantNS
```

### 1.2 核心安全不变量（Security Invariants）

本实施方案将以下 7 条不变量确立为跨仓库强门禁，任何代码变更与默认部署配置均不得违反：

1. **宿主机零逃逸（Zero Host Escape）**：容器内任意进程（含 UID 0、持久化 `upper/` 恶意软硬链接、内层 `docker run`/`docker cp`/`buildx`、手工构造的块盘字节流）绝不能读写宿主机根文件系统、不能污染宿主机挂载命名空间或耗尽宿主机 `/run` tmpfs / FUSE 句柄池。
2. **RBAC 零混同代理（Zero Confused Deputy）**：控制器与网关在代租户引用任何 `Secret`、`PVC`、`VolumeSnapshot`、`HTTPRoute`/`GRPCRoute`/`SSHRoute` 或基础镜像时，必须严格校验资源归属（`OwnerReference`）、显式授权标签（Opt-in Label）、资源类型（`Secret.Type`）与命名空间边界，绝不允许无 `Secret` 读权限的成员通过 CRD 字段探测、挂载或跨租户复用受管凭据。
3. **网络与构建零 SSRF（Zero SSRF）**：控制面镜像解析器、`devbox-commit` 构建容器与 Auto-Wake 唤醒链路对一切外部/用户指定域名均强制走 `SafeRoundTripper` 与最小 Egress `NetworkPolicy`，绝不将未校验的用户输入加入内部主机白名单。
4. **认证与路由零开锁失败（Strictly Fail-Closed Authz）**：北向网关（`gateway-authz`、`sshgw`）在缓存未同步、主机名冲突、通配域名、非法 CIDR、过期规则或异常请求头（`X-Forwarded-Host`、`X-Client-IP`、`X-Forwarded-For`）场景下一律 **Fail-Closed（拒绝访问）**，绝不返回 `200 OK` 放行。
5. **非特权与最小权限（Least Privilege by Default）**：非 root DevBox（`runAsUser > 0`）绝不能通过镜像 `/etc/passwd`、内层 `docker-nri` 容器或目录 `chown` 回升至 `UID 0` / `GID 0`；跨组件公钥分发（如 `sshgw` 身份公钥）一律通过 `ConfigMap` 投射，彻底消除跨组件私钥 `Secret` 读取权限。
6. **生命周期与存储零死锁/零泄漏（Zero Deadlock & Zero Leak）**：任何非法输入、节点宕机、进程崩溃或并发调谐冲突均必须在有界时间内收敛至终态并释放临时快照、克隆卷、文件冻结（`FIFREEZE`）与连接槽位；PID 1 停机必须保证所有子进程组优雅退出后再执行最终 `syncfs`。
7. **跨组件契约强一致（Verified Cross-Repo Contracts）**：`devbox` 与 `workspace`、`voltrash`、`metering`、`sshgw`、`gateway-authz`、`*-nri`、`loop-csi` 的注解、环境变量、PV 生命周期状态机及 Go 依赖安全补丁版本通过自动化契约测试持续锁定。

### 1.3 全量审计发现汇总统计

通过对 `devbox` 及全部 9 个关联仓库的逐行代码审计，共定位 **33 项安全漏洞/权限泄露隐患** 与 **26 项程序缺陷（含死锁、数据丢失、竞态与规模化性能退化）**：

| 仓库 / 领域 | Critical | High | Medium / Low | 核心风险摘要 |
| --- | :---: | :---: | :---: | --- |
| **`scclabs/devbox`（控制面 + 数据面 + CLI）** | 0 | 11 | 18 | `#102` `auth.secretRef` 混同代理与 `*-auth` 挂载窃取、`#103` `devbox-commit` SSRF 白名单绕过与共享推送密钥跨租户盗取镜像、`envFrom` 注入 `NVIDIA_VISIBLE_DEVICES=all` 暴露整机全部 GPU、`commit` 硬链接绕过密钥剔除、非 root `GID 0` 提权、PID 1 停机丢数据、`>=58` 字符 Commit 永久死锁、`#102` 每次调谐无缓存 `SecretList` 压垮 API Server、`cron` 步长整数溢出、`ext4` 截断日志标签重放 |
| **`scclabs/docker-nri`** | 1 | 4 | 1 | **宿主机逃逸**：未拦截 `GET/PUT /containers/{id}/archive`（`docker cp`）配合 bind 相对软链与 `dockerd` 可写宿主机 `/` 任意读写宿主机；非 root 外层借内层 root 提权；BuildKit `/grpc` 绕过镜像白名单；3 类配额绕过；`guestDir` 写满宿主机 `/run` |
| **`scclabs/overlay-nri`** | 0 | 3 | 3 | `resolveInRootSafe` 缺失 `RESOLVE_NO_XDEV` 导致宿主机 root 跨挂载点软链遍历；`Bidirectional` 传播导致宿主机 tmpfs 永久泄漏；缺失内置 VAP 与宿主机 kubelet 卷路径强校验 |
| **`scclabs/resview-nri`** | 0 | 2 | 1 | `--serve-fuse` 无 `recover()` 且崩溃后存量容器 `/proc` 永久 `ENOTCONN`；嵌套 `docker-nri` 容器耗尽全局 65,536 FUSE 句柄导致整机 `EMFILE` |
| **`scclabs/loop-csi`** | 0 | 3 | 3 | `Block -> Filesystem` 克隆/恢复使宿主机内核 `mount` 与 root `e2fsck` 直接解析租户恶意构造的超级块；默认开启 `Ephemeral` 允许 `100Ti` 绕过配额与 `trimInterval: 1ns` 死循环 DoS；4 条 `FIFREEZE` 永久冻结死锁路径 |
| **`scclabs/gateway-authz`** | 4 | 3 | 0 | **认证全面绕过**：跨命名空间同名 `HTTPRoute` 后写覆盖/删除清空全局 `hostIndex`；未同步 `GRPCRoute`/通配域名/未知域名 Fail-Open `200 OK`；无条件信任客户端 `X-Forwarded-Host` 与 `X-Client-IP`/最左 `X-Forwarded-For`；全集群无过滤缓存所有 `Secret`；`strip-authorization` 解析后完全未生效 |
| **`scclabs/sshgw`** | 0 | 2 | 2 | `Secret/sshgw-identity` 混放主私钥迫使 `devbox` 读取网关私钥（或权限受限时静默吞掉 `403` 导致全量 SSH 登录失败）；Hyperscale `SnapshotServer` 明文无鉴权暴露全量路由表且重启更换临时签名公钥触发代理全量滚动重启 |
| **平台联动契约（`workspace` / `voltrash` / `metering`）** | 2 | 1 | 1 | **GPU 不可用**：`devbox` 注入 `NVIDIA_VISIBLE_DEVICES=void` 后 `workspace` 注入 GPU 却未移除该变量导致容器内 0 GPU；**存储永久泄漏**：`devbox` `moveToTrash` 剥离 OwnerRef 保留 `Bound` PVC，而 `voltrash` 仅回收 `Released` PV，导致磁盘永不回收且永久计费 |
| **第三方依赖与供应链（全栈 7 仓）** | 0 | 1 | 2 | `devbox` 的 `golang.org/x/crypto v0.54.0` 落后于 `v0.60.0` 安全补丁；`*-nri` 间接依赖 `golang.org/x/net v0.25.0` / `grpc v1.65.1` 含历史 CVE；`devbox` 缺失 PR 自动测试/漏洞扫描工作流 |

---

## 2. `devbox` 本项目：零安全漏洞与零权限泄露实施方案

### 2.1 控制面、准入与 RBAC 安全加固

#### [DBOX-SEC-01] [HIGH] 修复 `spec.access.ports[].auth.secretRef` 混同代理引用与 Secret 探测预言机（`#102`）
- **代码位置**：
  - `internal/controller/devbox_port_auth.go:135-137`
  - `internal/controller/devbox_routes.go:525-538`
  - `internal/webhook/v1alpha1/devbox_webhook.go:62-74, 608-617`
  - `cmd/main.go:626-638`
- **根因与攻击路径**：
  1. `devbox-member-edit` 聚合角色故意不授予租户命名空间的 `secrets` `get/list` 权限。
  2. `ensurePortAuthSecret` 在配置了 `port.Auth.SecretRef.Name` 时**未做任何 `r.Get` 或 `validateManagedSecretRef` 校验即原样返回**，随后控制器将其写入 `HTTPRoute`/`GRPCRoute` 的 `auth.scclabs.dev/secret` 注解，驱使高权限 `gateway-authz` 读取该 Secret。
  3. 攻击者可将 `secretRef.name` 指向同命名空间其他用户的 `<other-devbox>-port-<port>-auth`、非 `-registry` 后缀命名的 `--devbox-registry-secret`（如 `harbor-push`），或包含 `data["token"]` 的 `kubernetes.io/service-account-token` Secret（配合 `mode: Bearer, stripAuthorization: false` 即可在线探测并回传 Token）。
- **实施修复方案**：
  1. **托管生成的端口鉴权 Secret 统一打授权标签**：在 `devbox_port_auth.go` 创建/更新受管 `<box>-port-<port>-auth` 时写入标签 `auth.scclabs.dev/credentials: "true"`（与 `gateway-authz` 的 `GWAUTHZ-5` 联动）。
  2. **控制器强校验 `secretRef`**：在 `ensurePortAuthSecret`（`devbox_port_auth.go:135`）中：
     - 调用 `r.validateManagedSecretRef` 拦截所有平台保留后缀与 `r.Config.RegistrySecret`；
     - 通过 `r.reader().Get` 读取目标 Secret：若 `isManagedDevBoxSecret(sec) && !isOwnedByDevBox(sec, box)` 则拒绝（禁止跨 DevBox 借用他人的受管端口鉴权 Secret）；
     - 强制校验 `sec.Type == corev1.SecretTypeOpaque` 且带有用户显式授权标签 `auth.scclabs.dev/credentials == "true"`，严禁引用 `kubernetes.io/service-account-token`、`kubernetes.io/dockerconfigjson`、`kubernetes.io/tls`、`helm.sh/release.v1`。
  3. **Webhook 同步拦截**：在 `WebhookOptions`（`devbox_webhook.go:62`、`cmd/main.go:627`）传入 `RegistrySecret: cfg.RegistrySecret`，在 `DevBox` 与 `DevBoxTemplate` 准入阶段直接拒绝引用 `RegistrySecret` 与受管 Secret 名称。

#### [DBOX-SEC-02] [HIGH] 修复借 Volume / Env TOCTOU 挂载窃取他人 `<devbox>-port-<port>-auth` 明文凭据（`#102`）
- **代码位置**：
  - `internal/policy/policy.go:40-41, 224-228`
  - `internal/controller/devbox_pod.go:928-962`
  - `api/v1alpha1/devbox_types.go:149, 180, 188, 341, 474`
  - `api/v1alpha1/devboxtemplate_types.go:49, 78, 86`
  - `api/v1alpha1/imageprewarm_types.go:38-47`
- **根因与攻击路径**：
  - `<box>-port-<port>-auth` 在 `Secret.Data` 中存放了明文 `password` / `token`（`devbox_port_auth.go:97, 102`），但 `policy.IsManagedSecretName` 及全部 CRD CEL 规则仅拦截 `-hostkey` 与 `-registry`，漏掉了 `-auth`。
  - 共享命名空间下的攻击者可先创建带 `optional: true` 的 `DevBox` 挂载 `victim-port-http-auth`（此时 Secret 尚未存在，`validateManagedSecretRef` 遇到 `NotFound` 直接放行 `return nil`）；待受害者启用端口鉴权后，kubelet 自动将该明文 Secret 投射进攻击者已运行的容器内。
- **实施修复方案**：
  1. **收敛受管 Secret 秘密数据**：`generatePortAuthSecretData`（`devbox_port_auth.go:82-108`）在 `Basic` 模式下仅持久化 `username` 与 `htpasswd`（bcrypt 哈希），不在长期存储的 `Secret` 中保留冗余明文或仅在单次展示机制下生成；`Bearer` 模式仅向**所属 `DevBox` 本身**开放可选只读获取路径（例如允许所属 `DevBox` 自身通过受控机制读取自有端口凭据，或由用户预先创建带 `auth.scclabs.dev/credentials: "true"` 的 Secret）。
  2. **扩展保留后缀至 `-auth`**：在 `policy.IsManagedSecretName`（`policy.go:224`）及 `devbox_types.go`、`devboxtemplate_types.go`、`imageprewarm_types.go` 的全部 CEL 校验规则中增加 `!self.endsWith('-auth')`（或拦截 `-port-` + `-auth` 模式，统一保留 `-hostkey`、`-registry`、`-auth` 三类后缀供平台专用），执行 `make manifests generate` 同步 CRD。
  3. **消除 `NotFound` TOCTOU 盲区**：在 `devbox_controller.go` 已有运行中 Pod 的稳态调谐路径上同样校验引用的外部 Secret 标签（若运行时发现已挂载了 `isManagedDevBoxSecret(sec) && !isOwnedByDevBox(sec, box)` 的 Secret，立即将该 Pod 置为安全失败并终止重建）。

#### [DBOX-SEC-03] [HIGH] 修复 `devbox-commit` 将不可信目标仓库注入 `AllowedHosts` 导致的 SSRF 防护绕过（`#103`）
- **代码位置**：
  - `cmd/devbox-commit/main.go:338, 355, 408-414`
  - `internal/commit/blob.go:714-730`
  - `internal/netutil/transport.go:310-321`
  - `internal/controller/devboxcommit_controller.go:311-326, 585-638`
- **根因与攻击路径**：
  - `devbox-commit` 从用户自由填写的 `spec.destination.repository` 提取 `destHost := destRepo.RegistryStr()`，并将其直接填入 `netutil.SafeTransportOptions{AllowedHosts: []string{destHost}}`！
  - 在 `netutil/transport.go:310-315` 中，命中 `AllowedHosts` 会同时置 `allowedInternal = true` 和 `allowedLoopback = true`，且对回环地址免除 HTTPS 要求。当集群未配置 `--commit-allowed-repositories`（默认空）时，任何可创建 `DevBoxCommit` 的租户均可向集群内 Service（如 `devbox-wake.devbox-system.svc:8082`）、RFC1918 内网及本 Pod 回环端口发起 SSRF 请求，并通过 `/dev/termination-log` → `DevBoxCommit.status.message` 回显响应详情。
- **实施修复方案**：
  1. **立即移除不可信 `destHost` 白名单**：在 `cmd/devbox-commit/main.go` 与 `internal/commit/blob.go` 中彻底删除将 `destHost` 放入 `SafeTransportOptions.AllowedHosts` 的逻辑；集群构建 Job 中强制 `AllowLoopback: false`、`RequireHTTPS: !plainHTTP`（默认禁止明文 HTTP）。
  2. **仅透传管理员受信内网仓库列表**：在 `cmd/devbox-commit` 新增 `--allowed-internal-registries` 参数，由 `DevBoxCommitReconciler.commitContainer` 将管理员配置的 `r.Config.AllowedInternalRegistries` 显式传入，作为 `SafeTransportOptions.AllowedHosts` 的**唯一**来源。
  3. **控制器侧前置拦截**：在 `DevBoxCommitReconciler.validateDestinationRepository`（`devboxcommit_controller.go:311`）中复用 `netutil` 主机校验逻辑，未命中 `AllowedInternalRegistries` 时直接拒绝回环地址、链路本地/IMDS IP、`*.svc` / `*.cluster.local` 等内部域名。

#### [DBOX-SEC-04] [HIGH] 修复共享 `--devbox-registry-secret` 与 `.meta/base-image.json` 回退导致的跨租户私有镜像窃取与覆写（`#103`）
- **代码位置**：
  - `internal/controller/devboxcommit_controller.go:449-469, 598-608, 647-652`
  - `cmd/devbox-commit/main.go:198, 340, 368-376, 593-618`
  - `internal/controller/devbox_pod.go:443-449, 1045-1050`
- **根因与攻击路径**：
  1. **伪造 `.meta/base-image.json` 触发 OCI 跨仓库 Blob Mount 盗取他人私有镜像**：当 `DevBox` 通过 `templateRef` 指定镜像且处于未启动过的 `Stopped` 状态时，`box.Status.ActiveImage` 与 `box.Spec.Image` 均为空，`commitContainer`（`devboxcommit_controller.go:598-608`）不会传递 `--base-image` 与 `--base-digest`；`devbox-commit` 回退读取用户盘上可伪造的 `.meta/base-image.json`，并携带容器内挂载的 `--devbox-registry-secret` 去拉取受害者仓库 `cr.example.com/tenant-b/secret:v1` 的 Manifest 并执行跨仓库 Blob Mount 到攻击者自己的 `cr.example.com/tenant-a/stolen:v1`！
  2. **`effectiveImagePullSecrets` 无条件注入与 `PullIfNotPresent` 节点缓存越权复用**：`devbox_pod.go:443-449` 未检查 `RepositoryAllowed(box.Namespace, imgRepo)` 即向所有 DevBox Pod 注入 `r.Config.RegistrySecret`；且 `devbox_pod.go:1046` 仅在 `len(box.Spec.ImagePullSecrets) > 0` 时设置 `PullAlways`，若私有镜像由 `r.Config.RegistrySecret` 拉取缓存在节点上，同节点其他未填 `imagePullSecrets` 的租户可通过 `PullIfNotPresent` 免密启动该镜像。
- **实施修复方案**：
  1. **禁止未初始化根盘提交 & 禁用集群模式盘内元数据回退**：在 `DevBoxCommitReconciler.reconcileCommit` 中强制要求 `box.Status.ActiveImage != ""` 且 `box.Status.ActiveImageDigest != ""`（否则以 `RootDiskUninitialized` 终态失败），始终向 `devbox-commit` 传入经控制器锁定并过白名单校验的 `--base-image` 与 `--base-digest`；为 `devbox-commit` 增加 `--require-explicit-base=true`（控制器固定开启），彻底禁止在集群构建中信任盘内 `.meta/base-image.json`。
  2. **按命名空间仓库前缀收敛 `RegistrySecret` 注入与 `PullAlways`**：
     - 在 `Config.Validate()` 中：当配置了 `--devbox-registry-secret` 且 `--commit-allowed-repositories` 为空时拒绝启动（或强制要求显式配置如 `cr.example.com/{namespace}/`），并在部署文档中明确多租户命名空间应分发**仅限本命名空间仓库前缀权限的独立 Robot Token**；
     - 在 `effectiveImagePullSecrets`（`devbox_pod.go:443`）中仅当目标镜像命中 `r.Config.RepositoryAllowed(box.Namespace, imgRepo)` 时才附加 `r.Config.RegistrySecret`；
     - 在 `mainContainer`（`devbox_pod.go:1046`）中将 `PullAlways` 判定改为 `len(effectivePullSecrets) > 0`（涵盖注入了 `RegistrySecret` 的私有镜像），防止节点层镜像缓存跨租户免密复用。

#### [DBOX-SEC-05] [HIGH] 修复无前缀 `spec.envFrom` 绕过 `NVIDIA_VISIBLE_DEVICES`（1 卡 Pod 暴露整机全部 GPU）与动态链接器黑名单
- **代码位置**：
  - `internal/controller/devbox_pod.go:496-500, 909-926, 1058-1059`
  - `internal/webhook/v1alpha1/devbox_webhook.go:351-388`
  - `internal/initroot/env.go:40-45`
- **根因与攻击路径**：
  1. 当租户申请 1 张 GPU（`hasGPU == true`）时，`devbox_pod.go:496` 不会在 `container.Env` 中写入 `NVIDIA_VISIBLE_DEVICES`。若租户通过 `spec.envFrom` 引用无前缀 `ConfigMap` 注入 `NVIDIA_VISIBLE_DEVICES=all` 或 `NVIDIA_DRIVER_CAPABILITIES=all`，kubelet 将其合入容器 OCI `process.env`，宿主机 `nvidia-container-toolkit` 据此向仅申请 1 卡的容器挂载**宿主机上的全部物理 GPU 与全套驱动能力**！
  2. `initroot.SanitizeEnv`（`internal/initroot/env.go:40-45`）仅剥离了 4 个变量，遗漏了 `policy.go` 已封禁的 `GLIBC_TUNABLES`（如 CVE-2023-4911 Looney Tunables 攻击面）与 `LD_DEBUG_OUTPUT`（任意文件覆写风险）。
- **实施修复方案**：
  1. **控制器与 Webhook 实时校验 `envFrom` 源键名**：在 `DevBoxReconciler.validateEnvFrom`（`devbox_pod.go:909`）中，当 `src.Prefix == ""`（或任意前缀拼接后）时，通过 `r.reader().Get` 读取引用的 `ConfigMap` / `Secret` 的键名列表（仅校验 `Key`，不记录 `Value`），凡 `policy.IsForbiddenEnvName(src.Prefix + key)` 为真立即拒绝创建/运行 Pod；同时对 `ConfigMap` 建立 `.Watches()` 以便键名被事后篡改时触发重校验。
  2. **锁定 NVIDIA 驱动能力边界**：当 `hasGPU == true` 时，在 `container.Env`（优先级高于 `envFrom`！）显式写入 `NVIDIA_DRIVER_CAPABILITIES=compute,utility`，并在 `overlay-nri` / NRI 层或准入层确保用户无法通过 `envFrom` 注入 `NVIDIA_VISIBLE_DEVICES=all`。
  3. **对齐运行时动态链接器剥离清单**：将 `GLIBC_TUNABLES`、`LD_DEBUG_OUTPUT`、`LD_PROFILE`、`LD_PROFILE_OUTPUT`、`HOSTALIASES`、`NLSPATH` 全部加入 `internal/initroot/env.go` 的 `forbiddenDynamicLoaderEnvKeys` 及 CRD CEL 的 `env` 黑名单。

#### [DBOX-SEC-06] [HIGH] 修复 `devbox-commit` 硬链接绕过个人密钥剔除规则（`excludedInodes` 失效与路径深度盲区）
- **代码位置**：
  - `internal/commit/scanner.go:174, 190-227, 370-374`
  - `internal/commit/source.go:192-246`
  - `internal/commit/exclude.go:47-66`
- **根因与攻击路径**：
  1. `DirSource` 实现了 `filteredWalker`（`WalkFiltered`），遇到被排除的密钥文件时直接跳过 `de.Info()`，导致 **`lw.excludedInodes` 在挂载型 OverlayFS 提交中永远为空（100% 死代码）**！用户或脚本只要曾执行过 `ln /root/.ssh/id_ed25519 /workspace/key_backup`，私钥就会被打包进推送的 OCI 镜像层。
  2. 即便在 `Ext4Source` 中：单遍字典序遍历使得 `"app/key"` 先于 `"root/.ssh/id_ed25519"` 被写出；且对 `root/.kube/**` 等整目录排除返回 `fs.SkipDir`，目录内文件的 inode 从未被记录。
  3. `exclude.go` 仅匹配 `root/<secret>`、`home/*/<secret>` 与单层 `*/<secret>`，漏掉了非 root 自定义多级目录（如 `/opt/user/.ssh/id_rsa`、`/home/team/alice/.aws/credentials`）。
- **实施修复方案**：
  1. **两阶段 Inode 预收集**：在正式流式写出 tar 层之前，先对所有命中 `secretExclusion` 的路径及被排除的敏感目录子树执行一次轻量级 `Lstat` 预扫描（不读文件内容），将所有 `Nlink > 1`（或全部被排除常规文件）的 `(dev, ino)` 写入 `excludedInodes` 集合；随后在第二遍打包任意路径时，只要 `(dev, ino)` 命中 `excludedInodes` 一律剔除并记录告警日志。
  2. **任意深度敏感凭据后缀匹配**：在 `internal/commit/exclude.go` 中将个人私钥与云凭据模式升级为任意深度匹配（覆盖 `**/.ssh/{id_*,*.pem,*.key,authorized_keys}`、`**/.kube/**`、`**/.docker/config.json`、`**/.aws/{credentials,sso/cache/**}`、`**/.config/gcloud/**`、`**/.azure/**`、`**/.netrc`、`**/.git-credentials`、`**/.vault-token`、`**/.cache/huggingface/{token,stored_tokens}`）。

#### [DBOX-SEC-07] [MEDIUM-HIGH] 修复非 root `runAsUser > 0` 通过 `/etc/passwd` 回升至主组 `GID 0`（root 组提权）
- **代码位置**：
  - `internal/initroot/proc_linux.go:116-127`
  - `internal/initroot/prepare.go:348-356`
  - `internal/sshhost/cred_linux.go:123-134, 285-296`
- **根因**：当管理员模板强制指定 `runAsUser: 1000` 而未显式指定 `runAsGroup` 时，上述 4 处代码从容器镜像 `/etc/passwd` 解析该 UID 的主 GID，但未检查 `parsed > 0`。若用户镜像中写入 `dev:x:1000:0:...`，所有受管进程、钩子与 SSH 会话均获得 **`GID 0`（root 组）**，并可读写 `0:0 0660` 的 `/run/devbox-docker/docker.sock` 及 root 组敏感文件。
- **实施修复方案**：在 4 处 `buildCredential` / `chown` 逻辑中统一收敛：当 `*runAsUser > 0 && runAsGroup == nil` 时，仅当 `parsedGID > 0 && parsedGID <= math.MaxInt32` 时才采纳 `/etc/passwd` 中的 GID；若 `parsedGID == 0` 则回退为 `gid = uid`（仅当 `spec.security.runAsGroup` 显式设为 `0` 时才允许 GID 0）。

#### [DBOX-SEC-08] [MEDIUM-HIGH] 修复共享命名空间内跨 DevBox / 临时构建 `VolumeSnapshot` 越权克隆
- **代码位置**：`internal/controller/devbox_pod.go:299-323`、`internal/controller/devboxoperation_controller.go:496-505, 800-818`
- **根因**：控制器禁止 `spec.volumes` 挂载他人的 `*-rootdisk` PVC，但 `spec.rootDisk.fromSnapshot` 与 `RestoreRootDisk` 未校验 `VolumeSnapshot` 标签，允许同命名空间成员克隆在线 `DevBoxCommit` 产生的临时 `<commit>-snapshot` 或非 DevBox 数据库快照，且 `RestoreRootDisk` 未校验快照是否归属本 `DevBox`。
- **实施修复方案**：
  1. 在 `validateVolumeSnapshotForRootDisk` 与 `executeRestoreRootDisk` 中**无条件拒绝**带有 `devbox.scclabs.dev/commit` 标签的临时构建快照；
  2. 要求快照必须携带 `app.kubernetes.io/managed-by: devbox`（或显式授权标签 `devbox.scclabs.dev/allow-clone: "true"`）；
  3. `DevBoxOperation` 的 `RestoreRootDisk` 默认仅允许恢复归属同一 `box.Name`（`snap.Labels[LabelDevBoxName] == box.Name`）的快照，跨实例恢复须走新建 `clone`。

#### [DBOX-SEC-09] [MEDIUM-HIGH] 收敛 `ImagePrewarm` 跨命名空间拉取密钥镜像同步边界
- **代码位置**：`internal/controller/imageprewarm_controller.go:398-503`、`api/v1alpha1/imageprewarm_types.go:38-47`、`config/rbac/imageprewarm_editor_role.yaml`
- **实施修复方案**：
  1. 在 `syncPrewarmPullSecrets` 中禁止跨命名空间复制 `ref.Name == r.Config.RegistrySecret` 或命中 `policy.IsManagedSecretName(ref.Name)` 的受管 Secret；
  2. 新增控制器参数 `--prewarm-allowed-secret-namespaces`（默认仅允许 `prewarm-namespace` 本命名空间，或要求源 Secret 显式标注 `devbox.scclabs.dev/allow-prewarm: "true"`），防止将某租户私有镜像预热到全集群节点缓存；
  3. 在 `imageprewarm_types.go` 补齐 CEL 禁止 `-hostkey` / `-registry` / `-auth` 后缀，并在 RBAC 文档与注释中明确 `imageprewarm-editor-role` 仅限集群管理员绑定。

#### [DBOX-SEC-10 ~ 15] 数据面隔离、SSH 防 DoS、NetworkPolicy、WakeServer 与准入默认加固

| 编号 | 级别 | 位置 | 隐患根因 | 实施修复方案 |
| --- | :---: | --- | --- | --- |
| **DBOX-SEC-10** | MEDIUM | `internal/sshhost/agent.go:139, 151-197` | `createAgentSocket` 将 `/run/devbox-state/agent-<hex>` **目录本身** `chown` 给非 root `RunAsUser`（且失败回退 `/tmp`），非 root 用户可写满 `16Mi` `devbox-state` 触发 Kubelet 驱逐整个 Pod，或在 `/tmp` 下重命名目录干扰 UID 0 `RemoveAll` | 严禁回退 `/tmp`；保持 `agentDir` 属主为 `0:0`、权限 `0711`（`drwx--x--x`，非 root 可穿越但不可创建/删除文件），**仅**将内部 `agent.sock` `chown` 为 `RunAsUser:RunAsGroup` `0600`（继续配合 `SO_PEERCRED` 校验） |
| **DBOX-SEC-11** | MEDIUM | `internal/initroot/docker.go:243-259` | `ensureDockerSocketSymlink` 以 UID 0 调用路径级 `os.MkdirAll` / `os.Remove` / `os.Symlink` 操作 `/var/run/docker.sock`，若持久盘 `/var` 或 `/var/run` 被替换为恶意软链将越界删除/建链 | 使用 `O_DIRECTORY\|O_NOFOLLOW` 打开 `/var`，仅当 `/var/run` 为真实目录或精确指向 `/run`（`../run`）时，基于目录 FD 执行 `fstatat(AT_SYMLINK_NOFOLLOW)` + `unlinkat` + `symlinkat` |
| **DBOX-SEC-12** | MEDIUM | `internal/sshhost/server.go:47-55, 529-586, 916-941` | (1) 认证前 TCP 连接直接占用全局 `MaxConnections=64` 信号量，64 个空 TCP 连接即可锁死 SSH；(2) `RunAsUser==nil` 时 SFTP 在 PID 1 进程内执行，无句柄上限易耗尽 PID 1 `RLIMIT_NOFILE` 并撑爆 `24MiB` `GOMEMLIMIT` | (1) 拆分独立的预认证握手信号量（`maxPreAuthConns=16`，预认证超时缩短至 `10s`，满额采用 OpenSSH `MaxStartups` 早丢弃策略），与已认证会话槽位隔离；(2) **无论是否 root**，SFTP 一律通过 `/proc/self/exe --sftp-server` 独立子进程运行；将全局并发通道上限收敛至 `64` |
| **DBOX-SEC-13** | MEDIUM | `internal/controller/devbox_netpol.go`、`devboxcommit_controller.go`、`charts/devbox/templates/*policy.yaml` | (1) `#103` 下删除 `DevBox` 会级联删除 `<box>-netpol`，仍在运行的 `<commit>-build` Pod 瞬间失去全部网络隔离；且构建 Pod 被允许与同命名空间任意 Pod 双向互通；(2) `#100` Cilium `toEntities: [host]` 放行了宿主机所有 IP 的 53 端口；(3) `wake-networkpolicy.yaml` 对 `:8443` metrics 无来源限制易遭 `TokenReview` 洪泛 | (1) `EnableTenantNetworkPolicy` 开启时，为每个 `DevBoxCommit` 创建归属该 Commit 的独立 `<commit>-build-netpol`（`Ingress: []`，`Egress` 仅允许 DNS + 镜像仓库 CIDR，禁止访问同命名空间其他 Pod）；(2) `ciliumNodeLocalDNS` 支持优先配置 `nodeLocalDNSIP`（如 `169.254.25.10/32` `toCIDR`），未配置时才用 `toEntities: [host]`；(3) `wake-networkpolicy.yaml` 为 `:8443` 增加 `metrics.networkPolicy.from` 命名空间选择器 |
| **DBOX-SEC-14** | MEDIUM | `internal/controller/devbox_wake.go:363-416, 525-568`、`charts/devbox/values.yaml:138-152` | (1) `wake.authTokenSecretName` 默认为空时集群内任意 Pod 可枚举全租户 DevBox 状态并恶意唤醒耗尽 GPU；(2) `ipLimit` 按 `RemoteAddr` 限流，所有经网关转发的用户共享 1–3 个网关 Pod IP，单用户超速即锁死全集群唤醒 | (1) `wake.enabled: true` 时强制启用 Token 鉴权（未指定外部 Secret 时由 Chart 自动生成随机 Token Secret，并默认开启 `wake.networkPolicy.enabled: true`）；(2) 持合法网关 Token 的请求改为按 `(namespace, name)` 实例桶 + 全局并发上限限流，不再按网关 Pod IP 误伤全局 |
| **DBOX-SEC-15** | MEDIUM | `charts/devbox/templates/nri-admission-policy.yaml:25`、`sshhost/server.go:494`、`cmd/kubectl-devbox/cmd_list_status.go` | (1) `#99` 硬编码豁免 `'kubeadm:cluster-admins'` 组，非 kubeadm 集群接入未加前缀的 OIDC IdP 时可被同名外部组绕过，且 `admissionPolicy.nri.enabled` 默认 `false`；(2) `PublicKeyCallback` 在签名验证前（`PK_OK` 探测阶段）就打印 `"Accepted SSH key"` 误导审计日志；(3) CLI 表格输出未过滤 ANSI 终端转义序列 | (1) 将豁免组改为可配置 `.Values.admissionPolicy.nri.exemptGroups`（默认仅 `["system:masters"]`），在 K8s `>= 1.30` 默认启用 NRI VAP；(2) 将成功登录审计移至 `ssh.ServerConfig.AuthLogCallback`（签名校验通过后）并转义用户名控制字符；(3) `kubectl-devbox` 输出与 `initroot.FormatMessage` 统一剥离 `< 0x20` / `0x7f` / `0x80..0x9f` 控制字符 |

---

## 3. `devbox` 本项目：零 Bug 与高可靠运行实施方案

### 3.1 控制面死锁、竞态与规模化性能缺陷修复

#### [DBOX-BUG-01] [HIGH] 修复 `DevBoxCommit` 名称 `>= 58` 字符导致的永久死锁及临时快照/克隆 PVC 泄漏
- **代码位置**：
  - `internal/controller/devboxcommit_controller.go:403-415, 493, 932-953, 1137-1139`
  - `internal/controller/devboxcommit_snapshot.go:226-232, 280-289, 531-541`
- **复现与根因**：创建 58–253 字符的 `DevBoxCommit` 时，控制器先挂 Finalizer、建好 `<name>-snapshot` 与 `<name>-ro` 克隆卷并将状态置为 `Snapshotting`（`Active() == true`），随后创建 `Job` `<name>-build`（`> 63` 字符）被 API Server 返回 `422 Invalid`（Job 名必须 `<= 63` 字符以写入 `batch.kubernetes.io/job-name` 标签）。控制器未将 `IsInvalid` 视为终态失败，导致该 Commit 永远停留在 `Active() == true` 无限重试，快照与克隆 PVC 永久泄漏，且 `commitInProgress` 使该 `DevBox` **后续所有 `DevBoxCommit` 永久卡死在 `Pending`**！
- **实施修复方案**：
  1. 复用 `prewarmPodName` 风格的确定性哈希截断函数构造 `buildJobName`、`commitSnapshotName`、`commitClonePVCName` 及标签值（当拼接后 `> 63` 字符时截断为 `<prefix>-<8位sha256>-build`，永远满足 DNS-1123 Label `<= 63` 约束）；
  2. 在 `ensureBuildJob`、`ensureSourceSnapshot`、`ensureClonePVC` 中捕获 `apierrors.IsInvalid(err)` 并调用 `r.failCommit`（自动触发 `releaseEphemeralBestEffort` 清理快照与克隆 PVC 并解除 `commitInProgress` 锁）。

#### [DBOX-BUG-02] [HIGH] 修复 `DevBoxCommitReconciler` 未解析 `spec.templateRef` 导致的 GPU 预热调度失败、拉取 401 与架构误判
- **代码位置**：`internal/controller/devboxcommit_controller.go:268, 426-445, 598-608, 777-809`
- **根因**：`DevBoxCommitReconciler` 直接读取原始 `box` 对象而从未调用 `ResolveEffectiveDevBox(ctx, r.Client, box)`。对使用 `DevBoxTemplate` 的实例，`box.Spec.Tolerations`、`box.Spec.ImagePullSecrets`、`box.Spec.NodeSelector`、`box.Spec.Image` 均为空，导致提交后创建的 `ImagePrewarm` 缺少 GPU 节点污点容忍与私有仓库拉取密钥，且 `commitTargetArch` 在未运行过的实例上丢失 `arm64` 架构选择器。
- **实施修复方案**：在 `reconcileCommit` 入口与 `ensurePostCommitPrewarm` 中统一调用 `effectiveBox, err := ResolveEffectiveDevBox(ctx, r.Client, box)`，全链路基于合并模板后的 `effectiveBox` 读取镜像、架构选择器、容忍度与拉取密钥。

#### [DBOX-BUG-06] [MEDIUM-HIGH] 修复 `#102` 每次 `DevBox` 调谐无条件触发无缓存 `SecretList` 的规模化瓶颈
- **代码位置**：`internal/controller/devbox_routes.go:332`、`internal/controller/devbox_port_auth.go:141, 199-209`、`internal/controller/cache.go:123`
- **根因**：`Secret` 被列入 `ManagerCacheDisableObjects()`（无 Informer 缓存）。`#102` 在 `reconcileHTTPRoutes` 末尾对**所有** `DevBox`（即便完全未配置 `ports[].auth` 甚至无任何 `ports`）每次调谐都执行一次直连 `kube-apiserver` / etcd 的 `r.List(&SecretList)`，并对每个开启 auth 的端口执行无缓存 `r.Get`。在万级实例规模下，常规 Pod 心跳/状态更新会直接打满 `kubeAPIQPS` 与 API Server。
- **实施修复方案**：参照 `devbox_ssh.go:249` 的 `sshSecretCache`，在 `DevBoxReconciler` 上引入有界 `portAuthSecretCache`（记录 `(box.UID, portSpecsHash, hasManagedAuthSecrets)`）：
  - 当实例从未创建过受管 auth Secret 且当前无受管 auth 端口时，**0 次** Secret API 调用（首次纳管时最多做一次按标签检查或仅在端口定义从有变无时调用 `prunePortAuthSecrets`）；
  - 已校验存在的 `(uid, portName, mode)` 命中内存缓存时跳过重复 `r.Get`。

#### [DBOX-BUG-07 ~ 09 & 13] 控制器其余逻辑缺陷修复

| 编号 | 级别 | 位置 | 缺陷描述 | 实施修复方案 |
| --- | :---: | --- | --- | --- |
| **DBOX-BUG-07** | MEDIUM-HIGH | `devboxcommit_controller.go:560-573`、`cmd/devbox-commit/main.go:383` | 基础镜像来自租户自有私有仓库（凭据在 `box.Spec.ImagePullSecrets` 而非全局 `RegistrySecret`）时，构建 Job 未挂载 `imagePullSecrets`，`devbox-commit` 读取基础镜像 Manifest 报 `401 Unauthorized` | 将通过安全校验的 `effectiveBox.Spec.ImagePullSecrets` 只读挂载至构建容器 `/pull-secrets/<i>/config.json`，在 `devbox-commit` 中构建独立的只读 `--base-docker-config` Keychain（与目标推送凭据严格隔离） |
| **DBOX-BUG-08** | MEDIUM | `devboxoperation_controller.go:295, 354, 418-441, 928` | (1) `executeRebase` 先删运行中 Pod、后 Patch `PendingRebaseImage`，删 Pod 瞬间唤醒 `DevBoxReconciler` 抢先用**旧镜像**重建出新 Pod，随后又被二次强杀重建；(2) 所有对 `DevBox.Status` 的 Patch 均未加 `MergeFromWithOptimisticLock`，会静默覆盖并发状态写入 | (1) 先以乐观锁写入 `box.Status.PendingRebaseImage = targetImage` 并通知 `OnDevBoxPatched`，成功后再调用 `deleteDevBoxPods`；(2) 全部 `Status().Patch` 统一升级为 `client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})` + 冲突重试 |
| **DBOX-BUG-09** | MEDIUM | `imageprewarm_controller.go:687-755` | 任一节点因瞬时网络抖动导致预热 Pod 进入 `PodFailed` 后，`ImagePrewarm` 立即置为 `Degraded` 且不设 `RequeueAfter`、不清理失败 Pod，永久卡死不再重试 | 通过 Pod 注解 `devbox.scclabs.dev/attempt` 记录重试次数（上限 3 次，指数退避 `RequeueAfter` 删除失败 Pod 重建）；超过上限进入 `Degraded` 后按 TTL 回收失败 Pod 避免堆积 |
| **DBOX-BUG-13** | LOW-MEDIUM | `devbox_webhook.go:191`、`devbox_port_auth.go:54`、`devbox_controller.go:1031` | (1) `DevBox.metadata.name` 未校验 DNS-1035 Label（数字开头如 `123-box` 或 `>63` 字符先建好 PVC 后在创建 `Service` 时永久报错）；(2) `portAuthSecretName` 拼接 `%s-port-%s-auth` 在连字符名称（`foo`+`bar-port-web` vs `foo-port-bar`+`web`）下碰撞；(3) `consumeRebase` 未移除运行中 Pod 上的 `reset.devbox: "true"` 注解，节点硬重启重建沙箱时会二次清空根盘 | (1) 在 CRD CEL 与 Webhook `ValidateCreate` 中强制 `DevBox.metadata.name` 符合 DNS-1035 Label 且长度 `<= 48`；(2) 受管端口鉴权 Secret 命名附带确定性短哈希 `<box>-port-<port>-<6hex>-auth` 彻底消除连字符碰撞；(3) `consumeRebase` 在清空 `PendingRebaseImage` 时同步 Patch 移除 Pod 上的 `AnnotationOverlayReset` |

### 3.2 容器运行时（`devbox-init` / `sshhost`）、构建引擎（`commit` / `ext4`）、`cron` 与 CLI 缺陷修复

#### [DBOX-BUG-03] [HIGH] 修复 `postCreateCommand` / `postStartCommand` 执行期间收到 `SIGTERM` 导致 PID 1 直接裸退、漏杀钩子进程组且跳过 `syncfs`
- **代码位置**：`cmd/devbox-init/main.go:49-56`、`internal/initroot/prepare.go:171-196`、`internal/initroot/hooks.go:116-156`
- **根因**：`Boot()` 在长达 10 分钟的生命周期钩子执行完毕**之后**才进入 `supervisor.RunContext` 注册 `signal.Notify`。钩子运行期间收到 `SIGTERM`（如停机或驱逐）时，Go 运行时默认信号处理器直接终止 PID 1（`exit(2)`），既不清理钩子子进程，也**不执行 `syncfs` 刷盘**。
- **实施修复方案**：在 `Boot()` 最起始处立即注册 `signal.Notify(sigCh, SIGTERM, SIGINT, SIGQUIT, SIGHUP)`：钩子阶段收到终止信号时取消 `hookCtx`（触发 `killProcessGroup` 终止钩子进程组），执行 `opts.SyncFn()` 完整落盘后以 `128 + sig` 退出；正常进入主监管阶段时将同一 `sigCh` 无缝移交 `supervisor.RunContext`。

#### [DBOX-BUG-04] [HIGH] 修复主命令为 `sleep infinity` 时停机在 `<1ms` 内退出 PID 1、零宽限期强杀活跃 SSH 会话并引发 `syncfs` 后脏写丢失
- **代码位置**：`internal/initroot/prepare.go:182-205`、`internal/initroot/supervisor.go:158-200`
- **根因**：绝大多数交互式开发机的主命令为 `sleep infinity`，用户真实的 IDE Server、训练脚本与 SFTP 传输均运行在内置 SSH 会话子进程或后台守护进程中。收到 `SIGTERM` 时，`supervisor` 仅向 `sleep infinity` 发送信号，后者 `<1ms` 即退出；随后 PID 1 在 SSH 子进程仍在写盘时调用 `syncfs` 并立即 `os.Exit`，导致内核 `zap_pid_ns_processes` 瞬间对所有用户进程发送 `SIGKILL`（0 秒优雅退出期，且未刷新的页缓存与半写文件损坏）。
- **实施修复方案**：重构 `supervisor` 停机序列：
  1. 同步停止 SSH Server 新连接接入并通知活跃会话关闭；
  2. 向受管主进程组及容器内全部剩余进程广播 `unix.Kill(-1, unix.SIGTERM)`（Linux 下 `kill(-1, sig)` 会向除调用者 PID 1 自身外的容器 PID 命名空间内所有进程发送信号）；
  3. 在 `--grace-period`（默认 20s）截止前循环 `wait4(-1, ...)` 直至返回 `ECHILD`；若超时仍存在残留进程，再发送 `unix.Kill(-1, unix.SIGKILL)` 并收割完毕；
  4. **在确认容器内所有非 PID 1 进程均已退出后**，执行最终 `Sync()`（`syncfs`），确保 100% 脏页落盘零损坏。

#### [DBOX-BUG-05] [HIGH] 修复 `zstd:chunked` 双份全量未压缩 Tar 落盘撑爆 `/scratch` 及百万路径常驻内存
- **代码位置**：`internal/commit/layer.go:129-195`、`internal/commit/scanner.go:57, 177, 390, 476`
- **根因**：`stageZstdChunkedLayer` 先将未压缩的原始 tar（上限 256 GiB，哪怕是一个 `truncate -s 50G` 的稀疏文件）完整写入 `/scratch/devbox-raw-*.tar`，再同时写出压缩包，直接突破构建 Pod `/scratch` `emptyDir.sizeLimit` 触发驱逐；此外 `lw.keptFiles` 将全盘最多 200 万条路径字符串全部保存在切片中最后才过滤 landmark 文件。
- **实施修复方案**：
  1. 在 `scanner.go` 扫描时内联判断 `if isLandmarkFile(e.rel)`，仅保留命中的少量 landmark 路径，`lw.keptFiles` 内存占用从百兆级降至 `< 4 KiB`；
  2. 将 `estargz`/`zstd:chunked` 构建改造为流式分块写入（或根据 `statfs(scratchDir)` 可用空间前置校验实际非空数据块与表头开销，超出阈值快速报错提示或切换流式 `zstd`）。

#### [DBOX-BUG-10 ~ 12 & 14] `cron`、`ext4`、`/proc` 监控与 CLI 边界缺陷修复

| 编号 | 级别 | 位置 | 缺陷根因 | 实施修复方案 |
| --- | :---: | --- | --- | --- |
| **DBOX-BUG-10** | MEDIUM | `internal/cron/cron.go:200, 230, 298, 462` | (1) `step` 未限制上限，`for v := start; v <= end; v += step` 在极大 `step`（如 `10-31/9223372036854775804`）时发生**有符号整数溢出变负数**，置位范围外的非法比特位；(2) `domWild`/`dowWild` 仅判断精确 `"*"`，导致 `"0 9 */1 * MON"` 走 OR 分支每天触发；(3) `lastValidInstantOfDay` 在午夜夏令时回拨时区（如 `America/Santiago`）跳过第二个 `23:00..23:59` 小时 | (1) 校验 `parsedStep <= spec.max` 并用 `if end-v < step { break }` 消除溢出；(2) 遵循 Vixie cron 规范将 `*` 与 `*/1`（`strings.HasPrefix(part, "*")`）标记为 wildcard；(3) 通过次日 `firstValidInstantOfDay` 回退 `-time.Minute` 精确求取当日最后有效时刻 |
| **DBOX-BUG-11** | MEDIUM | `internal/ext4/journal.go:286-313`、`internal/ext4/dir.go:219-238` | (1) `scanDescriptor` 未计入非 `jbd2FlagSameUUID` 标签附带的 16 字节 UUID，块尾截断标签会被错误重放而非按内核 `fs/jbd2/recovery.c` 终止恢复；(2) `ReadDir` 未拒绝恶意镜像中的同名重复目录项，导致同一路径在 tar 层中重复输出引发解包歧义 | (1) 计算完整 `tagLen`（无 `SAME_UUID` 时 `+16`），若 `off+tagLen > s.bs-s.tailSize` 立即终止当前事务重放；(2) `ReadDir` 排序后检测相邻同名项并返回 `corruptf` 错误 |
| **DBOX-BUG-12** | MEDIUM | `internal/initroot/monitor.go:449, 505, 542, 694, 708` | (1) GPU 活跃检测每 15s 在 PID 1 内对 `/proc/<pid>/fd` 调用无界 `Readdirnames(-1)`，单进程打开百万 FD 时引发数 MiB 分配抖动；(2) `state.json` 读写未使用 `O_NOFOLLOW\|O_NONBLOCK` 与大小上限 | (1) 改为 `Readdirnames(256)` 流式分批读取并在命中首个 GPU 设备 FD 后立即短路返回 `true`；(2) `writeRuntimeState` 复用 `writeFileAtomicNoFollow`，读取强制 `O_NOFOLLOW\|O_NONBLOCK` + `S_IFREG` + `64 KiB` `LimitReader` |
| **DBOX-BUG-14** | LOW | `sshhost/agent.go:237`、`reverse.go:305`、`sshhost/server.go:897`、`cmd/kubectl-devbox/*`、`charts/devbox/templates/deployment.yaml:226` | (1) 多路复用 SSH 下客户端卡住 `OpenChannel` 会导致 `Close()` 在 `bridgeWG.Wait()` 永久阻塞；(2) `server.go:897` 直接 `ptmx.Close()` 未置空 `termFile.ptmx`；(3) CLI `--ttl > math.MaxInt32` 截断翻转成负数或 0 导致资源被秒删；`valueFlags` 漏掉 OpenSSH `-P`；并发 `--write-ssh-config` 无文件锁；(4) `deployment.yaml` 的 `webhook.port` 缺少 `\| default 9443` | (1) 为 `OpenChannel` 增加 10s 超时保护；(2) 统一调用 `termFile.close()`；(3) CLI 校验 `ttl <= math.MaxInt32`、`valueFlags` 加入 `'P'`、`writeSSHConfigFile` 加 `.lock` `flock`；(4) `deployment.yaml` 补齐 `\| default 9443` 并统一复用 `devbox.namespace` 模板函数 |

---

## 4. 宿主机节点插件依赖项目实施方案

### 4.1 `scclabs/docker-nri`（最高优先级：阻断宿主机逃逸与越权）

#### [DNRI-01] [CRITICAL] 修复 `GET`/`PUT /containers/{id}/archive`（`docker cp`）配合绑定挂载软链与 `dockerd` 可写宿主机 `/` 导致的宿主机完全逃逸
- **代码位置**：
  - `internal/nri/proxy.go:527-637`
  - `internal/nri/daemon_linux.go:271-310`
  - `internal/nri/stage_linux.go:64-135`
- **漏洞机理**：
  - 每 Pod 专属 `dockerd` 以**宿主机真实 `UID 0` + 全量 Capabilities** 运行在从 `/proc/1/ns/mnt` 克隆的挂载命名空间中，且仅将 `/` 置为 `MS_SLAVE`——**整个宿主机根文件系统（`/opt/docker-nri/bin/runc-real`、`/var/lib/kubelet`、`/root`）及同节点其他 Pod 的 `/run/docker-nri/<other>`、`/var/lib/docker-nri/<other>` 在该 `dockerd` 视角下全部可读写**！
  - `PodProxy.ServeHTTP` 未拦截 `GET`/`PUT`/`HEAD /containers/{id}/archive`（`docker cp`）。当内层容器绑定挂载了目录（`-v /tmp/work:/mnt`）并在其中放置相对软链 `../../../../../../../opt/docker-nri/bin` 时，Moby 的 `ResolvePath` 切换到宿主机绑定源路径后跟随相对软链跳出沙箱，以宿主机 `UID 0` 任意读取或覆写宿主机二进制（直接完全控制宿主机节点）。
- **实施修复方案（纵深双锁）**：
  1. **硬化 `dockerd` 挂载命名空间牢笼（`daemon_linux.go:272-310`）**：在 `execve(dockerd)` 前：
     - 将宿主机 `/`、`/usr`、`/bin`、`/sbin`、`/lib*`、`/opt/docker-nri` 递归绑定并重新挂载为**只读（`MS_BIND | MS_REC` + `MS_REMOUNT | MS_BIND | MS_RDONLY`）**；
     - 用空只读 `tmpfs`（`size=4k,mode=000`）遮蔽 `/var/lib/kubelet`、`/root`、`/etc/kubernetes`、`/opt/overlay-nri`、`/run/containerd`（仅保留本 Pod 所需的最小路径）；
     - 隔离 `/run/docker-nri` 与 `/var/lib/docker-nri`：用独立 tmpfs/绑定目录覆盖父目录，使每台 `dockerd` **仅能看到属于自身 `<podKey>` 的子目录**，彻底隔绝同节点兄弟 Pod 的数据与套接字！
  2. **在 `PodProxy` 严格拦截并校验 `/containers/{id}/archive`（`proxy.go:608`）**：
     - 拦截 `GET`、`PUT`、`HEAD /containers/{id}/archive`；
     - 查询该容器挂载表：拒绝任何目标 `?path=` 落入或穿越容器绑定挂载点（Bind Mount）的 `archive` 请求（提示用户在容器内直接读写绑定卷），并对容器 rootfs 内路径使用 `openat2(RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS)` 预校验无越界软链后方才放行。

#### [DNRI-02 ~ 06] `docker-nri` 提权、配额、镜像策略与主机资源防护

| 编号 | 级别 | 位置 | 问题根因 | 实施修复方案 |
| --- | :---: | --- | --- | --- |
| **DNRI-02** | HIGH | `config.go:950`、`runcwrap/wrapper.go:960, 1077, 1565` | 非 root 外层容器（`runAsUser: 1000`，`CapEff=0` 但默认 `CapBnd` 非空）启动内层容器时，`docker-nri` 按 `OuterCapBnd` 裁剪并以真实 `UID 0` 运行，且绑定挂载未强制加 `nosuid,nodev`，可篡改外层 root 文件、植入 setuid-root 二进制并通过 `--pid=host` 强杀外层 root 进程 | (1) `sanitizeMounts` 与 `StageContainerBind` 对所有绑定挂载强制附加 `MS_NOSUID \| MS_NODEV`；(2) 当外层 `ContainerUID != 0` 时，能力上限取 `OuterCapPrm`（而非 `OuterCapBnd`），禁止 `--pid=host` 且禁止将外层 root 只读系统目录以 `rw` 绑定进内层 `UID 0` 容器；当 `ContainerUID > 0` 且未配置 `socket-gid` 时，`docker.sock` 设为 `ContainerUID:0 0600`（而非 `0:0 0660`） |
| **DNRI-03** | HIGH | `proxy.go:701`、`containerd_client.go:683`、`plugin.go:811` | (1) `isStorageWriteEndpoint` 仅检查 `POST`，漏掉 `PUT /containers/{id}/archive` 且未限制流式 `r.Body` 大小；(2) `MeasurePodStorageBytes` 未统计 containerd Content Store（`svcContent`）镜像层字节；(3) `data-mount` 未校验挂载源不在节点根盘 `emptyDir` 上就关闭了配额 | (1) 将 `PUT` 纳入配额写接口并用 `http.MaxBytesReader` 限制单次流式请求体不超过剩余配额；(2) 计入 `docker-nri-<podKey>` 命名空间下 `svcContent.ListStatuses` 全部 Blob 大小；(3) 仅当 `stat(dataMount).Dev != stat(kubeletRoot).Dev`（确认为独立 PVC 块盘）时才免除临时盘配额 |
| **DNRI-04** | HIGH | `proxy.go:618-629` | 配置 `allowedRegistries`/`blockedRegistries` 时，`docker buildx build` 走的 `POST /grpc`（BuildKit `Control/Solve`）以及 `POST /build` tar 包内 `Dockerfile` 的 `FROM` 指令完全未做镜像白名单校验 | 启用镜像仓库策略时：默认阻断未受控的裸 `POST /grpc`（或解析 `SolveRequest` LLB `docker-image://` 节点校验仓库前缀），并流式解析 `POST /build` 上下文中的目标 `Dockerfile` 全部 `FROM` 引用 |
| **DNRI-05** | HIGH | `plugin.go:1019-1024` | 位于宿主机 `/run` tmpfs 上的 `guestDir`（`0755 root:root`）以 `"rw"` 绑定进开发机容器 `/run/devbox-docker`，容器内 root 可写满宿主机 `/run` 导致 `kubelet`/`containerd`/`systemd` 崩溃 | 为每个 Pod 的 `guestDir` 挂载独立限额 `tmpfs`（`size=64k,nr_inodes=16`），彻底隔离宿主机 `/run` 容量 |
| **DNRI-06** | MEDIUM | `runcwrap/wrapper.go:151, 359, 986, 1030, 1658`、`cgroup.go:229`、`stage_linux.go:138` | (1) `isTrustedDockerdHookPath` 仅比对 `Base=="dockerd"` 且 `Readlink` 失败时 **Fail-Open 返回 `true`**；(2) `runcGlobalValueFlags` 漏掉 `--rootless` 且未拒绝未知子命令；(3) `UpdateContainer` 未同步 `cpuset`；(4) 外层自定义 AppArmor/SELinux 未继承；(5) `setFSCreds` 清空 `fsGroup` 附加组导致 PVC 自动建目录 `EACCES` | (1) 用 `os.SameFile` 严格比对 `<optDir>/bin/dockerd`，任何错误一律 **Fail-Closed 返回 `false`**；(2) 加入 `--rootless` 并采用 `runc` 子命令白名单；(3) 同步 `<podCgroup>/docker` 的 `cpuset.cpus`/`mems`；(4) 继承外层非空 AppArmor/SELinux 标签；(5) `setFSCreds` 保留外层 `supplementalGroups`/`fsGroup`；Chart 内置 `ValidatingAdmissionPolicy` 与 metrics `NetworkPolicy` |

---

### 4.2 `scclabs/overlay-nri`

| 编号 | 级别 | 位置 | 问题根因 | 实施修复方案 |
| --- | :---: | --- | --- | --- |
| **ONRI-01** | HIGH | `internal/overlay/hook_linux.go:37, 238-338` | `resolveInRootSafe` 未包含 `unix.RESOLVE_NO_XDEV`。由于 `upper/` 跨重启持久化，第 1 次运行时容器 root 创建的软链（如 `var/run -> /sys/fs/cgroup/...` 或 `-> /app`）在第 2 次启动按字典序 `MS_MOVE` 子挂载时（此时 `runc` 尚未施加 `maskedPaths`/`readonlyPaths`），会被宿主机 root 跨挂载点跟随并执行递归 `chmod 0700`/删除或移走 SA Token 挂载 | 在 `hook_linux.go:37` 为 `resolveInRootSafe` 加上 `unix.RESOLVE_NO_XDEV`，禁止在目标解析时跨越已迁入的子挂载点边界 |
| **ONRI-02** | HIGH | `internal/overlay/hook_linux.go:143-192` | 当 Pod 任一卷使用 `mountPropagation: Bidirectional` 时，`<bundle>` 保持与宿主机 `MS_SHARED`；第 169 行挂载 `.overlay-nri-stage` tmpfs 会传播回宿主机 `/run/containerd/...`，第 189 行转 `MS_PRIVATE` 切断传播后 `defer Unmount` 无法卸载宿主机侧副本，造成宿主机挂载永久泄漏与 bundle 清理 `EBUSY` | 在挂载 `.overlay-nri-stage` **之前**，先在容器自身 mountns 内将 `<bundle>`（或根目录 `/`）设为 `MS_SLAVE` / `MS_PRIVATE` |
| **ONRI-03** | HIGH | `internal/overlay/annotations.go:239-256`、`charts/overlay-nri` | `validateRootDiskHostPath` 仅黑名单拦截精确顶层目录（`/etc`、`/var`），未验证挂载源位于 kubelet Pod 卷目录下且非宿主机根盘文件系统；同时仓库自身未附带 `ValidatingAdmissionPolicy` | 强制校验 `rootSrc` 经 `RESOLVE_NO_SYMLINKS` 解析后严格位于 `<kubeletDir>/pods/<podUID>/volumes/` 下，且 `stat(rootSrc).Dev != stat("/").Dev`（除非显式开启测试开关 `--allow-emptydir`）；在 `charts/overlay-nri` 内置可选 `ValidatingAdmissionPolicy` |
| **ONRI-04** | MEDIUM | `internal/overlay/plugin.go:155-189`、`meta_linux.go:141` | 注解 `base-digest.<c>` 优先级高于 CRI 真实 `ctr.GetImage().GetDigest()`，且 `imageDigest == ""` 时跳过摘要比对 | 优先采用 CRI `ctr.GetImage().GetDigest()`（仅在其为空时回退注解），且当 `.meta/base-image.json` 已锁定非空摘要而当前摘要为空时 Fail-Closed 拒绝启动 |
| **ONRI-05** | MEDIUM | `hook_linux.go:132, 222`、`plugin.go:138`、`meta_linux.go:410` | `PrepareRootDisk` 在 `unix.Mount("overlay")` 完成前提前关闭了 `metaFD` 释放 `flock`；同一 Pod 内多容器复用同一 `mount.<c>` 未拦截；OCI Hook `Timeout` 为空；读 `base-image.json` 缺 `O_NONBLOCK` + `S_IFREG` | 保持 `metaFD` 排他锁直至 `mount("overlay")` 返回；拒绝同 Pod 多容器指向同一根盘源；设置 OCI Hook `Timeout: 120s`；打开元数据文件加 `O_NONBLOCK` 与常规文件校验 |
| **ONRI-06** | LOW | `meta_linux.go:588-605` | 在启用 User Namespace（`hostUsers: false`）的容器中迁移旧卷时，`Fgetxattr("trusted.overlay.opaque")` 返回 `EPERM` 导致启动报错 | 在 `migrateTrustedXattrsOnFD` 中将 `unix.EPERM` 与 `ENODATA`/`ENOTSUP` 同等视为无 `trusted.overlay.*` 属性跳过 |

---

### 4.3 `scclabs/resview-nri`

| 编号 | 级别 | 位置 | 问题根因 | 实施修复方案 |
| --- | :---: | --- | --- | --- |
| **RNRI-01** | HIGH | `internal/fusefs/server_linux.go:598, 885`、`cmd/resview-nri/main.go:604` | (1) `serveWorker` 无 `defer recover()`，单次解析异常即导致整个 `--serve-fuse` 进程崩溃；(2) 平滑升级虽有 `SCM_RIGHTS` 移交 `/dev/fuse`，但进程意外崩溃或被杀关闭 `/dev/fuse` 后内核立即中止原 FUSE superblock，看门狗重新挂载的新 FUSE 仅对新容器生效，**节点上所有存量运行中容器的 `/proc/meminfo`、`/proc/cpuinfo` 等永久返回 `ENOTCONN`** | (1) 在 `serveWorker` 每个请求处理外层增加 `defer recover()`（捕获异常记录堆栈并向内核回写 `-EIO`，绝不使守护进程退出）；(2) 引入极简静态零逻辑 C 辅助进程 `resview-fuse-holder` 托管 `/dev/fuse` 文件描述符副本与 `handoff.sock`，即使 Go `--serve-fuse` 崩溃重启也可从 holder 重新领回原 `/dev/fuse` FD 继续服务所有存量容器！ |
| **RNRI-02** | HIGH | `internal/fusefs/dataplane_linux.go:37, 276, 679`、`plugin.go:624` | 句柄配额 `512` 仅按叶级容器 cgroup（`ctrCg`）统计，无 Pod 级（`podUID`）总额限制；单台开启 `docker-nri` 的开发机启动 128 个内层容器各打开 512 个 `/proc` 文件即可占满全局 `65,536` 上限，令同节点所有其他 Pod 报 `EMFILE`；且 `--serve-fuse` 处于 `oom_score_adj: -998` 无 `memory.max` 与 `GOMEMLIMIT` | 增加每 Pod（`id.podUID`）总打开句柄上限（如 `1024`）及每 Pod 驻留缓冲字节上限（如 `8 MiB`）；将 `cpu-override` 上限收敛至 `min(1024, 2*hostCPUs)` 并纳入 VAP 保护；为 `resview-fused` cgroup 配置 `GOMEMLIMIT`、`memory.max` 及 `/tmp` `sizeLimit: 16Mi` |
| **RNRI-03** | MEDIUM | `internal/fusefs/loadavg_linux.go:81`、`dataplane_linux.go:975` | `/proc/loadavg` 第 5 列 `last_pid` 泄露了宿主机全局 PID/TID；`virtual` 拓扑模式下仍原样透传宿主机 `/sys/devices/system/cpu/vulnerabilities/*` | 读取 `/proc/<hostPid>/status` 的 `NSpid` 末列转换至调用方容器 PID 命名空间（失败回退 `1`）；`virtual` 模式下默认遮蔽或脱敏 CPU 漏洞明细文件 |

---

### 4.4 `scclabs/loop-csi`

| 编号 | 级别 | 位置 | 问题根因 | 实施修复方案 |
| --- | :---: | --- | --- | --- |
| **LCSI-01** | HIGH | `internal/driver/controller.go:501-507, 631-679, 746-785`、`node.go:1257-1281, 1356-1378` | 默认 `Filesystem` StorageClass 未禁止租户创建 `volumeMode: Block` 的 PVC（赋予非特权容器对底层 `disk.img` `/dev/loopN` 的裸写权限），且 `cloneVolume` / `restoreSnapshot` 未校验源与目标的 `VolumeMode` / `Encrypted` 一致性！攻击者可在 `Block` PVC 中写入精心构造的恶意 `ext4`/`xfs`/LUKS2 镜像再克隆为 `Filesystem` PVC，直接触发宿主机内核 `mount("ext4"\|"xfs")` 及 `privileged: true` 节点 root 执行 `e2fsck -p`、`resize2fs`、`tune2fs`、`cryptsetup` 解析恶意超级块 | (1) 在 `prepareCreateVolume` 中默认拒绝 `vc.GetBlock() != nil`，除非管理员在 StorageClass 参数中显式声明 `allowBlockMode: "true"`；(2) 在 `volume.json` 与快照 `meta.json` 中固化 `VolumeMode`、`FSType` 与 `Encrypted`，在 `cloneVolume` 和 `restoreSnapshot` 中**严格禁止 `Block <-> Filesystem` 及 `Unencrypted <-> Encrypted` 跨模式转换** |
| **LCSI-02** | HIGH | `charts/loop-csi/values.yaml:50-52`、`internal/driver/node.go:549, 692, 1795`、`config.go:458, 781, 983` | `CSIDriver` 默认启用 `Ephemeral` 内联卷，允许任意建 Pod 权限的用户注入任意 `volumeAttributes`：(1) `size: "100Ti"` + `bytesPerInode: "4096"` 无上限且绕过 `ResourceQuota` 与 `PoolReservePercent` 瞬间撑爆共享存储池；(2) `trimInterval: "1ns"` 无下限校验，触发 `time.NewTicker(1ns)` 死循环狂刷 `FITRIM` 打满节点 CPU 与存储 IOPS | (1) Helm 默认将 `volumeLifecycleModes` 收敛为仅 `["Persistent"]`；(2) 若显式启用 `Ephemeral`，强制执行 `--max-ephemeral-volume-size`（默认 `10Gi`）、白名单 `allowedEphemeralPools` 与 `PoolReservePercent` 检查；(3) 在所有参数入口强制校验非零 `trimInterval >= 1m` |
| **LCSI-03** | HIGH | `internal/driver/freeze.go:250-280`、`node.go:342-355, 1816-1865` | 4 条 `FIFREEZE` 永久冻结死锁路径：(1) `pollFreeze` 读取 `freeze.req` 遇共享存储瞬时错误（`ESTALE`/`EIO`）时在检查 `maxHold` 超时**之前**直接 `return`，导致永不自动解冻；(2) 冻结窗口内 `loop-csi-node` 崩溃/OOM 重启后 `recover()` 未调用 `Thaw(v.Mount)`，挂载点永久卡死；(3) `pollFreeze` 与阻塞式共享盘 `writeLease`（`tmp.Sync()`）共用单协程；(4) 双副本控制器的 `csi-provisioner` 与 `csi-snapshotter` 各自选主并发覆写同一 `freeze.req` | (1) `pollFreeze` 首行先判定 `w.id != "" && time.Since(w.frozenAt) >= w.maxHold` 无条件强制本地 `Thaw`，并在每次 `Freeze()` 时额外启动独立内存 `time.AfterFunc(maxHold)` 兜底解冻计时器（彻底解耦共享盘 I/O 阻塞）；(2) `loop-csi-node` 启动 `recover()` 遍历所有 `ModeReadWrite` 挂载点时无条件执行一次幂等 `Thaw(v.Mount)`（忽略 `EINVAL`）；(3) 控制器冻结操作加 `<volDir>/.freeze.lock` OFD 文件锁跨操作串行化 |
| **LCSI-04** | MEDIUM | `internal/driver/node.go:1043, 1612`、`image.go:405` | `ModeRaw`（`readOnlyMode: raw`）将整个 `<pool>/<volume>` 目录绑定进容器，暴露 `disk.img.lease`（宿主机名、`boot_id`、loop 设备号）及 CephFS `.snap/*` 历史快照；且 `0600` 权限阻碍非 root 读取 | `publishRaw` 改为在宿主机私有只读空目录上**仅单文件只读绑定挂载 `disk.img`**，不暴露任何同目录元数据或 `.snap/`；支持按 `VolumeMountGroup` 设为 `0640 root:<fsGroup>` |
| **LCSI-05** | MEDIUM | `internal/driver/node.go:580, 1200`、`qos.go:129` | LUKS2 加密卷仅对 `/dev/loopN` 写 cgroup `io.max`（`kcryptd` 内核线程在根 cgroup 提交 I/O 导致限速失效）；同节点多目标 `addTarget` 漏设 QoS | 加密卷同时对 `/dev/dm-X`（`253:X`）与 `/dev/loopN` 写入 `io.max`；将 `v.PodUID` 升级为 `map[targetPath]podUID` 对每个目标 Pod 独立施加 QoS |
| **LCSI-06** | LOW-MEDIUM | `crypt.go:219-323`、`pkg/loopdev/loopdev_linux.go:270`、`charts/loop-csi` | `dmsetup table --showkeys` 密钥被转为不可擦除的 Go `string`；`luksFormat` Argon2id 默认消耗 `1 GiB` 内存无并发限制；旧内核 `configureLegacy` 漏设 `LO_FLAGS_READ_ONLY`；`loop-csi-node` 缺 `automountServiceAccountToken: false` 与 `readOnlyRootFilesystem: true` | 全程使用 `[]byte` 处理并在 `defer clear()` 中清零密钥；限制并发 `cryptsetup` 信号量并设 `--pbkdf-memory 65536`；`configureLegacy` 补齐 `LO_FLAGS_READ_ONLY`；加固 `loop-csi-node` Pod 安全上下文、资源上限与 metrics `NetworkPolicy` |

---

## 5. 北向网关与平台联动依赖项目实施方案

### 5.1 `scclabs/gateway-authz`（最高优先级：修复 4 项认证全面绕过）

#### [GWAUTHZ-1] [CRITICAL] 修复全局 `hostIndex` 跨命名空间后写覆盖与删除清空导致的认证/IP 白名单劫持绕过
- **代码位置**：`internal/authz/authz.go:147-195`（`UpsertRoute`、`DeleteRoute`）
- **漏洞机理**：`Store` 将全集群所有命名空间的 `HTTPRoute`/`GRPCRoute` 无差别写入扁平 `s.hostIndex[host] = pol`（后写覆盖），既不校验 `spec.parentRefs` 是否绑定当前受保护 Gateway，也不校验 `status.parents[].conditions[Accepted]==True`！攻击者在任意命名空间创建一条 `hostnames: ["victim-app.dev.example.com"]` 且不带 `auth.scclabs.dev/mode` 的 `HTTPRoute`——Gateway 控制器虽然在状态中拒绝该冲突路由并继续将流量转发给受害者 DevBox，但 `gateway-authz` 已将该域名的鉴权策略覆盖为空（甚至在攻击者删除该路由时从 `hostIndex` 彻底删掉受害者条目），使受害者的 Basic/Bearer 鉴权与 `HTTPAccessPolicy` **瞬间 100% 失效返回 `200 OK`**！
- **实施修复方案**：
  1. 新增 `--gateway-refs=<ns>/<name>[,...]` 参数过滤 `spec.parentRefs`；
  2. 为每个 `hostname` 维护完整的候选路由集合 `map[host]map[ns/name]RouteCandidate`，严格按照 Gateway API 规范选取唯一生效路由：**优先选择在目标 Gateway `status.parents` 上 `Accepted=True` 的路由**；若存在多条或状态尚未回填，按最老 `CreationTimestamp`（同名按 `namespace/name` 字典序）确定性裁决；若胜出路由尚未同步完毕则 Fail-Closed 返回 `503`；`DeleteRoute` 仅移除被删候选并重新选举胜出者，绝不误删原合法路由。

#### [GWAUTHZ-2] [CRITICAL] 修复未知/未同步路由、`GRPCRoute` 缓存漏等、启动早服与通配符域名全部 Fail-Open `200 OK`
- **代码位置**：`cmd/gateway-authz/main.go:85-99, 133-139`、`internal/authz/authz.go:262-269, 321-325`
- **实施修复方案**：
  1. 在 `WaitForCacheSync` 列表中**补齐 `grpcInf.HasSynced`**（当 `grpcInf != nil` 时），且在 `!ready.Load()` 期间 `ServeHTTP` 一律返回 `503 Service Unavailable`（绝不在 Informer 同步完成前返回 `200 OK`）；
  2. 实现标准 Gateway API 域名匹配优先级：精确匹配 `foo.dev.example.com` > 最长后缀通配符匹配 `*.dev.example.com` > 无 `hostnames` 的监听器级默认路由；
  3. 新增 `--unknown-host-policy` 并**默认设为 `deny`（返回 `403`/`503`）**：未在生效路由索引中显式确认公开（`Accepted=True && Mode == ""`）的请求一律拒绝，杜绝新建私有路由时 Envoy 早于 `gateway-authz` 同步引发的免密窗口。

#### [GWAUTHZ-3] [CRITICAL] 修复 `HTTPAccessPolicy` 客户端 IP 伪造绕过与非法 `deniedCIDRs` 静默失效
- **代码位置**：`internal/authz/authz.go:424-447, 559-594`
- **实施修复方案**：
  1. **严禁默认信任客户端可控的 `X-Client-IP` 与 `X-Forwarded-For` 最左端 IP**：改为默认读取 Envoy 标准 `X-Envoy-External-Address` 或按 `--xff-num-trusted-hops`（默认 `1`）从 `X-Forwarded-For` **自右向左**提取可信网关追加的真实源 IP；仅当管理员显式配置 `--trusted-client-ip-header`（且网关侧确保覆盖）时才读取指定头；
  2. **非法 CIDR / 非法 `expiresAt` 严格 Fail-Closed**：对齐 `sshgw` 行为——当 `HTTPAccessPolicy` 中任一条 `deniedCIDRs`、`allowedCIDRs` 或 `expiresAt` 解析失败时，将该命名空间策略置为 **`DenyAll`（拒绝所有请求）** 并在日志/指标中告警，绝不静默 `continue` 跳过；同时对 `::ffff:x.x.x.x/n` 前缀统一 `Unmap()` 归一化。

#### [GWAUTHZ-4] [CRITICAL] 修复客户端伪造 `X-Forwarded-Host` 覆盖 `:authority`（`r.Host`）导致的认证绕过
- **代码位置**：`internal/authz/authz.go:317-320, 650-662`
- **实施修复方案**：默认**始终以 `r.Host`（HTTP/2 `:authority`）为准**（Envoy HTTP/gRPC `ext_authz` 原生将下游路由目标域名放在 `:authority`）；仅当管理员为特定 CEL 网关显式开启 `--trust-x-forwarded-host=true`（且校验 `r.Host` 等于 `gateway-authz` 自身 Service 域名）时才读取 `X-Forwarded-Host`；`normalizeHost` 使用 `strings.TrimRight(h, ".")` 剥离全部尾部点号并正确处理无端口 IPv6 字面量 `[::1]`。

#### [GWAUTHZ-5 ~ 7] 全集群 Secret 缓存收敛、`strip-authorization` 落地与时序/DoS 防护

| 编号 | 级别 | 位置 | 问题根因 | 实施修复方案 |
| --- | :---: | --- | --- | --- |
| **GWAUTHZ-5** | HIGH | `cmd/gateway-authz/main.go:74`、`authz.go:198, 281`、`deploy/install.yaml` | 无过滤监听并内存缓存全集群所有 `Secret`，且同命名空间内不检查标签与 `Secret.Type`（允许借 `HTTPRoute` 探测 `kubernetes.io/service-account-token` 的 `data["token"]`） | 在 `NewSharedInformerFactoryWithOptions` 上强制设置 `TweakListOptions` `LabelSelector: "auth.scclabs.dev/credentials=true"`（非授权 Secret 永不拉入 `gateway-authz` 内存！）；同时在 `UpsertSecret` 中仅接受 `SecretTypeOpaque` |
| **GWAUTHZ-6** | HIGH | `internal/authz/authz.go:162, 376-409` | `auth.scclabs.dev/strip-authorization` 被解析进 `RoutePolicy.StripAuthorization` 后**全仓无任何代码使用**，导致网关 Bearer/Basic 凭据原样泄露给容器内上游应用 | 同时提供 Envoy **gRPC `ext_authz` v3** 服务端（当 `pol.StripAuthorization == true` 时返回 `OkHttpResponse{HeadersToRemove: []string{"authorization"}}`）并在 HTTP 模式下协同网关策略剥离请求头，更新 `istio-authorization-policy.yaml` 与 `agentgateway-policy.yaml` |
| **GWAUTHZ-7** | HIGH | `internal/authz/authz.go:323, 353, 486-526`、`main.go:115`、`agentgateway-policy.yaml:21` | (1) Basic 用户名不存在 50ns 返回 vs 存在 60ms bcrypt 形成百万倍时序侧信道，且无并发上限，50 req/s 错误密码即可打满 CPU 造成全网关 DoS；(2) `ConstantTimeCompare` 直接比较变长切片泄露密码/Token 精确长度；(3) 公开路由未清空客户端伪造的 `X-Auth-*` 身份头；(4) 示例 `60s` 外部决策缓存导致吊销延迟；(5) `http.Server` 无超时 | (1) 预生成进程级 dummy bcrypt hash 使未知用户恒定执行一次同等开销校验，同时增加 bcrypt 并发信号量与按源 IP 失败速率限制；(2) 统一先取 `sha256.Sum256` 定长 32 字节摘要再做 `subtle.ConstantTimeCompare`；(3) 所有放行响应强制清空/覆盖 `X-Auth-User`、`X-Auth-Key-Id`、`X-Auth-Namespace`、`X-Auth-Route`；(4) 外部 `extAuth` 缓存 TTL 收敛至 `<= 5s` 或关闭；(5) `authSrv`/`adminSrv` 配置 `ReadHeaderTimeout: 5s`、`IdleTimeout: 60s`、`MaxHeaderBytes: 32768` |

---

### 5.2 `scclabs/sshgw`

> **版本基线强约束**：严禁从过期的本地 `v0.6.2` 分支（旧 `sshpiperd` 架构 + 全集群 Secret 读写权限 + `x/crypto v0.54.0`）发布，所有构建与部署必须锁定 `v0.6.4+`（`origin/main` 原生 Go SSH 代理架构）并叠加以下 4 项修复。

| 编号 | 级别 | 位置 | 问题根因 | 实施修复方案 |
| --- | :---: | --- | --- | --- |
| **SSHGW-1** | HIGH | `sshgw/internal/controller/identity.go:246-261`、`devbox/internal/controller/devbox_routes.go:804-809, 911-920` | `sshgw` 将网关主私钥（`ssh-privatekey`，可登录全集群所有 DevBox）与公钥混放在同一个 `Secret/sshgw-identity` 中，迫使 `devbox` 控制器持有读取该主私钥 Secret 的 RBAC；若收紧 RBAC，`devbox` 在 `auto==true` 时静默吞掉 `403 Forbidden`，导致所有 DevBox 漏注入网关公钥而 100% 登录失败且 `SSHRoute` 仍显示 `Accepted=True` | (1) `sshgw` 在每次调谐/轮换阶段将 `ssh-publickey` 与 `authorized-publickeys` 同步投射至只读 `ConfigMap/<gw-ns>/sshgw-trusted-keys`，`Secret/sshgw-identity` **仅保留私钥**且仅限 `sshgw` 自身读取；(2) `devbox` 默认自动发现改为读取 `ConfigMap/<gw-ns>/sshgw-trusted-keys`（从 `devbox` ClusterRole 移除对 `sshgw-identity` Secret 的访问需求），且读取失败时严禁静默忽略——必须发出 Warning Event 并将 `AccessReady` 置为 `False (GatewayIdentityUnreadable)` |
| **SSHGW-2** | HIGH | `cmd/main.go:278-290`、`internal/controller/snapshot_server.go:63-88, 209-265`、`sshgateway_controller.go:499`、`charts/sshgw/*` | Hyperscale `SnapshotServer`：(1) 明文 HTTP 无鉴权暴露全集群租户 SSH 路由表、后端 IP 与公钥；(2) 每次进程启动在内存生成随机临时 Ed25519 签名密钥且非 Leader 也开启服务，多副本下 50% 验签失败，且 Leader 重启即变更 `--snapshot-verify-pubkey` 触发全量 SSH 数据面 Pod 滚动重启；(3) `snapGen := gw.Generation` 在路由更新时不递增、重建 Gateway 时回退为 1 被客户端当回滚拒绝；(4) Helm Chart 未渲染端口与 Service | (1) 将快照签名密钥持久化至 `sshgw-system` 受管 `Secret`，通过 TLS + `TokenReview`（仅放行 `sshgw` 代理 ServiceAccount）保护 `/v1/gateways/*`；(2) 仅活跃 Leader 对外提供/就绪快照服务；(3) 使用持久化的单调递增 `(epoch, revision)` 替代 `gw.Generation`；(4) 在 `charts/sshgw` 补齐 `snapshot` Service、容器参数与默认开启的 `NetworkPolicy` |
| **SSHGW-3** | MEDIUM | `internal/proxy/server.go:1191-1221, 1285-1313` | 默认 `SSHGWBIN` 二进制分片已强制校验 `requireHardwareKey`，但兼容旧版的 TSV 分片加载与鉴权路径遗漏了 `route.RequireHardwareKey` 检查 | 在 `authorizeTSVSnapshotAttempt` 与 `authorizeSnapshotAttempt` 中补齐 `if route.RequireHardwareKey && !sshgateway.IsHardwareKeyType(...)` 强校验（或在启用 `requireHardwareKey` 时直接拒绝旧 TSV 分片） |
| **SSHGW-4** | MEDIUM | `sshgw/internal/proxy/server.go:1007-1055`、`identity.go:346-514` | (1) `devbox` 已在 `SSHRoute` 上标注 `devbox.scclabs.dev/auto-wake: "true"`，但 `sshgw` 尚未对接 `WakeServer`；(2) `sshgw-identity` 从 `prepare` 到 `promote` 若间隔 `<90s`，kubelet Secret 卷尚未同步进运行中 DevBox 容器会导致短暂断连 | (1) 在 `sshgw` 实现 `auto-wake` 对接：**严格仅在 `ssh.NewServerConn` 完成完整私钥签名认证 + CIDR 校验通过之后**（绝不可在未验签的 `PublicKeyCallback` 探测阶段触发，防止未认证唤醒 GPU DoS！），持 Bearer Token 调用 `POST /wake/{ns}/{name}?wait=true`，并使用独立于 `connSem` 的有界唤醒并发池；(2) `identity.go` 在执行 `promote` 前强制校验 `prepared-at` 已满最小传播窗口（默认 `>= 2m`） |

---

### 5.3 平台解耦协同契约修复（`workspace`、`voltrash`、`metering`）

> **解耦原则**：以下全部修复仅对齐标准 Kubernetes 原生标签、环境变量、PV 状态机与 RBAC，**`devbox` 代码库不导入、不读取任何外部平台 CRD**。

#### [WS-DEVBOX-1] [CRITICAL] 修复 `devbox` `NVIDIA_VISIBLE_DEVICES=void` 与 `workspace` GPU `InstanceType` 注入冲突导致的容器内 0 GPU 故障
- **问题机理**：在 `workspace` `Strict` 模式下租户禁止直接填写 `DevBox.spec.resources`，仅标注 `workspace.scclabs.dev/instance-type: gpu-a100-1x`。`devbox` 调谐时看到 `box.Spec.Resources` 无 GPU（`hasGPU == false`），向 `Containers[0].Env` 写入了 `NVIDIA_VISIBLE_DEVICES=void`（`devbox_pod.go:496-498` 注释假设外部 GPU Webhook 会覆盖该变量）；但 `workspace` 的 `PodMutator`（`pod_webhook.go:1161-1209`）在注入 `nvidia.com/gpu: 1` 与 `runtimeClassName: nvidia` 时**并未移除 `NVIDIA_VISIBLE_DEVICES=void`**，导致物理 GPU 已被调度并扣费，而容器内 `nvidia-smi` 看到 **0 张 GPU**！
- **双向解耦修复方案**：
  1. **`workspace` 侧（`internal/webhook/pod_webhook.go:1193-1209`）**：当 `PodMutator` 根据 `InstanceType` 向容器注入 `nvidia.com/gpu > 0` 时，遍历目标容器 `Env` **自动剔除值为 `"void"` / `"none"` / `""` 的 `NVIDIA_VISIBLE_DEVICES` 条目**；当注入为纯 CPU 规格（`GPU == 0`）且容器未声明 `NVIDIA_VISIBLE_DEVICES` 时，自动补齐 `NVIDIA_VISIBLE_DEVICES=void`。
  2. **`devbox` 侧（`internal/controller/devbox_pod.go:493-498`）**：当 `!hasGPU` 时，若检测到 Pod 将携带外部规格标签（`r.Config.EffectiveInstanceTypeLabel()` 在 `box.Labels` 或 `box.Annotations` 中非空）且 `box.Spec.Resources` 未显式声明任何资源，同样可在未开启 GPU Webhook 的集群由管理员开关控制，而一旦 `workspace` 侧按上述规则剥离 `void`，无论两侧升级先后顺序如何，CPU 实例始终隔离宿主机 GPU、GPU 实例始终正常挂载分配的物理卡。

#### [WS-DEVBOX-2] [HIGH] 修复 `workspace` 默认开关导致 `/dev/shm` 未限额及 `ports[].auth.secretRef` 平台密钥保护
- **`workspace` 侧修复**：
  1. 在 `workspace/internal/webhook/pod_webhook.go:319` 中，只要 `cfg.Integrations.DevBox || cfg.Integrations.OverlayNRI` 任一开启即执行 `backfillOverlayShmSizeLimits(pod)`，防止仅开 `devbox.enabled=true` 时 `/dev/shm` `SizeLimit` 留空退化为宿主机 50% 内存；
  2. 在 `workspace/internal/webhook/workload_adapters.go:649-750`（`validateDevBoxWorkload`）中将 `spec.access.ports[].auth.secretRef.name` 纳入 `secretEnvValidator` 校验，禁止指向 `workspace-registry-pull`/`push` 等平台托管 Secret；
  3. 在两仓 Helm `NOTES.txt` 与部署清单中固化联调参数：`integrations.devbox.enabled=true`、`integrations.overlayNRI.enabled=true`。

#### [VOLTRASH-DEVBOX-1] [CRITICAL] 修复 `devbox` 停机保留期回收与 `voltrash` PV 生命周期契约完全错位导致的磁盘永久泄漏与永久计费
- **代码位置**：`devbox/internal/controller/devbox_retention.go:587-698` vs `voltrash/internal/controller/{protect,trash}_controller.go`
- **契约错位根因**：
  1. 当配置 `--retention-reclaim=trash` 时，`devbox` 的 `moveToTrash` 剥离了 `<name>-rootdisk` 与 `<name>-docker` PVC 的 `OwnerReferences` 并打上 `voltrash.scclabs.dev/expire-at` 标签，**保留 PVC 处于 `Bound` 存活状态**；但 `voltrash` 从不监听 `Bound` PVC 上的 `expire-at` 标签——`voltrash` 的 `ProtectReconciler` 预先把 PV 的回收策略改为 `Retain`，`TrashReconciler` **仅在 PVC 被删除、底层 PV 进入 `Released` 状态时才接管创建 `TrashedVolume`**！结果孤儿 `Bound` PVC 永远不被回收、永远无法通过 `TrashedVolume` 恢复、永久占用租户 `ResourceQuota` 并被 `metering` 永久计费！
  2. 反之，当配置默认 `--retention-reclaim=delete`（期望立即彻底销毁）且集群装有 `voltrash` 时，`deleteOwnedPVC` 直接删除 PVC 而未标注 `voltrash.scclabs.dev/trash: "skip"`，导致 `voltrash` 拦截 `Released` PV 将其送入回收站而非立即释放底层存储！
- **实施修复方案（在 `devbox/internal/controller/devbox_retention.go` 对齐标准 PV 回收契约）**：
  1. **`--retention-reclaim=trash` 模式**：不再剥离 `OwnerReferences` 制造孤儿 `Bound` PVC！控制器先校验底层 PV 已被外部回收器保护（如 `pv.Spec.PersistentVolumeReclaimPolicy == corev1.PersistentVolumeReclaimRetain` 或带有 `voltrash.scclabs.dev/managed == "true"`；若未安装 `voltrash` / PV 仍为 `Delete` 则拒绝误删并发出 Warning Event 提示管理员启用回收器或切为 `delete` 模式），随后**正常删除 `DevBox` 及归属的 `<name>-rootdisk` / `<name>-docker` PVC**，使 PV 进入 `Released` 由 `voltrash` 原子接管生成 `TrashedVolume`、释放租户活跃配额并停止活跃计费！
  2. **`--retention-reclaim=delete` 模式（硬删除跳过回收站）**：在删除归属 PVC 前，若 PVC 尚未带跳过标记，先向 PVC Patch 标签 `voltrash.scclabs.dev/trash: "skip"`（若对应 PV 带有 `voltrash.scclabs.dev/managed == "true"`，等待 `ProtectReconciler` 恢复 `ReclaimPolicy: Delete` 并移除 `managed` 标签，单次调谐未就绪则 `RequeueAfter: 2s`），确认后再删除 `DevBox` 与 PVC，实现真正零残留硬删除。

#### [METERING-DEVBOX-1] [MEDIUM] 补齐 `metering` 对 `devboxes` 的只读元数据解析权限
- **`metering` 侧修复**：在 `charts/metering/templates/rbac/manager-role.yaml` 与 `config/rbac/role.yaml` 中增加可选门控（默认开启）的对 `devbox.scclabs.dev` 资源 `devboxes` 的只读 `get;list;watch` 权限，消除 `WorkloadResolver.lookupParentOwner` 每 10 分钟一次的 `403 ForbiddenOwner` 回退，确保根 `DevBox` 上的成本中心/项目归属标签与注解完整投影至计算与存储账单。

---

## 6. 第三方依赖升级与软件供应链安全治理

### 6.1 全栈 Go 工具链与第三方依赖安全基线对齐

审计发现各仓库间存在明显的依赖补丁代差（例如 `sshgw` 已在 `f484b7b` 修复 `Go / golang.org/x/crypto` CVE 升至 `go 1.26.11` + `x/crypto v0.60.0`，而 `devbox` 仍停留在 `go 1.26.0` + `x/crypto v0.54.0`；三个 NRI 插件间接依赖的 `golang.org/x/net v0.25.0` 与 `google.golang.org/grpc v1.65.1` 落后主线数十个安全版本）。全栈 7 个核心仓库统一升级并锁定至以下最低安全基线：

| 依赖项 / 基础镜像 | 当前存在低版本仓库 | 统一目标最低版本 | 修复风险说明 |
| --- | --- | --- | --- |
| **Go Toolchain (`go.mod` & `Dockerfile*`)** | `devbox`、`*-nri`、`loop-csi`、`gateway-authz`（`1.26.0`） | **`go 1.26.11+`**（全部 `Dockerfile*` 同步钉扎最新 `sha256` 摘要） | 覆盖 Go 标准库 `net/http`、`crypto/tls`、`crypto/x509`、`archive/tar` 全部最新补丁 |
| **`golang.org/x/crypto`** | `devbox`（`v0.54.0`） | **`v0.60.0+`** | 内置 `sshhost` 与公钥解析直接暴露于 SSH 数据面，必须对齐 `sshgw` 的 `v0.60.0+` 补丁基线 |
| **`golang.org/x/net`** | `docker-nri`、`overlay-nri`、`resview-nri`（`v0.25.0`），`devbox`（`v0.57.0`） | **`v0.59.0+`** | 消除 `x/net` 历史 CVE（含 HTTP/2、HTML/代理与 header 解析 DoS 漏洞） |
| **`golang.org/x/sys` / `golang.org/x/text`** | `docker-nri`（`x/text v0.15.0`），`devbox`（`x/sys v0.47.0`） | **`x/sys v0.50.0+`、`x/text v0.42.0+`** | 统一 Linux `openat2`/`mount`/`unix` 系统调用封装与文本处理补丁 |
| **`google.golang.org/grpc` & `protobuf`** | `docker-nri`、`overlay-nri`、`resview-nri`（`grpc v1.65.1`、`protobuf v1.34.1`） | **`grpc v1.82.1+`、`protobuf v1.36.12+`** | 对齐 `devbox` 与 `loop-csi` 版本，消除 gRPC 流控与序列化历史 CVE |
| **`k8s.io/{api,apimachinery,client-go}`** | `devbox`、`sshgw`（`v0.37.0`） | **`v0.37.3+`** | 对齐 `gateway-authz` 已使用的最新补丁小版本 |
| **运行时基础镜像 `gcr.io/distroless/static:nonroot`** | 各仓 `Dockerfile*` | 统一钉扎最新多架构 Manifest Digest，并修正 `Dockerfile.commit` 过时注释 | 最小攻击面（零 Shell、零包管理器），定期由 Renovate/Dependabot 更新 Digest |

### 6.2 CI/CD 强制质量与安全门禁（修复 `devbox` 缺失 PR CI 盲区）

当前 `devbox/.github/workflows/` 仅有 tag 触发的 `release.yml`，**没有任何 PR / `main` push CI 工作流**，且 `release.yml` 未跑测试即直接构建推送并无条件覆盖 `:latest` 标签。在 `devbox` 及全部依赖仓库统一落地以下两套工作流门禁：

1. **新增 `.github/workflows/ci.yml`（所有 PR 与 `main` Push 必过门禁）**：
   - **生成物零漂移门禁**：`make manifests generate fmt vet && git diff --exit-code`（防止手工改 CRD/RBAC 或漏同步 `charts/devbox/crds/`）；
   - **静态分析与安全规则**：`make lint`（`golangci-lint`，开启 `gosec`、`govet`、`errcheck`、`bodyclose`、`errorlint`）+ `make helm-lint`（加 `helm template` 全特性开启渲染快照校验）；
   - **竞态检测单测与 Envtest**：`go test -race ./...`（覆盖控制器并发调谐、`sshhost` 并发会话、`initroot` 信号竞争）；
   - **Fuzz 回归冒烟门禁**：对 `internal/ext4`、`internal/cron`、`internal/policy`、`internal/netutil`、`internal/commit`、`docker-nri/internal/runcwrap` 各运行 `-fuzztime=15s` + 全量回归语料库；
   - **漏洞与镜像扫描门禁**：`govulncheck ./...`（零已知可触发 Go 漏洞）+ `trivy fs --scanners vuln,misconfig,secret --exit-code 1 .`。
2. **加固 `.github/workflows/release.yml`（发布供应链防护）**：
   - `images` 与 `chart` 任务增加前置依赖 `needs: [verify]`（复用 `ci.yml` 全套校验，测试不过绝不发版）；
   - 修复预发布标签污染：`type=raw,value=latest,enable=${{ !contains(github.ref_name, '-') }}`（`rc`/`alpha`/`beta` 标签绝不覆盖 `:latest`）；
   - 接入 `actions/attest-build-provenance` 生成 SLSA Build Level 3 构建溯源签名与 SBOM，供生产集群准入验签。

---

## 7. 分阶段落地路线图、跨仓发布顺序与验收标准

### 7.1 分阶段实施优先级

| 阶段 | 优先级 | 交付目标 | 包含修复项编号 |
| --- | :---: | --- | --- |
| **第一阶段（P0 阻断级安全与生产故障清零）** | **Blocker** | **0 宿主机逃逸、0 网关认证绕过、0 跨租户密钥/镜像窃取、0 GPU 失效与磁盘永久泄漏** | `DNRI-01`、`GWAUTHZ-1`、`GWAUTHZ-2`、`GWAUTHZ-3`、`GWAUTHZ-4`、`GWAUTHZ-5`、`GWAUTHZ-6`、`DBOX-SEC-01`、`DBOX-SEC-02`、`DBOX-SEC-03`、`DBOX-SEC-04`、`DBOX-SEC-05`、`DBOX-SEC-06`、`ONRI-01`、`LCSI-01`、`SSHGW-1`、`WS-DEVBOX-1`、`VOLTRASH-DEVBOX-1` |
| **第二阶段（P1 纵深提权封堵、死锁与丢数据 Bug 清零）** | **High** | **0 容器内非 root 提权、0 永久冻结/提交死锁、0 停机丢数据、0 节点级 tmpfs/FUSE/IOPS DoS** | `DBOX-SEC-07` ~ `DBOX-SEC-15`、`DBOX-BUG-01` ~ `DBOX-BUG-08`、`DNRI-02` ~ `DNRI-05`、`ONRI-02`、`ONRI-03`、`RNRI-01`、`RNRI-02`、`LCSI-02`、`LCSI-03`、`SSHGW-2`、`GWAUTHZ-7`、`WS-DEVBOX-2` |
| **第三阶段（P2 边界解析缺陷、规模化优化与供应链门禁固化）** | **Medium** | **全栈依赖 CVE 清零、Fuzz/混沌测试常态化、CI/SLSA 自动化门禁 100% 覆盖** | `DBOX-BUG-09` ~ `DBOX-BUG-14`、`DNRI-06`、`ONRI-04` ~ `ONRI-06`、`RNRI-03`、`LCSI-04` ~ `LCSI-06`、`SSHGW-3`、`SSHGW-4`、`METERING-DEVBOX-1`、第 6 节全栈依赖升级与 `ci.yml`/`release.yml` 加固 |

### 7.2 跨仓库无损升级与发布顺序

为避免跨组件契约切换期间产生瞬时鉴权中断或能力回退，按以下严格拓扑顺序滚动发布：

1. **Step 1 — 平台与网关前置无损发布（向后兼容）**：
   - 先发布 **`workspace`**（`WS-DEVBOX-1`/`2`：注入 GPU 时自动剥离 `NVIDIA_VISIBLE_DEVICES=void` 并兜底 `/dev/shm` 大小）与 **`metering`**（`METERING-DEVBOX-1`：`devboxes` `get` RBAC）；
   - 发布 **`sshgw`（`>= v0.6.5`）**（`SSHGW-1`/`2`/`3`/`4`：同时维护只读 `ConfigMap/sshgw-trusted-keys` 与原 `Secret/sshgw-identity` 私钥，兼容新旧 `devbox`）；
   - 发布 **`gateway-authz`**（分两步平滑切换：先上线 `GWAUTHZ-1`~`4`、`6`、`7`；待 `devbox` 完成存量受管端口鉴权 Secret 补打 `auth.scclabs.dev/credentials=true` 标签后，开启 `GWAUTHZ-5` Informer 标签过滤）。
2. **Step 2 — 宿主机节点插件滚动发布（DaemonSet / CSI 灰度）**：
   - 依次灰度单节点 → 全量节点升级 **`overlay-nri`**、**`resview-nri`**（平滑 `SCM_RIGHTS` 交接 `/dev/fuse` 并启动 `resview-fuse-holder`）、**`docker-nri`**、**`loop-csi`**（节点启动自动幂等 `Thaw` 恢复潜在冻结卷）。
3. **Step 3 — `devbox` Operator、Helper 镜像与 Helm Chart 发布**：
   - 升级 **`devbox`** CRD 与控制器（自动切换到读取 `ConfigMap/sshgw-trusted-keys`、为受管端口鉴权 Secret 写入 `auth.scclabs.dev/credentials=true`、对齐 `voltrash` `Released` PV 回收契约、启用 NRI `ValidatingAdmissionPolicy` 与 `WakeServer` Token 鉴权）。

### 7.3 全链路量化验收标准与校验清单

每个仓库的 PR 合并与联合发版前必须 100% 通过以下校验矩阵：

1. **本地与 CI 静态及单测门禁（参照 [`AGENTS.md`](../AGENTS.md)）**：
   ```bash
   make manifests generate fmt vet && git diff --exit-code
   make test        # Ginkgo + Gomega 单元测试 + envtest（开启 -race 零数据竞争）
   make lint        # golangci-lint 零告警
   make helm-lint   # charts/devbox 多配置组合模板渲染与语法校验
   govulncheck ./...
   ```
2. **红队攻防回归测试用例（必须全部固化为自动化单测 / Kind E2E 用例）**：
   - **凭据防泄露验证**：无 `Secret` 读权限的租户尝试通过 `ports[].auth.secretRef`、`volumes[].secret`（含预先创建 `optional: true` 的 TOCTOU 顺序）、`envFrom`、`imagePullSecrets` 引用 `<other>-hostkey`、`<other>-port-http-auth`、`--devbox-registry-secret` 或 ServiceAccount Token Secret —— **100% 在准入或调谐期被拒绝，容器内与路由上零泄露**；
   - **构建防 SSRF 与防硬链接窃密验证**：`DevBoxCommit` 目标指向 `127.0.0.1`、`169.254.169.254`、`*.svc.cluster.local` 或伪造 `.meta/base-image.json` 指向跨租户仓库，以及根盘中存在指向 `~/.ssh/id_ed25519`、`~/.kube/config` 的前置字典序硬链接 —— **SSRF 100% 被拦截，硬链接私钥在 `DirSource` 与 `Ext4Source` 产出的 OCI 层中 100% 零残留**；
   - **容器与宿主机防逃逸验证**：1-GPU Pod 通过无前缀 `envFrom` 注入 `NVIDIA_VISIBLE_DEVICES=all` 无法越权看到宿主机其他 GPU；非 root `runAsUser: 1000` 配合 `/etc/passwd` `gid=0` 镜像无法获得 `GID 0`；`docker-nri` 内执行绑定卷相对软链 `docker cp` 读写宿主机路径 100% 被拦截且宿主机 `/` 在 `dockerd` 命名空间内只读；`overlay-nri` 持久盘跨挂载软链触发 `EXDEV` 拒绝越界；`loop-csi` 拒绝 `Block -> Filesystem` 克隆转换；
   - **网关防绕过验证**：`gateway-authz` 下跨命名空间创建冲突域名 `HTTPRoute`、发送伪造 `X-Forwarded-Host` / `X-Client-IP` / `X-Forwarded-For`、访问通配符私有路由或写入畸形 `deniedCIDRs` —— **100% 拒绝访问（`401`/`403`/`503`），且上游请求头 `Authorization` 在 `strip-authorization=true` 时被彻底剥离**；
   - **可靠性与零死锁验证**：60+ 字符名称 `DevBoxCommit` 正常构建完成无死锁；`sleep infinity` 主进程下存在活跃 SSH 写盘子进程或生命周期钩子执行中发送 `SIGTERM` 时，子进程优雅收到 `SIGTERM` 退出且写入文件 100% 落盘无截断；`resview-nri` FUSE 服务强制 `SIGKILL` 后存量容器 `/proc/meminfo` 仍正常可读无 `ENOTCONN`；`loop-csi` 冻结期间模拟 `ESTALE` 或杀掉 `loop-csi-node` 后挂载点在 `maxHold` 内 100% 自动解冻恢复读写；`voltrash` 集成下过期停机 `DevBox` 释放后 PVC 清零、生成 `TrashedVolume` 且 `metering` 停止活跃存储计费。
