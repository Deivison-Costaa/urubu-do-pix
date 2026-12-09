package outbox

import (
	"errors"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"
)

// relayMetrics agrupa as métricas do relay (nomes estáveis, ver contratos.md seção 10).
type relayMetrics struct {
	service   string
	pending   prometheus.Gauge
	published *prometheus.CounterVec
	lag       prometheus.Observer
	contended prometheus.Counter // vezes que o lock do lote estava com outra réplica
	batches   prometheus.Counter // lotes publicados por esta réplica
}

func newRelayMetrics(reg prometheus.Registerer, service string, logger *slog.Logger) *relayMetrics {
	pending := registerOrReuse(reg, logger, prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "outbox_pending",
		Help: "Mensagens da outbox ainda não publicadas no Kafka.",
	}, []string{"service"}))

	published := registerOrReuse(reg, logger, prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "outbox_published_total",
		Help: "Mensagens da outbox publicadas no Kafka.",
	}, []string{"service", "topic"}))

	lag := registerOrReuse(reg, logger, prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "outbox_publish_lag_seconds",
		Help: "Tempo entre gravar a mensagem na outbox e publicá-la no Kafka.",
		// 1ms a ~16s.
		Buckets: prometheus.ExponentialBuckets(0.001, 2, 15),
	}, []string{"service"}))

	contended := registerOrReuse(reg, logger, prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "outbox_relay_lock_contended_total",
		Help: "Vezes que o lock de lote do relay estava com outra réplica.",
	}, []string{"service"}))

	batches := registerOrReuse(reg, logger, prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "outbox_relay_batches_total",
		Help: "Lotes da outbox publicados por esta réplica do relay.",
	}, []string{"service"}))

	return &relayMetrics{
		service:   service,
		pending:   pending.WithLabelValues(service), // cria a série já em 0
		published: published,
		lag:       lag.WithLabelValues(service),
		contended: contended.WithLabelValues(service),
		batches:   batches.WithLabelValues(service),
	}
}

// registerOrReuse registra o coletor; se já existir um igual registrado (outro
// relay no mesmo processo, ou o mesmo serviço reiniciando o relay), reaproveita
// o existente. Qualquer outro erro de registro apenas é logado: a métrica
// funciona, só não é exposta.
func registerOrReuse[C prometheus.Collector](reg prometheus.Registerer, logger *slog.Logger, c C) C {
	err := reg.Register(c)
	if err == nil {
		return c
	}
	var already prometheus.AlreadyRegisteredError
	if errors.As(err, &already) {
		if existing, ok := already.ExistingCollector.(C); ok {
			return existing
		}
	}
	logger.Warn("cannot register outbox metric", "error", err)
	return c
}
