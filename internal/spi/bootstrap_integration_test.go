//go:build integration

package spi

import (
	"bytes"
	"context"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
)

// O bootstrap cria as reservas uma única vez, mesmo com várias instâncias
// subindo ao mesmo tempo, e nunca mexe no que já existe.
func TestBootstrapRunsOnceAndNeverChangesExistingState(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx := ctxT(t)
	require.NoError(t, Migrate(ctx, pool))
	require.NoError(t, Migrate(ctx, pool), "Migrate must be idempotent")

	var created atomic.Int32
	errs := parallel(8, 8, func(int) error {
		ok, err := Bootstrap(ctx, pool, testReserves, testLogger)
		if ok {
			created.Add(1)
		}
		return err
	})
	requireNoErrors(t, errs)
	assert.EqualValues(t, 1, created.Load(), "exactly one instance performs the bootstrap")

	assert.Equal(t, 3*ReserveShards, scalar[int](t, pool, "SELECT count(*) FROM reserve_shards"), "every reserve is created already split in ReserveShards shards")
	assert.Equal(t, 3, scalar[int](t, pool, "SELECT count(*) FROM reserve_accounts"), "the compatibility view has one row per participant")
	assert.Equal(t, 3, scalar[int](t, pool, "SELECT count(*) FROM ledger_entries WHERE kind = 'INITIAL' AND end_to_end_id IS NULL"))
	assert.EqualValues(t, 3*initialReserveCents, scalar[int64](t, pool, "SELECT initial_total_cents FROM spi_meta WHERE id = 1"))
	for _, r := range testReserves {
		assert.Equal(t, initialReserveCents, scalar[int64](t, pool, "SELECT sum(balance_cents)::bigint FROM reserve_shards WHERE ispb = $1", r.ISPB))
		assert.Equal(t, initialReserveCents, scalar[int64](t, pool, "SELECT balance_cents FROM reserve_accounts WHERE ispb = $1", r.ISPB), "the view agrees")
	}

	// Simula dinheiro circulando; um novo bootstrap, ainda que com outra
	// configuração, não pode alterar nada (só avisar).
	_, err := pool.Exec(ctx, "UPDATE reserve_shards SET balance_cents = balance_cents - 777 WHERE ispb = $1 AND shard = 0", ispbA)
	require.NoError(t, err)

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	ok, err := Bootstrap(ctx, pool, testReserves, logger)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.NotContains(t, logs.String(), "differs", "the same configuration must not warn")

	ok, err = Bootstrap(ctx, pool, []Reserve{{ISPB: ispbA, BalanceCents: 1}}, logger)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Contains(t, logs.String(), "differs")

	ok, err = Bootstrap(ctx, pool, nil, logger)
	require.NoError(t, err, "an initialized SPI does not need SPI_INITIAL_RESERVES")
	assert.False(t, ok)

	assert.Equal(t, initialReserveCents-777, scalar[int64](t, pool, "SELECT sum(balance_cents)::bigint FROM reserve_shards WHERE ispb = $1", ispbA))
	assert.Equal(t, 3, scalar[int](t, pool, "SELECT count(*) FROM ledger_entries WHERE kind = 'INITIAL'"))
	assert.EqualValues(t, 3*initialReserveCents, scalar[int64](t, pool, "SELECT initial_total_cents FROM spi_meta"))
}

func TestBootstrapNeedsReservesOnAnEmptyDatabase(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx := ctxT(t)
	require.NoError(t, Migrate(ctx, pool))

	_, err := Bootstrap(ctx, pool, nil, testLogger)
	require.Error(t, err)
	assert.Zero(t, scalar[int](t, pool, "SELECT count(*) FROM spi_meta"))
	assert.Zero(t, scalar[int](t, pool, "SELECT count(*) FROM reserve_shards"), "a failed bootstrap leaves nothing behind")
}

// Sem bootstrap o snapshot não faz sentido: 503.
func TestSnapshotBeforeBootstrapIsUnavailable(t *testing.T) {
	pool := dbtest.Pool(t)
	require.NoError(t, Migrate(ctxT(t), pool))
	svc := NewService(pool, Config{}, NewMetrics(nil), testLogger)
	_, err := svc.Snapshot(context.Background())
	assert.ErrorIs(t, err, errNotBootstrapped)
}

// As restrições do esquema são a última barreira contra dinheiro criado,
// perdido ou contado duas vezes.
func TestSchemaConstraints(t *testing.T) {
	e := newEnv(t)
	o := newOrder(ispbA, ispbB, 500)
	require.NoError(t, e.place(o))
	require.NoError(t, e.accept(o))
	ctx := context.Background()

	t.Run("reserva nunca fica negativa", func(t *testing.T) {
		_, err := e.pool.Exec(ctx, "UPDATE reserve_shards SET balance_cents = balance_cents - $1 WHERE ispb = $2 AND shard = 0", initialReserveCents+1, ispbA)
		assert.Error(t, err)
		// Nem um shard sozinho: o CHECK vale em cada linha, não só na soma.
		_, err = e.pool.Exec(ctx, "UPDATE reserve_shards SET balance_cents = balance_cents - $1 WHERE ispb = $2 AND shard = 1", initialReserveCents/ReserveShards+1, ispbA)
		assert.Error(t, err)
	})
	t.Run("shard fora da faixa e impossivel", func(t *testing.T) {
		_, err := e.pool.Exec(ctx, "INSERT INTO reserve_shards (ispb, shard, balance_cents) VALUES ($1, $2, 0)", ispbA, ReserveShards)
		assert.Error(t, err)
		_, err = e.pool.Exec(ctx, "INSERT INTO reserve_shards (ispb, shard, balance_cents) VALUES ($1, -1, 0)", ispbA)
		assert.Error(t, err)
	})
	t.Run("a view de compatibilidade e somente leitura", func(t *testing.T) {
		_, err := e.pool.Exec(ctx, "UPDATE reserve_accounts SET balance_cents = 0 WHERE ispb = $1", ispbA)
		assert.Error(t, err)
	})
	t.Run("segundo SETTLE do mesmo e2e e impossivel", func(t *testing.T) {
		_, err := e.pool.Exec(ctx,
			"INSERT INTO ledger_entries (end_to_end_id, ispb, delta_cents, kind) VALUES ($1, $2, 500, 'SETTLE')", o.EndToEndID, ispbB)
		assert.Error(t, err)
		assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerSettle))
	})
	t.Run("segundo HOLD do mesmo e2e e impossivel", func(t *testing.T) {
		_, err := e.pool.Exec(ctx,
			"INSERT INTO ledger_entries (end_to_end_id, ispb, delta_cents, kind) VALUES ($1, $2, -500, 'HOLD')", o.EndToEndID, ispbA)
		assert.Error(t, err)
	})
	t.Run("sinal do lancamento acompanha o tipo", func(t *testing.T) {
		_, err := e.pool.Exec(ctx,
			"INSERT INTO ledger_entries (end_to_end_id, ispb, delta_cents, kind) VALUES ('Ex', $1, 5, 'HOLD')", ispbA)
		assert.Error(t, err)
		_, err = e.pool.Exec(ctx,
			"INSERT INTO ledger_entries (end_to_end_id, ispb, delta_cents, kind) VALUES ('Ey', $1, -5, 'SETTLE')", ispbA)
		assert.Error(t, err)
	})
	t.Run("tipo de lancamento desconhecido", func(t *testing.T) {
		_, err := e.pool.Exec(ctx,
			"INSERT INTO ledger_entries (end_to_end_id, ispb, delta_cents, kind) VALUES ('Ez', $1, 5, 'MINT')", ispbA)
		assert.Error(t, err)
	})
	t.Run("lancamentos INITIAL nao colidem entre si", func(t *testing.T) {
		assert.Equal(t, 3, scalar[int](t, e.pool, "SELECT count(*) FROM ledger_entries WHERE kind = 'INITIAL'"))
	})
	t.Run("spi_meta tem uma unica linha", func(t *testing.T) {
		_, err := e.pool.Exec(ctx, "INSERT INTO spi_meta (id, initial_total_cents) VALUES (2, 1)")
		assert.Error(t, err)
		_, err = e.pool.Exec(ctx, "INSERT INTO spi_meta (id, initial_total_cents) VALUES (1, 1)")
		assert.Error(t, err)
	})
	t.Run("transferencia liquidada exige settled_at e valor positivo", func(t *testing.T) {
		_, err := e.pool.Exec(ctx, "UPDATE transfers SET settled_at = NULL WHERE end_to_end_id = $1", o.EndToEndID)
		assert.Error(t, err)
		_, err = e.pool.Exec(ctx, "UPDATE transfers SET amount_cents = 0 WHERE end_to_end_id = $1", o.EndToEndID)
		assert.Error(t, err)
	})
	e.assertConserved()
	e.assertLedgerMatchesReserves()
}
