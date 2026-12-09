package messaging

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
)

const testService = "test-svc"

// fakeOps substitui o cliente Kafka nos testes unitários do consumidor.
type fakeOps struct {
	mu      sync.Mutex
	commits map[topicPartition][]int64 // offsets dos registros commitados, em ordem
	paused  int
	resumed int
}

func newFakeOps() *fakeOps { return &fakeOps{commits: map[topicPartition][]int64{}} }

func (f *fakeOps) CommitRecords(_ context.Context, rs ...*kgo.Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range rs {
		tp := topicPartition{r.Topic, r.Partition}
		f.commits[tp] = append(f.commits[tp], r.Offset)
	}
	return nil
}

func (f *fakeOps) PauseFetchPartitions(map[string][]int32) map[string][]int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused++
	return nil
}

func (f *fakeOps) ResumeFetchPartitions(map[string][]int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumed++
}

// lastCommit devolve o último offset commitado da partição (-1 se nenhum).
func (f *fakeOps) lastCommit(topic string, partition int32) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	cs := f.commits[topicPartition{topic, partition}]
	if len(cs) == 0 {
		return -1
	}
	return cs[len(cs)-1]
}

func (f *fakeOps) pauseResume() (paused, resumed int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paused, f.resumed
}

// fakeDLQ substitui o produtor da DLQ.
type fakeDLQ struct {
	mu      sync.Mutex
	recs    []*kgo.Record
	calls   int
	failFor int  // as primeiras failFor chamadas falham
	failAll bool // todas falham
}

func (f *fakeDLQ) produce(_ context.Context, recs []*kgo.Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.failAll || f.calls <= f.failFor {
		return errors.New("dlq broker unavailable")
	}
	f.recs = append(f.recs, recs...)
	return nil
}

func (f *fakeDLQ) published() []*kgo.Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*kgo.Record(nil), f.recs...)
}

func (f *fakeDLQ) attempts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// testConsumer monta um Consumer sem Kafka, com ops e DLQ falsos.
func testConsumer(t *testing.T, h Handler, mutate ...func(*ConsumerConfig)) (*Consumer, *fakeOps, *fakeDLQ) {
	t.Helper()
	cfg := ConsumerConfig{
		Brokers:      []string{"unused:9092"},
		Group:        "test-group",
		Topics:       []string{"orders"},
		Service:      testService,
		RetryBackoff: time.Millisecond,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registerer:   prometheus.NewRegistry(),
	}
	for _, m := range mutate {
		m(&cfg)
	}
	metrics, err := newConsumerMetrics(cfg.Registerer)
	require.NoError(t, err)
	metrics.initTopics(cfg.Service, cfg.Topics)

	dlq := &fakeDLQ{}
	ops := newFakeOps()
	c := newConsumer(cfg, h, metrics, dlq)
	c.ops = ops
	t.Cleanup(func() {
		c.closeCancel()
		c.stopAllWorkers()
	})
	return c, ops, dlq
}

func testRecord(topic string, partition int32, offset int64, key string) *kgo.Record {
	return &kgo.Record{
		Topic:     topic,
		Partition: partition,
		Offset:    offset,
		Key:       []byte(key),
		Value:     []byte(`{"n":` + key + `}`),
		Headers:   []kgo.RecordHeader{{Key: "type", Value: []byte("PaymentOrder")}},
		Timestamp: time.Unix(1_700_000_000, 0),
	}
}

// counterValue lê kafka_consumed_total{service,topic,result}.
func counterValue(t *testing.T, c *Consumer, topic, result string) float64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, c.metrics.consumed.WithLabelValues(testService, topic, result).Write(&m))
	return m.GetCounter().GetValue()
}

// histogramCount lê o número de observações de kafka_handler_duration_seconds.
func histogramCount(t *testing.T, c *Consumer, topic string) uint64 {
	t.Helper()
	obs, err := c.metrics.duration.GetMetricWithLabelValues(testService, topic)
	require.NoError(t, err)
	var m dto.Metric
	require.NoError(t, obs.(prometheus.Metric).Write(&m))
	return m.GetHistogram().GetSampleCount()
}
