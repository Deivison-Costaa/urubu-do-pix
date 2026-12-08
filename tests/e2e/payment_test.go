//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/tests/testkit"
)

// TestCrossPSPPayment cobre o caminho feliz da SAGA (C1): a -> b passa por DICT,
// antifraude, PSP pagador, SPI e PSP recebedor; o dinheiro sai de um e entra no
// outro, e só.
func TestCrossPSPPayment(t *testing.T) {
	ctx := testCtx(t, 2*time.Minute)
	payer, payee := testkit.User("a", acctCrossPSP), testkit.User("b", acctCrossPSP)
	const amount int64 = 1234 // R$ 12,34

	payerBefore := mustMe(t, ctx, payer)
	payeeBefore := mustMe(t, ctx, payee)
	assert.Equal(t, "00000001", payerBefore.ISPB)
	assert.Equal(t, testkit.AccountID(acctCrossPSP), payerBefore.AccountID)
	assert.Equal(t, payer, payerBefore.OwnerID)

	view := payAccepted(t, ctx, payer, testkit.PixKeyOf(payee), amount, testkit.NewIdempotencyKey())
	assert.Contains(t, []contracts.PaymentStatus{contracts.PaymentPending, contracts.PaymentCompleted}, view.Status)
	assert.Equal(t, "00000001", view.PayerISPB)
	assert.Equal(t, testkit.AccountID(acctCrossPSP), view.PayerAccount)
	assert.Equal(t, "00000002", view.PayeeISPB)
	assert.Equal(t, testkit.AccountID(acctCrossPSP), view.PayeeAccount)
	assert.Equal(t, testkit.PixKeyOf(payee), view.PixKey)
	assert.False(t, view.Internal)

	final, err := gw.WaitFinal(ctx, payer, view.EndToEndID, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, contracts.PaymentCompleted, final.Status, "motivo: %q", final.Reason)
	assert.False(t, final.Internal)
	assert.NotNil(t, final.CompletedAt, "completed_at deve estar preenchido")

	requireBalance(t, ctx, payer, payerBefore.BalanceCents-amount)
	requireBalance(t, ctx, payee, payeeBefore.BalanceCents+amount)

	// O recebedor não enxerga o pagamento do pagador (404 em /payments/{e2e}).
	resp, err := gw.Raw(ctx, http.MethodGet, "/psp-b/v1/payments/"+view.EndToEndID, mustToken(t, ctx, payee), nil, nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, resp.Status, "o PSP recebedor não tem este pagamento de saída: %s", resp)
}

// TestInternalTransfer cobre a transferência entre contas do mesmo PSP: uma
// única transação local, sem passar pelo SPI.
func TestInternalTransfer(t *testing.T) {
	ctx := testCtx(t, 2*time.Minute)
	payer, payee := testkit.User("a", acctInternalA), testkit.User("a", acctInternalB)
	const amount int64 = 777

	payerBefore := mustMe(t, ctx, payer)
	payeeBefore := mustMe(t, ctx, payee)

	view := payAccepted(t, ctx, payer, testkit.PixKeyOf(payee), amount, testkit.NewIdempotencyKey())
	final, err := gw.WaitFinal(ctx, payer, view.EndToEndID, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, contracts.PaymentCompleted, final.Status, "motivo: %q", final.Reason)
	assert.True(t, final.Internal, "pagador e recebedor no mesmo PSP devem gerar internal=true")
	assert.Equal(t, payerBefore.ISPB, final.PayeeISPB)

	requireBalance(t, ctx, payer, payerBefore.BalanceCents-amount)
	requireBalance(t, ctx, payee, payeeBefore.BalanceCents+amount)
}

// TestIdempotencyKey: a mesma Idempotency-Key devolve o mesmo pagamento (200) e
// o cliente é debitado uma única vez (C2, camada da API).
func TestIdempotencyKey(t *testing.T) {
	ctx := testCtx(t, 3*time.Minute)
	payer, payee := testkit.User("a", acctIdempotent), testkit.User("b", acctIdempotent)
	const amount int64 = 2500

	payerBefore := mustMe(t, ctx, payer)
	payeeBefore := mustMe(t, ctx, payee)

	idem := testkit.NewIdempotencyKey()
	first, err := gw.PayRaw(ctx, payer, testkit.PixKeyOf(payee), amount, idem)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, first.Status, "primeira chamada: %s", first.Response)

	second, err := gw.PayRaw(ctx, payer, testkit.PixKeyOf(payee), amount, idem)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, second.Status, "repetição deve devolver 200: %s", second.Response)
	assert.Equal(t, first.View.EndToEndID, second.View.EndToEndID, "mesmo pagamento, mesmo e2e")
	assert.Equal(t, amount, second.View.AmountCents)

	final, err := gw.WaitFinal(ctx, payer, first.View.EndToEndID, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, contracts.PaymentCompleted, final.Status)

	// Repetição depois do estado final continua devolvendo o mesmo pagamento.
	third, err := gw.PayRaw(ctx, payer, testkit.PixKeyOf(payee), amount, idem)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, third.Status, "%s", third.Response)
	assert.Equal(t, first.View.EndToEndID, third.View.EndToEndID)

	requireBalance(t, ctx, payer, payerBefore.BalanceCents-amount)
	requireBalance(t, ctx, payee, payeeBefore.BalanceCents+amount)
	assert.Equal(t, 1, countStatement(t, ctx, payer, first.View.EndToEndID, "DEBIT"), "um único débito no extrato")

	t.Run("concurrent", func(t *testing.T) {
		// Várias chamadas simultâneas com a mesma chave: uma cria (202), as
		// demais recebem o mesmo pagamento (200), e só há um débito.
		balBefore := mustMe(t, ctx, payer).BalanceCents
		key := testkit.NewIdempotencyKey()
		const n = 8
		results := make([]testkit.PayResponse, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				results[i], errs[i] = gw.PayRaw(ctx, payer, testkit.PixKeyOf(payee), amount, key)
			}()
		}
		close(start)
		wg.Wait()

		created := 0
		var e2e string
		for i, r := range results {
			require.NoError(t, errs[i])
			require.Contains(t, []int{http.StatusAccepted, http.StatusOK}, r.Status, "chamada %d: %s", i, r.Response)
			if r.Status == http.StatusAccepted {
				created++
			}
			if e2e == "" {
				e2e = r.View.EndToEndID
			}
			assert.Equal(t, e2e, r.View.EndToEndID, "todas as chamadas devem apontar para o mesmo pagamento")
		}
		assert.Equal(t, 1, created, "exatamente uma chamada cria o pagamento")

		final, err := gw.WaitFinal(ctx, payer, e2e, 30*time.Second)
		require.NoError(t, err)
		require.Equal(t, contracts.PaymentCompleted, final.Status)
		requireBalance(t, ctx, payer, balBefore-amount)
		assert.Equal(t, 1, countStatement(t, ctx, payer, e2e, "DEBIT"))
	})
}

// TestInsufficientFunds: valor acima do saldo atual é recusado com 422
// INSUFFICIENT_FUNDS e nada é debitado.
func TestInsufficientFunds(t *testing.T) {
	ctx := testCtx(t, 5*time.Minute)
	payer, sink := testkit.User("a", acctPoor), testkit.User("a", acctSink)

	// Esvazia quase toda a conta em parcelas de R$ 500 (abaixo do limite de
	// contingência do antifraude), para o valor "saldo + 1" ser pequeno e não
	// ser barrado pelo antifraude antes da checagem de saldo.
	const leave int64 = 5000 // R$ 50,00
	drainTo(t, ctx, payer, testkit.PixKeyOf(sink), leave)

	balance := mustMe(t, ctx, payer).BalanceCents
	require.LessOrEqual(t, balance, leave, "a conta deveria ter sido esvaziada")

	pr, err := gw.PayRaw(ctx, payer, testkit.PixKeyOf(testkit.User("b", acctPoor)), balance+1, testkit.NewIdempotencyKey())
	require.NoError(t, err)
	require.Equal(t, http.StatusUnprocessableEntity, pr.Status, "%s", pr.Response)
	assert.Equal(t, contracts.ReasonInsufficientFunds, pr.View.Reason, "%s", pr.Response)
	if pr.View.EndToEndID != "" {
		v, err := gw.Payment(ctx, payer, pr.View.EndToEndID)
		require.NoError(t, err)
		assert.Equal(t, contracts.PaymentRejected, v.Status)
	}
	requireBalanceStays(t, ctx, payer, balance)

	if balance < 100 {
		return // conta já zerada por uma execução anterior interrompida: sem borda a testar
	}

	// Borda: com o saldo exato o pagamento passa (a regra é "saldo < valor").
	payee := testkit.User("b", acctPoor)
	payeeBefore := mustMe(t, ctx, payee).BalanceCents
	v := payAccepted(t, ctx, payer, testkit.PixKeyOf(payee), balance, testkit.NewIdempotencyKey())
	final, err := gw.WaitFinal(ctx, payer, v.EndToEndID, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, contracts.PaymentCompleted, final.Status)
	requireBalance(t, ctx, payer, 0)
	requireBalance(t, ctx, payee, payeeBefore+balance)

	// Devolve o valor para a conta 49 não ficar zerada nas próximas execuções.
	back := payAccepted(t, ctx, payee, testkit.PixKeyOf(payer), balance, testkit.NewIdempotencyKey())
	bf, err := gw.WaitFinal(ctx, payee, back.EndToEndID, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, contracts.PaymentCompleted, bf.Status)
}

// drainTo transfere o saldo de payer para a chave sink até sobrarem leave
// centavos (ou menos).
func drainTo(t *testing.T, ctx context.Context, payer, sinkKey string, leave int64) {
	t.Helper()
	const tranche int64 = 50_000 // R$ 500,00
	for range 60 {
		bal := mustMe(t, ctx, payer).BalanceCents
		if bal <= leave {
			return
		}
		amount := min(bal-leave, tranche)
		v := payAccepted(t, ctx, payer, sinkKey, amount, testkit.NewIdempotencyKey())
		final, err := gw.WaitFinal(ctx, payer, v.EndToEndID, 30*time.Second)
		require.NoError(t, err)
		require.Equal(t, contracts.PaymentCompleted, final.Status, "parcela do esvaziamento: %s", final.Reason)
	}
	t.Fatalf("não consegui esvaziar a conta de %s em 60 parcelas", payer)
}

// TestFraudSuspected: o "valor do urubu" (R$ 666,66) é sempre recusado pelo
// antifraude, antes de qualquer débito.
func TestFraudSuspected(t *testing.T) {
	ctx := testCtx(t, 2*time.Minute)
	payer, payee := testkit.User("a", acctFraud), testkit.User("b", acctFraud)
	before := mustMe(t, ctx, payer).BalanceCents

	pr, err := gw.PayRaw(ctx, payer, testkit.PixKeyOf(payee), 66666, testkit.NewIdempotencyKey())
	require.NoError(t, err)
	require.Equal(t, http.StatusUnprocessableEntity, pr.Status, "%s", pr.Response)
	assert.Equal(t, contracts.ReasonFraudSuspected, pr.View.Reason, "%s", pr.Response)
	requireBalanceStays(t, ctx, payer, before)
}

// TestKeyNotFound: chave que não existe no DICT é recusada com 422
// KEY_NOT_FOUND.
func TestKeyNotFound(t *testing.T) {
	ctx := testCtx(t, 2*time.Minute)
	payer := testkit.User("a", acctNoKey)
	before := mustMe(t, ctx, payer).BalanceCents

	pr, err := gw.PayRaw(ctx, payer, "ninguem-"+testkit.RandomSuffix(6)+"@urubu.pix", 1000, testkit.NewIdempotencyKey())
	require.NoError(t, err)
	require.Equal(t, http.StatusUnprocessableEntity, pr.Status, "%s", pr.Response)
	assert.Equal(t, contracts.ReasonKeyNotFound, pr.View.Reason, "%s", pr.Response)
	requireBalanceStays(t, ctx, payer, before)
}

// TestMissingIdempotencyKey: POST /v1/payments exige o cabeçalho.
func TestMissingIdempotencyKey(t *testing.T) {
	ctx := testCtx(t, time.Minute)
	payer, payee := testkit.User("a", acctNoKey), testkit.User("b", acctNoKey)
	before := mustMe(t, ctx, payer).BalanceCents

	pr, err := gw.PayRaw(ctx, payer, testkit.PixKeyOf(payee), 1000, "")
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, pr.Status, "sem Idempotency-Key a API deve responder 400: %s", pr.Response)
	requireBalanceStays(t, ctx, payer, before)
}
