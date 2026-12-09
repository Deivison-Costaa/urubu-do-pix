package platform

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
)

func newTestApp(cfg Common) *App {
	reg := NewRegistry()
	return &App{
		Name:     cfg.ServiceName,
		Config:   cfg,
		Logger:   slog.Default(),
		Registry: reg,
		Ops:      NewOps(reg),
	}
}

// plainClient devolve um cliente sem keep-alive. Conexões ociosas ou "novas"
// (aceitas mas sem requisição, como as que o transporte abre de forma
// especulativa) seguram o Shutdown do servidor por até 5s; sem keep-alive os
// testes de encerramento ficam determinísticos.
func plainClient() *http.Client {
	return &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
}

func httpGetBody(t *testing.T, c *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := c.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(b)
}

// ---------------------------------------------------------------- run

// setRunEnv prepara o ambiente de um teste de run: Ops num endereço livre e
// nenhum tracing nem TLS.
func setRunEnv(t *testing.T) (opsAddr string) {
	t.Helper()
	captureLogs(t) // restaura o logger padrão ao fim, pois run troca o padrão do slog
	resetOTel(t)
	opsAddr = freeAddr(t)
	t.Setenv("OPS_ADDR", opsAddr)
	t.Setenv("SERVICE_NAME", "svc-test")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("TLS_ENABLED", "false")
	return opsAddr
}

func TestRunServesOpsAndExitsCleanly(t *testing.T) {
	opsAddr := setRunEnv(t)
	c := plainClient()

	var seen *App
	code := run(context.Background(), "fallback-name", func(ctx context.Context, app *App) error {
		seen = app
		app.Ops.AddReadiness("db", func(context.Context) error { return nil })
		waitHTTP(t, c, "http://"+opsAddr+"/healthz")

		status, body := httpGetBody(t, c, "http://"+opsAddr+"/healthz")
		assert.Equal(t, http.StatusOK, status)
		assert.JSONEq(t, `{"status":"ok"}`, body)

		status, body = httpGetBody(t, c, "http://"+opsAddr+"/readyz")
		assert.Equal(t, http.StatusOK, status)
		assert.JSONEq(t, `{"status":"ok","checks":{"db":"ok"}}`, body)

		status, body = httpGetBody(t, c, "http://"+opsAddr+"/metrics")
		assert.Equal(t, http.StatusOK, status)
		assert.Contains(t, body, "go_goroutines")
		assert.Contains(t, body, "process_")

		assert.NoError(t, ctx.Err(), "ctx só é cancelado por sinal")
		return nil
	})

	assert.Equal(t, 0, code)
	require.NotNil(t, seen)
	assert.Equal(t, "fallback-name", seen.Name)
	assert.Equal(t, "svc-test", seen.Config.ServiceName, "SERVICE_NAME tem precedência sobre o nome padrão")
	assert.NotNil(t, seen.Logger)
	assert.NotNil(t, seen.Registry)
	assert.NotNil(t, seen.Ops)

	// O Ops foi encerrado quando fn retornou.
	assertDown(t, c, "http://"+opsAddr+"/healthz", "o servidor de ops deve estar parado")
}

func TestRunSetsDefaultLogger(t *testing.T) {
	setRunEnv(t)
	before := slog.Default()
	run(context.Background(), "x", func(context.Context, *App) error {
		assert.NotSame(t, before, slog.Default(), "run instala o logger JSON como padrão")
		return nil
	})
}

func TestRunErrorExitsWithOne(t *testing.T) {
	opsAddr := setRunEnv(t)
	code := run(context.Background(), "x", func(context.Context, *App) error {
		return errors.New("boom")
	})
	assert.Equal(t, 1, code)
	assertDown(t, plainClient(), "http://"+opsAddr+"/healthz", "ops é encerrado também no caminho de erro")
}

func TestRunCanceledIsNotAnError(t *testing.T) {
	setRunEnv(t)
	code := run(context.Background(), "x", func(context.Context, *App) error {
		return fmt.Errorf("stopped: %w", context.Canceled)
	})
	assert.Equal(t, 0, code)
}

func TestRunDrainsReadinessOnCancel(t *testing.T) {
	opsAddr := setRunEnv(t)
	c := plainClient()
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()

	code := run(parent, "x", func(ctx context.Context, app *App) error {
		waitHTTP(t, c, "http://"+opsAddr+"/healthz")
		status, _ := httpGetBody(t, c, "http://"+opsAddr+"/readyz")
		assert.Equal(t, http.StatusOK, status)

		cancel() // simula SIGTERM
		<-ctx.Done()

		// O Ops continua de pé durante o encerramento, mas não está mais pronto.
		require.Eventually(t, func() bool {
			status, body := httpGetBody(t, c, "http://"+opsAddr+"/readyz")
			return status == http.StatusServiceUnavailable && assert.Contains(t, body, "draining")
		}, 3*time.Second, 10*time.Millisecond)
		status, _ = httpGetBody(t, c, "http://"+opsAddr+"/healthz")
		assert.Equal(t, http.StatusOK, status)
		return ctx.Err()
	})
	assert.Equal(t, 0, code, "cancelamento por sinal é encerramento normal")
}

func TestRunOpsPortInUseFails(t *testing.T) {
	setRunEnv(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })
	t.Setenv("OPS_ADDR", busy.Addr().String())

	// O limite de tempo só evita que um bug trave a suíte.
	parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	code := run(parent, "x", func(ctx context.Context, _ *App) error {
		<-ctx.Done()
		return ctx.Err()
	})
	assert.Equal(t, 1, code)
	assert.NoError(t, parent.Err(), "o contexto de fn deve ter sido cancelado pela falha do ops, não pelo timeout")
}

func TestRunInvalidTracingEndpointFails(t *testing.T) {
	setRunEnv(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "ftp://nope:21")
	called := false
	code := run(context.Background(), "x", func(context.Context, *App) error {
		called = true
		return nil
	})
	assert.Equal(t, 1, code)
	assert.False(t, called)
}

func TestRunWithTracingFlushesOnExit(t *testing.T) {
	setRunEnv(t)
	collector := newFakeCollector(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)

	code := run(context.Background(), "x", func(ctx context.Context, _ *App) error {
		_, span := otel.Tracer("test").Start(ctx, "work")
		span.End()
		return nil
	})
	assert.Equal(t, 0, code)

	paths, _ := collector.received()
	assert.NotEmpty(t, paths, "o shutdown do tracing faz flush dos spans pendentes")
}

// ---------------------------------------------------------------- ServeAPI

func TestServeAPIPlainHTTP(t *testing.T) {
	logs := captureLogs(t)
	addr := freeAddr(t)
	app := newTestApp(Common{ServiceName: "api-test", HTTPAddr: addr})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ping", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"pong": "yes"})
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- app.ServeAPI(ctx, mux) }()

	c := plainClient()
	waitHTTP(t, c, "http://"+addr+"/v1/ping")
	resp, err := c.Get("http://" + addr + "/v1/ping")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NotEmpty(t, resp.Header.Get("X-Request-Id"), "ServeAPI usa Instrument")

	v, ok := metricValue(t, app.Registry, "http_server_requests_total", map[string]string{
		"service": "api-test", "route": "GET /v1/ping", "code": "200",
	})
	require.True(t, ok)
	assert.GreaterOrEqual(t, v, 1.0)
	assert.NotNil(t, logs.findLog(t, "http server listening"))

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err, "encerramento por ctx é limpo")
	case <-time.After(5 * time.Second):
		t.Fatal("ServeAPI não retornou depois do cancelamento")
	}
	assertDown(t, c, "http://"+addr+"/v1/ping", "porta fechada depois do shutdown")
}

func TestServeAPIWithMTLS(t *testing.T) {
	captureLogs(t)
	pki := newTestPKI(t)
	addr := freeAddr(t)

	server := newTestApp(Common{ServiceName: "dict", HTTPAddr: addr, TLS: pki.issue(t, "dict")})
	mux := http.NewServeMux()
	mux.Handle("GET /who", server.RequirePeers("gateway", "psp-*")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, PeerIdentity(r))
	})))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- server.ServeAPI(ctx, mux) }()

	var clients []*http.Client
	newClient := func(cn string) *http.Client {
		app := newTestApp(Common{ServiceName: cn, TLS: pki.issue(t, cn)})
		c, err := app.HTTPClient("localhost", 3*time.Second)
		require.NoError(t, err)
		clients = append(clients, c)
		return c
	}
	url := "https://" + addr + "/who"

	psp := newClient("psp-a")
	waitHTTP(t, psp, url)
	status, body := httpGetBody(t, psp, url)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "psp-a", body)

	status, _ = httpGetBody(t, newClient("intruso"), url)
	assert.Equal(t, http.StatusForbidden, status)

	// HTTP simples numa porta TLS não funciona.
	resp, err := plainClient().Get("http://" + addr + "/who")
	if err == nil {
		defer resp.Body.Close()
		assert.NotEqual(t, http.StatusOK, resp.StatusCode)
	}

	// Conexões keep-alive ociosas dos clientes atrasariam o Shutdown.
	for _, c := range clients {
		c.CloseIdleConnections()
	}
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("ServeAPI não retornou depois do cancelamento")
	}
}

func TestServeAPIBadTLSConfig(t *testing.T) {
	captureLogs(t)
	app := newTestApp(Common{
		ServiceName: "x",
		HTTPAddr:    freeAddr(t),
		TLS:         TLSConfig{Enabled: true, CAFile: "/nao/existe", CertFile: "/nao/existe", KeyFile: "/nao/existe"},
	})
	err := app.ServeAPI(context.Background(), http.NewServeMux())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server tls")
}

// ---------------------------------------------------------------- acessores de TLS do App

func TestAppTLSDisabled(t *testing.T) {
	app := newTestApp(Common{ServiceName: "x", TLS: TLSConfig{Enabled: false, CAFile: "/ignorado"}})

	s, err := app.ServerTLS()
	assert.NoError(t, err)
	assert.Nil(t, s)

	c, err := app.ClientTLS("dict")
	assert.NoError(t, err)
	assert.Nil(t, c)

	client, err := app.HTTPClient("dict", 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, 2*time.Second, client.Timeout)

	called := false
	h := app.RequirePeers("so-o-gateway")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	assert.True(t, called, "sem TLS a checagem de CN é ignorada")
}

func TestAppTLSEnabled(t *testing.T) {
	pki := newTestPKI(t)
	app := newTestApp(Common{ServiceName: "psp-a", TLS: pki.issue(t, "psp-a")})

	s, err := app.ServerTLS()
	require.NoError(t, err)
	require.NotNil(t, s)

	c, err := app.ClientTLS("dict")
	require.NoError(t, err)
	require.NotNil(t, c)
	assert.Equal(t, "dict", c.ServerName)

	client, err := app.HTTPClient("dict", time.Second)
	require.NoError(t, err)
	assert.NotNil(t, client)

	// Arquivos ruins viram erro, não panic.
	bad := newTestApp(Common{ServiceName: "x", TLS: TLSConfig{Enabled: true}})
	_, err = bad.ServerTLS()
	assert.Error(t, err)
	_, err = bad.ClientTLS("")
	assert.Error(t, err)
	_, err = bad.HTTPClient("", time.Second)
	assert.Error(t, err)

	// Com TLS ligado e sem certificado de cliente, RequirePeers nega.
	denied := app.RequirePeers("psp-*")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("handler não deveria ser chamado")
	}))
	rec := httptest.NewRecorder()
	denied.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

// ---------------------------------------------------------------- Serve

func TestServeNoServers(t *testing.T) {
	assert.Error(t, Serve(context.Background(), nil))
}

func TestServeServerWithoutAddress(t *testing.T) {
	assert.Error(t, Serve(context.Background(), nil, &http.Server{}))
}

func TestServeBindFailureStartsNothing(t *testing.T) {
	captureLogs(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })

	okAddr := freeAddr(t)
	good := NewServer(okAddr, http.NewServeMux(), nil)
	bad := NewServer(busy.Addr().String(), http.NewServeMux(), nil)

	err = Serve(context.Background(), nil, good, bad)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listen")

	// O endereço do primeiro servidor não ficou preso.
	ln, err := net.Listen("tcp", okAddr)
	require.NoError(t, err)
	_ = ln.Close()
}

func TestServeReturnsRuntimeError(t *testing.T) {
	captureLogs(t)
	// Com TLSConfig sem certificados o ServeTLS falha logo após o bind.
	srv := NewServer(freeAddr(t), http.NewServeMux(), nil)
	srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS13}

	done := make(chan error, 1)
	go func() { done <- Serve(context.Background(), nil, srv) }()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "http server")
	case <-time.After(5 * time.Second):
		t.Fatal("Serve deveria retornar quando o servidor falha")
	}
}

func TestServeMultipleServersAndGracefulShutdown(t *testing.T) {
	captureLogs(t)
	addr1, addr2 := freeAddr(t), freeAddr(t)

	started := make(chan struct{})
	slow := http.NewServeMux()
	slow.HandleFunc("GET /slow", func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, "finished")
	})
	fast := http.NewServeMux()
	fast.HandleFunc("GET /fast", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, nil, NewServer(addr1, slow, nil), NewServer(addr2, fast, nil))
	}()

	c := plainClient()
	waitHTTP(t, c, "http://"+addr2+"/fast")
	status, body := httpGetBody(t, c, "http://"+addr2+"/fast")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "ok", body)

	// Uma requisição em andamento termina normalmente durante o shutdown.
	type result struct {
		status int
		body   string
		err    error
	}
	res := make(chan result, 1)
	go func() {
		resp, err := c.Get("http://" + addr1 + "/slow")
		if err != nil {
			res <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		res <- result{status: resp.StatusCode, body: string(b)}
	}()
	<-started
	cancel()

	select {
	case r := <-res:
		require.NoError(t, r.err)
		assert.Equal(t, http.StatusOK, r.status)
		assert.Equal(t, "finished", r.body, "o shutdown espera a requisição em andamento")
	case <-time.After(5 * time.Second):
		t.Fatal("requisição em andamento não terminou")
	}
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve não retornou")
	}

	for _, addr := range []string{addr1, addr2} {
		assertDown(t, c, "http://"+addr+"/fast", "porta %s deve estar fechada", addr)
	}
}
