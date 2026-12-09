# ADR-0013: Testes com Testcontainers, e2e e caos em Go, Toxiproxy e k6

- **Status:** Aceito
- **Data:** 2026-10-08
- **Responsável:** Giancarlo Silveira Cavalcante
- **Relacionados:** [ADR-0005](0005-auditor-de-invariantes.md), [ADR-0007](0007-resiliencia-circuit-breaker-hedging-proprios.md), [ADR-0012](0012-kubernetes-local-e-canary.md)

## Contexto

Os sete critérios (C1 a C7) só se provam com o sistema rodando: bancos reais (locks, `ON CONFLICT`, constraints), broker real (rebalance, redelivery), mTLS real, falhas injetadas (queda, partição, latência) e carga constante. Ao mesmo tempo, a maior parte da lógica precisa de testes rápidos que rodem a cada alteração e no CI.

## Decisão

Uma pirâmide com **build tags** do Go, de modo que `go test ./...` não exija Docker:

| Camada | Tag e local | Como roda | Papel |
|---|---|---|---|
| Unitário | (sem tag), ao lado do código | `go test -race`; fakes em memória pelas interfaces pequenas (`Store`, `KeyResolver`, `FraudScorer`), relógio injetado | Lógica, máquinas de estado, resiliência |
| Integração | `integration` | **Testcontainers** (módulos `postgres`, `redis`, `redpanda`, v0.44.0) por pacote; job `test-integration` do CI | Transações, concorrência (mil entregas da mesma ordem, débitos simultâneos), outbox/inbox, Kafka de verdade |
| E2E | `e2e`, `tests/e2e` | Contra o Compose no ar, pelo gateway com JWT real e com clientes mTLS | Fluxos do pagamento; C2 (`TestC2IdempotentSettlement`); C6 (`TestC6GatewaySecurity`, `TestC6MTLSDirect`, `TestC6DictScanProtection`); relatório do auditor |
| Caos | `chaos`, `tests/chaos` | `docker kill/start/restart`, desconexão de rede e API do **Toxiproxy** (desligar o proxy, injetar latência); cenários sequenciais | C4 (`TestC4PartitionPayeePSP`); C5 (`TestC5AntifraudeDown`); `TestHedgingUnderLatency`; `TestSPICrash`; `TestPayeePSPCrash`; `TestPayerDatabaseRestart` |
| Carga | `tests/load`, **k6** | `make load` (perfil `load` do Compose) | C3: 300 pagamentos/s por 10 min; o veredito vem do `pix_e2e_latency_seconds` do Prometheus |
| Segurança negativa | dentro de e2e | contagem de tentativas indevidas e exigência de 100% de recusa, com controle positivo | C6 |

Regras comuns: **todo cenário e2e e de caos termina com o auditor** ([ADR-0005](0005-auditor-de-invariantes.md)); os cenários de caos restauram rede, proxies e contêineres mesmo se falharem; o gerador de carga em Go (`tests/testkit`) cria os pagamentos dos cenários de caos e conta o que foi aceito, enquanto o k6 mede o C3.

## Alternativas consideradas

| Alternativa | Por que não |
|---|---|
| Mocks de banco e de Kafka no lugar dos Testcontainers | Mais rápido, mas esconde exatamente o que mais importa: `SELECT ... FOR UPDATE`, `ON CONFLICT`, deadlock, rebalance e reentrega. |
| Integração só sobre o Compose | Estado compartilhado entre testes e subida lenta por teste; os Testcontainers isolam cada pacote. |
| Chaos Mesh, Litmus ou Pumba | Pedem Kubernetes ou ferramentas extras; o Toxiproxy (falha em um *link* específico) com `docker kill` e desconexão de rede cobre as falhas dos critérios. Não injetamos perda de pacotes (`netem`). |
| Locust, Gatling ou vegeta | O k6 tem executor de **taxa de chegada constante** (modelo aberto), necessário para segurar 300 pagamentos/s mesmo quando a latência sobe, limites (*thresholds*) e resumo programável. |
| Testes de contrato (Pact) | Os tipos de mensagem e de API são compartilhados em `pkg/contracts`; não há dois lados compilando contratos independentes. |

## Consequências

- **Positivas:** os testes verificam o comportamento real do SQL e do broker; cada critério tem um teste nomeado; o mesmo oráculo vale para todos.
- **Custos:** integração exige Docker (o CI usa `ubuntu-latest`, `-timeout 20m`); os cenários de caos são sequenciais e longos; esperas por repouso do auditor tornam os testes sensíveis a tempo.
- **Estado atual:** os resultados de C1 a C7 medidos em 30/11/2026 estão em [docs/resultados](../resultados/README.md) e no [plano de testes](../testes/plano-de-testes.md). No CI, o job `ambiente` roda a fumaça e o e2e (ver `.github/README-ci.md`); caos, carga e canary rodam na máquina de referência.
- **Inconsistências pequenas a corrigir:** o `Makefile` (`make chaos`) usa `-timeout 40m`, enquanto `tests/chaos/doc.go` documenta `-timeout 30m`.
- **Regras de lint dos testes:** o `golangci-lint` roda com as tags `integration`, `e2e`, `chaos` e `canary`, para enxergar os arquivos protegidos por tag.
