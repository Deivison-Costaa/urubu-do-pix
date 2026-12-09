# Contratos de implementação

Fonte única da verdade para quem implementa os serviços. Os tipos Go
correspondentes estão em `pkg/contracts`; se este texto e o código divergirem,
o código vale e este documento deve ser corrigido.

## 1. Convenções

- Módulo Go: `github.com/Deivison-Costaa/urubu-do-pix` (Go 1.27). Um único `go.mod` na raiz.
- Identificadores em inglês; comentários e documentação em português (pt-BR). Mensagens de log e de erro em inglês, minúsculas, sem ponto final (idioma Go).
- Logs estruturados com `log/slog` em JSON no stdout.
- Dinheiro sempre em centavos, `int64`, campos terminados em `_cents`. Nunca `float`.
- HTTP com `net/http` da biblioteca padrão (padrões de rota do Go 1.22+: `mux.HandleFunc("POST /v1/payments", h)`). Sem frameworks web.
- Erros HTTP sempre no formato `contracts.ErrorBody`: `{"error":{"code":"...","message":"..."}}`.
- Testes com `testing` + `github.com/stretchr/testify`. Testes que precisam de Docker usam a build tag `integration` (Testcontainers); e2e usam `e2e`; caos usa `chaos`.
- Nada de `go mod tidy`, `go get` ou edição de `go.mod`/`go.sum` pelos agentes: as dependências já estão declaradas (seção 9).

## 2. Layout do repositório

```
cmd/<servico>/main.go        binários: psp, spi, dict, antifraude, auditor, certgen, realmgen
internal/<servico>/          código de cada serviço (nenhum serviço importa o internal de outro)
pkg/contracts/               contratos compartilhados (tipos, tópicos, IDs, DTOs)
pkg/platform/                config, logs, mTLS, servidor HTTP, ops (/metrics, /healthz, /readyz), tracing, runner
pkg/db/                      pool pgx, migrações embutidas, transações com retry
pkg/messaging/               produtor/consumidor Kafka (franz-go), retry, DLQ, propagação de trace
pkg/outbox/                  Transactional Outbox (tabela + relay) e Inbox (deduplicação)
pkg/resilience/              retry com backoff, circuit breaker, hedging
pkg/ratelimit/               token bucket no Redis (Lua)
deploy/                      Dockerfile, gateway (Envoy), OPA, Keycloak, observabilidade, toxiproxy, certs
tests/e2e, tests/chaos       testes Go contra o ambiente do Compose
tests/load                   scripts k6
docs/                        arquitetura, ADRs, proposta, registro de IA
```

## 3. Participantes

| Slug | ISPB | Nome | Serviço / CN |
|---|---|---|---|
| a | 00000001 | Banco Carcará | psp-a |
| b | 00000002 | Banco Gavião | psp-b |
| c | 00000003 | Banco Coruja | psp-c |

Seed: cada PSP cria 50 contas na primeira subida (`SEED_ACCOUNTS=50`), cada uma com R$ 10.000,00 (`SEED_BALANCE_CENTS=1000000`).
- Conta `i` (1..50): `account_id` = `%06d` (ex.: `000001`), `owner_id` = `cliente-<slug>-%03d` (ex.: `cliente-a-001`), `owner_name` = `Cliente <SLUG> %03d`.
- Chave Pix de cada conta: e-mail `<owner_id>@urubu.pix`, registrada no DICT pelo PSP (PUT idempotente, com retry em background até o DICT responder).
- O SPI cria as reservas a partir de `SPI_INITIAL_RESERVES=00000001:50000000,00000002:50000000,00000003:50000000` (50 × 1.000.000 por PSP). O total inicial fica gravado no SPI.
- Os usuários do Keycloak têm o mesmo nome do `owner_id`, senha `urubu123`, atributo `ispb` e papel de realm `cliente`.

## 4. Fluxo do pagamento (SAGA orquestrada pelo SPI)

```
Cliente -> Gateway (JWT + OPA) -> PSP-A
PSP-A: DICT (chave -> ISPB/conta) -> antifraude (CB + hedging)
PSP-A [tx]: debita cliente, payments=PENDING, outbox PaymentOrder ............ pix.orders
SPI   [tx]: transfers=AWAITING_ACCEPT, reserva A -= valor (hold), outbox CreditRequest ... pix.psp.<B>
PSP-B [tx]: inbound=ACCEPTED (sem crédito), outbox CreditResponse(accepted) ............ pix.responses
SPI   [tx]: reserva B += valor, transfers=SETTLED, outbox SettlementNotice -> A e B ..... pix.psp.<A>, pix.psp.<B>
PSP-B [tx]: credita cliente, inbound=COMPLETED
PSP-A [tx]: payments=COMPLETED
```

Caminhos de falha:
- PSP-B recusa (conta inexistente): SPI devolve o hold à reserva A, `REJECTED`, notifica A e B; PSP-A credita o cliente de volta (`REFUNDED`).
- PSP-B não responde até `accept_deadline` (`SPI_ACCEPT_TIMEOUT`, padrão 10s): varredura do SPI rejeita com `TIMEOUT`, igual ao caso acima. Se a resposta do B chegar depois, o SPI reenvia o `SettlementNotice(REJECTED)` ao B.
- Reserva insuficiente, participante desconhecido ou ordem inválida: SPI grava `REJECTED` sem hold e notifica o pagador.
- Pagador e recebedor no mesmo PSP: transferência interna numa única transação local, sem SPI (`Internal=true`, direção `INTERNAL`).
- Rejeições síncronas no PSP-A (saldo, antifraude, chave inexistente): `payments=REJECTED`, nada é debitado, resposta HTTP 422.

### Idempotência

- `POST /v1/payments` exige `Idempotency-Key`; único por (`payer_account`, chave). Repetição devolve o mesmo pagamento (HTTP 200) sem novo débito.
- O EndToEndID (`E` + ISPB + `yyyyMMddHHmm` + 11 alfanuméricos) é a chave primária do pagamento em todos os bancos de dados e a chave dos registros Kafka.
- Consumidores são at-least-once: cada handler roda numa transação que (1) grava o `message_id` na inbox (`pkg/outbox`), ignorando se já existir, e (2) só faz transições de estado válidas a partir do estado atual (guarda de estado). Mensagem repetida nunca move dinheiro duas vezes.
- SPI: `transfers.end_to_end_id` é PK; `PaymentOrder` repetido é ignorado (métrica `spi_duplicate_orders_total`).

### Máquinas de estado

| Onde | Estados | Transições |
|---|---|---|
| PSP pagador (`payments`) | PENDING, COMPLETED, REFUNDED, REJECTED | PENDING→COMPLETED (notice SETTLED); PENDING→REFUNDED (notice REJECTED, credita de volta); REJECTED só na criação |
| PSP recebedor (`inbound_payments`) | ACCEPTED, REJECTED, COMPLETED | (nova)→ACCEPTED ou REJECTED; ACCEPTED→COMPLETED (notice SETTLED, credita); ACCEPTED→REJECTED (notice REJECTED) |
| SPI (`transfers`) | AWAITING_ACCEPT, SETTLED, REJECTED | (nova)→AWAITING_ACCEPT (hold) ou REJECTED; AWAITING→SETTLED (aceite); AWAITING→REJECTED (recusa ou prazo) |

Se chegar `SettlementNotice(SETTLED)` para um inbound inexistente, o PSP recebedor cria o registro e credita (o SPI já moveu a reserva). Notice `REJECTED` para inbound `COMPLETED` é violação de protocolo: logar em nível error e incrementar `psp_protocol_violations_total`, sem mexer em saldo.

## 5. Tópicos e mensagens

Envelope JSON (`contracts.Envelope`) com `message_id`, `type`, `end_to_end_id`, `source`, `occurred_at`, `payload`. Chave do registro = EndToEndID. Cabeçalhos: `type`, `message_id` e o contexto W3C (`traceparent`).

| Tópico | Produtor | Consumidor (grupo) | Tipos |
|---|---|---|---|
| `pix.orders` | PSPs | SPI (`spi`) | PaymentOrder |
| `pix.responses` | PSPs | SPI (`spi`) | CreditResponse |
| `pix.psp.<ISPB>` | SPI | PSP dono do ISPB (`psp-<ISPB>`) | CreditRequest, SettlementNotice |
| `<tópico>.dlq` | consumidor, só para erro permanente (mensagem malformada, violação de protocolo) | ninguém (inspeção manual) | qualquer |

12 partições, fator de replicação 1. Cada serviço garante os tópicos que produz e consome na subida (`messaging.EnsureTopics`), inclusive as DLQs dos que consome.

Erro transitório (banco fora, timeout) NÃO vai para a DLQ: o registro é repetido com backoff exponencial indefinidamente, bloqueando só a sua partição (preserva a ordem e nunca abandona uma mensagem que move dinheiro). A DLQ recebe apenas erros permanentes.

## 6. Serviços

Todo serviço Go expõe:
- API em `HTTP_ADDR` (padrão `:8443`): HTTPS com mTLS quando `TLS_ENABLED=true` (padrão no Compose); HTTP simples quando `false` (testes).
- Ops em `OPS_ADDR` (padrão `:9100`), HTTP simples: `/metrics` (Prometheus), `/healthz` (vivo), `/readyz` (dependências ok).

A identidade do chamador é o CN do certificado cliente. Cada rota declara quem pode chamá-la; com TLS desligado a checagem é ignorada.

### 6.1 PSP (`cmd/psp`, `internal/psp`)

| Rota | Chamadores (CN) | Descrição |
|---|---|---|
| `GET /v1/me` | gateway, tester | conta do usuário `X-User` (`AccountView`) |
| `POST /v1/payments` | gateway, tester | cria pagamento (`PaymentRequest` → `PaymentView`); 202 novo, 200 repetido, 422 rejeitado, 429 DICT limitou, 503 dependência fora |
| `GET /v1/payments/{e2e}` | gateway, tester | pagamento do usuário (404 se não for dele) |
| `GET /v1/statement?limit=50` | gateway, tester | extrato do usuário |
| `GET /internal/v1/audit/snapshot` | auditor, tester | `PSPSnapshot` |
| `GET /internal/v1/audit/payments?direction=out\|in&after=&limit=` | auditor, tester | `AuditPage` (out inclui INTERNAL) |

Fluxo de `POST /v1/payments`: valida (valor > 0, chave não vazia) → busca conta do `X-User` (401 sem cabeçalho, 404 sem conta) → idempotência → DICT `GET /v1/keys/{key}` com `X-Payer-Id: <owner_id>` (404 → 422 KEY_NOT_FOUND; 429 → 429) → antifraude (também para transferências internas; se o recebedor está no mesmo PSP, a transferência interna acontece depois dele, numa transação local) (circuit breaker + hedging; se indisponível e valor ≤ `FRAUD_FALLBACK_LIMIT_CENTS`, aprova com `fraud_fallback=true`, senão 422 FRAUD_CHECK_UNAVAILABLE) → transação: `SELECT ... FOR UPDATE` na conta, saldo insuficiente → REJECTED, senão débito + lançamento + `payments=PENDING` + outbox `PaymentOrder`.

Consumidor de `pix.psp.<ISPB>`: CreditRequest (aceita se a conta existe, senão recusa ACCOUNT_NOT_FOUND; se `deadline` já passou, pode recusar com TIMEOUT), SettlementNotice com Role=PAYER (COMPLETED ou REFUNDED) e Role=PAYEE (COMPLETED com crédito, ou REJECTED).

Tabelas (banco próprio): `accounts`, `pix_keys`, `payments`, `inbound_payments`, `ledger_entries` (todo movimento de saldo, inclusive o SEED), `outbox`, `inbox`. `CHECK (balance_cents >= 0)`.

### 6.2 SPI (`cmd/spi`, `internal/spi`)

Consome `pix.orders` e `pix.responses`; produz em `pix.psp.<ISPB>` via outbox. Varredura de prazo a cada 1s (`SELECT ... FOR UPDATE SKIP LOCKED` em `AWAITING_ACCEPT` vencidas).

| Rota | Chamadores | Descrição |
|---|---|---|
| `GET /internal/v1/audit/snapshot` | auditor, tester | `SPISnapshot` |
| `GET /internal/v1/audit/transfers?after=&limit=` | auditor, tester | `TransferPage` |

Tabelas:
- `reserve_shards(ispb, shard CHECK 0..15, balance_cents CHECK >= 0)`: a reserva de cada participante é dividida em 16 shards (constante `ReserveShards`). Escrita pelo SPI.
- `reserve_accounts`: `VIEW` somente leitura, `SUM(balance_cents)` por `ispb` sobre `reserve_shards`. Nenhum código a escreve.
- `transfers`, `ledger_entries(end_to_end_id, ispb, delta_cents, kind INITIAL|HOLD|RELEASE|SETTLE)` (único por `(end_to_end_id, kind)`: garantia estrutural contra liquidação dupla; o lançamento do HOLD e o do RELEASE são por ISPB, sem shard), `spi_meta(initial_total_cents)`, `outbox`, `inbox`.

Ordem de locks para evitar deadlock: linha da transferência primeiro; depois os shards em ordem crescente de `(ispb, shard)`. HOLD no caminho rápido usa `FOR UPDATE SKIP LOCKED` sob `SAVEPOINT` e nunca espera por lock de reserva. O caminho lento (nenhum shard sozinho cobre o valor) trava todos os shards do participante com `ORDER BY shard FOR UPDATE`. SETTLE e RELEASE creditam um shard, `hash(end_to_end_id) % 16`, como último passo antes do `COMMIT`. A varredura de prazo e os créditos agregam por `(ispb, shard)` e aplicam em ordem crescente.

Invariante sempre válido dentro do SPI: Σ shards (= Σ `reserve_accounts`) + Σ holds = total inicial. Só é exato porque o débito de um HOLD e o crédito de um SETTLE/RELEASE acontecem na mesma transação que muda o status da transferência.

`duplicate_settlements` = número de EndToEndIDs com mais de um lançamento `SETTLE`.

### 6.3 DICT (`cmd/dict`, `internal/dict`)

| Rota | Chamadores | Descrição |
|---|---|---|
| `PUT /v1/keys/{key}` | psp-*, tester | registra (`RegisterKeyRequest`); 201 nova, 200 idêntica, 409 de outro dono; o PSP só registra chaves do próprio ISPB (CN → ISPB) |
| `GET /v1/keys/{key}` | psp-*, tester | `KeyEntry` ou 404; exige `X-Payer-Id` |
| `DELETE /v1/keys/{key}` | psp-*, tester | remove (só o PSP dono) |

- Cache-aside no Redis: `dict:key:<key>`, TTL `DICT_CACHE_TTL` (5m); invalidar em PUT/DELETE. Falha do Redis não derruba a consulta (vai ao Postgres).
- Anti-varredura (token bucket no Redis, `pkg/ratelimit`): por pagador (`<ispb>:<payer_id>`) com capacidade `DICT_PAYER_BURST` (100) e reposição `DICT_PAYER_RATE` (10/s); por PSP com `DICT_PSP_BURST` (5000) e `DICT_PSP_RATE` (2000/s). Cada consulta custa 1 ficha; consulta que dá 404 custa mais `DICT_MISS_PENALTY` (20). Sem fichas: 429 com `Retry-After`. Redis fora: fail-open com métrica `dict_ratelimit_errors_total`. Cada chamada ao Redis tem prazo de 300 ms e, depois de uma falha, o Redis é pulado por 1 s (`internal/dict/guard.go`), para um Redis travado não somar timeouts em cada consulta.

### 6.4 Antifraude (`cmd/antifraude`, `internal/antifraude`)

`POST /v1/score` (psp-*, tester) → `ScoreResponse`; `GET /v1/info` → versão. Determinístico para a mesma entrada (pode ser repetido por hedging). Regras: score cresce com o valor (escala log); valor exatamente 66666 (R$ 666,66, "valor do urubu") sempre dá score 99 e REJECT; REJECT se score ≥ `FRAUD_REJECT_SCORE` (80). Variáveis de caos/canary: `MODEL_VERSION` (v1), `ANTIFRAUDE_LATENCY_MS` (0), `ANTIFRAUDE_ERROR_RATE` (0.0 a 1.0, devolve 500 nessa fração das chamadas).

### 6.5 Auditor (`cmd/auditor`, `internal/auditor`)

Lê os snapshots e listas paginadas dos PSPs e do SPI via mTLS (nunca acessa bancos de outros serviços).
- Modo servidor (padrão): verifica a cada `AUDITOR_INTERVAL` (15s), publica `auditor_invariant_ok{invariant}` e serve `GET /v1/report?wait=60s` (tester) → `AuditReport`. `wait` espera quiescência (nenhum PENDING/ACCEPTED/AWAITING_ACCEPT e outboxes vazias) até o limite antes de verificar.
- Modo CLI: `auditor check --wait=60s` imprime o relatório em JSON e sai com código 1 se algum invariante falhar.

Invariantes:
| Nome | Quando | Regra |
|---|---|---|
| `spi_conservation` | sempre | Σ reservas + held = total inicial |
| `no_duplicate_settlement` | sempre | duplicate_settlements = 0 |
| `psp_ledger_matches_balance` | sempre | para cada PSP, ledger_balance = customer_balance |
| `global_conservation` | quiescente | Σ customer_balance de todos os PSPs = total inicial |
| `psp_backing` | quiescente | para cada PSP, reserva no SPI = customer_balance |
| `all_final` | quiescente | nenhum estado intermediário |
| `cross_reconciliation` | quiescente | SETTLED ⇔ pagador COMPLETED e recebedor COMPLETED; REJECTED ⇔ pagador REFUNDED (o REJECTED do PSP é anterior ao débito e nunca chega ao SPI) e recebedor ausente ou REJECTED; todo OUT do PSP tem transferência no SPI |

## 7. Portas e endereços (Compose)

Cada porta de host vem de uma variável `*_PORTA` do `.env` (padrões em `.env.example`) e fica presa a `BIND_ADDR`, que por padrão é `127.0.0.1`: nada do ambiente fica exposto na rede da máquina. Bancos, Redis, OPA e o admin do Envoy não têm porta de host; para chegar a eles, `docker compose exec`.

| Serviço | Interno | Host (padrão) |
|---|---|---|
| gateway (Envoy) | 8080 (API), 9901 (admin, só no loopback do container), 9902 (só `GET /stats/prometheus`, para o Prometheus) | 8080 (`GATEWAY_PORTA`) |
| keycloak | 8080 | 8180 |
| psp-a / psp-b / psp-c | 8443 API, 9100 ops | 18441 / 18442 / 18443 e 9101 / 9102 / 9103 |
| spi | 8443, 9100 | 18444, 9104 |
| dict | 8443, 9100 | 18445, 9105 |
| antifraude | 8443, 9100 | 18446, 9106 |
| auditor | 8443, 9100 | 18447, 9107 |
| redpanda | 9092 (interno), 19092 (externo, anunciado como localhost:19092), 9644 (admin e métricas) | 19092 |
| redis | 6379 | — |
| postgres psp-a / psp-b / psp-c / spi / dict | 5432 | — |
| toxiproxy | 8474 (API), 28443 (proxy → antifraude:8443), 28444 (proxy → dict:8443) | 8474 |
| jaeger | 4317 (OTLP gRPC), 4318 (OTLP HTTP), 16686 (UI) | 16686 |
| prometheus | 9090 | 9090 |
| grafana | 3000 | 3000 |
| opa | 9191 (gRPC ext_authz), 8181 | — |

Se uma porta já estiver em uso na máquina, basta mudar a variável no `.env` (por exemplo, `GATEWAY_PORTA=18080`); o Makefile (`make e2e`, `make chaos`, `make load`, `make fumaca`) e os roteiros da demonstração leem o mesmo `.env`.

Os PSPs chamam o antifraude através do Toxiproxy (`https://toxiproxy:28443`, `ANTIFRAUDE_TLS_SERVER_NAME=antifraude`) para os testes de caos. O Toxiproxy também expõe um proxy do DICT em `28444`, hoje sem uso (os PSPs chamam `https://dict:8443` direto). O Envoy exporta traces por OTLP/gRPC para `jaeger:4317`; os serviços Go, por OTLP/HTTP em `jaeger:4318`.

## 8. Variáveis de ambiente

Comuns (lidas por `pkg/platform` e `pkg/db`): `DB_MAX_CONNS` (20; 40 no Compose para PSPs e SPI), `OTEL_SAMPLE_RATIO` (1.0; 0.1 no Compose), `SERVICE_NAME`, `LOG_LEVEL` (info), `HTTP_ADDR` (:8443), `OPS_ADDR` (:9100), `TLS_ENABLED` (false), `TLS_CA_FILE`, `TLS_CERT_FILE`, `TLS_KEY_FILE` (no Compose: `/certs/ca.crt`, `/certs/<servico>.crt`, `/certs/<servico>.key`), `OTEL_EXPORTER_OTLP_ENDPOINT` (vazio desliga o tracing; Compose: `http://jaeger:4318`), `DATABASE_URL`, `KAFKA_BROKERS` (lista separada por vírgula), `REDIS_ADDR`.

PSP: `PSP_ISPB`, `SEED_ACCOUNTS` (50), `SEED_BALANCE_CENTS` (1000000), `DICT_URL`, `ANTIFRAUDE_URL`, `ANTIFRAUDE_TLS_SERVER_NAME`, `ANTIFRAUDE_TIMEOUT` (300ms por tentativa), `ANTIFRAUDE_HEDGE_DELAY` (80ms), `FRAUD_FALLBACK_LIMIT_CENTS` (100000), `CB_FAILURE_RATIO` (0.5), `CB_MIN_REQUESTS` (10), `CB_WINDOW` (10s), `CB_OPEN_TIMEOUT` (5s), `CB_CONSECUTIVE_FAILURES` (5).

SPI: `SPI_INITIAL_RESERVES`, `SPI_ACCEPT_TIMEOUT` (10s), `SPI_SWEEP_INTERVAL` (1s).

DICT: `DICT_CACHE_TTL`, `DICT_PAYER_BURST`, `DICT_PAYER_RATE`, `DICT_PSP_BURST`, `DICT_PSP_RATE`, `DICT_MISS_PENALTY`.

Antifraude: `MODEL_VERSION`, `FRAUD_REJECT_SCORE`, `ANTIFRAUDE_LATENCY_MS`, `ANTIFRAUDE_ERROR_RATE`.

Auditor: `AUDITOR_PAGE_SIZE` (5000), `AUDITOR_INTERVAL` (15s), `AUDITOR_SPI_URL` (https://spi:8443), `AUDITOR_PSP_URLS` (`00000001=https://psp-a:8443,...`).

## 9. Dependências aprovadas

Já presentes no `go.mod`: `github.com/jackc/pgx/v5`, `github.com/twmb/franz-go` (`kgo`, `kadm`), `github.com/redis/go-redis/v9`, `github.com/prometheus/client_golang`, `go.opentelemetry.io/otel` (+ `sdk`, `exporters/otlp/otlptrace/otlptracehttp`, `propagation`), `go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp`, `github.com/google/uuid`, `github.com/stretchr/testify`, `github.com/testcontainers/testcontainers-go` (+ módulos `postgres`, `redpanda`, `redis`). Qualquer outra dependência precisa de aprovação do orquestrador.

## 10. Métricas (nomes estáveis, usados pelo Grafana e pelos testes)

| Métrica | Tipo | Rótulos | Onde |
|---|---|---|---|
| `http_server_requests_total` | counter | service, route, method, code | todos |
| `http_server_request_duration_seconds` | histogram | service, route, method | todos |
| `pix_payments_total` | counter | ispb, status, reason | PSP (transições de saída) |
| `pix_e2e_latency_seconds` | histogram | payer_ispb, payee_ispb | PSP recebedor ao creditar (agora − order_created_at) |
| `psp_antifraude_calls_total` | counter | result (ok, error, fallback_approved, fallback_rejected, circuit_open) | PSP |
| `psp_antifraude_hedges_total` | counter | — | PSP |
| `circuit_breaker_state` | gauge | name (0 fechado, 1 meio-aberto, 2 aberto) | PSP |
| `psp_protocol_violations_total` | counter | — | PSP |
| `spi_transfers_total` | counter | status, reason | SPI |
| `spi_duplicate_orders_total` | counter | — | SPI |
| `spi_reserve_balance_cents` | gauge | ispb | SPI (soma dos shards) |
| `spi_reserve_holds_total` | counter | path (fast, slow) | SPI (HOLDs aprovados por caminho: `slow` junta vários shards) |
| `outbox_pending` | gauge | service | todos com outbox |
| `outbox_published_total` | counter | service, topic | todos com outbox |
| `outbox_publish_lag_seconds` | histogram | service | todos com outbox (agora − created_at ao publicar) |
| `kafka_consumed_total` | counter | service, topic, result (ok, retry, dlq) | todos que consomem |
| `kafka_handler_duration_seconds` | histogram | service, topic | todos que consomem |
| `dict_lookups_total` | counter | result (hit, miss, not_found, rate_limited) | DICT |
| `dict_ratelimit_errors_total` | counter | — | DICT |
| `dict_cache_errors_total` | counter | — | DICT |
| `antifraude_scores_total` | counter | decision, model_version | antifraude |
| `auditor_invariant_ok` | gauge | invariant (1 ok, 0 violado) | auditor |
| `auditor_quiescent` | gauge | — (1 quiescente) | auditor |
| `auditor_last_run_timestamp_seconds` | gauge | — | auditor |
| `auditor_run_errors_total` | counter | — | auditor |
