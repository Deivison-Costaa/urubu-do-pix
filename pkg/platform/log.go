package platform

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"

	"go.opentelemetry.io/otel/trace"
)

// NewLogger cria o logger padrão dos serviços: slog em JSON no stdout, com o
// atributo "service" em todas as linhas. Quando o contexto passado ao log
// (InfoContext, ErrorContext...) tem um span válido, a linha ganha também
// trace_id e span_id, o que permite ir de um log ao trace no Jaeger.
//
// level aceita debug, info, warn (ou warning) e error, em qualquer caixa;
// qualquer outro valor vira info.
func NewLogger(service, level string) *slog.Logger {
	return newLogger(os.Stdout, service, level)
}

func newLogger(w io.Writer, service, level string) *slog.Logger {
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: parseLevel(level)})
	return slog.New(traceHandler{Handler: h}).With("service", service)
}

func parseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "info", "":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	var l slog.Level
	if err := l.UnmarshalText([]byte(s)); err == nil {
		return l
	}
	return slog.LevelInfo
}

// traceHandler decora outro handler acrescentando trace_id e span_id quando o
// contexto do log carrega um span válido.
type traceHandler struct {
	slog.Handler
}

func (h traceHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.Handler.Handle(ctx, r)
}

func (h traceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return traceHandler{Handler: h.Handler.WithAttrs(attrs)}
}

func (h traceHandler) WithGroup(name string) slog.Handler {
	return traceHandler{Handler: h.Handler.WithGroup(name)}
}

type loggerKey struct{}

// ContextWithLogger devolve um contexto que carrega l; LoggerFrom o recupera.
func ContextWithLogger(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerKey{}, l)
}

// LoggerFrom devolve o logger do contexto (dentro de handlers instrumentados
// ele já traz request_id) ou slog.Default() se não houver nenhum.
//
// Use os métodos com contexto (InfoContext, ErrorContext...) para que trace_id e
// span_id sejam acrescentados à linha.
func LoggerFrom(ctx context.Context) *slog.Logger {
	if ctx != nil {
		if l, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok && l != nil {
			return l
		}
	}
	return slog.Default()
}
