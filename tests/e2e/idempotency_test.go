//go:build e2e

package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/tests/testkit"
)

// Tamanhos dos reenvios do teste de C2: 10.000 depois de o pagamento terminar
// (metade com o mesmo message_id, metade com ids novos) e 2.000 em corrida com
// o original, logo depois do 202.
const (
	dupFinishedSameID = 5000
	dupFinishedNewIDs = 5000
	dupRaceSameID     = 1000
	dupRaceNewIDs     = 1000
)

// orderFromView reconstrói o PaymentOrder que o PSP pagador publicou, com os
// mesmos campos e valores, a partir do PaymentView e do nome do pagador.
func orderFromView(v contracts.PaymentView, payerName string) contracts.PaymentOrder {
	return contracts.PaymentOrder{
		EndToEndID:   v.EndToEndID,
		PayerISPB:    v.PayerISPB,
		PayerAccount: v.PayerAccount,
		PayerName:    payerName,
		PayeeISPB:    v.PayeeISPB,
		PayeeAccount: v.PayeeAccount,
		PixKey:       v.PixKey,
		AmountCents:  v.AmountCents,
		Description:  v.Description,
		CreatedAt:    v.CreatedAt,
	}
}

// duplicateOrders monta sameID envelopes com o mesmo message_id (reentrega
// idêntica, pega pela inbox) e newIDs com message_ids novos (reenvio de outro
// produtor, que só a guarda de estado do SPI segura). A chave do registro é o
// EndToEndID, como nos serviços.
func duplicateOrders(t *testing.T, order contracts.PaymentOrder, source string, sameID, newIDs int) []*kgo.Record {
	t.Helper()
	recs := make([]*kgo.Record, 0, sameID+newIDs)

	fixed, err := contracts.NewEnvelope(contracts.MsgPaymentOrder, order.EndToEndID, source, order)
	require.NoError(t, err)
	for range sameID {
		rec, err := testkit.Record(contracts.TopicOrders, fixed)
		require.NoError(t, err)
		recs = append(recs, rec)
	}
	for range newIDs {
		e, err := contracts.NewEnvelope(contracts.MsgPaymentOrder, order.EndToEndID, source, order)
		require.NoError(t, err)
		rec, err := testkit.Record(contracts.TopicOrders, e)
		require.NoError(t, err)
		recs = append(recs, rec)
	}
	return recs
}

// spiOrdersConsumed lê quantos registros de pix.orders o SPI já processou.
func spiOrdersConsumed(ctx context.Context) (float64, bool) {
	m, err := env.ServiceMetrics(ctx, "spi")
	if err != nil {
		return 0, false
	}
	return m.Find("kafka_consumed_total", "topic", contracts.TopicOrders)
}

// waitSPIConsumedOrders espera o SPI consumir pelo menos published registros
// de pix.orders além do baseline e o contador se estabilizar. Sem a métrica,
// cai numa espera fixa. O auditor não enxerga o atraso do consumidor Kafka:
// ele pode ficar "quiescente" com duplicatas ainda na fila.
func waitSPIConsumedOrders(t *testing.T, ctx context.Context, baseline float64, haveMetric bool, published int) {
	t.Helper()
	if !haveMetric {
		t.Log("métrica kafka_consumed_total do SPI ausente: usando espera fixa de 45 s")
		require.NoError(t, testkit.Sleep(ctx, 45*time.Second))
		return
	}
	deadline := time.Now().Add(4 * time.Minute)
	var last float64 = -1
	stable := 0
	for {
		cur, ok := spiOrdersConsumed(ctx)
		if ok && cur-baseline >= float64(published) {
			if cur == last {
				stable++
			} else {
				stable = 0
			}
			if stable >= 3 { // 3 leituras iguais, 1,5 s sem consumo novo
				t.Logf("SPI consumiu %.0f registros de pix.orders (publicados por este teste: %d)", cur-baseline, published)
				return
			}
			last = cur
		}
		if time.Now().After(deadline) {
			t.Fatalf("o SPI consumiu %.0f de %d registros de pix.orders em 4 min", cur-baseline, published)
		}
		require.NoError(t, testkit.Sleep(ctx, 500*time.Millisecond))
	}
}

// TestC2IdempotentSettlement (C2): 12.000 reenvios da mesma ordem de pagamento
// no tópico pix.orders (mesmo message_id e message_ids novos, depois do fim do
// pagamento e em corrida com o original) não geram liquidação duplicada, a
// transferência existe uma única vez e o dinheiro se move uma única vez.
func TestC2IdempotentSettlement(t *testing.T) {
	ctx := testCtx(t, 12*time.Minute)

	payer1, payee1 := testkit.User("a", acctDupFirst), testkit.User("b", acctDupFirst)
	payer2, payee2 := testkit.User("a", acctDupRace), testkit.User("b", acctDupRace)
	const amount1, amount2 int64 = 1500, 2750

	bal := map[string]int64{}
	for _, u := range []string{payer1, payee1, payer2, payee2} {
		bal[u] = mustMe(t, ctx, u).BalanceCents
	}
	consumedBefore, haveConsumed := spiOrdersConsumed(ctx)
	var dupBefore, dlqBefore float64
	var haveDup bool
	if m, err := env.ServiceMetrics(ctx, "spi"); err == nil {
		dupBefore, haveDup = m.Find("spi_duplicate_orders_total")
		dlqBefore = m.Sum("kafka_consumed_total", "topic", contracts.TopicOrders, "result", "dlq")
	}

	kafka, err := env.NewKafka()
	require.NoError(t, err)
	t.Cleanup(kafka.Close)

	// Parte 1: pagamento real, espera COMPLETED, e só então 10.000 reenvios.
	first := payAndComplete(t, ctx, payer1, testkit.PixKeyOf(payee1), amount1)
	payer1Name := mustMe(t, ctx, payer1).OwnerName
	recs1 := duplicateOrders(t, orderFromView(first, payer1Name), "psp-a", dupFinishedSameID, dupFinishedNewIDs)
	require.NoError(t, kafka.ProduceMany(ctx, recs1))
	t.Logf("publicados %d reenvios de %s (%d com o mesmo message_id, %d com ids novos)", len(recs1), first.EndToEndID, dupFinishedSameID, dupFinishedNewIDs)

	// Parte 2: corrida. 2.000 cópias IMEDIATAMENTE depois do 202, enquanto o
	// original ainda atravessa a SAGA.
	second := payAccepted(t, ctx, payer2, testkit.PixKeyOf(payee2), amount2, testkit.NewIdempotencyKey())
	payer2Name := mustMe(t, ctx, payer2).OwnerName
	recs2 := duplicateOrders(t, orderFromView(second, payer2Name), "psp-a", dupRaceSameID, dupRaceNewIDs)
	require.NoError(t, kafka.ProduceMany(ctx, recs2))
	t.Logf("publicados %d reenvios de %s logo após o 202 (corrida com o original)", len(recs2), second.EndToEndID)

	published := len(recs1) + len(recs2)
	waitSPIConsumedOrders(t, ctx, consumedBefore, haveConsumed, published)

	final2, err := gw.WaitFinal(ctx, payer2, second.EndToEndID, 60*time.Second)
	require.NoError(t, err)
	require.Equal(t, contracts.PaymentCompleted, final2.Status, "o pagamento em corrida terminou em %s (%s)", final2.Status, final2.Reason)

	rep, elapsed, err := env.AuditUntilQuiescent(ctx, 3*time.Minute)
	require.NoError(t, err)
	t.Logf("auditor quiescente após %s", elapsed.Round(time.Millisecond))

	// O contador do SPI é a prova direta de C2.
	assert.Zero(t, rep.SPI.DuplicateSettlements, "duplicate_settlements deve ser 0 após %d reenvios", published)

	// A transferência existe uma única vez, liquidada, com o valor original.
	transfers, err := env.SPITransfers(ctx)
	require.NoError(t, err)
	seen := map[string]int{}
	byID := map[string]contracts.AuditTransfer{}
	for _, tr := range transfers {
		seen[tr.EndToEndID]++
		byID[tr.EndToEndID] = tr
	}
	for id, n := range seen {
		assert.Equal(t, 1, n, "transferência %s aparece %d vezes no SPI", id, n)
	}
	for _, c := range []struct {
		e2e    string
		amount int64
	}{{first.EndToEndID, amount1}, {second.EndToEndID, amount2}} {
		require.Equal(t, 1, seen[c.e2e], "a transferência %s deve existir exatamente uma vez no SPI", c.e2e)
		tr := byID[c.e2e]
		assert.Equal(t, contracts.TransferSettled, tr.Status, "transferência %s", c.e2e)
		assert.Equal(t, c.amount, tr.AmountCents)
		assert.Equal(t, "00000001", tr.PayerISPB)
		assert.Equal(t, "00000002", tr.PayeeISPB)
	}

	// Cada PSP também enxerga o pagamento uma única vez.
	outs, err := env.PSPAuditPayments(ctx, "psp-a", "out")
	require.NoError(t, err)
	ins, err := env.PSPAuditPayments(ctx, "psp-b", "in")
	require.NoError(t, err)
	for _, e2e := range []string{first.EndToEndID, second.EndToEndID} {
		assert.Equal(t, 1, countAudit(outs, e2e, string(contracts.PaymentCompleted)), "psp-a OUT %s COMPLETED", e2e)
		assert.Equal(t, 1, countAudit(ins, e2e, string(contracts.InboundCompleted)), "psp-b IN %s COMPLETED", e2e)
	}

	// O dinheiro se moveu uma única vez.
	requireBalance(t, ctx, payer1, bal[payer1]-amount1)
	requireBalance(t, ctx, payee1, bal[payee1]+amount1)
	requireBalance(t, ctx, payer2, bal[payer2]-amount2)
	requireBalance(t, ctx, payee2, bal[payee2]+amount2)
	assert.Equal(t, 1, countStatement(t, ctx, payer1, first.EndToEndID, "DEBIT"))
	assert.Equal(t, 1, countStatement(t, ctx, payee1, first.EndToEndID, "CREDIT"))
	assert.Equal(t, 1, countStatement(t, ctx, payer2, second.EndToEndID, "DEBIT"))
	assert.Equal(t, 1, countStatement(t, ctx, payee2, second.EndToEndID, "CREDIT"))
	assert.Zero(t, countStatement(t, ctx, payer1, first.EndToEndID, "REFUND"))

	// As duplicatas foram de fato vistas e descartadas pelo SPI.
	if m, err := env.ServiceMetrics(ctx, "spi"); err == nil {
		if haveDup {
			after, _ := m.Find("spi_duplicate_orders_total")
			t.Logf("spi_duplicate_orders_total aumentou %.0f", after-dupBefore)
			assert.Greater(t, after, dupBefore, "o SPI deveria ter contado ordens duplicadas")
		}
		// Duplicata é mensagem legítima repetida: deve ser reconhecida, não ir para a DLQ.
		dlqAfter := m.Sum("kafka_consumed_total", "topic", contracts.TopicOrders, "result", "dlq")
		t.Logf("registros de pix.orders enviados à DLQ pelo SPI durante o teste: %.0f", dlqAfter-dlqBefore)
	}

	testkit.RequireAuditOK(t, rep)
}

func countAudit(items []contracts.AuditPayment, e2e, status string) int {
	n := 0
	for _, it := range items {
		if it.EndToEndID == e2e && it.Status == status {
			n++
		}
	}
	return n
}
