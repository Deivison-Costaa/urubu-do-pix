# C4 nível 3: componentes do SPI

O SPI é o liquidante central: mantém as contas de reserva dos bancos e orquestra a SAGA de cada pagamento entre bancos ([ADR-0001](../adr/0001-saga-orquestrada-pelo-spi.md)). Este nível abre o contêiner `spi` do [nível 2](c4-containers.md). Os diagramas usam os nomes dos arquivos reais. Quando o texto e o código divergem, vale o código; o [contrato técnico](contratos.md) segue a mesma regra.

## Componentes

```mermaid
flowchart TB
    audc(["auditor ou tester<br/>HTTPS mTLS"])
    subgraph spi["Contêiner spi (internal/spi, pkg/*)"]
        api["API de auditoria<br/>api.go, audit.go<br/>snapshot e transfers"]
        cons["Consumer Kafka<br/>pkg/messaging<br/>grupo spi, retry infinito"]
        disp["HandleMessage<br/>service.go<br/>despacha por tópico e tipo"]
        ord["HandleOrder<br/>orders.go, validate.go<br/>inbox, transfers, HOLD, CreditRequest"]
        resp["HandleResponse<br/>responses.go<br/>lock, SETTLE ou RELEASE, avisos"]
        sweep["Varredura de prazo<br/>sweep.go<br/>a cada 1 s, SKIP LOCKED, lote de 500"]
        st["Repositório e razão<br/>store.go<br/>insertTransfer, holdReserve, reserveDeltas"]
        boot["Bootstrap<br/>bootstrap.go<br/>reservas iniciais, uma vez"]
        gauge["Gauges de reserva<br/>run.go<br/>spi_reserve_balance_cents"]
        relay["Relay da outbox<br/>pkg/outbox"]
    end
    pg[("pg-spi<br/>reserve_shards, spi_meta, transfers,<br/>ledger_entries, outbox, inbox")]
    rpx[("redpanda")]

    audc --> api
    api -->|"SQL, REPEATABLE READ"| pg
    rpx -->|"pix.orders, pix.responses"| cons
    cons --> disp
    disp --> ord
    disp --> resp
    ord --> st
    resp --> st
    sweep --> st
    st -->|"TX única por mensagem"| pg
    boot -->|"advisory lock, uma vez"| pg
    gauge -->|"SQL, a cada 2 s"| pg
    relay -->|"lê a outbox"| pg
    relay -->|"CreditRequest e SettlementNotice"| rpx
```

| Componente | Arquivos | O que faz |
|---|---|---|
| Consumer | `pkg/messaging/consumer.go`, `worker.go` | Grupo `spi`, tópicos `pix.orders` e `pix.responses`. Um *worker* por partição; commit só depois do *handler*; `MaxRetries = 0` (retry infinito com backoff de 100 ms a 5 s e jitter) para não descartar ordem de dinheiro; DLQ só para erro `Permanent`. |
| HandleMessage | `service.go` | Decodifica o envelope; tipo inesperado para o tópico ou envelope inválido vira erro permanente (DLQ). Erro PostgreSQL da classe 22 (dado inválido) também. |
| HandleOrder | `orders.go`, `validate.go` | Numa transação: inbox → `INSERT transfers ... ON CONFLICT DO NOTHING` → `validateOrder` → `holdReserve` (caminho rápido: um comando que debita o primeiro shard livre que cobre o valor e grava o `HOLD`; se nenhum shard cobre, o caminho lento junta vários shards) → outbox `CreditRequest` com prazo. Inválida ou sem reserva: `REJECTED` e aviso ao pagador, sem hold. |
| HandleResponse | `responses.go` | Inbox → `SELECT ... FOR UPDATE` na transferência → decide pelo estado atual: `SETTLE`, `RELEASE`, nada a fazer ou reenvio do aviso `REJECTED` (aceite tardio). Resposta de quem não é o recebedor da transferência é ignorada. |
| Varredura | `sweep.go` | Rejeita por `TIMEOUT` as `AWAITING_ACCEPT` vencidas, em lotes, com `FOR UPDATE SKIP LOCKED`: a linha é decidida uma única vez, entre a varredura e uma resposta concorrente. Falha é logada e tentada no próximo tick. |
| Repositório | `store.go` | `finishTransfer` com guarda `status = 'AWAITING_ACCEPT'`; `reserveDeltas` agrega os créditos por (ISPB, shard) e os aplica nos shards só no fim da transação, em ordem crescente (sem deadlock). |
| Bootstrap | `bootstrap.go` | Cria os shards das reservas, lançamentos `INITIAL` e `spi_meta.initial_total_cents` numa transação, sob `pg_advisory_xact_lock`; se já inicializado, só avisa quando a configuração diverge. |
| API | `api.go`, `audit.go` | `GET /internal/v1/audit/snapshot` e `/transfers?after=&limit=` (só `auditor`/`tester`). |

Ordem de locks do SPI (para evitar deadlock): linha da transferência primeiro; depois os shards das reservas em ordem crescente de (ISPB, shard). No HOLD, o caminho rápido não espera por shard algum (`FOR UPDATE SKIP LOCKED` sob `SAVEPOINT`), e o caminho lento trava todos os shards de um participante em ordem. SETTLE e RELEASE creditam um shard como último passo antes do `COMMIT`, para segurar o lock o mínimo possível. Detalhes e prova em [ADR-0010](../adr/0010-particionamento-das-reservas-do-spi.md).

## Estados da transferência (`transfers`)

```mermaid
stateDiagram-v2
    direction LR
    [*] --> AWAITING_ACCEPT : HOLD na reserva do pagador
    [*] --> REJECTED : ordem inválida ou reserva insuficiente, sem hold
    AWAITING_ACCEPT --> SETTLED : CreditResponse aceita, SETTLE
    AWAITING_ACCEPT --> REJECTED : recusa ou prazo vencido, RELEASE
    SETTLED --> [*]
    REJECTED --> [*]
```

Só `AWAITING_ACCEPT` tem dinheiro bloqueado. A atualização de estado tem a guarda `WHERE status = 'AWAITING_ACCEPT'`; uma transferência final nunca é alterada de novo.

O caminho de cada mensagem pelo SPI, transação por transação, e o que acontece quando algo falha estão em [fluxos-e-falhas.md](fluxos-e-falhas.md).
