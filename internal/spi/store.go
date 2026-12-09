package spi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// Tipos de lançamento do razão (ledger_entries.kind).
const (
	ledgerInitial = "INITIAL"
	ledgerHold    = "HOLD"
	ledgerRelease = "RELEASE"
	ledgerSettle  = "SETTLE"
)

// transfer é uma linha de transfers.
type transfer struct {
	EndToEndID     string
	PayerISPB      string
	PayerAccount   string
	PayerName      string
	PayeeISPB      string
	PayeeAccount   string
	AmountCents    int64
	Status         contracts.TransferStatus
	Reason         contracts.RejectReason
	OrderCreatedAt time.Time
	AcceptDeadline *time.Time
	SettledAt      *time.Time
}

// transferColumns lista as colunas na ordem esperada por scanTransfer.
const transferColumns = `end_to_end_id, payer_ispb, payer_account, payer_name, payee_ispb, payee_account,
    amount_cents, status, reason, order_created_at, accept_deadline, settled_at`

func scanTransfer(row pgx.Row) (transfer, error) {
	var t transfer
	err := row.Scan(&t.EndToEndID, &t.PayerISPB, &t.PayerAccount, &t.PayerName, &t.PayeeISPB, &t.PayeeAccount,
		&t.AmountCents, &t.Status, &t.Reason, &t.OrderCreatedAt, &t.AcceptDeadline, &t.SettledAt)
	return t, err
}

// insertTransfer grava a transferência, a menos que o EndToEndID já exista.
//
// É a barreira de idempotência por EndToEndID: inserted=false significa que
// outra PaymentOrder (mesmo com outro message_id) já criou a transferência, e
// o chamador não deve mover dinheiro. Se duas transações concorrentes tentam
// inserir o mesmo EndToEndID, a segunda espera a primeira terminar no índice
// único e então cai no DO NOTHING.
//
// Para status AWAITING_ACCEPT o prazo é o relógio do banco mais timeout (o
// mesmo relógio que a varredura usa para compará-lo, sem depender da hora do
// processo Go); nos demais status não há prazo. Devolve o prazo gravado.
func insertTransfer(ctx context.Context, tx pgx.Tx, t transfer, timeout time.Duration) (deadline *time.Time, inserted bool, err error) {
	err = tx.QueryRow(ctx, `
INSERT INTO transfers (end_to_end_id, payer_ispb, payer_account, payer_name, payee_ispb, payee_account,
                       amount_cents, status, reason, order_created_at, accept_deadline)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8::text, $9::text, $10,
        CASE WHEN $8::text = 'AWAITING_ACCEPT' THEN clock_timestamp() + make_interval(secs => $11::float8) END)
ON CONFLICT (end_to_end_id) DO NOTHING
RETURNING accept_deadline`,
		t.EndToEndID, t.PayerISPB, t.PayerAccount, t.PayerName, t.PayeeISPB, t.PayeeAccount,
		t.AmountCents, string(t.Status), string(t.Reason), t.OrderCreatedAt, timeout.Seconds(),
	).Scan(&deadline)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("insert transfer %s: %w", t.EndToEndID, err)
	}
	return deadline, true, nil
}

// lockTransfer lê a transferência travando a linha (SELECT ... FOR UPDATE):
// ninguém mais (outra resposta, a varredura de prazo) a altera até o fim da
// transação. found=false se não existe.
func lockTransfer(ctx context.Context, tx pgx.Tx, endToEndID string) (t transfer, found bool, err error) {
	t, err = scanTransfer(tx.QueryRow(ctx,
		`SELECT `+transferColumns+` FROM transfers WHERE end_to_end_id = $1 FOR UPDATE`, endToEndID))
	if errors.Is(err, pgx.ErrNoRows) {
		return transfer{}, false, nil
	}
	if err != nil {
		return transfer{}, false, fmt.Errorf("lock transfer %s: %w", endToEndID, err)
	}
	return t, true, nil
}

// finishTransfer leva a transferência de AWAITING_ACCEPT para um estado final.
// A guarda "AND status = 'AWAITING_ACCEPT'" é a guarda de estado da SAGA:
// uma transferência já final nunca é alterada de novo. Devolve settled_at
// (preenchido só para SETTLED).
func finishTransfer(ctx context.Context, tx pgx.Tx, endToEndID string, status contracts.TransferStatus, reason contracts.RejectReason) (*time.Time, error) {
	var settledAt *time.Time
	err := tx.QueryRow(ctx, `
UPDATE transfers
   SET status = $2::text,
       reason = $3::text,
       settled_at = CASE WHEN $2::text = 'SETTLED' THEN clock_timestamp() END,
       updated_at = clock_timestamp()
 WHERE end_to_end_id = $1 AND status = 'AWAITING_ACCEPT'
RETURNING settled_at`, endToEndID, string(status), string(reason)).Scan(&settledAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Não deve acontecer (o chamador segura o lock e já viu AWAITING_ACCEPT).
		// Se acontecer, parar é melhor que seguir: a mensagem fica em retry.
		return nil, fmt.Errorf("finish transfer %s: not awaiting accept", endToEndID)
	}
	if err != nil {
		return nil, fmt.Errorf("finish transfer %s: %w", endToEndID, err)
	}
	return settledAt, nil
}

// addLedger grava um lançamento do razão. O índice único (end_to_end_id, kind)
// faz um lançamento repetido falhar em vez de duplicar dinheiro. Um
// endToEndID vazio (lançamento INITIAL) é gravado como NULL, que o índice
// único não considera igual a outro NULL.
func addLedger(ctx context.Context, tx pgx.Tx, endToEndID, ispb string, delta int64, kind string) error {
	var e2e *string
	if endToEndID != "" {
		e2e = &endToEndID
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO ledger_entries (end_to_end_id, ispb, delta_cents, kind) VALUES ($1, $2, $3, $4)`,
		e2e, ispb, delta, kind); err != nil {
		return fmt.Errorf("insert %s ledger entry of %s: %w", kind, endToEndID, err)
	}
	return nil
}
