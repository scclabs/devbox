# 北向网关解耦与 `kubeport` 组装落地方案

> **状态：已被取代。** `kubeport` 收敛为瘦网关后，北向路由与 `status.endpoints` 改由 `devbox` Operator 依集群级参数自行组装（见 [access-and-security.md](access-and-security.md) 1.3 与 [roadmap.md](roadmap.md) M8）。本文的南向契约（共享 `Service`、`appProtocol`、`<devbox>-hostkey`）仍然有效；由 `kubeport` 投射路由、把网关公钥 SSA 合并进 `spec.access.ssh.authorizedKeys` 的部分不再实施。
>
> 文中其余描述也停留在当时的 API：内置 JupyterLab（`<devbox>-jupyter` Secret、`jupyter` 端口）已于 0.5.0 移除，`ssh.enabled` 已于 v0.8 移除（`authorizedKeys` 非空即启用），Pod 名已由 `<devbox>-pod` 改为 `<devbox>`，`retentionDaysAfterStop` 已收敛为 Helm `retention.daysAfterStop`。以 [operator-and-crd.md](operator-and-crd.md) 与 [user-guide.md](user-guide.md) 为准。

## 1. 背景与定位边界

在整体云原生基础设施分工中，`scclabs/devbox` 与 `scclabs/kubeport` 承担两层正交职责：

- **`scclabs/devbox`（灵活、无耦合的工作负载原语层）**：聚焦容器全根文件系统持久化（OverlayFS `upperdir` + 块存储 / 可选外部 `scclabs/loop-csi`）、非特权流式镜像固化（`DevBoxCommit`）、基础镜像预热（`ImagePrewarm`）及容器内进程托管（`devbox-init` 拉起 `sshd` 与 `JupyterLab`）。它应当能在任意纯净 Kubernetes 集群独立安装运行，不预设外部网关选型，也不强依赖兄弟组件的私有 CRD。
- **`scclabs/kubeport`（开箱即用的无状态能力感知组装网关）**：通过 `kp-apiserver` + `charts/kubeport` 动态探测集群已安装能力（`v1/capabilities` 接口），利用多 `fieldManager` Server-Side Apply（SSA）按需组装伴生资源（如 `SSHRoute`、`HTTPRoute`、`GRPCRoute`、`Ingress`、`FileServer` 等），并通过只读动态 Informer 缓存实时聚合外部访问地址返回给 CLI（`kpctl`）与前端。

### 1.1 当前实现存在的耦合痛点

审视当前 `devbox` 代码库，北向网关（HTTP/gRPC `Ingress` 与 `sshgw` `SSHRoute`）内置在控制器中带来了三处明显耦合：

1. **外部私有 CRD 与跨命名空间高危权限耦合**：
   - [`go.mod`](../go.mod) 直接引入外部 `scclabs/sshgw` 模块依赖，[`cmd/main.go`](../cmd/main.go) 注册 `sshgatewayv1alpha1` Scheme，[`internal/controller/testdata/crds/`](../internal/controller/testdata/crds) 需同步维护三份 `sshgw` CRD 快照。
   - [`internal/controller/devbox_sshroute.go`](../internal/controller/devbox_sshroute.go) 硬编码了 `DefaultSSHGatewayNamespace = "sshgw-system"` 与 `GatewayIdentitySecretName = "sshgw-identity"`，并在 [`internal/controller/devbox_ssh.go`](../internal/controller/devbox_ssh.go) 的 `ensureSSHSecret` 中跨命名空间读取网关身份公钥；[`charts/devbox/templates/clusterrole.yaml`](../charts/devbox/templates/clusterrole.yaml) 因此必须额外申请全集群 `sshroutes` 与 `sshgateways` 权限。
   - [`internal/controller/devbox_controller.go`](../internal/controller/devbox_controller.go) 在进程启动时通过 `hasSSHRouteAPI` 静态检查 RESTMapper：若集群先安装 `devbox`、后安装 `sshgw` CRD，控制器不重启便无法建立 `Owns(&SSHRoute{})` Watch。
2. **硬编码绑定 `ingress-nginx` 专有注解与子域名规则**：
   - [`internal/controller/devbox_http.go`](../internal/controller/devbox_http.go) 硬编码了 `ingress-nginx` 专有代理缓冲、长连接超时与 `backend-protocol: "GRPC"` 注解，为了区分 HTTP 与 gRPC 被迫拆分为 `<name>` 与 `<name>-grpc` 两个 `networking/v1` `Ingress`，并通过 `--ingress-class`、`--ingress-domain`、`--ingress-port` 拼接公网 URL。
   - 独立部署 `devbox` 的集群若采用标准 Kubernetes Gateway API（Envoy Gateway、Cilium Gateway、Istio）、Traefik 或自有反向代理，无法直接复用该实现，反而被迫授予控制器全集群 `ingresses` 读写权限。
3. **与 `kubeport` 投射层职责重叠**：
   - `kubeport` 的 `kp-apiserver-projection` 本就负责按集群能力投射伴生路由并聚合网关地址；若 `devbox` 自身继续创建 `SSHRoute` 和 `Ingress` 并写入 `status.endpoints`，会导致双写冲突以及变更集群域名或网关端口时必须重启底层工作负载控制器。

---

## 2. 目标架构与职责切分（去北向路由，留南向契约）

重构遵循**“去北向路由投射，留南向后端契约”**原则：

```text
┌─────────────────────────── 北向组装层：scclabs/kubeport ───────────────────────────┐
│  kp-apiserver (无状态能力感知组装网关 + 动态 Informer 缓存 + Lease 自愈器)          │
│   ├─ kp-apiserver-core       SSA 写入用户提交的 DevBox 主体 Spec 与用户公钥        │
│   ├─ kp-apiserver-projection 1. SSA 合并 sshgw-identity 公钥至 authorizedKeys(set) │
│   │                          2. 投射伴生 SSHRoute (ownerRef -> DevBox)             │
│   │                          3. 投射伴生 HTTPRoute/GRPCRoute 或兼容 Ingress        │
│   └─ GET/LIST 聚合响应       从缓存实时读取 SSHGateway 地址与域名合成 endpoints    │
└──────────────────┬──────────────────────────────────────────────┬──────────────────┘
                   │ DevBox CRD (纯工作负载语义)                  │ backendRef 绑定标准 Service
                   ▼                                              ▼
┌─────────────────────────── 南向原语层：scclabs/devbox ─────────────────────────────┐
│  devbox-controller-manager (零外部网关 CRD 依赖，无 ingresses/sshroutes RBAC)      │
│   ├─ Service: <devbox>          ClusterIP (22 / 8888 / 自定义端口 + appProtocol)   │
│   │                             Stopped（含被抢占）期间保留，提供稳定后端锚点      │
│   ├─ Secret:  <devbox>-hostkey  持久化 ed25519 主机密钥与渲染后的受管登录公钥      │
│   ├─ Secret:  <devbox>-jupyter  持久化 JupyterLab 访问 Token                       │
│   └─ Pod:     <devbox>-pod      devbox-init 切根并托管容器内 sshd / Jupyter / CMD  │
└────────────────────────────────────────────────────────────────────────────────────┘
```

### 2.1 模块去留对照表

| 能力模块 | 现有代码位置 | `devbox` 侧动作 | `kubeport` / 独立部署承接方式 |
| --- | --- | --- | --- |
| **SSH 路由投射** | [`devbox_sshroute.go`](../internal/controller/devbox_sshroute.go)、`spec.access.ssh.gatewayRef`、`ConditionSSHRouteReady`、`go.mod` `sshgw` 依赖 | **移除** | `kp-apiserver-projection` 在检测到 `sshgw` API 已安装时投射同名 `SSHRoute`；独立部署用户可自由挂载 `TCPRoute`、LoadBalancer 或跳板机 |
| **网关免密公钥注入** | [`devbox_ssh.go`](../internal/controller/devbox_ssh.go) 中跨命名空间读取 `sshgw-system/sshgw-identity` | **移除跨 NS 读取** | `kp-apiserver-projection` 通过独立 SSA `fieldManager` 将网关公钥并入 `spec.access.ssh.authorizedKeys`（`+listType=set`） |
| **HTTP/gRPC Ingress** | [`devbox_http.go`](../internal/controller/devbox_http.go) 中 Ingress 逻辑、[`config.go`](../internal/controller/config.go) `--ingress-*` 参数、`ingresses` RBAC | **移除** | `kp-apiserver-projection` 优先投射 Gateway API `HTTPRoute` / `GRPCRoute`（无 Gateway API 时降级投射 `Ingress`） |
| **外部公网地址回填** | [`devbox_types.go`](../api/v1alpha1/devbox_types.go) 中 `status.endpoints` | **移除外部 URL 拼接**（改为记录集群内 `status.serviceName`） | `kp-apiserver` 读取时从 Informer 缓存实时组合 `SSHGateway.status.addresses` 与网关域名返回给客户端 |
| **容器内守护与 `core/v1` 契约** | `devbox-init` 内置 `sshd`/Jupyter、`<name>-hostkey` Secret、`<name>-jupyter` Secret、共享 ClusterIP `Service` | **完整保留并增强 `appProtocol`** | 作为任意上层网关、`kubectl port-forward` 或 ClusterIP 直连的稳定标准后端契约 |

---

## 3. 跨层接口契约详细设计

### 3.1 `DevBox` CRD Schema 变更（`v1alpha1`）

在 [`api/v1alpha1/devbox_types.go`](../api/v1alpha1/devbox_types.go) 中收敛北向网关字段，同时保持端口声明供共享 `Service` 暴露：

```go
// SSHAccess 配置容器内 SSH 服务（不再感知外部 SSHGateway）
type SSHAccess struct {
	// enabled 控制是否启动容器内 SSH 服务，默认 true。
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`

	// authorizedKeys 为受管登录公钥集合。
	// 采用 +listType=set，支持用户侧 (kp-apiserver-core) 与网关投射侧 (kp-apiserver-projection)
	// 通过不同 SSA fieldManager 无冲突合并公钥。
	// +optional
	// +listType=set
	AuthorizedKeys []string `json:"authorizedKeys,omitempty"`
}

// DevBoxStatus 移除拼装公网域名的 Endpoints，改为暴露集群内确定性后端 Service 契约
type DevBoxStatus struct {
	// ... 保留既有生命周期、镜像缓存、RootDisk 与计量台账字段 ...

	// serviceName 为暴露 ssh / jupyter / ports 命名端口的集群内共享 Service 名称；
	// 当未开启任何接入端口时为空。
	// +optional
	ServiceName string `json:"serviceName,omitempty"`
}
```

### 3.2 共享 `Service` 与 `Secret` 南向契约

1. **共享 ClusterIP `Service`（名称固定为 `<devbox-name>`）**：
   - 标签：保持控制器既有的 `LabelManagedBy: devbox` 与 `LabelDevBoxName: <devbox-name>`。
   - 端口映射与标准 `appProtocol` 声明：
     - `ssh`：`port: 22, targetPort: 22, protocol: TCP, appProtocol: "ssh"`（当 `ssh.enabled` 为 `true`）
     - `jupyter`：`port: <jupyterPort>, targetPort: <jupyterPort>, protocol: TCP, appProtocol: "http"`（当 `jupyter.enabled` 为 `true`）
     - 自定义端口 `spec.access.ports[]`：`name: <p.name>, port: <p.port>, targetPort: <p.port>, protocol: TCP`，当 `p.protocol == "GRPC"` 时设置标准 `h2c` / `grpc` `appProtocol`，否则设置 `appProtocol: "http"`。
   - 生命周期：`DevBox` 处于 `Stopped`（任意 `stopReason`）期间该 `Service` 保持不删，确保上层绑定的 `SSHRoute` 或 `HTTPRoute` 后端引用始终有效。
2. **SSH HostKey 与 Jupyter Token `Secret`**：
   - `<devbox-name>-hostkey`：固定持久化 `ed25519` 主机密钥对与受管公钥条目。`sshgw` 控制器按 `<backend-service>-hostkey` 约定自动读取后端公钥进行严格主机密钥校验，无需 `devbox` 引入任何 `sshgw` 代码。
   - `<devbox-name>-jupyter`：固定包含 32 字节随机十六进制 `token`（当未指定自定义 `tokenSecretRef` 时由 `devbox` 生成并持久化）。

### 3.3 `kubeport` 双 `fieldManager` SSA 协同机制

1. **免密网关公钥注入与无损卸载**：
   - `kp-apiserver-core` 负责 Apply 用户请求中的 `spec.access.ssh.authorizedKeys`。
   - 当集群安装了 `sshgw` 且配置了默认 SSH 网关时，`kp-apiserver-projection` 从本地 Informer 缓存读取 `sshgw-system/sshgw-identity` 的 `ssh-publickey`，对目标 `DevBox` 执行仅包含该单条公钥的 SSA Patch（`fieldManager: "kp-apiserver-projection"`）。
   - 由于 `authorizedKeys` 为 `+listType=set`，Kubernetes API Server 自动去重合并两边公钥；若后续关闭网关暴露，仅需清除 `kp-apiserver-projection` 在该字段上的 ownership，用户原有公钥毫发无损。
2. **伴生路由的 `ownerReferences` 生命周期绑定**：
   - `kp-apiserver-projection` 在同命名空间创建的 `SSHRoute/<name>`、`HTTPRoute/<name>`、`GRPCRoute/<name>`（或 `Ingress/<name>`）统一携带指向 `DevBox` 的 `ownerReferences`（`kind: DevBox, controller: false, blockOwnerDeletion: false`）。
   - 开发机停机时 `DevBox` CR 仍在，伴生路由保留（SSH 用户名与 Web 子域名不被抢占）；开发机被删除或超期释放（Operator 级 `retention.daysAfterStop`）时，Kubernetes Garbage Collector 自动级联清理全部伴生路由。

---

## 4. 双仓库代码改动清单

### 4.1 `scclabs/devbox` 代码改动清单

遵循 [`AGENTS.md`](../AGENTS.md) 约束，严禁手动修改自动生成的 CRD / RBAC / DeepCopy 清单，源码调整后统一执行 `make manifests generate`：

1. **API 与 Webhook 层**：
   - [`api/v1alpha1/devbox_types.go`](../api/v1alpha1/devbox_types.go)：移除 `SSHAccess.GatewayRef`、`DevBoxEndpoint`、`DevBoxStatus.Endpoints`（及不再使用的 `NamespacedName`），新增 `DevBoxStatus.ServiceName`；更新端口字段注释。
   - [`internal/webhook/v1alpha1/devbox_webhook.go`](../internal/webhook/v1alpha1/devbox_webhook.go) 及同目录单测：清理与 `gatewayRef` 相关的校验或测试断言，保留端口名保留字（`ssh` / `jupyter`）及端口冲突校验。
2. **控制器层**：
   - 删除 [`internal/controller/devbox_sshroute.go`](../internal/controller/devbox_sshroute.go)、[`internal/controller/devbox_sshroute_test.go`](../internal/controller/devbox_sshroute_test.go) 以及 [`internal/controller/testdata/crds/`](../internal/controller/testdata/crds) 下的 3 个 `sshgw` 快照文件。
   - 将 [`internal/controller/devbox_http.go`](../internal/controller/devbox_http.go)（及 `devbox_http_test.go`）重构收敛为 `devbox_access.go`（及 `devbox_access_test.go`）：
     - 保留 `ensureJupyterSecret`、`jupyterVolume`、`jupyterCommandFlags`、`accessServicePorts`（补充 `AppProtocol`）、`ensureAccessService`、`withdrawAccessService`；
     - 删除 `ensureHTTPAccess`、`observeHTTPAccess`、`httpIngresses`、`ingress`、`ensureIngress`、`withdrawIngress`、`httpHost`、`dnsLabel`、`httpURL`、`httpEndpoints`、`IngressGRPCSuffix` 与 `ConditionHTTPAccessReady`。
   - [`internal/controller/devbox_ssh.go`](../internal/controller/devbox_ssh.go)（及 `devbox_ssh_test.go`）：在 `ensureSSHSecret` 中删除 `r.gatewayIdentityKey(ctx, box)` 调用；删除 `sshEndpoint`。
   - [`internal/controller/devbox_controller.go`](../internal/controller/devbox_controller.go)（及 `devbox_controller_test.go`、`user_scenarios_test.go`、`suite_test.go`）：
     - 删除 `sshgatewayv1alpha1` 导入以及 `ingresses`、`sshroutes`、`sshgateways` 三条 `+kubebuilder:rbac` 标记；
     - `reconcileLifecycle` 中移除 `ensureSSHAccess` 与 `ensureHTTPAccess`，在 `ensureAccessService` 成功后同步设置 `box.Status.ServiceName`；
     - `observePod` 中移除 `box.Status.Endpoints` 相关写入；
     - `SetupWithManager` 中移除 `hasSSHRouteAPI` 与 `Owns(&sshgatewayv1alpha1.SSHRoute{})`。
   - [`internal/controller/config.go`](../internal/controller/config.go)（及 `config_test.go`）与 [`cmd/main.go`](../cmd/main.go)：
     - 移除 `sshgatewayv1alpha1.AddToScheme(scheme)`；
     - 移除 `--ingress-class`、`--ingress-domain`、`--ingress-port` 启动参数及 `Config` 中的对应字段、`HTTPExposed()` 方法与校验逻辑。
3. **依赖、Chart 与示例清单**：
   - 执行 `go mod tidy` 从 [`go.mod`](../go.mod) 移除 `scclabs/sshgw` 依赖。
   - [`charts/devbox/templates/clusterrole.yaml`](../charts/devbox/templates/clusterrole.yaml)：移除 `ingresses`、`sshroutes`、`sshgateways` 权限规则。
   - [`charts/devbox/values.yaml`](../charts/devbox/values.yaml)：清理注释中过时的 `--ingress-class=nginx` 示例。
   - [`deploy/examples/devbox-pytorch.yaml`](../deploy/examples/devbox-pytorch.yaml) 与 [`docs/access-and-security.md`](access-and-security.md)、[`docs/operator-and-crd.md`](operator-and-crd.md)：同步更新示例 YAML 与字段说明。

### 4.2 `scclabs/kubeport` 代码组装清单

1. **启动配置与能力发现（`cmd/kp-apiserver` + `v1/capabilities` 接口）**：
   - 新增网关组装参数：
     - `--devbox-ssh-gateway`（格式 `<namespace>/<name>`，如 `sshgw-system/default`；留空或未检测到 `sshgw` CRD 时自动跳过 SSH 路由投射）
     - `--devbox-http-mode`（`auto` | `gateway-api` | `ingress` | `disabled`，默认 `auto`：检测到 Gateway API `v1` 时使用 `HTTPRoute`/`GRPCRoute`，否则回退至 `Ingress`）
     - `--devbox-http-parent-ref`（Gateway API 父网关引用）与 `--devbox-ingress-class`（Ingress 模式类名）
     - `--devbox-domain`（公共访问域名后缀 `<domain>`）与 `--devbox-public-https-port`（外部 HTTPS 端口，默认 `443`，兼容特定环境如 `7443`）
2. **伴生资源 SSA 投射器（`internal/apiserver/projection/devbox_access.go`）**：
   - 提供幂等函数 `ProjectDevBoxAccess(ctx, box)`，在 `DevBox` 创建与更新成功后同步调用：
     - 当启用 SSH 网关且用户公钥非空时，SSA 合并 `sshgw-identity` 公钥至 `DevBox.spec.access.ssh.authorizedKeys`，并 SSA Apply 同名 `SSHRoute`（用户名沿用 `<ns>-<name>` 规范及超 32 字符 SHA-256 截断算法，确保与历史客户端 SSH 配置完全兼容）；
     - 当启用 HTTP 暴露且存在 Jupyter 或自定义端口时，SSA Apply 伴生 `HTTPRoute` / `GRPCRoute`（或 `Ingress`）；当端口被移除时主动清理不再需要的伴生路由。
3. **Lease 自愈器扩展（`internal/apiserver/reconciler/devbox_projection.go`）**：
   - 在已有 Lease 选主的后台自愈器中监听 `DevBox` 与 `sshgw-identity` Secret 变更事件，重入执行 `ProjectDevBoxAccess`：
     - 覆盖“集群晚于 `DevBox` 安装 `sshgw`”、“`sshgw-identity` 密钥轮换”、“管理员经原始资源接口修改 `DevBox` 规格”等全部异步场景。
4. **读取端实时地址合成（`internal/apiserver/handlers/devbox.go`）**：
   - 在 `GET / LIST` 响应组装阶段，从 `apiserver/cache` 无锁读取 `DevBox`、同名 `SSHRoute`、目标 `SSHGateway` 及伴生 HTTP 路由：
     - 校验 `SSHRoute` 的 `Accepted=True` 且 `ResolvedRefs=True` 后，结合 `SSHGateway.status.addresses[0]` 输出 `endpoints.ssh`（未启用网关时回退输出集群内 `<user>@<serviceName>.<ns>.svc:22`）；
     - 结合当前配置的 `--devbox-domain` 与 `--devbox-public-https-port` 实时合成 `endpoints.jupyter` 与 `endpoints.ports`，使未来切换集群域名或网关控制器无需触碰任何存量 `DevBox` 对象。
5. **Helm Umbrella Chart 联动（`charts/kubeport`）**：
   - 根据 `sshgw.enabled` 与全局网关配置自动向 `kp-apiserver` Deployment 注入上述 `--devbox-*` 参数，实现平台侧真正的开箱即用。

---

## 5. 分阶段执行步骤与验收标准

### 阶段一：`scclabs/devbox` 独立解耦重构与单测闭环

- 完成第 4.1 节全部源码、Chart 与文档修改；
- 执行标准生成与验证命令：
  ```bash
  make manifests
  make generate
  make lint-fix
  make test
  make helm-lint
  ```
- **验收标准**：`go.mod` 中不再包含 `scclabs/sshgw` 依赖；生成的 `config/rbac/role.yaml` 与 `charts/devbox/templates/clusterrole.yaml` 不再包含 `ingresses`、`sshroutes`、`sshgateways`；全部 Ginkgo/envtest 用例通过，且共享 `Service` 正确携带 `ssh`、`jupyter` 及自定义端口的 `appProtocol`。

### 阶段二：`scclabs/kubeport` 投射、自愈与地址聚合实现

- 升级 `kubeport` 中的 `scclabs/devbox` 依赖版本；
- 完成第 4.2 节的 `projection`、`reconciler`、`handlers` 与 `charts/kubeport` 改造并补齐 envtest 集成测试；
- **验收标准**：创建 `DevBox` 后，`kp-apiserver-projection` 自动写入网关公钥与带 `ownerReferences` 的 `SSHRoute` / `HTTPRoute`；移除用户某端口或关闭 SSH 时伴生路由同步收敛；`GET` 接口返回的 `endpoints` 与重构前格式保持兼容。

### 阶段三：双拓扑端到端回归验收与平滑迁移

1. **拓扑 A（纯净 K8s 集群独立安装 `charts/devbox`）**：
   - 集群不安装 `sshgw`、不安装 Ingress Controller；
   - 验证控制器零报错启动，`DevBox` 正常进入 `Running`，`<name>-hostkey`、`<name>-jupyter` 与 `Service/<name>` 就绪，通过 `kubectl port-forward svc/<name> 2222:22 8888:8888` 可正常 SSH 登录（含 VS Code Remote-SSH）及访问 JupyterLab。
2. **拓扑 B（`charts/kubeport` 开箱即用完整部署）**：
   - 验证通过 `kpctl` 创建开发机后自动获得外部 SSH 网关连接串与 HTTPS 子域名地址；
   - 验证 `Stopped` 停机后伴生 `SSHRoute` / `HTTPRoute` 保留，重新开机后连接串与 HostKey 完全不变；
   - 验证删除 `DevBox` 后，伴生路由随 Kubernetes GC 自动清理无残留。
3. **存量集群升级注意事项**：
   - 旧版 `devbox` 已创建的同名 `SSHRoute` 与 `Ingress` 本身带有指向 `DevBox` 的 `ownerReferences`，升级新版 `devbox` 不会误删存量路由；`kp-apiserver-projection` 首次自愈执行 SSA Apply 时会直接平滑接管同名对象。
   - 升级前需同步清理自动化脚本或测试用例中残留的 `spec.access.ssh.gatewayRef` 字段，避免 `--validate=strict` 严格模式校验报错。
