package db

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeTx implementa só o que WithTx usa; qualquer outro método dispara pânico
// (o pgx.Tx embutido é nil), o que denuncia uso inesperado.
type fakeTx struct {
	pgx.Tx
	commitErr error
	commits   int
	rollbacks int
}

func (f *fakeTx) Commit(context.Context) error   { f.commits++; return f.commitErr }
func (f *fakeTx) Rollback(context.Context) error { f.rollbacks++; return nil }

// fakeBeginner entrega uma transação falsa por tentativa.
type fakeBeginner struct {
	beginErr  error
	commitErr []error // erro de commit por tentativa (índice = tentativa - 1)
	txs       []*fakeTx
}

func (b *fakeBeginner) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	if b.beginErr != nil {
		return nil, b.beginErr
	}
	tx := &fakeTx{}
	if i := len(b.txs); i < len(b.commitErr) {
		tx.commitErr = b.commitErr[i]
	}
	b.txs = append(b.txs, tx)
	return tx, nil
}

func fastBackoff(t *testing.T) {
	t.Helper()
	oldBase, oldMax := txBackoffBase, txBackoffMax
	txBackoffBase, txBackoffMax = time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { txBackoffBase, txBackoffMax = oldBase, oldMax })
}

var errSerialization = &pgconn.PgError{Code: "40001", Message: "could not serialize access"}

func TestWithTxCommitsOnSuccess(t *testing.T) {
	b := &fakeBeginner{}
	calls := 0
	err := withTx(context.Background(), b, pgx.TxOptions{}, func(context.Context, pgx.Tx) error {
		calls++
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	require.Len(t, b.txs, 1)
	assert.Equal(t, 1, b.txs[0].commits)
	assert.Equal(t, 0, b.txs[0].rollbacks)
}

func TestWithTxRollsBackOnError(t *testing.T) {
	b := &fakeBeginner{}
	boom := errors.New("boom")
	err := withTx(context.Background(), b, pgx.TxOptions{}, func(context.Context, pgx.Tx) error { return boom })
	assert.Same(t, boom, err, "erro comum volta sem embrulho")
	require.Len(t, b.txs, 1, "erro comum não é repetido")
	assert.Equal(t, 0, b.txs[0].commits)
	assert.Equal(t, 1, b.txs[0].rollbacks)
}

func TestWithTxRollsBackOnPanic(t *testing.T) {
	b := &fakeBeginner{}
	assert.PanicsWithValue(t, "kaboom", func() {
		_ = withTx(context.Background(), b, pgx.TxOptions{}, func(context.Context, pgx.Tx) error { panic("kaboom") })
	})
	require.Len(t, b.txs, 1)
	assert.Equal(t, 1, b.txs[0].rollbacks)
	assert.Equal(t, 0, b.txs[0].commits)
}

func TestWithTxRetriesSerializationFailure(t *testing.T) {
	fastBackoff(t)
	b := &fakeBeginner{}
	calls := 0
	err := withTx(context.Background(), b, pgx.TxOptions{}, func(context.Context, pgx.Tx) error {
		calls++
		if calls < 3 {
			return fmt.Errorf("update balance: %w", errSerialization)
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 3, calls)
	require.Len(t, b.txs, 3, "uma transação nova por tentativa")
	assert.Equal(t, 2, countRollbacks(b.txs), "as duas falhas foram desfeitas")
	assert.Equal(t, 1, b.txs[2].commits)
}

func TestWithTxRetriesDeadlock(t *testing.T) {
	fastBackoff(t)
	b := &fakeBeginner{}
	calls := 0
	err := withTx(context.Background(), b, pgx.TxOptions{}, func(context.Context, pgx.Tx) error {
		calls++
		if calls == 1 {
			return &pgconn.PgError{Code: "40P01"}
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
}

func TestWithTxRetriesFailureAtCommit(t *testing.T) {
	fastBackoff(t)
	// No isolamento SERIALIZABLE a falha costuma aparecer no próprio COMMIT.
	b := &fakeBeginner{commitErr: []error{errSerialization}}
	calls := 0
	err := withTx(context.Background(), b, pgx.TxOptions{}, func(context.Context, pgx.Tx) error {
		calls++
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
}

func TestWithTxGivesUpAfterMaxAttempts(t *testing.T) {
	fastBackoff(t)
	b := &fakeBeginner{}
	calls := 0
	err := withTx(context.Background(), b, pgx.TxOptions{}, func(context.Context, pgx.Tx) error {
		calls++
		return errSerialization
	})
	require.Error(t, err)
	assert.Equal(t, MaxTxAttempts, calls)
	assert.Equal(t, 5, MaxTxAttempts)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "o erro original continua acessível")
	assert.Equal(t, "40001", pgErr.Code)
	assert.Contains(t, err.Error(), "after 5 attempts")
}

func TestWithTxStopsRetryingWhenContextEnds(t *testing.T) {
	oldBase, oldMax := txBackoffBase, txBackoffMax
	txBackoffBase, txBackoffMax = time.Hour, time.Hour // a espera só termina pelo contexto
	t.Cleanup(func() { txBackoffBase, txBackoffMax = oldBase, oldMax })

	ctx, cancel := context.WithCancel(context.Background())
	b := &fakeBeginner{}
	calls := 0
	start := time.Now()
	err := withTx(ctx, b, pgx.TxOptions{}, func(context.Context, pgx.Tx) error {
		calls++
		cancel()
		return errSerialization
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, calls)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestWithTxBeginError(t *testing.T) {
	boom := errors.New("pool closed")
	err := withTx(context.Background(), &fakeBeginner{beginErr: boom}, pgx.TxOptions{}, func(context.Context, pgx.Tx) error {
		t.Fatal("fn não deve rodar sem transação")
		return nil
	})
	require.ErrorIs(t, err, boom)
}

func TestWithTxCommitErrorIsReturned(t *testing.T) {
	boom := errors.New("connection reset")
	b := &fakeBeginner{commitErr: []error{boom}}
	err := withTx(context.Background(), b, pgx.TxOptions{}, func(context.Context, pgx.Tx) error { return nil })
	require.ErrorIs(t, err, boom)
	assert.Len(t, b.txs, 1, "erro de commit que não é de concorrência não é repetido")
}

func TestTxRetryDelayBounds(t *testing.T) {
	for attempt := 1; attempt <= 10; attempt++ {
		for range 50 {
			d := txRetryDelay(attempt)
			assert.GreaterOrEqual(t, d, txBackoffBase/2)
			assert.LessOrEqual(t, d, txBackoffMax)
		}
	}
}

func countRollbacks(txs []*fakeTx) int {
	n := 0
	for _, tx := range txs {
		n += tx.rollbacks
	}
	return n
}
