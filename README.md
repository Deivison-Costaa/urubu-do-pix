# Urubu do Pix

Pagamentos instantâneos distribuídos, inspirados no Pix. O "urubu do Pix" é o golpe que promete multiplicar o dinheiro enviado; aqui é o contrário: nenhum centavo é criado ou perdido, mesmo com falhas.

Projeto final de **Engenharia de Sistemas Distribuídos 2026.2**.

> **Status:** Projeto 03 (entrega final). O sistema está completo e roda localmente com um comando: liquidação por SAGA com Outbox e Inbox, borda Zero Trust (JWT, OPA e mTLS), resiliência, observabilidade, testes automáticos dos sete critérios de sucesso, CI e canary no Kubernetes local. Os critérios C1 a C7 foram medidos em 30/11/2026 e todos passaram ([Resultados medidos](#resultados-medidos)). O código veio de um protótipo construído em outubro com agentes de IA, revisado pela equipe e dividido por frente ([ADR-0006](docs/adr/0006-mudanca-de-rumo-prototipo.md) e [Ferramentas de IA utilizadas](#ferramentas-de-ia-utilizadas)).

## O problema

Um pagamento instantâneo atravessa pelo menos três participantes independentes (banco pagador, liquidante central e banco recebedor), cada um com o próprio banco de dados. Ele precisa terminar em segundos e manter a soma dos saldos intacta mesmo com quedas de serviço, timeouts, partições de rede e mensagens repetidas. Como não existe transação distribuída entre instituições, essa garantia tem de vir da arquitetura.

## Arquitetura

```mermaid
flowchart LR
    cliente([Cliente]) --> gw[API Gateway<br/>Envoy + OPA]
    gw --> pspA[PSP pagador]
    pspA --> dict[DICT<br/>chaves Pix]
    pspA --> af[Antifraude]
    pspA -- ordem de pagamento --> spi[SPI<br/>liquidação]
    spi -- pedido de crédito --> pspB[PSP recebedor]
    pspB -- aceite ou recusa --> spi
    spi -. liquidação ou devolução .-> pspA
    auditor[Auditor de invariantes] -.-> pspA
    auditor -.-> spi
    auditor -.-> pspB
```

| Serviço | Responsabilidade |
|---|---|
| `psp` | Banco simulado: contas de clientes, débito, crédito, Outbox e Inbox. Uma instância por banco: Carcará (`psp-a`), Gavião (`psp-b`) e Coruja (`psp-c`). |
| `spi` | Liquidação atômica entre contas de reserva; orquestra a SAGA do pagamento. |
| `dict` | Diretório de chaves Pix, com cache e limite contra varredura de chaves. |
| `antifraude` | Score de risco de cada pagamento; sem estado. |
| `auditor` | Verifica os invariantes (conservação de saldo e idempotência) ao fim de cada teste. |

Em uma frase: o PSP pagador debita o cliente e grava a ordem na **Transactional Outbox**. O **SPI** orquestra a **SAGA**: bloqueia o valor na reserva do pagador (hold), pede o aceite ao PSP recebedor e só então liquida; em recusa ou prazo esgotado, devolve. Toda mensagem vai pelo Redpanda com entrega at-least-once, e o efeito único vem da **Inbox**, da guarda de estado e do EndToEndId como chave. O **auditor** verifica os invariantes de conservação ao fim de todo teste.

| Documento | Conteúdo |
|---|---|
| [Arquitetura](docs/arquitetura/README.md) | Índice: C4 (níveis 1, 2 e 3), mapa padrão → código e por onde começar |
| [Fluxos e falhas](docs/arquitetura/fluxos-e-falhas.md) | Sequências da SAGA, máquinas de estado, modelo de falhas e limites conhecidos |
| [Contratos](docs/arquitetura/contratos.md) | Mensagens, tópicos, APIs, portas, variáveis e métricas |
| [ADRs](docs/adr/README.md) | 14 decisões: as 5 do Projeto 02, revisadas, e as 9 do Projeto 03 |
| [Stack](docs/arquitetura/stack.md) e [padrões](docs/arquitetura/padroes.md) | Cada tecnologia e cada padrão, por que foi escolhido e onde é aplicado |
| [Kubernetes](docs/arquitetura/kubernetes.md), [canary](docs/arquitetura/canary.md) e [autoscaling](docs/arquitetura/autoscaling.md) | O sistema no kind, o canary com Argo Rollouts e as rampas com HPA e KEDA |
| [Plano de testes](docs/testes/plano-de-testes.md) e [evidências](docs/resultados/README.md) | Como cada critério é testado e as saídas reais das medições |

A proposta aprovada no Projeto 01 está em [docs/proposta](docs/proposta/proposta-projeto-01.md) ([PDF](docs/proposta/proposta-projeto-01.pdf)).

## Resultados medidos

Medidos em 30/11/2026 numa máquina de referência: AMD Ryzen 9 9900X (12 núcleos, 24 threads), 32 GB de RAM, SSD NVMe, Windows 11 Pro com Docker Desktop (WSL2, VM com 24 CPUs e 15,2 GiB). Tudo roda localmente: o Compose para C1 a C6 e o kind para o C7, um de cada vez. As saídas completas, com commit, data e comando, estão em [docs/resultados](docs/resultados/README.md).

| # | Critério | Meta | Resultado | Como foi medido |
|---|---|---|---|---|
| C1 | Conservação | soma dos saldos intacta em todo cenário | ✅ sete invariantes OK no fim de todos os cenários e2e e de caos e depois do C3, inclusive com o SPI, o PSP recebedor e o banco do pagador derrubados sob carga; soma dos saldos igual ao total inicial (150.000.000 centavos) | `auditor check` no fim de cada teste ([auditoria](docs/resultados/auditoria-2026-11.txt)) |
| C2 | Idempotência | 0 liquidações duplicadas em 10.000 reenvios | ✅ **0** em 12.000 reenvios (10.000 depois da liquidação e 2.000 em corrida com o original); nenhuma mensagem na DLQ | `TestC2IdempotentSettlement` ([e2e](docs/resultados/e2e-2026-11.txt)) |
| C3 | Desempenho | p99 fim a fim ≤ 2 s a 300/s por 10 min | ✅ **p99 de 0,954 s** no servidor; 179.885 pagamentos aceitos, 0 erros; criação com p99 de 96 ms; 86 iterações (0,05%) descartadas pelo k6 | k6 (`tests/load/pix.js`) e `pix_e2e_latency_seconds` ([C3](docs/resultados/c3-carga-2026-11.txt)) |
| C4 | Resiliência | 100% dos afetados em estado final ≤ 30 s depois de reconectar | ✅ **3,6 s** para os 1.095 pagamentos afetados por 20 s de partição do PSP recebedor (961 liquidados e 134 devolvidos pelo prazo) | `TestC4PartitionPayeePSP` ([caos](docs/resultados/caos-2026-11.txt)) |
| C5 | Degradação | circuit breaker abre ≤ 5 s; abaixo do limite segue aprovado | ✅ abriu em **316 ms**; em contingência, R$ 500 foi aprovado e R$ 2.000 recusado (limite de R$ 1.000) | `TestC5AntifraudeDown` ([caos](docs/resultados/caos-2026-11.txt)) |
| C6 | Segurança | 100% sem token ou certificado recusadas; varredura do DICT bloqueada | ✅ 19/19 recusadas no gateway e 31/31 no mTLS; varredura bloqueada na 6ª consulta | `TestC6*` ([e2e](docs/resultados/e2e-2026-11.txt)) |
| C7 | Deployment | canary volta sozinho se erro > 1% | ✅ versão com 5% de erro **abortada sozinha em 41,3 s**; versão boa promovida a 100% em 2 min 04 s, com 0 respostas 5xx | kind, Argo Rollouts e Prometheus ([canary](docs/resultados/canary-2026-11.txt), [canary.md](docs/arquitetura/canary.md)) |

**O que apareceu ao medir.** A primeira rodada do C3 em 30/11 passou, mas com 89 erros 503 (0,05%). PSPs recriados com o gateway no ar trocavam de IP, e o Envoy mantinha o IP antigo, que passava a ser de outro PSP e era recusado no mTLS. O caso foi reproduzido por um roteiro, corrigido no gateway e medido de novo, com 0 erros ([ADR-0003](docs/adr/0003-zero-trust-borda-e-rede.md)). Em outubro, a primeira medição do C3 do protótipo **falhou** (p99 de 27 s). O diagnóstico, com traces e `pg_stat_activity`, achou o `pg_notify` da outbox e as linhas quentes de reserva do SPI; as correções e os números de antes e depois estão no [ADR-0009](docs/adr/0009-transactional-outbox-e-inbox.md) e no [ADR-0010](docs/adr/0010-particionamento-das-reservas-do-spi.md).

**Segundo hardware.** Num notebook (Intel Core i7-13650HX, 15 GB de RAM, Fedora), o ambiente subiu em 54 s, e fumaça, e2e e caos passaram (C4 em 5,1 s, C5 em 330 ms). O C3 não passou lá (p99 de 3,4 s, com 0 erros): depois de ~66 GB gravados, o SSD perdeu velocidade de escrita, e o SPI, que faz um fsync por mensagem, ficou três vezes mais lento. A análise está nos [limites conhecidos](docs/arquitetura/fluxos-e-falhas.md#limites-conhecidos).

**Autoscaling (além dos critérios).** No Kubernetes local ([autoscaling.md](docs/arquitetura/autoscaling.md), [ADR-0014](docs/adr/0014-autoscaling-horizontal.md)), o HPA por CPU e o KEDA pelo lag do Kafka fazem as réplicas subirem e descerem com o tráfego, e o auditor fecha OK no final de todas as rodadas. Numa máquina só, porém, o teto com p99 fim a fim ≤ 2 s ficou em **~500 a 700 Pix/s**. O limite é o disco do host e a memória da VM do WSL, não o número de réplicas. Essas rampas foram medidas em outubro e não foram refeitas, porque os manifestos não mudaram.

## Equipe

| Integrante | GitHub | Frente | Contato |
|---|---|---|---|
| Deivison Costa | [@Deivison-Costaa](https://github.com/Deivison-Costaa) | Liquidação, observabilidade e coordenação | *a preencher* |
| Giancarlo Silveira Cavalcante | [@GianBala](https://github.com/GianBala) | Bancos, mensageria e qualidade | *a preencher* |
| Herlan Alef de Lima Nascimento | [@HerlanLima](https://github.com/HerlanLima) | Borda, segurança e entrega | *a preencher* |

A equipe começou com cinco integrantes e ficou com três em novembro de 2026; as frentes foram redistribuídas. O que cada um entregou no Projeto 02 e no Projeto 03 está em [docs/equipe/responsabilidades.md](docs/equipe/responsabilidades.md).

## Entregas

| Entrega | Conteúdo | Data | Peso | Status |
|---|---|---|---|---|
| Projeto 01 | Grupo, tema, proposta e repositório | 09/10/2026 | 10% | entregue |
| Projeto 02 | C4 (níveis 1 e 2), ADRs iniciais, stack, padrões, Docker Compose, CI e apresentação | 06/11/2026 | 20% | entregue |
| Projeto 03 | Código e testes, documentação final e apresentação presencial | 11/12/2026 | 70% | esta versão |

## Estrutura do repositório

```
cmd/<servico>/        binários: psp, spi, dict, antifraude, auditor, certgen, realmgen, healthcheck
internal/<servico>/   código de cada serviço (nenhum importa o internal de outro)
pkg/contracts/        contratos compartilhados: mensagens, tópicos, participantes, EndToEndId
pkg/platform/         config, logs, mTLS, HTTP, métricas, tracing, runner
pkg/db/               pool, migrações, transações com retry
pkg/messaging/        Kafka (franz-go): produtor idempotente, consumidor at-least-once, DLQ
pkg/outbox/           Transactional Outbox e Inbox
pkg/resilience/       retry, circuit breaker, hedging (implementação própria)
pkg/ratelimit/        token bucket no Redis (Lua)
deploy/               Dockerfile único, gateway (Envoy), OPA, Keycloak, observabilidade, Toxiproxy;
                      k8s (canary) e k8s-stack (o sistema no kind, com autoscaling)
tests/                testkit, e2e, chaos e canary (Go, contra o ambiente); load (k6)
scripts/              teste de fumaça e roteiros da demonstração
docs/                 arquitetura, ADRs, testes, resultados, equipe, apresentação, proposta e registro de IA
.github/              CI (testes, integração, lint, govulncheck, Trivy, SBOM, Cosign) e Dependabot
compose.yaml          o ambiente inteiro, com redes segmentadas e containers endurecidos
```

## Como executar

Pré-requisitos: Docker com Compose v2 e `make`. Para os testes fora do Docker: Go 1.27. Os roteiros da demonstração precisam de bash, curl e docker.

```bash
cp .env.example .env   # opcional: só para trocar portas de host
make up                # build da imagem, certificados mTLS e o ambiente (cerca de 1 min)
make fumaca            # borda, redes, endurecimento, tópicos e auditor
make down              # derruba (make clean apaga também volumes e certificados)
```

Todas as portas escutam só em `127.0.0.1` (`BIND_ADDR`). Os bancos, o Redis, o OPA e o admin do Envoy não têm porta de host. Se alguma porta estiver ocupada, troque-a no `.env` (por exemplo, `GATEWAY_PORTA=18080`); o Compose, o Makefile e os roteiros da demonstração leem o `.env`.

| Endereço | O quê | Variável |
|---|---|---|
| http://localhost:8080 | API Gateway (Envoy): `/psp-a`, `/psp-b`, `/psp-c` | `GATEWAY_PORTA` |
| http://localhost:8180 | Keycloak (realm `urubu`) | `KEYCLOAK_PORTA` |
| http://localhost:3000 | Grafana, painel "Urubu do Pix" (sem login, só laboratório) | `GRAFANA_PORTA` |
| http://localhost:16686 | Jaeger | `JAEGER_PORTA` |
| http://localhost:9090 | Prometheus | `PROMETHEUS_PORTA` |
| `localhost:19092` | Redpanda (API Kafka), para inspecionar tópicos | `REDPANDA_PORTA` |

Os outros mapeamentos (APIs mTLS e portas de operação dos serviços, usados pelos testes) estão no [.env.example](.env.example).

Um Pix pelo gateway (o token vem do Keycloak; usuários `cliente-{a,b,c}-001..050`, senha de laboratório `urubu123`):

```bash
TOKEN=$(curl -s -X POST http://localhost:8180/realms/urubu/protocol/openid-connect/token \
  -d grant_type=password -d client_id=urubu-app -d username=cliente-a-001 -d password=urubu123 | jq -r .access_token)
curl -X POST http://localhost:8080/psp-a/v1/payments -H "Authorization: Bearer $TOKEN" \
  -H "Idempotency-Key: $(uuidgen)" -H 'Content-Type: application/json' \
  -d '{"pix_key":"cliente-b-002@urubu.pix","amount_cents":1234}'
```

A demonstração tem três roteiros, um por integrante, que mostram cada comando e esperam ENTER:

```bash
bash scripts/demo/1-pagamento.sh                # um Pix do início ao fim, com o trace no Jaeger
bash scripts/demo/2-idempotencia-e-queda.sh     # requisição repetida e queda do PSP recebedor
bash scripts/demo/3-seguranca-e-degradacao.sh   # borda, varredura do DICT e antifraude fora
```

Testes:

```bash
make test               # unitários, com -race
make test-integration   # integração (Testcontainers: PostgreSQL, Redis e Redpanda reais)
make e2e                # ponta a ponta contra o ambiente (C1, C2, C6)
make chaos              # caos (C4, C5 e quedas), cerca de 4 min
make load               # carga do C3: 300 pagamentos/s por 10 min (k6)
make audit              # relatório do auditor de invariantes
```

O canary (C7) roda num cluster kind, com o Compose derrubado: [canary.md](docs/arquitetura/canary.md).

## Convenções

- Commits no formato Conventional Commits (`feat:`, `fix:`, `docs:`, `test:` etc.).
- Cada integrante commita o próprio trabalho: a avaliação individual usa o histórico de commits. Como o Projeto 03 entra na `main`: [responsabilidades](docs/equipe/responsabilidades.md#combinados).

## Ferramentas de IA utilizadas

> Seção obrigatória pelo enunciado. O registro detalhado, entrada por entrada, com o que foi aceito, corrigido e descartado e a revisão de cada integrante, fica em [docs/ia/registro.md](docs/ia/registro.md).

Todas as ferramentas foram usadas pelo Claude Code. A maior parte do código do Projeto 03 foi escrita por agentes de IA no protótipo de outubro e depois revisada, medida e dividida por frente ([ADR-0006](docs/adr/0006-mudanca-de-rumo-prototipo.md)).

| Modelo | Onde atuou | Como foi orientado | Avaliação |
|---|---|---|---|
| Claude Opus 5.5 | Projeto 01: análise do enunciado, sugestão de temas e proposta. Projeto 02: código-base, Compose, CI, ADRs 0001 a 0005 e documentação. Protótipo de outubro: orquestrador dos agentes e diagnóstico do C3. Projeto 03: união do protótipo com o P02, medições, correção do gateway, documentação e a divisão em commits por frente, com o roteiro de envio e o material de estudo; depois, as medições com o sistema dividido entre o PC e o notebook e os slides finais | Enunciado e proposta; no protótipo, contratos escritos antes do código e uma área de arquivos para cada agente; no P03, um desenho e um plano de 18 tarefas escritos antes, com regras: código do protótipo igual salvo exceções listadas, uma carga pesada por vez, ninguém commita em nome de outro, nada sai do PC sem confirmação | Executou bem planos longos com verificação a cada passo. Os diagnósticos (C3 em outubro, gateway em novembro) só ficaram confiáveis depois de reproduzir o problema e medir de novo. Errou ao afirmar sem fonte: justificativas sem fonte em rascunhos de ADR, datas erradas e o papel do Toxiproxy descrito errado; nos slides finais, um número de réplicas errado e uma correção de relógio que não tinha sido feita. Os erros foram pegos na revisão do texto |
| Claude Sonnet 5.5 | Protótipo: 15 agentes executores (plataforma, mensageria, outbox, resiliência, borda Zero Trust, Compose, PSP, SPI, DICT, auditor, testes e2e e de caos, C4 e ADRs, as duas correções de desempenho e o canary); agentes do autoscaling | Área de arquivos exclusiva, proibição de mexer no `go.mod` e em áreas alheias, verificação obrigatória (testes com `-race`, Testcontainers, validação real dos arquivos de configuração) | As suítes e2e e de caos passaram na primeira execução integrada. Os agentes acharam erros do orquestrador: uma regra contraditória no contrato e um desenho de reservas que gerava deadlocks. O código passou nos testes unitários e de integração, mas a primeira medição do C3 falhou por desempenho |
| Claude Haiku 5.5 | Protótipo: 6 agentes (gerador de certificados, observabilidade, scripts k6, CI, antifraude e atualização de documentos) | As mesmas regras dos agentes Sonnet, em tarefas menores e bem delimitadas | Cumpriu as tarefas delimitadas, que passaram pelos mesmos critérios de verificação e pela revisão do P03 |
| Claude Fable 5.2 | Projeto 02: revisão dos slides da apresentação | Os slides, a documentação do repositório e o pedido de deixar o problema mais concreto e as metas em palavras simples | Aceitos o exemplo concreto do problema e as metas em linguagem simples. O slide da demonstração e a indicação de tempo foram descartados por decisão da equipe. O PDF foi conferido slide a slide |
