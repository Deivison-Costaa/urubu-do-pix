//go:build integration

package psp

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
)

// consumerEnv é o consumidor do PSP A (ISPB 00000001) sobre um banco real, sem Kafka:
// os testes chamam o handler diretamente, como o consumer faria.
type consumerEnv struct {
	pool    *pgxpool.Pool
	cfg     Config
	store   *PGStore
	reg     *prometheus.Registry
	metrics *Metrics
	h       *EventHandler
}

func newConsumerEnv(t *testing.T) *consumerEnv {
	t.Helper()
	pool, cfg := newPSPDB(t, 5, 1_000_000)
	reg := prometheus.NewRegistry()
	metrics := NewMetrics(reg, cfg.ISPB)
	return &consumerEnv{
		pool: pool, cfg: cfg, store: NewPGStore(pool, cfg.ISPB, cfg.ServiceName()),
		reg: reg, metrics: metrics, h: NewEventHandler(pool, cfg, metrics, nil),
	}
}

func (e *consumerEnv) violations(t *testing.T) float64 {
	return metricSum(t, e.reg, "psp_protocol_violations_total", nil)
}

func newE2E() string { return contracts.NewEndToEndID("00000002", time.Now()) }

func mustEnv(t *testing.T, typ contracts.MessageType, e2e string, payload any) contracts.Envelope {
	t.Helper()
	env, err := contracts.NewEnvelope(typ, e2e, "spi", payload)
	require.NoError(t, err)
	return env
}

// creditRequest: o PSP B (00000002) pede ao nosso (00000001) para creditar a conta payee.
func creditRequest(e2e, payee string, amount int64) contracts.CreditRequest {
	return contracts.CreditRequest{
		EndToEndID: e2e, PayerISPB: "00000002", PayerAccount: "000007", PayerName: "Cliente B 007",
		PayeeISPB: "00000001", PayeeAccount: payee, AmountCents: amount,
		OrderCreatedAt: time.Now().Add(-50 * time.Millisecond), Deadline: time.Now().Add(10 * time.Second),
	}
}

func notice(e2e string, role contracts.Role, status contracts.TransferStatus, payee string, amount int64) contracts.SettlementNotice {
	now := time.Now()
	return contracts.SettlementNotice{
		EndToEndID: e2e, Role: role, Status: status,
		PayerISPB: "00000002", PayerAccount: "000007", PayeeISPB: "00000001", PayeeAccount: payee,
		AmountCents: amount, OrderCreatedAt: now.Add(-100 * time.Millisecond), SettledAt: &now,
	}
}

type inboundState struct {
	Status   string
	Reason   string
	Credited bool
}

func (e *consumerEnv) inbound(t *testing.T, e2e string) (inboundState, bool) {
	t.Helper()
	var s inboundState
	err := e.pool.QueryRow(context.Background(),
		`SELECT status, COALESCE(reason, ''), credited_at IS NOT NULL FROM inbound_payments WHERE end_to_end_id = $1`, e2e,
	).Scan(&s.Status, &s.Reason, &s.Credited)
	if err != nil {
		return inboundState{}, false
	}
	return s, true
}

// deliver entrega o mesmo envelope n vezes, de várias goroutines ao mesmo tempo.
func deliver(t *testing.T, h *EventHandler, n, parallel int, makeEnv func(i int) contracts.Envelope) {
	t.Helper()
	var wg sync.WaitGroup
	sem := make(chan struct{}, parallel)
	for i := range n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			assert.NoError(t, h.HandleEnvelope(context.Background(), makeEnv(i)))
		})
	}
	wg.Wait()
}

// ---------------------------------------------------------------- CreditRequest

func TestCreditRequestAcceptsWithoutCrediting(t *testing.T) {
	e := newConsumerEnv(t)
	e2e := newE2E()
	env := mustEnv(t, contracts.MsgCreditRequest, e2e, creditRequest(e2e, "000003", 5_000))

	require.NoError(t, e.h.HandleEnvelope(ctxT(t), env))

	st, ok := e.inbound(t, e2e)
	require.True(t, ok)
	assert.Equal(t, "ACCEPTED", st.Status)
	assert.False(t, st.Credited)
	assert.Equal(t, int64(1_000_000), balanceOf(t, e.pool, "000003"), "aceitar não credita")

	recs := readOutbox(t, e.pool)
	require.Len(t, recs, 1)
	assert.Equal(t, contracts.TopicResponses, recs[0].Topic)
	assert.Equal(t, e2e, recs[0].Key)
	assert.Equal(t, contracts.MsgCreditResponse, recs[0].Env.Type)
	var resp contracts.CreditResponse
	require.NoError(t, recs[0].Env.Decode(&resp))
	assert.Equal(t, contracts.CreditResponse{EndToEndID: e2e, PayeeISPB: "00000001", Accepted: true}, resp)

	// Entrega repetida (mesmo message_id) e reenvio do SPI (outro message_id): nada muda.
	require.NoError(t, e.h.HandleEnvelope(ctxT(t), env))
	again := mustEnv(t, contracts.MsgCreditRequest, e2e, creditRequest(e2e, "000003", 5_000))
	require.NoError(t, e.h.HandleEnvelope(ctxT(t), again))
	assert.Len(t, readOutbox(t, e.pool), 1, "uma única resposta ao SPI")
	assert.Equal(t, 1, scalar[int](t, e.pool, `SELECT count(*) FROM inbound_payments`))
}

func TestCreditRequestRejections(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(r *contracts.CreditRequest)
		reason contracts.RejectReason
	}{
		{"conta inexistente", func(r *contracts.CreditRequest) { r.PayeeAccount = "999999" }, contracts.ReasonAccountNotFound},
		{"prazo vencido", func(r *contracts.CreditRequest) { r.Deadline = time.Now().Add(-time.Second) }, contracts.ReasonTimeout},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newConsumerEnv(t)
			e2e := newE2E()
			req := creditRequest(e2e, "000003", 5_000)
			tc.mutate(&req)

			require.NoError(t, e.h.HandleEnvelope(ctxT(t), mustEnv(t, contracts.MsgCreditRequest, e2e, req)))

			st, ok := e.inbound(t, e2e)
			require.True(t, ok)
			assert.Equal(t, "REJECTED", st.Status)
			assert.Equal(t, string(tc.reason), st.Reason)
			recs := readOutbox(t, e.pool)
			require.Len(t, recs, 1)
			var resp contracts.CreditResponse
			require.NoError(t, recs[0].Env.Decode(&resp))
			assert.False(t, resp.Accepted)
			assert.Equal(t, tc.reason, resp.Reason)
			assert.Equal(t, int64(1_000_000), balanceOf(t, e.pool, "000003"))
		})
	}
}

// ---------------------------------------------------------------- SettlementNotice PAYEE

func TestPayeeSettledCreditsExactlyOnceUnderRedelivery(t *testing.T) {
	e := newConsumerEnv(t)
	e2e := newE2E()
	require.NoError(t, e.h.HandleEnvelope(ctxT(t), mustEnv(t, contracts.MsgCreditRequest, e2e, creditRequest(e2e, "000003", 5_000))))
	settled := mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferSettled, "000003", 5_000))

	// 100 entregas da MESMA mensagem (mesmo message_id), 10 por vez.
	deliver(t, e.h, 100, 10, func(int) contracts.Envelope { return settled })
	assert.Equal(t, int64(1_005_000), balanceOf(t, e.pool, "000003"))

	// 100 entregas do mesmo fato com message_ids DIFERENTES (o SPI reenviando).
	deliver(t, e.h, 100, 10, func(int) contracts.Envelope {
		return mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferSettled, "000003", 5_000))
	})

	assert.Equal(t, int64(1_005_000), balanceOf(t, e.pool, "000003"), "creditou uma única vez")
	assert.Equal(t, 1, ledgerCount(t, e.pool, "CREDIT", e2e))
	st, _ := e.inbound(t, e2e)
	assert.Equal(t, inboundState{Status: "COMPLETED", Credited: true}, st)
	assert.Equal(t, float64(1), metricSum(t, e.reg, "pix_e2e_latency_seconds", map[string]string{"payer_ispb": "00000002", "payee_ispb": "00000001"}),
		"a latência é observada uma vez")
	assert.Zero(t, e.violations(t), "repetição não é violação")
	requireConsistent(t, e.pool)
}

func TestPayeeSettledWithoutPriorCreditRequestCredits(t *testing.T) {
	e := newConsumerEnv(t)
	e2e := newE2E()

	deliver(t, e.h, 20, 5, func(int) contracts.Envelope {
		return mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferSettled, "000002", 7_000))
	})

	assert.Equal(t, int64(1_007_000), balanceOf(t, e.pool, "000002"), "o SPI já moveu a reserva: creditamos")
	st, ok := e.inbound(t, e2e)
	require.True(t, ok)
	assert.Equal(t, "COMPLETED", st.Status)
	assert.Equal(t, 1, ledgerCount(t, e.pool, "CREDIT", e2e))
	assert.Zero(t, e.violations(t))
	requireConsistent(t, e.pool)
}

func TestPayeeSettledAfterRejectionCreditsAndCountsViolation(t *testing.T) {
	e := newConsumerEnv(t)
	e2e := newE2E()
	late := creditRequest(e2e, "000003", 5_000)
	late.Deadline = time.Now().Add(-time.Second)
	require.NoError(t, e.h.HandleEnvelope(ctxT(t), mustEnv(t, contracts.MsgCreditRequest, e2e, late)))
	st, _ := e.inbound(t, e2e)
	require.Equal(t, "REJECTED", st.Status)

	deliver(t, e.h, 10, 5, func(int) contracts.Envelope {
		return mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferSettled, "000003", 5_000))
	})

	assert.Equal(t, int64(1_005_000), balanceOf(t, e.pool, "000003"), "o SPI é a autoridade")
	st, _ = e.inbound(t, e2e)
	assert.Equal(t, inboundState{Status: "COMPLETED", Credited: true}, st)
	assert.Equal(t, float64(1), e.violations(t), "uma violação, mesmo com 10 entregas")
	requireConsistent(t, e.pool)
}

func TestPayeeSettledForUnknownAccountGoesToDLQ(t *testing.T) {
	e := newConsumerEnv(t)
	e2e := newE2E()
	env := mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferSettled, "999999", 5_000))

	err := e.h.HandleEnvelope(ctxT(t), env)

	require.Error(t, err)
	assert.True(t, messaging.IsPermanent(err), "sem conta não adianta repetir")
	assert.Equal(t, float64(1), e.violations(t))
	_, ok := e.inbound(t, e2e)
	assert.False(t, ok, "a transação foi desfeita")
	assert.Equal(t, int64(5_000_000), totalBalance(t, e.pool))
	requireConsistent(t, e.pool)
}

func TestPayeeSettledWithDifferentAmountIsRefused(t *testing.T) {
	e := newConsumerEnv(t)
	e2e := newE2E()
	require.NoError(t, e.h.HandleEnvelope(ctxT(t), mustEnv(t, contracts.MsgCreditRequest, e2e, creditRequest(e2e, "000003", 5_000))))

	err := e.h.HandleEnvelope(ctxT(t),
		mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferSettled, "000003", 9_999)))

	require.Error(t, err)
	assert.True(t, messaging.IsPermanent(err))
	assert.Equal(t, int64(1_000_000), balanceOf(t, e.pool, "000003"), "valor contraditório nunca é creditado")
	st, _ := e.inbound(t, e2e)
	assert.Equal(t, "ACCEPTED", st.Status)
	assert.Equal(t, float64(1), e.violations(t))
}

func TestPayeeRejectedNeverMovesMoney(t *testing.T) {
	t.Run("aceito vira rejeitado", func(t *testing.T) {
		e := newConsumerEnv(t)
		e2e := newE2E()
		require.NoError(t, e.h.HandleEnvelope(ctxT(t), mustEnv(t, contracts.MsgCreditRequest, e2e, creditRequest(e2e, "000003", 5_000))))
		n := notice(e2e, contracts.RolePayee, contracts.TransferRejected, "000003", 5_000)
		n.Reason = contracts.ReasonTimeout

		deliver(t, e.h, 20, 5, func(int) contracts.Envelope { return mustEnv(t, contracts.MsgSettlementNotice, e2e, n) })

		st, _ := e.inbound(t, e2e)
		assert.Equal(t, inboundState{Status: "REJECTED", Reason: "TIMEOUT"}, st)
		assert.Equal(t, int64(1_000_000), balanceOf(t, e.pool, "000003"))
		assert.Zero(t, e.violations(t))
		requireConsistent(t, e.pool)
	})

	t.Run("inexistente é gravado como rejeitado", func(t *testing.T) {
		e := newConsumerEnv(t)
		e2e := newE2E()

		require.NoError(t, e.h.HandleEnvelope(ctxT(t),
			mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferRejected, "000003", 5_000))))

		st, ok := e.inbound(t, e2e)
		require.True(t, ok)
		assert.Equal(t, "REJECTED", st.Status)
		assert.Equal(t, int64(1_000_000), balanceOf(t, e.pool, "000003"))
		assert.Zero(t, e.violations(t))
	})

	t.Run("completo e depois rejeitado é violação sem mexer no saldo", func(t *testing.T) {
		e := newConsumerEnv(t)
		e2e := newE2E()
		require.NoError(t, e.h.HandleEnvelope(ctxT(t), mustEnv(t, contracts.MsgCreditRequest, e2e, creditRequest(e2e, "000003", 5_000))))
		require.NoError(t, e.h.HandleEnvelope(ctxT(t),
			mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferSettled, "000003", 5_000))))

		require.NoError(t, e.h.HandleEnvelope(ctxT(t),
			mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferRejected, "000003", 5_000))))

		st, _ := e.inbound(t, e2e)
		assert.Equal(t, "COMPLETED", st.Status)
		assert.Equal(t, int64(1_005_000), balanceOf(t, e.pool, "000003"))
		assert.Equal(t, float64(1), e.violations(t))
		requireConsistent(t, e.pool)
	})

	t.Run("rejeitado e depois liquidado: o SPI vence", func(t *testing.T) {
		e := newConsumerEnv(t)
		e2e := newE2E()
		require.NoError(t, e.h.HandleEnvelope(ctxT(t),
			mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferRejected, "000003", 5_000))))
		require.NoError(t, e.h.HandleEnvelope(ctxT(t),
			mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferSettled, "000003", 5_000))))

		assert.Equal(t, int64(1_005_000), balanceOf(t, e.pool, "000003"))
		assert.Equal(t, float64(1), e.violations(t))
	})
}

// ---------------------------------------------------------------- SettlementNotice PAYER

// pendingPayment cria, pelo caminho real de débito, um pagamento PENDING do pagador.
func (e *consumerEnv) pendingPayment(t *testing.T, owner, key string, amount int64) Payment {
	t.Helper()
	payer := mustAccount(t, e.store, owner)
	res, err := e.store.CreateExternal(ctxT(t), newPaymentFor(e.cfg, payer, key, amount), payer)
	require.NoError(t, err)
	require.Equal(t, contracts.PaymentPending, res.Payment.Status)
	return res.Payment
}

func (e *consumerEnv) payment(t *testing.T, e2e string) (status, reason string, completed bool) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(context.Background(),
		`SELECT status, COALESCE(reason, ''), completed_at IS NOT NULL FROM payments WHERE end_to_end_id = $1`, e2e,
	).Scan(&status, &reason, &completed))
	return
}

func payerNotice(p Payment, status contracts.TransferStatus, reason contracts.RejectReason) contracts.SettlementNotice {
	n := notice(p.EndToEndID, contracts.RolePayer, status, p.PayeeAccount, p.AmountCents)
	n.PayerISPB, n.PayerAccount = "00000001", p.PayerAccount
	n.PayeeISPB = "00000002"
	n.Reason = reason
	return n
}

func TestPayerSettledCompletesOnce(t *testing.T) {
	e := newConsumerEnv(t)
	p := e.pendingPayment(t, "cliente-a-001", "k1", 30_000)
	require.Equal(t, int64(970_000), balanceOf(t, e.pool, "000001"))
	n := payerNotice(p, contracts.TransferSettled, "")
	same := mustEnv(t, contracts.MsgSettlementNotice, p.EndToEndID, n)

	deliver(t, e.h, 50, 10, func(int) contracts.Envelope { return same })
	deliver(t, e.h, 50, 10, func(int) contracts.Envelope { return mustEnv(t, contracts.MsgSettlementNotice, p.EndToEndID, n) })

	status, _, completed := e.payment(t, p.EndToEndID)
	assert.Equal(t, "COMPLETED", status)
	assert.True(t, completed)
	assert.Equal(t, int64(970_000), balanceOf(t, e.pool, "000001"), "liquidar não mexe no saldo do pagador")
	assert.Equal(t, float64(1), metricSum(t, e.reg, "pix_payments_total", map[string]string{"status": "COMPLETED"}))
	assert.Zero(t, e.violations(t))
	requireConsistent(t, e.pool)
}

func TestPayerRejectedRefundsExactlyOnce(t *testing.T) {
	e := newConsumerEnv(t)
	p := e.pendingPayment(t, "cliente-a-001", "k1", 30_000)
	n := payerNotice(p, contracts.TransferRejected, contracts.ReasonAccountNotFound)
	same := mustEnv(t, contracts.MsgSettlementNotice, p.EndToEndID, n)

	deliver(t, e.h, 100, 10, func(int) contracts.Envelope { return same })
	deliver(t, e.h, 100, 10, func(int) contracts.Envelope { return mustEnv(t, contracts.MsgSettlementNotice, p.EndToEndID, n) })

	status, reason, completed := e.payment(t, p.EndToEndID)
	assert.Equal(t, "REFUNDED", status)
	assert.Equal(t, "ACCOUNT_NOT_FOUND", reason)
	assert.True(t, completed)
	assert.Equal(t, int64(1_000_000), balanceOf(t, e.pool, "000001"), "devolveu uma única vez")
	assert.Equal(t, 1, ledgerCount(t, e.pool, "REFUND", p.EndToEndID))
	assert.Equal(t, float64(1), metricSum(t, e.reg, "pix_payments_total", map[string]string{"status": "REFUNDED", "reason": "ACCOUNT_NOT_FOUND"}))
	assert.Zero(t, e.violations(t))
	requireConsistent(t, e.pool)
}

func TestPayerNoticeContradictionsAreViolations(t *testing.T) {
	t.Run("rejeitado depois de liquidado", func(t *testing.T) {
		e := newConsumerEnv(t)
		p := e.pendingPayment(t, "cliente-a-001", "k1", 30_000)
		require.NoError(t, e.h.HandleEnvelope(ctxT(t), mustEnv(t, contracts.MsgSettlementNotice, p.EndToEndID, payerNotice(p, contracts.TransferSettled, ""))))

		require.NoError(t, e.h.HandleEnvelope(ctxT(t), mustEnv(t, contracts.MsgSettlementNotice, p.EndToEndID, payerNotice(p, contracts.TransferRejected, contracts.ReasonTimeout))))

		status, _, _ := e.payment(t, p.EndToEndID)
		assert.Equal(t, "COMPLETED", status)
		assert.Equal(t, int64(970_000), balanceOf(t, e.pool, "000001"), "sem devolução")
		assert.Equal(t, float64(1), e.violations(t))
	})
	t.Run("liquidado depois de devolvido", func(t *testing.T) {
		e := newConsumerEnv(t)
		p := e.pendingPayment(t, "cliente-a-001", "k1", 30_000)
		require.NoError(t, e.h.HandleEnvelope(ctxT(t), mustEnv(t, contracts.MsgSettlementNotice, p.EndToEndID, payerNotice(p, contracts.TransferRejected, contracts.ReasonTimeout))))

		require.NoError(t, e.h.HandleEnvelope(ctxT(t), mustEnv(t, contracts.MsgSettlementNotice, p.EndToEndID, payerNotice(p, contracts.TransferSettled, ""))))

		status, _, _ := e.payment(t, p.EndToEndID)
		assert.Equal(t, "REFUNDED", status)
		assert.Equal(t, int64(1_000_000), balanceOf(t, e.pool, "000001"))
		assert.Equal(t, float64(1), e.violations(t))
	})
	t.Run("pagamento inexistente", func(t *testing.T) {
		e := newConsumerEnv(t)
		e2e := newE2E()
		n := notice(e2e, contracts.RolePayer, contracts.TransferRejected, "000007", 1_000)
		n.PayerISPB, n.PayerAccount = "00000001", "000001"

		deliver(t, e.h, 3, 1, func(int) contracts.Envelope { return mustEnv(t, contracts.MsgSettlementNotice, e2e, n) })

		assert.Equal(t, int64(5_000_000), totalBalance(t, e.pool), "nenhum dinheiro devolvido a quem não pagou")
		assert.Equal(t, float64(3), e.violations(t), "cada message_id distinto é um aviso distinto")
		requireConsistent(t, e.pool)
	})
}

// ---------------------------------------------------------------- Handle (envelope cru)

func TestHandleRejectsUnprocessableMessagesAsPermanent(t *testing.T) {
	e := newConsumerEnv(t)
	e2e := newE2E()
	good := creditRequest(e2e, "000003", 1_000)
	wrongISPB := good
	wrongISPB.PayeeISPB = "00000003"
	mismatch := good
	mismatch.EndToEndID = "Eoutro"

	raw := func(env contracts.Envelope) []byte {
		b, err := json.Marshal(env)
		require.NoError(t, err)
		return b
	}
	badStatus := notice(e2e, contracts.RolePayee, "WAITING", "000003", 1_000)
	badRole := notice(e2e, "BOSS", contracts.TransferSettled, "000003", 1_000)
	noAmount := notice(e2e, contracts.RolePayee, contracts.TransferSettled, "000003", 0)
	zeroCredit := good
	zeroCredit.AmountCents = 0
	noAccount := good
	noAccount.PayeeAccount = ""

	tests := []struct {
		name  string
		value []byte
	}{
		{"json quebrado", []byte("{not json")},
		{"envelope sem campos", []byte(`{"message_id":"x"}`)},
		{"tipo desconhecido", raw(mustEnv(t, "Bogus", e2e, good))},
		{"payload quebrado", raw(contracts.Envelope{MessageID: uuid.NewString(), Type: contracts.MsgCreditRequest, EndToEndID: e2e, Payload: json.RawMessage(`"oops"`)})},
		{"endereçado a outro PSP", raw(mustEnv(t, contracts.MsgCreditRequest, e2e, wrongISPB))},
		{"e2e do payload diverge do envelope", raw(mustEnv(t, contracts.MsgCreditRequest, e2e, mismatch))},
		{"status inválido", raw(mustEnv(t, contracts.MsgSettlementNotice, e2e, badStatus))},
		{"papel inválido", raw(mustEnv(t, contracts.MsgSettlementNotice, e2e, badRole))},
		{"aviso sem valor", raw(mustEnv(t, contracts.MsgSettlementNotice, e2e, noAmount))},
		{"pedido de crédito sem valor", raw(mustEnv(t, contracts.MsgCreditRequest, e2e, zeroCredit))},
		{"pedido de crédito sem conta", raw(mustEnv(t, contracts.MsgCreditRequest, e2e, noAccount))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := e.h.Handle(ctxT(t), messaging.Message{Topic: "pix.psp.00000001", Key: e2e, Value: tc.value})
			require.Error(t, err)
			assert.True(t, messaging.IsPermanent(err), "deve ir direto para a DLQ: %v", err)
		})
	}
	assert.Equal(t, int64(5_000_000), totalBalance(t, e.pool))
	assert.Zero(t, scalar[int](t, e.pool, `SELECT count(*) FROM inbound_payments`))

	// E uma mensagem boa, pelo caminho cru, funciona.
	b := raw(mustEnv(t, contracts.MsgCreditRequest, e2e, good))
	require.NoError(t, e.h.Handle(ctxT(t), messaging.Message{Topic: "pix.psp.00000001", Key: e2e, Value: b}))
}

// ---------------------------------------------------------------- mistura: conservação

// Muitos pagamentos, avisos fora de ordem e repetidos: no fim todo centavo
// está no lugar e as invariantes do PSP fecham.
func TestMixedRedeliveryKeepsInvariants(t *testing.T) {
	e := newConsumerEnv(t)
	const n = 12
	var (
		payments []Payment
		inbound  []string
		wantSum  = int64(5_000_000)
		envs     []contracts.Envelope
	)
	for i := range n {
		p := e.pendingPayment(t, "cliente-a-001", fmt.Sprintf("mix-%d", i), 10_000)
		payments = append(payments, p)
		wantSum -= 10_000 // saiu para o SPI
		status, reason := contracts.TransferSettled, contracts.RejectReason("")
		if i%3 == 0 {
			status, reason = contracts.TransferRejected, contracts.ReasonTimeout
			wantSum += 10_000 // devolvido
		}
		envs = append(envs, mustEnv(t, contracts.MsgSettlementNotice, p.EndToEndID, payerNotice(p, status, reason)))

		// Entradas: aceita, e depois liquida (credita) ou rejeita.
		in := newE2E()
		inbound = append(inbound, in)
		require.NoError(t, e.h.HandleEnvelope(ctxT(t), mustEnv(t, contracts.MsgCreditRequest, in, creditRequest(in, "000004", 2_000))))
		if i%2 == 0 {
			envs = append(envs, mustEnv(t, contracts.MsgSettlementNotice, in, notice(in, contracts.RolePayee, contracts.TransferSettled, "000004", 2_000)))
			wantSum += 2_000
		} else {
			envs = append(envs, mustEnv(t, contracts.MsgSettlementNotice, in, notice(in, contracts.RolePayee, contracts.TransferRejected, "000004", 2_000)))
		}
	}

	// Cada aviso entregue 5 vezes, embaralhado, em paralelo.
	var all []contracts.Envelope
	for range 5 {
		all = append(all, envs...)
	}
	rand.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	deliver(t, e.h, len(all), 16, func(i int) contracts.Envelope { return all[i] })

	assert.Equal(t, wantSum, totalBalance(t, e.pool))
	assert.Zero(t, e.violations(t))
	requireConsistent(t, e.pool)
	for i, p := range payments {
		status, _, _ := e.payment(t, p.EndToEndID)
		want := "COMPLETED"
		if i%3 == 0 {
			want = "REFUNDED"
		}
		assert.Equal(t, want, status)
	}
	for i, in := range inbound {
		st, _ := e.inbound(t, in)
		want := "COMPLETED"
		if i%2 != 0 {
			want = "REJECTED"
		}
		assert.Equal(t, want, st.Status)
	}
}
