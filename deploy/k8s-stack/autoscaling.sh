#!/usr/bin/env bash
# Instala e liga/desliga o autoscaling do cluster urubu-k8s.
#
#   bash deploy/k8s-stack/autoscaling.sh install   metrics-server v0.9.0 + KEDA 2.20.2 (uma vez)
#   bash deploy/k8s-stack/autoscaling.sh on        HPAs (CPU), ScaledObject do SPI (lag) e PDBs
#   bash deploy/k8s-stack/autoscaling.sh off       remove HPAs/ScaledObject/PDBs e volta tudo a 1 réplica
#   bash deploy/k8s-stack/autoscaling.sh status    réplicas, HPAs e consumo de CPU
set -euo pipefail

CTX=kind-urubu-k8s
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
AS="$ROOT/deploy/k8s-stack/autoscaling"
K() { kubectl --context "$CTX" "$@"; }
APPS="psp-a psp-b psp-c spi dict antifraude gateway opa"

case "${1:-}" in
  install)
    K kustomize --load-restrictor=LoadRestrictionsNone "$AS/metrics-server" | K apply --server-side --force-conflicts -f -
    K kustomize --load-restrictor=LoadRestrictionsNone "$AS/keda" | K apply --server-side --force-conflicts -f -
    K -n kube-system rollout status deploy/metrics-server --timeout=300s
    for d in keda-operator keda-metrics-apiserver keda-admission; do
      K -n keda rollout status "deploy/$d" --timeout=300s
    done
    # A API de métricas leva alguns segundos para responder depois do rollout.
    for _ in $(seq 1 30); do K top nodes >/dev/null 2>&1 && break; sleep 2; done
    K top nodes
    ;;
  on)
    K kustomize --load-restrictor=LoadRestrictionsNone "$AS/hpa" | K apply -f -
    K kustomize --load-restrictor=LoadRestrictionsNone "$AS/keda-spi" | K apply -f -
    K -n pix get hpa
    ;;
  off)
    K -n pix delete scaledobject spi --ignore-not-found
    K -n pix delete hpa --all --ignore-not-found
    K -n pix delete pdb --all --ignore-not-found
    for a in $APPS; do K -n pix scale "deploy/$a" --replicas=1 >/dev/null; done
    K -n pix get deploy $APPS
    ;;
  status)
    K -n pix get deploy $APPS
    K -n pix get hpa 2>/dev/null || true
    K -n pix top pods 2>/dev/null | head -60 || true
    ;;
  *) echo "uso: $0 install|on|off|status" >&2; exit 2 ;;
esac
