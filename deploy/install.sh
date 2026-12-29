#!/usr/bin/env bash
# 一键安装 k8s-admission-guard 到任意 Kubernetes 集群。
set -euo pipefail

NAMESPACE="${NAMESPACE:-guard-system}"
RELEASE="${RELEASE:-k8s-admission-guard}"
IMAGE_REPO="${IMAGE_REPO:-ghcr.io/Wh-hub-n/k8s-admission-guard}"
IMAGE_TAG="${IMAGE_TAG:-0.1.0}"
FAILURE_POLICY="${FAILURE_POLICY:-Fail}"
INSTALL_CERT_MANAGER="${INSTALL_CERT_MANAGER:-auto}"
SERVICE_MONITOR="${SERVICE_MONITOR:-false}"
DRY_RUN="${DRY_RUN:-false}"
CHART_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../charts/k8s-admission-guard" && pwd)"

usage() {
  cat <<'EOF'
用法: ./deploy/install.sh [选项]

环境变量:
  NAMESPACE              安装命名空间 (默认 guard-system)
  RELEASE                Helm release 名 (默认 k8s-admission-guard)
  IMAGE_REPO             镜像仓库 (默认 ghcr.io/Wh-hub-n/k8s-admission-guard)
  IMAGE_TAG              镜像标签 (默认 0.1.0)
  FAILURE_POLICY         Fail | Ignore (默认 Fail，灰度期建议先 Ignore)
  INSTALL_CERT_MANAGER   auto | true | false (默认 auto：缺失时自动安装)
  SERVICE_MONITOR        true | false (默认 false)
  DRY_RUN                true | false (默认 false，仅渲染不安装)

示例:
  IMAGE_REPO=ghcr.io/Wh-hub-n/k8s-admission-guard IMAGE_TAG=0.1.0 ./deploy/install.sh
  FAILURE_POLICY=Ignore DRY_RUN=true ./deploy/install.sh
EOF
}

for arg in "$@"; do
  case "$arg" in
    -h|--help) usage; exit 0 ;;
    *) echo "未知参数: $arg（使用 --help 查看用法）" >&2; exit 1 ;;
  esac
done

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || { echo "缺少依赖命令: $1" >&2; exit 1; }
}
require_cmd kubectl
require_cmd helm
kubectl cluster-info >/dev/null 2>&1 || { echo "无法连接 Kubernetes 集群，请检查 kubeconfig" >&2; exit 1; }

echo "==> 1/4 检查 cert-manager"
if kubectl get crd certificates.cert-manager.io >/dev/null 2>&1; then
  echo "cert-manager CRD 已存在"
else
  if [ "$INSTALL_CERT_MANAGER" = "false" ]; then
    echo "未检测到 cert-manager，且 INSTALL_CERT_MANAGER=false" >&2
    exit 1
  fi
  helm repo add jetstack https://charts.jetstack.io --force-update
  helm upgrade --install cert-manager jetstack/cert-manager \
    --namespace cert-manager --create-namespace \
    --set crds.enabled=true --wait --timeout=180s
fi
kubectl -n cert-manager rollout status deploy/cert-manager-webhook --timeout=180s

HELM_ARGS=(
  upgrade --install "$RELEASE" "$CHART_DIR"
  --namespace "$NAMESPACE" --create-namespace
  --set "image.repository=$IMAGE_REPO"
  --set "image.tag=$IMAGE_TAG"
  --set "webhook.failurePolicy=$FAILURE_POLICY"
  --set "serviceMonitor.enabled=$SERVICE_MONITOR"
  --wait --timeout=180s
)
if [ "$DRY_RUN" = "true" ]; then
  HELM_ARGS+=(--dry-run --debug)
fi

echo "==> 2/4 helm install ($RELEASE @ $NAMESPACE)"
helm "${HELM_ARGS[@]}"

if [ "$DRY_RUN" = "true" ]; then
  echo "DRY_RUN=true，跳过安装后检查。"
  exit 0
fi

echo "==> 3/4 检查工作负载与证书状态"
kubectl -n "$NAMESPACE" rollout status "deploy/$RELEASE" --timeout=180s
kubectl -n "$NAMESPACE" get certificate

echo "==> 4/4 校验 caBundle 已由 cert-manager 注入"
found=0
for res in $(kubectl get mutatingwebhookconfiguration,validatingwebhookconfiguration \
  -l "app.kubernetes.io/instance=$RELEASE" -o name 2>/dev/null || true); do
  found=$((found + 1))
  bundle="$(kubectl get "$res" -o jsonpath='{.webhooks[0].clientConfig.caBundle}')"
  if [ -z "$bundle" ]; then
    echo "ERROR: caBundle 未注入 $res，请检查 cert-manager cainjector" >&2
    exit 1
  fi
  echo "ok: $res"
done
if [ "$found" -eq 0 ]; then
  echo "ERROR: 未找到 release=$RELEASE 对应的 WebhookConfiguration" >&2
  exit 1
fi

echo "安装完成。验证策略："
echo "  kubectl apply -f test/e2e/deny-latest.yaml"
echo "  kubectl apply -f test/e2e/allow-compliant.yaml"
echo "卸载：helm uninstall $RELEASE -n $NAMESPACE"
