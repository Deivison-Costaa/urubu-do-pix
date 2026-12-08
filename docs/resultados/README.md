# Evidências das medições

Saídas reais dos testes que sustentam a tabela "Resultados medidos" do [README](../../README.md). Cada arquivo de 30/11/2026 traz no topo o commit, a data, o comando e a máquina.

- **Máquina de referência:** AMD Ryzen 9 9900X, 32 GB de RAM, SSD NVMe, Windows 11 Pro com Docker Desktop 29.1.3 (WSL2, VM com 24 CPUs e 15,2 GiB) e Docker Compose 2.40.3. É o mesmo PC das medições de outubro.
- **Valem hoje** as medições de 30/11/2026, feitas no commit `9bd1ded` da branch `p03/alvo`, com o Compose segmentado e endurecido.
- **Outubro de 2026** fica como histórico: o e2e e o caos do protótipo, numa versão anterior às correções de desempenho.

Para reproduzir: `make up`, depois `make fumaca`, `make e2e` e `make chaos`.

## Medições de 30/11/2026 (valem hoje)

| Arquivo | O que é | Data | Resultado | Vale hoje |
|---|---|---|---|---|
| [fumaca-2026-11.txt](fumaca-2026-11.txt) | `make fumaca`: borda, admin do Envoy, segmentação de rede, endurecimento, tópicos e auditor | 30/11/2026 | todas as verificações passaram | sim |
| [e2e-2026-11.txt](e2e-2026-11.txt) | `make e2e`: C1, C2 e C6, mais os fluxos de pagamento | 30/11/2026 | 13/13 passaram. C2: 12.000 reenvios, 0 liquidações em dobro, 0 na DLQ. C6: 19/19 chamadas inválidas recusadas na borda, 31/31 no mTLS, varredura de chaves bloqueada na 6ª tentativa. Auditor OK | sim |
| [caos-2026-11.txt](caos-2026-11.txt) | `make chaos`: partição do PSP recebedor, antifraude fora, hedging, quedas do SPI, do PSP recebedor e do banco do pagador | 30/11/2026 | 6/6 passaram. C4: 1.095 pagamentos afetados em estado final 3,6 s depois da reconexão. C5: disjuntor aberto em 316 ms. Auditor OK ao fim de cada cenário | sim |

## Segundo hardware: notebook, 30/11/2026

Notebook com Intel Core i7-13650HX, 15 GB de RAM e SSD NVMe de 512 GB com btrfs, no Fedora. Mostra que o ambiente sobe e a demonstração roda fora do PC de referência: `make up` em 54 s e subida sem internet (imagens já baixadas) em 53 s. Em 01/12/2026, a árvore final (commit `1926db7` da branch `p03/alvo`) foi conferida de novo no notebook. O `make up` levou 51 s. O teste de fumaça, os três roteiros da demonstração e o `make audit` passaram sem falha, e a subida sem internet levou 50 s, com o teste de fumaça passando outra vez. Os números oficiais continuam sendo os do PC.

| Arquivo | O que é | Resultado |
|---|---|---|
| [fumaca-notebook-2026-11.txt](fumaca-notebook-2026-11.txt) | `make fumaca` | todas as verificações passaram |
| [e2e-notebook-2026-11.txt](e2e-notebook-2026-11.txt) | `make e2e` | 13/13 passaram; C6 com 19/19 e 31/31 |
| [caos-notebook-2026-11.txt](caos-notebook-2026-11.txt) | `make chaos` | 6/6 passaram; C4 em 5,1 s, C5 em 330 ms |

## Histórico de outubro de 2026 (protótipo)

| Arquivo | O que é | Data | Resultado | Vale hoje |
|---|---|---|---|---|
| [caos.txt](caos.txt) | `go test -tags chaos`, numa versão anterior às correções de desempenho (cargas de 15 a 40 pagamentos/s) | 09/10/2026 | 6/6 passaram; C4 em 9,8 s, C5 em 317 ms | não; substituído por `caos-2026-11.txt` |
| [e2e.txt](e2e.txt) | `go test -tags e2e` na versão de outubro | 09/10/2026 | todos passaram: C2 (12.000 reenvios, 0 duplicatas), C6 (100% recusadas), auditor OK | não; substituído por `e2e-2026-11.txt` |
