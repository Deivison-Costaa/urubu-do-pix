package db

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MaxTxAttempts é o número máximo de execuções de uma transação em WithTx
// (a primeira mais as repetições).
const MaxTxAttempts = 5

// Parâmetros do backoff entre tentativas. Variáveis só para os testes.
var (
	txBackoffBase = 5 * time.Millisecond
	txBackoffMax  = 100 * time.Millisecond
)

// txBeginner é o pedaço de *pgxpool.Pool de que WithTx precisa; existe para os
// testes unitários poderem simular falhas sem banco.
type txBeginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// WithTx executa fn dentro de uma transação (BEGIN/COMMIT, ROLLBACK se fn
// devolver erro ou entrar em pânico).
//
// Se a transação falhar por conflito de concorrência (serialization_failure,
// 40001, ou deadlock_detected, 40P01) ela é refeita do zero, até MaxTxAttempts
// vezes, com backoff curto e jitter. Por isso fn pode ser executada mais de uma
// vez e não deve ter efeitos fora do banco (HTTP, Kafka...); mudanças a
// propagar devem ir para a outbox, na mesma transação.
//
// Qualquer outro erro de fn é devolvido como está.
func WithTx(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return withTx(ctx, pool, pgx.TxOptions{}, fn)
}

// WithTxOptions é como WithTx, mas permite escolher o nível de isolamento e
// demais opções da transação (por exemplo, pgx.Serializable).
func WithTxOptions(ctx context.Context, pool *pgxpool.Pool, opts pgx.TxOptions, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return withTx(ctx, pool, opts, fn)
}

func withTx(ctx context.Context, b txBeginner, opts pgx.TxOptions, fn func(ctx context.Context, tx pgx.Tx) error) error {
	for attempt := 1; ; attempt++ {
		err := runTx(ctx, b, opts, fn)
		if err == nil || !isRetryable(err) {
			return err
		}
		if attempt >= MaxTxAttempts {
			return fmt.Errorf("transaction failed after %d attempts: %w", attempt, err)
		}
		if !sleepCtx(ctx, txRetryDelay(attempt)) {
			return fmt.Errorf("transaction retry interrupted: %w (last error: %w)", ctx.Err(), err)
		}
	}
}

// runTx faz uma única tentativa da transação.
func runTx(ctx context.Context, b txBeginner, opts pgx.TxOptions, fn func(ctx context.Context, tx pgx.Tx) error) error {
	tx, err := b.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			// Também roda quando fn entra em pânico: o pânico segue depois do rollback.
			rollback(ctx, tx)
		}
	}()

	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	committed = true
	return nil
}

// rollback desfaz a transação mesmo que ctx já tenha sido cancelado, para não
// devolver ao pool uma conexão com transação aberta.
func rollback(ctx context.Context, tx pgx.Tx) {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = tx.Rollback(rbCtx) // erro aqui (ex.: transação já encerrada) não muda o resultado
}

// txRetryDelay calcula a espera antes da próxima tentativa: exponencial a
// partir de txBackoffBase, limitada a txBackoffMax, com jitter de 50% a 100%.
func txRetryDelay(attempt int) time.Duration {
	d := txBackoffBase << (attempt - 1)
	if d <= 0 || d > txBackoffMax {
		d = txBackoffMax
	}
	half := d / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}
