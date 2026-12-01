package platform

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// SetupTracing configura o tracing distribuído e devolve a função que o
// encerra (faz flush dos spans pendentes; chame-a com um contexto com prazo).
//
// Em qualquer caso instala o propagador global (W3C TraceContext + Baggage),
// para que o traceparent continue atravessando o serviço mesmo sem exportação.
//
// endpoint vazio instala um tracer provider noop. Com endpoint (URL do coletor
// OTLP/HTTP, ex.: http://jaeger:4318), exporta em lotes com resource
// service.name=service e amostragem ParentBased(TraceIDRatioBased(sampleRatio)):
// a decisão do chamador é respeitada e só os traces que nascem aqui são
// amostrados pela razão. O provider fica instalado como global.
//
// O exportador não conecta na criação; se o coletor estiver fora do ar, os
// spans são descartados e o serviço segue funcionando.
func SetupTracing(ctx context.Context, service, endpoint string, sampleRatio float64) (shutdown func(context.Context) error, err error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	otel.SetErrorHandler(newOTelErrorHandler())

	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		otel.SetTracerProvider(noop.NewTracerProvider())
		return func(context.Context) error { return nil }, nil
	}
	tracesURL, err := tracesEndpointURL(endpoint)
	if err != nil {
		return nil, err
	}

	exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(tracesURL))
	if err != nil {
		return nil, fmt.Errorf("create otlp trace exporter: %w", err)
	}
	res, err := resource.Merge(
		resource.Default(),
		resource.NewSchemaless(attribute.String("service.name", service)),
	)
	if err != nil {
		return nil, fmt.Errorf("create trace resource: %w", err)
	}

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(clampRatio(sampleRatio)))),
	)
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}

// tracesEndpointURL monta a URL de exportação de traces a partir do endpoint
// configurado. Como na especificação do OTLP, o endpoint é uma URL base
// (http://jaeger:4318) e o caminho /v1/traces é acrescentado; se ele já terminar
// em /v1/traces, é mantido. Um endpoint sem esquema ("jaeger:4318") assume http.
func tracesEndpointURL(endpoint string) (string, error) {
	if !strings.Contains(endpoint, "://") {
		endpoint = "http://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("parse otlp endpoint: %w", err)
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("invalid otlp endpoint %q: want http(s)://host:port", endpoint)
	}
	p := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(p, "/v1/traces") {
		p += "/v1/traces"
	}
	u.Path, u.RawPath, u.RawQuery, u.Fragment = p, "", "", ""
	return u.String(), nil
}

// clampRatio força a razão de amostragem para o intervalo [0, 1]; NaN vira 1.
func clampRatio(r float64) float64 {
	switch {
	case math.IsNaN(r):
		return 1
	case r < 0:
		return 0
	case r > 1:
		return 1
	}
	return r
}

// newOTelErrorHandler loga os erros internos do OpenTelemetry (ex.: coletor
// fora do ar) em JSON, no máximo um por 30s para não inundar o log, já que o
// batcher tenta de novo a cada lote.
func newOTelErrorHandler() otel.ErrorHandler {
	var (
		mu   sync.Mutex
		last time.Time
	)
	return otel.ErrorHandlerFunc(func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(last) < 30*time.Second {
			return
		}
		last = time.Now()
		slog.Warn("opentelemetry error", "error", err.Error())
	})
}
