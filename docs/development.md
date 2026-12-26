# 开发、测试与发布

## 仓库结构

```text
cmd/main.go                    Manager 入口（四个控制器 + 可选 Webhook + Wake 代理 + 指标）
cmd/devbox-init/               Fail-Closed 校验、钩子、内置 SSH/SFTP 与 PID 1 辅助程序
cmd/devbox-commit/             流式 OCI 层构建器
cmd/kubectl-devbox/            开发者 CLI / kubectl 插件
api/v1alpha1/*_types.go        CRD Schema（DevBox/DevBoxTemplate/DevBoxCommit/DevBoxOperation/ImagePrewarm）
internal/controller/           Reconciler、模板解析、FinOps 调度、NetworkPolicy、诊断、Wake 与 O(1) 事件驱动指标
internal/cron/                 标准 5 段 Cron 解析与 IANA 时区调度计算
internal/policy/               共享策略校验（镜像仓库白名单、路径规范化、保留变量、受管资源名、SSH 公钥校验）
internal/netutil/              SSRF 加固 HTTP 传输、IP/主机边界校验与 URL 凭证脱敏
internal/initroot/             PID 1 进程监管、信号转发、钩子、环境清洗、非 root 降权（NO_NEW_PRIVS）与活跃度诊断
internal/sshhost/              纯 Go SSH/SFTP 服务器、Agent 转发、回环反向端口转发与凭证降权
internal/ext4/                 非特权只读 ext4 解析
internal/commit/               层压缩、跨仓库 Blob 挂载、分块断点续传与 OCI 推送
internal/commitauth/           OCI Distribution v2 单仓库短效 Bearer Token Exchange
internal/metering/             运行计量段异步有界 Outbox 分发器与 Event/Webhook Sink
internal/webhook/v1alpha1/     DevBox 与 DevBoxTemplate 准入校验（含模板感知 deletionProtection、SSH 公钥、探针空 host、镜像白名单、Cron/时区）与默认值
charts/devbox/                 Helm Chart（内置 Webhook/ServiceMonitor/Wake 模板；crds/ 由 make manifests 同步）
config/                        Kustomize 清单（含 config/rbac/optional/ 按需特性最小权限组件）
deploy/examples/               场景示例 CR（模板、快照克隆、FinOps 定时与 Scale-to-Zero 等）
deploy/node-tuning/            节点调优参考
test/e2e/                      Kind e2e
test/e2e_process/              真实二进制重启、主备切换与故障注入 e2e
test/rbac/                     Kustomize 与 Helm 按需特性 RBAC 最小权限对齐校验
```

## 构建与校验

```bash
make manifests        # 重新生成 CRD / RBAC / Webhook，并同步 CRD 到 charts/devbox/crds/
make generate         # 重新生成 DeepCopy
make fmt && make vet
make test             # 单元测试 + envtest（真实 API Server + etcd）
make test-e2e-process # 真实二进制控制器重启与主备故障切换测试
make lint             # golangci-lint
make helm-lint        # helm lint charts/devbox
make vulncheck        # govulncheck 漏洞扫描（锁定 go.mod 工具链版本）
make helm-template    # 渲染到 dist/helm.yaml
make build            # 构建 bin/manager
make build-init       # 静态编译 devbox-init（默认 linux/amd64）
make build-commit     # 静态编译 devbox-commit
make build-cli        # 编译 bin/kubectl-devbox CLI 插件（注入 VERSION）
make run              # 用当前 kubeconfig 在本地运行控制器
```

单架构与多架构容器镜像构建（三个 Dockerfile 均已声明 `FROM --platform=$BUILDPLATFORM`，默认 `PLATFORMS=linux/amd64,linux/arm64`）：

```bash
# 本地单架构构建
make docker-build IMG=<img>
make docker-build-init IMG_INIT=<img>
make docker-build-commit IMG_COMMIT=<img>

# 多架构 buildx 构建并推送（支持分别构建或一次性全部构建）
make docker-buildx-all \
  IMG=ghcr.io/scclabs/devbox:<version> \
  IMG_INIT=ghcr.io/scclabs/devbox-init:<version> \
  IMG_COMMIT=ghcr.io/scclabs/devbox-commit:<version>
```

## 开发规则

- 测试基于 Ginkgo + Gomega，配置见 `suite_test.go`；`make test` 需要 envtest 二进制（`make setup-envtest` 会下载）。
- E2E 测试需要 Kind：`make test-e2e`（自动创建并清理 `devbox-test-e2e` 集群），不要在开发或生产集群运行破坏性测试。
- 以下文件是生成物，禁止手工编辑：`config/crd/bases/*.yaml`、`config/rbac/role.yaml`、`config/webhook/manifests.yaml`、`charts/devbox/crds/*.yaml`、`**/zz_generated.*.go`、`PROJECT`。
- 新增 API / Webhook 使用 `kubebuilder create api` / `create webhook`，不要删除 `// +kubebuilder:scaffold:*` 标记。
- 状态条件统一用 `metav1.Condition`，时间字段用 `metav1.Time`；控制器保持幂等，更新前重新 `Get`，为子资源设置 OwnerReference，用 `.Owns()` / `.Watches()` 触发调谐。

## 发布流程

推送 `v*` 标签将触发 `.github/workflows/release.yml` 构建并推送多架构（`linux/amd64`、`linux/arm64`）镜像与 OCI Chart：

- `ghcr.io/scclabs/devbox:<version>`
- `ghcr.io/scclabs/devbox-init:<version>`
- `ghcr.io/scclabs/devbox-commit:<version>`
- `oci://ghcr.io/scclabs/charts/devbox:<version>`
