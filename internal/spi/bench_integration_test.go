//go:build integration

package spi

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
)

// BenchmarkReserveSharding mede o que a partição da reserva (reserve.go) rende:
// 32 goroutines processam ordens e respostas de 3 participantes pelo tempo de
// SPI_BENCH_SECONDS (padrão 5 s), chamando HandleOrder e HandleResponse direto
// (sem Kafka), e comparam a reserva em 1 shard (o comportamento de antes: uma
// linha quente por participante) com a em ReserveShards shards.
//
// Cada configuração roda com e sem fsync. O PostgreSQL compartilhado dos testes
// (dbtest) usa fsync=off, o que esconde justamente o custo que causava o
// gargalo (o lock da linha é segurado até o COMMIT, inclusive o fsync do WAL);
// por isso o benchmark também sobe um PostgreSQL próprio com a configuração do
// Compose (fsync ligado, synchronous_commit=on).
//
// Uso (a função roda uma vez, qualquer que seja b.N):
//
//	go test -tags integration -run '^$' -bench ReserveSharding -benchtime=1x ./internal/spi/
//
// Métricas: tx/s (HandleOrder + HandleResponse confirmados por segundo),
// pay/s (pagamentos completos por segundo: ordem + resposta), p50-ms e p99-ms
// (latência de uma chamada, ordens e respostas juntas).
func BenchmarkReserveSharding(b *testing.B) {
	for _, mode := range []struct {
		name  string
		fsync bool
	}{{"fsync=on", true}, {"fsync=off", false}} {
		for _, shards := range []int{1, ReserveShards} {
			b.Run(fmt.Sprintf("%s/shards=%d", mode.name, shards), func(b *testing.B) {
				runShardBenchmark(b, mode.fsync, shards)
			})
		}
	}
}

const (
	benchWorkers = 32
	benchWarmup  = time.Second
)

func benchDuration() time.Duration {
	if v := os.Getenv("SPI_BENCH_SECONDS"); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
			return time.Duration(n * float64(time.Second))
		}
	}
	return 5 * time.Second
}

type benchStats struct {
	orders    []time.Duration
	responses []time.Duration
	payments  int
}

func runShardBenchmark(b *testing.B, durable bool, shards int) {
	b.StopTimer()
	dbURL := benchDatabaseURL(b, durable)
	poolCfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		b.Fatal(err)
	}
	poolCfg.MaxConns = benchWorkers // uma conexão por goroutine: mede o banco, não a fila do pool
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		b.Fatal(err)
	}
	defer pool.Close()

	if err := Migrate(ctx, pool); err != nil {
		b.Fatal(err)
	}
	if _, err := Bootstrap(ctx, pool, testReserves, testLogger); err != nil {
		b.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	svc := NewService(pool, Config{AcceptTimeout: time.Minute, SweepInterval: time.Second}, NewMetrics(reg), testLogger)
	if shards == 1 {
		// Reproduz a reserva de antes da partição: todo o saldo de cada
		// participante numa única linha (shard 0) e o serviço só usa ela.
		_, err := pool.Exec(ctx, `
WITH totals AS (SELECT ispb, sum(balance_cents) AS total FROM reserve_shards GROUP BY ispb)
UPDATE reserve_shards r
   SET balance_cents = CASE WHEN r.shard = 0 THEN t.total ELSE 0 END
  FROM totals t WHERE r.ispb = t.ispb`)
		if err != nil {
			b.Fatal(err)
		}
		svc.shards = 1
	}

	// Aquecimento: abre as conexões e enche os caches de comandos preparados.
	runBenchWorkload(b, svc, benchWarmup)
	reg2 := prometheus.NewRegistry() // zera as métricas de caminho (rápido/lento) do aquecimento
	svc.m = NewMetrics(reg2)

	b.StartTimer()
	start := time.Now()
	stats := runBenchWorkload(b, svc, benchDuration())
	elapsed := time.Since(start)
	b.StopTimer()

	all := slices.Concat(stats.orders, stats.responses)
	slices.Sort(all)
	slices.Sort(stats.orders)
	slices.Sort(stats.responses)
	pct := func(d []time.Duration, p float64) float64 {
		if len(d) == 0 {
			return 0
		}
		return float64(d[min(len(d)-1, int(p*float64(len(d))))]) / float64(time.Millisecond)
	}
	txPerSec := float64(len(all)) / elapsed.Seconds()
	b.ReportMetric(txPerSec, "tx/s")
	b.ReportMetric(float64(stats.payments)/elapsed.Seconds(), "pay/s")
	b.ReportMetric(pct(all, 0.50), "p50-ms")
	b.ReportMetric(pct(all, 0.99), "p99-ms")
	b.Logf("shards=%d fsync=%v: %d tx in %s = %.0f tx/s (%d payments); order p50=%.2fms p99=%.2fms; response p50=%.2fms p99=%.2fms; holds fast=%v slow=%v",
		shards, durable, len(all), elapsed.Round(time.Millisecond), txPerSec, stats.payments,
		pct(stats.orders, 0.50), pct(stats.orders, 0.99), pct(stats.responses, 0.50), pct(stats.responses, 0.99),
		benchCounter(b, reg2, "fast"), benchCounter(b, reg2, "slow"))

	// Depois da carga o dinheiro continua inteiro.
	snap, err := svc.Snapshot(ctx)
	if err != nil {
		b.Fatal(err)
	}
	var reserves int64
	for _, v := range snap.Reserves {
		reserves += v
	}
	if reserves+snap.HeldCents != snap.InitialTotalCents {
		b.Fatalf("conservation broken: reserves=%d held=%d initial=%d", reserves, snap.HeldCents, snap.InitialTotalCents)
	}
	if snap.DuplicateSettlements != 0 {
		b.Fatalf("duplicate settlements: %d", snap.DuplicateSettlements)
	}
}

func benchCounter(b *testing.B, reg *prometheus.Registry, path string) float64 {
	b.Helper()
	families, err := reg.Gather()
	if err != nil {
		b.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "spi_reserve_holds_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "path" && lp.GetValue() == path {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// runBenchWorkload roda benchWorkers goroutines por d. Cada uma repete: ordem
// de um participante aleatório para outro, e logo a resposta do recebedor
// (aceite em 90% das vezes, recusa nos 10% restantes, o que exercita o
// RELEASE). Devolve as latências de cada chamada.
func runBenchWorkload(b *testing.B, svc *Service, d time.Duration) benchStats {
	b.Helper()
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		total    benchStats
		failed   atomic.Value // error
		deadline = time.Now().Add(d)
	)
	for w := 0; w < benchWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(w)+1, uint64(time.Now().UnixNano())))
			var local benchStats
			for time.Now().Before(deadline) && failed.Load() == nil {
				payer := rng.IntN(3)
				payee := (payer + 1 + rng.IntN(2)) % 3
				o := newOrder(isps3[payer], isps3[payee], 100+rng.Int64N(4_900))

				t0 := time.Now()
				err := svc.HandleOrder(context.Background(), orderEnvelope(b, o))
				local.orders = append(local.orders, time.Since(t0))
				if err != nil {
					failed.CompareAndSwap(nil, fmt.Errorf("order: %w", err))
					return
				}

				resp := contracts.CreditResponse{EndToEndID: o.EndToEndID, PayeeISPB: o.PayeeISPB, Accepted: true}
				if rng.IntN(10) == 0 {
					resp.Accepted, resp.Reason = false, contracts.ReasonAccountNotFound
				}
				t0 = time.Now()
				err = svc.HandleResponse(context.Background(), responseEnvelope(b, resp))
				local.responses = append(local.responses, time.Since(t0))
				if err != nil {
					failed.CompareAndSwap(nil, fmt.Errorf("response: %w", err))
					return
				}
				local.payments++
			}
			mu.Lock()
			total.orders = append(total.orders, local.orders...)
			total.responses = append(total.responses, local.responses...)
			total.payments += local.payments
			mu.Unlock()
		}()
	}
	wg.Wait()
	if err := failed.Load(); err != nil {
		b.Fatal(err.(error))
	}
	return total
}

// ---------------------------------------------------------------- PostgreSQL com fsync

var (
	durablePGOnce sync.Once
	durablePG     *postgres.PostgresContainer
	durablePGURL  string
	durablePGErr  error
	durablePGSeq  atomic.Int64
)

// benchDatabaseURL devolve um banco novo e vazio: no PostgreSQL compartilhado
// dos testes (fsync=off) ou, com durable, num PostgreSQL próprio com fsync
// ligado e a configuração do Compose.
func benchDatabaseURL(b *testing.B, durable bool) string {
	b.Helper()
	if !durable {
		return dbtest.URL(b)
	}
	durablePGOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		durablePG, durablePGErr = postgres.Run(ctx, dbtest.Image,
			testcontainers.WithCmd("postgres",
				"-c", "shared_buffers=256MB", "-c", "max_connections=200", "-c", "synchronous_commit=on", "-c", "fsync=on"),
			postgres.BasicWaitStrategies(),
		)
		if durablePGErr != nil {
			return
		}
		durablePGURL, durablePGErr = durablePG.ConnectionString(ctx, "sslmode=disable")
	})
	if durablePGErr != nil {
		b.Fatalf("start durable postgres: %v", durablePGErr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, durablePGURL)
	if err != nil {
		b.Fatal(err)
	}
	defer admin.Close(ctx)
	name := fmt.Sprintf("bench%d", durablePGSeq.Add(1))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		b.Fatal(err)
	}
	u, err := url.Parse(durablePGURL)
	if err != nil {
		b.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

func terminateDurablePostgres() {
	if durablePG == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = testcontainers.TerminateContainer(durablePG, testcontainers.StopContext(ctx))
	durablePG = nil
}
