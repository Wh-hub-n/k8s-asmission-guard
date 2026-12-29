# k8s-admission-guard

一个面向生产环境的 Kubernetes 准入控制 Webhook：在 `kubectl apply` 时自动注入安全默认配置，并拦截不符合团队规范的 Workload。主程序仅使用 Go 标准库、零运行时第三方依赖，单二进制部署，配合 Helm + cert-manager 一键安装。

## 解决什么问题

集群里最容易出事的往往不是复杂故障，而是一些重复的低级配置：`nginx:latest`、容器没设资源限制、特权容器、`app`/`env` 标签缺失、探针没配。靠人工 review 挡不住，靠事后巡检又太晚。这个项目把规范前移到 API Server 的准入阶段，让不合规的 YAML 根本进不了 etcd。

## 核心能力

| 阶段 | 行为 | 说明 |
| --- | --- | --- |
| Mutating | 注入 `runAsNonRoot`、`readOnlyRootFilesystem`、`allowPrivilegeEscalation: false` | 仅补齐缺失字段，不覆盖显式配置 |
| Mutating | 注入默认 `resources.requests/limits` 与 `imagePullPolicy` | 生成 RFC 6902 JSON Patch，避免覆盖未知字段 |
| Validating | 拒绝 `latest` 标签、无 tag 镜像（允许 `@sha256:` 摘要） | 防止不可复现部署 |
| Validating | 拒绝 `privileged: true`、`hostNetwork`、`hostPID`、`hostIPC` | 容器逃逸面收敛 |
| Validating | 拒绝缺少 `livenessProbe` / `readinessProbe` 的容器 | 可配置关闭 |
| Validating | 拒绝缺少 `app`、`env` 标签，以及 CPU/内存 limit 超上限 | 便于成本分摊与告警归属 |
| 豁免 | 命名空间名单、注解 `k8s-admission-guard.io/exempt: "true"`、自身命名空间 | 防止自锁与兼容系统组件 |

可观测性：JSON 结构化审计日志 + Prometheus 指标（`guard_admission_requests_total`、`guard_admission_denied_total`、`guard_admission_duration_seconds`），支持可选的 ServiceMonitor。

## 架构

```mermaid
flowchart LR
    A[kubectl apply] --> B[kube-apiserver]
    B --> C[MutatingWebhookConfiguration<br/>/mutate]
    C --> D[ValidatingWebhookConfiguration<br/>/validate]
    D --> E[etcd]
    C -. TLS / cert-manager .-> G[guard webhook]
    D -. TLS / cert-manager .-> G
    G --> H[JSON 审计日志 + /metrics]
```

关键设计取舍见 [docs/architecture.md](docs/architecture.md)。

## 快速开始：一键本地演示

前置依赖：`docker`、`kind`、`kubectl`、`helm`。

```bash
./deploy/kind/demo.sh
```

脚本会自动完成：创建 kind 集群 → 构建并加载镜像 → 调用 `deploy/install.sh` 一键安装 → 执行 `deploy/kind/e2e.sh`（4 个违规用例断言被拒绝、合规用例断言自动注入、豁免断言、Prometheus 指标断言）。GitHub Actions 复用同一套断言脚本。

清理集群：

```bash
./deploy/kind/cleanup.sh
```

手动验证单个用例：

```bash
kubectl apply -f test/e2e/deny-latest.yaml
# Error from server: admission webhook "validate.k8s-admission-guard.admission.wh-hub-n.local" denied the request: ...

kubectl apply -f test/e2e/allow-compliant.yaml
kubectl get deploy demo-compliant -o jsonpath='{.spec.template.spec.containers[0].securityContext}{"\n"}'
```

## 一键安装（生产集群）

前置依赖：`kubectl`、`helm`，以及集群网络可访问镜像仓库。

```bash
IMAGE_REPO=ghcr.io/Wh-hub-n/k8s-admission-guard IMAGE_TAG=0.1.0 ./deploy/install.sh
```

或直接 `make install`。脚本会自动检查集群连通性 → 必要时安装 cert-manager → `helm upgrade --install` → 等待 Deployment 就绪 → 校验 Certificate 与 `caBundle` 注入。支持以下环境变量：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `NAMESPACE` | `guard-system` | 安装命名空间 |
| `RELEASE` | `k8s-admission-guard` | Helm release 名 |
| `IMAGE_REPO` / `IMAGE_TAG` | `ghcr.io/Wh-hub-n/k8s-admission-guard` / `0.1.0` | 镜像地址 |
| `FAILURE_POLICY` | `Fail` | 首次上线可先设 `Ignore` 灰度观察 |
| `INSTALL_CERT_MANAGER` | `auto` | `auto` 缺失时自动装，`false` 跳过 |
| `SERVICE_MONITOR` | `false` | 是否创建 Prometheus Operator ServiceMonitor |
| `DRY_RUN` | `false` | `true` 时仅渲染模板，不做实际安装 |

查看全部选项：`./deploy/install.sh --help`。卸载：`make uninstall` 或 `helm uninstall k8s-admission-guard -n guard-system`。

等价手动命令：

```bash
helm repo add jetstack https://charts.jetstack.io
helm upgrade --install cert-manager jetstack/cert-manager \
  --namespace cert-manager --create-namespace --set crds.enabled=true

helm upgrade --install k8s-admission-guard ./charts/k8s-admission-guard \
  --namespace guard-system --create-namespace \
  --set image.repository=ghcr.io/Wh-hub-n/k8s-admission-guard \
  --set image.tag=0.1.0 \
  --set webhook.failurePolicy=Fail \
  --set serviceMonitor.enabled=true
```

cert-manager 通过 `cert-manager.io/inject-ca-from` 注解自动把 CA 注入 `caBundle`，并负责证书轮换，无需手工维护证书。

### 常用配置

| values 路径 | 默认值 | 说明 |
| --- | --- | --- |
| `replicaCount` | `2` | 建议至少 2 副本，配合 PDB 避免单点阻塞发布 |
| `webhook.failurePolicy` | `Fail` | 灰度阶段可先设 `Ignore`，稳定后切 `Fail` |
| `webhook.timeoutSeconds` | `5` | 必须小于 admission 整体超时，避免拖慢 API Server |
| `policy.defaultCPULimit` | `500m` | Mutating 注入的默认 CPU limit |
| `policy.maxCPULimit` | `4` | Validating 允许的 CPU limit 上限 |
| `policy.requireProbes` | `true` | 是否强制 liveness/readiness 探针 |
| `policy.requireLabels` | `["app", "env"]` | 必需标签列表 |
| `policy.ignoredNamespaces` | `kube-system` 等 | 豁免命名空间 |

## 开发与测试

```bash
make test          # 单元测试
make race          # -race 竞态检测
make vet           # 静态检查
make build         # 构建 bin/guard
make helm-lint     # Helm 模板校验
make install       # 一键 helm install 到当前 kubeconfig 指向的集群
make uninstall     # 卸载 release
make e2e           # 对已安装的集群执行端到端断言（需 kubectl）
make e2e-local     # 无需 Docker/kind，直接跑准入链断言（与 e2e.sh 对齐）
make demo          # kind 一键起集群 + 安装 + e2e
```

`test/e2e/admission_test.go` 启动真实 webhook handler，读取 `test/e2e/*.yaml`，模拟 kube-apiserver 的 Mutating → 应用 JSON Patch → Validating 链路，逐条执行与 `deploy/kind/e2e.sh` 相同的断言（4 个拒绝关键字、注入字段、豁免、Prometheus 指标）。仅测试使用 `gopkg.in/yaml.v3` 与 `github.com/evanphx/json-patch/v5`，主程序二进制仍为零第三方依赖。

配置通过 `/etc/webhook/config/policy.json` 挂载，对应 `internal/policy.Config`；配置未挂载时使用内置默认值。

**CI（`.github/workflows/ci.yaml`）**：push 或 PR 时自动运行两层断言：
1. `go` job：`go test -race ./...`（含 `test/e2e/admission_test.go` 的准入链断言）+ `go vet` + `go build`；
2. `helm` job：`helm lint` + `helm template`；
3. `e2e` job（依赖前两项）：拉起 kind 集群安装 cert-manager 与 guard，执行 `deploy/kind/e2e.sh` 验证真实 kubectl/Helm/TLS/caBundle 链路；失败时自动输出 Pod 日志、Certificate 状态与 WebhookConfiguration。

## 目录结构

```
.
├── cmd/server/                 # 启动、TLS、优雅关闭
├── internal/policy/            # 策略引擎与单元测试（纯函数）
├── internal/webhook/           # AdmissionReview handler、指标
├── charts/k8s-admission-guard/ # Helm Chart（含 cert-manager 资源）
├── deploy/install.sh           # 生产集群一键 helm install
├── deploy/kind/                # kind 演示、e2e 断言与清理脚本
├── test/e2e/                   # 违规/合规/豁免 YAML 用例 + 准入链断言测试
├── docs/architecture.md        # 架构与面试取舍
└── .github/workflows/ci.yaml   # Go 测试 + Helm lint + kind 端到端
```

## 后续演进方向

- ConfigMap 变更触发策略热加载（当前为启动加载，滚动更新生效）
- 策略按命名空间分级（dev 宽松、prod 严格）
- 接入 OpenPolicyAgent / CEL 表达式支持自定义规则
- 增加 `${IMAGE%%:*}` 之外的镜像仓库白名单校验

## License

[MIT](LICENSE)
