# ADR-0014: Autoscaling horizontal (HPA por CPU, KEDA por lag)

- **Status:** Aceito
- **Data:** 2026-10-11
- **Responsável:** Deivison Costa
- **Relacionados:** [ADR-0009](0009-transactional-outbox-e-inbox.md), [ADR-0012](0012-kubernetes-local-e-canary.md), [ADR-0010](0010-particionamento-das-reservas-do-spi.md), [autoscaling.md](../arquitetura/autoscaling.md)

## Contexto

O sistema inteiro roda no cluster kind `urubu-k8s`. Queremos réplicas que sobem e descem com o tráfego e saber o teto de Pix/s da máquina. Os serviços são de dois tipos: síncronos sem estado (gateway, OPA, PSP no caminho HTTP, dict, antifraude) e um consumidor Kafka com estado em banco (SPI).

## Decisão

- **HPA por CPU** (metrics-server v0.9.0) para gateway, OPA, `psp-a/b/c`, dict e antifraude, alvo de 70% do request (700m nos PSPs; calibrado com medição), subida rápida e descida com estabilização de 60 s.
- **KEDA 2.20.2 com o scaler Kafka** para o SPI, pelo lag do grupo `spi` em `pix.orders` e `pix.responses` (200 por réplica), de 1 a 3 réplicas.
- `maxReplicas` limitado pelo orçamento de conexões (`maxReplicas × DB_MAX_CONNS ≤ max_connections=300`) e pela memória.
- Distribuição de carga para réplicas novas: Service headless (PSP, OPA), cliente HTTP/1.1 com conexão renovada a cada 10 s (PSP para dict/antifraude) e `max_connection_duration` no Envoy.
- No SPI, o HOLD espera o lock de um shard antes do caminho lento (ver autoscaling.md).

## Alternativas consideradas

| Alternativa | Por que não |
|---|---|
| HPA por CPU também no SPI | O SPI é limitado por lock e fsync no banco; CPU baixa não significa folga. O lag mede o sintoma que importa (fila) e independe do recurso em falta. |
| KEDA/Prometheus por p99 fim a fim | Sinal mais próximo do objetivo, mas atrasado e ruidoso; fica como evolução. |
| Autoscaler próprio | Reimplementa HPA, estabilização e PDB, sem ganho. |
| Escalar tudo por KEDA | A CPU é suficiente e mais simples para o que é síncrono e sem estado. |

## Consequências

- **Medido (rampa até saturar, mesma máquina):** sem autoscaling, ~500 Pix/s com p99 ≤ 0,2 s e saturação em 1.000/s; com autoscaling, a criação sustenta ~1.000/s (até 1.500/s por minutos), mas o p99 fim a fim chega a 8-9 s nos instantes de escala e passa de 2 s acima de ~500/s. **Teto com p99 ≤ 2 s e erros < 1%: ~500-700 Pix/s.** Zero erros de API; auditor com 7 invariantes OK nas três rodadas.
- **O gargalo é o disco do host e a memória da VM do WSL** (fsync dos bancos, `disk_c_busy_pct` até 7.501%, VM em 15,1 de 16 GB), não o número de réplicas. Com 8 réplicas do SPI de 8 conexões cada (64) houve disputa de locks; por isso o teto do SPI ficou em 3 réplicas.
- Escalar consumidores Kafka causa rebalanceamento (~10 s de consumo parado), o que piora a latência no momento da escala. Mitigação futura: `group.instance.id` estático e mínimo de 2 réplicas.
- A correção do HOLD e a do cliente HTTP (`HTTP_CLIENT_HTTP1_ONLY`, `HTTP_CLIENT_MAX_CONN_AGE`) foram necessárias; sem a segunda, réplicas novas de dict e antifraude recebiam 0% do tráfego.
- O auditor passou a precisar de 3 GiB (pico de 1,3 GiB com 1,4 milhão de transferências): a conciliação cruzada carrega tudo na memória; conciliar por faixa fica como melhoria.
