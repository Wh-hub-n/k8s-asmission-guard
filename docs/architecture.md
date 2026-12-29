# 架构与设计取舍

## 请求链路

1. `kubectl apply` 到达 `kube-apiserver`，进入准入控制链。
2. API Server 先调用 `MutatingWebhookConfiguration`（`/mutate`），guard 返回 RFC 6902 JSON Patch，补充安全上下文、默认资源配额与镜像拉取策略。
3. API Server 应用 Patch 后，再调用 `ValidatingWebhookConfiguration`（`/validate`），guard 对最终对象执行硬性校验。
4. 两者均通过后对象写入 etcd；任一拒绝则请求终止，API Server 返回明确错误信息。

选择 JSON Patch 而不是回传完整对象：webhook 只理解 PodSpec 的一个子集，直接回传整个 JSON 会丢失集群新版本引入的字段；Patch 只改动明确路径，兼容性与可审计性都更好。

## 面试常问的四个取舍

### 1. 为什么 Mutating 在前、Validating 在后

这是 Kubernetes 准入链的固定顺序：先变形，再校验。因此 Mutating 注入的默认 resources 会被后续 Validating 看到，而 Validating 专注拦截"不能靠默认值修复"的问题（如 `nginx:latest`、`privileged: true`、缺探针、缺标签、超限资源）。职责分离后，策略可测、可解释，也不会出现"注入默认值又把自己校验拒掉"的死循环。

准入阶段是同步阻塞的：webhook 慢，所有部署都会慢。所以策略引擎做成无 I/O 的纯函数，`reinvocationPolicy: IfNeeded` 配合 `sideEffects: None`，把 P99 控制在毫秒级。

### 2. Webhook 证书如何签发与轮换

`cert-manager` 创建自签名 Issuer 与 Certificate，证书写入 Secret `<fullname>-tls`，挂载到容器 `/etc/webhook/certs`。`MutatingWebhookConfiguration` / `ValidatingWebhookConfiguration` 上带注解：

```yaml
cert-manager.io/inject-ca-from: "<namespace>/<fullname>-tls"
```

cert-manager 的 cainjector 会自动把 CA 写入 `clientConfig.caBundle`。证书到期前 `renewBefore` 触发续签，Secret 更新后 kubelet 自动热更新挂载文件。注意：进程不会自动 reload TLS 文件，生产中可在证书轮换后滚动重启 Pod，或加入文件监听调用 `tls.LoadX509KeyPair` 热加载。

证书过期且未轮换时，`failurePolicy: Fail` 会导致集群内所有匹配资源的创建/更新失败——这是准入 Webhook 最典型的故障模式，必须有告警监控 Certificate 剩余有效期。

### 3. `failurePolicy: Fail` 还是 `Ignore`

- `Fail`：安全优先，webhook 不可用时拒绝部署，保证不合规工作负载绝不漏过。适合已稳定运行的生产集群。
- `Ignore`：可用性优先，webhook 故障时不阻塞业务发布，但策略会失效。适合首次上线灰度期。

推荐路径：先用 `Ignore` + 2 副本观察一周审计日志和拒绝率，确认无误伤后切 `Fail`，同时给 Deployment 配 PodDisruptionBudget，避免节点维护时把两个副本一起驱逐。`timeoutSeconds: 5` 留足网络抖动余量，又不会长时间卡住 API Server。

### 4. 如何避免自锁与递归

三层防护：
1. `namespaceSelector` 用 `kubernetes.io/metadata.name NotIn` 排除 `kube-system` 等系统命名空间以及 Webhook 自身所在命名空间。
2. `policy.IsExempt` 对名称或命名空间以 `k8s-admission-guard` 开头的对象直接放行，防止 guard 自身的 Deployment 更新被自己拦截。
3. Pod 模板上打 `k8s-admission-guard.io/exempt: "true"` 注解，并支持用户给特定工作负载打豁免注解（用于临时排障、特殊系统组件）。

回滚方式：直接 `kubectl delete mutatingwebhookconfiguration,validatingwebhookconfiguration <name>` 即可瞬间解除拦截，不需要删除业务 Pod；修复后 `helm upgrade` 重建即可。

## 可观测性与性能

- 每次 AdmissionReview 输出一条 JSON 审计日志，包含 `uid`、`kind`、`namespace`、`name`、`allowed`、`reason`、`duration_ms`，可直接接 Loki/ELK。
- `/metrics` 暴露请求总数、放行/拒绝数、按 Kind 分布与延迟直方图，可选 ServiceMonitor 接入 Prometheus。
- Webhook 与 metrics 分端口：8443 只处理 admission（TLS），9090 提供明文 `/metrics` 与 `/healthz`，避免健康探针受 TLS 证书影响。
