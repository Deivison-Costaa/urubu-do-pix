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

const (
	// c4Limit é a meta do critério C4: todo pagamento afetado em estado final
	// até 30 s depois da reconexão.
	c4Limit = 30 * time.Second
)

// TestC4PartitionPayeePSP (C4): sob carga de 40 pagamentos/s, o psp-b é
// desconectado da rede nucleo por 20 s (sem Kafka, sem DICT e sem SPI; o banco
// e o gateway continuam ao alcance pelas redes db-psp-b e borda).
// Depois de reconectar, todo pagamento criado até a reconexão precisa estar
// liquidado (COMPLETED) ou devolvido (REFUNDED) em até 30 s, e o auditor fecha
// as contas sem violações.
func TestC4PartitionPayeePSP(t *testing.T) {
	s := newScenario(t, 20*time.Minute)

	run := s.startLoad(testkit.LoadConfig{
		Rate:            40,
		Duration:        60 * time.Second,
		SamePSPFraction: 0.2,
	})

	s.sleep(10 * time.Second)
	require.NoError(t, env.Docker().NetworkDisconnect(s.ctx, "psp-b"), "desconectar psp-b da rede")
	partitionAt := time.Now()
	t.Logf("psp-b desconectado da rede (aos 10 s de carga)")

	s.sleep(20 * time.Second)
	reconnectAt := time.Now()
	require.NoError(t, env.Docker().NetworkConnect(s.ctx, "psp-b"), "reconectar psp-b à rede")
	t.Logf("psp-b reconectado após %s de partição", reconnectAt.Sub(partitionAt).Round(time.Millisecond))

	// Pagamentos "afetados": todos os aceitos até o instante da reconexão.
	affected := run.Snapshot().Payments
	t.Logf("%d pagamentos criados até a reconexão", len(affected))
	require.NotEmpty(t, affected, "a carga deveria ter criado pagamentos antes da reconexão")

	// Consulta em rodadas até todos ficarem finais; mede o último a convergir.
	outcomes := gw.PollFinal(s.ctx, affected, 2*time.Minute, 32, 500*time.Millisecond)
	by, notFinal := testkit.SummarizeOutcomes(outcomes)

	var lastFinal time.Time
	for _, o := range outcomes {
		if o.IsFinal() && o.FinalAt.After(lastFinal) {
			lastFinal = o.FinalAt
		}
	}
	require.Zero(t, notFinal, "%d pagamentos afetados nunca chegaram a um estado final", notFinal)
	convergence := lastFinal.Sub(reconnectAt)
	t.Logf("C4: todos os %d pagamentos afetados em estado final %s após a reconexão (meta: %s)",
		len(affected), convergence.Round(time.Millisecond), c4Limit)
	t.Logf("C4: afetados COMPLETED=%d REFUNDED=%d REJECTED=%d", by[contracts.PaymentCompleted], by[contracts.PaymentRefunded], by[contracts.PaymentRejected])
	assert.LessOrEqual(t, convergence, c4Limit, "C4: convergência após a reconexão acima de %s", c4Limit)

	// Termina a carga e fecha todas as contas.
	res := run.Wait()
	t.Logf("carga: %s", res.Summary())
	for _, sample := range res.ErrorSamples {
		t.Logf("erro de API (aceitável durante a partição): %s", sample)
	}

	all := s.requireAllFinal(res.Payments, 2*time.Minute)
	t.Logf("todos os %d pagamentos aceitos: COMPLETED=%d REFUNDED=%d REJECTED=%d",
		len(res.Payments), all[contracts.PaymentCompleted], all[contracts.PaymentRefunded], all[contracts.PaymentRejected])
	assert.Positive(t, all[contracts.PaymentCompleted], "deveria haver pagamentos liquidados")

	// O auditor só fica quiescente depois que a carga termina (a carga continua
	// por mais 30 s depois da reconexão); este tempo inclui o resto da carga.
	s.requireFinalAudit(3 * time.Minute)
	t.Logf("auditor quiescente e OK %s após a reconexão (inclui o resto da carga)", time.Since(reconnectAt).Round(time.Millisecond))

	// O contêiner deve voltar a responder pelas portas publicadas no host. Em
	// algumas versões do Docker, desconectar e reconectar a rede perde a
	// publicação das portas; nesse caso reinicia o psp-b para restaurá-las, de
	// modo que os testes seguintes (e o e2e) encontrem o ambiente como estava.
	if err := env.WaitReady(s.ctx, "psp-b", 60*time.Second); err != nil {
		t.Logf("aviso: psp-b não respondeu pelas portas do host após reconectar (%v); reiniciando o contêiner para restaurá-las", err)
		require.NoError(t, env.Docker().Restart(s.ctx, "psp-b"))
		require.NoError(t, env.WaitReady(s.ctx, "psp-b", 2*time.Minute), "psp-b não voltou depois do restart")
	}
}
