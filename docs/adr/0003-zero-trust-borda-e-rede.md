# ADR-0003: Zero Trust: gateway Envoy, segmentação de rede e, no P03, JWT, OPA e mTLS

- **Status:** Aceito
- **Data:** 2026-11-04
- **Responsável:** Herlan Alef de Lima Nascimento

## Contexto

Um sistema de pagamentos é alvo óbvio. O critério C6 exige que 100% das chamadas sem token ou certificado válido sejam recusadas e que a varredura de chaves no DICT seja bloqueada (no Pix real, a consulta em massa de chaves é usada para levantar dados pessoais e aplicar golpes). O enunciado dá peso especial a Zero Trust e DevSecOps. O princípio de Zero Trust é não confiar em nada por estar "dentro da rede": cada chamada se autentica e cada componente só alcança o que precisa.

## Decisão

**Envoy como API Gateway**, ponto único de entrada:

- só os PSPs são expostos (`/psp/alfa/...`, `/psp/beta/...`); SPI, DICT, antifraude e auditor não têm rota na borda;
- rate limit global (1.000 req/s) e um limite estrito nas consultas de chave (10 req/s por banco) contra varredura;
- `/metrics` bloqueado na borda;
- health check ativo em `/readyz`: o gateway tira do balanceamento a instância que não está pronta;
- `outlier_detection`: depois de 5 erros 5xx seguidos, a instância é ejetada por 10 s;
- normalização de caminho e rejeição de barras codificadas, contra desvio de rota;
- interface administrativa do Envoy só no loopback do container; o Prometheus lê as métricas por um listener à parte que só aceita `GET /stats/prometheus`. Sem isso, um PSP comprometido poderia desligar os limites ou derrubar o gateway pela rede.

**Segmentação de rede no Docker Compose:** cada banco de dados fica numa rede `internal` que só o seu serviço alcança. Um PSP não alcança o banco do outro, e nenhum banco é alcançável da borda.

**Hardening dos containers:** imagem distroless sem shell, usuário sem privilégio, sistema de arquivos somente leitura, `no-new-privileges` e todas as capabilities removidas.

**No Projeto 03**, sobre a mesma base:

1. **Keycloak (OIDC)** emite JWT para os clientes; o Envoy valida assinatura, emissor, audiência e expiração (`jwt_authn`) antes de rotear.
2. **OPA** decide a autorização pelo `ext_authz` do Envoy, com as políticas em Rego versionadas no repositório (por exemplo, o cliente só movimenta a própria conta).
3. **mTLS entre serviços** com CA própria; cada serviço só aceita conexões de quem tem certificado assinado por ela. A evolução prevista é SPIFFE/SPIRE, para emitir identidade por workload.

## Alternativas consideradas

- **Kong ou Traefik:** mais simples de configurar, mas o Envoy tem `jwt_authn` e `ext_authz` nativos e é o mesmo proxy dos sidecars de service mesh (Istio), então o conhecimento serve para a evolução.
- **Service mesh completo (Istio, Linkerd) já no Compose:** daria mTLS automático, mas depende de Kubernetes. Fica para ser reavaliado no kind, no P03.
- **Autenticação dentro de cada serviço:** cada serviço reimplementaria validação de token, com risco de divergência. O gateway centraliza, e o mTLS cobre o tráfego interno.
- **Rede única no Compose:** é o padrão, mas qualquer container comprometido alcançaria todos os bancos.

## Consequências

- **Positivas:** superfície de ataque mínima na borda; um serviço comprometido não lê o banco de outro; segurança testável com testes negativos automáticos.
- **Negativas:** a configuração do Envoy é verbosa; mais redes deixam o Compose mais difícil de ler; no P03 o mTLS exige distribuir e renovar certificados.
- **Obrigatório:** todo serviço novo entra só nas redes de que precisa; toda rota nova na borda passa pelo gateway com limite definido.

## Validação

- Teste de fumaça (já no CI): métricas e SPI inacessíveis na borda; admin do Envoy inacessível pela rede; consultas de chave acima do limite recebem 429; bancos inalcançáveis fora da própria rede.
- P03: chamadas sem JWT, com JWT expirado ou com certificado de CA estranha são recusadas em 100% dos casos (C6).

## Revisão no Projeto 03 (2026-12)

**O que mudou.** A decisão continua: gateway único, rede segmentada, containers endurecidos e, sobre essa base, JWT, OPA e mTLS. A implementação desses três veio do protótipo de outubro ([ADR-0006](0006-mudanca-de-rumo-prototipo.md)), e o que o P02 tinha a mais foi levado para ela:

- **Rotas:** `/psp-a/`, `/psp-b/` e `/psp-c/` (três bancos), no lugar de `/psp/alfa/` e `/psp/beta/`.
- **Filtros do Envoy, nesta ordem:** remove `x-user*` enviado pelo cliente; `jwt_authn` valida o JWT do Keycloak (assinatura pelo JWKS, emissor fixo, expiração) e copia `preferred_username` e `ispb` para os cabeçalhos; `ext_authz` consulta o OPA e falha fechado (OPA fora = 503); rate limit local; roteamento para o PSP por mTLS, com o certificado `CN=gateway`.
- **Política (OPA):** só libera `GET` e `POST` em `^/psp-(a|b|c)/v1/`, sem `/internal/`, para quem tem o papel `cliente` e o `ispb` do token igual ao do banco da rota. É testada com `opa test` (`deploy/opa/policy/authz_test.rego`).
- **mTLS:** CA própria (`cmd/certgen`, ECDSA P-256). Todo servidor Go exige TLS 1.3 e certificado cliente, e autoriza por CN rota a rota (`platform.RequirePeers`): a API do PSP só aceita o `gateway`; a auditoria, só o `auditor`; o DICT e o antifraude, só os PSPs. SPIFFE/SPIRE continua como evolução.
- **Rate limit:** na borda, um token bucket de cerca de 3.000 req/s por instância do gateway (no P02, 1.000 req/s), dez vezes a vazão do C3; acima disso, 429 com `Retry-After`. O limite contra varredura de chaves saiu do gateway e foi para o DICT, porque a consulta de chave é feita pelo PSP e o DICT não tem rota na borda: token bucket por pagador e por PSP, com custo extra por chave inexistente ([ADR-0008](0008-dict-cache-aside-e-token-bucket.md)).
- **Outlier detection:** o PSP é ejetado após 5 falhas locais de conexão seguidas ou 50 respostas 5xx seguidas (no P02, 5). Com uma instância por banco o Envoy entra em modo pânico e segue mandando tráfego, então a regra só tem efeito com réplicas, como no cluster `urubu-k8s` ([ADR-0014](0014-autoscaling-horizontal.md)).
- **Remoção de host (corrigido ao medir):** o health check ativo vai na porta de operação 9100, em HTTP simples, e não confere qual serviço responde. Na medição de 30/11/2026, um `make up --build` com o gateway no ar recriou os PSPs, dois deles trocaram de IP na rede `borda`, e o Envoy manteve o IP antigo de cada um, porque o `/readyz` do outro PSP respondia 200 ali. O tráfego para o IP trocado era recusado no mTLS (o SAN é de outro PSP) e, quando o retry caía de novo nele, o cliente recebia 503: 89 dos 180.000 pagamentos do C3. Agora os clusters dos PSPs usam `ignore_health_on_host_removal: true`, e o host sai do cluster assim que some do DNS. O caso foi reproduzido antes e depois da correção, recriando dois PSPs em ordem invertida. O gateway do Kubernetes não tem health check ativo e não era afetado.
- **Mantidos do P02:** `/metrics` e `/internal/` barrados na borda; health check ativo em `/readyz` a cada 5 s; admin do Envoy só no loopback, com o listener `9902` aceitando só `GET /stats/prometheus`; normalização de caminho e rejeição de barra codificada; redes segmentadas (agora também `db-psp-c`); containers com sistema de arquivos somente leitura, `cap_drop: [ALL]` e `no-new-privileges`, inclusive os de terceiros, com `tmpfs` onde precisam escrever (só o Keycloak em `start-dev` fica sem `read_only`).

**Por quê.** O protótipo já tinha a borda completa e testada; o P02 tinha o endurecimento e a segmentação. Juntar os dois fecha as duas fronteiras: quem é o usuário (JWT e OPA) e quem é o serviço (CN), com a rede limitando o alcance de um container comprometido.

**Números medidos** em 30/11/2026 ([e2e](../resultados/e2e-2026-11.txt), [fumaça](../resultados/fumaca-2026-11.txt)):

- C6 na borda: 19 de 19 chamadas inválidas recusadas (100%), entre elas sem token, token adulterado, `alg=none`, HS256 assinado pelo atacante, token de um banco usado em outro, rotas internas disfarçadas e método não permitido.
- C6 no mTLS: 31 de 31 chamadas indevidas recusadas (100%): sem certificado, CA estranha e CN sem permissão para a rota.
- Varredura de chaves bloqueada na 6ª tentativa, depois de 5 respostas 404, com `Retry-After: 1`.
- Teste de fumaça: todas as verificações passaram (borda, admin do Envoy, segmentação de rede, endurecimento, tópicos e auditor).

**Limites que continuam:** o listener do gateway é HTTP, então o JWT trafega em claro entre o cliente e o gateway; o Keycloak roda em `start-dev` com *password grant*; PostgreSQL, Redis e Redpanda não têm TLS (a segmentação limita quem os alcança); as chaves privadas em `deploy/certs` ficam com modo `0644` para os containers `nonroot` lerem (a pasta não é versionada); o certificado `tester` tem acesso amplo e só existe no laboratório.
