package platform

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	// shutdownTimeout é o prazo do encerramento gracioso dos servidores HTTP.
	shutdownTimeout = 10 * time.Second
	// tracingShutdownTimeout é o prazo para o flush final dos spans.
	tracingShutdownTimeout = 5 * time.Second
)

// App é o que Run entrega ao serviço: configuração, logger, registry de
// métricas e o servidor de operações já em execução.
type App struct {
	Name     string
	Config   Common
	Logger   *slog.Logger
	Registry *prometheus.Registry // já com collectors de Go e do processo
	Ops      *Ops
}

// Run é o ponto de entrada de todo serviço. Ele:
//
//  1. carrega a configuração comum (LoadCommon) e instala o logger JSON como
//     padrão do slog;
//  2. configura o tracing e cria o registry de métricas;
//  3. sobe o Ops (/metrics, /healthz, /readyz) numa goroutine;
//  4. chama fn com um contexto cancelado em SIGINT/SIGTERM (nesse momento o
//     /readyz já passa a responder 503);
//  5. quando fn retorna, encerra o Ops e o tracing (flush de até 5s).
//
// Se fn devolver um erro que não seja context.Canceled, ou se o Ops não
// conseguir subir, o erro é logado e o processo sai com código 1.
func Run(name string, fn func(ctx context.Context, app *App) error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, name, fn)
	stop()
	if code != 0 {
		os.Exit(code)
	}
}

// run é o corpo de Run, separado para ser testável: recebe o contexto pai em
// vez de ouvir sinais e devolve o código de saída em vez de chamar os.Exit.
func run(parent context.Context, name string, fn func(ctx context.Context, app *App) error) int {
	cfg := LoadCommon(name)
	logger := NewLogger(cfg.ServiceName, cfg.LogLevel)
	slog.SetDefault(logger)

	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	shutdownTracing, err := SetupTracing(ctx, cfg.ServiceName, cfg.OTLPEndpoint, cfg.SampleRatio)
	if err != nil {
		logger.Error("setup tracing", "error", err.Error())
		return 1
	}

	registry := NewRegistry()
	app := &App{Name: name, Config: cfg, Logger: logger, Registry: registry, Ops: NewOps(registry)}

	// O Ops tem ciclo de vida próprio: continua de pé enquanto fn encerra o
	// serviço depois do sinal, e só cai quando fn retorna.
	opsCtx, stopOps := context.WithCancel(context.Background())
	var opsFailed atomic.Bool
	opsDone := make(chan struct{})
	go func() {
		defer close(opsDone)
		srv := NewServer(cfg.OpsAddr, app.Ops.Handler(), nil)
		if err := Serve(opsCtx, logger, srv); err != nil {
			opsFailed.Store(true)
			logger.Error("ops server failed", "error", err.Error())
			cancel() // sem health/metrics o serviço não deve continuar
		}
	}()
	stopDraining := context.AfterFunc(ctx, app.Ops.MarkDraining)
	defer stopDraining()

	logger.Info("service starting",
		"http_addr", cfg.HTTPAddr, "ops_addr", cfg.OpsAddr,
		"tls", cfg.TLS.Enabled, "tracing", cfg.OTLPEndpoint != "")

	code := 0
	if err := fn(ctx, app); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("service failed", "error", err.Error())
		code = 1
	}

	logger.Info("service shutting down")
	stopOps()
	<-opsDone
	if opsFailed.Load() {
		code = 1
	}

	tctx, tcancel := context.WithTimeout(context.Background(), tracingShutdownTimeout)
	defer tcancel()
	if err := shutdownTracing(tctx); err != nil {
		logger.Warn("tracing shutdown", "error", err.Error())
	}
	return code
}

// ServerTLS devolve a configuração mTLS de servidor, ou nil, nil se o TLS
// estiver desligado (TLS_ENABLED=false).
func (a *App) ServerTLS() (*tls.Config, error) {
	if !a.Config.TLS.Enabled {
		return nil, nil
	}
	return ServerTLS(a.Config.TLS)
}

// ClientTLS devolve a configuração mTLS de cliente para falar com serverName,
// ou nil, nil se o TLS estiver desligado.
func (a *App) ClientTLS(serverName string) (*tls.Config, error) {
	if !a.Config.TLS.Enabled {
		return nil, nil
	}
	return ClientTLS(a.Config.TLS, serverName)
}

// RequirePeers é o RequirePeers do pacote com enabled = TLS_ENABLED.
func (a *App) RequirePeers(allowed ...string) func(http.Handler) http.Handler {
	return RequirePeers(a.Config.TLS.Enabled, allowed...)
}

// HTTPClient cria um cliente HTTP para chamar outro serviço, com mTLS quando
// habilitado. Veja ClientTLS para o significado de serverName.
//
// HTTP_CLIENT_HTTP1_ONLY (bool) e HTTP_CLIENT_MAX_CONN_AGE (duração) ligam as
// ClientOptions, para o tráfego se espalhar pelas réplicas de um Service do
// Kubernetes (ambos desligados por padrão).
func (a *App) HTTPClient(serverName string, timeout time.Duration) (*http.Client, error) {
	tlsCfg, err := a.ClientTLS(serverName)
	if err != nil {
		return nil, fmt.Errorf("client tls: %w", err)
	}
	return NewHTTPClientWithOptions(tlsCfg, timeout, ClientOptions{
		HTTP1Only:  EnvBool("HTTP_CLIENT_HTTP1_ONLY", false),
		MaxConnAge: EnvDuration("HTTP_CLIENT_MAX_CONN_AGE", 0),
	}), nil
}

// ServeAPI serve h em HTTPAddr (HTTPS com mTLS se habilitado), envolvido por
// Instrument, e bloqueia até ctx ser cancelado; então encerra graciosamente
// (até 10s). Devolve nil num encerramento limpo.
func (a *App) ServeAPI(ctx context.Context, h http.Handler) error {
	tlsCfg, err := a.ServerTLS()
	if err != nil {
		return fmt.Errorf("server tls: %w", err)
	}
	srv := NewServer(a.Config.HTTPAddr, Instrument(a.Config.ServiceName, a.Registry, h), tlsCfg)
	return Serve(ctx, a.Logger, srv)
}

// Serve inicia os servidores (com TLS os que tiverem TLSConfig) e bloqueia até
// ctx ser cancelado ou algum deles falhar. Em seguida encerra todos
// graciosamente, com prazo de 10s (depois disso fecha as conexões à força), e
// devolve o primeiro erro de execução, se houve. Um encerramento por ctx
// devolve nil.
//
// Todos os endereços são abertos antes de qualquer servidor iniciar: se um
// bind falhar, nenhum servidor sobe.
func Serve(ctx context.Context, logger *slog.Logger, servers ...*http.Server) error {
	if logger == nil {
		logger = slog.Default()
	}
	if len(servers) == 0 {
		return errors.New("serve: no servers")
	}

	listeners := make([]net.Listener, 0, len(servers))
	closeAll := func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}
	for _, srv := range servers {
		if srv.Addr == "" {
			closeAll()
			return errors.New("serve: server has no address")
		}
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", srv.Addr)
		if err != nil {
			closeAll()
			return fmt.Errorf("listen on %s: %w", srv.Addr, err)
		}
		listeners = append(listeners, ln)
	}

	errCh := make(chan error, len(servers))
	for i, srv := range servers {
		ln := listeners[i]
		logger.Info("http server listening", "addr", ln.Addr().String(), "tls", srv.TLSConfig != nil)
		go func() {
			var err error
			if srv.TLSConfig != nil {
				err = srv.ServeTLS(ln, "", "")
			} else {
				err = srv.Serve(ln)
			}
			_ = ln.Close() // ServeTLS pode retornar por erro de certificado sem fechar
			if errors.Is(err, http.ErrServerClosed) {
				err = nil
			}
			errCh <- err
		}()
	}

	var serveErr error
	remaining := len(servers)
	select {
	case <-ctx.Done():
	case err := <-errCh:
		remaining--
		if err != nil {
			serveErr = fmt.Errorf("http server: %w", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := srv.Shutdown(shutdownCtx); err != nil {
				logger.Warn("graceful shutdown failed, closing connections", "addr", srv.Addr, "error", err.Error())
				_ = srv.Close()
			}
		}()
	}
	wg.Wait()

	for ; remaining > 0; remaining-- {
		if err := <-errCh; err != nil && serveErr == nil {
			serveErr = fmt.Errorf("http server: %w", err)
		}
	}
	return serveErr
}
