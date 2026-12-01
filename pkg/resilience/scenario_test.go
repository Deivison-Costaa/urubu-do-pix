package resilience

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Critério C5 do projeto: com o antifraude fora do ar e tráfego de dezenas de
// chamadas por segundo, o circuito abre em até 5 segundos.

var errAntifraudeDown = errors.New("antifraude: connection refused")

// c5Limit é o prazo do critério C5.
const c5Limit = 5 * time.Second

// TestScenario_C5_TempoReal reproduz o uso do PSP em tempo real: 50 chamadas
// por segundo, cada uma passando por breaker.Execute -> Hedge -> chamada ao
// antifraude, que sempre falha. Com a configuração padrão o circuito abre em
// uma fração de segundo; o teste só exige que seja antes de 5 s.
func TestScenario_C5_TempoReal(t *testing.T) {
	var (
		dependencyCalls atomic.Int64
		openedAt        atomic.Int64 // UnixNano da abertura
		hedges          atomic.Int64
	)
	b := NewCircuitBreaker("antifraude", func() BreakerConfig {
		cfg := DefaultBreakerConfig()
		cfg.OnStateChange = func(_ string, _, to State) {
			if to == StateOpen {
				openedAt.CompareAndSwap(0, time.Now().UnixNano())
			}
		}
		return cfg
	}())
	hedgeCfg := HedgeConfig{Delay: 5 * time.Millisecond, OnHedge: func() { hedges.Add(1) }}

	callAntifraude := func(ctx context.Context) (int, error) {
		dependencyCalls.Add(1)
		return 0, errAntifraudeDown
	}
	payment := func(ctx context.Context) error {
		return b.Execute(ctx, func(ctx context.Context) error {
			_, err := Hedge(ctx, hedgeCfg, callAntifraude)
			return err
		})
	}

	start := time.Now()
	ticker := time.NewTicker(time.Second / 50) // 50 chamadas por segundo
	defer ticker.Stop()

	var wg sync.WaitGroup
	var sent int
loop:
	for now := range ticker.C {
		if b.State() == StateOpen || now.Sub(start) >= c5Limit {
			break loop
		}
		sent++
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = payment(context.Background())
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	require.Equal(t, StateOpen, b.State(), "o circuito deveria ter aberto")
	assert.Less(t, elapsed, c5Limit, "C5: abrir em até 5 s")
	t.Logf("circuito abriu após %v e %d chamadas (%d chamadas ao antifraude, %d hedges)",
		elapsed.Round(time.Millisecond), sent, dependencyCalls.Load(), hedges.Load())

	// Com o circuito aberto, as chamadas falham na hora e o antifraude não é tocado.
	before := dependencyCalls.Load()
	for range 100 {
		assert.ErrorIs(t, payment(context.Background()), ErrCircuitOpen)
	}
	assert.Equal(t, before, dependencyCalls.Load(), "circuito aberto protege a dependência")
}

// TestScenario_C5_TempoVirtual varia o volume de tráfego com um relógio falso:
// quanto tempo (virtual) leva para abrir com o antifraude fora do ar? Mesmo com
// poucas chamadas por segundo, a regra de falhas consecutivas garante o prazo.
func TestScenario_C5_TempoVirtual(t *testing.T) {
	tests := []struct {
		name         string
		callsPerSec  int
		cfg          func(*BreakerConfig)
		wantAtMost   time.Duration
		wantAtLeastN int // chamadas mínimas até abrir (sanidade)
	}{
		{"100 chamadas/s", 100, nil, 100 * time.Millisecond, 5},
		{"50 chamadas/s", 50, nil, 200 * time.Millisecond, 5},
		{"20 chamadas/s", 20, nil, 300 * time.Millisecond, 5},
		{"10 chamadas/s", 10, nil, time.Second, 5},
		{"2 chamadas/s", 2, nil, 3 * time.Second, 5},
		{"1 chamada/s (limite do prazo)", 1, nil, 4 * time.Second, 5},
		{"50 chamadas/s, só pela taxa de falhas", 50, func(c *BreakerConfig) { c.ConsecutiveFailures = 0 }, 250 * time.Millisecond, 10},
		{"20 chamadas/s, só pela taxa de falhas", 20, func(c *BreakerConfig) { c.ConsecutiveFailures = 0 }, 600 * time.Millisecond, 10},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock()
			cfg := DefaultBreakerConfig()
			cfg.Now = clock.Now
			if tc.cfg != nil {
				tc.cfg(&cfg)
			}
			b := NewCircuitBreaker("antifraude", cfg)
			hedgeCfg := HedgeConfig{Delay: time.Hour} // sem hedge extra: falha rápida já dispara a 2ª

			interval := time.Second / time.Duration(tc.callsPerSec)
			var elapsed time.Duration
			calls := 0
			for elapsed < c5Limit && b.State() != StateOpen {
				calls++
				_ = b.Execute(context.Background(), func(ctx context.Context) error {
					_, err := Hedge(ctx, hedgeCfg, func(context.Context) (int, error) { return 0, errAntifraudeDown })
					return err
				})
				if b.State() == StateOpen {
					break
				}
				clock.Advance(interval)
				elapsed += interval
			}

			require.Equal(t, StateOpen, b.State(), "não abriu em %v", c5Limit)
			assert.Less(t, elapsed, c5Limit, "C5")
			assert.LessOrEqual(t, elapsed, tc.wantAtMost)
			assert.GreaterOrEqual(t, calls, tc.wantAtLeastN)
		})
	}
}

// TestScenario_RecuperaAposAntifraudeVoltar mostra o ciclo completo: cai, o
// circuito abre, passa o OpenTimeout, o antifraude volta, o circuito fecha.
func TestScenario_RecuperaAposAntifraudeVoltar(t *testing.T) {
	clock := newFakeClock()
	cfg := DefaultBreakerConfig()
	cfg.Now = clock.Now
	b := NewCircuitBreaker("antifraude", cfg)

	var down atomic.Bool
	down.Store(true)
	call := func() error {
		return b.Execute(context.Background(), func(ctx context.Context) error {
			_, err := Hedge(ctx, HedgeConfig{Delay: time.Hour}, func(context.Context) (int, error) {
				if down.Load() {
					return 0, errAntifraudeDown
				}
				return 1, nil
			})
			return err
		})
	}

	for b.State() != StateOpen {
		_ = call()
		clock.Advance(20 * time.Millisecond)
	}
	assert.ErrorIs(t, call(), ErrCircuitOpen)

	down.Store(false) // o antifraude volta
	clock.Advance(cfg.OpenTimeout)
	for range cfg.HalfOpenMaxCalls {
		require.NoError(t, call())
	}

	assert.Equal(t, StateClosed, b.State())
	assert.NoError(t, call())
}
