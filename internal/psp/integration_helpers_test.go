//go:build integration

package psp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/redpanda"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
)

const redpandaImage = "docker.redpanda.com/redpandadata/redpanda:v26.2.4"

// TestMain sobe o Postgres e o Redpanda sob demanda (só quando algum teste os
// pede) e os derruba no fim.
func TestMain(m *testing.M) {
	code := m.Run()
	dbtest.Terminate()
	terminateRedpanda()
	os.Exit(code)
}

// ---------------------------------------------------------------- Redpanda compartilhado

var rp struct {
	once   sync.Once
	ctr    *redpanda.Container
	broker string
	err    error
}

// kafkaBroker devolve o endereço de um Redpanda compartilhado pelos testes que
// precisam de Kafka de verdade. Cada teste usa chaves (EndToEndID) próprias.
func kafkaBroker(t testing.TB) string {
	t.Helper()
	rp.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		rp.ctr, rp.err = redpanda.Run(ctx, redpandaImage)
		if rp.err != nil {
			rp.err = fmt.Errorf("start redpanda container: %w", rp.err)
			return
		}
		rp.broker, rp.err = rp.ctr.KafkaSeedBroker(ctx)
	})
	if rp.err != nil {
		t.Fatalf("kafka: %v", rp.err)
	}
	return rp.broker
}

func terminateRedpanda() {
	if rp.ctr == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = testcontainers.TerminateContainer(rp.ctr, testcontainers.StopContext(ctx))
}

// ---------------------------------------------------------------- banco de teste

func ctxT(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// newPSPDB cria um banco novo, migrado e com o seed aplicado (accounts contas
// de balance centavos cada).
func newPSPDB(t *testing.T, accounts int, balance int64) (*pgxpool.Pool, Config) {
	t.Helper()
	pool := dbtest.Pool(t)
	cfg := testConfig()
	cfg.SeedAccounts = accounts
	cfg.SeedBalanceCents = balance
	require.NoError(t, Migrate(ctxT(t), pool))
	_, err := Seed(ctxT(t), pool, cfg, nil)
	require.NoError(t, err)
	return pool, cfg
}

// scalar executa uma consulta de uma célula.
func scalar[T any](t testing.TB, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	require.NoError(t, pool.QueryRow(context.Background(), sql, args...).Scan(&v))
	return v
}

func balanceOf(t testing.TB, pool *pgxpool.Pool, accountID string) int64 {
	t.Helper()
	return scalar[int64](t, pool, `SELECT balance_cents FROM accounts WHERE account_id = $1`, accountID)
}

func totalBalance(t testing.TB, pool *pgxpool.Pool) int64 {
	t.Helper()
	return scalar[int64](t, pool, `SELECT COALESCE(sum(balance_cents), 0)::bigint FROM accounts`)
}

func ledgerTotal(t testing.TB, pool *pgxpool.Pool) int64 {
	t.Helper()
	return scalar[int64](t, pool, `SELECT COALESCE(sum(delta_cents), 0)::bigint FROM ledger_entries`)
}

func ledgerCount(t testing.TB, pool *pgxpool.Pool, kind, e2e string) int {
	t.Helper()
	return scalar[int](t, pool, `SELECT count(*) FROM ledger_entries WHERE kind = $1 AND end_to_end_id = $2`, kind, e2e)
}

func outboxCount(t testing.TB, pool *pgxpool.Pool, topic string) int {
	t.Helper()
	return scalar[int](t, pool, `SELECT count(*) FROM outbox WHERE topic = $1`, topic)
}

// requireConsistent confere o invariante central do PSP: a soma dos lançamentos
// é igual à soma dos saldos, e nenhum saldo é negativo.
func requireConsistent(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	require.Equal(t, totalBalance(t, pool), ledgerTotal(t, pool), "Σ lançamentos deve ser igual a Σ saldos")
	require.Zero(t, scalar[int](t, pool, `SELECT count(*) FROM accounts WHERE balance_cents < 0`), "saldo negativo")
	// Por conta também: o saldo de cada conta é a soma dos seus lançamentos.
	require.Zero(t, scalar[int](t, pool, `
		SELECT count(*) FROM accounts a
		 WHERE a.balance_cents <> COALESCE((SELECT sum(delta_cents) FROM ledger_entries l WHERE l.account_id = a.account_id), 0)`),
		"saldo diferente da soma dos lançamentos da conta")
}

// newPaymentFor monta um pagamento externo novo do pagador, pronto para o Store.
func newPaymentFor(cfg Config, payer Account, idemKey string, amount int64) Payment {
	now := time.Now().UTC()
	return Payment{
		EndToEndID:     contracts.NewEndToEndID(cfg.ISPB, now),
		IdempotencyKey: idemKey,
		PayerAccount:   payer.ID,
		PayeeISPB:      "00000002",
		PayeeAccount:   "000007",
		PayeeName:      "Cliente B 007",
		PixKey:         "bob@banco-b.pix",
		AmountCents:    amount,
		Description:    "teste",
		Status:         contracts.PaymentPending,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
}

func mustAccount(t testing.TB, store Store, owner string) Account {
	t.Helper()
	a, err := store.AccountByOwner(context.Background(), owner)
	require.NoError(t, err)
	return a
}

// ---------------------------------------------------------------- métricas

// metricSum soma as amostras (contador ou nº de observações do histograma) das
// séries de name cujos rótulos casam com labels.
func metricSum(t testing.TB, reg *prometheus.Registry, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	var sum float64
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			match := true
			for _, lp := range m.GetLabel() {
				if want, ok := labels[lp.GetName()]; ok && want != lp.GetValue() {
					match = false
				}
			}
			if !match {
				continue
			}
			switch {
			case m.GetCounter() != nil:
				sum += m.GetCounter().GetValue()
			case m.GetHistogram() != nil:
				sum += float64(m.GetHistogram().GetSampleCount())
			}
		}
	}
	return sum
}

// outboxRecord é uma linha da outbox já decodificada.
type outboxRecord struct {
	Topic string
	Key   string
	Env   contracts.Envelope
}

func readOutbox(t testing.TB, pool *pgxpool.Pool) []outboxRecord {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT topic, key, value FROM outbox ORDER BY id`)
	require.NoError(t, err)
	defer rows.Close()
	var out []outboxRecord
	for rows.Next() {
		var (
			r     outboxRecord
			value []byte
		)
		require.NoError(t, rows.Scan(&r.Topic, &r.Key, &value))
		require.NoError(t, json.Unmarshal(value, &r.Env))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}
