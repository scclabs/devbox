# devbox — 开发与 Agent 指南

## 项目结构

**单 API Group 目录布局（默认）：**
```
cmd/main.go                    Manager 入口（注册控制器与 Webhook）
api/<version>/*_types.go       CRD Schema 定义（含 +kubebuilder 标记）
api/<version>/zz_generated.*   自动生成文件（严禁手动编辑）
internal/controller/*          控制器调谐逻辑
internal/webhook/*             准入校验与默认值填充 Webhook（如有）
config/crd/bases/*             生成的 CRD 清单（严禁手动编辑）
config/rbac/role.yaml          生成的 RBAC 权限清单（严禁手动编辑）
config/samples/*               示例 CR 清单（可编辑）
Makefile                       构建、测试与部署命令
PROJECT                        Kubebuilder 元数据（严禁手动编辑）
```

**多 API Group 目录布局**（当项目包含多个 API Group 时）：
```
api/<group>/<version>/*_types.go       按 Group 组织的 CRD Schema
internal/controller/<group>/*          按 Group 组织的控制器
internal/webhook/<group>/<version>/*   按 Group 与版本组织的 Webhook（如有）
```

如需检查是否启用多组布局，可查看 `PROJECT` 文件中的 `multigroup: true`。

**迁移为多组布局的步骤：**
1. 执行：`kubebuilder edit --multigroup=true`
2. 迁移 API：`mkdir -p api/<group> && mv api/<version> api/<group>/`
3. 迁移控制器：`mkdir -p internal/controller/<group> && mv internal/controller/*.go internal/controller/<group>/`
4. 迁移 Webhook（如有）：`mkdir -p internal/webhook/<group> && mv internal/webhook/<version> internal/webhook/<group>/`
5. 更新所有文件中的 Go import 路径
6. 更新 `PROJECT` 文件中每个资源的 `path` 字段
7. 更新测试套件加载 CRD 的相对路径（多加一级 `..`）

## 核心开发规则

- **`instanceTypeRef` 只读集群级 flavor**：DevBox 通过 `spec.instanceTypeRef` 读取 `workspace.scclabs.dev/v1alpha1` 的 cluster-scoped `InstanceType`，仅在内存中展开 resources/nodeSelector/tolerations 并以 `status.instanceType` 回写；不得改写用户 spec，缺失 flavor 或未安装 workspace API 时以 `InstanceTypeUnavailable` 失败。

### 严禁直接修改以下自动生成文件
- `config/crd/bases/*.yaml` — 由 `make manifests` 生成
- `config/rbac/role.yaml` — 由 `make manifests` 生成
- `config/webhook/manifests.yaml` — 由 `make manifests` 生成
- `**/zz_generated.*.go` — 由 `make generate` 生成
- `PROJECT` — 由 `kubebuilder` 命令维护

### 严禁删除脚手架标记注释
请勿删除 `// +kubebuilder:scaffold:*` 注释，CLI 会基于这些标记自动注入代码。

### 保持目录结构一致
请勿随意移动既有目录或文件位置，Kubebuilder 工具链依赖固定路径约定。

### 始终通过 CLI 脚手架生成新资源
新增 API 或 Webhook 时使用 `kubebuilder create api` 与 `kubebuilder create webhook`，避免纯手工创建脚手架文件。

### 端到端测试应在隔离 Kind 集群运行
E2E 测试用于在隔离环境（类似 GitHub Actions CI）验证完整链路，请使用专用 Kind 集群而非生产集群执行破坏性测试。

## 修改代码后的标准动作

**修改 `*_types.go` 或 Kubebuilder 标记后：**
```bash
make manifests  # 根据标记重新生成 CRD 与 RBAC 清单（并同步至 Chart）
make generate   # 重新生成 DeepCopy 方法
```

**修改 `*.go` 文件后：**
```bash
make lint-fix   # 自动修复代码风格问题
make test       # 运行单元测试与 envtest 集成测试
```

## 常用开发与验证命令

```bash
make test              # 运行单元测试（基于 envtest：真实 K8s API + etcd）
make run               # 使用当前 kubeconfig 上下文在本地运行控制器
make helm-lint         # 校验并渲染 charts/devbox
```

单元测试使用 **Ginkgo + Gomega**（BDD 风格），初始化配置见 `suite_test.go`。

## API 与控制器设计约定

### API 标记示例（`api/<version>/*_types.go`）
```go
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=".status.conditions[?(@.type=='Ready')].status"

// 字段约束示例：
// +kubebuilder:validation:Required
// +kubebuilder:validation:Minimum=1
// +kubebuilder:validation:MaxLength=100
// +kubebuilder:validation:Pattern="^[a-z]+$"
// +kubebuilder:default="value"
```

- 状态条件统一使用 `metav1.Condition`，时间字段统一使用 `metav1.Time`，遵循标准 Kubernetes `spec`/`status`/`metadata` 规范。

### 控制器实现规范
- **幂等调谐**：确保同一资源多次重入调谐结果一致。
- **更新前重新获取**：调用 `r.Update` 前重新 `r.Get` 降低并发冲突风险。
- **结构化日志**：`log := log.FromContext(ctx); log.Info("Created Deployment", "name", deploy.Name)`；遵循 Kubernetes 日志规范（首字母大写、结尾不加句号、使用过去式且指明资源类型、键值对成对平衡）。
- **OwnerReference**：为托管子资源设置 `SetControllerReference` 以支持自动级联回收。
- **监听次级资源**：通过 `.Owns()` / `.Watches()` 事件触发调谐，避免单纯依赖定时轮询。
- **Finalizer**：在删除资源前完成外部资源或跨命名空间凭证的安全清理。

### 镜像与 Helm Chart 发布工作流

仓库根目录包含 4 个镜像 Dockerfile（`Dockerfile`、`Dockerfile.init`、`Dockerfile.commit`、`Dockerfile.loop-csi`）及 `charts/devbox/`：
```bash
make helm-deploy IMG=<registry>/<project>:<tag>
make helm-status
make helm-uninstall
```

## 参考资料

- Kubebuilder 官方手册：<https://book.kubebuilder.io>
- `controller-runtime` 常见问题：<https://github.com/kubernetes-sigs/controller-runtime/blob/main/FAQ.md>
- Kubernetes API 规范约定：<https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md>
- Kubernetes 日志信息风格规范：<https://github.com/kubernetes/community/blob/master/contributors/devel/sig-instrumentation/logging.md#message-style-guidelines>
