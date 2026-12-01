package platform

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// readinessTimeout é o tempo máximo de cada verificação do /readyz.
const readinessTimeout = 2 * time.Second

// Ops serve os endpoints operacionais de um serviço, em HTTP simples:
//
//	GET /metrics  métricas do Prometheus
//	GET /healthz  o processo está vivo (sempre 200)
//	GET /readyz   as dependências estão ok (200) ou não (503)
type Ops struct {
	reg      *prometheus.Registry
	draining atomic.Bool

	mu     sync.RWMutex
	checks []readinessCheck
}

type readinessCheck struct {
	name string
	fn   func(ctx context.Context) error
}

// NewOps cria o Ops que expõe reg em /metrics. Com reg nil cria um registry
// novo (com os collectors de Go e do processo).
func NewOps(reg *prometheus.Registry) *Ops {
	if reg == nil {
		reg = NewRegistry()
	}
	return &Ops{reg: reg}
}

// AddReadiness registra uma verificação de dependência para o /readyz (ex.:
// "db", "kafka"). check deve respeitar o contexto, que expira em 2s. Registrar
// de novo um nome existente substitui a verificação anterior.
func (o *Ops) AddReadiness(name string, check func(ctx context.Context) error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := range o.checks {
		if o.checks[i].name == name {
			o.checks[i].fn = check
			return
		}
	}
	o.checks = append(o.checks, readinessCheck{name: name, fn: check})
}

// MarkDraining faz o /readyz passar a responder 503. O runner chama isso assim
// que recebe SIGTERM, para que balanceadores parem de mandar tráfego enquanto o
// serviço termina o que estava em andamento.
func (o *Ops) MarkDraining() { o.draining.Store(true) }

// Handler devolve o handler com /metrics, /healthz e /readyz.
func (o *Ops) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(o.reg, promhttp.HandlerOpts{Registry: o.reg}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", o.readyz)
	return mux
}

type readyResponse struct {
	Status string            `json:"status"` // "ok" ou "fail"
	Checks map[string]string `json:"checks"` // "ok", "timeout" ou "error: <motivo>"
}

func (o *Ops) readyz(w http.ResponseWriter, r *http.Request) {
	if o.draining.Load() {
		WriteJSON(w, http.StatusServiceUnavailable, readyResponse{
			Status: "fail",
			Checks: map[string]string{"shutdown": "draining"},
		})
		return
	}

	o.mu.RLock()
	checks := append([]readinessCheck(nil), o.checks...)
	o.mu.RUnlock()

	// As verificações rodam em paralelo: o /readyz demora no máximo ~2s.
	results := make([]string, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = runCheck(r.Context(), c.fn)
		}()
	}
	wg.Wait()

	resp := readyResponse{Status: "ok", Checks: make(map[string]string, len(checks))}
	for i, c := range checks {
		resp.Checks[c.name] = results[i]
		if results[i] != "ok" {
			resp.Status = "fail"
		}
	}
	status := http.StatusOK
	if resp.Status != "ok" {
		status = http.StatusServiceUnavailable
	}
	WriteJSON(w, status, resp)
}

// runCheck executa fn com timeout de readinessTimeout e traduz o resultado.
// Uma verificação que ignora o contexto e trava continua em segundo plano até
// retornar, mas o /readyz não espera por ela.
func runCheck(parent context.Context, fn func(ctx context.Context) error) string {
	ctx, cancel := context.WithTimeout(parent, readinessTimeout)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				done <- fmt.Errorf("panic: %v", rec)
			}
		}()
		done <- fn(ctx)
	}()

	select {
	case err := <-done:
		switch {
		case err == nil:
			return "ok"
		case errors.Is(err, context.DeadlineExceeded):
			return "timeout"
		default:
			return "error: " + err.Error()
		}
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "timeout"
		}
		return "error: " + ctx.Err().Error()
	}
}
