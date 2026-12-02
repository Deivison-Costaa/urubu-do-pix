//go:build integration

package spi

import (
	"context"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// parallel executa fn(i) para i em [0, n) com até workers goroutines e
// devolve os erros (nil quando deu certo).
func parallel(n, workers int, fn func(i int) error) []error {
	errs := make([]error, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				errs[i] = fn(i)
			}
		}()
	}
	wg.Wait()
	return errs
}

func requireNoErrors(t *testing.T, errs []error) {
	t.Helper()
	for i, err := range errs {
		if err != nil {
			require.NoError(t, err, "delivery %d", i)
		}
	}
}

// 6. Idempotência (critério C2): a mesma ordem entregue 1.000 vezes, metade com
// o mesmo message_id (reentrega do Kafka) e metade com message_ids novos (o PSP
// reenviou a ordem), em goroutines concorrentes. Exatamente 1 transferência,
// 1 HOLD, 1 CreditRequest; depois do aceite, 1 SETTLE e 0 liquidações duplicadas.
func TestIdempotencyOneThousandDeliveriesOfTheSameOrder(t *testing.T) {
	e := newEnv(t)
	const (
		deliveries = 1000
		amount     = 33_300
	)
	o := newOrder(ispbA, ispbB, amount)
	same := orderEnvelope(t, o)

	errs := parallel(deliveries, 40, func(i int) error {
		if i%2 == 0 {
			return e.svc.HandleOrder(context.Background(), same) // mesmo message_id
		}
		return e.place(o) // message_id novo
	})
	requireNoErrors(t, errs)

	assert.Equal(t, 1, e.transferCount(), "exactly one transfer")
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerHold), "exactly one HOLD")
	assert.EqualValues(t, -amount, e.ledgerSum(o.EndToEndID, ledgerHold))
	assert.Equal(t, initialReserveCents-amount, e.reserve(ispbA), "the payer is debited once")
	msgs := e.outboxOf(o.EndToEndID)
	require.Len(t, msgs, 1, "exactly one CreditRequest")
	assert.Equal(t, contracts.MsgCreditRequest, msgs[0].Env.Type)
	assert.EqualValues(t, 1, e.transfersMetric(contracts.TransferAwaitingAccept, ""))
	// Há 501 message_ids distintos (1 repetido 500 vezes + 500 novos): um deles
	// cria a transferência (inbox e chave primária deixam passar uma vez só) e
	// cada um dos outros 500 cai no ON CONFLICT e conta como duplicata.
	assert.EqualValues(t, deliveries/2, e.duplicatesMetric())
	e.assertConserved()

	// O aceite também chega 1.000 vezes, de novo misturando ids repetidos e novos.
	resp := responseEnvelope(t, contracts.CreditResponse{EndToEndID: o.EndToEndID, PayeeISPB: ispbB, Accepted: true})
	errs = parallel(deliveries, 40, func(i int) error {
		if i%2 == 0 {
			return e.svc.HandleResponse(context.Background(), resp)
		}
		return e.accept(o)
	})
	requireNoErrors(t, errs)

	tr := e.getTransfer(o.EndToEndID)
	assert.Equal(t, contracts.TransferSettled, tr.Status)
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerSettle), "exactly one SETTLE")
	assert.Zero(t, e.ledgerCount(o.EndToEndID, ledgerRelease))
	assert.Equal(t, initialReserveCents-amount, e.reserve(ispbA))
	assert.Equal(t, initialReserveCents+amount, e.reserve(ispbB), "the payee is credited once")
	assert.Len(t, e.notices(o.EndToEndID), 2, "one notice per side, no more")
	assert.EqualValues(t, 1, e.transfersMetric(contracts.TransferSettled, ""))

	snap := e.assertConserved()
	assert.Zero(t, snap.DuplicateSettlements, "duplicate_settlements must be 0")
	assert.Zero(t, snap.HeldCents)
	assert.EqualValues(t, 1, snap.Transfers[contracts.TransferSettled].Count)
	e.assertLedgerMatchesReserves()
}

// Várias ordens distintas, cada uma entregue várias vezes em paralelo e com
// aceite e recusa repetidos: nenhuma é contada duas vezes.
func TestIdempotencyManyOrdersEachDeliveredRepeatedly(t *testing.T) {
	e := newEnv(t)
	const orders, repeats = 60, 8
	list := make([]contracts.PaymentOrder, orders)
	for i := range list {
		list[i] = newOrder(ispbA, ispbC, 100+int64(i))
	}

	errs := parallel(orders*repeats, 32, func(i int) error { return e.place(list[i%orders]) })
	requireNoErrors(t, errs)
	assert.Equal(t, orders, e.transferCount())
	assert.Equal(t, orders, scalar[int](t, e.pool, "SELECT count(*) FROM ledger_entries WHERE kind = 'HOLD'"))
	assert.EqualValues(t, orders*(repeats-1), e.duplicatesMetric())

	// Metade aceita, metade recusa, cada decisão entregue `repeats` vezes.
	errs = parallel(orders*repeats, 32, func(i int) error {
		o := list[i%orders]
		if (i%orders)%2 == 0 {
			return e.accept(o)
		}
		return e.refuse(o, contracts.ReasonAccountNotFound)
	})
	requireNoErrors(t, errs)

	settled := scalar[int](t, e.pool, "SELECT count(*) FROM transfers WHERE status = 'SETTLED'")
	rejected := scalar[int](t, e.pool, "SELECT count(*) FROM transfers WHERE status = 'REJECTED'")
	assert.Equal(t, orders/2, settled)
	assert.Equal(t, orders/2, rejected)
	assert.Equal(t, settled, scalar[int](t, e.pool, "SELECT count(*) FROM ledger_entries WHERE kind = 'SETTLE'"))
	assert.Equal(t, rejected, scalar[int](t, e.pool, "SELECT count(*) FROM ledger_entries WHERE kind = 'RELEASE'"))
	snap := e.assertConserved()
	assert.Zero(t, snap.DuplicateSettlements)
	assert.Zero(t, snap.HeldCents)
	e.assertLedgerMatchesReserves()
}

// 7. Conservação sob concorrência: 500 ordens aleatórias entre 3 participantes
// processadas em paralelo, com aceites, recusas, silêncio (timeout), aceites
// tardios e respostas duplicadas, enquanto duas varreduras de prazo concorrentes
// rodam. Durante todo o teste, Σ reservas + held = total inicial em cada
// snapshot; no fim, o razão e as reservas fecham.
func TestConservationUnderConcurrency(t *testing.T) {
	const (
		orders      = 500
		reserveEach = int64(150_000)
	)
	e := newEnv(t, withTimeout(300*time.Millisecond), func(c *Config) {
		c.Reserves = []Reserve{
			{ISPB: ispbA, BalanceCents: reserveEach},
			{ISPB: ispbB, BalanceCents: reserveEach},
			{ISPB: ispbC, BalanceCents: reserveEach},
		}
	})
	isps := []string{ispbA, ispbB, ispbC}
	rng := rand.New(rand.NewPCG(7, 42))

	type plan struct {
		order contracts.PaymentOrder
		// kind: 0 aceita logo, 1 recusa, 2 não responde, 3 aceita tarde
		kind  int
		delay time.Duration
		dup   bool
	}
	plans := make([]plan, orders)
	for i := range plans {
		payer := isps[rng.IntN(3)]
		payee := isps[rng.IntN(3)]
		for payee == payer {
			payee = isps[rng.IntN(3)]
		}
		// Valores de até R$ 120,00 contra reservas de R$ 1.500,00: com tantas
		// ordens simultâneas, algumas esgotam a reserva e são recusadas.
		amount := 1 + rng.Int64N(12_000)
		p := plan{order: newOrder(payer, payee, amount), dup: rng.IntN(3) == 0}
		switch r := rng.IntN(100); {
		case r < 50:
			p.kind, p.delay = 0, time.Duration(rng.IntN(80))*time.Millisecond
		case r < 70:
			p.kind, p.delay = 1, time.Duration(rng.IntN(80))*time.Millisecond
		case r < 85:
			p.kind = 2
		default:
			p.kind, p.delay = 3, 450*time.Millisecond+time.Duration(rng.IntN(150))*time.Millisecond
		}
		plans[i] = p
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Duas varreduras concorrentes (como duas instâncias do SPI).
	var sweepers sync.WaitGroup
	for i := 0; i < 2; i++ {
		sweepers.Add(1)
		go func() {
			defer sweepers.Done()
			_ = e.svc.RunSweeper(ctx, 15*time.Millisecond)
		}()
	}

	// Verificador: snapshots consistentes o tempo todo.
	var (
		checks    atomic.Int64
		violation atomic.Value // string
		checkerWg sync.WaitGroup
	)
	checkCtx, stopChecker := context.WithCancel(ctx)
	checkerWg.Add(1)
	go func() {
		defer checkerWg.Done()
		for checkCtx.Err() == nil {
			snap, err := e.svc.Snapshot(checkCtx)
			if err != nil {
				if checkCtx.Err() == nil {
					violation.CompareAndSwap(nil, "snapshot error: "+err.Error())
				}
				return
			}
			var sum int64
			for _, v := range snap.Reserves {
				sum += v
			}
			if sum+snap.HeldCents != snap.InitialTotalCents {
				violation.CompareAndSwap(nil, "conservation broken during the run")
			}
			if snap.DuplicateSettlements != 0 {
				violation.CompareAndSwap(nil, "duplicate settlement during the run")
			}
			checks.Add(1)
			time.Sleep(5 * time.Millisecond)
		}
	}()

	errs := parallel(orders, 64, func(i int) error {
		p := plans[i]
		if err := e.place(p.order); err != nil {
			return err
		}
		if p.dup { // a ordem chega de novo, com outro message_id
			if err := e.place(p.order); err != nil {
				return err
			}
		}
		switch p.kind {
		case 0, 3:
			time.Sleep(p.delay)
			if err := e.accept(p.order); err != nil {
				return err
			}
			if p.dup {
				return e.accept(p.order)
			}
		case 1:
			time.Sleep(p.delay)
			if err := e.refuse(p.order, contracts.ReasonAccountNotFound); err != nil {
				return err
			}
			if p.dup {
				return e.refuse(p.order, contracts.ReasonAccountNotFound)
			}
		}
		return nil
	})
	requireNoErrors(t, errs)

	// Espera tudo terminar: sem nada em AWAITING_ACCEPT (as sem resposta caem
	// por prazo na varredura).
	require.Eventually(t, func() bool {
		return scalar[int](t, e.pool, "SELECT count(*) FROM transfers WHERE status = 'AWAITING_ACCEPT'") == 0
	}, 20*time.Second, 25*time.Millisecond, "every transfer must reach a final state")

	stopChecker()
	checkerWg.Wait()
	cancel()
	sweepers.Wait()

	if v := violation.Load(); v != nil {
		t.Fatalf("%s", v)
	}
	assert.GreaterOrEqual(t, checks.Load(), int64(10), "the invariant must be checked many times during the run")
	t.Logf("%d consistent snapshots taken during the run", checks.Load())

	// Estado final.
	snap := e.assertConserved()
	var sum int64
	for _, v := range snap.Reserves {
		sum += v
	}
	assert.Equal(t, snap.InitialTotalCents, sum, "everything is final: the reserves hold all the money")
	assert.EqualValues(t, 3*reserveEach, snap.InitialTotalCents)
	assert.Zero(t, snap.HeldCents)
	assert.Zero(t, snap.DuplicateSettlements)
	assert.EqualValues(t, orders, snap.Transfers[contracts.TransferSettled].Count+snap.Transfers[contracts.TransferRejected].Count)
	assert.Zero(t, snap.Transfers[contracts.TransferAwaitingAccept].Count)
	e.assertLedgerMatchesReserves()

	// Cada transferência tem lançamentos coerentes com o seu desfecho.
	assert.Zero(t, scalar[int](t, e.pool, `
SELECT count(*) FROM transfers t WHERE
   (t.status = 'SETTLED'  AND ((SELECT count(*) FROM ledger_entries l WHERE l.end_to_end_id = t.end_to_end_id AND l.kind = 'HOLD')   <> 1
                            OR (SELECT count(*) FROM ledger_entries l WHERE l.end_to_end_id = t.end_to_end_id AND l.kind = 'SETTLE') <> 1
                            OR (SELECT count(*) FROM ledger_entries l WHERE l.end_to_end_id = t.end_to_end_id AND l.kind = 'RELEASE') <> 0))
OR (t.status = 'REJECTED' AND t.reason <> 'INSUFFICIENT_RESERVE'
                          AND ((SELECT count(*) FROM ledger_entries l WHERE l.end_to_end_id = t.end_to_end_id AND l.kind = 'HOLD')   <> 1
                            OR (SELECT count(*) FROM ledger_entries l WHERE l.end_to_end_id = t.end_to_end_id AND l.kind = 'RELEASE') <> 1
                            OR (SELECT count(*) FROM ledger_entries l WHERE l.end_to_end_id = t.end_to_end_id AND l.kind = 'SETTLE')  <> 0))
OR (t.status = 'REJECTED' AND t.reason = 'INSUFFICIENT_RESERVE'
                          AND (SELECT count(*) FROM ledger_entries l WHERE l.end_to_end_id = t.end_to_end_id AND l.kind <> 'INITIAL') <> 0)`),
		"ledger entries must match each transfer's outcome")

	// As métricas batem com o banco.
	settled := snap.Transfers[contracts.TransferSettled].Count
	assert.EqualValues(t, settled, e.transfersMetric(contracts.TransferSettled, ""))
	var rejectedWithHold int64
	for _, reason := range []contracts.RejectReason{contracts.ReasonAccountNotFound, contracts.ReasonTimeout, contracts.ReasonInsufficientReserve} {
		n := scalar[int64](t, e.pool, "SELECT count(*) FROM transfers WHERE status = 'REJECTED' AND reason = $1", string(reason))
		assert.EqualValues(t, n, e.transfersMetric(contracts.TransferRejected, reason), reason)
		if reason != contracts.ReasonInsufficientReserve {
			rejectedWithHold += n
		}
	}
	assert.EqualValues(t, settled+rejectedWithHold, e.transfersMetric(contracts.TransferAwaitingAccept, ""),
		"every transfer that got a hold was counted as AWAITING_ACCEPT once")

	// Um CreditRequest por transferência que ganhou hold.
	var requests int64
	for _, m := range e.outbox() {
		if m.Env.Type == contracts.MsgCreditRequest {
			requests++
		}
	}
	assert.EqualValues(t, settled+rejectedWithHold, requests)
	t.Logf("settled=%d rejected(with hold)=%d rejected(insufficient reserve)=%d", settled, rejectedWithHold,
		snap.Transfers[contracts.TransferRejected].Count-rejectedWithHold)
	assert.Greater(t, settled, int64(0), "the scenario must produce settlements")
	assert.Greater(t, rejectedWithHold, int64(0), "the scenario must produce rejections with a hold")
}

// Duas varreduras e respostas concorrentes sobre as mesmas transferências
// vencidas: cada uma é decidida uma única vez (sem deadlock nem lançamento
// duplicado).
func TestSweepRacingWithResponses(t *testing.T) {
	e := newEnv(t, withTimeout(100*time.Millisecond))
	const n = 200
	list := make([]contracts.PaymentOrder, n)
	for i := range list {
		list[i] = newOrder(isps3[i%3], isps3[(i+1)%3], 10+int64(i))
	}
	requireNoErrors(t, parallel(n, 32, func(i int) error { return e.place(list[i]) }))

	// Os aceites chegam bem em volta do prazo, junto de três varreduras.
	time.Sleep(80 * time.Millisecond)
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, err := e.svc.SweepOnce(context.Background())
				assert.NoError(t, err)
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	errs := parallel(n, 32, func(i int) error {
		time.Sleep(time.Duration(i%40) * time.Millisecond)
		return e.accept(list[i])
	})
	wg.Wait()
	requireNoErrors(t, errs)

	_, err := e.svc.SweepOnce(context.Background())
	require.NoError(t, err)
	snap := e.assertConserved()
	assert.Zero(t, snap.HeldCents)
	assert.Zero(t, snap.Transfers[contracts.TransferAwaitingAccept].Count)
	assert.EqualValues(t, n, snap.Transfers[contracts.TransferSettled].Count+snap.Transfers[contracts.TransferRejected].Count)
	assert.Zero(t, snap.DuplicateSettlements)
	assert.Equal(t, int(snap.Transfers[contracts.TransferSettled].Count),
		scalar[int](t, e.pool, "SELECT count(*) FROM ledger_entries WHERE kind = 'SETTLE'"))
	assert.Equal(t, int(snap.Transfers[contracts.TransferRejected].Count),
		scalar[int](t, e.pool, "SELECT count(*) FROM ledger_entries WHERE kind = 'RELEASE'"))
	e.assertLedgerMatchesReserves()
}

var isps3 = []string{ispbA, ispbB, ispbC}
