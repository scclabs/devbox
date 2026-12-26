# DevBox 大镜像加速与训推交付落地方案（精简统一版）

> **目标读者**：负责 `scclabs/devbox` 研发、算力节点运维与 AI 训推平台建设的工程师。  
> **代码基线**：`scclabs/devbox` `v0.15.0`（`a5894ac`，已具备 `ImagePrewarm`、`NodeImageIndex`、`--prepull-threshold`、`--registry-mirrors`、`devbox-commit --compression=zstd:chunked` 与 `deploy/node-tuning/` 参考配置）。  
> **核心策略**：**零 Harbor 转码中间件、零影子仓库、标准 OCI `zstd:chunked` 单一格式、P2P 统一采用 Spegel**。

---

## 1. 背景、目标与架构减法原则

### 1.1 要解决的两大核心场景

| 场景 | 典型画像 | 当前痛点 | 目标体验（SLA） |
| :--- | :--- | :--- | :--- |
| **场景 A：日常开发与 Harbor 代理公开大镜像** | 官方 PyTorch/CUDA 模板，或用户指定的外部公开镜像（如 `nvcr.io/nvidia/pytorch:*`，20~35 GB），已在 Harbor Proxy Cache 拉取过一次 | 节点弹性扩容或原节点满载被迫跨节点启动时，新节点需重新下载并单核解压巨型 `gzip` 层，耗时 2~5 分钟 | 官方模板任意节点 **2~4 秒**；Harbor 代理大镜像换新节点 **2~5 秒**（冷节点经 Spegel + `igzip` 降耗 60%+） |
| **场景 B：外部打包大镜像整备 → 训练 / 推理交付** | 从外部环境迁移/打包来的重型镜像（单层几十 GB `gzip`），在 DevBox 内编译算子、调依赖、冒烟验证后 `DevBoxCommit` 交付给下游 | ① 带卡冷拉浪费 GPU 额度；② 容器内 `chmod -R`/测试权重易致镜像翻倍膨胀；③ Commit 仅压缩增量层，底层老 `gzip` 拖慢下游推理扩容与百卡训练 | 整备期 **0 GPU 浪费**；推理新节点弹性扩容 **5~8 秒**；分布式训练 **分卡即起跑（< 5 秒）** |

### 1.2 核心减法原则（明确 Non-Goals）

为把系统复杂度、运维故障面与研发投入压到最低，本方案坚持**四不做**：

1. **不做 Harbor Webhook 异步转码集群**：Harbor 仅保留标准 Proxy Cache 与租户项目仓库，不引入外部转码守护服务。
2. **不做 `accel/*` 影子仓库与双 Digest 映射**：不拆分逻辑摘要与物理拉取摘要，`overlay-nri` 的 `.meta/base-image.json` 校验逻辑保持零侵入。
3. **不引入非标私有镜像格式**：全链路唯一加速格式为 **标准 OCI `zstd:chunked`**（100% 兼容普通 containerd / Docker / BuildKit），不引入 Nydus / OverlayBD。
4. **不引入 Dragonfly**：集群 P2P 镜像分发统一使用轻量的 **Spegel**（严格限定公共/代理仓库）；租户私有大镜像的多机并发训练分发由排队期定向 `ImagePrewarm` 承接。

### 1.3 总体架构全景

```mermaid
flowchart TB
    subgraph S1["场景 A：日常开发 / Harbor 代理公开大镜像"]
        Official["官方精选模板 (85%)\nCI 原生 zstd:chunked + 常驻 ImagePrewarm"]
        ProxyImg["Harbor 代理公开大镜像 (15%)\n首次拉取 igzip 提速 3x"]
        AutoPW["DevBox 控制器 (P1)\n自动 LRU ImagePrewarm + NodeImageIndex 缓存软亲和"]
        ProxyImg -->|"首次 Running 后自动触发"| AutoPW
    end

    subgraph S2["场景 B：外部打包大镜像整备 → 训练 / 推理"]
        Stage["进：0-GPU 整备 / 5Gi 无卡预拉\n修：外挂模型缓存卷 + Copy-Up 膨胀告警"]
        Commit["出：devbox-commit (P1)\n日常 10s 增量提交 / 发布档 --optimize-base 全层 zstd:chunked"]
        Stage --> Commit
    end

    subgraph Infra["算力节点统一基座 (P0 + P2)"]
        Base["P0：本地 NVMe + Kubelet 并发/GC + containerd 并发 + igzip"]
        Spegel["P2：Spegel P2P（仅公共 & 独立代理域名，零跨租户风险）"]
        Stargz["P2：stargz-snapshotter（TOC 秒级挂载 + background_fetch 落盘）"]
    end

    subgraph Downstream["下游交付"]
        Infer["在线推理新节点扩容\nstargz 懒加载 5~8s 拉起进程"]
        Train["分布式训练多机启动\n排队期定向 ImagePrewarm 限流铺底"]
    end

    Official --> Infra
    AutoPW --> Infra
    Commit -->|"全层 zstd:chunked"| Infer
    Commit -->|"私有镜像排队期预热"| Train
    Infra --> Infer
```

---

## 2. Phase 0（P0）：节点基座调优与平台规范（零代码改动，立即可落）

> **预计工期**：1~2 天（纯节点配置 + Helm 参数 + 模板整理）  
> **目标**：消除单核 `gzip` 解压瓶颈、解锁并发拉取、止住 GPU 空烧与测试权重误打进镜像、让 85% 官方模板实现全节点 2~4 秒启动。

### 2.1 算力节点统一配置

基于仓库现有 `deploy/node-tuning/`，通过节点初始化脚本或 DaemonSet / MachineConfig 统一落地以下 4 项配置：

#### 1. 本地 NVMe 承载 containerd 与 Kubelet GC / 并发解锁
- 将节点高速本地 NVMe（建议 ≥ 1~2 TB）挂载至 `/var/lib/containerd`。
- 将 `deploy/node-tuning/kubelet-image-gc.yaml` 合入节点 Kubelet 配置并重启 kubelet：
  ```yaml
  apiVersion: kubelet.config.k8s.io/v1beta1
  kind: KubeletConfiguration
  imageGCHighThresholdPercent: 85
  imageGCLowThresholdPercent: 70
  imageMinimumGCAge: 24h0m0s
  serializeImagePulls: false
  maxParallelImagePulls: 5
  ```

#### 2. containerd 2.x 并发下载与保留压缩层
将 `deploy/node-tuning/containerd-config.toml` 核心段落合入 `/etc/containerd/config.toml`（P0 阶段暂不开启 `snapshotter = "stargz"`，留到 P2 灰度）：
```toml
version = 3

[plugins."io.containerd.cri.v1.images"]
  # 提前开启，为 P2 Spegel P2P 保留压缩层 blob
  discard_unpacked_layers = false
  # 默认 3 提高至 10，打满 25G/100G 网卡与 NVMe
  max_concurrent_downloads = 10

[plugins."io.containerd.cri.v1.images".registry]
  config_path = "/etc/containerd/certs.d"
```

#### 3. 安装 Intel ISA-L `igzip` 硬件加速解压（传统 `gzip` 提速 3~4 倍）
containerd（1.7+ / 2.x）的 `archive/compression` 包会在启动及解压 `gzip` 层时自动探测 `PATH` 中的 `igzip` 可执行文件，无需额外修改 `config.toml`：

```bash
# Ubuntu / Debian 算力节点
apt-get update && apt-get install -y --no-install-recommends isal

# Rocky / Alma / RHEL 算力节点
dnf install -y isa-l

# 验证二进制在 containerd PATH 中可用，并重启 containerd 生效
which igzip && igzip --version
systemctl restart containerd
```

> **验收方式**：在冷节点 `crictl pull` 同一个 20 GB `gzip` 镜像对比前后解压阶段耗时，解压速率应从 ~150 MB/s 提升至 ~500~800 MB/s。

---

### 2.2 `devbox` 平台配置与模板规范

#### 1. 调低自动无卡预拉阈值（止住 GPU 空烧）
修改 `charts/devbox/values.yaml`（Helm 升级即生效）：
```yaml
prepull:
  # 由默认 20Gi 调低至 5Gi：任意 >=5Gi 大镜像在无本地缓存时先由 0-GPU prepull Pod 拉取
  threshold: "5Gi"
```

#### 2. 面向“镜像整备”的 `DevBoxTemplate` 防膨胀规范
在平台标准模板（及外部镜像整备模板）中默认配置两项护栏：
- **模型缓存外挂卷**：将常见模型权重缓存路径通过 `spec.volumes` 挂载到共享只读/读写模型 PVC 或 `emptyDir`，防止冒烟测试下载的权重落入 `upper/` 根盘被打包进镜像：
  ```yaml
  spec:
    volumes:
      - name: hf-cache
        mountPath: /root/.cache/huggingface
        emptyDir: {}            # 或指向集群共享模型 PVC（persistentVolumeClaim）
      - name: ms-cache
        mountPath: /root/.cache/modelscope
        emptyDir: {}
      - name: torch-cache
        mountPath: /root/.cache/torch/hub
        emptyDir: {}
  ```
- **推广两步整备工作流**：平台文档与控制台默认引导用户在“镜像整备”场景先选 **0-GPU（纯 CPU）** 规格完成依赖安装、脚本调整与 `TORCH_CUDA_ARCH_LIST` 离线编译；需要真卡验证时直接修改 `spec.resources` 加 1 卡重启，利用 `stickyNodeAffinity` 复用原节点缓存 2~3 秒拉起。

#### 3. 官方精选模板 CI 原生 `zstd:chunked` + 常驻 `ImagePrewarm`
- 平台官方收敛维护 5~8 个核心 `DevBoxTemplate`（共享同一底层 CUDA 镜像层，单节点 NVMe 总占用约 50~70 GB）。
- 官方模板构建流水线在打包推送时直接产出 `zstd:chunked` 格式（BuildKit `compression=zstd,force-compression=true` 或 `buildah --compression-format zstd:chunked`），提前为 P2 `stargz-snapshotter` 做好准备。
- 为每个官方模板配套一条常驻集群级 `ImagePrewarm`：
  ```yaml
  apiVersion: devbox.scclabs.dev/v1alpha1
  kind: ImagePrewarm
  metadata:
    name: official-pytorch-25-08
  spec:
    image: proxy-cr.example.com/official/pytorch:25.08-py3
    nodeSelector:
      node-pool: gpu
    tolerations:
      - key: nvidia.com/gpu
        operator: Exists
        effect: NoSchedule
    maxConcurrency: 10
    pinImage: true
  ```

---

## 3. Phase 1（P1）：`devbox` 控制器与 `devbox-commit` 轻量增强

> **预计工期**：4~6 人日  
> **目标**：① 跨节点重启自动命中已缓存节点；② Harbor 代理过的公开大镜像自动后台预热并受控 LRU 淘汰；③ `devbox-commit` 支持生产发布一键洗掉外部老 `gzip` 底座并产出全层 `zstd:chunked`。

### 3.1 `NodeImageIndex` 多节点缓存软亲和（零 CRD 变更、零 Pod 重建）

#### 现状与缺口
当前 `internal/controller/devbox_image_cache.go:420` 的 `nodeAffinityForBox(box)` 仅对单一节点注入软亲和：`status.prepulledNode`（weight `100`）或 `status.lastNodeName`（weight `80`）。当 `lastNodeName` 满载或新开发机首次启动时，即使集群内已有其他健康节点缓存了该镜像，调度器也完全不知道。

#### 实施方案
1. **在 `internal/controller/devbox_image_cache.go` 为 `NodeImageIndex` 新增查询方法**：
   ```go
   const (
       cachedNodeAffinityWeight    int32 = 40
       maxCachedNodeAffinityValues       = 16
   )

   // CachedEligibleNodes returns up to limit sorted Ready node names that match
   // selector/tolerations and already cache imageRef or imageDigest, excluding
   // excludeNode (already covered by a higher-weight affinity term).
   func (idx *NodeImageIndex) CachedEligibleNodes(
       imageRef, imageDigest, excludeNode string,
       selector map[string]string,
       tolerations []corev1.Toleration,
       limit int,
   ) []string
   ```
   - 复杂度：`O(nodes_with_image)`，直接复用现有 `imageLookupTokens` 与 `idx.byImage` 倒排索引。
   - 对命中节点名做字典序排序后截断前 `16` 个（控制 Pod Spec 体积）。
2. **扩展 `nodeAffinityForBox`（`internal/controller/devbox_pod.go:647` 调用点）**：
   - 将签名扩展为 `r.nodeAffinityForBox(box, info)`，形成三级软亲和梯度：
     - `box.Status.PrepulledNode` → `weight: 100`
     - `box.Status.LastNodeName`（且启用 `stickyNodeAffinity`）→ `weight: 80`
     - `r.NodeIndex.CachedEligibleNodes(...)`（排除上述节点）→ `weight: 40`
3. **升级安全性验证**：
   - `specHashWithConfig`（`internal/controller/devbox_lifecycle.go:648`）仅对用户声明的 `box.Spec.Scheduling.Affinity` 计算哈希，不纳入动态注入的缓存软亲和，因此**升级控制器绝不会触发任何存量运行中 DevBox Pod 重建**。

---

### 3.2 Harbor 代理大镜像自动 LRU `ImagePrewarm`（“拉过一次即热”）

#### 触发机制与安全护栏
当用户使用任意外部公开大镜像（经 `--registry-mirrors` 在 Harbor Proxy Cache 缓存过一次）并成功启动后，控制器自动接管其后台跨节点预热，同时通过严格限制避免磁盘膨胀与凭据越权：

1. **严格准入条件（必须同时满足）**：
   - 控制器开启开关 `--auto-prewarm-enabled=true`（默认 `false`，opt-in 平滑上线）；
   - DevBox Pod 已进入 `Running` / Ready（证明镜像可正常拉取且已写入 Harbor Proxy 缓存）；
   - **仅限公开镜像**：`len(box.Spec.ImagePullSecrets) == 0` 且未使用租户私有拉取凭据（杜绝跨租户预热私有镜像）；
   - **体积达标**：`info.TotalSizeBytes >= r.Config.AutoPrewarmMinSizeBytes`（默认 `5Gi`）；
   - **命中代理白名单（可选）**：当配置 `--auto-prewarm-mirror-only=true`（默认 `true`）时，仅对命中 `defaults.registryMirrors` 重写后的公共代理镜像触发，避免将低质量外部不可达地址扩散到全集群。
2. **对象命名与元数据**：
   - 集群级 `ImagePrewarm` 名称：`auto-<sha256(pullImageRef + "@" + digest)[:12]>`（确定性幂等，同一镜像不会重复创建）。
   - Labels：`devbox.scclabs.dev/managed-by: devbox`、`devbox.scclabs.dev/auto-prewarm: "true"`。
   - Annotations：`devbox.scclabs.dev/last-used-at: <RFC3339>`（每次有匹配 DevBox 启动时刷新，按最小更新间隔如 `1h` 节流，避免频繁写 API Server）。
   - Spec：
     - `image`: `pinnedImageRef(info.EffectivePullImageRef(), info.Digest)`
     - `nodeSelector` / `tolerations`: 来自控制器统一配置 `--auto-prewarm-node-selector` / `--auto-prewarm-tolerations`（例如定向预热 GPU 节点池）
     - `maxConcurrency`: 默认 `3`（后台低干扰拉取，配合 P2 Spegel P2P 从首台已拉取节点内网扩散）
     - `pinImage: false`（**严禁 Pin**，允许 Kubelet ImageGC 在磁盘压力下按 LRU 正常淘汰）
     - `ttlHoursAfterComplete`: 默认 `168`（7 天无人续期自动清理对象）
3. **LRU 上限控制**：
   - 新增 `--auto-prewarm-max-images`（默认 `15`，可按节点 NVMe 容量调整，15 个 × 25 GB ≈ 375 GB）。
   - 每次创建新的 `auto-*` `ImagePrewarm` 时，列出带 `devbox.scclabs.dev/auto-prewarm=true` 的对象；若超过上限，按 `last-used-at` 升序删除最久未使用的对象。
4. **新增 Helm Values（`charts/devbox/values.yaml`）**：
   ```yaml
   prewarm:
     namespace: ""
     auto:
       enabled: false
       mirrorOnly: true
       minSize: "5Gi"
       maxImages: 15
       maxConcurrency: 3
       ttlHoursAfterComplete: 168
       nodeSelector: {}
       tolerations: []
   ```

---

### 3.3 `devbox-commit` 出口洗底与防膨胀护栏

#### 现状与关键代码断层
检查当前代码可确认两处直接限制：
1. `internal/commit/pusher.go:548` 的 `checkLayerMedia` 在底座为 Docker Schema 2（`application/vnd.docker.distribution.manifest.v2+json`）时，直接拒绝追加 `zstd:chunked` 增量层；
2. `internal/commit/pusher.go:270` 仅将 `upper/` 增量打包为新层，底层从外部环境导入的 20~30 GB 老旧 `gzip` 基础层原封不动保留——导致下游推理新节点仍卡在解压老 `gzip` 底座。

#### 实施方案

##### 1. CRD 与 CLI 扩展（向后 100% 兼容）
- 在 `api/v1alpha1/devboxcommit_types.go` 的 `DevBoxCommitSpec` 增加可选字段：
  ```go
  // optimizeBaseLayers converts legacy gzip base layers (and upgrades Docker
  // Schema 2 manifests to OCI 1.0) into zstd:chunked when compression is
  // zstd:chunked, so downstream inference/training nodes can lazy-pull the
  // entire image without hitting legacy gzip bottlenecks. Defaults to false
  // for fast incremental commits.
  // +optional
  OptimizeBaseLayers bool `json:"optimizeBaseLayers,omitempty"`
  ```
  *(修改 `*_types.go` 后务必执行 `make manifests generate` 更新 CRD 与 deepcopy)*。
- `cmd/devbox-commit/main.go` 增加 `--optimize-base` 布尔 flag（默认 `false`），`cmd/kubectl-devbox/cmd_clone_commit.go` 增加 `--optimize-base` flag（设置时若未显式指定 `--compression`，自动设为 `zstd:chunked`）。

##### 2. 底座按需流式转换实现（`internal/commit/pusher.go` + `internal/commit/layer.go`）
当 `req.OptimizeBaseLayers == true` 且 `effectiveCompression == CompressionZstdChunked` 时：
1. **Manifest 升级**：若 `base.media == types.DockerManifestSchema2`，使用 `mutate.MediaType(img, types.OCIManifestSchema1)` 与 `mutate.ConfigMediaType(img, types.OCIConfigJSON)` 自动升级为标准 OCI 1.0 Manifest，解除 `checkLayerMedia` 限制。
2. **仅转换符合条件的旧层（零冗余计算）**：遍历 `base.image.Layers()`：
   - 若层本身已含 `estargz`/`zstd:chunked` TOC 注解，或非 `gzip`（如已为 `zstd`），或压缩体积 `< 64MiB`（小层不值得重压）：**保持原层不变**，推送时继续走同 Harbor Cross-Repo Blob Mount 零拷贝复用；
   - 若层为 `gzip` 且 `>= 64MiB`：流式解压 `layer.Uncompressed()`，直接复用 `internal/commit/layer.go` 的 `zstd:chunked` 构建管线（按 `isLandmarkFile` 排序文件并将启动热路径置于 `PrefetchLandmark` 之前）写入 `/scratch` 临时层并替换对应层。
3. **Commit Job 资源档位**：在 `internal/controller/devboxcommit_controller.go` 构建 Commit Job 时，当 `commit.Spec.OptimizeBaseLayers == true`，使用独立的可配置资源上限（Helm 新增 `commit.optimizeResources`，建议 `cpu: 4~8`、`memory: 4Gi`、`scratchSizeLimit: 128Gi`），保证 30 GB 外部底座在 1~2 分钟内完成一次洗底。

##### 3. 扩充 `isLandmarkFile` 推理/训练热点预取列表
修改 `internal/commit/scanner.go:633` 的 `isLandmarkFile(rel string)`，在现有 `sshd`、`conda/python`、`torch`、`libcudart/libcublas/libcudnn/libnccl` 基础上补充推理与训练核心包路径，确保新节点冷启动只需拉取几十 MB 即可拉起服务：
- `site-packages/` 或 `dist-packages/` 下的：`vllm/`、`sglang/`、`transformers/`、`triton/`、`flash_attn/`、`accelerate/`、`deepspeed/`、`safetensors/`、`tokenizers/`、`numpy/`；
- 动态库：`libcuda`、`libnvidia`、`libcusparse`、`libcurand`。

##### 4. 防 Copy-Up 膨胀 CLI 预警
- 保持 `DevBoxCommitSpec.CleanPackageCache` 默认 `true` 与控制器现有的 `>= 5GiB` 模型缓存告警（`devboxcommit_controller.go:1324`）。
- 在 `internal/commit/scanner.go` 扫描 `upper/` 时顺手统计 Top-5 一级/二级目录字节数写入 `LayerStats.TopDirs`；在 `kubectl devbox commit`（含 `--dry-run`）输出中，当 `upper/` 总增量 `>= 10GiB` 时打印 Top-5 目录并提示排查是否因 `chmod -R`/`chown -R` 触发了 `overlay-nri`（`metacopy=off`）的大目录 Copy-Up 翻倍。

---

## 4. Phase 2（P2）：Spegel P2P 分发 + `stargz-snapshotter` 懒加载 + 下游衔接

> **预计工期**：3~5 天（按节点池灰度上线）  
> **目标**：① 用 **Spegel** 打通公共及代理大镜像集群内网 P2P 分发；② 开启 `stargz-snapshotter` 让官方模板与 `--optimize-base` 产出的全层 `zstd:chunked` 镜像在新冷节点 3~8 秒启动；③ 补齐训练排队期预热与推理弹性扩容衔接。

### 4.1 Spegel P2P 部署与多租户安全隔离（唯一 P2P 组件）

#### 1. 核心安全边界（必读）
`deploy/node-tuning/spegel-values.yaml` 已明确警示：**Spegel 在节点间分发本地缓存层时不做租户鉴权，且 `spegel.registries` 是按 Registry Host（域名）粒度过滤，而非按 Harbor Project 路径过滤**。

因此必须遵守以下二选一拓扑，**绝不能将存放租户私有 `DevBoxCommit` 镜像的 Harbor 主域名直接放进 `spegel.registries`**：

| 拓扑选项 | 配置方式 | 适用场景与安全性 |
| :--- | :--- | :--- |
| **方案 1（推荐，最清晰）**：Harbor 公共代理独立只读域名 | 在 Ingress/LB 层为 Harbor 增加独立只读域名 `proxy-cr.example.com`（Ingress 规则仅放行 `/v2/proxy/*`、`/v2/official/*` 与 `/service/token`，其余路径返回 403）；<br>• `devbox` `defaults.registryMirrors` 指向 `proxy-cr.example.com/proxy/<upstream>`；<br>• `spegel.registries` 仅填 `https://proxy-cr.example.com`（及公网 `nvcr.io`/`docker.io`/`ghcr.io`）；<br>• 租户私有 Commit 镜像继续推拉主域名 `cr.example.com`，**完全排除在 Spegel 之外**。 | 100% 兼容 `devbox` 现有 `--registry-mirrors` 与 `docker-nri`；零跨租户泄露风险 |
| **方案 2**：containerd `certs.d` 透明代理 | DevBox 不改写 Pod 镜像名（保持 `nvcr.io/...`），通过节点 `/etc/containerd/certs.d/<upstream>/hosts.toml` 指向 Harbor Proxy；Spegel `registries` 仅列 `nvcr.io`/`docker.io`/`ghcr.io`，`appendMirrors: true` 自动把本地 Spegel 插在 Harbor 之前。 | 适用于集群已统一管理所有节点 `certs.d` 且不需要 `devbox` 侧做 Mirror 重写 |

#### 2. Spegel Helm 部署配置（基于 `deploy/node-tuning/spegel-values.yaml`）
```yaml
# spegel-prod-values.yaml
spegel:
  resolveLatestTag: false
  # 严格限定公共仓库与独立公共只读代理域名，严禁写入租户私有 Harbor 域名 cr.example.com！
  registries:
    - https://proxy-cr.example.com
    - https://nvcr.io
    - https://docker.io
    - https://ghcr.io
  mirrorResolveRetries: 3
  mirrorResolveTimeout: 20ms
  containerdSocket: /run/containerd/containerd.sock
  containerdNamespace: k8s.io
  containerdContentPath: /var/lib/containerd/io.containerd.content.v1.content
  containerdRegistryConfigPath: /etc/containerd/certs.d
  appendMirrors: true

resources:
  requests:
    cpu: 100m
    memory: 128Mi
  limits:
    cpu: 1000m
    memory: 512Mi
```

```bash
helm upgrade --install spegel oci://ghcr.io/spegel-org/helm-charts/spegel \
  --namespace spegel --create-namespace \
  -f spegel-prod-values.yaml
```

> **前置依赖**：P0 已在 containerd 配置 `discard_unpacked_layers = false` 与 `config_path = "/etc/containerd/certs.d"`，Spegel 安装后即可自动发现全集群节点已缓存的公共层并通过内网 25G/100G 网卡直接互拉，自动 LRU `ImagePrewarm` 的扩散速度和 Harbor 出口压力将同步优化一个量级。

---

### 4.2 算力与推理节点灰度启用 `stargz-snapshotter`

按节点池分批滚动（优先在**在线推理节点池**与**弹性扩容开发机节点池**启用；`stargz-snapshotter` 向下 100% 兼容普通 `gzip`/`zstd` 镜像）：

1. **安装并启动 `containerd-stargz-grpc` 服务**：
   - 部署 `deploy/node-tuning/stargz-snapshotter-config.toml` 至 `/etc/containerd-stargz-grpc/config.toml`（已开启 `prefetch.enable = true`、`background_fetch.enable = true`、`max_concurrency = 4`、`enable_keychain = true`）。
   - Linux 6.x 内核节点可开启 FUSE passthrough 降低小文件读开销。
   - 确认 systemd 服务运行并监听 `/run/containerd-stargz-grpc/containerd-stargz-grpc.sock`。
2. **启用 containerd `stargz` 代理插件**（取消 `deploy/node-tuning/containerd-config.toml` 中 P2 注释）：
   ```toml
   [plugins."io.containerd.cri.v1.images"]
     snapshotter = "stargz"

   [proxy_plugins]
     [proxy_plugins.stargz]
       type = "snapshot"
       address = "/run/containerd-stargz-grpc/containerd-stargz-grpc.sock"
   ```
   重启 containerd，验证 `ctr plugins ls | grep stargz` 状态为 `ok`。
3. **验证与 `overlay-nri` 协同无冲突**：
   - `stargz-snapshotter` 负责只读基础层按需挂载，随后 `overlay-nri` 正常叠加用户持久化 PVC `upper/`，容器在 **3~8 秒**内进入 Running；后台 `background_fetch` 在 15~25 秒内将剩余块拉满本地 NVMe，保证后续 `import torch` / 模型加载命中本地盘。

---

### 4.3 下游在线推理与分布式训练落地衔接

#### 1. 在线推理（vLLM / SGLang / Triton 弹性扩容）
- **出包**：用户在 DevBox 调试完成后执行生产交付 Commit：
  ```bash
  kubectl devbox commit my-devbox \
    --repo cr.example.com/team-a/vllm-custom \
    --tag v1.0.0 \
    --compression zstd:chunked \
    --optimize-base
  ```
- **上线**：推理 Deployment 直接引用该镜像，模型权重通过集群共享存储（Lustre / JuiceFS / CephFS / 对象存储流式直读）挂载，**不进镜像**。
- **效果**：流量激增扩容到全新推理节点时，`stargz-snapshotter` 仅拉取几 MB TOC + `PrefetchLandmark` 内的 Python/CUDA/vLLM 入口文件，**5~8 秒内拉起推理进程**。

#### 2. 分布式训练（多机并发启动，不引入 Dragonfly）
- **公共基础层**：由 Spegel P2P + 自动 LRU `ImagePrewarm` 覆盖。
- **租户私有 Commit 镜像**：在训练作业提交平台（或 Volcano / Kueue 队列前置 Hook）中，作业入队等待分卡期间自动创建一个定向 `ImagePrewarm`：
  ```yaml
  apiVersion: devbox.scclabs.dev/v1alpha1
  kind: ImagePrewarm
  metadata:
    name: train-job-20260410-prewarm
  spec:
    image: cr.example.com/team-a/train-custom:v2.1
    nodeSelector:
      node-pool: training-h100
    tolerations:
      - key: nvidia.com/gpu
        operator: Exists
        effect: NoSchedule
    imagePullSecrets:
      - name: team-a-pull
        namespace: team-a
    # 控制同时向 Harbor 拉取的节点数，保护 Harbor 带宽同时不阻塞分卡
    maxConcurrency: 15
    pinImage: false
    ttlHoursAfterComplete: 24
  ```
  `ImagePrewarm` 以 0-GPU Pod 在分卡前平滑将私有镜像铺满目标训练节点池，且 `ImagePrewarmReconciler` 原生支持跨命名空间临时镜像拉取凭据并在完成后自动清理（见 `internal/controller/imageprewarm_controller.go:519`）。

---

## 5. 实施排期、验收标准与回滚预案

### 5.1 分阶段落地 Checklist

| 阶段 | 任务项 | 涉及文件 / 组件 | 验收标准 |
| :--- | :--- | :--- | :--- |
| **P0** | 节点 NVMe、Kubelet GC/并发、containerd 并发与 `discard_unpacked_layers=false` | `deploy/node-tuning/kubelet-image-gc.yaml`<br>`deploy/node-tuning/containerd-config.toml` | `crictl info` 确认并发=10、`discard_unpacked_layers=false` |
| **P0** | 算力节点安装 `igzip`（`isal`/`isa-l`）并重启 containerd | 节点 OS 包 | 20 GB `gzip` 镜像冷解压耗时下降 ≥ 50% |
| **P0** | 调低 `prepull.threshold: "5Gi"`；发布外挂缓存卷的整备 `DevBoxTemplate`；配置官方模板常驻 `ImagePrewarm` | `charts/devbox/values.yaml`<br>`DevBoxTemplate` / `ImagePrewarm` YAML | 官方模板任意节点开机 ≤ 4s；≥ 5Gi 冷拉 GPU 实例必走 0-GPU prepull |
| **P1** | `NodeImageIndex.CachedEligibleNodes` + 三级软亲和（100/80/40） | `internal/controller/devbox_image_cache.go`<br>`internal/controller/devbox_pod.go` | 单元测试 + envtest 通过；滚动升级零存量 Pod 重建；跨节点启动命中已缓存节点 ≤ 5s |
| **P1** | Harbor 代理公开大镜像自动 LRU `ImagePrewarm`（opt-in） | `internal/controller/devbox_controller.go`<br>`internal/controller/config.go`<br>`cmd/main.go`、`charts/devbox/` | 公开大镜像首次 Running 后自动生成 `auto-*` `ImagePrewarm`；私有镜像绝不触发；超出 `maxImages` 正确按 LRU 淘汰 |
| **P1** | `DevBoxCommit` 增加 `optimizeBaseLayers`（OCI 升级 + 老 `gzip` 重压 `zstd:chunked`）+ 扩充 `isLandmarkFile` + CLI Copy-Up 告警 | `api/v1alpha1/devboxcommit_types.go`<br>`internal/commit/{pusher,layer,scanner}.go`<br>`internal/controller/devboxcommit_controller.go`<br>`cmd/{devbox-commit,kubectl-devbox}/` | `make manifests generate fmt vet test lint helm-lint` 全绿；Docker Schema 2 + `gzip` 外部镜像可产出全层 OCI `zstd:chunked` |
| **P2** | 部署 Harbor 公共只读代理域名 + **Spegel** P2P DaemonSet | `deploy/node-tuning/spegel-values.yaml`<br>Harbor Ingress | Spegel metrics 显示跨节点命中；验证 `cr.example.com` 私有镜像绝不走 Spegel（安全审计通过） |
| **P2** | 推理/弹性节点池灰度启用 `stargz-snapshotter` + 接入训练排队期定向 `ImagePrewarm` | `deploy/node-tuning/stargz-snapshotter-config.toml`<br>`deploy/node-tuning/containerd-config.toml` | 全新冷节点拉起 25 GB `zstd:chunked` 推理/开发机镜像 ≤ 8s；`import torch` / vLLM 启动无超时抖动 |

### 5.2 核心监控指标

- **DevBox 启动与缓存命中**（现有 Prometheus 指标，见 `internal/controller/devbox_metrics.go`）：
  - `devbox_image_prewarm_nodes{name,state}`：监控官方模板、自动 LRU 与训练排队期 `ImagePrewarm` 的 `warmed` / `in_progress` / `failed` 节点数；
  - `DevBox.status.imageCacheState` 分布（`CacheHit` vs `P2PPulling` vs `ColdPulling`），目标推进后 `CacheHit` 占比 ≥ 90%。
- **P2 节点层指标**：
  - Spegel：`spegel_mirror_requests_total`（命中率与 P2P 流量占比）；
  - `stargz-snapshotter`：开启 `emit_metric = true` 监控 TOC 挂载耗时、按需 HTTP Range 延迟与 `background_fetch` 完成耗时。

### 5.3 分阶段一键回滚预案

所有改动均设计为**向前兼容、可独立灰度、秒级回滚**：

- **P0 回滚**：卸载 `isal` 或恢复 `prepull.threshold: "20Gi"`，对运行中 Pod 无任何影响。
- **P1 回滚**：
  - 关闭 `prewarm.auto.enabled: false`，手工删除 `kubectl delete imageprewarm -l devbox.scclabs.dev/auto-prewarm=true` 即可停止自动预热；
  - 缓存节点软亲和与 `optimizeBaseLayers` 均为增量向后兼容特性，不改变既有 `specHash` 与默认增量 Commit 路径。
- **P2 回滚**：
  - Spegel 故障直接 `helm uninstall spegel -n spegel`，containerd 自动回退直连 Harbor Proxy；
  - `stargz-snapshotter` 异常时将单节点 `/etc/containerd/config.toml` 切回默认 `snapshotter = "overlayfs"` 并重启 containerd——因为全链路产出的是 **100% 标准 OCI `zstd:chunked` 镜像**，回退后所有官方模板与 Commit 镜像无需重新构建即可正常拉取运行。
