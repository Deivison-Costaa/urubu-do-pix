package dict

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/ratelimit"
)

// Cabeçalho que os testes usam para dizer ao Server qual é o CN do chamador
// (no lugar do certificado mTLS).
const testPeerHeader = "X-Test-Peer"

func testConfig() Config {
	return Config{
		DatabaseURL: "unused", RedisAddr: "unused",
		CacheTTL:   5 * time.Minute,
		PayerBurst: 100, PayerRate: 10,
		PSPBurst: 5000, PSPRate: 2000,
		MissPenalty: 20,
	}
}

type env struct {
	t     *testing.T
	srv   *Server
	store *fakeStore
	cache *fakeCache
	lim   *fakeLimiter
	h     http.Handler
}

// newEnv monta um Server com fakes e TLS desligado (checagem de CN ignorada).
func newEnv(t *testing.T, mods ...func(*Options)) *env {
	t.Helper()
	e := &env{t: t, store: newFakeStore(), cache: newFakeCache(), lim: &fakeLimiter{}}
	opts := Options{
		Config: testConfig(), Store: e.store, Cache: e.cache, Limiter: e.lim,
		Registry: prometheus.NewRegistry(),
	}
	for _, m := range mods {
		m(&opts)
	}
	e.srv = NewServer(opts)
	e.h = e.srv.Handler(nil)
	return e
}

// withTLS liga a autorização por CN, lendo o CN do cabeçalho testPeerHeader.
func withTLS(o *Options) {
	o.TLSEnabled = true
	o.Peer = func(r *http.Request) string { return r.Header.Get(testPeerHeader) }
}

func (e *env) do(method, path string, body any, headers ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		require.NoError(e.t, err)
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	require.Zero(e.t, len(headers)%2, "headers must be key/value pairs")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func keyPath(key string) string { return "/v1/keys/" + url.PathEscape(key) }

func (e *env) put(key string, req contracts.RegisterKeyRequest, headers ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.do(http.MethodPut, keyPath(key), req, headers...)
}

func (e *env) get(key, payer string, headers ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	if payer != "" {
		headers = append(headers, contracts.HeaderPayerID, payer)
	}
	return e.do(http.MethodGet, keyPath(key), nil, headers...)
}

func (e *env) del(key string, headers ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.do(http.MethodDelete, keyPath(key), nil, headers...)
}

func (e *env) lookups(result string) float64 {
	return testutil.ToFloat64(e.srv.metrics.lookups.WithLabelValues(result))
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body contracts.ErrorBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "body: %s", rec.Body.String())
	return body.Error.Code
}

func decodeEntry(t *testing.T, rec *httptest.ResponseRecorder) contracts.KeyEntry {
	t.Helper()
	var e contracts.KeyEntry
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &e), "body: %s", rec.Body.String())
	return e
}

// emailReq e companhia montam pedidos válidos.
func emailReq(ispb string) contracts.RegisterKeyRequest {
	return contracts.RegisterKeyRequest{
		KeyType: contracts.KeyEmail, ISPB: ispb, Account: "000001",
		OwnerID: "cliente-a-001", OwnerName: "Cliente A 001",
	}
}

const (
	ispbA = "00000001"
	ispbB = "00000002"
	ispbC = "00000003"

	emailKey = "cliente-a-001@urubu.pix"
)

func seedEntry(key string, kt contracts.KeyType, ispb string) contracts.KeyEntry {
	return contracts.KeyEntry{
		Key: key, KeyType: kt, ISPB: ispb, Account: "000001",
		OwnerName: "Cliente A 001", CreatedAt: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC),
	}
}

// ---------------------------------------------------------------- PUT: validação

func TestPut_ValidacaoDoFormatoPorTipo(t *testing.T) {
	longEmail := strings.Repeat("a", maxEmailLen-len("@urubu.pix")) + "@urubu.pix"
	require.Len(t, longEmail, 77)

	cases := []struct {
		name    string
		keyType contracts.KeyType
		key     string
		want    int
	}{
		{"email valido", contracts.KeyEmail, emailKey, http.StatusCreated},
		{"email com 77 caracteres", contracts.KeyEmail, longEmail, http.StatusCreated},
		{"email com 78 caracteres", contracts.KeyEmail, "a" + longEmail, http.StatusBadRequest},
		{"email sem arroba", contracts.KeyEmail, "cliente.urubu.pix", http.StatusBadRequest},
		{"email sem dominio", contracts.KeyEmail, "cliente@", http.StatusBadRequest},
		{"email com espaco", contracts.KeyEmail, "cli ente@urubu.pix", http.StatusBadRequest},
		{"email com nome de exibicao", contracts.KeyEmail, "Fulano <fulano@urubu.pix>", http.StatusBadRequest},

		{"telefone com 11 digitos", contracts.KeyPhone, "+5511987654321", http.StatusCreated},
		{"telefone com 10 digitos", contracts.KeyPhone, "+551133334444", http.StatusCreated},
		{"telefone com 9 digitos", contracts.KeyPhone, "+55119876543", http.StatusBadRequest},
		{"telefone com 12 digitos", contracts.KeyPhone, "+55119876543210", http.StatusBadRequest},
		{"telefone sem mais", contracts.KeyPhone, "5511987654321", http.StatusBadRequest},
		{"telefone de outro pais", contracts.KeyPhone, "+1411987654321", http.StatusBadRequest},
		{"telefone com letra", contracts.KeyPhone, "+55119876543a1", http.StatusBadRequest},

		{"cpf valido", contracts.KeyCPF, "12345678901", http.StatusCreated},
		{"cpf com 10 digitos", contracts.KeyCPF, "1234567890", http.StatusBadRequest},
		{"cpf com 12 digitos", contracts.KeyCPF, "123456789012", http.StatusBadRequest},
		{"cpf formatado", contracts.KeyCPF, "123.456.789-01", http.StatusBadRequest},
		{"cpf com letra", contracts.KeyCPF, "1234567890a", http.StatusBadRequest},

		{"evp valido", contracts.KeyEVP, "123e4567-e89b-12d3-a456-426614174000", http.StatusCreated},
		{"evp em maiusculas", contracts.KeyEVP, "123E4567-E89B-12D3-A456-426614174000", http.StatusBadRequest},
		{"evp sem hifens", contracts.KeyEVP, "123e4567e89b12d3a456426614174000", http.StatusBadRequest},
		{"evp que nao e uuid", contracts.KeyEVP, "isto-nao-e-um-uuid", http.StatusBadRequest},

		{"tipo diferente do formato", contracts.KeyCPF, emailKey, http.StatusBadRequest},
		{"tipo desconhecido", contracts.KeyType("RG"), "12345678901", http.StatusBadRequest},
		{"tipo vazio", contracts.KeyType(""), "12345678901", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			req := emailReq(ispbA)
			req.KeyType = tc.keyType
			rec := e.put(tc.key, req)
			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			if tc.want == http.StatusBadRequest {
				assert.Equal(t, "INVALID_REQUEST", errorCode(t, rec))
				assert.False(t, e.store.has(tc.key), "pedido inválido não pode gravar")
				assert.Zero(t, e.store.registerCalls)
			}
		})
	}
}

func TestPut_ValidacaoDoCorpo(t *testing.T) {
	valid := emailReq(ispbA)
	mut := func(f func(*contracts.RegisterKeyRequest)) contracts.RegisterKeyRequest {
		r := valid
		f(&r)
		return r
	}
	cases := []struct {
		name string
		body any
	}{
		{"ispb desconhecido", mut(func(r *contracts.RegisterKeyRequest) { r.ISPB = "99999999" })},
		{"ispb vazio", mut(func(r *contracts.RegisterKeyRequest) { r.ISPB = "" })},
		{"ispb curto", mut(func(r *contracts.RegisterKeyRequest) { r.ISPB = "1" })},
		{"conta vazia", mut(func(r *contracts.RegisterKeyRequest) { r.Account = "" })},
		{"conta so com espacos", mut(func(r *contracts.RegisterKeyRequest) { r.Account = "   " })},
		{"conta enorme", mut(func(r *contracts.RegisterKeyRequest) { r.Account = strings.Repeat("9", maxAccountLen+1) })},
		{"dono vazio", mut(func(r *contracts.RegisterKeyRequest) { r.OwnerID = "" })},
		{"nome vazio", mut(func(r *contracts.RegisterKeyRequest) { r.OwnerName = "" })},
		{"nome enorme", mut(func(r *contracts.RegisterKeyRequest) { r.OwnerName = strings.Repeat("x", maxOwnerNameLen+1) })},
		{"corpo vazio", ""},
		{"json quebrado", "{"},
		{"campo desconhecido", `{"key_type":"EMAIL","ispb":"00000001","account":"1","owner_id":"o","owner_name":"n","extra":1}`},
		{"valor depois do json", `{"key_type":"EMAIL","ispb":"00000001","account":"1","owner_id":"o","owner_name":"n"} {}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			rec := e.do(http.MethodPut, keyPath(emailKey), tc.body)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, "INVALID_REQUEST", errorCode(t, rec))
			assert.Zero(t, e.store.registerCalls)
		})
	}
}

// ---------------------------------------------------------------- PUT: 201 / 200 / 409

func TestPut_CriaRepeteEConflita(t *testing.T) {
	e := newEnv(t)

	// 201: chave nova.
	rec := e.put(emailKey, emailReq(ispbA))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	created := decodeEntry(t, rec)
	assert.Equal(t, emailKey, created.Key)
	assert.Equal(t, contracts.KeyEmail, created.KeyType)
	assert.Equal(t, ispbA, created.ISPB)
	assert.Equal(t, "000001", created.Account)
	assert.Equal(t, "Cliente A 001", created.OwnerName)
	assert.Equal(t, []string{emailKey}, e.cache.deleted, "PUT invalida o cache")

	// 200: o mesmo vínculo é idempotente e devolve a mesma entrada.
	rec = e.put(emailKey, emailReq(ispbA))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, created.CreatedAt, decodeEntry(t, rec).CreatedAt)
	assert.Equal(t, []string{emailKey, emailKey}, e.cache.deleted)

	// 409: outra conta, outro dono, outro ISPB.
	conflicts := map[string]contracts.RegisterKeyRequest{
		"outra conta": func() contracts.RegisterKeyRequest { r := emailReq(ispbA); r.Account = "000002"; return r }(),
		"outro dono":  func() contracts.RegisterKeyRequest { r := emailReq(ispbA); r.OwnerID = "cliente-a-002"; return r }(),
		"outro ispb":  emailReq(ispbB),
	}
	for name, req := range conflicts {
		t.Run("conflito "+name, func(t *testing.T) {
			rec := e.put(emailKey, req)
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			assert.Equal(t, "CONFLICT", errorCode(t, rec))
		})
	}
	assert.Len(t, e.cache.deleted, 2, "conflito não muda nada, então não invalida o cache")

	// A chave continua com o vínculo original.
	got, err := e.store.Get(context.Background(), emailKey)
	require.NoError(t, err)
	assert.Equal(t, ispbA, got.ISPB)
	assert.Equal(t, "000001", got.Account)
}

func TestPut_MesmoVinculoAtualizaONomeDoTitular(t *testing.T) {
	e := newEnv(t)
	require.Equal(t, http.StatusCreated, e.put(emailKey, emailReq(ispbA)).Code)

	renamed := emailReq(ispbA)
	renamed.OwnerName = "Cliente A Renomeado"
	rec := e.put(emailKey, renamed)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "Cliente A Renomeado", decodeEntry(t, rec).OwnerName)
}

func TestPut_FalhaDoBancoDa503(t *testing.T) {
	e := newEnv(t)
	e.store.err = errors.New("connection reset")
	rec := e.put(emailKey, emailReq(ispbA))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "UNAVAILABLE", errorCode(t, rec))
}

func TestPut_FalhaNaInvalidacaoDoCacheNaoFalhaOPut(t *testing.T) {
	e := newEnv(t)
	e.cache.delErr = errRedisDown
	rec := e.put(emailKey, emailReq(ispbA))
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, 1.0, testutil.ToFloat64(e.srv.metrics.cacheErrs))
}

// ---------------------------------------------------------------- autorização por CN

func TestPut_AutorizacaoPorCN(t *testing.T) {
	cases := []struct {
		name string
		cn   string
		ispb string
		want int
	}{
		{"psp-a registra do proprio ispb", "psp-a", ispbA, http.StatusCreated},
		{"psp-b registra do proprio ispb", "psp-b", ispbB, http.StatusCreated},
		{"psp-a registra do ispb de b", "psp-a", ispbB, http.StatusForbidden},
		{"psp-c registra do ispb de a", "psp-c", ispbA, http.StatusForbidden},
		{"tester registra de a", "tester", ispbA, http.StatusCreated},
		{"tester registra de c", "tester", ispbC, http.StatusCreated},
		{"cn de psp desconhecido", "psp-z", ispbA, http.StatusForbidden},
		{"sem cn", "", ispbA, http.StatusForbidden},
		{"cn de outro servico", "gateway", ispbA, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, withTLS)
			rec := e.put(emailKey, emailReq(tc.ispb), testPeerHeader, tc.cn)
			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			if tc.want == http.StatusForbidden {
				assert.Equal(t, "FORBIDDEN", errorCode(t, rec))
				assert.False(t, e.store.has(emailKey), "403 não pode gravar")
				assert.Empty(t, e.cache.deleted)
			}
		})
	}
}

func TestPut_SemTLSAChecagemDeCNEPulada(t *testing.T) {
	e := newEnv(t) // TLS desligado
	assert.Equal(t, http.StatusCreated, e.put(emailKey, emailReq(ispbB)).Code)
	assert.Equal(t, http.StatusCreated, e.put("cliente-c@urubu.pix", emailReq(ispbC)).Code)
}

func TestHandler_AplicaOMiddlewareDePares(t *testing.T) {
	e := newEnv(t)
	h := e.srv.Handler(platform.RequirePeers(true, "psp-*", "tester"))

	// Sem certificado cliente (r.TLS == nil), RequirePeers recusa antes do handler.
	req := httptest.NewRequest(http.MethodGet, keyPath(emailKey), nil)
	req.Header.Set(contracts.HeaderPayerID, "p")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Zero(t, e.store.getCalls)
	assert.Empty(t, e.lim.takes)
}

func TestRotasForaDoContratoRespondemNoFormatoDeErro(t *testing.T) {
	e := newEnv(t)

	rec := e.do(http.MethodPost, keyPath(emailKey), nil)
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, "METHOD_NOT_ALLOWED", errorCode(t, rec))
	assert.Equal(t, "GET, PUT, DELETE", rec.Header().Get("Allow"))

	for _, path := range []string{"/", "/v1/outra", "/v1/keys/"} {
		rec := e.do(http.MethodGet, path, nil)
		require.Equal(t, http.StatusNotFound, rec.Code, path)
		assert.Equal(t, "NOT_FOUND", errorCode(t, rec), path)
	}
	assert.Empty(t, e.lim.takes, "rota desconhecida não gasta ficha")
}

// ---------------------------------------------------------------- GET

func TestGet_ExigeXPayerID(t *testing.T) {
	e := newEnv(t)
	e.store.put(seedEntry(emailKey, contracts.KeyEmail, ispbA), "cliente-a-001")

	for _, payer := range []string{"", "   "} {
		rec := e.do(http.MethodGet, keyPath(emailKey), nil, contracts.HeaderPayerID, payer)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, "INVALID_REQUEST", errorCode(t, rec))
	}
	assert.Equal(t, http.StatusBadRequest, e.get(emailKey, "").Code)
	assert.Equal(t, http.StatusBadRequest, e.get(emailKey, strings.Repeat("p", maxPayerIDLen+1)).Code)

	assert.Empty(t, e.lim.takes, "sem pagador não há balde a cobrar")
	assert.Zero(t, e.store.getCalls)
	assert.Zero(t, e.cache.getCalls)
}

func TestGet_HitNoCacheNaoVaiAoBanco(t *testing.T) {
	e := newEnv(t)
	entry := seedEntry(emailKey, contracts.KeyEmail, ispbA)
	e.cache.entries[emailKey] = entry

	rec := e.get(emailKey, "cliente-a-001")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, entry, decodeEntry(t, rec))
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	assert.Zero(t, e.store.getCalls, "hit não consulta o banco")
	assert.Equal(t, 1.0, e.lookups(resultHit))
	assert.Equal(t, 0.0, e.lookups(resultMiss))
	assert.Equal(t, 0.0, e.lookups(resultNotFound))
	assert.Empty(t, e.lim.penalties, "consulta que acha a chave não é penalizada")
}

func TestGet_MissVaiAoBancoEPopulaOCache(t *testing.T) {
	e := newEnv(t)
	entry := seedEntry(emailKey, contracts.KeyEmail, ispbA)
	e.store.put(entry, "cliente-a-001")

	rec := e.get(emailKey, "cliente-a-001")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, entry, decodeEntry(t, rec))
	assert.Equal(t, 1, e.store.getCalls)
	assert.Equal(t, 1, e.cache.setCalls)
	assert.True(t, e.cache.has(emailKey), "o miss repovoa o cache")
	assert.Equal(t, 1.0, e.lookups(resultMiss))

	// A segunda consulta já vem do cache.
	rec = e.get(emailKey, "cliente-a-001")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 1, e.store.getCalls, "o segundo GET não volta ao banco")
	assert.Equal(t, 1.0, e.lookups(resultHit))
	assert.Equal(t, 1.0, e.lookups(resultMiss))
}

func TestGet_404PenalizaOPagador(t *testing.T) {
	e := newEnv(t)

	rec := e.get("inexistente@urubu.pix", "cliente-a-001")
	require.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "NOT_FOUND", errorCode(t, rec))
	assert.Equal(t, 1.0, e.lookups(resultNotFound))
	assert.Zero(t, e.cache.setCalls, "não há cache negativo")

	cfg := testConfig()
	require.Len(t, e.lim.penalties, 1)
	assert.Equal(t, bucketCall{
		key: "payer:tester:cliente-a-001", cost: cfg.MissPenalty, burst: cfg.PayerBurst, rps: cfg.PayerRate,
	}, e.lim.penalties[0])
}

func TestGet_SemPenalidadeQuandoConfiguradaEmZero(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Config.MissPenalty = 0 })
	require.Equal(t, http.StatusNotFound, e.get("inexistente@urubu.pix", "p").Code)
	assert.Empty(t, e.lim.penalties)
}

func TestGet_CobraUmaFichaDoPagadorEUmaDoPSP(t *testing.T) {
	e := newEnv(t)
	e.cache.entries[emailKey] = seedEntry(emailKey, contracts.KeyEmail, ispbA)

	require.Equal(t, http.StatusOK, e.get(emailKey, "cliente-a-001").Code)

	cfg := testConfig()
	require.Len(t, e.lim.takes, 2)
	assert.Equal(t, bucketCall{key: "payer:tester:cliente-a-001", cost: 1, burst: cfg.PayerBurst, rps: cfg.PayerRate}, e.lim.takes[0])
	assert.Equal(t, bucketCall{key: "psp:tester", cost: 1, burst: cfg.PSPBurst, rps: cfg.PSPRate}, e.lim.takes[1])
}

func TestGet_OISPBDoChamadorVemDoCN(t *testing.T) {
	cases := []struct {
		cn   string
		want []string
	}{
		{"psp-a", []string{"payer:00000001:cli-1", "psp:00000001"}},
		{"psp-c", []string{"payer:00000003:cli-1", "psp:00000003"}},
		{"tester", []string{"payer:tester:cli-1", "psp:tester"}},
	}
	for _, tc := range cases {
		t.Run(tc.cn, func(t *testing.T) {
			e := newEnv(t, withTLS)
			e.cache.entries[emailKey] = seedEntry(emailKey, contracts.KeyEmail, ispbA)
			require.Equal(t, http.StatusOK, e.get(emailKey, "cli-1", testPeerHeader, tc.cn).Code)
			assert.Equal(t, tc.want, e.lim.takeKeys())
		})
	}

	t.Run("cn desconhecido", func(t *testing.T) {
		e := newEnv(t, withTLS)
		rec := e.get(emailKey, "cli-1", testPeerHeader, "psp-z")
		require.Equal(t, http.StatusForbidden, rec.Code)
		assert.Empty(t, e.lim.takes)
	})
}

func TestGet_PagadoresDeISPBsDiferentesTemBaldesDiferentes(t *testing.T) {
	e := newEnv(t, withTLS)
	e.cache.entries[emailKey] = seedEntry(emailKey, contracts.KeyEmail, ispbA)
	require.Equal(t, http.StatusOK, e.get(emailKey, "mesmo-id", testPeerHeader, "psp-a").Code)
	require.Equal(t, http.StatusOK, e.get(emailKey, "mesmo-id", testPeerHeader, "psp-b").Code)

	keys := e.lim.takeKeys()
	assert.Contains(t, keys, "payer:00000001:mesmo-id")
	assert.Contains(t, keys, "payer:00000002:mesmo-id")
}

func TestGet_429QuandoOPagadorEstouraOLimite(t *testing.T) {
	e := newEnv(t)
	e.store.put(seedEntry(emailKey, contracts.KeyEmail, ispbA), "cliente-a-001")
	e.lim.takeFn = func(key string) (ratelimit.Result, error) {
		if strings.HasPrefix(key, "payer:") {
			return ratelimit.Result{Allowed: false, RetryAfter: 1500 * time.Millisecond}, nil
		}
		return ratelimit.Result{Allowed: true}, nil
	}

	rec := e.get(emailKey, "cliente-a-001")
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	assert.Equal(t, "RATE_LIMITED", errorCode(t, rec))
	assert.Equal(t, "2", rec.Header().Get("Retry-After"), "1,5 s arredonda para cima")
	assert.Equal(t, 1.0, e.lookups(resultRateLimited))

	// Barrado antes de gastar cache, banco ou a ficha do PSP.
	assert.Zero(t, e.cache.getCalls)
	assert.Zero(t, e.store.getCalls)
	assert.Equal(t, []string{"payer:tester:cliente-a-001"}, e.lim.takeKeys())
	assert.Empty(t, e.lim.penalties, "429 não é 404: sem penalidade")
}

func TestGet_429QuandoOPSPEstouraOLimite(t *testing.T) {
	e := newEnv(t)
	e.store.put(seedEntry(emailKey, contracts.KeyEmail, ispbA), "cliente-a-001")
	e.lim.takeFn = func(key string) (ratelimit.Result, error) {
		if strings.HasPrefix(key, "psp:") {
			return ratelimit.Result{Allowed: false, RetryAfter: 40 * time.Millisecond}, nil
		}
		return ratelimit.Result{Allowed: true}, nil
	}

	rec := e.get(emailKey, "cliente-a-001")
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "1", rec.Header().Get("Retry-After"), "espera curta vira 1 s, nunca 0")
	assert.Equal(t, 1.0, e.lookups(resultRateLimited))
	assert.Zero(t, e.store.getCalls)
}

func TestRetryAfterSeconds(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want int
	}{
		{0, 1},
		{time.Millisecond, 1},
		{time.Second, 1},
		{time.Second + time.Millisecond, 2},
		{1500 * time.Millisecond, 2},
		{2 * time.Second, 2},
		{59200 * time.Millisecond, 60},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, retryAfterSeconds(tc.in), tc.in.String())
	}
}

func TestGet_ChaveImpossivelNemTocaNoCacheENoBanco(t *testing.T) {
	e := newEnv(t)
	rec := e.get(strings.Repeat("a", maxKeyLen+1), "cliente-a-001")
	require.Equal(t, http.StatusNotFound, rec.Code)
	assert.Zero(t, e.cache.getCalls)
	assert.Zero(t, e.store.getCalls)
	assert.Len(t, e.lim.penalties, 1, "continua contando como varredura")
	assert.Equal(t, 1.0, e.lookups(resultNotFound))
}

func TestGet_FalhaDoBancoDa503(t *testing.T) {
	e := newEnv(t)
	e.store.err = errors.New("connection reset")
	rec := e.get(emailKey, "cliente-a-001")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "UNAVAILABLE", errorCode(t, rec))
	assert.Empty(t, e.lim.penalties, "erro do banco não é 404")
}

// ---------------------------------------------------------------- Redis fora

func TestGet_RedisForaConsultaOBancoEPassaPeloLimite(t *testing.T) {
	e := newEnv(t)
	e.store.put(seedEntry(emailKey, contracts.KeyEmail, ispbA), "cliente-a-001")
	e.lim.takeFn = func(string) (ratelimit.Result, error) { return ratelimit.Result{}, errRedisDown }
	e.lim.penalizeErr = errRedisDown
	e.cache.getErr, e.cache.setErr, e.cache.delErr = errRedisDown, errRedisDown, errRedisDown

	// Existente: sai do banco apesar de limitador e cache fora.
	rec := e.get(emailKey, "cliente-a-001")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, emailKey, decodeEntry(t, rec).Key)
	assert.Equal(t, 1, e.store.getCalls)
	assert.Equal(t, 1.0, e.lookups(resultMiss), "sem cache, quem responde é o banco")

	// Inexistente: 404 normal, e a penalidade que falha também não derruba.
	rec = e.get("nao-existe@urubu.pix", "cliente-a-001")
	require.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, 1.0, e.lookups(resultNotFound))

	assert.Equal(t, 0.0, e.lookups(resultRateLimited), "fail-open: ninguém é barrado sem o Redis")
	// 2 consultas: um Take falho cada (o PSP nem é tentado) + 1 Penalize falho.
	assert.Equal(t, 3.0, testutil.ToFloat64(e.srv.metrics.limiterErrs))
	assert.Greater(t, testutil.ToFloat64(e.srv.metrics.cacheErrs), 0.0)
}

func TestGet_CacheComEntradaCorrompidaCaiNoBanco(t *testing.T) {
	e := newEnv(t)
	e.store.put(seedEntry(emailKey, contracts.KeyEmail, ispbA), "cliente-a-001")
	e.cache.getErr = errors.New("cache decode: invalid character")

	rec := e.get(emailKey, "cliente-a-001")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 1.0, e.lookups(resultMiss))
	assert.Equal(t, 1, e.cache.setCalls, "a entrada corrompida é sobrescrita")
}

// captureLogs troca o logger padrão por um que escreve em buf e devolve buf.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func countLines(buf *bytes.Buffer, substr string) int {
	n := 0
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

func TestGet_RedisForaNaoInundaOLog(t *testing.T) {
	logs := captureLogs(t)
	e := newEnv(t)
	e.lim.takeFn = func(string) (ratelimit.Result, error) { return ratelimit.Result{}, errRedisDown }
	e.cache.getErr, e.cache.setErr = errRedisDown, errRedisDown
	e.store.put(seedEntry(emailKey, contracts.KeyEmail, ispbA), "cliente-a-001")

	const requests = 200
	for range requests {
		require.Equal(t, http.StatusOK, e.get(emailKey, "cliente-a-001").Code)
	}

	assert.Equal(t, float64(requests), testutil.ToFloat64(e.srv.metrics.limiterErrs), "a métrica conta todas")
	assert.Equal(t, 1, countLines(logs, "rate limiter unavailable"), "o log é amostrado")
	assert.Equal(t, 1, countLines(logs, "cache unavailable"), "o log é amostrado")
	assert.Contains(t, logs.String(), `"level":"WARN"`)
}

func TestGet_FalhasPuladasPeloGuardContamMasNaoLogam(t *testing.T) {
	logs := captureLogs(t)
	e := newEnv(t)
	e.lim.takeFn = func(string) (ratelimit.Result, error) { return ratelimit.Result{}, errRedisSkipped }
	e.cache.entries[emailKey] = seedEntry(emailKey, contracts.KeyEmail, ispbA)

	for range 5 {
		require.Equal(t, http.StatusOK, e.get(emailKey, "p").Code)
	}
	assert.Equal(t, 5.0, testutil.ToFloat64(e.srv.metrics.limiterErrs))
	assert.Zero(t, countLines(logs, "rate limiter unavailable"))
}

func TestGet_ClienteQueDesisteNaoContaComoFalhaDoRedis(t *testing.T) {
	e := newEnv(t)
	e.lim.takeFn = func(string) (ratelimit.Result, error) { return ratelimit.Result{}, context.Canceled }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, keyPath(emailKey), nil).WithContext(ctx)
	req.Header.Set(contracts.HeaderPayerID, "p")
	e.h.ServeHTTP(httptest.NewRecorder(), req)

	assert.Zero(t, testutil.ToFloat64(e.srv.metrics.limiterErrs))
}

// ---------------------------------------------------------------- DELETE

func TestDelete_RemoveEInvalidaOCache(t *testing.T) {
	e := newEnv(t)
	e.store.put(seedEntry(emailKey, contracts.KeyEmail, ispbA), "cliente-a-001")
	e.cache.entries[emailKey] = seedEntry(emailKey, contracts.KeyEmail, ispbA)

	rec := e.del(emailKey)
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.Empty(t, rec.Body.String())
	assert.False(t, e.store.has(emailKey))
	assert.False(t, e.cache.has(emailKey), "DELETE invalida o cache")

	rec = e.get(emailKey, "cliente-a-001")
	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestDelete_ChaveInexistenteDa404(t *testing.T) {
	e := newEnv(t)
	rec := e.del("nao-existe@urubu.pix")
	require.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "NOT_FOUND", errorCode(t, rec))
}

func TestDelete_AutorizacaoPorCN(t *testing.T) {
	cases := []struct {
		name       string
		cn         string
		want       int
		wantExists bool
	}{
		{"dono remove", "psp-a", http.StatusNoContent, false},
		{"outro psp nao remove", "psp-b", http.StatusForbidden, true},
		{"tester remove", "tester", http.StatusNoContent, false},
		{"cn desconhecido", "psp-z", http.StatusForbidden, true},
		{"sem cn", "", http.StatusForbidden, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, withTLS)
			e.store.put(seedEntry(emailKey, contracts.KeyEmail, ispbA), "cliente-a-001")
			e.cache.entries[emailKey] = seedEntry(emailKey, contracts.KeyEmail, ispbA)

			rec := e.del(emailKey, testPeerHeader, tc.cn)
			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			assert.Equal(t, tc.wantExists, e.store.has(emailKey))
			assert.Equal(t, tc.wantExists, e.cache.has(emailKey), "403 não pode invalidar o cache")
			if tc.want == http.StatusForbidden {
				assert.Equal(t, "FORBIDDEN", errorCode(t, rec))
			}
		})
	}
}

func TestDelete_FalhaDoBancoDa503(t *testing.T) {
	e := newEnv(t)
	e.store.err = errors.New("connection reset")
	assert.Equal(t, http.StatusServiceUnavailable, e.del(emailKey).Code)
}

// ---------------------------------------------------------------- fluxo completo com fakes

func TestFluxoPutGetDeleteGet(t *testing.T) {
	e := newEnv(t, withTLS)
	psp := []string{testPeerHeader, "psp-a"}

	require.Equal(t, http.StatusCreated, e.put(emailKey, emailReq(ispbA), psp...).Code)
	require.Equal(t, http.StatusOK, e.get(emailKey, "cliente-b-001", testPeerHeader, "psp-b").Code) // miss
	require.Equal(t, http.StatusOK, e.get(emailKey, "cliente-b-001", testPeerHeader, "psp-b").Code) // hit
	assert.Equal(t, 1.0, e.lookups(resultMiss))
	assert.Equal(t, 1.0, e.lookups(resultHit))

	require.Equal(t, http.StatusNoContent, e.del(emailKey, psp...).Code)
	require.Equal(t, http.StatusNotFound, e.get(emailKey, "cliente-b-001", testPeerHeader, "psp-b").Code)
	assert.Equal(t, 1.0, e.lookups(resultNotFound))
}
