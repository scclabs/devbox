# DevBox

面向机器学习平台的 Kubernetes 交互式开发机 Operator（API Group：`devbox.scclabs.dev/v1alpha1`，目标版本 `0.8.2`）。

DevBox 通过宿主机无状态 NRI 插件 [`scclabs/overlay-nri`](https://github.com/scclabs/overlay-nri) 在容器 `pivot_root` 与 `RuntimeDefault` Seccomp 前完成 OverlayFS 持久化叠层组装，结合无特权 `devbox-init`（内置 SSH/SFTP、CPU 线程收敛、防误杀闲置探针与 OOM/满盘自诊断）、可选 Pod 级平级容器沙箱 [`scclabs/docker-nri`](https://github.com/scclabs/docker-nri)（在 PSA `baseline` 下提供原生 `docker` / `buildx` / `compose` 与 `--gpus`）、可选资源视图虚拟化 [`scclabs/resview-nri`](https://github.com/scclabs/resview-nri)（使 `free` / `lscpu` / `iostat` 仅展示本 Pod 配额与归属块盘）与流式增量镜像构建 `devbox-commit`，实现**关机/抢占后全系统盘保留、跨节点自由调度**以及**无需 `containerd.sock` 的非特权 OCI 镜像固化**。

## 核心组件与 CRD

| 镜像 | 构建来源 | 职责 |
| --- | --- | --- |
| `ghcr.io/scclabs/devbox` | `cmd/main.go` | 控制器管理器（四个 Reconciler + 可选准入 Webhook） |
| `ghcr.io/scclabs/devbox-init` | `cmd/devbox-init` | 注入开发机 Pod 的无特权静态二进制：Fail-Closed 校验、PID 1 监管、内置 SSH/SFTP、`--sync`、`--check-idle` |
| `ghcr.io/scclabs/devbox-commit` | `cmd/devbox-commit` | 非特权 Commit Job 中扫描 `upper/` 或 `disk.img`，流式推送 OCI 增量层 |

| CRD | Scope | 简称 | 用途 |
| --- | --- | --- | --- |
| `DevBox` | Namespaced | `dbox` | 一台持久化交互式开发机（支持开关机、闲置回收、抢占恢复与计量台账） |
| `DevBoxCommit` | Namespaced | `dcommit` | 一次不可变的镜像固化任务（离线直读或 CSI 快照在线提交） |
| `DevBoxOperation` | Namespaced | `dboxop` | 一次不可变的运维操作（`Restart` / `ResetRootDisk` / `Rebase` / `RestoreRootDisk`） |
| `ImagePrewarm` | Cluster | `ipw` | 集群级 0-GPU 镜像预热与哨兵固定 |

## 快速开始

确保集群满足前置条件（K8s ≥ 1.28、节点部署 `scclabs/overlay-nri`、`ReadWriteOnce` 块存储 StorageClass）：

```bash
helm upgrade --install devbox oci://ghcr.io/scclabs/charts/devbox \
  --version 0.8.2 \
  --namespace devbox-system --create-namespace \
  --set defaults.rootDiskStorageClass=block-nvme
```

创建第一台 DevBox：

```yaml
apiVersion: devbox.scclabs.dev/v1alpha1
kind: DevBox
metadata:
  name: pytorch-dev
  namespace: default
spec:
  displayName: "PyTorch 开发机"
  image: nvcr.io/nvidia/pytorch:25.08-py3
  resources:
    limits:
      cpu: "8"
      memory: 32Gi
      nvidia.com/gpu: "1"
  rootDisk:
    size: 50Gi
    storageClassName: block-nvme
  access:
    ssh:
      authorizedKeys:
        - "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI... user@laptop"
    ports:
      - name: tensorboard
        port: 6006
        protocol: HTTP
```

```bash
kubectl apply -f devbox.yaml
kubectl get devbox pytorch-dev -w
# 未配置北向网关时可直接 port-forward 接入：
kubectl port-forward svc/pytorch-dev 2222:22 6006:6006
```

更多场景样例见 [`deploy/examples/`](./deploy/examples/) 与 [`config/samples/`](./config/samples/)。

## 文档索引

| 文档 | 内容 |
| --- | --- |
| [架构与持久化](./docs/architecture.md) | 架构设计、无特权 `overlay-nri` 启动时序、共享存储 `loop-csi`、大镜像加速与节点调优 |
| [CRD 参考与生命周期](./docs/crd.md) | `DevBox` / `DevBoxCommit` / `DevBoxOperation` / `ImagePrewarm` 字段、状态机、抢占与计量 |
| [部署与配置](./docs/deployment.md) | 前置条件、Helm values、Manager / `devbox-init` / `devbox-commit` 参数与 Webhook 启用 |
| [接入与安全边界](./docs/security.md) | 内置 SSH、HTTP/gRPC 路由、Seccomp/Capabilities 零特权安全边界与 RBAC |
| [运维与排障](./docs/operations.md) | 日常巡检命令、存储/凭证运维与常见故障排查 |
| [开发、测试与发布](./docs/development.md) | 目录结构、开发红线、本地单测/Lint/E2E 校验与发布流程 |

## 许可

Apache License 2.0
