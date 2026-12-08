# Documentação de arquitetura

Arquitetura do Urubu do Pix como está implementada no repositório, no Projeto 03: modelo C4 (níveis 1 e 2, e o nível 3 do SPI e do PSP), fluxos e falhas, padrões, stack e os ambientes Kubernetes. Quando o texto e o código divergem, vale o código.

## Índice

| Documento | O que contém |
|---|---|
| [c4-contexto.md](c4-contexto.md) | **C4 nível 1.** O sistema, quem o usa e os sistemas externos (ferramentas de teste e GitHub) |
| [c4-containers.md](c4-containers.md) | **C4 nível 2.** Os contêineres do Compose, as redes segmentadas, os tópicos Kafka, as vistas de observabilidade e injeção de falhas, o inventário com as portas, os protocolos por aresta e o fluxo resumido de um pagamento |
| [c4-componentes-spi.md](c4-componentes-spi.md) | **C4 nível 3 do SPI.** Componentes do orquestrador da SAGA, ordem de locks e estados da transferência |
| [c4-componentes-psp.md](c4-componentes-psp.md) | **C4 nível 3 do PSP.** Componentes do banco simulado e os estados dos pagamentos de saída e de entrada |
| [fluxos-e-falhas.md](fluxos-e-falhas.md) | Diagramas de sequência do pagamento (caminho feliz, devolução por recusa e por prazo, com as transações locais e a outbox explícitas), invariantes e como o auditor as verifica, modelo de falhas e limites conhecidos |
| [padroes.md](padroes.md) | Os 12 padrões arquiteturais: onde está cada um no código e qual teste o exercita |
| [stack.md](stack.md) | A stack com as versões exatas e o porquê de cada escolha, incluindo a justificativa completa do Go e do PostgreSQL por serviço |
| [contratos.md](contratos.md) | Contrato técnico de implementação: rotas, tabelas, tópicos, variáveis de ambiente e métricas |
| [canary.md](canary.md) | Canary do antifraude com Argo Rollouts no kind (C7): arquitetura, como reproduzir e os tempos medidos |
| [kubernetes.md](kubernetes.md) | O sistema inteiro num cluster kind (`urubu-k8s`), base do autoscaling |
| [autoscaling.md](autoscaling.md) | Autoscaling horizontal (HPA e KEDA): calibração e rampa de carga |
| [../adr/README.md](../adr/README.md) | Índice dos 14 ADRs |

Documentos relacionados fora desta pasta: [proposta do Projeto 01](../proposta/proposta-projeto-01.md) (padrões, tecnologias e critérios C1 a C7), [plano de testes](../testes/plano-de-testes.md), [resultados](../resultados/README.md), [README do gateway](../../deploy/gateway/README.md), [README de observabilidade e caos](../../deploy/observability/README.md), [README dos testes de carga](../../tests/load/README.md) e [README do CI](../../.github/README-ci.md).

## Por onde começar

1. **Visão geral:** [c4-contexto.md](c4-contexto.md) e [c4-containers.md](c4-containers.md).
2. **Como um pagamento acontece e como se desfaz:** [fluxos-e-falhas.md](fluxos-e-falhas.md#fluxos-do-pagamento) e os estados em [c4-componentes-spi.md](c4-componentes-spi.md) e [c4-componentes-psp.md](c4-componentes-psp.md).
3. **Por que cada tecnologia e cada padrão:** os [ADRs](../adr/README.md), cada um com alternativas reais e consequências, e o [stack.md](stack.md).
4. **Como sabemos que o dinheiro está certo:** [invariantes](fluxos-e-falhas.md#invariantes-e-como-são-verificados) e [ADR-0005](../adr/0005-auditor-de-invariantes.md).
5. **O que acontece quando algo quebra:** [modelo de falhas](fluxos-e-falhas.md#modelo-de-falhas).

## Mapa do repositório para os contêineres

| Pasta | Contêiner ou assunto |
|---|---|
| `cmd/psp`, `internal/psp` | `psp-a`, `psp-b`, `psp-c` (mesmo código, `PSP_ISPB` diferente) |
| `cmd/spi`, `internal/spi` | `spi` |
| `cmd/dict`, `internal/dict` | `dict` |
| `cmd/antifraude`, `internal/antifraude` | `antifraude` |
| `cmd/auditor`, `internal/auditor` | `auditor` |
| `cmd/certgen`, `cmd/realmgen`, `cmd/healthcheck` | Certificados mTLS, realm do Keycloak e healthcheck dos containers |
| `pkg/contracts`, `pkg/platform`, `pkg/db`, `pkg/messaging`, `pkg/outbox`, `pkg/resilience`, `pkg/ratelimit` | Bibliotecas compartilhadas (contratos, plataforma, banco, Kafka, outbox e inbox, resiliência, rate limit) |
| `deploy/` | Dockerfile, gateway (Envoy), OPA, Keycloak, observabilidade, Toxiproxy, `k8s` (canary) e `k8s-stack` (sistema inteiro e autoscaling) |
| `tests/e2e`, `tests/chaos`, `tests/canary`, `tests/load`, `tests/testkit` | Testes ponta a ponta, de caos, do canary, de carga (k6) e a biblioteca de apoio |
| `scripts/` | Teste de fumaça e os roteiros da demonstração |

## Convenções

- Diagramas em Mermaid, renderizados pelo GitHub. Os diagramas C4 usam os mesmos nomes dos serviços no `compose.yaml`.
- Dinheiro sempre em centavos (`int64`); o EndToEndId (`E` + ISPB + data + 11 caracteres) é a chave de idempotência em todas as etapas.
- Identificadores em inglês, documentação em português ([ADR-0006](../adr/0006-mudanca-de-rumo-prototipo.md)).
