# Divisão de responsabilidades

Cada integrante é dono de uma frente: responde pelas decisões (ADRs), pelo código e pelos testes dela, e apresenta essa parte. Todos revisam PRs de outras frentes. A nota individual considera os commits, então cada um commita o próprio trabalho.

A equipe começou com cinco integrantes. Em novembro de 2026 ficou com três, e as cinco frentes previstas no Projeto 01 foram redistribuídas.

No Projeto 03, o código veio do protótipo de outubro ([ADR-0006](../adr/0006-mudanca-de-rumo-prototipo.md)), revisado e dividido pelas mesmas três frentes. O que a apresentação do P02 não atribuía ficou com quem já cuidava do tema no P02.

| Integrante | Frente | Entregue no Projeto 02 | Entregue no Projeto 03 |
|---|---|---|---|
| **Deivison Costa** ([@Deivison-Costaa](https://github.com/Deivison-Costaa)) | Liquidação, observabilidade e coordenação | Plataforma comum dos serviços (`internal/plataforma`), tipo monetário, esqueleto do SPI e esquema das reservas, C4 níveis 1 e 2, ADR-0001, stack, padrões, README, apresentação | Liquidação atômica no SPI (`internal/spi`): SAGA com hold, prazo de aceite, compensação e reservas em 16 partes, com a revisão do ADR-0001 e o ADR-0010; OpenTelemetry e Jaeger, Prometheus e Grafana (`deploy/observability`, ADR-0011); k6 (`tests/load`); `pkg/contracts` (menos o EndToEndId), `pkg/platform` (menos mTLS) e `pkg/db`; autoscaling com HPA e KEDA, rampa e resultados (ADR-0014); ADR-0006, C4, contratos, stack, padrões, README, registro de IA, esta divisão e a apresentação |
| **Giancarlo Silveira Cavalcante** ([@GianBala](https://github.com/GianBala)) | Bancos, mensageria e qualidade | EndToEndId, esqueleto do PSP e esquema com Outbox e Inbox, tópicos do Redpanda, ADR-0002; esqueleto do auditor, Prometheus e Grafana, teste de fumaça, plano de testes, ADR-0005 | API de pagamentos do PSP (`internal/psp`) com os clientes do DICT e do antifraude; `pkg/messaging` (produtor idempotente, consumidor at-least-once, retry e DLQ) com a revisão do ADR-0002; `pkg/outbox` (Outbox, Inbox e relay, ADR-0009); EndToEndId (`pkg/contracts/ids.go`); auditor de invariantes com a revisão do ADR-0005; kit de testes, e2e (C1, C2, C6), Toxiproxy e testes de caos (C4, C5 e quedas), teste de fumaça; ADR-0013, plano de testes e resultados de e2e e caos |
| **Herlan Alef de Lima Nascimento** ([@HerlanLima](https://github.com/HerlanLima)) | Borda, segurança e entrega | Esqueleto do antifraude, Dockerfile distroless, pipeline de CI, lint, Dependabot, ADR-0004; validação de chaves Pix, esqueleto do DICT, gateway Envoy, Docker Compose com segmentação de rede, ADR-0003 | DICT com cache-aside e limite por PSP (`internal/dict`, `pkg/ratelimit`, ADR-0008); antifraude com circuit breaker e hedging (`internal/antifraude`, `pkg/resilience`, ADR-0007); Keycloak e JWT, OPA, mTLS (`cmd/certgen`, `cmd/realmgen`), gateway Envoy, com a revisão do ADR-0003; Dockerfile, Compose segmentado e endurecido, `.env.example`, `Makefile`, `cmd/healthcheck`; CI, Dependabot e lint, com a revisão do ADR-0004; Kubernetes (kind) e canary com Argo Rollouts (`deploy/k8s`, `deploy/k8s-stack`, `tests/canary`, ADR-0012) |

## Combinados

- Trabalho em branch, PR para a `main` com o CI verde e revisão de pelo menos uma pessoa de outra frente.
- No Projeto 03, cada integrante aplica e envia os próprios commits na branch `projeto-03`, em rodadas na ordem das dependências entre pacotes. Depois da última rodada, cada um registra a sua revisão no [registro de IA](../ia/registro.md), e o Deivison abre o PR `projeto-03 → main`. Com o CI verde e a aprovação dos outros dois, o merge é feito com "Create a merge commit". Squash e rebase não são usados, porque apagariam ou reescreveriam a autoria dos commits.
- Commits no padrão Conventional Commits (`feat:`, `fix:`, `docs:`, `test:`, `ci:`, `build:`).
- Uso de IA registrado em [docs/ia/registro.md](../ia/registro.md) por quem usou, no momento do uso.
