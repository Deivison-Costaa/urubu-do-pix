#!/usr/bin/env bash
# Apaga o cluster kind urubu-k8s (e com ele todos os volumes dos bancos).
# Idempotente. Não toca no Docker Compose nem no cluster urubu-canary.
#
#   bash deploy/k8s-stack/teardown.sh           apaga só o cluster
#   bash deploy/k8s-stack/teardown.sh --certs   apaga também deploy/k8s-stack/.certs
set -euo pipefail

CLUSTER=urubu-k8s
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  kind delete cluster --name "$CLUSTER"
else
  echo "cluster $CLUSTER não existe, nada a fazer"
fi

if [ "${1:-}" = "--certs" ]; then
  rm -rf "$ROOT/deploy/k8s-stack/.certs"
  echo "certificados removidos"
fi
