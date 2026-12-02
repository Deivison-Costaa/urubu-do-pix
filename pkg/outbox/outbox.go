// Package outbox implementa o padrão Transactional Outbox (lado produtor) e a
// Inbox (lado consumidor), que juntos dão entrega at-least-once com efeito
// exactly-once sobre o estado do banco.
//
// Produtor: a mensagem não vai direto ao Kafka. Enqueue/EnqueueEnvelope a
// gravam na tabela outbox, na MESMA transação que muda o estado do negócio;
// se a transação desfizer, a mensagem desaparece junto. Um Relay (Run) lê a
// outbox e a publica no Kafka, marcando como publicada só depois da
// confirmação do broker. Se o processo cair entre publicar e marcar, a
// mensagem sai de novo: por isso os consumidores precisam ser idempotentes.
//
// Consumidor: MarkProcessed grava o message_id na tabela inbox dentro da
// transação do handler. Se o id já existia, a mensagem é repetida e o handler
// deve apenas retornar nil.
//
// # Por que o relay faz polling e não usa LISTEN/NOTIFY
//
// A primeira versão deste pacote chamava pg_notify('outbox') dentro da
// transação de negócio, em Enqueue, para acordar o relay por LISTEN. Funciona,
// mas custa caro em vazão de escrita, por um detalhe do PostgreSQL.
//
// No COMMIT de uma transação que emitiu NOTIFY, a função PreCommit_Notify
// (src/backend/commands/async.c) pega um lock exclusivo global do banco,
// LockSharedObject(DatabaseRelationId, ..., AccessExclusiveLock), para que as
// notificações entrem na fila em ordem de commit. Esse lock só é solto depois
// do commit terminar, o que inclui o flush (fsync) do WAL. Ele aparece em
// pg_locks como locktype "object" e, em pg_stat_activity, como sessões
// esperando em wait_event Lock:object.
//
// O efeito é que todos os commits que enfileiram uma mensagem passam a ser
// serializados, um fsync de cada vez, e o group commit (várias transações
// dividindo o mesmo fsync, que é o que sustenta a vazão de um banco
// transacional) deixa de funcionar para eles. A vazão de commits do banco
// vira, no máximo, 1/latência-do-fsync: com fsync de 2 a 3 ms, algo como 300 a
// 500 commits/s. Enquanto esperam a vez, as transações seguram conexões do
// pool; numa rajada o pool esgota e até consultas simples de outras partes do
// serviço passam a esperar por conexão. O custo é do banco inteiro, não só da
// outbox, e não aparece em teste com fsync desligado.
//
// Por isso Enqueue só faz INSERT, sem NOTIFY, e o relay descobre mensagens
// novas por polling adaptativo: depois de um lote não vazio consulta de novo
// na hora; com a fila vazia dorme PollInterval (padrão 10 ms) e então faz uma
// única consulta barata (SELECT EXISTS sobre o índice parcial das não
// publicadas, sem abrir transação). A mensagem demora no máximo PollInterval
// a mais para ser vista, em troca de commits que voltam a dividir o fsync. O
// custo da espera é de ~100 consultas por segundo por relay ocioso, cada uma
// uma única visita ao índice parcial.
//
// Medição de referência (BenchmarkCommit, em outbox_bench_integration_test.go:
// PostgreSQL 18 com fsync ligado no Docker Desktop, 32 goroutines, cada
// transação com um INSERT de negócio mais o enqueue; mediana de 6 rodadas):
// com pg_notify na transação, ~1.600 commits/s, p50 19 ms e p99 32 ms, com ~28
// das 32 sessões paradas em Lock:object; só com INSERT, ~6.500 commits/s, p50
// 4,4 ms e p99 10 ms. Os valores absolutos dependem do disco; o que se
// mantém é a ordem de grandeza da diferença.
//
// # Ordem
//
// O relay publica por ordem crescente de id e pode rodar em quantas réplicas
// forem necessárias (autoscaling). Sem coordenação, duas réplicas pegariam
// lotes diferentes com FOR UPDATE SKIP LOCKED e os publicariam em paralelo,
// invertendo a ordem das mensagens de uma mesma chave (EndToEndID).
//
// A solução é a exclusão mútua POR LOTE: cada lote roda numa transação cujo
// primeiro passo é pg_try_advisory_xact_lock(hashtext('urubu.outbox.relay')).
// Quem consegue seleciona o lote em ordem de id, publica (ProduceSync), marca
// published_at e dá COMMIT, o que libera o lock. Quem não consegue faz
// rollback e dorme PollInterval, pois outra réplica está publicando. Assim só
// um lote por vez, no banco inteiro, está em voo, e o lote N+1 só começa depois
// de o N estar confirmado no broker e no banco: a ordem por id (logo, por chave)
// vale com qualquer número de réplicas. Uma chave de lock por banco basta,
// porque cada serviço tem o seu banco.
//
// Não há líder a eleger nem failover a tratar. O lock é de transação: se uma
// réplica morrer no meio do lote, a conexão cai, a transação aborta, o lock é
// solto e as linhas voltam a ficar pendentes para a próxima réplica (o que já
// tinha ido ao Kafka sai de novo: duplicata, nunca perda). O preço é que a
// vazão de publicação não cresce com as réplicas (um lote por vez); réplicas
// adicionais dão disponibilidade, não paralelismo. Métricas:
// outbox_relay_lock_contended_total (lock com outra réplica) e
// outbox_relay_batches_total (lotes publicados por esta réplica).
//
// Mesmo com o lock, a ordem é a do id (alocado no INSERT), não a do
// COMMIT: duas transações concorrentes que enfileiram mensagens da mesma chave
// podem ser publicadas fora de ordem. No Urubu do Pix isso não ocorre porque as
// mensagens de um mesmo pagamento nascem em transações encadeadas
// (a seguinte só começa depois que a anterior foi publicada e consumida).
//
// # Esquema
//
// As tabelas ficam no banco de cada serviço. Crie-as com EnsureSchema na subida
// (depois de db.Migrate) ou execute a constante Schema numa migração.
package outbox

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
)

// schemaLockKey serializa EnsureSchema entre instâncias subindo juntas
// (0x7572756275706f62 = "urubupob" em ASCII).
const schemaLockKey int64 = 0x7572756275706f62

// Schema cria as tabelas outbox e inbox e seus índices. É idempotente.
const Schema = `
CREATE TABLE IF NOT EXISTS outbox (
    id           bigserial   PRIMARY KEY,
    topic        text        NOT NULL,
    key          text        NOT NULL,
    value        bytea       NOT NULL,
    headers      jsonb       NOT NULL DEFAULT '{}'::jsonb,
    created_at   timestamptz NOT NULL DEFAULT now(),
    published_at timestamptz
);

-- Fila do relay: só as linhas ainda não publicadas, em ordem de id.
CREATE INDEX IF NOT EXISTS outbox_unpublished_idx
    ON outbox (id) WHERE published_at IS NULL;

-- Limpeza das já publicadas (retenção).
CREATE INDEX IF NOT EXISTS outbox_published_at_idx
    ON outbox (published_at) WHERE published_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS inbox (
    consumer     text        NOT NULL,
    message_id   text        NOT NULL,
    processed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (consumer, message_id)
);
`

// EnsureSchema cria as tabelas da outbox/inbox se ainda não existirem. É seguro
// chamar a cada subida e de várias instâncias ao mesmo tempo.
func EnsureSchema(ctx context.Context, pool *pgxpool.Pool) error {
	err := db.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		// O lock evita que duas instâncias disputem o CREATE ... IF NOT EXISTS
		// (que não é atômico entre sessões) e falhem com "already exists".
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", schemaLockKey); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, Schema)
		return err
	})
	if err != nil {
		return fmt.Errorf("ensure outbox schema: %w", err)
	}
	return nil
}

// enqueueSQL só grava a linha. Não emite NOTIFY: ver "Por que o relay faz
// polling" na documentação do pacote.
const enqueueSQL = `
INSERT INTO outbox (topic, key, value, headers)
VALUES ($1, $2, $3, $4)`

// Enqueue grava rec na outbox usando a transação tx do chamador; a mensagem só
// passa a existir (e a ser publicada) se tx der COMMIT. O relay a encontra por
// polling, até PollInterval depois do COMMIT.
//
// O contexto de trace de ctx é injetado nos cabeçalhos (traceparent), a menos
// que rec.Headers já traga um. O mapa de cabeçalhos do chamador não é alterado.
func Enqueue(ctx context.Context, tx pgx.Tx, rec messaging.Record) error {
	if rec.Topic == "" {
		return errors.New("enqueue outbox record: empty topic")
	}
	value := rec.Value
	if value == nil {
		value = []byte{} // nil viraria NULL e a coluna é NOT NULL
	}
	if _, err := tx.Exec(ctx, enqueueSQL, rec.Topic, rec.Key, value, withTraceContext(ctx, rec.Headers)); err != nil {
		return fmt.Errorf("enqueue outbox record for topic %s: %w", rec.Topic, err)
	}
	return nil
}

// EnqueueEnvelope serializa env e o enfileira em topic. A chave do registro é o
// EndToEndID e os cabeçalhos "type" e "message_id" espelham o envelope.
func EnqueueEnvelope(ctx context.Context, tx pgx.Tx, topic string, env contracts.Envelope) error {
	rec, err := envelopeRecord(topic, env)
	if err != nil {
		return err
	}
	return Enqueue(ctx, tx, rec)
}

func envelopeRecord(topic string, env contracts.Envelope) (messaging.Record, error) {
	if env.EndToEndID == "" || env.MessageID == "" {
		return messaging.Record{}, fmt.Errorf("enqueue envelope: %w: missing end_to_end_id or message_id", contracts.ErrInvalidEnvelope)
	}
	value, err := env.Marshal()
	if err != nil {
		return messaging.Record{}, fmt.Errorf("marshal envelope %s: %w", env.MessageID, err)
	}
	return messaging.Record{
		Topic: topic,
		Key:   env.EndToEndID,
		Value: value,
		Headers: map[string]string{
			contracts.KafkaHeaderType:      string(env.Type),
			contracts.KafkaHeaderMessageID: env.MessageID,
		},
	}, nil
}

// traceparentHeader é o cabeçalho W3C do contexto de trace.
const traceparentHeader = "traceparent"

// withTraceContext devolve uma cópia dos cabeçalhos (nunca nil) com o contexto
// de trace de ctx injetado, se os cabeçalhos ainda não tiverem traceparent.
func withTraceContext(ctx context.Context, headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers)+2)
	hasTrace := false
	for k, v := range headers {
		out[k] = v
		if strings.EqualFold(k, traceparentHeader) && v != "" {
			hasTrace = true
		}
	}
	if !hasTrace {
		otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(out))
	}
	return out
}

// Pending conta as mensagens da outbox ainda não publicadas. Serve de métrica
// (outbox_pending) e de condição de quiescência no snapshot de auditoria.
// Aceita tanto *pgxpool.Pool quanto pgx.Tx.
func Pending(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (int64, error) {
	var n int64
	if err := q.QueryRow(ctx, "SELECT count(*) FROM outbox WHERE published_at IS NULL").Scan(&n); err != nil {
		return 0, fmt.Errorf("count pending outbox records: %w", err)
	}
	return n, nil
}

// MarkProcessed registra, dentro da transação tx do handler, que o consumidor
// consumer processou a mensagem messageID. first é true na primeira vez; false
// significa mensagem repetida, e o handler deve só retornar nil (sem repetir os
// efeitos). Como o registro vai na mesma transação do handler, ele só existe
// se o efeito de negócio também foi confirmado.
//
// Se outra transação concorrente estiver processando o mesmo messageID, a
// chamada espera o desfecho dela: se ela confirmar, devolve false; se desfizer,
// devolve true.
func MarkProcessed(ctx context.Context, tx pgx.Tx, consumer, messageID string) (first bool, err error) {
	tag, err := tx.Exec(ctx,
		"INSERT INTO inbox (consumer, message_id) VALUES ($1, $2) ON CONFLICT DO NOTHING",
		consumer, messageID)
	if err != nil {
		return false, fmt.Errorf("mark message %s processed by %s: %w", messageID, consumer, err)
	}
	return tag.RowsAffected() == 1, nil
}
