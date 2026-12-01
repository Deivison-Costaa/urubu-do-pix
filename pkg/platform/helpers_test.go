package platform

import (
	"bytes"
	"encoding/json"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace/noop"
)

// ---------------------------------------------------------------- logs

// syncBuffer é um bytes.Buffer seguro para uso concorrente (os handlers HTTP
// logam de outras goroutines).
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// lines devolve as linhas de log já decodificadas.
func (b *syncBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(b.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m), "log line: %s", line)
		out = append(out, m)
	}
	return out
}

// findLog devolve a primeira linha de log com a mensagem dada.
func (b *syncBuffer) findLog(t *testing.T, msg string) map[string]any {
	t.Helper()
	for _, m := range b.lines(t) {
		if m["msg"] == msg {
			return m
		}
	}
	return nil
}

// lastLog devolve a última linha de log com a mensagem dada.
func (b *syncBuffer) lastLog(t *testing.T, msg string) map[string]any {
	t.Helper()
	var found map[string]any
	for _, m := range b.lines(t) {
		if m["msg"] == msg {
			found = m
		}
	}
	return found
}

// captureLogs instala um logger de nível debug que escreve no buffer devolvido
// como padrão do slog, e restaura o estado anterior ao fim do teste.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	oldDefault, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	buf := &syncBuffer{}
	slog.SetDefault(newLogger(buf, "test", "debug"))
	t.Cleanup(func() {
		slog.SetDefault(oldDefault)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	return buf
}

// resetOTel devolve o estado global do OpenTelemetry a um provider noop ao
// fim do teste, para um teste não vazar spans para outro.
func resetOTel(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })
}

// ---------------------------------------------------------------- métricas

// metricValue lê do registry o valor de um counter, ou a contagem de amostras
// de um histograma, cuja série contém todos os rótulos dados. Devolve false se
// a série não existe.
func metricValue(t *testing.T, g prometheus.Gatherer, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	mfs, err := g.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			got := map[string]string{}
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			match := true
			for k, v := range labels {
				if got[k] != v {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			switch {
			case m.GetCounter() != nil:
				return m.GetCounter().GetValue(), true
			case m.GetHistogram() != nil:
				return float64(m.GetHistogram().GetSampleCount()), true
			}
		}
	}
	return 0, false
}

// ---------------------------------------------------------------- rede

// freeAddr devolve um endereço 127.0.0.1:porta livre.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

// waitHTTP espera até que GET url responda (qualquer status).
func waitHTTP(t *testing.T, client *http.Client, url string) {
	t.Helper()
	require.Eventually(t, func() bool {
		resp, err := client.Get(url)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return true
	}, 5*time.Second, 10*time.Millisecond, "server at %s did not come up", url)
}

// assertDown verifica que GET url falha (servidor parado ou porta fechada).
func assertDown(t *testing.T, c *http.Client, url string, msgAndArgs ...any) {
	t.Helper()
	resp, err := c.Get(url)
	if err == nil {
		_ = resp.Body.Close()
	}
	assert.Error(t, err, msgAndArgs...)
}
