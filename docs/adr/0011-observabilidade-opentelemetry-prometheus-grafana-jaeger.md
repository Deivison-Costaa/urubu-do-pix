# ADR-0011: Observabilidade com OpenTelemetry, Jaeger, Prometheus e Grafana; métricas de negócio

- **Status:** Aceito
- **Data:** 2026-10-08
- **Responsável:** Deivison Costa
- **Relacionados:** [ADR-0009](0009-transactional-outbox-e-inbox.md), [ADR-0005](0005-auditor-de-invariantes.md), [ADR-0013](0013-estrategia-de-testes.md)

## Contexto

Precisamos (1) **seguir um pagamento** pelo gateway, pelo PSP pagador, pelo SPI e pelo PSP recebedor, atravessando HTTP e Kafka; (2) **medir** os critérios (p99 fim a fim do C3, estado do circuit breaker do C5, invariantes do auditor); e (3) enxergar a saúde da plataforma (outbox acumulando, mensagens na DLQ, retentativas). Tudo tem de rodar localmente, sem serviço pago.

## Decisão

- **Traces: OpenTelemetry.** O SDK Go exporta por OTLP/HTTP (`http://jaeger:4318`) para o **Jaeger v2** (all-in-one, armazenamento em memória). O Envoy exporta como serviço `gateway` por OTLP/gRPC (`jaeger:4317`), com amostragem de 100%. O contexto W3C (`traceparent`) atravessa: HTTP (`otelhttp` nos clientes e servidores) e Kafka (a outbox grava o `traceparent` da transação original nos cabeçalhos; o consumidor extrai e abre um span `<tópico> process`). Amostragem `ParentBased(TraceIDRatioBased)`, razão em `OTEL_SAMPLE_RATIO` (padrão 1,0). Logs JSON (`slog`) levam `trace_id` e `span_id` quando há span no contexto.
- **Métricas: Prometheus**, com o cliente `client_golang` direto (não o SDK de métricas do OpenTelemetry). Cada serviço expõe `/metrics` na porta de operação (9100, HTTP simples); o Prometheus v3.15 raspa a cada 5 s (retenção de 2 dias) os serviços Go, o Envoy (`:9901/stats/prometheus`) e o Redpanda (`:9644/public_metrics`).
- **Painéis: Grafana 13**, com datasources e o dashboard `urubu-do-pix` provisionados por arquivo (linhas Negócio, Resiliência e Plataforma).
- **Métricas de negócio** com nomes estáveis (contrato, seção 10): `pix_payments_total{ispb,status,reason}`, `pix_e2e_latency_seconds` (do débito no pagador ao crédito no recebedor), `spi_transfers_total`, `spi_reserve_balance_cents`, `psp_antifraude_calls_total`, `circuit_breaker_state`, `dict_lookups_total`, `outbox_pending`, `kafka_consumed_total{result=ok|retry|dlq}`, `auditor_invariant_ok{invariant}` e `psp_protocol_violations_total` (deve ficar em zero). Séries conhecidas nascem zeradas para os gráficos não terem buracos.

## Alternativas consideradas

| Alternativa | Por que não |
|---|---|
| Grafana Tempo no lugar do Jaeger | Integra melhor ao Grafana, mas pede armazenamento de objetos e mais contêineres; a UI do Jaeger (`:16686`) basta para navegar os traces. |
| OpenTelemetry Collector entre os serviços e o Jaeger | Padrão em produção (filtros, *batching*, múltiplos destinos), mas o Jaeger v2 já é uma distribuição do Collector e recebe OTLP; um contêiner a menos. |
| Métricas pelo SDK do OpenTelemetry (OTLP → Collector → Prometheus) | Uma API única para tudo, porém mais peças; o `client_golang` é direto, conhecido e suficiente para contadores, gauges e histogramas. |
| Stack ELK ou Loki para logs | Fora do escopo: os logs ficam no stdout em JSON (`docker compose logs`); o vínculo com o trace é pelo `trace_id`. |
| SaaS (Datadog, New Relic) | Custo, conta e dependência de rede; não funciona no CI nem offline. |

## Consequências

- **Positivas:** um pagamento aparece como uma árvore de spans do gateway até o crédito, inclusive nos saltos assíncronos; os critérios C3, C4 e C5 e os invariantes têm métrica própria e painel.
- **"OpenTelemetry" cobre apenas traces.** Métricas e logs usam Prometheus e `slog`; essa divisão é uma escolha de simplicidade e é coerente com o que está implementado.
- **Limitações conhecidas:** traces em memória somem quando o Jaeger reinicia; o health check do datasource Jaeger no Grafana aparece em erro com o Jaeger 2.22 (a rota `/api/services` não existe na v2), embora a busca de trace funcione; o Grafana roda com acesso anônimo como Admin (laboratório); amostragem de 100% custa caro sob carga (reduzível por `OTEL_SAMPLE_RATIO` e, no Envoy, por `/runtime_modify`).
- **Precisão do p99:** os *buckets* de `pix_e2e_latency_seconds` são `0,01 / 0,02 / 0,05 / 0,1 / 0,2 / 0,5 / 1 / 2 / 5 / 10 / 30` s. O limite de 2 s do C3 coincide com um *bucket*, então a fração de pagamentos em até 2 s é exata; o valor do p99 entre *buckets* é interpolado por `histogram_quantile`. Transferências internas (mesmo PSP) **não** entram nesse histograma, que só é observado ao creditar o recebedor após a liquidação.
- **Sem alertas:** não há regras de alerta do Prometheus; os painéis e o auditor são a forma de ver problemas.
- **Resultados:** os números medidos estão em [docs/resultados](../resultados/README.md). No C3 de 30/11/2026 (`tests/load/pix.js`), o p99 fim a fim lido de `pix_e2e_latency_seconds` foi de 0,954 s.
