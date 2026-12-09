package testkit

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sampleMetrics = `# HELP circuit_breaker_state Estado do circuit breaker.
# TYPE circuit_breaker_state gauge
circuit_breaker_state{name="antifraude"} 2
circuit_breaker_state{name="dict"} 0
# TYPE psp_antifraude_hedges_total counter
psp_antifraude_hedges_total 17
psp_antifraude_calls_total{result="ok"} 100
psp_antifraude_calls_total{result="fallback_approved"} 5 1700000000000
kafka_consumed_total{service="spi",topic="pix.orders",result="ok"} 12000
kafka_consumed_total{service="spi",topic="pix.orders",result="dlq"} 3
kafka_consumed_total{service="spi",topic="pix.responses",result="ok"} 40
weird_label{msg="a \"quoted\" \\ value, with {braces}\nnext"} 1
nan_value NaN
inf_value +Inf

go_goroutines 42
`

func TestParseMetrics(t *testing.T) {
	ms, err := ParseMetrics(strings.NewReader(sampleMetrics))
	require.NoError(t, err)

	v, ok := ms.Find("circuit_breaker_state", "name", "antifraude")
	assert.True(t, ok)
	assert.Equal(t, 2.0, v)

	v, ok = ms.Find("psp_antifraude_hedges_total")
	assert.True(t, ok)
	assert.Equal(t, 17.0, v)

	// A soma ignora rótulos que não foram pedidos.
	assert.Equal(t, 12003.0, ms.Sum("kafka_consumed_total", "topic", "pix.orders"))
	assert.Equal(t, 12043.0, ms.Sum("kafka_consumed_total", "service", "spi"))
	assert.Equal(t, 3.0, ms.Sum("kafka_consumed_total", "topic", "pix.orders", "result", "dlq"))

	// Timestamp opcional é ignorado.
	assert.Equal(t, 5.0, ms.Sum("psp_antifraude_calls_total", "result", "fallback_approved"))

	// Série ausente.
	_, ok = ms.Find("circuit_breaker_state", "name", "nao-existe")
	assert.False(t, ok)
	assert.Equal(t, 0.0, ms.Sum("nao_existe"))

	// Escapes no valor do rótulo.
	v, ok = ms.Find("weird_label", "msg", "a \"quoted\" \\ value, with {braces}\nnext")
	assert.True(t, ok)
	assert.Equal(t, 1.0, v)

	// Chave canônica exata.
	v, ok = ms.Get(Series("circuit_breaker_state", "name", "dict"))
	assert.True(t, ok)
	assert.Equal(t, 0.0, v)
	assert.Equal(t, `kafka_consumed_total{result="ok",service="spi",topic="pix.orders"}`,
		Series("kafka_consumed_total", "topic", "pix.orders", "service", "spi", "result", "ok"))

	assert.Equal(t, 42.0, ms.Sum("go_goroutines"))
	assert.Contains(t, ms.Map(), "psp_antifraude_hedges_total")
}

func TestParseMetricsErrors(t *testing.T) {
	for _, bad := range []string{
		`metric{label="x" 1`,
		`metric{label=x} 1`,
		`metric{label="x"}`,
		`metric abc`,
		`{label="x"} 1`,
	} {
		_, err := ParseMetrics(strings.NewReader(bad))
		assert.Error(t, err, bad)
	}
}
