//go:build integration

package spi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

func getJSON[T any](t testing.TB, url string, wantStatus int) T {
	t.Helper()
	resp, err := http.Get(url) //nolint:gosec // URL do servidor de teste
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, wantStatus, resp.StatusCode, string(body))
	var v T
	require.NoError(t, json.Unmarshal(body, &v), string(body))
	return v
}

// 9. Snapshot e paginação de transfers, pela API HTTP.
func TestAuditSnapshotAndTransfersPagination(t *testing.T) {
	e := newEnv(t)
	srv := httptest.NewServer(e.svc.Handler(platform.RequirePeers(false)))
	t.Cleanup(srv.Close)

	// 15 transferências: 5 liquidadas, 3 recusadas pelo recebedor, 4 em espera,
	// 2 inválidas e 1 sem reserva.
	var (
		settledAmt, awaitingAmt int64
		all                     []contracts.PaymentOrder
	)
	for i := 0; i < 5; i++ {
		o := newOrder(ispbA, ispbB, 1_000+int64(i))
		require.NoError(t, e.place(o))
		require.NoError(t, e.accept(o))
		settledAmt += o.AmountCents
		all = append(all, o)
	}
	for i := 0; i < 3; i++ {
		o := newOrder(ispbB, ispbC, 2_000+int64(i))
		require.NoError(t, e.place(o))
		require.NoError(t, e.refuse(o, contracts.ReasonAccountNotFound))
		all = append(all, o)
	}
	for i := 0; i < 4; i++ {
		o := newOrder(ispbC, ispbA, 3_000+int64(i))
		require.NoError(t, e.place(o))
		awaitingAmt += o.AmountCents
		all = append(all, o)
	}
	for _, o := range []contracts.PaymentOrder{
		newOrder(ispbA, ispbA, 10),                    // payer == payee
		newOrder(ispbA, "99999999", 10),               // recebedor desconhecido
		newOrder(ispbA, ispbB, initialReserveCents+1), // reserva insuficiente
	} {
		require.NoError(t, e.place(o))
		all = append(all, o)
	}
	require.Len(t, all, 15)

	// ---- snapshot
	snap := getJSON[contracts.SPISnapshot](t, srv.URL+"/internal/v1/audit/snapshot", http.StatusOK)
	assert.WithinDuration(t, time.Now(), snap.TakenAt, time.Minute)
	assert.EqualValues(t, 3*initialReserveCents, snap.InitialTotalCents)
	// A pagou as liquidadas; B as recebeu (e as recusas de B voltaram inteiras);
	// C tem o dinheiro das transferências em espera bloqueado.
	assert.Equal(t, map[string]int64{
		ispbA: initialReserveCents - settledAmt,
		ispbB: initialReserveCents + settledAmt,
		ispbC: initialReserveCents - awaitingAmt,
	}, snap.Reserves)
	assert.Equal(t, awaitingAmt, snap.HeldCents)
	assert.Equal(t, contracts.StatusTotals{Count: 5, AmountCents: settledAmt}, snap.Transfers[contracts.TransferSettled])
	assert.Equal(t, contracts.StatusTotals{Count: 4, AmountCents: awaitingAmt}, snap.Transfers[contracts.TransferAwaitingAccept])
	assert.EqualValues(t, 6, snap.Transfers[contracts.TransferRejected].Count)
	assert.Zero(t, snap.DuplicateSettlements)
	assert.EqualValues(t, len(e.outbox()), snap.OutboxPending, "the relay is not running: everything is pending")
	assertSnapshotConserved(t, snap)

	// O JSON usa as chaves do contrato (e todos os status, mesmo zerados).
	raw := getJSON[map[string]json.RawMessage](t, srv.URL+"/internal/v1/audit/snapshot", http.StatusOK)
	for _, key := range []string{"taken_at", "initial_total_cents", "reserves", "held_cents", "transfers", "duplicate_settlements", "outbox_pending"} {
		assert.Contains(t, raw, key)
	}

	// ---- transfers: ordenação e cursor
	wantIDs := make([]string, len(all))
	for i, o := range all {
		wantIDs[i] = o.EndToEndID
	}
	slices.Sort(wantIDs)

	fetchAll := func(query string) ([]string, int) {
		var ids []string
		pages := 0
		after := ""
		for {
			url := fmt.Sprintf("%s/internal/v1/audit/transfers?after=%s&%s", srv.URL, after, query)
			page := getJSON[contracts.TransferPage](t, url, http.StatusOK)
			pages++
			require.NotNil(t, page.Items)
			for _, it := range page.Items {
				ids = append(ids, it.EndToEndID)
			}
			if page.Next == "" {
				return ids, pages
			}
			require.Equal(t, page.Items[len(page.Items)-1].EndToEndID, page.Next, "next is the last item's e2e")
			after = page.Next
			require.Less(t, pages, 100)
		}
	}

	ids, pages := fetchAll("limit=4")
	assert.Equal(t, wantIDs, ids, "sorted, complete, no duplicates")
	assert.Equal(t, 4, pages, "4+4+4+3")

	ids, pages = fetchAll("limit=5")
	assert.Equal(t, wantIDs, ids)
	assert.Equal(t, 4, pages, "5+5+5 (cheia, com next) + 0 (vazia, sem next)")

	ids, pages = fetchAll("limit=15")
	assert.Equal(t, wantIDs, ids)
	assert.Equal(t, 2, pages)

	ids, pages = fetchAll("limit=1000000") // acima do máximo: reduzido a 10000
	assert.Equal(t, wantIDs, ids)
	assert.Equal(t, 1, pages)

	ids, pages = fetchAll("") // limite padrão
	assert.Equal(t, wantIDs, ids)
	assert.Equal(t, 1, pages)

	// Conteúdo dos itens.
	page := getJSON[contracts.TransferPage](t, srv.URL+"/internal/v1/audit/transfers?limit=100", http.StatusOK)
	require.Len(t, page.Items, 15)
	byID := map[string]contracts.AuditTransfer{}
	for _, it := range page.Items {
		byID[it.EndToEndID] = it
	}
	for i, o := range all {
		it := byID[o.EndToEndID]
		assert.Equal(t, o.PayerISPB, it.PayerISPB)
		assert.Equal(t, o.PayeeISPB, it.PayeeISPB)
		assert.Equal(t, o.AmountCents, it.AmountCents)
		switch {
		case i < 5:
			assert.Equal(t, contracts.TransferSettled, it.Status)
			assert.Empty(t, it.Reason)
		case i < 8:
			assert.Equal(t, contracts.TransferRejected, it.Status)
			assert.Equal(t, contracts.ReasonAccountNotFound, it.Reason)
		case i < 12:
			assert.Equal(t, contracts.TransferAwaitingAccept, it.Status)
		case i == 12:
			assert.Equal(t, contracts.ReasonInvalidOrder, it.Reason)
		case i == 13:
			assert.Equal(t, contracts.ReasonUnknownParticipant, it.Reason)
		default:
			assert.Equal(t, contracts.ReasonInsufficientReserve, it.Reason)
		}
	}

	// Cursor depois do último: página vazia, não nula.
	last := wantIDs[len(wantIDs)-1]
	empty := getJSON[contracts.TransferPage](t, srv.URL+"/internal/v1/audit/transfers?after="+last, http.StatusOK)
	assert.Empty(t, empty.Items)
	assert.NotNil(t, empty.Items)
	assert.Empty(t, empty.Next)

	// Parâmetros inválidos.
	for _, q := range []string{"limit=0", "limit=-1", "limit=xyz"} {
		body := getJSON[contracts.ErrorBody](t, srv.URL+"/internal/v1/audit/transfers?"+q, http.StatusBadRequest)
		assert.NotEmpty(t, body.Error.Code, q)
	}

	// Somente GET.
	resp, err := http.Post(srv.URL+"/internal/v1/audit/snapshot", "application/json", nil)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
}
