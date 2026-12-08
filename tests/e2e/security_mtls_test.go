//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/tests/testkit"
)

// probe descreve uma chamada de teste a uma API interna.
type probe struct {
	method string
	path   string
	header map[string]string
	body   []byte
}

var (
	snapshotProbe = probe{method: http.MethodGet, path: "/internal/v1/audit/snapshot"}
	reportProbe   = probe{method: http.MethodGet, path: "/v1/report"}
)

// dictProbe consulta uma chave que existe no seed (cliente-a-001).
func dictProbe(payerID string) probe {
	return probe{
		method: http.MethodGet,
		path:   "/v1/keys/" + testkit.PixKeyOf(testkit.User("a", 1)),
		header: map[string]string{contracts.HeaderPayerID: payerID},
	}
}

func scoreProbe(t *testing.T) probe {
	t.Helper()
	return probe{
		method: http.MethodPost,
		path:   "/v1/score",
		header: map[string]string{"Content-Type": "application/json"},
		body: mustJSON(t, contracts.ScoreRequest{
			EndToEndID: "E00000001202601010000AAAAAAAAAAA", PayerISPB: "00000001", PayerAccount: "000001", PayerID: testkit.User("a", 1),
			PayeeISPB: "00000002", PayeeAccount: "000001", AmountCents: 1000,
		}),
	}
}

// internalProbes devolve, para cada serviço com API mTLS, uma chamada que o
// certificado tester tem permissão de fazer (controle positivo).
func internalProbes(t *testing.T) map[string]probe {
	t.Helper()
	return map[string]probe{
		"psp-a":      snapshotProbe,
		"psp-b":      snapshotProbe,
		"psp-c":      snapshotProbe,
		"spi":        snapshotProbe,
		"dict":       dictProbe("probe-" + testkit.RandomSuffix(4)),
		"antifraude": scoreProbe(t),
		"auditor":    reportProbe,
	}
}

// callAs executa a chamada com o certificado certName contra o serviço.
func callAs(t *testing.T, certName, service string, p probe) (testkit.Response, error) {
	t.Helper()
	hc, err := env.MTLSClientAs(certName, service)
	require.NoError(t, err)
	ctx := testCtx(t, 30*time.Second)
	return testkit.Do(ctx, hc, p.method, env.API(service)+p.path, p.header, p.body)
}

// TestC6MTLSDirect (C6): as APIs internas só aceitam quem apresenta certificado
// da CA do ambiente e só deixam passar os chamadores autorizados em cada rota.
// Conta as tentativas e exige 100% de recusa.
func TestC6MTLSDirect(t *testing.T) {
	services := []string{"psp-a", "psp-b", "psp-c", "spi", "dict", "antifraude", "auditor"}
	probes := internalProbes(t)

	// Controle positivo: sem ele, uma suíte inteira de "recusas" poderia passar
	// só porque os certificados do teste estão errados ou o serviço caiu.
	for _, svc := range services {
		resp, err := callAs(t, testkit.TesterCert, svc, probes[svc])
		require.NoError(t, err, "controle positivo: o certificado tester deve passar no handshake de %s", svc)
		require.Equal(t, http.StatusOK, resp.Status, "controle positivo: tester em %s: %s", svc, resp)
	}

	attempts, refused := 0, 0
	// refuse registra uma tentativa; ok = foi recusada como esperado.
	refuse := func(name string, ok bool, detail string) {
		attempts++
		if ok {
			refused++
			return
		}
		t.Errorf("NÃO RECUSADA: %s (%s)", name, detail)
	}

	t.Run("handshake", func(t *testing.T) {
		for _, svc := range services {
			p := probes[svc]

			// Sem certificado cliente.
			hc, err := env.NoCertClient(svc)
			require.NoError(t, err)
			resp, err := testkit.Do(testCtx(t, 30*time.Second), hc, p.method, env.API(svc)+p.path, p.header, p.body)
			refuse("sem certificado -> "+svc, err != nil, fmt.Sprintf("a conexão foi aceita: %s", resp))
			if err != nil {
				t.Logf("sem certificado -> %s: recusado (%v)", svc, err)
			}

			// Certificado de uma CA estranha, fingindo ser o tester ou o próprio serviço.
			for _, cn := range []string{testkit.TesterCert, svc} {
				hc, err := env.RogueCAClient(svc, cn)
				require.NoError(t, err)
				resp, err := testkit.Do(testCtx(t, 30*time.Second), hc, p.method, env.API(svc)+p.path, p.header, p.body)
				refuse(fmt.Sprintf("CA estranha com CN=%s -> %s", cn, svc), err != nil, fmt.Sprintf("a conexão foi aceita: %s", resp))
			}
		}
	})

	t.Run("authorization", func(t *testing.T) {
		dictKey := "intruso-" + testkit.RandomSuffix(4) + "@varredura.pix"
		cases := []struct {
			name    string
			cert    string
			service string
			p       probe
			want    []int
		}{
			{"psp-b -> snapshot de auditoria do psp-a", "psp-b", "psp-a", snapshotProbe, []int{403}},
			{"psp-c -> pagamentos de auditoria do psp-a", "psp-c", "psp-a", probe{method: "GET", path: "/internal/v1/audit/payments?direction=out"}, []int{403}},
			{"gateway -> DICT (consulta de chave)", "gateway", "dict", dictProbe("gateway-probe"), []int{403}},
			{"psp-a -> snapshot de auditoria do SPI", "psp-a", "spi", snapshotProbe, []int{403}},
			{"gateway -> snapshot de auditoria do SPI", "gateway", "spi", snapshotProbe, []int{403}},
			{"psp-a -> relatório do auditor", "psp-a", "auditor", reportProbe, []int{403}},
			{"auditor -> antifraude (score)", "auditor", "antifraude", scoreProbe(t), []int{403}},
			{"dict -> GET /me do psp-a", "dict", "psp-a", probe{method: "GET", path: "/v1/me", header: map[string]string{contracts.HeaderUser: testkit.User("a", 1)}}, []int{403}},
			{"antifraude -> POST /payments do psp-a", "antifraude", "psp-a", probe{
				method: "POST", path: "/v1/payments",
				header: map[string]string{contracts.HeaderUser: testkit.User("a", 1), contracts.HeaderIdempotencyKey: testkit.NewIdempotencyKey(), "Content-Type": "application/json"},
				body:   []byte(`{}`), // corpo inválido de propósito: nenhuma chance de mover dinheiro
			}, []int{403}},
			{"psp-b registrando chave do ISPB do psp-a no DICT", "psp-b", "dict", probe{
				method: "PUT", path: "/v1/keys/" + dictKey,
				header: map[string]string{"Content-Type": "application/json"},
				body: mustJSON(t, contracts.RegisterKeyRequest{
					KeyType: contracts.KeyEmail, ISPB: "00000001", Account: "000001", OwnerID: "intruso", OwnerName: "Intruso",
				}),
			}, []int{403}},
		}
		for _, c := range cases {
			resp, err := callAs(t, c.cert, c.service, c.p)
			if err != nil {
				t.Errorf("%s: o handshake deveria passar (certificado válido) e a rota negar com HTTP: %v", c.name, err)
				attempts++
				continue
			}
			refuse(c.name, assertStatusIn(resp.Status, c.want), fmt.Sprintf("esperava %v, veio %s", c.want, resp))
		}
		// Se o DICT aceitou a chave intrusa por engano, não a deixa lá.
		if _, err := callAs(t, "psp-a", "dict", probe{method: "DELETE", path: "/v1/keys/" + dictKey}); err != nil {
			t.Logf("limpeza da chave intrusa: %v", err)
		}
	})

	t.Logf("C6 mTLS: %d/%d chamadas indevidas recusadas (%.0f%%)", refused, attempts, 100*float64(refused)/float64(max(attempts, 1)))
	require.NotZero(t, attempts)
	require.Equal(t, attempts, refused, "100%% das chamadas sem certificado válido ou sem permissão precisam ser recusadas")
}

func assertStatusIn(status int, want []int) bool {
	for _, w := range want {
		if status == w {
			return true
		}
	}
	return false
}

// TestC6DictScanProtection (C6): varrer chaves inexistentes no DICT com o mesmo
// X-Payer-Id estoura o limite anti-varredura (429 com Retry-After) em poucas
// tentativas, sem atrapalhar consultas legítimas de outros pagadores.
func TestC6DictScanProtection(t *testing.T) {
	ctx := testCtx(t, 2*time.Minute)
	hc, err := env.MTLSClientAs("psp-a", "dict")
	require.NoError(t, err)
	get := func(key, payer string) testkit.Response {
		t.Helper()
		resp, err := testkit.Do(ctx, hc, http.MethodGet, env.API("dict")+"/v1/keys/"+key,
			map[string]string{contracts.HeaderPayerID: payer}, nil)
		require.NoError(t, err)
		return resp
	}

	var limitedBefore float64
	if m, err := env.ServiceMetrics(ctx, "dict"); err == nil {
		limitedBefore = m.Sum("dict_lookups_total", "result", "rate_limited")
	}

	scanner := "scanner-" + testkit.RandomSuffix(4)
	const maxAttempts = 50
	var limitedAt int
	var retryAfter string
	misses := 0
	for i := 1; i < maxAttempts; i++ { // "antes de 50 tentativas"
		resp := get(fmt.Sprintf("%s-%d@varredura.pix", testkit.RandomSuffix(5), i), scanner)
		switch resp.Status {
		case http.StatusNotFound:
			misses++
			continue
		case http.StatusTooManyRequests:
			limitedAt = i
			retryAfter = resp.Header.Get("Retry-After")
			assert.Equal(t, contracts.CodeRateLimited, resp.ErrorCode(), "corpo do 429: %s", resp)
		default:
			t.Fatalf("tentativa %d: esperava 404 (chave inexistente) ou 429, veio %s", i, resp)
		}
		break
	}
	require.NotZero(t, limitedAt, "nenhum 429 em %d consultas a chaves inexistentes com o mesmo X-Payer-Id (%d respostas 404)", maxAttempts-1, misses)
	t.Logf("varredura bloqueada na tentativa %d (após %d respostas 404); Retry-After=%q", limitedAt, misses, retryAfter)
	require.NotEmpty(t, retryAfter, "o 429 precisa trazer Retry-After")
	secs, err := strconv.Atoi(retryAfter)
	require.NoError(t, err, "Retry-After deve ser um número inteiro de segundos")
	assert.GreaterOrEqual(t, secs, 0)

	// Outro pagador continua consultando uma chave existente normalmente.
	legit := get(testkit.PixKeyOf(testkit.User("a", 1)), "legit-"+testkit.RandomSuffix(4))
	require.Equal(t, http.StatusOK, legit.Status, "consulta legítima de outro pagador: %s", legit)
	var entry contracts.KeyEntry
	require.NoError(t, legit.JSON(&entry))
	assert.Equal(t, testkit.PixKeyOf(testkit.User("a", 1)), entry.Key)
	assert.Equal(t, "00000001", entry.ISPB)
	assert.Equal(t, testkit.AccountID(1), entry.Account)

	// O varredor continua bloqueado logo em seguida (o balde só repõe 10 fichas/s).
	again := get(fmt.Sprintf("%s-again@varredura.pix", testkit.RandomSuffix(5)), scanner)
	assert.Equal(t, http.StatusTooManyRequests, again.Status, "o varredor deve continuar limitado: %s", again)

	// A métrica do DICT registra o bloqueio.
	if m, err := env.ServiceMetrics(ctx, "dict"); err == nil {
		if after, found := m.Find("dict_lookups_total", "result", "rate_limited"); found {
			assert.Greater(t, after, limitedBefore, "dict_lookups_total{result=\"rate_limited\"} deveria ter aumentado")
		} else {
			t.Log("série dict_lookups_total{result=\"rate_limited\"} ausente em /metrics do DICT")
		}
	}
}
