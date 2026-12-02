//go:build integration

package messaging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/redpanda"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
)

const redpandaImage = "docker.redpanda.com/redpandadata/redpanda:v26.2.4"

// testBrokers aponta para o Redpanda único compartilhado por todos os testes
// de integração do pacote. Cada teste usa tópicos e grupos com nomes próprios.
var testBrokers []string

// testLogger descarta os logs; defina MESSAGING_TEST_LOG=1 para vê-los.
var testLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestMain(m *testing.M) {
	if os.Getenv("MESSAGING_TEST_LOG") != "" {
		testLogger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	ctr, err := redpanda.Run(ctx, redpandaImage)
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start redpanda container: %v\n", err)
		os.Exit(1)
	}
	code := 1
	func() {
		defer func() {
			// Terminate no fim, mesmo com o Ryuk desligado.
			tctx, tcancel := context.WithTimeout(context.Background(), time.Minute)
			defer tcancel()
			if err := testcontainers.TerminateContainer(ctr, testcontainers.StopContext(tctx)); err != nil {
				fmt.Fprintf(os.Stderr, "terminate redpanda container: %v\n", err)
			}
		}()

		bctx, bcancel := context.WithTimeout(context.Background(), time.Minute)
		broker, err := ctr.KafkaSeedBroker(bctx)
		bcancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "redpanda seed broker: %v\n", err)
			return
		}
		testBrokers = []string{broker}
		code = m.Run()
	}()
	os.Exit(code)
}

func uniqueName(prefix string) string {
	return prefix + "-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
}

// newTopic cria um tópico novo com a DLQ correspondente e devolve o nome.
func newTopic(t *testing.T, partitions int32) string {
	t.Helper()
	topic := uniqueName("it")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, EnsureTopics(ctx, testBrokers,
		TopicSpec{Name: topic, Partitions: partitions, ReplicationFactor: 1},
		TopicSpec{Name: contracts.DLQTopic(topic), Partitions: 1, ReplicationFactor: 1},
	))
	return topic
}

func newTestProducer(t *testing.T) *Producer {
	t.Helper()
	p, err := NewProducer(testBrokers, "it-producer", testLogger)
	require.NoError(t, err)
	t.Cleanup(p.Close)
	return p
}

func produceN(t *testing.T, p *Producer, topic string, recs ...Record) {
	t.Helper()
	produceCtx(t, context.Background(), p, topic, recs...)
}

// produceCtx publica com o ctx do chamador (que pode carregar um span).
func produceCtx(t *testing.T, ctx context.Context, p *Producer, topic string, recs ...Record) {
	t.Helper()
	for i := range recs {
		recs[i].Topic = topic
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	require.NoError(t, p.ProduceSync(ctx, recs...))
}

func consumerCfg(topic, group string, reg prometheus.Registerer) ConsumerConfig {
	return ConsumerConfig{
		Brokers:      testBrokers,
		Group:        group,
		Topics:       []string{topic},
		Service:      "it-svc",
		RetryBackoff: 10 * time.Millisecond,
		Logger:       testLogger,
		Registerer:   reg,
	}
}

// runningConsumer é um Consumer com o Run em andamento numa goroutine.
type runningConsumer struct {
	*Consumer
	cancel  context.CancelFunc
	done    chan error
	stopped sync.Once
}

// startConsumer cria o consumidor e inicia o Run. O cleanup do teste o encerra.
func startConsumer(t *testing.T, cfg ConsumerConfig, h Handler) *runningConsumer {
	t.Helper()
	c, err := NewConsumer(cfg, h)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	rc := &runningConsumer{Consumer: c, cancel: cancel, done: make(chan error, 1)}
	go func() { rc.done <- c.Run(ctx) }()
	t.Cleanup(func() { rc.Stop(t) })
	return rc
}

// Stop cancela o Run, espera ele devolver nil e fecha o consumidor.
func (rc *runningConsumer) Stop(t *testing.T) {
	t.Helper()
	rc.stopped.Do(func() {
		rc.cancel()
		select {
		case err := <-rc.done:
			require.NoError(t, err, "Run deve devolver nil no cancelamento")
		case <-time.After(30 * time.Second):
			t.Error("Run não terminou depois do cancelamento")
		}
		rc.Close()
	})
}

// collector acumula as mensagens que o handler recebe.
type collector struct {
	mu   sync.Mutex
	msgs []Message
}

func (c *collector) handle(_ context.Context, m Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, m)
	return nil
}

func (c *collector) snapshot() []Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Message(nil), c.msgs...)
}

func (c *collector) count() int { return len(c.snapshot()) }

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string, args ...any) {
	t.Helper()
	require.Eventually(t, cond, timeout, 20*time.Millisecond, append([]any{msg}, args...)...)
}

// metricValue lê um contador do registrador pelo nome e rótulos.
func metricValue(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) float64 {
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
			if match {
				if m.GetCounter() != nil {
					return m.GetCounter().GetValue()
				}
				if m.GetHistogram() != nil {
					return float64(m.GetHistogram().GetSampleCount())
				}
			}
		}
	}
	return 0
}

// committedTotal soma os offsets commitados do grupo no tópico, ou seja,
// quantos registros o grupo já deu por processados (o tópico começa no 0).
func committedTotal(t *testing.T, group, topic string) int64 {
	t.Helper()
	adm, err := kadm.NewOptClient(kgo.SeedBrokers(testBrokers...))
	require.NoError(t, err)
	defer adm.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := adm.FetchOffsets(ctx, group)
	require.NoError(t, err)
	var total int64
	for _, o := range resp[topic] {
		require.NoError(t, o.Err)
		total += o.At
	}
	return total
}

// readTopic lê n registros do início do tópico, sem grupo.
func readTopic(t *testing.T, topic string, n int) []*kgo.Record {
	t.Helper()
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(testBrokers...),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
	)
	require.NoError(t, err)
	defer cl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out []*kgo.Record
	for len(out) < n {
		fetches := cl.PollFetches(ctx)
		require.NoError(t, ctx.Err(), "timeout lendo %s: %d de %d registros", topic, len(out), n)
		out = append(out, fetches.Records()...)
	}
	return out
}

// tcpForward repassa conexões de listener para target até o teste acabar.
func tcpForward(t *testing.T, listener net.Listener, target string) {
	t.Helper()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				upstream, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer upstream.Close()
				go func() { _, _ = io.Copy(upstream, conn) }()
				_, _ = io.Copy(conn, upstream)
			}()
		}
	}()
}
