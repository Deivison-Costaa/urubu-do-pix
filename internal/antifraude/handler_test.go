package antifraude

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// noPeers é o RequirePeers com TLS desligado: não faz nada, como nos testes do serviço.
func noPeers(allowed ...string) func(http.Handler) http.Handler {
	return platform.RequirePeers(false, allowed...)
}

// strictPeers é o RequirePeers com TLS ligado: sem certificado de cliente, ninguém passa.
func strictPeers(allowed ...string) func(http.Handler) http.Handler {
	return platform.RequirePeers(true, allowed...)
}

func v1Config() Config {
	return Config{ModelVersion: ModelV1, RejectScore: 80}
}

func validReq() contracts.ScoreRequest {
	return contracts.ScoreRequest{
		EndToEndID:   "E2E-HANDLER-0001",
		PayerISPB:    "00000001",
		PayerAccount: "ACC-1",
		PayerID:      "user-1",
		PayeeISPB:    "00000002",
		PayeeAccount: "ACC-2",
		AmountCents:  1_000,
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}

// do executa a requisição direto no handler, sem socket.
func do(ctx context.Context, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestScoreReturns200WithCorrectBody(t *testing.T) {
	h := NewHandler(v1Config(), nil, noPeers)
	req := validReq()

	rec := do(context.Background(), h, http.MethodPost, "/v1/score", mustJSON(t, req))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var got contracts.ScoreResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	wantScore, wantReasons := Score(req, ModelV1)
	assert.Equal(t, req.EndToEndID, got.EndToEndID)
	assert.Equal(t, wantScore, got.Score)
	assert.ElementsMatch(t, wantReasons, got.Reasons)
	assert.Equal(t, contracts.FraudApprove, got.Decision) // R$ 10 fica bem abaixo de 80
	assert.Equal(t, ModelV1, got.ModelVersion)
}

func TestUrubuAmountIsRejectedWith99(t *testing.T) {
	h := NewHandler(v1Config(), nil, noPeers)
	req := validReq()
	req.AmountCents = 66_666

	rec := do(context.Background(), h, http.MethodPost, "/v1/score", mustJSON(t, req))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var got contracts.ScoreResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, 99, got.Score)
	assert.Equal(t, contracts.FraudReject, got.Decision)
	assert.Equal(t, []string{"urubu_amount"}, got.Reasons)
}

func TestDecisionUsesRejectScoreThreshold(t *testing.T) {
	// Com limite 0 tudo é REJECT: prova que a decisão segue FRAUD_REJECT_SCORE.
	h := NewHandler(Config{ModelVersion: ModelV1, RejectScore: 0}, nil, noPeers)

	rec := do(context.Background(), h, http.MethodPost, "/v1/score", mustJSON(t, validReq()))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var got contracts.ScoreResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, contracts.FraudReject, got.Decision)
}

func TestScoreReturns400ForInvalidBody(t *testing.T) {
	h := NewHandler(v1Config(), nil, noPeers)

	zero := validReq()
	zero.AmountCents = 0
	negative := validReq()
	negative.AmountCents = -10
	noID := validReq()
	noID.EndToEndID = ""

	cases := map[string]string{
		"json malformado":    `{"end_to_end_id":`,
		"corpo vazio":        ``,
		"campo desconhecido": `{"end_to_end_id":"E2E-1","amount_cents":10,"valor":5}`,
		"valor zero":         mustJSON(t, zero),
		"valor negativo":     mustJSON(t, negative),
		"sem end_to_end_id":  mustJSON(t, noID),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			rec := do(context.Background(), h, http.MethodPost, "/v1/score", body)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

			var e contracts.ErrorBody
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &e))
			assert.Equal(t, "INVALID_REQUEST", e.Error.Code)
		})
	}
}

func TestErrorRateOneAlwaysReturns500(t *testing.T) {
	cfg := v1Config()
	cfg.ErrorRate = 1
	h := NewHandler(cfg, nil, noPeers)

	for range 20 {
		rec := do(context.Background(), h, http.MethodPost, "/v1/score", mustJSON(t, validReq()))
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())

		var e contracts.ErrorBody
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &e))
		assert.Equal(t, contracts.CodeInternal, e.Error.Code)
	}
}

func TestLatencyIsInjected(t *testing.T) {
	cfg := v1Config()
	cfg.Latency = 50 * time.Millisecond
	h := NewHandler(cfg, nil, noPeers)

	start := time.Now()
	rec := do(context.Background(), h, http.MethodPost, "/v1/score", mustJSON(t, validReq()))
	elapsed := time.Since(start)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.GreaterOrEqual(t, elapsed, 50*time.Millisecond)
}

func TestLatencyRespectsRequestCancellation(t *testing.T) {
	cfg := v1Config()
	cfg.Latency = 10 * time.Second
	h := NewHandler(cfg, nil, noPeers)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(50*time.Millisecond, cancel)

	start := time.Now()
	rec := do(ctx, h, http.MethodPost, "/v1/score", mustJSON(t, validReq()))
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 2*time.Second, "a requisição cancelada não pode esperar a latência inteira")
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestScoresCounterByDecisionAndVersion(t *testing.T) {
	reg := prometheus.NewRegistry()
	h := NewHandler(v1Config(), reg, noPeers)

	do(context.Background(), h, http.MethodPost, "/v1/score", mustJSON(t, validReq())) // APPROVE
	urubu := validReq()
	urubu.AmountCents = 66_666
	do(context.Background(), h, http.MethodPost, "/v1/score", mustJSON(t, urubu)) // REJECT

	mfs, err := reg.Gather()
	require.NoError(t, err)
	got := map[string]float64{}
	for _, mf := range mfs {
		if mf.GetName() != "antifraude_scores_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			got[labels["decision"]+"/"+labels["model_version"]] = m.GetCounter().GetValue()
		}
	}
	assert.Equal(t, map[string]float64{"APPROVE/v1": 1, "REJECT/v1": 1}, got)
}

func TestInfoReturnsVersionAndRejectScore(t *testing.T) {
	h := NewHandler(Config{ModelVersion: ModelV2, RejectScore: 80}, nil, noPeers)

	rec := do(context.Background(), h, http.MethodGet, "/v1/info", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"model_version":"v2","reject_score":80}`, rec.Body.String())
}

func TestScoreRequiresPeersButInfoDoesNot(t *testing.T) {
	h := NewHandler(v1Config(), nil, strictPeers)

	// Sem certificado de cliente (TLS ligado), o score é recusado...
	rec := do(context.Background(), h, http.MethodPost, "/v1/score", mustJSON(t, validReq()))
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// ...mas o info é público entre peers.
	rec = do(context.Background(), h, http.MethodGet, "/v1/info", "")
	assert.Equal(t, http.StatusOK, rec.Code)
}
