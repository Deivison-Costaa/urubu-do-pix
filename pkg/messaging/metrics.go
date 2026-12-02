package messaging

import (
	"errors"
	"fmt"

	"github.com/prometheus/client_golang/prometheus"
)

// Valores do rótulo result de kafka_consumed_total.
const (
	resultOK    = "ok"    // handler processou a mensagem
	resultRetry = "retry" // falha transitória, vai tentar de novo
	resultDLQ   = "dlq"   // mensagem enviada para a fila de mensagens mortas
)

// consumerMetrics reúne as métricas do consumidor (contrato na seção 10 de
// docs/arquitetura/contratos.md).
type consumerMetrics struct {
	consumed *prometheus.CounterVec   // kafka_consumed_total{service,topic,result}
	duration *prometheus.HistogramVec // kafka_handler_duration_seconds{service,topic}
}

// newConsumerMetrics registra as métricas em reg. Se já houver coletores com
// os mesmos nomes registrados (outro consumidor no mesmo processo), reaproveita
// os existentes.
func newConsumerMetrics(reg prometheus.Registerer) (*consumerMetrics, error) {
	consumed, err := registerOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "kafka_consumed_total",
		Help: "Kafka messages handled by the consumer, by result (ok, retry, dlq).",
	}, []string{"service", "topic", "result"}))
	if err != nil {
		return nil, fmt.Errorf("messaging: register kafka_consumed_total: %w", err)
	}
	duration, err := registerOrReuse(reg, prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "kafka_handler_duration_seconds",
		Help:    "Duration of each handler invocation for a Kafka message.",
		Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
	}, []string{"service", "topic"}))
	if err != nil {
		return nil, fmt.Errorf("messaging: register kafka_handler_duration_seconds: %w", err)
	}
	return &consumerMetrics{consumed: consumed, duration: duration}, nil
}

// initTopics cria as séries em zero para os tópicos consumidos, assim elas
// aparecem no /metrics (e funcionam em rate()) antes da primeira mensagem.
func (m *consumerMetrics) initTopics(service string, topics []string) {
	for _, t := range topics {
		for _, r := range []string{resultOK, resultRetry, resultDLQ} {
			m.consumed.WithLabelValues(service, t, r)
		}
		m.duration.WithLabelValues(service, t)
	}
}

// registerOrReuse registra c em reg; se um coletor equivalente já estava
// registrado, devolve esse.
func registerOrReuse[C prometheus.Collector](reg prometheus.Registerer, c C) (C, error) {
	err := reg.Register(c)
	if err == nil {
		return c, nil
	}
	var are prometheus.AlreadyRegisteredError
	if errors.As(err, &are) {
		if existing, ok := are.ExistingCollector.(C); ok {
			return existing, nil
		}
	}
	var zero C
	return zero, err
}
