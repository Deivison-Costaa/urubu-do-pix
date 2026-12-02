package auditor

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

const (
	// MaxWait é o maior wait aceito por GET /v1/report; valores maiores são
	// reduzidos a ele.
	MaxWait = 5 * time.Minute

	// cycleTimeout limita uma verificação periódica.
	cycleTimeout = time.Minute

	// writeSlack é a folga, além de wait, para o servidor terminar de escrever a
	// resposta (o WriteTimeout padrão do servidor, de 2 min, não comporta um
	// wait de vários minutos).
	writeSlack = 2 * time.Minute
)

// Server é o modo servidor do auditor: verificação periódica com métricas e a
// rota GET /v1/report.
type Server struct {
	checker  *Checker
	logger   *slog.Logger
	interval time.Duration
	m        metrics
}

type metrics struct {
	invariantOK *prometheus.GaugeVec
	lastRun     prometheus.Gauge
	quiescent   prometheus.Gauge
	runErrors   prometheus.Counter
}

// NewServer cria o servidor e registra suas métricas em reg (que pode ser nil).
func NewServer(checker *Checker, reg prometheus.Registerer, logger *slog.Logger, interval time.Duration) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	if interval <= 0 {
		interval = DefaultInterval
	}
	return &Server{
		checker:  checker,
		logger:   logger,
		interval: interval,
		m: metrics{
			invariantOK: platform.RegisterOrReuse(reg, prometheus.NewGaugeVec(prometheus.GaugeOpts{
				Name: "auditor_invariant_ok",
				Help: "1 if the invariant held in the last cycle that evaluated it, 0 if it was violated.",
			}, []string{"invariant"})),
			lastRun: platform.RegisterOrReuse(reg, prometheus.NewGauge(prometheus.GaugeOpts{
				Name: "auditor_last_run_timestamp_seconds",
				Help: "Unix time of the last audit cycle that completed.",
			})),
			quiescent: platform.RegisterOrReuse(reg, prometheus.NewGauge(prometheus.GaugeOpts{
				Name: "auditor_quiescent",
				Help: "1 if the system was quiescent in the last audit cycle, 0 otherwise.",
			})),
			runErrors: platform.RegisterOrReuse(reg, prometheus.NewCounter(prometheus.CounterOpts{
				Name: "auditor_run_errors_total",
				Help: "Audit cycles that failed because a source did not answer.",
			})),
		},
	}
}

// Handler devolve as rotas do auditor. peers é o middleware de autorização
// por CN (app.RequirePeers("tester")); pode ser nil.
func (s *Server) Handler(peers func(http.Handler) http.Handler) http.Handler {
	report := http.Handler(http.HandlerFunc(s.handleReport))
	if peers != nil {
		report = peers(report)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /v1/report", report)
	return mux
}

// handleReport serve GET /v1/report?wait=60s: 200 sempre que o auditor
// conseguiu ler as fontes (o veredito está em "ok"), 503 se alguma não
// respondeu.
func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	wait, err := parseWait(r.URL.Query().Get("wait"))
	if err != nil {
		platform.WriteError(w, http.StatusBadRequest, string(contracts.ReasonInvalidRequest), err.Error())
		return
	}
	wait = min(wait, MaxWait)

	// A requisição pode ficar parada por minutos esperando a quiescência.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + writeSlack))

	rep, err := s.checker.Check(r.Context(), wait)
	if err != nil {
		if r.Context().Err() != nil {
			return // o cliente desistiu
		}
		platform.LoggerFrom(r.Context()).WarnContext(r.Context(), "report failed", "error", err.Error())
		platform.WriteError(w, http.StatusServiceUnavailable, contracts.CodeUnavailable, err.Error())
		return
	}
	platform.WriteJSON(w, http.StatusOK, rep)
}

// parseWait lê o parâmetro wait; vazio significa "não esperar".
func parseWait(raw string) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid wait %q: want a duration like 60s", raw)
	}
	if d < 0 {
		return 0, fmt.Errorf("invalid wait %q: must not be negative", raw)
	}
	return d, nil
}

// Run executa a verificação periódica até ctx terminar: uma imediatamente e as
// demais a cada intervalo.
func (s *Server) Run(ctx context.Context) {
	s.RunOnce(ctx)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.RunOnce(ctx)
		}
	}
}

// RunOnce faz uma verificação sem espera e publica as métricas dela.
func (s *Server) RunOnce(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, cycleTimeout)
	defer cancel()

	rep, err := s.checker.Check(ctx, 0)
	if err != nil {
		if parent.Err() != nil {
			return // encerramento do serviço, não é falha de fonte
		}
		// As métricas anteriores ficam como estão: sem dados novos o auditor não
		// tem o que afirmar, e auditor_last_run_timestamp_seconds envelhece.
		s.m.runErrors.Inc()
		s.logger.Warn("audit cycle failed", "error", err.Error())
		return
	}
	s.publish(rep)
}

// publish atualiza as métricas com o relatório. Só as invariantes avaliadas no
// ciclo são escritas: as de quiescência ausentes (sistema em movimento) não
// zeram o valor da última vez em que foram avaliadas.
func (s *Server) publish(rep contracts.AuditReport) {
	for _, inv := range rep.Invariants {
		v := 0.0
		if inv.OK {
			v = 1
		}
		s.m.invariantOK.WithLabelValues(inv.Name).Set(v)
		if !inv.OK {
			s.logger.Error("invariant violated", "invariant", inv.Name, "detail", inv.Detail)
		}
	}
	q := 0.0
	if rep.Quiescent {
		q = 1
	}
	s.m.quiescent.Set(q)
	s.m.lastRun.Set(float64(rep.TakenAt.UnixNano()) / 1e9)
}
