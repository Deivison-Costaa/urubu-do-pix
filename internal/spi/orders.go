package spi

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
)

// HandleOrder processa uma PaymentOrder (tópico pix.orders): o primeiro passo
// do SPI na SAGA.
//
// Tudo acontece numa única transação:
//
//  1. inbox: message_id já visto -> não faz nada;
//  2. INSERT da transferência com ON CONFLICT DO NOTHING: EndToEndID já
//     conhecido (reenvio do PSP, com outro message_id) -> conta a duplicata e
//     não move dinheiro nem reenvia nada;
//  3. valida a ordem (validateOrder): inválida -> REJECTED, avisa o pagador;
//  4. HOLD: debita a reserva do pagador (um shard, ou vários se nenhum
//     sozinho cobre) se o saldo cobre o valor; senão REJECTED
//     INSUFFICIENT_RESERVE e avisa o pagador;
//  5. com o dinheiro bloqueado, a transferência fica AWAITING_ACCEPT e o
//     CreditRequest (com o prazo) vai para o PSP recebedor pela outbox.
func (s *Service) HandleOrder(ctx context.Context, env contracts.Envelope) error {
	var o contracts.PaymentOrder
	if err := env.Decode(&o); err != nil {
		return messaging.Permanent(err)
	}
	// O EndToEndID do envelope (e chave do registro Kafka) e o do payload
	// precisam ser o mesmo: não há como saber qual dos dois está certo, e
	// gravar a transferência sob a chave errada poderia "queimar" o
	// EndToEndID de outro pagamento.
	if o.EndToEndID == "" || o.EndToEndID != env.EndToEndID {
		return messaging.Permanent(fmt.Errorf("payment order end_to_end_id %q does not match the envelope's %q", o.EndToEndID, env.EndToEndID))
	}
	return s.runTx(ctx, func(ctx context.Context, tx pgx.Tx, eff *effects) error {
		return s.processOrder(ctx, tx, env, o, eff)
	})
}

func (s *Service) processOrder(ctx context.Context, tx pgx.Tx, env contracts.Envelope, o contracts.PaymentOrder, eff *effects) error {
	if first, err := markProcessed(ctx, tx, env); err != nil || !first {
		return err
	}

	t := transfer{
		EndToEndID:     o.EndToEndID,
		PayerISPB:      o.PayerISPB,
		PayerAccount:   o.PayerAccount,
		PayerName:      o.PayerName,
		PayeeISPB:      o.PayeeISPB,
		PayeeAccount:   o.PayeeAccount,
		AmountCents:    o.AmountCents,
		Status:         contracts.TransferAwaitingAccept,
		OrderCreatedAt: orderTime(o, env),
	}

	// Uma ordem inválida já nasce REJECTED (não há dinheiro a bloquear).
	invalid, detail := validateOrder(o)
	if invalid != "" {
		t.Status, t.Reason = contracts.TransferRejected, invalid
	}

	deadline, inserted, err := insertTransfer(ctx, tx, t, s.cfg.AcceptTimeout)
	if err != nil {
		return err
	}
	if !inserted {
		// Duplicata: o EndToEndID já foi tratado. Nada a fazer; o desfecho
		// original já foi (ou será) comunicado ao PSP pelas mensagens do
		// primeiro processamento.
		eff.duplicates++
		s.log.DebugContext(ctx, "duplicate payment order ignored", "end_to_end_id", o.EndToEndID)
		return nil
	}

	if invalid != "" {
		s.log.InfoContext(ctx, "payment order rejected", "end_to_end_id", o.EndToEndID, "reason", string(invalid), "detail", detail)
		eff.transition(contracts.TransferRejected, invalid)
		return notify(ctx, tx, t, contracts.RolePayer, contracts.TransferRejected, invalid, nil)
	}

	// HOLD. O bloqueio é o último passo que mexe numa reserva (o ponto quente
	// do sistema): depois dele só falta enfileirar o CreditRequest. A reserva
	// está dividida em shards, então o lock dura só até o COMMIT e quase nunca
	// disputa com outra transação (ver reserve.go).
	held, path, err := holdReserve(ctx, tx, t.EndToEndID, t.PayerISPB, t.AmountCents, s.shards)
	if err != nil {
		return err
	}
	if !held {
		if _, err := finishTransfer(ctx, tx, t.EndToEndID, contracts.TransferRejected, contracts.ReasonInsufficientReserve); err != nil {
			return err
		}
		s.log.InfoContext(ctx, "payment order rejected", "end_to_end_id", o.EndToEndID,
			"reason", string(contracts.ReasonInsufficientReserve), "payer_ispb", t.PayerISPB, "amount_cents", t.AmountCents)
		eff.transition(contracts.TransferRejected, contracts.ReasonInsufficientReserve)
		return notify(ctx, tx, t, contracts.RolePayer, contracts.TransferRejected, contracts.ReasonInsufficientReserve, nil)
	}

	req := contracts.CreditRequest{
		EndToEndID:     t.EndToEndID,
		PayerISPB:      t.PayerISPB,
		PayerAccount:   t.PayerAccount,
		PayerName:      t.PayerName,
		PayeeISPB:      t.PayeeISPB,
		PayeeAccount:   t.PayeeAccount,
		AmountCents:    t.AmountCents,
		OrderCreatedAt: t.OrderCreatedAt.UTC(),
		Deadline:       deadline.UTC(),
	}
	if err := enqueue(ctx, tx, t.PayeeISPB, contracts.MsgCreditRequest, t.EndToEndID, req); err != nil {
		return err
	}
	eff.hold(path)
	eff.transition(contracts.TransferAwaitingAccept, "")
	s.log.DebugContext(ctx, "payment order held", "end_to_end_id", o.EndToEndID, "amount_cents", t.AmountCents)
	return nil
}

// orderTime é o instante de criação da ordem no PSP pagador. Se o PSP não
// informou (zero), usa o instante do envelope ou, na falta dele, agora: a
// coluna é NOT NULL e a latência fim a fim não pode usar o ano 1.
func orderTime(o contracts.PaymentOrder, env contracts.Envelope) time.Time {
	switch {
	case !o.CreatedAt.IsZero():
		return o.CreatedAt
	case !env.OccurredAt.IsZero():
		return env.OccurredAt
	default:
		return time.Now().UTC()
	}
}
