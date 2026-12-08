package testkit

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

func TestPickPayment(t *testing.T) {
	g := NewLoadGenerator(NewEnv(), LoadConfig{Rate: 1, Duration: time.Second, SamePSPFraction: 0.25})
	r := rand.New(rand.NewPCG(1, 2))
	const n = 20000
	same := 0
	for range n {
		p := g.pickPayment(r)
		paySlug := MustSlug(p.payer)
		payee := strings.TrimSuffix(p.payeeKey, "@urubu.pix")
		peeSlug := MustSlug(payee)
		_, payerIdx, _ := ParseUser(p.payer)
		_, peeIdx, _ := ParseUser(payee)

		if paySlug == peeSlug {
			same++
			assert.NotEqual(t, payerIdx, peeIdx, "pagador e recebedor devem ser contas diferentes")
		}
		assert.GreaterOrEqual(t, p.amount, int64(100))
		assert.LessOrEqual(t, p.amount, int64(5000))
		assert.GreaterOrEqual(t, payerIdx, 1)
		assert.LessOrEqual(t, payerIdx, 40)
		assert.NotEmpty(t, p.idemKey)
	}
	frac := float64(same) / n
	assert.InDelta(t, 0.25, frac, 0.02)
}

func TestPickPaymentRestrictsSlugsAndAmounts(t *testing.T) {
	g := NewLoadGenerator(NewEnv(), LoadConfig{
		Rate: 1, Duration: time.Second,
		PayerSlugs: []string{"a"}, PayeeSlugs: []string{"b"},
		FirstAccount: 41, LastAccount: 50,
		AmountFunc: func(*rand.Rand) int64 { return 777 },
	})
	r := rand.New(rand.NewPCG(3, 4))
	for range 500 {
		p := g.pickPayment(r)
		assert.Equal(t, "a", MustSlug(p.payer))
		assert.Equal(t, "b", MustSlug(strings.TrimSuffix(p.payeeKey, "@urubu.pix")))
		_, idx, _ := ParseUser(p.payer)
		assert.GreaterOrEqual(t, idx, 41)
		assert.EqualValues(t, 777, p.amount)
	}
	assert.Len(t, g.Users(), 10)
}

func TestLoadGeneratorRunAgainstFakeGateway(t *testing.T) {
	var seq, forged atomic.Int64
	var mu sync.Mutex
	rejected := 0
	g := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(contracts.HeaderUser) != "" {
			forged.Add(1)
		}
		var pr contracts.PaymentRequest
		_ = json.NewDecoder(r.Body).Decode(&pr)
		time.Sleep(5 * time.Millisecond)
		n := seq.Add(1)
		switch {
		case n%10 == 0: // 10% rejeitados
			mu.Lock()
			rejected++
			mu.Unlock()
			writeJSON(w, 422, contracts.ErrorBody{Error: contracts.ErrorDetail{Code: "INSUFFICIENT_FUNDS"}})
		case n%25 == 0:
			w.WriteHeader(500)
		default:
			writeJSON(w, 202, contracts.PaymentView{EndToEndID: "E" + strings.Repeat("0", 10) + string(rune('A'+n%26)) + strings.Repeat("x", 3), Status: contracts.PaymentPending, AmountCents: pr.AmountCents})
		}
	})
	env := gatewayEnv(t, g)

	lg := NewLoadGenerator(env, LoadConfig{Rate: 100, Duration: time.Second, SamePSPFraction: 0.3})
	start := time.Now()
	run, err := lg.Start(context.Background())
	require.NoError(t, err)

	time.Sleep(300 * time.Millisecond)
	mid := run.Snapshot()
	assert.Greater(t, mid.Sent, 10, "o snapshot parcial deve refletir o progresso")
	assert.Less(t, mid.Sent, 100)

	res := run.Wait()
	elapsed := time.Since(start)

	assert.Equal(t, 100, res.Sent)
	assert.Equal(t, 100, res.Accepted+res.Rejected+res.Errors+res.RateLimited)
	assert.Equal(t, 10, res.Rejected)
	assert.Equal(t, 10, res.RejectedByReason[contracts.ReasonInsufficientFunds])
	assert.Equal(t, 2, res.Errors, "n=25 e n=75 (50 e 100 já são múltiplos de 10)")
	assert.Equal(t, res.Accepted, len(res.Payments))
	assert.Len(t, res.Latencies, res.Sent)
	assert.GreaterOrEqual(t, res.P99(), res.P50())
	assert.GreaterOrEqual(t, res.P50(), 5*time.Millisecond)
	assert.GreaterOrEqual(t, elapsed, 900*time.Millisecond, "a taxa deve respeitar a duração")
	assert.Less(t, elapsed, 5*time.Second)
	assert.Zero(t, forged.Load(), "o gerador nunca envia X-User")
	assert.NotEmpty(t, res.ErrorSamples)
	t.Log(res.Summary())
}

func TestLoadGeneratorStop(t *testing.T) {
	g := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 202, contracts.PaymentView{EndToEndID: "E1", Status: contracts.PaymentPending})
	})
	env := gatewayEnv(t, g)
	lg := NewLoadGenerator(env, LoadConfig{Rate: 50, Duration: time.Minute})
	run, err := lg.Start(context.Background())
	require.NoError(t, err)
	time.Sleep(400 * time.Millisecond)
	run.Stop()
	select {
	case <-run.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Stop deveria encerrar a geração")
	}
	res := run.Snapshot()
	assert.Greater(t, res.Sent, 0)
	assert.Less(t, res.Sent, 100)
}

func TestLoadGeneratorValidation(t *testing.T) {
	env := newTestEnv(t)
	_, err := NewLoadGenerator(env, LoadConfig{}).Start(context.Background())
	require.Error(t, err)
	_, err = NewLoadGenerator(env, LoadConfig{Rate: 1, Duration: time.Second, PayerSlugs: []string{"z"}}).Start(context.Background())
	require.Error(t, err)
}

func TestPercentile(t *testing.T) {
	var r LoadResult
	for i := 1; i <= 100; i++ {
		r.Latencies = append(r.Latencies, time.Duration(i)*time.Millisecond)
	}
	assert.Equal(t, 50*time.Millisecond, r.P50())
	assert.Equal(t, 99*time.Millisecond, r.P99())
	assert.Equal(t, 100*time.Millisecond, r.Max())
	assert.Zero(t, LoadResult{}.P99())
}
