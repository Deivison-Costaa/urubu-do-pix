package testkit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

func TestTokenCache(t *testing.T) {
	var calls atomic.Int64
	kc := fakeKeycloak(t, &calls)
	env := newTestEnv(t)
	env.KeycloakURL = kc.URL
	ctx := context.Background()

	tok, err := env.Token(ctx, "cliente-a-001")
	require.NoError(t, err)
	assert.Equal(t, "token-of-cliente-a-001", tok)
	_, err = env.Token(ctx, "cliente-a-001")
	require.NoError(t, err)
	assert.EqualValues(t, 1, calls.Load(), "o segundo pedido deve vir do cache")

	_, err = env.Token(ctx, "cliente-b-002")
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls.Load())

	env.InvalidateToken("cliente-a-001")
	_, err = env.Token(ctx, "cliente-a-001")
	require.NoError(t, err)
	assert.EqualValues(t, 3, calls.Load())

	env.Password = "errada"
	env.InvalidateToken("cliente-c-003")
	_, err = env.Token(ctx, "cliente-c-003")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
}

func TestTokenURLAcceptsFullEndpoint(t *testing.T) {
	env := newTestEnv(t)
	env.KeycloakURL = "http://kc:8080"
	assert.Equal(t, "http://kc:8080/realms/urubu/protocol/openid-connect/token", env.TokenURL())
	env.KeycloakURL = "http://kc:8080/realms/x/protocol/openid-connect/token"
	assert.Equal(t, env.KeycloakURL, env.TokenURL())
}

// fakeGateway é um gateway falso: guarda o último pedido e responde conforme fn.
type fakeGateway struct {
	srv  *httptest.Server
	mu   sync.Mutex
	last *http.Request
}

func newFakeGateway(t *testing.T, fn func(w http.ResponseWriter, r *http.Request)) *fakeGateway {
	t.Helper()
	g := &fakeGateway{}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.last = r.Clone(context.Background())
		g.mu.Unlock()
		fn(w, r)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGateway) lastRequest() *http.Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.last
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func gatewayEnv(t *testing.T, g *fakeGateway) *Env {
	t.Helper()
	var calls atomic.Int64
	kc := fakeKeycloak(t, &calls)
	env := newTestEnv(t)
	env.KeycloakURL = kc.URL
	env.GatewayURL = g.srv.URL
	return env
}

func TestGatewayMeAndRouting(t *testing.T) {
	g := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, contracts.AccountView{ISPB: "00000002", AccountID: "000007", OwnerID: "cliente-b-007", BalanceCents: 123})
	})
	env := gatewayEnv(t, g)
	acc, err := env.Gateway().Me(context.Background(), "cliente-b-007")
	require.NoError(t, err)
	assert.Equal(t, int64(123), acc.BalanceCents)

	req := g.lastRequest()
	assert.Equal(t, "/psp-b/v1/me", req.URL.Path)
	assert.Equal(t, "Bearer token-of-cliente-b-007", req.Header.Get("Authorization"))
	assert.Empty(t, req.Header.Get(contracts.HeaderUser), "o kit nunca envia X-User")
}

func TestPayDecoding(t *testing.T) {
	g := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request) {
		var pr contracts.PaymentRequest
		_ = json.NewDecoder(r.Body).Decode(&pr)
		switch pr.AmountCents {
		case 100: // novo
			writeJSON(w, 202, contracts.PaymentView{EndToEndID: "E1", Status: contracts.PaymentPending, AmountCents: 100})
		case 200: // repetido
			writeJSON(w, 200, contracts.PaymentView{EndToEndID: "E1", Status: contracts.PaymentPending, AmountCents: 100})
		case 300: // rejeição no formato ErrorBody
			writeJSON(w, 422, contracts.ErrorBody{Error: contracts.ErrorDetail{Code: "INSUFFICIENT_FUNDS", Message: "no money"}})
		case 400: // rejeição no formato PaymentView
			writeJSON(w, 422, contracts.PaymentView{EndToEndID: "E2", Status: contracts.PaymentRejected, Reason: contracts.ReasonFraudSuspected})
		case 500:
			w.WriteHeader(503)
			_, _ = w.Write([]byte("upstream connect error"))
		}
	})
	env := gatewayEnv(t, g)
	gw := env.Gateway()
	ctx := context.Background()

	v, st, err := gw.Pay(ctx, "cliente-a-001", "x@urubu.pix", 100, "k1")
	require.NoError(t, err)
	assert.Equal(t, 202, st)
	assert.Equal(t, "E1", v.EndToEndID)
	assert.Equal(t, "/psp-a/v1/payments", g.lastRequest().URL.Path)
	assert.Equal(t, "k1", g.lastRequest().Header.Get(contracts.HeaderIdempotencyKey))

	_, st, err = gw.Pay(ctx, "cliente-a-001", "x@urubu.pix", 200, "k1")
	require.NoError(t, err)
	assert.Equal(t, 200, st)

	v, st, err = gw.Pay(ctx, "cliente-a-001", "x@urubu.pix", 300, "k2")
	require.NoError(t, err)
	assert.Equal(t, 422, st)
	assert.Equal(t, contracts.ReasonInsufficientFunds, v.Reason)
	assert.Equal(t, contracts.PaymentRejected, v.Status)

	v, st, err = gw.Pay(ctx, "cliente-a-001", "x@urubu.pix", 400, "k3")
	require.NoError(t, err)
	assert.Equal(t, 422, st)
	assert.Equal(t, contracts.ReasonFraudSuspected, v.Reason)

	pr, err := gw.PayRaw(ctx, "cliente-a-001", "x@urubu.pix", 500, "k4")
	require.NoError(t, err)
	assert.Equal(t, 503, pr.Status)
	assert.Nil(t, pr.Error)
}

func TestWaitFinal(t *testing.T) {
	var polls atomic.Int64
	g := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request) {
		n := polls.Add(1)
		switch {
		case n == 1:
			w.WriteHeader(404) // consulta transitória que falha: deve ser tolerada
		case n <= 3:
			writeJSON(w, 200, contracts.PaymentView{EndToEndID: "E1", Status: contracts.PaymentPending})
		default:
			writeJSON(w, 200, contracts.PaymentView{EndToEndID: "E1", Status: contracts.PaymentCompleted})
		}
	})
	env := gatewayEnv(t, g)
	v, err := env.Gateway().WaitFinal(context.Background(), "cliente-a-001", "E1", 10*time.Second)
	require.NoError(t, err)
	assert.Equal(t, contracts.PaymentCompleted, v.Status)
	assert.Equal(t, "/psp-a/v1/payments/E1", g.lastRequest().URL.Path)
}

func TestWaitFinalTimeout(t *testing.T) {
	g := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, contracts.PaymentView{EndToEndID: "E1", Status: contracts.PaymentPending})
	})
	env := gatewayEnv(t, g)
	v, err := env.Gateway().WaitFinal(context.Background(), "cliente-a-001", "E1", 600*time.Millisecond)
	require.ErrorIs(t, err, ErrNotFinal)
	assert.Equal(t, contracts.PaymentPending, v.Status)
}

func TestPollFinalMeasuresConvergence(t *testing.T) {
	var polls sync.Map // e2e -> *atomic.Int64
	g := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request) {
		e2e := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		c, _ := polls.LoadOrStore(e2e, new(atomic.Int64))
		n := c.(*atomic.Int64).Add(1)
		status := contracts.PaymentCompleted
		if e2e == "E-slow" && n < 4 {
			status = contracts.PaymentPending
		}
		if e2e == "E-refund" {
			status = contracts.PaymentRefunded
		}
		writeJSON(w, 200, contracts.PaymentView{EndToEndID: e2e, Status: status})
	})
	env := gatewayEnv(t, g)
	payments := []CreatedPayment{
		{EndToEndID: "E-fast", Payer: "cliente-a-001"},
		{EndToEndID: "E-slow", Payer: "cliente-b-002"},
		{EndToEndID: "E-refund", Payer: "cliente-c-003"},
	}
	out := env.Gateway().PollFinal(context.Background(), payments, 10*time.Second, 4, 50*time.Millisecond)
	require.Len(t, out, 3)
	for _, o := range out {
		assert.True(t, o.IsFinal(), o.Payment.EndToEndID)
	}
	assert.True(t, out[1].FinalAt.After(out[0].FinalAt), "o lento deve ter ficado final depois do rápido")

	by, notFinal := SummarizeOutcomes(out)
	assert.Equal(t, 0, notFinal)
	assert.Equal(t, 1, by[contracts.PaymentRefunded])
	assert.Equal(t, 2, by[contracts.PaymentCompleted])
}

func TestWaitBalance(t *testing.T) {
	var n atomic.Int64
	g := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request) {
		bal := int64(1000)
		if n.Add(1) >= 3 {
			bal = 1500
		}
		writeJSON(w, 200, contracts.AccountView{BalanceCents: bal})
	})
	env := gatewayEnv(t, g)
	require.NoError(t, env.Gateway().WaitBalance(context.Background(), "cliente-a-001", 1500, 5*time.Second))
	err := env.Gateway().WaitBalance(context.Background(), "cliente-a-001", 9999, 400*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1500")
}

func TestRawSendsNoTokenWhenEmpty(t *testing.T) {
	g := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) })
	env := gatewayEnv(t, g)
	resp, err := env.Gateway().Raw(context.Background(), http.MethodGet, "/psp-a/v1/me", "", map[string]string{"X-User": "cliente-a-002"}, nil)
	require.NoError(t, err)
	assert.Equal(t, 401, resp.Status)
	req := g.lastRequest()
	assert.Empty(t, req.Header.Get("Authorization"))
	assert.Equal(t, "cliente-a-002", req.Header.Get("X-User"))
}
