#!/usr/bin/env bash
# Teste de fumaça do ambiente local. Pressupõe `make up` (docker compose up --wait).
#
# Verifica, de fora para dentro: autenticação e roteamento do gateway, o que
# NÃO pode sair pela borda, o admin do Envoy, a segmentação das redes, o
# endurecimento dos containers Go, os tópicos do Redpanda e o auditor de
# invariantes nos dados iniciais. Cada verificação imprime "ok" ou "FALHA";
# o script sai com 1 se alguma falhar.
#
# Variáveis: GATEWAY_PORTA (padrão 8080), KEYCLOAK_PORTA (8180) e
# COMPOSE_PROJECT_NAME (urubu).
set -uo pipefail
# No Git Bash do Windows, impede que /app/auditor vire C:/Program Files/Git/app/auditor.
export MSYS_NO_PATHCONV=1

PROJETO="${COMPOSE_PROJECT_NAME:-urubu}"
GATEWAY="http://localhost:${GATEWAY_PORTA:-8080}"
KEYCLOAK="http://localhost:${KEYCLOAK_PORTA:-8180}"
IMAGEM_PG="postgres:18.6-alpine"
IMAGEM_CURL="curlimages/curl:8.17.0"
SERVICOS_GO=(psp-a psp-b psp-c spi dict antifraude auditor)
falhas=0

ok()   { printf '  \033[32mok\033[0m    %s\n' "$1"; }
erro() { printf '  \033[31mFALHA\033[0m %s\n' "$1"; falhas=$((falhas + 1)); }
espera() { [[ "$2" == "$3" ]] && ok "$1" || erro "$1 (esperado $3, veio $2)"; }
status() { curl -s -o /dev/null -w '%{http_code}' --max-time 5 "$@"; }
# Barrada na borda: 403 (rota interna ou OPA) ou 404 (rota inexistente).
barrada() { case "$2" in 403|404) ok "$1 barrada na borda ($2)" ;; *) erro "$1 passou pela borda ($2)" ;; esac; }

# Rede do projeto: docker run numa rede que não existe falharia "por acaso" e
# faria uma verificação negativa passar. Por isso a rede é conferida antes.
rede() {
  local nome="${PROJETO}_$1"
  docker network inspect "$nome" >/dev/null 2>&1 && echo "$nome"
}
curl_em() { local r; r=$(rede "$1") || { echo "sem-rede"; return; }; shift
  docker run --rm --network "$r" "$IMAGEM_CURL" -s -o /dev/null -w '%{http_code}' --max-time 5 "$@" 2>/dev/null || true; }
# alcanca <rede> <host>: 0 alcança, 9 a rede não existe, outro = não alcança
# (o pg_isready devolve 2 quando não há resposta).
alcanca() { local r; r=$(rede "$1") || return 9
  docker run --rm --network "$r" "$IMAGEM_PG" pg_isready -q -h "$2" -t 3 >/dev/null 2>&1; }

token() {
  curl -fsS --max-time 10 "$KEYCLOAK/realms/urubu/protocol/openid-connect/token" \
    -d grant_type=password -d client_id=urubu-app \
    -d username="$1" -d password=urubu123 | sed -E 's/.*"access_token":"([^"]+)".*/\1/'
}

printf 'Aguardando o gateway'
for _ in $(seq 1 60); do
  [[ $(status "$GATEWAY/healthz") == 200 ]] && break
  printf '.'; sleep 1
done
echo

echo "1. Autenticação na borda"
espera "sem token: /psp-a/v1/me" "$(status "$GATEWAY/psp-a/v1/me")" 401
TOKEN=$(token cliente-a-001 || true)
if [[ -z "$TOKEN" || "$TOKEN" == *'{'* ]]; then
  erro "token do Keycloak para cliente-a-001"
  TOKEN=invalido
fi
AUTH=(-H "Authorization: Bearer $TOKEN")
espera "com token: /psp-a/v1/me" "$(status "${AUTH[@]}" "$GATEWAY/psp-a/v1/me")" 200

echo "2. Rotas internas dos PSPs fora da borda"
barrada "/psp-a/metrics" "$(status "${AUTH[@]}" "$GATEWAY/psp-a/metrics")"
barrada "/psp-a/internal/v1/audit/snapshot" "$(status "${AUTH[@]}" "$GATEWAY/psp-a/internal/v1/audit/snapshot")"

echo "3. Serviços do núcleo fora da borda"
for svc in spi dict antifraude auditor; do
  barrada "/$svc/readyz" "$(status "${AUTH[@]}" "$GATEWAY/$svc/readyz")"
done

echo "4. Admin do Envoy"
c=$(curl_em borda http://gateway:9901/server_info)
[[ "$c" != sem-rede && "$c" != 200 ]] && ok "admin inalcançável pela rede borda ($c)" || erro "admin alcançável pela rede borda ($c)"
espera "métricas do gateway pela rede observabilidade" "$(curl_em observabilidade http://gateway:9902/stats/prometheus)" 200
espera "listener de métricas só aceita GET /stats/prometheus" "$(curl_em observabilidade -X POST http://gateway:9902/quitquitquit)" 404

echo "5. Segmentação de rede"
alcanca db-spi pg-spi && ok "pg-spi alcançável pela rede db-spi (controle)" || erro "pg-spi inalcançável pela rede db-spi (controle)"
nega() { # nega <descrição> <rede> <host>
  alcanca "$2" "$3"; case $? in
    0) erro "$1 alcançável pela rede $2" ;;
    9) erro "rede $2 não existe" ;;
    *) ok "$1 inalcançável pela rede $2" ;;
  esac
}
nega pg-spi nucleo pg-spi
nega pg-spi borda pg-spi
nega "banco do PSP B" db-psp-a pg-psp-b
# O código de saída do curl não serve aqui: um nome que não existe na rede
# cai no DNS externo e estoura o tempo (28), igual a uma conexão aberta que
# fica esperando. Por isso a sonda procura a linha de conexão estabelecida na
# saída detalhada ("Established connection to" no curl 8.17, "Connected to"
# nos anteriores).
# Os controles provam que ela enxerga uma conexão quando ela existe.
tcp() { # tcp <rede> <host:porta> -> 0 conectou, 1 não conectou, 9 sem rede
  local r saida; r=$(rede "$1") || return 9
  # Sem pipe direto para o grep -q: com pipefail, o SIGPIPE do curl viraria falha.
  saida=$(docker run --rm --network "$r" "$IMAGEM_CURL" -sv --max-time 8 "telnet://$2" </dev/null 2>&1)
  grep -qE '^\* (Established connection|Connected) to' <<<"$saida"
}
tcp db-dict redis:6379 && ok "redis alcançável pela rede db-dict (controle)" || erro "redis inalcançável pela rede db-dict (controle)"
tcp nucleo redpanda:9092 && ok "redpanda alcançável pela rede nucleo (controle)" || erro "redpanda inalcançável pela rede nucleo (controle)"
for alvo in redis:6379 redpanda:9092; do
  tcp borda "$alvo"; case $? in
    0) erro "${alvo%%:*} alcançável pela rede borda" ;;
    9) erro "rede borda não existe" ;;
    *) ok "${alvo%%:*} inalcançável pela rede borda" ;;
  esac
done

echo "6. Endurecimento dos containers Go"
for svc in "${SERVICOS_GO[@]}"; do
  id=$(docker compose ps -q "$svc" 2>/dev/null)
  if [[ -z "$id" ]]; then erro "$svc não está rodando"; continue; fi
  read -r ro caps sec < <(docker inspect -f '{{.HostConfig.ReadonlyRootfs}} {{json .HostConfig.CapDrop}} {{json .HostConfig.SecurityOpt}}' "$id")
  if [[ "$ro" == true && "$caps" == *'"ALL"'* && "$sec" == *no-new-privileges:true* ]]; then
    ok "$svc: rootfs somente leitura, sem capabilities, no-new-privileges"
  else
    erro "$svc: readonly=$ro cap_drop=$caps security_opt=$sec"
  fi
done

echo "7. Tópicos do Redpanda"
topicos=$(docker compose exec -T redpanda rpk topic list 2>/dev/null)
for t in pix.orders pix.responses pix.psp.00000001 pix.psp.00000002 pix.psp.00000003; do
  if grep -q "^$t " <<<"$topicos" && grep -q "^$t.dlq " <<<"$topicos"; then ok "tópico $t e DLQ"; else erro "tópico $t ou DLQ ausente"; fi
done

echo "8. Auditor de invariantes (dados iniciais)"
if docker compose exec -T auditor /app/auditor check --wait=60s >/dev/null 2>&1; then
  ok "auditor check: nenhum invariante violado"
else
  erro "auditor check acusou violação ou não respondeu"
fi

echo
if (( falhas > 0 )); then echo "$falhas verificação(ões) falharam"; exit 1; fi
echo "Todas as verificações passaram"
