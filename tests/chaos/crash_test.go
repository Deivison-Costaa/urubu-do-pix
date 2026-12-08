//go:build chaos

package chaos

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/tests/testkit"
)

// crashPlan descreve uma queda de contêiner sob carga.
type crashPlan struct {
	service  string        // contêiner a derrubar (kill) e subir (start)
	rate     float64       // pagamentos por segundo
	duration time.Duration // duração da carga
	killAt   time.Duration // instante da queda, contado do início da carga
	startAt  time.Duration // instante em que o contêiner volta
}

// runCrash executa a queda e exige que todos os pagamentos aceitos terminem em
// estado final e que o auditor feche as contas.
func runCrash(t *testing.T, p crashPlan) {
	t.Helper()
	s := newScenario(t, 20*time.Minute)

	run := s.startLoad(testkit.LoadConfig{Rate: p.rate, Duration: p.duration})

	s.sleep(p.killAt)
	require.NoError(t, env.Docker().Kill(s.ctx, p.service), "docker kill %s", p.service)
	killedAt := time.Now()
	t.Logf("%s derrubado (docker kill) aos %s de carga", p.service, p.killAt)

	s.sleep(p.startAt - p.killAt)
	require.NoError(t, env.Docker().Start(s.ctx, p.service), "docker start %s", p.service)
	t.Logf("%s reiniciado (docker start) após %s fora do ar", p.service, time.Since(killedAt).Round(time.Millisecond))
	require.NoError(t, env.WaitReady(s.ctx, p.service, 2*time.Minute), "%s não voltou a ficar pronto", p.service)
	t.Logf("%s pronto %s depois do start", p.service, time.Since(killedAt).Round(time.Millisecond))

	res := run.Wait()
	t.Logf("carga: %s", res.Summary())
	for _, sample := range res.ErrorSamples {
		t.Logf("erro de API (aceitável durante a queda): %s", sample)
	}
	require.NotEmpty(t, res.Payments, "a carga deveria ter criado pagamentos")

	by := s.requireAllFinal(res.Payments, 3*time.Minute)
	t.Logf("estados finais dos %d pagamentos aceitos: COMPLETED=%d REFUNDED=%d REJECTED=%d",
		len(res.Payments), by[contracts.PaymentCompleted], by[contracts.PaymentRefunded], by[contracts.PaymentRejected])
	assert.Positive(t, by[contracts.PaymentCompleted], "deveria haver pagamentos liquidados")

	s.requireFinalAudit(3 * time.Minute)
}

// TestSPICrash: o SPI é morto sem aviso (SIGKILL) aos 10 s e volta aos 20 s,
// sob 30 pagamentos/s. As ordens esperam no Kafka e nas outboxes; ao voltar, o
// SPI processa o atraso e todos os pagamentos chegam a um estado final.
func TestSPICrash(t *testing.T) {
	runCrash(t, crashPlan{
		service:  "spi",
		rate:     30,
		duration: 40 * time.Second,
		killAt:   10 * time.Second,
		startAt:  20 * time.Second,
	})
}

// TestPayeePSPCrash: o psp-c (pagador e recebedor de parte do tráfego) é morto
// aos 10 s e volta aos 20 s. Pedidos de crédito ficam pendentes no tópico do
// psp-c; os prazos do SPI devolvem o que não for aceito a tempo.
func TestPayeePSPCrash(t *testing.T) {
	runCrash(t, crashPlan{
		service:  "psp-c",
		rate:     30,
		duration: 40 * time.Second,
		killAt:   10 * time.Second,
		startAt:  20 * time.Second,
	})
}

// TestPayerDatabaseRestart: o Postgres do psp-a é reiniciado (docker restart)
// sob carga leve. Erros de API durante a queda são aceitáveis; depois dela o
// psp-a volta a operar e o auditor fecha as contas sem violações.
func TestPayerDatabaseRestart(t *testing.T) {
	s := newScenario(t, 15*time.Minute)

	run := s.startLoad(testkit.LoadConfig{Rate: 15, Duration: 40 * time.Second})

	s.sleep(10 * time.Second)
	restartedAt := time.Now()
	require.NoError(t, env.Docker().Restart(s.ctx, "pg-psp-a"), "docker restart pg-psp-a")
	t.Logf("pg-psp-a reiniciado em %s", time.Since(restartedAt).Round(time.Millisecond))
	require.NoError(t, env.WaitReady(s.ctx, "pg-psp-a", 2*time.Minute))

	// O psp-a precisa se recuperar sozinho (pool de conexões, relay da outbox).
	require.NoError(t, env.WaitReady(s.ctx, "psp-a", 2*time.Minute), "psp-a não se recuperou da queda do banco")
	t.Logf("psp-a pronto %s depois do restart do banco", time.Since(restartedAt).Round(time.Millisecond))

	res := run.Wait()
	t.Logf("carga: %s", res.Summary())
	for _, sample := range res.ErrorSamples {
		t.Logf("erro de API (aceitável durante a queda do banco): %s", sample)
	}

	// Depois da recuperação, pagamentos novos do psp-a completam normalmente.
	probe := s.payProbe(100)
	requireStatus(t, 202, probe)
	final, err := gw.WaitFinal(s.ctx, testkit.User("a", probeAccount), probe.View.EndToEndID, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, contracts.PaymentCompleted, final.Status, "pagamento de teste após a recuperação do banco")

	payments := append(res.Payments, testkit.CreatedPayment{
		EndToEndID: probe.View.EndToEndID, Payer: testkit.User("a", probeAccount), AmountCents: 100,
	})
	by := s.requireAllFinal(payments, 3*time.Minute)
	t.Logf("estados finais: COMPLETED=%d REFUNDED=%d REJECTED=%d", by[contracts.PaymentCompleted], by[contracts.PaymentRefunded], by[contracts.PaymentRejected])

	s.requireFinalAudit(3 * time.Minute)
}
