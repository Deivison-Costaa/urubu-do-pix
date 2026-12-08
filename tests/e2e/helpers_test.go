//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/tests/testkit"
)

// Contas reservadas aos testes determinísticos. O gerador de carga usa por
// padrão as contas 1..40, então nenhum outro tráfego mexe nestes saldos.
//
//	41: pagamento entre bancos            42/43: transferência interna
//	44: Idempotency-Key                   45: valor do urubu (66666)
//	46: chave inexistente                 47, 48: reenvios duplicados (C2)
//	49/50: saldo insuficiente (49 é esvaziada para o sink 50)
const (
	acctCrossPSP   = 41
	acctInternalA  = 42
	acctInternalB  = 43
	acctIdempotent = 44
	acctFraud      = 45
	acctNoKey      = 46
	acctDupFirst   = 47
	acctDupRace    = 48
	acctPoor       = 49
	acctSink       = 50
)

// testCtx devolve um contexto que expira em d e é cancelado ao fim do teste.
func testCtx(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func mustMe(t *testing.T, ctx context.Context, user string) contracts.AccountView {
	t.Helper()
	acc, err := gw.Me(ctx, user)
	require.NoError(t, err, "GET /me de %s", user)
	return acc
}

func mustToken(t *testing.T, ctx context.Context, user string) string {
	t.Helper()
	tok, err := env.Token(ctx, user)
	require.NoError(t, err, "token de %s", user)
	return tok
}

// requireBalance espera o saldo do usuário chegar a want. O crédito do
// recebedor acontece depois do COMPLETED do pagador, então a leitura precisa
// de tolerância.
func requireBalance(t *testing.T, ctx context.Context, user string, want int64) {
	t.Helper()
	require.NoError(t, gw.WaitBalance(ctx, user, want, 30*time.Second), "saldo de %s", user)
}

// requireBalanceStays confirma que o saldo continua em want depois de uma
// breve espera (pagamento rejeitado não pode movimentar dinheiro).
func requireBalanceStays(t *testing.T, ctx context.Context, user string, want int64) {
	t.Helper()
	require.NoError(t, testkit.Sleep(ctx, 1500*time.Millisecond))
	require.Equal(t, want, mustMe(t, ctx, user).BalanceCents, "o saldo de %s não podia mudar", user)
}

// payAccepted cria um pagamento e exige 202 (novo) com um EndToEndID válido.
func payAccepted(t *testing.T, ctx context.Context, payer, key string, amount int64, idem string) contracts.PaymentView {
	t.Helper()
	pr, err := gw.PayRaw(ctx, payer, key, amount, idem)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, pr.Status, "POST /v1/payments de %s para %s: %s", payer, key, pr.Response)
	require.True(t, contracts.IsEndToEndID(pr.View.EndToEndID), "end_to_end_id inválido: %q", pr.View.EndToEndID)
	require.Equal(t, amount, pr.View.AmountCents)
	return pr.View
}

// payAndComplete cria um pagamento e espera o estado final COMPLETED.
func payAndComplete(t *testing.T, ctx context.Context, payer, key string, amount int64) contracts.PaymentView {
	t.Helper()
	v := payAccepted(t, ctx, payer, key, amount, testkit.NewIdempotencyKey())
	final, err := gw.WaitFinal(ctx, payer, v.EndToEndID, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, contracts.PaymentCompleted, final.Status, "pagamento %s terminou em %s (%s)", v.EndToEndID, final.Status, final.Reason)
	return final
}

// countStatement conta os lançamentos do extrato com o e2e e o tipo dados.
func countStatement(t *testing.T, ctx context.Context, user, e2e, kind string) int {
	t.Helper()
	entries, err := gw.Statement(ctx, user, 200)
	require.NoError(t, err)
	n := 0
	for _, e := range entries {
		if e.EndToEndID == e2e && e.Kind == kind {
			n++
		}
	}
	return n
}
