package spi

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Metrics são as métricas do SPI (nomes estáveis, seção 10 dos contratos).
type Metrics struct {
	// transfers: spi_transfers_total{status,reason}. Conta a criação da
	// transferência em AWAITING_ACCEPT (reason vazio) e cada transição final
	// (SETTLED, ou REJECTED com o motivo).
	transfers *prometheus.CounterVec
	// duplicates: spi_duplicate_orders_total. PaymentOrder cujo EndToEndID já
	// existia (reenvio do PSP): ignorada sem mover dinheiro.
	duplicates prometheus.Counter
	// reserveBalance: spi_reserve_balance_cents{ispb}. É a soma dos shards.
	reserveBalance *prometheus.GaugeVec
	// holds: spi_reserve_holds_total{path}. HOLDs aprovados por caminho: "fast"
	// (um shard livre cobriu o valor), "wait" (todos os shards estavam travados e
	// o HOLD esperou o do hash; frequente sob muita concorrência) ou "slow"
	// (juntou vários shards). Um "slow" frequente indica reserva quase esgotada
	// ou espalhada demais.
	holds *prometheus.CounterVec
}

// NewMetrics cria as métricas e as registra em reg (reaproveitando coletores
// já registrados). Com reg nil elas funcionam mas não são expostas.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		transfers: platform.RegisterOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spi_transfers_total",
			Help: "Transferências do SPI por status (criação em AWAITING_ACCEPT e transições finais) e motivo.",
		}, []string{"status", "reason"})),
		duplicates: platform.RegisterOrReuse(reg, prometheus.NewCounter(prometheus.CounterOpts{
			Name: "spi_duplicate_orders_total",
			Help: "PaymentOrder repetidas (mesmo EndToEndID), ignoradas sem mover dinheiro.",
		})),
		reserveBalance: platform.RegisterOrReuse(reg, prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "spi_reserve_balance_cents",
			Help: "Saldo da conta de reserva de cada participante, em centavos.",
		}, []string{"ispb"})),
		holds: platform.RegisterOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spi_reserve_holds_total",
			Help: "HOLDs aprovados por caminho: fast (um shard) ou slow (vários shards da reserva).",
		}, []string{"path"})),
	}
	// Cria já em zero as séries conhecidas, para o rate() do Grafana não ter
	// buracos antes do primeiro evento.
	m.transfers.WithLabelValues(string(contracts.TransferAwaitingAccept), "")
	m.transfers.WithLabelValues(string(contracts.TransferSettled), "")
	m.holds.WithLabelValues(string(holdFast))
	m.holds.WithLabelValues(string(holdSlow))
	m.holds.WithLabelValues(string(holdWait))
	for _, reason := range []contracts.RejectReason{
		contracts.ReasonInsufficientReserve, contracts.ReasonUnknownParticipant, contracts.ReasonInvalidOrder,
		contracts.ReasonAccountNotFound, contracts.ReasonTimeout,
	} {
		m.transfers.WithLabelValues(string(contracts.TransferRejected), string(reason))
	}
	return m
}

// transition registra uma criação ou transição de transferência.
func (m *Metrics) transition(status contracts.TransferStatus, reason contracts.RejectReason) {
	m.transfers.WithLabelValues(string(status), string(reason)).Inc()
}

// effects acumula os efeitos de métrica de uma transação. Eles só são
// aplicados depois do COMMIT: a transação pode ser refeita pelo db.WithTx
// (deadlock, falha de serialização) ou desfeita, e a métrica não pode contar
// o que não aconteceu.
type effects struct {
	transitions []transitionEvent
	duplicates  int
	holds       []holdPath
}

type transitionEvent struct {
	status contracts.TransferStatus
	reason contracts.RejectReason
}

func (e *effects) transition(status contracts.TransferStatus, reason contracts.RejectReason) {
	e.transitions = append(e.transitions, transitionEvent{status, reason})
}

func (e *effects) hold(path holdPath) { e.holds = append(e.holds, path) }

func (e *effects) apply(m *Metrics) {
	for _, t := range e.transitions {
		m.transition(t.status, t.reason)
	}
	for _, p := range e.holds {
		m.holds.WithLabelValues(string(p)).Inc()
	}
	m.duplicates.Add(float64(e.duplicates))
}
