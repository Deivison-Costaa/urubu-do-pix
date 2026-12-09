#!/usr/bin/env bash
# Demo, parte 1 (Deivison): um Pix entre bancos pelo gateway, do início ao fim,
# com o trace distribuído no Jaeger e o painel no Grafana.
#
#   bash scripts/demo/1-pagamento.sh
source "$(dirname "$0")/comum.sh"

PAGADOR=cliente-a-001          # Carcará (ISPB 00000001)
CHAVE=cliente-b-002@urubu.pix  # Gavião (ISPB 00000002)
VALOR=1234                     # R$ 12,34

titulo "Parte 1: um Pix do Carcará para o Gavião"

passo "1. Login no Keycloak e saldo do pagador"
mostra "curl -X POST $KEYCLOAK/realms/urubu/protocol/openid-connect/token -d grant_type=password -d client_id=urubu-app -d username=$PAGADOR -d password=$SENHA"
pausa
entra "$PAGADOR"
ok "token JWT recebido (${#TOKEN_ATUAL} caracteres)"
http GET /psp-a/v1/me -H "$(auth)"
resposta '{owner_name, ispb, account_id, balance_cents}'
SALDO_ANTES=$(jq -r .balance_cents <<<"$CORPO")
info "saldo: $(reais "$SALDO_ANTES")"

passo "2. Pix de $(reais $VALOR) para $CHAVE"
IDEM=$(nova_chave)
# O gateway grava só 10% dos traces. O x-client-trace-id pede ao Envoy que
# grave este (client_sampling, 100% por padrão), e o traceparent fixa o id do
# trace; os serviços seguem a decisão do gateway (ParentBased).
TRACE=$(hex 16)
pix "$PAGADOR" "$CHAVE" "$VALOR" "$IDEM" -H "traceparent: 00-$TRACE-$(hex 8)-01" -H "x-client-trace-id: $TRACE"
resposta '{status, end_to_end_id, payee_ispb, amount_cents}'
if [[ $HTTP_STATUS != 202 ]]; then
  falha "esperava 202 Accepted"
  exit 1
fi
E2E=$(jq -r .end_to_end_id <<<"$CORPO")
printf 'IDEM=%s\nE2E=%s\nPAGADOR=%s\nCHAVE=%s\nVALOR=%s\nSALDO_ANTES=%s\n' \
  "$IDEM" "$E2E" "$PAGADOR" "$CHAVE" "$VALOR" "$SALDO_ANTES" >"$ESTADO"

passo "3. Acompanhar até o estado final"
mostra "curl $GATEWAY/psp-a/v1/payments/$E2E -H 'Authorization: Bearer \$TOKEN'   (a cada 200 ms)"
pausa
if espera_final "$PAGADOR" "$E2E" 30; then
  resposta '{status, end_to_end_id, completed_at}'
else
  falha "o pagamento não terminou em 30 s"
  exit 1
fi
STATUS=$(jq -r .status <<<"$CORPO")
if [[ $STATUS == COMPLETED ]]; then ok "EndToEndId $E2E: COMPLETED"; else falha "EndToEndId $E2E: $STATUS"; fi
info "saldo do pagador: $(reais "$SALDO_ANTES") -> $(reais "$(saldo "$PAGADOR")")"

passo "4. O mesmo pagamento no Jaeger e no Grafana"
mostra "curl $JAEGER/api/traces/$TRACE"
pausa
SPANS=0
for _ in $(seq 1 30); do
  T=$(curl -s --max-time 5 "$JAEGER/api/traces/$TRACE")
  SPANS=$(jq -r '.data[0].spans | length' <<<"$T" 2>/dev/null || echo 0)
  [[ $SPANS =~ ^[0-9]+$ && $SPANS -gt 0 ]] && break
  sleep 1
done
if [[ $SPANS =~ ^[0-9]+$ && $SPANS -gt 0 ]]; then
  ok "trace com $SPANS spans: $(jq -r '[.data[0].processes[].serviceName] | unique | join(", ")' <<<"$T")"
else
  falha "o trace ainda não chegou ao Jaeger"
fi
info "trace:  $JAEGER/trace/$TRACE"
info "painel: $GRAFANA/d/urubu-do-pix"

fim
