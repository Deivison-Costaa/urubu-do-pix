package dict

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Valores do rótulo result de dict_lookups_total.
const (
	resultHit         = "hit"          // respondido pelo cache
	resultMiss        = "miss"         // foi ao banco e achou
	resultNotFound    = "not_found"    // a chave não existe (404)
	resultRateLimited = "rate_limited" // barrado pelo limite (429)
)

var lookupResults = []string{resultHit, resultMiss, resultNotFound, resultRateLimited}

// metrics são as métricas do DICT (nomes estáveis, seção 10 dos contratos,
// exceto dict_cache_errors_total, que é um extra).
type metrics struct {
	lookups     *prometheus.CounterVec
	limiterErrs prometheus.Counter
	cacheErrs   prometheus.Counter
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		lookups: platform.RegisterOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dict_lookups_total",
			Help: "Consultas de chave no DICT por resultado (hit, miss, not_found, rate_limited).",
		}, []string{"result"})),
		limiterErrs: platform.RegisterOrReuse(reg, prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dict_ratelimit_errors_total",
			Help: "Falhas do limitador de taxa no Redis (a consulta segue em fail-open).",
		})),
		cacheErrs: platform.RegisterOrReuse(reg, prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dict_cache_errors_total",
			Help: "Falhas do cache no Redis (a consulta segue direto no banco).",
		})),
	}
	// Cria as séries em 0 para gráficos e alertas não dependerem do primeiro evento.
	for _, r := range lookupResults {
		m.lookups.WithLabelValues(r)
	}
	return m
}
