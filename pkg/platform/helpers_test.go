package platform

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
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

// ---------------------------------------------------------------- PKI

// testPKI é uma CA ECDSA P-256 em memória que emite certificados gravados em
// um diretório temporário.
type testPKI struct {
	dir    string
	caFile string
	ca     *x509.Certificate
	caKey  *ecdsa.PrivateKey
	serial int64
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "urubu test ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	p := &testPKI{dir: t.TempDir(), ca: ca, caKey: key, serial: 1}
	p.caFile = filepath.Join(p.dir, "ca.crt")
	writePEM(t, p.caFile, "CERTIFICATE", der)
	return p
}

// issue emite um certificado com o CN dado (válido para localhost e 127.0.0.1,
// com uso de servidor e de cliente) e devolve a TLSConfig que o referencia.
func (p *testPKI) issue(t *testing.T, cn string) TLSConfig {
	t.Helper()
	return p.issueUsages(t, cn, x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
}

func (p *testPKI) issueUsages(t *testing.T, cn string, usages ...x509.ExtKeyUsage) TLSConfig {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	p.serial++
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(p.serial),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  usages,
		DNSNames:     []string{"localhost", cn},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, &key.PublicKey, p.caKey)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	cfg := TLSConfig{
		Enabled:  true,
		CAFile:   p.caFile,
		CertFile: filepath.Join(p.dir, cn+".crt"),
		KeyFile:  filepath.Join(p.dir, cn+".key"),
	}
	writePEM(t, cfg.CertFile, "CERTIFICATE", der)
	writePEM(t, cfg.KeyFile, "PRIVATE KEY", keyDER)
	return cfg
}

// mustPool lê uma CA em PEM para um x509.CertPool.
func mustPool(t *testing.T, caFile string) *x509.CertPool {
	t.Helper()
	data, err := os.ReadFile(caFile)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(data))
	return pool
}

func writePEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()
	data := pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
	require.NoError(t, os.WriteFile(path, data, 0o600))
}
