package platform

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

func TestSetupTracingNoEndpoint(t *testing.T) {
	resetOTel(t)

	shutdown, err := SetupTracing(context.Background(), "svc", "", 1.0)
	require.NoError(t, err)
	require.NotNil(t, shutdown)
	assert.NoError(t, shutdown(context.Background()))

	// Mesmo sem exportação o propagador global está instalado.
	fields := otel.GetTextMapPropagator().Fields()
	assert.Contains(t, fields, "traceparent")
	assert.Contains(t, fields, "baggage")

	// O tracer provider noop não grava spans, mas não quebra quem os cria.
	_, span := otel.Tracer("test").Start(context.Background(), "op")
	assert.False(t, span.IsRecording())
	span.End()
}

func TestSetupTracingNoEndpointKeepsParentContext(t *testing.T) {
	resetOTel(t)
	_, err := SetupTracing(context.Background(), "svc", "  ", 1.0) // só espaços = vazio
	require.NoError(t, err)

	// Um traceparent recebido continua válido pelo serviço mesmo sem exportar.
	parent := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3},
		SpanID:     trace.SpanID{4, 5, 6},
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), parent)
	_, span := otel.Tracer("test").Start(ctx, "op")
	defer span.End()
	assert.Equal(t, parent.TraceID(), span.SpanContext().TraceID())
}

// fakeCollector é um coletor OTLP/HTTP mínimo que guarda os corpos recebidos.
type fakeCollector struct {
	*httptest.Server
	mu     sync.Mutex
	paths  []string
	bodies [][]byte
}

func newFakeCollector(t *testing.T) *fakeCollector {
	t.Helper()
	c := &fakeCollector{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.paths = append(c.paths, r.URL.Path)
		c.bodies = append(c.bodies, body)
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *fakeCollector) received() (paths []string, bodies [][]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.paths...), append([][]byte(nil), c.bodies...)
}

func TestSetupTracingExportsToCollector(t *testing.T) {
	resetOTel(t)
	collector := newFakeCollector(t)

	shutdown, err := SetupTracing(context.Background(), "svc-under-test", collector.URL, 1.0)
	require.NoError(t, err)

	_, span := otel.Tracer("test").Start(context.Background(), "op")
	assert.True(t, span.IsRecording())
	assert.True(t, span.SpanContext().IsSampled())
	span.End()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, shutdown(ctx), "shutdown faz flush dos spans pendentes")

	paths, bodies := collector.received()
	require.NotEmpty(t, paths, "o coletor deveria ter recebido o lote")
	assert.Equal(t, "/v1/traces", paths[0], "endpoint base ganha o caminho padrão do OTLP")
	assert.Contains(t, string(bodies[0]), "svc-under-test", "resource service.name vai no payload")
	assert.Contains(t, string(bodies[0]), "op")
}

func TestSetupTracingEndpointWithoutScheme(t *testing.T) {
	resetOTel(t)
	// "host:porta" sem esquema é aceito (vira http://host:porta).
	shutdown, err := SetupTracing(context.Background(), "svc", "127.0.0.1:1", 1.0)
	require.NoError(t, err)
	assert.NoError(t, shutdown(context.Background()), "sem spans não há o que exportar")
}

func TestSetupTracingSampling(t *testing.T) {
	resetOTel(t)
	collector := newFakeCollector(t)

	t.Run("razão 0 não amostra traces novos", func(t *testing.T) {
		shutdown, err := SetupTracing(context.Background(), "svc", collector.URL, 0)
		require.NoError(t, err)
		defer func() { _ = shutdown(context.Background()) }()

		_, span := otel.Tracer("test").Start(context.Background(), "root")
		defer span.End()
		assert.False(t, span.SpanContext().IsSampled())
	})

	t.Run("respeita a decisão do pai amostrado", func(t *testing.T) {
		shutdown, err := SetupTracing(context.Background(), "svc", collector.URL, 0)
		require.NoError(t, err)
		defer func() { _ = shutdown(context.Background()) }()

		parent := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    trace.TraceID{9, 9, 9},
			SpanID:     trace.SpanID{8, 8, 8},
			TraceFlags: trace.FlagsSampled,
			Remote:     true,
		})
		ctx := trace.ContextWithRemoteSpanContext(context.Background(), parent)
		_, span := otel.Tracer("test").Start(ctx, "child")
		defer span.End()
		assert.True(t, span.SpanContext().IsSampled(), "ParentBased segue o pai")
	})

	t.Run("razão 1 amostra tudo", func(t *testing.T) {
		shutdown, err := SetupTracing(context.Background(), "svc", collector.URL, 1)
		require.NoError(t, err)
		defer func() { _ = shutdown(context.Background()) }()

		_, span := otel.Tracer("test").Start(context.Background(), "root")
		defer span.End()
		assert.True(t, span.SpanContext().IsSampled())
	})
}

func TestClampRatio(t *testing.T) {
	assert.Equal(t, 0.0, clampRatio(-1))
	assert.Equal(t, 0.0, clampRatio(0))
	assert.Equal(t, 0.25, clampRatio(0.25))
	assert.Equal(t, 1.0, clampRatio(1))
	assert.Equal(t, 1.0, clampRatio(7))
	assert.Equal(t, 1.0, clampRatio(math.NaN()))
	assert.Equal(t, 1.0, clampRatio(math.Inf(1)))
	assert.Equal(t, 0.0, clampRatio(math.Inf(-1)))
}

func TestTracesEndpointURL(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"http://jaeger:4318", "http://jaeger:4318/v1/traces"},
		{"http://jaeger:4318/", "http://jaeger:4318/v1/traces"},
		{"jaeger:4318", "http://jaeger:4318/v1/traces"},
		{"https://otel.example.com", "https://otel.example.com/v1/traces"},
		{"http://jaeger:4318/v1/traces", "http://jaeger:4318/v1/traces"},
		{"http://gw:8080/otlp", "http://gw:8080/otlp/v1/traces"},
		{"http://jaeger:4318?x=1", "http://jaeger:4318/v1/traces"},
	}
	for _, tt := range tests {
		got, err := tracesEndpointURL(tt.in)
		require.NoError(t, err, tt.in)
		assert.Equal(t, tt.want, got, tt.in)
	}

	for _, bad := range []string{"http://", "ftp://host:21", "://x"} {
		_, err := tracesEndpointURL(bad)
		assert.Error(t, err, bad)
	}
}

func TestSetupTracingInvalidEndpoint(t *testing.T) {
	resetOTel(t)
	shutdown, err := SetupTracing(context.Background(), "svc", "ftp://host:21", 1)
	require.Error(t, err)
	assert.Nil(t, shutdown)
}
