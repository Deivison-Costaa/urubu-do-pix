# ADR-0010: Particionamento das reservas do SPI (16 shards por participante)

- **Status:** Aceito
- **Data:** 2026-10-09
- **Responsável:** Deivison Costa
- **Relacionados:** [ADR-0001](0001-saga-orquestrada-pelo-spi.md), [ADR-0009](0009-transactional-outbox-e-inbox.md), [stack: PostgreSQL](../arquitetura/stack.md#postgresql), [ADR-0005](0005-auditor-de-invariantes.md)

## Contexto

O teste de carga de 300 pagamentos/s revelou dois gargalos. O primeiro era dos commits com outbox ([ADR-0009](0009-transactional-outbox-e-inbox.md), revisão de 2026-10-09). O segundo são as reservas do SPI:

- Cada participante tinha **uma linha** em `reserve_accounts`. Todo HOLD, SETTLE e RELEASE fazia `UPDATE` nessa linha e a segurava até o `COMMIT`, que inclui o fsync do WAL. Logo, uma transação por vez por participante, por mais conexões que houvesse.
- Sob a carga, cerca de 20 sessões esperavam em `Lock:transactionid`, paradas na mesma linha. As ordens esperavam de 16 a 20 s no tópico `pix.orders` até o HOLD, e muitas expiravam por TIMEOUT, com devolução (RELEASE).

A linha quente é uma fila com um só atendente. O invariante de conservação ([ADR-0001](0001-saga-orquestrada-pelo-spi.md)) não muda: muda só a forma de calcular o saldo de cada participante.

## Decisão

**Dividir a reserva de cada participante em `ReserveShards` (16) linhas** da tabela `reserve_shards(ispb, shard, balance_cents)`. O saldo do participante é a soma das suas linhas. Como o dinheiro é fungível, qual shard guarda cada centavo não importa; importa que transações de ordens diferentes quase nunca caiam no mesmo shard. `reserve_accounts` passa a ser uma `VIEW` somente leitura que soma os shards, para consulta manual e para o contrato de dados continuar legível (migração `0002_reserve_shards.sql`).

- **HOLD, caminho rápido:** um único comando escolhe e debita o primeiro shard livre que cobre o valor, em ordem circular a partir de `hash(EndToEndID) % 16`. Usa `FOR UPDATE SKIP LOCKED` sob um `SAVEPOINT`: pula os shards travados por outra transação e **nunca espera por um lock de reserva**.
- **HOLD, caminho lento:** se nenhum shard livre cobre o valor sozinho, faz `ROLLBACK TO SAVEPOINT` (solta os locks deixados pelo caminho rápido), soma os saldos sem travar nada e rejeita com `INSUFFICIENT_RESERVE` se a soma também não cobre. Se a soma cobre, trava todos os shards do participante em ordem (`ORDER BY shard FOR UPDATE`) e debita de vários.
- **SETTLE e RELEASE:** creditam um shard, `hash(EndToEndID) % 16`, como último passo antes do `COMMIT`. O RELEASE devolve ao mesmo shard de onde o HOLD saiu.
- **Varreduras e créditos:** os créditos de uma transação (e os da varredura de prazo) são agregados por `(ispb, shard)` e aplicados em ordem crescente de `(ispb, shard)`.
- **Ordem global de locks:** `(ispb, shard)`. Quem espera pelo shard de posto `r` segura só shards de posto menor. Por isso o grafo de espera não tem ciclo. A prova completa está no comentário de `internal/spi/reserve.go`.
- **Métrica:** `spi_reserve_holds_total{path="fast" | "slow"}`. Um `slow` frequente indica reserva quase esgotada ou espalhada demais.

O número de shards é fixo: a constante `ReserveShards` e o `CHECK (shard >= 0 AND shard < 16)` da migração têm que ficar iguais. Mudá-lo exige uma nova migração que redistribua os saldos.

## Alternativas consideradas

| Alternativa | Por que não |
|---|---|
| Manter uma linha por participante, com `UPDATE` bloqueante | É o gargalo medido: uma transação por vez por participante. Com um shard só, o benchmark dá 1.460 tx/s (730 pagamentos/s) e p99 de 197 ms. |
| `synchronous_commit=off` nas transações do SPI | Rejeitada: o `COMMIT` retorna antes do fsync, então uma queda do PostgreSQL perde commits já confirmados. Como o offset do Kafka já foi confirmado, essas ordens de dinheiro sumiriam sem reentrega. Inaceitável. |
| Processar mensagens em lote, uma transação por lote | Rejeitada por ora: reduz o número de commits, mas complica a idempotência (a inbox passa a valer para o lote, e uma falha no meio desfaz o lote inteiro) e a serialização na linha quente continua. |
| Contas de reserva em "escrow" fora do banco (serviço de saldo separado ou cache) | Desloca o problema para outro sistema e tira a conservação do mesmo `COMMIT` do razão. Um saldo em memória ou no Redis perde a garantia transacional do invariante. |
| Sharding da reserva (escolhida) | Ver a decisão. Preserva o invariante dentro de uma transação e troca um lock por dezesseis. |

## Consequências

- **Positivas:** no benchmark de 32 goroutines, 3 participantes, 5 s e fsync ligado, a vazão foi de 1.460 tx/s com um shard para 3.430 a 3.504 tx/s com 16 (cerca de 2,4×), ou seja, de 730 para ~1.715 a 1.752 pagamentos/s (dois commits de reserva por pagamento). O p99 caiu de 197 ms para 19,4 ms. O p50 subiu de 6,8 ms para 8,6 ms: a mediana piorou um pouco e a cauda melhorou muito. A conservação continua exata: a soma dos shards mais o valor bloqueado é o total inicial, e o auditor a verifica do mesmo jeito. A reprodução é `go test -tags integration -p 1 -run '^$' -bench ReserveSharding -benchtime=1x ./internal/spi/`.
- **Negativas:**
  - No caminho lento, um HOLD trava todos os shards de um participante. É raro (exige reserva quase esgotada ou pagamento grande perto do saldo), mas é o ponto em que a vazão cai para a de uma linha só. A métrica `path="slow"` existe para acompanhar isso.
  - A leitura do saldo passa a ser uma soma de 16 linhas. Ela é feita num único comando, então enxerga um instante só do banco.
  - Número de shards fixo, como descrito acima.
- **A lição do deadlock.** O primeiro desenho tentava os shards um a um, em rotação circular, com `UPDATE ... WHERE balance_cents >= valor`. No `READ COMMITTED`, um `UPDATE` que espera por um lock e depois reavalia o `WHERE` (que já não vale) descarta a linha, **mas mantém o lock até o fim da transação**. Com a rotação circular (do shard 15 de volta ao 0), transações esperavam por shards menores enquanto seguravam maiores, e o teste de deadlock deu **72 deadlocks em 600 ordens**. A correção foi a combinação `SKIP LOCKED` (o caminho rápido nunca espera) com o `SAVEPOINT` (que solta qualquer lock deixado para trás antes do caminho lento). O teste `TestShardedReserveHasNoDeadlocks` (600 ordens, 24 workers) passou a dar **0 deadlocks em 9 execuções**, conferido em `pg_stat_database.deadlocks`. A regra que fica: em `READ COMMITTED`, "esperar e depois reavaliar" não é gratuito; o que foi travado fica travado até o fim da transação, e a ordem global de locks tem que valer também para quem só tenta.
