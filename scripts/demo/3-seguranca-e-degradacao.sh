#!/usr/bin/env bash
# Demo, parte 3 (Herlan): a borda recusa quem não se autentica, o DICT barra
# a varredura de chaves e, com o antifraude fora, o circuit breaker abre e o
# Pix pequeno continua passando em contingência.
#
#   bash scripts/demo/3-seguranca-e-degradacao.sh
source "$(dirname "$0")/comum.sh"

PAGADOR=cliente-a-001
CHAVE=cliente-c-001@urubu.pix # Coruja (ISPB 00000003)
PEQUENO=5000                  # R$ 50,00: abaixo do limite de contingência (R$ 1.000)
GRANDE=500000                 # R$ 5.000,00: acima do limite

titulo "Parte 3: segurança na borda e degradação controlada"

passo "1. Pix sem token"
http POST /psp-a/v1/payments -H "Idempotency-Key: $(nova_chave)" \
  -H 'Content-Type: application/json' -d "{\"pix_key\":\"$CHAVE\",\"amount_cents\":$PEQUENO}"
resposta
if [[ $HTTP_STATUS == 401 ]]; then ok "401: o gateway recusou antes de chegar ao banco"; else falha "esperava 401, veio $HTTP_STATUS"; fi

passo "2. Varredura de chaves no DICT (mTLS com o certificado do psp-a)"
# Roda dentro da rede nucleo, como um PSP de verdade: o DICT não sai pela borda.
VARREDOR="varredor-$(hex 3)"
# shellcheck disable=SC2016 # o script roda no sh do container, que expande as variáveis
SCRIPT='for i in $(seq 1 49); do
  code=$(curl -s -o /dev/null -D /tmp/h -w "%{http_code}" $TLS -H "X-Payer-Id: $VARREDOR" "https://dict:8443/v1/keys/chave-$i-$SUFIXO@varredura.pix")
  printf "%s " "$code"
  if [ "$code" = 429 ]; then
    echo; echo "bloqueada na tentativa $i ($(grep -i ^retry-after /tmp/h | tr -d "\r"))"
    legit=$(curl -s -o /dev/null -w "%{http_code}" $TLS -H "X-Payer-Id: outro-pagador" "https://dict:8443/v1/keys/cliente-a-001@urubu.pix")
    echo "consulta legítima de outro pagador: $legit"
    exit 0
  fi
done
echo; echo "nenhum 429 em 49 consultas"; exit 1'
mostra "docker run --network ${PROJETO}_nucleo -v ./deploy/certs:/certs $IMAGEM_CURL: até 49 × curl --cert psp-a.crt -H 'X-Payer-Id: $VARREDOR' https://dict:8443/v1/keys/<chave inexistente>"
pausa
if docker run --rm --network "${PROJETO}_nucleo" -v "$RAIZ_DOCKER/deploy/certs:/certs:ro" \
  -e TLS="--cacert /certs/ca.crt --cert /certs/psp-a.crt --key /certs/psp-a.key" \
  -e VARREDOR="$VARREDOR" -e SUFIXO="$(hex 3)" \
  --entrypoint sh "$IMAGEM_CURL" -c "$SCRIPT" </dev/null | sed 's/^/  /'; then
  ok "404 para chave inexistente até o balde esvaziar; depois, 429 só para o varredor"
else
  falha "a varredura não foi bloqueada"
fi

passo "3. O antifraude sai do ar"
entra "$PAGADOR"
executa docker compose stop antifraude
info "disjuntor do antifraude no psp-a: $(disjuntor)"
mostra "curl -X POST $GATEWAY/psp-a/v1/payments ... '{\"pix_key\":\"$CHAVE\",\"amount_cents\":$PEQUENO}'   (até o disjuntor abrir)"
pausa
ENVIADOS=0
CONTINGENCIA=0
for i in $(seq 1 8); do
  pix_quieto "$PAGADOR" "$CHAVE" "$PEQUENO" "$(nova_chave)"
  ENVIADOS=$i
  if [[ $HTTP_STATUS == 202 && $(jq -r .fraud_fallback <<<"$CORPO") == true ]]; then
    CONTINGENCIA=$((CONTINGENCIA + 1))
  fi
  info "Pix $i de $(reais $PEQUENO): HTTP $HTTP_STATUS $(jq -c '{status, fraud_fallback}' <<<"$CORPO")  disjuntor: $(disjuntor)"
  [[ $(disjuntor) == aberto ]] && break
done
if [[ $(disjuntor) == aberto ]]; then ok "o disjuntor abriu: o psp-a parou de chamar o antifraude"; else falha "o disjuntor não abriu"; fi
if ((CONTINGENCIA == ENVIADOS)); then
  ok "os $ENVIADOS Pix de $(reais $PEQUENO) foram aprovados em contingência (fraud_fallback=true)"
else
  falha "só $CONTINGENCIA de $ENVIADOS Pix de $(reais $PEQUENO) aprovados em contingência"
fi

passo "4. Com o antifraude fora, um Pix de $(reais $GRANDE)"
pix "$PAGADOR" "$CHAVE" "$GRANDE" "$(nova_chave)"
resposta '{status, reason, fraud_fallback}'
if [[ $HTTP_STATUS == 422 ]]; then ok "422: acima do limite, recusado sem antifraude"; else falha "esperava 422, veio $HTTP_STATUS"; fi
mostra "curl $PSP_A_OPS/metrics | grep circuit_breaker_state"
curl -s --max-time 5 "$PSP_A_OPS/metrics" | grep '^circuit_breaker_state' | sed 's/^/  /'

passo "5. O antifraude volta"
executa docker compose start antifraude
info "Passados 5 s, o disjuntor deixa passar uma amostra (meio-aberto) e fecha quando ela dá certo."

fim
