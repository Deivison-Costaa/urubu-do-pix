# ADR-0001: SAGA orquestrada pelo SPI, com Transactional Outbox e Inbox

- **Status:** Aceito
- **Data:** 2026-11-04
- **Responsável:** Deivison Costa

## Contexto

Um pagamento altera três bancos de dados independentes: o do PSP pagador (débito do cliente), o do SPI (contas de reserva) e o do PSP recebedor (crédito do cliente). Instituições diferentes não compartilham transação, e o critério C1 exige que a soma dos saldos seja a mesma antes e depois de qualquer cenário, inclusive com quedas e mensagens duplicadas. O C4 exige que, depois de uma partição de rede, todo pagamento afetado termine em estado final em até 30 s.

Três problemas precisam ser resolvidos juntos:

1. **Atomicidade entre serviços:** sem 2PC, alguém precisa conduzir as etapas e decidir quando desfazer.
2. **Dual write:** gravar o débito e publicar a mensagem são duas operações; se o processo cair entre elas, uma acontece sem a outra.
3. **Reentrega:** o broker entrega pelo menos uma vez (ADR-0002), então cada etapa pode ser executada duas vezes.

## Decisão

**SAGA orquestrada pelo SPI.** O SPI mantém a máquina de estados de cada ordem (`RECEBIDA → LIQUIDADA → CONFIRMADA`, ou `RECEBIDA → REJEITADA`). É também o papel que o SPI tem no Pix real: o liquidante central decide se o pagamento aconteceu.

Etapas (ver o diagrama de sequência em [c4-containers.md](../arquitetura/c4-containers.md)):

1. O PSP pagador, numa transação local, debita o cliente, grava o pagamento `PENDENTE` e grava a ordem no Outbox.
2. O SPI registra a ordem como `RECEBIDA` e pede o aceite ao PSP recebedor.
3. O recebedor valida a conta de destino e responde `ACEITA` ou `REJEITADA`.
4. Com o aceite, o SPI debita a reserva do pagador e credita a do recebedor **numa única transação ACID** no seu banco. A ordem passa a `LIQUIDADA`.
5. O SPI notifica os dois PSPs. O recebedor credita o cliente e o pagador marca o pagamento como `LIQUIDADO`.

**Compensação:** se o recebedor rejeitar ou não responder dentro do prazo, o SPI marca a ordem como `REJEITADA` e o pagador estorna o cliente com um lançamento `ESTORNO`. O recebedor só credita após a notificação de liquidação, então um aceite atrasado nunca gera crédito sem lastro.

**Transactional Outbox:** toda mensagem que sai de um serviço é gravada na tabela `outbox` na mesma transação da mudança de estado. Um relay lê as linhas com `publicada_em IS NULL` e publica no Redpanda. Se o processo cair, o relay republica depois: a mensagem pode duplicar, mas nunca se perde.

**Inbox idempotente:** cada consumidor grava o id da mensagem em `mensagens_processadas` na mesma transação do efeito. As restrições `UNIQUE (end_to_end_id, tipo)` nos lançamentos são a segunda barreira contra débito ou crédito em dobro.

## Alternativas consideradas

- **Two-Phase Commit (XA):** atômico, mas bloqueia recursos enquanto o coordenador decide e trava tudo se o coordenador cair. Não existe entre instituições financeiras reais.
- **SAGA coreografada** (cada serviço reage aos eventos dos outros): menos acoplamento central, mas o estado de um pagamento fica espalhado e o prazo de aceite não tem um dono. Com um liquidante central no domínio, a orquestração é o modelo natural.
- **Publicar direto no broker depois do commit:** simples, mas perde mensagens quando o processo cai entre o commit e a publicação (o problema do dual write).
- **CDC (Debezium) no lugar do relay:** elimina o polling, mas adiciona Kafka Connect e um container pesado. Pode substituir o relay mais tarde sem mudar o esquema do Outbox.

## Consequências

- **Positivas:** a soma das reservas só muda dentro de uma transação ACID do SPI; queda de qualquer serviço atrasa o pagamento, mas não cria nem destrói dinheiro; o estado de cada pagamento pode ser consultado num só lugar.
- **Negativas:** consistência eventual entre os bancos, porque por alguns segundos o pagador já debitou e o recebedor ainda não creditou; o SPI vira ponto central (mitigado por ser sem estado em memória e poder ter réplicas que concorrem pela mesma ordem com `SELECT ... FOR UPDATE`); o relay do Outbox acrescenta latência de polling.
- **Obrigatório:** todo consumidor precisa ser idempotente; nenhuma mensagem pode ser publicada fora do Outbox.

## Validação

- C1: o auditor compara a soma dos saldos antes e depois de cada cenário (ADR-0005).
- C2: 10.000 reenvios do mesmo EndToEndId geram exatamente uma liquidação.
- C4: com o Toxiproxy cortando a rede SPI↔PSP sob carga, todas as ordens chegam a `CONFIRMADA` ou `REJEITADA` em até 30 s após a reconexão.

## Revisão no Projeto 03 (2026-12)

**O que mudou.** A decisão continua: SAGA orquestrada pelo SPI, sem 2PC, com outbox e inbox em todos os serviços. A implementação veio do protótipo de outubro ([ADR-0006](0006-mudanca-de-rumo-prototipo.md)), e com ela mudaram a ordem das etapas e os nomes:

- **Bloqueio (hold) antes do aceite.** Ao receber a `PaymentOrder`, o SPI bloqueia o valor na reserva do PSP pagador e grava a transferência como `AWAITING_ACCEPT`, com prazo de 10 s (`SPI_ACCEPT_TIMEOUT`), na mesma transação; só então manda o `CreditRequest` ao recebedor. Com o aceite, liquida (`SETTLED`): o valor bloqueado vai para a reserva do recebedor. Com a recusa ou o prazo vencido, devolve o bloqueio à reserva do pagador (`REJECTED`). Nos dois casos avisa os dois PSPs (`SettlementNotice`). No P02 a reserva só era debitada depois do aceite. Bloquear antes faz do aceite uma mudança local no SPI, que não pode falhar por falta de saldo, e a soma "reservas + valor bloqueado" fica igual ao total inicial a todo instante, o que o auditor confere também durante a carga (`spi_conservation`, [ADR-0005](0005-auditor-de-invariantes.md)).
- **Prazo pelo relógio do banco.** Uma varredura do SPI, a cada 1 s, rejeita por `TIMEOUT` as transferências vencidas. O prazo é gravado e comparado no próprio banco do SPI, então a diferença de relógio entre containers não importa. O recebedor que volta depois do prazo vê o pedido vencido e o recusa.
- **Estados com os nomes do código:** transferência no SPI `AWAITING_ACCEPT → SETTLED | REJECTED`; pagamento de saída no PSP `PENDING → COMPLETED | REFUNDED` (ou `REJECTED`, antes do débito); pagamento de entrada `ACCEPTED → COMPLETED | REJECTED`. O recebedor só credita o cliente com o aviso `SETTLED`. Os diagramas estão em [c4-componentes-spi.md](../arquitetura/c4-componentes-spi.md) e [c4-componentes-psp.md](../arquitetura/c4-componentes-psp.md), e as sequências com cada transação local em [fluxos-e-falhas.md](../arquitetura/fluxos-e-falhas.md#fluxos-do-pagamento).
- **Reservas em shards:** a reserva de cada PSP é dividida em 16 shards, para o hold e a liquidação não disputarem uma linha só, com ordem de locks fixa (transferência primeiro, depois os shards) ([ADR-0010](0010-particionamento-das-reservas-do-spi.md)).
- **Outbox e inbox:** a tabela `outbox`, lida por um relay com polling adaptativo e sem `LISTEN/NOTIFY`, e a tabela `inbox`, com o id da mensagem gravado na mesma transação do efeito, estão no [ADR-0009](0009-transactional-outbox-e-inbox.md). Os nomes `mensagens_processadas` e `publicada_em` do texto acima não existem no código.
- **Transferência interna:** pagador e recebedor no mesmo PSP não passam pelo SPI; o pagamento é uma transação local e já nasce `COMPLETED`.

**Por quê.** O protótipo já tinha a SAGA completa, testada sob carga e sob falhas, com o auditor como juiz. O hold resolve um caso que o desenho do P02 deixava aberto: um aceite que chega quando a reserva já não cobre o valor.

**Números medidos** em 30/11/2026 ([e2e](../resultados/e2e-2026-11.txt), [caos](../resultados/caos-2026-11.txt), [C3](../resultados/c3-carga-2026-11.txt)):

- C1: todos os cenários e2e e de caos terminaram com as sete invariantes do auditor OK e a soma dos saldos dos clientes igual ao total inicial do SPI (150.000.000 centavos), inclusive com o SPI, o PSP recebedor e o banco do pagador derrubados sob carga.
- C4: com o `psp-b` fora da rede `nucleo` por 20 s sob 40 pagamentos/s, os 1.095 pagamentos afetados chegaram a estado final 3,6 s depois da reconexão (meta: 30 s): 961 `COMPLETED` e 134 `REFUNDED`, devolvidos pelo prazo.
- C3: a 300 pagamentos/s por 10 min, 179.885 pagamentos aceitos, 0 erros e p99 fim a fim de 0,954 s no servidor (meta: 2 s); a criação do pagamento respondeu com p99 de 96 ms.
