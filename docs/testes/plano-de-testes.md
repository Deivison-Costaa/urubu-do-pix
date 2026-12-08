# Plano de testes

Cada critério de sucesso da proposta tem um teste automático que o valida. Os testes de carga e de caos rodam numa máquina de referência, descrita no README junto com os resultados. Todo cenário termina chamando o auditor de invariantes ([ADR-0005](../adr/0005-auditor-de-invariantes.md)).

Este é o plano do P02. No Projeto 03, a coluna "Estado" e as colunas de resultado mostram o que foi feito e medido em 30/11/2026 ([evidências](../resultados/README.md)). Onde o teste implementado difere do cenário planejado, a diferença está escrita no resultado.

## Níveis de teste

| Nível | Ferramenta | O que cobre | Onde roda | Estado |
|---|---|---|---|---|
| Unitário | `go test` (tabelas, `-race`) | Domínio (valor, EndToEndId, chave Pix), sondas de saúde, servidor, configuração | CI, em todo push e PR | **Feito**: 18 pacotes com testes, cobertura só dos unitários entre 23% e 100% (SPI, PSP e outbox ficam baixos porque a lógica deles é testada na integração) |
| Lint e SAST | golangci-lint (gosec) | Erros comuns, falhas de segurança no código | CI | **Feito** |
| SCA e imagem | govulncheck, Trivy | CVEs em dependências e imagens | CI | **Feito** |
| Fumaça | `scripts/fumaca.sh` | Ambiente sobe inteiro; gateway, rate limit, segmentação de rede, tópicos, invariante nos dados iniciais | CI e local | **Feito** |
| Integração | Testcontainers for Go | Repositórios SQL, Outbox, Inbox e consumidores contra Postgres e Redpanda reais | CI | **Feito** (`make test-integration`; PostgreSQL, Redis e Redpanda reais) |
| Contrato | testes de esquema das mensagens | Produtores e consumidores concordam no formato dos eventos | CI | **Feito em parte**: `pkg/contracts` testa o envelope e o EndToEndId; os consumidores recusam como erro permanente a mensagem que não entendem (testes de integração do SPI e do PSP) |
| Carga | k6 + Prometheus | Latência p99 e vazão (C3) | máquina de referência | **Feito** (`make load`) |
| Resiliência | Toxiproxy, `docker kill/start`, desconexão de rede | Partição de rede, queda de serviço, antifraude fora e lento (C4, C5) | máquina de referência | **Feito** (`make chaos`) |
| Segurança negativa | testes Go (`tests/e2e`) | Sem token, token adulterado, `alg=none`, banco trocado, certificado estranho, CN sem permissão, varredura de chaves (C6) | CI | **Feito** (`make e2e`) |
| Deployment | Argo Rollouts | Canary com rollback automático (C7) | kind | **Feito** (`go test -tags canary`) |

## Matriz critério → teste

| # | Critério | Cenário | Medida | Aprovação | Resultado (30/11/2026) | Evidência |
|---|---|---|---|---|---|---|
| C1 | Conservação | Todos os cenários abaixo, inclusive os de caos | Auditor: invariantes 1 a 3 | soma idêntica antes e depois | ✅ Todos os cenários e2e e de caos e o C3 terminaram com as sete invariantes OK e a soma dos saldos igual ao total inicial (150.000.000 centavos) | [e2e](../resultados/e2e-2026-11.txt), [caos](../resultados/caos-2026-11.txt), [auditoria](../resultados/auditoria-2026-11.txt) |
| C2 | Idempotência | Reenviar 10.000 vezes a mesma ordem (mesmo EndToEndId) direto no tópico e pela API | Contagem de liquidações no SPI e de lançamentos nos PSPs | exatamente 1 de cada | ✅ 12.000 reenvios direto no tópico (10.000 e mais 2.000 em corrida com o original): uma liquidação, nenhuma na DLQ. Pela API, a mesma chave de idempotência devolve o mesmo pagamento | [e2e](../resultados/e2e-2026-11.txt) |
| C3 | Desempenho | k6 com 300 pagamentos/s por 10 min, chaves distribuídas entre os dois bancos | `http_duracao_segundos` e tempo até `LIQUIDADO` | p99 fim a fim ≤ 2 s | ✅ p99 fim a fim de 0,954 s, 179.885 aceitos, 0 erros, com três bancos | [C3](../resultados/c3-carga-2026-11.txt) |
| C4 | Resiliência | Toxiproxy corta SPI↔PSP Beta por 60 s sob 100 pagamentos/s e depois restaura | Tempo até toda ordem afetada ficar em estado final | 100% finais em ≤ 30 s após reconectar | ✅ 1.095 afetados finais 3,6 s depois de reconectar. Implementado com o `psp-b` fora da rede `nucleo` por 20 s sob 40 pagamentos/s, não com o Toxiproxy por 60 s sob 100/s | [caos](../resultados/caos-2026-11.txt) |
| C5 | Degradação | Derrubar o antifraude sob carga | Estado do circuit breaker; aprovações abaixo do limite configurado | breaker aberto em ≤ 5 s; pagamentos pequenos seguem | ✅ Disjuntor aberto em 316 ms; R$ 500 aprovado em contingência (`fraud_fallback`), R$ 2.000 recusado | [caos](../resultados/caos-2026-11.txt) |
| C6 | Segurança | Requisições sem JWT, com JWT expirado ou de outro emissor; serviço sem certificado; rajada de consultas de chave | Códigos de resposta | 100% recusadas; varredura recebe 429 | ✅ 19/19 chamadas inválidas recusadas na borda, 31/31 no mTLS; varredura recebe 429 na 6ª tentativa | [e2e](../resultados/e2e-2026-11.txt) |
| C7 | Deployment | Publicar versão do antifraude com 5% de erro induzido | Análise do Argo Rollouts | rollback automático, sem intervenção | ✅ Versão ruim abortada em 41,3 s, sem intervenção; versão boa promovida em 2 min 04 s | [canary](../resultados/canary-2026-11.txt), [canary.md](../arquitetura/canary.md) |

## Cenários extras de caos (P03)

- Matar o SPI no meio de uma liquidação e reiniciar: nenhuma ordem liquidada em dobro. **Feito** (`TestSPICrash`: 1.200 pagamentos, todos `COMPLETED`).
- Matar o relay do Outbox de um PSP: as mensagens saem quando ele voltar, nenhuma se perde. **Feito** pela queda do processo, porque o relay roda dentro do PSP (`TestPayeePSPCrash`, `TestPayerDatabaseRestart`).
- Mensagem envenenada (hoje em `pix.orders`): vai para a DLQ e não trava as próximas. **Feito** nos testes de integração (`TestProcessRecordPermanentErrorGoesToDLQ`, `TestUnstorableOrderIsPermanentAndLeavesNoTrace`, `TestHandleRejectsUnprocessableMessagesAsPermanent`).
- Pausar o Redpanda por 30 s: pagamentos ficam `PENDING` e terminam depois. **Não implementado**; a queda do broker é um [limite conhecido](../arquitetura/fluxos-e-falhas.md#limites-conhecidos).

## Como rodar

```bash
make test              # unitários (go test -race)
make test-integration  # integração (Testcontainers; precisa de Docker)
cp .env.example .env
make up                # ambiente (docker compose up --build --wait)
make fumaca            # fumaça
make e2e               # C1, C2, C6
make chaos             # C4, C5 e quedas
make load              # C3 (300/s por 10 min)
make audit             # auditor
```

O canary (C7) roda no kind: [canary.md](../arquitetura/canary.md).
