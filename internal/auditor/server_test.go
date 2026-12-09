package auditor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// testServer sobe o auditor (rota /v1/report) sobre o cluster falso.
func testServer(t *testing.T, f *fakeCluster, peers func(http.Handler) http.Handler) (*Server, *prometheus.Registry, *httptest.Server) {
	t.Helper()
	reg := prometheus.NewRegistry()
	srv := NewServer(f.checker(fastOptions()), reg, nil, 20*time.Millisecond)
	ts := httptest.NewServer(srv.Handler(peers))
	t.Cleanup(ts.Close)
	return srv, reg, ts
}

func get(t *testing.T, url string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

// metricValue devolve o valor do gauge/counter com os rótulos dados.
func metricValue(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
	metrics:
		for _, m := range mf.GetMetric() {
			for k, v := range labels {
				found := false
				for _, lp := range m.GetLabel() {
					if lp.GetName() == k && lp.GetValue() == v {
						found = true
					}
				}
				if !found {
					continue metrics
				}
			}
			if g := m.GetGauge(); g != nil {
				return g.GetValue(), true
			}
			return m.GetCounter().GetValue(), true
		}
	}
	return 0, false
}

func TestServer_ReportQuiescentOK(t *testing.T) {
	f := newFakeCluster(t, baseline())
	_, _, ts := testServer(t, f, nil)

	status, body := get(t, ts.URL+"/v1/report")

	require.Equal(t, http.StatusOK, status, string(body))
	var rep contracts.AuditReport
	require.NoError(t, json.Unmarshal(body, &rep))
	assert.True(t, rep.OK)
	assert.True(t, rep.Quiescent)
	assert.Equal(t, allInvariantNames(), invariantNames(rep))
	assert.Len(t, rep.PSPs, 3)
}

func TestServer_ReportAlwaysAnswers200WithTheVerdictInTheBody(t *testing.T) {
	f := newFakeCluster(t, baseline())
	f.in.SPI.DuplicateSettlements = 3
	_, _, ts := testServer(t, f, nil)

	status, body := get(t, ts.URL+"/v1/report")

	require.Equal(t, http.StatusOK, status)
	var rep contracts.AuditReport
	require.NoError(t, json.Unmarshal(body, &rep))
	assert.False(t, rep.OK)
	assert.Equal(t, []string{"no_duplicate_settlement"}, failing(rep.Invariants))
}

func TestServer_ReportWaitTimeoutStillAnswers200(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f)
	_, _, ts := testServer(t, f, nil)

	start := time.Now()
	status, body := get(t, ts.URL+"/v1/report?wait=100ms")

	require.Equal(t, http.StatusOK, status, string(body))
	assert.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
	var rep contracts.AuditReport
	require.NoError(t, json.Unmarshal(body, &rep))
	assert.False(t, rep.Quiescent)
	assert.False(t, rep.OK)
	assert.Len(t, rep.Invariants, 7)
	assert.Equal(t, "not quiescent within 100ms: psp 00000001 pending=1 (100c)", byName(t, rep.Invariants, InvAllFinal).Detail)
}

func TestServer_ReportWaitReturnsAsSoonAsQuiescent(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f)
	f.snapshotHook = func(source string, n int) {
		if source == "spi" && n == 5 {
			unpend(f)
		}
	}
	_, _, ts := testServer(t, f, nil)

	start := time.Now()
	status, body := get(t, ts.URL+"/v1/report?wait=1m")

	require.Equal(t, http.StatusOK, status, string(body))
	var rep contracts.AuditReport
	require.NoError(t, json.Unmarshal(body, &rep))
	assert.True(t, rep.Quiescent)
	assert.True(t, rep.OK)
	assert.Less(t, time.Since(start), 10*time.Second)
}

func TestServer_ReportRejectsBadWait(t *testing.T) {
	f := newFakeCluster(t, baseline())
	_, _, ts := testServer(t, f, nil)

	for _, wait := range []string{"abc", "-5s", "60"} {
		status, body := get(t, ts.URL+"/v1/report?wait="+wait)

		require.Equal(t, http.StatusBadRequest, status, "wait=%s", wait)
		var eb contracts.ErrorBody
		require.NoError(t, json.Unmarshal(body, &eb))
		assert.Equal(t, "INVALID_REQUEST", eb.Error.Code)
		assert.Contains(t, eb.Error.Message, "invalid wait")
	}
}

func TestServer_ReportSourceDownIs503WithTheError(t *testing.T) {
	f := newFakeCluster(t, baseline())
	f.servers[ispbC].Close()
	_, _, ts := testServer(t, f, nil)

	status, body := get(t, ts.URL+"/v1/report")

	require.Equal(t, http.StatusServiceUnavailable, status, string(body))
	var eb contracts.ErrorBody
	require.NoError(t, json.Unmarshal(body, &eb))
	assert.Equal(t, contracts.CodeUnavailable, eb.Error.Code)
	assert.Contains(t, eb.Error.Message, "psp 00000003")
}

func TestServer_ReportAboveMaxWaitIsAccepted(t *testing.T) {
	// 10m excede MaxWait (5m): é reduzido, não recusado. Com o sistema parado
	// a resposta sai logo.
	f := newFakeCluster(t, baseline())
	_, _, ts := testServer(t, f, nil)

	status, body := get(t, ts.URL+"/v1/report?wait=10m")

	require.Equal(t, http.StatusOK, status, string(body))
	assert.Equal(t, 5*time.Minute, MaxWait)
}

func TestServer_OnlyGET(t *testing.T) {
	f := newFakeCluster(t, baseline())
	_, _, ts := testServer(t, f, nil)

	resp, err := http.Post(ts.URL+"/v1/report", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
}

func TestServer_PeerMiddlewareGuardsTheReport(t *testing.T) {
	f := newFakeCluster(t, baseline())
	// RequirePeers(true, ...) com TLS ligado recusa quem não apresenta o
	// certificado "tester"; uma requisição HTTP simples não tem certificado.
	_, _, ts := testServer(t, f, platform.RequirePeers(true, "tester"))

	status, body := get(t, ts.URL+"/v1/report")

	assert.Equal(t, http.StatusForbidden, status, string(body))
}

func TestParseWait(t *testing.T) {
	tests := []struct {
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{"", 0, false},
		{"0s", 0, false},
		{"60s", 60 * time.Second, false},
		{"500ms", 500 * time.Millisecond, false},
		{"1m30s", 90 * time.Second, false},
		{"-1s", 0, true},
		{"60", 0, true},
		{"soon", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := parseWait(tt.raw)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestServer_RunOncePublishesMetricsForQuiescentSystem(t *testing.T) {
	f := newFakeCluster(t, baseline())
	srv, reg, _ := testServer(t, f, nil)

	srv.RunOnce(context.Background())

	for _, name := range allInvariantNames() {
		v, ok := metricValue(t, reg, "auditor_invariant_ok", map[string]string{"invariant": name})
		assert.True(t, ok, name)
		assert.Equal(t, 1.0, v, name)
	}
	q, ok := metricValue(t, reg, "auditor_quiescent", nil)
	assert.True(t, ok)
	assert.Equal(t, 1.0, q)
	ts, ok := metricValue(t, reg, "auditor_last_run_timestamp_seconds", nil)
	assert.True(t, ok)
	assert.InDelta(t, float64(time.Now().Unix()), ts, 10)
}

func TestServer_RunOnceDoesNotOverwriteQuiescentMetricsWhenBusy(t *testing.T) {
	f := newFakeCluster(t, baseline())
	srv, reg, _ := testServer(t, f, nil)

	// Ciclo 1: em repouso, tudo avaliado.
	srv.RunOnce(context.Background())
	// Ciclo 2: pagamento em curso. As invariantes de quiescência não são
	// avaliadas, então não podem ser sobrescritas com 0; uma invariante
	// "sempre" violada nesse ciclo é publicada normalmente.
	f.locked(func() {
		pend(f)
		f.in.SPI.DuplicateSettlements = 1
	})
	srv.RunOnce(context.Background())

	for _, name := range QuiescentInvariants {
		v, ok := metricValue(t, reg, "auditor_invariant_ok", map[string]string{"invariant": name})
		assert.True(t, ok, name)
		assert.Equal(t, 1.0, v, "%s manteve o valor da última avaliação", name)
	}
	dup, _ := metricValue(t, reg, "auditor_invariant_ok", map[string]string{"invariant": InvNoDuplicateSettlement})
	assert.Equal(t, 0.0, dup)
	spi, _ := metricValue(t, reg, "auditor_invariant_ok", map[string]string{"invariant": InvSPIConservation})
	assert.Equal(t, 1.0, spi)
	q, _ := metricValue(t, reg, "auditor_quiescent", nil)
	assert.Equal(t, 0.0, q)
}

func TestServer_RunOnceNeverPublishesQuiescentMetricsBeforeRest(t *testing.T) {
	f := newFakeCluster(t, baseline())
	pend(f)
	srv, reg, _ := testServer(t, f, nil)

	srv.RunOnce(context.Background())

	for _, name := range AlwaysInvariants {
		_, ok := metricValue(t, reg, "auditor_invariant_ok", map[string]string{"invariant": name})
		assert.True(t, ok, name)
	}
	for _, name := range QuiescentInvariants {
		_, ok := metricValue(t, reg, "auditor_invariant_ok", map[string]string{"invariant": name})
		assert.False(t, ok, "%s não foi avaliada, não deve ter série", name)
	}
}

func TestServer_RunOnceFlagsViolationsAsZero(t *testing.T) {
	f := newFakeCluster(t, baseline())
	f.in.SPI.Reserves[ispbA] += 100
	srv, reg, _ := testServer(t, f, nil)

	srv.RunOnce(context.Background())

	for name, want := range map[string]float64{
		InvSPIConservation:       0,
		InvPSPBacking:            0,
		InvGlobalConservation:    1,
		InvNoDuplicateSettlement: 1,
		InvCrossReconciliation:   1,
	} {
		v, ok := metricValue(t, reg, "auditor_invariant_ok", map[string]string{"invariant": name})
		assert.True(t, ok, name)
		assert.Equal(t, want, v, name)
	}
}

func TestServer_RunOnceSourceDownKeepsMetricsAndCountsTheError(t *testing.T) {
	f := newFakeCluster(t, baseline())
	srv, reg, _ := testServer(t, f, nil)
	srv.RunOnce(context.Background())
	before, _ := metricValue(t, reg, "auditor_last_run_timestamp_seconds", nil)

	f.servers[ispbB].Close()
	srv.RunOnce(context.Background())

	after, _ := metricValue(t, reg, "auditor_last_run_timestamp_seconds", nil)
	assert.Equal(t, before, after, "ciclo que falhou não conta como execução")
	v, _ := metricValue(t, reg, "auditor_invariant_ok", map[string]string{"invariant": InvSPIConservation})
	assert.Equal(t, 1.0, v)
	errs, ok := metricValue(t, reg, "auditor_run_errors_total", nil)
	assert.True(t, ok)
	assert.Equal(t, 1.0, errs)
}

func TestServer_RunLoopRunsPeriodicallyUntilCanceled(t *testing.T) {
	f := newFakeCluster(t, baseline())
	srv, reg, _ := testServer(t, f, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)
		srv.Run(ctx)
	}()

	crossOK := func() bool {
		v, ok := metricValue(t, reg, "auditor_invariant_ok", map[string]string{"invariant": InvCrossReconciliation})
		return ok && v == 1
	}
	require.Eventually(t, crossOK, 10*time.Second, 10*time.Millisecond, "o primeiro ciclo publica as métricas")
	first, _ := metricValue(t, reg, "auditor_last_run_timestamp_seconds", nil)
	require.Eventually(t, func() bool {
		ts, _ := metricValue(t, reg, "auditor_last_run_timestamp_seconds", nil)
		return ts > first
	}, 10*time.Second, 10*time.Millisecond, "os ciclos seguintes rodam sozinhos, a cada intervalo")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after the context was canceled")
	}
}

func TestNewServer_TwiceOnSameRegistryReusesMetrics(t *testing.T) {
	f := newFakeCluster(t, baseline())
	reg := prometheus.NewRegistry()
	checker := f.checker(fastOptions())

	a := NewServer(checker, reg, nil, time.Second)
	b := NewServer(checker, reg, nil, time.Second)
	a.RunOnce(context.Background())

	// Os dois compartilham as mesmas séries.
	v, ok := metricValue(t, reg, "auditor_invariant_ok", map[string]string{"invariant": InvSPIConservation})
	assert.True(t, ok)
	assert.Equal(t, 1.0, v)
	assert.NotNil(t, b)
}
