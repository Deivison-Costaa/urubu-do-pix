#!/usr/bin/env bash
# Demo, parte 2 (Giancarlo): a mesma requisição repetida não paga duas vezes,
# e a queda do PSP recebedor não cria nem some com dinheiro.
#
#   bash scripts/demo/2-idempotencia-e-queda.sh
# Repete o Pix da parte 1; rodada sozinha, faz o primeiro Pix antes.
source "$(dirname "$0")/comum.sh"

PAGADOR=cliente-a-001
RECEBEDORES=(cliente-b-003 cliente-b-004 cliente-b-005 cliente-b-006 cliente-b-007)
VALOR_QUEDA=100 # R$ 1,00 cada

titulo "Parte 2: idempotência e queda do banco recebedor"
entra "$PAGADOR"

if [[ -f $ESTADO ]]; then
  # shellcheck disable=SC1090
  . "$ESTADO"
  info "Repetindo o Pix da parte 1: $E2E (Idempotency-Key $IDEM)"
else
  CHAVE=cliente-b-002@urubu.pix
  VALOR=1234
  IDEM=$(nova_chave)
  SALDO_ANTES=$(saldo "$PAGADOR")
  pix_quieto "$PAGADOR" "$CHAVE" "$VALOR" "$IDEM"
  E2E=$(jq -r .end_to_end_id <<<"$CORPO")
  espera_final "$PAGADOR" "$E2E" 30 || true
  info "Pix de $(reais "$VALOR") criado agora: $E2E (Idempotency-Key $IDEM)"
fi

passo "1. A mesma requisição de novo, com a mesma Idempotency-Key"
pix "$PAGADOR" "$CHAVE" "$VALOR" "$IDEM"
resposta '{status, end_to_end_id, amount_cents}'
REPETIDO=$(jq -r .end_to_end_id <<<"$CORPO")
if [[ $HTTP_STATUS == 200 ]]; then ok "HTTP 200: devolveu o pagamento que já existia"; else falha "esperava HTTP 200, veio $HTTP_STATUS"; fi
if [[ $REPETIDO == "$E2E" ]]; then ok "mesmo EndToEndId: $E2E"; else falha "EndToEndId diferente: $REPETIDO"; fi
http_quieto GET /psp-a/v1/statement?limit=200 -H "$(auth)"
DEBITOS=$(jq --arg e "$E2E" '[.[] | select(.end_to_end_id == $e and .kind == "DEBIT")] | length' <<<"$CORPO")
if [[ $DEBITOS == 1 ]]; then ok "extrato: um único débito para $E2E"; else falha "extrato: $DEBITOS débitos para $E2E"; fi
info "saldo do pagador: $(reais "$SALDO_ANTES") antes do Pix, $(reais "$(saldo "$PAGADOR")") agora"

passo "2. O banco recebedor (Gavião, psp-b) sai do ar"
executa docker compose stop psp-b
mostra "5 × curl -X POST $GATEWAY/psp-a/v1/payments -H 'Idempotency-Key: <nova>' -d '{\"pix_key\":\"cliente-b-00{3..7}@urubu.pix\",\"amount_cents\":$VALOR_QUEDA}'"
pausa
E2ES=()
for r in "${RECEBEDORES[@]}"; do
  pix_quieto "$PAGADOR" "$r@urubu.pix" "$VALOR_QUEDA" "$(nova_chave)"
  e=$(jq -r '.end_to_end_id // empty' <<<"$CORPO")
  info "Pix de $(reais $VALOR_QUEDA) para $r@urubu.pix: HTTP $HTTP_STATUS $(jq -r .status <<<"$CORPO") $e"
  [[ -n $e ]] && E2ES+=("$e")
done
sleep 2
for e in "${E2ES[@]}"; do
  info "$e: $(estado "$PAGADOR" "$e")"
done
info "O SPI reservou o valor e espera o aceite do Gavião (prazo de 10 s)."
info "Sem resposta no prazo, ele devolve o valor ao pagador (REFUNDED)."

passo "3. O Gavião volta"
executa docker compose start psp-b
for e in "${E2ES[@]}"; do
  if espera_final "$PAGADOR" "$e" 90; then
    info "$e: $(jq -r '[.status, (.reason // "")] | join(" ")' <<<"$CORPO")"
  else
    falha "$e: ainda PENDING depois de 90 s"
  fi
done
info "Cada Pix terminou num estado final: liquidado ou devolvido, nunca os dois."

passo "4. O auditor confere os invariantes nos bancos de todos os serviços"
if auditor; then ok "auditor: nenhum centavo criado ou perdido"; else falha "auditor encontrou violação"; fi

fim
