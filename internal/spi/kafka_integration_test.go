//go:build integration

package spi

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// freeAddr devolve um endereço local livre.
func freeAddr(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	return ln.Addr().String()
}

// readRecords lê o tópico desde o início, sem grupo, até until aceitar o que
// foi lido.
func readRecords(t testing.TB, brokers []string, topic string, until func([]*kgo.Record) bool) []*kgo.Record {
	t.Helper()
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
	)
	require.NoError(t, err)
	defer cl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var recs []*kgo.Record
	for !until(recs) {
		fetches := cl.PollFetches(ctx)
		if ctx.Err() != nil {
			t.Fatalf("timeout reading %s: %d records so far", topic, len(recs))
		}
		recs = append(recs, fetches.Records()...)
	}
	return recs
}

func envelopeOf(t testing.TB, rec *kgo.Record) contracts.Envelope {
	t.Helper()
	env, err := contracts.UnmarshalEnvelope(rec.Value)
	require.NoError(t, err)
	return env
}

// recordsOf devolve os envelopes de tipo typ e EndToEndID e2e entre recs.
func recordsOf(t testing.TB, recs []*kgo.Record, typ contracts.MessageType, e2e string) []contracts.Envelope {
	t.Helper()
	var out []contracts.Envelope
	for _, r := range recs {
		if env := envelopeOf(t, r); env.Type == typ && env.EndToEndID == e2e {
			out = append(out, env)
		}
	}
	return out
}

func noticesOf(t testing.TB, recs []*kgo.Record, e2e string, role contracts.Role) []contracts.SettlementNotice {
	t.Helper()
	var out []contracts.SettlementNotice
	for _, env := range recordsOf(t, recs, contracts.MsgSettlementNotice, e2e) {
		var n contracts.SettlementNotice
		require.NoError(t, env.Decode(&n))
		if n.Role == role {
			out = append(out, n)
		}
	}
	return out
}

func publish(t testing.TB, p *messaging.Producer, topic string, env contracts.Envelope) {
	t.Helper()
	value, err := env.Marshal()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, p.ProduceSync(ctx, messaging.Record{
		Topic: topic,
		Key:   env.EndToEndID,
		Value: value,
		Headers: map[string]string{
			contracts.KafkaHeaderType:      string(env.Type),
			contracts.KafkaHeaderMessageID: env.MessageID,
		},
	}))
}

// metricValue lê o valor de uma série do registry (counter ou gauge); -1 se não existe.
func metricValue(t testing.TB, reg *prometheus.Registry, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			match := true
			for _, lp := range m.GetLabel() {
				if want, ok := labels[lp.GetName()]; ok && want != lp.GetValue() {
					match = false
				}
			}
			if !match {
				continue
			}
			if m.GetCounter() != nil {
				return m.GetCounter().GetValue()
			}
			if m.GetGauge() != nil {
				return m.GetGauge().GetValue()
			}
		}
	}
	return -1
}

// 8. Fim a fim com Redpanda real: o serviço inteiro (Run) contra um Postgres e
// um Redpanda de verdade. O teste faz o papel dos PSPs: publica PaymentOrder e
// CreditResponse e lê os CreditRequest e SettlementNotice dos tópicos pix.psp.*.
func TestRunEndToEndWithRedpanda(t *testing.T) {
	brokers := redpandaBrokers(t)
	t.Setenv("DATABASE_URL", dbtest.URL(t))
	t.Setenv("KAFKA_BROKERS", strings.Join(brokers, ","))
	t.Setenv("SPI_INITIAL_RESERVES", "00000001:50000000,00000002:50000000,00000003:50000000")
	// O prazo padrão (10 s), não um curto: os caminhos de aceite e de recusa
	// precisam responder dentro dele, e num runner de CI lento 3 s não bastaram
	// (o SPI devolveu a ordem feliz por prazo esgotado). O cenário de prazo
	// espera os 10 s inteiros.
	t.Setenv("SPI_ACCEPT_TIMEOUT", "10s")
	t.Setenv("SPI_SWEEP_INTERVAL", "100ms")

	addr := freeAddr(t)
	reg := platform.NewRegistry()
	app := &platform.App{
		Name:     "spi",
		Config:   platform.Common{ServiceName: "spi", HTTPAddr: addr},
		Logger:   testLogger,
		Registry: reg,
		Ops:      platform.NewOps(reg),
	}
	ctx, cancel := context.WithCancel(ctxT(t))
	done := make(chan error, 1)
	go func() { done <- Run(ctx, app) }()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			select {
			case err := <-done:
				assert.NoError(t, err, "Run must return nil on a clean shutdown")
			case <-time.After(45 * time.Second):
				t.Error("Run did not return after the context was cancelled")
			}
		})
	}
	t.Cleanup(stop)

	api := "http://" + addr
	snapshot := func() (contracts.SPISnapshot, bool) {
		resp, err := http.Get(api + "/internal/v1/audit/snapshot") //nolint:gosec // endereço local do teste
		if err != nil {
			return contracts.SPISnapshot{}, false
		}
		defer resp.Body.Close()
		var snap contracts.SPISnapshot
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&snap) != nil {
			return contracts.SPISnapshot{}, false
		}
		return snap, true
	}
	require.Eventually(t, func() bool { _, ok := snapshot(); return ok }, 90*time.Second, 200*time.Millisecond,
		"the service must come up and serve the audit API")

	// Pronto: /readyz verde, com db, kafka e init.
	rec := httptest.NewRecorder()
	app.Ops.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, check := range []string{`"db":"ok"`, `"kafka":"ok"`, `"init":"ok"`} {
		assert.Contains(t, rec.Body.String(), check)
	}

	// Tópicos criados na subida, com 12 partições.
	adm, err := kadm.NewOptClient(kgo.SeedBrokers(brokers...))
	require.NoError(t, err)
	t.Cleanup(adm.Close)
	details, err := adm.ListTopics(ctx)
	require.NoError(t, err)
	for _, spec := range Topics() {
		d, ok := details[spec.Name]
		if assert.True(t, ok, "topic %s must exist", spec.Name) {
			assert.Len(t, d.Partitions, contracts.DefaultPartitions, spec.Name)
		}
	}

	psp, err := messaging.NewProducer(brokers, "test-psp", testLogger)
	require.NoError(t, err)
	t.Cleanup(psp.Close)

	// Mensagem lixo no tópico de ordens: vai para a DLQ e não trava o consumidor.
	garbageValue := []byte(`{"message_id":"garbage-1","type":"PaymentOrder","end_to_end_id":"E-garbage","payload":"not an order"}`)
	require.NoError(t, psp.ProduceSync(ctx, messaging.Record{Topic: contracts.TopicOrders, Key: "E-garbage", Value: garbageValue}))
	dlq := readRecords(t, brokers, contracts.DLQTopic(contracts.TopicOrders), func(r []*kgo.Record) bool { return len(r) >= 1 })
	assert.Equal(t, "E-garbage", string(dlq[0].Key))
	dlqHeaders := map[string]string{}
	for _, h := range dlq[0].Headers {
		dlqHeaders[h.Key] = string(h.Value)
	}
	assert.NotEmpty(t, dlqHeaders[contracts.KafkaHeaderError], "the DLQ record says why it died")

	// ---- caminho feliz: ordem A -> B aceita
	const amount = 12_345
	happy := newOrder(ispbA, ispbB, amount)
	happyEnv := orderEnvelope(t, happy)
	publish(t, psp, contracts.TopicOrders, happyEnv)

	reqRecs := readRecords(t, brokers, contracts.PSPTopic(ispbB), func(r []*kgo.Record) bool {
		return len(recordsOf(t, r, contracts.MsgCreditRequest, happy.EndToEndID)) >= 1
	})
	reqEnvs := recordsOf(t, reqRecs, contracts.MsgCreditRequest, happy.EndToEndID)
	require.Len(t, reqEnvs, 1)
	assert.Equal(t, "spi", reqEnvs[0].Source)
	var req contracts.CreditRequest
	require.NoError(t, reqEnvs[0].Decode(&req))
	assert.Equal(t, ispbA, req.PayerISPB)
	assert.Equal(t, ispbB, req.PayeeISPB)
	assert.EqualValues(t, amount, req.AmountCents)
	assert.Equal(t, happy.PayeeAccount, req.PayeeAccount)
	assert.True(t, req.Deadline.After(time.Now().Add(-time.Minute)) && req.Deadline.Before(time.Now().Add(time.Minute)))
	for _, r := range reqRecs { // cabeçalhos do registro publicado pelo relay
		if string(r.Key) != happy.EndToEndID {
			continue
		}
		h := map[string]string{}
		for _, kh := range r.Headers {
			h[kh.Key] = string(kh.Value)
		}
		assert.Equal(t, string(contracts.MsgCreditRequest), h[contracts.KafkaHeaderType])
		assert.Equal(t, reqEnvs[0].MessageID, h[contracts.KafkaHeaderMessageID])
	}

	snap, ok := snapshot()
	require.True(t, ok)
	assert.EqualValues(t, amount, snap.HeldCents)
	assert.EqualValues(t, 1, snap.Transfers[contracts.TransferAwaitingAccept].Count)
	assert.Equal(t, int64(50_000_000-amount), snap.Reserves[ispbA])
	assertSnapshotConserved(t, snap)

	// A mesma ordem reentregue (mesmo message_id e com id novo): nada muda.
	publish(t, psp, contracts.TopicOrders, happyEnv)
	again := orderEnvelope(t, happy)
	publish(t, psp, contracts.TopicOrders, again)

	// O recebedor aceita.
	publish(t, psp, contracts.TopicResponses, responseEnvelope(t, contracts.CreditResponse{
		EndToEndID: happy.EndToEndID, PayeeISPB: ispbB, Accepted: true,
	}))
	payerRecs := readRecords(t, brokers, contracts.PSPTopic(ispbA), func(r []*kgo.Record) bool {
		return len(noticesOf(t, r, happy.EndToEndID, contracts.RolePayer)) >= 1
	})
	payeeRecs := readRecords(t, brokers, contracts.PSPTopic(ispbB), func(r []*kgo.Record) bool {
		return len(noticesOf(t, r, happy.EndToEndID, contracts.RolePayee)) >= 1
	})
	payerNotices := noticesOf(t, payerRecs, happy.EndToEndID, contracts.RolePayer)
	payeeNotices := noticesOf(t, payeeRecs, happy.EndToEndID, contracts.RolePayee)
	require.Len(t, payerNotices, 1)
	require.Len(t, payeeNotices, 1)
	for _, n := range append(payerNotices, payeeNotices...) {
		assert.Equal(t, contracts.TransferSettled, n.Status)
		assert.EqualValues(t, amount, n.AmountCents)
		assert.Equal(t, happy.PayerAccount, n.PayerAccount)
		assert.Equal(t, happy.PayeeAccount, n.PayeeAccount)
		require.NotNil(t, n.SettledAt)
	}
	// Exatamente um CreditRequest apesar das reentregas.
	assert.Len(t, recordsOf(t, payeeRecs, contracts.MsgCreditRequest, happy.EndToEndID), 1)

	// ---- recusa: ordem B -> C recusada
	refused := newOrder(ispbB, ispbC, 777)
	publish(t, psp, contracts.TopicOrders, orderEnvelope(t, refused))
	readRecords(t, brokers, contracts.PSPTopic(ispbC), func(r []*kgo.Record) bool {
		return len(recordsOf(t, r, contracts.MsgCreditRequest, refused.EndToEndID)) >= 1
	})
	publish(t, psp, contracts.TopicResponses, responseEnvelope(t, contracts.CreditResponse{
		EndToEndID: refused.EndToEndID, PayeeISPB: ispbC, Accepted: false, Reason: contracts.ReasonAccountNotFound,
	}))
	refusedPayer := readRecords(t, brokers, contracts.PSPTopic(ispbB), func(r []*kgo.Record) bool {
		return len(noticesOf(t, r, refused.EndToEndID, contracts.RolePayer)) >= 1
	})
	n := noticesOf(t, refusedPayer, refused.EndToEndID, contracts.RolePayer)[0]
	assert.Equal(t, contracts.TransferRejected, n.Status)
	assert.Equal(t, contracts.ReasonAccountNotFound, n.Reason)

	// ---- prazo: ordem C -> A que ninguém responde; depois, um aceite tardio
	slow := newOrder(ispbC, ispbA, 4_242)
	publish(t, psp, contracts.TopicOrders, orderEnvelope(t, slow))
	slowPayee := readRecords(t, brokers, contracts.PSPTopic(ispbA), func(r []*kgo.Record) bool {
		return len(noticesOf(t, r, slow.EndToEndID, contracts.RolePayee)) >= 1
	})
	timeoutNotice := noticesOf(t, slowPayee, slow.EndToEndID, contracts.RolePayee)[0]
	assert.Equal(t, contracts.TransferRejected, timeoutNotice.Status)
	assert.Equal(t, contracts.ReasonTimeout, timeoutNotice.Reason)

	publish(t, psp, contracts.TopicResponses, responseEnvelope(t, contracts.CreditResponse{
		EndToEndID: slow.EndToEndID, PayeeISPB: ispbA, Accepted: true,
	}))
	readRecords(t, brokers, contracts.PSPTopic(ispbA), func(r []*kgo.Record) bool {
		return len(noticesOf(t, r, slow.EndToEndID, contracts.RolePayee)) >= 2
	})

	// ---- estado final pela API e pelas métricas
	require.Eventually(t, func() bool {
		s, ok := snapshot()
		return ok && s.OutboxPending == 0 && s.Transfers[contracts.TransferAwaitingAccept].Count == 0
	}, 30*time.Second, 100*time.Millisecond, "the relay must drain the outbox")
	snap, _ = snapshot()
	assertSnapshotConserved(t, snap)
	assert.Zero(t, snap.HeldCents)
	assert.Zero(t, snap.DuplicateSettlements)
	assert.EqualValues(t, 1, snap.Transfers[contracts.TransferSettled].Count)
	assert.EqualValues(t, 2, snap.Transfers[contracts.TransferRejected].Count)
	assert.Equal(t, int64(50_000_000-amount), snap.Reserves[ispbA])
	assert.Equal(t, int64(50_000_000+amount), snap.Reserves[ispbB])
	assert.Equal(t, int64(50_000_000), snap.Reserves[ispbC])

	assert.EqualValues(t, 1, metricValue(t, reg, "spi_transfers_total", map[string]string{"status": "SETTLED"}))
	assert.EqualValues(t, 1, metricValue(t, reg, "spi_transfers_total", map[string]string{"status": "REJECTED", "reason": "TIMEOUT"}))
	assert.EqualValues(t, 1, metricValue(t, reg, "spi_transfers_total", map[string]string{"status": "REJECTED", "reason": "ACCOUNT_NOT_FOUND"}))
	assert.EqualValues(t, 3, metricValue(t, reg, "spi_transfers_total", map[string]string{"status": "AWAITING_ACCEPT"}))
	// Da ordem feliz chegaram duas cópias extras: a de mesmo message_id cai na
	// inbox (nem chega a ser contada) e a de message_id novo é a duplicata.
	assert.EqualValues(t, 1, metricValue(t, reg, "spi_duplicate_orders_total", nil))
	assert.Positive(t, metricValue(t, reg, "outbox_published_total", map[string]string{"service": "spi", "topic": contracts.PSPTopic(ispbB)}))
	assert.EqualValues(t, 0, metricValue(t, reg, "outbox_pending", map[string]string{"service": "spi"}))
	assert.EqualValues(t, 0, metricValue(t, reg, "kafka_consumed_total", map[string]string{"service": "spi", "result": "dlq", "topic": contracts.TopicResponses}))

	stop()
}
