//go:build chaos

package chaos

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/tests/testkit"
)

// Contas reservadas aos pagamentos manuais dos cenários (a carga usa 1..40).
const (
	probeAccount = 50
)

// managedServices são os contêineres que os cenários derrubam, reiniciam ou
// isolam da rede; a limpeza garante que todos terminem de pé.
var managedServices = []string{"psp-a", "psp-b", "psp-c", "spi", "pg-psp-a"}

// scenario cuida do que todo teste de caos tem em comum: partir de um sistema
// limpo (auditor OK), devolver o ambiente como estava (rede, proxies, toxics,
// contêineres) mesmo se o teste falhar no meio, e terminar exigindo o auditor
// OK com a mesma soma de saldos de antes.
type scenario struct {
	t         *testing.T
	ctx       context.Context
	baseline  contracts.AuditReport
	baseTotal int64
}

// newScenario prepara um cenário com prazo total timeout.
func newScenario(t *testing.T, timeout time.Duration) *scenario {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	// Registrado primeiro, roda por último: a limpeza abaixo ainda precisa do mundo.
	t.Cleanup(cancel)

	s := &scenario{t: t, ctx: ctx}
	t.Cleanup(s.restoreEnvironment)

	// Resquícios de um teste anterior que tenha falhado.
	s.restoreEnvironment()

	rep, elapsed, err := env.AuditUntilQuiescent(ctx, 3*time.Minute)
	require.NoError(t, err, "auditor indisponível antes do cenário")
	if problems := testkit.AuditProblems(rep, true); len(problems) > 0 {
		t.Fatalf("o ambiente não estava íntegro antes do cenário (auditor, %s de espera):\n  - %s\n%s",
			elapsed.Round(time.Millisecond), strings.Join(problems, "\n  - "), testkit.FormatAuditReport(rep))
	}
	s.baseline = rep
	s.baseTotal = testkit.CustomerTotal(rep)
	t.Logf("baseline: soma dos saldos de clientes = %d centavos (SPI inicial = %d)", s.baseTotal, rep.SPI.InitialTotalCents)
	return s
}

// restoreEnvironment devolve o ambiente ao normal: reconecta redes, sobe
// contêineres parados e zera o Toxiproxy. É idempotente e usa contexto próprio,
// pois roda mesmo depois de o contexto do teste expirar.
func (s *scenario) restoreEnvironment() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dk := env.Docker()

	if err := dk.RestoreAll(ctx); err != nil {
		s.t.Logf("limpeza: reconectar redes: %v", err)
	}
	for _, svc := range managedServices {
		st, err := dk.State(ctx, svc)
		if err != nil || st.Running {
			continue
		}
		s.t.Logf("limpeza: subindo %s (estava %s)", svc, st.Status)
		if err := dk.Start(ctx, svc); err != nil {
			s.t.Logf("limpeza: start %s: %v", svc, err)
			continue
		}
		if err := env.WaitReady(ctx, svc, 2*time.Minute); err != nil {
			s.t.Logf("limpeza: %s não ficou pronto: %v", svc, err)
		}
	}
	if err := env.Toxiproxy().Reset(ctx); err != nil {
		s.t.Logf("limpeza: toxiproxy reset: %v", err)
	}
}

// sleep dorme d, interrompendo-se se o contexto do teste acabar.
func (s *scenario) sleep(d time.Duration) {
	s.t.Helper()
	require.NoError(s.t, testkit.Sleep(s.ctx, d))
}

// startLoad aquece os tokens e começa a gerar carga em segundo plano.
func (s *scenario) startLoad(cfg testkit.LoadConfig) *testkit.LoadRun {
	s.t.Helper()
	run, err := testkit.NewLoadGenerator(env, cfg).Start(s.ctx)
	require.NoError(s.t, err, "iniciar gerador de carga")
	s.t.Logf("carga iniciada: %.0f pagamentos/s por %s", cfg.Rate, cfg.Duration)
	return run
}

// requireAllFinal consulta todos os pagamentos até ficarem finais e falha se
// algum não ficar. Devolve a contagem por estado final.
func (s *scenario) requireAllFinal(payments []testkit.CreatedPayment, timeout time.Duration) map[contracts.PaymentStatus]int {
	s.t.Helper()
	start := time.Now()
	out := gw.PollFinal(s.ctx, payments, timeout, 32, 500*time.Millisecond)
	by, notFinal := testkit.SummarizeOutcomes(out)
	s.t.Logf("%d pagamentos consultados em %s: COMPLETED=%d REFUNDED=%d REJECTED=%d PENDING/sem resposta=%d",
		len(payments), time.Since(start).Round(time.Millisecond),
		by[contracts.PaymentCompleted], by[contracts.PaymentRefunded], by[contracts.PaymentRejected], notFinal)
	if notFinal > 0 {
		var sample []string
		for _, o := range out {
			if !o.IsFinal() && len(sample) < 10 {
				msg := fmt.Sprintf("%s (pagador %s, estado %q", o.Payment.EndToEndID, o.Payment.Payer, o.View.Status)
				if o.Err != nil {
					msg += ", erro: " + o.Err.Error()
				}
				sample = append(sample, msg+")")
			}
		}
		s.t.Fatalf("%d de %d pagamentos não chegaram a um estado final em %s:\n  %s",
			notFinal, len(payments), timeout, strings.Join(sample, "\n  "))
	}
	return by
}

// requireFinalAudit espera o sistema ficar quiescente e exige: auditor OK
// (todas as invariantes) e a mesma soma de saldos de clientes do início (C1).
func (s *scenario) requireFinalAudit(maxWait time.Duration) contracts.AuditReport {
	s.t.Helper()
	rep, elapsed, err := env.AuditUntilQuiescent(s.ctx, maxWait)
	require.NoError(s.t, err, "auditor indisponível ao fim do cenário")
	s.t.Logf("auditor quiescente=%t após %s", rep.Quiescent, elapsed.Round(time.Millisecond))
	testkit.RequireAuditOK(s.t, rep)
	require.Equal(s.t, s.baseline.SPI.InitialTotalCents, rep.SPI.InitialTotalCents, "o total inicial do SPI mudou")
	require.Equal(s.t, s.baseTotal, testkit.CustomerTotal(rep), "C1: a soma dos saldos de clientes mudou durante o cenário")
	return rep
}

// circuitState lê circuit_breaker_state{name="antifraude"} do psp-a: 0 fechado,
// 1 meio-aberto, 2 aberto.
func (s *scenario) circuitState() (float64, error) {
	m, err := env.ServiceMetrics(s.ctx, "psp-a")
	if err != nil {
		return 0, err
	}
	v, ok := m.Find("circuit_breaker_state", "name", testkit.ProxyAntifraude)
	if !ok {
		return 0, fmt.Errorf("série circuit_breaker_state{name=%q} ausente em /metrics do psp-a", testkit.ProxyAntifraude)
	}
	return v, nil
}

// ensureCircuitClosed espera o circuito do antifraude no psp-a fechar. Um
// circuito aberto só passa a meio-aberto e fecha com chamadas de teste, então
// o teste manda um pagamento pequeno por segundo enquanto espera.
func (s *scenario) ensureCircuitClosed(timeout time.Duration) {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	payer, payee := testkit.User("a", probeAccount), testkit.User("b", probeAccount)
	for {
		st, err := s.circuitState()
		if err == nil && st == 0 {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("o circuito do antifraude no psp-a não fechou em %s (estado=%v, erro=%v)", timeout, st, err)
		}
		_, _, _ = gw.Pay(s.ctx, payer, testkit.PixKeyOf(payee), 100, testkit.NewIdempotencyKey())
		s.sleep(time.Second)
	}
}

// payProbe cria um pagamento pequeno de a-050 para b-050 e devolve a resposta.
func (s *scenario) payProbe(amountCents int64) testkit.PayResponse {
	s.t.Helper()
	pr, err := gw.PayRaw(s.ctx, testkit.User("a", probeAccount), testkit.PixKeyOf(testkit.User("b", probeAccount)),
		amountCents, testkit.NewIdempotencyKey())
	require.NoError(s.t, err)
	return pr
}

// requireStatus falha com o corpo da resposta se o status for outro.
func requireStatus(t *testing.T, want int, pr testkit.PayResponse) {
	t.Helper()
	require.Equal(t, want, pr.Status, "resposta: %s", pr.Response)
}
