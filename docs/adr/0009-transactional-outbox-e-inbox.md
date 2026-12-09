# ADR-0009: Transactional Outbox + Inbox para entrega at-least-once com efeito exatamente uma vez

- **Status:** Aceito
- **Data:** 2026-10-08 (decisão do produtor revisada em 2026-10-09, ver a seção final)
- **Responsável:** Giancarlo Silveira Cavalcante
- **Relacionados:** [ADR-0002](0002-mensageria-redpanda.md), [ADR-0001](0001-saga-orquestrada-pelo-spi.md), [stack: PostgreSQL](../arquitetura/stack.md#postgresql), [ADR-0010](0010-particionamento-das-reservas-do-spi.md)

## Contexto

Cada passo da SAGA precisa **mudar o estado no banco do serviço e enviar uma mensagem ao Kafka**. São dois sistemas sem transação em comum (*dual write*):

- se o serviço grava e cai antes de publicar, o dinheiro é debitado e a ordem nunca sai;
- se publica e a gravação desfaz, existe uma mensagem sobre algo que não aconteceu.

Do lado do consumo, o Kafka entrega *at-least-once*: um rebalance, uma queda antes do commit do offset ou um reenvio do remetente repetem a mesma mensagem, e repetir um crédito cria dinheiro (critério C2: 0 liquidações duplicadas em 10.000 reenvios).

## Decisão

**Lado produtor: Transactional Outbox** (`pkg/outbox`).

- A mensagem é gravada na tabela `outbox` do próprio banco, **na mesma transação** que muda o estado do negócio (`outbox.EnqueueEnvelope`). O `traceparent` do contexto vai junto, nos cabeçalhos.
- Um **relay** em cada instância do serviço lê as linhas não publicadas em ordem de `id` (`SELECT ... FOR UPDATE SKIP LOCKED`, lote de 500), publica com `ProduceSync` (produtor idempotente, `acks=all`) e só então marca `published_at`, na mesma transação do `SELECT`. As linhas publicadas são apagadas depois de 1 h.
- **Várias réplicas, um lote por vez:** o primeiro passo da transação do lote é `pg_try_advisory_xact_lock`, com uma chave por banco. A réplica que não consegue o lock desiste e espera `PollInterval` (`outbox_relay_lock_contended_total`). Assim só um lote por banco está em voo, e o lote seguinte só começa depois de o anterior estar confirmado no broker e no banco: a ordem por `id`, e portanto por chave, vale com qualquer número de réplicas (`TestMultipleRelaysPreserveGlobalOrder`).
- O relay **não usa `LISTEN/NOTIFY`**. A transação de negócio só faz o `INSERT`, e o relay descobre as mensagens novas por **polling adaptativo**: depois de um lote não vazio, consulta de novo na hora; com a fila vazia, dorme `PollInterval` (10 ms) e faz uma consulta `SELECT EXISTS` sem transação, que o planejador resolve no índice parcial das linhas não publicadas.
- Se o processo cair entre publicar e marcar, a mensagem sai de novo: isso é aceito, e é por isso que o consumidor é idempotente.

**Lado consumidor: Inbox + guarda de estado** (duas defesas independentes, na mesma transação do efeito).

1. **Inbox:** `outbox.MarkProcessed` insere `(consumer, message_id)`; se já existia, o *handler* devolve `nil` sem fazer nada.
2. **Guarda de estado sob lock:** as transições só acontecem a partir do estado esperado (`FOR UPDATE` na linha; só `AWAITING_ACCEPT` vira `SETTLED/REJECTED`, só `ACCEPTED` vira `COMPLETED`, só `PENDING` vira `COMPLETED/REFUNDED`). Isso cobre o remetente que reenvia o mesmo fato **com outro `message_id`**.

Reforços no banco: `transfers.end_to_end_id` é chave primária (a ordem repetida cai em `ON CONFLICT DO NOTHING`), `UNIQUE (end_to_end_id, kind)` no razão do SPI, `UNIQUE (end_to_end_id, account_id, kind)` no razão do PSP e `UNIQUE (payer_account, idempotency_key)` em `payments`. O offset só é confirmado depois de o *handler* concluir.

## Alternativas consideradas

| Alternativa | Por que não |
|---|---|
| Publicar no Kafka dentro da transação (sem outbox) | Não resolve o *dual write*: perde ou fabrica mensagens conforme o ponto da falha. |
| Transações do Kafka (*exactly-once* de leitura-processa-escrita) | Cobrem Kafka → Kafka, não o efeito no PostgreSQL. |
| CDC com Debezium lendo o WAL (outbox "pura") | Elimina o relay e o *polling*, mas exige Kafka Connect, replicação lógica e mais contêineres; pesado para o Compose. Pode ser a evolução se o relay virar gargalo. |
| `LISTEN/NOTIFY` (`pg_notify` na transação de negócio, como na primeira versão) | **Rejeitada na revisão de 2026-10-09.** Cada commit que emite NOTIFY pega um lock global do banco até depois do fsync, e os commits com outbox ficaram serializados: 1.576 commits/s, p50 19,5 ms, p99 31,7 ms, com ~28 de 32 sessões em `Lock:object`. Sem o NOTIFY, 6.535 commits/s (4,1×). Ver a seção de revisão. |
| Só *polling* da outbox, sem `NOTIFY` | **Escolhida na revisão de 2026-10-09.** O intervalo de consulta vira o piso de latência da entrega em fila ociosa (até `PollInterval`, 10 ms). O custo é uma consulta barata por intervalo, sem transação nem lock. |
| Só deduplicar por chave natural (sem inbox) | Funciona para criar a transferência (PK), mas não é genérico para todo efeito (crédito, estorno). Usamos as duas camadas: defesa em profundidade. |
| "Exatamente uma vez" na entrega | Não existe de forma geral; assumimos *at-least-once* e tornamos o efeito idempotente. |

## Consequências

- **Positivas:** atomicidade entre estado e mensagem; ordem por chave preservada (o relay publica em ordem de `id`); commits do banco voltam a dividir o fsync (group commit), o que tira a serialização que o `NOTIFY` impunha a todas as transações com outbox; métricas prontas (`outbox_pending`, `outbox_published_total`, `outbox_publish_lag_seconds`); a quiescência do auditor depende de as outboxes estarem vazias (`outbox_pending` zero nos snapshots, [ADR-0005](0005-auditor-de-invariantes.md)).
- **Latência extra:** o relay entra no caminho de cada salto. Com a fila ociosa, uma mensagem espera até 10 ms para ser vista. Com o relay em todos os saltos, o C3 de 30/11/2026 deu p99 fim a fim de 0,954 s no servidor, com meta de 2 s ([resultado](../resultados/c3-carga-2026-11.txt)). O peso do relay sozinho não foi isolado.
- **Custo do polling:** com a fila vazia, cada relay faz até ~100 consultas `SELECT EXISTS` por segundo. Cada uma é uma visita ao índice parcial, sem transação e sem lock.
- **Um lote por vez em cada banco:** com várias réplicas, o lock do lote serializa a publicação, então mais réplicas não publicam mais rápido; elas só substituem uma réplica que caiu. A ordem também é a do `id` (alocado no `INSERT`), não a do `COMMIT`; no Urubu do Pix as mensagens de um mesmo pagamento nascem em transações encadeadas, então não se cruzam.
- **A inbox nunca é limpa.** Não há tarefa de retenção para a tabela `inbox` (só a `outbox` é podada), logo ela cresce com o número de mensagens consumidas. É um limite conhecido a tratar antes de qualquer teste longo (por exemplo, retenção por data ou particionamento).
- **Duplicatas aceitas:** queda entre a publicação e a marcação reenvia a mensagem; o teste `TestC2IdempotentSettlement` injeta 12.000 reenvios no `pix.orders` para provar que isso não duplica a liquidação.

## Revisão de 2026-10-09: polling adaptativo, sem NOTIFY

**O problema.** No teste de carga de 300 pagamentos/s, os commits com outbox ficaram serializados. No PostgreSQL, a função `PreCommit_Notify` pega, no commit de uma transação que emitiu NOTIFY, um lock exclusivo global do banco (`LockSharedObject` sobre o banco) e só o solta depois que o commit termina, o que inclui o flush (fsync) do WAL. Com isso, esses commits passaram a sair um por vez, cada um com seu próprio fsync: o group commit, que sustenta a vazão de um banco transacional, deixou de funcionar para eles. As sessões apareciam em `pg_stat_activity` com `wait_event` `Lock:object`. As transações seguravam conexões do pool enquanto esperavam; com o pool de 40 esgotado, até consultas simples do PSP esperavam cerca de 1 s. O efeito era do banco inteiro, não só da outbox, e não aparecia com o fsync desligado.

**A mudança.** `Enqueue` passou a fazer só o `INSERT`, e o relay passou a fazer polling adaptativo (ver a seção de Decisão). A troca é latência de até 10 ms em fila ociosa por commits que voltam a dividir o fsync.

**Medição.** `BenchmarkCommit` (`pkg/outbox/outbox_bench_integration_test.go`): PostgreSQL 18.6 com fsync ligado, 32 goroutines, cada transação com um INSERT de negócio mais o enqueue; mediana de 6 rodadas.

| Variante | Commits/s | p50 | p99 | Sessões em `Lock:object` |
|---|---|---|---|---|
| `pg_notify` na transação | 1.576 | 19,5 ms | 31,7 ms | ~28 de 32 |
| Só `INSERT` (polling) | 6.535 | 4,4 ms | 10,5 ms | 0 |

O ganho é de 4,1× em vazão. Os valores absolutos dependem do disco; o que se mantém é a ordem de grandeza da diferença.

Reprodução: `OUTBOX_BENCH_ROUNDS=6 go test -tags integration -run '^$' -bench BenchmarkCommit -benchtime=1x ./pkg/outbox/`.

O segundo gargalo do mesmo teste de carga, as reservas do SPI, não é de outbox: está na [ADR-0010](0010-particionamento-das-reservas-do-spi.md).
