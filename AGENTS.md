# devbox — Agent 研发红线

完整架构、CRD 参考、部署配置与开发指南见 [README.md](./README.md) 与 [docs/](./docs/)。本文件仅列出必须遵守的红线与常用校验命令。

## 核心规则

- **与 `workspace` 完全解耦**：仅使用标准 `corev1.ResourceRequirements`（`spec.resources`），不读取 `workspace.scclabs.dev` CRD；如需通过集群级 flavor 填充资源，由外部 Pod Mutating Webhook 读取 `workspace.scclabs.dev/instance-type` 注解/标签完成注入。
- **严禁手工修改自动生成文件**：`config/crd/bases/*.yaml`、`config/rbac/role.yaml`、`config/webhook/manifests.yaml`、`charts/devbox/crds/*.yaml`、`**/zz_generated.*.go`、`PROJECT`。修改 `*_types.go` 或标记后执行 `make manifests generate`。
- **保持脚手架约定**：严禁删除 `// +kubebuilder:scaffold:*` 注释，不随意移动既有目录；新增 API / Webhook 使用 `kubebuilder create api` / `create webhook`。
- **控制器规范**：保持幂等调谐、`r.Update` 前重新 `r.Get`、结构化日志（首字母大写、结尾无句号、过去式且指明资源类型、键值对平衡）；为托管子资源设置 `SetControllerReference`；通过 `.Owns()`/`.Watches()` 触发调谐；外部/跨命名空间资源通过 Finalizer 清理；状态条件统一用 `metav1.Condition`，时间用 `metav1.Time`。
- **E2E 测试隔离**：`make test-e2e` 仅在专用 Kind 集群运行，严禁在开发或生产集群执行破坏性测试。

## 提交前校验

```bash
make manifests generate fmt vet
make test       # 单元测试 + envtest（Ginkgo + Gomega）
make lint       # golangci-lint
make helm-lint  # 校验 charts/devbox
```
