# 开发机内置 Docker 镜像代理实施方案（`docker-nri` 对齐 `devbox` `defaults.registryMirrors`）

> **目标读者**：负责实施与评审 `scclabs/docker-nri` 与 `scclabs/devbox` 的研发与平台运维工程师。  
> **代码基线**：
> - `scclabs/devbox`：`v0.13.0`（`2590b80`，已实现 `defaults.registryMirrors` / `--registry-mirrors`）
> - `scclabs/docker-nri`：`main`（Docker `27.5.1`，已实现 `daemon.registryMirrors: []string`、`registryCerts`、`daemon.httpProxy`/`httpsProxy`、`jailDockerdMountNS`）

---

## 1. 背景、目标与跨仓职责边界

### 1.1 问题背景

`scclabs/devbox` 在 `v0.13.0`（`#113`）已支持 `defaults.registryMirrors`（`<upstreamHost>: <mirrorPrefix>`，例如将 `docker.io`、`nvcr.io`、`ghcr.io`、`quay.io` 透明映射至内网 Harbor Proxy Cache `cr.example.com/proxy/<upstream>`），覆盖了开发机基础镜像解析、Pod / Prepull / `ImagePrewarm` 拉取以及 `DevBoxCommit` 基础层读取。

但当开发机启用内置 Docker（`spec.docker.enabled: true`，由宿主机 `scclabs/docker-nri` 提供）时，存在以下缺口：

1. **宿主机 containerd 配置不覆盖内置 `dockerd`**：无论临时模式（`containerd-snapshotter: true`）还是持久化块盘模式（`overlay2`），Moby `dockerd` 均使用自身 registry 客户端，不会读取宿主机 `/etc/containerd/certs.d/*/hosts.toml`。
2. **`docker-nri` 现有 `daemon.registryMirrors: []string` 能力不足**：
   - `daemon.json` 的原生 `registry-mirrors` **仅作用于 `docker.io`**，无法代理 `nvcr.io`、`ghcr.io`、`quay.io`、`registry.k8s.io` 等多上游仓库；
   - 不支持 Harbor Proxy Cache 的**路径前缀模式**（如 `cr.example.com/proxy/docker.io`）；当前 `discoverHostDockerMirrors` 直接把 `hosts.toml` 中的 `[host."https://cr.example.com/v2/proxy/docker.io"]` 写入 `daemon.json` `registry-mirrors`，反而会导致 `dockerd` 拼接出 `/v2/proxy/docker.io/v2/...` 失败；
   - 不覆盖内嵌 BuildKit（Docker 27.5.1 默认 `docker build` / `docker buildx build`）对多上游镜像与 `# syntax=docker/dockerfile:1` 前端的拉取。
3. **跨仓配置割裂**：`devbox` 用 map 格式（`defaults.registryMirrors`），而 `docker-nri` 仅接受 URL 数组且能力不对等；同时 `devbox` 侧在私有 CA 镜像解析、内部代理主机白名单与部署文档方面存在少量需协同补齐之处。

### 1.2 核心目标

- **配置 1:1 对齐**：`scclabs/docker-nri` 的 `daemon.registryMirrors` 支持与 `scclabs/devbox` 完全一致的 `<upstreamHost>: <mirrorPrefix>` 映射格式（同时 100% 向后兼容旧版 `[]string` 数组格式）。
- **全命令透明生效**：在临时（`containerd-snapshotter`）与持久化（`overlay2`）两种模式下，透明覆盖 `docker pull`、`docker run`、`docker compose`、`docker build`（classic + BuildKit）、`docker buildx build`，包括 digest 钉扎拉取（`image@sha256:...`）与 BuildKit syntax frontend。
- **不污染本地镜像名**：容器内 `docker images`、RepoTags、RepoDigests 保持原始逻辑镜像名（如 `nvcr.io/nvidia/pytorch:25.08-py3`），容器内脚本与 Compose 文件零改动。
- **兼容离线/弱网与私有镜像**：匿名公网拉取**零公网依赖**（直接走内网代理）；用户执行 `docker login` 拉取上游私有镜像或执行 `docker push` 时**自动绕过公共代理直连真实上游**（与 `devbox` 的 `hasUpstreamPullAuth` 语义完全一致）。
- **零信任安全不变量**：不降低 `docker-nri` 既有隔离边界，所有出向连接严格留在工作负载 Pod 的 Network Namespace 内（100% 遵守 `devbox` 租户 `NetworkPolicy`），零落盘私钥，零 `docker-nri` DaemonSet 内存放大。

### 1.3 跨仓职责边界与 Non-Goals

| 仓库 | 职责范围 | 明确非目标（Non-Goals） |
| --- | --- | --- |
| **`scclabs/docker-nri`**（主落点） | 解析/校验 `daemon.registryMirrors`（map + legacy slice）；修复宿主机 `hosts.toml` 自动发现；新增每 Pod 轻量 `--mirror-proxy` 透明 OCI v2 代理；Helm Chart 渲染与文档测试 | 不新增租户可控的 `docker.nri.scclabs.dev/*` 镜像代理 Pod 注解；不把代理流量导向 `kube-system` NetNS |
| **`scclabs/devbox`**（协同配合） | `RegistryResolver` 接入私有 CA；`EffectiveAllowedInternalRegistries()` 自动识别明确内部 Mirror 主机；启动期 NetworkPolicy 健检告警；同步 `docs/deployment.md` 与 `docs/operations.md` | **不修改 `DevBox`/`DevBoxTemplate` CRD**；**不新增 Pod 注解透传**（避免变更代理触发全量运行中 DevBox Pod 重建）；不改动 `devbox-init` 与 `nri-admission-policy.yaml` |

---

## 2. 技术方案选型与总体架构

### 2.1 方案对比

| 方案 | 支持多上游 (`nvcr.io`/`ghcr.io`) | 支持 Harbor 路径前缀 | 支持 `docker build`/`buildx` (BuildKit) | 保持本地原 tag & digest | 遵守 Pod `NetworkPolicy` | 结论 |
| --- | :---: | :---: | :---: | :---: | :---: | --- |
| A. 宿主机 `/etc/containerd/certs.d` | ❌ (`dockerd` 不读) | ❌ | ❌ | — | — | 不可行 |
| B. 仅 `daemon.json` `registry-mirrors` | ❌ (仅 `docker.io`) | ❌ (双 `/v2/` 报错) | 仅 `docker.io` 无前缀 | ✅ | ✅ | 仅保留作 legacy 兼容 |
| C. `PodProxy` 改写 `/images/create` + re-tag | ✅ | ✅ | ❌ (无法改写 BuildKit `/grpc` 与 syntax frontend) | ❌ (digest 拉取与并发易脏) | ✅ | 存在致命缺口 |
| **D. 每 Pod 轻量 `--mirror-proxy`（选择性 TLS 终止 + OCI v2 路径重写）** | **✅** | **✅** | **✅（`overlay2` + `containerd-snapshotter` + BuildKit 全覆盖）** | **✅（100% 原名与原 digest）** | **✅（运行于 Pod NetNS）** | **采用** |

### 2.2 总体架构图

```mermaid
flowchart TB
    subgraph TenantPod["DevBox Pod (Pod NetNS, PSA baseline)"]
        CLI["docker / compose / buildx CLI"]
    end

    subgraph DaemonSet["docker-nri DaemonSet (kube-system)"]
        PodProxy["PodProxy (docker.sock)\n白名单 / 配额 / 审计 / 绑定隔离"]
    end

    subgraph PodCgroup["<podCgroup>/docker-daemon (Pod NetNS + 硬化只读 MountNS + 私有 /etc overlay)"]
        Dockerd["per-Pod dockerd (Moby 27.5.1)\noverlay2 / containerd-snapshotter / BuildKit\nHTTPS_PROXY=http://docker-nri:<tok>@127.0.0.1:<P>\n/etc/docker/certs.d/<upstream>/ca.crt (临时CA)"]
        MirrorProxy["docker-nri --mirror-proxy (Pdeathsig=SIGTERM)\n监听 127.0.0.1:<P> (校验 Proxy-Auth)\nGOMEMLIMIT=16MiB, 零落盘私钥"]
    end

    subgraph Network["经 Pod veth 出网（受 <devbox>-netpol 管控）"]
        Harbor["内网 Harbor Proxy Cache\nhttps://cr.example.com/v2/proxy/<upstream>/...\n(信任 /etc/docker/certs.d/<mirrorHost>/ca.crt)"]
        Upstream["真实上游 Registry\nhttps://nvcr.io / ghcr.io / registry-1.docker.io\n(仅信任系统根 CA)"]
        OtherReg["非代理仓库 / 企业出网代理\n(盲 TCP CONNECT 透传，零 TLS 终止)"]
    end

    CLI -->|"unix:///run/devbox-docker/docker.sock"| PodProxy
    PodProxy -->|"unix://daemon.sock"| Dockerd
    Dockerd -->|"HTTP/HTTPS CONNECT (127.0.0.1:<P>)"| MirrorProxy
    MirrorProxy -->|"命中镜像表 + 匿名 pull\n(OCI v2 Bearer 鉴权 + 路径前缀重写)"| Harbor
    MirrorProxy -->|"带上游登录凭据 / push / 可选 fallback"| Upstream
    MirrorProxy -->|"未命中镜像表的 Host\n(纯 TCP CONNECT 隧道 + 级联 policy.ProxyEnv)"| OtherReg
```

### 2.3 为什么将 `--mirror-proxy` 作为 `dockerd` 的同 cgroup 轻量伴生子进程（而非放在 DaemonSet 进程内）

1. **内存与多租户隔离**：`docker-nri` DaemonSet 的容器内存上限为 `256Mi`、`GOMEMLIMIT=64MiB`（见 `charts/docker-nri/templates/daemonset.yaml:44,54`）。若将单节点 50 个 Pod 的多 GB 层流转发塞进 DaemonSet 进程，极易触发 DaemonSet OOM。将 `--mirror-proxy` 放进 `<podCgroup>/docker-daemon`（设 `GOMEMLIMIT=16MiB`），流量内存完全计入对应 Pod 配额，且在空闲休眠（idle-stop）时随 `dockerd` 自动退出释放。
2. **原生遵守 Pod DNS、`/etc/hosts` 与 `NetworkPolicy`**：`docker-nri` 采用 `CGO_ENABLED=0` 静态编译，纯 Go DNS 解析器读取进程自身的 `/etc/resolv.conf` 与 `/etc/hosts` 并从进程当前 NetNS 发包。`--mirror-proxy` 由 `--spawn-daemon` 在完成 Pod NetNS 切换、`/etc` overlay（含 Pod `/etc/resolv.conf`、`/etc/hosts`、`PodExtraHosts`、staged `certs.d`）及 `jailDockerdMountNS` **之后**拉起，天然 100% 遵守 Pod 网络策略与域名解析，绝无 `kube-system` 越权 SSRF 风险。
3. **DaemonSet 滚动升级零中断**：`docker-nri` 重启时保留运行中的 `dockerd` 进程。`--mirror-proxy` 与 `dockerd` 同生共死（`Pdeathsig: SIGTERM` + `pidfd` 父进程退出监控），不受 DaemonSet 滚动升级影响；且 `entry.state.DockerdPID` 仍指向真实 `dockerd`，既有 Watchdog、idle-stop、`Synchronize` 恢复逻辑无需改动。
4. **零开销降级**：当集群未配置 map 形态 `daemon.registryMirrors` 时，完全不启动 `--mirror-proxy`，保持 100% 既有执行路径。

---

## 3. 跨仓配置契约（对齐 `devbox` `defaults.registryMirrors`）

### 3.1 Helm Values 与 `config.json` 配置形态

**推荐格式（与 `devbox` `defaults.registryMirrors` 1:1 相同）**：

```yaml
# docker-nri-values.yaml
daemon:
  # Map 形态（推荐，与 devbox defaults.registryMirrors 完全对齐）
  registryMirrors:
    docker.io: cr.example.com/proxy/docker.io
    nvcr.io: cr.example.com/proxy/nvcr.io
    ghcr.io: cr.example.com/proxy/ghcr.io
    quay.io: cr.example.com/proxy/quay.io
    registry.k8s.io: cr.example.com/proxy/k8s
  # 匿名 pull 命中代理但代理返回网络错误 / 5xx / 404 时，是否回退直连真实上游
  # 公网弱网环境建议 true；纯离线环境建议 false（快速失败，不卡上游超时）
  registryMirrorFallback: true
  # 可选：当内网 Harbor Proxy Cache 项目不开放匿名拉取时，引用 kube-system 中已存在的
  # kubernetes.io/dockerconfigjson Secret 供代理后端向 Harbor 换取 Bearer Token
  registryMirrorAuthSecret: ""

# 若 cr.example.com 使用私有 CA，继续复用现有 registryCerts 配置（无需重复配置）
registryCerts:
  cr.example.com:
    ca.crt: |
      -----BEGIN CERTIFICATE-----
      ...
      -----END CERTIFICATE-----
```

**向后兼容（旧版 v0.4 数组形态）**：

```yaml
daemon:
  registryMirrors:
    - https://mirror.example.com
```
- 数组形态保持既有语义：仅作为标准 Docker Hub mirror URL 写入 `daemon.json` `"registry-mirrors"`，不启动 `--mirror-proxy`。

### 3.2 归一化与校验规则（严格对齐 `devbox` `internal/controller/registry_mirror.go`）

| 校验项 | 规则 | 说明 |
| --- | --- | --- |
| Source Host（key） | 去除首尾空白、转小写、去末尾 `.`；禁止空值、`://`、`/`、`*`、空白与控制字符 | `docker.io`、`index.docker.io`、`registry-1.docker.io` 统一归一化为 `docker.io`；若重复映射不同目标则启动报错 |
| Mirror Target（value） | 默认禁止明文 `http://`（仅允许省略协议或 `https://`，去协议头与末尾 `/`）；禁止空值、嵌入 `://`、`..`、`?#@*`、空白与控制字符；每段路径须满足合法 OCI repository 字符集 | 例外：若 target host 显式列在 `daemon.insecureRegistries` 中，允许显式 `http://` 前缀（否则一律按 `https://` 访问，与 `devbox` Fail-Closed 策略一致） |
| 禁止自环与回环 | 拒绝 `normalizeHost(mirrorHost) == normalizedSourceHost`；拒绝 `localhost`、`*.localhost`、回环 IP（`127.0.0.0/8`、`::1`）与未指定 IP（`0.0.0.0`、`::`） | 防止 `--mirror-proxy` 连接自身形成死循环或访问 Pod 回环服务 |
| 路径重写规则 | `<upstream>/<repo>` → `<mirrorPrefix>/<repo>`；当 upstream 为 `docker.io` 且 `<repo>` 不含 `/` 时自动补 `library/` | 与 `devbox` `RewriteMirrorImage` 产物完全一致，例如 `ubuntu:24.04` → `cr.example.com/proxy/docker.io/library/ubuntu:24.04`（OCI 路径 `/v2/proxy/docker.io/library/ubuntu/manifests/24.04`） |

---

## 4. `scclabs/docker-nri` 详细实施方案

### 4.1 配置模型、校验与 `daemon.json` 生成

#### 4.1.1 新增 `internal/nri/registry_mirror.go`
实现核心数据结构与纯函数（无外部依赖，保持 `docker-nri` 零新增第三方依赖）：

```go
// RegistryMirrorsConfig decodes either a v0.4 []string Docker Hub mirror URL list
// or a map[string]string upstream-host -> mirror-prefix map aligned with devbox.
type RegistryMirrorsConfig struct {
    LegacyURLs []string
    ByHost     map[string]string // canonical upstream host -> normalized target ("host[:port][/prefix]")
    // InsecureHTTP records canonical upstream hosts whose target explicitly used http://
    // (only permitted when mirror host is present in daemon.insecureRegistries).
    InsecureHTTP map[string]bool `json:"-"`
}
```

需要实现的关键方法：
1. `UnmarshalJSON` / `MarshalJSON`：
   - 首个非空白字节为 `[` → 解码为 `[]string`（`LegacyURLs`）；
   - 首个非空白字节为 `{` → 解码为 `map[string]string`（保留原始值待 `Validate` 归一化）；
   - `null` → 零值；其他类型返回明确错误。
   - `MarshalJSON`：若 `len(ByHost) > 0` 按有序 map 输出 JSON object，否则输出 `LegacyURLs` JSON array（确保写入 `/run/docker-nri/<podKey>/private/policy.json` 后可无损恢复，兼容升级期存量 `policy.json`）。
2. `NormalizeAndValidate(insecureRegistries []string) (map[string]MirrorTarget, error)`：
   - `MirrorTarget{Scheme string, Host string, PathPrefix string}`（`Scheme` 默认 `"https"`，`PathPrefix` 已去首尾 `/`）。
   - 执行 3.2 节全部校验规则；将 `docker.io` / `index.docker.io` / `registry-1.docker.io` 统一归一化到 `"docker.io"` 并检测冲突键。
3. `HasHostMirrors() bool`：返回 `len(c.ByHost) > 0`。
4. `InterceptHosts(targets map[string]MirrorTarget) map[string]MirrorTarget`：
   - 构造运行期按 TLS SNI / CONNECT host 查表的映射；当存在 `"docker.io"` 时，同时注册 `"registry-1.docker.io"` 与 `"docker.io"`（**不拦截 `index.docker.io` 以外的 `auth.docker.io`**，避免干扰直连登录/token 交换）。
5. `ParseOCIV2PullPath(urlPath string) (repo, kind, ref string, ok bool)`：
   - 严格解析 `/v2/<repo>/manifests/<ref>` 与 `/v2/<repo>/blobs/<digest>`；拒绝包含 `..`、空段、控制字符或非 `manifests`/`blobs` 的路径。
   - 构建重写后路径：`BuildMirrorOCIV2Path(target MirrorTarget, upstreamHost, repo, kind, ref string) string`（对 `docker.io` 单段 repo 补 `library/`）。

#### 4.1.2 更新 `internal/nri/runtime_config.go`
- 修改 `RuntimeDaemonConfig`（约 L142-162）：
  - `RegistryMirrors RegistryMirrorsConfig`（替代原 `[]string`）
  - 新增 `RegistryMirrorFallback *bool`（`json:"registryMirrorFallback,omitempty"`）
  - 新增 `RegistryMirrorAuthFile string`（`json:"registryMirrorAuthFile,omitempty"`）
- 在 `DefaultRuntimeConfig()` 中设置 `RegistryMirrorFallback: boolPtr(true)`，并新增辅助方法 `EffectiveRegistryMirrorFallback() bool`。
- 在 `Validate()`（约 L383-392）中：
  - 对 `LegacyURLs` 保留原 URL 校验；
  - 对 `ByHost` 调用 `NormalizeAndValidate(c.Daemon.InsecureRegistries)`，并将归一化后的 `ByHost` 写回；
  - 若 `RegistryMirrorAuthFile != ""`，校验无控制字符且为绝对路径。

#### 4.1.3 更新 `internal/nri/daemon_config.go` 与 `internal/nri/daemon_linux.go`
- **`BuildDockerDaemonConfig`（`daemon_config.go:99-144`）**：
  - 若 `tmpl != nil && tmpl.RegistryMirrors.HasHostMirrors()`：
    - 当 `ByHost` 中包含 `"docker.io"` 时，**不将任何 `docker.io` mirror 写入 `daemon.json` 的 `"registry-mirrors"`**（确保 `dockerd` 发往 `registry-1.docker.io` 并由 `--mirror-proxy` 统一处理，避免双层重写或路径错误）；
    - 若 `ByHost` 未包含 `"docker.io"`，仅合并过滤后的合法无路径宿主机 `discoveredMirrors`。
  - 若为 legacy `LegacyURLs`，保持既有 `mergeUniqueStrings(tmpl.RegistryMirrors.LegacyURLs, discoveredMirrors)` 行为不变。
- **修复 `discoverHostDockerMirrors`（`daemon_linux.go:741-783`）**：
  - 在 `resolveReachableMirrors` 中过滤掉带非根路径（如 `u.Path != "" && u.Path != "/"`，典型如 Harbor `https://cr.example.com/v2/proxy/docker.io`）的 URL，防止其错误写入原生 `daemon.json` `registry-mirrors` 导致 `/v2/proxy/.../v2/...` 404。
- **更新 `Policy`（`config.go:631`）**：
  - `Policy.Daemon` 指针直接复用更新后的 `RuntimeDaemonConfig`，`policy.json` 自动携带新字段；同时兼容升级前已存在的旧 `policy.json`（数组形态无缝反序列化）。

---

### 4.2 Per-Pod `--mirror-proxy` 核心实现

#### 4.2.1 新增 `internal/nri/mirror_proxy.go`

##### A. 临时内存 CA 与按需签发叶子证书
- 每次 `--spawn-daemon` 启动且 `HasHostMirrors()` 时，在内存中生成一把 **ECDSA P-256 临时 CA**（有效期 10 年，避免长生命周期开发机证书过期；**私钥永不落盘**）。
- 证书签发器 `mirrorCertAuthority` 仅对白名单 `interceptHosts` 中的主机动态签发叶子证书（带内存缓存 + `sync.RWMutex`），包含精确 `DNSNames: []string{host}`，**拒绝为白名单外的任意域名签发证书**。
- 在 `RunSpawnDaemon` 挂载 `/etc` overlay 之前，仅将**公钥 PEM (`ca.crt`)** 追加写入：
  - `etcUpper/docker/certs.d/<upstream-host>/ca.crt`（每个配置的上游 host）；
  - 若配置了 `docker.io`，同时写入 `docker.io/ca.crt`、`registry-1.docker.io/ca.crt`、`index.docker.io/ca.crt`。
- **关键安全约束**：绝不写入 `/etc/ssl/certs/ca-certificates.crt` 全局信任库，绝不暴露至开发机容器根文件系统；目标镜像仓库（如 `cr.example.com`）仍仅信任 `StageRegistryCerts` 暂存的真实管理员证书与系统根 CA。

##### B. 代理入口与 `Proxy-Authorization` 防探测
- `--mirror-proxy` 仅监听 Pod NetNS 内的 `127.0.0.1:0`（随机临时端口，零端口冲突）。
- 每个请求（`CONNECT` 与普通 HTTP）首行以 `subtle.ConstantTimeCompare` 校验 `Proxy-Authorization: Basic base64("docker-nri:<32-byte-hex-token>")`：
  - 失败立即返回 `407 Proxy Authentication Required` 并关闭连接；
  - `<token>` 仅存在于 `--mirror-proxy` 内存与 `dockerd` 进程环境变量（容器内 PIDNS 不可见 `dockerd` 进程及 `/proc/<dockerdPid>/environ`），阻断同 Pod 租户进程访问或探测该代理端口。
- 对 `CONNECT <host>:<port>` 请求：
  - **未命中 `interceptHosts` 或端口非 `443`**：执行**纯 TCP 盲隧道**（通过 `upstreamDialer`，自动级联原始 `policy.ProxyEnv` 中的 `HTTPS_PROXY`/`NO_PROXY`），不解密 TLS，零感知透传 `docker push`、`docker login`、私有仓库、OAuth token 服务器等流量。
  - **命中 `interceptHosts` 且端口为 `443`**：回 `200 Connection Established`，在劫持的 `net.Conn` 上用 `tls.Server(conn, &tls.Config{GetCertificate: ..., NextProtos: []string{"http/1.1"}})` 终止 TLS，并通过单连接 `net.Listener` 交给内部 OCI HTTP Handler 处理。

##### C. OCI Distribution v2 协议状态机与鉴权路由

```mermaid
sequenceDiagram
    participant D as dockerd / BuildKit
    participant M as --mirror-proxy (Pod NetNS)
    participant H as Harbor Proxy Cache (cr.example.com)
    participant U as Real Upstream (nvcr.io / ghcr.io)

    D->>M: CONNECT nvcr.io:443 (Proxy-Auth: token)
    M-->>D: 200 Established + TLS (leaf cert for nvcr.io)
    D->>M: GET /v2/
    M-->>D: 401 WWW-Authenticate: Bearer realm="https://nvcr.io/_docker_nri_mirror/token",service="docker-nri-mirror"

    alt 场景 1: 匿名公网拉取 (无 Authorization 且 scope 仅含 pull)
        D->>M: GET /_docker_nri_mirror/token?scope=repository:nvidia/pytorch:pull
        M-->>D: 200 {"token": "<local-HMAC-mirror-token>"} (零公网请求)
        D->>M: GET /v2/nvidia/pytorch/manifests/25.08-py3 (Bearer local-mirror-token)
        M->>H: GET /v2/proxy/nvcr.io/nvidia/pytorch/manifests/25.08-py3 (自动完成 Harbor Bearer 鉴权)
        H-->>M: 200 Manifest (+ Docker-Content-Digest)
        M-->>D: 200 Manifest (流式透传)
        D->>M: GET /v2/nvidia/pytorch/blobs/sha256:...
        M->>H: GET /v2/proxy/nvcr.io/nvidia/pytorch/blobs/sha256:... (302/307 跨域去 Auth 头)
        H-->>M: 200 Blob Stream
        M-->>D: 200 Blob Stream (io.CopyBuffer 32KiB 零内存积压)
    else 场景 2: 私有拉取 (docker login) 或 docker push (带 Authorization 或 scope 含 push)
        D->>M: GET /_docker_nri_mirror/token?scope=... (Authorization: Basic ...)
        M->>U: 探测真实上游 /v2/ -> 向真实 realm 换取上游 Token
        U-->>M: 200 {"token": "<real-upstream-token>"}
        M-->>D: 200 {"token": "<opaque-upstream-ref>"}
        D->>M: GET/POST/PUT /v2/... (Bearer opaque-upstream-ref)
        M->>U: 还原真实上游 Token 直连 https://ghcr.io/v2/...
        U-->>M: 响应
        M-->>D: 原样透传
    end
```

实现细节与边界处理：
1. **本地 Token 设计**：
   - `mirror` 模式 Token：使用进程启动时生成的随机 32 字节密钥签发 `m.<base64url(json)>.<hmac-sha256>`（含 `host`、`exp`），无状态校验，不占内存。
   - `upstream` 模式 Token：仅在内存中维护有界 TTL Map（上限 256 条、按 `expires_in` 或最长 10 分钟过期），key 为随机 `u.<32-hex>`，value 为真实上游 Token（或 Basic 凭据句柄，绝不落盘、绝不打日志）。
2. **Harbor / Mirror 后端 Bearer Token 交换**：
   - 仅使用针对 `mirrorTarget.Host` 构造的 `mirrorClient`（加载系统根 CA + `/etc/docker/certs.d/<mirrorHost>/*.crt`，绝不加载临时 CA）。
   - 遇到 `401 WWW-Authenticate: Bearer realm="...",service="...",scope="..."`：
     - **SSRF 与凭据防泄校验**：校验 `realm` 必须为 `https://`（除非 `mirrorTarget.Scheme == "http"`），且 `realm` 不可指向 loopback/link-local/IMDS；仅当 `realm` 与 `mirrorTarget.Host` 同主机（或同根域且在配置的 `mirrorAuthFile` 匹配该主机）时才附带 `mirrorAuthFile` 中的 Basic/IdentityToken 凭据。
     - 换取的 Mirror Bearer Token 按 `(mirrorHost, scope)` 缓存（有界 LRU 256 条，提前 15s 刷新）。
   - **Blob 302/307 重定向去认证头**：`mirrorClient.CheckRedirect` 在重定向跨 host（例如 Harbor 重定向至对象存储 S3/MinIO/OSS 预签名 URL）时必须**剥离 `Authorization` 请求头**，防止 Token 外泄或引发对象存储 400 报错。
3. **镜像策略纵深校验**：
   - 若 `Policy` 配置了 `AllowedRegistries` / `BlockedRegistries`，在 `/_docker_nri_mirror/token` 与 `/v2/<repo>/(manifests|blobs)/...` 中先以**原始逻辑仓库名**（`canonicalHost + "/" + repo`）执行 `CheckRegistryAllowed`，拒绝返回 `403 Forbidden`。
4. **失败回退（`registryMirrorFallback`）**：
   - 仅针对 `mode == "mirror"` 的匿名 `GET`/`HEAD` 请求：当 Mirror 返回网络错误、`5xx`、`404` 或 `401`（非配置错误导致的缺镜像）时：
     - 若 `registryMirrorFallback == true`：打印单条 `slog.Warn`（不含敏感头），自动向真实上游 `https://<upstreamHost>` 获取匿名 Bearer Token 并将该次请求回退直连上游（connect timeout 10s）。
     - 若 `registryMirrorFallback == false`：立即向 `dockerd` 返回清晰错误信息（如 `docker-nri mirror <mirrorHost> failed (status=503); upstream fallback disabled`），不在离线环境挂起。
5. **写入与非拉取路径一律直连上游**：
   - 凡 `POST`、`PUT`、`PATCH`、`DELETE` 或非 `/v2/<repo>/(manifests|blobs)/...` 路径（如 `/v2/<repo>/blobs/uploads/`、`/v2/_catalog`、`/v1/`），一律直连真实上游 `https://<upstreamHost>`，绝不发往 Pull-Through Mirror。
6. **对 `docker.io` / `docker login` 的特殊兼容**：
   - `docker login`（默认 Docker Hub）会请求 `https://index.docker.io/v1/` 或 `https://registry-1.docker.io/v2/`：
     - `index.docker.io` 不在 `interceptHosts` 中，走纯 TCP `CONNECT` 透传；
     - `registry-1.docker.io` 收到带 `Authorization` 的 `/_docker_nri_mirror/token`（`scope` 为空或带 `account`）时直连真实 `https://registry-1.docker.io/v2/` 验证并返回真实状态码。

#### 4.2.2 新增 `internal/nri/mirror_proxy_linux.go` 与改造 `daemon_linux.go` / `cmd/docker-nri/main.go`

1. **`cmd/docker-nri/main.go`**：
   - 新增内部模式参数 `--mirror-proxy`（仅由 `--spawn-daemon` 内部拉起，文档标注请勿手工调用），调用 `nri.RunMirrorProxy()`。
   - 设置轻量 Go 运行时限额：`GOMEMLIMIT=16MiB`、`GOGC=50`。
2. **`internal/nri/daemon_linux.go`（`RunSpawnDaemon` 启动时序改造）**：
   - **Step A（`setns("/proc/1/ns/mnt")` 之前）**：若 `policy.Daemon.RegistryMirrorAuthFile != ""`，从 DaemonSet 容器挂载点读取 `.dockerconfigjson` 字节到内存（上限 `1 MiB`），绝不落盘到宿主机。
   - **Step B（挂载 `/etc` overlay 之前）**：若 `policy.Daemon.RegistryMirrors.HasHostMirrors()`：
     - 调用 `NormalizeAndValidate` 得到 `mirrorMap`；
     - 生成内存临时 CA，将 CA 公钥追加至 `etcUpper/docker/certs.d/<upstream-host>/ca.crt`（`docker.io` 同时写 `docker.io`、`registry-1.docker.io`、`index.docker.io`）。
   - **Step C（写 `daemon.json` 与 `jailDockerdMountNS` 之后、`unix.Exec(dockerdBin)` 之前）**：
     - 创建两对匿名管道 `cfgPipeR/W`（传配置 JSON，含 CA 私钥、32 字节随机 `proxyToken`、归一化 `mirrorMap`、可选 `mirrorAuthJSON`、原始 `policy.ProxyEnv`、`fallback`、`allowed/blockedRegistries`、`parentPID`、`parentStartTicks`）与 `readyPipeR/W`（回传绑定端口）；
     - 启动子进程 `exec.Command(filepath.Join(hostOptDir, "bin", "docker-nri"), "--mirror-proxy")`：
       - `ExtraFiles: []*os.File{cfgPipeR, readyPipeW}`（fd 3、fd 4）；
       - `Stderr: os.Stderr`（复用 `dockerd.log`，自动受 `dockerdLogMaxBytes` 轮转保护）；
       - `SysProcAttr: &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}`（确保 `dockerd` 退出/被杀时内核立即向 `--mirror-proxy` 发送 `SIGTERM`）；
       - 环境变量仅传 `GOMEMLIMIT=16MiB`、`GOGC=50` 及必要的 `TZ`；
     - 父进程向 `cfgPipeW` 写入配置后立即关闭并清零内存字节切片，等待 `readyPipeR` 在 5s 内返回 `<port>\n`（超时则 kill 子进程并返回启动失败，Fail-Closed）；
     - 构造 `dockerd` 环境变量（`buildDockerdEnv`）：
       - 覆盖注入 `HTTP_PROXY=http://docker-nri:<proxyToken>@127.0.0.1:<port>`、`HTTPS_PROXY=http://docker-nri:<proxyToken>@127.0.0.1:<port>`（含小写变体）及 `NO_PROXY=localhost,127.0.0.1,::1`（原始 `policy.ProxyEnv` 已交给 `--mirror-proxy` 级联执行，防止 Pod 内 `NO_PROXY` 意外绕过 `--mirror-proxy`）；
     - 调用 `closeExtraFDsOnExec()` 后执行 `unix.Exec(dockerdBin, ...)`。
3. **`internal/nri/mirror_proxy_linux.go`（父进程存活双保险）**：
   - 除了 `Pdeathsig: syscall.SIGTERM`，启动后用 `WatchProcessExit(parentPID, parentStartTicks, cancel)`（复用 `docker-nri` 现有 `pidfd` 机制）监控 `dockerd` 退出，并响应 `SIGTERM`/`SIGINT` 优雅关闭 listener（2s 超时），确保空闲休眠或 Pod 销毁时零孤儿进程残留。

---

### 4.3 `scclabs/docker-nri` Helm Chart 与文档变更清单

| 文件路径（`scclabs/docker-nri`） | 变更内容 |
| --- | --- |
| `charts/docker-nri/values.yaml` | 将 `daemon.registryMirrors` 注释与默认示例升级为 map 形态（`{}`，注释示例与 `devbox` 对齐，并注明向后兼容旧版 list）；新增 `daemon.registryMirrorFallback: true` 与 `daemon.registryMirrorAuthSecret: ""` |
| `charts/docker-nri/templates/configmap.yaml` | 兼容渲染 `daemon.registryMirrors`（`kindIs "map"` 渲染对象、`kindIs "slice"` 渲染数组、空值默认 `{}`）；写入 `registryMirrorFallback`；当 `daemon.registryMirrorAuthSecret` 非空时写入 `registryMirrorAuthFile: "/etc/docker-nri/mirror-auth/.dockerconfigjson"` |
| `charts/docker-nri/templates/daemonset.yaml` | 当 `daemon.registryMirrorAuthSecret` 非空时，只读挂载对应 Secret 到 `/etc/docker-nri/mirror-auth`（`0400`，`optional: false`） |
| `docs/configuration.md` | 更新 `daemon.registryMirrors`（map 与 legacy list 语义）、`daemon.registryMirrorFallback`、`daemon.registryMirrorAuthSecret` 说明与 Harbor Proxy Cache 完整示例 |
| `docs/architecture.md` | 补充 `--mirror-proxy` 伴生进程生命周期、Pod NetNS / 硬化 MountNS 继承关系与 `/etc/docker/certs.d` 临时 CA 作用域说明 |
| `docs/security.md` | 补充 `--mirror-proxy` 信任边界（`Proxy-Authorization`、零落盘私钥、受限 CA 作用域、私有镜像与 `push` 凭据直连上游、SSRF 与重定向去认证头） |

### 4.4 `scclabs/docker-nri` 单元测试与回归测试清单

1. **`internal/nri/registry_mirror_test.go`**：
   - `RegistryMirrorsConfig` JSON 双向编解码：legacy `[]string`、新 map 形态、`null`、非法类型报错；
   - 归一化与校验：`docker.io`/`index.docker.io`/`registry-1.docker.io` 归一、重复冲突拒绝、`http://` 默认拒绝与 `insecureRegistries` 放行、自环拒绝、回环拒绝、非法路径字符拒绝；
   - OCI v2 路径重写：`docker.io` 单段 `ubuntu` 补 `library/ubuntu`、`nvcr.io/nvidia/pytorch` 带前缀重写、digest/tag 保留、含 `..` 路径拒绝。
2. **`internal/nri/mirror_proxy_test.go`**（基于 `httptest.NewTLSServer` 全链路无特权单测）：
   - 未携带或错误 `Proxy-Authorization` 返回 `407`；
   - 匿名公网 pull（`nvcr.io`、`docker.io`、`ghcr.io`）完整命中模拟 Harbor Proxy Cache（含 401 Bearer Token 换取 + 302 跨域重定向去 `Authorization` 头），且**上游模拟服务器收到 0 次请求**（验证离线可用）；
   - 带 `Authorization`（模拟 `docker login`）的私有镜像 pull 与带 `push` scope / `POST`/`PUT` 的请求 **100% 绕过 Harbor 直连真实上游**，且 Harbor 收到 0 次请求、零用户凭据外泄；
   - `registryMirrorFallback: true` 时模拟 Harbor 503/404 自动回退匿名上游；`false` 时快速返回明确错误不触达上游；
   - 非代理主机 `CONNECT` 走纯 TCP 盲透传（证书保持原服务器证书，无 TLS 终止），且验证级联 `upstreamProxyEnv`（`HTTPS_PROXY` + `NO_PROXY`）；
   - `AllowedRegistries` / `BlockedRegistries` 纵深校验按原始逻辑仓库名生效；
   - 临时 CA 证书签发器拒绝为非白名单域名签发证书。
3. **`internal/nri/runtime_config_test.go` & `daemon_linux_test.go`**：
   - `BuildDockerDaemonConfig` 在 map 含 `docker.io` 时不输出 `daemon.json` `registry-mirrors`；不含 `docker.io` 时正确过滤带路径的 `hosts.toml` 条目；
   - 旧版 `policy.json`（含 `registryMirrors: [...]`）滚动升级兼容反序列化；
   - `helm template` 多场景渲染校验（空配置、map 配置、legacy list 配置、开启 `registryMirrorAuthSecret`）。

---

## 5. `scclabs/devbox` 协同改造实施方案

`scclabs/devbox` 保持 CRD 与 NRI 注解契约不变，需完成以下 **4 项精准配合改动**：

### 5.1 控制面 `RegistryResolver` 支持私有 CA（消除自签 CA Harbor 场景下的静默回退）

- **现状问题**：当前 `--commit-registry-ca-file`（Helm `commit.registryCAConfigMap`）仅传入 `commitauth.NewTokenExchanger` 与 `devbox-commit` Job，未接入控制面镜像解析器 [devbox_image.go:203](/Users/wutz/.t3/worktrees/devbox/t3-343b42b4-b780f0111eb1c179/internal/controller/devbox_image.go:203)（`safeRegistryTransportFor`）。当集群 Harbor Proxy Cache 使用私有 CA（与 `docker-nri` `registryCerts` 相同场景）时，`devbox` 解析 `defaults.registryMirrors` 重写后的镜像会因 `x509: unknown authority` 失败并静默回退至公网上游（离线环境直接启动失败）。
- **改造点**：
  1. [internal/controller/devbox_image.go](/Users/wutz/.t3/worktrees/devbox/t3-343b42b4-b780f0111eb1c179/internal/controller/devbox_image.go)：
     - `RegistryResolver` 新增 `CAFile string`；
     - `safeRegistryTransportFor(allowedInternalHosts []string, caFile string)` 在 `caFile != ""` 时加载 PEM CA（复用 `commitauth.LoadCAPEM` 或 `x509.SystemCertPool` 追加，以 `caFile + mtime/size` 纳入 transport cacheKey 以支持 ConfigMap 热轮换），通过 `netutil.SafeTransportOptions.TLSClientConfig` 注入；
     - `resolveWithOptions` 增加 `caFile` 参数并在返回错误时不吞掉私有 CA 文件损坏错误。
  2. [internal/controller/devbox_controller.go](/Users/wutz/.t3/worktrees/devbox/t3-343b42b4-b780f0111eb1c179/internal/controller/devbox_controller.go) 与 [internal/controller/imageprewarm_controller.go](/Users/wutz/.t3/worktrees/devbox/t3-343b42b4-b780f0111eb1c179/internal/controller/imageprewarm_controller.go)：
     - 统一传入 `r.Config.CommitRegistryCAFile`。
  3. [internal/controller/registry_mirror_test.go](/Users/wutz/.t3/worktrees/devbox/t3-343b42b4-b780f0111eb1c179/internal/controller/registry_mirror_test.go)：
     - 补充使用自签 CA `httptest.NewTLSServer` 的 `RegistryResolver` 镜像解析单测。

### 5.2 `EffectiveAllowedInternalRegistries()` 自动纳入 `RegistryMirrors` 中明确的集群内部主机

- **现状问题**：[internal/controller/config.go:640](/Users/wutz/.t3/worktrees/devbox/t3-343b42b4-b780f0111eb1c179/internal/controller/config.go:640) 会自动放行 `InitImage` / `CommitImage` 中明确的内部主机（`*.svc`、`*.cluster.local`、私网 IP 字面量），但未检查 `RegistryMirrors`。若管理员配置 `docker.io: harbor.harbor.svc/proxy/docker.io` 而漏配 `defaults.allowedInternalRegistries`，控制面 `SafeRoundTripper` 会拦截该镜像代理请求。
- **改造点**：
  1. [internal/controller/config.go](/Users/wutz/.t3/worktrees/devbox/t3-343b42b4-b780f0111eb1c179/internal/controller/config.go)：
     - 在 `EffectiveAllowedInternalRegistries()` 中遍历 `c.RegistryMirrors` 的 target host，对满足 `isUnambiguousInternalRegistryHost(h)` 的条目自动 `addHost(h)`；
     - 对公网形态域名（如 `cr.example.com` 解析为 RFC1918 私网 IP），仍保持**必须显式配置在 `defaults.allowedInternalRegistries`**（不放宽 SSRF 策略）。
  2. [internal/controller/registry_mirror_test.go](/Users/wutz/.t3/worktrees/devbox/t3-343b42b4-b780f0111eb1c179/internal/controller/registry_mirror_test.go)：
     - 补充单测：验证 `*.svc` / 私网 IP mirror target 自动放行，公网 FQDN mirror target 不自动放行。

### 5.3 启动期协同健检告警（非阻断）

- **改造点**：[cmd/main.go](/Users/wutz/.t3/worktrees/devbox/t3-343b42b4-b780f0111eb1c179/cmd/main.go) 在管理器启动日志处增加一条 `Warn` 检测：
  - 当 `cfg.EnableDocker && cfg.EnableTenantNetworkPolicy && len(cfg.RegistryMirrors) > 0` 且 `len(cfg.TenantNetPolAllowedInternalCIDRs) == 0 && len(cfg.TenantNetPolAllowedEgressNamespaces) == 0` 时，输出结构化提示日志（提醒运维确保租户 `NetworkPolicy` 已放行内网镜像代理，否则开发机内 `docker-nri` 拉取内网代理将被拦截）。

### 5.4 `devbox` 部署文档与运维排障文档同步

1. **[docs/deployment.md](/Users/wutz/.t3/worktrees/devbox/t3-343b42b4-b780f0111eb1c179/docs/deployment.md)**：
   - Helm values 表补齐 `networkPolicy.tenant.allowedEgressNamespaces` 说明；
   - Manager 参数表补齐 `--registry-mirrors` 与 `--tenant-netpol-allowed-egress-namespaces` 说明；
   - 在“生产环境部署示例”中将 `docker-nri-values.yaml` 与 `devbox-values.yaml` 同步对齐，示例片段如下：

```yaml
# docker-nri-values.yaml（与下方 devbox-values.yaml defaults.registryMirrors 保持一致）
daemon:
  registryMirrors:
    docker.io: cr.example.com/proxy/docker.io
    nvcr.io: cr.example.com/proxy/nvcr.io
    ghcr.io: cr.example.com/proxy/ghcr.io
    quay.io: cr.example.com/proxy/quay.io
  registryMirrorFallback: true
# 如 cr.example.com 使用私有 CA，取消注释：
# registryCerts:
#   cr.example.com:
#     ca.crt: |
#       -----BEGIN CERTIFICATE-----
#       ...
#       -----END CERTIFICATE-----
```

```yaml
# devbox-values.yaml（关键协同段落）
defaults:
  allowedInternalRegistries:
    - cr.example.com
    - cr.example.com:7443
  registryMirrors:
    docker.io: cr.example.com/proxy/docker.io
    nvcr.io: cr.example.com/proxy/nvcr.io
    ghcr.io: cr.example.com/proxy/ghcr.io
    quay.io: cr.example.com/proxy/quay.io
commit:
  # 与同 Harbor 代理项目前缀联动，触发 DevBoxCommit 零拷贝 cross-repo blob mount
  tokenExchangePublicPrefixes:
    - proxy/
  # 如 cr.example.com 使用私有 CA，配置控制器命名空间内的 CA ConfigMap（同步用于镜像解析与 Commit）
  # registryCAConfigMap: harbor-ca
networkPolicy:
  tenant:
    enabled: true
    # docker-nri 的 dockerd / --mirror-proxy 共享 DevBox Pod NetNS，
    # 访问内网 Harbor Proxy Cache 须同时通过 CIDR（VIP/VPC）和/或命名空间（Cilium 集群内 Pod）放行
    allowedInternalCIDRs:
      - 10.96.0.100/32
    allowedEgressNamespaces:
      - harbor
      - ingress-nginx
```

2. **[docs/operations.md](/Users/wutz/.t3/worktrees/devbox/t3-343b42b4-b780f0111eb1c179/docs/operations.md)**：
   - 在“常见问题排查”新增条目：**开发机内 `docker pull` / `docker build` 未命中内网镜像代理、超时或报证书错误**，给出排查顺序：
     1. 核对 `kube-system` ConfigMap `docker-nri-config` 中的 `daemon.registryMirrors` 与 `devbox` 的 `defaults.registryMirrors` 是否一致；
     2. 在开发机内查看 `/run/devbox-docker/status.json` 的 `lastLogTail` 或节点 `/run/docker-nri/<podKey>/private/dockerd.log`；
     3. 若报 `x509: certificate signed by unknown authority`，核对 `docker-nri` `registryCerts.<mirrorHost>.ca.crt`；
     4. 若开启 `networkPolicy.tenant.enabled: true` 且访问内网 Harbor 超时，核对 `networkPolicy.tenant.allowedInternalCIDRs` / `allowedEgressNamespaces`；
     5. 确认容器内 `~/.docker/config.json` 是否对目标上游仓库存在登录凭据（存在时按设计自动绕过公共代理直连上游）。

---

## 6. 分阶段实施与验证验收清单

### 6.1 实施与发版顺序

1. **Phase 1：`scclabs/docker-nri`**
   - 实现 `registry_mirror.go`、`mirror_proxy.go`、`mirror_proxy_linux.go` 及 `runtime_config.go`/`daemon_config.go`/`daemon_linux.go`/`main.go` 改造；
   - 更新 `charts/docker-nri/` 与 `docs/`；
   - 通过全量校验：
     ```bash
     go test -race ./...
     golangci-lint run
     helm lint charts/docker-nri
     ```
   - 构建多架构镜像与 Helm Chart 预发版本。
2. **Phase 2：`scclabs/devbox`**
   - 完成 5.1–5.4 节改造（不涉及 CRD 变更，仍按 `AGENTS.md` 红线执行全量提交前校验）：
     ```bash
     make manifests generate fmt vet
     make test
     make lint
     make helm-lint
     ```
3. **Phase 3：开发集群 `bz1-dev1` 联合灰度和验收**
   - 先升级 `kube-system/docker-nri`（单节点或小批节点灰度验证现有运行中 DevBox 零中断），配置与 `devbox` 一致的 `daemon.registryMirrors`；
   - 再升级 `devbox-system/devbox`（补齐 `networkPolicy.tenant.allowedInternalCIDRs`/`allowedEgressNamespaces` 与私有 CA 配置）；
   - 执行 6.2 节端到端验收矩阵，全部通过后正式发版。

### 6.2 端到端验收矩阵（`bz1-dev1` 实测必过项）

| 编号 | 验收场景 | 验证方法 | 预期结果 |
| :---: | --- | --- | --- |
| **E2E-01** | 多上游公网拉取（临时模式） | 无 `dataDisk` DevBox 内执行 `docker pull alpine:3.21`、`docker pull nvcr.io/nvidia/cuda:12.6.0-base-ubuntu22.04`、`docker pull ghcr.io/...` | Harbor Proxy Cache 日志记录命中请求；`docker images` 保留原始仓库名与 tag，无 `cr.example.com/proxy/...` 污染 |
| **E2E-02** | 多上游公网拉取（持久化 `overlay2` 模式） | 启用 `spec.docker.dataDisk` 的 DevBox 执行相同多上游 `docker pull` + digest 拉取（`alpine@sha256:...`） | 命中 Harbor Proxy Cache；RepoDigest 保持原上游摘要；关机重调度后镜像仍可用 |
| **E2E-03** | BuildKit `docker build` / `buildx` | 构建多阶段 `Dockerfile`（含 `# syntax=docker/dockerfile:1`、`FROM nvcr.io/...`、`COPY --from=ghcr.io/...`） | 全部基础镜像与 syntax frontend 均命中 Harbor Proxy Cache，构建成功 |
| **E2E-04** | 私有镜像 `docker login` 绕过 & `docker push` | 在容器内 `docker login ghcr.io` 拉取私有镜像并向目标仓库 `docker push` | 自动绕过公共代理直连真实上游；Harbor 访问日志无私有拉取/推送记录，无凭据外泄 |
| **E2E-05** | 租户 `NetworkPolicy` 边界验证 | 开启 `networkPolicy.tenant.enabled: true`：先不放行 Harbor CIDR/NS 测失败，放行后测成功；同时在容器内直连 `127.0.0.1:<mirrorPort>`（无 token） | 未放行时按策略拦截，放行后拉取成功；无 token 直连 `--mirror-proxy` 返回 `407`；无法经代理探测 `kube-system`/IMDS/K8s API |
| **E2E-06** | 私有 CA 端到端闭环 | 使用自签 CA 的 Harbor Proxy Cache，分别在 `docker-nri` 配 `registryCerts`、在 `devbox` 配 `commit.registryCAConfigMap` | `devbox` 控制面镜像解析、Pod 拉取、`DevBoxCommit` 及内层 `docker pull`/`build` 全部 TLS 校验通过 |
| **E2E-07** | Idle-Stop、懒启动与 DaemonSet 滚动升级 | (1) 等待 `idleTimeout` 后检查节点 `ps` 确认 `dockerd` 与 `--mirror-proxy` 均退出，再执行 `docker pull` 唤醒；(2) 活跃拉取期间滚动重启 `docker-nri` DaemonSet | 零孤儿 `--mirror-proxy` 进程；唤醒后代理无缝重建；DaemonSet 滚动升级不中断已运行 `dockerd` 的镜像拉取 |
| **E2E-08** | 旧版 `[]string` 向后兼容 | `docker-nri` 使用旧版 `daemon.registryMirrors: ["https://mirror.example.com"]` 启动 | 正常写入 `daemon.json` `registry-mirrors`，不启动 `--mirror-proxy`，存量用户零破坏性升级 |


---

## 11. 落地实施与集群实测补充加固

在真实集群（`bz1-dev1`，Ubuntu 22.04 / containerd 2.0.5 / Moby `dockerd` 27.5.1 / Harbor 2.13.1 / Cilium CNI）全量端到端验证中发现并固化了以下三项关键细节：

1. **X.509 Name Constraints + `dockerd` 专属 `SSL_CERT_FILE`**：
   - Moby 27.5.1 的 `overlay2` 对官方 `docker.io`（`registry-1.docker.io`）会跳过 `/etc/docker/certs.d`，而 `containerd-snapshotter` 的 Bearer Authorizer 请求 `realm` 时同样读取 `x509.SystemCertPool()`。
   - 因此临时 CA 嵌入关键 RFC 5280 **X.509 Name Constraints**（`PermittedDNSDomainsCritical=true`，密码学层面严格限定仅对 `daemon.registryMirrors` 白名单上游域名有效，且在无 IP 目标时通过 `ExcludedIPRanges` 禁止全部 IPv4/IPv6），并合并宿主机系统根证书与该受限 CA 写入 `dockerd` 私有 `/etc/docker/mirror-ca-bundle.crt`，仅通过 `SSL_CERT_FILE` 注入 `dockerd` 自身进程（工作负载容器与 `--mirror-proxy` 均不继承）。
2. **BuildKit 回环 Capability-Secret 令牌端点**：
   - 内嵌 BuildKit 的 Bearer token authorizer 在请求 `WWW-Authenticate` 返回的 `realm` URL 时不走 `HTTPS_PROXY`。
   - `--mirror-proxy` 在内存中生成 256-bit 随机 `tokenPathSecret`，仅在已认证 TLS 隧道内返回 `realm="http://127.0.0.1:<port>/_docker_nri_mirror/<secret>/<upstreamHost>/token"`；直接回环探测缺失或不匹配该 secret 时经恒定时间比对返回 `407`。由此 `overlay2`、`containerd-snapshotter` 与内嵌 BuildKit 均可零外网依赖、0.1ms 完成本地令牌交换。
3. **Harbor Proxy Cache 冷缓存 0 字节响应重试**：
   - Harbor 2.13.1 在冷缓存首次拉取尚未缓存的镜像层时，偶发对 `GET /v2/proxy/.../blobs/<digest>` 返回 `HTTP 200 Content-Length: 0`，导致 `containerd-snapshotter` 报 `unexpected EOF`。
   - `--mirror-proxy` 对非空摘要（`digest != sha256:e3b0c442...`）的 `GET` 0 字节（含 `Content-Length: 0` 与 chunked 0 字节 EOF）响应执行最多 3 次短退避重试（`500ms / 1s / 2s`），并在重试仍失败时按 `registryMirrorFallback` 语义回退上游或返回 `502`。
