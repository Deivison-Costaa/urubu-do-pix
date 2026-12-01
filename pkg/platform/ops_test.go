package platform

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type readyBody struct {
	Status string            `json:"status"`
	Checks map[string]string `json:"checks"`
}

func getReady(t *testing.T, o *Ops) (int, readyBody) {
	t.Helper()
	rec := httptest.NewRecorder()
	o.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var body readyBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "body: %s", rec.Body.String())
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	return rec.Code, body
}

func TestOpsHealthz(t *testing.T) {
	o := NewOps(prometheus.NewRegistry())
	o.AddReadiness("db", func(context.Context) error { return errors.New("down") })

	rec := httptest.NewRecorder()
	o.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusOK, rec.Code, "healthz não depende das verificações")
	assert.JSONEq(t, `{"status":"ok"}`, rec.Body.String())
}

func TestOpsReadyzNoChecks(t *testing.T) {
	code, body := getReady(t, NewOps(prometheus.NewRegistry()))
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "ok", body.Status)
	assert.Empty(t, body.Checks)
}

func TestOpsReadyzAllOK(t *testing.T) {
	o := NewOps(prometheus.NewRegistry())
	o.AddReadiness("db", func(context.Context) error { return nil })
	o.AddReadiness("kafka", func(context.Context) error { return nil })

	code, body := getReady(t, o)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, readyBody{Status: "ok", Checks: map[string]string{"db": "ok", "kafka": "ok"}}, body)
}

func TestOpsReadyzFailing(t *testing.T) {
	o := NewOps(prometheus.NewRegistry())
	o.AddReadiness("db", func(context.Context) error { return nil })
	o.AddReadiness("redis", func(context.Context) error { return errors.New("connection refused") })

	code, body := getReady(t, o)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "fail", body.Status)
	assert.Equal(t, "ok", body.Checks["db"])
	assert.Equal(t, "error: connection refused", body.Checks["redis"])
}

func TestOpsReadyzCheckPanic(t *testing.T) {
	o := NewOps(prometheus.NewRegistry())
	o.AddReadiness("bad", func(context.Context) error { panic("oops") })

	code, body := getReady(t, o)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "error: panic: oops", body.Checks["bad"])
}

func TestOpsReadyzTimeout(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	o := NewOps(prometheus.NewRegistry())
	o.AddReadiness("db", func(context.Context) error { return nil })
	// Respeita o contexto: devolve quando o prazo de 2s estoura.
	o.AddReadiness("kafka", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	// Ignora o contexto e trava: o /readyz não pode esperar por ela.
	o.AddReadiness("stuck", func(context.Context) error {
		<-release
		return nil
	})

	start := time.Now()
	code, body := getReady(t, o)
	elapsed := time.Since(start)

	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "fail", body.Status)
	assert.Equal(t, "ok", body.Checks["db"])
	assert.Equal(t, "timeout", body.Checks["kafka"])
	assert.Equal(t, "timeout", body.Checks["stuck"])
	assert.GreaterOrEqual(t, elapsed, readinessTimeout-100*time.Millisecond)
	assert.Less(t, elapsed, readinessTimeout+1500*time.Millisecond, "as verificações rodam em paralelo, não somam")
}

func TestOpsReadyzRecovers(t *testing.T) {
	var healthy bool
	o := NewOps(prometheus.NewRegistry())
	o.AddReadiness("db", func(context.Context) error {
		if healthy {
			return nil
		}
		return errors.New("not yet")
	})

	code, _ := getReady(t, o)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	healthy = true
	code, _ = getReady(t, o)
	assert.Equal(t, http.StatusOK, code)
}

func TestOpsAddReadinessReplacesSameName(t *testing.T) {
	o := NewOps(prometheus.NewRegistry())
	o.AddReadiness("db", func(context.Context) error { return errors.New("old") })
	o.AddReadiness("db", func(context.Context) error { return nil })

	code, body := getReady(t, o)
	assert.Equal(t, http.StatusOK, code)
	assert.Len(t, body.Checks, 1)
}

func TestOpsDraining(t *testing.T) {
	o := NewOps(prometheus.NewRegistry())
	o.AddReadiness("db", func(context.Context) error { return nil })
	code, _ := getReady(t, o)
	require.Equal(t, http.StatusOK, code)

	o.MarkDraining()
	code, body := getReady(t, o)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "fail", body.Status)
	assert.Equal(t, "draining", body.Checks["shutdown"])

	rec := httptest.NewRecorder()
	o.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusOK, rec.Code, "vivo mesmo drenando")
}

func TestOpsMetrics(t *testing.T) {
	reg := NewRegistry()
	counter := prometheus.NewCounter(prometheus.CounterOpts{Name: "plat_test_total", Help: "teste"})
	reg.MustRegister(counter)
	counter.Add(3)

	o := NewOps(reg)
	rec := httptest.NewRecorder()
	o.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Content-Type"), "text/plain")
	body := rec.Body.String()
	assert.Contains(t, body, "plat_test_total 3")
	assert.Contains(t, body, "go_goroutines", "collector do runtime Go")
	assert.Contains(t, body, "process_", "collector do processo")

	// Chamar Handler() mais de uma vez no mesmo registry não pode dar panic.
	require.NotPanics(t, func() { o.Handler() })
}

func TestOpsNilRegistry(t *testing.T) {
	o := NewOps(nil)
	rec := httptest.NewRecorder()
	o.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "go_goroutines")
}

func TestOpsOnlyGET(t *testing.T) {
	o := NewOps(prometheus.NewRegistry())
	for _, path := range []string{"/metrics", "/healthz", "/readyz"} {
		rec := httptest.NewRecorder()
		o.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, path)
	}
	rec := httptest.NewRecorder()
	o.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/outra", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestRegisterOrReuse(t *testing.T) {
	reg := prometheus.NewRegistry()
	first := RegisterOrReuse(reg, prometheus.NewCounter(prometheus.CounterOpts{Name: "reuse_total", Help: "h"}))
	second := RegisterOrReuse(reg, prometheus.NewCounter(prometheus.CounterOpts{Name: "reuse_total", Help: "h"}))
	assert.Same(t, first, second, "devolve o coletor já registrado")

	first.Inc()
	v, ok := metricValue(t, reg, "reuse_total", nil)
	require.True(t, ok)
	assert.EqualValues(t, 1, v)

	unregistered := RegisterOrReuse(nil, prometheus.NewCounter(prometheus.CounterOpts{Name: "x_total", Help: "h"}))
	assert.NotNil(t, unregistered, "registerer nil devolve o coletor sem registrar")
}

func TestRegisterOrReuseInconsistentDoesNotPanic(t *testing.T) {
	captureLogs(t)
	reg := prometheus.NewRegistry()
	RegisterOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{Name: "clash_total", Help: "h"}, []string{"a"}))
	require.NotPanics(t, func() {
		c := RegisterOrReuse(reg, prometheus.NewCounterVec(prometheus.CounterOpts{Name: "clash_total", Help: "h"}, []string{"b"}))
		assert.NotNil(t, c)
	})
}
