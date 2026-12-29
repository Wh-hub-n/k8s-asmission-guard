#!/usr/bin/env bash
# 端到端断言脚本：假定集群、cert-manager 与 guard Helm release 已就绪。
# 本地 demo.sh 与 GitHub Actions 共用此脚本。
set -euo pipefail

NAMESPACE="${NAMESPACE:-guard-system}"
RELEASE="${RELEASE:-k8s-admission-guard}"
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
PYTHON="${PYTHON:-python3}"
command -v "$PYTHON" >/dev/null 2>&1 || PYTHON=python

expect_denied() {
  local case_name="$1" expect_text="$2" output
  echo "--- $case_name (预期拒绝) ---"
  if output="$(kubectl apply -f "$ROOT_DIR/test/e2e/${case_name}.yaml" 2>&1)"; then
    echo "FAIL: $case_name 期望被拒绝，实际放行" >&2
    echo "$output" >&2
    exit 1
  fi
  if ! grep -qF "$expect_text" <<<"$output"; then
    echo "FAIL: $case_name 拒绝信息缺少 '$expect_text'：$output" >&2
    exit 1
  fi
  echo "PASS: $case_name 被拒绝"
}

echo "==> 1/4 验证违规用例被拒绝"
expect_denied "deny-latest"         "explicit non-latest tag"
expect_denied "deny-privileged"     "privileged mode is forbidden"
expect_denied "deny-missing-labels" "missing required label"
expect_denied "deny-resource-limit" "exceeds max"

echo "==> 2/4 验证合规用例放行并自动注入默认值"
kubectl apply -f "$ROOT_DIR/test/e2e/allow-compliant.yaml"
kubectl apply -f "$ROOT_DIR/test/e2e/exempt-annotation.yaml"

kubectl -n default get deploy demo-compliant -o json | "$PYTHON" -c '
import json, sys
c = json.load(sys.stdin)["spec"]["template"]["spec"]["containers"][0]
sc = c["securityContext"]
assert sc["runAsNonRoot"] is True, sc
assert sc["readOnlyRootFilesystem"] is True, sc
assert sc["allowPrivilegeEscalation"] is False, sc
assert c["resources"]["requests"]["cpu"] == "100m", c["resources"]
assert c["resources"]["limits"]["memory"] == "512Mi", c["resources"]
assert c["imagePullPolicy"] == "IfNotPresent", c["imagePullPolicy"]
print("PASS: compliant deployment 注入了安全上下文、资源配额与拉取策略")
'

echo "==> 3/4 验证豁免注解生效（未被改写）"
kubectl -n default get pod demo-exempt -o json | "$PYTHON" -c '
import json, sys
c = json.load(sys.stdin)["spec"]["containers"][0]
assert "securityContext" not in c, "exempt pod 不应被注入 securityContext"
assert "resources" not in c, "exempt pod 不应被注入 resources"
assert "imagePullPolicy" not in c, "exempt pod 不应被注入 imagePullPolicy"
print("PASS: exempt pod 未被改写")
'

echo "==> 4/4 验证 Prometheus 指标"
kubectl -n "$NAMESPACE" port-forward "svc/$RELEASE" 9090:9090 >/dev/null 2>&1 &
PF_PID=$!
trap 'kill $PF_PID 2>/dev/null || true' EXIT

METRICS_FILE="$(mktemp)"
for _ in $(seq 1 15); do
  if curl -sf http://127.0.0.1:9090/metrics >"$METRICS_FILE"; then
    break
  fi
  sleep 1
done
"$PYTHON" -c '
import re, sys
text = open(sys.argv[1]).read()
denied = re.search(r"^guard_admission_denied_total (\d+)", text, re.M)
allowed = re.search(r"^guard_admission_allowed_total (\d+)", text, re.M)
assert denied and int(denied.group(1)) >= 4, "denied 指标计数不足 4: " + text
assert allowed and int(allowed.group(1)) >= 2, "allowed 指标计数不足 2: " + text
print(f"PASS: metrics denied={denied.group(1)} allowed={allowed.group(1)}")
' "$METRICS_FILE"
rm -f "$METRICS_FILE"

echo "--- 审计日志（最近 15 条）---"
kubectl -n "$NAMESPACE" logs "deploy/$RELEASE" --tail=15
echo "全部端到端断言通过。"
