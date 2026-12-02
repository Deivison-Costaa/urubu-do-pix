//go:build integration

package psp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
)

// populateMix cria uma mistura de operações e devolve os EndToEndIDs de saída e entrada.
func populateMix(t *testing.T, e *consumerEnv) (out, in []string) {
	t.Helper()
	ctx := ctxT(t)

	p1 := e.pendingPayment(t, "cliente-a-001", "p1", 10_000) // fica PENDING
	p2 := e.pendingPayment(t, "cliente-a-001", "p2", 20_000)
	p3 := e.pendingPayment(t, "cliente-a-001", "p3", 30_000)
	require.NoError(t, e.h.HandleEnvelope(ctx, mustEnv(t, contracts.MsgSettlementNotice, p2.EndToEndID, payerNotice(p2, contracts.TransferSettled, ""))))
	require.NoError(t, e.h.HandleEnvelope(ctx, mustEnv(t, contracts.MsgSettlementNotice, p3.EndToEndID, payerNotice(p3, contracts.TransferRejected, contracts.ReasonTimeout))))

	// Recusado por saldo.
	payer := mustAccount(t, e.store, "cliente-a-002")
	p4, err := e.store.CreateExternal(ctx, newPaymentFor(e.cfg, payer, "p4", 2_000_000), payer)
	require.NoError(t, err)
	require.Equal(t, contracts.PaymentRejected, p4.Payment.Status)

	// Transferência interna.
	internal := newPaymentFor(e.cfg, payer, "p5", 5_000)
	internal.PayeeISPB, internal.PayeeAccount = e.cfg.ISPB, "000003"
	p5, err := e.store.CreateInternal(ctx, internal, payer)
	require.NoError(t, err)
	require.Equal(t, contracts.PaymentCompleted, p5.Payment.Status)

	// Entradas: uma aceita (pendente), uma liquidada, uma rejeitada.
	i1, i2, i3 := newE2E(), newE2E(), newE2E()
	require.NoError(t, e.h.HandleEnvelope(ctx, mustEnv(t, contracts.MsgCreditRequest, i1, creditRequest(i1, "000004", 2_000))))
	require.NoError(t, e.h.HandleEnvelope(ctx, mustEnv(t, contracts.MsgCreditRequest, i2, creditRequest(i2, "000004", 3_000))))
	require.NoError(t, e.h.HandleEnvelope(ctx, mustEnv(t, contracts.MsgSettlementNotice, i2, notice(i2, contracts.RolePayee, contracts.TransferSettled, "000004", 3_000))))
	require.NoError(t, e.h.HandleEnvelope(ctx, mustEnv(t, contracts.MsgCreditRequest, i3, creditRequest(i3, "999999", 4_000))))

	return []string{p1.EndToEndID, p2.EndToEndID, p3.EndToEndID, p4.Payment.EndToEndID, p5.Payment.EndToEndID}, []string{i1, i2, i3}
}

func TestSnapshotMatchesAfterMixedOperations(t *testing.T) {
	e := newConsumerEnv(t)
	populateMix(t, e)

	snap, err := NewAudit(e.pool, e.cfg.ISPB).Snapshot(ctxT(t))

	require.NoError(t, err)
	assert.Equal(t, "00000001", snap.ISPB)
	assert.WithinDuration(t, time.Now(), snap.TakenAt, time.Minute)
	assert.Equal(t, int64(5), snap.AccountsCount)
	// 5 x 1.000.000, menos p1 e p2 (saíram), p3 foi devolvido, interna conserva, mais a entrada de 3.000.
	assert.Equal(t, int64(5_000_000-10_000-20_000+3_000), snap.CustomerBalanceCents)
	assert.Equal(t, snap.CustomerBalanceCents, snap.LedgerBalanceCents, "Σ lançamentos = Σ saldos")

	assert.Equal(t, map[contracts.PaymentStatus]contracts.StatusTotals{
		contracts.PaymentPending:   {Count: 1, AmountCents: 10_000},
		contracts.PaymentCompleted: {Count: 2, AmountCents: 25_000}, // p2 e a interna p5
		contracts.PaymentRefunded:  {Count: 1, AmountCents: 30_000},
		contracts.PaymentRejected:  {Count: 1, AmountCents: 2_000_000},
	}, snap.Outbound)
	assert.Equal(t, map[contracts.InboundStatus]contracts.StatusTotals{
		contracts.InboundAccepted:  {Count: 1, AmountCents: 2_000},
		contracts.InboundCompleted: {Count: 1, AmountCents: 3_000},
		contracts.InboundRejected:  {Count: 1, AmountCents: 4_000},
	}, snap.Inbound)
	assert.Equal(t, int64(3+3), snap.OutboxPending, "3 ordens + 3 respostas ao SPI ainda não publicadas")
	requireConsistent(t, e.pool)
}

func TestSnapshotOfEmptyPSPHasAllStatusesAtZero(t *testing.T) {
	pool, cfg := newPSPDB(t, 0, 0)

	snap, err := NewAudit(pool, cfg.ISPB).Snapshot(ctxT(t))

	require.NoError(t, err)
	assert.Zero(t, snap.AccountsCount)
	assert.Len(t, snap.Outbound, 4)
	assert.Len(t, snap.Inbound, 3)
	assert.Zero(t, snap.Outbound[contracts.PaymentPending].Count)
}

// O snapshot é uma visão consistente mesmo com movimentação concorrente: Σ saldos = Σ lançamentos em todos.
func TestSnapshotIsConsistentUnderConcurrentWrites(t *testing.T) {
	env := newServiceEnv(t, 5)
	audit := NewAudit(env.pool, env.cfg.ISPB)
	ctx, cancel := context.WithCancel(ctxT(t))
	defer cancel()

	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				_, _ = env.svc.CreatePayment(context.Background(), SeedOwnerID("a", w+1), fmt.Sprintf("w%d-%d", w, i),
					contracts.PaymentRequest{PixKey: SeedPixKey(SeedOwnerID("a", 5)), AmountCents: 100})
			}
		})
	}
	for range 25 {
		snap, err := audit.Snapshot(context.Background())
		require.NoError(t, err)
		require.Equal(t, snap.CustomerBalanceCents, snap.LedgerBalanceCents, "visão inconsistente")
	}
	cancel()
	wg.Wait()
}

func TestAuditPaymentsListsAndPaginates(t *testing.T) {
	e := newConsumerEnv(t)
	out, in := populateMix(t, e)
	audit := NewAudit(e.pool, e.cfg.ISPB)
	ctx := ctxT(t)

	page, err := audit.Payments(ctx, "out", "", 1000)
	require.NoError(t, err)
	require.Len(t, page.Items, 5)
	assert.Empty(t, page.Next, "página incompleta: acabou")
	sortedOut := append([]string(nil), out...)
	sort.Strings(sortedOut)
	var gotIDs []string
	byID := map[string]contracts.AuditPayment{}
	for _, it := range page.Items {
		gotIDs = append(gotIDs, it.EndToEndID)
		byID[it.EndToEndID] = it
	}
	assert.Equal(t, sortedOut, gotIDs, "ordenado por EndToEndID")
	assert.Equal(t, contracts.AuditPayment{EndToEndID: out[0], Direction: contracts.DirectionOut, Status: "PENDING", AmountCents: 10_000, CounterpartyISPB: "00000002"}, byID[out[0]])
	assert.Equal(t, contracts.AuditPayment{EndToEndID: out[2], Direction: contracts.DirectionOut, Status: "REFUNDED", AmountCents: 30_000, CounterpartyISPB: "00000002"}, byID[out[2]])
	assert.Equal(t, contracts.AuditPayment{EndToEndID: out[4], Direction: contracts.DirectionInternal, Status: "COMPLETED", AmountCents: 5_000, CounterpartyISPB: "00000001"}, byID[out[4]])
	assert.Equal(t, "REJECTED", byID[out[3]].Status)

	// Paginação com cursor: páginas de 2 cobrem tudo, sem repetir nem pular.
	var seen []string
	after := ""
	for pages := 0; pages < 10; pages++ {
		p, err := audit.Payments(ctx, "out", after, 2)
		require.NoError(t, err)
		for _, it := range p.Items {
			seen = append(seen, it.EndToEndID)
		}
		if p.Next == "" {
			break
		}
		assert.Equal(t, p.Items[len(p.Items)-1].EndToEndID, p.Next, "o cursor é o último item")
		after = p.Next
	}
	assert.Equal(t, sortedOut, seen)

	// Total múltiplo do limite: a última página vem vazia, com Next vazio.
	full, err := audit.Payments(ctx, "in", "", 3)
	require.NoError(t, err)
	require.Len(t, full.Items, 3)
	require.NotEmpty(t, full.Next)
	last, err := audit.Payments(ctx, "in", full.Next, 3)
	require.NoError(t, err)
	assert.Empty(t, last.Items)
	assert.Empty(t, last.Next)
	assert.NotNil(t, last.Items, "lista vazia, nunca null")

	sortedIn := append([]string(nil), in...)
	sort.Strings(sortedIn)
	for i, it := range full.Items {
		assert.Equal(t, sortedIn[i], it.EndToEndID)
		assert.Equal(t, contracts.DirectionIn, it.Direction)
		assert.Equal(t, "00000002", it.CounterpartyISPB)
	}
}

func TestAuditHTTPEndpoints(t *testing.T) {
	e := newConsumerEnv(t)
	populateMix(t, e)
	svc := NewService(e.cfg, e.store, &fakeDict{}, &fakeFraud{}, e.metrics)
	h := &harness{t: t, cfg: e.cfg, handler: NewHandler(e.cfg, svc, e.store, NewAudit(e.pool, e.cfg.ISPB), nil)}

	rec := h.do(http.MethodGet, "/internal/v1/audit/snapshot", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var snap contracts.PSPSnapshot
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &snap))
	assert.Equal(t, snap.CustomerBalanceCents, snap.LedgerBalanceCents)
	assert.Equal(t, int64(1), snap.Inbound[contracts.InboundAccepted].Count)

	rec = h.do(http.MethodGet, "/internal/v1/audit/payments?direction=out&limit=2", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var page contracts.AuditPage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	assert.Len(t, page.Items, 2)
	assert.NotEmpty(t, page.Next)

	rec = h.do(http.MethodGet, "/internal/v1/audit/payments?direction=out&after="+page.Next+"&limit=500", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	assert.Len(t, page.Items, 3)

	assert.Equal(t, http.StatusBadRequest, h.do(http.MethodGet, "/internal/v1/audit/payments", "", "", nil).Code)
	assert.Equal(t, http.StatusBadRequest, h.do(http.MethodGet, "/internal/v1/audit/payments?direction=sideways", "", "", nil).Code)
	assert.Equal(t, http.StatusBadRequest, h.do(http.MethodGet, "/internal/v1/audit/payments?direction=in&limit=0", "", "", nil).Code)
}

// ---------------------------------------------------------------- registrador de chaves

func TestKeyRegistrar(t *testing.T) {
	pool := dbtest.Pool(t)
	cfg := testConfig()
	cfg.SeedAccounts = 5
	require.NoError(t, Migrate(ctxT(t), pool))
	_, err := Seed(ctxT(t), pool, cfg, nil)
	require.NoError(t, err)

	var (
		mu       sync.Mutex
		hits     = map[string]int{}
		bodies   = map[string]contracts.RegisterKeyRequest{}
		flaky    = "cliente-a-004@urubu.pix"
		conflict = "cliente-a-003@urubu.pix"
		flakyOK  bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path[len("/v1/keys/"):]
		var body contracts.RegisterKeyRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		mu.Lock()
		defer mu.Unlock()
		hits[key]++
		bodies[key] = body
		switch {
		case r.Method != http.MethodPut:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case key == conflict:
			w.WriteHeader(http.StatusConflict)
		case key == flaky && !flakyOK:
			w.WriteHeader(http.StatusServiceUnavailable)
		case key == "cliente-a-001@urubu.pix":
			w.WriteHeader(http.StatusOK) // já registrada, idêntica
		default:
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()
	reg := NewKeyRegistrar(pool, NewDictClient(srv.URL, srv.Client()), cfg.ISPB, nil)
	ctx := ctxT(t)

	require.Error(t, reg.CheckRegistered(ctx), "nada registrado ainda: não está pronto")

	// Rodada 1: uma chave falha (503), uma dá conflito, três registram.
	pending, err := reg.RegisterPending(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, pending, "só a instável continua pendente; o conflito não conta")
	assert.Equal(t, 3, scalar[int](t, pool, `SELECT count(*) FROM pix_keys WHERE registered_at IS NOT NULL`))
	assert.Equal(t, 1, scalar[int](t, pool, `SELECT count(*) FROM pix_keys WHERE dict_conflict`))
	assert.Equal(t, conflict, scalar[string](t, pool, `SELECT key FROM pix_keys WHERE dict_conflict`))
	require.Error(t, reg.CheckRegistered(ctx))

	// O corpo do PUT leva o vínculo completo da conta.
	mu.Lock()
	assert.Equal(t, contracts.RegisterKeyRequest{
		KeyType: contracts.KeyEmail, ISPB: "00000001", Account: "000002", OwnerID: "cliente-a-002", OwnerName: "Cliente A 002",
	}, bodies["cliente-a-002@urubu.pix"])
	flakyOK = true
	mu.Unlock()

	// Rodada 2: a instável passa; o conflito NÃO é tentado de novo; as registradas também não.
	pending, err = reg.RegisterPending(ctx)
	require.NoError(t, err)
	assert.Zero(t, pending)
	require.NoError(t, reg.CheckRegistered(ctx), "tudo registrado (ou em conflito): pronto")
	mu.Lock()
	assert.Equal(t, 1, hits[conflict], "conflito não fica tentando para sempre")
	assert.Equal(t, 1, hits["cliente-a-001@urubu.pix"])
	assert.Equal(t, 2, hits[flaky])
	mu.Unlock()

	// Rodada 3: nada a fazer, nenhuma chamada nova.
	before := totalHits(&mu, hits)
	pending, err = reg.RegisterPending(ctx)
	require.NoError(t, err)
	assert.Zero(t, pending)
	assert.Equal(t, before, totalHits(&mu, hits))
}

func totalHits(mu *sync.Mutex, hits map[string]int) int {
	mu.Lock()
	defer mu.Unlock()
	n := 0
	for _, v := range hits {
		n += v
	}
	return n
}

// Com o DICT fora do ar na subida, o laço de Run insiste até ele aparecer.
func TestKeyRegistrarRunRetriesUntilDictIsUp(t *testing.T) {
	pool := dbtest.Pool(t)
	cfg := testConfig()
	cfg.SeedAccounts = 3
	require.NoError(t, Migrate(ctxT(t), pool))
	_, err := Seed(ctxT(t), pool, cfg, nil)
	require.NoError(t, err)

	var up bool
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if !up {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	reg := NewKeyRegistrar(pool, NewDictClient(srv.URL, srv.Client()), cfg.ISPB, nil)
	reg.fastWait, reg.slowWait = 20*time.Millisecond, 50*time.Millisecond

	ctx, cancel := context.WithCancel(ctxT(t))
	done := make(chan error, 1)
	go func() { done <- reg.Run(ctx) }()

	time.Sleep(150 * time.Millisecond)
	require.Error(t, reg.CheckRegistered(ctx), "DICT fora do ar: não está pronto")
	mu.Lock()
	up = true
	mu.Unlock()

	require.Eventually(t, func() bool { return reg.CheckRegistered(ctx) == nil }, 10*time.Second, 20*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("registrar did not stop")
	}
}
