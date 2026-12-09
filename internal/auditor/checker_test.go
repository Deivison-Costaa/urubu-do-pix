package auditor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

func invariantNames(rep contracts.AuditReport) []string {
	names := make([]string, 0, len(rep.Invariants))
	for _, inv := range rep.Invariants {
		names = append(names, inv.Name)
	}
	return names
}

func allInvariantNames() []string {
	return append(append([]string(nil), AlwaysInvariants...), QuiescentInvariants...)
}

// pend marca um pagamento PENDING no PSP A (estado intermediário permanente,
// até alguém remover).
func pend(f *fakeCluster) {
	f.in.PSPs[0].Outbound[contracts.PaymentPending] = contracts.StatusTotals{Count: 1, AmountCents: 100}
}

func unpend(f *fakeCluster) {
	delete(f.in.PSPs[0].Outbound, contracts.PaymentPending)
}

func TestChecker_QuiescentSystemYieldsFullOKReport(t *testing.T) {
	f := newFakeCluster(t, baseline())
	checker := f.checker(fastOptions())

	start := time.Now()
	rep, err := checker.Check(context.Background(), 0)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.True(t, rep.Quiescent)
	assert.True(t, rep.OK)
	assert.Equal(t, allInvariantNames(), invariantNames(rep))
	for _, inv := range rep.Invariants {
		assert.True(t, inv.OK, "%s: %s", inv.Name, inv.Detail)
	}
	assert.Equal(t, initialTotal, rep.SPI.InitialTotalCents)
	require.Len(t, rep.PSPs, 3)
	assert.Equal(t, ispbA, rep.PSPs[0].ISPB)
	assert.WithinDuration(t, time.Now(), rep.TakenAt, 5*time.Second)
	assert.GreaterOrEqual(t, elapsed, fastOptions().StableGap, "a prova de repouso leva pelo menos o intervalo de estabilidade")
	assert.NotEmpty(t, f.listRequests(), "em repouso as listas são lidas")
}

func TestChecker_ReportsViolationsFoundAtRest(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(f *fakeCluster)
		wantFail []string
	}{
		{"reserva a mais", func(f *fakeCluster) { f.in.SPI.Reserves[ispbA] += 100 }, []string{"spi_conservation", "psp_backing"}},
		{"liquidacao duplicada", func(f *fakeCluster) { f.in.SPI.DuplicateSettlements = 1 }, []string{"no_duplicate_settlement"}},
		{"ledger divergente", func(f *fakeCluster) { f.in.PSPs[1].LedgerBalanceCents++ }, []string{"psp_ledger_matches_balance"}},
		{"IN orfao", func(f *fakeCluster) {
			f.in.Payments[ispbC] = append(f.in.Payments[ispbC], payment("E8", contracts.DirectionIn, "COMPLETED", 100, ispbA))
			recount(&f.in)
		}, []string{"cross_reconciliation"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := baseline()
			f := newFakeCluster(t, in)
			f.locked(func() { tt.mutate(f) })

			rep, err := f.checker(fastOptions()).Check(context.Background(), 0)

			require.NoError(t, err)
			assert.True(t, rep.Quiescent)
			assert.False(t, rep.OK)
			assert.ElementsMatch(t, tt.wantFail, failing(rep.Invariants))
		})
	}
}

func TestChecker_QuiescenceNeedsTwoStableCollections(t *testing.T) {
	f := newFakeCluster(t, baseline())
	var roundsAtFirstList int
	f.snapshotHook = func(source string, n int) {
		// Na 2ª leitura o PSP A muda de número (nada que quebre invariantes):
		// a leitura 1 e a 2 são ambas quiescentes, mas diferentes.
		if source == "spi" && n == 2 {
			f.in.PSPs[0].AccountsCount++
		}
	}
	f.listHook = func(source string, n int) {
		if roundsAtFirstList == 0 {
			roundsAtFirstList = f.snapshotCalls["spi"]
		}
	}

	rep, err := f.checker(fastOptions()).Check(context.Background(), 5*time.Second)

	require.NoError(t, err)
	assert.True(t, rep.Quiescent)
	assert.True(t, rep.OK)
	assert.GreaterOrEqual(t, f.read(&roundsAtFirstList), 3,
		"duas leituras quiescentes mas diferentes não bastam: as listas só podem ser lidas depois de duas idênticas")
	assert.Equal(t, int64(51), rep.PSPs[0].AccountsCount, "o relatório usa a leitura estável")
}

func TestChecker_SingleQuiescentReadingIsNotEnough(t *testing.T) {
	f := newFakeCluster(t, baseline())
	f.snapshotHook = func(source string, n int) {
		if source == "spi" && n >= 2 {
			f.in.SPI.OutboxPending = 1 // a 1ª leitura foi só um instante de calma
		}
	}

	rep, err := f.checker(fastOptions()).Check(context.Background(), 0)

	require.NoError(t, err)
	assert.False(t, rep.Quiescent)
	assert.Equal(t, AlwaysInvariants, invariantNames(rep), "sem quiescência e sem wait, as de quiescência não são avaliadas")
	assert.True(t, rep.OK, "wait=0: ok = as avaliadas estão ok")
	assert.Empty(t, f.listRequests(), "sem repouso confirmado as listas nem são lidas")
}

func TestChecker_NotQuiescentWithoutWaitStillCatchesAlwaysViolations(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f)
	f.in.SPI.DuplicateSettlements = 2

	rep, err := f.checker(fastOptions()).Check(context.Background(), 0)

	require.NoError(t, err)
	assert.False(t, rep.Quiescent)
	assert.False(t, rep.OK)
	assert.Equal(t, []string{"no_duplicate_settlement"}, failing(rep.Invariants))
}

func TestChecker_WaitTimesOut(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f)
	const wait = 150 * time.Millisecond

	start := time.Now()
	rep, err := f.checker(fastOptions()).Check(context.Background(), wait)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.False(t, rep.Quiescent)
	assert.False(t, rep.OK)
	assert.GreaterOrEqual(t, elapsed, wait, "espera o prazo inteiro")
	assert.Less(t, elapsed, 3*time.Second)
	assert.Equal(t, allInvariantNames(), invariantNames(rep), "wait > 0: todas as invariantes aparecem")
	for _, inv := range rep.Invariants {
		if contains(AlwaysInvariants, inv.Name) {
			assert.True(t, inv.OK, "%s: %s", inv.Name, inv.Detail)
			continue
		}
		assert.False(t, inv.OK, inv.Name)
		assert.Equal(t, "not quiescent within 150ms: psp 00000001 pending=1 (100c)", inv.Detail, inv.Name)
	}
	assert.Empty(t, f.listRequests())
	assert.Greater(t, f.snapshotRounds(), 3, "ficou coletando enquanto esperava")
}

func TestChecker_WaitDetailUsesSecondsWhenWholeSeconds(t *testing.T) {
	assert.Equal(t, "60s", formatWait(60*time.Second))
	assert.Equal(t, "1500ms", formatWait(1500*time.Millisecond))
	assert.Equal(t, "200ms", formatWait(200*time.Millisecond))
}

func TestChecker_WaitUntilQuiescent(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f)
	f.snapshotHook = func(source string, n int) {
		if source == "spi" && n == 6 {
			unpend(f)
		}
	}

	start := time.Now()
	rep, err := f.checker(fastOptions()).Check(context.Background(), 10*time.Second)

	require.NoError(t, err)
	assert.True(t, rep.Quiescent)
	assert.True(t, rep.OK)
	assert.Equal(t, allInvariantNames(), invariantNames(rep))
	assert.Less(t, time.Since(start), 5*time.Second, "não espera o prazo inteiro quando o sistema acalma")
}

func TestChecker_ChangeWhileReadingListsRestartsTheProof(t *testing.T) {
	f := newFakeCluster(t, baseline())
	f.listHook = func(source string, n int) {
		if source == "spi" && n == 1 {
			f.in.PSPs[0].AccountsCount++ // o sistema se mexeu durante a leitura das listas
		}
	}

	rep, err := f.checker(fastOptions()).Check(context.Background(), 5*time.Second)

	require.NoError(t, err)
	assert.True(t, rep.Quiescent)
	assert.True(t, rep.OK)
	transferReads := 0
	for _, r := range f.listRequests() {
		if strings.HasPrefix(r, "spi ") {
			transferReads++
		}
	}
	assert.Equal(t, 2, transferReads, "as listas foram lidas de novo depois que os snapshots mudaram")
}

func TestChecker_ConstantChurnNeverDeclaresQuiescence(t *testing.T) {
	f := newFakeCluster(t, baseline())
	// Cada leitura é quiescente, mas o saldo de conta mexe sempre.
	f.snapshotHook = func(source string, n int) {
		if source == ispbA {
			f.in.PSPs[0].AccountsCount++
		}
	}

	rep, err := f.checker(fastOptions()).Check(context.Background(), 120*time.Millisecond)

	require.NoError(t, err)
	assert.False(t, rep.Quiescent)
	assert.False(t, rep.OK)
	assert.Empty(t, f.listRequests())
}

func TestChecker_SourceDownIsAnError(t *testing.T) {
	for _, wait := range []time.Duration{0, 100 * time.Millisecond} {
		f := newFakeCluster(t, baseline())
		f.servers[ispbC].Close()

		_, err := f.checker(fastOptions()).Check(context.Background(), wait)

		require.Error(t, err, "wait=%s", wait)
		assert.Contains(t, err.Error(), "psp 00000003")
	}
}

func TestChecker_SourceFailingWhileReadingListsIsAnError(t *testing.T) {
	f := newFakeCluster(t, baseline())
	f.listHook = func(source string, n int) {
		if source == ispbB {
			f.status[ispbB] = 500
		}
	}

	_, err := f.checker(fastOptions()).Check(context.Background(), 0)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "psp 00000002")
}

func TestChecker_ContextCancelStopsTheWait(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := f.checker(fastOptions()).Check(ctx, time.Minute)

	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "%v", err)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestChecker_NegativeWaitMeansNoWait(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f)

	rep, err := f.checker(fastOptions()).Check(context.Background(), -time.Hour)

	require.NoError(t, err)
	assert.False(t, rep.Quiescent)
	assert.True(t, rep.OK)
	assert.Equal(t, AlwaysInvariants, invariantNames(rep))
}

func TestChecker_RecheckAbsorbsTransientReadSkew(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f) // sem repouso: o caminho que relê
	f.snapshotHook = func(source string, n int) {
		if source != ispbA {
			return
		}
		// O 1º snapshot do PSP A sai torto (livro-razão +1); o seguinte já normal.
		switch n {
		case 1:
			f.in.PSPs[0].LedgerBalanceCents++
		case 2:
			f.in.PSPs[0].LedgerBalanceCents--
		}
	}

	rep, err := f.checker(fastOptions()).Check(context.Background(), 0)

	require.NoError(t, err)
	assert.True(t, rep.OK, "%v", rep.Invariants)
	assert.Equal(t, 2, f.snapshotCount(ispbA))
}

func TestChecker_RecheckKeepsPersistentViolations(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f)
	f.in.PSPs[0].LedgerBalanceCents++

	rep, err := f.checker(fastOptions()).Check(context.Background(), 0)

	require.NoError(t, err)
	assert.False(t, rep.OK)
	assert.Equal(t, []string{"psp_ledger_matches_balance"}, failing(rep.Invariants))
	assert.Equal(t, 1+defaultRecheckAttempts, f.snapshotCount(ispbA), "leitura inicial + releituras")
}

func TestChecker_RecheckCanBeDisabled(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f)
	f.in.PSPs[0].LedgerBalanceCents++
	opts := fastOptions()
	opts.RecheckAttempts = -1

	rep, err := f.checker(opts).Check(context.Background(), 0)

	require.NoError(t, err)
	assert.False(t, rep.OK)
	assert.Equal(t, 1, f.snapshotCount(ispbA))
}

func TestChecker_RecheckDoesNotApplyAtRest(t *testing.T) {
	// Em repouso as leituras são idênticas e confirmadas; não há o que reler.
	f := newFakeCluster(t, baseline())
	f.in.PSPs[0].LedgerBalanceCents++

	rep, err := f.checker(fastOptions()).Check(context.Background(), 0)

	require.NoError(t, err)
	assert.False(t, rep.OK)
	assert.Equal(t, []string{"psp_ledger_matches_balance"}, failing(rep.Invariants))
}

func TestChecker_ReportJSONHasNoNullInvariants(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f)

	rep, err := f.checker(fastOptions()).Check(context.Background(), 0)

	require.NoError(t, err)
	assert.NotNil(t, rep.Invariants)
	assert.NotNil(t, rep.PSPs)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestChecker_NotQuiescentDetailNamesWhatBlocksTheRest(t *testing.T) {
	f := newFakeCluster(t, baseline())
	f.in.SPI.Transfers[contracts.TransferAwaitingAccept] = contracts.StatusTotals{Count: 2, AmountCents: 300}
	f.in.SPI.OutboxPending = 1
	f.in.PSPs[2].Inbound[contracts.InboundAccepted] = contracts.StatusTotals{Count: 2, AmountCents: 300}

	rep, err := f.checker(fastOptions()).Check(context.Background(), 60*time.Millisecond)

	require.NoError(t, err)
	assert.Equal(t,
		"not quiescent within 60ms: spi awaiting_accept=2 (300c); spi outbox_pending=1; psp 00000003 accepted=2 (300c)",
		byName(t, rep.Invariants, InvCrossReconciliation).Detail)
}

func TestChecker_NotQuiescentBecauseTheNumbersKeepChanging(t *testing.T) {
	f := newFakeCluster(t, baseline())
	f.snapshotHook = func(source string, n int) {
		if source == ispbA {
			f.in.PSPs[0].AccountsCount++
		}
	}

	rep, err := f.checker(fastOptions()).Check(context.Background(), 60*time.Millisecond)

	require.NoError(t, err)
	assert.Equal(t, "not quiescent within 60ms: snapshots kept changing between reads",
		byName(t, rep.Invariants, InvAllFinal).Detail)
}
