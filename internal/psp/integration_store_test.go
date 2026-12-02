//go:build integration

package psp

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
)

// ---------------------------------------------------------------- seed

func TestSeedIsIdempotent(t *testing.T) {
	pool := dbtest.Pool(t)
	cfg := testConfig()
	ctx := ctxT(t)
	require.NoError(t, Migrate(ctx, pool))
	require.NoError(t, Migrate(ctx, pool), "Migrate pode rodar a cada subida")

	n, err := Seed(ctx, pool, cfg, nil)
	require.NoError(t, err)
	assert.Equal(t, 50, n)

	assert.Equal(t, 50, scalar[int](t, pool, `SELECT count(*) FROM accounts`))
	assert.Equal(t, int64(50_000_000), totalBalance(t, pool))
	assert.Equal(t, int64(50_000_000), ledgerTotal(t, pool))
	assert.Equal(t, 50, scalar[int](t, pool, `SELECT count(*) FROM ledger_entries WHERE kind = 'SEED'`))
	assert.Equal(t, 50, scalar[int](t, pool, `SELECT count(*) FROM pix_keys WHERE registered_at IS NULL`))
	requireConsistent(t, pool)

	var owner, name, key, keyType string
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT a.owner_id, a.owner_name, k.key, k.key_type
		  FROM accounts a JOIN pix_keys k USING (account_id) WHERE a.account_id = '000007'`).Scan(&owner, &name, &key, &keyType))
	assert.Equal(t, "cliente-a-007", owner)
	assert.Equal(t, "Cliente A 007", name)
	assert.Equal(t, "cliente-a-007@urubu.pix", key)
	assert.Equal(t, "EMAIL", keyType)
	assert.Equal(t, "000050", scalar[string](t, pool, `SELECT max(account_id) FROM accounts`))

	// Segunda subida: não faz nada, nem mesmo se o saldo configurado mudou.
	cfg.SeedBalanceCents = 5
	n, err = Seed(ctx, pool, cfg, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	assert.Equal(t, int64(50_000_000), totalBalance(t, pool))
}

func TestSeedConcurrentInstancesSeedOnce(t *testing.T) {
	pool := dbtest.Pool(t)
	cfg := testConfig()
	require.NoError(t, Migrate(ctxT(t), pool))

	var total atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			n, err := Seed(ctxT(t), pool, cfg, nil)
			assert.NoError(t, err)
			total.Add(int64(n))
		})
	}
	wg.Wait()

	assert.Equal(t, int64(50), total.Load(), "exatamente uma instância semeia")
	assert.Equal(t, 50, scalar[int](t, pool, `SELECT count(*) FROM accounts`))
	requireConsistent(t, pool)
}

func TestSeedWithZeroAccountsDoesNothing(t *testing.T) {
	pool, _ := newPSPDB(t, 0, 1_000_000)
	assert.Zero(t, scalar[int](t, pool, `SELECT count(*) FROM accounts`))
}

// ---------------------------------------------------------------- débito

func TestCreateExternalInsufficientFunds(t *testing.T) {
	pool, cfg := newPSPDB(t, 3, 1_000_000)
	store := NewPGStore(pool, cfg.ISPB, cfg.ServiceName())
	payer := mustAccount(t, store, "cliente-a-001")
	ctx := ctxT(t)

	// Um centavo acima do saldo: recusado, nada se move, nada vai para o SPI.
	res, err := store.CreateExternal(ctx, newPaymentFor(cfg, payer, "k1", 1_000_001), payer)
	require.NoError(t, err)
	assert.True(t, res.Created)
	assert.Equal(t, contracts.PaymentRejected, res.Payment.Status)
	assert.Equal(t, contracts.ReasonInsufficientFunds, res.Payment.Reason)
	assert.Equal(t, int64(1_000_000), balanceOf(t, pool, "000001"))
	assert.Zero(t, outboxCount(t, pool, contracts.TopicOrders))
	stored, err := store.FindPayment(ctx, "000001", "k1")
	require.NoError(t, err)
	assert.Equal(t, contracts.PaymentRejected, stored.Status)

	// Exatamente o saldo: permitido (o CHECK é >= 0). O seguinte, de 1 centavo, não.
	res, err = store.CreateExternal(ctx, newPaymentFor(cfg, payer, "k2", 1_000_000), payer)
	require.NoError(t, err)
	assert.Equal(t, contracts.PaymentPending, res.Payment.Status)
	assert.Zero(t, balanceOf(t, pool, "000001"))
	res, err = store.CreateExternal(ctx, newPaymentFor(cfg, payer, "k3", 1), payer)
	require.NoError(t, err)
	assert.Equal(t, contracts.ReasonInsufficientFunds, res.Payment.Reason)
	assert.Zero(t, balanceOf(t, pool, "000001"))

	assert.Equal(t, 1, outboxCount(t, pool, contracts.TopicOrders))
	requireConsistent(t, pool)
}

func TestCreateExternalWritesDebitAndOrderAtomically(t *testing.T) {
	pool, cfg := newPSPDB(t, 2, 1_000_000)
	store := NewPGStore(pool, cfg.ISPB, cfg.ServiceName())
	payer := mustAccount(t, store, "cliente-a-001")
	pay := newPaymentFor(cfg, payer, "k1", 25_000)
	pay.Description = "almoço"

	res, err := store.CreateExternal(ctxT(t), pay, payer)

	require.NoError(t, err)
	require.True(t, res.Created)
	assert.Equal(t, int64(975_000), balanceOf(t, pool, "000001"))
	assert.Equal(t, 1, ledgerCount(t, pool, "DEBIT", pay.EndToEndID))
	assert.Equal(t, int64(-25_000), scalar[int64](t, pool,
		`SELECT delta_cents FROM ledger_entries WHERE end_to_end_id = $1`, pay.EndToEndID))

	recs := readOutbox(t, pool)
	require.Len(t, recs, 1)
	assert.Equal(t, contracts.TopicOrders, recs[0].Topic)
	assert.Equal(t, pay.EndToEndID, recs[0].Key)
	assert.Equal(t, contracts.MsgPaymentOrder, recs[0].Env.Type)
	assert.Equal(t, pay.EndToEndID, recs[0].Env.EndToEndID)
	assert.Equal(t, "psp-a", recs[0].Env.Source)
	var order contracts.PaymentOrder
	require.NoError(t, recs[0].Env.Decode(&order))
	assert.Equal(t, contracts.PaymentOrder{
		EndToEndID: pay.EndToEndID, PayerISPB: "00000001", PayerAccount: "000001", PayerName: "Cliente A 001",
		PayeeISPB: "00000002", PayeeAccount: "000007", PixKey: "bob@banco-b.pix", AmountCents: 25_000,
		Description: "almoço", CreatedAt: order.CreatedAt,
	}, order)
	assert.WithinDuration(t, pay.CreatedAt, order.CreatedAt, 0, "CreatedAt é o instante do débito")
	requireConsistent(t, pool)
}

// 50 goroutines gastando da mesma conta: o saldo nunca fica negativo e nenhum
// centavo se perde ou aparece.
func TestConcurrentDebitsNeverOverdrawAndConserveMoney(t *testing.T) {
	pool, cfg := newPSPDB(t, 2, 1_000_000)
	store := NewPGStore(pool, cfg.ISPB, cfg.ServiceName())
	payer := mustAccount(t, store, "cliente-a-001")
	const (
		workers = 50
		amount  = 30_000 // 50 x 30.000 = 1.500.000 > 1.000.000
	)

	var (
		wg            sync.WaitGroup
		approved      atomic.Int64
		rejected      atomic.Int64
		start         = make(chan struct{})
		approvedCents atomic.Int64
	)
	for i := range workers {
		wg.Go(func() {
			<-start
			res, err := store.CreateExternal(context.Background(), newPaymentFor(cfg, payer, fmt.Sprintf("k%d", i), amount), payer)
			if !assert.NoError(t, err) {
				return
			}
			switch res.Payment.Status {
			case contracts.PaymentPending:
				approved.Add(1)
				approvedCents.Add(amount)
			case contracts.PaymentRejected:
				assert.Equal(t, contracts.ReasonInsufficientFunds, res.Payment.Reason)
				rejected.Add(1)
			default:
				assert.Failf(t, "unexpected status", "%s", res.Payment.Status)
			}
		})
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int64(33), approved.Load(), "1.000.000 / 30.000 = 33 pagamentos cabem")
	assert.Equal(t, int64(17), rejected.Load())
	assert.Equal(t, int64(1_000_000)-approvedCents.Load(), balanceOf(t, pool, "000001"))
	assert.GreaterOrEqual(t, balanceOf(t, pool, "000001"), int64(0))
	assert.Equal(t, 33, outboxCount(t, pool, contracts.TopicOrders), "uma ordem por débito, nem mais nem menos")
	assert.Equal(t, 33, scalar[int](t, pool, `SELECT count(*) FROM payments WHERE status = 'PENDING'`))
	assert.Equal(t, 17, scalar[int](t, pool, `SELECT count(*) FROM payments WHERE status = 'REJECTED'`))
	assert.Equal(t, 33, scalar[int](t, pool, `SELECT count(*) FROM ledger_entries WHERE kind = 'DEBIT'`))
	requireConsistent(t, pool)
}

// Transferências cruzadas (A->B e B->A) ao mesmo tempo: a ordem global dos
// locks evita deadlock e o dinheiro total se conserva.
func TestInternalTransfersBothDirectionsConserveMoney(t *testing.T) {
	pool, cfg := newPSPDB(t, 2, 1_000_000)
	store := NewPGStore(pool, cfg.ISPB, cfg.ServiceName())
	a := mustAccount(t, store, "cliente-a-001")
	b := mustAccount(t, store, "cliente-a-002")

	var wg sync.WaitGroup
	start := make(chan struct{})
	transfer := func(from, to Account, key string, amount int64) {
		defer wg.Done()
		<-start
		p := newPaymentFor(cfg, from, key, amount)
		p.PayeeISPB, p.PayeeAccount = cfg.ISPB, to.ID
		res, err := store.CreateInternal(context.Background(), p, from)
		if assert.NoError(t, err) {
			assert.Equal(t, contracts.PaymentCompleted, res.Payment.Status, "key %s", key)
		}
	}
	for i := range 25 {
		wg.Add(2)
		go transfer(a, b, fmt.Sprintf("ab-%d", i), 1_000)
		go transfer(b, a, fmt.Sprintf("ba-%d", i), 700)
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int64(1_000_000-25*1_000+25*700), balanceOf(t, pool, "000001"))
	assert.Equal(t, int64(1_000_000+25*1_000-25*700), balanceOf(t, pool, "000002"))
	assert.Equal(t, int64(2_000_000), totalBalance(t, pool))
	assert.Equal(t, 50, scalar[int](t, pool, `SELECT count(*) FROM ledger_entries WHERE kind = 'DEBIT'`))
	assert.Equal(t, 50, scalar[int](t, pool, `SELECT count(*) FROM ledger_entries WHERE kind = 'CREDIT'`))
	assert.Zero(t, outboxCount(t, pool, contracts.TopicOrders), "transferência interna não passa pelo SPI")
	requireConsistent(t, pool)
}

// Malha aleatória: muitas contas, valores aleatórios (alguns acima do saldo),
// misturando saídas externas e internas. Nada pode sobrar nem faltar.
func TestRandomMixConservesMoney(t *testing.T) {
	const accounts = 10
	pool, cfg := newPSPDB(t, accounts, 50_000)
	store := NewPGStore(pool, cfg.ISPB, cfg.ServiceName())
	var owners []Account
	for i := 1; i <= accounts; i++ {
		owners = append(owners, mustAccount(t, store, SeedOwnerID("a", i)))
	}

	var wg sync.WaitGroup
	var externalDebited atomic.Int64
	for i := range 200 {
		wg.Go(func() {
			rnd := rand.New(rand.NewPCG(uint64(i), 42))
			fi := rnd.IntN(accounts)
			from := owners[fi]
			amount := int64(1 + rnd.IntN(20_000))
			p := newPaymentFor(cfg, from, fmt.Sprintf("mix-%d", i), amount)
			if rnd.IntN(3) == 0 {
				res, err := store.CreateExternal(context.Background(), p, from)
				if assert.NoError(t, err) && res.Payment.Status == contracts.PaymentPending {
					externalDebited.Add(amount)
				}
				return
			}
			ti := rnd.IntN(accounts - 1) // qualquer conta menos a do pagador
			if ti >= fi {
				ti++
			}
			p.PayeeISPB, p.PayeeAccount = cfg.ISPB, owners[ti].ID
			_, err := store.CreateInternal(context.Background(), p, from)
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	// O que saiu para o SPI é exatamente o que as ordens pendentes somam.
	assert.Equal(t, int64(accounts*50_000)-externalDebited.Load(), totalBalance(t, pool))
	assert.Equal(t, externalDebited.Load(),
		scalar[int64](t, pool, `SELECT COALESCE(sum(amount_cents), 0)::bigint FROM payments WHERE status = 'PENDING'`))
	requireConsistent(t, pool)
}

// ---------------------------------------------------------------- serviço (POST) com banco real

type serviceEnv struct {
	pool    *pgxpool.Pool
	cfg     Config
	store   *PGStore
	dict    *fakeDict
	fraud   *fakeFraud
	reg     *prometheus.Registry
	metrics *Metrics
	svc     *Service
}

func newServiceEnv(t *testing.T, accounts int) *serviceEnv {
	t.Helper()
	pool, cfg := newPSPDB(t, accounts, 1_000_000)
	store := NewPGStore(pool, cfg.ISPB, cfg.ServiceName())
	dict := &fakeDict{entries: map[string]contracts.KeyEntry{
		externalKey: {Key: externalKey, KeyType: contracts.KeyEmail, ISPB: "00000002", Account: "000007", OwnerName: "Cliente B 007"},
	}}
	for i := 1; i <= accounts; i++ {
		key := SeedPixKey(SeedOwnerID("a", i))
		dict.entries[key] = contracts.KeyEntry{Key: key, KeyType: contracts.KeyEmail, ISPB: cfg.ISPB, Account: SeedAccountID(i), OwnerName: SeedOwnerName("a", i)}
	}
	fraud := &fakeFraud{resp: approve(5)}
	reg := prometheus.NewRegistry()
	metrics := NewMetrics(reg, cfg.ISPB)
	return &serviceEnv{
		pool: pool, cfg: cfg, store: store, dict: dict, fraud: fraud, reg: reg, metrics: metrics,
		svc: NewService(cfg, store, dict, fraud, metrics),
	}
}

// Mesma Idempotency-Key em 20 goroutines: um pagamento, um débito.
func TestConcurrentSameIdempotencyKeyDebitsOnce(t *testing.T) {
	env := newServiceEnv(t, 3)
	req := contracts.PaymentRequest{PixKey: externalKey, AmountCents: 40_000}
	const workers = 20

	var (
		wg       sync.WaitGroup
		start    = make(chan struct{})
		mu       sync.Mutex
		statuses = map[int]int{}
		e2es     = map[string]bool{}
	)
	for range workers {
		wg.Go(func() {
			<-start
			out, err := env.svc.CreatePayment(context.Background(), "cliente-a-001", "the-key", req)
			if !assert.NoError(t, err) {
				return
			}
			mu.Lock()
			statuses[out.Status]++
			e2es[out.Payment.EndToEndID] = true
			mu.Unlock()
		})
	}
	close(start)
	wg.Wait()

	assert.Equal(t, 1, statuses[http.StatusAccepted], "exatamente um criou: %v", statuses)
	assert.Equal(t, workers-1, statuses[http.StatusOK], "os demais recebem o pagamento vencedor")
	assert.Len(t, e2es, 1, "todos veem o mesmo EndToEndID")
	assert.Equal(t, 1, scalar[int](t, env.pool, `SELECT count(*) FROM payments`))
	assert.Equal(t, 1, scalar[int](t, env.pool, `SELECT count(*) FROM ledger_entries WHERE kind = 'DEBIT'`))
	assert.Equal(t, int64(960_000), balanceOf(t, env.pool, "000001"), "um único débito")
	assert.Equal(t, 1, outboxCount(t, env.pool, contracts.TopicOrders), "uma única ordem para o SPI")
	assert.Equal(t, float64(1), testutil.ToFloat64(env.metrics.Payments.WithLabelValues(env.cfg.ISPB, "PENDING", "")))
	requireConsistent(t, env.pool)
}

// A mesma corrida, mas a recusa é que é gravada (chave inexistente): a
// unicidade também vale para REJECTED.
func TestConcurrentSameIdempotencyKeyRejectedStoredOnce(t *testing.T) {
	env := newServiceEnv(t, 2)
	req := contracts.PaymentRequest{PixKey: "ninguem@nada.pix", AmountCents: 100}

	var (
		wg      sync.WaitGroup
		created atomic.Int64
		replays atomic.Int64
	)
	for range 20 {
		wg.Go(func() {
			out, err := env.svc.CreatePayment(context.Background(), "cliente-a-001", "rej-key", req)
			if !assert.NoError(t, err) {
				return
			}
			switch out.Status {
			case http.StatusUnprocessableEntity:
				created.Add(1)
			case http.StatusOK:
				replays.Add(1)
			}
			assert.Equal(t, contracts.ReasonKeyNotFound, out.Payment.Reason)
		})
	}
	wg.Wait()

	assert.Equal(t, int64(1), created.Load())
	assert.Equal(t, int64(19), replays.Load())
	assert.Equal(t, 1, scalar[int](t, env.pool, `SELECT count(*) FROM payments`))
	assert.Equal(t, float64(1), testutil.ToFloat64(env.metrics.Payments.WithLabelValues(env.cfg.ISPB, "REJECTED", "KEY_NOT_FOUND")))
}

// A mesma chave de idempotência concorrente vale também para a transferência
// interna: uma só transferência.
func TestConcurrentSameIdempotencyKeyInternalTransfersOnce(t *testing.T) {
	env := newServiceEnv(t, 3)
	req := contracts.PaymentRequest{PixKey: "cliente-a-002@urubu.pix", AmountCents: 10_000}

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			_, err := env.svc.CreatePayment(context.Background(), "cliente-a-001", "int-key", req)
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	assert.Equal(t, int64(990_000), balanceOf(t, env.pool, "000001"))
	assert.Equal(t, int64(1_010_000), balanceOf(t, env.pool, "000002"))
	assert.Equal(t, 1, scalar[int](t, env.pool, `SELECT count(*) FROM payments`))
	requireConsistent(t, env.pool)
}

func TestInternalTransferThroughService(t *testing.T) {
	env := newServiceEnv(t, 3)
	ctx := ctxT(t)
	req := contracts.PaymentRequest{PixKey: "cliente-a-002@urubu.pix", AmountCents: 250_000}

	out, err := env.svc.CreatePayment(ctx, "cliente-a-001", "t1", req)

	require.NoError(t, err)
	assert.Equal(t, http.StatusAccepted, out.Status)
	assert.Equal(t, contracts.PaymentCompleted, out.Payment.Status)
	assert.True(t, out.Payment.Internal)
	assert.NotNil(t, out.Payment.CompletedAt)
	assert.Equal(t, int64(750_000), balanceOf(t, env.pool, "000001"))
	assert.Equal(t, int64(1_250_000), balanceOf(t, env.pool, "000002"))
	assert.Equal(t, 1, ledgerCount(t, env.pool, "DEBIT", out.Payment.EndToEndID))
	assert.Equal(t, 1, ledgerCount(t, env.pool, "CREDIT", out.Payment.EndToEndID))
	assert.Zero(t, outboxCount(t, env.pool, contracts.TopicOrders))
	assert.Equal(t, 1, env.fraud.callCount(), "antifraude também para transferência interna")

	// Saldo insuficiente na transferência interna.
	out, err = env.svc.CreatePayment(ctx, "cliente-a-001", "t2", contracts.PaymentRequest{PixKey: "cliente-a-002@urubu.pix", AmountCents: 750_001})
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnprocessableEntity, out.Status)
	assert.Equal(t, contracts.ReasonInsufficientFunds, out.Payment.Reason)
	assert.True(t, out.Payment.Internal)

	// O DICT aponta para uma conta que não existe neste PSP.
	env.dict.entries["fantasma@urubu.pix"] = contracts.KeyEntry{ISPB: env.cfg.ISPB, Account: "999999", OwnerName: "Fantasma"}
	out, err = env.svc.CreatePayment(ctx, "cliente-a-001", "t3", contracts.PaymentRequest{PixKey: "fantasma@urubu.pix", AmountCents: 100})
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnprocessableEntity, out.Status)
	assert.Equal(t, contracts.ReasonAccountNotFound, out.Payment.Reason)

	// Pagar a si mesmo.
	out, err = env.svc.CreatePayment(ctx, "cliente-a-001", "t4", contracts.PaymentRequest{PixKey: "cliente-a-001@urubu.pix", AmountCents: 100})
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnprocessableEntity, out.Status)
	assert.Equal(t, contracts.ReasonInvalidRequest, out.Payment.Reason)

	assert.Equal(t, int64(750_000), balanceOf(t, env.pool, "000001"), "recusas não movem dinheiro")
	requireConsistent(t, env.pool)
}

// Fluxo completo pela API HTTP com banco real: o extrato e o GET refletem o que aconteceu.
func TestHTTPFlowAgainstRealDatabase(t *testing.T) {
	env := newServiceEnv(t, 3)
	h := NewHandler(env.cfg, env.svc, env.store, NewAudit(env.pool, env.cfg.ISPB), nil)
	hn := &harness{t: t, cfg: env.cfg, handler: h}

	rec := hn.pay("cliente-a-001", "k1", externalKey, 12_000)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	view := decodeView(t, rec)
	require.Equal(t, contracts.PaymentPending, view.Status)

	got := hn.do(http.MethodGet, "/v1/payments/"+view.EndToEndID, "cliente-a-001", "", nil)
	require.Equal(t, http.StatusOK, got.Code)
	assert.Equal(t, view.EndToEndID, decodeView(t, got).EndToEndID)
	assert.Equal(t, http.StatusNotFound, hn.do(http.MethodGet, "/v1/payments/"+view.EndToEndID, "cliente-a-002", "", nil).Code)

	me := hn.do(http.MethodGet, "/v1/me", "cliente-a-001", "", nil)
	require.Equal(t, http.StatusOK, me.Code)
	assert.JSONEq(t, `{"ispb":"00000001","account_id":"000001","owner_id":"cliente-a-001","owner_name":"Cliente A 001","balance_cents":988000,"pix_keys":["cliente-a-001@urubu.pix"]}`, me.Body.String())

	st := hn.do(http.MethodGet, "/v1/statement?limit=10", "cliente-a-001", "", nil)
	require.Equal(t, http.StatusOK, st.Code)
	assert.Contains(t, st.Body.String(), `"kind":"DEBIT"`)
	assert.Contains(t, st.Body.String(), `"delta_cents":-12000`)
	assert.Contains(t, st.Body.String(), `"kind":"SEED"`)
	// Mais recentes primeiro: o DEBIT vem antes do SEED.
	assert.Less(t, strings.Index(st.Body.String(), `"DEBIT"`), strings.Index(st.Body.String(), `"SEED"`))

	// Extrato de quem ainda não tem lançamento além do seed, e limite respeitado.
	one := hn.do(http.MethodGet, "/v1/statement?limit=1", "cliente-a-001", "", nil)
	assert.NotContains(t, one.Body.String(), `"SEED"`)
}
