package spi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
)

// bootstrapLockKey serializa o bootstrap entre instâncias subindo juntas
// (0x7572756275737069 = "urubuspi" em ASCII).
const bootstrapLockKey int64 = 0x7572756275737069

// Bootstrap cria as reservas iniciais do SPI. Acontece uma vez só, na primeira
// subida contra um banco vazio: numa única transação cria as contas de
// reserva (cada uma já dividida em ReserveShards shards), um lançamento
// INITIAL para cada (por ISPB, não por shard) e a linha de spi_meta com o total
// inicial (a "verdade" contra a qual o auditor confere a conservação do
// dinheiro).
//
// Um pg_advisory_xact_lock faz duas instâncias subindo ao mesmo tempo
// executarem o bootstrap uma única vez: a segunda espera a primeira confirmar
// e então encontra spi_meta preenchida.
//
// Se o SPI já foi inicializado, NADA muda (as reservas hoje são outras, pois o
// dinheiro circulou); só registra um aviso se a configuração atual divergir do
// que foi criado. created informa se este chamador fez o bootstrap.
func Bootstrap(ctx context.Context, pool *pgxpool.Pool, reserves []Reserve, logger *slog.Logger) (created bool, err error) {
	if logger == nil {
		logger = slog.Default()
	}
	err = db.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		created = false
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", bootstrapLockKey); err != nil {
			return fmt.Errorf("acquire bootstrap lock: %w", err)
		}

		var initialTotal int64
		err := tx.QueryRow(ctx, "SELECT initial_total_cents FROM spi_meta WHERE id = 1").Scan(&initialTotal)
		switch {
		case err == nil:
			return warnIfDivergent(ctx, tx, reserves, initialTotal, logger)
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("read spi_meta: %w", err)
		}

		if len(reserves) == 0 {
			return errors.New("spi is not initialized and SPI_INITIAL_RESERVES is empty")
		}
		for _, r := range reserves {
			// Cria direto os ReserveShards shards: o saldo dividido igualmente
			// e o resto da divisão (0 a 15 centavos) no shard 0, para a soma
			// dar exatamente o saldo configurado.
			if _, err := tx.Exec(ctx, `
INSERT INTO reserve_shards (ispb, shard, balance_cents)
SELECT $1, s, $2::bigint / $3::int + CASE WHEN s = 0 THEN $2::bigint % $3::int ELSE 0 END
  FROM generate_series(0, $3::int - 1) AS s`, r.ISPB, r.BalanceCents, ReserveShards); err != nil {
				return fmt.Errorf("create reserve of %s: %w", r.ISPB, err)
			}
			if err := addLedger(ctx, tx, "", r.ISPB, r.BalanceCents, ledgerInitial); err != nil {
				return err
			}
		}
		total := totalCents(reserves)
		if _, err := tx.Exec(ctx,
			"INSERT INTO spi_meta (id, initial_total_cents) VALUES (1, $1)", total); err != nil {
			return fmt.Errorf("create spi_meta: %w", err)
		}
		created = true
		logger.Info("spi bootstrapped", "reserves", len(reserves), "initial_total_cents", total)
		return nil
	})
	return created, err
}

// warnIfDivergent compara a configuração com o que o bootstrap original criou
// (os lançamentos INITIAL) e avisa se forem diferentes. Não altera nada: mudar
// o total inicial depois que o dinheiro circulou quebraria a conservação.
func warnIfDivergent(ctx context.Context, tx pgx.Tx, reserves []Reserve, initialTotal int64, logger *slog.Logger) error {
	if len(reserves) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx,
		"SELECT ispb, sum(delta_cents)::bigint FROM ledger_entries WHERE kind = 'INITIAL' GROUP BY ispb")
	if err != nil {
		return fmt.Errorf("read initial ledger entries: %w", err)
	}
	type initial struct {
		ISPB  string
		Cents int64
	}
	existing, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (initial, error) {
		var i initial
		err := row.Scan(&i.ISPB, &i.Cents)
		return i, err
	})
	if err != nil {
		return fmt.Errorf("read initial ledger entries: %w", err)
	}

	have := make(map[string]int64, len(existing))
	for _, e := range existing {
		have[e.ISPB] = e.Cents
	}
	divergent := len(have) != len(reserves) || totalCents(reserves) != initialTotal
	for _, r := range reserves {
		if v, ok := have[r.ISPB]; !ok || v != r.BalanceCents {
			divergent = true
		}
	}
	if divergent {
		logger.Warn("SPI_INITIAL_RESERVES differs from the reserves created at bootstrap; keeping the existing ones",
			"configured_total_cents", totalCents(reserves), "initial_total_cents", initialTotal)
	}
	return nil
}
