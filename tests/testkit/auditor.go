package testkit

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// RequiredInvariants são as invariantes da seção 6.5 de docs/arquitetura/contratos.md
// que todo relatório do auditor deve trazer.
var RequiredInvariants = []string{
	"spi_conservation",
	"no_duplicate_settlement",
	"psp_ledger_matches_balance",
	"global_conservation",
	"psp_backing",
	"all_final",
	"cross_reconciliation",
}

// auditorMaxWait é o teto de espera que o auditor aceita por chamada.
const auditorMaxWait = 60 * time.Second

// Auditor consulta GET /v1/report do auditor (mTLS, certificado tester). Com
// wait > 0 o auditor espera a quiescência até esse limite antes de verificar;
// com wait == 0 verifica o estado atual. O relatório pode vir não quiescente
// se o limite estourar: confira report.Quiescent.
func (e *Env) Auditor(ctx context.Context, wait time.Duration) (contracts.AuditReport, error) {
	hc, err := e.MTLSClient("auditor")
	if err != nil {
		return contracts.AuditReport{}, err
	}
	q := url.Values{}
	if wait > 0 {
		q.Set("wait", formatWait(wait))
	}
	u := e.API("auditor") + "/v1/report"
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	cctx, cancel := context.WithTimeout(ctx, wait+30*time.Second)
	defer cancel()
	resp, err := Do(cctx, hc, http.MethodGet, u, nil, nil)
	if err != nil {
		return contracts.AuditReport{}, fmt.Errorf("auditor report: %w", err)
	}
	if resp.Status != http.StatusOK {
		return contracts.AuditReport{}, fmt.Errorf("auditor report: %s", resp)
	}
	var rep contracts.AuditReport
	if err := resp.JSON(&rep); err != nil {
		return contracts.AuditReport{}, fmt.Errorf("auditor report: %w", err)
	}
	return rep, nil
}

// AuditUntilQuiescent chama o auditor repetidamente (cada chamada espera até
// 60 s) até o relatório vir quiescente ou maxWait esgotar. Devolve o último
// relatório e o tempo gasto; um relatório não quiescente no fim não é erro.
func (e *Env) AuditUntilQuiescent(ctx context.Context, maxWait time.Duration) (contracts.AuditReport, time.Duration, error) {
	start := time.Now()
	for {
		remaining := maxWait - time.Since(start)
		if remaining < time.Second {
			remaining = time.Second
		}
		w := min(remaining, auditorMaxWait)
		callStart := time.Now()
		rep, err := e.Auditor(ctx, w)
		if err != nil {
			// Falhas transitórias (auditor reiniciando, PSP fora) são tentadas de novo.
			if time.Since(start) >= maxWait || ctx.Err() != nil {
				return rep, time.Since(start), err
			}
			if serr := sleepCtx(ctx, time.Second); serr != nil {
				return rep, time.Since(start), serr
			}
			continue
		}
		if rep.Quiescent || time.Since(start) >= maxWait {
			return rep, time.Since(start), nil
		}
		// Se o auditor devolveu logo (sem segurar a chamada até o limite), evita
		// martelá-lo em laço fechado.
		if time.Since(callStart) < time.Second {
			if serr := sleepCtx(ctx, 500*time.Millisecond); serr != nil {
				return rep, time.Since(start), serr
			}
		}
	}
}

func formatWait(d time.Duration) string {
	if d%time.Second == 0 {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return fmt.Sprintf("%dms", d.Milliseconds())
}

// CustomerTotal soma os saldos de clientes de todos os PSPs do relatório.
func CustomerTotal(rep contracts.AuditReport) int64 {
	var sum int64
	for _, p := range rep.PSPs {
		sum += p.CustomerBalanceCents
	}
	return sum
}

// AuditProblems lista, em texto legível, o que impede o relatório de provar a
// conservação: invariantes violadas, invariantes exigidas ausentes e, se
// requireQuiescent, relatório não quiescente (as invariantes de quiescência só
// valem quando o sistema está parado). Lista vazia significa auditoria OK.
func AuditProblems(rep contracts.AuditReport, requireQuiescent bool) []string {
	var problems []string
	have := make(map[string]contracts.InvariantResult, len(rep.Invariants))
	for _, inv := range rep.Invariants {
		have[inv.Name] = inv
		if !inv.OK {
			problems = append(problems, fmt.Sprintf("invariant %s violated: %s", inv.Name, inv.Detail))
		}
	}
	for _, name := range RequiredInvariants {
		if _, ok := have[name]; !ok {
			problems = append(problems, fmt.Sprintf("invariant %s missing from the report", name))
		}
	}
	if !rep.OK {
		problems = append(problems, "report.ok is false")
	}
	if requireQuiescent && !rep.Quiescent {
		problems = append(problems, "system never became quiescent (payments still in intermediate states or outboxes not empty), so the quiescent-only invariants were not evaluated")
	}
	return problems
}

// FormatAuditReport formata o relatório para logs de falha.
func FormatAuditReport(rep contracts.AuditReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "auditor report taken_at=%s quiescent=%t ok=%t\n", rep.TakenAt.Format(time.RFC3339), rep.Quiescent, rep.OK)
	for _, inv := range rep.Invariants {
		mark := " OK "
		if !inv.OK {
			mark = "FAIL"
		}
		fmt.Fprintf(&b, "  [%s] %-28s %s\n", mark, inv.Name, inv.Detail)
	}
	s := rep.SPI
	fmt.Fprintf(&b, "  spi: initial_total=%d held=%d duplicate_settlements=%d outbox_pending=%d reserves=%s transfers=%s\n",
		s.InitialTotalCents, s.HeldCents, s.DuplicateSettlements, s.OutboxPending, fmtReserves(s.Reserves), fmtTotals(s.Transfers))
	for _, p := range rep.PSPs {
		fmt.Fprintf(&b, "  psp %s: customers=%d ledger=%d accounts=%d outbox_pending=%d outbound=%s inbound=%s\n",
			p.ISPB, p.CustomerBalanceCents, p.LedgerBalanceCents, p.AccountsCount, p.OutboxPending, fmtTotals(p.Outbound), fmtTotals(p.Inbound))
	}
	return b.String()
}

func fmtReserves(m map[string]int64) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return "{" + strings.Join(parts, " ") + "}"
}

func fmtTotals[K ~string](m map[K]contracts.StatusTotals) string {
	keys := make([]string, 0, len(m))
	byKey := make(map[string]contracts.StatusTotals, len(m))
	for k, v := range m {
		keys = append(keys, string(k))
		byKey[string(k)] = v
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d/%dc", k, byKey[k].Count, byKey[k].AmountCents))
	}
	return "{" + strings.Join(parts, " ") + "}"
}

// CheckAuditOK registra (sem interromper o teste) as invariantes violadas do
// relatório e devolve true se a auditoria passou. Exige relatório quiescente.
func CheckAuditOK(t testing.TB, rep contracts.AuditReport) bool {
	t.Helper()
	problems := AuditProblems(rep, true)
	if len(problems) == 0 {
		t.Logf("auditor OK (quiescent)\n%s", FormatAuditReport(rep))
		return true
	}
	t.Errorf("auditor reported problems:\n  - %s\n%s", strings.Join(problems, "\n  - "), FormatAuditReport(rep))
	return false
}

// RequireAuditOK falha o teste, imprimindo de forma legível as invariantes
// violadas, se o relatório não for OK e quiescente.
func RequireAuditOK(t testing.TB, rep contracts.AuditReport) {
	t.Helper()
	if !CheckAuditOK(t, rep) {
		t.FailNow()
	}
}
