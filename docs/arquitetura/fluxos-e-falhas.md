# Fluxos, invariantes e falhas

Como um pagamento atravessa os serviços, como se desfaz, como o auditor prova que o dinheiro está certo e o que acontece quando algo quebra. Os contêineres estão no [nível 2](c4-containers.md); os componentes, em [c4-componentes-spi.md](c4-componentes-spi.md) e [c4-componentes-psp.md](c4-componentes-psp.md). Quando o texto e o código divergem, vale o código; o [contrato técnico](contratos.md) segue a mesma regra.

Sumário: [Fluxos](#fluxos-do-pagamento) · [Invariantes](#invariantes-e-como-são-verificados) · [Falhas](#modelo-de-falhas) · [Limites](#limites-conhecidos)

## Fluxos do pagamento

Convenção: cada retângulo colorido é **uma transação local** do PostgreSQL de um serviço. Nenhuma mensagem sai do serviço fora de uma transação: ela é gravada na **outbox** na mesma transação do estado, e o **relay** a publica depois (por isso a seta "relay publica" vem *depois* do retângulo).

### Caminho feliz

```mermaid
sequenceDiagram
    autonumber
    actor C as Cliente pagador
    participant G as gateway (Envoy + OPA)
    participant A as psp-a (pagador)
    participant D as dict
    participant F as antifraude
    participant K as Redpanda
    participant S as spi
    participant B as psp-b (recebedor)

    C->>G: POST /psp-a/v1/payments (Bearer JWT, Idempotency-Key)
    G->>G: valida JWT, consulta o OPA, rate limit
    G->>A: POST /v1/payments (mTLS CN=gateway, X-User)
    A->>D: GET /v1/keys/{chave} (X-Payer-Id)
    D-->>A: 200 com ISPB e conta do recebedor
    A->>F: POST /v1/score (circuit breaker e hedging)
    F-->>A: APPROVE
    rect rgba(80, 140, 255, 0.18)
        Note over A: TX 1 no pg-psp-a<br/>1. lock da conta (FOR UPDATE)<br/>2. INSERT payments PENDING (UNIQUE payer_account + Idempotency-Key)<br/>3. saldo menos o valor + ledger DEBIT<br/>4. INSERT outbox PaymentOrder (pix.orders)
    end
    A-->>G: 202 PaymentView PENDING
    G-->>C: 202
    A->>K: relay publica PaymentOrder em pix.orders (acks=all)
    K->>S: PaymentOrder
    rect rgba(80, 140, 255, 0.18)
        Note over S: TX 2 no pg-spi<br/>1. INSERT inbox (message_id)<br/>2. INSERT transfers AWAITING_ACCEPT, ON CONFLICT DO NOTHING, prazo agora + 10 s<br/>3. shard da reserva do pagador menos o valor (ou vários shards) + ledger HOLD<br/>4. INSERT outbox CreditRequest (pix.psp.00000002)
    end
    S->>K: relay publica CreditRequest em pix.psp.00000002
    K->>B: CreditRequest
    rect rgba(80, 140, 255, 0.18)
        Note over B: TX 3 no pg-psp-b<br/>1. INSERT inbox<br/>2. INSERT inbound_payments ACCEPTED (sem crédito)<br/>3. INSERT outbox CreditResponse aceita (pix.responses)
    end
    B->>K: relay publica CreditResponse em pix.responses
    K->>S: CreditResponse (accepted)
    rect rgba(80, 140, 255, 0.18)
        Note over S: TX 4 no pg-spi<br/>1. INSERT inbox<br/>2. SELECT transfers FOR UPDATE<br/>3. transfers SETTLED + ledger SETTLE<br/>4. INSERT outbox SettlementNotice PAYER e PAYEE<br/>5. shard da reserva do recebedor mais o valor (último passo)
    end
    S->>K: relay publica os avisos em pix.psp.00000001 e pix.psp.00000002
    K->>B: SettlementNotice PAYEE (SETTLED)
    rect rgba(80, 140, 255, 0.18)
        Note over B: TX 5 no pg-psp-b<br/>1. INSERT inbox<br/>2. SELECT inbound_payments FOR UPDATE<br/>3. saldo mais o valor + ledger CREDIT<br/>4. inbound COMPLETED (observa pix_e2e_latency_seconds)
    end
    K->>A: SettlementNotice PAYER (SETTLED)
    rect rgba(80, 140, 255, 0.18)
        Note over A: TX 6 no pg-psp-a<br/>1. INSERT inbox<br/>2. SELECT payments FOR UPDATE<br/>3. payments PENDING vira COMPLETED
    end
    C->>A: GET /psp-a/v1/payments/{e2e} (pelo gateway)
    A-->>C: 200 COMPLETED
```

Pontos que o diagrama resume e o código garante:

- **Idempotência no início:** repetir o `POST` com a mesma `Idempotency-Key` devolve o mesmo pagamento (HTTP 200) sem novo débito; o `INSERT ... ON CONFLICT DO NOTHING` na TX 1 cobre a corrida entre duas requisições simultâneas.
- **O recebedor não credita na TX 3.** O dinheiro só chega ao cliente recebedor na TX 5, depois de o SPI ter liquidado (TX 4).
- **Transferência interna** (pagador e recebedor no mesmo PSP): não há SPI; uma transação só trava as duas contas em ordem crescente de `account_id`, debita, credita e grava o pagamento `COMPLETED` (`Internal=true`). O antifraude também é consultado nesse caso.
- **Rejeições síncronas** (chave inexistente, saldo insuficiente, antifraude recusou ou indisponível acima do limite, pagar a si mesmo): o pagamento é gravado `REJECTED`, nada é debitado e a resposta é HTTP 422. DICT limitado devolve 429 com `Retry-After`; DICT fora devolve 503 e nada é gravado.

### Devolução por recusa do recebedor

O recebedor responde que não aceita (por exemplo, conta inexistente). O início é idêntico ao caminho feliz até a TX 2.

```mermaid
sequenceDiagram
    autonumber
    participant A as psp-a (pagador)
    participant K as Redpanda
    participant S as spi
    participant B as psp-b (recebedor)

    Note over A,S: início igual ao caminho feliz: TX 1 (débito + outbox) e TX 2 (HOLD + outbox)
    S->>K: relay publica CreditRequest em pix.psp.00000002
    K->>B: CreditRequest
    rect rgba(255, 130, 80, 0.18)
        Note over B: TX 3r no pg-psp-b<br/>1. INSERT inbox<br/>2. conta não existe: INSERT inbound_payments REJECTED (ACCOUNT_NOT_FOUND)<br/>3. INSERT outbox CreditResponse recusada
    end
    B->>K: relay publica CreditResponse (accepted=false) em pix.responses
    K->>S: CreditResponse
    rect rgba(255, 130, 80, 0.18)
        Note over S: TX 4r no pg-spi<br/>1. INSERT inbox<br/>2. SELECT transfers FOR UPDATE<br/>3. transfers REJECTED + ledger RELEASE<br/>4. INSERT outbox SettlementNotice PAYER e PAYEE (REJECTED)<br/>5. shard da reserva do pagador mais o valor
    end
    S->>K: relay publica os avisos REJECTED
    K->>B: SettlementNotice PAYEE (REJECTED)
    rect rgba(255, 130, 80, 0.18)
        Note over B: TX 5r no pg-psp-b<br/>1. INSERT inbox<br/>2. inbound já REJECTED: nenhum saldo muda
    end
    K->>A: SettlementNotice PAYER (REJECTED)
    rect rgba(255, 130, 80, 0.18)
        Note over A: TX 6r no pg-psp-a<br/>1. INSERT inbox<br/>2. SELECT payments FOR UPDATE<br/>3. saldo mais o valor + ledger REFUND<br/>4. payments PENDING vira REFUNDED
    end
```

### Devolução por timeout (recebedor não responde)

O recebedor está fora do ar ou lento. Quem decide é a varredura do SPI, com o relógio do banco (o prazo é gravado com `clock_timestamp()` e comparado com `now()`).

```mermaid
sequenceDiagram
    autonumber
    participant A as psp-a (pagador)
    participant K as Redpanda
    participant S as spi
    participant B as psp-b (recebedor)

    Note over A,S: início igual ao caminho feliz: TX 1 e TX 2 (prazo = agora + SPI_ACCEPT_TIMEOUT, 10 s)
    S->>K: relay publica CreditRequest em pix.psp.00000002
    K--xB: sem consumidor, a mensagem espera no tópico
    loop a cada 1 s
        S->>S: varredura de prazo (SPI_SWEEP_INTERVAL)
    end
    rect rgba(255, 130, 80, 0.18)
        Note over S: TX 4t no pg-spi (varredura)<br/>1. SELECT AWAITING_ACCEPT com accept_deadline vencido<br/>ORDER BY accept_deadline LIMIT 500 FOR UPDATE SKIP LOCKED<br/>2. transfers REJECTED (TIMEOUT) + ledger RELEASE<br/>3. INSERT outbox SettlementNotice PAYER e PAYEE<br/>4. shards das reservas dos pagadores, em ordem de (ISPB, shard)
    end
    S->>K: relay publica os avisos REJECTED (TIMEOUT)
    K->>A: SettlementNotice PAYER (REJECTED)
    rect rgba(255, 130, 80, 0.18)
        Note over A: TX 6t no pg-psp-a<br/>INSERT inbox, lock do pagamento,<br/>saldo mais o valor + ledger REFUND, REFUNDED
    end
    alt psp-b volta depois do prazo
        K->>B: CreditRequest (ainda na fila) e depois o aviso REJECTED
        Note over B: relógio já passou do prazo, então grava inbound REJECTED (TIMEOUT)<br/>e responde accepted=false. O aviso REJECTED que vem depois não muda nada
        B->>K: relay publica CreditResponse (accepted=false)
        K->>S: CreditResponse
        Note over S: transferência já REJECTED e resposta de recusa: nada a fazer
    else psp-b lento aceita tarde (pelo relógio dele ainda estava no prazo)
        B->>K: relay publica CreditResponse (accepted=true)
        K->>S: CreditResponse
        rect rgba(255, 130, 80, 0.18)
            Note over S: TX no pg-spi<br/>INSERT inbox, SELECT transfers FOR UPDATE (já REJECTED)<br/>aceite tardio: nenhum saldo muda<br/>INSERT outbox SettlementNotice PAYEE (REJECTED, TIMEOUT)
        end
        S->>K: relay reenvia o aviso REJECTED ao recebedor
        K->>B: SettlementNotice PAYEE (REJECTED)
        Note over B: inbound ACCEPTED vira REJECTED, sem crédito
    end
```

### O que cada transação local escreve

| TX | Serviço e banco | Dispara com | Escreve (na mesma transação) |
|---|---|---|---|
| 1 | psp-a, `pg-psp-a` | `POST /v1/payments` | trava a conta; `payments` PENDING; `accounts` −valor; `ledger_entries` DEBIT; `outbox` PaymentOrder |
| 2 | spi, `pg-spi` | PaymentOrder | `inbox`; `transfers` AWAITING_ACCEPT (prazo); `reserve_shards` −valor (um shard, ou vários); `ledger_entries` HOLD; `outbox` CreditRequest |
| 3 | psp-b, `pg-psp-b` | CreditRequest | `inbox`; `inbound_payments` ACCEPTED (ou REJECTED); `outbox` CreditResponse |
| 4 | spi, `pg-spi` | CreditResponse aceita | `inbox`; `transfers` SETTLED; `ledger_entries` SETTLE; `outbox` dois SettlementNotice; `reserve_shards` +valor (shard do EndToEndID) ao recebedor |
| 4r | spi, `pg-spi` | CreditResponse recusada | `inbox`; `transfers` REJECTED; `ledger_entries` RELEASE; `outbox` dois SettlementNotice; `reserve_shards` +valor (shard do EndToEndID) ao pagador |
| 4t | spi, `pg-spi` | varredura de prazo | como 4r, em lote, com os créditos em `reserve_shards` aplicados em ordem de (ISPB, shard) |
| 5 | psp-b, `pg-psp-b` | SettlementNotice PAYEE SETTLED | `inbox`; `inbound_payments` (garante o registro e o trava); `accounts` +valor; `ledger_entries` CREDIT; `inbound_payments` COMPLETED |
| 6 | psp-a, `pg-psp-a` | SettlementNotice PAYER SETTLED | `inbox`; `payments` COMPLETED |
| 6r | psp-a, `pg-psp-a` | SettlementNotice PAYER REJECTED | `inbox`; `accounts` +valor; `ledger_entries` REFUND; `payments` REFUNDED |

Reprocessar qualquer dessas mensagens não repete o efeito: a primeira instrução de cada transação consumidora é o `INSERT` na inbox (se o `message_id` já existe, a transação termina sem fazer nada), e as transições seguintes só acontecem a partir do estado esperado, sob lock de linha.

## Invariantes e como são verificados

O auditor (`internal/auditor`) lê, por mTLS, o `snapshot` do SPI e de cada PSP e, quando há repouso, as listas paginadas de transferências e pagamentos. Ele não toca nos bancos ([ADR-0005](../adr/0005-auditor-de-invariantes.md)). Seja T o `spi_meta.initial_total_cents` (hoje 3 × 50.000.000 centavos).

| Invariante | Quando | Regra | De onde vêm os números |
|---|---|---|---|
| `spi_conservation` | sempre | Σ reservas + valor bloqueado = T | `SPISnapshot`: `reserves`, `held_cents`, `initial_total_cents`. É verdadeira a todo instante porque o HOLD, o SETTLE e o RELEASE mudam reserva e transferência na mesma transação |
| `no_duplicate_settlement` | sempre | nenhum EndToEndID com mais de um lançamento `SETTLE` | `duplicate_settlements`, contado no razão do SPI |
| `psp_ledger_matches_balance` | sempre | em cada PSP, Σ lançamentos do razão = Σ saldos dos clientes | `PSPSnapshot`: `ledger_balance_cents`, `customer_balance_cents`. Saldo e lançamento só mudam juntos (`applyDelta`) |
| `global_conservation` | repouso | Σ saldos de clientes de todos os PSPs = T | Só vale em repouso: com um pagamento em voo, o débito do pagador já existe e o crédito do recebedor ainda não |
| `psp_backing` | repouso | para cada PSP, reserva no SPI = saldo agregado dos clientes do PSP | Lastro: o dinheiro dos clientes está na reserva do banco |
| `all_final` | repouso | nenhum `PENDING`, `ACCEPTED`, `AWAITING_ACCEPT`, valor bloqueado ou mensagem na outbox | Snapshots **e** listas, para não depender só da palavra do chamador |
| `cross_reconciliation` | repouso | `SETTLED` ⇔ pagador `COMPLETED` e recebedor `COMPLETED`; `REJECTED` ⇔ pagador `REFUNDED` e recebedor ausente ou `REJECTED`; todo `OUT` do PSP tem transferência no SPI; `INTERNAL` não existe no SPI; valores iguais nos dois lados | Listas por EndToEndID; o `REJECTED` do PSP (antes do débito) nunca chega ao SPI. Também compara as contagens dos snapshots com as das listas (`snapshot_list_mismatch`) |

Como o auditor evita falso alarme e falso aprovado:

1. **Snapshots consistentes por serviço:** transação `REPEATABLE READ` somente leitura.
2. **Repouso provado, não suposto:** duas leituras quiescentes e idênticas separadas por pelo menos 1 s; depois as listas; depois uma releitura final idêntica. Se o sistema se mexer, a prova recomeça.
3. **Sem repouso no prazo, não aprova:** com `wait` > 0 e sem repouso, as quatro invariantes de repouso saem como violadas (`not quiescent within <wait>`) e o relatório fica `ok=false`.
4. **Releitura das invariantes "sempre":** uma violação é relida até 2 vezes (com 300 ms de pausa) antes de ser reportada, já que os serviços são lidos em instantes diferentes.
5. **Total inicial zero não passa:** `spi_conservation` e `global_conservation` falham se T não estiver definido (0 = 0 não prova nada).

Onde roda: periodicamente a cada 15 s no contêiner `auditor` (métrica `auditor_invariant_ok{invariant}`, painel "Invariantes do auditor"); sob demanda em `GET /v1/report?wait=60s` (certificado `tester`) e em `make audit` (`auditor check --wait=60s`, código de saída 1 se falhar); e ao final de todo cenário e2e e de caos (`tests/testkit/auditor.go`).

**Garantias que não dependem do auditor (último nível de defesa, no esquema):**

| Garantia | Onde |
|---|---|
| Saldo de cliente nunca negativo | `CHECK (balance_cents >= 0)` em `accounts` (`internal/psp/migrations/0001_init.sql`) |
| Reserva nunca negativa | `CHECK (balance_cents >= 0)` em `reserve_shards` (`internal/spi/migrations/0002_reserve_shards.sql`) |
| Uma transferência por EndToEndID | `PRIMARY KEY` de `transfers` |
| No máximo um `HOLD`, um `RELEASE` e um `SETTLE` por EndToEndID | `UNIQUE (end_to_end_id, kind)` em `ledger_entries` do SPI |
| No máximo um `DEBIT`, um `CREDIT` e um `REFUND` por pagamento e conta | `UNIQUE (end_to_end_id, account_id, kind)` (parcial) em `ledger_entries` do PSP |
| Um pagamento por `Idempotency-Key` e pagador | `UNIQUE (payer_account, idempotency_key)` em `payments` |
| Estados válidos e coerentes | `CHECK` de `status`, `transfers_awaiting_has_deadline`, `transfers_settled_at` |

Os testes que usam o auditor como juiz: `tests/e2e/auditor_test.go`, `tests/e2e/idempotency_test.go` (C2) e todos os de `tests/chaos` (C4, C5, quedas). Os resultados medidos estão em [docs/resultados](../resultados/README.md).

## Modelo de falhas

Pressupostos: falha de parada (*crash-stop*) e de rede (partição, latência, perda de conexão); sem falha bizantina; relógios de contêineres no mesmo host. Os prazos da SAGA usam o relógio do banco do SPI.

| Falha | O que acontece | Mecanismo | Como é exercitado |
|---|---|---|---|
| **Queda do PSP pagador** (processo) | Pedidos em andamento falham (5xx do gateway); pagamentos já aceitos continuam. O que estava na outbox é publicado quando ele volta; avisos do SPI esperam no tópico `pix.psp.<ISPB>` | Outbox, offset só confirmado após o *handler*, inbox; o cliente repete o `POST` com a mesma `Idempotency-Key` e recebe o mesmo pagamento | Não há teste dedicado ao pagador; `TestPayeePSPCrash` derruba `psp-c`, que é pagador e recebedor |
| **Queda do PSP recebedor** | `CreditRequest` espera no tópico. O SPI rejeita por `TIMEOUT` depois de 10 s e o pagador recebe de volta (`REFUNDED`). Quando o PSP volta, vê o pedido vencido e o recusa | Varredura de prazo do SPI; relógio do PSP confere o `deadline`; aceite tardio só gera reenvio do aviso `REJECTED` | `TestPayeePSPCrash` (`docker kill` e `start` sob 30 pagamentos/s), `TestC4PartitionPayeePSP` |
| **Queda do SPI** | PSPs continuam aceitando pagamentos (débito e outbox são locais); as ordens ficam em `pix.orders` e nas outboxes. Ao voltar, o SPI consome o atraso. O prazo só começa a contar quando a ordem é processada, então não há timeouts em lote por causa da queda | Kafka como buffer durável; consumidor retoma do offset confirmado; `accept_deadline` gravado na TX 2 | `TestSPICrash` (`docker kill` aos 10 s, volta aos 20 s) |
| **Partição de rede SPI ↔ PSP** | O Kafka é o meio: mensagens esperam; nenhum estado fica inconsistente. Todo pagamento afetado precisa chegar a `COMPLETED` ou `REFUNDED` até 30 s depois de reconectar (C4) | Mesmo mecanismo das duas linhas acima | `TestC4PartitionPayeePSP` (tira o `psp-b` da rede `nucleo` por 20 s sob 40 pagamentos/s e cronometra a convergência) |
| **Mensagem duplicada (Kafka)** | Reentrega do mesmo `message_id`: a inbox ignora. Reenvio do mesmo fato com outro `message_id`: a guarda de estado e as chaves únicas impedem novo efeito. Ordem repetida no SPI: `ON CONFLICT DO NOTHING` e `spi_duplicate_orders_total` | [ADR-0009](../adr/0009-transactional-outbox-e-inbox.md) | `TestC2IdempotentSettlement` (12.000 reenvios), `TestIdempotencyOneThousandDeliveriesOfTheSameOrder`, `TestMixedRedeliveryKeepsInvariants` |
| **Requisição HTTP duplicada** | Mesma `Idempotency-Key` e mesmo pagador: HTTP 200 com o mesmo pagamento, sem novo débito, mesmo em corrida | `INSERT ... ON CONFLICT (payer_account, idempotency_key) DO NOTHING` na própria TX 1 | `TestIdempotencyKey`, `TestConcurrentSameIdempotencyKeyDebitsOnce` |
| **Mensagem fora de ordem ou atrasada** | Mensagens de um pagamento têm a mesma chave e vão para a mesma partição, em ordem. `SETTLED` sem `CreditRequest` prévio: o recebedor cria o registro e credita. Aceite depois do `TIMEOUT`: o SPI só reenvia o aviso | Chave = EndToEndID; guardas de estado | `TestPayeeSettledWithoutPriorCreditRequestCredits`, `TestDeadlineSweepRejectsAndLateAcceptOnlyResendsNotice` |
| **Mensagem inválida ou sem conserto** | Envelope inválido, tipo inesperado para o tópico, identidade que não confere, dado PostgreSQL inválido (classe 22), crédito para conta inexistente ou valor divergente: vai à `<tópico>.dlq` com `dlq_error` e `dlq_attempts`. Ninguém consome a DLQ (inspeção manual) | `messaging.Permanent`; `deadLetter` só confirma o offset depois de a DLQ confirmar | `TestHandleMessagePermanentErrors`, `TestPayeeSettledForUnknownAccountGoesToDLQ` |
| **Erro transitório no consumidor** (banco fora, deadlock) | Repete com backoff exponencial (100 ms a 5 s, jitter) **indefinidamente**; trava só a partição afetada; não vai à DLQ. É uma escolha: melhor travar e alertar do que descartar ordem de dinheiro | `MaxRetries = 0` no SPI e nos PSPs; `kafka_consumed_total{result="retry"}` | Testes de `pkg/messaging` |
| **Antifraude fora do ar** | Tentativas falham; após 5 falhas consecutivas ou 50% de falhas com ≥ 10 chamadas em 10 s o circuito abre e a chamada falha na hora. Até R$ 1.000,00: aprovado com `fraud_fallback=true`. Acima: 422 `FRAUD_CHECK_UNAVAILABLE`. Após 5 s, meio-aberto com 3 chamadas de teste | [ADR-0007](../adr/0007-resiliencia-circuit-breaker-hedging-proprios.md) | `TestC5AntifraudeDown` (desliga o proxy do Toxiproxy), `internal/psp/antifraude_test.go` |
| **Antifraude lento** | A segunda tentativa dispara após 80 ms; vale a primeira resposta; `psp_antifraude_hedges_total` sobe | `resilience.Hedge` | `TestHedgingUnderLatency` (latência de 250 ms ± 50 injetada no Toxiproxy) |
| **DICT fora do ar** | `GET` falha por erro de transporte: uma nova tentativa (timeout de 1 s cada) e depois HTTP 503 `UNAVAILABLE`; **nada é gravado nem debitado**. Não há circuit breaker no DICT. O registro de chaves é refeito em segundo plano até dar certo | `Retry` em `dict.go`; `KeyRegistrar` | `internal/psp/dict_test.go`, `service_test.go` (`TestCreatePaymentDictDownIsUnavailableAndNotStored`); sem teste de caos do DICT |
| **DICT limitando (429)** | O PSP repassa 429 com `Retry-After`; nada é gravado, o pagador pode tentar de novo | Token bucket por pagador e por PSP | `TestC6DictScanProtection` |
| **Redis fora ou travado** | O limitador falha aberto (`dict_ratelimit_errors_total`) e o cache cai para o PostgreSQL (`dict_cache_errors_total`); cada operação no Redis tem 300 ms e, depois de uma falha, o Redis é pulado por 1 s. A proteção anti-varredura fica desligada enquanto isso. Ao reiniciar, baldes recomeçam cheios e o cache começa frio | `redisGuard`, fail-open | `TestIntegration_RedisInalcancavelFailOpen`, `TestIntegration_RedisTravadoDegradaRapidoERecupera`, `TestIntegration_RunComRedisForaContinuaPronto` |
| **PostgreSQL reiniciado** | Transações em curso falham (5xx para quem estava no ar; o cliente repete com a mesma `Idempotency-Key`). O pool reconecta; o relay registra o erro e tenta de novo com backoff (50 ms a 2 s); o relay volta a consultar a fila (sem `LISTEN`, por polling de 10 ms); o consumidor repete; a varredura tenta no próximo tick; `/readyz` fica 503 até o banco responder | `pkg/db` (retry de transação, pool), `pkg/outbox/relay.go` | `TestPayerDatabaseRestart` (`docker restart pg-psp-a` sob carga) |
| **Redpanda fora** | Produtores e consumidores esperam; outboxes acumulam (`outbox_pending` sobe); o `/readyz` do PSP e do SPI fica 503 (verificação `kafka`), mas **a API do PSP continua aceitando pagamentos**, que ficam `PENDING` (o gateway não consulta o `/readyz`). Ao voltar, tudo drena | Outbox; retries do franz-go | Sem teste de caos dedicado |
| **Gateway, OPA ou Keycloak fora** | OPA fora: 503 (falha fechada), nunca libera. Keycloak fora: tokens já emitidos valem enquanto o JWKS estiver no cache do Envoy (300 s); novos logins falham. Gateway fora: nada entra; o resto do sistema segue | `ext_authz` com `failure_mode_allow: false`; `cache_duration: 300s` | Cenários de segurança em `tests/e2e`; sem caos desses três |
| **Crash entre publicar e marcar na outbox** | A mensagem sai duas vezes | Aceito; consumidor idempotente | Coberto pelos testes de duplicata |
| **Crash entre processar e confirmar o offset** | A mensagem é reentregue; a inbox impede o segundo efeito | `MarkProcessed` na mesma TX | Idem |
| **Aceite concorrente com a varredura** | A linha da transferência é decidida uma só vez, sob lock | `SELECT ... FOR UPDATE` na resposta e `FOR UPDATE SKIP LOCKED` na varredura | `TestSweepRacingWithResponses` |

## Limites conhecidos

Registrados aqui para o leitor não os descobrir sozinho; vários são escolhas de laboratório.

- **Sem alta disponibilidade no Compose:** uma instância por serviço, um nó de Redpanda com replicação 1, PostgreSQL sem réplica nem backup.
- **Zero Trust parcial:** listener do gateway em HTTP; Keycloak em `start-dev`; PostgreSQL, Redis e Redpanda sem TLS e sem autenticação forte, o que a segmentação de rede atenua: cada banco só é alcançável pela sua rede interna ([ADR-0003](../adr/0003-zero-trust-borda-e-rede.md)).
- **A inbox nunca é limpa** (só a outbox tem retenção) ([ADR-0009](../adr/0009-transactional-outbox-e-inbox.md)).
- **O DICT não tem circuit breaker** ([ADR-0007](../adr/0007-resiliencia-circuit-breaker-hedging-proprios.md)).
- **Relay da outbox: uma instância por banco**, requisito de ordem por chave.
- **O SPI é um ponto quente** e único. As reservas são divididas em 16 shards por participante ([ADR-0010](../adr/0010-particionamento-das-reservas-do-spi.md)), mas um HOLD que não cabe em um shard trava todos os shards do participante.
- **Canary (C7):** só no cluster `kind` separado; sem service mesh, o peso do canary é aproximado pelo número de réplicas.
- **Desempenho depende do disco do host:** os números oficiais de C1 a C7 são de uma máquina de referência ([docs/resultados](../resultados/README.md)). Num segundo hardware, um notebook com SSD de 512 GB e btrfs, fumaça, e2e e caos passaram, mas o C3 não: o p99 fim a fim foi a 3,4 s e 6,9 s em duas rodadas. A carga de 300 pagamentos/s gravou ~186 MB/s no disco e, depois de ~66 GB gravados, o disco mudou de regime (latência de flush 4× maior). O SPI, que faz um commit com fsync por mensagem, ficou três vezes mais lento no mesmo instante ([medição](../resultados/c3-carga-notebook-2026-11.txt)). Sustentar o C3 por mais de alguns minutos exige um disco que mantenha a escrita. O job `ambiente` do CI (Compose completo, fumaça e e2e) só roda no GitHub depois do envio.
- **Parâmetros não calibrados:** timeouts, limiares do breaker, tamanho das janelas e limites do DICT são os padrões do contrato.
