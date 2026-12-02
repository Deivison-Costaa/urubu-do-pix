package outbox

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
)

// Valores padrão do RelayConfig.
const (
	DefaultBatchSize    = 500
	DefaultPollInterval = 10 * time.Millisecond
	DefaultRetention    = time.Hour
)

// Parâmetros internos do relay (fixos em produção; os testes os encurtam).
const (
	deleteBatchSize   = 1000
	minPublishBackoff = 50 * time.Millisecond
	maxPublishBackoff = 2 * time.Second
)

// Producer é o que o relay precisa do cliente Kafka. *messaging.Producer satisfaz.
// ProduceSync só retorna nil depois de o broker confirmar todos os registros,
// e os registros do mesmo tópico/chave devem manter a ordem recebida.
type Producer interface {
	ProduceSync(ctx context.Context, recs ...messaging.Record) error
}

// RelayConfig configura o Relay. Campos zerados recebem o padrão indicado.
type RelayConfig struct {
	Service      string        // rótulo "service" das métricas
	BatchSize    int           // mensagens por lote (padrão 500)
	PollInterval time.Duration // espera depois de um lote vazio, antes de consultar de novo (padrão 10ms)
	Retention    time.Duration // apaga publicadas há mais que isso (padrão 1h; negativo desliga a limpeza)
	Logger       *slog.Logger  // padrão slog.Default()
	Registerer   prometheus.Registerer
}

// Relay lê a outbox e publica as mensagens no Kafka (ver a documentação do
// pacote). Pode haver várias réplicas por banco/serviço: um advisory lock de
// transação por lote garante que só uma publica por vez, preservando a ordem.
type Relay struct {
	pool     *pgxpool.Pool
	producer Producer
	cfg      RelayConfig
	log      *slog.Logger
	metrics  *relayMetrics

	pendingInterval time.Duration // frequência da métrica outbox_pending
	cleanupInterval time.Duration // frequência da limpeza por retenção
}

// NewRelay cria o relay. Não toca no banco nem no Kafka até Run.
func NewRelay(pool *pgxpool.Pool, producer Producer, cfg RelayConfig) *Relay {
	if cfg.Service == "" {
		cfg.Service = "unknown"
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultBatchSize
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.Retention == 0 {
		cfg.Retention = DefaultRetention
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Registerer == nil {
		cfg.Registerer = prometheus.DefaultRegisterer
	}
	logger := cfg.Logger.With("component", "outbox-relay", "service", cfg.Service)
	return &Relay{
		pool:            pool,
		producer:        producer,
		cfg:             cfg,
		log:             logger,
		metrics:         newRelayMetrics(cfg.Registerer, cfg.Service, logger),
		pendingInterval: time.Second,
		cleanupInterval: 30 * time.Second,
	}
}

// Run publica a outbox até ctx ser cancelado e então retorna nil. Falhas do
// banco ou do Kafka não encerram o relay: ele registra o erro, espera (backoff
// de até 2s) e tenta de novo, sem nunca marcar como publicado o que o broker
// não confirmou.
func (r *Relay) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	defer wg.Wait() // roda depois do cancel() explícito abaixo: espera as rotinas auxiliares saírem

	wg.Go(func() { r.pendingLoop(ctx) })
	if r.cfg.Retention > 0 {
		wg.Go(func() { r.cleanupLoop(ctx) })
	}

	r.publishLoop(ctx)
	cancel()
	return nil
}

// publishLoop é o laço principal, um polling adaptativo: depois de um lote não
// vazio consulta de novo na hora (provavelmente já há mais, e quem enfileira
// não espera por nós); com a fila vazia dorme PollInterval. O custo da espera
// ociosa é só a consulta barata de hasPending, sem transação.
func (r *Relay) publishLoop(ctx context.Context) {
	backoff := time.Duration(0)
	for ctx.Err() == nil {
		n, err := r.publishBatch(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			backoff = nextBackoff(backoff, minPublishBackoff, maxPublishBackoff)
			r.log.Error("publish outbox batch failed", "error", err, "retry_in", backoff.String())
			if !sleep(ctx, backoff) {
				return
			}
			continue
		}
		backoff = 0
		if n > 0 {
			continue
		}
		if !sleep(ctx, r.cfg.PollInterval) {
			return
		}
	}
}

// hasPendingSQL é a sondagem da fila ociosa: uma consulta só, sem abrir
// transação, que o planejador resolve com uma única visita ao índice parcial
// outbox_unpublished_idx (o predicado é o mesmo do índice).
const hasPendingSQL = `SELECT EXISTS (SELECT 1 FROM outbox WHERE published_at IS NULL)`

// hasPending diz se há alguma mensagem não publicada. É só uma dica: outra
// instância ou uma transação ainda aberta podem fazer o lote seguinte vir
// vazio, o que é inofensivo (o relay dorme PollInterval e tenta de novo).
func (r *Relay) hasPending(ctx context.Context) (bool, error) {
	var exists bool
	if err := r.pool.QueryRow(ctx, hasPendingSQL).Scan(&exists); err != nil {
		return false, fmt.Errorf("probe outbox for pending records: %w", err)
	}
	return exists, nil
}

// batchLockKey é a chave do advisory lock que dá exclusão mútua por lote entre
// as réplicas do relay. Uma chave por banco basta: cada serviço tem o seu.
const batchLockKey = "urubu.outbox.relay"

// tryBatchLockSQL tenta o lock sem esperar. O lock é de transação: é solto
// sozinho no COMMIT/ROLLBACK ou se a conexão cair.
const tryBatchLockSQL = `SELECT pg_try_advisory_xact_lock(hashtext($1))`

const selectBatchSQL = `
SELECT id, topic, key, value, headers
FROM outbox
WHERE published_at IS NULL
ORDER BY id
LIMIT $1
FOR UPDATE SKIP LOCKED`

// markPublishedSQL usa clock_timestamp() (e não now(), que vale o início da
// transação) para que published_at e a latência reflitam o momento real, e
// calcula a latência com o relógio do próprio banco, imune a diferença de
// relógio entre o contêiner do banco e o do serviço.
const markPublishedSQL = `
UPDATE outbox
SET published_at = clock_timestamp()
WHERE id = ANY($1)
RETURNING EXTRACT(EPOCH FROM (clock_timestamp() - created_at))::float8`

// publishBatch publica um lote numa única transação e devolve quantas
// mensagens publicou. A transação segura o lock das linhas (SKIP LOCKED) até
// o broker confirmar; se qualquer passo falhar, o rollback devolve tudo à fila.
//
// Com a fila vazia (o caso comum do polling) devolve 0 depois de uma única
// consulta, sem abrir transação. Com a fila cheia, a primeira coisa na
// transação é o advisory lock do lote; sem ele devolve 0 (outra réplica
// publica).
func (r *Relay) publishBatch(ctx context.Context) (int, error) {
	if pending, err := r.hasPending(ctx); err != nil {
		return 0, err
	} else if !pending {
		return 0, nil
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin outbox batch: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			rollbackQuietly(ctx, tx)
		}
	}()

	// Exclusão mútua por lote: se outra réplica está publicando, desiste (o
	// rollback é feito pelo defer) e deixa o laço esperar PollInterval.
	var locked bool
	if err := tx.QueryRow(ctx, tryBatchLockSQL, batchLockKey).Scan(&locked); err != nil {
		return 0, fmt.Errorf("try outbox batch lock: %w", err)
	}
	if !locked {
		r.metrics.contended.Inc()
		return 0, nil
	}

	rows, err := tx.Query(ctx, selectBatchSQL, r.cfg.BatchSize)
	if err != nil {
		return 0, fmt.Errorf("select outbox batch: %w", err)
	}
	var (
		ids  []int64
		recs []messaging.Record
	)
	for rows.Next() {
		var (
			id  int64
			rec messaging.Record
		)
		if err := rows.Scan(&id, &rec.Topic, &rec.Key, &rec.Value, &rec.Headers); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan outbox row: %w", err)
		}
		ids = append(ids, id)
		recs = append(recs, rec)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("read outbox batch: %w", err)
	}
	if len(recs) == 0 {
		return 0, nil
	}

	// Na ordem do id. Se falhar (inclusive parcialmente), nada é marcado.
	if err := r.producer.ProduceSync(ctx, recs...); err != nil {
		return 0, fmt.Errorf("produce %d outbox records: %w", len(recs), err)
	}

	lagRows, err := tx.Query(ctx, markPublishedSQL, ids)
	if err != nil {
		return 0, fmt.Errorf("mark outbox records published: %w", err)
	}
	lags, err := pgx.CollectRows(lagRows, pgx.RowTo[float64])
	if err != nil {
		return 0, fmt.Errorf("mark outbox records published: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		// As mensagens já estão no Kafka: na próxima rodada saem de novo (duplicata aceitável).
		return 0, fmt.Errorf("commit outbox batch: %w", err)
	}
	committed = true

	r.metrics.batches.Inc()
	for _, rec := range recs {
		r.metrics.published.WithLabelValues(r.metrics.service, rec.Topic).Inc()
	}
	for _, lag := range lags {
		r.metrics.lag.Observe(max(lag, 0))
	}
	return len(recs), nil
}

// ---- Métrica de pendentes e retenção ----

func (r *Relay) pendingLoop(ctx context.Context) {
	ticker := time.NewTicker(r.pendingInterval)
	defer ticker.Stop()
	failing := false
	for {
		n, err := Pending(ctx, r.pool)
		switch {
		case err == nil:
			r.metrics.pending.Set(float64(n))
			failing = false
		case ctx.Err() != nil:
			return
		case !failing:
			failing = true // loga só na primeira falha de uma sequência
			r.log.Warn("cannot update outbox_pending", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Relay) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(r.cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		deleted, err := r.deleteExpired(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			r.log.Warn("cannot delete expired outbox records", "error", err)
		case deleted > 0:
			r.log.Debug("deleted expired outbox records", "count", deleted)
		}
	}
}

const deleteExpiredSQL = `
DELETE FROM outbox
WHERE id IN (
    SELECT id FROM outbox
    WHERE published_at IS NOT NULL
      AND published_at < now() - make_interval(secs => $1)
    ORDER BY published_at
    LIMIT $2
    FOR UPDATE SKIP LOCKED
)`

// deleteExpired apaga, em lotes, as mensagens publicadas há mais que Retention
// e devolve quantas apagou.
func (r *Relay) deleteExpired(ctx context.Context) (int64, error) {
	var total int64
	for {
		tag, err := r.pool.Exec(ctx, deleteExpiredSQL, r.cfg.Retention.Seconds(), deleteBatchSize)
		if err != nil {
			return total, fmt.Errorf("delete expired outbox records: %w", err)
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < deleteBatchSize || ctx.Err() != nil {
			return total, nil
		}
	}
}

// ---- Utilitários ----

// nextBackoff dobra a espera atual, entre min e max.
func nextBackoff(cur, minD, maxD time.Duration) time.Duration {
	if cur <= 0 {
		return minD
	}
	return min(cur*2, maxD)
}

// sleep espera d ou até ctx terminar; devolve false se foi o contexto.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// rollbackQuietly desfaz tx mesmo com ctx já cancelado.
func rollbackQuietly(ctx context.Context, tx pgx.Tx) {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = tx.Rollback(rbCtx)
}
