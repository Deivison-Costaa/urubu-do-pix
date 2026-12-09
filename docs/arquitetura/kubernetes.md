# Sistema completo no Kubernetes (kind `urubu-k8s`)

O mesmo sistema do `compose.yaml` roda num cluster kind próprio, com 1
control-plane e 2 workers, como base do **autoscaling horizontal** (HPA/KEDA).
Tudo fica em `deploy/k8s-stack/` (kustomize); o Compose e o cluster
`urubu-canary` continuam intactos e podem coexistir com este (as portas de host
não colidem).

## Arquitetura no cluster

Namespace `pix`. Só o que tem `NodePort` é alcançável do host.

```mermaid
flowchart LR
  subgraph host["Host (Windows, 127.0.0.1)"]
    cli["curl / testes Go / k6"]
  end

  subgraph kind["kind urubu-k8s (namespace pix)"]
    gw["gateway (Envoy)<br/>NodePort 30080"]
    kc["keycloak<br/>NodePort 30180"]
    opa["opa :9191"]
    jg["jaeger"]

    subgraph psps["PSPs (Service headless)"]
      pa["psp-a x N"]
      pb["psp-b x N"]
      pc["psp-c x N"]
    end

    spi["spi"]
    dict["dict"]
    af["antifraude"]
    aud["auditor<br/>NodePort 30447 (mTLS)"]

    subgraph dados["Dados"]
      pga[("pg-psp-a")]
      pgb[("pg-psp-b")]
      pgc[("pg-psp-c")]
      pgs[("pg-spi")]
      pgd[("pg-dict")]
      rp[("redpanda<br/>NodePort 30092")]
      rd[("redis")]
    end

    prom["prometheus<br/>NodePort 30090"]
    graf["grafana<br/>NodePort 30300"]
  end

  cli -->|":28080"| gw
  cli -->|":28180"| kc
  cli -->|":28447 mTLS"| aud
  cli -->|":29092"| rp
  cli -->|":29090"| prom
  cli -->|":23000"| graf

  gw -->|"JWKS"| kc
  gw -->|"ext_authz gRPC"| opa
  gw -->|"OTLP"| jg
  gw -->|"mTLS, DNS por pod"| pa & pb & pc

  pa --> pga
  pb --> pgb
  pc --> pgc
  pa & pb & pc -->|"mTLS"| dict
  pa & pb & pc -->|"mTLS"| af
  pa & pb & pc <-->|"outbox / eventos"| rp
  spi <-->|"outbox / eventos"| rp
  spi --> pgs
  dict --> pgd
  dict --> rd
  aud -->|"mTLS"| spi & pa & pb & pc

  prom -.->|"kubernetes_sd (pods)"| psps & spi & dict & af & aud & gw & rp
  graf --> prom
  graf --> jg
```

| Componente | Tipo | Imagem / versão | Observação |
|---|---|---|---|
| `pg-psp-a/b/c`, `pg-spi`, `pg-dict` | StatefulSet 1 réplica + PVC 2Gi | `postgres:18.6-alpine` | `shared_buffers=256MB`, `max_connections=200`, `synchronous_commit=on` (igual ao Compose) |
| `redpanda` | StatefulSet 1 réplica + PVC 5Gi | `redpanda:v26.2.4` | listener interno `redpanda:9092`; externo anunciado como `localhost:29092` |
| `redis` | Deployment | `redis:8.8.3-alpine` | sem persistência |
| `keycloak` | Deployment | `keycloak:26.8.0` | `start-dev --import-realm`; realm de `deploy/keycloak/realm-urubu.json` |
| `opa` | Deployment | `opa:1.21.1-envoy-static` | política de `deploy/opa/policy/authz.rego` |
| `gateway` | Deployment | `envoy:v1.39.3` | config adaptada em `deploy/k8s-stack/gateway/envoy.yaml` |
| `psp-a/b/c`, `spi`, `dict`, `antifraude`, `auditor` | Deployment | `urubu-do-pix:dev` (imagem única) | `replicas: 1`, ver "Recursos" |
| `prometheus` | Deployment | `prometheus:v3.15.0` | `kubernetes_sd` de pods anotados |
| `grafana` | Deployment | `grafana:13.0.10` | dashboard `urubu-do-pix` provisionado |
| `jaeger` | Deployment | `jaeger:2.22.0` | memória, `GOMEMLIMIT=300MiB` |

Versões das ferramentas: kind v0.33.0, Kubernetes v1.35.8 (imagem do nó com
digest, a mesma do `urubu-canary`), kubectl v1.35.9 (kustomize v5.7.1), k6 2.3.0.

## Como subir e derrubar

Pré-requisitos no PATH: `docker`, `go`, `kind`, `kubectl`.

```bash
bash deploy/k8s-stack/setup.sh        # cria tudo e espera ficar pronto
bash deploy/k8s-stack/load.sh 50 1m   # carga k6 de dentro do cluster (taxa, duração)
bash deploy/k8s-stack/teardown.sh     # apaga o cluster (--certs apaga também os certificados)
```

O `setup.sh` é idempotente (verificado: segunda execução reaproveita cluster,
certificados e imagem) e faz, em ordem:

1. `docker build -f deploy/docker/Dockerfile -t urubu-do-pix:dev .` (antes do
   cluster, para o build não competir com os pods subindo; `SKIP_BUILD=1` pula);
2. cria o cluster com `kind-config.yaml` e faz `kind load docker-image`;
3. gera os certificados com `go run ./cmd/certgen -out deploy/k8s-stack/.certs`
   (ignorado pelo Git: tem chaves privadas);
4. cria o namespace `pix` e os Secrets `tls-<serviço>` (`ca.crt`, `tls.crt`,
   `tls.key`) e `tls-gateway` (`ca.crt`, `gateway.crt`, `gateway.key`);
5. `kubectl kustomize --load-restrictor=LoadRestrictionsNone deploy/k8s-stack | kubectl apply -f -`.
   O restritor desligado existe porque os ConfigMaps (realm, política Rego,
   dashboard, datasources) são **gerados dos arquivos originais** em
   `deploy/keycloak`, `deploy/opa` e `deploy/observability` (`configMapGenerator`):
   uma única fonte da verdade. Só o `envoy.yaml` foi copiado, porque muda;
6. espera cada StatefulSet/Deployment ficar pronto.

> No Git Bash do Windows, `kubectl exec ... -- /app/auditor` precisa de
> `MSYS_NO_PATHCONV=1` na frente, senão o caminho `/app/...` vira `C:/Program Files/Git/app/...`.

## Portas (host em 127.0.0.1)

| Serviço | Host | NodePort | Compose (para comparar) |
|---|---|---|---|
| Gateway (Envoy) | 28080 | 30080 | 8080 |
| Keycloak | 28180 | 30180 | 8180 |
| Prometheus | 29090 | 30090 | 9090 |
| Grafana | 23000 | 30300 | 3000 |
| Auditor (API mTLS) | 28447 | 30447 | 18447 |
| Redpanda (Kafka externo) | 29092 | 30092 | 19092 |

As portas de host são fixadas pelo `extraPortMappings` do `kind-config.yaml` e só
mudam recriando o cluster. O auditor segue exigindo certificado cliente da CA
do laboratório; o NodePort apenas publica a porta.

Token e Pix pelo host:

```bash
TOK=$(curl -s -X POST http://localhost:28180/realms/urubu/protocol/openid-connect/token \
  -d grant_type=password -d client_id=urubu-app -d username=cliente-a-010 -d password=urubu123 \
  | sed 's/.*"access_token":"\([^"]*\)".*/\1/')
curl -X POST http://localhost:28080/psp-a/v1/payments -H "Authorization: Bearer $TOK" \
  -H "Idempotency-Key: $(date +%s)" -H 'Content-Type: application/json' \
  -d '{"pix_key":"cliente-b-010@urubu.pix","amount_cents":1500}'
```

## Decisões

### Services headless para os PSPs

`psp-a`, `psp-b` e `psp-c` são Services com `clusterIP: None`. O DNS devolve o
IP de **cada pod pronto**, e os clusters `psp_*` do Envoy (mantidos em
`STRICT_DNS`/`ROUND_ROBIN`) viram uma conexão por réplica. Com um ClusterIP, o
Envoy abriria poucas conexões HTTP/2 de longa duração para o IP virtual e o
kube-proxy as fixaria em poucos pods: réplicas novas do autoscaling quase não
receberiam tráfego. Para reagir rápido a réplicas novas, os clusters ganharam
`dns_refresh_rate: 2s` e `respect_dns_ttl: false` (padrão: 5 s). Pods fora do
`readiness` somem do DNS sozinhos. O nome continua sendo `psp-a`, então o
`sni`/SAN do certificado e o `host_rewrite_literal` não mudam, e o auditor
(`https://psp-a:8443`) também funciona (o Go resolve e escolhe um IP). Verificado:
com `psp-a` em 3 réplicas, o `/clusters` do Envoy listou os 3 IPs de pod como
`healthy`, sem reiniciar o gateway.

Fora o Envoy, os clientes Go falam com Services comuns (ClusterIP): o
balanceamento é por conexão. Isto afeta o `antifraude` (chamado pelos PSPs com
HTTP/2 mantido aberto); ver "O que falta".

### `DB_MAX_CONNS` e o `max_connections` do Postgres

Cada banco aceita `max_connections=200` (3 reservadas ao superusuário, mais
margem para conexões fora do pool, como o relay da outbox e a migração).
Orçamento adotado: **no máximo ~180 conexões de pool por banco**.

| Serviço | `DB_MAX_CONNS` por réplica | Réplicas máximas dentro do orçamento |
|---|---|---|
| `psp-a/b/c` | 30 | 6 (6 x 30 = 180) |
| `spi` | 40 | 4 (4 x 40 = 160) |
| `dict` | 30 | 6 (6 x 30 = 180) |

No Compose era 40 para todos (1 réplica). Ao definir `maxReplicas` no HPA/KEDA,
mantenha `maxReplicas x DB_MAX_CONNS <= 180` ou reduza o pool / suba o
`max_connections` (e a memória do pod do banco: o limite de 512Mi comporta
~100 backends ativos junto com `shared_buffers=256MB`). Com mais réplicas do
PSP/SPI, o pooler (PgBouncer) é a saída natural.

### Recursos (requests e limits)

Todo pod tem `requests` e `limits` de CPU e memória, medidos com 50
pagamentos/s (`crictl stats` dos nós; o cluster não tem metrics-server):

| Pod | requests (CPU / mem) | limits (CPU / mem) | Uso medido |
|---|---|---|---|
| `psp-a/b/c` | 100m / 64Mi | 1 / 256Mi (`GOMEMLIMIT=200MiB`) | ~3% de 1 CPU, 20-30 MB |
| `spi` | 100m / 64Mi | 1 / 256Mi | ~3% de 1 CPU, 40 MB |
| `dict` | 100m / 64Mi | 1 / 192Mi | ~0%, 33 MB |
| `antifraude`, `auditor` | 50m / 32Mi | 1 / 128Mi | <1%, 24-29 MB |
| Postgres (x5) | 250m / 384Mi | 2 / 512Mi | 1-7% de 1 CPU, 70-90 MB |
| Redpanda | 500m / 1Gi | 2 / 1280Mi | ~2%, 240 MB |
| Keycloak | 250m / 640Mi | 2 / 1Gi | ~0%, 630 MB |
| Envoy | 250m / 128Mi | 2 / 256Mi | ~1%, 90 MB |
| OPA / Redis | 100m / 64Mi, 50m / 32Mi | 1 / 192Mi, 0,5 / 128Mi | 20 MB, 7 MB |
| Prometheus / Grafana / Jaeger | 100m / 192Mi, 100m / 128Mi, 50m / 128Mi | 1 / 640Mi, 1 / 320Mi, 1 / 384Mi | 47 MB, 147 MB, 46 MB |

A sugestão inicial para os serviços Go (250m/128Mi, 1 CPU/512Mi) foi
**reduzida com os dados**: a 50/s um PSP usa ~30m de CPU, então um request de
250m deixaria o HPA por utilização de CPU (alvo típico de 60-70% do request)
sem reagir. Com 100m, 50/s dá ~30% de utilização. Memória: 256Mi sobra 8x.

**Soma dos limits de memória (réplicas = 1): ~8,06 GiB (8256Mi)**, abaixo do
teto de ~9 GB (o Job k6 acrescenta 512Mi enquanto roda). Cada réplica extra de
PSP/SPI soma 256Mi: escalar muito exige rever o orçamento (16 GB do WSL2).

### Prometheus com `kubernetes_sd`

Um único job `pods` descobre pods do namespace `pix` com `prometheus.io/scrape:
"true"` e usa as anotações `prometheus.io/port`, `/path` e `/job`. Os rótulos
`job` (`urubu`, `envoy`, `redpanda`) e `service` (= rótulo `app`) são os mesmos
do Prometheus do Compose, então o dashboard do Grafana funciona sem mudanças.
Cada réplica vira um alvo com rótulo `pod`, que é o que HPA/KEDA com
Prometheus vão precisar. Verificado: 9 alvos `up` (7 serviços Go, Envoy, Redpanda).

### Outras escolhas

- **Probes.** `startupProbe` (`/healthz`, até 2 min), `readinessProbe`
  (`/readyz`) e `livenessProbe` (`/healthz`) na porta 9100. Sem
  `initContainers`: os serviços Go reiniciam sozinhos até as dependências
  subirem (na subida a frio, `dict` e `psp-c` reiniciaram uma vez).
- **Segurança dos pods Go.** Usuário não-root 65532, `readOnlyRootFilesystem`,
  `capabilities: drop [ALL]`, `seccomp RuntimeDefault`, certificados de Secret
  somente leitura. `enableServiceLinks: false` em todos (evita variáveis como
  `REDIS_PORT=tcp://...`).
- **Espalhamento.** `topologySpreadConstraints` (`ScheduleAnyway`) por nó nos
  serviços Go.
- **OPA.** A política é passada como arquivo (`/policy/authz.rego`), não como
  diretório: o volume de ConfigMap tem links simbólicos e o OPA carregaria a
  política três vezes (`multiple default rules`).
- **Imagem.** `urubu-do-pix:dev` com `imagePullPolicy: IfNotPresent`, carregada
  por `kind load docker-image` (é a mesma tag do Compose).

## Diferenças em relação ao Compose

| Tema | Compose | Kubernetes |
|---|---|---|
| Antifraude | PSPs chamam `toxiproxy:28443` | direto em `https://antifraude:8443` (sem Toxiproxy: **os testes de caos não se aplicam**) |
| Emissor JWT | `http://localhost:8180/realms/urubu` | `http://localhost:28180/realms/urubu` (`KC_HOSTNAME` e `issuer` do Envoy) |
| Certificados | volume `deploy/certs` + serviço `certgen` | Secrets por serviço, gerados pelo `setup.sh` |
| Portas diretas dos serviços (18441-18447, 9101-9107, 5433...) | publicadas | **não** publicadas (só gateway, Keycloak, Prometheus, Grafana, auditor e Redpanda) |
| PSPs | Service/DNS do Compose, 1 instância | Services headless, réplicas configuráveis |
| `DB_MAX_CONNS` | 40 | 30 (PSP, DICT) / 40 (SPI), para caber várias réplicas |
| Healthcheck | `cmd/healthcheck` | probes HTTP do kubelet |
| Prometheus | `static_configs` | `kubernetes_sd_configs` de pods |
| Ordem de subida | `depends_on` | probes + reinício; `setup.sh` espera em ordem |
| Limites de recurso | nenhum | requests/limits em todos os pods |
| Persistência | volumes nomeados | PVC (StorageClass `standard`, local-path do kind) |

## Resultados reais da validação

Ambiente: Windows 11, Ryzen 9 9900X, WSL2 limitado a 16 GB, cluster recém-criado.

**1. Pods.** 20 pods `Running` e `1/1 Ready` (5 Postgres, Redpanda, Redis,
Keycloak, OPA, Envoy, Prometheus, Grafana, Jaeger e os 7 serviços Go), sem
reinícios no regime, exceto a subida a frio descrita acima.

**2. Pix ponta a ponta.** Token em `http://localhost:28180`, `POST
http://localhost:28080/psp-a/v1/payments` (R$ 15,00, `cliente-a-010` para a chave de
`cliente-b-010`): `202 PENDING`, e 3 s depois `COMPLETED` (cerca de 400 ms entre
`created_at` e `completed_at`).

**3. Auditor.** `kubectl exec deploy/auditor -- /app/auditor check --wait=60s`:
`quiescent: true`, `ok: true`, com as 7 invariantes OK (conservação do SPI,
sem liquidação duplicada, livro-razão x saldos, conservação global, lastro dos
PSPs, estados finais, conciliação cruzada). Repetido depois das cargas e depois
do teste de escala: sempre OK.

**4. Suíte e2e do host** (`go test -tags e2e ./tests/e2e`, com
`GATEWAY_URL=http://localhost:28080 KEYCLOAK_URL=http://localhost:28180
KAFKA_BROKERS=localhost:29092 AUDITOR_API_URL=https://localhost:28447
CERTS_DIR=deploy/k8s-stack/.certs`):

| Teste | Resultado |
|---|---|
| `TestCrossPSPPayment`, `TestInternalTransfer` | PASSOU |
| `TestIdempotencyKey` (incl. `concurrent`), `TestMissingIdempotencyKey` | PASSOU |
| `TestInsufficientFunds`, `TestFraudSuspected`, `TestKeyNotFound` | PASSOU |
| `TestMeReturnsOwnAccount` | PASSOU |
| `TestC6GatewaySecurity` (X-User forjado, pagar como outro, token válido) | PASSOU |
| Auditoria final (C1) do `TestMain`, em todas as execuções | PASSOU |
| `TestAuditorReport` | PASSOU, com `kubectl port-forward` para a porta 9100 do auditor e para a API do SPI/PSPs |
| `TestC2IdempotentSettlement` (10 mil reenvios no Kafka externo `localhost:29092`) | PASSOU, com `port-forward` do SPI/PSPs |
| `TestC6DictScanProtection` | PASSOU, com `port-forward` do DICT/PSPs |
| `TestC6MTLSDirect/handshake` (7/7 conexões sem certificado recusadas) | PASSOU |
| `TestC6MTLSDirect/authorization` (10/10 chamadas indevidas recusadas) | PASSOU rodando sozinho |

Sem port-forward, `TestAuditorReport` e `TestC2IdempotentSettlement` falham só
na parte que lê `https://localhost:18444` (API do SPI) e `localhost:9107`: as
portas diretas dos serviços não são publicadas no cluster (diferença acima).
Com `kubectl port-forward` em portas altas (`SPI_API_URL=https://localhost:38444`,
`PSP_A_API_URL=https://localhost:38441`, ..., `AUDITOR_OPS_URL=http://localhost:39107`,
`SPI_OPS_URL=http://localhost:39104`) eles passam. `TestC6MTLSDirect` rodando
inteiro com `port-forward` é instável (o `port-forward` derruba o túnel quando
o servidor recusa o handshake TLS, e então as chamadas seguintes dão "conexão
recusada"); por isso as duas fases foram executadas separadamente.

**Não executados** (não se aplicam ao cluster): `tests/chaos` (dependem do
Toxiproxy, do Docker do Compose e de derrubar contêineres) e `tests/canary`
(são do cluster `urubu-canary`).

**5. Carga (k6 2.3.0, Job dentro do cluster, `bash deploy/k8s-stack/load.sh 50 1m`).**
Duas execuções, a segunda já com os limites reduzidos:

| | Execução 1 | Execução 2 |
|---|---|---|
| Pagamentos aceitos (202) | 3001 | 3001 |
| Erros / descartadas | 0 / 0 | 0 / 0 |
| `http_req_failed` | 0,00% | 0,00% |
| `create_payment` p99 | 8,0 ms | 7,9 ms |
| Fim a fim no servidor (p99, Prometheus) | 0,091 s | 0,087 s |
| Fim a fim observado pelo cliente (p99) | 214,8 ms | 213,7 ms |
| Thresholds | todos OK | todos OK |

Auditor `ok: true` após a carga; sem reinício nem OOM em nenhum pod.

**6. Escala dos PSPs.** `psp-a` com 3 réplicas: o Envoy passou a listar os 3 IPs
de pod (`healthy`) em ~8 s; voltou a 1 réplica sem erro.

**Consumo em repouso** (cluster saudável, sem carga, `docker stats` dos nós):
control-plane 0,9 GiB, worker 1,3 GiB, worker2 1,5 GiB: **~3,7 GiB** no total
(CPU: ~8-25% de um núcleo por nó).

## O que falta para o autoscaling

1. **Relay da outbox seguro com várias réplicas** (outro agente). Sem isso, não
   escale PSP/SPI: cada réplica roda um relay e publicaria os mesmos eventos.
2. **metrics-server** (HPA por CPU/memória) e/ou **KEDA** com o scaler do
   Prometheus (`prometheus:9090` já tem as séries por `pod`;
   escolher a métrica entre as que o dashboard já usa). Nenhum dos dois está instalado.
3. **Definir `maxReplicas` respeitando o orçamento**: de conexões
   (`maxReplicas x DB_MAX_CONNS <= 180`, tabela acima) e de memória (cada réplica
   de PSP/SPI soma 256Mi em limits; hoje ~8,06 GiB, teto ~9 GB).
4. **Antifraude e DICT** são chamados por Service ClusterIP: com HTTP/2 mantido
   aberto, as réplicas novas receberiam pouco tráfego. Usar Service headless e
   resolução por pod no cliente, ou fechar conexões periodicamente.
5. **Um só Envoy** (`replicas: 1`, rate limit local de ~3000 req/s): para
   escalar a borda, mais réplicas dividem o limite de taxa (é por instância).
6. **Partições dos tópicos**: o paralelismo dos
   consumidores é limitado pelo número de partições dos tópicos `pix.*`; conferir
   (`rpk topic describe`) antes de escalar consumidores.
7. **PodDisruptionBudget** e `preStop`/`terminationGracePeriod` ajustados à
   duração de uma requisição, para a redução de réplicas não cortar pagamentos
   em voo.
