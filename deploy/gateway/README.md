# Borda Zero Trust: gateway (Envoy), OPA e Keycloak

Tudo que entra no sistema passa por aqui: o caminho dos clientes é
`http://localhost:8080/psp-{a,b,c}/...`. As APIs internas dos serviços também são
publicadas no host (portas 18441–18447, só em 127.0.0.1) para os testes, mas exigem
mTLS com um certificado da CA do laboratório: sem ele a conexão é recusada.

```
cliente ──HTTP──▶ :8080  Envoy (gateway)
                          1. remove x-user / x-user-ispb enviados pelo cliente
                          2. jwt_authn   valida o JWT do Keycloak (JWKS), copia as claims
                                         preferred_username -> x-user, ispb -> x-user-ispb
                          3. ext_authz   pergunta ao OPA (gRPC opa:9191); falha fechada
                          4. rate limit  token bucket local (~3000 req/s), 429 ao estourar
                          5. router      /psp-a/ -> psp-a:8443 (prefixo removido)
                                         ──mTLS (CN=gateway)──▶ PSP
Prometheus ──HTTP──▶ :9902  listener "metricas": só GET /stats/prometheus
                                         ──▶ admin 127.0.0.1:9901 (loopback do container)
```

Três proteções vieram do Projeto 02 (ADR-0003):

- **`/metrics` e `/internal/` de qualquer PSP são recusados na borda**: 403 direto
  no Envoy, antes do JWT e do OPA.
- **Health check ativo**: a cada 5 s o Envoy chama `GET /readyz` na porta de
  operação (9100) de cada PSP; duas falhas seguidas tiram a instância do
  balanceamento, um sucesso a devolve.
- **Admin só no loopback** (`127.0.0.1:9901`): quem está na rede, inclusive um PSP
  comprometido, não consegue desligar os limites nem derrubar o gateway
  (`/quitquitquit`). O Prometheus lê as métricas pelo listener `9902`, que só
  repassa `GET /stats/prometheus` e responde 404 a todo o resto.

| Arquivo | Para quê |
|---|---|
| `deploy/gateway/envoy.yaml` | configuração completa do Envoy (listener, filtros, rotas, clusters, tracing) |
| `deploy/opa/config.yaml` | plugin `envoy_ext_authz_grpc` em `:9191`, regra `envoy/authz/allow` |
| `deploy/opa/policy/authz.rego` | política de autorização (Rego v1) |
| `deploy/opa/policy/authz_test.rego` | testes da política |
| `deploy/keycloak/realm-urubu.json` | realm importado pelo Keycloak (gerado por `cmd/realmgen`) |

## Como montar os contêineres no Compose

Caminhos relativos à raiz do repositório. Os três serviços ficam na rede padrão do
Compose; os nomes `keycloak`, `opa`, `psp-a`, `psp-b`, `psp-c` e `jaeger` precisam existir
como serviços (o Envoy os resolve por DNS).

### gateway (Envoy)

```yaml
  gateway:
    image: envoyproxy/envoy:v1.39.3
    command: ["-c", "/etc/envoy/envoy.yaml", "--log-level", "warn"]
    volumes:
      - ./deploy/gateway/envoy.yaml:/etc/envoy/envoy.yaml:ro
      - ./deploy/certs:/certs:ro            # ca.crt, gateway.crt, gateway.key (cmd/certgen)
    ports:
      - "8080:8080"                         # API pública
      # sem porta de admin: ele só escuta em 127.0.0.1 dentro do contêiner
    depends_on: [keycloak, opa, psp-a, psp-b, psp-c, jaeger]   # service_started basta
    healthcheck:
      test: ["CMD-SHELL", "exec 3<>/dev/tcp/127.0.0.1/8080 && printf 'GET /healthz HTTP/1.1\\r\\nHost: localhost\\r\\nConnection: close\\r\\n\\r\\n' >&3 && grep -q '\"status\":\"ok\"' <&3"]
      interval: 5s
      timeout: 3s
      retries: 10
```

- Sem variáveis de ambiente. A imagem tem `bash` mas não `curl`, por isso o healthcheck usa `/dev/tcp`.
- `/healthz` responde `200 {"status":"ok"}` sem JWT, sem OPA e sem rate limit, e não entra no access log.
- Certificados exigidos em `/certs`:
  - `ca.crt`: a CA que assina os PSPs; o Envoy só aceita PSPs assinados por ela.
  - `gateway.crt` / `gateway.key`: certificado cliente do gateway, **CN=gateway** e `extendedKeyUsage` com `clientAuth`.
  - Os certificados dos PSPs precisam ter **SAN DNS igual ao nome do serviço** (`psp-a`, `psp-b`, `psp-c`) e `serverAuth`. O Envoy usa esse nome como SNI e valida o SAN (um certificado com outro SAN, ou de outra CA, resulta em 503).
  - O Envoy lê os arquivos na subida: gere os certificados antes de iniciar o gateway.
- Os arquivos de chave precisam ser legíveis pelo usuário do contêiner (`envoy`, uid 101) e o `.gitignore` já exclui `deploy/certs/`.
- Ordem de subida não é crítica: o JWKS do Keycloak é buscado de forma assíncrona (nova tentativa a cada poucos segundos) e os PSPs são resolvidos por DNS a cada 5 s. Mas, se algum nome de serviço não existir no DNS da rede no momento da subida, o Envoy demora ~7 s para ficar pronto (por isso o `depends_on`).

### opa

```yaml
  opa:
    image: openpolicyagent/opa:1.21.1-envoy-static
    command: ["run", "--server", "--addr=:8181", "--config-file=/config/config.yaml", "/policy/authz.rego"]
    volumes:
      - ./deploy/opa/config.yaml:/config/config.yaml:ro
      - ./deploy/opa/policy:/policy:ro
    # portas: 9191 (gRPC ext_authz) e 8181 (API REST do OPA) só na rede interna
```

- Sem variáveis de ambiente e sem publicar portas. Para depurar: `ports: ["127.0.0.1:8181:8181"]`.
- Passe só `authz.rego` no comando (o OPA carrega tudo que encontra no caminho; assim os testes não vão para o servidor).
- A imagem `-envoy-static` não tem shell nem curl: **não há healthcheck possível** dentro do contêiner. Use `depends_on` com `condition: service_started`. Se o OPA estiver fora do ar, o gateway devolve 503 (falha fechada), nunca libera.
- Decision logs no console estão desligados (barulho sob carga).

### keycloak

```yaml
  keycloak:
    image: quay.io/keycloak/keycloak:26.8.0
    command: ["start-dev", "--import-realm"]
    environment:
      KC_BOOTSTRAP_ADMIN_USERNAME: admin
      KC_BOOTSTRAP_ADMIN_PASSWORD: admin
      KC_HOSTNAME: http://localhost:8180          # issuer fixo: http://localhost:8180/realms/urubu
      KC_HOSTNAME_BACKCHANNEL_DYNAMIC: "true"     # o back-channel responde no hostname usado (keycloak:8080)
      KC_HTTP_ENABLED: "true"
      KC_HEALTH_ENABLED: "true"                   # health na porta de gestão 9000 (interna)
    volumes:
      - ./deploy/keycloak:/opt/keycloak/data/import:ro
    ports:
      - "8180:8080"
    healthcheck:
      test: ["CMD-SHELL", "exec 3<>/dev/tcp/127.0.0.1/9000 && echo -e 'GET /health/ready HTTP/1.1\\r\\nHost: localhost\\r\\nConnection: close\\r\\n\\r\\n' >&3 && grep -q '\"status\": \"UP\"' <&3"]
      interval: 5s
      timeout: 5s
      retries: 30
      start_period: 15s
```

- **Não publique a porta 9000** no host: nesta máquina ela já é usada por outro projeto (MinIO). O healthcheck acima roda dentro do contêiner.
- O Keycloak leva ~12 s para subir e importa o realm (150 usuários) na primeira subida do contêiner. Quem precisa de token deve esperar `service_healthy`.
- O issuer dos tokens é sempre `http://localhost:8180/realms/urubu`, não importa se o token foi pedido em `localhost:8180` (host) ou `http://keycloak:8080` (rede do Compose). É isso que o Envoy exige em `iss`.

## Contrato com os PSPs

Cabeçalhos que o PSP recebe do gateway (já validados; o PSP só deve confiar neles quando a chamada vier do certificado `CN=gateway`):

| Cabeçalho | Origem |
|---|---|
| `X-User` | claim `preferred_username` (ex.: `cliente-a-001`) |
| `X-User-Ispb` | claim `ispb` (ex.: `00000001`) |
| `Authorization` | repassado (`forward: true`) |
| `X-Request-Id`, `traceparent` | gerados pelo Envoy (trace W3C, serviço `gateway`) |

- O caminho chega sem o prefixo: `GET /psp-a/v1/me?x=1` vira `GET /v1/me?x=1`. `Host` = nome do serviço.
- **Identidade pelo certificado.** O Envoy fala HTTP/2 com o PSP (oferece `h2` no ALPN, que o servidor Go aceita) e envia `:scheme: https` (`scheme_header_transformation.match_upstream`). Sem isso, com `:scheme: http`, o servidor HTTP/2 do Go 1.27 deixa `r.TLS == nil` e o PSP não enxerga o certificado cliente (verificado na prática). Mesmo assim, o código dos PSPs deve tratar `r.TLS == nil` como "chamador desconhecido" em vez de dar pânico.
- Qualquer corpo de erro gerado pelo gateway segue `contracts.ErrorBody`: 401 `UNAUTHORIZED`, 403 `FORBIDDEN` (OPA ou rota interna), 404 `NOT_FOUND`, 429 `RATE_LIMITED`, 502/503/504 `UNAVAILABLE`.

## Política (OPA)

Permite somente se **todas** as condições valem: caminho `^/psp-(a|b|c)/v1/` sem `/internal/` (testado depois de decodificar `%XX` e em minúsculas), método GET ou POST, papel de realm `cliente`, claim `ispb` igual ao ISPB do PSP do caminho (a=00000001, b=00000002, c=00000003) e `x-user` igual a `preferred_username` do token. Negação: HTTP 403 com `{"error":{"code":"FORBIDDEN","message":"..."}}`; a mensagem diz qual requisito falhou (`path not allowed`, `method not allowed`, `bearer token required`, `role cliente required`, `token ispb does not match the target psp`, `x-user does not match the token subject`).

Rotas `/psp-*/internal/...` e `/psp-*/metrics` são barradas também no próprio Envoy (403 sem consultar JWT nem OPA). O Envoy normaliza o caminho (`..`, `%2e%2e`, `//`) antes dos filtros e rejeita `%2F` escapado com 400.

## Limites e ajustes

- **Rate limit local**: bucket de 3000 fichas, reposição de 300 a cada 100 ms (~3000 req/s por instância do gateway); ao estourar, `429` com `x-local-rate-limit: true`, `retry-after: 1` e corpo `RATE_LIMITED`. `/healthz` fica de fora. Para mudar: `token_bucket` em `envoy.yaml`. Em runtime: `POST /runtime_modify?gateway.local_rate_limit.enforced=0` no admin desliga a aplicação (só conta); veja abaixo como chamar o admin.
- **Tracing**: OTLP gRPC para `jaeger:4317`, amostragem de 10%. Para depurar: `POST /runtime_modify?tracing.random_sampling=10000` no admin (unidade 0,01%: 10000 = 100%, 100 = 1%).
- **Admin**: só no loopback do contêiner. A imagem não tem `curl`; use o `bash`:
  `docker compose exec gateway bash -c 'exec 3<>/dev/tcp/127.0.0.1/9901; printf "POST /runtime_modify?tracing.random_sampling=10000 HTTP/1.1
Host: x
Content-Length: 0
Connection: close

" >&3; cat <&3'`.
- **Métricas**: `http://gateway:9902/stats/prometheus` (listener só de leitura; o Prometheus raspa daqui). Úteis: `envoy_cluster_upstream_rq_xx{envoy_cluster_name="psp_a"}`, `envoy_http_local_rate_limit_rate_limited{envoy_local_http_ratelimit_prefix="gateway_local_rate_limit"}`.
- **Timeouts**: conexão 5 s, requisição 5 s; 2 novas tentativas só em `connect-failure`/`refused-stream` (a requisição ainda não foi processada).
- **Health check ativo** em `/readyz` da porta 9100 (HTTP simples, por um `transport_socket_matches` à parte; a API continua em mTLS): intervalo 5 s, timeout 1 s, 2 falhas tiram, 1 sucesso devolve. Métricas: `envoy_cluster_health_check_success` e `envoy_cluster_membership_healthy`. Abaixo de 50% de instâncias saudáveis o Envoy entra em modo "panic" e manda para todas. Como esse health check não confere quem responde, os clusters usam `ignore_health_on_host_removal: true`: um IP que some do DNS sai do cluster na hora, mesmo que outro serviço passe a responder 200 nele (aconteceu com PSPs recriados com o gateway no ar, que trocaram de IP; ver a revisão do [ADR-0003](../../docs/adr/0003-zero-trust-borda-e-rede.md)).
- **Circuit breakers** com limites altos (20000) e **outlier detection** (5 falhas locais ou 50 respostas 5xx consecutivas ejetam o host por 10 s). Com uma réplica por PSP o Envoy entra em modo "panic" e continua enviando tráfego; o efeito só aparece com mais réplicas.
- O gateway não valida `aud`: o client público `urubu-app` não emite audiência.
- Chamar uma rota sem correspondência: sem token dá 401; com token dá 404 (sem rota, o ext_authz não é consultado, mas nada é encaminhado).

## Gerar, testar e validar

Git Bash (no PowerShell troque `MSYS_NO_PATHCONV=1` por nada e use `"${PWD}\deploy\..."`):

```bash
# realm do Keycloak (regenera deploy/keycloak/realm-urubu.json)
go run ./cmd/realmgen
go test ./cmd/realmgen/

# política do OPA
W='C:\caminho\para\urubu-do-pix\deploy\opa'
MSYS_NO_PATHCONV=1 docker run --rm -v "$W\\policy:/policy:ro" openpolicyagent/opa:1.21.1-envoy-static check --strict /policy
MSYS_NO_PATHCONV=1 docker run --rm -v "$W\\policy:/policy:ro" openpolicyagent/opa:1.21.1-envoy-static test /policy -v

# configuração do Envoy (precisa dos certificados em deploy/certs)
MSYS_NO_PATHCONV=1 docker run --rm -v 'C:\caminho\para\urubu-do-pix\deploy\gateway:/etc/envoy:ro' -v 'C:\caminho\para\urubu-do-pix\deploy\certs:/certs:ro' \
  envoyproxy/envoy:v1.39.3 --mode validate -c /etc/envoy/envoy.yaml
```

Chamada de teste com o stack no ar (usuários `cliente-{a,b,c}-001..050`, senha `urubu123`):

```bash
TOKEN=$(curl -s -X POST http://localhost:8180/realms/urubu/protocol/openid-connect/token \
  -d grant_type=password -d client_id=urubu-app -d username=cliente-a-001 -d password=urubu123 \
  | sed -E 's/.*"access_token":"([^"]+)".*/\1/')
curl -i -H "Authorization: Bearer $TOKEN" http://localhost:8080/psp-a/v1/me      # 200
curl -i -H "Authorization: Bearer $TOKEN" http://localhost:8080/psp-b/v1/me      # 403 (ISPB de outro banco)
curl -i http://localhost:8080/psp-a/v1/me                                        # 401
```

O token dura 1 hora (`accessTokenLifespan: 3600`), então testes de carga longos podem reutilizá-lo.
