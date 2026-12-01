package platform

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// ---------------------------------------------------------------- WriteJSON / WriteError

func TestWriteJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusCreated, map[string]any{"id": "x", "html": "<b>&</b>"})

	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"id":"x","html":"<b>&</b>"}`, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "<b>&</b>", "HTML não é escapado")
}

func TestWriteJSONUnserializable(t *testing.T) {
	captureLogs(t)
	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusOK, map[string]any{"f": func() {}})

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	var body contracts.ErrorBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, contracts.CodeInternal, body.Error.Code)
}

func TestWriteJSONBodilessStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusNoContent, nil)
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Empty(t, rec.Body.String())
}

func TestWriteError(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, http.StatusUnprocessableEntity, "INSUFFICIENT_FUNDS", "balance is too low")

	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.JSONEq(t, `{"error":{"code":"INSUFFICIENT_FUNDS","message":"balance is too low"}}`, rec.Body.String())
}

// ---------------------------------------------------------------- DecodeJSON

type decodeTarget struct {
	Name   string `json:"name"`
	Amount int64  `json:"amount_cents"`
}

func decodeBody(body string) (decodeTarget, error) {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	var v decodeTarget
	err := DecodeJSON(r, &v)
	return v, err
}

func TestDecodeJSON(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		v, err := decodeBody(`{"name":"a","amount_cents":150}`)
		require.NoError(t, err)
		assert.Equal(t, decodeTarget{Name: "a", Amount: 150}, v)
	})
	t.Run("espaço em branco depois do valor é aceito", func(t *testing.T) {
		_, err := decodeBody("{\"name\":\"a\"}  \n\t\n")
		require.NoError(t, err)
	})
	t.Run("corpo vazio", func(t *testing.T) {
		_, err := decodeBody("")
		assert.ErrorIs(t, err, ErrEmptyBody)
	})
	t.Run("só espaço em branco", func(t *testing.T) {
		_, err := decodeBody("  \n ")
		assert.ErrorIs(t, err, ErrEmptyBody)
	})
	t.Run("sem corpo", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
		assert.ErrorIs(t, DecodeJSON(r, &decodeTarget{}), ErrEmptyBody)
		r.Body = nil
		assert.ErrorIs(t, DecodeJSON(r, &decodeTarget{}), ErrEmptyBody)
	})
	t.Run("campo desconhecido", func(t *testing.T) {
		_, err := decodeBody(`{"name":"a","extra":1}`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown field")
	})
	t.Run("lixo depois do json", func(t *testing.T) {
		_, err := decodeBody(`{"name":"a"} lixo`)
		assert.ErrorIs(t, err, ErrTrailingData)
	})
	t.Run("segundo json depois do primeiro", func(t *testing.T) {
		_, err := decodeBody(`{"name":"a"}{"name":"b"}`)
		assert.ErrorIs(t, err, ErrTrailingData)
	})
	t.Run("json inválido", func(t *testing.T) {
		_, err := decodeBody(`{"name":`)
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrEmptyBody)
		assert.Contains(t, err.Error(), "invalid json")
	})
	t.Run("tipo errado", func(t *testing.T) {
		_, err := decodeBody(`{"amount_cents":"muito"}`)
		require.Error(t, err)
	})
	t.Run("acima de 1 MiB", func(t *testing.T) {
		big := `{"name":"` + strings.Repeat("x", maxBodyBytes+10) + `"}`
		_, err := decodeBody(big)
		assert.ErrorIs(t, err, ErrBodyTooLarge)
	})
	t.Run("espaço em branco depois do json passa do limite", func(t *testing.T) {
		big := `{"name":"a"}` + strings.Repeat(" ", maxBodyBytes+10)
		_, err := decodeBody(big)
		assert.ErrorIs(t, err, ErrBodyTooLarge)
	})
	t.Run("exatamente no limite cabe", func(t *testing.T) {
		prefix, suffix := `{"name":"`, `"}`
		body := prefix + strings.Repeat("x", maxBodyBytes-len(prefix)-len(suffix)) + suffix
		require.Len(t, body, maxBodyBytes)
		_, err := decodeBody(body)
		assert.NoError(t, err)
	})
}

// ---------------------------------------------------------------- Instrument

func newTestMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		LoggerFrom(r.Context()).InfoContext(r.Context(), "inside handler")
		WriteJSON(w, http.StatusOK, map[string]string{"id": r.PathValue("id")})
	})
	mux.HandleFunc("POST /v1/items", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusCreated, map[string]string{"ok": "1"})
	})
	mux.HandleFunc("GET /boom", func(http.ResponseWriter, *http.Request) {
		panic("kaboom")
	})
	mux.HandleFunc("GET /boom-late", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		panic("late kaboom")
	})
	mux.HandleFunc("GET /abort", func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})
	mux.HandleFunc("GET /empty", func(http.ResponseWriter, *http.Request) {})
	return mux
}

func serve(h http.Handler, method, path string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestInstrumentMetricsUseRoutePattern(t *testing.T) {
	captureLogs(t)
	reg := prometheus.NewRegistry()
	h := Instrument("svc", reg, newTestMux())

	assert.Equal(t, http.StatusOK, serve(h, http.MethodGet, "/v1/items/123").Code)
	assert.Equal(t, http.StatusOK, serve(h, http.MethodGet, "/v1/items/456").Code)
	assert.Equal(t, http.StatusCreated, serve(h, http.MethodPost, "/v1/items").Code)

	v, ok := metricValue(t, reg, "http_server_requests_total", map[string]string{
		"service": "svc", "route": "GET /v1/items/{id}", "method": "GET", "code": "200",
	})
	require.True(t, ok, "série com route = pattern deve existir")
	assert.EqualValues(t, 2, v, "as duas chamadas compartilham o mesmo rótulo de rota")

	v, ok = metricValue(t, reg, "http_server_requests_total", map[string]string{
		"service": "svc", "route": "POST /v1/items", "method": "POST", "code": "201",
	})
	require.True(t, ok)
	assert.EqualValues(t, 1, v)

	n, ok := metricValue(t, reg, "http_server_request_duration_seconds", map[string]string{
		"service": "svc", "route": "GET /v1/items/{id}", "method": "GET",
	})
	require.True(t, ok)
	assert.EqualValues(t, 2, n, "histograma conta as duas requisições")

	// Nenhuma série pode carregar o path cru.
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				assert.NotContains(t, lp.GetValue(), "123", "path cru vazou para o rótulo %s", lp.GetName())
			}
		}
	}
}

func TestInstrumentUnmatchedRoute(t *testing.T) {
	captureLogs(t)
	reg := prometheus.NewRegistry()
	h := Instrument("svc", reg, newTestMux())

	assert.Equal(t, http.StatusNotFound, serve(h, http.MethodGet, "/nao/existe/1").Code)
	assert.Equal(t, http.StatusNotFound, serve(h, http.MethodGet, "/nao/existe/2").Code)
	assert.Equal(t, http.StatusMethodNotAllowed, serve(h, http.MethodDelete, "/v1/items/9").Code)

	v, ok := metricValue(t, reg, "http_server_requests_total", map[string]string{
		"route": "unmatched", "method": "GET", "code": "404",
	})
	require.True(t, ok)
	assert.EqualValues(t, 2, v)

	_, ok = metricValue(t, reg, "http_server_requests_total", map[string]string{
		"route": "unmatched", "method": "DELETE", "code": "405",
	})
	assert.True(t, ok, "405 também é unmatched")
}

func TestInstrumentMethodCardinality(t *testing.T) {
	captureLogs(t)
	reg := prometheus.NewRegistry()
	h := Instrument("svc", reg, newTestMux())

	serve(h, "FOOBAR", "/v1/items/1")
	_, ok := metricValue(t, reg, "http_server_requests_total", map[string]string{"method": "OTHER"})
	assert.True(t, ok, "método fora do padrão vira OTHER")
	_, ok = metricValue(t, reg, "http_server_requests_total", map[string]string{"method": "FOOBAR"})
	assert.False(t, ok)
}

func TestInstrumentImplicitOK(t *testing.T) {
	captureLogs(t)
	reg := prometheus.NewRegistry()
	h := Instrument("svc", reg, newTestMux())

	assert.Equal(t, http.StatusOK, serve(h, http.MethodGet, "/empty").Code)
	_, ok := metricValue(t, reg, "http_server_requests_total", map[string]string{"route": "GET /empty", "code": "200"})
	assert.True(t, ok, "handler que não escreve nada conta como 200")
}

func TestInstrumentRequestID(t *testing.T) {
	logs := captureLogs(t)
	h := Instrument("svc", prometheus.NewRegistry(), newTestMux())

	t.Run("gera quando não vem", func(t *testing.T) {
		rec := serve(h, http.MethodGet, "/v1/items/1")
		id := rec.Header().Get(contracts.HeaderRequestID)
		assert.NotEmpty(t, id)
		assert.NotEqual(t, id, serve(h, http.MethodGet, "/v1/items/1").Header().Get(contracts.HeaderRequestID))
	})

	t.Run("reaproveita o do cliente", func(t *testing.T) {
		rec := serve(h, http.MethodGet, "/v1/items/1", contracts.HeaderRequestID, "req-abc.123:xyz")
		assert.Equal(t, "req-abc.123:xyz", rec.Header().Get(contracts.HeaderRequestID))

		line := logs.lastLog(t, "inside handler")
		require.NotNil(t, line)
		assert.Equal(t, "req-abc.123:xyz", line["request_id"], "o logger do ctx carrega o request_id")
	})

	t.Run("descarta o do cliente se for suspeito", func(t *testing.T) {
		for _, bad := range []string{"tem espaço", `aspas"`, strings.Repeat("a", 129), "quebra\x01linha"} {
			rec := serve(h, http.MethodGet, "/v1/items/1", contracts.HeaderRequestID, bad)
			got := rec.Header().Get(contracts.HeaderRequestID)
			assert.NotEqual(t, bad, got)
			assert.NotEmpty(t, got)
		}
	})

	t.Run("também em respostas de erro e 404", func(t *testing.T) {
		assert.NotEmpty(t, serve(h, http.MethodGet, "/nada").Header().Get(contracts.HeaderRequestID))
		assert.NotEmpty(t, serve(h, http.MethodGet, "/boom").Header().Get(contracts.HeaderRequestID))
	})
}

func TestRequestIDFrom(t *testing.T) {
	captureLogs(t)
	var got string
	h := Instrument("svc", prometheus.NewRegistry(), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = RequestIDFrom(r.Context())
	}))
	rec := serve(h, http.MethodGet, "/", contracts.HeaderRequestID, "rid-1")
	assert.Equal(t, "rid-1", got)
	assert.Equal(t, "rid-1", rec.Header().Get(contracts.HeaderRequestID))
	assert.Equal(t, "", RequestIDFrom(context.Background()))
}

func TestInstrumentPanicBecomes500(t *testing.T) {
	logs := captureLogs(t)
	reg := prometheus.NewRegistry()
	h := Instrument("svc", reg, newTestMux())

	rec := serve(h, http.MethodGet, "/boom")
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotEmpty(t, rec.Header().Get(contracts.HeaderRequestID))
	var body contracts.ErrorBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, contracts.CodeInternal, body.Error.Code)
	assert.NotContains(t, rec.Body.String(), "kaboom", "o motivo do panic não vaza para o cliente")

	v, ok := metricValue(t, reg, "http_server_requests_total", map[string]string{
		"route": "GET /boom", "method": "GET", "code": "500",
	})
	require.True(t, ok)
	assert.EqualValues(t, 1, v)

	line := logs.findLog(t, "panic serving request")
	require.NotNil(t, line, "o panic deve ser logado")
	assert.Equal(t, "ERROR", line["level"])
	assert.Equal(t, "kaboom", line["panic"])
	assert.Contains(t, line["stack"], "goroutine")
	assert.NotEmpty(t, line["request_id"])

	// O handler continua servindo depois do panic.
	assert.Equal(t, http.StatusOK, serve(h, http.MethodGet, "/v1/items/1").Code)
}

func TestInstrumentPanicAfterResponseStartedAbortsConnection(t *testing.T) {
	captureLogs(t)
	reg := prometheus.NewRegistry()
	h := Instrument("svc", reg, newTestMux())

	assert.PanicsWithValue(t, http.ErrAbortHandler, func() {
		serve(h, http.MethodGet, "/boom-late")
	})
	_, ok := metricValue(t, reg, "http_server_requests_total", map[string]string{"route": "GET /boom-late", "code": "499"})
	assert.True(t, ok)
}

func TestInstrumentRepanicsErrAbortHandler(t *testing.T) {
	captureLogs(t)
	h := Instrument("svc", prometheus.NewRegistry(), newTestMux())
	assert.PanicsWithValue(t, http.ErrAbortHandler, func() {
		serve(h, http.MethodGet, "/abort")
	})
}

func TestInstrumentTwiceOnSameRegistry(t *testing.T) {
	captureLogs(t)
	reg := prometheus.NewRegistry()

	var h1, h2 http.Handler
	require.NotPanics(t, func() {
		h1 = Instrument("svc", reg, newTestMux())
		h2 = Instrument("svc", reg, newTestMux())
	})

	serve(h1, http.MethodGet, "/v1/items/1")
	serve(h2, http.MethodGet, "/v1/items/2")

	v, ok := metricValue(t, reg, "http_server_requests_total", map[string]string{"route": "GET /v1/items/{id}"})
	require.True(t, ok)
	assert.EqualValues(t, 2, v, "os dois handlers compartilham o mesmo coletor")
}

func TestInstrumentNilRegisterer(t *testing.T) {
	captureLogs(t)
	h := Instrument("svc", nil, newTestMux())
	assert.Equal(t, http.StatusOK, serve(h, http.MethodGet, "/v1/items/1").Code)
}

func TestInstrumentTracing(t *testing.T) {
	logs := captureLogs(t)
	resetOTel(t)
	_, err := SetupTracing(context.Background(), "svc", "", 1) // instala o propagador
	require.NoError(t, err)

	recorder := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))

	h := Instrument("svc", prometheus.NewRegistry(), newTestMux())
	const parentTrace = "4bf92f3577b34da6a3c521e5e5cc0b64"
	rec := serve(h, http.MethodGet, "/v1/items/42",
		"traceparent", "00-"+parentTrace+"-00f067aa0a6e3c33-01")
	require.Equal(t, http.StatusOK, rec.Code)

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	span := spans[0]
	assert.Equal(t, trace.SpanKindServer, span.SpanKind())
	assert.Equal(t, "GET /v1/items/{id}", span.Name(), "o nome do span usa o pattern, não o path cru")
	assert.Equal(t, parentTrace, span.SpanContext().TraceID().String(), "continua o trace do chamador")

	var requestID string
	for _, kv := range span.Attributes() {
		if string(kv.Key) == "request.id" {
			requestID = kv.Value.AsString()
		}
	}
	assert.Equal(t, rec.Header().Get(contracts.HeaderRequestID), requestID)

	line := logs.findLog(t, "inside handler")
	require.NotNil(t, line)
	assert.Equal(t, parentTrace, line["trace_id"], "o log dentro do handler carrega o trace_id")
	assert.Equal(t, span.SpanContext().SpanID().String(), line["span_id"])
}

func TestInstrumentPanicMarksSpanAsError(t *testing.T) {
	captureLogs(t)
	resetOTel(t)
	recorder := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))

	h := Instrument("svc", prometheus.NewRegistry(), newTestMux())
	require.Equal(t, http.StatusInternalServerError, serve(h, http.MethodGet, "/boom").Code)

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	assert.Equal(t, "Error", spans[0].Status().Code.String())
	assert.NotEmpty(t, spans[0].Events(), "o panic é registrado como evento de erro")
}

func TestInstrumentDebugAccessLog(t *testing.T) {
	logs := captureLogs(t) // nível debug
	h := Instrument("svc", prometheus.NewRegistry(), newTestMux())
	serve(h, http.MethodGet, "/v1/items/7")

	line := logs.findLog(t, "http request")
	require.NotNil(t, line)
	assert.Equal(t, "GET /v1/items/{id}", line["route"])
	assert.EqualValues(t, 200, line["status"])
	assert.Contains(t, line, "duration_ms")
}

// ---------------------------------------------------------------- cliente e servidor

func TestNewHTTPClientPlainPropagatesTrace(t *testing.T) {
	resetOTel(t)
	_, err := SetupTracing(context.Background(), "svc", "", 1) // propagador global
	require.NoError(t, err)
	otel.SetTracerProvider(sdktrace.NewTracerProvider())

	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("traceparent")
	}))
	t.Cleanup(srv.Close)

	client := NewHTTPClient(nil, 3*time.Second)
	assert.Equal(t, 3*time.Second, client.Timeout)

	ctx, span := otel.Tracer("test").Start(context.Background(), "caller")
	defer span.End()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	select {
	case tp := <-got:
		assert.Contains(t, tp, span.SpanContext().TraceID().String(), "o traceparent leva o trace do chamador")
	case <-time.After(2 * time.Second):
		t.Fatal("servidor não recebeu a requisição")
	}
}

func TestNewHTTPClientTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	client := NewHTTPClient(nil, 100*time.Millisecond)
	resp, err := client.Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	var netErr interface{ Timeout() bool }
	require.True(t, errors.As(err, &netErr) && netErr.Timeout(), "erro deveria ser de timeout: %v", err)
}

func TestNewServerDefaults(t *testing.T) {
	captureLogs(t)
	h := http.NewServeMux()
	srv := NewServer(":1234", h, nil)

	assert.Equal(t, ":1234", srv.Addr)
	assert.Same(t, h, srv.Handler)
	assert.Nil(t, srv.TLSConfig)
	assert.Greater(t, srv.ReadHeaderTimeout, time.Duration(0))
	assert.Greater(t, srv.ReadTimeout, time.Duration(0))
	assert.Greater(t, srv.IdleTimeout, time.Duration(0))
	assert.NotNil(t, srv.ErrorLog)
}

func TestStatusWriterKeepsFlusherAndInformational(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: rec}

	sw.WriteHeader(http.StatusEarlyHints) // 1xx não fecha a resposta
	assert.False(t, sw.wrote)
	sw.Flush()
	assert.True(t, sw.wrote)
	assert.Equal(t, http.StatusOK, sw.statusCode())
	assert.Same(t, rec, sw.Unwrap())

	// O primeiro status vence.
	sw2 := &statusWriter{ResponseWriter: httptest.NewRecorder()}
	sw2.WriteHeader(http.StatusTeapot)
	sw2.WriteHeader(http.StatusOK)
	assert.Equal(t, http.StatusTeapot, sw2.statusCode())
}

// ---------------------------------------------------------------- ClientOptions

// newTLSH2Server sobe um servidor TLS com HTTP/2 que conta as conexões aceitas
// e devolve o protocolo da requisição.
func newTLSH2Server(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, &conns
}

func getBody(t *testing.T, c *http.Client, url string) string {
	t.Helper()
	resp, err := c.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

func TestClientOptionsHTTP1Only(t *testing.T) {
	srv, _ := newTLSH2Server(t)
	tlsCfg := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}} //nolint:gosec // servidor de teste

	assert.Equal(t, "HTTP/2.0", getBody(t, NewHTTPClient(tlsCfg, 3*time.Second), srv.URL), "padrão negocia HTTP/2")

	c := NewHTTPClientWithOptions(tlsCfg, 3*time.Second, ClientOptions{HTTP1Only: true})
	assert.Equal(t, "HTTP/1.1", getBody(t, c, srv.URL), "HTTP1Only força HTTP/1.1 mesmo com h2 no NextProtos")
}

func TestClientOptionsMaxConnAgeRenewsConnections(t *testing.T) {
	srv, conns := newTLSH2Server(t)
	tlsCfg := &tls.Config{InsecureSkipVerify: true} //nolint:gosec // servidor de teste

	// Sem MaxConnAge, uma conexão HTTP/2 serve todas as requisições sequenciais.
	plain := NewHTTPClient(tlsCfg, 3*time.Second)
	for range 5 {
		getBody(t, plain, srv.URL)
		time.Sleep(20 * time.Millisecond)
	}
	assert.Equal(t, int32(1), conns.Load())

	// Com MaxConnAge, passado o prazo a próxima requisição abre conexão nova.
	conns.Store(0)
	aged := NewHTTPClientWithOptions(tlsCfg, 3*time.Second, ClientOptions{MaxConnAge: 50 * time.Millisecond})
	getBody(t, aged, srv.URL)
	getBody(t, aged, srv.URL)
	assert.Equal(t, int32(1), conns.Load(), "dentro do prazo reaproveita a conexão")
	time.Sleep(80 * time.Millisecond)
	getBody(t, aged, srv.URL)
	assert.Equal(t, int32(2), conns.Load(), "depois do prazo renova a conexão")
	aged.CloseIdleConnections()
}
