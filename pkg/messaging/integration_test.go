//go:build integration

package messaging

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// ------------------------------------------------------------------ tópicos

func TestEnsureTopicsIsIdempotent(t *testing.T) {
	name := uniqueName("ensure")
	specs := []TopicSpec{
		{Name: name, Partitions: 3, ReplicationFactor: 1},
		{Name: contracts.DLQTopic(name), Partitions: 2, ReplicationFactor: 1},
		{Name: name + ".defaults"}, // 0 = padrões (12 partições, fator 1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	require.NoError(t, EnsureTopics(ctx, testBrokers, specs...))
	require.NoError(t, EnsureTopics(ctx, testBrokers, specs...), "segunda chamada: já existem")
	// Duplicata na própria chamada e partições diferentes de um tópico existente também são ok.
	require.NoError(t, EnsureTopics(ctx, testBrokers, specs[0], specs[0], TopicSpec{Name: name, Partitions: 7}))

	adm, err := kadm.NewOptClient(kgo.SeedBrokers(testBrokers...))
	require.NoError(t, err)
	defer adm.Close()
	details, err := adm.ListTopics(ctx, specs[0].Name, specs[1].Name, specs[2].Name)
	require.NoError(t, err)
	require.Len(t, details[specs[0].Name].Partitions, 3, "o tópico existente não é alterado")
	require.Len(t, details[specs[1].Name].Partitions, 2)
	require.Len(t, details[specs[2].Name].Partitions, contracts.DefaultPartitions)
}

func TestEnsureTopicsFailsFastOnImpossibleReplication(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	start := time.Now()
	err := EnsureTopics(ctx, testBrokers, TopicSpec{Name: uniqueName("rf"), Partitions: 1, ReplicationFactor: 3})
	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded, "erro definitivo não pode esperar o prazo: %v", err)
	require.Less(t, time.Since(start), 15*time.Second)
}

func TestEnsureTopicsWaitsForBroker(t *testing.T) {
	// Reserva uma porta e a deixa fechada: o "Redpanda" ainda não subiu.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := probe.Addr().String()
	require.NoError(t, probe.Close())

	name := uniqueName("late")
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- EnsureTopics(ctx, []string{addr}, TopicSpec{Name: name, Partitions: 2}) }()

	time.Sleep(1500 * time.Millisecond)
	select {
	case err := <-errc:
		t.Fatalf("EnsureTopics devolveu antes de o broker subir: %v", err)
	default:
	}

	// O broker "sobe": a porta passa a repassar para o Redpanda de verdade.
	ln, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	tcpForward(t, ln, testBrokers[0])

	require.NoError(t, <-errc)

	adm, err := kadm.NewOptClient(kgo.SeedBrokers(testBrokers...))
	require.NoError(t, err)
	defer adm.Close()
	details, err := adm.ListTopics(ctx, name)
	require.NoError(t, err)
	require.Len(t, details[name].Partitions, 2)
}

// ------------------------------------------------------------------ produtor

func TestProducerPingAndRecordHandling(t *testing.T) {
	topic := newTopic(t, 2)
	p := newTestProducer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	require.NoError(t, p.Ping(ctx))
	require.NoError(t, p.ProduceSync(ctx), "sem registros não há o que fazer")
	require.Error(t, p.ProduceSync(ctx, Record{Key: "k", Value: []byte("v")}), "registro sem tópico")

	// O mapa de cabeçalhos do chamador não pode ser alterado pela injeção de trace.
	headers := map[string]string{"type": "PaymentOrder"}
	rec := Record{Topic: topic, Key: "k", Value: []byte("v"), Headers: headers}
	require.NoError(t, p.ProduceSync(ctx, rec, Record{Topic: topic, Value: []byte("sem chave")}))
	require.Equal(t, map[string]string{"type": "PaymentOrder"}, headers)

	got := readTopic(t, topic, 2)
	byValue := map[string]*kgo.Record{}
	for _, r := range got {
		byValue[string(r.Value)] = r
	}
	require.Equal(t, "k", string(byValue["v"].Key))
	require.Equal(t, "PaymentOrder", headersFromKgo(byValue["v"].Headers)["type"])
	require.Empty(t, byValue["sem chave"].Key)

	dead, err := NewProducer([]string{"127.0.0.1:1"}, "dead", testLogger)
	require.NoError(t, err, "criar não conecta")
	defer dead.Close()
	pctx, pcancel := context.WithTimeout(context.Background(), time.Second)
	defer pcancel()
	require.Error(t, dead.Ping(pctx))
	_, err = NewProducer(nil, "x", testLogger)
	require.Error(t, err)
}

func TestConsumerPing(t *testing.T) {
	topic := newTopic(t, 1)
	c, err := NewConsumer(consumerCfg(topic, uniqueName("g"), prometheus.NewRegistry()), (&collector{}).handle)
	require.NoError(t, err)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, c.Ping(ctx))
}

// ------------------------------------------------------- consumo e ordem

func TestProduceConsumeKeepsOrderPerKey(t *testing.T) {
	const total, keys = 200, 4
	topic := newTopic(t, 6)
	group := uniqueName("g")
	reg := prometheus.NewRegistry()
	p := newTestProducer(t)

	// 200 mensagens em 10 chamadas, com as 4 chaves intercaladas. O valor é
	// "<chave>:<sequência dentro da chave>".
	seqs := make([]int, keys)
	for batch := 0; batch < total/20; batch++ {
		recs := make([]Record, 0, 20)
		for i := 0; i < 20; i++ {
			k := (batch*20 + i) % keys
			recs = append(recs, Record{Key: fmt.Sprintf("key-%d", k), Value: []byte(fmt.Sprintf("%d:%d", k, seqs[k]))})
			seqs[k]++
		}
		produceN(t, p, topic, recs...)
	}

	col := &collector{}
	rc := startConsumer(t, consumerCfg(topic, group, reg), col.handle)
	waitFor(t, 60*time.Second, func() bool { return col.count() >= total }, "consumidor deve receber as %d mensagens", total)

	next := make([]int, keys)
	seen := map[string]bool{}
	for _, m := range col.snapshot() {
		require.False(t, seen[string(m.Value)], "duplicata %s", m.Value)
		seen[string(m.Value)] = true
		var k, seq int
		_, err := fmt.Sscanf(string(m.Value), "%d:%d", &k, &seq)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("key-%d", k), m.Key)
		require.Equal(t, next[k], seq, "chave key-%d fora de ordem", k)
		next[k]++
		require.Equal(t, topic, m.Topic)
		require.False(t, m.Timestamp.IsZero())
	}
	require.Equal(t, []int{50, 50, 50, 50}, next)
	require.Len(t, seen, total)

	waitFor(t, 10*time.Second, func() bool {
		return metricValue(t, reg, "kafka_consumed_total", map[string]string{"topic": topic, "result": "ok"}) == total
	}, "métrica ok deve chegar a %d", total)

	rc.Stop(t)
	require.EqualValues(t, total, committedTotal(t, group, topic), "tudo processado foi commitado no encerramento")
	require.Greater(t, metricValue(t, reg, "kafka_handler_duration_seconds", map[string]string{"topic": topic}), 0.0)
}

// ------------------------------------------------------- retry e DLQ

func TestTransientErrorIsRetriedThenSucceeds(t *testing.T) {
	topic := newTopic(t, 3)
	group := uniqueName("g")
	reg := prometheus.NewRegistry()
	produceN(t, newTestProducer(t), topic, Record{Key: "e2e-1", Value: []byte("pay")})

	var attempts, successes atomic.Int32
	rc := startConsumer(t, consumerCfg(topic, group, reg), func(_ context.Context, _ Message) error {
		if attempts.Add(1) <= 2 {
			return errors.New("database temporarily unavailable")
		}
		successes.Add(1)
		return nil
	})
	waitFor(t, 30*time.Second, func() bool { return successes.Load() == 1 }, "mensagem deve ser processada com sucesso")

	time.Sleep(300 * time.Millisecond) // nenhuma entrega extra
	require.EqualValues(t, 3, attempts.Load())
	require.EqualValues(t, 1, successes.Load(), "processada uma vez com sucesso")
	labels := func(result string) map[string]string { return map[string]string{"topic": topic, "result": result} }
	require.Equal(t, 2.0, metricValue(t, reg, "kafka_consumed_total", labels("retry")))
	require.Equal(t, 1.0, metricValue(t, reg, "kafka_consumed_total", labels("ok")))
	require.Equal(t, 0.0, metricValue(t, reg, "kafka_consumed_total", labels("dlq")))

	rc.Stop(t)
	require.EqualValues(t, 1, committedTotal(t, group, topic))
}

func TestPermanentErrorGoesToDLQ(t *testing.T) {
	topic := newTopic(t, 3)
	group := uniqueName("g")
	reg := prometheus.NewRegistry()
	produceN(t, newTestProducer(t), topic,
		Record{Key: "e2e-1", Value: []byte("ok-1"), Headers: map[string]string{"type": "PaymentOrder", "message_id": "m-1"}},
		Record{Key: "e2e-1", Value: []byte("poison"), Headers: map[string]string{"type": "PaymentOrder", "message_id": "m-2"}},
		Record{Key: "e2e-1", Value: []byte("ok-2"), Headers: map[string]string{"type": "PaymentOrder", "message_id": "m-3"}},
	)

	var mu sync.Mutex
	var processed []string
	rc := startConsumer(t, consumerCfg(topic, group, reg), func(_ context.Context, m Message) error {
		if string(m.Value) == "poison" {
			return Permanent(errors.New("invalid payload: cannot decode envelope"))
		}
		mu.Lock()
		defer mu.Unlock()
		processed = append(processed, string(m.Value))
		return nil
	})

	dead := readTopic(t, contracts.DLQTopic(topic), 1)
	require.Len(t, dead, 1)
	rec := dead[0]
	require.Equal(t, "e2e-1", string(rec.Key))
	require.Equal(t, "poison", string(rec.Value))
	h := headersFromKgo(rec.Headers)
	require.Equal(t, "PaymentOrder", h["type"], "cabeçalhos originais preservados")
	require.Equal(t, "m-2", h["message_id"])
	require.Contains(t, h[contracts.KafkaHeaderError], "invalid payload")
	require.Equal(t, "1", h[contracts.KafkaHeaderAttempts], "erro permanente: sem retry")

	// A partição seguiu em frente: a mensagem depois do veneno foi processada, em ordem.
	waitFor(t, 30*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return len(processed) == 2 }, "ok-1 e ok-2 processadas")
	mu.Lock()
	require.Equal(t, []string{"ok-1", "ok-2"}, processed)
	mu.Unlock()

	labels := func(result string) map[string]string { return map[string]string{"topic": topic, "result": result} }
	require.Equal(t, 1.0, metricValue(t, reg, "kafka_consumed_total", labels("dlq")))
	require.Equal(t, 2.0, metricValue(t, reg, "kafka_consumed_total", labels("ok")))
	require.Equal(t, 0.0, metricValue(t, reg, "kafka_consumed_total", labels("retry")))

	rc.Stop(t)
	require.EqualValues(t, 3, committedTotal(t, group, topic), "a mensagem da DLQ também é commitada")
}

func TestMaxRetriesExhaustedGoesToDLQ(t *testing.T) {
	topic := newTopic(t, 2)
	group := uniqueName("g")
	reg := prometheus.NewRegistry()
	produceN(t, newTestProducer(t), topic, Record{Key: "e2e-9", Value: []byte("flaky")})

	var attempts atomic.Int32
	cfg := consumerCfg(topic, group, reg)
	cfg.MaxRetries = 2
	rc := startConsumer(t, cfg, func(_ context.Context, _ Message) error {
		attempts.Add(1)
		return errors.New("dependency timeout")
	})

	dead := readTopic(t, contracts.DLQTopic(topic), 1)
	h := headersFromKgo(dead[0].Headers)
	require.Equal(t, "3", h[contracts.KafkaHeaderAttempts], "1 tentativa + 2 retries")
	require.Equal(t, "dependency timeout", h[contracts.KafkaHeaderError])
	require.EqualValues(t, 3, attempts.Load())
	require.Equal(t, 2.0, metricValue(t, reg, "kafka_consumed_total", map[string]string{"topic": topic, "result": "retry"}))

	rc.Stop(t)
	require.EqualValues(t, 1, committedTotal(t, group, topic))
}

// ------------------------------------------------------- at-least-once

func TestAtLeastOnceAcrossConsumerRestart(t *testing.T) {
	const total, firstRun = 200, 60
	topic := newTopic(t, 4)
	group := uniqueName("g")
	p := newTestProducer(t)

	recs := make([]Record, total)
	for i := range recs {
		recs[i] = Record{Key: fmt.Sprintf("key-%d", i%4), Value: []byte(strconv.Itoa(i))}
	}
	for i := 0; i < total; i += 50 {
		produceN(t, p, topic, recs[i:i+50]...)
	}

	// Primeiro consumidor: processa só parte; o resto fica preso em retry.
	var mu sync.Mutex
	first := map[string]bool{}
	var stuck atomic.Int32
	rc1 := startConsumer(t, consumerCfg(topic, group, prometheus.NewRegistry()), func(_ context.Context, m Message) error {
		mu.Lock()
		defer mu.Unlock()
		if len(first) >= firstRun {
			stuck.Add(1)
			return errors.New("not ready")
		}
		first[string(m.Value)] = true
		return nil
	})
	waitFor(t, 60*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(first) == firstRun && stuck.Load() > 0
	}, "primeiro consumidor deve processar %d e travar no resto", firstRun)

	// Fecha sem processar o resto: o que está em retry não pode ser commitado.
	rc1.Stop(t)
	require.EqualValues(t, firstRun, committedTotal(t, group, topic),
		"só o processado foi commitado (nunca o registro preso em retry)")

	// Segundo consumidor, mesmo grupo: recebe tudo o que faltou.
	col := &collector{}
	startConsumer(t, consumerCfg(topic, group, prometheus.NewRegistry()), col.handle)
	waitFor(t, 60*time.Second, func() bool { return col.count() >= total-firstRun }, "segundo consumidor deve receber o resto")

	second := map[string]bool{}
	for _, m := range col.snapshot() {
		second[string(m.Value)] = true
	}
	for i := 0; i < total; i++ {
		id := strconv.Itoa(i)
		require.True(t, first[id] || second[id], "mensagem %d perdida", i)
		require.False(t, first[id] && second[id], "mensagem %d reentregue apesar de commitada", i)
	}
}

// ------------------------------------------------------- tracing

func TestTraceContextPropagation(t *testing.T) {
	prevProp := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(prevProp) })

	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		_ = tp.Shutdown(context.Background())
	})

	topic := newTopic(t, 2)
	p := newTestProducer(t)

	pctx, producerSpan := tp.Tracer("test").Start(context.Background(), "publish")
	headers := map[string]string{"type": "PaymentOrder"}
	// "from-ctx" não tem traceparent: vem do ctx. "from-outbox" já tem o da
	// transação original, que deve ser preservado.
	const outboxTraceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	produceCtx(t, pctx, p, topic,
		Record{Key: "from-ctx", Value: []byte("a"), Headers: headers},
		Record{Key: "from-outbox", Value: []byte("b"), Headers: map[string]string{"traceparent": outboxTraceparent}},
	)
	producerSpan.End()
	require.Equal(t, map[string]string{"type": "PaymentOrder"}, headers, "mapa do chamador intacto")

	var mu sync.Mutex
	handlerSpans := map[string]trace.SpanContext{}
	headersSeen := map[string]map[string]string{}
	rc := startConsumer(t, consumerCfg(topic, uniqueName("g"), prometheus.NewRegistry()), func(ctx context.Context, m Message) error {
		mu.Lock()
		defer mu.Unlock()
		handlerSpans[m.Key] = trace.SpanContextFromContext(ctx)
		headersSeen[m.Key] = m.Headers
		return nil
	})
	waitFor(t, 30*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return len(handlerSpans) == 2 }, "duas mensagens")
	rc.Stop(t)

	mu.Lock()
	defer mu.Unlock()

	// Registro sem traceparent: o do produtor foi injetado e o handler o continua.
	producerSC := producerSpan.SpanContext()
	require.Contains(t, headersSeen["from-ctx"][headerTraceparent], producerSC.TraceID().String())
	require.Equal(t, producerSC.TraceID(), handlerSpans["from-ctx"].TraceID(), "mesmo trace no handler")

	// Registro com traceparent da outbox: preservado, e o handler continua aquele trace.
	require.Equal(t, outboxTraceparent, headersSeen["from-outbox"][headerTraceparent])
	require.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", handlerSpans["from-outbox"].TraceID().String())
	require.NotEqual(t, producerSC.TraceID(), handlerSpans["from-outbox"].TraceID())

	// Spans consumer "<topic> process", filhos do contexto que viajou na mensagem.
	byParent := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range recorder.Ended() {
		if s.Name() == topic+" process" {
			byParent[s.Parent().SpanID().String()] = s
			require.Equal(t, trace.SpanKindConsumer, s.SpanKind())
		}
	}
	require.Contains(t, byParent, producerSC.SpanID().String())
	require.Contains(t, byParent, "00f067aa0ba902b7")
}

// ------------------------------------------------------- isolamento por partição

func TestStuckPartitionDoesNotBlockOthersIntegration(t *testing.T) {
	const others = 200
	topic := newTopic(t, 12)
	group := uniqueName("g")
	p := newTestProducer(t)

	recs := []Record{{Key: "poison", Value: []byte("poison")}}
	for i := 0; i < others; i++ {
		recs = append(recs, Record{Key: fmt.Sprintf("key-%d", i), Value: []byte(fmt.Sprintf("msg-%d", i))})
	}
	for i := 0; i < len(recs); i += 50 {
		produceN(t, p, topic, recs[i:min(i+50, len(recs))]...)
	}

	// Descobre em qual partição cada mensagem caiu (o particionador é determinístico).
	partitionOf := map[string]int32{}
	for _, r := range readTopic(t, topic, len(recs)) {
		partitionOf[string(r.Value)] = r.Partition
	}
	poisonPartition := partitionOf["poison"]
	var expected, behind []string
	for _, r := range recs[1:] {
		v := string(r.Value)
		if partitionOf[v] == poisonPartition {
			behind = append(behind, v)
		} else {
			expected = append(expected, v)
		}
	}
	require.NotEmpty(t, expected)
	t.Logf("poison na partição %d: %d mensagens livres, %d atrás dela", poisonPartition, len(expected), len(behind))

	var released atomic.Bool
	var mu sync.Mutex
	done := map[string]bool{}
	startConsumer(t, consumerCfg(topic, group, prometheus.NewRegistry()), func(_ context.Context, m Message) error {
		if string(m.Value) == "poison" && !released.Load() {
			return errors.New("poison message failing transiently")
		}
		mu.Lock()
		defer mu.Unlock()
		done[string(m.Value)] = true
		return nil
	})

	has := func(vs []string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, v := range vs {
			if !done[v] {
				return false
			}
		}
		return true
	}
	waitFor(t, 60*time.Second, func() bool { return has(expected) }, "partições livres devem processar tudo com uma presa")

	// Dá tempo de qualquer vazamento aparecer e confere que a partição presa não andou.
	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	for _, v := range append([]string{"poison"}, behind...) {
		require.False(t, done[v], "%s está atrás do registro preso e não pode ter sido processado", v)
	}
	mu.Unlock()

	released.Store(true)
	waitFor(t, 60*time.Second, func() bool { return has(append([]string{"poison"}, behind...)) }, "ao destravar, a partição presa termina")
}

// ------------------------------------------------------- rebalance

func TestRebalanceKeepsEveryMessage(t *testing.T) {
	topic := newTopic(t, 6)
	group := uniqueName("g")
	p := newTestProducer(t)

	var mu sync.Mutex
	handledBy := map[string]map[string]bool{"a": {}, "b": {}} // consumidor -> ids
	handler := func(name string) Handler {
		return func(_ context.Context, m Message) error {
			mu.Lock()
			defer mu.Unlock()
			handledBy[name][string(m.Value)] = true
			return nil
		}
	}
	seen := func() map[string]bool {
		mu.Lock()
		defer mu.Unlock()
		all := map[string]bool{}
		for _, ids := range handledBy {
			for id := range ids {
				all[id] = true
			}
		}
		return all
	}
	countOf := func(name string) int {
		mu.Lock()
		defer mu.Unlock()
		return len(handledBy[name])
	}

	var produced []string
	produceBatch := func(n int) {
		recs := make([]Record, n)
		for i := range recs {
			id := fmt.Sprintf("m-%d", len(produced)+i)
			recs[i] = Record{Key: fmt.Sprintf("key-%d", (len(produced)+i)%12), Value: []byte(id)}
		}
		produceN(t, p, topic, recs...)
		for _, r := range recs {
			produced = append(produced, string(r.Value))
		}
	}
	allSeen := func() bool {
		s := seen()
		for _, id := range produced {
			if !s[id] {
				return false
			}
		}
		return true
	}

	// A sozinho no grupo.
	a := startConsumer(t, consumerCfg(topic, group, prometheus.NewRegistry()), handler("a"))
	produceBatch(60)
	waitFor(t, 60*time.Second, allSeen, "A processa o primeiro lote")

	// B entra: rebalance. Mensagens continuam chegando durante a troca de donos.
	startConsumer(t, consumerCfg(topic, group, prometheus.NewRegistry()), handler("b"))
	deadline := time.Now().Add(90 * time.Second)
	for countOf("b") == 0 {
		require.True(t, time.Now().Before(deadline), "B nunca recebeu partições")
		produceBatch(12)
		time.Sleep(200 * time.Millisecond)
	}
	waitFor(t, 60*time.Second, allSeen, "nenhuma mensagem perdida durante o rebalance")

	// A sai: B assume tudo.
	a.Stop(t)
	produceBatch(24)
	waitFor(t, 90*time.Second, allSeen, "B processa tudo depois da saída de A")
	t.Logf("produzidas=%d a=%d b=%d", len(produced), countOf("a"), countOf("b"))
}

// ------------------------------------------------------- latência e encerramento

func TestEndToEndLatencyIsLow(t *testing.T) {
	topic := newTopic(t, 6)
	p := newTestProducer(t)

	var mu sync.Mutex
	arrived := map[string]time.Time{}
	startConsumer(t, consumerCfg(topic, uniqueName("g"), prometheus.NewRegistry()), func(_ context.Context, m Message) error {
		mu.Lock()
		defer mu.Unlock()
		arrived[string(m.Value)] = time.Now()
		return nil
	})
	got := func(id string) (time.Time, bool) {
		mu.Lock()
		defer mu.Unlock()
		at, ok := arrived[id]
		return at, ok
	}

	// Aquecimento: espera o grupo ter as partições atribuídas.
	waitFor(t, 60*time.Second, func() bool {
		produceN(t, p, topic, Record{Key: "warmup", Value: []byte("warmup")})
		_, ok := got("warmup")
		return ok
	}, "consumidor deve receber a mensagem de aquecimento")

	const n = 30
	latencies := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("probe-%d", i)
		start := time.Now()
		produceN(t, p, topic, Record{Key: fmt.Sprintf("key-%d", i), Value: []byte(id)})
		waitFor(t, 5*time.Second, func() bool { _, ok := got(id); return ok }, "probe %d", i)
		at, _ := got(id)
		latencies = append(latencies, at.Sub(start))
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	median, p95 := latencies[n/2], latencies[n*95/100]
	t.Logf("produzir -> handler: mediana=%v p95=%v max=%v", median, p95, latencies[n-1])
	require.Less(t, median, 150*time.Millisecond, "FetchMaxWait baixo deve manter a latência curta")
	require.Less(t, p95, 500*time.Millisecond)
}

func TestCloseStopsRunningConsumerWithoutCancel(t *testing.T) {
	topic := newTopic(t, 2)
	col := &collector{}
	c, err := NewConsumer(consumerCfg(topic, uniqueName("g"), prometheus.NewRegistry()), col.handle)
	require.NoError(t, err)

	runDone := make(chan error, 1)
	go func() { runDone <- c.Run(context.Background()) }()
	produceN(t, newTestProducer(t), topic, Record{Key: "k", Value: []byte("v")})
	waitFor(t, 30*time.Second, func() bool { return col.count() == 1 }, "mensagem recebida")

	closed := make(chan struct{})
	go func() { c.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(30 * time.Second):
		t.Fatal("Close travou")
	}
	select {
	case err := <-runDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run não terminou depois do Close")
	}
	require.Error(t, c.Run(context.Background()), "Run depois de Close")
}
