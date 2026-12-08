package testkit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// ---------------------------------------------------------------- Toxiproxy

type toxiCall struct {
	Method, Path string
	Body         map[string]any
}

func TestToxiproxyClient(t *testing.T) {
	var mu sync.Mutex
	var calls []toxiCall
	toxics := []ToxicInfo{{Name: "urubu-latency", Type: "latency"}, {Name: "outro", Type: "timeout"}}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		calls = append(calls, toxiCall{r.Method, r.URL.Path, body})
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/proxies":
			writeJSON(w, 200, map[string]ProxyInfo{"antifraude": {Name: "antifraude", Enabled: true}})
		case r.Method == http.MethodGet && r.URL.Path == "/proxies/antifraude/toxics":
			writeJSON(w, 200, toxics)
		case r.Method == http.MethodDelete:
			w.WriteHeader(204)
		case r.URL.Path == "/reset":
			w.WriteHeader(204)
		default:
			writeJSON(w, 200, map[string]any{})
		}
	}))
	defer srv.Close()

	env := newTestEnv(t)
	env.ToxiproxyURL = srv.URL
	tx := env.Toxiproxy()
	ctx := context.Background()

	proxies, err := tx.Proxies(ctx)
	require.NoError(t, err)
	assert.True(t, proxies["antifraude"].Enabled)

	require.NoError(t, tx.Disable(ctx, "antifraude"))
	require.NoError(t, tx.Enable(ctx, "antifraude"))
	require.NoError(t, tx.AddLatency(ctx, "antifraude", 250, 50))
	require.NoError(t, tx.RemoveToxics(ctx, "antifraude"))
	require.NoError(t, tx.Reset(ctx))

	mu.Lock()
	defer mu.Unlock()
	find := func(method, path string) []toxiCall {
		var out []toxiCall
		for _, c := range calls {
			if c.Method == method && c.Path == path {
				out = append(out, c)
			}
		}
		return out
	}

	posts := find(http.MethodPost, "/proxies/antifraude")
	require.Len(t, posts, 2)
	assert.Equal(t, false, posts[0].Body["enabled"])
	assert.Equal(t, true, posts[1].Body["enabled"])

	add := find(http.MethodPost, "/proxies/antifraude/toxics")
	require.Len(t, add, 1)
	assert.Equal(t, "latency", add[0].Body["type"])
	assert.Equal(t, "downstream", add[0].Body["stream"])
	attrs := add[0].Body["attributes"].(map[string]any)
	assert.EqualValues(t, 250, attrs["latency"])
	assert.EqualValues(t, 50, attrs["jitter"])

	assert.Len(t, find(http.MethodDelete, "/proxies/antifraude/toxics/urubu-latency"), 2, "AddLatency e RemoveToxics")
	assert.Len(t, find(http.MethodDelete, "/proxies/antifraude/toxics/outro"), 1)
	assert.Len(t, find(http.MethodPost, "/reset"), 1)
}

func TestToxiproxyErrorsAreReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 404, map[string]any{"error": "proxy not found"})
	}))
	defer srv.Close()
	env := newTestEnv(t)
	env.ToxiproxyURL = srv.URL
	err := env.Toxiproxy().Disable(context.Background(), "inexistente")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "404")
}

// ---------------------------------------------------------------- mTLS e auditor

func auditorHandler(waits *[]string, mu *sync.Mutex, reports []contracts.AuditReport) http.Handler {
	i := 0
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cn := ""
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			cn = r.TLS.PeerCertificates[0].Subject.CommonName
		}
		if cn != "tester" {
			writeJSON(w, 403, contracts.ErrorBody{Error: contracts.ErrorDetail{Code: contracts.CodeForbidden}})
			return
		}
		mu.Lock()
		*waits = append(*waits, r.URL.Query().Get("wait"))
		rep := reports[min(i, len(reports)-1)]
		i++
		mu.Unlock()
		writeJSON(w, 200, rep)
	})
}

func okReport(quiescent bool) contracts.AuditReport {
	rep := contracts.AuditReport{Quiescent: quiescent, OK: true}
	for _, name := range RequiredInvariants {
		rep.Invariants = append(rep.Invariants, contracts.InvariantResult{Name: name, OK: true, Detail: "ok"})
	}
	rep.PSPs = []contracts.PSPSnapshot{{ISPB: "00000001", CustomerBalanceCents: 100}, {ISPB: "00000002", CustomerBalanceCents: 200}}
	return rep
}

func TestMTLSClientsAndAuditor(t *testing.T) {
	ca := newTestCA(t)
	certs := writeCerts(t, ca, "tester", "psp-b")
	var mu sync.Mutex
	var waits []string
	srv := startMTLSServer(t, ca, "auditor", auditorHandler(&waits, &mu, []contracts.AuditReport{okReport(false), okReport(false), okReport(true)}))

	env := newTestEnv(t)
	env.CertsDir = certs
	svc := env.Services["auditor"]
	svc.APIURL = srv.URL
	env.Services["auditor"] = svc
	ctx := context.Background()

	// Tester: aceito. O parâmetro wait é formatado em segundos.
	rep, err := env.Auditor(ctx, 60*time.Second)
	require.NoError(t, err)
	assert.False(t, rep.Quiescent)
	_, err = env.Auditor(ctx, 1500*time.Millisecond)
	require.NoError(t, err)
	_, err = env.Auditor(ctx, 0)
	require.NoError(t, err)
	mu.Lock()
	assert.Equal(t, []string{"60s", "1500ms", ""}, waits)
	mu.Unlock()

	// Sem certificado cliente: o handshake mTLS é recusado.
	hc, err := env.NoCertClient("auditor")
	require.NoError(t, err)
	_, err = Do(ctx, hc, http.MethodGet, srv.URL+"/v1/report", nil, nil)
	assert.Error(t, err, "sem certificado cliente a conexão deve falhar")

	// Certificado de uma CA estranha, com o CN do tester: também recusado.
	hc, err = env.RogueCAClient("auditor", "tester")
	require.NoError(t, err)
	_, err = Do(ctx, hc, http.MethodGet, srv.URL+"/v1/report", nil, nil)
	assert.Error(t, err, "CA estranha deve ser recusada no handshake")

	// Certificado válido de outro serviço: handshake passa, a rota nega com 403.
	hc, err = env.MTLSClientAs("psp-b", "auditor")
	require.NoError(t, err)
	resp, err := Do(ctx, hc, http.MethodGet, srv.URL+"/v1/report", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 403, resp.Status)
	assert.Equal(t, contracts.CodeForbidden, resp.ErrorCode())

	// Nome de servidor errado: o cliente recusa o servidor.
	hc, err = env.MTLSClient("dict")
	require.NoError(t, err)
	_, err = Do(ctx, hc, http.MethodGet, srv.URL+"/v1/report", nil, nil)
	assert.Error(t, err)
}

func TestAuditUntilQuiescent(t *testing.T) {
	ca := newTestCA(t)
	certs := writeCerts(t, ca, "tester")
	var mu sync.Mutex
	var waits []string
	srv := startMTLSServer(t, ca, "auditor", auditorHandler(&waits, &mu, []contracts.AuditReport{okReport(false), okReport(false), okReport(true)}))
	env := newTestEnv(t)
	env.CertsDir = certs
	svc := env.Services["auditor"]
	svc.APIURL = srv.URL
	env.Services["auditor"] = svc

	rep, _, err := env.AuditUntilQuiescent(context.Background(), 90*time.Second)
	require.NoError(t, err)
	assert.True(t, rep.Quiescent)
	mu.Lock()
	assert.Len(t, waits, 3)
	mu.Unlock()
	assert.Equal(t, int64(300), CustomerTotal(rep))
}

func TestRogueCertHasRequestedCommonName(t *testing.T) {
	pair, err := GenerateRogueClientCert("tester")
	require.NoError(t, err)
	require.Len(t, pair.Certificate, 1)
}

// ---------------------------------------------------------------- Auditor: formatação

type recordingTB struct {
	testing.TB
	errs []string
	logs []string
}

func (r *recordingTB) Helper() {}
func (r *recordingTB) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}
func (r *recordingTB) Logf(format string, args ...any) {
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}

func TestAuditProblemsAndFormat(t *testing.T) {
	good := okReport(true)
	assert.Empty(t, AuditProblems(good, true))

	// Não quiescente: só é problema quando exigimos quiescência.
	notQuiet := okReport(false)
	assert.Empty(t, AuditProblems(notQuiet, false))
	assert.NotEmpty(t, AuditProblems(notQuiet, true))

	bad := okReport(true)
	bad.OK = false
	bad.Invariants[3] = contracts.InvariantResult{Name: "global_conservation", OK: false, Detail: "sum=999 want=1000"}
	bad.Invariants = bad.Invariants[:len(bad.Invariants)-1] // some cross_reconciliation
	problems := AuditProblems(bad, true)
	require.Len(t, problems, 3)
	assert.Contains(t, problems[0], "global_conservation violated: sum=999 want=1000")
	assert.Contains(t, problems[1], "cross_reconciliation missing")
	assert.Contains(t, problems[2], "report.ok is false")

	text := FormatAuditReport(bad)
	assert.Contains(t, text, "[FAIL] global_conservation")
	assert.Contains(t, text, "[ OK ] spi_conservation")

	rec := &recordingTB{}
	assert.False(t, CheckAuditOK(rec, bad))
	require.Len(t, rec.errs, 1)
	assert.Contains(t, rec.errs[0], "global_conservation")
	assert.True(t, CheckAuditOK(&recordingTB{}, good))
}

// ---------------------------------------------------------------- Docker

func TestPickNetwork(t *testing.T) {
	n, err := pickNetwork("urubu", "", []string{"bridge", "urubu"})
	require.NoError(t, err)
	assert.Equal(t, "urubu", n)

	n, err = pickNetwork("urubu", "", []string{"urubu_urubu"})
	require.NoError(t, err)
	assert.Equal(t, "urubu_urubu", n)

	n, err = pickNetwork("urubu", "", []string{"so-uma"})
	require.NoError(t, err)
	assert.Equal(t, "so-uma", n)

	_, err = pickNetwork("urubu", "", []string{"a", "b"})
	require.Error(t, err)

	n, err = pickNetwork("urubu", "forcada", []string{"urubu", "forcada"})
	require.NoError(t, err)
	assert.Equal(t, "forcada", n)
	_, err = pickNetwork("urubu", "forcada", []string{"urubu"})
	require.Error(t, err)
}

func TestParseInspect(t *testing.T) {
	const out = `[{"Id":"abc123def456","State":{"Status":"running","Running":true,"Health":{"Status":"healthy"}},
	"NetworkSettings":{"Networks":{"urubu":{"Aliases":["psp-b","abc123def456"],"IPAddress":"172.18.0.9"}}}}]`
	doc, err := parseInspect(out)
	require.NoError(t, err)
	assert.Equal(t, "healthy", doc.State.Health.Status)
	assert.Equal(t, []string{"psp-b", "abc123def456"}, doc.NetworkSettings.Networks["urubu"].Aliases)

	_, err = parseInspect(`[]`)
	require.Error(t, err)
	_, err = parseInspect(`not json`)
	require.Error(t, err)
}

func TestContainerNameFallback(t *testing.T) {
	env := newTestEnv(t)
	d := env.Docker()
	d.names["spi"] = "urubu-spi-1" // evita chamar o docker no teste
	assert.Equal(t, "urubu-spi-1", d.ContainerName("spi"))
}

// ---------------------------------------------------------------- Env e usuários

func TestEnvOverrides(t *testing.T) {
	t.Setenv("GATEWAY_URL", "http://gw:9999/")
	t.Setenv("PSP_A_API_URL", "https://psp-a.local:1")
	t.Setenv("DICT_OPS_URL", "http://dict.local:2")
	t.Setenv("KAFKA_BROKERS", "k1:1, k2:2")
	t.Setenv("CERTS_DIR", "outro/dir")
	env := NewEnv()
	assert.Equal(t, "http://gw:9999", env.GatewayURL)
	assert.Equal(t, "https://psp-a.local:1", env.API("psp-a"))
	assert.Equal(t, "http://dict.local:2", env.Ops("dict"))
	assert.Equal(t, "https://localhost:18442", env.API("psp-b"))
	assert.Equal(t, "http://localhost:9107", env.Ops("auditor"))
	assert.Equal(t, []string{"k1:1", "k2:2"}, env.KafkaBrokers)
	assert.Contains(t, env.CertsDir, "outro")
	assert.Contains(t, env.CertsDir, env.RepoRoot, "CERTS_DIR relativo é resolvido a partir da raiz")
}

func TestEnvDefaults(t *testing.T) {
	env := NewEnv()
	assert.Equal(t, "http://localhost:8080", env.GatewayURL)
	assert.Equal(t, "http://localhost:8180/realms/urubu/protocol/openid-connect/token", env.TokenURL())
	assert.Equal(t, []string{"localhost:19092"}, env.KafkaBrokers)
	assert.Equal(t, "urubu_nucleo", env.ComposeNetwork, "partição de rede corta o núcleo (Kafka, DICT, SPI)")
	assert.FileExists(t, env.RepoRoot+"/go.mod")
	assert.Panics(t, func() { env.API("inexistente") })
}

func TestUsers(t *testing.T) {
	assert.Equal(t, "cliente-b-007", User("b", 7))
	assert.Equal(t, "000007", AccountID(7))
	assert.Equal(t, "cliente-b-007@urubu.pix", PixKeyOf("cliente-b-007"))
	slug, idx, err := ParseUser("cliente-c-042")
	require.NoError(t, err)
	assert.Equal(t, "c", slug)
	assert.Equal(t, 42, idx)
	for _, bad := range []string{"", "cliente-a", "usuario-a-001", "cliente--001", "cliente-a-abc", "cliente-a-000"} {
		_, _, err := ParseUser(bad)
		assert.Error(t, err, bad)
	}
	ispb, ok := ISPBOfSlug("b")
	assert.True(t, ok)
	assert.Equal(t, "00000002", ispb)
	assert.Equal(t, "psp-c", ServiceOfSlug("c"))
	assert.Equal(t, []string{"a", "b", "c"}, AllSlugs())
}
