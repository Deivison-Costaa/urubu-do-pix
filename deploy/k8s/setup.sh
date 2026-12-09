#!/usr/bin/env bash
# Sobe do zero o cluster kind do experimento de canary (critério C7) e deixa o
# antifraude estável (v1) rodando com carga contínua. Pode ser repetido: cada
# passo reaproveita o que já existe.
#
#   bash deploy/k8s/setup.sh
#
# Pré-requisitos no PATH: docker, go, kind (v0.33.0), kubectl (v1.35.x) e o
# plugin kubectl-argo-rollouts (v1.9.1). Para apagar tudo no fim:
#
#   kind delete cluster --name urubu-canary
#
# Não mexe no ambiente do Docker Compose (projeto `urubu`): só constrói duas
# imagens com tags próprias e as carrega no kind.
set -euo pipefail

CLUSTER=urubu-canary
ARGO_ROLLOUTS_VERSION=v1.9.1
MAIN_IMAGE=urubu-do-pix:canary
LOADGEN_IMAGE=urubu-canary-loadgen:dev

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

log() { printf '\n==> %s\n' "$*"; }

for tool in docker go kind kubectl; do
  command -v "$tool" >/dev/null || { echo "faltando no PATH: $tool" >&2; exit 1; }
done
kubectl argo rollouts version >/dev/null 2>&1 || {
  echo "faltando o plugin kubectl-argo-rollouts no PATH" >&2
  exit 1
}

log "1/6 Cluster kind '$CLUSTER'"
if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  echo "já existe, reaproveitando"
else
  kind create cluster --config deploy/k8s/kind-config.yaml --wait 120s
fi
kubectl config use-context "kind-$CLUSTER" >/dev/null

log "2/6 Imagens (tags próprias: não retagueiam a urubu-do-pix:dev do Compose)"
docker build -f deploy/docker/Dockerfile -t "$MAIN_IMAGE" .
docker build -f tests/canary/loadgen/Dockerfile -t "$LOADGEN_IMAGE" .
kind load docker-image "$MAIN_IMAGE" "$LOADGEN_IMAGE" --name "$CLUSTER"

log "3/6 Argo Rollouts $ARGO_ROLLOUTS_VERSION"
kubectl create namespace argo-rollouts --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -n argo-rollouts -f "https://github.com/argoproj/argo-rollouts/releases/download/${ARGO_ROLLOUTS_VERSION}/install.yaml"
kubectl -n argo-rollouts rollout status deploy/argo-rollouts --timeout=180s

log "4/6 Namespace e Secrets de mTLS (certificados do cmd/certgen, em diretório temporário)"
kubectl apply -f deploy/k8s/namespace.yaml
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
# Caminho no formato do Windows (C:/...) para os binários nativos; no Linux/macOS
# o cygpath não existe e o caminho já serve.
TMPN="$TMP"
command -v cygpath >/dev/null && TMPN="$(cygpath -m "$TMP")"
go run ./cmd/certgen -out "$TMPN" -names antifraude,psp-a
# antifraude-tls: certificado do servidor (CN antifraude). loadgen-tls: o do
# cliente (CN psp-a, aceito pela regra psp-* de POST /v1/score).
kubectl -n urubu create secret generic antifraude-tls \
  --from-file=ca.crt="$TMPN/ca.crt" \
  --from-file=tls.crt="$TMPN/antifraude.crt" \
  --from-file=tls.key="$TMPN/antifraude.key" \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n urubu create secret generic loadgen-tls \
  --from-file=ca.crt="$TMPN/ca.crt" \
  --from-file=tls.crt="$TMPN/psp-a.crt" \
  --from-file=tls.key="$TMPN/psp-a.key" \
  --dry-run=client -o yaml | kubectl apply -f -

log "5/6 Prometheus, AnalysisTemplate, Rollout do antifraude e gerador de carga"
kubectl apply -k deploy/k8s

log "6/6 Esperando o antifraude ficar Healthy (v1 estável)"
kubectl -n urubu rollout status deploy/prometheus --timeout=180s
kubectl argo rollouts status antifraude -n urubu --timeout 300s
kubectl -n urubu rollout status deploy/loadgen --timeout=120s

echo
kubectl argo rollouts get rollout antifraude -n urubu
echo
echo "Pronto. Logs da carga:   kubectl -n urubu logs deploy/loadgen --tail=3"
echo "Prometheus no host:      http://127.0.0.1:19090"
echo "Painel do Argo Rollouts: kubectl argo rollouts dashboard -n urubu   (http://localhost:3100)"
echo "Apagar tudo:             kind delete cluster --name $CLUSTER"
