# Autoscaling: ensaios interrompidos (2026-10-09)

Registro histórico de outubro de 2026, feito durante o desenvolvimento do autoscaling ([ADR-0014](../../adr/0014-autoscaling-horizontal.md); o estado atual está em [autoscaling.md](../../arquitetura/autoscaling.md)). Os testes foram interrompidos de propósito às 02:47 (fim do dia), antes das duas rodadas completas (autoscaling desligado × ligado, rampa até 3.000 Pix/s).

## Ensaio 1 (`autoscaling-ensaio-1/`), autoscaling ligado, cluster `urubu-k8s`

| Degrau | Pix/s obtidos | p99 da criação | p99 fim a fim (cliente) | Sem estado final em 10 s |
|---|---|---|---|---|
| 500/s | 500,0 | 18 ms | 232 ms | 0 |
| 1.000/s | 979,2 | 96 ms | 803 ms | 0 |
| 1.500/s | 1.478,3 | 133 ms | 7.282 ms | 1.346 |
| descida 1.500→500 | 999,8 | 41 ms | 52 ms | 492 |
| 500/s (cauda) | 499,9 | 39 ms | 34 ms | 670 |

Cerca de 490 mil pagamentos, zero erros de API. Réplicas no pico: PSPs 1→3 cada (HPA por CPU), gateway e OPA 1→2, SPI 1→8 (KEDA pelo lag do Kafka, no máximo configurado). O teto ficou entre 1.000 e 1.500/s: a criação aguentou 1.500/s, mas a liquidação (SPI, um Postgres só) não drenou a fila mesmo com 8 réplicas; a fila só zerou ~13 min depois. O `pg-spi` chegou a ~4 CPUs.

A auditoria deste ensaio não terminou: o pod do auditor foi morto por falta de memória (limite de 128 MiB, calibrado em repouso; a conciliação cruzada carrega todos os pagamentos na memória).

## Ensaio 2 (`autoscaling-ensaio-2/`)

Abortado pelo freio de segurança do próprio script (`memória dos nós 12.0 GB > 12.0 GB`), para não travar a máquina. A auditoria rodou com o SPI ainda drenando a fila do ensaio 1: as invariantes "sempre" deram OK (reservas + bloqueado = total inicial; 0 liquidações duplicadas; razão = saldos nos três PSPs); as de repouso não foram avaliadas porque o sistema não estava quiescente.

## Host

`../autoscaling-host.csv` (a cada 5 s: CPU, RAM, disco C:, VM do WSL) e `../autoscaling-nos.csv` (nós do kind). No degrau de 1.500/s: CPU do PC 78–88%, disco C: acima de 100% de ocupação com picos de 180 MB/s de escrita, VM do WSL em 14–15 GB de 16 GB.

## Pendências (resolvidas em 2026-10-10)

1. Auditor: limite de memória subiu para 3 GiB no perfil de escala (pico medido de ~1,3 GiB conciliando 1,06 milhão de transferências); a auditoria do estado pós-ensaios deu quiescente com as 7 invariantes OK ([auditoria-pos-ensaios.txt](../auditoria-pos-ensaios.txt)).
2. A mudança do HOLD no SPI foi revisada e testada (`TestHoldWaitsForTheHashShardWhenEveryShardIsLocked`, 0 deadlocks no teste de estresse), e a suíte de integração do SPI passou também numa execução independente do orquestrador.
3. As rodadas A e B completas estão em [docs/arquitetura/autoscaling.md](../../arquitetura/autoscaling.md).
