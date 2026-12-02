package psp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/outbox"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// EventHandler processa as mensagens que o SPI manda a este PSP
// (CreditRequest e SettlementNotice) nos dois papéis: recebedor e pagador.
//
// O Kafka entrega at-least-once: a mesma mensagem pode chegar várias vezes
// (rebalance, falha ao commitar o offset, reenvio do SPI). Cada mensagem é
// tratada com DUAS defesas independentes, na MESMA transação do efeito:
//
//  1. Inbox: outbox.MarkProcessed grava o message_id; se já existia, a mensagem
//     é uma repetição exata e o handler só devolve nil.
//  2. Guarda de estado: as transições só acontecem a partir do estado esperado
//     (ex.: só um inbound ACCEPTED vira COMPLETED e credita). Isso cobre o SPI
//     reenviando o mesmo fato com OUTRO message_id.
//
// Como o message_id e o efeito (saldo, lançamento, status) compartilham a
// transação, ou os dois existem ou nenhum: nunca há "marcou como processada
// mas não creditou".
type EventHandler struct {
	pool    *pgxpool.Pool
	cfg     Config
	metrics *Metrics
	log     *slog.Logger
	now     func() time.Time
}

// NewEventHandler cria o handler do consumidor do PSP.
func NewEventHandler(pool *pgxpool.Pool, cfg Config, metrics *Metrics, logger *slog.Logger) *EventHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &EventHandler{pool: pool, cfg: cfg, metrics: metrics, log: logger.With("component", "event-handler"), now: time.Now}
}

// Handle é o messaging.Handler: decodifica o envelope e despacha pelo tipo.
// Mensagem que nunca vai ser processável (envelope inválido, tipo desconhecido,
// payload quebrado) vira messaging.Permanent e segue direto para a DLQ, em vez
// de travar a partição com retries infinitos.
func (h *EventHandler) Handle(ctx context.Context, msg messaging.Message) error {
	env, err := contracts.UnmarshalEnvelope(msg.Value)
	if err != nil {
		return messaging.Permanent(err)
	}
	return h.HandleEnvelope(ctx, env)
}

// HandleEnvelope trata um envelope já decodificado. É o ponto de entrada dos
// testes, que chamam o handler diretamente.
func (h *EventHandler) HandleEnvelope(ctx context.Context, env contracts.Envelope) error {
	switch env.Type {
	case contracts.MsgCreditRequest:
		var req contracts.CreditRequest
		if err := env.Decode(&req); err != nil {
			return messaging.Permanent(err)
		}
		if err := h.checkIdentity(env, req.EndToEndID, req.PayeeISPB); err != nil {
			return messaging.Permanent(err)
		}
		req.EndToEndID = env.EndToEndID
		// Um pedido sem valor positivo ou sem conta nunca é processável (nem
		// dá para registrá-lo: inbound_payments exige amount_cents > 0).
		if req.AmountCents <= 0 || req.PayeeAccount == "" {
			return messaging.Permanent(fmt.Errorf("credit request %s has no positive amount or payee account", env.EndToEndID))
		}
		return h.onCreditRequest(ctx, env, req)

	case contracts.MsgSettlementNotice:
		var n contracts.SettlementNotice
		if err := env.Decode(&n); err != nil {
			return messaging.Permanent(err)
		}
		own := n.PayeeISPB
		if n.Role == contracts.RolePayer {
			own = n.PayerISPB
		}
		if err := h.checkIdentity(env, n.EndToEndID, own); err != nil {
			return messaging.Permanent(err)
		}
		n.EndToEndID = env.EndToEndID
		if n.Status != contracts.TransferSettled && n.Status != contracts.TransferRejected {
			return messaging.Permanent(fmt.Errorf("settlement notice %s has invalid status %q", env.EndToEndID, n.Status))
		}
		switch n.Role {
		case contracts.RolePayee:
			return h.onPayeeNotice(ctx, env, n)
		case contracts.RolePayer:
			return h.onPayerNotice(ctx, env, n)
		default:
			return messaging.Permanent(fmt.Errorf("settlement notice %s has invalid role %q", env.EndToEndID, n.Role))
		}

	default:
		return messaging.Permanent(fmt.Errorf("unexpected message type %q on %s", env.Type, h.cfg.InboundTopic()))
	}
}

// checkIdentity recusa mensagens que parecem endereçadas a outro PSP ou cujo
// payload contradiz o envelope: dinheiro nunca é movido com base numa
// mensagem que não sabemos a quem pertence.
func (h *EventHandler) checkIdentity(env contracts.Envelope, payloadE2E, ownISPB string) error {
	if payloadE2E != "" && payloadE2E != env.EndToEndID {
		return fmt.Errorf("payload end_to_end_id %q differs from envelope %q", payloadE2E, env.EndToEndID)
	}
	if ownISPB != "" && ownISPB != h.cfg.ISPB {
		return fmt.Errorf("message %s is addressed to ispb %s, not %s", env.EndToEndID, ownISPB, h.cfg.ISPB)
	}
	return nil
}

// violation registra uma violação de protocolo: o SPI disse algo que
// contradiz o que sabemos. Nunca mexe em saldo; só alerta (log error + métrica).
func (h *EventHandler) violation(ctx context.Context, msg, endToEndID string, attrs ...any) {
	h.metrics.ProtocolViolations.Inc()
	attrs = append([]any{"end_to_end_id", endToEndID}, attrs...)
	platform.LoggerFrom(ctx).ErrorContext(ctx, "protocol violation: "+msg, attrs...)
}

// afterCommit acumula efeitos que só podem acontecer depois do COMMIT
// (métricas, logs): como db.WithTx pode repetir a transação, contar dentro
// dela contaria duas vezes.
type afterCommit []func()

func (a *afterCommit) add(f func()) { *a = append(*a, f) }

func (a afterCommit) run() {
	for _, f := range a {
		f()
	}
}

// ---------------------------------------------------------------- recebedor: CreditRequest

// onCreditRequest responde ao pedido de crédito do SPI. O PSP recebedor só
// DIZ SE ACEITA: o dinheiro ainda está bloqueado na reserva do pagador no SPI e
// nada é creditado agora. O crédito só acontece no SettlementNotice SETTLED.
func (h *EventHandler) onCreditRequest(ctx context.Context, env contracts.Envelope, req contracts.CreditRequest) error {
	return db.WithTx(ctx, h.pool, func(ctx context.Context, tx pgx.Tx) error {
		first, err := outbox.MarkProcessed(ctx, tx, h.cfg.ConsumerGroup(), env.MessageID)
		if err != nil {
			return err
		}
		if !first {
			return nil
		}

		status, reason := contracts.InboundAccepted, contracts.RejectReason("")
		switch {
		case !req.Deadline.IsZero() && h.now().After(req.Deadline):
			// O SPI já vai rejeitar por prazo; aceitar agora seria inútil.
			status, reason = contracts.InboundRejected, contracts.ReasonTimeout
		default:
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accounts WHERE account_id = $1)`,
				req.PayeeAccount).Scan(&exists); err != nil {
				return fmt.Errorf("check payee account: %w", err)
			}
			if !exists {
				status, reason = contracts.InboundRejected, contracts.ReasonAccountNotFound
			}
		}

		// ON CONFLICT DO NOTHING: se o inbound já existe (CreditRequest repetido
		// com outro message_id), a resposta original já está a caminho do SPI.
		tag, err := tx.Exec(ctx, `
			INSERT INTO inbound_payments (end_to_end_id, payer_ispb, payer_account, payer_name, payee_account,
			                              amount_cents, status, reason, order_created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8::text, ''), $9)
			ON CONFLICT (end_to_end_id) DO NOTHING`,
			req.EndToEndID, req.PayerISPB, req.PayerAccount, req.PayerName, req.PayeeAccount,
			req.AmountCents, string(status), string(reason), nullTime(req.OrderCreatedAt))
		if err != nil {
			return fmt.Errorf("insert inbound payment: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil
		}

		// Transactional Outbox: a resposta ao SPI nasce junto com o registro do aceite.
		resp := contracts.CreditResponse{
			EndToEndID: req.EndToEndID,
			PayeeISPB:  h.cfg.ISPB,
			Accepted:   status == contracts.InboundAccepted,
			Reason:     reason,
		}
		out, err := contracts.NewEnvelope(contracts.MsgCreditResponse, req.EndToEndID, h.cfg.ServiceName(), resp)
		if err != nil {
			return err
		}
		return outbox.EnqueueEnvelope(ctx, tx, contracts.TopicResponses, out)
	})
}

// ---------------------------------------------------------------- recebedor: SettlementNotice PAYEE

// inboundRow é o estado do pagamento de entrada lido (e travado) na transação.
type inboundRow struct {
	status         contracts.InboundStatus
	payeeAccount   string
	amountCents    int64
	payerISPB      string
	orderCreatedAt *time.Time
}

// errCreditUnknownAccount: o SPI liquidou a favor de uma conta que não existe aqui.
var errCreditUnknownAccount = errors.New("settled payment for an unknown payee account")

// errCreditMismatch: o aviso de liquidação contradiz o pedido que aceitamos.
var errCreditMismatch = errors.New("settlement notice contradicts the accepted credit request")

// onPayeeNotice trata o aviso final do SPI para o PSP RECEBEDOR.
//
//	SETTLED  -> credita o cliente (o SPI já moveu a reserva: ele é a autoridade).
//	REJECTED -> o aceite é cancelado; nenhum dinheiro se move.
func (h *EventHandler) onPayeeNotice(ctx context.Context, env contracts.Envelope, n contracts.SettlementNotice) error {
	if n.AmountCents <= 0 || n.PayeeAccount == "" {
		return messaging.Permanent(fmt.Errorf("settlement notice %s has no amount or payee account", n.EndToEndID))
	}

	var effects afterCommit
	err := db.WithTx(ctx, h.pool, func(ctx context.Context, tx pgx.Tx) error {
		effects = nil
		first, err := outbox.MarkProcessed(ctx, tx, h.cfg.ConsumerGroup(), env.MessageID)
		if err != nil {
			return err
		}
		if !first {
			return nil
		}

		// Garante que o inbound exista e o trava. O INSERT ... ON CONFLICT DO
		// NOTHING cobre o aviso que chega sem CreditRequest anterior e as
		// entregas concorrentes do mesmo fato: depois dele a linha existe, seja
		// por nós ou por outra transação que já deu COMMIT, e o SELECT ... FOR
		// UPDATE seguinte serializa quem disputar a mesma linha.
		placeholder, reason := contracts.InboundAccepted, contracts.RejectReason("")
		if n.Status == contracts.TransferRejected {
			placeholder, reason = contracts.InboundRejected, n.Reason
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inbound_payments (end_to_end_id, payer_ispb, payer_account, payee_account,
			                              amount_cents, status, reason, order_created_at)
			VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7::text, ''), $8)
			ON CONFLICT (end_to_end_id) DO NOTHING`,
			n.EndToEndID, n.PayerISPB, n.PayerAccount, n.PayeeAccount, n.AmountCents,
			string(placeholder), string(reason), nullTime(n.OrderCreatedAt)); err != nil {
			return fmt.Errorf("ensure inbound payment: %w", err)
		}
		var cur inboundRow
		var curStatus string
		if err := tx.QueryRow(ctx, `
			SELECT status, payee_account, amount_cents, payer_ispb, order_created_at
			  FROM inbound_payments WHERE end_to_end_id = $1 FOR UPDATE`, n.EndToEndID,
		).Scan(&curStatus, &cur.payeeAccount, &cur.amountCents, &cur.payerISPB, &cur.orderCreatedAt); err != nil {
			return fmt.Errorf("lock inbound payment: %w", err)
		}
		cur.status = contracts.InboundStatus(curStatus)

		if n.Status == contracts.TransferSettled {
			return h.settlePayee(ctx, tx, n, cur, &effects)
		}
		return h.rejectPayee(ctx, tx, n, cur, &effects)
	})

	switch {
	case errors.Is(err, errCreditUnknownAccount), errors.Is(err, errCreditMismatch):
		// Não há como creditar com segurança: nada foi gravado (rollback) e a
		// mensagem vai para a DLQ para inspeção manual em vez de travar a partição.
		h.violation(ctx, err.Error(), n.EndToEndID, "payee_account", n.PayeeAccount, "amount_cents", n.AmountCents)
		return messaging.Permanent(err)
	case err != nil:
		return err
	}
	effects.run()
	return nil
}

// settlePayee aplica um aviso SETTLED ao pagamento de entrada.
func (h *EventHandler) settlePayee(ctx context.Context, tx pgx.Tx, n contracts.SettlementNotice, cur inboundRow, effects *afterCommit) error {
	switch cur.status {
	case contracts.InboundCompleted:
		return nil // já creditado: um segundo aviso nunca credita de novo
	case contracts.InboundRejected:
		// Rejeitamos (ou o SPI nos disse REJECTED), mas o SPI agora diz SETTLED.
		// A reserva dele já mudou de dono: o SPI é a autoridade e nós creditamos,
		// registrando a anomalia.
		effects.add(func() {
			h.violation(ctx, "settled after rejection, crediting anyway", n.EndToEndID, "previous_status", string(cur.status))
		})
	}
	if cur.amountCents != n.AmountCents || cur.payeeAccount != n.PayeeAccount {
		return fmt.Errorf("%w: accepted %d cents to %s, notice says %d cents to %s", errCreditMismatch,
			cur.amountCents, cur.payeeAccount, n.AmountCents, n.PayeeAccount)
	}

	// Crédito + lançamento CREDIT + COMPLETED, todos na mesma transação.
	if err := applyDelta(ctx, tx, cur.payeeAccount, n.EndToEndID, cur.amountCents, "CREDIT"); err != nil {
		if errors.Is(err, ErrNotFound) {
			return errCreditUnknownAccount
		}
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE inbound_payments
		   SET status = 'COMPLETED', reason = NULL, credited_at = now(), updated_at = now()
		 WHERE end_to_end_id = $1`, n.EndToEndID); err != nil {
		return fmt.Errorf("complete inbound payment: %w", err)
	}

	payerISPB := n.PayerISPB
	if payerISPB == "" {
		payerISPB = cur.payerISPB
	}
	created := n.OrderCreatedAt
	if created.IsZero() && cur.orderCreatedAt != nil {
		created = *cur.orderCreatedAt
	}
	if !created.IsZero() && payerISPB != "" {
		// Latência fim a fim: do débito no pagador até agora (crédito no recebedor).
		effects.add(func() { h.metrics.ObserveE2E(payerISPB, h.now().Sub(created).Seconds()) })
	}
	return nil
}

// rejectPayee aplica um aviso REJECTED ao pagamento de entrada.
func (h *EventHandler) rejectPayee(ctx context.Context, tx pgx.Tx, n contracts.SettlementNotice, cur inboundRow, effects *afterCommit) error {
	switch cur.status {
	case contracts.InboundAccepted:
		// O aceite cai; como nunca creditamos, não há dinheiro a desfazer.
		_, err := tx.Exec(ctx, `
			UPDATE inbound_payments
			   SET status = 'REJECTED', reason = NULLIF($2::text, ''), updated_at = now()
			 WHERE end_to_end_id = $1`, n.EndToEndID, string(n.Reason))
		if err != nil {
			return fmt.Errorf("reject inbound payment: %w", err)
		}
	case contracts.InboundCompleted:
		// Já creditamos e agora o SPI diz que foi rejeitado: o SPI se contradiz.
		// Não mexemos em saldo; só alertamos.
		effects.add(func() {
			h.violation(ctx, "rejection notice for a completed inbound payment", n.EndToEndID)
		})
	}
	// REJECTED: já estava rejeitado, nada a fazer.
	return nil
}

// ---------------------------------------------------------------- pagador: SettlementNotice PAYER

// onPayerNotice trata o aviso final do SPI para o PSP PAGADOR.
//
//	SETTLED  -> PENDING vira COMPLETED (o dinheiro já tinha saído do cliente).
//	REJECTED -> PENDING vira REFUNDED: o valor volta à conta do cliente.
func (h *EventHandler) onPayerNotice(ctx context.Context, env contracts.Envelope, n contracts.SettlementNotice) error {
	var effects afterCommit
	err := db.WithTx(ctx, h.pool, func(ctx context.Context, tx pgx.Tx) error {
		effects = nil
		first, err := outbox.MarkProcessed(ctx, tx, h.cfg.ConsumerGroup(), env.MessageID)
		if err != nil {
			return err
		}
		if !first {
			return nil
		}

		// Trava o pagamento: duas entregas do mesmo aviso (message_id diferente)
		// se enfileiram aqui e a segunda já o encontra final.
		var (
			status       string
			payerAccount string
			amount       int64
		)
		err = tx.QueryRow(ctx,
			`SELECT status, payer_account, amount_cents FROM payments WHERE end_to_end_id = $1 FOR UPDATE`,
			n.EndToEndID).Scan(&status, &payerAccount, &amount)
		if errors.Is(err, pgx.ErrNoRows) {
			// Não existe pagamento nosso com esse id: o SPI nos avisou de algo que
			// não pedimos. Não há o que fazer além de alertar.
			effects.add(func() { h.violation(ctx, "settlement notice for an unknown payment", n.EndToEndID) })
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock payment: %w", err)
		}

		switch contracts.PaymentStatus(status) {
		case contracts.PaymentPending:
			if n.Status == contracts.TransferSettled {
				return h.completePayer(ctx, tx, n, &effects)
			}
			return h.refundPayer(ctx, tx, n, payerAccount, amount, &effects)

		case contracts.PaymentCompleted:
			if n.Status == contracts.TransferRejected {
				effects.add(func() {
					h.violation(ctx, "rejection notice for a completed payment", n.EndToEndID)
				})
			}
		case contracts.PaymentRefunded, contracts.PaymentRejected:
			// REFUNDED: já devolvido. REJECTED: recusado localmente, nunca chegou ao SPI.
			// Em ambos, um SETTLED é contradição; um REJECTED repetido é só repetição.
			if n.Status == contracts.TransferSettled {
				effects.add(func() {
					h.violation(ctx, "settlement notice for a payment that was not sent", n.EndToEndID, "status", status)
				})
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	effects.run()
	return nil
}

func (h *EventHandler) completePayer(ctx context.Context, tx pgx.Tx, n contracts.SettlementNotice, effects *afterCommit) error {
	if _, err := tx.Exec(ctx, `
		UPDATE payments SET status = 'COMPLETED', completed_at = now(), updated_at = now()
		 WHERE end_to_end_id = $1`, n.EndToEndID); err != nil {
		return fmt.Errorf("complete payment: %w", err)
	}
	effects.add(func() { h.metrics.CountPayment(contracts.PaymentCompleted, "") })
	return nil
}

// refundPayer devolve ao cliente o que foi debitado. Usa o valor do NOSSO
// pagamento (o que realmente debitamos), não o do aviso.
func (h *EventHandler) refundPayer(ctx context.Context, tx pgx.Tx, n contracts.SettlementNotice, payerAccount string, amount int64, effects *afterCommit) error {
	if n.AmountCents != 0 && n.AmountCents != amount {
		effects.add(func() {
			h.violation(ctx, "refund amount differs from the debited amount", n.EndToEndID,
				"debited_cents", amount, "notice_cents", n.AmountCents)
		})
	}
	if err := applyDelta(ctx, tx, payerAccount, n.EndToEndID, amount, "REFUND"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE payments
		   SET status = 'REFUNDED', reason = NULLIF($2::text, ''), completed_at = now(), updated_at = now()
		 WHERE end_to_end_id = $1`, n.EndToEndID, string(n.Reason)); err != nil {
		return fmt.Errorf("refund payment: %w", err)
	}
	effects.add(func() { h.metrics.CountPayment(contracts.PaymentRefunded, n.Reason) })
	return nil
}

// nullTime converte o zero value de time.Time em NULL.
func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
