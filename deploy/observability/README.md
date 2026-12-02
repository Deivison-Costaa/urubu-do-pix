# Observabilidade e injeção de falhas

Configurações de Prometheus, Grafana, Jaeger e Toxiproxy do Urubu do Pix. Os contêineres são declarados no `compose.yaml`; esta pasta e `deploy/toxiproxy/` guardam só o que eles montam.

## Arquivos

| Caminho | Uso |
|---|---|
| `observability/prometheus/prometheus.yml` | Scrape a cada 5s. Jobs `urubu` (serviços Go, porta 9100, rótulo `service` derivado do host), `envoy` (gateway, 9901) e `redpanda` (9644). |
| `observability/grafana/provisioning/datasources/datasources.yml` | Datasources Prometheus (padrão, uid `prometheus`) e Jaeger (uid `jaeger`). |
| `observability/grafana/provisioning/dashboards/dashboards.yml` | Provider de arquivos: carrega `/var/lib/grafana/dashboards` na pasta "Observabilidade". |
| `observability/grafana/dashboards/urubu-do-pix.json` | Dashboard "Urubu do Pix" (uid `urubu-do-pix`, atualização de 5s) com as linhas Negócio, Resiliência e Plataforma. |
| `toxiproxy/toxiproxy.json` | Proxies carregados na subida: `antifraude` (0.0.0.0:28443 para antifraude:8443) e `dict` (0.0.0.0:28444 para dict:8443). |

## Serviços no Compose

Os caminhos são relativos ao `compose.yaml`; os exemplos assumem o arquivo na raiz do repositório. Cada bloco é uma entrada da seção `services:`.

Prometheus (com volume nomeado para os dados; declare `prometheus-data:` na seção `volumes:` de topo):

```yaml
  prometheus:
    image: prom/prometheus:v3.15.0
    command:
      - --config.file=/etc/prometheus/prometheus.yml
      - --storage.tsdb.path=/prometheus
    volumes:
      - ./deploy/observability/prometheus:/etc/prometheus:ro
      - prometheus-data:/prometheus
    ports:
      - "9090:9090"
```

Grafana, com login anônimo habilitado (acesso sem senha, papel Admin; ver limitações):

```yaml
  grafana:
    image: grafana/grafana:13.0.10
    environment:
      GF_AUTH_ANONYMOUS_ENABLED: "true"
      GF_AUTH_ANONYMOUS_ORG_ROLE: Admin
      GF_ANALYTICS_REPORTING_ENABLED: "false"
      GF_ANALYTICS_CHECK_FOR_UPDATES: "false"
    volumes:
      - ./deploy/observability/grafana/provisioning:/etc/grafana/provisioning:ro
      - ./deploy/observability/grafana/dashboards:/var/lib/grafana/dashboards:ro
    ports:
      - "3000:3000"
    depends_on:
      - prometheus
      - jaeger
```

Jaeger v2 all-in-one. Sem `--config`, a imagem usa a configuração all-in-one padrão (confirmado no log do contêiner): receptores OTLP em 4317 (gRPC) e 4318 (HTTP), UI e API em 16686, armazenamento em memória. Não passe flags.

```yaml
  jaeger:
    image: jaegertracing/jaeger:2.22.0
    ports:
      - "16686:16686"
      - "4317:4317"
      - "4318:4318"
```

Os serviços Go enviam traces para `http://jaeger:4318` (`OTEL_EXPORTER_OTLP_ENDPOINT`, seção 8 do contrato). A publicação de 4317/4318 no host é opcional.

Toxiproxy:

```yaml
  toxiproxy:
    image: ghcr.io/shopify/toxiproxy:2.12.0
    command: ["-host=0.0.0.0", "-config", "/config/toxiproxy.json"]
    volumes:
      - ./deploy/toxiproxy:/config:ro
    ports:
      - "8474:8474"
```

- `-host=0.0.0.0` é obrigatório: sem ele a API de controle escuta só no localhost do próprio contêiner.
- As portas 28443 e 28444 não precisam de `ports:`. Os PSPs acessam pela rede do Compose (`https://toxiproxy:28443`).
- O Toxiproxy é um proxy TCP: o TLS/mTLS passa intacto. Os PSPs validam o certificado do antifraude como `antifraude` (`ANTIFRAUDE_TLS_SERVER_NAME`).
- A porta 28444 (DICT) ainda não consta na seção 7 do contrato. Para os PSPs passarem pelo proxy do DICT, `DICT_URL` deve apontar para `https://toxiproxy:28444`.

## Validação

No Git Bash, `$(pwd -W)` devolve o caminho Windows que o Docker Desktop entende. Em Linux/macOS use `$(pwd)` e não precisa de `MSYS_NO_PATHCONV`.

```bash
# Sintaxe da configuração do Prometheus
MSYS_NO_PATHCONV=1 docker run --rm --entrypoint promtool \
  -v "$(pwd -W)/deploy/observability/prometheus:/etc/prometheus:ro" \
  prom/prometheus:v3.15.0 check config /etc/prometheus/prometheus.yml

# Grafana: dashboard encontrado e datasource Prometheus saudável
curl -s "http://localhost:3000/api/search?query=Urubu"
curl -s http://localhost:3000/api/datasources/uid/prometheus/health

# Prometheus: alvos e jobs (os alvos ficam "down" enquanto os serviços não estiverem no ar)
curl -s http://localhost:9090/api/v1/targets

# Toxiproxy: proxies carregados do JSON
curl -s http://localhost:8474/proxies
```

## API de caos do Toxiproxy

Os exemplos usam `curl` do Git Bash ou Linux. No PowerShell use `curl.exe`, porque `curl` é alias do `Invoke-WebRequest`.

```bash
# Ver o estado dos proxies
curl -s http://localhost:8474/proxies

# Desligar o proxy do antifraude (conexões passam a ser recusadas)
curl -s -X POST -H 'Content-Type: application/json' -d '{"enabled": false}' \
  http://localhost:8474/proxies/antifraude

# Religar
curl -s -X POST -H 'Content-Type: application/json' -d '{"enabled": true}' \
  http://localhost:8474/proxies/antifraude

# Adicionar latência de 500ms nas respostas do antifraude
curl -s -X POST -H 'Content-Type: application/json' \
  -d '{"name":"latencia-500ms","type":"latency","stream":"downstream","toxicity":1.0,"attributes":{"latency":500,"jitter":0}}' \
  http://localhost:8474/proxies/antifraude/toxics

# Listar e remover a latência
curl -s http://localhost:8474/proxies/antifraude/toxics
curl -s -X DELETE http://localhost:8474/proxies/antifraude/toxics/latencia-500ms

# Desfazer tudo: religa todos os proxies e remove os toxics
curl -s -X POST http://localhost:8474/reset
```

Com o antifraude desligado, a chamada do PSP ao `https://toxiproxy:28443` falha com recusa de conexão. O comportamento esperado do PSP (circuit breaker e fallback) está na seção 6.1 do contrato.

Com a latência de 500ms, cada chamada que passa pelo proxy leva cerca de 500ms a mais. Isso foi medido: 20 requisições sequenciais passaram de 0s para 10s.

## Limitações conhecidas

- **Datasource Jaeger com health em erro.** Com o Jaeger 2.22, o health check do Grafana (`/api/services`) retorna 404, porque essa rota não existe na versão 2 (a API v3 responde em `/api/v3/services`). A busca de trace por ID (`/api/traces/{id}`) funciona. Para navegar pelos traces, use a UI em http://localhost:16686.
- **Login anônimo como Admin.** A Grafana 13.0.10 marca `GF_AUTH_ANONYMOUS_ORG_ROLE` como obsoleto ("only viewer role is supported"). Na prática, nesta versão o acesso anônimo ainda tem permissões de Admin (testado: consegue criar pastas). Versões futuras podem reduzir o acesso anônimo a Viewer.
- **Traces em memória.** Sem armazenamento persistente, os traces somem quando o contêiner do Jaeger reinicia.
