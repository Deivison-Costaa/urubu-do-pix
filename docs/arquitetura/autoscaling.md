# Autoscaling horizontal no Kubernetes (kind `urubu-k8s`)

Base: [kubernetes.md](kubernetes.md). Decisão: [ADR-0014](../adr/0014-autoscaling-horizontal.md). Medido em 2026-10-10/11 numa máquina só (Windows 11, Ryzen 9 9900X de 24 threads, WSL2 com 16 GB, com outros contêineres de outros projetos na mesma VM).

## Resumo honesto

- O autoscaling funciona (réplicas sobem e descem com o tráfego, nos dois mecanismos), mas **nesta máquina o teto não é de réplicas**: é o disco do host (fsync de 5 Postgres e do Redpanda) e a memória da VM do WSL. A meta de 3.000 Pix/s **não foi alcançada**; as rodadas pararam sozinhas ao saturar.
- Sem autoscaling (1 réplica de cada, rodada A): sustenta **~500 Pix/s** com p99 fim a fim ≤ 0,2 s e satura em 1.000/s (SPI e PSPs no limite de 1 CPU).
- Com autoscaling (rodada B): a **criação** sustenta ~1.000 Pix/s (857/s em média no degrau de 1.500), mas o p99 fim a fim só cumpre ≤ 2 s até ~500/s em regime estável e tem picos de 8-9 s a cada escala (rebalanceamento dos consumidores Kafka). Acima de 1.000/s a liquidação (SPI e seu Postgres) não acompanha e a fila cresce.
- Teto com p99 ≤ 2 s e erros < 1%: **~500 a 700 Pix/s sustentados**.
- Zero erros de API em todas as rodadas; o **auditor deu quiescente com as 7 invariantes OK ao final de A, B1 e B2**: o dinheiro foi conservado com réplicas nascendo e morrendo.

## Desenho

```mermaid
flowchart LR
  k6["k6 (Job, ramp.js)"] --> gw["gateway Envoy<br/>HPA CPU 1-6"]
  gw -->|ext_authz| opa["OPA (headless)<br/>HPA CPU 1-8"]
  gw -->|"mTLS, DNS por pod"| psp["psp-a/b/c<br/>HPA CPU 1-6 cada"]
  psp -->|"HTTP/1.1, conexão renovada a cada 10 s"| af["antifraude<br/>HPA CPU 1-6"]
  psp -->|"idem"| dict["dict<br/>HPA CPU 1-6"]
  psp <--> rp[("Redpanda<br/>48 partições")]
  rp <--> spi["spi<br/>KEDA por lag 1-3"]
  ms["metrics-server"] -.->|CPU| hpa["HPA"]
  keda["KEDA (scaler Kafka)"] -.->|lag do grupo spi| rp
  keda --> spi
  hpa --> gw & opa & psp & af & dict
  prom["Prometheus"] -.-> col["coletor (tests/load/collector)"]
```

| Componente | Mecanismo | Métrica / alvo | min-max | request / limit de CPU |
|---|---|---|---|---|
| psp-a/b/c | HPA | CPU 70% do request | 1-6 | 700m / 1 |
| dict | HPA | CPU 70% | 1-6 | 600m / 1 |
| antifraude | HPA | CPU 70% | 1-6 | 300m / 1 |
| gateway (Envoy) | HPA | CPU 70% | 1-6 | 1000m / 2 (`--concurrency 2`) |
| OPA | HPA | CPU 70% | 1-8 | 700m / 1 |
| spi | KEDA (`keda-hpa-spi`) | lag do grupo `spi` em `pix.orders` e `pix.responses`, 200 por réplica | 1-3 (B1: 1-8) | 700m / 1 |

Todos com `behavior`: subida sem estabilização (dobra ou soma 4 pods a cada 15 s) e descida com estabilização de 60 s, no máximo 50% a cada 30 s. `PodDisruptionBudget` com `minAvailable: 50%` em cada um.

A redução de réplicas do HPA/KEDA não passa pelo PDB (ele protege evicção voluntária, como drain de nó). Quem protege os pagamentos em voo é o `preStop` (`sleep` de 5 s nos serviços Go e 8 s no Envoy/OPA, para sair dos Endpoints/DNS antes do SIGTERM), o `platform.Run` (SIGTERM encerra o servidor com até 10 s para esvaziar as requisições, e o consumidor commita o que processou) e `terminationGracePeriodSeconds: 30`. Nenhuma rodada teve erro de API na descida.

### Por que cada métrica

- **CPU para o que é síncrono e sem estado** (gateway, OPA, PSP no caminho HTTP, dict, antifraude): a CPU acompanha a taxa e é o recurso que o limite de 1 CPU esgota primeiro. Os requests foram calibrados com medição (ensaio de 800/s com 1 réplica: psp ~1 CPU, spi ~1, dict 0,5, gateway 0,6, OPA 0,75, antifraude 0,26). Com request de 700m e alvo de 70%, o HPA reage perto de 0,5 CPU, metade do limite, antes do estrangulamento.
- **Lag para o SPI**: ele é um consumidor Kafka; a fila crescente é o sinal direto de que não dá conta, seja qual for o recurso em falta (CPU ou banco). O scaler Kafka do KEDA funciona com o Redpanda, com uma condição: o broker anuncia `redpanda.pix.svc.cluster.local:9092` (FQDN), porque o KEDA (namespace `keda`) resolve o endereço anunciado e o nome curto `redpanda` não resolve fora do namespace `pix`.

### Balanceamento para réplicas novas (provado)

O kube-proxy balanceia por **conexão**. Os PSPs falam com `dict` e `antifraude` por Service ClusterIP, com HTTP/2 (`ForceAttemptHTTP2`), e réplicas novas não recebiam nada. Medido (500 Pix/s, escala de 1 para 3 réplicas aos 45 s): sem a correção, 100% das requisições continuaram no pod antigo durante 150 s ([distribuicao-sem-correcao.csv](../resultados/distribuicao-sem-correcao.csv), colunas `rps_by_pod_*`).

Correção mínima em `pkg/platform` (`ClientOptions`; testes `TestClientOptionsHTTP1Only` e `TestClientOptionsMaxConnAgeRenewsConnections`): `HTTP_CLIENT_HTTP1_ONLY=true` (o pool HTTP/1.1 abre uma conexão por requisição concorrente) e `HTTP_CLIENT_MAX_CONN_AGE=10s` (renova o transporte). Com ela, as réplicas novas recebem tráfego em ~30 s ([distribuicao-com-correcao.csv](../resultados/distribuicao-com-correcao.csv)). Nos outros saltos: Envoy para PSP já usa Service headless com DNS por pod; o OPA virou headless (Envoy `STRICT_DNS`); do k6 para o gateway, o Envoy encerra conexões com `max_connection_duration: 20s`.

## Mudanças para a carga alta

- `KAFKA_PARTITIONS=48`; 500 contas por PSP (`SEED_ACCOUNTS`), 500 usuários por PSP no Keycloak (`cmd/realmgen -users 500`, arquivo `scale/realm-urubu-500.json`; o ConfigMap passa de 256 KiB, então o `apply` é server-side) e `SPI_INITIAL_RESERVES` de 500 x 1.000.000 centavos por PSP.
- Overlay `deploy/k8s-stack/scale` (`PROFILE=scale bash setup.sh`): Postgres com `max_connections=300`, `max_wal_size=2GB`, `checkpoint_timeout=15min`; Redpanda com `--smp=4` (com `--smp=1` ele já usava 0,7 CPU a 800/s); `AUDITOR_INTERVAL=60s`; auditor com 3 GiB.
- Orçamento de conexões: `DB_MAX_CONNS` 25 por PSP (6 x 25 = 150 ≤ 300), 8 no SPI (8 x 8 = 64 ≤ 300), 30 no dict.
- Envoy: rate limit local de 30.000 req/s por réplica, tracing 1%, log de acesso amostrado em 10%, `--concurrency 2`. Serviços Go: `OTEL_SAMPLE_RATIO=0.01`.
- Gauges por réplica (`outbox_pending`) lidos com `max`.

### Mudança de código no SPI (HOLD)

Achado: com muitas conexões do SPI, o HOLD caía no **caminho lento** (travar os 16 shards da reserva de um participante) em ~12% das ordens, não por falta de saldo, mas porque os 16 shards estavam todos travados por outras transações (o `SKIP LOCKED` não achava shard livre). Isso formava um comboio (50 sessões em `Lock:tuple`, `pg-spi` a 3,6 CPUs para ~700 pagamentos/s) e a liquidação travava por minutos.

Correção em `internal/spi/reserve.go`: antes do caminho lento, o HOLD **espera o lock de um único shard**, o do hash do EndToEndID (`holdWaitSQL`), sem segurar nenhum outro (depois do `ROLLBACK TO SAVEPOINT`), portanto sem aresta de ciclo. Se esse shard não cobre, volta ao savepoint e segue ao caminho lento. Nova métrica `path="wait"`. Teste novo `TestHoldWaitsForTheHashShardWhenEveryShardIsLocked`; `go test -race -tags integration -p 1 ./internal/spi/...` passa, incluindo `TestShardedReserveHasNoDeadlocks` (0 deadlocks). Efeito medido: de ~80 mil HOLDs lentos em ~630 mil (12,7%) para 0 lentos e 762 em `wait` em 132 mil. Também corrigi o `TestTopics` (esperava 12 partições fixas; o padrão agora vem de `KAFKA_PARTITIONS`).

## Como reproduzir

```bash
PROFILE=scale bash deploy/k8s-stack/setup.sh          # cluster novo, estado limpo
bash deploy/k8s-stack/autoscaling.sh install          # metrics-server v0.9.0 + KEDA 2.20.2
bash deploy/k8s-stack/autoscaling.sh on               # rodada B (omita para a rodada A)
MAX_NODES_GB=12.5 bash deploy/k8s-stack/ramp.sh B     # k6 (ramp.js), coletor e auditor
```

`ramp.sh` gera em `docs/resultados/`: `rampa-<rodada>-evidencias.csv` (a cada 10 s: alvo, taxas 2xx/4xx/5xx, p99 de criação e fim a fim, lag, réplicas prontas e desejadas, CPU por componente via metrics-server, `pg_stat_activity` dos cinco bancos, taxa por pod de antifraude/dict/gateway/OPA/SPI, RAM livre e CPU do host, memória dos nós), `-k6.txt`, `-degraus.csv` e `-auditor.txt`.

O coletor é o freio: para o k6 (SIGTERM, que ainda imprime o resumo) se a RAM livre do Windows ficar abaixo de 3 GB, se os nós passarem de 12,5 GB, ou se o p99 fim a fim passar de 10 s por 30 s (saturação). Depois, o auditor repete `check --wait=180s` até ficar quiescente. Arquivos: A = `rampa-A-*`; B2 (final, SPI até 3) = `rampa-B2-*`; B1 (SPI até 8) = `rodada-B-spi8/`. O monitor do host é `autoscaling-host-2.csv`.

## Resultados

Rampa: 100, 500, 1.000, 1.500, 2.000, 2.500 e 3.000/s, 2 min por degrau, interrompida ao saturar. Colunas: criações aceitas (HTTP 202) por segundo, liquidações concluídas por segundo, p99 da criação (máximo das amostras), p99 fim a fim no servidor (`pix_e2e_latency_seconds`, mediana e máximo das amostras do degrau), maior lag do SPI e réplicas máximas.

**Rodada A: autoscaling desligado (1 réplica de cada)**

| Degrau | Criação/s | Conclusão/s | p99 criação | p99 fim a fim (med / máx) | Lag SPI máx | Réplicas |
|---|---|---|---|---|---|---|
| 100 | 103 | 88 | 10 ms | 0,09 / 0,50 s | 205 | 1 |
| 500 | 503 | 429 | 20 ms | 0,10 / 0,19 s | 812 | 1 |
| 1.000 | 760 | 667 | 67 ms | **28 / 29,8 s** | 13.862 | 1 |

Parou na saturação em 1.000/s. Auditor: quiescente, 7/7 OK. Erros de API: 0. Gargalo: `spi` (987m de 1 CPU) e `psp-*` (977m) no limite de CPU; depois `pg-spi` com 1,2 a 1,6 CPUs e fila crescente.

**Rodada B2: autoscaling ligado (SPI até 3 réplicas)**

| Degrau | Criação/s | Conclusão/s | p99 criação | p99 fim a fim (med / máx) | Lag SPI máx | PSP a/b/c, SPI, dict, antifraude, gateway, OPA |
|---|---|---|---|---|---|---|
| 100 | 109 | 92 | 150 ms | 0,70 / 0,88 s | 424 | 1/1/1, 1, 1, 1, 1, 1 |
| 500 | 507 | 423 | 340 ms | 1,32 / **8,02 s** | 2.215 | 2/2/2, 3, 1, 1, 1, 1 |
| 1.000 | 999 | 870 | 206 ms | **9,0 / 9,8 s** | 4.749 | 3/3/3, 3, 2, 2, 1, 2 |
| 1.500 | 749 (k6 descartou 4.054 iterações) | 686 | 485 ms | **29,8 s** | 28.766 | 3/3/3, 3, 2, 2, 2, 3 |

Parou no degrau de 1.500/s. Auditor: quiescente, 7/7 OK (`held=0`, 0 liquidações duplicadas, reservas iguais ao total inicial). Erros de API: 0.

**Rodada B1 (SPI até 8 réplicas)**, em `rodada-B-spi8/`: criação de 736/s no degrau de 1.000, SPI foi a 8 réplicas, 65 conexões ativas e 20 sessões em lock no `pg-spi`, p99 fim a fim de 29,8 s; auditor também 7/7 OK. Foi o motivo de limitar o SPI a 3 réplicas.

### Leitura dos números

1. **O autoscaling amplia o que o sistema aceita**: de ~760/s (A) para ~1.000/s sustentados (B2), com PSPs 1 a 3, dict e antifraude 1 a 2, OPA 1 a 3 e SPI 1 a 3, e descida automática depois da rampa (ver o CSV).
2. **Mas não melhora a latência fim a fim e a piora durante a escala**: nos degraus de 500/s o p99 chegou a 8-9 s em B contra 0,19 s em A. Cada escala dispara rebalanceamento dos grupos de consumo (PSP e SPI revogam dezenas de partições e esperam esvaziar as filas dos workers, ~10 s de consumo parado). O critério p99 ≤ 2 s fica **cumprido só em regime estável até ~500/s**.
3. **Teto**: ~500 a 700 Pix/s com p99 ≤ 2 s e erros < 1%; ~1.000/s de criação com latência fora do critério; nada acima de 1.500/s.

### Gargalo (evidência)

- **Não é a CPU do host nem o número de réplicas**: CPU total do PC com média de 45 a 50% nas rodadas (picos de 89 a 98% só nos instantes de escala).
- **É o disco C: e a memória da VM**: `disk_c_busy_pct` com média de 177 a 687% e picos de 1.285 a 7.501% (profundidade de fila; acima de 100% é saturado), fila de disco até 59, escrita até 897 MB/s, e a **VM do WSL em 15,1 GB de 16 GB** com swap em uso (`autoscaling-host-2.csv`, coluna `wsl_vm_mem_gb`). Cada pagamento faz cerca de 6 commits com fsync em 4 bancos (PSP pagador, SPI duas vezes, PSP recebedor) mais o log do Redpanda, tudo no mesmo disco; `synchronous_commit=on` foi mantido.
- **Dentro do SPI**: `pg-spi` foi o banco mais carregado (até 2,7 CPUs), e a reserva de 16 shards por participante é disputada por linha: com 65 conexões (8 réplicas x 8) houve 20 sessões em `Lock` (B1). Mais réplicas do SPI não ajudam, porque há um Postgres só, limitado por fsync (ADR-0010).
- Redpanda: até 1,7 CPU com `--smp=4`; não limitou.

## O que mudaria para ir além

- Separar os volumes dos bancos em discos físicos distintos (NVMe dedicado, fora do vhdx do WSL) e dar mais RAM à VM (ela estava em swap): é o primeiro limite.
- Sharding do SPI por faixa de EndToEndID ou por participante (vários bancos) em vez de um só `pg-spi`; PgBouncer para reduzir o número de conexões.
- `synchronous_commit` por transação (mantido em `on` por durabilidade; o ADR-0010 rejeitou `off` para ordens de dinheiro) e processamento em lote com uma transação por lote no SPI.
- Reduzir o impacto dos rebalanceamentos: `group.instance.id` estático (StatefulSet), escalar o SPI em passos menores e manter ao menos 2 réplicas.
- Escalar também pelo p99 fim a fim (KEDA com Prometheus) e rodar o k6 fora da máquina, pois ele consome ~0,7 CPU e ~3 GB só para gerar a carga.
