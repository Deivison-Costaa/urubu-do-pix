//go:build integration

package psp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// TestRunWiresEverything sobe o PSP de verdade (a função Run, como o main faz)
// contra um Postgres e um Redpanda reais, com DICT e antifraude de mentira, e
// confere a subida, a readiness, a API, o relay, o consumidor e o encerramento.
func TestRunWiresEverything(t *testing.T) {
	broker := kafkaBroker(t)

	// DICT falso: só aceita registros depois que o teste o "liga".
	var dictUp atomic.Bool
	dictSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			_, _ = io.Copy(io.Discard, r.Body)
			if !dictUp.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			if r.URL.Path != "/v1/keys/"+externalKey || r.Header.Get(contracts.HeaderPayerID) != "cliente-c-001" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(contracts.KeyEntry{
				Key: externalKey, KeyType: contracts.KeyEmail, ISPB: "00000001", Account: "000009", OwnerName: "Cliente A 009",
			})
		}
	}))
	defer dictSrv.Close()

	fraudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req contracts.ScoreRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(contracts.ScoreResponse{
			EndToEndID: req.EndToEndID, Score: 7, Decision: contracts.FraudApprove, ModelVersion: "v1",
		})
	}))
	defer fraudSrv.Close()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	apiAddr := lis.Addr().String()
	require.NoError(t, lis.Close())

	// PSP C (00000003): o seu tópico pix.psp.00000003 só existe neste teste.
	for k, v := range map[string]string{
		"PSP_ISPB": "00000003", "DATABASE_URL": dbtest.URL(t), "KAFKA_BROKERS": broker,
		"DICT_URL": dictSrv.URL, "ANTIFRAUDE_URL": fraudSrv.URL, "SEED_ACCOUNTS": "3",
		"HTTP_ADDR": apiAddr, "TLS_ENABLED": "false", "SERVICE_NAME": "psp-c",
	} {
		t.Setenv(k, v)
	}
	reg := platform.NewRegistry()
	app := &platform.App{
		Name: "psp", Config: platform.LoadCommon("psp"), Logger: slog.Default(),
		Registry: reg, Ops: platform.NewOps(reg),
	}
	ops := httptest.NewServer(app.Ops.Handler())
	defer ops.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, app) }()

	get := func(url string, header ...string) (int, []byte) {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		require.NoError(t, err)
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, nil
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, body
	}
	readyz := func() int { code, _ := get(ops.URL + "/readyz"); return code }
	api := "http://" + apiAddr

	// 1. A API sobe e o seed existe, mas o PSP NÃO está pronto: as chaves ainda
	// não foram registradas no DICT (ele devolve 503).
	require.Eventually(t, func() bool {
		code, _ := get(api+"/v1/me", contracts.HeaderUser, "cliente-c-001")
		return code == http.StatusOK
	}, 60*time.Second, 50*time.Millisecond, "a API deve subir")
	assert.Equal(t, http.StatusServiceUnavailable, readyz(), "chaves pendentes: ainda não está pronto")
	code, body := get(ops.URL + "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Contains(t, string(body), "dict_keys")

	// 2. O DICT volta: o registrador (a cada 2s) conclui e a readiness fica verde.
	dictUp.Store(true)
	require.Eventually(t, func() bool { return readyz() == http.StatusOK }, 30*time.Second, 100*time.Millisecond,
		"readiness deve ficar verde depois que as chaves forem registradas")
	_, readyBody := get(ops.URL + "/readyz")
	for _, check := range []string{"db", "kafka", "dict_keys", "startup"} {
		assert.Contains(t, string(readyBody), check)
	}

	// 3. A conta semeada responde como PSP C.
	code, body = get(api+"/v1/me", contracts.HeaderUser, "cliente-c-001")
	require.Equal(t, http.StatusOK, code)
	var me contracts.AccountView
	require.NoError(t, json.Unmarshal(body, &me))
	assert.Equal(t, contracts.AccountView{
		ISPB: "00000003", AccountID: "000001", OwnerID: "cliente-c-001", OwnerName: "Cliente C 001",
		BalanceCents: 1_000_000, PixKeys: []string{"cliente-c-001@urubu.pix"},
	}, me)

	// 4. Um pagamento atravessa API -> DICT -> antifraude -> débito -> outbox -> relay -> pix.orders.
	payload, _ := json.Marshal(contracts.PaymentRequest{PixKey: externalKey, AmountCents: 4_200})
	req, err := http.NewRequest(http.MethodPost, api+"/v1/payments", bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set(contracts.HeaderUser, "cliente-c-001")
	req.Header.Set(contracts.HeaderIdempotencyKey, "run-1")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(respBody))
	var view contracts.PaymentView
	require.NoError(t, json.Unmarshal(respBody, &view))
	assert.Equal(t, "00000003", view.PayerISPB)
	assert.True(t, contracts.IsEndToEndID(view.EndToEndID))
	assert.Equal(t, "00000003", mustISPB(t, view.EndToEndID), "o EndToEndID leva o ISPB do PSP pagador")

	record := readUntilKey(t, broker, contracts.TopicOrders, view.EndToEndID)
	orderEnv, err := contracts.UnmarshalEnvelope(record.Value)
	require.NoError(t, err)
	assert.Equal(t, "psp-c", orderEnv.Source)

	// 5. O consumidor do PSP C (grupo psp-00000003, tópico pix.psp.00000003,
	// criado pelo EnsureTopics da subida) responde a um CreditRequest.
	spi, err := messaging.NewProducer([]string{broker}, "fake-spi", nil)
	require.NoError(t, err)
	defer spi.Close()
	e2e := contracts.NewEndToEndID("00000001", time.Now())
	credit := contracts.CreditRequest{
		EndToEndID: e2e, PayerISPB: "00000001", PayerAccount: "000009", PayerName: "Cliente A 009",
		PayeeISPB: "00000003", PayeeAccount: "000002", AmountCents: 1_500,
		OrderCreatedAt: time.Now(), Deadline: time.Now().Add(30 * time.Second),
	}
	env, err := contracts.NewEnvelope(contracts.MsgCreditRequest, e2e, "spi", credit)
	require.NoError(t, err)
	value, err := env.Marshal()
	require.NoError(t, err)
	require.NoError(t, spi.ProduceSync(ctx, messaging.Record{Topic: contracts.PSPTopic("00000003"), Key: e2e, Value: value}))
	respRecord := readUntilKey(t, broker, contracts.TopicResponses, e2e)
	respEnv, err := contracts.UnmarshalEnvelope(respRecord.Value)
	require.NoError(t, err)
	var cr contracts.CreditResponse
	require.NoError(t, respEnv.Decode(&cr))
	assert.True(t, cr.Accepted)
	assert.Equal(t, "00000003", cr.PayeeISPB)

	// 6. As métricas existem com os nomes do contrato.
	assert.Equal(t, float64(1), metricSum(t, reg, "pix_payments_total", map[string]string{"ispb": "00000003", "status": "PENDING"}))
	for _, name := range []string{"circuit_breaker_state", "psp_antifraude_calls_total", "psp_protocol_violations_total", "outbox_published_total"} {
		families, err := reg.Gather()
		require.NoError(t, err)
		found := false
		for _, f := range families {
			found = found || f.GetName() == name
		}
		assert.True(t, found, "metric %s missing", name)
	}

	// 7. Encerramento limpo: cancelar o contexto derruba todos os componentes e Run devolve nil.
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func mustISPB(t *testing.T, e2e string) string {
	t.Helper()
	ispb, ok := contracts.ISPBFromEndToEndID(e2e)
	require.True(t, ok)
	return ispb
}
