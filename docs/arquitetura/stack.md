# Stack tecnológico

Cada escolha está ligada a um critério de sucesso da proposta (C1 a C7) ou a um ADR. As versões são as dos arquivos do repositório (`compose.yaml`, `go.mod`, `deploy/docker/Dockerfile`, `.github/workflows/ci.yml` e os manifestos de `deploy/k8s*`). Quando uma versão mudar, o arquivo é a verdade e esta página deve ser atualizada.

As seções [Go](#go) e [PostgreSQL](#postgresql) trazem a justificativa completa dessas duas escolhas. No protótipo elas eram ADRs próprios (0001 e 0005); no Projeto 03 vieram para cá, que já justificava a stack ([ADR-0006](../adr/0006-mudanca-de-rumo-prototipo.md)).

| Camada | Tecnologia | Versão | Por que | Alternativas descartadas |
|---|---|---|---|---|
| Linguagem | Go | 1.27 (toolchain 1.27.4) | Concorrência nativa (goroutines) para consumidores, relays e varreduras; binário estático que cabe em imagem distroless; biblioteca padrão com HTTP, TLS e `slog`. Ver [Go](#go) | Java/Spring, Rust, Node.js, um serviço por linguagem |
| Banco de dados | PostgreSQL, **um por serviço** | 18.6 | Transações ACID com `CHECK` e `UNIQUE` que reforçam os invariantes; `FOR UPDATE`, `SKIP LOCKED`, `SAVEPOINT` e *advisory locks*. Ver [PostgreSQL](#postgresql) | Banco compartilhado, PSP multi-tenant, MySQL, SGBD distribuído, NoSQL |
| Driver Postgres | pgx | v5.11 | Driver nativo mais rápido em Go, com pool | `database/sql` com lib/pq (em manutenção) |
| Mensageria | Redpanda (API Kafka) | 26.2.4 | Log durável, ordem por chave, releitura; binário único e leve no Compose ([ADR-0002](../adr/0002-mensageria-redpanda.md)) | Kafka (JVM, mais pesado), RabbitMQ (sem releitura do log), NATS |
| Cliente Kafka | franz-go | 1.22 | Cliente Go puro (sem CGO, compatível com distroless), produtor idempotente | confluent-kafka-go (CGO), sarama |
| Cache | Redis | 8.8 | Cache-aside de chaves e token bucket por PSP no DICT ([ADR-0008](../adr/0008-dict-cache-aside-e-token-bucket.md)) | Memcached (sem script atômico para o balde) |
| API Gateway | Envoy | 1.39.3 | `jwt_authn`, `ext_authz`, rate limit, health check ativo e tracing nativos ([ADR-0003](../adr/0003-zero-trust-borda-e-rede.md)) | Kong, Traefik, NGINX |
| Identidade | Keycloak | 26.8 | OAuth 2.0/OIDC completo e gratuito, emite JWT com JWKS | Auth0 (externo e pago), implementação própria |
| Autorização | OPA (Rego) | 1.21.1 | Políticas como código, versionadas e testáveis, ligadas ao Envoy por `ext_authz` | Regras espalhadas no código dos serviços |
| Métricas | Prometheus + client_golang | 3.15 / 1.25 | Padrão de fato, com PromQL para p99 e taxa de erro (C3, C5, C7) | — |
| Painéis | Grafana | 13.0 | Painel `urubu-do-pix` provisionado sobre o Prometheus | — |
| Tracing | OpenTelemetry + Jaeger | 1.47 / 2.22 | Rastrear um pagamento atravessando PSP, SPI e PSP ([ADR-0011](../adr/0011-observabilidade-opentelemetry-prometheus-grafana-jaeger.md)) | Zipkin |
| Containers | Docker Compose | plugin `docker compose`, projeto `urubu` | Ambiente completo com um comando, perfis opcionais e redes segmentadas ([ADR-0012](../adr/0012-kubernetes-local-e-canary.md)) | — |
| Orquestração | Kubernetes (kind) + Argo Rollouts | kind 0.33, Kubernetes 1.35.8, Argo Rollouts 1.9.1 | Canary com análise automática e rollback (C7) ([ADR-0012](../adr/0012-kubernetes-local-e-canary.md)) | Docker Swarm (sem canary nativo), Flagger (pede malha de serviço) |
| Autoscaling | HPA + KEDA + metrics-server | KEDA 2.20.2, metrics-server 0.9.0 | HPA por CPU nos serviços HTTP; KEDA pelo atraso do grupo `spi` no Kafka ([ADR-0014](../adr/0014-autoscaling-horizontal.md)) | Só HPA por CPU (não enxerga a fila) |
| CI/CD | GitHub Actions | actions fixadas por SHA | Integrado ao repositório; OIDC para assinatura keyless ([ADR-0004](../adr/0004-pipeline-devsecops.md)) | GitLab CI, Jenkins |
| Segurança no pipeline | golangci-lint (com gosec), govulncheck, Trivy, Syft, Cosign, Dependabot | 2.15.0, 1.9.0, 0.75.0, sbom-action 0.24.3, 3.1.4 | SAST, SCA, scan de repositório e de imagem, SBOM e assinatura ([ADR-0004](../adr/0004-pipeline-devsecops.md)) | Snyk (pago para uso completo) |
| Testes de carga | k6 | 2.3.0 | Scripts em JS, percentis e limites (thresholds) que quebram o teste | JMeter (mais pesado de versionar), Locust |
| Injeção de falhas | Toxiproxy | 2.12.0 | Latência e corte na frente do antifraude e do DICT (C5 e o teste de hedging) ([ADR-0013](../adr/0013-estrategia-de-testes.md)) | Pumba, Chaos Mesh (precisa Kubernetes) |
| Testes de integração | Testcontainers for Go | 0.44 | PostgreSQL, Redis e Redpanda reais em cada teste, descartados no fim | Mocks (não pegam erros de SQL nem de concorrência) |

## Princípios que guiaram as escolhas

- **Dinheiro em inteiros:** todo valor é `int64` em centavos, no código e no banco. Ponto flutuante perde centavos em somas.
- **Uma imagem para todos os serviços:** o mesmo Dockerfile compila todos os binários de `cmd/*`, e cada serviço escolhe o seu por `entrypoint`. Build, scan, SBOM e assinatura são feitos uma vez.
- **O mesmo código de PSP para todos os bancos:** cada banco é uma implantação separada (single-tenant), com o seu banco de dados, ISPB, certificado e tópico. Adicionar um banco é configuração, não código.
- **Biblioteca padrão primeiro:** roteamento, TLS, logs e healthcheck usam `net/http`, `crypto/tls` e `log/slog`. Dependências externas só onde trazem algo que a biblioteca padrão não tem (drivers, Kafka, Redis, Prometheus, OpenTelemetry). Não há framework web, ORM nem biblioteca de resiliência: o SQL é escrito à mão e circuit breaker, *hedging* e *retry* são próprios (`pkg/resilience`, [ADR-0007](../adr/0007-resiliencia-circuit-breaker-hedging-proprios.md)).

## Go

**Contexto.** O sistema tem cinco serviços de domínio (`psp`, `spi`, `dict`, `antifraude`, `auditor`), ferramentas de apoio (`certgen`, `realmgen`, `healthcheck`) e testes de integração, e2e, caos e carga. O ambiente local sobe mais de vinte contêineres numa máquina de estudante, e o C3 pede p99 de até 2 s a 300 pagamentos/s. O trabalho dos serviços é quase todo E/S concorrente: um consumidor Kafka com uma tarefa por partição, o relay da outbox, a varredura de prazo do SPI, chamadas HTTP com *hedging* e transações curtas no PostgreSQL.

**Decisão.** Todos os serviços, ferramentas e testes são escritos em **Go 1.27** (`go.mod`; imagem de build `golang:1.27.4-alpine`).

- Um único módulo (`github.com/Deivison-Costaa/urubu-do-pix`) e uma única imagem com todos os binários (`CGO_ENABLED=0`, execução em `gcr.io/distroless/static-debian12:nonroot`).
- Biblioteca padrão onde ela basta: `net/http` com padrões de rota (`"POST /v1/payments"`), `crypto/tls` para o mTLS, `log/slog` para logs JSON e `context` para prazos e cancelamento.
- Dependências externas só as aprovadas em [contratos.md](contratos.md) (seção 9).
- Dinheiro sempre em `int64` de centavos; erros tratados como valores (`errors.Is/As`, `%w`).

| Alternativa | Por que não |
|---|---|
| Java/Kotlin com Spring Boot | Ecossistema maduro (Resilience4j, Spring Kafka), mas cada JVM custa memória e tempo de subida. Com sete instâncias Go e cinco PostgreSQL na mesma máquina, e testes que matam e reiniciam serviços, o ciclo ficaria mais lento e pesado. |
| Rust | Melhor desempenho e segurança de memória, mas o custo de desenvolvimento (tempo de compilação, `async` e *lifetimes*) é alto para o prazo da disciplina. |
| Node.js/TypeScript | Daria conta da E/S, mas não gera um binário estático: a imagem carrega runtime e `node_modules`, o que aumenta a superfície que o Trivy precisa varrer. A aritmética monetária e a tipagem dos contratos seriam mais frágeis. |
| Um serviço por linguagem | Multiplicaria toolchains, imagens, CI e bibliotecas de contrato; os tipos de `pkg/contracts` seriam duplicados. |

**Consequências.**

- **Positivas:** goroutines mapeiam direto para os componentes concorrentes (um *worker* por partição, relay, varredura); binário estático numa imagem só, com usuário `nonroot`; `go test -race` no CI; contratos compartilhados num pacote só (`pkg/contracts`), sem geração de código.
- **Negativas:** o ecossistema Go não traz circuit breaker, *hedging* e outbox com o comportamento que queríamos, e por isso os escrevemos ([ADR-0007](../adr/0007-resiliencia-circuit-breaker-hedging-proprios.md) e [ADR-0009](../adr/0009-transactional-outbox-e-inbox.md)). É mais código a manter.
- **Risco de versão:** uma versão muito recente do Go já custou um desvio no CI do protótipo (o gosec à parte precisava ser compilado com um `golang.org/x/tools` mais novo). No pipeline do Projeto 03 o gosec roda dentro do golangci-lint 2.15.0, e o desvio saiu.
- **Convenções decorrentes:** identificadores em inglês; comentários e documentação em português; mensagens de log e de erro em inglês.

## PostgreSQL

**Contexto.** Cada PSP representa uma instituição independente; o SPI mantém o razão das contas de reserva; o DICT guarda os vínculos chave → conta. O dinheiro exige consistência forte **dentro** de cada serviço (saldo nunca negativo, dois débitos simultâneos não gastam o mesmo saldo, um lançamento por movimento) e nenhum acoplamento de dados **entre** serviços. A proposta pede *database-per-service* e a comparação entre single-tenant e multi-tenant.

**Decisão.** **PostgreSQL 18** (`postgres:18.6-alpine`), uma instância por serviço de dados: `pg-psp-a`, `pg-psp-b`, `pg-psp-c`, `pg-spi` e `pg-dict`.

- **Nenhum serviço acessa o banco de outro.** No Compose, cada banco fica numa rede interna própria (`db-*`), à qual só o seu serviço se liga ([ADR-0003](../adr/0003-zero-trust-borda-e-rede.md)). O auditor lê apenas as APIs internas de auditoria, por mTLS. Nenhum `internal/<serviço>` importa o de outro; o único acoplamento é `pkg/contracts`.
- **Single-tenant por instituição:** o mesmo código (`cmd/psp`, `internal/psp`) é implantado três vezes, e só mudam `PSP_ISPB`, o banco, o certificado (CN `psp-a/b/c`) e as portas. Uma instituição pode cair, reiniciar ou ficar isolada da rede sem afetar o banco das outras.
- **SPI e DICT são compartilhados pelos participantes** (multi-tenant lógico, com linhas por ISPB). O isolamento é na aplicação: o DICT só deixa o PSP registrar chaves do próprio ISPB (CN do certificado → ISPB), e o SPI só aceita uma ordem cujo ISPB pagador confere com o do EndToEndId.
- **Esquema por migrações embutidas** (`//go:embed`), aplicadas na subida sob *advisory lock*. O seed dos PSPs e a carga inicial das reservas também rodam sob *advisory lock*, uma só vez.
- **Defesas no esquema:** `CHECK (balance_cents >= 0)` em contas e reservas; chave primária por EndToEndId; índices únicos nos razões; `CHECK` dos estados.
- **Concorrência:** `READ COMMITTED` (padrão) com `SELECT ... FOR UPDATE` explícito nas linhas disputadas; a fila do relay e a varredura de prazo usam `FOR UPDATE SKIP LOCKED`; o hold do SPI usa `SAVEPOINT`; as reservas do SPI são divididas em 16 partes por participante, com ordem de locks fixa ([ADR-0010](../adr/0010-particionamento-das-reservas-do-spi.md)); leituras de auditoria em `REPEATABLE READ READ ONLY`; `db.WithTx` repete a transação em deadlock ou falha de serialização (até 5 vezes). Pool de 40 conexões nos PSPs e no SPI (`DB_MAX_CONNS`) e 20, o padrão, no DICT.

| Alternativa | Por que não |
|---|---|
| Um PostgreSQL só, um esquema por serviço | Mais barato, mas acopla falhas, backups e desempenho, e convida a *joins* entre serviços. Esconderia o que queremos demonstrar: um banco reiniciar (`TestPayerDatabaseRestart`) sem afetar os demais. |
| PSP multi-tenant (um processo e um banco para todos os bancos, com `tenant_id`) | Menos contêineres, mas um defeito de filtro vaza dados entre instituições, um banco ocupado atrapalha os outros e não dá para derrubar ou isolar uma instituição sozinha (cenário do C4). |
| SGBD distribuído (CockroachDB, YugabyteDB) | Resolveria réplicas e transações distribuídas **dentro** de um serviço, mas o problema aqui é **entre** serviços, onde optamos por não ter transação distribuída. Peso operacional alto para o Compose. |
| MySQL | Atenderia o razão, mas o desenho depende de recursos do PostgreSQL: `FOR UPDATE SKIP LOCKED`, `SAVEPOINT`, `INSERT ... ON CONFLICT DO NOTHING ... RETURNING`, índices únicos parciais e `pg_advisory_xact_lock`. Trocar de banco exigiria reescrever esses pontos. |
| MongoDB ou outro banco de documentos | Sem `CHECK` e índices únicos parciais como última linha de defesa do dinheiro; transações multidocumento seriam o caminho normal, e não a exceção. |

**Consequências.**

- **Positivas:** falhas e reinícios independentes; constraints como rede de segurança (um bug que tente debitar demais falha a transação em vez de criar dinheiro); testes de integração com banco real via Testcontainers.
- **Negativas:** cinco PostgreSQL consomem memória (cada um com `shared_buffers=256MB` e até 200 conexões no Compose); não há consulta entre serviços, então a conciliação passa pelo auditor, que precisa de paginação e de um procedimento para detectar repouso ([ADR-0005](../adr/0005-auditor-de-invariantes.md)); o SPI concentra o ponto quente nas reservas ([ADR-0010](../adr/0010-particionamento-das-reservas-do-spi.md)).
- **Limites do laboratório:** sem réplicas nem backup; credenciais fixas (`urubu/urubu`); conexões com `sslmode=disable` dentro da rede interna de cada banco, fora do mTLS dos serviços.
- **Várias instâncias:** o código usa *advisory locks* e `SKIP LOCKED` para tolerar réplicas. O Compose sobe uma instância por serviço; o comportamento com réplicas é coberto pelos testes de integração (seed concorrente, por exemplo) e pelo cluster `urubu-k8s` ([ADR-0014](../adr/0014-autoscaling-horizontal.md)).

## Detalhes de versão

### Imagens do Compose

| Serviço | Imagem |
|---|---|
| Serviços Go (`psp-a/b/c`, `spi`, `dict`, `antifraude`, `auditor`, `certgen`) | `urubu-do-pix:dev` (local), `ghcr.io/<repositório>` (CI) |
| PostgreSQL (5 instâncias) | `postgres:18.6-alpine` |
| Redpanda | `docker.redpanda.com/redpandadata/redpanda:v26.2.4` (um nó, `--smp=1`, `--memory=1G`) |
| Redis | `redis:8.8.3-alpine` (sem persistência) |
| Envoy | `envoyproxy/envoy:v1.39.3` |
| OPA | `openpolicyagent/opa:1.21.1-envoy-static` |
| Keycloak | `quay.io/keycloak/keycloak:26.8.0` (`start-dev`, realm `urubu` com 150 usuários) |
| Jaeger | `jaegertracing/jaeger:2.22.0` (all-in-one, em memória) |
| Prometheus | `prom/prometheus:v3.15.0` |
| Grafana | `grafana/grafana:13.0.10` |
| Toxiproxy | `ghcr.io/shopify/toxiproxy:2.12.0` (na frente do antifraude e do DICT) |
| k6 | `grafana/k6:2.3.0` (perfil `load`) |

### Bibliotecas Go diretas (`go.mod`)

| Módulo | Versão | Papel |
|---|---|---|
| `github.com/jackc/pgx/v5` | v5.11.0 | Driver e pool do PostgreSQL |
| `github.com/twmb/franz-go` | v1.22.1 | Cliente Kafka (produtor idempotente, consumidor em grupo) |
| `github.com/twmb/franz-go/pkg/kadm` | v1.19.0 | Administração de tópicos |
| `github.com/redis/go-redis/v9` | v9.23.0 | Cliente Redis (cache e script Lua do token bucket) |
| `github.com/prometheus/client_golang` | v1.25.0 | Métricas |
| `github.com/prometheus/client_model` | v0.6.3 | Leitura de métricas nos testes |
| `go.opentelemetry.io/otel` (+ `sdk`, `trace`, `otlptracehttp`) | v1.47.0 | Tracing distribuído |
| `go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp` | v0.72.0 | Instrumentação HTTP |
| `github.com/google/uuid` | v1.6.0 | `message_id` dos envelopes |
| `github.com/stretchr/testify` | v1.12.1 | Asserções |
| `github.com/testcontainers/testcontainers-go` (+ `postgres`, `redis`, `redpanda`) | v0.44.0 | Testes de integração |

### Kubernetes local

| Peça | Versão | Onde |
|---|---|---|
| kind | v0.33.0 | `deploy/k8s/kind-config.yaml` |
| Nó do cluster | `kindest/node:v1.35.8` (com digest) | `deploy/k8s/kind-config.yaml` |
| Argo Rollouts (controlador e plugin) | v1.9.1 | `deploy/k8s/setup.sh` |
| Prometheus do canary | v3.14.0 | `deploy/k8s/prometheus.yaml` |
| KEDA | 2.20.2 | `deploy/k8s-stack/autoscaling` |
| metrics-server | v0.9.0 | `deploy/k8s-stack/autoscaling` |

### CI

Versões das ferramentas no `env` do `ci.yml` e das actions fixadas por SHA, com a versão no comentário: ver [.github/README-ci.md](../../.github/README-ci.md).
