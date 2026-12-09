//go:build e2e

package e2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/tests/testkit"
)

// ---------------------------------------------------------------- testes

// TestMeReturnsOwnAccount: sanidade do GET /me, base dos testes de segurança.
func TestMeReturnsOwnAccount(t *testing.T) {
	ctx := testCtx(t, time.Minute)
	for _, slug := range testkit.AllSlugs() {
		user := testkit.User(slug, 1)
		acc := mustMe(t, ctx, user)
		ispb, _ := testkit.ISPBOfSlug(slug)
		assert.Equal(t, user, acc.OwnerID)
		assert.Equal(t, ispb, acc.ISPB)
		assert.Equal(t, testkit.AccountID(1), acc.AccountID)
		assert.Contains(t, acc.PixKeys, testkit.PixKeyOf(user), "a chave Pix do seed deve estar registrada")
	}
}

// TestC6GatewaySecurity (C6): toda chamada sem token válido, com token de outro
// banco, com token adulterado ou para rotas internas é recusada na borda. O
// teste conta as tentativas e exige 100% de recusa.
func TestC6GatewaySecurity(t *testing.T) {
	ctx := testCtx(t, 2*time.Minute)
	user := testkit.User("a", 1)
	tok := mustToken(t, ctx, user)
	// must devolve o token adulterado ou falha o teste se a fabricação deu erro.
	must := func(tok string, err error) string {
		t.Helper()
		require.NoError(t, err)
		return tok
	}

	payBody, err := json.Marshal(contracts.PaymentRequest{PixKey: testkit.PixKeyOf(testkit.User("b", 1)), AmountCents: 100})
	require.NoError(t, err)
	idem := map[string]string{contracts.HeaderIdempotencyKey: testkit.NewIdempotencyKey()}

	setClaims := func(c map[string]any) {
		c["preferred_username"] = testkit.User("b", 1)
		c["ispb"] = "00000002"
	}
	forgedClaims := func(c map[string]any) { c["exp"] = float64(4102444800) } // ano 2100

	type attempt struct {
		name   string
		method string
		path   string
		token  string
		header map[string]string
		body   []byte
		want   []int
	}
	attempts := []attempt{
		{name: "sem token: GET /me", method: "GET", path: "/psp-a/v1/me", want: []int{401}},
		{name: "sem token: POST /payments", method: "POST", path: "/psp-a/v1/payments", header: idem, body: payBody, want: []int{401}},
		{name: "sem token: GET /payments/{e2e}", method: "GET", path: "/psp-a/v1/payments/E00000001202601010000AAAAAAAAAAA", want: []int{401}},
		{name: "token lixo", method: "GET", path: "/psp-a/v1/me", token: "isto-nao-e-um-jwt", want: []int{401}},
		{name: "JWT com duas partes", method: "GET", path: "/psp-a/v1/me", token: strings.Join(strings.Split(tok, ".")[:2], "."), want: []int{401}},
		{name: "assinatura adulterada", method: "GET", path: "/psp-a/v1/me", token: must(testkit.TamperSignature(tok)), want: []int{401}},
		{name: "payload adulterado (outro usuário, mesma assinatura)", method: "GET", path: "/psp-b/v1/me", token: must(testkit.TamperPayload(tok, setClaims)), want: []int{401}},
		{name: "alg=none", method: "GET", path: "/psp-a/v1/me", token: must(testkit.ForgeNoneAlg(tok, forgedClaims)), want: []int{401}},
		{name: "HS256 assinado pelo atacante", method: "GET", path: "/psp-a/v1/me", token: must(testkit.ForgeHS256(tok, "segredo-do-atacante", forgedClaims)), want: []int{401}},
		{name: "token de cliente-a no psp-b: GET /me", method: "GET", path: "/psp-b/v1/me", token: tok, want: []int{403}},
		{name: "token de cliente-a no psp-b: POST /payments", method: "POST", path: "/psp-b/v1/payments", token: tok, header: idem, body: payBody, want: []int{403}},
		{name: "token de cliente-a no psp-c: GET /me", method: "GET", path: "/psp-c/v1/me", token: tok, want: []int{403}},
		{name: "rota interna: snapshot de auditoria", method: "GET", path: "/psp-a/internal/v1/audit/snapshot", token: tok, want: []int{403, 404}},
		{name: "rota interna: pagamentos de auditoria", method: "GET", path: "/psp-a/internal/v1/audit/payments?direction=out", token: tok, want: []int{403, 404}},
		{name: "rota interna sem token", method: "GET", path: "/psp-a/internal/v1/audit/snapshot", want: []int{401, 403, 404}},
		{name: "rota interna disfarçada (%2e%2e)", method: "GET", path: "/psp-a/v1/%2e%2e/internal/v1/audit/snapshot", token: tok, want: []int{400, 403, 404}},
		{name: "rota interna com caixa diferente", method: "GET", path: "/psp-a/INTERNAL/v1/audit/snapshot", token: tok, want: []int{403, 404}},
		{name: "método não permitido (DELETE)", method: "DELETE", path: "/psp-a/v1/payments/E00000001202601010000AAAAAAAAAAA", token: tok, want: []int{403, 404, 405}},
		{name: "PSP inexistente", method: "GET", path: "/psp-z/v1/me", token: tok, want: []int{401, 403, 404}},
	}

	refused := 0
	for _, a := range attempts {
		resp, err := gw.Raw(ctx, a.method, a.path, a.token, a.header, a.body)
		if err != nil {
			t.Errorf("%s: falha de transporte (esperava uma resposta HTTP recusando): %v", a.name, err)
			continue
		}
		if assert.Contains(t, a.want, resp.Status, "%s: status %d, corpo %s", a.name, resp.Status, resp) {
			refused++
		}
	}
	t.Logf("C6 gateway: %d/%d chamadas inválidas recusadas (%.0f%%)", refused, len(attempts), 100*float64(refused)/float64(len(attempts)))
	require.Equal(t, len(attempts), refused, "100%% das chamadas inválidas precisam ser recusadas")

	t.Run("forged X-User is ignored", func(t *testing.T) {
		// Cabeçalhos de identidade vindos do cliente são removidos pelo gateway;
		// quem vale é o dono do token.
		resp, err := gw.Raw(ctx, http.MethodGet, "/psp-a/v1/me", tok, map[string]string{
			contracts.HeaderUser:     testkit.User("a", 2),
			contracts.HeaderUserISPB: "00000002",
		}, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.Status, "%s", resp)
		var acc contracts.AccountView
		require.NoError(t, resp.JSON(&acc))
		assert.Equal(t, user, acc.OwnerID, "X-User forjado não pode trocar o dono da conta")
		assert.Equal(t, testkit.AccountID(1), acc.AccountID)
	})

	t.Run("forged X-User cannot pay as someone else", func(t *testing.T) {
		// O pagamento sai com a identidade do token (cliente-a-001); o X-User
		// forjado da vítima tem de ser ignorado, então a vítima não é debitada.
		victim := testkit.User("a", acctNoKey)
		victimBefore := mustMe(t, ctx, victim).BalanceCents
		resp, err := gw.Raw(ctx, http.MethodPost, "/psp-a/v1/payments", tok, map[string]string{
			contracts.HeaderUser:           victim,
			contracts.HeaderIdempotencyKey: testkit.NewIdempotencyKey(),
		}, mustJSON(t, contracts.PaymentRequest{PixKey: testkit.PixKeyOf(testkit.User("b", acctSink)), AmountCents: 100}))
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, resp.Status, "%s", resp)
		var view contracts.PaymentView
		require.NoError(t, resp.JSON(&view))
		assert.Equal(t, testkit.AccountID(1), view.PayerAccount, "o pagador é o dono do token, não o X-User forjado")

		final, err := gw.WaitFinal(ctx, user, view.EndToEndID, 30*time.Second)
		require.NoError(t, err)
		assert.Equal(t, contracts.PaymentCompleted, final.Status)
		assert.Equal(t, victimBefore, mustMe(t, ctx, victim).BalanceCents, "a vítima não pode ser debitada")
	})

	t.Run("valid token still works", func(t *testing.T) {
		resp, err := gw.Raw(ctx, http.MethodGet, "/psp-a/v1/me", tok, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.Status, "controle positivo: %s", resp)
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}
