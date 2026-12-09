package spi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/outbox"
)

// errNotBootstrapped indica que spi_meta está vazia (o SPI ainda não foi
// inicializado); sem o total inicial não há snapshot que faça sentido.
var errNotBootstrapped = errors.New("spi is not bootstrapped")

// Snapshot devolve a fotografia contábil do SPI para o auditor.
//
// Tudo é lido numa única transação REPEATABLE READ somente leitura: todas as
// consultas enxergam o mesmo instante do banco. Sem isso, uma transferência
// liquidada entre a leitura das reservas e a das transferências faria a soma
// "Σ reservas + held" divergir do total inicial por um instante, e o auditor
// acusaria uma violação que não existe.
func (s *Service) Snapshot(ctx context.Context) (contracts.SPISnapshot, error) {
	var snap contracts.SPISnapshot
	err := db.WithTxOptions(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		func(ctx context.Context, tx pgx.Tx) error {
			snap = contracts.SPISnapshot{
				TakenAt:   time.Now().UTC(),
				Reserves:  make(map[string]int64),
				Transfers: make(map[contracts.TransferStatus]contracts.StatusTotals),
			}
			// Todos os status presentes (mesmo em zero), para o JSON ser estável.
			for _, st := range []contracts.TransferStatus{
				contracts.TransferAwaitingAccept, contracts.TransferSettled, contracts.TransferRejected,
			} {
				snap.Transfers[st] = contracts.StatusTotals{}
			}

			err := tx.QueryRow(ctx, "SELECT initial_total_cents FROM spi_meta WHERE id = 1").Scan(&snap.InitialTotalCents)
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotBootstrapped
			}
			if err != nil {
				return fmt.Errorf("read spi_meta: %w", err)
			}

			// A reserva de cada participante é a soma dos seus shards, lida
			// neste mesmo instante: sem a transação REPEATABLE READ, um SETTLE
			// que move dinheiro de um shard a outro poderia ser visto pela metade.
			rows, err := tx.Query(ctx, reserveBalancesSQL)
			if err != nil {
				return fmt.Errorf("read reserves: %w", err)
			}
			for rows.Next() {
				var ispb string
				var balance int64
				if err := rows.Scan(&ispb, &balance); err != nil {
					rows.Close()
					return fmt.Errorf("scan reserve: %w", err)
				}
				snap.Reserves[ispb] = balance
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("read reserves: %w", err)
			}

			rows, err = tx.Query(ctx,
				"SELECT status, count(*), COALESCE(sum(amount_cents), 0)::bigint FROM transfers GROUP BY status")
			if err != nil {
				return fmt.Errorf("read transfer totals: %w", err)
			}
			for rows.Next() {
				var (
					status contracts.TransferStatus
					totals contracts.StatusTotals
				)
				if err := rows.Scan(&status, &totals.Count, &totals.AmountCents); err != nil {
					rows.Close()
					return fmt.Errorf("scan transfer totals: %w", err)
				}
				snap.Transfers[status] = totals
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("read transfer totals: %w", err)
			}
			// held = o que está bloqueado: Σ valores das AWAITING_ACCEPT.
			snap.HeldCents = snap.Transfers[contracts.TransferAwaitingAccept].AmountCents

			// EndToEndIDs com mais de um lançamento SETTLE: liquidações duplicadas.
			if err := tx.QueryRow(ctx, `
SELECT count(*) FROM (
    SELECT end_to_end_id FROM ledger_entries WHERE kind = 'SETTLE'
     GROUP BY end_to_end_id HAVING count(*) > 1
) dup`).Scan(&snap.DuplicateSettlements); err != nil {
				return fmt.Errorf("count duplicate settlements: %w", err)
			}

			snap.OutboxPending, err = outbox.Pending(ctx, tx)
			return err
		})
	if err != nil {
		return contracts.SPISnapshot{}, err
	}
	return snap, nil
}

// Limites da paginação de /audit/transfers.
const (
	defaultPageLimit = 1000
	maxPageLimit     = 10000
)

// TransfersPage devolve até limit transferências com EndToEndID maior que
// after, ordenadas por EndToEndID (bytewise: a coluna é COLLATE "C"). Next é o
// último EndToEndID da página quando ela veio cheia (pode haver mais), ou ""
// quando a página terminou antes do limite (acabou).
func (s *Service) TransfersPage(ctx context.Context, after string, limit int) (contracts.TransferPage, error) {
	rows, err := s.pool.Query(ctx, `
SELECT end_to_end_id, payer_ispb, payee_ispb, amount_cents, status, reason
  FROM transfers
 WHERE end_to_end_id > $1
 ORDER BY end_to_end_id
 LIMIT $2`, after, limit)
	if err != nil {
		return contracts.TransferPage{}, fmt.Errorf("list transfers: %w", err)
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (contracts.AuditTransfer, error) {
		var t contracts.AuditTransfer
		err := row.Scan(&t.EndToEndID, &t.PayerISPB, &t.PayeeISPB, &t.AmountCents, &t.Status, &t.Reason)
		return t, err
	})
	if err != nil {
		return contracts.TransferPage{}, fmt.Errorf("list transfers: %w", err)
	}
	page := contracts.TransferPage{Items: items}
	if page.Items == nil {
		page.Items = []contracts.AuditTransfer{}
	}
	if len(items) == limit {
		page.Next = items[len(items)-1].EndToEndID
	}
	return page, nil
}
