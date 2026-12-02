#!/usr/bin/env bash
# Funções comuns aos roteiros da demonstração (scripts/demo/[123]-*.sh).
#
# Cada passo mostra o comando, espera ENTER e mostra a resposta resumida.
# Pressupõe o ambiente no ar (`make up`) e lê as portas do .env, se existir.
# Precisa de bash, curl e docker; usa o jq do sistema ou, sem ele, a imagem
# oficial do jq. Para rodar sem pausas: yes '' | bash scripts/demo/1-pagamento.sh
# shellcheck disable=SC2034 # as variáveis daqui são usadas pelos roteiros
set -uo pipefail
# No Git Bash do Windows, impede que /app/auditor vire C:/Program Files/Git/app/auditor.
export MSYS_NO_PATHCONV=1

RAIZ=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$RAIZ" || exit 1
if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi

GATEWAY="http://localhost:${GATEWAY_PORTA:-8080}"
KEYCLOAK="http://localhost:${KEYCLOAK_PORTA:-8180}"
JAEGER="http://localhost:${JAEGER_PORTA:-16686}"
GRAFANA="http://localhost:${GRAFANA_PORTA:-3000}"
PSP_A_OPS="http://localhost:${PSP_A_OPS_PORTA:-9101}"
PROJETO="${COMPOSE_PROJECT_NAME:-urubu}"
SENHA="urubu123"
IMAGEM_CURL="curlimages/curl:8.17.0"
IMAGEM_JQ="ghcr.io/jqlang/jq:1.8.1"
# O roteiro 1 guarda aqui o pagamento que o roteiro 2 repete.
ESTADO="${TMPDIR:-/tmp}/urubu-demo-${PROJETO}.estado"

# Caminho da raiz para o docker montar volumes (forma Windows no Git Bash).
RAIZ_DOCKER=$(pwd -W 2>/dev/null || pwd)

if ! command -v jq >/dev/null 2>&1; then
  jq() { docker run --rm -i -q "$IMAGEM_JQ" "$@"; }
fi

# --- Apresentação -----------------------------------------------------------

titulo() { printf '\n\033[1;35m== %s ==\033[0m\n' "$*"; }
passo()  { printf '\n\033[1;36m▶ %s\033[0m\n' "$*"; }
info()   { printf '  %s\n' "$*"; }
ok()     { printf '  \033[32m✔ %s\033[0m\n' "$*"; }
FALHAS=0
falha()  { printf '  \033[31m✘ %s\033[0m\n' "$*"; FALHAS=$((FALHAS + 1)); }
mostra() { printf '\033[2m$ %s\033[0m\n' "$*"; }
pausa()  { printf '\033[2m  [ENTER]\033[0m'; read -r _ || true; printf '\r\033[K'; }

# fim: resumo do roteiro; sai com 1 se alguma verificação falhou.
fim() {
  echo
  if ((FALHAS)); then
    falha "$FALHAS verificação(ões) falharam"
    exit 1
  fi
  ok "tudo como esperado"
}

# reais 123456 -> R$ 1.234,56
reais() {
  local c=$1 sinal=""
  if ((c < 0)); then sinal="-"; c=$((-c)); fi
  local inteiro
  inteiro=$(sed ':a;s/\B[0-9]\{3\}\>/.&/;ta' <<<"$((c / 100))")
  printf 'R$ %s%s,%02d' "$sinal" "$inteiro" "$((c % 100))"
}

# --- Identificadores ----------------------------------------------------------

hex() { od -An -tx1 -N"$1" /dev/urandom | tr -d ' \n'; }

# Idempotency-Key no formato de um UUID v4.
nova_chave() {
  local h
  h=$(hex 16)
  printf '%s-%s-4%s-a%s-%s' "${h:0:8}" "${h:8:4}" "${h:13:3}" "${h:17:3}" "${h:20:12}"
}

# psp_de cliente-a-001 -> a
psp_de() { local u=${1#cliente-}; echo "${u%%-*}"; }

# --- Comandos mostrados antes de rodar ----------------------------------------

# executa <comando...>: mostra, espera ENTER e roda (sem ler a entrada, que
# é das pausas).
executa() { mostra "$*"; pausa; "$@" </dev/null; }

# token <usuário>: access token do Keycloak (senha de laboratório).
token() {
  curl -fsS --max-time 10 "$KEYCLOAK/realms/urubu/protocol/openid-connect/token" \
    -d grant_type=password -d client_id=urubu-app \
    -d username="$1" -d password="$SENHA" | jq -r .access_token
}

# Imprime os argumentos do curl de forma legível, com o token abreviado.
_args_legiveis() {
  local a saida=""
  for a in "$@"; do
    [[ -n $TOKEN_ATUAL ]] && a=${a//"$TOKEN_ATUAL"/\$TOKEN}
    if [[ $a == *[[:space:]\"\{]* ]]; then a="'$a'"; fi
    saida+=" $a"
  done
  printf '%s' "$saida"
}

# http <método> <caminho> [opções do curl...]: requisição pelo gateway.
# Mostra o curl, espera ENTER e executa. Resultado em HTTP_STATUS e CORPO.
TOKEN_ATUAL=""
http() {
  local metodo=$1 caminho=$2
  shift 2
  mostra "curl -X $metodo $GATEWAY$caminho$(_args_legiveis "$@")"
  pausa
  http_quieto "$metodo" "$caminho" "$@"
}

# http_quieto: o mesmo, sem mostrar nem esperar (consultas de apoio).
http_quieto() {
  local metodo=$1 caminho=$2 saida
  shift 2
  saida=$(curl -sS -X "$metodo" --max-time 15 -w '\n%{http_code}' "$GATEWAY$caminho" "$@") || saida=$'\n000'
  HTTP_STATUS=${saida##*$'\n'}
  CORPO=${saida%$'\n'*}
}

# resposta [filtro jq]: status HTTP e o corpo resumido.
resposta() {
  printf '  HTTP %s  ' "$HTTP_STATUS"
  if [[ -n $CORPO ]]; then jq -c "${1:-.}" <<<"$CORPO" 2>/dev/null || echo "$CORPO"; else echo; fi
}

# --- Operações do PSP -------------------------------------------------------

# entra <usuário>: guarda o token em TOKEN_ATUAL.
entra() { TOKEN_ATUAL=$(token "$1") || { falha "sem token para $1"; exit 1; }; }

auth() { printf 'Authorization: Bearer %s' "$TOKEN_ATUAL"; }

# saldo <usuário>: saldo em centavos (usa o token atual).
saldo() {
  http_quieto GET "/psp-$(psp_de "$1")/v1/me" -H "$(auth)"
  jq -r .balance_cents <<<"$CORPO"
}

# pix <pagador> <chave> <centavos> <Idempotency-Key> [opções do curl...]
pix() {
  local pagador=$1 chave=$2 valor=$3 idem=$4
  shift 4
  http POST "/psp-$(psp_de "$pagador")/v1/payments" -H "$(auth)" \
    -H "Idempotency-Key: $idem" -H 'Content-Type: application/json' "$@" \
    -d "{\"pix_key\":\"$chave\",\"amount_cents\":$valor}"
}

# pix_quieto: o mesmo, sem mostrar nem esperar.
pix_quieto() {
  local pagador=$1 chave=$2 valor=$3 idem=$4
  shift 4
  http_quieto POST "/psp-$(psp_de "$pagador")/v1/payments" -H "$(auth)" \
    -H "Idempotency-Key: $idem" -H 'Content-Type: application/json' "$@" \
    -d "{\"pix_key\":\"$chave\",\"amount_cents\":$valor}"
}

# campo <nome>: valor de um campo de texto do JSON em CORPO (sem jq, para as
# consultas repetidas não dependerem de um container por chamada).
campo() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" <<<"$CORPO" | head -n 1; }

# consulta <pagador> <e2e>: GET do pagamento; resultado em HTTP_STATUS e CORPO.
consulta() { http_quieto GET "/psp-$(psp_de "$1")/v1/payments/$2" -H "$(auth)"; }

# estado <pagador> <e2e>: imprime o status do pagamento (PENDING, COMPLETED...).
estado() { consulta "$1" "$2"; campo status; }

# espera_final <pagador> <e2e> [segundos]: consulta até sair de PENDING.
# Deixa o pagamento final em CORPO.
espera_final() {
  local pagador=$1 e2e=$2 limite=${3:-30} fim_em s
  fim_em=$((SECONDS + limite))
  while ((SECONDS < fim_em)); do
    consulta "$pagador" "$e2e"
    s=$(campo status)
    if [[ $HTTP_STATUS == 200 && -n $s && $s != PENDING ]]; then return 0; fi
    sleep 0.2
  done
  return 1
}

# disjuntor: estado do circuit breaker do antifraude no psp-a.
disjuntor() {
  local v
  v=$(curl -s --max-time 5 "$PSP_A_OPS/metrics" |
    sed -n 's/^circuit_breaker_state{.*name="antifraude".*} \([0-9.]*\)$/\1/p')
  case "$v" in
    0) echo "fechado" ;;
    1) echo "meio-aberto" ;;
    2) echo "aberto" ;;
    *) echo "desconhecido" ;;
  esac
}

# auditor: a verificação do `make audit` (invariantes nos bancos), resumida.
auditor() {
  local saida rc
  mostra "docker compose exec auditor /app/auditor check --wait=60s"
  pausa
  saida=$(docker compose exec -T auditor /app/auditor check --wait=60s </dev/null)
  rc=$?
  jq -r '.invariants[] | "  \(if .ok then "ok   " else "FALHA" end) \(.name): \(.detail)"' <<<"$saida" 2>/dev/null ||
    printf '%s\n' "$saida"
  return "$rc"
}
