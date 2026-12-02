package auditor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

func TestCollector_SnapshotsReadsEverySourceInISPBOrder(t *testing.T) {
	f := newFakeCluster(t, baseline())

	snaps, err := f.collector(0).Snapshots(context.Background())

	require.NoError(t, err)
	assert.Equal(t, initialTotal, snaps.SPI.InitialTotalCents)
	require.Len(t, snaps.PSPs, 3)
	assert.Equal(t, []string{ispbA, ispbB, ispbC}, []string{snaps.PSPs[0].ISPB, snaps.PSPs[1].ISPB, snaps.PSPs[2].ISPB})
	assert.Equal(t, int64(49_990_000), snaps.PSPs[0].CustomerBalanceCents)
	assert.True(t, snaps.Quiescent())
}

func TestCollector_ListsFollowEveryPage(t *testing.T) {
	in := baseline()
	// 7 transferências e 5 OUT / 4 IN num PSP, para cada lista ter várias páginas.
	for i := range 4 {
		e2e := fmt.Sprintf("EP%02d", i)
		in.Transfers = append(in.Transfers, transfer(e2e, ispbA, ispbB, 100, contracts.TransferSettled))
		in.Payments[ispbA] = append(in.Payments[ispbA], payment(e2e, contracts.DirectionOut, "COMPLETED", 100, ispbB))
		in.Payments[ispbB] = append(in.Payments[ispbB], payment(e2e, contracts.DirectionIn, "COMPLETED", 100, ispbA))
	}
	recount(&in)
	f := newFakeCluster(t, in)

	lists, err := f.collector(2).Lists(context.Background())

	require.NoError(t, err)
	assert.Len(t, lists.Transfers, 7)
	assert.Len(t, lists.Payments[ispbA], 8, "OUT + INTERNAL do PSP A: E1, E3, E4, E5 + 4 novos")
	assert.Len(t, lists.Payments[ispbB], 1+1+4, "OUT E2 + IN E1 + 4 IN novos")
	assert.Len(t, lists.Payments[ispbC], 1)

	// Nenhum item perdido nem repetido: as listas reconstruídas dão o mesmo veredito.
	got := baselineLike(in, lists)
	got.Quiescent = true
	assert.Empty(t, failing(Evaluate(got)), "%v", Evaluate(got))

	requests := f.listRequests()
	transferPages := 0
	for _, r := range requests {
		if strings.HasPrefix(r, "spi ") {
			transferPages++
			assert.Contains(t, r, "limit=2")
		}
	}
	assert.Equal(t, 4, transferPages, "7 transferências com limit=2 = 4 páginas")
	assert.Contains(t, requests, "spi "+pathTransfers+"?limit=2", "a primeira página não leva after")
	assert.Contains(t, requests, "spi "+pathTransfers+"?after=E2&limit=2", "as seguintes levam o Next da anterior")
	assert.Contains(t, requests, ispbA+" "+pathPayments+"?direction=out&limit=2")
	assert.Contains(t, requests, ispbB+" "+pathPayments+"?direction=in&limit=2")
}

// baselineLike monta um Input com as listas coletadas e os snapshots da entrada.
func baselineLike(in Input, lists Lists) Input {
	out := in
	out.Transfers = lists.Transfers
	out.Payments = lists.Payments
	return out
}

func TestCollector_DefaultPageSize(t *testing.T) {
	f := newFakeCluster(t, baseline())
	cfg := f.config(0)
	col, err := NewCollector(cfg, func(string) (*http.Client, error) { return http.DefaultClient, nil })
	require.NoError(t, err)

	_, err = col.Lists(context.Background())

	require.NoError(t, err)
	assert.Contains(t, f.listRequests(), "spi "+pathTransfers+"?limit=5000")
}

func TestCollector_SourceErrors(t *testing.T) {
	tests := []struct {
		name    string
		breakIt func(f *fakeCluster)
		wantErr string
	}{
		{"psp responde 500", func(f *fakeCluster) { f.status[ispbB] = http.StatusInternalServerError }, "psp 00000002"},
		{"spi responde 503", func(f *fakeCluster) { f.status["spi"] = http.StatusServiceUnavailable }, "spi: get " + pathSnapshot + ": status 503"},
		{"psp fora do ar", func(f *fakeCluster) { f.servers[ispbC].Close() }, "psp 00000003"},
		{"spi fora do ar", func(f *fakeCluster) { f.servers["spi"].Close() }, "spi: get"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeCluster(t, baseline())
			tt.breakIt(f)
			col := f.collector(0)

			_, err := col.Snapshots(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)

			_, err = col.Lists(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), strings.SplitN(tt.wantErr, ":", 2)[0])
		})
	}
}

func TestCollector_ReportsEverySourceThatFailed(t *testing.T) {
	f := newFakeCluster(t, baseline())
	f.status[ispbA] = http.StatusInternalServerError
	f.status[ispbC] = http.StatusBadGateway

	_, err := f.collector(0).Snapshots(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "psp 00000001")
	assert.Contains(t, err.Error(), "psp 00000003")
}

func TestCollector_PageFailureMidwayIsAnError(t *testing.T) {
	f := newFakeCluster(t, baseline())
	// A segunda página de transferências falha: não pode virar uma lista curta.
	f.listHook = func(source string, n int) {
		if source == "spi" && n == 2 {
			f.status["spi"] = http.StatusInternalServerError
		}
	}

	_, err := f.collector(2).Lists(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "spi")
}

func TestCollector_CursorThatDoesNotAdvanceIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case pathSnapshot:
			writeFakeJSON(w, contracts.SPISnapshot{})
		case pathTransfers:
			// Sempre devolve o mesmo cursor: um laço infinito se ninguém checar.
			writeFakeJSON(w, contracts.TransferPage{
				Items: []contracts.AuditTransfer{{EndToEndID: "E1"}},
				Next:  "E1",
			})
		default:
			writeFakeJSON(w, contracts.AuditPage{})
		}
	}))
	t.Cleanup(srv.Close)
	cfg := Config{SPIURL: srv.URL, PSPs: []PSPTarget{{ISPB: ispbA, URL: srv.URL}}}
	col, err := NewCollector(cfg, func(string) (*http.Client, error) { return srv.Client(), nil })
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = col.Lists(ctx)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not advance")
}

func TestCollector_SnapshotOfAnotherParticipantIsAnError(t *testing.T) {
	f := newFakeCluster(t, baseline())
	// A URL do PSP A passa a responder pelo B.
	cfg := f.config(0)
	cfg.PSPs[0].URL = f.servers[ispbB].URL
	col, err := NewCollector(cfg, func(string) (*http.Client, error) { return http.DefaultClient, nil })
	require.NoError(t, err)

	_, err = col.Snapshots(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "snapshot is for ispb 00000002")
}

func TestCollector_UnexpectedDirectionIsAnError(t *testing.T) {
	f := newFakeCluster(t, baseline())
	inner := f.servers[ispbA].Config.Handler
	// O PSP A lista um IN dentro de direction=out.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == pathPayments && r.URL.Query().Get("direction") == "out" {
			writeFakeJSON(w, contracts.AuditPage{Items: []contracts.AuditPayment{payment("EZ", contracts.DirectionIn, "COMPLETED", 1, ispbB)}})
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	cfg := f.config(0)
	cfg.PSPs[0].URL = srv.URL
	col, err := NewCollector(cfg, func(string) (*http.Client, error) { return http.DefaultClient, nil })
	require.NoError(t, err)

	_, err = col.Lists(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "direction=out page has a")
}

func TestCollector_InPageWithoutDirectionIsTreatedAsIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == pathPayments && r.URL.Query().Get("direction") == "in":
			writeFakeJSON(w, contracts.AuditPage{Items: []contracts.AuditPayment{{EndToEndID: "E1", Status: "COMPLETED", AmountCents: 5}}})
		case r.URL.Path == pathPayments:
			writeFakeJSON(w, contracts.AuditPage{})
		default:
			writeFakeJSON(w, contracts.TransferPage{})
		}
	}))
	t.Cleanup(srv.Close)
	col, err := NewCollector(Config{SPIURL: srv.URL, PSPs: []PSPTarget{{ISPB: ispbA, URL: srv.URL}}},
		func(string) (*http.Client, error) { return srv.Client(), nil })
	require.NoError(t, err)

	lists, err := col.Lists(context.Background())

	require.NoError(t, err)
	require.Len(t, lists.Payments[ispbA], 1)
	assert.Equal(t, contracts.DirectionIn, lists.Payments[ispbA][0].Direction)
}

func TestCollector_UndecodableBodyIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>not json</html>"))
	}))
	t.Cleanup(srv.Close)
	col, err := NewCollector(Config{SPIURL: srv.URL, PSPs: []PSPTarget{{ISPB: ispbA, URL: srv.URL}}},
		func(string) (*http.Client, error) { return srv.Client(), nil })
	require.NoError(t, err)

	err = col.PingSPI(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode")
}

func TestNewCollector_UsesURLHostAsServerName(t *testing.T) {
	var names []string
	cfg := Config{
		SPIURL: "https://spi:8443/",
		PSPs: []PSPTarget{
			{ISPB: ispbB, URL: "https://psp-b:8443"},
			{ISPB: ispbA, URL: "https://psp-a:8443"},
		},
	}

	_, err := NewCollector(cfg, func(serverName string) (*http.Client, error) {
		names = append(names, serverName)
		return http.DefaultClient, nil
	})

	require.NoError(t, err)
	assert.Equal(t, []string{"spi", "psp-a", "psp-b"}, names)
}

func TestNewCollector_FactoryErrorIsReported(t *testing.T) {
	cfg := Config{SPIURL: "https://spi:8443", PSPs: []PSPTarget{{ISPB: ispbA, URL: "https://psp-a:8443"}}}

	_, err := NewCollector(cfg, func(string) (*http.Client, error) { return nil, fmt.Errorf("no certificate") })

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no certificate")
}

func TestSnapshots_Quiescent(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(s *Snapshots)
		want   bool
	}{
		{"em repouso", func(*Snapshots) {}, true},
		{"transferencia aguardando aceite", func(s *Snapshots) {
			s.SPI.Transfers = map[contracts.TransferStatus]contracts.StatusTotals{contracts.TransferAwaitingAccept: {Count: 1}}
		}, false},
		{"outbox do SPI", func(s *Snapshots) { s.SPI.OutboxPending = 1 }, false},
		{"pagamento PENDING", func(s *Snapshots) {
			s.PSPs[1].Outbound = map[contracts.PaymentStatus]contracts.StatusTotals{contracts.PaymentPending: {Count: 1}}
		}, false},
		{"inbound ACCEPTED", func(s *Snapshots) {
			s.PSPs[2].Inbound = map[contracts.InboundStatus]contracts.StatusTotals{contracts.InboundAccepted: {Count: 1}}
		}, false},
		{"outbox de PSP", func(s *Snapshots) { s.PSPs[0].OutboxPending = 4 }, false},
		{"contador zerado explicito", func(s *Snapshots) {
			s.PSPs[0].Outbound = map[contracts.PaymentStatus]contracts.StatusTotals{contracts.PaymentPending: {Count: 0}}
		}, true},
		{"completos e rejeitados nao pesam", func(s *Snapshots) {
			s.PSPs[0].Outbound = map[contracts.PaymentStatus]contracts.StatusTotals{contracts.PaymentCompleted: {Count: 9}, contracts.PaymentRejected: {Count: 2}}
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := Snapshots{PSPs: make([]contracts.PSPSnapshot, 3)}
			tt.mutate(&s)
			assert.Equal(t, tt.want, s.Quiescent())
		})
	}
}

func TestSnapshots_Stable(t *testing.T) {
	mk := func() Snapshots {
		in := baseline()
		return Snapshots{SPI: in.SPI, PSPs: in.PSPs}
	}
	tests := []struct {
		name   string
		mutate func(s *Snapshots)
		want   bool
	}{
		{"identicos", func(*Snapshots) {}, true},
		{"so o instante da leitura muda", func(s *Snapshots) {
			s.SPI.TakenAt = time.Now()
			s.PSPs[0].TakenAt = time.Now()
		}, true},
		{"estado ausente equivale a zero", func(s *Snapshots) {
			s.PSPs[0].Outbound[contracts.PaymentPending] = contracts.StatusTotals{}
			s.SPI.Transfers[contracts.TransferAwaitingAccept] = contracts.StatusTotals{}
		}, true},
		{"mapa nulo equivale a vazio", func(s *Snapshots) { s.PSPs[0].Inbound = nil }, true},              // o PSP A não tem nenhum IN
		{"mapa que perdeu um estado com contagem", func(s *Snapshots) { s.PSPs[2].Inbound = nil }, false}, // o PSP C tem um IN REJECTED
		{"saldo de cliente", func(s *Snapshots) { s.PSPs[1].CustomerBalanceCents++ }, false},
		{"livro-razao", func(s *Snapshots) { s.PSPs[1].LedgerBalanceCents++ }, false},
		{"reserva", func(s *Snapshots) { s.SPI.Reserves[ispbA]-- }, false},
		{"valor bloqueado", func(s *Snapshots) { s.SPI.HeldCents = 1 }, false},
		{"contador de estado", func(s *Snapshots) {
			t := s.PSPs[0].Outbound[contracts.PaymentCompleted]
			t.Count++
			s.PSPs[0].Outbound[contracts.PaymentCompleted] = t
		}, false},
		{"valor de estado", func(s *Snapshots) {
			t := s.SPI.Transfers[contracts.TransferSettled]
			t.AmountCents++
			s.SPI.Transfers[contracts.TransferSettled] = t
		}, false},
		{"liquidacoes duplicadas", func(s *Snapshots) { s.SPI.DuplicateSettlements = 1 }, false},
		{"numero de contas", func(s *Snapshots) { s.PSPs[0].AccountsCount++ }, false},
		{"quantidade de PSPs", func(s *Snapshots) { s.PSPs = s.PSPs[:2] }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := mk(), mk()
			tt.mutate(&b)
			assert.Equal(t, tt.want, a.Stable(b))
			assert.Equal(t, tt.want, b.Stable(a), "simétrica")
		})
	}
}
