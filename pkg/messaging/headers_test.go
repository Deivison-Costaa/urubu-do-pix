package messaging

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// useTraceContextPropagator instala o propagador W3C como global durante o teste.
func useTraceContextPropagator(t *testing.T) {
	t.Helper()
	prev := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(prev) })
}

func sampledContext(t *testing.T) (context.Context, trace.SpanContext) {
	t.Helper()
	tid, err := trace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	require.NoError(t, err)
	sid, err := trace.SpanIDFromHex("b7ad6b7169203331")
	require.NoError(t, err)
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	return trace.ContextWithSpanContext(context.Background(), sc), sc
}

func TestHeadersToKgo(t *testing.T) {
	require.Nil(t, headersToKgo(nil))
	require.Nil(t, headersToKgo(map[string]string{}))

	got := headersToKgo(map[string]string{"type": "PaymentOrder", "message_id": "m-1", "a": ""})
	require.Equal(t, []kgo.RecordHeader{
		{Key: "a", Value: []byte("")},
		{Key: "message_id", Value: []byte("m-1")},
		{Key: "type", Value: []byte("PaymentOrder")},
	}, got, "ordenado por chave")
}

func TestHeadersFromKgo(t *testing.T) {
	empty := headersFromKgo(nil)
	require.NotNil(t, empty)
	require.Empty(t, empty)

	got := headersFromKgo([]kgo.RecordHeader{
		{Key: "type", Value: []byte("CreditRequest")},
		{Key: "dup", Value: []byte("1")},
		{Key: "dup", Value: []byte("2")},
	})
	require.Equal(t, map[string]string{"type": "CreditRequest", "dup": "2"}, got, "a última ocorrência vence")
}

func TestHeadersRoundTrip(t *testing.T) {
	in := map[string]string{"type": "SettlementNotice", "message_id": "abc", "traceparent": "00-x-y-01"}
	require.Equal(t, in, headersFromKgo(headersToKgo(in)))
}

func TestInjectTrace(t *testing.T) {
	useTraceContextPropagator(t)
	ctx, sc := sampledContext(t)

	got := injectTrace(ctx, headersToKgo(map[string]string{"type": "PaymentOrder"}))
	h := headersFromKgo(got)
	require.Equal(t, "PaymentOrder", h["type"])
	require.Equal(t, "00-"+sc.TraceID().String()+"-"+sc.SpanID().String()+"-01", h[headerTraceparent])
}

func TestInjectTracePreservesExistingTraceparent(t *testing.T) {
	useTraceContextPropagator(t)
	ctx, _ := sampledContext(t)

	const original = "00-11111111111111111111111111111111-2222222222222222-01"
	for _, key := range []string{"traceparent", "Traceparent"} {
		in := []kgo.RecordHeader{{Key: key, Value: []byte(original)}}
		got := injectTrace(ctx, in)
		require.Equal(t, in, got, "o traceparent da outbox não pode ser sobrescrito (%s)", key)
	}
}

func TestInjectTraceWithoutActiveSpan(t *testing.T) {
	useTraceContextPropagator(t)
	in := []kgo.RecordHeader{{Key: "type", Value: []byte("x")}}
	require.Equal(t, in, injectTrace(context.Background(), in))
}

func TestExtractTrace(t *testing.T) {
	useTraceContextPropagator(t)
	_, sc := sampledContext(t)

	ctx := extractTrace(context.Background(), map[string]string{
		headerTraceparent: "00-" + sc.TraceID().String() + "-" + sc.SpanID().String() + "-01",
	})
	got := trace.SpanContextFromContext(ctx)
	require.True(t, got.IsRemote())
	require.Equal(t, sc.TraceID(), got.TraceID())
	require.Equal(t, sc.SpanID(), got.SpanID())

	none := trace.SpanContextFromContext(extractTrace(context.Background(), map[string]string{}))
	require.False(t, none.IsValid())
}
