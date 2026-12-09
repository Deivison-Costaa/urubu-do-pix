#!/usr/bin/env bash
# Roda a carga (k6 2.3.0) de dentro do cluster urubu-k8s e mostra o resumo.
#
#   bash deploy/k8s-stack/load.sh [RATE] [DURATION]     (padrão: 50 1m)
#
# Monta tests/load num ConfigMap, recria o Job k6 e acompanha até terminar.
# Sai com o código do k6 (thresholds violados = falha).
set -euo pipefail

RATE="${1:-50}"
DURATION="${2:-1m}"
CTX=kind-urubu-k8s
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
k() { kubectl --context "$CTX" -n pix "$@"; }

k delete job k6 --ignore-not-found >/dev/null
kubectl --context "$CTX" kustomize --load-restrictor=LoadRestrictionsNone "$ROOT/deploy/k8s-stack/load" \
  | sed -e "/name: RATE$/{n;s|value: .*|value: \"$RATE\"|}" -e "/name: DURATION$/{n;s|value: .*|value: \"$DURATION\"|}" \
  | k apply -f -
echo "RATE=$RATE DURATION=$DURATION"

k wait --for=condition=ready pod -l job-name=k6 --timeout=120s >/dev/null 2>&1 || true
k logs -f job/k6 || true
k wait --for=condition=complete job/k6 --timeout=60s >/dev/null 2>&1 && echo "k6: SUCESSO" || { echo "k6: FALHOU"; exit 1; }
