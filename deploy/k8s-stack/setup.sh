#!/usr/bin/env bash
# Sobe o sistema COMPLETO do Urubu do Pix num cluster kind novo (urubu-k8s).
# Idempotente: cada passo reaproveita o que já existe, então pode ser repetido.
#
#   bash deploy/k8s-stack/setup.sh
#
# Variáveis opcionais:
#   SKIP_BUILD=1   não reconstrói a imagem urubu-do-pix:dev (usa a que já existe)
#   WAIT=600s      tempo máximo de espera por cada workload ficar pronto
#   PROFILE=scale  usa o overlay deploy/k8s-stack/scale (500 contas/usuários por PSP, 48
#                  partições...) para o teste de autoscaling; ver docs/arquitetura/autoscaling.md
#
# Pré-requisitos no PATH: docker, go, kind (v0.33.0) e kubectl (v1.35.x).
# Não mexe no Docker Compose (projeto `urubu`) nem no cluster urubu-canary.
# Para apagar tudo: bash deploy/k8s-stack/teardown.sh
set -euo pipefail

CLUSTER=urubu-k8s
CTX="kind-$CLUSTER"
NS=pix
IMAGE=urubu-do-pix:dev
WAIT="${WAIT:-600s}"
PROFILE="${PROFILE:-base}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
STACK="$ROOT/deploy/k8s-stack"
cd "$ROOT"

log() { printf '\n==> %s\n' "$*"; }
k() { kubectl --context "$CTX" "$@"; }

for tool in docker go kind kubectl; do
  command -v "$tool" >/dev/null || { echo "faltando no PATH: $tool" >&2; exit 1; }
done

# Caminho no formato do Windows (C:/...) para os binários nativos; no
# Linux/macOS o cygpath não existe e o caminho já serve.
native() { if command -v cygpath >/dev/null; then cygpath -m "$1"; else printf '%s' "$1"; fi; }

# A imagem é construída ANTES de o cluster subir: o build é o passo mais pesado
# e não deve competir por CPU/memória com os pods iniciando.
log "1/6 Imagem $IMAGE"
if [ "${SKIP_BUILD:-0}" = 1 ] && docker image inspect "$IMAGE" >/dev/null 2>&1; then
  echo "SKIP_BUILD=1: usando a imagem existente"
else
  docker build -f deploy/docker/Dockerfile -t "$IMAGE" .
fi

log "2/6 Cluster kind '$CLUSTER' (1 control-plane + 2 workers)"
if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  echo "já existe, reaproveitando"
else
  kind create cluster --config "$STACK/kind-config.yaml" --wait 180s
fi
k get nodes >/dev/null
echo "carregando a imagem nos nós"
kind load docker-image "$IMAGE" --name "$CLUSTER"

log "3/6 Certificados mTLS (cmd/certgen, em deploy/k8s-stack/.certs, ignorado pelo Git)"
CERTS="$STACK/.certs"
mkdir -p "$CERTS"
go run ./cmd/certgen -out "$(native "$CERTS")"

log "4/6 Namespace e Secrets de mTLS"
k apply -f "$STACK/namespace.yaml"
for svc in psp-a psp-b psp-c spi dict antifraude auditor; do
  k -n "$NS" create secret generic "tls-$svc" \
    --from-file=ca.crt="$CERTS/ca.crt" \
    --from-file=tls.crt="$CERTS/$svc.crt" \
    --from-file=tls.key="$CERTS/$svc.key" \
    --dry-run=client -o yaml | k apply -f -
done
# O Envoy lê os arquivos pelos nomes do envoy.yaml (gateway.crt / gateway.key).
k -n "$NS" create secret generic tls-gateway \
  --from-file=ca.crt="$CERTS/ca.crt" \
  --from-file=gateway.crt="$CERTS/gateway.crt" \
  --from-file=gateway.key="$CERTS/gateway.key" \
  --dry-run=client -o yaml | k apply -f -

log "5/6 Manifestos (kustomize)"
# --load-restrictor: os ConfigMaps vêm de arquivos de deploy/keycloak, deploy/opa
# e deploy/observability (fora desta pasta), para existir uma só fonte da verdade.
KDIR="$STACK"
[ "$PROFILE" = scale ] && KDIR="$STACK/scale"
echo "perfil: $PROFILE ($KDIR)"
# server-side: o ConfigMap do realm de 1.500 usuários passa de 256 KiB, limite da anotação do apply do cliente.
k kustomize --load-restrictor=LoadRestrictionsNone "$KDIR" | k apply --server-side --force-conflicts -f -

log "6/6 Esperando tudo ficar pronto (até $WAIT por workload)"
# Bancos, Redpanda, Redis e Keycloak primeiro; os serviços Go só ficam prontos
# depois deles (reiniciam sozinhos enquanto as dependências sobem).
for sts in pg-psp-a pg-psp-b pg-psp-c pg-spi pg-dict redpanda; do
  k -n "$NS" rollout status "statefulset/$sts" --timeout="$WAIT"
done
for dep in redis keycloak opa jaeger prometheus grafana \
           dict antifraude spi psp-a psp-b psp-c auditor gateway; do
  k -n "$NS" rollout status "deployment/$dep" --timeout="$WAIT"
done

echo
k -n "$NS" get pods -o wide
cat <<'EOF'

Pronto. Portas no host (127.0.0.1):
  gateway   http://localhost:28080     keycloak  http://localhost:28180
  prometheus http://localhost:29090    grafana   http://localhost:23000
  auditor   https://localhost:28447 (mTLS)    redpanda  localhost:29092

Auditor:  MSYS_NO_PATHCONV=1 kubectl --context kind-urubu-k8s -n pix exec deploy/auditor -- /app/auditor check --wait=60s   (MSYS_NO_PATHCONV só no Git Bash)
Carga:    bash deploy/k8s-stack/load.sh 50 1m
Apagar:   bash deploy/k8s-stack/teardown.sh
EOF
