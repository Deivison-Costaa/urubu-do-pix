# C4 nível 3: componentes do PSP

Os três bancos (`psp-a`, `psp-b` e `psp-c`) rodam o mesmo binário, cada um com o seu banco de dados, ISPB e certificado ([stack: PostgreSQL](stack.md#postgresql)). Este nível abre um deles. Os diagramas usam os nomes dos arquivos reais. Quando o texto e o código divergem, vale o código; o [contrato técnico](contratos.md) segue a mesma regra.

## Componentes

```mermaid
flowchart TB
    gwc(["gateway ou tester<br/>HTTPS mTLS"])
    audc(["auditor ou tester<br/>HTTPS mTLS"])

    subgraph psp["Contêiner psp (internal/psp, pkg/*)"]
        api["API HTTP<br/>api.go, audit.go<br/>RequirePeers por CN"]
        svc["Service.CreatePayment<br/>service.go<br/>valida, idempotência, orquestra"]
        dictc["DictClient<br/>dict.go<br/>timeout 1 s, 1 retry só em erro de rede"]
        afc["AntifraudeClient<br/>antifraude.go<br/>circuit breaker por fora, hedging por dentro"]
        store["PGStore<br/>store.go<br/>CreateExternal, CreateInternal, RecordRejected"]
        auditc["Audit<br/>audit.go<br/>snapshot REPEATABLE READ e listas"]
        eh["EventHandler<br/>consumer.go<br/>CreditRequest e SettlementNotice"]
        cons["Consumer Kafka<br/>pkg/messaging<br/>um worker por partição, retry, DLQ"]
        relay["Relay da outbox<br/>pkg/outbox<br/>polling de 10 ms, lote de 500"]
        reg["KeyRegistrar<br/>registrar.go<br/>PUT idempotente das chaves"]
        boot["Seed e Migrate<br/>seed.go, migrate.go"]
    end
    pg[("Postgres do PSP<br/>accounts, payments, inbound_payments,<br/>ledger_entries, pix_keys, outbox, inbox")]
    dictx["dict"]
    toxx["toxiproxy e antifraude"]
    rpx[("redpanda")]

    gwc --> api
    audc --> api
    api --> svc
    api --> auditc
    svc --> dictc
    svc --> afc
    svc --> store
    dictc -->|"HTTPS mTLS"| dictx
    afc -->|"HTTPS mTLS"| toxx
    store -->|"TX: estado, razão, outbox"| pg
    auditc -->|"SQL, somente leitura"| pg
    cons --> eh
    eh -->|"TX: inbox, estado, outbox"| pg
    relay -->|"lê a outbox, marca published_at"| pg
    relay -->|"Kafka, acks=all"| rpx
    rpx -->|"Kafka, fetch"| cons
    reg --> dictc
    reg -->|"pix_keys.registered_at"| pg
    boot -->|"na subida"| pg
```

| Componente | Arquivos | O que faz |
|---|---|---|
| API HTTP | `internal/psp/api.go`, `audit.go` | Rotas `GET /v1/me`, `GET /v1/statement`, `GET /v1/payments/{e2e}`, `POST /v1/payments` (só `gateway`/`tester`) e `GET /internal/v1/audit/*` (só `auditor`/`tester`). Lê `X-User`; traduz erros para o formato `contracts.ErrorBody`. |
| Service | `service.go` | Valida a entrada, busca a conta do usuário, procura a `Idempotency-Key` (caminho rápido), resolve a chave no DICT, consulta o antifraude e chama o `Store`. A gravação roda com `context.WithoutCancel` e prazo de 10 s: depois da aprovação, o cliente desistir não deve deixar a dúvida "debitou?". |
| DictClient | `dict.go` | `GET`/`PUT /v1/keys/{key}`. Timeout de 1 s por tentativa e **uma** nova tentativa só em erro de transporte (404 e 429 são respostas definitivas). **Sem circuit breaker.** |
| AntifraudeClient | `antifraude.go`, `pkg/resilience` | `CircuitBreaker.Execute(Hedge(attempt))`. Timeout de 300 ms por tentativa, segunda tentativa após 80 ms. Qualquer falha vira *fallback* por valor em `Service.checkFraud`. |
| PGStore | `store.go` | Toda escrita de dinheiro, cada uma numa transação (detalhes em [fluxos-e-falhas.md](fluxos-e-falhas.md#caminho-feliz)). `lockBalance` usa `SELECT ... FOR UPDATE`; `applyDelta` grava saldo e lançamento juntos. |
| Audit | `audit.go` | Snapshot (`REPEATABLE READ`, somente leitura) e listas paginadas por EndToEndID. |
| EventHandler | `consumer.go` | `onCreditRequest` (aceita sem creditar), `onPayeeNotice` (credita ou cancela o aceite), `onPayerNotice` (conclui ou devolve). Em cada um: `MarkProcessed` na inbox, lock da linha e transição guardada por estado. Contradições do SPI viram `psp_protocol_violations_total`. |
| Consumer / Relay | `pkg/messaging`, `pkg/outbox` | Compartilhados com o SPI (ver [c4-componentes-spi.md](c4-componentes-spi.md)). |
| KeyRegistrar | `registrar.go` | Registra no DICT as chaves ainda sem `registered_at`, até 8 PUTs em paralelo; a cada 2 s enquanto restar chave, a cada 30 s depois. A *readiness* `dict_keys` só fica verde quando não resta chave pendente. |
| Seed e Migrate | `seed.go`, `migrate.go`, `migrations/0001_init.sql` | Cria 50 contas com R$ 10.000,00 na primeira subida (sob *advisory lock*), com lançamento `SEED`. |
| Run | `run.go` | Liga tudo e roda relay, consumidor, registrador e API como componentes: se um cair, os outros são cancelados e o processo sai. |

## Estados do pagamento de saída (`payments`)

```mermaid
stateDiagram-v2
    direction LR
    [*] --> PENDING : cliente debitado e ordem na outbox
    [*] --> REJECTED : recusa antes do débito
    [*] --> COMPLETED : transferência interna
    PENDING --> COMPLETED : aviso SETTLED
    PENDING --> REFUNDED : aviso REJECTED, valor devolvido
    COMPLETED --> [*]
    REFUNDED --> [*]
    REJECTED --> [*]
```

`REJECTED` nasce nesse estado e nunca chega ao SPI: chave inexistente, saldo insuficiente, antifraude recusou (`FRAUD_SUSPECTED`) ou indisponível acima do limite (`FRAUD_CHECK_UNAVAILABLE`), pagamento a si mesmo. Um aviso `SETTLED` para um pagamento `REFUNDED` ou `REJECTED`, ou `REJECTED` para um `COMPLETED`, é violação de protocolo: registra e não mexe em saldo.

## Estados do pagamento de entrada (`inbound_payments`)

```mermaid
stateDiagram-v2
    direction LR
    [*] --> ACCEPTED : CreditRequest com conta existente e prazo ok
    [*] --> REJECTED : CreditRequest recusado ou aviso REJECTED sem pedido prévio
    [*] --> COMPLETED : aviso SETTLED sem pedido prévio
    ACCEPTED --> COMPLETED : aviso SETTLED, credita
    ACCEPTED --> REJECTED : aviso REJECTED
    REJECTED --> COMPLETED : aviso SETTLED após rejeição, credita e registra violação
    COMPLETED --> [*]
    REJECTED --> [*]
```

O crédito ao cliente acontece somente na passagem para `COMPLETED`, e uma vez só (inbox, lock da linha e índice único do razão). O SPI é a autoridade: se ele diz `SETTLED`, o PSP credita mesmo que tenha rejeitado antes (a reserva já mudou de dono), e anota a anomalia em `psp_protocol_violations_total`.
