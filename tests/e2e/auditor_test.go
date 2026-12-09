//go:build e2e

package e2e

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/tests/testkit"
)

// TestAuditorReport (C1): com o sistema em repouso o auditor devolve um
// relatório quiescente e OK com todas as invariantes da seção 6.5 presentes, e
// os números batem com os snapshots lidos diretamente dos serviços.
func TestAuditorReport(t *testing.T) {
	ctx := testCtx(t, 6*time.Minute)

	rep, elapsed, err := env.AuditUntilQuiescent(ctx, 3*time.Minute)
	require.NoError(t, err)
	t.Logf("relatório quiescente após %s\n%s", elapsed.Round(time.Millisecond), testkit.FormatAuditReport(rep))

	require.True(t, rep.Quiescent, "o sistema deveria estar em repouso")
	require.True(t, rep.OK, "report.ok")

	byName := map[string]contracts.InvariantResult{}
	for _, inv := range rep.Invariants {
		byName[inv.Name] = inv
	}
	for _, name := range testkit.RequiredInvariants {
		inv, ok := byName[name]
		if assert.True(t, ok, "invariante %s ausente do relatório", name) {
			assert.True(t, inv.OK, "invariante %s violada: %s", name, inv.Detail)
		}
	}
	assert.Zero(t, rep.SPI.DuplicateSettlements)
	assert.Zero(t, rep.SPI.HeldCents, "em repouso não há valor bloqueado")
	assert.Zero(t, rep.SPI.OutboxPending)
	require.Len(t, rep.PSPs, len(contracts.Participants))

	// Reconta a conservação com os snapshots lidos direto dos serviços (mTLS),
	// sem confiar na aritmética do auditor.
	spi, err := env.SPISnapshot(ctx)
	require.NoError(t, err)
	var reserves, customers int64
	for _, p := range contracts.Participants {
		snap, err := env.PSPSnapshot(ctx, p.Service)
		require.NoError(t, err, p.Service)
		assert.Equal(t, p.ISPB, snap.ISPB)
		assert.Equal(t, snap.CustomerBalanceCents, snap.LedgerBalanceCents, "%s: livro-razão x saldos", p.Service)
		assert.Zero(t, snap.OutboxPending, "%s: outbox", p.Service)
		assert.Equal(t, snap.CustomerBalanceCents, spi.Reserves[p.ISPB], "%s: reserva no SPI x saldos de clientes (psp_backing)", p.Service)
		customers += snap.CustomerBalanceCents
		reserves += spi.Reserves[p.ISPB]
	}
	assert.Equal(t, spi.InitialTotalCents, reserves+spi.HeldCents, "spi_conservation")
	assert.Equal(t, spi.InitialTotalCents, customers, "global_conservation")
	assert.Equal(t, spi.InitialTotalCents, testkit.CustomerTotal(rep))

	// O auditor publica o resultado como métrica (alimenta o Grafana).
	require.Eventually(t, func() bool {
		m, err := env.ServiceMetrics(ctx, "auditor")
		if err != nil {
			return false
		}
		for _, name := range testkit.RequiredInvariants {
			v, ok := m.Find("auditor_invariant_ok", "invariant", name)
			if !ok || v != 1 {
				return false
			}
		}
		return true
	}, 45*time.Second, time.Second, "auditor_invariant_ok deveria valer 1 para todas as invariantes")

	testkit.RequireAuditOK(t, rep)
}
