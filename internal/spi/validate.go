package spi

import (
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// validateOrder aplica as regras de negócio que não dependem do estado do
// banco. Devolve o motivo da rejeição (vazio se a ordem é válida) e um
// detalhe para o log. As regras, em ordem:
//
//  1. EndToEndID no formato do Pix e valor positivo        -> INVALID_ORDER
//  2. pagador e recebedor são participantes conhecidos      -> UNKNOWN_PARTICIPANT
//  3. pagador e recebedor são diferentes (transferência no
//     mesmo PSP é interna e nunca passa pelo SPI)           -> INVALID_ORDER
//  4. o ISPB do pagador confere com o embutido no EndToEndID -> INVALID_ORDER
//
// A ordem importa só para decidir QUAL motivo uma ordem com vários defeitos
// recebe; qualquer defeito rejeita a ordem.
func validateOrder(o contracts.PaymentOrder) (contracts.RejectReason, string) {
	if !contracts.IsEndToEndID(o.EndToEndID) {
		return contracts.ReasonInvalidOrder, "malformed end_to_end_id"
	}
	if o.AmountCents <= 0 {
		return contracts.ReasonInvalidOrder, "amount must be positive"
	}
	if _, ok := contracts.ParticipantByISPB(o.PayerISPB); !ok {
		return contracts.ReasonUnknownParticipant, "unknown payer ispb"
	}
	if _, ok := contracts.ParticipantByISPB(o.PayeeISPB); !ok {
		return contracts.ReasonUnknownParticipant, "unknown payee ispb"
	}
	if o.PayerISPB == o.PayeeISPB {
		return contracts.ReasonInvalidOrder, "payer and payee are the same participant"
	}
	if ispb, _ := contracts.ISPBFromEndToEndID(o.EndToEndID); ispb != o.PayerISPB {
		return contracts.ReasonInvalidOrder, "payer ispb does not match the end_to_end_id"
	}
	return "", ""
}

// isKnownParticipant informa se ispb é um participante do arranjo (e portanto
// tem um tópico pix.psp.<ISPB> para receber notificações).
func isKnownParticipant(ispb string) bool {
	_, ok := contracts.ParticipantByISPB(ispb)
	return ok
}
