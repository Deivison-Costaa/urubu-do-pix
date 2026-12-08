# Architecture Decision Records

Cada ADR registra uma decisão: o contexto, o que foi decidido, as alternativas descartadas e as consequências. A visão geral da arquitetura está em [docs/arquitetura](../arquitetura/README.md).

A decisão de um ADR aceito não é reescrita. Se a decisão mudar, um ADR novo a substitui e o antigo passa a "Substituído por ADR-XXXX". Se só os detalhes de implementação mudarem, o ADR ganha uma seção de revisão datada, com o que mudou, por quê e os números medidos. É o caso dos ADRs 0001 a 0005, do Projeto 02, que ganharam a seção "Revisão no Projeto 03" quando a implementação passou a vir do protótipo de outubro ([ADR-0006](0006-mudanca-de-rumo-prototipo.md)).

| ADR | Decisão | Status | Data | Responsável |
|---|---|---|---|---|
| [0001](0001-saga-orquestrada-pelo-spi.md) | SAGA orquestrada pelo SPI, com Transactional Outbox e Inbox | Aceito | 2026-11-04, revisado no P03 | Deivison Costa |
| [0002](0002-mensageria-redpanda.md) | Mensageria com Redpanda, uma caixa de entrada por participante e entrega pelo menos uma vez | Aceito | 2026-11-04, revisado no P03 | Giancarlo Silveira Cavalcante |
| [0003](0003-zero-trust-borda-e-rede.md) | Zero Trust: gateway Envoy, segmentação de rede, JWT, OPA e mTLS | Aceito | 2026-11-04, revisado no P03 | Herlan Alef de Lima Nascimento |
| [0004](0004-pipeline-devsecops.md) | Pipeline DevSecOps com imagens distroless, SBOM e assinatura | Aceito | 2026-11-04, revisado no P03 | Herlan Alef de Lima Nascimento |
| [0005](0005-auditor-de-invariantes.md) | Auditor de invariantes fora dos bancos e observabilidade desde o início | Aceito | 2026-11-04, revisado no P03 | Giancarlo Silveira Cavalcante |
| [0006](0006-mudanca-de-rumo-prototipo.md) | Mudança de rumo: a implementação do Projeto 03 parte do protótipo de outubro | Aceito | 2026-11-30 | Deivison Costa |
| [0007](0007-resiliencia-circuit-breaker-hedging-proprios.md) | Circuit breaker e *request hedging* próprios, com *fallback* por limite de valor | Aceito | 2026-10-08 | Herlan Alef de Lima Nascimento |
| [0008](0008-dict-cache-aside-e-token-bucket.md) | DICT com *cache-aside* no Redis e *token bucket* anti-varredura | Aceito | 2026-10-08 | Herlan Alef de Lima Nascimento |
| [0009](0009-transactional-outbox-e-inbox.md) | Transactional Outbox e Inbox: entrega pelo menos uma vez com efeito exatamente uma vez | Aceito | 2026-10-08, revisado em 2026-10-09 | Giancarlo Silveira Cavalcante |
| [0010](0010-particionamento-das-reservas-do-spi.md) | Reservas do SPI divididas em 16 partes por participante | Aceito | 2026-10-09 | Deivison Costa |
| [0011](0011-observabilidade-opentelemetry-prometheus-grafana-jaeger.md) | Observabilidade com OpenTelemetry, Jaeger, Prometheus e Grafana; métricas de negócio | Aceito | 2026-10-08 | Deivison Costa |
| [0012](0012-kubernetes-local-e-canary.md) | Kubernetes local (kind) com Argo Rollouts para o canary; Docker Compose para o dia a dia | Aceito | 2026-10-08, revisado em 2026-11-30 | Herlan Alef de Lima Nascimento |
| [0013](0013-estrategia-de-testes.md) | Testes com Testcontainers, e2e e caos em Go, Toxiproxy e k6 | Aceito | 2026-10-08 | Giancarlo Silveira Cavalcante |
| [0014](0014-autoscaling-horizontal.md) | Autoscaling horizontal: HPA por CPU e KEDA pelo atraso do Kafka | Aceito | 2026-10-11 | Deivison Costa |

A escolha da linguagem (Go) e do PostgreSQL com um banco por serviço, que no protótipo eram ADRs próprios, está justificada no [stack.md](../arquitetura/stack.md#go).

## Modelo

```markdown
# ADR-XXXX: título no infinitivo ou como decisão

- **Status:** Proposto | Aceito | Substituído por ADR-YYYY
- **Data:** AAAA-MM-DD
- **Responsável:** nome

## Contexto
O problema e as forças em jogo (requisitos, restrições, critérios de sucesso afetados).

## Decisão
O que foi decidido, de forma direta.

## Alternativas consideradas
Cada alternativa e por que não foi escolhida.

## Consequências
O que melhora, o que piora e o que passa a ser obrigatório.

## Validação
Como os testes vão mostrar que a decisão funciona.
```

Para adicionar um ADR, use o próximo número livre (`00NN-titulo-em-minusculas.md`) e acrescente a linha na tabela acima.
