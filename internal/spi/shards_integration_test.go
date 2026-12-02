//go:build integration

package spi

import (
	"context"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
)

// Testes da reserva particionada em shards (reserve.go e migração 0002).

// shardBalancesOf devolve o saldo de cada shard do participante, indexado pelo
// número do shard (0 para um shard que não existe).
func shardBalancesOf(t testing.TB, pool *pgxpool.Pool, ispb string) []int64 {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		"SELECT shard, balance_cents FROM reserve_shards WHERE ispb = $1 ORDER BY shard", ispb)
	require.NoError(t, err)
	type row struct {
		shard int
		cents int64
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.shard, &x.cents)
		return x, err
	})
	require.NoError(t, err)
	out := make([]int64, ReserveShards)
	for _, x := range got {
		out[x.shard] = x.cents
	}
	return out
}

func (e *env) shardBalances(ispb string) []int64 {
	e.t.Helper()
	return shardBalancesOf(e.t, e.pool, ispb)
}

func sum(xs []int64) int64 {
	var s int64
	for _, x := range xs {
		s += x
	}
	return s
}

// reservesOf configura as reservas iniciais dos três participantes de teste.
func reservesOf(a, b, c int64) func(*Config) {
	return func(cfg *Config) {
		cfg.Reserves = []Reserve{{ISPB: ispbA, BalanceCents: a}, {ISPB: ispbB, BalanceCents: b}, {ISPB: ispbC, BalanceCents: c}}
	}
}

func (e *env) holdsMetric(path holdPath) float64 {
	e.t.Helper()
	families, err := e.reg.Gather()
	require.NoError(e.t, err)
	for _, f := range families {
		if f.GetName() != "spi_reserve_holds_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "path" && lp.GetValue() == string(path) {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return -1
}

// ---------------------------------------------------------------- bootstrap

// O bootstrap de um banco novo cria direto os shards, com o saldo dividido
// igualmente e o resto da divisão no shard 0.
func TestBootstrapCreatesShardsSplittingTheBalanceExactly(t *testing.T) {
	e := newEnv(t, reservesOf(1_605, 50_000_000, 7))

	assert.Equal(t, 3*ReserveShards, scalar[int](t, e.pool, "SELECT count(*) FROM reserve_shards"))
	for _, ispb := range []string{ispbA, ispbB, ispbC} {
		assert.Equal(t, ReserveShards, scalar[int](t, e.pool, "SELECT count(*) FROM reserve_shards WHERE ispb = $1", ispb))
	}
	a := e.shardBalances(ispbA) // 1605 = 16 * 100 + 5
	assert.EqualValues(t, 105, a[0], "the remainder goes to shard 0")
	for shard := 1; shard < ReserveShards; shard++ {
		assert.EqualValues(t, 100, a[shard])
	}
	c := e.shardBalances(ispbC) // 7 = 16 * 0 + 7
	assert.EqualValues(t, 7, c[0])
	assert.EqualValues(t, 7, sum(c))
	assert.EqualValues(t, 50_000_000, sum(e.shardBalances(ispbB)))
	assert.EqualValues(t, 1_605, e.reserve(ispbA))
	assert.EqualValues(t, 1_605, scalar[int64](t, e.pool, "SELECT balance_cents FROM reserve_accounts WHERE ispb = $1", ispbA), "the compatibility view agrees")
	e.assertConserved()
	e.assertLedgerMatchesReserves()
}

// ---------------------------------------------------------------- HOLD

// Caminho rápido: o shard do hash não tem saldo, então o HOLD segue para o
// próximo da sequência circular, e só ele é debitado.
func TestHoldFallsThroughToTheNextShardInCircularOrder(t *testing.T) {
	e := newEnv(t, reservesOf(1_600, 1_600, 1_600)) // 100 em cada shard
	o := newOrder(ispbA, ispbB, 150)
	start := shardOf(o.EndToEndID, ReserveShards)
	next := (start + 1) % ReserveShards

	// Esvazia o shard do hash e põe o dinheiro dele no próximo (a soma e o
	// invariante não mudam).
	_, err := e.pool.Exec(context.Background(), `
UPDATE reserve_shards SET balance_cents = CASE shard WHEN $2 THEN 0 ELSE 200 END
 WHERE ispb = $1 AND shard IN ($2, $3)`, ispbA, start, next)
	require.NoError(t, err)
	before := e.shardBalances(ispbA)
	require.EqualValues(t, 0, before[start])
	require.EqualValues(t, 200, before[next])

	require.NoError(t, e.place(o))
	assert.Equal(t, contracts.TransferAwaitingAccept, e.getTransfer(o.EndToEndID).Status)

	after := e.shardBalances(ispbA)
	for shard := range after {
		want := before[shard]
		if shard == next {
			want -= 150
		}
		assert.Equal(t, want, after[shard], "only shard %d may change", next)
	}
	assert.EqualValues(t, 1, e.holdsMetric(holdFast))
	assert.EqualValues(t, 0, e.holdsMetric(holdSlow))
	assert.EqualValues(t, -150, e.ledgerSum(o.EndToEndID, ledgerHold))
	e.assertConserved()
	e.assertLedgerMatchesReserves()
}

// Caminho lento: nenhum shard sozinho cobre o valor (100 cada, ordem de 1000),
// mas a soma cobre (1600). O HOLD junta vários shards, o razão tem UM
// lançamento pelo valor total e a conservação fica exata. Recusar o pagamento
// devolve tudo (num único shard, o do hash).
func TestHoldSlowPathJoinsShardsWhenNoSingleShardCovers(t *testing.T) {
	e := newEnv(t, reservesOf(1_605, 50_000_000, 50_000_000)) // A: 100 por shard e 5 de resto no shard 0
	o := newOrder(ispbA, ispbB, 1_000)
	before := e.shardBalances(ispbA)
	for shard, v := range before {
		require.Less(t, v, int64(1_000), "shard %d must not cover the order alone", shard)
	}

	require.NoError(t, e.place(o))

	tr := e.getTransfer(o.EndToEndID)
	assert.Equal(t, contracts.TransferAwaitingAccept, tr.Status, "the order is approved: the sum covers it")
	assert.Empty(t, tr.Reason)
	after := e.shardBalances(ispbA)
	var touched int
	for shard := range after {
		assert.GreaterOrEqual(t, after[shard], int64(0), "no shard goes negative")
		assert.LessOrEqual(t, after[shard], before[shard], "a HOLD only debits")
		if after[shard] != before[shard] {
			touched++
		}
	}
	assert.GreaterOrEqual(t, touched, 10, "1000 cents over shards of ~100 needs ~10 shards")
	assert.EqualValues(t, 605, sum(after))
	assert.EqualValues(t, 605, e.reserve(ispbA))

	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerHold), "one HOLD entry per transfer, regardless of shards")
	assert.EqualValues(t, -1_000, e.ledgerSum(o.EndToEndID, ledgerHold))
	require.Len(t, e.outboxOf(o.EndToEndID), 1, "exactly one CreditRequest")
	assert.EqualValues(t, 1, e.holdsMetric(holdSlow))
	assert.EqualValues(t, 0, e.holdsMetric(holdFast))
	snap := e.assertConserved()
	assert.EqualValues(t, 1_000, snap.HeldCents)
	e.assertLedgerMatchesReserves()

	// Recusa: o RELEASE devolve o valor inteiro ao shard do hash do EndToEndID.
	require.NoError(t, e.refuse(o, contracts.ReasonAccountNotFound))
	released := e.shardBalances(ispbA)
	back := shardOf(o.EndToEndID, ReserveShards)
	for shard := range released {
		want := after[shard]
		if shard == back {
			want += 1_000
		}
		assert.Equal(t, want, released[shard], "shard %d", shard)
	}
	assert.EqualValues(t, 1_605, e.reserve(ispbA))
	snap = e.assertConserved()
	assert.Zero(t, snap.HeldCents)
	e.assertLedgerMatchesReserves()

	// Agora há um shard com 1.000+: a mesma ordem passa pelo caminho rápido.
	again := newOrder(ispbA, ispbC, 900)
	require.NoError(t, e.place(again))
	assert.Equal(t, contracts.TransferAwaitingAccept, e.getTransfer(again.EndToEndID).Status)
	assert.EqualValues(t, 1, e.holdsMetric(holdFast))
	e.assertConserved()
}

// Contenção: os 16 shards do participante estão travados por outras transações
// (sem faltar saldo). O HOLD não vai ao caminho lento, que travaria todos os
// shards de uma vez e pararia o participante: espera só o lock do shard do hash
// e debita só ele, assim que a outra transação termina.
func TestHoldWaitsForTheHashShardWhenEveryShardIsLocked(t *testing.T) {
	e := newEnv(t, reservesOf(1_600_000, 50_000_000, 50_000_000)) // 100.000 em cada shard
	o := newOrder(ispbA, ispbB, 1_000)
	hash := shardOf(o.EndToEndID, ReserveShards)
	before := e.shardBalances(ispbA)

	// Outra transação segura os 16 shards de A (como 16 HOLDs/SETTLEs concorrentes).
	blocker, err := e.pool.Begin(context.Background())
	require.NoError(t, err)
	_, err = blocker.Exec(context.Background(), `SELECT 1 FROM reserve_shards WHERE ispb = $1 ORDER BY shard FOR UPDATE`, ispbA)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- e.place(o) }()
	select {
	case err := <-done:
		_ = blocker.Rollback(context.Background())
		t.Fatalf("the HOLD must wait for the locked shard, but returned: %v", err)
	case <-time.After(500 * time.Millisecond):
	}

	require.NoError(t, blocker.Commit(context.Background()))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the HOLD did not finish after the shards were released")
	}

	assert.Equal(t, contracts.TransferAwaitingAccept, e.getTransfer(o.EndToEndID).Status)
	after := e.shardBalances(ispbA)
	for shard := range after {
		want := before[shard]
		if shard == hash {
			want -= 1_000
		}
		assert.Equal(t, want, after[shard], "only the hash shard %d may change", hash)
	}
	assert.EqualValues(t, 1, e.holdsMetric(holdWait))
	assert.EqualValues(t, 0, e.holdsMetric(holdSlow), "the slow path (all shards locked) must not run")
	assert.EqualValues(t, 0, e.holdsMetric(holdFast))
	assert.Equal(t, 1, e.ledgerCount(o.EndToEndID, ledgerHold))
	assert.EqualValues(t, -1_000, e.ledgerSum(o.EndToEndID, ledgerHold))
	e.assertConserved()
	e.assertLedgerMatchesReserves()
}

// A fronteira do saldo, agora com o dinheiro espalhado: um valor igual à soma
// esvazia todos os shards; um centavo a mais é INSUFFICIENT_RESERVE e não muda
// nada.
func TestHoldAcrossShardsBoundary(t *testing.T) {
	t.Run("valor igual a soma esvazia todos os shards", func(t *testing.T) {
		e := newEnv(t, reservesOf(1_600, 50_000_000, 50_000_000))
		exact := newOrder(ispbA, ispbB, 1_600)
		require.NoError(t, e.place(exact))
		assert.Equal(t, contracts.TransferAwaitingAccept, e.getTransfer(exact.EndToEndID).Status)
		for shard, v := range e.shardBalances(ispbA) {
			assert.Zero(t, v, "shard %d", shard)
		}
		assert.Zero(t, e.reserve(ispbA))
		e.assertConserved()

		// Sem nada sobrando, até 1 centavo é recusado.
		one := newOrder(ispbA, ispbC, 1)
		require.NoError(t, e.place(one))
		tr := e.getTransfer(one.EndToEndID)
		assert.Equal(t, contracts.TransferRejected, tr.Status)
		assert.Equal(t, contracts.ReasonInsufficientReserve, tr.Reason)

		// Devolvido o hold, a reserva volta a poder pagar.
		require.NoError(t, e.refuse(exact, contracts.ReasonAccountNotFound))
		assert.EqualValues(t, 1_600, e.reserve(ispbA))
		e.assertConserved()
		e.assertLedgerMatchesReserves()
	})

	t.Run("soma insuficiente e INSUFFICIENT_RESERVE sem mexer em nada", func(t *testing.T) {
		e := newEnv(t, reservesOf(1_600, 50_000_000, 50_000_000))
		before := e.shardBalances(ispbA)
		o := newOrder(ispbA, ispbB, 1_601)
		require.NoError(t, e.place(o))

		tr := e.getTransfer(o.EndToEndID)
		assert.Equal(t, contracts.TransferRejected, tr.Status)
		assert.Equal(t, contracts.ReasonInsufficientReserve, tr.Reason)
		assert.Equal(t, before, e.shardBalances(ispbA), "a rejected order moves no money")
		assert.Zero(t, e.ledgerCount(o.EndToEndID, ledgerHold))
		ns := e.notices(o.EndToEndID)
		require.Len(t, ns, 1, "only the payer is told")
		assert.Equal(t, contracts.RolePayer, ns[0].Notice.Role)
		assert.Equal(t, contracts.ReasonInsufficientReserve, ns[0].Notice.Reason)
		for _, m := range e.outboxOf(o.EndToEndID) {
			assert.NotEqual(t, contracts.MsgCreditRequest, m.Env.Type, "no CreditRequest for a rejected order")
		}
		assert.EqualValues(t, 0, e.holdsMetric(holdSlow)+e.holdsMetric(holdFast))
		e.assertConserved()
		e.assertLedgerMatchesReserves()
	})

	t.Run("participante sem reserva", func(t *testing.T) {
		e := newEnv(t, func(c *Config) {
			c.Reserves = []Reserve{{ISPB: ispbA, BalanceCents: 1_000}, {ISPB: ispbB, BalanceCents: 1_000}}
		})
		o := newOrder(ispbC, ispbA, 10) // C é conhecido, mas não tem shard algum
		require.NoError(t, e.place(o))
		tr := e.getTransfer(o.EndToEndID)
		assert.Equal(t, contracts.TransferRejected, tr.Status)
		assert.Equal(t, contracts.ReasonInsufficientReserve, tr.Reason)
		e.assertConserved()
	})
}

// ---------------------------------------------------------------- SETTLE e RELEASE

// SETTLE credita o shard do hash do EndToEndID na reserva do recebedor, e
// só ele. O RELEASE devolve o bloqueio ao shard de onde o HOLD o tirou.
func TestSettleAndReleaseCreditTheHashShard(t *testing.T) {
	e := newEnv(t)
	settled := newOrder(ispbA, ispbB, 5_000)
	refused := newOrder(ispbA, ispbC, 3_000)
	require.NoError(t, e.place(settled))
	require.NoError(t, e.place(refused))

	payerBefore := e.shardBalances(ispbA)
	payeeBefore := e.shardBalances(ispbB)
	require.NoError(t, e.accept(settled))

	payeeAfter := e.shardBalances(ispbB)
	hashShard := shardOf(settled.EndToEndID, ReserveShards)
	for shard := range payeeAfter {
		want := payeeBefore[shard]
		if shard == hashShard {
			want += 5_000
		}
		assert.Equal(t, want, payeeAfter[shard], "SETTLE credits only shard %d (shard %d checked)", hashShard, shard)
	}
	assert.Equal(t, payerBefore, e.shardBalances(ispbA), "the payer's shards do not change on SETTLE")

	require.NoError(t, e.refuse(refused, contracts.ReasonAccountNotFound))
	// O HOLD de 3.000 tinha saído do shard do hash (sobra muito saldo lá), e o
	// RELEASE devolve a esse mesmo shard: a reserva do pagador fica como no início.
	hold := shardOf(refused.EndToEndID, ReserveShards)
	payerAfter := e.shardBalances(ispbA)
	for shard := range payerAfter {
		want := payerBefore[shard]
		if shard == hold {
			want += 3_000
		}
		assert.Equal(t, want, payerAfter[shard], "RELEASE credits only shard %d (shard %d checked)", hold, shard)
	}
	e.assertConserved()
	e.assertLedgerMatchesReserves()
}

// ---------------------------------------------------------------- deadlock

// Prova empírica de que a ordem de locks (reserve.go) não produz deadlock:
// ordens grandes (caminho lento, travam os 16 shards do pagador), pequenas
// (caminho rápido), aceites, recusas, silêncios que viram TIMEOUT na varredura
// (créditos em vários shards na mesma transação) e duas varreduras concorrentes,
// tudo ao mesmo tempo sobre reservas pequenas que se esgotam. Como o db.WithTx
// REFAZ uma transação abortada por deadlock (e isso esconderia o problema),
// o teste confere o contador de deadlocks do próprio PostgreSQL.
func TestShardedReserveHasNoDeadlocks(t *testing.T) {
	const (
		orders      = 600
		reserveEach = int64(16_000) // 1.000 por shard: ordens acima disso exigem o caminho lento
	)
	e := newEnv(t, withTimeout(200*time.Millisecond), reservesOf(reserveEach, reserveEach, reserveEach))
	isps := []string{ispbA, ispbB, ispbC}
	rng := rand.New(rand.NewPCG(11, 99))

	type plan struct {
		order contracts.PaymentOrder
		kind  int // 0 aceita, 1 recusa, 2 silêncio (timeout)
		dup   bool
	}
	plans := make([]plan, orders)
	for i := range plans {
		payer := isps[rng.IntN(3)]
		payee := isps[(indexOf(isps, payer)+1+rng.IntN(2))%3]
		amount := 1 + rng.Int64N(3_000)
		p := plan{order: newOrder(payer, payee, amount), dup: rng.IntN(4) == 0}
		switch r := rng.IntN(100); {
		case r < 55:
			p.kind = 0
		case r < 80:
			p.kind = 1
		default:
			p.kind = 2
		}
		plans[i] = p
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var sweepers sync.WaitGroup
	for range 2 {
		sweepers.Add(1)
		go func() {
			defer sweepers.Done()
			_ = e.svc.RunSweeper(ctx, 10*time.Millisecond)
		}()
	}

	var (
		violation atomic.Value // string
		checkerWg sync.WaitGroup
		checks    atomic.Int64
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
			var total int64
			for _, v := range snap.Reserves {
				total += v
			}
			if total+snap.HeldCents != snap.InitialTotalCents {
				violation.CompareAndSwap(nil, "conservation broken during the run")
			}
			checks.Add(1)
			time.Sleep(3 * time.Millisecond)
		}
	}()

	requireNoErrors(t, parallel(orders, 24, func(i int) error {
		p := plans[i]
		if err := e.place(p.order); err != nil {
			return err
		}
		if p.dup {
			if err := e.place(p.order); err != nil {
				return err
			}
		}
		switch p.kind {
		case 0:
			return e.accept(p.order)
		case 1:
			return e.refuse(p.order, contracts.ReasonAccountNotFound)
		}
		return nil
	}))

	require.Eventually(t, func() bool {
		return scalar[int](t, e.pool, "SELECT count(*) FROM transfers WHERE status = 'AWAITING_ACCEPT'") == 0
	}, 30*time.Second, 25*time.Millisecond, "every transfer must reach a final state")
	stopChecker()
	checkerWg.Wait()
	cancel()
	sweepers.Wait()

	if v := violation.Load(); v != nil {
		t.Fatalf("%s", v)
	}
	assert.Greater(t, checks.Load(), int64(10))

	snap := e.assertConserved()
	assert.EqualValues(t, 3*reserveEach, snap.InitialTotalCents)
	assert.Zero(t, snap.HeldCents)
	assert.Zero(t, snap.DuplicateSettlements)
	assert.EqualValues(t, orders, snap.Transfers[contracts.TransferSettled].Count+snap.Transfers[contracts.TransferRejected].Count)
	e.assertLedgerMatchesReserves()
	for _, ispb := range isps {
		for shard, v := range e.shardBalances(ispb) {
			assert.GreaterOrEqual(t, v, int64(0), "%s shard %d", ispb, shard)
		}
	}

	// O cenário precisa ter exercitado o que queremos provar.
	slow, fast := e.holdsMetric(holdSlow), e.holdsMetric(holdFast)
	insufficient := e.transfersMetric(contracts.TransferRejected, contracts.ReasonInsufficientReserve)
	timeouts := e.transfersMetric(contracts.TransferRejected, contracts.ReasonTimeout)
	t.Logf("holds: fast=%v slow=%v; rejected: insufficient=%v timeout=%v; settled=%d; %d consistent snapshots",
		fast, slow, insufficient, timeouts, snap.Transfers[contracts.TransferSettled].Count, checks.Load())
	assert.Greater(t, slow, float64(0), "the slow path (all shards locked) must have run")
	assert.Greater(t, fast, float64(0), "the fast path must have run")
	assert.Greater(t, insufficient, float64(0), "the reserves must have been exhausted at some point")
	assert.Greater(t, timeouts, float64(0), "the sweeper must have released holds")

	// As estatísticas do PostgreSQL chegam com até ~1s de atraso.
	time.Sleep(2500 * time.Millisecond)
	assert.Zero(t, scalar[int64](t, e.pool, "SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()"),
		"PostgreSQL must not have detected a single deadlock")
}

func indexOf(xs []string, x string) int {
	for i := range xs {
		if xs[i] == x {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------- migração 0002

// A migração 0002 sobre um banco já usado (esquema da 0001, com dinheiro
// circulando) preserva o total exato, centavo por centavo, divide cada saldo
// pelos 16 shards com o resto no shard 0, mantém as transferências em espera
// (que continuam podendo ser liquidadas ou devolvidas) e deixa a view de
// compatibilidade com os mesmos números.
func TestMigration0002PreservesTheExactTotal(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx := ctxT(t)

	// 1. Esquema da 0001 apenas.
	init0001, err := migrationsFS.ReadFile("migrations/0001_init.sql")
	require.NoError(t, err)
	require.NoError(t, db.Migrate(ctx, pool, fstest.MapFS{"0001_init.sql": &fstest.MapFile{Data: init0001}}))
	require.Equal(t, "BASE TABLE", scalar[string](t, pool,
		"SELECT table_type FROM information_schema.tables WHERE table_name = 'reserve_accounts'"))

	// 2. Dados da 0001: saldos com resto de divisão (3, 7), um valor enorme, um
	// participante zerado, e duas transferências em espera com HOLD já feito.
	const ispbD = "00000004"
	initial := map[string]int64{ispbA: 50_000_003, ispbB: 7, ispbC: 123_456_789_012_345, ispbD: 0}
	o1 := newOrder(ispbA, ispbB, 1_000)
	o2 := newOrder(ispbA, ispbC, 2_500)
	held := map[string]int64{ispbA: o1.AmountCents + o2.AmountCents}
	var initialTotal int64
	for ispb, cents := range initial {
		initialTotal += cents
		_, err := pool.Exec(ctx, "INSERT INTO reserve_accounts (ispb, balance_cents) VALUES ($1, $2)", ispb, cents-held[ispb])
		require.NoError(t, err)
		_, err = pool.Exec(ctx, "INSERT INTO ledger_entries (ispb, delta_cents, kind) VALUES ($1, $2, 'INITIAL')", ispb, cents)
		require.NoError(t, err)
	}
	_, err = pool.Exec(ctx, "INSERT INTO spi_meta (id, initial_total_cents) VALUES (1, $1)", initialTotal)
	require.NoError(t, err)
	for _, o := range []contracts.PaymentOrder{o1, o2} {
		_, err = pool.Exec(ctx, `
INSERT INTO transfers (end_to_end_id, payer_ispb, payer_account, payer_name, payee_ispb, payee_account,
                       amount_cents, status, order_created_at, accept_deadline)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'AWAITING_ACCEPT', now(), now() + interval '1 hour')`,
			o.EndToEndID, o.PayerISPB, o.PayerAccount, o.PayerName, o.PayeeISPB, o.PayeeAccount, o.AmountCents)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, "INSERT INTO ledger_entries (end_to_end_id, ispb, delta_cents, kind) VALUES ($1, $2, $3, 'HOLD')",
			o.EndToEndID, o.PayerISPB, -o.AmountCents)
		require.NoError(t, err)
	}
	before := make(map[string]int64)
	for ispb := range initial {
		before[ispb] = scalar[int64](t, pool, "SELECT balance_cents FROM reserve_accounts WHERE ispb = $1", ispb)
	}

	// 3. Migra para o esquema atual (aplica a 0002).
	require.NoError(t, Migrate(ctx, pool))
	require.NoError(t, Migrate(ctx, pool), "Migrate must stay idempotent")
	assert.Equal(t, "VIEW", scalar[string](t, pool,
		"SELECT table_type FROM information_schema.tables WHERE table_name = 'reserve_accounts'"))
	_, err = pool.Exec(ctx, "UPDATE reserve_accounts SET balance_cents = 0")
	assert.Error(t, err, "the compatibility view is read-only: an old instance cannot silently diverge")

	// 4. O total é exato, por participante e no conjunto.
	for ispb, was := range before {
		shards := shardBalancesOf(t, pool, ispb)
		assert.Equal(t, was, sum(shards), "%s: Σ shards must equal the old balance", ispb)
		assert.Equal(t, was, scalar[int64](t, pool, "SELECT balance_cents FROM reserve_accounts WHERE ispb = $1", ispb), "%s: view", ispb)
		assert.Equal(t, ReserveShards, scalar[int](t, pool, "SELECT count(*) FROM reserve_shards WHERE ispb = $1", ispb))
		base, rem := was/ReserveShards, was%ReserveShards
		assert.Equal(t, base+rem, shards[0], "%s: the remainder goes to shard 0", ispb)
		for shard := 1; shard < ReserveShards; shard++ {
			assert.Equal(t, base, shards[shard], "%s shard %d", ispb, shard)
		}
	}
	reg := prometheus.NewRegistry()
	cfg := Config{AcceptTimeout: 10 * time.Second, SweepInterval: 20 * time.Millisecond}
	e := &env{t: t, pool: pool, svc: NewService(pool, cfg, NewMetrics(reg), testLogger), reg: reg, cfg: cfg}
	snap := e.assertConserved()
	assert.Equal(t, initialTotal, snap.InitialTotalCents)
	assert.Equal(t, o1.AmountCents+o2.AmountCents, snap.HeldCents)
	e.assertLedgerMatchesReserves()
	ok, err := Bootstrap(ctx, pool, nil, testLogger)
	require.NoError(t, err)
	assert.False(t, ok, "an already initialized SPI is not bootstrapped again")

	// 5. As transferências em espera da época da 0001 continuam funcionando:
	// uma liquida (credita o shard do hash na reserva do recebedor), a outra é
	// recusada (devolve ao shard do hash do pagador).
	payeeShards := e.shardBalances(ispbB)
	require.NoError(t, e.accept(o1))
	hash1 := shardOf(o1.EndToEndID, ReserveShards)
	for shard, v := range e.shardBalances(ispbB) {
		want := payeeShards[shard]
		if shard == hash1 {
			want += o1.AmountCents
		}
		assert.Equal(t, want, v, "SETTLE after the migration: shard %d", shard)
	}
	payerShards := e.shardBalances(ispbA)
	require.NoError(t, e.refuse(o2, contracts.ReasonAccountNotFound))
	hash2 := shardOf(o2.EndToEndID, ReserveShards)
	for shard, v := range e.shardBalances(ispbA) {
		want := payerShards[shard]
		if shard == hash2 {
			want += o2.AmountCents
		}
		assert.Equal(t, want, v, "RELEASE after the migration: shard %d", shard)
	}
	snap = e.assertConserved()
	assert.Zero(t, snap.HeldCents)
	assert.EqualValues(t, initial[ispbA]-o1.AmountCents, e.reserve(ispbA))
	assert.EqualValues(t, initial[ispbB]+o1.AmountCents, e.reserve(ispbB))
	assert.EqualValues(t, initial[ispbC], e.reserve(ispbC))
	e.assertLedgerMatchesReserves()

	// 6. E o serviço novo opera normalmente sobre o banco migrado.
	o3 := newOrder(ispbC, ispbA, 123_456_789)
	require.NoError(t, e.place(o3))
	require.NoError(t, e.accept(o3))
	assert.Equal(t, contracts.TransferSettled, e.getTransfer(o3.EndToEndID).Status)
	e.assertConserved()
	e.assertLedgerMatchesReserves()
}
