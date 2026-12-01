# ADR-0006: Mudança de rumo: a implementação do Projeto 03 parte do protótipo de outubro

- **Status:** Aceito
- **Data:** 2026-11-30
- **Responsável:** Deivison Costa

## Contexto

Em 09 e 10/10/2026, o Deivison construiu um protótipo completo do Urubu do Pix com agentes do Claude Code: serviços, testes de integração, e2e, caos e carga, Kubernetes local com canary e uma rodada de autoscaling. O protótipo foi medido e atendeu aos critérios C1 a C7. O protótipo ficou num PC a que ele não teve acesso em novembro, e por isso o Projeto 02 foi refeito do zero no notebook, com outros nomes: dois bancos (Alfa e Beta), tópicos `pix.spi.entrada` e `pix.psp.<ISPB>.entrada`, esquemas e estados em português, e esqueletos dos serviços.

Para o Projeto 03 (código funcional, testes e resultados até 11/12/2026) havia, portanto, duas implementações do mesmo desenho: o protótipo, completo e medido, e os esqueletos do P02, que tinham a mais redes segmentadas, containers endurecidos, um pipeline de CI mais completo e o teste de fumaça.

O registro completo do uso de IA está em [docs/ia/registro.md](../ia/registro.md), desde o primeiro commit desta mudança.

## Decisão

**O protótipo passa a ser a implementação do Projeto 03, e o que o P02 tem a mais foi levado para ele.** A essência do P02 continua: as decisões dos ADRs 0001 a 0005, os padrões, a stack e os critérios. Mudam os detalhes de implementação.

- Do P02 para o protótipo: redes segmentadas e containers endurecidos no Compose; no Envoy, `/metrics` e `/internal/` barrados na borda, health check ativo e admin só no loopback; o pipeline de CI do P02, unido ao do protótipo; o teste de fumaça; o Dependabot; o lint do P02, unido ao do protótipo.
- Cada ADR do P02 ganhou a seção **"Revisão no Projeto 03"**, com o que mudou, por quê e os números medidos.
- Os ADRs do protótipo entraram com números novos, na ordem dos commits. O Go e o PostgreSQL por serviço foram para o [stack.md](../arquitetura/stack.md), que já justificava a stack:

| ADR do protótipo | Agora |
|---|---|
| 0001 Go como linguagem | [stack.md](../arquitetura/stack.md#go) |
| 0002 Redpanda | revisão do [ADR-0002](0002-mensageria-redpanda.md) |
| 0003 SAGA com hold | revisão do [ADR-0001](0001-saga-orquestrada-pelo-spi.md) |
| 0004 Outbox e Inbox | [ADR-0009](0009-transactional-outbox-e-inbox.md) |
| 0005 PostgreSQL por serviço | [stack.md](../arquitetura/stack.md#postgresql) |
| 0006 Zero Trust | revisão do [ADR-0003](0003-zero-trust-borda-e-rede.md) |
| 0007 Resiliência | [ADR-0007](0007-resiliencia-circuit-breaker-hedging-proprios.md) |
| 0008 DICT | [ADR-0008](0008-dict-cache-aside-e-token-bucket.md) |
| 0009 Observabilidade | [ADR-0011](0011-observabilidade-opentelemetry-prometheus-grafana-jaeger.md) |
| 0010 Auditor | revisão do [ADR-0005](0005-auditor-de-invariantes.md) |
| 0011 Compose e Kubernetes | [ADR-0012](0012-kubernetes-local-e-canary.md) |
| 0012 Estratégia de testes | [ADR-0013](0013-estrategia-de-testes.md) |
| 0013 Reservas em partes | [ADR-0010](0010-particionamento-das-reservas-do-spi.md) |
| 0014 Autoscaling | [ADR-0014](0014-autoscaling-horizontal.md) |

- **Autoria.** O código foi gerado por agentes de IA sob orientação do Deivison. Cada integrante revisou e enviou ao repositório a parte da própria frente, pela divisão do slide final do P02 ([responsabilidades](../equipe/responsabilidades.md)), e responde por ela.

## Alternativas consideradas

- **Portar a lógica do protótipo para a estrutura do P02** (nomes em português, dois bancos, tópicos e esquemas do P02): coerente com o P02, mas reescreveria cerca de 45 mil linhas e invalidaria todas as medições a menos de duas semanas da entrega.
- **Escrever o P03 do zero sobre os esqueletos do P02:** sem motivo, com uma implementação pronta e medida.
- **Manter as duas no repositório:** deixaria duas versões de cada serviço e nenhuma resposta clara para "qual é o sistema".

## Consequências

- **Código em inglês e documentação em português**, a convenção do protótipo. Traduzir os identificadores invalidaria o que foi medido.
- **Três bancos:** Carcará (ISPB 00000001), Gavião (00000002) e Coruja (00000003), no lugar de Alfa e Beta.
- **Tópicos** `pix.orders`, `pix.responses` e `pix.psp.<ISPB>` (cada um com a sua `.dlq`), no lugar de `pix.spi.entrada` e `pix.psp.<ISPB>.entrada`. **Esquemas e estados em inglês:** `AWAITING_ACCEPT`, `SETTLED`, `COMPLETED` e `REFUNDED`, no lugar de `RECEBIDA`, `LIQUIDADA`, `CONFIRMADA` e `ESTORNO`.
- **O SPI bloqueia o valor (hold) antes de pedir o aceite**, e as reservas são divididas em 16 partes por participante ([ADR-0001](0001-saga-orquestrada-pelo-spi.md) e [ADR-0010](0010-particionamento-das-reservas-do-spi.md)).
- **Go 1.27** no lugar da 1.26, e **uma imagem única** com todos os binários no lugar de uma imagem por serviço ([ADR-0004](0004-pipeline-devsecops.md)).
- **Os esqueletos do P02 saíram** (`internal/plataforma`, `internal/dominio`, os `cmd/*` antigos, `deploy/postgres`, `deploy/envoy`, `deploy/prometheus`, `deploy/grafana`, `deploy/redpanda`), cada um no commit que trouxe o substituto.
- **Nova medição.** A união mudou o Compose (redes, endurecimento) e o gateway, então os testes foram refeitos sobre a árvore final, em 30/11/2026 ([docs/resultados](../resultados/README.md)). As medições de outubro que contam a história (a primeira tentativa do C3, que falhou, e a rampa de autoscaling) ficaram, com a data.
- **Risco:** a pergunta "quem escreveu este código?". A resposta está no registro de IA e é a mesma para os três: os agentes escreveram sob orientação do Deivison, e cada um revisou, testou e explica a própria frente.
