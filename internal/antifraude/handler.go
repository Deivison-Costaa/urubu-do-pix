// Package antifraude implementa o serviço de antifraude do Urubu do Pix: dá um
// score de risco a cada pagamento de forma determinística e tem botões para
// injetar latência e erros nos testes de caos e no canary.
package antifraude

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Info é o corpo de GET /v1/info.
type Info struct {
	ModelVersion string `json:"model_version"`
	RejectScore  int    `json:"reject_score"`
}

// handler atende as rotas do antifraude.
type handler struct {
	cfg    Config
	scores *prometheus.CounterVec
}

// NewHandler monta as rotas do antifraude. requirePeers restringe quem pode chamar
// POST /v1/score (em produção, app.RequirePeers); GET /v1/info é aberto a qualquer
// peer. reg recebe a métrica antifraude_scores_total e pode ser nil (testes).
func NewHandler(cfg Config, reg prometheus.Registerer, requirePeers func(allowed ...string) func(http.Handler) http.Handler) http.Handler {
	h := &handler{
		cfg: cfg,
		scores: platform.RegisterOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "antifraude_scores_total",
			Help: "Scores calculados pelo antifraude, por decisão e versão do modelo.",
		}, []string{"decision", "model_version"})),
	}
	// As duas séries nascem zeradas, para o painel do canary mostrar as duas
	// decisões antes do primeiro pagamento.
	for _, d := range []contracts.FraudDecision{contracts.FraudApprove, contracts.FraudReject} {
		h.scores.WithLabelValues(string(d), cfg.ModelVersion)
	}

	mux := http.NewServeMux()
	mux.Handle("POST /v1/score", requirePeers("psp-*", "tester")(http.HandlerFunc(h.score)))
	mux.HandleFunc("GET /v1/info", h.info)
	return mux
}

func (h *handler) score(w http.ResponseWriter, r *http.Request) {
	var req contracts.ScoreRequest
	if err := platform.DecodeJSON(r, &req); err != nil {
		platform.WriteError(w, http.StatusBadRequest, string(contracts.ReasonInvalidRequest), err.Error())
		return
	}
	if err := validate(req); err != nil {
		platform.WriteError(w, http.StatusBadRequest, string(contracts.ReasonInvalidRequest), err.Error())
		return
	}

	// Os botões de caos vêm depois da validação: uma requisição inválida sempre
	// recebe 400, mesmo com a injeção ligada.
	if !h.delay(r.Context()) {
		platform.WriteError(w, http.StatusServiceUnavailable, contracts.CodeUnavailable, "request cancelled during injected latency")
		return
	}
	// Única parte não determinística do serviço, de propósito: simula falhas.
	if rand.Float64() < h.cfg.ErrorRate {
		platform.WriteError(w, http.StatusInternalServerError, contracts.CodeInternal, "injected error")
		return
	}

	score, reasons := Score(req, h.cfg.ModelVersion)
	decision := contracts.FraudApprove
	if score >= h.cfg.RejectScore {
		decision = contracts.FraudReject
	}
	h.scores.WithLabelValues(string(decision), h.cfg.ModelVersion).Inc()

	platform.WriteJSON(w, http.StatusOK, contracts.ScoreResponse{
		EndToEndID:   req.EndToEndID,
		Score:        score,
		Decision:     decision,
		Reasons:      reasons,
		ModelVersion: h.cfg.ModelVersion,
	})
}

func (h *handler) info(w http.ResponseWriter, _ *http.Request) {
	platform.WriteJSON(w, http.StatusOK, Info{ModelVersion: h.cfg.ModelVersion, RejectScore: h.cfg.RejectScore})
}

// delay espera o atraso injetado e respeita o cancelamento da requisição. Devolve
// false se o cliente desistiu antes do fim da espera.
func (h *handler) delay(ctx context.Context) bool {
	if h.cfg.Latency <= 0 {
		return true
	}
	t := time.NewTimer(h.cfg.Latency)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// validate devolve erro para uma requisição de score sem os campos mínimos.
func validate(req contracts.ScoreRequest) error {
	if req.EndToEndID == "" {
		return errors.New("end_to_end_id is required")
	}
	if req.AmountCents <= 0 {
		return errors.New("amount_cents must be positive")
	}
	return nil
}
