package messaging

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRetryDelayGrowsExponentially(t *testing.T) {
	base := 100 * time.Millisecond
	// Com frac=0 o valor é o piso (metade do exponencial); com frac próximo de
	// 1, o teto (o exponencial inteiro).
	cases := []struct {
		attempt int
		full    time.Duration
	}{
		{1, 100 * time.Millisecond},
		{2, 200 * time.Millisecond},
		{3, 400 * time.Millisecond},
		{4, 800 * time.Millisecond},
		{5, 1600 * time.Millisecond},
		{6, 3200 * time.Millisecond},
		{7, 5 * time.Second}, // 6400ms limitado ao teto
		{8, 5 * time.Second},
		{50, 5 * time.Second},
		{10_000, 5 * time.Second}, // não pode estourar
	}
	for _, tc := range cases {
		low := retryDelay(base, maxRetryBackoff, tc.attempt, 0)
		high := retryDelay(base, maxRetryBackoff, tc.attempt, 0.999999)
		require.Equal(t, tc.full/2, low, "attempt %d", tc.attempt)
		require.InDelta(t, float64(tc.full), float64(high), float64(time.Millisecond), "attempt %d", tc.attempt)
	}
}

func TestRetryDelayBounds(t *testing.T) {
	for attempt := 1; attempt <= 20; attempt++ {
		for range 50 {
			d := retryDelay(100*time.Millisecond, maxRetryBackoff, attempt, jitterFrac())
			require.GreaterOrEqual(t, d, 50*time.Millisecond)
			require.LessOrEqual(t, d, maxRetryBackoff)
		}
	}
}

func TestRetryDelayDefaults(t *testing.T) {
	// base inválida cai no padrão; teto menor que a base é elevado à base.
	require.Equal(t, defaultRetryBackoff/2, retryDelay(0, maxRetryBackoff, 1, 0))
	require.Equal(t, 5*time.Second, retryDelay(10*time.Second, time.Second, 1, 0))
	require.Equal(t, defaultRetryBackoff/2, retryDelay(-time.Second, maxRetryBackoff, 0, 0), "attempt < 1 conta como 1")
}

func TestSleepCtx(t *testing.T) {
	require.True(t, sleepCtx(context.Background(), time.Millisecond))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	require.False(t, sleepCtx(ctx, time.Hour))
	require.Less(t, time.Since(start), time.Second)
}
