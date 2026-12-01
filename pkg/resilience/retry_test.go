package resilience

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errBoom = errors.New("boom")

// retryRecorder instrumenta retry(): sorteio fixo e espera que só registra.
type retryRecorder struct {
	waits []time.Duration
	jit   float64
}

func (r *retryRecorder) jitter() float64 { return r.jit }

func (r *retryRecorder) wait(ctx context.Context, d time.Duration) error {
	r.waits = append(r.waits, d)
	return ctx.Err()
}

func (r *retryRecorder) run(ctx context.Context, p RetryPolicy, fn func(ctx context.Context) error) error {
	return retry(ctx, p, r.jitter, r.wait, fn)
}

func TestRetry_SucessoNaPrimeiraNaoEspera(t *testing.T) {
	rec := &retryRecorder{jit: 0.5}
	calls := 0

	err := rec.run(context.Background(), RetryPolicy{MaxAttempts: 3}, func(context.Context) error {
		calls++
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Empty(t, rec.waits)
}

func TestRetry_TentaAteDarCerto(t *testing.T) {
	rec := &retryRecorder{jit: 1}
	calls := 0

	err := rec.run(context.Background(), RetryPolicy{MaxAttempts: 5}, func(context.Context) error {
		calls++
		if calls < 3 {
			return errBoom
		}
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, 3, calls)
	assert.Len(t, rec.waits, 2, "uma espera entre cada par de tentativas")
}

func TestRetry_EsgotaTentativasEDevolveUltimoErro(t *testing.T) {
	rec := &retryRecorder{jit: 1}
	calls := 0

	err := rec.run(context.Background(), RetryPolicy{MaxAttempts: 3}, func(context.Context) error {
		calls++
		return fmt.Errorf("attempt %d: %w", calls, errBoom)
	})

	require.Error(t, err)
	assert.Equal(t, 3, calls)
	assert.Len(t, rec.waits, 2, "não espera depois da última tentativa")
	assert.ErrorIs(t, err, errBoom)
	assert.ErrorContains(t, err, "giving up after 3 attempts")
	assert.ErrorContains(t, err, "attempt 3", "devolve o ÚLTIMO erro")
}

func TestRetry_MaxAttemptsUmNaoRepete(t *testing.T) {
	rec := &retryRecorder{jit: 1}
	calls := 0

	err := rec.run(context.Background(), RetryPolicy{MaxAttempts: 1}, func(context.Context) error {
		calls++
		return errBoom
	})

	assert.ErrorIs(t, err, errBoom)
	assert.Equal(t, 1, calls)
	assert.Empty(t, rec.waits)
}

func TestRetry_ZeroSignificaIlimitado(t *testing.T) {
	rec := &retryRecorder{jit: 0}
	calls := 0

	err := rec.run(context.Background(), RetryPolicy{MaxAttempts: 0}, func(context.Context) error {
		calls++
		if calls <= 200 {
			return errBoom
		}
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, 201, calls)
}

func TestRetry_PermanentInterrompeNaHora(t *testing.T) {
	rec := &retryRecorder{jit: 1}
	calls := 0
	cause := errors.New("invalid request")

	err := rec.run(context.Background(), RetryPolicy{MaxAttempts: 10}, func(context.Context) error {
		calls++
		return Permanent(cause)
	})

	assert.Equal(t, 1, calls)
	assert.Empty(t, rec.waits)
	assert.Same(t, cause, err, "devolve o erro original, sem a marca")
	assert.False(t, IsPermanent(err))
}

func TestRetry_PermanentEmbrulhadoTambemInterrompe(t *testing.T) {
	rec := &retryRecorder{jit: 1}
	calls := 0

	err := rec.run(context.Background(), RetryPolicy{MaxAttempts: 10}, func(context.Context) error {
		calls++
		return fmt.Errorf("calling dict: %w", Permanent(errBoom))
	})

	assert.Equal(t, 1, calls)
	assert.ErrorIs(t, err, errBoom)
}

func TestPermanent(t *testing.T) {
	assert.Nil(t, Permanent(nil))
	assert.False(t, IsPermanent(nil))
	assert.False(t, IsPermanent(errBoom))

	p := Permanent(errBoom)
	assert.True(t, IsPermanent(p))
	assert.True(t, IsPermanent(fmt.Errorf("wrapped: %w", p)))
	assert.ErrorIs(t, p, errBoom, "a causa continua acessível")
	assert.Equal(t, errBoom.Error(), p.Error(), "a mensagem não muda")
}

func TestRetry_ContextoJaCanceladoNaoChamaFn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0

	err := Retry(ctx, RetryPolicy{MaxAttempts: 3}, func(context.Context) error {
		calls++
		return nil
	})

	assert.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, calls)
}

func TestRetry_ContextoCanceladoDuranteAEsperaDevolveAmbosOsErros(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0

	// Espera que só termina quando o contexto é cancelado.
	blockingWait := func(ctx context.Context, _ time.Duration) error {
		<-ctx.Done()
		return ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		done <- retry(ctx, RetryPolicy{MaxAttempts: 10}, func() float64 { return 1 }, blockingWait,
			func(context.Context) error {
				calls++
				// Cancela só depois da primeira falha, durante a espera.
				time.AfterFunc(20*time.Millisecond, cancel)
				return errBoom
			})
	}()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
		assert.ErrorIs(t, err, errBoom, "o último erro da operação não se perde")
	case <-time.After(5 * time.Second):
		t.Fatal("Retry não respeitou o cancelamento do contexto durante a espera")
	}
	assert.Equal(t, 1, calls)
}

func TestRetry_ContextoCanceladoDuranteFn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rec := &retryRecorder{jit: 1}

	err := rec.run(ctx, RetryPolicy{MaxAttempts: 10}, func(context.Context) error {
		cancel() // cancelado no meio da tentativa
		return errBoom
	})

	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorIs(t, err, errBoom)
}

func TestRetry_ErroDeFnQueJaEhOCancelamentoNaoDuplica(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rec := &retryRecorder{jit: 1}

	err := rec.run(ctx, RetryPolicy{MaxAttempts: 10}, func(ctx context.Context) error {
		cancel()
		return fmt.Errorf("calling: %w", ctx.Err())
	})

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, "calling: context canceled", err.Error())
}

func TestRetryPolicy_TetoCrescePorMultiplicadorELimitadoAoMax(t *testing.T) {
	p := RetryPolicy{Initial: 100 * time.Millisecond, Max: time.Second, Multiplier: 2}.withDefaults()

	want := []time.Duration{
		100 * time.Millisecond,
		200 * time.Millisecond,
		400 * time.Millisecond,
		800 * time.Millisecond,
		time.Second, // 1600ms limitado a Max
		time.Second,
	}
	for i, w := range want {
		assert.Equal(t, w, p.ceiling(i+1), "depois da falha %d", i+1)
	}
}

func TestRetryPolicy_TetoNaoEstouraComMuitasFalhas(t *testing.T) {
	p := RetryPolicy{Initial: time.Millisecond, Max: 30 * time.Second, Multiplier: 10}.withDefaults()

	for _, failures := range []int{50, 400, 100000} {
		got := p.ceiling(failures)
		assert.Equal(t, 30*time.Second, got, "depois de %d falhas", failures)
	}
}

func TestRetryPolicy_Padroes(t *testing.T) {
	p := RetryPolicy{}.withDefaults()

	assert.Equal(t, defaultRetryInitial, p.Initial)
	assert.Equal(t, defaultRetryMax, p.Max)
	assert.EqualValues(t, defaultRetryMultiplier, p.Multiplier)

	// Multiplier < 1 faria o backoff encolher: volta ao padrão.
	assert.EqualValues(t, defaultRetryMultiplier, RetryPolicy{Multiplier: 0.5}.withDefaults().Multiplier)
	// Max menor que Initial é corrigido para não inverter o intervalo.
	assert.Equal(t, time.Second, RetryPolicy{Initial: time.Second, Max: time.Millisecond}.withDefaults().Max)
}

func TestRetry_EsperaEhOJitterSobreOTeto(t *testing.T) {
	p := RetryPolicy{MaxAttempts: 6, Initial: 100 * time.Millisecond, Max: 500 * time.Millisecond, Multiplier: 2}

	tests := []struct {
		name   string
		jitter float64
		want   []time.Duration // espera depois das falhas 1..5
	}{
		{"jitter 0 não espera", 0, []time.Duration{0, 0, 0, 0, 0}},
		{"jitter 0.5 espera metade do teto", 0.5, []time.Duration{
			50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond,
			250 * time.Millisecond, 250 * time.Millisecond, // teto 500ms (Max)
		}},
		{"jitter quase 1 chega perto do teto", 0.999999, nil}, // verificado abaixo
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := &retryRecorder{jit: tc.jitter}
			_ = rec.run(context.Background(), p, func(context.Context) error { return errBoom })

			require.Len(t, rec.waits, 5)
			if tc.want != nil {
				assert.Equal(t, tc.want, rec.waits)
				return
			}
			for i, w := range rec.waits {
				ceil := p.withDefaults().ceiling(i + 1)
				assert.Less(t, w, ceil, "full jitter é sorteado em [0, teto)")
				assert.Greater(t, w, ceil-time.Millisecond)
				assert.LessOrEqual(t, w, p.Max, "nunca passa de Max")
			}
		})
	}
}

func TestRetry_ComEsperaRealRespeitaOMax(t *testing.T) {
	p := RetryPolicy{MaxAttempts: 6, Initial: time.Millisecond, Max: 4 * time.Millisecond, Multiplier: 3}
	calls := 0

	start := time.Now()
	err := Retry(context.Background(), p, func(context.Context) error {
		calls++
		return errBoom
	})
	elapsed := time.Since(start)

	assert.ErrorIs(t, err, errBoom)
	assert.Equal(t, 6, calls)
	// 5 esperas de no máximo 4ms cada = 20ms; folga enorme para máquinas lentas.
	assert.Less(t, elapsed, 2*time.Second)
}

func TestSleepContext(t *testing.T) {
	t.Run("espera zero não bloqueia", func(t *testing.T) {
		assert.NoError(t, sleepContext(context.Background(), 0))
	})
	t.Run("espera zero com contexto cancelado devolve o erro", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		assert.ErrorIs(t, sleepContext(ctx, 0), context.Canceled)
	})
	t.Run("interrompe quando o contexto termina", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := sleepContext(ctx, time.Minute)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), 5*time.Second)
	})
}
