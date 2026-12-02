package outbox

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
)

// *messaging.Producer deve satisfazer o Producer esperado pelo relay.
var _ Producer = (*messaging.Producer)(nil)

// useTraceContextPropagator instala o propagador W3C como global durante o teste.
func useTraceContextPropagator(t *testing.T) {
	t.Helper()
	prev := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(prev) })
}

func tracedContext() (context.Context, string) {
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x4b, 0xf9, 0x2f, 0x35, 0x77, 0xb3, 0x4d, 0xa6, 0xa3, 0xce, 0x92, 0x9d, 0x0e, 0x0e, 0x47, 0x36},
		SpanID:     trace.SpanID{0x00, 0xf0, 0x67, 0xaa, 0x0b, 0xa9, 0x02, 0xb7},
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	return trace.ContextWithSpanContext(context.Background(), sc),
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
}

func TestWithTraceContextInjectsTraceparent(t *testing.T) {
	useTraceContextPropagator(t)
	ctx, want := tracedContext()

	original := map[string]string{"type": "PaymentOrder", "empty": ""}
	got := withTraceContext(ctx, original)

	assert.Equal(t, want, got["traceparent"])
	assert.Equal(t, "PaymentOrder", got["type"])
	v, ok := got["empty"]
	assert.True(t, ok, "cabeçalho com valor vazio é preservado")
	assert.Empty(t, v)
	assert.NotContains(t, original, "traceparent", "o mapa do chamador não é alterado")
}

func TestWithTraceContextKeepsExistingTraceparent(t *testing.T) {
	useTraceContextPropagator(t)
	ctx, _ := tracedContext()

	got := withTraceContext(ctx, map[string]string{"traceparent": "00-aaaa-bbbb-01"})
	assert.Equal(t, "00-aaaa-bbbb-01", got["traceparent"])

	got = withTraceContext(ctx, map[string]string{"Traceparent": "00-cccc-dddd-01"})
	assert.Equal(t, map[string]string{"Traceparent": "00-cccc-dddd-01"}, got, "comparação ignora maiúsculas")
}

func TestWithTraceContextWithoutSpan(t *testing.T) {
	useTraceContextPropagator(t)
	got := withTraceContext(context.Background(), nil)
	assert.NotNil(t, got, "nunca devolve nil: o jsonb seria null")
	assert.Empty(t, got)
}

func TestEnvelopeRecord(t *testing.T) {
	env, err := contracts.NewEnvelope(contracts.MsgPaymentOrder, "E0000000120260101120000000001", "psp-a",
		contracts.PaymentOrder{EndToEndID: "E0000000120260101120000000001", AmountCents: 1234})
	require.NoError(t, err)

	rec, err := envelopeRecord(contracts.TopicOrders, env)
	require.NoError(t, err)

	assert.Equal(t, "pix.orders", rec.Topic)
	assert.Equal(t, env.EndToEndID, rec.Key)
	assert.Equal(t, map[string]string{
		contracts.KafkaHeaderType:      "PaymentOrder",
		contracts.KafkaHeaderMessageID: env.MessageID,
	}, rec.Headers)

	decoded, err := contracts.UnmarshalEnvelope(rec.Value)
	require.NoError(t, err)
	assert.Equal(t, env.MessageID, decoded.MessageID)
	assert.Equal(t, env.EndToEndID, decoded.EndToEndID)
}

func TestEnvelopeRecordRejectsIncompleteEnvelope(t *testing.T) {
	_, err := envelopeRecord("t", contracts.Envelope{MessageID: "m"})
	assert.ErrorIs(t, err, contracts.ErrInvalidEnvelope)
	_, err = envelopeRecord("t", contracts.Envelope{EndToEndID: "e"})
	assert.ErrorIs(t, err, contracts.ErrInvalidEnvelope)
}

func TestEnqueueRejectsEmptyTopic(t *testing.T) {
	// A validação acontece antes de qualquer acesso à transação (nil aqui).
	err := Enqueue(context.Background(), nil, messaging.Record{Key: "k", Value: []byte("v")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty topic")
}

// Guarda contra a volta do NOTIFY na transação de negócio: ele serializa todos
// os commits do banco (ver a documentação do pacote).
func TestEnqueueSQLDoesNotNotify(t *testing.T) {
	sql := strings.ToLower(enqueueSQL)
	assert.NotContains(t, sql, "notify")
	assert.Contains(t, sql, "insert into outbox")
}

func TestHasPendingSQLMatchesPartialIndexPredicate(t *testing.T) {
	// A sondagem só usa o índice parcial se o predicado for o do índice.
	assert.Contains(t, hasPendingSQL, "published_at IS NULL")
	assert.Contains(t, Schema, "ON outbox (id) WHERE published_at IS NULL")
}

func TestSchemaMentionsRequiredObjects(t *testing.T) {
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS outbox",
		"CREATE TABLE IF NOT EXISTS inbox",
		"published_at IS NULL",
		"PRIMARY KEY (consumer, message_id)",
	} {
		assert.Contains(t, Schema, want)
	}
}

func TestNextBackoff(t *testing.T) {
	d := time.Duration(0)
	var seen []time.Duration
	for range 8 {
		d = nextBackoff(d, 50*time.Millisecond, 2*time.Second)
		seen = append(seen, d)
	}
	assert.Equal(t, []time.Duration{
		50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond,
		800 * time.Millisecond, 1600 * time.Millisecond, 2 * time.Second, 2 * time.Second,
	}, seen)
}

type noopProducer struct{}

func (noopProducer) ProduceSync(context.Context, ...messaging.Record) error { return nil }

func TestNewRelayDefaults(t *testing.T) {
	r := NewRelay(nil, noopProducer{}, RelayConfig{Registerer: prometheus.NewRegistry()})
	assert.Equal(t, 500, r.cfg.BatchSize)
	assert.Equal(t, 10*time.Millisecond, r.cfg.PollInterval)
	assert.Equal(t, time.Hour, r.cfg.Retention)
	assert.Equal(t, "unknown", r.cfg.Service)
	assert.NotNil(t, r.cfg.Logger)

	custom := NewRelay(nil, noopProducer{}, RelayConfig{
		Service: "psp-a", BatchSize: 10, PollInterval: time.Second, Retention: -1, Registerer: prometheus.NewRegistry(),
	})
	assert.Equal(t, 10, custom.cfg.BatchSize)
	assert.Equal(t, time.Second, custom.cfg.PollInterval)
	assert.Equal(t, time.Duration(-1), custom.cfg.Retention, "negativo desliga a limpeza")
}

func TestNewRelayReusesAlreadyRegisteredMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	// Dois relays no mesmo processo/registro (ex.: reinício do relay): não pode dar pânico.
	a := NewRelay(nil, noopProducer{}, RelayConfig{Service: "psp-a", Registerer: reg})
	b := NewRelay(nil, noopProducer{}, RelayConfig{Service: "psp-b", Registerer: reg})
	again := NewRelay(nil, noopProducer{}, RelayConfig{Service: "psp-a", Registerer: reg})

	a.metrics.published.WithLabelValues("psp-a", "pix.orders").Add(2)
	b.metrics.published.WithLabelValues("psp-b", "pix.orders").Inc()
	again.metrics.published.WithLabelValues("psp-a", "pix.orders").Inc()

	families, err := reg.Gather()
	require.NoError(t, err)
	byName := map[string]int{}
	var publishedA float64
	for _, f := range families {
		byName[f.GetName()] = len(f.GetMetric())
		if f.GetName() == "outbox_published_total" {
			for _, m := range f.GetMetric() {
				for _, l := range m.GetLabel() {
					if l.GetName() == "service" && l.GetValue() == "psp-a" {
						publishedA = m.GetCounter().GetValue()
					}
				}
			}
		}
	}
	assert.Equal(t, 2, byName["outbox_pending"], "uma série por serviço, já em 0")
	assert.Equal(t, 2, byName["outbox_published_total"])
	assert.Equal(t, 3.0, publishedA, "o relay reiniciado continua o mesmo contador")
	assert.Contains(t, byName, "outbox_publish_lag_seconds")
}

func TestRegisterOrReuseLogsUnexpectedErrors(t *testing.T) {
	reg := prometheus.NewRegistry()
	// Mesmo nome com rótulos diferentes: erro de registro que não é "já registrado".
	require.NoError(t, reg.Register(prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "outbox_pending", Help: "outra"}, []string{"outro"})))
	assert.NotPanics(t, func() {
		r := NewRelay(nil, noopProducer{}, RelayConfig{Service: "x", Registerer: reg})
		r.metrics.pending.Set(1) // continua utilizável, só não é exposta
	})
}
