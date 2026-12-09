package platform

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func decodeLines(t *testing.T, b *bytes.Buffer) []map[string]any {
	t.Helper()
	sb := &syncBuffer{}
	_, _ = sb.Write(b.Bytes())
	return sb.lines(t)
}

func TestNewLoggerJSONWithService(t *testing.T) {
	var buf bytes.Buffer
	l := newLogger(&buf, "psp-a", "info")
	l.Info("hello", "k", "v")

	lines := decodeLines(t, &buf)
	require.Len(t, lines, 1)
	assert.Equal(t, "hello", lines[0]["msg"])
	assert.Equal(t, "psp-a", lines[0]["service"])
	assert.Equal(t, "INFO", lines[0]["level"])
	assert.Equal(t, "v", lines[0]["k"])
	assert.NotContains(t, lines[0], "trace_id", "sem span não há trace_id")
	assert.NotContains(t, lines[0], "span_id")
}

func TestNewLoggerLevels(t *testing.T) {
	tests := []struct {
		level string
		want  slog.Level
	}{
		{"debug", slog.LevelDebug},
		{"DEBUG", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{"", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"Warning", slog.LevelWarn},
		{"error", slog.LevelError},
		{"nonsense", slog.LevelInfo},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, parseLevel(tt.level), "level %q", tt.level)
	}

	var buf bytes.Buffer
	l := newLogger(&buf, "svc", "warn")
	l.Info("hidden")
	l.Warn("shown")
	lines := decodeLines(t, &buf)
	require.Len(t, lines, 1)
	assert.Equal(t, "shown", lines[0]["msg"])
}

func TestNewLoggerAddsTraceIDs(t *testing.T) {
	tp := sdktrace.NewTracerProvider() // amostra tudo por padrão
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	ctx, span := tp.Tracer("test").Start(context.Background(), "op")
	defer span.End()

	var buf bytes.Buffer
	l := newLogger(&buf, "svc", "info").With("fixed", 1).WithGroup("grp")
	l.InfoContext(ctx, "with span", "a", "b")
	l.Info("no ctx")

	lines := decodeLines(t, &buf)
	require.Len(t, lines, 2)

	// O wrapper sobrevive a With/WithGroup; os atributos do span ficam no
	// grupo ativo, como qualquer atributo de registro.
	grp, ok := lines[0]["grp"].(map[string]any)
	require.True(t, ok, "linha: %v", lines[0])
	assert.Equal(t, span.SpanContext().TraceID().String(), grp["trace_id"])
	assert.Equal(t, span.SpanContext().SpanID().String(), grp["span_id"])
	assert.Equal(t, "b", grp["a"])
	assert.EqualValues(t, 1, lines[0]["fixed"])

	assert.NotContains(t, lines[1], "grp", "log sem ctx não ganha trace")
}

func TestNewLoggerAddsTraceIDsAtRoot(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	ctx, span := tp.Tracer("test").Start(context.Background(), "op")
	defer span.End()

	var buf bytes.Buffer
	newLogger(&buf, "svc", "info").InfoContext(ctx, "root")

	lines := decodeLines(t, &buf)
	require.Len(t, lines, 1)
	assert.Equal(t, span.SpanContext().TraceID().String(), lines[0]["trace_id"])
	assert.Equal(t, span.SpanContext().SpanID().String(), lines[0]["span_id"])
}

func TestLoggerFrom(t *testing.T) {
	assert.Same(t, slog.Default(), LoggerFrom(context.Background()), "sem logger no ctx usa o padrão")

	custom := slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil))
	ctx := ContextWithLogger(context.Background(), custom)
	assert.Same(t, custom, LoggerFrom(ctx))
}
