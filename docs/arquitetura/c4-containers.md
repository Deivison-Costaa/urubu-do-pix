# C4 nível 2: containers

Cada serviço é um processo Go com banco próprio. A comunicação síncrona (HTTPS com mTLS) fica nas consultas que precisam de resposta imediata (chave no DICT, score no antifraude). As etapas do pagamento que mexem em saldo andam por mensagens no Redpanda, gravadas antes numa outbox na mesma transação do saldo ([ADR-0001](../adr/0001-saga-orquestrada-pelo-spi.md), [ADR-0002](../adr/0002-mensageria-redpanda.md) e [ADR-0009](../adr/0009-transactional-outbox-e-inbox.md)). Os nomes são os dos serviços no `compose.yaml`.

O auditor também lê o SPI e cada PSP; a observabilidade recebe métricas e traces de todos. Essas setas estão nas vistas abaixo, para não poluir o desenho principal.

```mermaid
flowchart TB
    cliente["👤 <b>Cliente</b><br/><i>[Pessoa]</i>"]
    operador["👤 <b>Equipe de operação</b><br/><i>[Pessoa]</i>"]

    subgraph borda["Borda (rede borda)"]
        direction LR
        idp["<b>keycloak</b><br/><i>[Keycloak 26.8]</i><br/>OIDC, emite JWT"]
        gateway["<b>gateway</b><br/><i>[Envoy 1.39]</i><br/>JWT, rate limit,<br/>health check ativo"]
        opa["<b>opa</b><br/><i>[OPA 1.21]</i><br/>Autorização em Rego"]
    end

    subgraph bancos["Bancos simulados: mesmo código, uma instância por banco"]
        direction LR
        pspA["<b>psp-a</b><br/><i>[Go]</i><br/>Banco Carcará<br/>ISPB 00000001"]
        pspB["<b>psp-b</b><br/><i>[Go]</i><br/>Banco Gavião<br/>ISPB 00000002"]
        pspC["<b>psp-c</b><br/><i>[Go]</i><br/>Banco Coruja<br/>ISPB 00000003"]
    end

    subgraph nucleo["Núcleo (rede nucleo)"]
        direction LR
        dict["<b>dict</b><br/><i>[Go]</i><br/>Chave Pix → conta"]
        tox["<b>toxiproxy</b><br/><i>[Toxiproxy 2.12]</i><br/>Falhas sob demanda<br/>dos testes"]
        af["<b>antifraude</b><br/><i>[Go, sem estado]</i><br/>Score de risco"]
        broker[["<b>redpanda</b><br/><i>[Redpanda 26.2 / API Kafka]</i><br/>pix.orders, pix.responses,<br/>pix.psp.&lt;ISPB&gt; e DLQs"]]
        spi["<b>spi</b><br/><i>[Go]</i><br/>Orquestra a SAGA e liquida<br/>entre contas de reserva"]
        auditor["<b>auditor</b><br/><i>[Go]</i><br/>Invariantes do dinheiro"]
    end

    subgraph dados["Dados: um banco por serviço, cada um numa rede interna"]
        direction LR
        dbA[("<b>pg-psp-a</b><br/><i>[PostgreSQL 18]</i>")]
        dbB[("<b>pg-psp-b</b><br/><i>[PostgreSQL 18]</i>")]
        dbC[("<b>pg-psp-c</b><br/><i>[PostgreSQL 18]</i>")]
        dbD[("<b>pg-dict</b><br/><i>[PostgreSQL 18]</i>")]
        cache[("<b>redis</b><br/><i>[Redis 8.8]</i><br/>Cache e token bucket")]
        dbS[("<b>pg-spi</b><br/><i>[PostgreSQL 18]</i><br/>Reservas e transferências")]
    end

    obs["<b>Observabilidade</b><br/><i>[Prometheus, Grafana, Jaeger]</i><br/>Métricas e traces de todos"]
    certgen["<b>certgen</b><br/><i>[Go, roda uma vez]</i><br/>CA e certificados mTLS"]

    cliente -- "login [HTTP, OIDC]" --> idp
    cliente -- "pagamentos [HTTP/JSON + JWT]" --> gateway
    gateway -- "JWKS" --> idp
    gateway -- "ext_authz [gRPC]" --> opa
    gateway -- "HTTPS mTLS, CN=gateway" --> pspA & pspB & pspC

    pspA & pspB & pspC -- "consulta chave [HTTPS mTLS]" --> dict
    pspA & pspB & pspC -- "score [HTTPS mTLS,<br/>circuit breaker e hedging]" --> tox
    tox -- "TCP, TLS de ponta a ponta" --> af
    pspA & pspB & pspC <-- "ordens, aceites, avisos<br/>[Kafka, via outbox]" --> broker
    broker <-- "pix.orders, pix.responses /<br/>pix.psp.&lt;ISPB&gt;" --> spi
    auditor -- "snapshots [HTTPS mTLS]" --> spi

    pspA --- dbA
    pspB --- dbB
    pspC --- dbC
    dict --- dbD
    dict --- cache
    spi --- dbS

    operador -- "painéis e traces" --> obs
    operador -- "relatório" --> auditor

    classDef pessoa fill:#08427b,stroke:#052e56,color:#fff
    classDef container fill:#438dd5,stroke:#2e6295,color:#fff
    classDef apoio fill:#85bbf0,stroke:#5d82a8,color:#0b2a4a
    class cliente,operador pessoa
    class idp,gateway,opa,pspA,pspB,pspC,spi,dict,af,broker,auditor,dbA,dbB,dbC,dbS,dbD,cache container
    class obs,certgen,tox apoio
    style borda fill:#f5f8fc,stroke:#2e6295
    style bancos fill:#f5f8fc,stroke:#2e6295,stroke-dasharray: 3 3
    style nucleo fill:#f5f8fc,stroke:#2e6295
    style dados fill:#f5f8fc,stroke:#2e6295
```

## Containers

| Container | Tecnologia | Responsabilidade | Dados | Exposto na borda? |
|---|---|---|---|---|
| `gateway` | Envoy | Ponto único de entrada: remove `x-user*`, valida o JWT, consulta o OPA, rate limit, roteia `/psp-{a,b,c}/` por mTLS, health check ativo em `/readyz`, bloqueia `/metrics` e `/internal/` | não | sim |
| `keycloak` | Keycloak | Realm `urubu`: login OIDC e emissão do JWT, com o atributo `ispb` de cada usuário | realm importado | sim (login) |
| `opa` | OPA | Política de autorização em Rego: cada usuário só usa a API do próprio banco; falha fechada | política em arquivo | não |
| `psp-a`, `psp-b`, `psp-c` | Go | Contas de clientes, débito e crédito, outbox e inbox; inicia o pagamento e registra as chaves no DICT | PostgreSQL próprio | sim, só via gateway |
| `spi` | Go | Recebe ordens, bloqueia o valor (hold), pede o aceite ao recebedor, liquida ou devolve, e avisa os dois lados | PostgreSQL próprio | não |
| `dict` | Go | Resolve chave Pix em conta; cache-aside e token bucket por pagador e por PSP | PostgreSQL + Redis | não |
| `antifraude` | Go | Score de risco determinístico por pagamento; sem estado; recebe o canary no Kubernetes | não | não |
| `auditor` | Go | Verifica as sete invariantes do dinheiro, lendo só as APIs internas | não (lê APIs) | não |
| `redpanda` | Redpanda | Tópicos `pix.orders`, `pix.responses` e `pix.psp.<ISPB>`, com DLQ | log próprio | não |
| `toxiproxy` | Toxiproxy | Fica entre os PSPs e o antifraude; os testes de caos injetam latência e corte por ele | não | não |
| `prometheus`, `grafana`, `jaeger` | Prometheus, Grafana, Jaeger | Coletam `/metrics` e traces OTLP; painel `urubu-do-pix` | séries temporais, traces em memória | só em 127.0.0.1 |
| `certgen` | Go | Roda uma vez, sem rede: gera a CA e os certificados mTLS em `deploy/certs` | arquivos | não |

## Redes do Docker Compose

A segmentação aplica o Zero Trust já no ambiente local ([ADR-0003](../adr/0003-zero-trust-borda-e-rede.md)):

| Rede | Quem participa |
|---|---|
| `borda` | gateway, keycloak, opa, PSPs (e o k6, no perfil `load`) |
| `nucleo` | PSPs, spi, dict, antifraude, auditor, redpanda, toxiproxy |
| `db-psp-a`, `db-psp-b`, `db-psp-c`, `db-spi`, `db-dict` (internas) | cada serviço com o seu banco; o dict também com o redis |
| `observabilidade` | serviços Go, gateway, redpanda, prometheus, grafana, jaeger (e o k6) |

Um PSP não alcança o banco de outro PSP, e nenhum banco é alcançável pela borda. Os containers rodam com o sistema de arquivos somente leitura, `cap_drop: [ALL]` e `no-new-privileges`. O teste de fumaça (`scripts/fumaca.sh`) verifica isso.

## Mensageria

```mermaid
flowchart LR
    subgraph psps["psp-a, psp-b, psp-c"]
        pspOut["relay da outbox<br/>(publica)"]
        pspIn["consumidor<br/>grupo psp-ISPB"]
    end
    pgp[("pg-psp-*<br/>estado, outbox e inbox")]

    subgraph rp["redpanda: API Kafka, 12 partições por tópico, fator de replicação 1"]
        orders[["pix.orders"]]
        responses[["pix.responses"]]
        pspt[["pix.psp.00000001<br/>pix.psp.00000002<br/>pix.psp.00000003"]]
        dlq[["DLQs: pix.orders.dlq, pix.responses.dlq<br/>e uma pix.psp.ISPB.dlq por PSP"]]
    end

    subgraph spiG["spi"]
        spiIn["consumidor<br/>grupo spi"]
        spiOut["relay da outbox<br/>(publica)"]
    end
    pgs[("pg-spi<br/>estado, outbox e inbox")]

    pgp -->|"SQL, lê a outbox"| pspOut
    pspIn -->|"SQL, TX com inbox"| pgp
    pspOut -->|"Kafka: PaymentOrder"| orders
    pspOut -->|"Kafka: CreditResponse"| responses
    orders -->|"Kafka, fetch"| spiIn
    responses -->|"Kafka, fetch"| spiIn
    spiIn -->|"SQL, TX com inbox"| pgs
    pgs -->|"SQL, lê a outbox"| spiOut
    spiOut -->|"Kafka: CreditRequest e SettlementNotice"| pspt
    pspt -->|"Kafka, fetch"| pspIn
    spiIn -.->|"mensagem sem conserto"| dlq
    pspIn -.->|"mensagem sem conserto"| dlq
```

| Tópico | Produtor (via outbox) | Consumidor (grupo) | Tipos |
|---|---|---|---|
| `pix.orders` | `psp-a/b/c` | `spi` (grupo `spi`) | `PaymentOrder` |
| `pix.responses` | `psp-a/b/c` | `spi` (grupo `spi`) | `CreditResponse` |
| `pix.psp.<ISPB>` | `spi` | o PSP dono do ISPB (grupo `psp-<ISPB>`) | `CreditRequest`, `SettlementNotice` |
| `<tópico>.dlq` | o consumidor que desistiu da mensagem | ninguém (inspeção manual) | qualquer; cabeçalhos `dlq_error` e `dlq_attempts` |

Envelope JSON comum (`contracts.Envelope`): `message_id`, `type`, `end_to_end_id`, `source`, `occurred_at` e `payload`. A chave do registro é o EndToEndId, e os cabeçalhos são `type`, `message_id` e `traceparent`.

## Observabilidade e injeção de falhas

```mermaid
flowchart LR
    svcs["serviços Go<br/>psp-a/b/c, spi, dict,<br/>antifraude, auditor"]
    gw["gateway<br/>[Envoy]"]
    rp["redpanda"]
    jaeger["jaeger<br/>[Jaeger 2.22]<br/>UI :16686"]
    prom["prometheus<br/>[Prometheus 3.15]<br/>:9090"]
    graf["grafana<br/>[Grafana 13.0]<br/>:3000"]
    tox["toxiproxy<br/>[Toxiproxy 2.12]<br/>API :8474"]
    af["antifraude"]
    k6["k6<br/>[perfil load]"]
    tests["testes e2e e de caos<br/>[go test no host]"]
    docker["Docker Engine<br/>kill, restart, network"]

    svcs -->|"OTLP/HTTP :4318, traces"| jaeger
    gw -->|"OTLP/gRPC :4317, traces"| jaeger
    prom -->|"HTTP, /metrics :9100 a cada 5 s"| svcs
    prom -->|"HTTP, /stats/prometheus :9902"| gw
    prom -->|"HTTP, /public_metrics :9644"| rp
    graf -->|"PromQL"| prom
    graf -.->|"datasource Jaeger"| jaeger
    svcs -->|"HTTPS mTLS :28443"| tox
    tox -->|"TCP :8443"| af
    k6 -->|"HTTP + JWT"| gw
    tests -->|"HTTP + JWT"| gw
    tests -->|"HTTPS mTLS, certificado tester"| svcs
    tests -->|"HTTP :8474, latência e corte"| tox
    tests -->|"docker CLI"| docker
```

## Inventário

As portas de host ficam só em `127.0.0.1` (`BIND_ADDR`) e todas podem ser trocadas no `.env` (ver `.env.example`); a tabela mostra o padrão. Bancos, Redis, OPA e o admin do Envoy não têm porta de host.

| Container | Tecnologia (versão) | Porta interna → host (padrão) | Banco / estado |
|---|---|---|---|
| `gateway` | Envoy v1.39.3 | 8080 → `GATEWAY_PORTA` (8080); 9902 só para o Prometheus; admin 9901 só no loopback do container | sem estado |
| `opa` | OPA 1.21.1 (`envoy-static`) | 9191 (gRPC) | política em arquivo |
| `keycloak` | Keycloak 26.8.0 (`start-dev`) | 8080 → 8180 | realm de `deploy/keycloak/realm-urubu.json` |
| `psp-a`, `psp-b`, `psp-c` | Go (`cmd/psp`) | 8443 (mTLS), 9100 (ops) → 18441/18442/18443 e 9101/9102/9103 | `pg-psp-a/b/c`: `accounts`, `pix_keys`, `payments`, `inbound_payments`, `ledger_entries`, `outbox`, `inbox` |
| `spi` | Go (`cmd/spi`) | 8443, 9100 → 18444, 9104 | `pg-spi`: `reserve_shards`, `spi_meta`, `transfers`, `ledger_entries`, `outbox`, `inbox` |
| `dict` | Go (`cmd/dict`) | 8443, 9100 → 18445, 9105 | `pg-dict` (`pix_keys`) e `redis` (sem persistência) |
| `antifraude` | Go (`cmd/antifraude`) | 8443, 9100 → 18446, 9106 | sem estado |
| `auditor` | Go (`cmd/auditor`) | 8443, 9100 → 18447, 9107 | sem estado |
| `redpanda` | Redpanda v26.2.4 | 9092 (interna), 19092 → 19092, 9644 (métricas) | volume |
| `toxiproxy` | Toxiproxy 2.12.0 | 8474 (API) → 8474; 28443 (antifraude), 28444 (dict, sem uso) | `deploy/toxiproxy/toxiproxy.json` |
| `jaeger` | Jaeger 2.22.0 | 4317, 4318 (internas), 16686 → 16686 | memória |
| `prometheus` | Prometheus 3.15.0 | 9090 → 9090 | volume |
| `grafana` | Grafana 13.0.10 | 3000 → 3000 | arquivos provisionados |
| `certgen` | Go (`cmd/certgen`, mesma imagem) | — | `deploy/certs` |
| `k6` | k6 2.3.0 (perfil `load`) | — | `tests/load/results` |

As portas de API dos serviços Go (`18441` a `18447`) existem para os testes, que usam o certificado `tester`; sem um certificado da CA, ninguém passa delas. Todos os serviços Go expõem na porta de operação (`9100`, HTTP simples) `/metrics`, `/healthz` e `/readyz`. A imagem é distroless (sem shell): o healthcheck é o binário `/app/healthcheck`.

## Protocolos e autenticação por aresta

| Origem → destino | Protocolo | Autenticação |
|---|---|---|
| Cliente → `gateway` | HTTP | JWT Bearer do Keycloak (o gateway **não** termina TLS) |
| `gateway` → `keycloak` | HTTP, JWKS | cache de 300 s |
| `gateway` → `opa` | gRPC `ext_authz` | rede `borda`; timeout de 0,5 s, falha fechada |
| `gateway` → `psp-*` | HTTPS, mTLS | certificado `CN=gateway`; o Envoy confere o SAN do PSP |
| `psp-*` → `dict` | HTTPS, mTLS | CN `psp-*`; `X-Payer-Id` informa o pagador |
| `psp-*` → `antifraude` (via `toxiproxy`) | HTTPS, mTLS sobre TCP | CN `psp-*`; nome esperado `antifraude` |
| `auditor` → `psp-*`, `spi` | HTTPS, mTLS | CN `auditor` |
| Serviços Go → PostgreSQL | SQL (pgx), sem TLS | usuário e senha de laboratório, na rede interna do banco |
| `dict` → `redis` | RESP sobre TCP | sem senha, na rede `db-dict` |
| Serviços Go → `redpanda` | Kafka, `PLAINTEXT` | nenhuma, na rede `nucleo` |
| Serviços Go → `jaeger` | OTLP/HTTP | — |
| `gateway` → `jaeger` | OTLP/gRPC | — |
| `prometheus` → alvos | HTTP | — |

## Fluxo de um pagamento

```mermaid
sequenceDiagram
    autonumber
    actor C as Cliente
    participant A as psp-a (pagador)
    participant D as dict
    participant F as antifraude
    participant S as spi
    participant B as psp-b (recebedor)

    C->>A: POST /psp-a/v1/payments (pelo gateway, JWT e Idempotency-Key)
    A->>D: resolve a chave
    A->>F: score de risco
    Note over A: 1 transação local: debita o cliente,<br/>pagamento PENDING, ordem na outbox
    A-->>C: 202 PENDING
    A-)S: PaymentOrder (pix.orders)
    Note over S: 1 transação: hold na reserva do pagador,<br/>transferência AWAITING_ACCEPT com prazo de 10 s
    S-)B: CreditRequest (pix.psp.00000002)
    B-)S: CreditResponse aceita (pix.responses)
    Note over S: 1 transação ACID: o valor bloqueado vai<br/>para a reserva do recebedor, SETTLED
    S-)B: SettlementNotice SETTLED: credita o cliente
    S-)A: SettlementNotice SETTLED: pagamento COMPLETED
    Note over S,A: Recusa ou prazo vencido: o SPI devolve o hold<br/>(RELEASE) e o pagador devolve o valor ao cliente (REFUNDED)
```

O recebedor só credita o cliente depois do aviso de liquidação. Assim um aceite que chega depois do prazo não gera crédito sem dinheiro correspondente na reserva. As seis transações locais, as devoluções e o que acontece em cada falha estão em [fluxos-e-falhas.md](fluxos-e-falhas.md); os componentes internos, em [c4-componentes-spi.md](c4-componentes-spi.md) (nível 3 do SPI) e [c4-componentes-psp.md](c4-componentes-psp.md).
