package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/internal/auditor"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

const (
	ispbA = "00000001"
	ispbB = "00000002"
	ispbC = "00000003"
)

// system é um SPI e três PSPs de mentira, em repouso e corretos: uma
// transferência A -> B de R$ 10,00 liquidada. Os testes alteram os campos
// para provocar violações.
type system struct {
	mu        sync.Mutex
	spi       contracts.SPISnapshot
	psps      map[string]contracts.PSPSnapshot
	transfers []contracts.AuditTransfer
	payments  map[string][]contracts.AuditPayment
	servers   map[string]*httptest.Server
}

func newSystem(t *testing.T) *system {
	t.Helper()
	return newSystemWith(t, httptest.NewServer)
}

// newSystemWith é newSystem com o servidor de cada fonte iniciado por start
// (os testes de mTLS passam servidores TLS).
func newSystemWith(t *testing.T, start func(http.Handler) *httptest.Server) *system {
	t.Helper()
	completed := contracts.StatusTotals{Count: 1, AmountCents: 1000}
	s := &system{
		spi: contracts.SPISnapshot{
			InitialTotalCents: 3_000_000,
			Reserves:          map[string]int64{ispbA: 999_000, ispbB: 1_001_000, ispbC: 1_000_000},
			Transfers:         map[contracts.TransferStatus]contracts.StatusTotals{contracts.TransferSettled: completed},
		},
		psps: map[string]contracts.PSPSnapshot{
			ispbA: {ISPB: ispbA, CustomerBalanceCents: 999_000, LedgerBalanceCents: 999_000,
				Outbound: map[contracts.PaymentStatus]contracts.StatusTotals{contracts.PaymentCompleted: completed}},
			ispbB: {ISPB: ispbB, CustomerBalanceCents: 1_001_000, LedgerBalanceCents: 1_001_000,
				Inbound: map[contracts.InboundStatus]contracts.StatusTotals{contracts.InboundCompleted: completed}},
			ispbC: {ISPB: ispbC, CustomerBalanceCents: 1_000_000, LedgerBalanceCents: 1_000_000},
		},
		transfers: []contracts.AuditTransfer{
			{EndToEndID: "E1", PayerISPB: ispbA, PayeeISPB: ispbB, AmountCents: 1000, Status: contracts.TransferSettled},
		},
		payments: map[string][]contracts.AuditPayment{
			ispbA: {{EndToEndID: "E1", Direction: contracts.DirectionOut, Status: "COMPLETED", AmountCents: 1000, CounterpartyISPB: ispbB}},
			ispbB: {{EndToEndID: "E1", Direction: contracts.DirectionIn, Status: "COMPLETED", AmountCents: 1000, CounterpartyISPB: ispbA}},
		},
		servers: map[string]*httptest.Server{},
	}
	for _, source := range []string{"spi", ispbA, ispbB, ispbC} {
		srv := start(s.handler(source))
		t.Cleanup(srv.Close)
		s.servers[source] = srv
	}

	t.Setenv("TLS_ENABLED", "false")
	t.Setenv("AUDITOR_SPI_URL", s.servers["spi"].URL)
	t.Setenv("AUDITOR_PSP_URLS",
		ispbA+"="+s.servers[ispbA].URL+","+ispbB+"="+s.servers[ispbB].URL+","+ispbC+"="+s.servers[ispbC].URL)

	previous := checkerOptions
	checkerOptions = auditor.Options{PollInterval: 5 * time.Millisecond, StableGap: 20 * time.Millisecond, RecheckDelay: 5 * time.Millisecond}
	t.Cleanup(func() { checkerOptions = previous })
	return s
}

func (s *system) handler(source string) http.Handler {
	write := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/audit/snapshot", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if source == "spi" {
			write(w, s.spi)
			return
		}
		write(w, s.psps[source])
	})
	mux.HandleFunc("GET /internal/v1/audit/transfers", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		write(w, contracts.TransferPage{Items: s.transfers})
	})
	mux.HandleFunc("GET /internal/v1/audit/payments", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		wantIn := r.URL.Query().Get("direction") == "in"
		var items []contracts.AuditPayment
		for _, p := range s.payments[source] {
			if (p.Direction == contracts.DirectionIn) == wantIn {
				items = append(items, p)
			}
		}
		write(w, contracts.AuditPage{Items: items})
	})
	return mux
}

func (s *system) edit(fn func(s *system)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

func check(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code = runCheck(ctx, args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func decodeReport(t *testing.T, stdout string) contracts.AuditReport {
	t.Helper()
	var rep contracts.AuditReport
	require.NoError(t, json.Unmarshal([]byte(stdout), &rep), "stdout deve ser o relatório em JSON: %q", stdout)
	return rep
}

func TestRunCheck_OKExitsZeroAndPrintsIndentedReport(t *testing.T) {
	newSystem(t)

	code, stdout, stderr := check(t)

	assert.Equal(t, 0, code, "stderr=%q", stderr)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "\n  \"ok\": true", "JSON indentado com 2 espaços")
	rep := decodeReport(t, stdout)
	assert.True(t, rep.OK)
	assert.True(t, rep.Quiescent)
	assert.Len(t, rep.Invariants, 7)
	assert.Len(t, rep.PSPs, 3)
	for _, inv := range rep.Invariants {
		assert.True(t, inv.OK, "%s: %s", inv.Name, inv.Detail)
	}
}

func TestRunCheck_WaitFlagFormsAreAccepted(t *testing.T) {
	newSystem(t)

	for _, args := range [][]string{{"--wait=1s"}, {"-wait=1s"}, {"--wait", "1s"}} {
		code, stdout, stderr := check(t, args...)

		assert.Equal(t, 0, code, "args=%v stderr=%q", args, stderr)
		assert.True(t, decodeReport(t, stdout).OK, "args=%v", args)
	}
}

func TestRunCheck_ViolationExitsOneButStillPrintsTheReport(t *testing.T) {
	s := newSystem(t)
	s.edit(func(s *system) { s.spi.DuplicateSettlements = 2 })

	code, stdout, stderr := check(t)

	assert.Equal(t, 1, code)
	assert.Empty(t, stderr)
	rep := decodeReport(t, stdout)
	assert.False(t, rep.OK)
	var failed []string
	for _, inv := range rep.Invariants {
		if !inv.OK {
			failed = append(failed, inv.Name)
		}
	}
	assert.Equal(t, []string{"no_duplicate_settlement"}, failed)
}

func TestRunCheck_CrossReconciliationViolationExitsOne(t *testing.T) {
	s := newSystem(t)
	// O recebedor nunca registrou o crédito.
	s.edit(func(s *system) {
		s.payments[ispbB] = nil
		s.psps[ispbB] = contracts.PSPSnapshot{ISPB: ispbB, CustomerBalanceCents: 1_001_000, LedgerBalanceCents: 1_001_000}
	})

	code, stdout, _ := check(t)

	assert.Equal(t, 1, code)
	rep := decodeReport(t, stdout)
	for _, inv := range rep.Invariants {
		if inv.Name == "cross_reconciliation" {
			assert.False(t, inv.OK)
			assert.Contains(t, inv.Detail, "settled_without_in=1")
		}
	}
}

func TestRunCheck_WaitThatExpiresExitsOne(t *testing.T) {
	s := newSystem(t)
	s.edit(func(s *system) {
		s.psps[ispbA] = contracts.PSPSnapshot{ISPB: ispbA, CustomerBalanceCents: 999_000, LedgerBalanceCents: 999_000,
			Outbound: map[contracts.PaymentStatus]contracts.StatusTotals{contracts.PaymentPending: {Count: 1, AmountCents: 5}}}
	})

	start := time.Now()
	code, stdout, _ := check(t, "--wait=200ms")

	assert.Equal(t, 1, code)
	assert.GreaterOrEqual(t, time.Since(start), 200*time.Millisecond)
	rep := decodeReport(t, stdout)
	assert.False(t, rep.Quiescent)
	assert.False(t, rep.OK)
	assert.Len(t, rep.Invariants, 7)
	for _, inv := range rep.Invariants[3:] {
		assert.False(t, inv.OK, inv.Name)
		assert.Equal(t, "not quiescent within 200ms: psp 00000001 pending=1 (5c)", inv.Detail)
	}
}

func TestRunCheck_NotQuiescentWithoutWaitIsOKWhenAlwaysInvariantsHold(t *testing.T) {
	s := newSystem(t)
	s.edit(func(s *system) { s.spi.OutboxPending = 1 })

	code, stdout, _ := check(t)

	assert.Equal(t, 0, code, "sem --wait, a quiescência não é exigida")
	rep := decodeReport(t, stdout)
	assert.False(t, rep.Quiescent)
	assert.True(t, rep.OK)
}

func TestRunCheck_WaitThatSucceedsAfterTheSystemSettles(t *testing.T) {
	s := newSystem(t)
	s.edit(func(s *system) { s.spi.OutboxPending = 1 })
	go func() {
		time.Sleep(100 * time.Millisecond)
		s.edit(func(s *system) { s.spi.OutboxPending = 0 })
	}()

	code, stdout, stderr := check(t, "--wait=10s")

	assert.Equal(t, 0, code, "stderr=%q", stderr)
	assert.True(t, decodeReport(t, stdout).Quiescent)
}

func TestRunCheck_SourceDownExitsOneWithErrorOnStderr(t *testing.T) {
	s := newSystem(t)
	s.servers[ispbB].Close()

	code, stdout, stderr := check(t)

	assert.Equal(t, 1, code)
	assert.Empty(t, stdout, "sem dados não há relatório")
	assert.Contains(t, stderr, "auditor check:")
	assert.Contains(t, stderr, "psp 00000002")
}

func TestRunCheck_InvalidUsageExitsOne(t *testing.T) {
	newSystem(t)

	tests := []struct {
		name string
		args []string
		want string
	}{
		{"flag desconhecida", []string{"--bogus"}, "flag provided but not defined"},
		{"wait invalido", []string{"--wait=soon"}, "invalid value"},
		{"wait negativo", []string{"--wait=-5s"}, "must not be negative"},
		{"argumento sobrando", []string{"now"}, "unexpected argument"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := check(t, tt.args...)

			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, tt.want)
		})
	}
}

func TestRunCheck_HelpExitsZero(t *testing.T) {
	newSystem(t)

	code, stdout, stderr := check(t, "-h")

	assert.Equal(t, 0, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "-wait")
}

func TestRunCheck_InvalidConfigExitsOne(t *testing.T) {
	newSystem(t)
	t.Setenv("AUDITOR_PSP_URLS", "00000001")

	code, stdout, stderr := check(t)

	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "config")
}

func TestRunCheck_TLSWithoutCertificatesExitsOne(t *testing.T) {
	newSystem(t)
	t.Setenv("TLS_ENABLED", "true")
	t.Setenv("TLS_CA_FILE", "")
	t.Setenv("TLS_CERT_FILE", "")
	t.Setenv("TLS_KEY_FILE", "")

	code, stdout, stderr := check(t)

	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "tls")
}

func TestRunCheck_CanceledContextExitsOne(t *testing.T) {
	s := newSystem(t)
	s.edit(func(s *system) { s.spi.OutboxPending = 1 }) // nunca acalma
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var out, errOut bytes.Buffer

	code := runCheck(ctx, []string{"--wait=1m"}, &out, &errOut)

	assert.Equal(t, 1, code)
	assert.Empty(t, out.String())
	assert.Contains(t, errOut.String(), "auditor check:")
}

// freeAddr devolve um endereço local livre para o servidor do teste.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

// opsGet consulta o handler de operações (/metrics, /readyz) sem rede.
func opsGet(app *platform.App, path string) (int, string) {
	rec := httptest.NewRecorder()
	app.Ops.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestRunServer_ServesReportMetricsAndReadiness(t *testing.T) {
	s := newSystem(t)
	t.Setenv("AUDITOR_INTERVAL", "100ms")
	addr := freeAddr(t)
	reg := platform.NewRegistry()
	app := &platform.App{
		Name:     "auditor",
		Config:   platform.Common{ServiceName: "auditor", HTTPAddr: addr},
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registry: reg,
		Ops:      platform.NewOps(reg),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runServer(ctx, app) }()

	// GET /v1/report responde 200 com o relatório.
	var rep contracts.AuditReport
	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + addr + "/v1/report?wait=5s")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&rep) == nil
	}, 10*time.Second, 20*time.Millisecond, "servidor não respondeu")
	assert.True(t, rep.OK)
	assert.True(t, rep.Quiescent)
	assert.Len(t, rep.Invariants, 7)

	// A verificação periódica publica auditor_invariant_ok.
	require.Eventually(t, func() bool {
		_, body := opsGet(app, "/metrics")
		return strings.Contains(body, `auditor_invariant_ok{invariant="cross_reconciliation"} 1`) &&
			strings.Contains(body, "auditor_quiescent 1")
	}, 10*time.Second, 20*time.Millisecond, "métricas não publicadas")

	// Readiness: consegue falar com o SPI.
	code, body := opsGet(app, "/readyz")
	assert.Equal(t, http.StatusOK, code, body)
	s.servers["spi"].Close()
	code, body = opsGet(app, "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, code, body)
	assert.Contains(t, body, "spi")

	// Com o SPI fora o relatório vira 503.
	resp, err := http.Get("http://" + addr + "/v1/report")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

	// Encerramento limpo.
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("runServer did not stop")
	}
}

func TestRunServer_InvalidConfigFails(t *testing.T) {
	newSystem(t)
	t.Setenv("AUDITOR_PSP_URLS", "garbage")
	reg := platform.NewRegistry()
	app := &platform.App{Name: "auditor", Config: platform.Common{HTTPAddr: freeAddr(t)}, Registry: reg, Ops: platform.NewOps(reg),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	err := runServer(context.Background(), app)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "config")
}
