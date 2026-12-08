#!/usr/bin/env bash
# Roda UMA rodada da rampa em degraus (k6 dentro do cluster) com o coletor de evidências,
# e termina com o auditor completo.
#
#   bash deploy/k8s-stack/ramp.sh <rotulo> [ARGS]
#
#   <rotulo>   A (autoscaling desligado) ou B (ligado); só dá nome aos arquivos em docs/resultados/
#   Variáveis: STEPS="100,500,1000,1500,2000,2500,3000"  STEP_DURATION=2m  DOWN_DURATION=3m
#              TAIL_DURATION=3m  COOLDOWN=60 (s de coleta depois do k6)  OUT=docs/resultados
#
# Antes: PROFILE=scale bash deploy/k8s-stack/setup.sh && bash deploy/k8s-stack/autoscaling.sh install
# e, para a rodada B, bash deploy/k8s-stack/autoscaling.sh on (A: autoscaling.sh off).
# Gera: rampa-<rotulo>-evidencias.csv (a cada 10 s), -k6.txt, -degraus.csv e -auditor.txt.
set -euo pipefail
export MSYS_NO_PATHCONV=1

LABEL="${1:?uso: ramp.sh <rotulo>}"
STEPS="${STEPS:-100,500,1000,1500,2000,2500,3000}"
STEP_DURATION="${STEP_DURATION:-2m}"
DOWN_DURATION="${DOWN_DURATION:-3m}"
TAIL_DURATION="${TAIL_DURATION:-3m}"
COOLDOWN="${COOLDOWN:-60}"
CTX=kind-urubu-k8s
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
OUT="${OUT:-$ROOT/docs/resultados}"
K() { kubectl --context "$CTX" -n pix "$@"; }
secs() { case "$1" in *m) echo $(( ${1%m} * 60 ));; *s) echo "${1%s}";; *) echo "$1";; esac; }
native() { if command -v cygpath >/dev/null; then cygpath -m "$1"; else printf '%s' "$1"; fi; }

mkdir -p "$OUT"
TMP="$(mktemp -d)"
T0="$TMP/t0"
CSV="$OUT/rampa-$LABEL-evidencias.csv"
rm -f "$CSV.abort"

echo "==> compilando o coletor"
( cd "$ROOT" && go build -o "$(native "$TMP")/collector.exe" ./tests/load/collector )

echo "==> Job k6-ramp (STEPS=$STEPS, degrau $STEP_DURATION, descida $DOWN_DURATION, patamar $TAIL_DURATION)"
K delete job k6-ramp --ignore-not-found >/dev/null
kubectl --context "$CTX" kustomize --load-restrictor=LoadRestrictionsNone "$(native "$ROOT/deploy/k8s-stack/ramp")" \
  | sed -e "/name: STEPS$/{n;s|value: .*|value: \"$STEPS\"|}" \
        -e "/name: STEP_DURATION$/{n;s|value: .*|value: \"$STEP_DURATION\"|}" \
        -e "/name: DOWN_DURATION$/{n;s|value: .*|value: \"$DOWN_DURATION\"|}" \
        -e "/name: TAIL_DURATION$/{n;s|value: .*|value: \"$TAIL_DURATION\"|}" \
  | K apply -f - >/dev/null

echo "==> coletor -> $CSV"
"$TMP/collector.exe" -out "$(native "$CSV")" -t0-file "$(native "$T0")" -steps "$STEPS" \
  -step-seconds "$(secs "$STEP_DURATION")" -down-seconds "$(secs "$DOWN_DURATION")" \
  -tail-seconds "$(secs "$TAIL_DURATION")" -abort-job k6-ramp -max-nodes-gb "${MAX_NODES_GB:-12}" > "$TMP/collector.log" 2>&1 &
COLLECTOR=$!
trap 'kill $COLLECTOR 2>/dev/null || true' EXIT

echo "==> esperando o k6 terminar o setup (tokens) e iniciar a rampa"
for _ in $(seq 1 360); do
  if K logs job/k6-ramp 2>/dev/null | grep -q "running (" ; then date +%s > "$T0"; echo "rampa iniciada: $(date +%T)"; break; fi
  sleep 2
done

echo "==> rampa em andamento (acompanhe: tail -f $CSV)"
while :; do
  st=$(K get job k6-ramp -o jsonpath='{.status.succeeded}{"/"}{.status.failed}' 2>/dev/null || echo "/")
  case "$st" in 1/*|*/1) break;; esac
  [ -f "$CSV.abort" ] && echo "parada pelo coletor: $(cat "$CSV.abort") (k6 encerrando)"
  sleep 10
done

K logs job/k6-ramp > "$OUT/rampa-$LABEL-k6.txt" 2>&1 || true
sed -n '/=====CSV-DEGRAUS=====/,/=====FIM-CSV=====/p' "$OUT/rampa-$LABEL-k6.txt" | sed '1d;$d' > "$OUT/rampa-$LABEL-degraus.csv" || true
echo "==> coletando mais ${COOLDOWN}s (redução de réplicas)"
sleep "$COOLDOWN"
kill $COLLECTOR 2>/dev/null || true; trap - EXIT

echo "==> auditor completo (check --wait=180s, repetido até ficar quiescente: a fila do SPI pode levar minutos para drenar)"
: > "$OUT/rampa-$LABEL-auditor.txt"
for try in $(seq 1 12); do
  K exec deploy/auditor -- /app/auditor check --wait=180s > "$OUT/rampa-$LABEL-auditor.txt" 2>&1 || true
  grep -q '"quiescent": true' "$OUT/rampa-$LABEL-auditor.txt" && break
  echo "tentativa $try: ainda não quiescente"
done
grep -E '"quiescent"|"ok"' "$OUT/rampa-$LABEL-auditor.txt" | sort | uniq -c
echo "==> arquivos em $OUT: rampa-$LABEL-{evidencias.csv,k6.txt,degraus.csv,auditor.txt}"
