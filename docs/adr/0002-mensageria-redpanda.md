# ADR-0002: Mensageria com Redpanda, uma caixa de entrada por participante e entrega pelo menos uma vez

- **Status:** Aceito
- **Data:** 2026-11-04
- **Responsável:** Giancarlo Silveira Cavalcante

## Contexto

As etapas da SAGA (ADR-0001) trocam mensagens entre PSPs e SPI. Precisamos de:

- **durabilidade:** uma mensagem aceita não pode sumir quando um consumidor está fora do ar (C4);
- **ordem por pagamento:** o resultado de um pagamento não pode ser processado antes da ordem dele;
- **releitura:** para reprocessar depois de um bug ou investigar um teste de caos;
- **vazão:** 300 pagamentos/s com p99 ≤ 2 s (C3), numa máquina de desenvolvimento.

## Decisão

Usar o **Redpanda** (compatível com a API do Kafka) com esta topologia:

| Tópico | Quem publica | Quem consome |
|---|---|---|
| `pix.spi.entrada` | PSPs (ordens, aceites) | SPI |
| `pix.psp.<ISPB>.entrada` | SPI (pedidos de aceite, resultados) | o PSP daquele ISPB |
| `<tópico>.dlq` | consumidor, após esgotar os retries | operação (análise manual) |

- **Uma caixa de entrada por participante**, como no SPI real: cada PSP só lê o próprio tópico e não recebe mensagens de outros bancos.
- **Chave da mensagem = EndToEndId:** todas as mensagens de um pagamento caem na mesma partição e chegam em ordem.
- **Entrega pelo menos uma vez:** o consumidor só confirma o offset depois de gravar o efeito; a duplicação é tratada pela Inbox (ADR-0001). Não dependemos de exactly-once do broker.
- **Retry com backoff exponencial e DLQ:** depois de N tentativas a mensagem vai para `<tópico>.dlq` com o motivo do erro, e a partição segue andando.
- **EndToEndId como chave de idempotência em todas as etapas:** gerado pelo PSP pagador no formato do Pix (`E` + ISPB + data e hora UTC + 11 caracteres; `internal/dominio/e2eid`). Ele é chave primária no SPI e parte da chave única dos lançamentos.
- 6 partições por tópico. É o teto de paralelismo por consumidor e pode crescer sem mudar código.

## Alternativas consideradas

- **Apache Kafka (KRaft):** mesma API, mas JVM e mais memória por broker. Como o cliente (franz-go) fala a API do Kafka, trocar o Redpanda pelo Kafka é só configuração.
- **RabbitMQ:** DLQ e retry nativos e ótimo para filas de trabalho, mas sem log persistente para releitura, e a ordem por chave exige uma fila por partição feita à mão.
- **NATS JetStream:** leve e rápido, mas a equipe teria que aprender outro modelo de consumo, e o ecossistema de ferramentas (CDC, conectores) é menor.
- **Um tópico por tipo de evento** (`ordens`, `aceites`, `resultados`): todo PSP leria mensagens de todos os bancos e filtraria no código. Isso vaza dados entre participantes e não segue o modelo do Pix.

## Consequências

- **Positivas:** binário único, sobe em segundos no Compose, com o modo `dev-container`; releitura de qualquer ponto do log para depuração; ordem garantida por pagamento.
- **Negativas:** uma instância só no ambiente local (sem replicação, então a queda do broker para tudo). No Kubernetes (P03) é possível rodar 3 brokers. A ordem é por partição, não global, mas isso não importa para pagamentos independentes.
- **Obrigatório:** todo produtor usa o EndToEndId como chave; todo consumidor é idempotente; nenhuma mensagem com erro bloqueia a partição (vai para a DLQ).

## Validação

- Teste de integração (Testcontainers): reentrega forçada da mesma mensagem 10.000 vezes resulta em um efeito só (C2).
- Teste de resiliência: derrubar o SPI por 60 s sob carga; ao voltar, ele consome o atraso sem perder ordens (C4).
- Mensagem envenenada (payload inválido) termina na DLQ sem travar as seguintes.

## Revisão no Projeto 03 (2026-12)

**O que mudou.** A decisão continua: Redpanda, EndToEndId como chave, entrega pelo menos uma vez e consumidor idempotente. A topologia e a política de erro vieram do protótipo ([ADR-0006](0006-mudanca-de-rumo-prototipo.md)):

- **Tópicos:** `pix.orders` (`PaymentOrder`) e `pix.responses` (`CreditResponse`), dos PSPs para o SPI; `pix.psp.<ISPB>` (`CreditRequest` e `SettlementNotice`), do SPI para cada PSP, que só lê o seu. A caixa de entrada por participante continua para os PSPs; do lado do SPI, ordens e respostas ficam em tópicos separados. Cada tópico consumido tem a sua DLQ (`<tópico>.dlq`). Os serviços criam os tópicos que usam ao subir (`messaging.EnsureTopics`), e o teste de fumaça confere que existem. A tabela completa está em [c4-containers.md](../arquitetura/c4-containers.md).
- **12 partições** por tópico, no lugar de 6 (`contracts.DefaultPartitions`), com um *worker* por partição: um registro em retry trava só a própria partição.
- **Retry sem limite e DLQ só para erro permanente.** Erro transitório (banco fora, deadlock, broker lento) é repetido com backoff exponencial de 100 ms a 5 s, sem limite, nos consumidores do SPI e dos PSPs (`MaxRetries: 0`): numa fila que move dinheiro, é melhor travar a partição e alertar do que descartar. Só a mensagem que nunca vai dar certo, como um payload inválido, vai para a DLQ, e a partição segue. No P02, a mensagem ia para a DLQ depois de N tentativas.
- **Produtor:** idempotente, com `acks=all`. Cabeçalhos `type`, `message_id` e `traceparent`; este último faz o trace de um pagamento atravessar o Kafka ([ADR-0011](0011-observabilidade-opentelemetry-prometheus-grafana-jaeger.md)).
- **Versão e recursos:** Redpanda v26.2.4, um nó, com `--smp=1 --memory=1G` no Compose.

**Por quê.** Com retry limitado, uma queda de banco mais longa que as tentativas mandaria ordens de dinheiro para a DLQ, e alguém teria de reprocessá-las à mão. Com retry sem limite, a queda só atrasa: quando o banco volta, a partição anda e nada fica para trás. A DLQ fica para o que nenhum retry resolve.

**Números medidos** em 30/11/2026 ([e2e](../resultados/e2e-2026-11.txt), [caos](../resultados/caos-2026-11.txt), [C3](../resultados/c3-carga-2026-11.txt)):

- C2: 12.000 reenvios da mesma ordem (10.000 do mesmo Pix, metade com o mesmo `message_id` e metade com ids novos, e 2.000 em corrida com o original, logo depois do 202). O SPI consumiu 12.002 registros de `pix.orders`, o contador de ordens duplicadas subiu 6.002, nenhuma foi para a DLQ e cada pagamento foi liquidado uma vez (`duplicate_settlements=0`).
- Queda do SPI sob carga: as ordens esperaram no tópico; quando ele voltou, consumiu o atraso e os 1.200 pagamentos aceitos terminaram `COMPLETED`.
- C4: com o `psp-b` fora da rede `nucleo` por 20 s, os pedidos esperaram no tópico dele, e os 1.095 pagamentos afetados chegaram a estado final 3,6 s depois da reconexão.
- C3: a 300 pagamentos/s por 10 min, com 12 partições por tópico, 179.885 pagamentos aceitos, 0 erros e p99 fim a fim de 0,954 s no servidor (meta: 2 s).
