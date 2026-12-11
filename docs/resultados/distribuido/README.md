# O sistema dividido em duas máquinas (09/12/2026)

Medição exploratória, fora dos critérios C1 a C7: os números oficiais continuam sendo os de 30/11/2026, no PC de referência ([../README.md](../README.md)). A pergunta era o que muda quando parte do sistema roda em outra máquina e as mensagens passam por uma rede de verdade, e não só pela rede virtual do Docker.

## Máquinas e rede

- **PC:** AMD Ryzen 9 9900X, 32 GB de RAM, Windows 11 Pro com Docker Desktop (o mesmo das medições oficiais).
- **Notebook:** Intel Core i7-13650HX, 15 GB de RAM, Fedora com Docker (o mesmo da medição de segundo hardware).
- **Rede:** Wi-Fi doméstico entre as duas máquinas. O notebook foi medido em dois modos de energia: economia e desempenho.

## Método

Em cada cenário, o k6 enviou **300 Pix/s por 3 min (54.000 Pix)**, e o auditor rodou no fim. Três medidas de latência:

- **criação:** p50 e p99 do `POST /v1/payments`, medidos pelo k6;
- **fim a fim no servidor:** p50, p95 e p99 de `pix_e2e_latency_seconds` no Prometheus, sobre todos os Pix;
- **fim a fim no cliente:** p90 e p99 do k6 numa amostra de 1% dos Pix, consultando o estado a cada 200 ms (a resolução fica em ~200 ms).

| Cenário | Onde roda cada parte | Notebook |
|---|---|---|
| S1 | tudo no PC | não usado |
| S2 | sistema no PC; k6 no notebook, pelo Wi-Fi | economia e desempenho |
| S3 | banco Coruja (`psp-c` e o Postgres dele) no notebook; o resto no PC; Kafka e mTLS pelo Wi-Fi | economia e desempenho |

## Resultados

Todos os cenários terminaram com **0 erros** e o **auditor 7/7 OK**. Os números estão em [medicoes-2026-12-09.csv](medicoes-2026-12-09.csv), que é a fonte do gráfico [distribuido.svg](../../apresentacao/graficos/distribuido.svg).

| Cenário | Notebook | Criação p50 / p99 | Fim a fim no servidor p50 / p95 / p99 | Fim a fim no cliente p90 / p99 |
|---|---|---|---|---|
| S1 | (não usado) | 6,1 / 8,8 ms | 36 / 50 / 89 ms | 212 / 215 ms |
| S2 | economia | 9,4 / 52,7 ms | 36 / 55 / 91 ms | 264 / 307 ms |
| S2 | desempenho | 9,3 / 103,0 ms | 36 / 62 / 92 ms | 223 / 328 ms |
| S3 | economia | 6,5 / 119,9 ms | 52 / 449 / 907 ms | 413 / 617 ms |
| S3 | desempenho | 7,1 / 70,9 ms | 44 / 186 / 439 ms | 233 / 440 ms |

**Leitura.** A mediana fim a fim quase não muda (36 a 52 ms), mas a cauda cresce quando o Coruja sai do PC (S3): cada Pix que envolve o Coruja atravessa o Wi-Fi várias vezes, e qualquer atraso da rede vai direto para o p95 e o p99. Mesmo no pior caso, o p99 no servidor ficou abaixo de 1 s, a 300 Pix/s.

## Ressalvas

- **Relógios.** Os relógios das duas máquinas diferem em cerca de 58 ms. Por isso valem o p99 geral e a métrica do cliente; a divisão da latência por sentido (Coruja como pagador ou como recebedor) não é confiável e não foi usada.
- **Modo de energia em S2.** A diferença entre economia e desempenho em S2 é ruído do Wi-Fi, não efeito do modo de energia.
- **Amostra curta.** São 3 min por cenário numa rede doméstica; os números mostram a tendência, não um limite do sistema.

## Partição de rede real, não planejada

Durante um dos S3, o notebook trocou de rede Wi-Fi e ficou **23 min fora**. O SPI fez o que o prazo de aceite manda: **devolveu 4.206 Pix ao pagador**. Quando o notebook voltou, o Coruja reprocessou o que estava pendente, e o auditor deu **7/7 OK**, com **102.893 transferências reconciliadas**, nenhuma liquidação em dobro e a soma dos saldos conservada.

## Pela internet, com Tailscale

Com o notebook no 4G do celular, acessando o PC de casa pelo Tailscale (relay em São Paulo): ping médio de **172 ms**; criação com p50 de **171 ms** e p99 de **265 ms**; **0 erros a 20 Pix/s**.

Os logs brutos não foram copiados para o repositório, porque trazem os endereços das máquinas.
