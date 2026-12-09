package psp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/resilience"
)

// scoreRequest é um pedido de score qualquer, válido para o antifraude.
var scoreRequest = contracts.ScoreRequest{
	EndToEndID: "E000000012026010112000ABCDEFGHIJK", PayerISPB: "00000001", PayerAccount: "000001",
	PayerID: "cliente-a-001", PayeeISPB: "00000002", PayeeAccount: "000007", AmountCents: 1_000,
}

// afConfig devolve uma configuração com tempos curtos para os testes.
func afConfig(url string) Config {
	cfg := testConfig()
	cfg.AntifraudeURL = url
	cfg.AntifraudeTimeout = time.Second
	cfg.AntifraudeHedgeDelay = 30 * time.Millisecond
	cfg.Breaker = resilience.DefaultBreakerConfig()
	cfg.Breaker.ConsecutiveFailures = 3
	cfg.Breaker.OpenTimeout = time.Hour // nenhum teste depende do tempo para fechar
	return cfg
}

func newAF(t *testing.T, cfg Config) (*AntifraudeClient, *Metrics) {
	t.Helper()
	metrics := NewMetrics(prometheus.NewRegistry(), cfg.ISPB)
	return NewAntifraudeClient(cfg, http.DefaultClient, metrics, nil), metrics
}

func writeScore(w http.ResponseWriter, req contracts.ScoreRequest) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(contracts.ScoreResponse{
		EndToEndID: req.EndToEndID, Score: 12, Decision: contracts.FraudApprove, ModelVersion: "v1",
	})
}

func TestAntifraudeClientSuccess(t *testing.T) {
	var got contracts.ScoreRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/score", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		writeScore(w, got)
	}))
	defer srv.Close()
	af, metrics := newAF(t, afConfig(srv.URL+"/")) // a barra final é tolerada

	resp, err := af.Score(context.Background(), scoreRequest)

	require.NoError(t, err)
	assert.Equal(t, scoreRequest, got)
	assert.Equal(t, 12, resp.Score)
	assert.Equal(t, contracts.FraudApprove, resp.Decision)
	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.AntifraudeCalls.WithLabelValues(ResultOK)))
	assert.Equal(t, float64(0), testutil.ToFloat64(metrics.AntifraudeHedges), "resposta rápida não dispara hedge")
}

// O hedging dispara quando o servidor demora mais que o delay: a segunda
// tentativa responde rápido e vence, sem esperar a primeira.
func TestAntifraudeClientHedgesWhenServerIsSlow(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req contracts.ScoreRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if hits.Add(1) == 1 {
			// A primeira tentativa fica pendurada até ser cancelada pelo hedging.
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
			return
		}
		writeScore(w, req)
	}))
	defer srv.Close()
	af, metrics := newAF(t, afConfig(srv.URL))

	start := time.Now()
	resp, err := af.Score(context.Background(), scoreRequest)

	require.NoError(t, err)
	assert.Equal(t, 12, resp.Score)
	assert.Less(t, time.Since(start), 900*time.Millisecond, "não esperou o timeout da primeira tentativa")
	assert.Equal(t, int32(2), hits.Load(), "duas tentativas chegaram ao servidor")
	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.AntifraudeHedges))
	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.AntifraudeCalls.WithLabelValues(ResultOK)))
}

func TestAntifraudeClientDoesNotHedgeWhenServerIsFast(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var req contracts.ScoreRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		writeScore(w, req)
	}))
	defer srv.Close()
	af, metrics := newAF(t, afConfig(srv.URL))

	for range 5 {
		_, err := af.Score(context.Background(), scoreRequest)
		require.NoError(t, err)
	}

	assert.Equal(t, int32(5), hits.Load())
	assert.Equal(t, float64(0), testutil.ToFloat64(metrics.AntifraudeHedges))
}

// Cada tentativa tem o seu timeout: um servidor mudo vira erro, não trava o pagamento.
func TestAntifraudeClientTimeoutIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Lê o corpo primeiro: só assim o servidor passa a vigiar a conexão e
		// cancela r.Context() quando o cliente desiste.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer srv.Close()
	cfg := afConfig(srv.URL)
	cfg.AntifraudeTimeout = 50 * time.Millisecond
	af, metrics := newAF(t, cfg)

	start := time.Now()
	_, err := af.Score(context.Background(), scoreRequest)

	require.Error(t, err)
	assert.Less(t, time.Since(start), time.Second)
	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.AntifraudeCalls.WithLabelValues(ResultError)))
}

// Com o servidor devolvendo 5xx, o circuito abre depois de N falhas seguidas e
// as chamadas seguintes nem chegam ao servidor.
func TestAntifraudeClientCircuitOpensOnServerErrors(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	af, metrics := newAF(t, afConfig(srv.URL))

	for i := range 3 {
		_, err := af.Score(context.Background(), scoreRequest)
		require.Error(t, err, "chamada %d", i)
		assert.NotErrorIs(t, err, resilience.ErrCircuitOpen)
	}
	hitsWhenOpened := hits.Load()
	assert.Equal(t, resilience.StateOpen, af.BreakerState())
	assert.Equal(t, float64(2), testutil.ToFloat64(metrics.BreakerState.WithLabelValues(BreakerName)), "gauge: 2 = aberto")

	for range 10 {
		_, err := af.Score(context.Background(), scoreRequest)
		require.ErrorIs(t, err, resilience.ErrCircuitOpen)
	}

	assert.Equal(t, hitsWhenOpened, hits.Load(), "circuito aberto não toca no servidor")
	assert.Equal(t, float64(3), testutil.ToFloat64(metrics.AntifraudeCalls.WithLabelValues(ResultError)))
	assert.Equal(t, float64(10), testutil.ToFloat64(metrics.AntifraudeCalls.WithLabelValues(ResultCircuitOpen)))
}

// O caso do enunciado: servidor fora do ar (conexão recusada).
func TestAntifraudeClientCircuitOpensWhenServerIsDown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // a porta agora recusa conexões
	af, metrics := newAF(t, afConfig(url))

	for range 3 {
		_, err := af.Score(context.Background(), scoreRequest)
		require.Error(t, err)
	}
	_, err := af.Score(context.Background(), scoreRequest)

	require.ErrorIs(t, err, resilience.ErrCircuitOpen)
	assert.Equal(t, resilience.StateOpen, af.BreakerState())
	assert.Equal(t, float64(1), testutil.ToFloat64(metrics.AntifraudeCalls.WithLabelValues(ResultCircuitOpen)))
	assert.Greater(t, testutil.ToFloat64(metrics.AntifraudeHedges), float64(0),
		"falha rápida dispara a segunda tentativa sem esperar o delay")
}

// Ciclo completo: aberto -> meio-aberto -> fechado quando o servidor volta.
func TestAntifraudeClientCircuitRecovers(t *testing.T) {
	var healthy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req contracts.ScoreRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeScore(w, req)
	}))
	defer srv.Close()
	cfg := afConfig(srv.URL)
	cfg.Breaker.OpenTimeout = 100 * time.Millisecond
	af, metrics := newAF(t, cfg)

	for range 3 {
		_, _ = af.Score(context.Background(), scoreRequest)
	}
	require.Equal(t, resilience.StateOpen, af.BreakerState())

	healthy.Store(true)
	time.Sleep(150 * time.Millisecond) // passa o OpenTimeout: meio-aberto
	for range cfg.Breaker.HalfOpenMaxCalls {
		_, err := af.Score(context.Background(), scoreRequest)
		require.NoError(t, err)
	}

	assert.Equal(t, resilience.StateClosed, af.BreakerState())
	assert.Equal(t, float64(0), testutil.ToFloat64(metrics.BreakerState.WithLabelValues(BreakerName)))
}

func TestAntifraudeClientNon200IsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	af, _ := newAF(t, afConfig(srv.URL))

	_, err := af.Score(context.Background(), scoreRequest)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected status 400")
}

func TestNewMetricsStartsBreakerGaugeAtZero(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg, "00000001")

	assert.Equal(t, float64(0), testutil.ToFloat64(m.BreakerState.WithLabelValues(BreakerName)))
	// Todas as séries de resultado existem desde o início.
	count, err := testutil.GatherAndCount(reg, "psp_antifraude_calls_total")
	require.NoError(t, err)
	assert.Equal(t, 5, count)
}
