package messaging

import (
	"context"
	"sort"
	"strings"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// headerTraceparent é o cabeçalho W3C que carrega o contexto de trace.
const headerTraceparent = "traceparent"

// headersToKgo converte o mapa de cabeçalhos de um Record para o formato do
// franz-go. A saída é ordenada por chave para que o resultado seja
// determinístico.
func headersToKgo(h map[string]string) []kgo.RecordHeader {
	if len(h) == 0 {
		return nil
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]kgo.RecordHeader, 0, len(keys))
	for _, k := range keys {
		out = append(out, kgo.RecordHeader{Key: k, Value: []byte(h[k])})
	}
	return out
}

// headersFromKgo converte os cabeçalhos de um registro lido para um mapa. O
// resultado nunca é nil. Se a mesma chave aparecer mais de uma vez, vale a
// última ocorrência.
func headersFromKgo(hs []kgo.RecordHeader) map[string]string {
	out := make(map[string]string, len(hs))
	for _, h := range hs {
		out[h.Key] = string(h.Value)
	}
	return out
}

// hasTraceparent informa se os cabeçalhos já carregam um traceparent.
func hasTraceparent(hs []kgo.RecordHeader) bool {
	for _, h := range hs {
		if strings.EqualFold(h.Key, headerTraceparent) {
			return true
		}
	}
	return false
}

// injectTrace acrescenta aos cabeçalhos o contexto de trace de ctx, pelo
// propagador global do OpenTelemetry. Se os cabeçalhos já têm um traceparent
// (por exemplo, o gravado pela outbox na transação original), eles são
// devolvidos intactos: o contexto original não pode ser sobrescrito.
func injectTrace(ctx context.Context, hs []kgo.RecordHeader) []kgo.RecordHeader {
	if hasTraceparent(hs) {
		return hs
	}
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	if len(carrier) == 0 {
		return hs
	}
	extra := headersToKgo(carrier)
	return append(hs, extra...)
}

// extractTrace devolve um contexto derivado de ctx com o contexto de trace
// remoto lido dos cabeçalhos da mensagem (vazio se não houver).
func extractTrace(ctx context.Context, headers map[string]string) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier(headers))
}
