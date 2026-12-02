package psp

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/outbox"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Limites da paginação de GET /internal/v1/audit/payments.
const (
	defaultAuditLimit = 1000
	maxAuditLimit     = 10000
)

// Audit lê o estado contábil do PSP para o auditor. Só faz leituras.
type Audit struct {
	pool *pgxpool.Pool
	ispb string
	now  func() time.Time
}

// NewAudit cria o leitor de auditoria do PSP de ISPB ispb.
func NewAudit(pool *pgxpool.Pool, ispb string) *Audit {
	return &Audit{pool: pool, ispb: ispb, now: time.Now}
}

// Snapshot tira a fotografia contábil do PSP.
//
// Tudo é lido numa única transação REPEATABLE READ (somente leitura): o
// PostgreSQL congela uma visão do banco no primeiro SELECT e todas as consultas
// seguintes enxergam exatamente essa visão. Sem isso, um pagamento concluído
// entre duas consultas faria a soma dos saldos e a soma dos lançamentos
// divergirem por alguns centavos que não existem.
func (a *Audit) Snapshot(ctx context.Context) (contracts.PSPSnapshot, error) {
	snap := contracts.PSPSnapshot{ISPB: a.ispb}
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := db.WithTxOptions(ctx, a.pool, opts, func(ctx context.Context, tx pgx.Tx) error {
		snap = contracts.PSPSnapshot{ISPB: a.ispb, TakenAt: a.now().UTC()}

		if err := tx.QueryRow(ctx,
			`SELECT count(*), COALESCE(sum(balance_cents), 0)::bigint FROM accounts`,
		).Scan(&snap.AccountsCount, &snap.CustomerBalanceCents); err != nil {
			return fmt.Errorf("sum balances: %w", err)
		}
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(sum(delta_cents), 0)::bigint FROM ledger_entries`,
		).Scan(&snap.LedgerBalanceCents); err != nil {
			return fmt.Errorf("sum ledger: %w", err)
		}

		// Todos os estados aparecem, mesmo zerados: o auditor não precisa
		// distinguir "zero" de "ausente".
		snap.Outbound = map[contracts.PaymentStatus]contracts.StatusTotals{
			contracts.PaymentPending: {}, contracts.PaymentCompleted: {},
			contracts.PaymentRefunded: {}, contracts.PaymentRejected: {},
		}
		snap.Inbound = map[contracts.InboundStatus]contracts.StatusTotals{
			contracts.InboundAccepted: {}, contracts.InboundRejected: {}, contracts.InboundCompleted: {},
		}
		if err := tallyOutbound(ctx, tx, snap.Outbound); err != nil {
			return err
		}
		if err := tallyInbound(ctx, tx, snap.Inbound); err != nil {
			return err
		}

		pending, err := outbox.Pending(ctx, tx)
		if err != nil {
			return err
		}
		snap.OutboxPending = pending
		return nil
	})
	if err != nil {
		return contracts.PSPSnapshot{}, fmt.Errorf("take snapshot: %w", err)
	}
	return snap, nil
}

func tallyOutbound(ctx context.Context, tx pgx.Tx, into map[contracts.PaymentStatus]contracts.StatusTotals) error {
	rows, err := tx.Query(ctx,
		`SELECT status, count(*), COALESCE(sum(amount_cents), 0)::bigint FROM payments GROUP BY status`)
	if err != nil {
		return fmt.Errorf("tally outbound payments: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			status string
			t      contracts.StatusTotals
		)
		if err := rows.Scan(&status, &t.Count, &t.AmountCents); err != nil {
			return fmt.Errorf("scan outbound tally: %w", err)
		}
		into[contracts.PaymentStatus(status)] = t
	}
	return rows.Err()
}

func tallyInbound(ctx context.Context, tx pgx.Tx, into map[contracts.InboundStatus]contracts.StatusTotals) error {
	rows, err := tx.Query(ctx,
		`SELECT status, count(*), COALESCE(sum(amount_cents), 0)::bigint FROM inbound_payments GROUP BY status`)
	if err != nil {
		return fmt.Errorf("tally inbound payments: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			status string
			t      contracts.StatusTotals
		)
		if err := rows.Scan(&status, &t.Count, &t.AmountCents); err != nil {
			return fmt.Errorf("scan inbound tally: %w", err)
		}
		into[contracts.InboundStatus(status)] = t
	}
	return rows.Err()
}

// Payments devolve uma página dos pagamentos, ordenada por EndToEndID.
// direction é "out" (saída, inclusive internos) ou "in" (entrada); after é o
// cursor (o último EndToEndID da página anterior, exclusivo).
func (a *Audit) Payments(ctx context.Context, direction, after string, limit int) (contracts.AuditPage, error) {
	var query string
	switch direction {
	case "out":
		query = `SELECT end_to_end_id, CASE WHEN internal THEN 'INTERNAL' ELSE 'OUT' END,
		                status, amount_cents, COALESCE(payee_ispb, '')
		           FROM payments WHERE end_to_end_id > $1 ORDER BY end_to_end_id LIMIT $2`
	case "in":
		query = `SELECT end_to_end_id, 'IN', status, amount_cents, payer_ispb
		           FROM inbound_payments WHERE end_to_end_id > $1 ORDER BY end_to_end_id LIMIT $2`
	default:
		return contracts.AuditPage{}, fmt.Errorf("unknown direction %q", direction)
	}
	rows, err := a.pool.Query(ctx, query, after, limit)
	if err != nil {
		return contracts.AuditPage{}, fmt.Errorf("select audit payments: %w", err)
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (contracts.AuditPayment, error) {
		var it contracts.AuditPayment
		err := row.Scan(&it.EndToEndID, &it.Direction, &it.Status, &it.AmountCents, &it.CounterpartyISPB)
		return it, err
	})
	if err != nil {
		return contracts.AuditPage{}, fmt.Errorf("collect audit payments: %w", err)
	}
	if items == nil {
		items = []contracts.AuditPayment{}
	}
	page := contracts.AuditPage{Items: items}
	// Página cheia: pode haver mais, e o cursor é o último item. Página
	// incompleta: acabou ("" no fim).
	if len(items) == limit {
		page.Next = items[len(items)-1].EndToEndID
	}
	return page, nil
}

func (a *API) snapshot(w http.ResponseWriter, r *http.Request) {
	snap, err := a.audit.Snapshot(r.Context())
	if err != nil {
		a.fail(w, r, err)
		return
	}
	platform.WriteJSON(w, http.StatusOK, snap)
}

func (a *API) auditPayments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	direction := q.Get("direction")
	if direction != "out" && direction != "in" {
		platform.WriteError(w, http.StatusBadRequest, string(contracts.ReasonInvalidRequest), "direction must be out or in")
		return
	}
	limit := defaultAuditLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			platform.WriteError(w, http.StatusBadRequest, string(contracts.ReasonInvalidRequest), "limit must be a positive integer")
			return
		}
		limit = min(n, maxAuditLimit)
	}
	page, err := a.audit.Payments(r.Context(), direction, q.Get("after"), limit)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	platform.WriteJSON(w, http.StatusOK, page)
}
