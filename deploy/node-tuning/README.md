# DevBox GPU 节点调优参考配置（30–100 GB 大模型镜像）

本目录提供与 `DevBox` 算子级镜像加速能力（`lastNodeName` 节点粘性亲和、`ImagePrewarm` 预热、两阶段零 GPU `--prepull` 以及 `devbox-commit` `zstd`/`zstd:chunked` 增量层压缩）配套的节点与集群参考配置。

## 快速检查清单

1. **为 `containerd` 挂载独立本地 NVMe（推荐 GPU 节点 ≥ 2 TB）**：
   - 将 `/var/lib/containerd` 挂载到独立 NVMe 卷，避免撑爆系统根盘并减少 Kubelet 镜像缓存抖动。
2. **Kubelet 镜像 GC 与并发拉取策略**（参见 [kubelet-image-gc.yaml](kubelet-image-gc.yaml)）：
   - `imageGCHighThresholdPercent: 85`
   - `imageGCLowThresholdPercent: 70`
   - `imageMinimumGCAge: 24h`
   - `serializeImagePulls: false` 搭配 `maxParallelImagePulls: 5`
3. **containerd 2.x + Spegel P2P 镜像分发**（参见 [containerd-config.toml](containerd-config.toml)、[spegel-values.yaml](spegel-values.yaml)）：
   - **必须配置 `discard_unpacked_layers = false`**，确保解包后的压缩层 blob 保留在本地，供 Spegel 通过集群内网向其他 GPU 节点分发。
   - 调高 `max_concurrent_downloads = 10`，避免 70+ 层的 CUDA/PyTorch 大镜像受限于默认 3 路并发排队。
   - Spegel 配置建议设置 `resolveLatestTag: false`（`DevBox` 会在创建 Pod 前将基础镜像锁定为不可变的 `@sha256:...` 摘要）。
4. **`kube-scheduler` `ImageLocality` 评分权重**：
   - 在 `KubeSchedulerConfiguration` 中提高 `ImageLocality` 插件权重（例如 `weight: 3` 或更高，与 `DevBox` 的 `weight: 80` `lastNodeName` 软亲和协同），优先调度到已缓存大型 CUDA 基础层的节点。
5. **基于 `zstd:chunked` 的 P2 按需懒加载拉取**（参见 [stargz-snapshotter-config.toml](stargz-snapshotter-config.toml)）：
   - 部署启用后台预取的 `stargz-snapshotter`（`devbox-commit --compression=zstd:chunked` 输出带 `zstd:chunked` TOC 表尾与 PyTorch/CUDA 热点文件优先排布的标准 OCI 增量层）。
   - 内核 Overlay 叠层深度始终满足 `2 <= FILESYSTEM_MAX_STACK_DEPTH`：
     - Snapshotter 基础层挂载（`fuse`/`erofs`，`s_stack_depth = 0`）→ containerd rootfs `overlay`（`s_stack_depth = 1`）→ `devbox-init` 持久化 `upper/` `overlay`（`s_stack_depth = 2`）。
