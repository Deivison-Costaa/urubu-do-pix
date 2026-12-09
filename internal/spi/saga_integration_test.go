//go:build integration

package spi

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
)

// 1. Ordem válida -> AWAITING_ACCEPT, hold debitado, CreditRequest na outbox
// para o tópico do recebedor.
func TestValidOrderHoldsReserveAndRequestsCredit(t *testing.T) {
	e := newEnv(t)
	o := newOrder(ispbA, ispbB, 10_000)
	before := time.Now()
	require.NoError(t, e.place(o))

	tr := e.getTransfer(o.EndToEndID)
	assert.Equal(t, contracts.TransferAwaitingAccept, tr.Status)
	assert.Empty(t, tr.Reason)
	assert.Equal(t, o.PayerISPB, tr.PayerISPB)
	assert.Equal(t, o.PayerAccount, tr.PayerAccount)
	assert.Equal(t, o.PayerName, tr.PayerName)
	assert.Equal(t, o.PayeeISPB, tr.PayeeISPB)
	assert.Equal(t, o.PayeeAccount, tr.PayeeAccount)
	assert.EqualValues(t, 10_000, tr.AmountCents)
	assert.WithinDuration(t, o.CreatedAt, tr.OrderCreatedAt, time.Millisecond)
	assert.Nil(t, tr.SettledAt)
	require.NotNil(t, tr.AcceptDeadline)
	assert.WithinDuration(t, before.Add(e.cfg.AcceptTimeout), *tr.AcceptDeadline, 5*time.Second)

	// O hold saiu da reserva do pagador; a do recebedor não mudou.
	assert.Equal(t, initialReserveCents-10_000, e.reserve(ispbA))
	assert.Equal(t, initialReserveCents, e.reserve(ispbB))
	assert.Equal(t, initialReserveCents, e.reserve(ispbC))
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerHold))
	assert.EqualValues(t, -10_000, e.ledgerSum(o.EndToEndID, ledgerHold))
	assert.Zero(t, e.ledgerCount(o.EndToEndID, ledgerSettle)+e.ledgerCount(o.EndToEndID, ledgerRelease))

	// Exatamente um CreditRequest, no tópico do recebedor, com todos os campos.
	msgs := e.outboxOf(o.EndToEndID)
	require.Len(t, msgs, 1)
	m := msgs[0]
	assert.Equal(t, "pix.psp."+ispbB, m.Topic)
	assert.Equal(t, o.EndToEndID, m.Key)
	assert.Equal(t, "spi", m.Env.Source)
	assert.Equal(t, o.EndToEndID, m.Env.EndToEndID)
	req := m.request(t)
	assert.Equal(t, contracts.CreditRequest{
		EndToEndID:     o.EndToEndID,
		PayerISPB:      ispbA,
		PayerAccount:   o.PayerAccount,
		PayerName:      o.PayerName,
		PayeeISPB:      ispbB,
		PayeeAccount:   o.PayeeAccount,
		AmountCents:    10_000,
		OrderCreatedAt: req.OrderCreatedAt, // comparado abaixo, com tolerância
		Deadline:       req.Deadline,
	}, req)
	assert.WithinDuration(t, o.CreatedAt, req.OrderCreatedAt, time.Millisecond)
	assert.WithinDuration(t, *tr.AcceptDeadline, req.Deadline, time.Millisecond, "the request carries the stored deadline")

	assert.EqualValues(t, 1, e.transfersMetric(contracts.TransferAwaitingAccept, ""))
	snap := e.assertConserved()
	assert.EqualValues(t, 10_000, snap.HeldCents)
	e.assertLedgerMatchesReserves()
}

// 2. Aceite -> SETTLED, reserva do recebedor creditada, 2 notices; resposta
// repetida não muda nada.
func TestAcceptSettlesAndNotifiesBoth(t *testing.T) {
	e := newEnv(t)
	o := newOrder(ispbA, ispbB, 25_000)
	require.NoError(t, e.place(o))
	require.NoError(t, e.accept(o))

	tr := e.getTransfer(o.EndToEndID)
	assert.Equal(t, contracts.TransferSettled, tr.Status)
	assert.Empty(t, tr.Reason)
	require.NotNil(t, tr.SettledAt)

	assert.Equal(t, initialReserveCents-25_000, e.reserve(ispbA))
	assert.Equal(t, initialReserveCents+25_000, e.reserve(ispbB))
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerHold))
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerSettle))
	assert.EqualValues(t, 25_000, e.ledgerSum(o.EndToEndID, ledgerSettle))
	assert.Zero(t, e.ledgerCount(o.EndToEndID, ledgerRelease))

	notices := e.notices(o.EndToEndID)
	require.Len(t, notices, 2)
	payer := noticeFor(t, notices, contracts.RolePayer)
	payee := noticeFor(t, notices, contracts.RolePayee)
	assert.Equal(t, "pix.psp."+ispbA, payer.Topic)
	assert.Equal(t, "pix.psp."+ispbB, payee.Topic)
	for _, n := range []noticeAt{payer, payee} {
		assert.Equal(t, "spi", n.Env.Source)
		assert.Equal(t, contracts.TransferSettled, n.Notice.Status)
		assert.Empty(t, n.Notice.Reason)
		assert.Equal(t, o.EndToEndID, n.Notice.EndToEndID)
		assert.Equal(t, ispbA, n.Notice.PayerISPB)
		assert.Equal(t, o.PayerAccount, n.Notice.PayerAccount)
		assert.Equal(t, ispbB, n.Notice.PayeeISPB)
		assert.Equal(t, o.PayeeAccount, n.Notice.PayeeAccount)
		assert.EqualValues(t, 25_000, n.Notice.AmountCents)
		assert.WithinDuration(t, o.CreatedAt, n.Notice.OrderCreatedAt, time.Millisecond)
		require.NotNil(t, n.Notice.SettledAt)
		assert.WithinDuration(t, *tr.SettledAt, *n.Notice.SettledAt, time.Millisecond)
	}
	assert.EqualValues(t, 1, e.transfersMetric(contracts.TransferSettled, ""))

	// Respostas repetidas (aceite de novo, recusa tardia) não mudam nada.
	outboxBefore := len(e.outbox())
	require.NoError(t, e.accept(o))
	require.NoError(t, e.accept(o))
	require.NoError(t, e.refuse(o, contracts.ReasonAccountNotFound))
	assert.Equal(t, contracts.TransferSettled, e.getTransfer(o.EndToEndID).Status)
	assert.Equal(t, initialReserveCents-25_000, e.reserve(ispbA))
	assert.Equal(t, initialReserveCents+25_000, e.reserve(ispbB))
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerSettle))
	assert.Len(t, e.outbox(), outboxBefore, "a repeated response must not enqueue anything")
	assert.EqualValues(t, 1, e.transfersMetric(contracts.TransferSettled, ""))

	snap := e.assertConserved()
	assert.Zero(t, snap.HeldCents)
	assert.Zero(t, snap.DuplicateSettlements)
	e.assertLedgerMatchesReserves()
}

// 3. Recusa -> REJECTED com o motivo do recebedor, hold devolvido.
func TestRefusalReleasesHold(t *testing.T) {
	e := newEnv(t)
	o := newOrder(ispbA, ispbC, 7_000)
	require.NoError(t, e.place(o))
	assert.Equal(t, initialReserveCents-7_000, e.reserve(ispbA))

	require.NoError(t, e.refuse(o, contracts.ReasonAccountNotFound))

	tr := e.getTransfer(o.EndToEndID)
	assert.Equal(t, contracts.TransferRejected, tr.Status)
	assert.Equal(t, contracts.ReasonAccountNotFound, tr.Reason)
	assert.Nil(t, tr.SettledAt)
	assert.Equal(t, initialReserveCents, e.reserve(ispbA), "the hold goes back to the payer")
	assert.Equal(t, initialReserveCents, e.reserve(ispbC), "the payee gets nothing")
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerHold))
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerRelease))
	assert.EqualValues(t, 7_000, e.ledgerSum(o.EndToEndID, ledgerRelease))
	assert.Zero(t, e.ledgerCount(o.EndToEndID, ledgerSettle))

	notices := e.notices(o.EndToEndID)
	require.Len(t, notices, 2)
	payer := noticeFor(t, notices, contracts.RolePayer)
	payee := noticeFor(t, notices, contracts.RolePayee)
	assert.Equal(t, "pix.psp."+ispbA, payer.Topic)
	assert.Equal(t, "pix.psp."+ispbC, payee.Topic)
	for _, n := range []noticeAt{payer, payee} {
		assert.Equal(t, contracts.TransferRejected, n.Notice.Status)
		assert.Equal(t, contracts.ReasonAccountNotFound, n.Notice.Reason)
		assert.Nil(t, n.Notice.SettledAt)
		assert.EqualValues(t, 7_000, n.Notice.AmountCents)
	}
	assert.EqualValues(t, 1, e.transfersMetric(contracts.TransferRejected, contracts.ReasonAccountNotFound))

	// Repetir a recusa não devolve o hold duas vezes.
	require.NoError(t, e.refuse(o, contracts.ReasonAccountNotFound))
	assert.Equal(t, initialReserveCents, e.reserve(ispbA))
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerRelease))
	assert.Len(t, e.notices(o.EndToEndID), 2)

	snap := e.assertConserved()
	assert.Zero(t, snap.HeldCents)
	e.assertLedgerMatchesReserves()
}

func TestRefusalWithoutReasonDefaultsToAccountNotFound(t *testing.T) {
	e := newEnv(t)
	o := newOrder(ispbB, ispbA, 100)
	require.NoError(t, e.place(o))
	require.NoError(t, e.refuse(o, ""))
	tr := e.getTransfer(o.EndToEndID)
	assert.Equal(t, contracts.TransferRejected, tr.Status)
	assert.Equal(t, contracts.ReasonAccountNotFound, tr.Reason)
}

// Uma resposta de outro participante que não o recebedor da transferência é
// ignorada; uma resposta para transferência inexistente também.
func TestUnexpectedResponsesAreIgnored(t *testing.T) {
	e := newEnv(t)
	o := newOrder(ispbA, ispbB, 5_000)
	require.NoError(t, e.place(o))
	outboxBefore := len(e.outbox())

	// O banco C não é o recebedor: nem aceite nem recusa dele valem.
	require.NoError(t, e.respond(contracts.CreditResponse{EndToEndID: o.EndToEndID, PayeeISPB: ispbC, Accepted: true}))
	require.NoError(t, e.respond(contracts.CreditResponse{EndToEndID: o.EndToEndID, PayeeISPB: ispbC, Accepted: false}))
	assert.Equal(t, contracts.TransferAwaitingAccept, e.getTransfer(o.EndToEndID).Status)

	// EndToEndID que o SPI não conhece.
	unknown := newOrder(ispbA, ispbB, 1)
	require.NoError(t, e.accept(unknown))
	assert.Zero(t, scalar[int](t, e.pool, "SELECT count(*) FROM transfers WHERE end_to_end_id = $1", unknown.EndToEndID))

	assert.Len(t, e.outbox(), outboxBefore)
	assert.Equal(t, initialReserveCents-5_000, e.reserve(ispbA))
	assert.Equal(t, initialReserveCents, e.reserve(ispbB))
	e.assertConserved()
}

// 4. Prazo vencido -> REJECTED TIMEOUT pela varredura; aceite tardio só
// reenvia o notice REJECTED ao recebedor.
func TestDeadlineSweepRejectsAndLateAcceptOnlyResendsNotice(t *testing.T) {
	e := newEnv(t, withTimeout(200*time.Millisecond))
	o := newOrder(ispbA, ispbB, 40_000)
	require.NoError(t, e.place(o))
	assert.Equal(t, initialReserveCents-40_000, e.reserve(ispbA))

	// Antes do prazo a varredura não toca na transferência.
	n, err := e.svc.SweepOnce(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, contracts.TransferAwaitingAccept, e.getTransfer(o.EndToEndID).Status)

	time.Sleep(350 * time.Millisecond)
	n, err = e.svc.SweepOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	tr := e.getTransfer(o.EndToEndID)
	assert.Equal(t, contracts.TransferRejected, tr.Status)
	assert.Equal(t, contracts.ReasonTimeout, tr.Reason)
	assert.Equal(t, initialReserveCents, e.reserve(ispbA), "the hold goes back to the payer")
	assert.Equal(t, initialReserveCents, e.reserve(ispbB))
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerRelease))

	notices := e.notices(o.EndToEndID)
	require.Len(t, notices, 2)
	for _, role := range []contracts.Role{contracts.RolePayer, contracts.RolePayee} {
		nt := noticeFor(t, notices, role)
		assert.Equal(t, contracts.TransferRejected, nt.Notice.Status)
		assert.Equal(t, contracts.ReasonTimeout, nt.Notice.Reason)
	}
	assert.EqualValues(t, 1, e.transfersMetric(contracts.TransferRejected, contracts.ReasonTimeout))

	// Uma segunda varredura não rejeita (nem devolve o hold) de novo.
	n, err = e.svc.SweepOnce(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, initialReserveCents, e.reserve(ispbA))
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerRelease))

	// O recebedor aceita tarde demais: o dinheiro não se mexe; ele só recebe de
	// volta um notice REJECTED/TIMEOUT para não ficar preso em ACCEPTED.
	require.NoError(t, e.accept(o))
	tr = e.getTransfer(o.EndToEndID)
	assert.Equal(t, contracts.TransferRejected, tr.Status)
	assert.Equal(t, contracts.ReasonTimeout, tr.Reason)
	assert.Equal(t, initialReserveCents, e.reserve(ispbA))
	assert.Equal(t, initialReserveCents, e.reserve(ispbB))
	assert.Zero(t, e.ledgerCount(o.EndToEndID, ledgerSettle))
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerRelease))

	notices = e.notices(o.EndToEndID)
	require.Len(t, notices, 3, "exactly one more notice")
	last := notices[2]
	assert.Equal(t, "pix.psp."+ispbB, last.Topic, "the resent notice goes to the payee")
	assert.Equal(t, contracts.RolePayee, last.Notice.Role)
	assert.Equal(t, contracts.TransferRejected, last.Notice.Status)
	assert.Equal(t, contracts.ReasonTimeout, last.Notice.Reason)
	assert.EqualValues(t, 40_000, last.Notice.AmountCents)
	assert.EqualValues(t, 1, e.transfersMetric(contracts.TransferRejected, contracts.ReasonTimeout), "a resent notice is not a new transition")

	// Uma recusa tardia não faz nada.
	require.NoError(t, e.refuse(o, contracts.ReasonAccountNotFound))
	assert.Len(t, e.notices(o.EndToEndID), 3)

	snap := e.assertConserved()
	assert.Zero(t, snap.HeldCents)
	e.assertLedgerMatchesReserves()
}

// A varredura processa todos os lotes: mais transferências vencidas que o
// tamanho do lote.
func TestSweepProcessesEveryBatch(t *testing.T) {
	e := newEnv(t, withTimeout(150*time.Millisecond))
	const total = sweepBatchSize*2 + 37
	errs := make(chan error, total)
	sem := make(chan struct{}, 16)
	for i := 0; i < total; i++ {
		sem <- struct{}{}
		go func() {
			defer func() { <-sem }()
			errs <- e.place(newOrder(ispbA, ispbB, 1))
		}()
	}
	for i := 0; i < total; i++ {
		require.NoError(t, <-errs)
	}
	assert.Equal(t, initialReserveCents-total, e.reserve(ispbA))

	time.Sleep(300 * time.Millisecond)
	n, err := e.svc.SweepOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, total, n)

	assert.Equal(t, initialReserveCents, e.reserve(ispbA))
	assert.Equal(t, total, scalar[int](t, e.pool, "SELECT count(*) FROM transfers WHERE status = 'REJECTED' AND reason = 'TIMEOUT'"))
	assert.Equal(t, total, scalar[int](t, e.pool, "SELECT count(*) FROM ledger_entries WHERE kind = 'RELEASE'"))
	assert.EqualValues(t, total, e.transfersMetric(contracts.TransferRejected, contracts.ReasonTimeout))
	snap := e.assertConserved()
	assert.Zero(t, snap.HeldCents)
	e.assertLedgerMatchesReserves()
}

// 5. Reserva insuficiente, participante desconhecido, payer == payee e outras
// ordens inválidas: REJECTED sem hold, aviso ao pagador (se conhecido) e
// nenhum CreditRequest.
func TestInvalidOrdersAreRejectedWithoutHold(t *testing.T) {
	mod := func(f func(o *contracts.PaymentOrder)) func() contracts.PaymentOrder {
		return func() contracts.PaymentOrder {
			o := newOrder(ispbA, ispbB, 1_000)
			f(&o)
			return o
		}
	}
	tests := []struct {
		name         string
		order        func() contracts.PaymentOrder
		reason       contracts.RejectReason
		wantPayerMsg bool // o pagador é conhecido, então recebe o notice
	}{
		{"reserva insuficiente", mod(func(o *contracts.PaymentOrder) { o.AmountCents = initialReserveCents + 1 }),
			contracts.ReasonInsufficientReserve, true},
		{"recebedor desconhecido", mod(func(o *contracts.PaymentOrder) { o.PayeeISPB = "99999999" }),
			contracts.ReasonUnknownParticipant, true},
		{"pagador desconhecido", mod(func(o *contracts.PaymentOrder) {
			o.PayerISPB = "99999999"
			o.EndToEndID = contracts.NewEndToEndID("99999999", time.Now())
		}), contracts.ReasonUnknownParticipant, false},
		{"pagador igual ao recebedor", mod(func(o *contracts.PaymentOrder) { o.PayeeISPB = o.PayerISPB }),
			contracts.ReasonInvalidOrder, true},
		{"e2e malformado", mod(func(o *contracts.PaymentOrder) { o.EndToEndID = "E-malformed" }),
			contracts.ReasonInvalidOrder, true},
		{"valor zero", mod(func(o *contracts.PaymentOrder) { o.AmountCents = 0 }),
			contracts.ReasonInvalidOrder, true},
		{"valor negativo", mod(func(o *contracts.PaymentOrder) { o.AmountCents = -50 }),
			contracts.ReasonInvalidOrder, true},
		{"ispb do pagador diferente do e2e", mod(func(o *contracts.PaymentOrder) {
			o.EndToEndID = contracts.NewEndToEndID(ispbC, time.Now())
		}), contracts.ReasonInvalidOrder, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			o := tc.order()
			require.NoError(t, e.place(o))

			tr := e.getTransfer(o.EndToEndID)
			assert.Equal(t, contracts.TransferRejected, tr.Status)
			assert.Equal(t, tc.reason, tr.Reason)
			assert.Nil(t, tr.SettledAt)

			// Nada se moveu.
			for _, r := range testReserves {
				assert.Equal(t, initialReserveCents, e.reserve(r.ISPB), r.ISPB)
			}
			assert.Zero(t, scalar[int](t, e.pool, "SELECT count(*) FROM ledger_entries WHERE kind <> 'INITIAL'"))
			snap := e.assertConserved()
			assert.Zero(t, snap.HeldCents)

			// Só o pagador (se conhecido) é avisado; ninguém recebe CreditRequest.
			msgs := e.outbox()
			if !tc.wantPayerMsg {
				assert.Empty(t, msgs)
			} else {
				require.Len(t, msgs, 1)
				n := msgs[0].notice(t)
				assert.Equal(t, "pix.psp."+o.PayerISPB, msgs[0].Topic)
				assert.Equal(t, contracts.RolePayer, n.Role)
				assert.Equal(t, contracts.TransferRejected, n.Status)
				assert.Equal(t, tc.reason, n.Reason)
				assert.Equal(t, o.EndToEndID, n.EndToEndID)
				assert.Equal(t, o.AmountCents, n.AmountCents)
				assert.Equal(t, o.PayeeISPB, n.PayeeISPB)
				assert.Equal(t, o.PayeeAccount, n.PayeeAccount)
			}
			for _, m := range msgs {
				assert.NotEqual(t, contracts.MsgCreditRequest, m.Env.Type)
			}
			assert.EqualValues(t, 1, e.transfersMetric(contracts.TransferRejected, tc.reason))
			assert.Zero(t, e.transfersMetric(contracts.TransferAwaitingAccept, ""))

			// Reenviar a mesma ordem inválida é ignorado (duplicata), sem novo aviso.
			require.NoError(t, e.place(o))
			assert.Len(t, e.outbox(), len(msgs))
			assert.EqualValues(t, 1, e.duplicatesMetric())
			assert.Equal(t, 1, e.transferCount())
		})
	}
}

// Um pagamento do mesmo valor que esgota a reserva exata passa; um centavo a
// mais é recusado (fronteira do saldo).
func TestReserveBoundary(t *testing.T) {
	e := newEnv(t)
	exact := newOrder(ispbA, ispbB, initialReserveCents)
	require.NoError(t, e.place(exact))
	assert.Equal(t, contracts.TransferAwaitingAccept, e.getTransfer(exact.EndToEndID).Status)
	assert.Zero(t, e.reserve(ispbA))

	one := newOrder(ispbA, ispbC, 1)
	require.NoError(t, e.place(one))
	tr := e.getTransfer(one.EndToEndID)
	assert.Equal(t, contracts.TransferRejected, tr.Status)
	assert.Equal(t, contracts.ReasonInsufficientReserve, tr.Reason)

	// Devolvido o hold, a reserva volta a poder pagar.
	require.NoError(t, e.refuse(exact, contracts.ReasonAccountNotFound))
	assert.Equal(t, initialReserveCents, e.reserve(ispbA))
	again := newOrder(ispbA, ispbC, 1)
	require.NoError(t, e.place(again))
	assert.Equal(t, contracts.TransferAwaitingAccept, e.getTransfer(again.EndToEndID).Status)
	e.assertConserved()
}

// O crédito a um participante conhecido que ficou sem conta de reserva
// (SPI_INITIAL_RESERVES não o listou) cria a conta em vez de perder o dinheiro.
func TestSettleCreatesMissingPayeeReserve(t *testing.T) {
	e := newEnv(t, func(c *Config) {
		c.Reserves = []Reserve{{ISPB: ispbA, BalanceCents: 1_000}, {ISPB: ispbB, BalanceCents: 1_000}}
	})
	o := newOrder(ispbA, ispbC, 600)
	require.NoError(t, e.place(o))
	require.NoError(t, e.accept(o))

	assert.EqualValues(t, 400, e.reserve(ispbA))
	assert.EqualValues(t, 600, e.reserve(ispbC))
	snap := e.assertConserved()
	assert.EqualValues(t, 2_000, snap.InitialTotalCents)
	e.assertLedgerMatchesReserves()
}

// Ordem sem created_at (zero): a latência fim a fim não pode partir do ano 1,
// então o SPI usa o instante do envelope.
func TestOrderWithoutCreatedAtFallsBackToEnvelopeTime(t *testing.T) {
	e := newEnv(t)
	o := newOrder(ispbA, ispbB, 1_000)
	o.CreatedAt = time.Time{}
	env := orderEnvelope(t, o)
	require.NoError(t, e.svc.HandleOrder(context.Background(), env))
	tr := e.getTransfer(o.EndToEndID)
	assert.WithinDuration(t, env.OccurredAt, tr.OrderCreatedAt, time.Millisecond)
	assert.Equal(t, contracts.TransferAwaitingAccept, tr.Status)
}

// Um dado que o PostgreSQL nunca aceitará (caractere NUL em texto) não pode
// travar a partição em retry infinito: é erro permanente (vai para a DLQ) e a
// transação inteira é desfeita, sem deixar rastro.
func TestUnstorableOrderIsPermanentAndLeavesNoTrace(t *testing.T) {
	e := newEnv(t)
	o := newOrder(ispbA, ispbB, 1_000)
	o.PayerName = "Cliente\x00Nulo"
	err := e.place(o)
	require.Error(t, err)
	assert.True(t, messaging.IsPermanent(err), "must go to the DLQ: %v", err)

	assert.Zero(t, e.transferCount())
	assert.Zero(t, scalar[int](t, e.pool, "SELECT count(*) FROM inbox"), "the inbox entry is rolled back with the rest")
	assert.Empty(t, e.outbox())
	assert.Equal(t, initialReserveCents, e.reserve(ispbA))
	e.assertConserved()
}
