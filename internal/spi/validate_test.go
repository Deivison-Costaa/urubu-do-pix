package spi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

const (
	ispbA = "00000001"
	ispbB = "00000002"
	ispbC = "00000003"
)

func validOrder() contracts.PaymentOrder {
	return contracts.PaymentOrder{
		EndToEndID:   contracts.NewEndToEndID(ispbA, time.Now()),
		PayerISPB:    ispbA,
		PayerAccount: "000001",
		PayerName:    "Cliente A 001",
		PayeeISPB:    ispbB,
		PayeeAccount: "000002",
		PixKey:       "cliente-b-002@urubu.pix",
		AmountCents:  12345,
		CreatedAt:    time.Now().UTC(),
	}
}

func TestValidateOrder(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(o *contracts.PaymentOrder)
		want   contracts.RejectReason
	}{
		{"ordem valida", func(*contracts.PaymentOrder) {}, ""},
		{"outro par de participantes", func(o *contracts.PaymentOrder) {
			o.EndToEndID = contracts.NewEndToEndID(ispbC, time.Now())
			o.PayerISPB, o.PayeeISPB = ispbC, ispbA
		}, ""},
		{"e2e vazio", func(o *contracts.PaymentOrder) { o.EndToEndID = "" }, contracts.ReasonInvalidOrder},
		{"e2e curto", func(o *contracts.PaymentOrder) { o.EndToEndID = "E123" }, contracts.ReasonInvalidOrder},
		{"e2e com caractere invalido", func(o *contracts.PaymentOrder) { o.EndToEndID = o.EndToEndID[:31] + "-" }, contracts.ReasonInvalidOrder},
		{"valor zero", func(o *contracts.PaymentOrder) { o.AmountCents = 0 }, contracts.ReasonInvalidOrder},
		{"valor negativo", func(o *contracts.PaymentOrder) { o.AmountCents = -5 }, contracts.ReasonInvalidOrder},
		{"pagador desconhecido", func(o *contracts.PaymentOrder) {
			o.PayerISPB = "99999999"
			o.EndToEndID = contracts.NewEndToEndID("99999999", time.Now())
		}, contracts.ReasonUnknownParticipant},
		{"recebedor desconhecido", func(o *contracts.PaymentOrder) { o.PayeeISPB = "99999999" }, contracts.ReasonUnknownParticipant},
		{"recebedor vazio", func(o *contracts.PaymentOrder) { o.PayeeISPB = "" }, contracts.ReasonUnknownParticipant},
		{"pagador igual ao recebedor", func(o *contracts.PaymentOrder) { o.PayeeISPB = o.PayerISPB }, contracts.ReasonInvalidOrder},
		{"ispb do pagador diferente do e2e", func(o *contracts.PaymentOrder) { o.PayerISPB = ispbC }, contracts.ReasonInvalidOrder},
		// Vários defeitos: vale o primeiro da lista de regras.
		{"valor invalido e participante desconhecido", func(o *contracts.PaymentOrder) {
			o.AmountCents = 0
			o.PayeeISPB = "99999999"
		}, contracts.ReasonInvalidOrder},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := validOrder()
			tc.mutate(&o)
			got, detail := validateOrder(o)
			assert.Equal(t, tc.want, got)
			if tc.want != "" {
				assert.NotEmpty(t, detail)
			}
		})
	}
}
