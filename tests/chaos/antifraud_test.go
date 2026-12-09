//go:build chaos

package chaos

import (
	"math/rand/v2"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/tests/testkit"
)

const (
	// c5OpenLimit é a meta do critério C5: o circuit breaker abre em até 5 s
	// depois de o antifraude sair do ar.
	c5OpenLimit = 5 * time.Second

	circuitClosed   = 0
	circuitHalfOpen = 1
	circuitOpen     = 2
)

// lightAmounts sorteia valores até R$ 1.000 (o limite de contingência do
// antifraude), mas na maioria pequenos para não esgotar os saldos: 90% entre
// R$ 1 e R$ 50 e 10% entre R$ 100 e R$ 1.000.
func lightAmounts(r *rand.Rand) int64 {
	if r.IntN(10) == 0 {
		return 10_000 + r.Int64N(90_001)
	}
	return 100 + r.Int64N(4_901)
}

// antifraudeCalls lê os contadores psp_antifraude_calls_total do psp-a.
func antifraudeCalls(s *scenario) map[string]float64 {
	m, err := env.ServiceMetrics(s.ctx, "psp-a")
	require.NoError(s.t, err)
	out := map[string]float64{}
	for _, r := range []string{"ok", "error", "fallback_approved", "fallback_rejected", "circuit_open"} {
		out[r] = m.Sum("psp_antifraude_calls_total", "result", r)
	}
	return out
}

// TestC5AntifraudeDown (C5): com o antifraude fora do ar (proxy desligado) o
// circuit breaker do psp-a abre em até 5 s; com o circuito aberto, pagamentos
// abaixo do limite continuam aprovados em contingência (fraud_fallback=true) e
// os acima são recusados com FRAUD_CHECK_UNAVAILABLE. Reabilitado o antifraude,
// o circuito fecha sozinho.
func TestC5AntifraudeDown(t *testing.T) {
	s := newScenario(t, 15*time.Minute)
	tox := env.Toxiproxy()
	s.ensureCircuitClosed(90 * time.Second)

	// Carga leve de pagadores do psp-a (é o circuito do psp-a que se mede).
	run := s.startLoad(testkit.LoadConfig{
		Rate:       20,
		Duration:   90 * time.Second,
		PayerSlugs: []string{"a"},
		AmountFunc: lightAmounts,
	})
	s.sleep(5 * time.Second)
	st, err := s.circuitState()
	require.NoError(t, err)
	require.EqualValues(t, circuitClosed, st, "com o antifraude saudável o circuito deve estar fechado")
	callsBefore := antifraudeCalls(s)

	// Derruba o antifraude e mede o tempo até o circuito abrir.
	disabledAt := time.Now()
	require.NoError(t, tox.Disable(s.ctx, testkit.ProxyAntifraude), "desligar o proxy do antifraude")
	var openedAfter time.Duration
	for {
		state, err := s.circuitState()
		require.NoError(t, err)
		if state == circuitOpen {
			openedAfter = time.Since(disabledAt)
			break
		}
		if time.Since(disabledAt) > 20*time.Second {
			t.Fatalf("o circuito não abriu em 20 s (estado=%v)", state)
		}
		s.sleep(100 * time.Millisecond)
	}
	t.Logf("C5: circuit breaker aberto %s após derrubar o antifraude (meta: %s)", openedAfter.Round(time.Millisecond), c5OpenLimit)
	assert.LessOrEqual(t, openedAfter, c5OpenLimit, "C5: circuito demorou demais para abrir")

	// Circuito aberto: R$ 500 passa em contingência.
	low := s.payProbe(50_000)
	requireStatus(t, http.StatusAccepted, low)
	assert.True(t, low.View.FraudFallback, "R$ 500 com o antifraude fora deve ser aprovado com fraud_fallback=true: %s", low.Response)
	final, err := gw.WaitFinal(s.ctx, testkit.User("a", probeAccount), low.View.EndToEndID, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, contracts.PaymentCompleted, final.Status)
	assert.True(t, final.FraudFallback, "fraud_fallback deve permanecer no pagamento")

	// Circuito aberto: R$ 2.000 é recusado (acima do limite de contingência).
	high := s.payProbe(200_000)
	requireStatus(t, http.StatusUnprocessableEntity, high)
	assert.Equal(t, contracts.ReasonFraudUnavailable, high.View.Reason, "resposta: %s", high.Response)

	callsDuring := antifraudeCalls(s)
	t.Logf("psp_antifraude_calls_total (delta com o antifraude fora): %v", deltas(callsBefore, callsDuring))
	assert.Greater(t, callsDuring["fallback_approved"], callsBefore["fallback_approved"], "deveria haver aprovações em contingência")
	assert.Greater(t, callsDuring["fallback_rejected"], callsBefore["fallback_rejected"], "deveria haver recusas por antifraude indisponível")

	// Mantém o antifraude fora por mais um tempo sob carga e reabilita.
	s.sleep(3 * time.Second)
	require.NoError(t, tox.Enable(s.ctx, testkit.ProxyAntifraude), "religar o proxy do antifraude")
	enabledAt := time.Now()

	for {
		state, err := s.circuitState()
		require.NoError(t, err)
		if state == circuitClosed {
			break
		}
		if time.Since(enabledAt) > 60*time.Second {
			t.Fatalf("o circuito não fechou em 60 s após reabilitar o antifraude (estado=%v)", state)
		}
		s.sleep(250 * time.Millisecond)
	}
	t.Logf("circuito fechou %s após reabilitar o antifraude", time.Since(enabledAt).Round(time.Millisecond))

	run.Stop()
	res := run.Wait()
	t.Logf("carga: %s", res.Summary())
	for _, sample := range res.ErrorSamples {
		t.Logf("erro de API: %s", sample)
	}

	// Pagamentos de até R$ 1.000 seguiram aprovados durante toda a falha.
	assert.Zero(t, res.RejectedByReason[contracts.ReasonFraudUnavailable],
		"nenhum pagamento de até R$ 1.000 pode ser recusado por antifraude indisponível")
	assert.GreaterOrEqual(t, res.Accepted*100, res.Sent*95, "pelo menos 95%% dos pagamentos leves devem ser aceitos durante a falha")
	assert.LessOrEqual(t, res.Errors, max(2, res.Sent/100), "erros de API acima de 1%%")

	payments := append(res.Payments, testkit.CreatedPayment{
		EndToEndID: low.View.EndToEndID, Payer: testkit.User("a", probeAccount), AmountCents: 50_000,
	})
	s.requireAllFinal(payments, 2*time.Minute)
	s.requireFinalAudit(3 * time.Minute)
}

// TestHedgingUnderLatency: com 250 ms (±50) de latência no antifraude, o
// hedging dispara requisições duplicadas (psp_antifraude_hedges_total sobe) e a
// latência p99 da criação do pagamento fica abaixo de 1,5 s.
func TestHedgingUnderLatency(t *testing.T) {
	s := newScenario(t, 10*time.Minute)
	tox := env.Toxiproxy()
	s.ensureCircuitClosed(90 * time.Second)

	hedgesOf := func() float64 {
		m, err := env.ServiceMetrics(s.ctx, "psp-a")
		require.NoError(t, err)
		v, ok := m.Find("psp_antifraude_hedges_total")
		require.True(t, ok, "série psp_antifraude_hedges_total ausente em /metrics do psp-a")
		return v
	}
	before := hedgesOf()

	require.NoError(t, tox.AddLatency(s.ctx, testkit.ProxyAntifraude, 250, 50), "injetar latência no antifraude")

	// 50 pagamentos do psp-a para os outros bancos (todos passam pelo antifraude).
	res, err := testkit.NewLoadGenerator(env, testkit.LoadConfig{
		Rate:            10,
		Duration:        5 * time.Second,
		PayerSlugs:      []string{"a"},
		PayeeSlugs:      []string{"b", "c"},
		SamePSPFraction: 0,
	}).Run(s.ctx)
	require.NoError(t, err)
	t.Logf("carga com latência: %s", res.Summary())
	require.Equal(t, 50, res.Sent)

	after := hedgesOf()
	t.Logf("psp_antifraude_hedges_total: %.0f -> %.0f", before, after)
	assert.Greater(t, after, before, "o hedging deveria ter disparado requisições duplicadas")
	assert.Less(t, res.P99(), 1500*time.Millisecond, "p99 da criação de pagamento com antifraude lento")
	assert.GreaterOrEqual(t, res.Accepted*100, res.Sent*98, "pagamentos leves devem seguir aceitos com o antifraude lento")

	// Devolve o ambiente ao normal e fecha as contas.
	require.NoError(t, tox.RemoveToxics(s.ctx, testkit.ProxyAntifraude))
	s.ensureCircuitClosed(90 * time.Second)
	s.requireAllFinal(res.Payments, 2*time.Minute)
	s.requireFinalAudit(3 * time.Minute)
}

func deltas(before, after map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(after))
	for k, v := range after {
		out[k] = v - before[k]
	}
	return out
}
