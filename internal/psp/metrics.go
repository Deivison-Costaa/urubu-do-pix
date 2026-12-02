package psp

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Resultados da métrica psp_antifraude_calls_total.
const (
	ResultOK               = "ok"
	ResultError            = "error"
	ResultCircuitOpen      = "circuit_open"
	ResultFallbackApproved = "fallback_approved"
	ResultFallbackRejected = "fallback_rejected"
)

// BreakerName é o nome do circuit breaker do antifraude (rótulo "name" da
// métrica circuit_breaker_state).
const BreakerName = "antifraude"

// e2eLatencyBuckets vai de 10ms a 30s: a latência fim a fim de um Pix passa por
// três serviços e dois tópicos Kafka, então precisa de buckets bem acima dos
// da latência de uma chamada HTTP.
var e2eLatencyBuckets = []float64{0.01, 0.02, 0.05, 0.1, 0.2, 0.5, 1, 2, 5, 10, 30}

// Metrics reúne as métricas do PSP (nomes estáveis, seção 10 dos contratos).
type Metrics struct {
	ispb string

	Payments           *prometheus.CounterVec // pix_payments_total{ispb,status,reason}
	E2ELatency         *prometheus.HistogramVec
	AntifraudeCalls    *prometheus.CounterVec // psp_antifraude_calls_total{result}
	AntifraudeHedges   prometheus.Counter
	BreakerState       *prometheus.GaugeVec // circuit_breaker_state{name}
	ProtocolViolations prometheus.Counter
}

// NewMetrics cria e registra as métricas em reg (nil não registra; útil em
// testes que não leem as métricas). As séries que têm um conjunto fixo de
// rótulos já nascem zeradas, para o painel mostrar 0 em vez de "sem dados".
func NewMetrics(reg prometheus.Registerer, ispb string) *Metrics {
	m := &Metrics{ispb: ispb}

	m.Payments = platform.RegisterOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pix_payments_total",
		Help: "Pagamentos de saída por estado: contado na criação e em cada transição.",
	}, []string{"ispb", "status", "reason"}))

	m.E2ELatency = platform.RegisterOrReuse(reg, prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "pix_e2e_latency_seconds",
		Help:    "Latência fim a fim: do débito no PSP pagador ao crédito no PSP recebedor.",
		Buckets: e2eLatencyBuckets,
	}, []string{"payer_ispb", "payee_ispb"}))

	m.AntifraudeCalls = platform.RegisterOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "psp_antifraude_calls_total",
		Help: "Consultas ao antifraude por resultado (ok, error, circuit_open, fallback_approved, fallback_rejected).",
	}, []string{"result"}))
	for _, r := range []string{ResultOK, ResultError, ResultCircuitOpen, ResultFallbackApproved, ResultFallbackRejected} {
		m.AntifraudeCalls.WithLabelValues(r)
	}

	m.AntifraudeHedges = platform.RegisterOrReuse(reg, prometheus.NewCounter(prometheus.CounterOpts{
		Name: "psp_antifraude_hedges_total",
		Help: "Tentativas extras (hedging) disparadas contra o antifraude.",
	}))

	m.BreakerState = platform.RegisterOrReuse(reg, prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "circuit_breaker_state",
		Help: "Estado do circuit breaker: 0 fechado, 1 meio-aberto, 2 aberto.",
	}, []string{"name"}))
	m.BreakerState.WithLabelValues(BreakerName).Set(0)

	m.ProtocolViolations = platform.RegisterOrReuse(reg, prometheus.NewCounter(prometheus.CounterOpts{
		Name: "psp_protocol_violations_total",
		Help: "Mensagens do SPI que contradizem o estado local (devem ser sempre zero).",
	}))

	return m
}

// CountPayment conta uma criação ou transição de pagamento de saída.
func (m *Metrics) CountPayment(status contracts.PaymentStatus, reason contracts.RejectReason) {
	m.Payments.WithLabelValues(m.ispb, string(status), string(reason)).Inc()
}

// ObserveE2E registra a latência fim a fim de um pagamento recebido.
func (m *Metrics) ObserveE2E(payerISPB string, seconds float64) {
	m.E2ELatency.WithLabelValues(payerISPB, m.ispb).Observe(max(seconds, 0))
}
