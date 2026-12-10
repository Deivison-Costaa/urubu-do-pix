# Evidências das medições

Saídas reais dos testes que sustentam a tabela "Resultados medidos" do [README](../../README.md). Cada arquivo de 30/11/2026 traz no topo o commit, a data, o comando e a máquina.

- **Máquina de referência:** AMD Ryzen 9 9900X, 32 GB de RAM, SSD NVMe, Windows 11 Pro com Docker Desktop 29.1.3 (WSL2, VM com 24 CPUs e 15,2 GiB) e Docker Compose 2.40.3. É o mesmo PC das medições de outubro.
- **Valem hoje** as medições de 30/11/2026, feitas no commit `9bd1ded` da branch `p03/alvo`, com o Compose segmentado e endurecido. O canary rodou no kind com o Compose derrubado, uma coisa pesada por vez.
- **Outubro de 2026** fica como histórico: a primeira medição do C3, que falhou e levou às correções de desempenho, e a rampa de autoscaling, que não foi refeita porque os manifestos do kind não mudaram.

Para reproduzir: `make up`, depois `make fumaca`, `make e2e`, `make chaos`, `make load` e `make audit`; o canary, pelo [canary.md](../arquitetura/canary.md).

## Medições de 30/11/2026 (valem hoje)

| Arquivo | O que é | Data | Resultado | Vale hoje |
|---|---|---|---|---|
| [fumaca-2026-11.txt](fumaca-2026-11.txt) | `make fumaca`: borda, admin do Envoy, segmentação de rede, endurecimento, tópicos e auditor | 30/11/2026 | todas as verificações passaram | sim |
| [e2e-2026-11.txt](e2e-2026-11.txt) | `make e2e`: C1, C2 e C6, mais os fluxos de pagamento | 30/11/2026 | 13/13 passaram. C2: 12.000 reenvios, 0 liquidações em dobro, 0 na DLQ. C6: 19/19 chamadas inválidas recusadas na borda, 31/31 no mTLS, varredura de chaves bloqueada na 6ª tentativa. Auditor OK | sim |
| [caos-2026-11.txt](caos-2026-11.txt) | `make chaos`: partição do PSP recebedor, antifraude fora, hedging, quedas do SPI, do PSP recebedor e do banco do pagador | 30/11/2026 | 6/6 passaram. C4: 1.095 pagamentos afetados em estado final 3,6 s depois da reconexão. C5: disjuntor aberto em 316 ms. Auditor OK ao fim de cada cenário | sim |
| [c3-carga-2026-11.txt](c3-carga-2026-11.txt) | `make load`: k6 a 300 pagamentos/s por 10 min | 30/11/2026 | C3 passou: p99 fim a fim de 0,954 s no servidor, 179.885 aceitos, 0 erros, p99 da criação de 96 ms. O cabeçalho registra a rodada anterior do mesmo dia (89 erros 503 por um endpoint obsoleto no gateway) e a correção | sim |
| [auditoria-2026-11.txt](auditoria-2026-11.txt) | `make audit` logo depois do C3 | 30/11/2026 | sete invariantes OK, com repouso provado; soma dos saldos igual ao total inicial (150.000.000 centavos) | sim |
| [canary-2026-11.txt](canary-2026-11.txt) | `go test -tags canary` no kind (C7) | 30/11/2026 | canary bom promovido em 2 min 04 s, com 0 respostas 5xx; canary ruim abortado em 41,3 s, sem comando humano | sim |

## Segundo hardware: notebook, 30/11/2026

Notebook com Intel Core i7-13650HX, 15 GB de RAM e SSD NVMe de 512 GB com btrfs, no Fedora. Mostra que o ambiente sobe e a demonstração roda fora do PC de referência: `make up` em 54 s e subida sem internet (imagens já baixadas) em 53 s. Em 01/12/2026, a árvore final (commit `1926db7` da branch `p03/alvo`) foi conferida de novo no notebook. O `make up` levou 51 s. O teste de fumaça, os três roteiros da demonstração e o `make audit` passaram sem falha, e a subida sem internet levou 50 s, com o teste de fumaça passando outra vez. Os números oficiais continuam sendo os do PC.

| Arquivo | O que é | Resultado |
|---|---|---|
| [fumaca-notebook-2026-11.txt](fumaca-notebook-2026-11.txt) | `make fumaca` | todas as verificações passaram |
| [e2e-notebook-2026-11.txt](e2e-notebook-2026-11.txt) | `make e2e` | 13/13 passaram; C6 com 19/19 e 31/31 |
| [caos-notebook-2026-11.txt](caos-notebook-2026-11.txt) | `make chaos` | 6/6 passaram; C4 em 5,1 s, C5 em 330 ms |
| [c3-carga-notebook-2026-11.txt](c3-carga-notebook-2026-11.txt) | `make load`, com amostras do disco a cada 5 s | C3 **não passou**: p99 de 3,4 s (6,9 s na primeira rodada), com 0 erros. Depois de ~66 GB gravados, o disco perdeu velocidade de escrita e o SPI ficou três vezes mais lento. A análise está no cabeçalho do arquivo e em [limites conhecidos](../arquitetura/fluxos-e-falhas.md#limites-conhecidos) |

## Duas máquinas: PC e notebook, 09/12/2026

Medição exploratória, fora dos critérios: o sistema dividido entre o PC e o notebook, pelo Wi-Fi e pela internet (Tailscale). A 300 Pix/s, todos os cenários terminaram com 0 erros e o auditor OK; a mediana quase não muda, e a cauda cresce quando o banco Coruja sai do PC. Inclui uma partição de rede real, não planejada, de 23 min. Método, números e ressalvas em [distribuido/README.md](distribuido/README.md).

## Histórico de outubro de 2026 (protótipo)

| Arquivo | O que é | Data | Resultado | Vale hoje |
|---|---|---|---|---|
| [c3-carga-tentativa-1.txt](c3-carga-tentativa-1.txt) | k6, 300 pagamentos/s por 10 min, **antes** das correções de desempenho (e com uma atualização do Steam disputando o disco) | 09/10/2026 | C3 **falhou**: p99 fim a fim de 27,4 s. O diagnóstico está no [ADR-0009](../adr/0009-transactional-outbox-e-inbox.md) (revisão de 2026-10-09) e no [ADR-0010](../adr/0010-particionamento-das-reservas-do-spi.md) | não; é a história das correções |
| [c3-carga-tentativa-2.txt](c3-carga-tentativa-2.txt) | O mesmo teste **depois** de tirar o `pg_notify` da outbox e particionar as reservas do SPI | 09/10/2026 | C3 passou: p99 fim a fim de 0,234 s, 180.001/180.001 aceitos, 0 erros | não; substituído por `c3-carga-2026-11.txt` |
| [caos.txt](caos.txt) | `go test -tags chaos`, numa versão anterior às correções de desempenho (cargas de 15 a 40 pagamentos/s) | 09/10/2026 | 6/6 passaram; C4 em 9,8 s, C5 em 317 ms | não; substituído por `caos-2026-11.txt` |
| [e2e.txt](e2e.txt) | `go test -tags e2e` na versão de outubro | 09/10/2026 | todos passaram: C2 (12.000 reenvios, 0 duplicatas), C6 (100% recusadas), auditor OK | não; substituído por `e2e-2026-11.txt` |
| `rampa-A-*` (k6, degraus, evidências, auditor) | Rampa de carga no cluster `urubu-k8s`, autoscaling desligado | 10/10/2026 | sustenta ~500 Pix/s com p99 fim a fim ≤ 0,2 s; satura em 1.000/s. Auditor 7/7 OK | sim (não refeita); leitura em [autoscaling.md](../arquitetura/autoscaling.md) |
| `rampa-B2-*` e [rodada-B-spi8/](rodada-B-spi8/) | A mesma rampa com HPA e KEDA ligados (SPI até 3 e até 8 réplicas) | 10/10/2026 | criação a ~1.000 Pix/s; p99 fim a fim ≤ 2 s só até ~500/s em regime; o teto é o disco do host. Auditor 7/7 OK | sim (não refeita); leitura em [autoscaling.md](../arquitetura/autoscaling.md) |
| `autoscaling-host*.csv`, `autoscaling-nos*.csv`, `distribuicao-*.csv` | CPU, memória e disco do host e CPU e memória dos nós durante as rampas; séries da rampa sem e com a correção do cliente HTTP que distribui conexões entre réplicas | 09 e 10/10/2026 | sustentam as conclusões do [autoscaling.md](../arquitetura/autoscaling.md) | sim |
| [autoscaling-ensaio-1/](autoscaling-ensaio-1/LEIA-ME.md), [autoscaling-ensaio-2/](autoscaling-ensaio-2/) e [auditoria-pos-ensaios.txt](auditoria-pos-ensaios.txt) | Primeiros ensaios de autoscaling, interrompidos de propósito, e a auditoria depois deles | 09 e 10/10/2026 | ver o [LEIA-ME](autoscaling-ensaio-1/LEIA-ME.md) | não; ensaios preliminares |

**C3, outubro e novembro.** A mediana fim a fim é a mesma nas duas medições (211 ms na amostra do cliente), e o p90 também (213 e 214 ms). O que cresceu foi a cauda: o p99 no servidor foi de 0,234 s para 0,954 s, o p99 da criação de 45,7 ms para 96,3 ms, e o k6 descartou 86 iterações (nenhuma em outubro). Entre as duas rodadas mudaram o Compose (redes segmentadas e containers endurecidos, vindos do P02) e o ambiente: em novembro, oito containers de outros projetos estavam no ar no mesmo Docker. A causa da cauda maior não foi isolada. As duas medições passam no C3 com folga (meta: 2 s), e vale a de novembro.

Os resultados do C7 de outubro estão no [canary.md](../arquitetura/canary.md), ao lado dos de novembro.
