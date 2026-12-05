# 开发、测试与发布

## 仓库结构

```text
cmd/main.go                    Manager 入口（四个控制器 + 可选 Webhook）
cmd/devbox-init/               Fail-Closed 校验与 PID 1 辅助程序
cmd/devbox-commit/             流式 OCI 层构建器
api/v1alpha1/*_types.go        CRD Schema（含 kubebuilder 标记）
internal/controller/           Reconciler
internal/initroot/             PID 1 进程监管、信号转发、内置 SSH、--sync
internal/ext4/                 非特权只读 ext4 解析
internal/commit/               层压缩与 OCI 推送
internal/webhook/v1alpha1/     准入校验与默认值
charts/devbox/                 Helm Chart（crds/ 由 make manifests 同步）
config/                        Kustomize 清单
deploy/examples/               示例 CR
deploy/node-tuning/            节点调优参考
test/e2e/                      Kind e2e
```

## 构建与校验

```bash
make manifests        # 重新生成 CRD / RBAC，并同步到 charts/devbox/crds/
make generate         # 重新生成 DeepCopy
make fmt && make vet
make test             # 单元测试 + envtest（真实 API Server + etcd）
make lint             # golangci-lint
make helm-lint        # helm lint charts/devbox
make helm-template    # 渲染到 dist/helm.yaml
make build            # 构建 bin/manager
make build-init       # 静态编译 devbox-init（默认 linux/amd64）
make build-commit     # 静态编译 devbox-commit
make run              # 用当前 kubeconfig 在本地运行控制器
```

三个容器镜像都必须构建为 `linux/amd64`（或目标集群架构），`GOARCH` 可覆盖：

```bash
make docker-build IMG=<img>
make docker-build-init IMG_INIT=<img>
make docker-build-commit IMG_COMMIT=<img>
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
