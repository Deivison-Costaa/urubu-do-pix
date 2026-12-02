package spi

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
)

// HandleResponse processa uma CreditResponse (tópico pix.responses): a decisão
// do PSP recebedor, que fecha a SAGA.
//
// A linha da transferência é travada (SELECT ... FOR UPDATE) antes de qualquer
// decisão, então a resposta, a varredura de prazo e uma resposta repetida são
// serializadas. O que acontece depende do estado em que a transferência está
// agora (guarda de estado):
//
//	AWAITING_ACCEPT + aceite    SETTLE: reserva do recebedor += valor (num shard); SETTLED;
//	                            avisa pagador e recebedor
//	AWAITING_ACCEPT + recusa    RELEASE: devolve o bloqueio ao pagador; REJECTED
//	                            com o motivo do recebedor; avisa os dois
//	SETTLED                     resposta repetida: nada a fazer
//	REJECTED + aceite           o recebedor aceitou tarde, depois do TIMEOUT:
//	                            reenvia a ele o notice REJECTED, para que não
//	                            fique preso em ACCEPTED
//	REJECTED + recusa           nada a fazer (já está rejeitada)
func (s *Service) HandleResponse(ctx context.Context, env contracts.Envelope) error {
	var r contracts.CreditResponse
	if err := env.Decode(&r); err != nil {
		return messaging.Permanent(err)
	}
	if r.EndToEndID == "" || r.EndToEndID != env.EndToEndID {
		return messaging.Permanent(fmt.Errorf("credit response end_to_end_id %q does not match the envelope's %q", r.EndToEndID, env.EndToEndID))
	}
	return s.runTx(ctx, func(ctx context.Context, tx pgx.Tx, eff *effects) error {
		return s.processResponse(ctx, tx, env, r, eff)
	})
}

func (s *Service) processResponse(ctx context.Context, tx pgx.Tx, env contracts.Envelope, r contracts.CreditResponse, eff *effects) error {
	if first, err := markProcessed(ctx, tx, env); err != nil || !first {
		return err
	}

	t, found, err := lockTransfer(ctx, tx, r.EndToEndID)
	if err != nil {
		return err
	}
	if !found {
		// O CreditRequest nasce na mesma transação que cria a transferência,
		// então uma resposta sem transferência não é nossa: ignora.
		s.log.WarnContext(ctx, "credit response for unknown transfer ignored", "end_to_end_id", r.EndToEndID)
		return nil
	}
	// Só o recebedor da transferência pode responder por ela: se a resposta
	// declara um PayeeISPB, ele precisa ser o da transferência. (Um PayeeISPB
	// vazio é tolerado, para não descartar respostas legítimas de um PSP que
	// não preencha o campo.)
	if r.PayeeISPB != "" && r.PayeeISPB != t.PayeeISPB {
		s.log.WarnContext(ctx, "credit response from the wrong participant ignored",
			"end_to_end_id", r.EndToEndID, "payee_ispb", t.PayeeISPB, "response_ispb", r.PayeeISPB)
		return nil
	}

	switch t.Status {
	case contracts.TransferAwaitingAccept:
		deltas := newReserveDeltas(s.shards)
		if r.Accepted {
			if err := settle(ctx, tx, t, deltas, eff); err != nil {
				return err
			}
		} else {
			reason := r.Reason
			if reason == "" {
				// Recusa sem motivo: o único motivo de recusa do recebedor
				// definido nos contratos.
				reason = contracts.ReasonAccountNotFound
			}
			if err := rejectHeld(ctx, tx, t, reason, deltas, eff); err != nil {
				return err
			}
		}
		// O shard da reserva é o último lock antes do commit.
		return deltas.apply(ctx, tx)

	case contracts.TransferSettled:
		if !r.Accepted {
			s.log.WarnContext(ctx, "payee refused an already settled transfer; ignored", "end_to_end_id", t.EndToEndID)
		}
		return nil

	case contracts.TransferRejected:
		if !r.Accepted {
			return nil
		}
		reason := t.Reason
		if reason == "" {
			reason = contracts.ReasonTimeout
		}
		s.log.InfoContext(ctx, "late accept for a rejected transfer; resending the rejection to the payee",
			"end_to_end_id", t.EndToEndID, "reason", string(reason))
		return notify(ctx, tx, t, contracts.RolePayee, contracts.TransferRejected, reason, nil)

	default:
		return fmt.Errorf("transfer %s has unexpected status %q", t.EndToEndID, t.Status)
	}
}
