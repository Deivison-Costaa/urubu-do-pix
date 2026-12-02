package messaging

import (
	"context"
	"math/rand/v2"
	"time"
)

const (
	// defaultRetryBackoff é o backoff inicial do consumidor quando a
	// configuração não define um.
	defaultRetryBackoff = 100 * time.Millisecond
	// maxRetryBackoff é o teto do backoff exponencial do consumidor.
	maxRetryBackoff = 5 * time.Second
)

// retryDelay calcula a espera antes da tentativa seguinte: exponencial a
// partir de base (base, 2*base, 4*base...) limitada por ceiling, com jitter. O
// jitter é do tipo "equal jitter": metade da espera é fixa e a outra metade é
// sorteada por frac (0 <= frac < 1), de modo que o resultado fica em
// [d/2, d) onde d é o valor exponencial já limitado. attempt começa em 1.
func retryDelay(base, ceiling time.Duration, attempt int, frac float64) time.Duration {
	if base <= 0 {
		base = defaultRetryBackoff
	}
	if ceiling < base {
		ceiling = base
	}
	d := base
	for i := 1; i < attempt && d < ceiling; i++ {
		d *= 2
	}
	if d > ceiling {
		d = ceiling
	}
	half := d / 2
	return half + time.Duration(frac*float64(half))
}

// jitterFrac sorteia o parâmetro frac de retryDelay.
func jitterFrac() float64 { return rand.Float64() }

// sleepCtx espera d ou até ctx terminar. Devolve false se ctx terminou antes.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
