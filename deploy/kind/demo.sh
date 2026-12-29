#!/usr/bin/env bash
set -euo pipefail

CLUSTER_NAME="${CLUSTER_NAME:-guard-demo}"
NAMESPACE="${NAMESPACE:-guard-system}"
IMAGE="${IMAGE:-k8s-admission-guard:dev}"
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

echo "==> 1/4 创建 kind 集群 ($CLUSTER_NAME)"
if ! kind get clusters | grep -qx "$CLUSTER_NAME"; then
  kind create cluster --name "$CLUSTER_NAME" --config "$ROOT_DIR/deploy/kind/cluster.yaml"
fi
kubectl config use-context "kind-$CLUSTER_NAME"

echo "==> 2/4 构建并加载镜像到 kind"
docker build -t "$IMAGE" "$ROOT_DIR"
kind load docker-image "$IMAGE" --name "$CLUSTER_NAME"

echo "==> 3/4 一键安装 guard"
IMAGE_REPO="${IMAGE%%:*}" IMAGE_TAG="${IMAGE##*:}" NAMESPACE="$NAMESPACE" \
  "$ROOT_DIR/deploy/install.sh"

echo "==> 4/4 执行端到端断言"
NAMESPACE="$NAMESPACE" "$ROOT_DIR/deploy/kind/e2e.sh"
