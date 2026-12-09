//go:build integration

package outbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
)

func TestMain(m *testing.M) { os.Exit(dbtest.RunMain(m)) }

// ---- Infraestrutura de teste ----

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// newPool devolve um banco novo, já com o esquema da outbox/inbox.
func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := dbtest.Pool(t)
	require.NoError(t, EnsureSchema(ctxT(t), pool))
	return pool
}

func scalar[T any](t *testing.T, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	require.NoError(t, pool.QueryRow(context.Background(), sql, args...).Scan(&v))
	return v
}

// fakeProducer é um Producer em memória. Registra tudo o que o "broker"
// confirmou, na ordem, e permite simular falhas (inclusive parciais: parte do
// lote chega ao broker e mesmo assim ProduceSync devolve erro).
type fakeProducer struct {
	mu       sync.Mutex
	recs     []messaging.Record
	calls    int
	failures int
	failAt   int  // a partir da chamada de número failAt (1-based) passa a falhar; 0 = nunca
	failing  bool // modo de falha ligado
	partial  bool // ao falhar, grava a primeira metade do lote antes de devolver erro
}

func (p *fakeProducer) ProduceSync(_ context.Context, recs ...messaging.Record) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.failAt > 0 && p.calls >= p.failAt {
		p.failing = true
	}
	if p.failing {
		p.failures++
		if p.partial {
			p.recs = append(p.recs, recs[:len(recs)/2]...)
		}
		return errors.New("broker unavailable")
	}
	p.recs = append(p.recs, recs...)
	return nil
}

func (p *fakeProducer) heal() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failing = false
	p.failAt = 0
}

func (p *fakeProducer) snapshot() []messaging.Record {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]messaging.Record(nil), p.recs...)
}

func (p *fakeProducer) failureCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failures
}

func (p *fakeProducer) values() []string {
	recs := p.snapshot()
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = string(r.Value)
	}
	return out
}

// runningRelay é um Relay em execução em background; stop o derruba e espera Run retornar.
type runningRelay struct {
	*Relay
	stop func()
}

// startRelay sobe o relay em background e o derruba (esperando o fim) ao final do teste.
func startRelay(t *testing.T, pool *pgxpool.Pool, prod Producer, cfg RelayConfig, tweak ...func(*Relay)) *runningRelay {
	t.Helper()
	if cfg.Registerer == nil {
		cfg.Registerer = prometheus.NewRegistry()
	}
	if cfg.Service == "" {
		cfg.Service = "svc"
	}
	r := NewRelay(pool, prod, cfg)
	for _, f := range tweak {
		f(r)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				assert.NoError(t, err)
			case <-time.After(15 * time.Second):
				t.Error("relay did not stop within 15s")
			}
		})
	}
	t.Cleanup(stop)
	return &runningRelay{Relay: r, stop: stop}
}

// enqueueMany grava n mensagens ("0000", "0001", ...) em txs de perTx mensagens.
func enqueueMany(t *testing.T, pool *pgxpool.Pool, n, perTx int, topic string) {
	t.Helper()
	ctx := ctxT(t)
	for start := 0; start < n; start += perTx {
		end := min(start+perTx, n)
		require.NoError(t, db.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
			for i := start; i < end; i++ {
				rec := messaging.Record{
					Topic:   topic,
					Key:     fmt.Sprintf("k%d", i%7),
					Value:   []byte(fmt.Sprintf("%04d", i)),
					Headers: map[string]string{"n": fmt.Sprint(i)},
				}
				if err := Enqueue(ctx, tx, rec); err != nil {
					return err
				}
			}
			return nil
		}))
	}
}

func expectedValues(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%04d", i)
	}
	return out
}

func published(t *testing.T, pool *pgxpool.Pool) int64 {
	return scalar[int64](t, pool, "SELECT count(*) FROM outbox WHERE published_at IS NOT NULL")
}

// ---- Esquema ----

func TestEnsureSchemaIsIdempotentAndConcurrencySafe(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx := ctxT(t)

	const workers = 8
	errs := make(chan error, workers)
	start := make(chan struct{})
	for range workers {
		go func() {
			<-start
			errs <- EnsureSchema(ctx, pool)
		}()
	}
	close(start)
	for range workers {
		require.NoError(t, <-errs)
	}
	require.NoError(t, EnsureSchema(ctx, pool), "chamar de novo é seguro")

	for _, tbl := range []string{"outbox", "inbox"} {
		assert.NotNil(t, scalar[*string](t, pool, "SELECT to_regclass($1)::text", tbl), tbl)
	}
	var idxDef string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT indexdef FROM pg_indexes WHERE indexname = 'outbox_unpublished_idx'").Scan(&idxDef))
	assert.Contains(t, idxDef, "published_at IS NULL", "índice parcial só das não publicadas")
}

// ---- Enqueue ----

func TestEnqueueRollbackPublishesNothing(t *testing.T) {
	pool := newPool(t)
	ctx := ctxT(t)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, Enqueue(ctx, tx, messaging.Record{Topic: "t", Key: "k", Value: []byte("v")}))
	n, err := Pending(ctx, tx)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n, "dentro da transação a linha existe")
	require.NoError(t, tx.Rollback(ctx))

	assert.EqualValues(t, 0, scalar[int64](t, pool, "SELECT count(*) FROM outbox"))

	prod := &fakeProducer{}
	startRelay(t, pool, prod, RelayConfig{PollInterval: 10 * time.Millisecond})
	time.Sleep(300 * time.Millisecond)
	assert.Empty(t, prod.snapshot(), "transação desfeita não publica nada")
}

func TestEnqueueCommitPublishes(t *testing.T) {
	pool := newPool(t)
	ctx := ctxT(t)

	require.NoError(t, db.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return Enqueue(ctx, tx, messaging.Record{Topic: "pix.orders", Key: "E1", Value: []byte(`{"a":1}`),
			Headers: map[string]string{"type": "PaymentOrder"}})
	}))

	n, err := Pending(ctx, pool)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)

	prod := &fakeProducer{}
	startRelay(t, pool, prod, RelayConfig{PollInterval: 10 * time.Millisecond})
	require.Eventually(t, func() bool { return len(prod.snapshot()) == 1 }, 10*time.Second, 10*time.Millisecond)

	got := prod.snapshot()[0]
	assert.Equal(t, "pix.orders", got.Topic)
	assert.Equal(t, "E1", got.Key)
	assert.JSONEq(t, `{"a":1}`, string(got.Value))
	assert.Equal(t, "PaymentOrder", got.Headers["type"])

	require.Eventually(t, func() bool { return published(t, pool) == 1 }, 10*time.Second, 10*time.Millisecond)
	n, err = Pending(ctx, pool)
	require.NoError(t, err)
	assert.EqualValues(t, 0, n)
}

func TestEnqueueEnvelopeEndToEnd(t *testing.T) {
	pool := newPool(t)
	ctx := ctxT(t)

	env, err := contracts.NewEnvelope(contracts.MsgCreditRequest, "E0000000120260101120000000001", "spi",
		contracts.CreditRequest{EndToEndID: "E0000000120260101120000000001", AmountCents: 4200})
	require.NoError(t, err)

	topic := contracts.PSPTopic("00000002")
	require.NoError(t, db.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return EnqueueEnvelope(ctx, tx, topic, env)
	}))

	prod := &fakeProducer{}
	startRelay(t, pool, prod, RelayConfig{PollInterval: 10 * time.Millisecond})
	require.Eventually(t, func() bool { return len(prod.snapshot()) == 1 }, 10*time.Second, 10*time.Millisecond)

	got := prod.snapshot()[0]
	assert.Equal(t, topic, got.Topic)
	assert.Equal(t, env.EndToEndID, got.Key)
	assert.Equal(t, "CreditRequest", got.Headers[contracts.KafkaHeaderType])
	assert.Equal(t, env.MessageID, got.Headers[contracts.KafkaHeaderMessageID])

	decoded, err := contracts.UnmarshalEnvelope(got.Value)
	require.NoError(t, err)
	assert.Equal(t, env.MessageID, decoded.MessageID)
	var req contracts.CreditRequest
	require.NoError(t, decoded.Decode(&req))
	assert.EqualValues(t, 4200, req.AmountCents)
}

func TestEnqueueTraceparentReachesProducer(t *testing.T) {
	useTraceContextPropagator(t)
	pool := newPool(t)
	ctx, wantTraceparent := tracedContext()

	require.NoError(t, db.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := Enqueue(ctx, tx, messaging.Record{
			Topic: "t", Key: "auto", Value: []byte("1"),
			Headers: map[string]string{"empty": ""},
		}); err != nil {
			return err
		}
		return Enqueue(ctx, tx, messaging.Record{
			Topic: "t", Key: "explicit", Value: nil,
			Headers: map[string]string{"traceparent": "00-aaaa-bbbb-01"},
		})
	}))

	// Fica gravado na linha da outbox...
	var stored map[string]string
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT headers FROM outbox WHERE key = 'auto'").Scan(&stored))
	assert.Equal(t, wantTraceparent, stored["traceparent"])

	// ...e chega ao produtor, com valores vazios preservados.
	prod := &fakeProducer{}
	startRelay(t, pool, prod, RelayConfig{PollInterval: 10 * time.Millisecond})
	require.Eventually(t, func() bool { return len(prod.snapshot()) == 2 }, 10*time.Second, 10*time.Millisecond)

	byKey := map[string]messaging.Record{}
	for _, r := range prod.snapshot() {
		byKey[r.Key] = r
	}
	assert.Equal(t, wantTraceparent, byKey["auto"].Headers["traceparent"])
	empty, ok := byKey["auto"].Headers["empty"]
	assert.True(t, ok)
	assert.Empty(t, empty)
	assert.Equal(t, "00-aaaa-bbbb-01", byKey["explicit"].Headers["traceparent"], "traceparent explícito não é sobrescrito")
	assert.Empty(t, byKey["explicit"].Value, "value nil vira bytea vazio")
}

func TestPendingAcceptsPoolAndTx(t *testing.T) {
	pool := newPool(t)
	ctx := ctxT(t)
	enqueueMany(t, pool, 3, 3, "t")

	n, err := Pending(ctx, pool)
	require.NoError(t, err)
	assert.EqualValues(t, 3, n)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx) //nolint:errcheck
	n, err = Pending(ctx, tx)
	require.NoError(t, err)
	assert.EqualValues(t, 3, n)
}

// ---- Relay ----

func TestRelayPublishesInIDOrder(t *testing.T) {
	pool := newPool(t)
	const total = 1000
	enqueueMany(t, pool, total, 100, "pix.orders")

	reg := prometheus.NewRegistry()
	prod := &fakeProducer{}
	r := startRelay(t, pool, prod, RelayConfig{Service: "psp-a", BatchSize: 100, Registerer: reg},
		func(r *Relay) { r.pendingInterval = 20 * time.Millisecond })

	require.Eventually(t, func() bool { return len(prod.snapshot()) >= total }, 30*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return published(t, pool) == total }, 30*time.Second, 20*time.Millisecond)

	assert.Equal(t, expectedValues(total), prod.values(), "exatamente 1000 mensagens, na ordem do id, sem duplicatas")
	assert.EqualValues(t, total, scalar[int64](t, pool, "SELECT count(*) FROM outbox WHERE published_at IS NOT NULL"))

	// Métricas.
	assert.EqualValues(t, total, testutil.ToFloat64(r.metrics.published.WithLabelValues("psp-a", "pix.orders")))
	require.Eventually(t, func() bool { return testutil.ToFloat64(r.metrics.pending) == 0 }, 5*time.Second, 20*time.Millisecond)

	families, err := reg.Gather()
	require.NoError(t, err)
	var lagCount uint64
	for _, f := range families {
		if f.GetName() == "outbox_publish_lag_seconds" {
			lagCount = f.GetMetric()[0].GetHistogram().GetSampleCount()
		}
	}
	assert.EqualValues(t, total, lagCount, "uma observação de latência por mensagem")
}

func TestRelayFailureMarksNothingAndNothingIsLost(t *testing.T) {
	pool := newPool(t)
	const total = 1000
	enqueueMany(t, pool, total, 100, "pix.orders")

	// As 3 primeiras chamadas (3 lotes de 100) dão certo; a quarta em diante
	// falha, entregando metade do lote ao broker antes do erro.
	prod := &fakeProducer{failAt: 4, partial: true}
	r := startRelay(t, pool, prod, RelayConfig{BatchSize: 100},
		func(r *Relay) { r.pendingInterval = 20 * time.Millisecond })

	require.Eventually(t, func() bool { return prod.failureCount() >= 2 }, 30*time.Second, 20*time.Millisecond)

	// Com o broker fora, só os 3 lotes confirmados estão marcados.
	assert.EqualValues(t, 300, published(t, pool), "lote que falhou não é marcado como publicado")
	pending, err := Pending(ctxT(t), pool)
	require.NoError(t, err)
	assert.EqualValues(t, 700, pending)
	require.Eventually(t, func() bool { return testutil.ToFloat64(r.metrics.pending) == 700 }, 5*time.Second, 20*time.Millisecond)
	assert.EqualValues(t, 300, testutil.ToFloat64(r.metrics.published.WithLabelValues("svc", "pix.orders")))

	// Broker volta: tudo sai.
	prod.heal()
	require.Eventually(t, func() bool { return published(t, pool) == total }, 30*time.Second, 20*time.Millisecond)

	// Perdas: nenhuma. Duplicatas: aceitáveis (a metade do lote que falhou saiu duas vezes).
	got := prod.values()
	seen := make(map[string]bool)
	var firstSeen []string
	for _, v := range got {
		if !seen[v] {
			seen[v] = true
			firstSeen = append(firstSeen, v)
		}
	}
	assert.Equal(t, expectedValues(total), firstSeen, "toda mensagem saiu, e a primeira ocorrência de cada uma respeita a ordem do id")
	assert.Greater(t, len(got), total, "houve duplicatas do lote parcial")
	assert.EqualValues(t, total, testutil.ToFloat64(r.metrics.published.WithLabelValues("svc", "pix.orders")))
}

func TestRelayFullBatchesDoNotSleep(t *testing.T) {
	pool := newPool(t)
	const total = 2000
	enqueueMany(t, pool, total, 500, "t")

	// Com PollInterval enorme, só dá conta se não dormir depois de um lote não vazio.
	prod := &fakeProducer{}
	startRelay(t, pool, prod, RelayConfig{BatchSize: 100, PollInterval: time.Hour})
	require.Eventually(t, func() bool { return published(t, pool) == total }, 30*time.Second, 20*time.Millisecond)
	assert.Equal(t, expectedValues(total), prod.values())
}

// listenerPID devolve o pid de uma sessão parada em LISTEN neste banco, ou 0.
func listenerPID(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var pid int64
	err := pool.QueryRow(context.Background(), `
		SELECT pid FROM pg_stat_activity
		WHERE datname = current_database() AND state = 'idle' AND query ILIKE 'LISTEN %'
		LIMIT 1`).Scan(&pid)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0
	}
	require.NoError(t, err)
	return pid
}

func TestRelayPicksUpNewMessagesByPolling(t *testing.T) {
	pool := newPool(t)
	prod := &fakeProducer{}
	startRelay(t, pool, prod, RelayConfig{}) // PollInterval padrão (10ms)

	// Deixa o relay assentar com a fila vazia: daqui em diante só o polling o acorda.
	time.Sleep(200 * time.Millisecond)
	assert.Empty(t, prod.snapshot())

	start := time.Now()
	enqueueMany(t, pool, 5, 5, "t")
	require.Eventually(t, func() bool { return len(prod.snapshot()) == 5 }, 5*time.Second, 5*time.Millisecond)
	assert.Less(t, time.Since(start), 3*time.Second)
	assert.Equal(t, expectedValues(5), prod.values())

	// Uma segunda leva, de novo com o relay ocioso no meio.
	time.Sleep(100 * time.Millisecond)
	enqueueMany(t, pool, 3, 3, "t")
	require.Eventually(t, func() bool { return len(prod.snapshot()) == 8 }, 5*time.Second, 5*time.Millisecond)
}

// Enqueue não pode emitir NOTIFY: ele serializaria todos os commits do banco
// (ver a documentação do pacote).
func TestEnqueueDoesNotNotify(t *testing.T) {
	pool := newPool(t)
	ctx := ctxT(t)

	listener, err := pgx.Connect(ctx, pool.Config().ConnString())
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close(context.Background()) })
	_, err = listener.Exec(ctx, "LISTEN outbox")
	require.NoError(t, err)

	enqueueMany(t, pool, 3, 3, "t")

	waitCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	n, err := listener.WaitForNotification(waitCtx)
	assert.ErrorIs(t, err, context.DeadlineExceeded, "nenhuma notificação esperada, veio %v", n)
}

func TestRelayHoldsNoListenConnection(t *testing.T) {
	pool := newPool(t)
	startRelay(t, pool, &fakeProducer{}, RelayConfig{})
	time.Sleep(300 * time.Millisecond)
	assert.Zero(t, listenerPID(t, pool), "o relay não prende uma conexão do pool em LISTEN")
}

// tracedQueries registra o SQL de tudo o que passa por um pool (pgx.QueryTracer).
type tracedQueries struct {
	mu  sync.Mutex
	sql []string
}

func (q *tracedQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sql = append(q.sql, data.SQL)
	return ctx
}

func (q *tracedQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (q *tracedQueries) reset() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sql = nil
}

func (q *tracedQueries) count(sql string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, s := range q.sql {
		if s == sql {
			n++
		}
	}
	return n
}

func (q *tracedQueries) containsFold(sub string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, s := range q.sql {
		if strings.Contains(strings.ToLower(s), sub) {
			return true
		}
	}
	return false
}

// Com a fila vazia, cada rodada do relay é uma única consulta, sem abrir
// transação nem tentar travar linhas.
func TestRelayIdlePollingIsASingleCheapQuery(t *testing.T) {
	tracer := &tracedQueries{}
	cfg, err := pgxpool.ParseConfig(dbtest.URL(t))
	require.NoError(t, err)
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctxT(t), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, EnsureSchema(ctxT(t), pool))
	tracer.reset() // o esquema abriu uma transação; só interessa o que o relay faz

	startRelay(t, pool, &fakeProducer{}, RelayConfig{PollInterval: 10 * time.Millisecond})
	time.Sleep(500 * time.Millisecond)

	assert.GreaterOrEqual(t, tracer.count(hasPendingSQL), 10, "polling ocioso a cada ~PollInterval")
	assert.False(t, tracer.containsFold("begin"), "fila vazia: nenhuma transação aberta")
	assert.False(t, tracer.containsFold("for update"), "fila vazia: nenhum SELECT ... FOR UPDATE")
}

// A sondagem de fila ociosa precisa usar o índice parcial, mesmo com muito
// histórico de mensagens já publicadas na tabela.
func TestHasPendingUsesPartialIndex(t *testing.T) {
	pool := newPool(t)
	ctx := ctxT(t)
	insertOldPublished(t, pool, 20000, "2 hours")
	enqueueMany(t, pool, 3, 3, "t")
	_, err := pool.Exec(ctx, "ANALYZE outbox")
	require.NoError(t, err)

	rows, err := pool.Query(ctx, "EXPLAIN "+hasPendingSQL)
	require.NoError(t, err)
	plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	planText := strings.Join(plan, "\n")
	assert.Contains(t, planText, "outbox_unpublished_idx", "plano da sondagem:\n%s", planText)

	r := NewRelay(pool, &fakeProducer{}, RelayConfig{Registerer: prometheus.NewRegistry()})
	ok, err := r.hasPending(ctx)
	require.NoError(t, err)
	assert.True(t, ok)
	_, err = pool.Exec(ctx, "UPDATE outbox SET published_at = now() WHERE published_at IS NULL")
	require.NoError(t, err)
	ok, err = r.hasPending(ctx)
	require.NoError(t, err)
	assert.False(t, ok)
}

// Vários escritores concorrentes, com o relay já rodando: tudo sai exatamente
// uma vez (a ordem entre transações concorrentes não é garantida, ver a
// documentação do pacote).
func TestRelayPublishesEverythingFromConcurrentWriters(t *testing.T) {
	pool := newPool(t)
	ctx := ctxT(t)
	prod := &fakeProducer{}
	startRelay(t, pool, prod, RelayConfig{BatchSize: 50})

	const writers, perWriter = 8, 60
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range perWriter {
				err := db.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
					return Enqueue(ctx, tx, messaging.Record{
						Topic: "t", Key: fmt.Sprintf("w%d", w), Value: []byte(fmt.Sprintf("w%d-%03d", w, i)),
					})
				})
				assert.NoError(t, err)
			}
		})
	}
	wg.Wait()

	const total = writers * perWriter
	require.Eventually(t, func() bool { return published(t, pool) == total }, 30*time.Second, 20*time.Millisecond)

	got := prod.values()
	assert.Len(t, got, total, "sem perdas e sem duplicatas")
	assert.Len(t, slices.Compact(slices.Sorted(slices.Values(got))), total, "todas distintas")
	// Dentro de cada escritor (transações em sequência) a ordem é preservada.
	last := map[string]string{}
	for _, v := range got {
		w, _, _ := strings.Cut(v, "-")
		assert.Greater(t, v, last[w], "ordem por escritor")
		last[w] = v
	}
}

func TestRelayStopsCleanly(t *testing.T) {
	pool := newPool(t)
	enqueueMany(t, pool, 10, 10, "t")
	prod := &fakeProducer{}
	r := startRelay(t, pool, prod, RelayConfig{PollInterval: 10 * time.Millisecond})
	require.Eventually(t, func() bool { return published(t, pool) == 10 }, 10*time.Second, 10*time.Millisecond)

	start := time.Now()
	r.stop() // cancela e espera Run retornar nil
	assert.Less(t, time.Since(start), 5*time.Second)
	// Uma consulta interrompida pelo cancelamento deixa a conexão ocupada, e o
	// pgxpool a destrói numa goroutine (puddle: Resource.Destroy): ela ainda conta
	// como emprestada por alguns milissegundos depois de o Run voltar. Uma conexão
	// vazada de verdade nunca volta, e o teste falha do mesmo jeito.
	assert.Eventually(t, func() bool { return pool.Stat().AcquiredConns() == 0 },
		2*time.Second, 5*time.Millisecond, "o relay devolveu todas as conexões ao pool")
	assert.Zero(t, listenerPID(t, pool), "nenhuma conexão ficou em LISTEN dentro do pool")
}

func TestRelayKeepsRunningWhenDatabaseTableIsMissing(t *testing.T) {
	pool := dbtest.Pool(t) // sem esquema: toda consulta da outbox falha
	prod := &fakeProducer{}
	startRelay(t, pool, prod, RelayConfig{PollInterval: 10 * time.Millisecond})
	time.Sleep(500 * time.Millisecond)

	// Esquema aparece depois (ex.: outra instância acabou de migrar): o relay se recupera.
	require.NoError(t, EnsureSchema(ctxT(t), pool))
	enqueueMany(t, pool, 3, 3, "t")
	require.Eventually(t, func() bool { return len(prod.snapshot()) == 3 }, 15*time.Second, 20*time.Millisecond)
}

// ---- Retenção ----

func insertOldPublished(t *testing.T, pool *pgxpool.Pool, n int, age string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), fmt.Sprintf(`
		INSERT INTO outbox (topic, key, value, created_at, published_at)
		SELECT 't', 'k', '\x00'::bytea, now() - interval '%s', now() - interval '%s'
		FROM generate_series(1, %d)`, age, age, n))
	require.NoError(t, err)
}

func TestDeleteExpiredRemovesOnlyOldPublished(t *testing.T) {
	pool := newPool(t)
	ctx := ctxT(t)
	insertOldPublished(t, pool, 2500, "2 hours") // além da retenção: devem sumir (3 lotes de 1000)
	insertOldPublished(t, pool, 1, "1 minute")   // publicada há pouco: fica
	enqueueMany(t, pool, 1, 1, "t")              // não publicada: fica
	_, err := pool.Exec(ctx, "UPDATE outbox SET created_at = now() - interval '5 hours' WHERE published_at IS NULL")
	require.NoError(t, err)

	r := NewRelay(pool, &fakeProducer{}, RelayConfig{Retention: time.Hour, Registerer: prometheus.NewRegistry()})
	deleted, err := r.deleteExpired(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 2500, deleted)
	assert.EqualValues(t, 2, scalar[int64](t, pool, "SELECT count(*) FROM outbox"))
	assert.EqualValues(t, 1, scalar[int64](t, pool, "SELECT count(*) FROM outbox WHERE published_at IS NULL"), "não publicada nunca é apagada")
}

func TestRelayRetentionRunsInBackground(t *testing.T) {
	pool := newPool(t)
	insertOldPublished(t, pool, 1500, "3 hours")

	startRelay(t, pool, &fakeProducer{}, RelayConfig{Retention: time.Hour, PollInterval: 10 * time.Millisecond},
		func(r *Relay) { r.cleanupInterval = 50 * time.Millisecond })
	require.Eventually(t, func() bool {
		return scalar[int64](t, pool, "SELECT count(*) FROM outbox") == 0
	}, 15*time.Second, 50*time.Millisecond)
}

func TestRelayNegativeRetentionKeepsEverything(t *testing.T) {
	pool := newPool(t)
	insertOldPublished(t, pool, 50, "3 hours")

	startRelay(t, pool, &fakeProducer{}, RelayConfig{Retention: -1, PollInterval: 10 * time.Millisecond},
		func(r *Relay) { r.cleanupInterval = 20 * time.Millisecond })
	time.Sleep(400 * time.Millisecond)
	assert.EqualValues(t, 50, scalar[int64](t, pool, "SELECT count(*) FROM outbox"))
}

// ---- Inbox ----

func TestMarkProcessed(t *testing.T) {
	pool := newPool(t)
	ctx := ctxT(t)

	mark := func(consumer, id string) (bool, error) {
		var first bool
		err := db.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			first, err = MarkProcessed(ctx, tx, consumer, id)
			return err
		})
		return first, err
	}

	first, err := mark("psp-00000001", "msg-1")
	require.NoError(t, err)
	assert.True(t, first)

	first, err = mark("psp-00000001", "msg-1")
	require.NoError(t, err)
	assert.False(t, first, "mesma mensagem, mesmo consumidor: repetida")

	first, err = mark("psp-00000002", "msg-1")
	require.NoError(t, err)
	assert.True(t, first, "outro consumidor processa a mesma mensagem")

	first, err = mark("psp-00000001", "msg-2")
	require.NoError(t, err)
	assert.True(t, first)

	assert.EqualValues(t, 3, scalar[int64](t, pool, "SELECT count(*) FROM inbox"))
}

func TestMarkProcessedRolledBackDoesNotCount(t *testing.T) {
	pool := newPool(t)
	ctx := ctxT(t)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	first, err := MarkProcessed(ctx, tx, "c", "m")
	require.NoError(t, err)
	assert.True(t, first)
	require.NoError(t, tx.Rollback(ctx), "o handler falhou depois de marcar")

	tx2, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer tx2.Rollback(ctx) //nolint:errcheck
	first, err = MarkProcessed(ctx, tx2, "c", "m")
	require.NoError(t, err)
	assert.True(t, first, "sem commit, a mensagem continua pendente e será reprocessada")
}

func TestMarkProcessedConcurrentDuplicates(t *testing.T) {
	for _, tc := range []struct {
		name      string
		commitA   bool
		wantFirst bool
	}{
		{"A confirma: B vê duplicata", true, false},
		{"A desfaz: B processa", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newPool(t)
			ctx := ctxT(t)

			txA, err := pool.Begin(ctx)
			require.NoError(t, err)
			first, err := MarkProcessed(ctx, txA, "c", "m")
			require.NoError(t, err)
			require.True(t, first)

			txB, err := pool.Begin(ctx)
			require.NoError(t, err)
			defer txB.Rollback(ctx) //nolint:errcheck
			var gotFirst atomic.Bool
			done := make(chan error, 1)
			go func() {
				f, err := MarkProcessed(ctx, txB, "c", "m")
				gotFirst.Store(f)
				done <- err
			}()

			select {
			case err := <-done:
				t.Fatalf("B deveria esperar o desfecho de A (err=%v)", err)
			case <-time.After(300 * time.Millisecond):
			}

			if tc.commitA {
				require.NoError(t, txA.Commit(ctx))
			} else {
				require.NoError(t, txA.Rollback(ctx))
			}
			require.NoError(t, <-done)
			assert.Equal(t, tc.wantFirst, gotFirst.Load())
		})
	}
}
