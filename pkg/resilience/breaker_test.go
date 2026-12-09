package resilience

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeClock é um relógio manual: o tempo só anda quando o teste manda.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: t0} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// testBreaker cria um breaker com relógio falso e a configuração base dos
// testes: só o gatilho por taxa ligado (ConsecutiveFailures desligado), para
// cada teste isolar a regra que quer exercitar. `mutate` ajusta o que precisar.
func testBreaker(mutate func(*BreakerConfig)) (*CircuitBreaker, *fakeClock) {
	clock := newFakeClock()
	cfg := BreakerConfig{
		Window:              10 * time.Second,
		Buckets:             10,
		MinRequests:         10,
		FailureRatio:        0.5,
		ConsecutiveFailures: 0,
		OpenTimeout:         5 * time.Second,
		HalfOpenMaxCalls:    3,
		Now:                 clock.Now,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return NewCircuitBreaker("test", cfg), clock
}

func succeed(context.Context) error { return nil }
func fail(context.Context) error    { return errBoom }

// exec roda fn no breaker e devolve o erro.
func exec(b *CircuitBreaker, fn func(context.Context) error) error {
	return b.Execute(context.Background(), fn)
}

// tripByFailures manda n falhas seguidas ao breaker.
func tripByFailures(b *CircuitBreaker, n int) {
	for range n {
		_ = exec(b, fail)
	}
}

// halfOpen leva um breaker aberto até o meio-aberto.
func halfOpen(t *testing.T, b *CircuitBreaker, clock *fakeClock) {
	t.Helper()
	require.Equal(t, StateOpen, b.State())
	clock.Advance(b.cfg.OpenTimeout)
	require.Equal(t, StateHalfOpen, b.State())
}

func TestState_String(t *testing.T) {
	assert.Equal(t, "closed", StateClosed.String())
	assert.Equal(t, "half-open", StateHalfOpen.String())
	assert.Equal(t, "open", StateOpen.String())
	assert.Equal(t, "unknown(7)", State(7).String())
}

func TestState_ValoresDaMetrica(t *testing.T) {
	// Os valores numéricos são o contrato da métrica circuit_breaker_state.
	assert.Equal(t, 0, int(StateClosed))
	assert.Equal(t, 1, int(StateHalfOpen))
	assert.Equal(t, 2, int(StateOpen))
}

func TestBreaker_NomeEEstadoInicial(t *testing.T) {
	b, _ := testBreaker(nil)
	assert.Equal(t, "test", b.Name())
	assert.Equal(t, StateClosed, b.State())
}

func TestBreaker_PadroesDaConfiguracao(t *testing.T) {
	b := NewCircuitBreaker("x", BreakerConfig{})
	assert.Equal(t, 10*time.Second, b.cfg.Window)
	assert.Equal(t, 10, b.cfg.Buckets)
	assert.Equal(t, 10, b.cfg.MinRequests)
	assert.Equal(t, 0.5, b.cfg.FailureRatio)
	assert.Equal(t, 5*time.Second, b.cfg.OpenTimeout)
	assert.Equal(t, 3, b.cfg.HalfOpenMaxCalls)
	assert.NotNil(t, b.cfg.IsFailure)
	assert.NotNil(t, b.cfg.Now)
	assert.Zero(t, b.cfg.ConsecutiveFailures, "zero desliga as falhas consecutivas")

	d := DefaultBreakerConfig()
	assert.Equal(t, 5, d.ConsecutiveFailures)
	assert.Equal(t, 10*time.Second, d.Window)
}

func TestBreaker_FechadoRepassaOErroIntacto(t *testing.T) {
	b, _ := testBreaker(nil)

	assert.NoError(t, exec(b, succeed))
	assert.Same(t, errBoom, exec(b, fail))
	assert.Equal(t, StateClosed, b.State())
}

func TestBreaker_AbrePorTaxaDeFalhas(t *testing.T) {
	b, _ := testBreaker(nil)

	// Intercala sucesso e falha: 50% de falhas. Só na 10ª chamada (MinRequests)
	// a taxa é avaliada.
	for i := range 9 {
		if i%2 == 0 {
			require.NoError(t, exec(b, succeed))
		} else {
			require.Error(t, exec(b, fail))
		}
		require.Equal(t, StateClosed, b.State(), "chamada %d: ainda abaixo de MinRequests", i+1)
	}
	require.Error(t, exec(b, fail)) // 10ª chamada: 5 falhas em 10 = 0.5

	assert.Equal(t, StateOpen, b.State())
}

func TestBreaker_NaoAbreAbaixoDaTaxa(t *testing.T) {
	b, _ := testBreaker(nil)

	// 4 falhas em 10 chamadas = 0.4 < 0.5.
	for range 6 {
		require.NoError(t, exec(b, succeed))
	}
	tripByFailures(b, 4)

	assert.Equal(t, StateClosed, b.State())
}

func TestBreaker_MinRequestsEhRespeitado(t *testing.T) {
	b, _ := testBreaker(nil)

	tripByFailures(b, 9) // 100% de falhas, mas só 9 chamadas
	assert.Equal(t, StateClosed, b.State())

	tripByFailures(b, 1) // 10ª chamada
	assert.Equal(t, StateOpen, b.State())
}

func TestBreaker_AbrePorFalhasConsecutivasMesmoSemMinRequests(t *testing.T) {
	b, _ := testBreaker(func(c *BreakerConfig) {
		c.ConsecutiveFailures = 5
		c.MinRequests = 1000 // a taxa nunca seria avaliada
	})

	tripByFailures(b, 4)
	require.Equal(t, StateClosed, b.State())

	tripByFailures(b, 1)
	assert.Equal(t, StateOpen, b.State())
}

func TestBreaker_SucessoZeraAsFalhasConsecutivas(t *testing.T) {
	b, _ := testBreaker(func(c *BreakerConfig) {
		c.ConsecutiveFailures = 5
		c.MinRequests = 1000
	})

	tripByFailures(b, 4)
	require.NoError(t, exec(b, succeed))
	tripByFailures(b, 4)

	assert.Equal(t, StateClosed, b.State(), "4+4 falhas separadas por um sucesso não são 5 seguidas")

	tripByFailures(b, 1)
	assert.Equal(t, StateOpen, b.State())
}

func TestBreaker_ZeroDesligaFalhasConsecutivas(t *testing.T) {
	b, _ := testBreaker(func(c *BreakerConfig) {
		c.ConsecutiveFailures = 0
		c.MinRequests = 1000
	})

	tripByFailures(b, 500)

	assert.Equal(t, StateClosed, b.State())
}

func TestBreaker_JanelaDeslizanteEsqueceFalhasAntigas(t *testing.T) {
	tests := []struct {
		name      string
		advance   time.Duration
		wantState State
	}{
		{"falhas ainda dentro da janela somam", 6 * time.Second, StateOpen},
		{"falhas fora da janela são esquecidas", 11 * time.Second, StateClosed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, clock := testBreaker(nil)

			tripByFailures(b, 6) // abaixo de MinRequests: continua fechado
			require.Equal(t, StateClosed, b.State())

			clock.Advance(tc.advance)
			for range 3 {
				require.NoError(t, exec(b, succeed))
			}
			tripByFailures(b, 1)

			// Dentro da janela: 7 falhas em 10 chamadas. Fora: 1 falha em 4.
			assert.Equal(t, tc.wantState, b.State())
		})
	}
}

func TestBreaker_AbertoRecusaSemChamarFn(t *testing.T) {
	b, _ := testBreaker(nil)
	tripByFailures(b, 10)
	require.Equal(t, StateOpen, b.State())

	var calls atomic.Int32
	for range 20 {
		err := exec(b, func(context.Context) error {
			calls.Add(1)
			return nil
		})
		assert.ErrorIs(t, err, ErrCircuitOpen)
	}

	assert.Zero(t, calls.Load(), "fn não pode ser chamada com o circuito aberto")
	assert.EqualError(t, ErrCircuitOpen, "circuit breaker is open")
}

func TestBreaker_AbertoPassaAMeioAbertoAposOpenTimeout(t *testing.T) {
	b, clock := testBreaker(nil)
	tripByFailures(b, 10)
	require.Equal(t, StateOpen, b.State())

	clock.Advance(4*time.Second + 999*time.Millisecond)
	assert.Equal(t, StateOpen, b.State(), "faltando 1ms ainda está aberto")
	assert.ErrorIs(t, exec(b, succeed), ErrCircuitOpen)

	clock.Advance(time.Millisecond)
	assert.Equal(t, StateHalfOpen, b.State())
}

func TestBreaker_PrimeiraChamadaAposOTimeoutJaEhUmTeste(t *testing.T) {
	b, clock := testBreaker(nil)
	tripByFailures(b, 10)
	clock.Advance(5 * time.Second)

	// Nenhuma chamada a State() antes: a transição preguiçosa acontece em Execute.
	var called bool
	err := exec(b, func(context.Context) error { called = true; return nil })

	assert.NoError(t, err)
	assert.True(t, called)
	assert.Equal(t, StateHalfOpen, b.State())
}

func TestBreaker_MeioAbertoFechaComSucessos(t *testing.T) {
	b, clock := testBreaker(nil) // HalfOpenMaxCalls = 3
	tripByFailures(b, 10)
	halfOpen(t, b, clock)

	require.NoError(t, exec(b, succeed))
	require.NoError(t, exec(b, succeed))
	assert.Equal(t, StateHalfOpen, b.State(), "2 de 3 testes: ainda meio-aberto")

	require.NoError(t, exec(b, succeed))
	assert.Equal(t, StateClosed, b.State())
}

func TestBreaker_FechadoDeNovoComeçaComJanelaLimpa(t *testing.T) {
	b, clock := testBreaker(nil)
	tripByFailures(b, 10)
	halfOpen(t, b, clock)
	for range 3 {
		require.NoError(t, exec(b, succeed))
	}
	require.Equal(t, StateClosed, b.State())

	// Se a janela antiga (10 falhas) sobrevivesse, esta falha reabriria o circuito.
	tripByFailures(b, 1)
	assert.Equal(t, StateClosed, b.State())
}

func TestBreaker_MeioAbertoReabreComUmaFalha(t *testing.T) {
	b, clock := testBreaker(nil)
	tripByFailures(b, 10)
	halfOpen(t, b, clock)

	require.NoError(t, exec(b, succeed))
	require.Error(t, exec(b, fail))

	assert.Equal(t, StateOpen, b.State())

	// O relógio do OpenTimeout recomeça a partir da reabertura.
	clock.Advance(4 * time.Second)
	assert.Equal(t, StateOpen, b.State())
	clock.Advance(time.Second)
	assert.Equal(t, StateHalfOpen, b.State())
}

func TestBreaker_MeioAbertoLimitaChamadasSimultaneas(t *testing.T) {
	b, clock := testBreaker(nil) // HalfOpenMaxCalls = 3
	tripByFailures(b, 10)
	halfOpen(t, b, clock)

	release := make(chan struct{})
	entered := make(chan struct{}, 10)
	var calls atomic.Int32
	blocked := func(context.Context) error {
		calls.Add(1)
		entered <- struct{}{}
		<-release
		return nil
	}

	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, exec(b, blocked))
		}()
	}
	for range 3 {
		<-entered // as 3 vagas de teste estão ocupadas
	}

	// Meio-aberto lotado: as demais são recusadas sem chamar fn.
	for range 5 {
		assert.ErrorIs(t, exec(b, blocked), ErrCircuitOpen)
	}
	assert.EqualValues(t, 3, calls.Load())

	close(release)
	wg.Wait()
	assert.Equal(t, StateClosed, b.State(), "os 3 testes deram certo")
}

func TestBreaker_VagaDeTesteNaoVoltaDepoisDeSucesso(t *testing.T) {
	// HalfOpenMaxCalls é o tamanho da AMOSTRA: depois de 3 sucessos o circuito
	// fecha, mas enquanto há testes em voo, os sucessos já concluídos não
	// liberam vagas para uma amostra maior que a configurada.
	b, clock := testBreaker(func(c *BreakerConfig) { c.HalfOpenMaxCalls = 2 })
	tripByFailures(b, 10)
	halfOpen(t, b, clock)

	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // teste lento que ocupa uma vaga
		defer wg.Done()
		_ = exec(b, func(context.Context) error {
			entered <- struct{}{}
			<-release
			return nil
		})
	}()
	<-entered

	require.NoError(t, exec(b, succeed)) // segunda vaga, concluída com sucesso
	assert.ErrorIs(t, exec(b, succeed), ErrCircuitOpen, "as 2 vagas da amostra já foram usadas")
	assert.Equal(t, StateHalfOpen, b.State())

	close(release)
	wg.Wait()
	assert.Equal(t, StateClosed, b.State())
}

func TestBreaker_OnStateChange(t *testing.T) {
	type change struct {
		name     string
		from, to State
	}
	var changes []change
	b, clock := testBreaker(func(c *BreakerConfig) {
		c.OnStateChange = func(name string, from, to State) {
			changes = append(changes, change{name, from, to})
		}
	})

	tripByFailures(b, 10) // Closed -> Open
	assert.Equal(t, []change{{"test", StateClosed, StateOpen}}, changes)

	clock.Advance(5 * time.Second)
	_ = b.State() // Open -> HalfOpen
	require.Error(t, exec(b, fail))
	// HalfOpen -> Open
	clock.Advance(5 * time.Second)
	_ = b.State() // Open -> HalfOpen
	for range 3 {
		require.NoError(t, exec(b, succeed)) // HalfOpen -> Closed
	}

	assert.Equal(t, []change{
		{"test", StateClosed, StateOpen},
		{"test", StateOpen, StateHalfOpen},
		{"test", StateHalfOpen, StateOpen},
		{"test", StateOpen, StateHalfOpen},
		{"test", StateHalfOpen, StateClosed},
	}, changes)
}

func TestBreaker_OnStateChangePodeConsultarOBreaker(t *testing.T) {
	// O callback roda fora do lock: chamar State() lá dentro não pode travar.
	var observed []State
	var b *CircuitBreaker
	b, _ = testBreaker(func(c *BreakerConfig) {
		c.OnStateChange = func(string, State, State) { observed = append(observed, b.State()) }
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		tripByFailures(b, 10)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: OnStateChange chamando State()")
	}
	assert.Equal(t, []State{StateOpen}, observed)
}

func TestBreaker_SemMudancaDeEstadoNaoNotifica(t *testing.T) {
	var n int
	b, _ := testBreaker(func(c *BreakerConfig) {
		c.OnStateChange = func(string, State, State) { n++ }
	})

	for range 100 {
		_ = exec(b, succeed)
		_ = b.State()
	}

	assert.Zero(t, n)
}

func TestBreaker_IsFailurePersonalizado(t *testing.T) {
	errNotFound := errors.New("not found")
	b, _ := testBreaker(func(c *BreakerConfig) {
		c.ConsecutiveFailures = 3
		c.IsFailure = func(err error) bool { return err != nil && !errors.Is(err, errNotFound) }
	})

	// Erros "esperados" contam como sucesso: a dependência respondeu.
	for range 50 {
		assert.ErrorIs(t, exec(b, func(context.Context) error { return errNotFound }), errNotFound)
	}
	assert.Equal(t, StateClosed, b.State())

	tripByFailures(b, 3)
	assert.Equal(t, StateOpen, b.State())
}

func TestBreaker_IsFailureNaoRecebeNil(t *testing.T) {
	var sawNil atomic.Bool
	b, _ := testBreaker(func(c *BreakerConfig) {
		c.IsFailure = func(err error) bool {
			if err == nil {
				sawNil.Store(true)
			}
			return err != nil
		}
	})

	_ = exec(b, succeed)

	assert.False(t, sawNil.Load())
}

func TestBreaker_CancelamentoNaoContaComoFalhaNemSucesso(t *testing.T) {
	b, _ := testBreaker(func(c *BreakerConfig) {
		c.ConsecutiveFailures = 5
		c.MinRequests = 1000
	})
	canceled := func(context.Context) error { return context.Canceled }

	// Muitos cancelamentos não abrem o circuito...
	for range 100 {
		assert.ErrorIs(t, exec(b, canceled), context.Canceled)
	}
	assert.Equal(t, StateClosed, b.State())

	// ...e também não "limpam" uma sequência de falhas (não são sucessos).
	tripByFailures(b, 4)
	_ = exec(b, canceled)
	require.Equal(t, StateClosed, b.State())
	tripByFailures(b, 1)
	assert.Equal(t, StateOpen, b.State())
}

func TestBreaker_CancelamentoPodeSerContadoComoFalhaSeIsFailureQuiser(t *testing.T) {
	b, _ := testBreaker(func(c *BreakerConfig) {
		c.ConsecutiveFailures = 2
		c.IsFailure = func(err error) bool { return err != nil } // inclui Canceled
	})

	for range 2 {
		_ = exec(b, func(context.Context) error { return context.Canceled })
	}

	assert.Equal(t, StateOpen, b.State())
}

func TestBreaker_CancelamentoNoMeioAbertoDevolveAVaga(t *testing.T) {
	b, clock := testBreaker(func(c *BreakerConfig) { c.HalfOpenMaxCalls = 1 })
	tripByFailures(b, 10)
	halfOpen(t, b, clock)

	// O único teste é cancelado pelo chamador: nada se aprendeu sobre a
	// dependência, então o próximo chamador pode tentar. Sem devolver a vaga o
	// breaker ficaria preso no meio-aberto para sempre.
	require.ErrorIs(t, exec(b, func(context.Context) error { return context.Canceled }), context.Canceled)
	assert.Equal(t, StateHalfOpen, b.State())

	require.NoError(t, exec(b, succeed))
	assert.Equal(t, StateClosed, b.State())
}

func TestBreaker_ResultadoDeGeracaoAntigaEhDescartado(t *testing.T) {
	b, clock := testBreaker(func(c *BreakerConfig) {
		c.ConsecutiveFailures = 3
		c.HalfOpenMaxCalls = 1
	})

	// Uma chamada lenta começa com o circuito fechado...
	release := make(chan struct{})
	entered := make(chan struct{})
	slowDone := make(chan error, 1)
	go func() {
		slowDone <- exec(b, func(context.Context) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	// ...o circuito abre e chega ao meio-aberto...
	tripByFailures(b, 3)
	halfOpen(t, b, clock)

	// ...e só então a chamada lenta termina com sucesso. Esse sucesso pertence
	// ao regime antigo e NÃO pode contar como o teste de recuperação (com
	// HalfOpenMaxCalls=1 fecharia o circuito).
	close(release)
	require.NoError(t, <-slowDone)

	assert.Equal(t, StateHalfOpen, b.State())
}

func TestBreaker_PanicContaComoFalhaEPropaga(t *testing.T) {
	b, _ := testBreaker(func(c *BreakerConfig) { c.ConsecutiveFailures = 2 })

	for range 2 {
		assert.PanicsWithValue(t, "kaboom", func() {
			_ = exec(b, func(context.Context) error { panic("kaboom") })
		})
	}

	assert.Equal(t, StateOpen, b.State())
}

func TestBreaker_PanicNoMeioAbertoNaoPrendeAVaga(t *testing.T) {
	b, clock := testBreaker(func(c *BreakerConfig) { c.HalfOpenMaxCalls = 1 })
	tripByFailures(b, 10)
	halfOpen(t, b, clock)

	assert.Panics(t, func() { _ = exec(b, func(context.Context) error { panic("kaboom") }) })

	assert.Equal(t, StateOpen, b.State(), "pânico no teste reabre o circuito")
}

func TestBreaker_PassaOContextoParaFn(t *testing.T) {
	type key struct{}
	b, _ := testBreaker(nil)
	ctx := context.WithValue(context.Background(), key{}, "valor")

	err := b.Execute(ctx, func(ctx context.Context) error {
		assert.Equal(t, "valor", ctx.Value(key{}))
		return nil
	})

	assert.NoError(t, err)
}

func TestExecuteValue(t *testing.T) {
	b, _ := testBreaker(func(c *BreakerConfig) { c.ConsecutiveFailures = 2 })

	v, err := ExecuteValue(b, context.Background(), func(context.Context) (int, error) { return 42, nil })
	assert.NoError(t, err)
	assert.Equal(t, 42, v)

	v, err = ExecuteValue(b, context.Background(), func(context.Context) (int, error) { return 7, errBoom })
	assert.ErrorIs(t, err, errBoom)
	assert.Equal(t, 7, v, "o valor devolvido por fn é repassado junto com o erro")

	_, _ = ExecuteValue(b, context.Background(), func(context.Context) (string, error) { return "", errBoom })
	require.Equal(t, StateOpen, b.State())

	called := false
	s, err := ExecuteValue(b, context.Background(), func(context.Context) (string, error) {
		called = true
		return "x", nil
	})
	assert.ErrorIs(t, err, ErrCircuitOpen)
	assert.Empty(t, s, "circuito aberto devolve o valor zero")
	assert.False(t, called)
}

// TestBreaker_Concorrencia bombardeia o breaker com centenas de goroutines,
// transições frequentes (OpenTimeout curto, relógio real) e leituras de State.
// Roda sob -race. Verifica também que as notificações chegam em ordem: cada
// transição parte do estado para o qual a anterior terminou.
func TestBreaker_Concorrencia(t *testing.T) {
	const (
		goroutines = 300
		callsEach  = 50
	)

	var (
		transitions []stateChange // sem mutex de propósito: a entrega é serializada
		executed    atomic.Int64
		rejected    atomic.Int64
	)
	b := NewCircuitBreaker("stress", BreakerConfig{
		Window:              100 * time.Millisecond,
		Buckets:             5,
		MinRequests:         5,
		FailureRatio:        0.5,
		ConsecutiveFailures: 4,
		OpenTimeout:         2 * time.Millisecond,
		HalfOpenMaxCalls:    3,
		OnStateChange: func(_ string, from, to State) {
			transitions = append(transitions, stateChange{from, to})
		},
	})

	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(g), 1))
			for range callsEach {
				err := b.Execute(context.Background(), func(context.Context) error {
					executed.Add(1)
					switch rng.IntN(3) {
					case 0:
						return nil
					case 1:
						return context.Canceled
					default:
						return errBoom
					}
				})
				if errors.Is(err, ErrCircuitOpen) {
					rejected.Add(1)
				}
				_ = b.State()
			}
		}()
	}
	wg.Wait()

	assert.EqualValues(t, goroutines*callsEach, executed.Load()+rejected.Load(),
		"toda chamada ou executou ou foi recusada")
	assert.NotEmpty(t, transitions, "o teste deveria ter provocado transições")

	prev := StateClosed
	for i, tr := range transitions {
		require.Equal(t, prev, tr.from, "transição %d fora de ordem: %v", i, transitions)
		require.NotEqual(t, tr.from, tr.to)
		prev = tr.to
	}
}

// TestBreaker_ConcorrenciaFechadoContaTudo confere a contabilidade sob
// concorrência: com o circuito nunca abrindo, a janela vê todas as chamadas.
func TestBreaker_ConcorrenciaFechadoContaTudo(t *testing.T) {
	// MinRequests enorme: a ordem de execução das goroutines é arbitrária e
	// uma sequência inicial de falhas poderia abrir o circuito.
	b, clock := testBreaker(func(c *BreakerConfig) { c.MinRequests = 1_000_000 })

	var wg sync.WaitGroup
	for g := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				if g%4 == 0 {
					_ = exec(b, fail) // 25% de falhas: abaixo do limite de 50%
				} else {
					_ = exec(b, succeed)
				}
			}
		}()
	}
	wg.Wait()

	require.Equal(t, StateClosed, b.State())
	b.mu.Lock()
	defer b.mu.Unlock()
	successes, failures := b.window.totals(clock.Now())
	assert.Equal(t, 1500, successes)
	assert.Equal(t, 500, failures)
}
