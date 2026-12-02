package spi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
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

// Os handlers rejeitam mensagens malformadas antes de abrir transação, então
// não precisam de banco: um pool nil nunca é tocado nestes caminhos.
func TestHandleMessagePermanentErrors(t *testing.T) {
	svc := NewService(nil, Config{AcceptTimeout: time.Second}, NewMetrics(nil), nil)
	env := func(typ contracts.MessageType, e2e string, payload any) []byte {
		e, err := contracts.NewEnvelope(typ, e2e, "psp-a", payload)
		require.NoError(t, err)
		b, err := e.Marshal()
		require.NoError(t, err)
		return b
	}
	order := validOrder()

	tests := []struct {
		name  string
		topic string
		value []byte
	}{
		{"nao e json", contracts.TopicOrders, []byte("{not json")},
		{"envelope sem campos obrigatorios", contracts.TopicOrders, []byte(`{"message_id":"x"}`)},
		{"tipo errado para o topico de ordens", contracts.TopicOrders, env(contracts.MsgCreditResponse, order.EndToEndID, contracts.CreditResponse{EndToEndID: order.EndToEndID})},
		{"tipo errado para o topico de respostas", contracts.TopicResponses, env(contracts.MsgPaymentOrder, order.EndToEndID, order)},
		{"tipo desconhecido", contracts.TopicOrders, env("Mystery", order.EndToEndID, order)},
		{"topico inesperado", "pix.other", env(contracts.MsgPaymentOrder, order.EndToEndID, order)},
		{"payload nao e uma ordem", contracts.TopicOrders, []byte(`{"message_id":"m","type":"PaymentOrder","end_to_end_id":"E1","payload":"texto"}`)},
		{"e2e do payload diferente do envelope (ordem)", contracts.TopicOrders, env(contracts.MsgPaymentOrder, "E-outro", order)},
		{"e2e vazio no payload (ordem)", contracts.TopicOrders, env(contracts.MsgPaymentOrder, order.EndToEndID, contracts.PaymentOrder{})},
		{"e2e do payload diferente do envelope (resposta)", contracts.TopicResponses, env(contracts.MsgCreditResponse, "E-outro", contracts.CreditResponse{EndToEndID: order.EndToEndID})},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := svc.HandleMessage(context.Background(), messaging.Message{Topic: tc.topic, Value: tc.value})
			require.Error(t, err)
			assert.True(t, messaging.IsPermanent(err), "deve ir direto para a DLQ: %v", err)
		})
	}
}

func TestTopics(t *testing.T) {
	var names []string
	for _, s := range Topics() {
		names = append(names, s.Name)
		assert.EqualValues(t, 0, s.Partitions, s.Name) // 0 = messaging.DefaultPartitions() (KAFKA_PARTITIONS)
	}
	assert.ElementsMatch(t, []string{
		"pix.orders", "pix.responses", "pix.orders.dlq", "pix.responses.dlq",
		"pix.psp.00000001", "pix.psp.00000002", "pix.psp.00000003",
	}, names)
}

func TestParseLimit(t *testing.T) {
	tests := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"", 1000, false},
		{"1", 1, false},
		{"250", 250, false},
		{"10000", 10000, false},
		{"10001", 10000, false},
		{"999999999", 10000, false},
		{"0", 0, true},
		{"-3", 0, true},
		{"abc", 0, true},
		{"1.5", 0, true},
	}
	for _, tc := range tests {
		got, err := parseLimit(tc.in)
		if tc.wantErr {
			assert.Error(t, err, tc.in)
			continue
		}
		require.NoError(t, err, tc.in)
		assert.Equal(t, tc.want, got, tc.in)
	}
}

// Com TLS ligado, quem não apresenta certificado de auditor/tester recebe 403
// antes de qualquer acesso ao banco (o pool nil nunca é tocado).
func TestHandlerRequiresPeers(t *testing.T) {
	svc := NewService(nil, Config{}, NewMetrics(nil), nil)
	h := svc.Handler(platform.RequirePeers(true, "auditor", "tester"))
	for _, path := range []string{"/internal/v1/audit/snapshot", "/internal/v1/audit/transfers"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, http.StatusForbidden, rec.Code, path)
		var body contracts.ErrorBody
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, contracts.CodeForbidden, body.Error.Code)
	}
}

func TestHandlerRejectsBadTransfersQuery(t *testing.T) {
	svc := NewService(nil, Config{}, NewMetrics(nil), nil)
	h := svc.Handler(platform.RequirePeers(false))
	for _, q := range []string{"limit=0", "limit=abc", "limit=-1", "after=%00x"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/audit/transfers?"+q, nil))
		assert.Equal(t, http.StatusBadRequest, rec.Code, q)
	}
}
