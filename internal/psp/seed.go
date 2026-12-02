package psp

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
)

// seedLockKey serializa o seed entre instâncias do mesmo PSP subindo juntas
// (0x7073702d73656564 = "psp-seed" em ASCII).
const seedLockKey int64 = 0x7073702d73656564

// SeedAccountID é o account_id da conta i (1..N): seis dígitos, ex.: 000001.
func SeedAccountID(i int) string { return fmt.Sprintf("%06d", i) }

// SeedOwnerID é o owner_id da conta i do participante de slug dado
// (cliente-a-001). É também o nome de usuário no Keycloak.
func SeedOwnerID(slug string, i int) string { return fmt.Sprintf("cliente-%s-%03d", slug, i) }

// SeedOwnerName é o nome do titular da conta i (Cliente A 001).
func SeedOwnerName(slug string, i int) string {
	return fmt.Sprintf("Cliente %s %03d", strings.ToUpper(slug), i)
}

// SeedPixKey é a chave Pix (e-mail) de um titular.
func SeedPixKey(ownerID string) string { return ownerID + "@urubu.pix" }

// Seed cria as contas iniciais na primeira subida e devolve quantas criou.
//
// É idempotente: tudo roda numa única transação e só acontece se a tabela
// accounts estiver vazia; numa segunda subida (ou numa subida concorrente de
// outra instância) não faz nada. O dinheiro entra no sistema aqui e em nenhum
// outro lugar, sempre com um lançamento SEED, para que a soma dos lançamentos
// continue igual à soma dos saldos.
func Seed(ctx context.Context, pool *pgxpool.Pool, cfg Config, logger *slog.Logger) (int, error) {
	if logger == nil {
		logger = slog.Default()
	}
	seeded := 0
	err := db.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		seeded = 0
		// Serializa instâncias concorrentes: a segunda espera a primeira
		// terminar e então encontra a tabela cheia.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", seedLockKey); err != nil {
			return fmt.Errorf("lock seed: %w", err)
		}
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM accounts)").Scan(&exists); err != nil {
			return fmt.Errorf("check existing accounts: %w", err)
		}
		if exists || cfg.SeedAccounts == 0 {
			return nil
		}

		slug := cfg.Participant.Slug
		accounts := make([][]any, 0, cfg.SeedAccounts)
		keys := make([][]any, 0, cfg.SeedAccounts)
		ledger := make([][]any, 0, cfg.SeedAccounts)
		for i := 1; i <= cfg.SeedAccounts; i++ {
			id, owner := SeedAccountID(i), SeedOwnerID(slug, i)
			accounts = append(accounts, []any{id, owner, SeedOwnerName(slug, i), cfg.SeedBalanceCents})
			keys = append(keys, []any{SeedPixKey(owner), string(contracts.KeyEmail), id})
			if cfg.SeedBalanceCents > 0 {
				ledger = append(ledger, []any{id, cfg.SeedBalanceCents, "SEED"})
			}
		}

		// COPY é o jeito mais rápido de carregar muitas linhas; as colunas que
		// ficam de fora (datas, id do razão) usam os padrões do esquema.
		for _, c := range []struct {
			table string
			cols  []string
			rows  [][]any
		}{
			{"accounts", []string{"account_id", "owner_id", "owner_name", "balance_cents"}, accounts},
			{"pix_keys", []string{"key", "key_type", "account_id"}, keys},
			{"ledger_entries", []string{"account_id", "delta_cents", "kind"}, ledger},
		} {
			if len(c.rows) == 0 {
				continue
			}
			if _, err := tx.CopyFrom(ctx, pgx.Identifier{c.table}, c.cols, pgx.CopyFromRows(c.rows)); err != nil {
				return fmt.Errorf("seed %s: %w", c.table, err)
			}
		}
		seeded = cfg.SeedAccounts
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("seed accounts: %w", err)
	}
	if seeded > 0 {
		logger.Info("accounts seeded", "accounts", seeded, "balance_cents", cfg.SeedBalanceCents)
	}
	return seeded, nil
}
