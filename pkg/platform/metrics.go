package platform

import (
	"errors"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// NewRegistry cria um registry do Prometheus já com os collectors do runtime
// Go e do processo. Cada serviço tem o seu (App.Registry); não usamos o
// registry global para que os testes não interfiram uns nos outros.
func NewRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return reg
}

// RegisterOrReuse registra c em reg. Se já existir um coletor equivalente
// registrado (prometheus.AlreadyRegisteredError), devolve o existente em vez
// de falhar, o que torna seguro construir o mesmo componente duas vezes sobre o
// mesmo registry. Com reg nil, devolve c sem registrar.
//
// Se o registro falhar por outro motivo (descritores inconsistentes), o erro é
// logado e c é devolvido sem registro: a métrica deixa de ser exposta, mas o
// serviço continua de pé.
func RegisterOrReuse[C prometheus.Collector](reg prometheus.Registerer, c C) C {
	if reg == nil {
		return c
	}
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
	slog.Error("register metric collector", "error", err.Error())
	return c
}

// latencyBuckets cobre de 1ms a 5s, adequado a uma API que responde rápido.
var latencyBuckets = []float64{0.001, 0.002, 0.005, 0.01, 0.02, 0.05, 0.1, 0.2, 0.5, 1, 2, 5}

// httpMetrics são as métricas HTTP de servidor (nomes estáveis, seção 10 dos
// contratos).
type httpMetrics struct {
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

func newHTTPMetrics(reg prometheus.Registerer) *httpMetrics {
	return &httpMetrics{
		requests: RegisterOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "http_server_requests_total",
			Help: "Total de requisições HTTP atendidas.",
		}, []string{"service", "route", "method", "code"})),
		duration: RegisterOrReuse(reg, prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "http_server_request_duration_seconds",
			Help:    "Duração das requisições HTTP atendidas, em segundos.",
			Buckets: latencyBuckets,
		}, []string{"service", "route", "method"})),
	}
}
