package auditor

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

const (
	ispbA = "00000001"
	ispbB = "00000002"
	ispbC = "00000003"

	initialTotal = int64(150_000_000)
)

func transfer(e2e, payer, payee string, amount int64, st contracts.TransferStatus) contracts.AuditTransfer {
	return contracts.AuditTransfer{EndToEndID: e2e, PayerISPB: payer, PayeeISPB: payee, AmountCents: amount, Status: st}
}

func payment(e2e, dir, status string, amount int64, counterparty string) contracts.AuditPayment {
	return contracts.AuditPayment{EndToEndID: e2e, Direction: dir, Status: status, AmountCents: amount, CounterpartyISPB: counterparty}
}

// baseline é um sistema em repouso e correto, com todos os casos felizes e de
// rejeição da SAGA:
//
//	E1  A -> B  10000  SETTLED   (A: OUT COMPLETED, B: IN COMPLETED)
//	E2  B -> C   5000  REJECTED  (B: OUT REFUNDED, C: IN REJECTED: conta inexistente)
//	E3  A -> C   2500  REJECTED  (A: OUT REFUNDED, C: sem IN: timeout antes de chegar)
//	E4  A -> A    700  INTERNAL  (só no PSP A, nunca no SPI)
//	E5  A         900  OUT REJECTED (recusado antes do débito, nunca no SPI)
func baseline() Input {
	in := Input{
		SPI: contracts.SPISnapshot{
			InitialTotalCents: initialTotal,
			Reserves:          map[string]int64{ispbA: 49_990_000, ispbB: 50_010_000, ispbC: 50_000_000},
		},
		PSPs: []contracts.PSPSnapshot{
			{ISPB: ispbA, AccountsCount: 50, CustomerBalanceCents: 49_990_000, LedgerBalanceCents: 49_990_000},
			{ISPB: ispbB, AccountsCount: 50, CustomerBalanceCents: 50_010_000, LedgerBalanceCents: 50_010_000},
			{ISPB: ispbC, AccountsCount: 50, CustomerBalanceCents: 50_000_000, LedgerBalanceCents: 50_000_000},
		},
		Transfers: []contracts.AuditTransfer{
			transfer("E1", ispbA, ispbB, 10000, contracts.TransferSettled),
			transfer("E2", ispbB, ispbC, 5000, contracts.TransferRejected),
			transfer("E3", ispbA, ispbC, 2500, contracts.TransferRejected),
		},
		Payments: map[string][]contracts.AuditPayment{
			ispbA: {
				payment("E1", contracts.DirectionOut, "COMPLETED", 10000, ispbB),
				payment("E3", contracts.DirectionOut, "REFUNDED", 2500, ispbC),
				payment("E4", contracts.DirectionInternal, "COMPLETED", 700, ispbA),
				payment("E5", contracts.DirectionOut, "REJECTED", 900, ispbB),
			},
			ispbB: {
				payment("E2", contracts.DirectionOut, "REFUNDED", 5000, ispbC),
				payment("E1", contracts.DirectionIn, "COMPLETED", 10000, ispbA),
			},
			ispbC: {
				payment("E2", contracts.DirectionIn, "REJECTED", 5000, ispbB),
			},
		},
		Quiescent: true,
	}
	recount(&in)
	return in
}

// recount recalcula os contadores por estado dos snapshots a partir das
// listas, como os serviços fariam. Os testes que querem um snapshot
// inconsistente com as listas mexem nos campos depois (ou não chamam recount).
func recount(in *Input) {
	in.SPI.Transfers = map[contracts.TransferStatus]contracts.StatusTotals{}
	for _, t := range in.Transfers {
		s := in.SPI.Transfers[t.Status]
		s.Count++
		s.AmountCents += t.AmountCents
		in.SPI.Transfers[t.Status] = s
	}
	for i := range in.PSPs {
		p := &in.PSPs[i]
		p.Outbound = map[contracts.PaymentStatus]contracts.StatusTotals{}
		p.Inbound = map[contracts.InboundStatus]contracts.StatusTotals{}
		for _, pay := range in.Payments[p.ISPB] {
			if pay.Direction == contracts.DirectionIn {
				s := p.Inbound[contracts.InboundStatus(pay.Status)]
				s.Count++
				s.AmountCents += pay.AmountCents
				p.Inbound[contracts.InboundStatus(pay.Status)] = s
			} else {
				s := p.Outbound[contracts.PaymentStatus(pay.Status)]
				s.Count++
				s.AmountCents += pay.AmountCents
				p.Outbound[contracts.PaymentStatus(pay.Status)] = s
			}
		}
	}
}

func setStatus(t *testing.T, in *Input, ispb, e2e, direction, status string) {
	t.Helper()
	for i, p := range in.Payments[ispb] {
		if p.EndToEndID == e2e && p.Direction == direction {
			in.Payments[ispb][i].Status = status
			return
		}
	}
	t.Fatalf("payment %s/%s/%s not found", ispb, direction, e2e)
}

func setAmount(t *testing.T, in *Input, ispb, e2e, direction string, amount int64) {
	t.Helper()
	for i, p := range in.Payments[ispb] {
		if p.EndToEndID == e2e && p.Direction == direction {
			in.Payments[ispb][i].AmountCents = amount
			return
		}
	}
	t.Fatalf("payment %s/%s/%s not found", ispb, direction, e2e)
}

func pspIndex(t *testing.T, in *Input, ispb string) *contracts.PSPSnapshot {
	t.Helper()
	for i := range in.PSPs {
		if in.PSPs[i].ISPB == ispb {
			return &in.PSPs[i]
		}
	}
	t.Fatalf("psp %s not found", ispb)
	return nil
}

func failing(results []contracts.InvariantResult) []string {
	var out []string
	for _, r := range results {
		if !r.OK {
			out = append(out, r.Name)
		}
	}
	return out
}

func byName(t *testing.T, results []contracts.InvariantResult, name string) contracts.InvariantResult {
	t.Helper()
	for _, r := range results {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("invariant %s not in results %v", name, results)
	return contracts.InvariantResult{}
}

func TestEvaluate_Baseline(t *testing.T) {
	results := Evaluate(baseline())

	names := make([]string, 0, len(results))
	for _, r := range results {
		names = append(names, r.Name)
		assert.True(t, r.OK, "%s: %s", r.Name, r.Detail)
		assert.NotEmpty(t, r.Detail, r.Name)
	}
	assert.Equal(t, []string{
		"spi_conservation", "no_duplicate_settlement", "psp_ledger_matches_balance",
		"global_conservation", "psp_backing", "all_final", "cross_reconciliation",
	}, names, "nomes exatos da seção 6.5, sempre antes das de quiescência")

	assert.Equal(t, "reserves=150000000 held=0 initial=150000000", byName(t, results, "spi_conservation").Detail)
	assert.Equal(t, "transfers=3 out=4 in=2 internal_ignored=1", byName(t, results, "cross_reconciliation").Detail)
}

func TestEvaluate_Violations(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(t *testing.T, in *Input)
		wantFail   []string
		wantDetail map[string]string // invariante -> trecho esperado do detalhe
	}{
		{
			name: "reserva a mais",
			mutate: func(_ *testing.T, in *Input) {
				in.SPI.Reserves[ispbA] += 100
			},
			wantFail:   []string{"spi_conservation", "psp_backing"},
			wantDetail: map[string]string{"spi_conservation": "reserves=150000100 held=0 initial=150000000 diff=100"},
		},
		{
			name: "held errado",
			mutate: func(_ *testing.T, in *Input) {
				in.SPI.HeldCents = 5000
			},
			wantFail:   []string{"spi_conservation", "all_final"},
			wantDetail: map[string]string{"spi_conservation": "held=5000", "all_final": "spi held=5000c"},
		},
		{
			name: "ledger divergente",
			mutate: func(t *testing.T, in *Input) {
				pspIndex(t, in, ispbB).LedgerBalanceCents++
			},
			wantFail:   []string{"psp_ledger_matches_balance"},
			wantDetail: map[string]string{"psp_ledger_matches_balance": "00000002 ledger=50010001 customers=50010000 MISMATCH diff=1"},
		},
		{
			name: "liquidacao duplicada",
			mutate: func(_ *testing.T, in *Input) {
				in.SPI.DuplicateSettlements = 1
			},
			wantFail:   []string{"no_duplicate_settlement"},
			wantDetail: map[string]string{"no_duplicate_settlement": "duplicate_settlements=1"},
		},
		{
			name: "pagamento PENDING",
			mutate: func(t *testing.T, in *Input) {
				setStatus(t, in, ispbA, "E1", contracts.DirectionOut, "PENDING")
				recount(in)
			},
			wantFail: []string{"all_final", "cross_reconciliation"},
			wantDetail: map[string]string{
				"all_final":            "psp 00000001 pending=1 (10000c)",
				"cross_reconciliation": "settled_out_not_completed=1",
			},
		},
		{
			name: "SETTLED com recebedor ainda ACCEPTED",
			mutate: func(t *testing.T, in *Input) {
				setStatus(t, in, ispbB, "E1", contracts.DirectionIn, "ACCEPTED")
				recount(in)
			},
			wantFail: []string{"all_final", "cross_reconciliation"},
			wantDetail: map[string]string{
				"all_final":            "psp 00000002 accepted=1",
				"cross_reconciliation": "settled_in_not_completed=1",
			},
		},
		{
			name: "REJECTED com pagador COMPLETED",
			mutate: func(t *testing.T, in *Input) {
				setStatus(t, in, ispbB, "E2", contracts.DirectionOut, "COMPLETED")
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "E2: spi REJECTED but payer 00000002 OUT is COMPLETED"},
		},
		{
			name: "REJECTED com recebedor COMPLETED",
			mutate: func(t *testing.T, in *Input) {
				setStatus(t, in, ispbC, "E2", contracts.DirectionIn, "COMPLETED")
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "rejected_in_not_rejected=1"},
		},
		{
			name: "REJECTED com recebedor ACCEPTED",
			mutate: func(t *testing.T, in *Input) {
				setStatus(t, in, ispbC, "E2", contracts.DirectionIn, "ACCEPTED")
				recount(in)
			},
			wantFail: []string{"all_final", "cross_reconciliation"},
		},
		{
			name: "SETTLED sem IN no recebedor",
			mutate: func(_ *testing.T, in *Input) {
				in.Payments[ispbB] = in.Payments[ispbB][:1] // fica só o OUT de E2
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "settled_without_in=1"},
		},
		{
			name: "OUT COMPLETED sem transferencia",
			mutate: func(_ *testing.T, in *Input) {
				in.Payments[ispbA] = append(in.Payments[ispbA], payment("E9", contracts.DirectionOut, "COMPLETED", 100, ispbB))
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "E9: psp 00000001 OUT is COMPLETED but spi has no transfer"},
		},
		{
			name: "OUT REFUNDED sem transferencia",
			mutate: func(_ *testing.T, in *Input) {
				in.Payments[ispbC] = append(in.Payments[ispbC], payment("E9", contracts.DirectionOut, "REFUNDED", 100, ispbB))
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "out_without_transfer=1"},
		},
		{
			name: "OUT PENDING sem transferencia (ordem perdida)",
			mutate: func(_ *testing.T, in *Input) {
				in.Payments[ispbA] = append(in.Payments[ispbA], payment("E9", contracts.DirectionOut, "PENDING", 100, ispbB))
				recount(in)
			},
			wantFail: []string{"all_final", "cross_reconciliation"},
		},
		{
			name: "OUT REJECTED que aparece no SPI",
			mutate: func(_ *testing.T, in *Input) {
				in.Transfers = append(in.Transfers, transfer("E5", ispbA, ispbB, 900, contracts.TransferRejected))
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "out_rejected_in_spi=1"},
		},
		{
			name: "IN orfao",
			mutate: func(_ *testing.T, in *Input) {
				in.Payments[ispbC] = append(in.Payments[ispbC], payment("E8", contracts.DirectionIn, "COMPLETED", 100, ispbA))
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "E8: psp 00000003 IN is COMPLETED but spi has no transfer (orphan)"},
		},
		{
			name: "IN no PSP errado",
			mutate: func(_ *testing.T, in *Input) {
				// O crédito de E1 foi parar no PSP C em vez do B.
				in.Payments[ispbB] = in.Payments[ispbB][:1]
				in.Payments[ispbC] = append(in.Payments[ispbC], payment("E1", contracts.DirectionIn, "COMPLETED", 10000, ispbA))
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "in_payee_mismatch=1"},
		},
		{
			name: "OUT em PSP que nao e o pagador",
			mutate: func(_ *testing.T, in *Input) {
				in.Payments[ispbC] = append(in.Payments[ispbC], payment("E1", contracts.DirectionOut, "COMPLETED", 10000, ispbB))
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "out_payer_mismatch=1"},
		},
		{
			name: "valor diferente no OUT",
			mutate: func(t *testing.T, in *Input) {
				setAmount(t, in, ispbA, "E1", contracts.DirectionOut, 10001)
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "E1: amount differs: spi=10000 payer 00000001 OUT=10001"},
		},
		{
			name: "valor diferente no IN",
			mutate: func(t *testing.T, in *Input) {
				setAmount(t, in, ispbB, "E1", contracts.DirectionIn, 9999)
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "E1: amount differs: spi=10000 payee 00000002 IN=9999"},
		},
		{
			name: "INTERNAL ignorado",
			mutate: func(_ *testing.T, in *Input) {
				for i := range 3 {
					in.Payments[ispbB] = append(in.Payments[ispbB], payment(fmt.Sprintf("EB%d", i), contracts.DirectionInternal, "COMPLETED", 100, ispbB))
					in.Payments[ispbC] = append(in.Payments[ispbC], payment(fmt.Sprintf("EC%d", i), contracts.DirectionInternal, "COMPLETED", 100, ispbC))
				}
				recount(in)
			},
			wantFail:   nil,
			wantDetail: map[string]string{"cross_reconciliation": "internal_ignored=7"},
		},
		{
			name: "INTERNAL que tambem esta no SPI",
			mutate: func(_ *testing.T, in *Input) {
				in.Transfers = append(in.Transfers, transfer("E4", ispbA, ispbA, 700, contracts.TransferRejected))
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "internal_in_spi=1"},
		},
		{
			name: "pagador desconhecido",
			mutate: func(_ *testing.T, in *Input) {
				in.Transfers = append(in.Transfers, transfer("E7", "00000009", ispbB, 100, contracts.TransferRejected))
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "payer_psp_unknown=1"},
		},
		{
			name: "transferencia ainda AWAITING_ACCEPT",
			mutate: func(_ *testing.T, in *Input) {
				in.Transfers = append(in.Transfers, transfer("E6", ispbA, ispbB, 100, contracts.TransferAwaitingAccept))
				in.Payments[ispbA] = append(in.Payments[ispbA], payment("E6", contracts.DirectionOut, "PENDING", 100, ispbB))
				recount(in)
			},
			wantFail: []string{"all_final", "cross_reconciliation"},
			wantDetail: map[string]string{
				"all_final":            "spi awaiting_accept=1 (100c)",
				"cross_reconciliation": "transfer_not_final=1",
			},
		},
		{
			name: "transferencia listada duas vezes",
			mutate: func(_ *testing.T, in *Input) {
				in.Transfers = append(in.Transfers, in.Transfers[0])
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "duplicate_transfer=1"},
		},
		{
			name: "pagamento listado duas vezes",
			mutate: func(_ *testing.T, in *Input) {
				in.Payments[ispbA] = append(in.Payments[ispbA], in.Payments[ispbA][0])
				recount(in)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "duplicate_payment=1"},
		},
		{
			name: "lista perdeu item que o snapshot conta",
			mutate: func(_ *testing.T, in *Input) {
				// Sem recount: o snapshot ainda conta o OUT de E3, a lista não.
				in.Payments[ispbA] = append(in.Payments[ispbA][:1], in.Payments[ispbA][2:]...)
			},
			wantFail:   []string{"cross_reconciliation"},
			wantDetail: map[string]string{"cross_reconciliation": "snapshot_list_mismatch=1"},
		},
		{
			name: "clientes perderam dinheiro",
			mutate: func(t *testing.T, in *Input) {
				p := pspIndex(t, in, ispbC)
				p.CustomerBalanceCents -= 100
				p.LedgerBalanceCents -= 100
			},
			wantFail: []string{"global_conservation", "psp_backing"},
			wantDetail: map[string]string{
				"global_conservation": "customers=149999900 initial=150000000",
				"psp_backing":         "00000003 reserve=50000000 customers=49999900 MISMATCH diff=100",
			},
		},
		{
			name: "PSP sem reserva no SPI",
			mutate: func(_ *testing.T, in *Input) {
				delete(in.SPI.Reserves, ispbB)
			},
			wantFail:   []string{"spi_conservation", "psp_backing"},
			wantDetail: map[string]string{"psp_backing": "00000002 reserve=missing"},
		},
		{
			name: "reserva de participante nao auditado",
			mutate: func(_ *testing.T, in *Input) {
				in.SPI.Reserves["00000009"] = 0
			},
			wantFail:   []string{"psp_backing"},
			wantDetail: map[string]string{"psp_backing": "00000009 reserve=0 has no psp snapshot"},
		},
		{
			name: "outbox do SPI nao vazia",
			mutate: func(_ *testing.T, in *Input) {
				in.SPI.OutboxPending = 2
			},
			wantFail:   []string{"all_final"},
			wantDetail: map[string]string{"all_final": "spi outbox_pending=2"},
		},
		{
			name: "outbox de PSP nao vazia",
			mutate: func(t *testing.T, in *Input) {
				pspIndex(t, in, ispbC).OutboxPending = 1
			},
			wantFail:   []string{"all_final"},
			wantDetail: map[string]string{"all_final": "psp 00000003 outbox_pending=1"},
		},
		{
			name: "SPI sem total inicial (sem bootstrap)",
			mutate: func(_ *testing.T, in *Input) {
				in.SPI.InitialTotalCents = 0
				in.SPI.Reserves = map[string]int64{}
			},
			wantFail: []string{"spi_conservation", "global_conservation", "psp_backing"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := baseline()
			tt.mutate(t, &in)
			results := Evaluate(in)

			assert.ElementsMatch(t, tt.wantFail, failing(results), "details: %v", results)
			for name, want := range tt.wantDetail {
				assert.Contains(t, byName(t, results, name).Detail, want, name)
			}
		})
	}
}

func TestEvaluate_NotQuiescentSkipsQuiescentInvariants(t *testing.T) {
	in := baseline()
	in.Quiescent = false
	// Dados que reprovariam a conciliação: não podem pesar sem quiescência.
	in.Payments[ispbC] = append(in.Payments[ispbC], payment("E8", contracts.DirectionIn, "COMPLETED", 100, ispbA))
	in.SPI.OutboxPending = 3

	results := Evaluate(in)

	require.Len(t, results, 3)
	assert.Equal(t, AlwaysInvariants, []string{results[0].Name, results[1].Name, results[2].Name})
	assert.Empty(t, failing(results))
}

func TestEvaluate_AlwaysInvariantsHoldWithPaymentInFlight(t *testing.T) {
	// A -> B de 10000 em AWAITING_ACCEPT: o valor está bloqueado na reserva de
	// A. Σ reservas + held continua igual ao total inicial.
	in := baseline()
	in.Quiescent = false
	in.SPI.Reserves = map[string]int64{ispbA: 49_990_000, ispbB: 50_000_000, ispbC: 50_000_000}
	in.SPI.HeldCents = 10000
	pspIndex(t, &in, ispbA).CustomerBalanceCents = 49_990_000
	pspIndex(t, &in, ispbA).LedgerBalanceCents = 49_990_000
	pspIndex(t, &in, ispbB).CustomerBalanceCents = 50_000_000
	pspIndex(t, &in, ispbB).LedgerBalanceCents = 50_000_000

	results := Evaluate(in)

	assert.Empty(t, failing(results))
	assert.Equal(t, "reserves=149990000 held=10000 initial=150000000", byName(t, results, "spi_conservation").Detail)
}

func TestEvaluate_CrossReconciliationReportsCountsAndAtMostTenExamples(t *testing.T) {
	in := baseline()
	for i := range 25 {
		in.Payments[ispbC] = append(in.Payments[ispbC], payment(fmt.Sprintf("EORPHAN%02d", i), contracts.DirectionIn, "COMPLETED", 100, ispbA))
	}
	in.Payments[ispbA] = append(in.Payments[ispbA], payment("EGHOST", contracts.DirectionOut, "COMPLETED", 100, ispbB))
	recount(&in)

	detail := byName(t, Evaluate(in), "cross_reconciliation").Detail

	assert.Contains(t, detail, "26 divergences (in_without_transfer=25, out_without_transfer=1)")
	examples := strings.SplitN(detail, "examples: ", 2)
	require.Len(t, examples, 2)
	list := strings.Split(examples[1], " | ")
	assert.Len(t, list, 10, "no máximo 10 exemplos")
	// O rodízio garante que o tipo raro aparece mesmo com 25 do outro.
	assert.Contains(t, examples[1], "EGHOST: psp 00000001 OUT is COMPLETED but spi has no transfer")
	assert.Contains(t, examples[1], "EORPHAN00")
}

func TestEvaluate_DoesNotMutateInput(t *testing.T) {
	in := baseline()
	in.PSPs[0], in.PSPs[2] = in.PSPs[2], in.PSPs[0] // C, B, A

	Evaluate(in)

	assert.Equal(t, []string{ispbC, ispbB, ispbA}, []string{in.PSPs[0].ISPB, in.PSPs[1].ISPB, in.PSPs[2].ISPB})
}

func TestEvaluate_Deterministic(t *testing.T) {
	in := baseline()
	in.Payments[ispbC] = append(in.Payments[ispbC], payment("EX", contracts.DirectionIn, "COMPLETED", 1, ispbA), payment("EY", contracts.DirectionIn, "COMPLETED", 1, ispbA))
	recount(&in)

	first := Evaluate(in)
	for range 20 {
		assert.Equal(t, first, Evaluate(in))
	}
}

func TestEvaluate_NoPSPSnapshotsIsNotVacuouslyOK(t *testing.T) {
	in := baseline()
	in.PSPs = nil

	results := Evaluate(in)

	assert.Contains(t, failing(results), "psp_ledger_matches_balance")
	assert.Contains(t, failing(results), "global_conservation")
	assert.Contains(t, failing(results), "psp_backing")
}
