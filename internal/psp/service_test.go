package psp

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/resilience"
)

const (
	payerOwner  = "cliente-a-001"
	otherOwner  = "cliente-a-002"
	externalKey = "bob@banco-b.pix"
)

// harness monta a API do PSP com Store, DICT e antifraude falsos.
type harness struct {
	t       *testing.T
	cfg     Config
	store   *fakeStore
	dict    *fakeDict
	fraud   *fakeFraud
	metrics *Metrics
	handler http.Handler
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg := testConfig()
	store := newFakeStore(
		Account{ID: "000001", OwnerID: payerOwner, OwnerName: "Cliente A 001", BalanceCents: 1_000_000},
		Account{ID: "000002", OwnerID: otherOwner, OwnerName: "Cliente A 002", BalanceCents: 1_000_000},
	)
	dict := &fakeDict{entries: map[string]contracts.KeyEntry{
		externalKey:               {Key: externalKey, KeyType: contracts.KeyEmail, ISPB: "00000002", Account: "000007", OwnerName: "Cliente B 007"},
		"cliente-a-002@urubu.pix": {Key: "cliente-a-002@urubu.pix", KeyType: contracts.KeyEmail, ISPB: "00000001", Account: "000002", OwnerName: "Cliente A 002"},
		"cliente-a-001@urubu.pix": {Key: "cliente-a-001@urubu.pix", KeyType: contracts.KeyEmail, ISPB: "00000001", Account: "000001", OwnerName: "Cliente A 001"},
		"ghost@urubu.pix":         {Key: "ghost@urubu.pix", KeyType: contracts.KeyEmail, ISPB: "00000001", Account: "000999", OwnerName: "Fantasma"},
	}}
	fraud := &fakeFraud{resp: approve(10)}
	metrics := NewMetrics(prometheus.NewRegistry(), cfg.ISPB)
	svc := NewService(cfg, store, dict, fraud, metrics)
	return &harness{
		t: t, cfg: cfg, store: store, dict: dict, fraud: fraud, metrics: metrics,
		handler: NewHandler(cfg, svc, store, nil, nil),
	}
}

func (h *harness) do(method, path, user, idem string, body any) *httptest.ResponseRecorder {
	h.t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case string:
		rd = bytes.NewReader([]byte(b))
	default:
		raw, err := json.Marshal(b)
		require.NoError(h.t, err)
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	if user != "" {
		req.Header.Set(contracts.HeaderUser, user)
	}
	if idem != "" {
		req.Header.Set(contracts.HeaderIdempotencyKey, idem)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *harness) pay(user, idem, key string, amount int64) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.do(http.MethodPost, "/v1/payments", user, idem, contracts.PaymentRequest{PixKey: key, AmountCents: amount, Description: "teste"})
}

func decodeView(t *testing.T, rec *httptest.ResponseRecorder) contracts.PaymentView {
	t.Helper()
	var v contracts.PaymentView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &v), rec.Body.String())
	return v
}

func decodeErr(t *testing.T, rec *httptest.ResponseRecorder) contracts.ErrorDetail {
	t.Helper()
	var e contracts.ErrorBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &e), rec.Body.String())
	return e.Error
}

func (h *harness) paymentsTotal(status contracts.PaymentStatus, reason contracts.RejectReason) float64 {
	return testutil.ToFloat64(h.metrics.Payments.WithLabelValues(h.cfg.ISPB, string(status), string(reason)))
}

func (h *harness) fraudCalls(result string) float64 {
	return testutil.ToFloat64(h.metrics.AntifraudeCalls.WithLabelValues(result))
}

// ---------------------------------------------------------------- caminho feliz

func TestCreatePaymentExternalSuccess(t *testing.T) {
	h := newHarness(t)

	rec := h.pay(payerOwner, "k1", externalKey, 12_345)

	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	v := decodeView(t, rec)
	assert.Equal(t, contracts.PaymentPending, v.Status)
	assert.True(t, contracts.IsEndToEndID(v.EndToEndID), v.EndToEndID)
	assert.False(t, v.Internal)
	assert.Equal(t, "00000001", v.PayerISPB)
	assert.Equal(t, "000001", v.PayerAccount)
	assert.Equal(t, "00000002", v.PayeeISPB)
	assert.Equal(t, "000007", v.PayeeAccount)
	assert.Equal(t, "Cliente B 007", v.PayeeName)
	assert.Equal(t, int64(12_345), v.AmountCents)
	require.NotNil(t, v.FraudScore)
	assert.Equal(t, 10, *v.FraudScore)
	assert.False(t, v.FraudFallback)

	assert.Equal(t, int64(1_000_000-12_345), h.store.balance(payerOwner), "valor debitado")
	assert.Equal(t, 1, h.store.orders, "ordem enfileirada para o SPI")

	// O DICT recebe o dono da conta como X-Payer-Id; o antifraude, o pedido completo.
	assert.Equal(t, []string{payerOwner}, h.dict.payers)
	assert.Equal(t, contracts.ScoreRequest{
		EndToEndID: v.EndToEndID, PayerISPB: "00000001", PayerAccount: "000001", PayerID: payerOwner,
		PayeeISPB: "00000002", PayeeAccount: "000007", AmountCents: 12_345,
	}, h.fraud.last)
	assert.Equal(t, float64(1), h.paymentsTotal(contracts.PaymentPending, ""))
}

func TestCreatePaymentInternalTransferAlsoCallsAntifraude(t *testing.T) {
	h := newHarness(t)

	rec := h.pay(payerOwner, "k1", "cliente-a-002@urubu.pix", 50_000)

	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	v := decodeView(t, rec)
	assert.Equal(t, contracts.PaymentCompleted, v.Status)
	assert.True(t, v.Internal)
	assert.NotNil(t, v.CompletedAt)
	assert.Equal(t, 1, h.fraud.callCount(), "transferência interna também passa pelo antifraude")
	assert.Equal(t, int64(950_000), h.store.balance(payerOwner))
	assert.Equal(t, int64(1_050_000), h.store.balance(otherOwner))
	assert.Equal(t, 0, h.store.orders, "transferência interna não passa pelo SPI")
	assert.Equal(t, float64(1), h.paymentsTotal(contracts.PaymentCompleted, ""))
}

func TestCreatePaymentToSelfIsRejected(t *testing.T) {
	h := newHarness(t)

	rec := h.pay(payerOwner, "k1", "cliente-a-001@urubu.pix", 100)

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	v := decodeView(t, rec)
	assert.Equal(t, contracts.PaymentRejected, v.Status)
	assert.Equal(t, contracts.ReasonInvalidRequest, v.Reason)
	assert.Equal(t, 0, h.fraud.callCount())
	assert.Equal(t, int64(1_000_000), h.store.balance(payerOwner))
}

func TestCreatePaymentInternalToMissingAccountIsRejected(t *testing.T) {
	h := newHarness(t)

	rec := h.pay(payerOwner, "k1", "ghost@urubu.pix", 100)

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Equal(t, contracts.ReasonAccountNotFound, decodeView(t, rec).Reason)
	assert.Equal(t, int64(1_000_000), h.store.balance(payerOwner))
}

// ---------------------------------------------------------------- DICT

func TestCreatePaymentKeyNotFound(t *testing.T) {
	h := newHarness(t)

	rec := h.pay(payerOwner, "k1", "ninguem@nada.pix", 1_000)

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	v := decodeView(t, rec)
	assert.Equal(t, contracts.PaymentRejected, v.Status)
	assert.Equal(t, contracts.ReasonKeyNotFound, v.Reason)
	assert.True(t, contracts.IsEndToEndID(v.EndToEndID))
	// O mesmo corpo também serve para quem lê como ErrorBody.
	assert.Equal(t, string(contracts.ReasonKeyNotFound), decodeErr(t, rec).Code)

	assert.Equal(t, 0, h.fraud.callCount(), "sem chave não há o que analisar")
	assert.Equal(t, int64(1_000_000), h.store.balance(payerOwner), "nada debitado")
	assert.Equal(t, 1, h.store.paymentCount(), "a recusa fica registrada")
	assert.Equal(t, float64(1), h.paymentsTotal(contracts.PaymentRejected, contracts.ReasonKeyNotFound))
}

func TestCreatePaymentDictRateLimitedPassesRetryAfterAndIsNotStored(t *testing.T) {
	h := newHarness(t)
	h.dict.err = &RateLimitedError{RetryAfter: "7"}

	rec := h.pay(payerOwner, "k1", externalKey, 1_000)

	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "7", rec.Header().Get("Retry-After"))
	assert.Equal(t, contracts.CodeRateLimited, decodeErr(t, rec).Code)
	assert.Equal(t, 0, h.store.paymentCount(), "429 não grava nada")
	assert.Equal(t, 0, h.fraud.callCount())
}

func TestCreatePaymentDictDownIsUnavailableAndNotStored(t *testing.T) {
	h := newHarness(t)
	h.dict.err = errors.New("connection refused")

	rec := h.pay(payerOwner, "k1", externalKey, 1_000)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, contracts.CodeUnavailable, decodeErr(t, rec).Code)
	assert.Equal(t, 0, h.store.paymentCount())
	assert.Equal(t, int64(1_000_000), h.store.balance(payerOwner))
}

// ---------------------------------------------------------------- antifraude

func TestCreatePaymentFraudRejects(t *testing.T) {
	h := newHarness(t)
	h.fraud.resp = contracts.ScoreResponse{Score: 99, Decision: contracts.FraudReject}

	rec := h.pay(payerOwner, "k1", externalKey, 66_666)

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	v := decodeView(t, rec)
	assert.Equal(t, contracts.ReasonFraudSuspected, v.Reason)
	require.NotNil(t, v.FraudScore)
	assert.Equal(t, 99, *v.FraudScore)
	assert.False(t, v.FraudFallback)
	assert.Equal(t, int64(1_000_000), h.store.balance(payerOwner), "nada debitado")
	assert.Equal(t, 0, h.store.orders)
	assert.Equal(t, float64(1), h.paymentsTotal(contracts.PaymentRejected, contracts.ReasonFraudSuspected))
}

func TestCreatePaymentAntifraudeDownFallback(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		amount     int64
		wantStatus int
		wantReason contracts.RejectReason
		wantResult string
	}{
		{"erro abaixo do limite aprova", errors.New("timeout"), 100_000, http.StatusAccepted, "", ResultFallbackApproved},
		{"circuito aberto abaixo do limite aprova", resilience.ErrCircuitOpen, 1, http.StatusAccepted, "", ResultFallbackApproved},
		{"erro acima do limite recusa", errors.New("timeout"), 100_001, http.StatusUnprocessableEntity, contracts.ReasonFraudUnavailable, ResultFallbackRejected},
		{"circuito aberto acima do limite recusa", resilience.ErrCircuitOpen, 500_000, http.StatusUnprocessableEntity, contracts.ReasonFraudUnavailable, ResultFallbackRejected},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.fraud.err = tc.err

			rec := h.pay(payerOwner, "k1", externalKey, tc.amount)

			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			v := decodeView(t, rec)
			assert.Equal(t, tc.wantReason, v.Reason)
			assert.Equal(t, float64(1), h.fraudCalls(tc.wantResult))
			if tc.wantStatus == http.StatusAccepted {
				assert.True(t, v.FraudFallback, "aprovado sem antifraude fica marcado")
				assert.Nil(t, v.FraudScore)
				assert.Equal(t, 1_000_000-tc.amount, h.store.balance(payerOwner))
			} else {
				assert.False(t, v.FraudFallback)
				assert.Equal(t, int64(1_000_000), h.store.balance(payerOwner), "recusado: nada debitado")
			}
		})
	}
}

func TestCreatePaymentUnexpectedFraudDecisionFallsBack(t *testing.T) {
	h := newHarness(t)
	h.fraud.resp = contracts.ScoreResponse{Decision: "MAYBE"}

	rec := h.pay(payerOwner, "k1", externalKey, 100)

	require.Equal(t, http.StatusAccepted, rec.Code)
	assert.True(t, decodeView(t, rec).FraudFallback)
}

// ---------------------------------------------------------------- saldo

func TestCreatePaymentInsufficientFunds(t *testing.T) {
	h := newHarness(t)

	rec := h.pay(payerOwner, "k1", externalKey, 1_000_001)

	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Equal(t, contracts.ReasonInsufficientFunds, decodeView(t, rec).Reason)
	assert.Equal(t, int64(1_000_000), h.store.balance(payerOwner))
	assert.Equal(t, 0, h.store.orders)
}

// ---------------------------------------------------------------- idempotência

func TestCreatePaymentIdempotentReplayDoesNothingElse(t *testing.T) {
	h := newHarness(t)

	first := h.pay(payerOwner, "same-key", externalKey, 10_000)
	require.Equal(t, http.StatusAccepted, first.Code)
	dictCalls, fraudCalls := h.dict.callCount(), h.fraud.callCount()

	second := h.pay(payerOwner, "same-key", externalKey, 10_000)

	require.Equal(t, http.StatusOK, second.Code)
	assert.Equal(t, decodeView(t, first).EndToEndID, decodeView(t, second).EndToEndID)
	assert.Equal(t, dictCalls, h.dict.callCount(), "repetição não consulta o DICT")
	assert.Equal(t, fraudCalls, h.fraud.callCount(), "repetição não consulta o antifraude")
	assert.Equal(t, int64(1_000_000-10_000), h.store.balance(payerOwner), "um único débito")
	assert.Equal(t, 1, h.store.orders)
	assert.Equal(t, 1, h.store.paymentCount())
	assert.Equal(t, float64(1), h.paymentsTotal(contracts.PaymentPending, ""), "não conta de novo")
}

func TestCreatePaymentIdempotentReplayOfRejectedReturnsSameRejection(t *testing.T) {
	h := newHarness(t)

	first := h.pay(payerOwner, "same-key", "ninguem@nada.pix", 100)
	require.Equal(t, http.StatusUnprocessableEntity, first.Code)

	second := h.pay(payerOwner, "same-key", "ninguem@nada.pix", 100)

	require.Equal(t, http.StatusOK, second.Code)
	v := decodeView(t, second)
	assert.Equal(t, contracts.PaymentRejected, v.Status)
	assert.Equal(t, decodeView(t, first).EndToEndID, v.EndToEndID)
	assert.Equal(t, 1, h.store.paymentCount())
}

func TestCreatePaymentSameKeyDifferentPayersAreIndependent(t *testing.T) {
	h := newHarness(t)

	a := h.pay(payerOwner, "shared", externalKey, 100)
	b := h.pay(otherOwner, "shared", externalKey, 100)

	require.Equal(t, http.StatusAccepted, a.Code)
	require.Equal(t, http.StatusAccepted, b.Code, "a unicidade é por (pagador, chave)")
	assert.NotEqual(t, decodeView(t, a).EndToEndID, decodeView(t, b).EndToEndID)
}

// ---------------------------------------------------------------- validações e autenticação

func TestCreatePaymentValidation(t *testing.T) {
	h := newHarness(t)
	long := strings.Repeat("x", maxPixKeyLen+1)

	tests := []struct {
		name string
		user string
		idem string
		body any
		want int
		code string
	}{
		{"sem X-User", "", "k", contracts.PaymentRequest{PixKey: externalKey, AmountCents: 1}, 401, contracts.CodeUnauthorized},
		{"sem Idempotency-Key", payerOwner, "", contracts.PaymentRequest{PixKey: externalKey, AmountCents: 1}, 400, "INVALID_REQUEST"},
		{"valor zero", payerOwner, "k", contracts.PaymentRequest{PixKey: externalKey, AmountCents: 0}, 400, "INVALID_REQUEST"},
		{"valor negativo", payerOwner, "k", contracts.PaymentRequest{PixKey: externalKey, AmountCents: -5}, 400, "INVALID_REQUEST"},
		{"chave vazia", payerOwner, "k", contracts.PaymentRequest{PixKey: "", AmountCents: 1}, 400, "INVALID_REQUEST"},
		{"chave só com espaços", payerOwner, "k", contracts.PaymentRequest{PixKey: "   ", AmountCents: 1}, 400, "INVALID_REQUEST"},
		{"chave enorme", payerOwner, "k", contracts.PaymentRequest{PixKey: long, AmountCents: 1}, 400, "INVALID_REQUEST"},
		{"corpo vazio", payerOwner, "k", nil, 400, "INVALID_REQUEST"},
		{"json inválido", payerOwner, "k", "{not json", 400, "INVALID_REQUEST"},
		{"campo desconhecido", payerOwner, "k", `{"pix_key":"a@b.c","amount_cents":1,"extra":true}`, 400, "INVALID_REQUEST"},
		{"usuário sem conta", "cliente-z-999", "k", contracts.PaymentRequest{PixKey: externalKey, AmountCents: 1}, 404, contracts.CodeNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := h.do(http.MethodPost, "/v1/payments", tc.user, tc.idem, tc.body)
			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			assert.Equal(t, tc.code, decodeErr(t, rec).Code)
		})
	}
	assert.Equal(t, 0, h.dict.callCount(), "pedido inválido nunca chega ao DICT")
	assert.Equal(t, 0, h.store.paymentCount())
}

// ---------------------------------------------------------------- leituras

func TestMeAndGetPaymentAndStatement(t *testing.T) {
	h := newHarness(t)

	rec := h.do(http.MethodGet, "/v1/me", payerOwner, "", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var me contracts.AccountView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &me))
	assert.Equal(t, "000001", me.AccountID)
	assert.Equal(t, []string{"cliente-a-001@urubu.pix"}, me.PixKeys)

	assert.Equal(t, http.StatusUnauthorized, h.do(http.MethodGet, "/v1/me", "", "", nil).Code)
	assert.Equal(t, http.StatusNotFound, h.do(http.MethodGet, "/v1/me", "cliente-z-999", "", nil).Code)

	created := decodeView(t, h.pay(payerOwner, "k1", externalKey, 500))
	got := h.do(http.MethodGet, "/v1/payments/"+created.EndToEndID, payerOwner, "", nil)
	require.Equal(t, http.StatusOK, got.Code)
	assert.Equal(t, created.EndToEndID, decodeView(t, got).EndToEndID)

	// O pagamento de outro usuário é indistinguível de um inexistente.
	other := h.do(http.MethodGet, "/v1/payments/"+created.EndToEndID, otherOwner, "", nil)
	assert.Equal(t, http.StatusNotFound, other.Code)
	assert.Equal(t, http.StatusNotFound, h.do(http.MethodGet, "/v1/payments/EXXXX", payerOwner, "", nil).Code)

	// Extrato: padrão 50, máximo 200, inválido é 400.
	require.Equal(t, http.StatusOK, h.do(http.MethodGet, "/v1/statement", payerOwner, "", nil).Code)
	assert.Equal(t, 50, h.store.lastLimit)
	require.Equal(t, http.StatusOK, h.do(http.MethodGet, "/v1/statement?limit=9999", payerOwner, "", nil).Code)
	assert.Equal(t, 200, h.store.lastLimit)
	require.Equal(t, http.StatusOK, h.do(http.MethodGet, "/v1/statement?limit=7", payerOwner, "", nil).Code)
	assert.Equal(t, 7, h.store.lastLimit)
	assert.Equal(t, http.StatusBadRequest, h.do(http.MethodGet, "/v1/statement?limit=0", payerOwner, "", nil).Code)
	assert.Equal(t, http.StatusBadRequest, h.do(http.MethodGet, "/v1/statement?limit=abc", payerOwner, "", nil).Code)
	assert.Equal(t, http.StatusUnauthorized, h.do(http.MethodGet, "/v1/statement", "", "", nil).Code)
	assert.Equal(t, http.StatusNotFound, h.do(http.MethodGet, "/v1/statement", "cliente-z-999", "", nil).Code)
}

// ---------------------------------------------------------------- autorização por CN

func TestRoutesAreRestrictedByPeer(t *testing.T) {
	h := newHarness(t)
	var seen [][]string
	spy := func(allowed ...string) func(http.Handler) http.Handler {
		seen = append(seen, allowed)
		return func(next http.Handler) http.Handler { return next }
	}
	NewHandler(h.cfg, NewService(h.cfg, h.store, h.dict, h.fraud, h.metrics), h.store, nil, spy)

	assert.Equal(t, [][]string{{"gateway", "tester"}, {"auditor", "tester"}}, seen)
}
