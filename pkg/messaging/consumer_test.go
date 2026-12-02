package messaging

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestProcessRecordSuccess(t *testing.T) {
	var got Message
	c, _, dlq := testConsumer(t, func(_ context.Context, msg Message) error {
		got = msg
		return nil
	})

	rec := testRecord("orders", 3, 42, "7")
	require.True(t, c.processRecord(context.Background(), rec))

	require.Equal(t, Message{
		Topic: "orders", Partition: 3, Offset: 42, Key: "7", Value: []byte(`{"n":7}`),
		Headers: map[string]string{"type": "PaymentOrder"}, Timestamp: time.Unix(1_700_000_000, 0),
	}, got)
	require.Equal(t, 1.0, counterValue(t, c, "orders", resultOK))
	require.Equal(t, 0.0, counterValue(t, c, "orders", resultRetry))
	require.Equal(t, 0.0, counterValue(t, c, "orders", resultDLQ))
	require.Equal(t, uint64(1), histogramCount(t, c, "orders"))
	require.Empty(t, dlq.published())
}

func TestProcessRecordTransientErrorIsRetried(t *testing.T) {
	var calls atomic.Int32
	c, _, dlq := testConsumer(t, func(_ context.Context, _ Message) error {
		if calls.Add(1) <= 2 {
			return errors.New("database is down")
		}
		return nil
	})

	require.True(t, c.processRecord(context.Background(), testRecord("orders", 0, 0, "1")))

	require.EqualValues(t, 3, calls.Load())
	require.Equal(t, 2.0, counterValue(t, c, "orders", resultRetry))
	require.Equal(t, 1.0, counterValue(t, c, "orders", resultOK))
	require.Equal(t, 0.0, counterValue(t, c, "orders", resultDLQ))
	require.Equal(t, uint64(3), histogramCount(t, c, "orders"), "a duração é medida em cada tentativa")
	require.Empty(t, dlq.published())
}

func TestProcessRecordRetriesForeverByDefault(t *testing.T) {
	var calls atomic.Int32
	c, _, dlq := testConsumer(t, func(_ context.Context, _ Message) error {
		if calls.Add(1) <= 12 {
			return errors.New("still failing")
		}
		return nil
	}, func(cfg *ConsumerConfig) { cfg.RetryBackoff = time.Microsecond })

	require.Zero(t, c.cfg.MaxRetries)
	require.True(t, c.processRecord(context.Background(), testRecord("orders", 0, 0, "1")))
	require.Equal(t, 12.0, counterValue(t, c, "orders", resultRetry))
	require.Empty(t, dlq.published(), "MaxRetries=0 nunca manda para a DLQ por erro transitório")
}

func TestProcessRecordPermanentErrorGoesToDLQ(t *testing.T) {
	var calls atomic.Int32
	c, _, dlq := testConsumer(t, func(_ context.Context, _ Message) error {
		calls.Add(1)
		return Permanent(errors.New("unknown message type"))
	})

	rec := testRecord("orders", 5, 9, "88")
	rec.Headers = append(rec.Headers, kgo.RecordHeader{Key: "traceparent", Value: []byte("00-aa-bb-01")})
	require.True(t, c.processRecord(context.Background(), rec))

	require.EqualValues(t, 1, calls.Load(), "erro permanente não faz retry")
	require.Equal(t, 0.0, counterValue(t, c, "orders", resultRetry))
	require.Equal(t, 1.0, counterValue(t, c, "orders", resultDLQ))
	require.Equal(t, 0.0, counterValue(t, c, "orders", resultOK))

	out := dlq.published()
	require.Len(t, out, 1)
	require.Equal(t, "orders.dlq", out[0].Topic)
	require.Equal(t, rec.Key, out[0].Key)
	require.Equal(t, rec.Value, out[0].Value)
	h := headersFromKgo(out[0].Headers)
	require.Equal(t, "PaymentOrder", h["type"], "cabeçalhos originais são mantidos")
	require.Equal(t, "00-aa-bb-01", h["traceparent"])
	require.Equal(t, "unknown message type", h[contracts.KafkaHeaderError])
	require.Equal(t, "1", h[contracts.KafkaHeaderAttempts])
}

func TestProcessRecordInvalidEnvelopeGoesToDLQ(t *testing.T) {
	c, _, dlq := testConsumer(t, func(_ context.Context, msg Message) error {
		_, err := contracts.UnmarshalEnvelope(msg.Value) // o handler esquece de marcar Permanent
		return fmt.Errorf("decode: %w", err)
	})
	rec := testRecord("orders", 0, 0, "1")
	rec.Value = []byte(`not json`)
	require.True(t, c.processRecord(context.Background(), rec))
	require.Len(t, dlq.published(), 1)
	require.Equal(t, 0.0, counterValue(t, c, "orders", resultRetry))
}

func TestProcessRecordMaxRetriesExhaustedGoesToDLQ(t *testing.T) {
	var calls atomic.Int32
	c, _, dlq := testConsumer(t, func(_ context.Context, _ Message) error {
		calls.Add(1)
		return errors.New("timeout calling dependency")
	}, func(cfg *ConsumerConfig) { cfg.MaxRetries = 2 })

	require.True(t, c.processRecord(context.Background(), testRecord("orders", 0, 0, "1")))

	require.EqualValues(t, 3, calls.Load(), "1 tentativa + MaxRetries novas tentativas")
	require.Equal(t, 2.0, counterValue(t, c, "orders", resultRetry))
	require.Equal(t, 1.0, counterValue(t, c, "orders", resultDLQ))
	out := dlq.published()
	require.Len(t, out, 1)
	h := headersFromKgo(out[0].Headers)
	require.Equal(t, "3", h[contracts.KafkaHeaderAttempts])
	require.Equal(t, "timeout calling dependency", h[contracts.KafkaHeaderError])
}

func TestProcessRecordCanceledDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	c, _, dlq := testConsumer(t, func(_ context.Context, _ Message) error {
		calls.Add(1)
		go func() { time.Sleep(20 * time.Millisecond); cancel() }()
		return errors.New("transient")
	}, func(cfg *ConsumerConfig) { cfg.RetryBackoff = time.Hour })

	start := time.Now()
	done := c.processRecord(ctx, testRecord("orders", 0, 0, "1"))

	require.False(t, done, "registro não processado não pode ser commitado")
	require.Less(t, time.Since(start), 5*time.Second)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, 0.0, counterValue(t, c, "orders", resultOK))
	require.Equal(t, 0.0, counterValue(t, c, "orders", resultDLQ))
	require.Empty(t, dlq.published())
}

func TestProcessRecordHandlerInterruptedByContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c, _, dlq := testConsumer(t, func(ctx context.Context, _ Message) error {
		<-ctx.Done()
		return Permanent(ctx.Err()) // mesmo marcado como permanente, cancelamento não vai para a DLQ
	})
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()

	require.False(t, c.processRecord(ctx, testRecord("orders", 0, 0, "1")))
	require.Empty(t, dlq.published())
	require.Equal(t, 0.0, counterValue(t, c, "orders", resultDLQ))
	require.Equal(t, 0.0, counterValue(t, c, "orders", resultRetry))
}

func TestProcessRecordPanicIsTransient(t *testing.T) {
	var calls atomic.Int32
	c, _, dlq := testConsumer(t, func(_ context.Context, _ Message) error {
		if calls.Add(1) == 1 {
			panic("nil pointer in handler")
		}
		return nil
	})

	require.True(t, c.processRecord(context.Background(), testRecord("orders", 0, 0, "1")))
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, 1.0, counterValue(t, c, "orders", resultRetry))
	require.Empty(t, dlq.published())
}

func TestDeadLetterRetriesWhenDLQFails(t *testing.T) {
	c, _, dlq := testConsumer(t, func(context.Context, Message) error {
		return Permanent(errors.New("bad"))
	})
	dlq.failFor = 2

	require.True(t, c.processRecord(context.Background(), testRecord("orders", 0, 0, "1")))
	require.Equal(t, 3, dlq.attempts())
	require.Len(t, dlq.published(), 1)
	require.Equal(t, 1.0, counterValue(t, c, "orders", resultDLQ))
}

func TestDeadLetterNotCommittedWhileDLQDown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, _, dlq := testConsumer(t, func(context.Context, Message) error {
		return Permanent(errors.New("bad"))
	})
	dlq.failAll = true
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()

	require.False(t, c.processRecord(ctx, testRecord("orders", 0, 0, "1")), "sem DLQ confirmada não há commit")
	require.Greater(t, dlq.attempts(), 1)
	require.Equal(t, 0.0, counterValue(t, c, "orders", resultDLQ))
}

func TestNewDLQRecord(t *testing.T) {
	rec := &kgo.Record{
		Topic: "pix.psp.00000002",
		Key:   []byte("E0000000120261008223011111111111"),
		Value: []byte("payload"),
		Headers: []kgo.RecordHeader{
			{Key: "type", Value: []byte("CreditRequest")},
			{Key: contracts.KafkaHeaderError, Value: []byte("old")},
			{Key: contracts.KafkaHeaderAttempts, Value: []byte("99")},
		},
	}
	out := newDLQRecord(rec, errors.New("boom"), 4)

	require.Equal(t, "pix.psp.00000002.dlq", out.Topic)
	require.Equal(t, rec.Key, out.Key)
	require.Equal(t, rec.Value, out.Value)
	require.Equal(t, []kgo.RecordHeader{
		{Key: "type", Value: []byte("CreditRequest")},
		{Key: contracts.KafkaHeaderError, Value: []byte("boom")},
		{Key: contracts.KafkaHeaderAttempts, Value: []byte("4")},
	}, out.Headers, "dlq_error e dlq_attempts anteriores são substituídos")
	require.Len(t, rec.Headers, 3, "o registro original não é alterado")
}

func TestTruncateError(t *testing.T) {
	require.Equal(t, "short", truncateError("short"))

	long := strings.Repeat("a", maxDLQErrorLen+500)
	got := truncateError(long)
	require.LessOrEqual(t, len(got), maxDLQErrorLen+3)
	require.True(t, strings.HasSuffix(got, "..."))

	// Um caractere de 2 bytes cortado ao meio não pode gerar UTF-8 inválido.
	multi := truncateError(strings.Repeat("a", maxDLQErrorLen-1) + "é" + "tail")
	require.Equal(t, strings.ToValidUTF8(multi, "?"), multi)
}

func TestAttemptCreatesConsumerSpan(t *testing.T) {
	useTraceContextPropagator(t)
	_, remote := sampledContext(t)
	traceparent := "00-" + remote.TraceID().String() + "-" + remote.SpanID().String() + "-01"

	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	var inHandler trace.SpanContext
	var calls atomic.Int32
	c, _, _ := testConsumer(t, func(ctx context.Context, _ Message) error {
		inHandler = trace.SpanContextFromContext(ctx)
		if calls.Add(1) == 1 {
			return errors.New("first attempt fails")
		}
		return nil
	})
	c.tracer = tp.Tracer("test")

	rec := testRecord("orders", 4, 17, "key-1")
	rec.Headers = append(rec.Headers, kgo.RecordHeader{Key: "traceparent", Value: []byte(traceparent)})
	require.True(t, c.processRecord(context.Background(), rec))

	spans := recorder.Ended()
	require.Len(t, spans, 2, "um span por tentativa")
	for _, s := range spans {
		require.Equal(t, "orders process", s.Name())
		require.Equal(t, trace.SpanKindConsumer, s.SpanKind())
		require.Equal(t, remote.TraceID(), s.SpanContext().TraceID(), "mesmo trace do produtor")
		require.Equal(t, remote.SpanID(), s.Parent().SpanID(), "filho do span do produtor")
		attrs := map[attribute.Key]attribute.Value{}
		for _, kv := range s.Attributes() {
			attrs[kv.Key] = kv.Value
		}
		require.Equal(t, "kafka", attrs["messaging.system"].AsString())
		require.Equal(t, "orders", attrs["messaging.destination.name"].AsString())
		require.Equal(t, "4", attrs["messaging.destination.partition.id"].AsString())
		require.EqualValues(t, 17, attrs["messaging.kafka.message.offset"].AsInt64())
		require.Equal(t, "key-1", attrs["messaging.kafka.message.key"].AsString())
	}
	require.Equal(t, codes.Error, spans[0].Status().Code, "a tentativa que falhou marca o span")
	require.NotEmpty(t, spans[0].Events(), "o erro fica registrado no span")
	require.Equal(t, codes.Unset, spans[1].Status().Code)
	require.Equal(t, remote.TraceID(), inHandler.TraceID(), "o ctx do handler carrega o trace")
	require.Equal(t, spans[1].SpanContext().SpanID(), inHandler.SpanID())
}

func TestNewConsumerValidation(t *testing.T) {
	ok := func() ConsumerConfig {
		return ConsumerConfig{
			Brokers: []string{"127.0.0.1:1"}, Group: "g", Topics: []string{"t"}, Service: "svc",
			Registerer: prometheus.NewRegistry(),
		}
	}
	noop := func(context.Context, Message) error { return nil }

	cases := map[string]func(*ConsumerConfig){
		"brokers": func(c *ConsumerConfig) { c.Brokers = nil },
		"group":   func(c *ConsumerConfig) { c.Group = "" },
		"topic":   func(c *ConsumerConfig) { c.Topics = nil },
		"service": func(c *ConsumerConfig) { c.Service = "" },
		"retries": func(c *ConsumerConfig) { c.MaxRetries = -1 },
	}
	for name, mutate := range cases {
		cfg := ok()
		mutate(&cfg)
		_, err := NewConsumer(cfg, noop)
		require.Error(t, err, name)
	}
	_, err := NewConsumer(ok(), nil)
	require.Error(t, err, "handler nil")
}

func TestNewConsumerSharesMetricsAndClosesWithoutBroker(t *testing.T) {
	// O broker não existe: criar, usar o registrador compartilhado e fechar
	// precisa funcionar mesmo assim (os serviços sobem antes do Redpanda).
	reg := prometheus.NewRegistry()
	cfg := ConsumerConfig{
		Brokers: []string{"127.0.0.1:1"}, Group: "g", Topics: []string{"t1", "t2"}, Service: "svc", Registerer: reg,
	}
	noop := func(context.Context, Message) error { return nil }

	c1, err := NewConsumer(cfg, noop)
	require.NoError(t, err)
	c2, err := NewConsumer(cfg, noop) // mesmo registrador: reaproveita os coletores
	require.NoError(t, err)

	families, err := reg.Gather()
	require.NoError(t, err)
	names := map[string]int{}
	for _, f := range families {
		names[f.GetName()] = len(f.GetMetric())
	}
	require.Equal(t, 6, names["kafka_consumed_total"], "2 tópicos x 3 resultados inicializados")
	require.Equal(t, 2, names["kafka_handler_duration_seconds"])

	var wg sync.WaitGroup
	for _, c := range []*Consumer{c1, c2} {
		wg.Add(1)
		go func() { defer wg.Done(); c.Close(); c.Close() }() // idempotente
	}
	closed := make(chan struct{})
	go func() { wg.Wait(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(15 * time.Second):
		t.Fatal("Close travou sem broker")
	}

	require.Error(t, c1.Run(context.Background()), "Run depois de Close")
}
