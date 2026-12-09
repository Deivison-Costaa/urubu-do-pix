package psp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/resilience"
)

// FraudScorer pede ao antifraude o score de risco de um pagamento. É a
// interface pequena que o serviço usa (e que os testes trocam por um falso).
// Qualquer erro significa "não consegui uma resposta": quem chama decide o
// fallback (ver Service.checkFraud).
type FraudScorer interface {
	Score(ctx context.Context, req contracts.ScoreRequest) (contracts.ScoreResponse, error)
}

// AntifraudeClient chama o antifraude protegido por dois padrões de
// resiliência, um dentro do outro:
//
//	circuit breaker (por fora)   corta as chamadas quando o antifraude está
//	                             fora do ar, para falhar rápido em vez de gastar
//	                             300ms de timeout em cada pagamento;
//	hedging (por dentro)         se a primeira tentativa demora mais que
//	                             HedgeDelay, dispara uma segunda em paralelo e
//	                             usa a que responder primeiro, cortando a
//	                             latência de cauda.
//
// O hedging manda a MESMA requisição duas vezes; isso é seguro porque o
// POST /v1/score é idempotente (mesma entrada, mesma resposta).
type AntifraudeClient struct {
	url        string
	client     *http.Client
	timeout    time.Duration
	hedgeDelay time.Duration
	breaker    *resilience.CircuitBreaker
	metrics    *Metrics
}

// NewAntifraudeClient cria o cliente. client deve ser o cliente mTLS
// (app.HTTPClient com o ServerName do antifraude). O circuit breaker nasce da
// cfg.Breaker, com o gauge circuit_breaker_state atualizado a cada mudança.
func NewAntifraudeClient(cfg Config, client *http.Client, metrics *Metrics, logger *slog.Logger) *AntifraudeClient {
	if logger == nil {
		logger = slog.Default()
	}
	bcfg := cfg.Breaker
	bcfg.OnStateChange = func(name string, from, to resilience.State) {
		metrics.BreakerState.WithLabelValues(name).Set(float64(to))
		logger.Warn("circuit breaker state changed", "name", name, "from", from.String(), "to", to.String())
	}
	return &AntifraudeClient{
		url:        strings.TrimRight(cfg.AntifraudeURL, "/") + "/v1/score",
		client:     client,
		timeout:    cfg.AntifraudeTimeout,
		hedgeDelay: cfg.AntifraudeHedgeDelay,
		breaker:    resilience.NewCircuitBreaker(BreakerName, bcfg),
		metrics:    metrics,
	}
}

var _ FraudScorer = (*AntifraudeClient)(nil)

// BreakerState devolve o estado atual do circuit breaker.
func (c *AntifraudeClient) BreakerState() resilience.State { return c.breaker.State() }

// Score consulta o antifraude. Devolve resilience.ErrCircuitOpen, sem chamar a
// rede, quando o circuito está aberto.
func (c *AntifraudeClient) Score(ctx context.Context, req contracts.ScoreRequest) (contracts.ScoreResponse, error) {
	var resp contracts.ScoreResponse
	err := c.breaker.Execute(ctx, func(ctx context.Context) error {
		var err error
		resp, err = resilience.Hedge(ctx, resilience.HedgeConfig{
			Delay:       c.hedgeDelay,
			MaxAttempts: 2,
			OnHedge:     func() { c.metrics.AntifraudeHedges.Inc() },
		}, func(ctx context.Context) (contracts.ScoreResponse, error) {
			return c.attempt(ctx, req)
		})
		return err
	})

	switch {
	case err == nil:
		c.metrics.AntifraudeCalls.WithLabelValues(ResultOK).Inc()
	case errors.Is(err, resilience.ErrCircuitOpen):
		c.metrics.AntifraudeCalls.WithLabelValues(ResultCircuitOpen).Inc()
	default:
		c.metrics.AntifraudeCalls.WithLabelValues(ResultError).Inc()
	}
	if err != nil {
		return contracts.ScoreResponse{}, err
	}
	return resp, nil
}

// attempt é UMA tentativa HTTP, com o timeout próprio ANTIFRAUDE_TIMEOUT.
// Erro de rede, timeout e qualquer status que não seja 200 contam como erro
// (um 5xx é a dependência doente; outro status significa que não temos um
// score utilizável).
func (c *AntifraudeClient) attempt(ctx context.Context, req contracts.ScoreRequest) (contracts.ScoreResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	body, err := json.Marshal(req)
	if err != nil {
		return contracts.ScoreResponse{}, fmt.Errorf("marshal score request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body)) //nolint:gosec // G704: URL fixa da configuração (ANTIFRAUDE_URL)
	if err != nil {
		return contracts.ScoreResponse{}, fmt.Errorf("build score request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(httpReq) //nolint:gosec,bodyclose // G704: URL fixa da configuração; corpo fechado por drainAndClose
	if err != nil {
		return contracts.ScoreResponse{}, fmt.Errorf("antifraude request: %w", err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return contracts.ScoreResponse{}, fmt.Errorf("antifraude request: unexpected status %d", resp.StatusCode)
	}
	var out contracts.ScoreResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&out); err != nil {
		return contracts.ScoreResponse{}, fmt.Errorf("decode antifraude response: %w", err)
	}
	return out, nil
}
