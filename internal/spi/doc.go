// Package spi implementa o SPI (Sistema de Pagamentos Instantâneos) do Urubu
// do Pix: o liquidante central que orquestra a SAGA do pagamento e move o
// dinheiro entre as contas de reserva dos bancos.
//
// # A SAGA
//
// O pagamento atravessa três serviços, cada um com o seu banco, então não há
// transação distribuída. Em vez disso, cada passo é uma transação local que
// grava o novo estado E a mensagem do próximo passo na outbox (padrão
// Transactional Outbox), e cada passo tem uma ação de compensação:
//
//	PSP pagador  debita o cliente         -> PaymentOrder    (pix.orders)
//	SPI          bloqueia a reserva (HOLD) -> CreditRequest   (pix.psp.<recebedor>)
//	PSP recebedor aceita ou recusa        -> CreditResponse  (pix.responses)
//	SPI          liquida (SETTLE)          -> SettlementNotice (pagador e recebedor)
//	             ou devolve o HOLD (RELEASE)
//
// O SPI é o orquestrador: só ele decide o desfecho de uma transferência.
//
//	(nova) --hold ok-------> AWAITING_ACCEPT --aceite-----------> SETTLED
//	   |                           |
//	   |                           +--recusa ou prazo vencido--> REJECTED (RELEASE)
//	   +--ordem inválida / reserva insuficiente-----------------> REJECTED (sem hold)
//
// # Invariante de conservação
//
// A todo instante, dentro do SPI:
//
//	Σ reservas + Σ valores das transferências AWAITING_ACCEPT = initial_total_cents
//
// O dinheiro só muda de lugar: sai da reserva do pagador para o "bolso" da
// transferência (HOLD), e dali vai para a reserva do recebedor (SETTLE) ou
// volta para a do pagador (RELEASE). Cada uma dessas mudanças acontece na mesma
// transação que muda o status da transferência, então nenhum observador (nem o
// snapshot REPEATABLE READ do auditor) enxerga o dinheiro "no meio do caminho".
//
// # Por que não há liquidação duplicada
//
// Três barreiras, da mais externa à mais interna:
//
//  1. Inbox: o message_id de cada mensagem é gravado na mesma transação do
//     handler; reentrega da mesma mensagem não faz nada.
//  2. Chave primária de transfers: uma PaymentOrder com outro message_id mas o
//     mesmo EndToEndID cai em ON CONFLICT DO NOTHING (conta como duplicata).
//  3. Guarda de estado sob lock de linha: SETTLE e RELEASE só acontecem a
//     partir de AWAITING_ACCEPT, com a linha da transferência travada
//     (SELECT ... FOR UPDATE), e o índice UNIQUE (end_to_end_id, kind) do
//     razão faria qualquer segundo lançamento falhar em vez de ser gravado.
//
// # Reservas particionadas (hot-account sharding)
//
// Cada participante tem UMA conta de reserva lógica, mas ela é guardada em
// ReserveShards (16) linhas de reserve_shards, e o saldo é a soma delas. Com uma
// linha só, todo HOLD/SETTLE/RELEASE de um participante disputava o mesmo lock
// de linha, segurado até o COMMIT (fsync do WAL incluso): uma transação por vez
// por participante, o gargalo do sistema. Com 16 linhas, transações diferentes
// quase nunca caem no mesmo shard e andam em paralelo.
//
//   - HOLD: tenta o shard hash(EndToEndID) % 16 e, sem saldo, os seguintes em
//     sequência circular. Se nenhum shard sozinho cobre o valor mas a soma
//     cobre, o caminho lento trava todos os shards do participante e junta o
//     valor de vários. Só recusa com INSUFFICIENT_RESERVE se a soma não cobre.
//   - SETTLE e RELEASE: creditam o shard hash(EndToEndID) % 16 (o dinheiro é
//     fungível entre shards; o RELEASE cai no shard de onde o HOLD saiu).
//   - Auditoria, snapshot e gauges: a reserva de um participante é Σ dos seus
//     shards, lida num instante só.
//
// O invariante de conservação continua exato e fechado dentro de cada
// transação: o que um HOLD tira dos shards é o que fica no lançamento HOLD e
// no valor da transferência AWAITING_ACCEPT.
//
// # Ordem de locks
//
// Para não haver deadlock, toda transação trava primeiro a linha da
// transferência e só depois os shards de reserva. Ordene todos os shards por
// (ispb, shard): quem segura mais de um (HOLD do caminho lento, varredura de
// prazo) os adquire sempre em ordem crescente; quem segura um só (HOLD do
// caminho rápido, SETTLE, RELEASE) não espera por mais nenhum depois dele. Assim
// o grafo de espera só tem arestas de um shard menor para um maior e não pode
// formar ciclo. A reserva é sempre o último passo antes do commit, para segurar
// o lock o mínimo possível. A prova completa está em reserve.go.
package spi
