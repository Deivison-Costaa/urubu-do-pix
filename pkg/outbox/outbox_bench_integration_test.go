//go:build integration

package outbox

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
)

// BenchmarkCommit mede a vazão e a latência de transações de negócio que
// gravam uma linha própria e enfileiram uma mensagem na outbox, com muitas
// goroutines em paralelo, e compara Enqueue (só INSERT) com a versão antiga, que
// fazia pg_notify na mesma transação (ver "Por que o relay faz polling" na
// documentação do pacote).
//
//	go test -tags integration -run '^$' -bench BenchmarkCommit -benchtime=1x ./pkg/outbox/
//
// Cada subteste dura ~5s (OUTBOX_BENCH_SECONDS) com 32 goroutines
// (OUTBOX_BENCH_WORKERS) e ignora b.N. As métricas vêm de b.ReportMetric:
// commits/s, p50_ms, p99_ms (latência da transação inteira: BEGIN, INSERTs e
// COMMIT) e lockobj_waiters (média de sessões esperando em Lock:object, o lock
// global do NOTIFY, amostradas em pg_stat_activity).
//
// O disco virtual do Docker Desktop oscila bastante de uma execução para outra,
// então OUTBOX_BENCH_ROUNDS=N repete o par de variantes N vezes, alternando
// quem roda primeiro, e o fim do benchmark loga a mediana de cada uma. (Não
// use -count: ele repete cada variante em sequência, sem intercalar.)
//
// O contêiner do dbtest roda com fsync=off, o que esconde o problema (o lock
// do NOTIFY é seguro durante o flush do WAL, que ali custa quase nada). Por
// isso o benchmark sobe o próprio PostgreSQL com fsync ligado (o padrão). O
// resultado depende do disco: no Docker Desktop o fsync custa alguns ms.
func BenchmarkCommit(b *testing.B) {
	workers := envInt("OUTBOX_BENCH_WORKERS", 32)
	duration := time.Duration(envInt("OUTBOX_BENCH_SECONDS", 5)) * time.Second
	rounds := envInt("OUTBOX_BENCH_ROUNDS", 1)

	adminURL := startDurablePostgres(b)

	variants := []benchVariant{
		{"enqueue_sem_notify", Enqueue, false},
		// A versão antiga: pg_notify na transação, com o relay em LISTEN (como antes).
		{"enqueue_com_pg_notify", enqueueWithNotify, true},
	}
	summaries := map[string][]benchSummary{}
	for round := 1; round <= rounds; round++ {
		order := slices.Clone(variants)
		if round%2 == 0 {
			slices.Reverse(order) // evita que efeitos de ordem (disco, cache) favoreçam uma variante
		}
		for _, v := range order {
			b.Run(fmt.Sprintf("%s_rodada%d", v.name, round), func(b *testing.B) {
				sum := runBenchVariant(b, adminURL, v, workers, duration)
				summaries[v.name] = append(summaries[v.name], sum)
			})
		}
	}

	if rounds > 1 {
		for _, v := range variants {
			sums := summaries[v.name]
			b.Logf("MEDIANA de %d rodadas, %s: %.0f commits/s, p50 %.2f ms, p99 %.2f ms",
				len(sums), v.name,
				median(sums, func(s benchSummary) float64 { return s.rate }),
				median(sums, func(s benchSummary) float64 { return s.p50 }),
				median(sums, func(s benchSummary) float64 { return s.p99 }))
		}
	}
}

type benchVariant struct {
	name    string
	enqueue func(context.Context, pgx.Tx, messaging.Record) error
	listen  bool // mantém uma sessão em LISTEN outbox, como o relay antigo
}

type benchSummary struct{ rate, p50, p99 float64 }

func median(sums []benchSummary, f func(benchSummary) float64) float64 {
	vals := make([]float64, len(sums))
	for i, s := range sums {
		vals[i] = f(s)
	}
	slices.Sort(vals)
	if len(vals) == 0 {
		return 0
	}
	if len(vals)%2 == 1 {
		return vals[len(vals)/2]
	}
	return (vals[len(vals)/2-1] + vals[len(vals)/2]) / 2
}

// runBenchVariant mede uma variante num banco novo e reporta as métricas.
func runBenchVariant(b *testing.B, adminURL string, v benchVariant, workers int, duration time.Duration) benchSummary {
	b.Helper()
	dbURL := createBenchDatabase(b, adminURL)
	pool := newBenchPool(b, dbURL, workers)
	if v.listen {
		startBenchListener(b, dbURL)
	}

	// Aquecimento (conexões, tabelas, caches), descartado.
	runLoad(b, pool, v.enqueue, workers, 500*time.Millisecond)

	sampler := startWaitSampler(b, dbURL)
	res := runLoad(b, pool, v.enqueue, workers, duration)
	lockWaiters := sampler.stop()
	if res.errors > 0 {
		b.Fatalf("%d transações falharam; primeira: %v", res.errors, res.firstErr)
	}

	slices.Sort(res.latencies)
	pct := func(p float64) float64 {
		i := min(int(float64(len(res.latencies))*p), len(res.latencies)-1)
		return float64(res.latencies[i]) / float64(time.Millisecond)
	}
	sum := benchSummary{
		rate: float64(len(res.latencies)) / res.elapsed.Seconds(),
		p50:  pct(0.50),
		p99:  pct(0.99),
	}
	b.ReportMetric(sum.rate, "commits/s")
	b.ReportMetric(sum.p50, "p50_ms")
	b.ReportMetric(sum.p99, "p99_ms")
	b.ReportMetric(lockWaiters, "lockobj_waiters")
	b.Logf("%s: %d goroutines, %.1fs: %d commits (%.0f/s), p50 %.2f ms, p99 %.2f ms, max %.2f ms, sessoes em Lock:object (media) %.2f",
		v.name, workers, res.elapsed.Seconds(), len(res.latencies), sum.rate, sum.p50, sum.p99, pct(1), lockWaiters)
	return sum
}

// legacyEnqueueSQL é o Enqueue antigo: o INSERT e o pg_notify na mesma instrução.
const legacyEnqueueSQL = `
WITH ins AS (
    INSERT INTO outbox (topic, key, value, headers)
    VALUES ($1, $2, $3, $4)
    RETURNING id
)
SELECT pg_notify('outbox', '') FROM ins`

// enqueueWithNotify reproduz o comportamento antigo de Enqueue, só para o
// benchmark comparativo. Nunca use fora de teste.
func enqueueWithNotify(ctx context.Context, tx pgx.Tx, rec messaging.Record) error {
	_, err := tx.Exec(ctx, legacyEnqueueSQL, rec.Topic, rec.Key, rec.Value, withTraceContext(ctx, rec.Headers))
	return err
}

type loadResult struct {
	latencies []time.Duration
	elapsed   time.Duration
	errors    int
	firstErr  error
}

// runLoad roda workers goroutines em laço fechado por duration. Cada iteração
// é uma transação: INSERT de uma linha de negócio + enqueue de uma mensagem.
func runLoad(b *testing.B, pool *pgxpool.Pool, enqueue func(context.Context, pgx.Tx, messaging.Record) error, workers int, duration time.Duration) loadResult {
	b.Helper()
	ctx := context.Background()
	payload := make([]byte, 300) // ~ tamanho de um envelope JSON
	for i := range payload {
		payload[i] = 'x'
	}

	var (
		mu  sync.Mutex
		res loadResult
		wg  sync.WaitGroup
	)
	start := time.Now()
	deadline := start.Add(duration)
	for w := range workers {
		wg.Go(func() {
			var lats []time.Duration
			errs := 0
			var firstErr error
			for i := 0; time.Now().Before(deadline); i++ {
				e2e := fmt.Sprintf("E%03d%012d", w, i)
				t0 := time.Now()
				err := db.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, "INSERT INTO bench_payment (e2e, amount_cents) VALUES ($1, $2)", e2e, int64(i)); err != nil {
						return err
					}
					return enqueue(ctx, tx, messaging.Record{
						Topic:   "pix.orders",
						Key:     e2e,
						Value:   payload,
						Headers: map[string]string{"type": "PaymentOrder", "message_id": e2e},
					})
				})
				if err != nil {
					errs++
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				lats = append(lats, time.Since(t0))
			}
			mu.Lock()
			defer mu.Unlock()
			res.latencies = append(res.latencies, lats...)
			res.errors += errs
			if res.firstErr == nil {
				res.firstErr = firstErr
			}
		})
	}
	wg.Wait()
	res.elapsed = time.Since(start)
	return res
}

// startDurablePostgres sobe um PostgreSQL com fsync ligado (o padrão do
// PostgreSQL; o módulo do Testcontainers o desliga por padrão) e devolve a URL
// de administração. O contêiner é removido ao fim do benchmark.
func startDurablePostgres(b *testing.B) string {
	b.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c, err := postgres.Run(ctx, dbtest.Image,
		testcontainers.WithCmd("postgres", "-c", "max_connections=200"),
		postgres.BasicWaitStrategies(),
	)
	if err != nil {
		b.Fatalf("subir postgres com fsync: %v", err)
	}
	b.Cleanup(func() {
		tctx, tcancel := context.WithTimeout(context.Background(), time.Minute)
		defer tcancel()
		_ = c.Terminate(tctx)
	})
	adminURL, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		b.Fatalf("url do postgres: %v", err)
	}

	conn, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		b.Fatalf("conectar: %v", err)
	}
	defer conn.Close(ctx)
	var fsync, syncCommit, version string
	if err := conn.QueryRow(ctx, "SELECT current_setting('fsync'), current_setting('synchronous_commit'), version()").
		Scan(&fsync, &syncCommit, &version); err != nil {
		b.Fatalf("ler configuracao: %v", err)
	}
	b.Logf("postgres: fsync=%s synchronous_commit=%s (%s)", fsync, syncCommit, version)
	if fsync != "on" {
		b.Fatalf("o benchmark exige fsync=on, veio %s", fsync)
	}
	return adminURL
}

// createBenchDatabase cria um banco novo, com a outbox e a tabela de negócio.
func createBenchDatabase(b *testing.B, adminURL string) string {
	b.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		b.Fatalf("conectar admin: %v", err)
	}
	defer admin.Close(ctx)

	name := "bench_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		b.Fatalf("criar banco: %v", err)
	}
	u, err := url.Parse(adminURL)
	if err != nil {
		b.Fatalf("parse url: %v", err)
	}
	u.Path = "/" + name
	return u.String()
}

func newBenchPool(b *testing.B, dbURL string, size int) *pgxpool.Pool {
	b.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		b.Fatalf("parse pool: %v", err)
	}
	cfg.MaxConns = int32(size + 2) // sem espera por conexão: mede o banco, não o pool
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatalf("criar pool: %v", err)
	}
	b.Cleanup(pool.Close)
	if err := EnsureSchema(ctx, pool); err != nil {
		b.Fatalf("esquema da outbox: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		CREATE TABLE bench_payment (
		    id           bigserial   PRIMARY KEY,
		    e2e          text        NOT NULL,
		    amount_cents bigint      NOT NULL,
		    created_at   timestamptz NOT NULL DEFAULT now()
		)`); err != nil {
		b.Fatalf("tabela de negocio: %v", err)
	}
	return pool
}

// startBenchListener mantém uma sessão em LISTEN outbox consumindo as
// notificações, como o relay antigo fazia.
func startBenchListener(b *testing.B, dbURL string) {
	b.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		cancel()
		b.Fatalf("conectar listener: %v", err)
	}
	if _, err := conn.Exec(ctx, "LISTEN outbox"); err != nil {
		cancel()
		b.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, err := conn.WaitForNotification(ctx); err != nil {
				return
			}
		}
	}()
	b.Cleanup(func() {
		cancel()
		<-done
		_ = conn.Close(context.Background())
	})
}

// waitSampler amostra pg_stat_activity para contar sessões esperando no lock
// global do NOTIFY (wait_event_type Lock, wait_event object).
type waitSampler struct {
	cancel  context.CancelFunc
	done    chan struct{}
	samples int
	waiting int
}

func startWaitSampler(b *testing.B, dbURL string) *waitSampler {
	b.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		cancel()
		b.Fatalf("conectar amostrador: %v", err)
	}
	s := &waitSampler{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		defer conn.Close(context.Background())
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			var n int
			err := conn.QueryRow(ctx, `
				SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database()
				  AND wait_event_type = 'Lock' AND wait_event = 'object'`).Scan(&n)
			if err != nil {
				return
			}
			s.samples++
			s.waiting += n
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return s
}

// stop encerra a amostragem e devolve a média de sessões esperando em Lock:object.
func (s *waitSampler) stop() float64 {
	s.cancel()
	<-s.done
	if s.samples == 0 {
		return 0
	}
	return float64(s.waiting) / float64(s.samples)
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}
