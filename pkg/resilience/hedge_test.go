package resilience

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hedgeTestTimeout é o limite para qualquer espera dos testes: serve só para um
// bug não travar a suíte; os testes não dependem dele para passar.
const hedgeTestTimeout = 10 * time.Second

// hedgeProbe instrumenta as tentativas de um Hedge: numera as chamadas, conta
// quantas estão rodando agora e guarda se o contexto de cada uma foi cancelado.
type hedgeProbe struct {
	calls   atomic.Int32
	running atomic.Int32
	hedges  atomic.Int32

	mu       sync.Mutex
	canceled map[int]bool
}

func newHedgeProbe() *hedgeProbe { return &hedgeProbe{canceled: map[int]bool{}} }

// attempt envolve o comportamento de uma tentativa: numera (1, 2, ...), conta
// como "rodando" enquanto não retorna e anota se o ctx estava cancelado ao
// terminar.
func (p *hedgeProbe) attempt(body func(ctx context.Context, n int) (string, error)) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		n := int(p.calls.Add(1))
		p.running.Add(1)
		defer p.running.Add(-1)
		v, err := body(ctx, n)
		p.mu.Lock()
		p.canceled[n] = ctx.Err() != nil
		p.mu.Unlock()
		return v, err
	}
}

func (p *hedgeProbe) wasCanceled(n int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.canceled[n]
}

func (p *hedgeProbe) cfg(delay time.Duration, attempts int) HedgeConfig {
	return HedgeConfig{Delay: delay, MaxAttempts: attempts, OnHedge: func() { p.hedges.Add(1) }}
}

// blockUntilCanceled bloqueia até o ctx terminar, como uma chamada de rede presa.
func blockUntilCanceled(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestHedge_RespostaRapidaNaoDisparaHedge(t *testing.T) {
	p := newHedgeProbe()

	v, err := Hedge(context.Background(), p.cfg(time.Hour, 2), p.attempt(
		func(context.Context, int) (string, error) { return "ok", nil }))

	require.NoError(t, err)
	assert.Equal(t, "ok", v)
	assert.EqualValues(t, 1, p.calls.Load())
	assert.Zero(t, p.hedges.Load())
}

func TestHedge_RespostaLentaDisparaHedgeEOMaisRapidoVence(t *testing.T) {
	p := newHedgeProbe()

	v, err := Hedge(context.Background(), p.cfg(10*time.Millisecond, 2), p.attempt(
		func(ctx context.Context, n int) (string, error) {
			if n == 1 {
				return "", blockUntilCanceled(ctx) // a primeira fica presa
			}
			return "second", nil // o hedge responde logo
		}))

	require.NoError(t, err)
	assert.Equal(t, "second", v)
	assert.EqualValues(t, 2, p.calls.Load())
	assert.EqualValues(t, 1, p.hedges.Load())
	assert.True(t, p.wasCanceled(1), "a tentativa perdedora tem o contexto cancelado")
	assert.Zero(t, p.running.Load(), "nenhuma tentativa em andamento depois do retorno")
}

func TestHedge_PrimeiraPodeVencerDepoisDeDispararOHedge(t *testing.T) {
	p := newHedgeProbe()
	secondStarted := make(chan struct{})

	v, err := Hedge(context.Background(), p.cfg(5*time.Millisecond, 2), p.attempt(
		func(ctx context.Context, n int) (string, error) {
			if n == 1 {
				select { // só responde depois que o hedge começou
				case <-secondStarted:
					return "first", nil
				case <-time.After(hedgeTestTimeout):
					return "", errors.New("hedge never started")
				}
			}
			close(secondStarted)
			return "", blockUntilCanceled(ctx)
		}))

	require.NoError(t, err)
	assert.Equal(t, "first", v)
	assert.EqualValues(t, 1, p.hedges.Load())
	assert.True(t, p.wasCanceled(2))
	assert.Zero(t, p.running.Load())
}

func TestHedge_FalhaRapidaDisparaAProximaNaHora(t *testing.T) {
	p := newHedgeProbe()

	// Delay de 1 hora: se Hedge esperasse o Delay, o teste estouraria o timeout.
	ctx, cancel := context.WithTimeout(context.Background(), hedgeTestTimeout)
	defer cancel()
	start := time.Now()
	v, err := Hedge(ctx, p.cfg(time.Hour, 2), p.attempt(
		func(_ context.Context, n int) (string, error) {
			if n == 1 {
				return "", errBoom
			}
			return "second", nil
		}))

	require.NoError(t, err, "o erro da primeira tentativa é descartado quando outra dá certo")
	assert.Equal(t, "second", v)
	assert.Less(t, time.Since(start), hedgeTestTimeout/2)
	assert.EqualValues(t, 2, p.calls.Load())
	assert.EqualValues(t, 1, p.hedges.Load())
}

func TestHedge_TodasFalhamDevolveTodosOsErros(t *testing.T) {
	p := newHedgeProbe()
	errs := []error{errors.New("first failed"), errors.New("second failed"), errors.New("third failed")}

	v, err := Hedge(context.Background(), p.cfg(time.Hour, 3), p.attempt(
		func(_ context.Context, n int) (string, error) { return "partial", errs[n-1] }))

	require.Error(t, err)
	assert.Empty(t, v, "em caso de erro o valor é o zero")
	for _, e := range errs {
		assert.ErrorIs(t, err, e)
	}
	assert.EqualValues(t, 3, p.calls.Load())
	assert.EqualValues(t, 2, p.hedges.Load(), "2 tentativas extras")
}

func TestHedge_TodasFalhamDepoisDeLentasEsperaTodasTerminarem(t *testing.T) {
	p := newHedgeProbe()
	releaseFirst := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		_, err := Hedge(context.Background(), p.cfg(5*time.Millisecond, 2), p.attempt(
			func(_ context.Context, n int) (string, error) {
				if n == 1 {
					<-releaseFirst // a primeira falha só depois de o hedge falhar
					return "", fmt.Errorf("first: %w", errBoom)
				}
				return "", errors.New("second failed")
			}))
		done <- err
	}()

	// O hedge (2ª tentativa) falha logo, mas MaxAttempts já foi atingido e a
	// primeira ainda está em voo: Hedge não pode retornar ainda.
	require.Eventually(t, func() bool { return p.calls.Load() == 2 }, hedgeTestTimeout, time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("Hedge retornou antes da última tentativa terminar: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseFirst)
	select {
	case err := <-done:
		assert.ErrorIs(t, err, errBoom)
		assert.ErrorContains(t, err, "second failed")
	case <-time.After(hedgeTestTimeout):
		t.Fatal("Hedge não retornou")
	}
}

func TestHedge_MaxAttemptsUmNaoDisparaHedge(t *testing.T) {
	p := newHedgeProbe()

	v, err := Hedge(context.Background(), p.cfg(time.Millisecond, 1), p.attempt(
		func(context.Context, int) (string, error) {
			time.Sleep(30 * time.Millisecond) // bem mais que o Delay
			return "only", nil
		}))

	require.NoError(t, err)
	assert.Equal(t, "only", v)
	assert.EqualValues(t, 1, p.calls.Load())
	assert.Zero(t, p.hedges.Load())
}

func TestHedge_MaxAttemptsUmComFalhaDevolveOErro(t *testing.T) {
	p := newHedgeProbe()

	_, err := Hedge(context.Background(), p.cfg(time.Millisecond, 1), p.attempt(
		func(context.Context, int) (string, error) { return "", errBoom }))

	assert.ErrorIs(t, err, errBoom)
	assert.EqualValues(t, 1, p.calls.Load())
}

func TestHedge_PadraoEhDuasTentativas(t *testing.T) {
	p := newHedgeProbe()

	_, err := Hedge(context.Background(), HedgeConfig{Delay: time.Hour}, p.attempt(
		func(context.Context, int) (string, error) { return "", errBoom }))

	assert.ErrorIs(t, err, errBoom)
	assert.EqualValues(t, 2, p.calls.Load())
}

func TestHedge_SemOnHedgeNaoPanica(t *testing.T) {
	_, err := Hedge(context.Background(), HedgeConfig{Delay: time.Hour, MaxAttempts: 2},
		func(context.Context) (int, error) { return 0, errBoom })

	assert.ErrorIs(t, err, errBoom)
}

func TestHedge_DelayZeroDisparaTudoDeUmaVez(t *testing.T) {
	p := newHedgeProbe()
	var started sync.WaitGroup
	started.Add(3)

	v, err := Hedge(context.Background(), p.cfg(0, 3), p.attempt(
		func(ctx context.Context, n int) (string, error) {
			started.Done()
			if n != 3 {
				return "", blockUntilCanceled(ctx)
			}
			started.Wait() // só responde quando as 3 já estão rodando
			return "third", nil
		}))

	require.NoError(t, err)
	assert.Equal(t, "third", v)
	assert.EqualValues(t, 2, p.hedges.Load())
}

func TestHedge_ContextoCanceladoDuranteAsTentativas(t *testing.T) {
	p := newHedgeProbe()
	ctx, cancel := context.WithCancel(context.Background())

	started := make(chan struct{}, 2)
	done := make(chan error, 1)
	go func() {
		_, err := Hedge(ctx, p.cfg(5*time.Millisecond, 2), p.attempt(
			func(ctx context.Context, _ int) (string, error) {
				started <- struct{}{}
				return "", blockUntilCanceled(ctx)
			}))
		done <- err
	}()
	<-started
	<-started // as duas tentativas estão presas
	cancel()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(hedgeTestTimeout):
		t.Fatal("Hedge não respeitou o cancelamento")
	}
	assert.Zero(t, p.running.Load(), "todas as tentativas terminaram antes do retorno")
}

func TestHedge_ContextoJaCanceladoNaoChamaFn(t *testing.T) {
	p := newHedgeProbe()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := Hedge(ctx, p.cfg(time.Millisecond, 2), p.attempt(
		func(context.Context, int) (string, error) { return "x", nil }))

	assert.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, p.calls.Load())
}

func TestHedge_PrazoDoContextoEstourado(t *testing.T) {
	p := newHedgeProbe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	_, err := Hedge(ctx, p.cfg(5*time.Millisecond, 3), p.attempt(
		func(ctx context.Context, _ int) (string, error) { return "", blockUntilCanceled(ctx) }))

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Zero(t, p.running.Load())
}

func TestHedge_CancelamentoNaoRepeteAMensagemDeContexto(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})

	go func() {
		<-started
		cancel()
	}()
	_, err := Hedge(ctx, HedgeConfig{Delay: time.Hour, MaxAttempts: 2},
		func(ctx context.Context) (int, error) {
			close(started)
			<-ctx.Done()
			return 0, fmt.Errorf("calling antifraude: %w", ctx.Err())
		})

	require.ErrorIs(t, err, context.Canceled)
	// Quer Hedge devolva o erro da tentativa, quer o do contexto, a mensagem
	// aparece uma vez só.
	assert.Equal(t, 1, strings.Count(err.Error(), "context canceled"), err.Error())
}

func TestHedge_TipoGenerico(t *testing.T) {
	type score struct{ Value int }

	got, err := Hedge(context.Background(), HedgeConfig{Delay: time.Hour},
		func(context.Context) (score, error) { return score{Value: 9}, nil })

	require.NoError(t, err)
	assert.Equal(t, score{Value: 9}, got)
}

func TestHedge_EsperaAsPerdedorasAntesDeRetornar(t *testing.T) {
	// Contrato: quando Hedge retorna, nenhuma tentativa está rodando, então
	// elas não escrevem em variáveis do chamador depois do retorno.
	p := newHedgeProbe()
	var loserCleanedUp atomic.Bool

	v, err := Hedge(context.Background(), p.cfg(5*time.Millisecond, 2), p.attempt(
		func(ctx context.Context, n int) (string, error) {
			if n == 1 {
				<-ctx.Done()
				time.Sleep(50 * time.Millisecond) // limpeza lenta da perdedora
				loserCleanedUp.Store(true)
				return "", ctx.Err()
			}
			return "winner", nil
		}))

	require.NoError(t, err)
	assert.Equal(t, "winner", v)
	assert.True(t, loserCleanedUp.Load(), "Hedge retornou antes de a perdedora terminar")
	assert.Zero(t, p.running.Load())
}

func TestHedge_SemVazamentoDeGoroutines(t *testing.T) {
	before := runtime.NumGoroutine()

	run := func(cfg HedgeConfig, fn func(ctx context.Context) (int, error)) {
		t.Helper()
		for range 100 {
			_, _ = Hedge(context.Background(), cfg, fn)
		}
	}
	// Vence a rápida, a lenta é cancelada.
	var n atomic.Int32
	run(HedgeConfig{Delay: time.Millisecond, MaxAttempts: 3},
		func(ctx context.Context) (int, error) {
			if n.Add(1)%3 != 0 {
				<-ctx.Done()
				return 0, ctx.Err()
			}
			return 1, nil
		})
	// Todas falham.
	run(HedgeConfig{Delay: time.Hour, MaxAttempts: 4},
		func(context.Context) (int, error) { return 0, errBoom })
	// Contexto cancelado no meio.
	for range 100 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		_, _ = Hedge(ctx, HedgeConfig{Delay: time.Microsecond, MaxAttempts: 3},
			func(ctx context.Context) (int, error) { <-ctx.Done(); return 0, ctx.Err() })
		cancel()
	}

	// Hedge espera as goroutines, então já deveria estar igual; a tolerância e a
	// espera curta cobrem goroutines do próprio runtime/testes.
	assert.Eventually(t, func() bool { return runtime.NumGoroutine() <= before+2 },
		2*time.Second, 10*time.Millisecond,
		"goroutines antes: %d, depois: %d", before, runtime.NumGoroutine())
}

func TestHedge_Concorrencia(t *testing.T) {
	var wg sync.WaitGroup
	var hedges atomic.Int32
	for g := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cfg := HedgeConfig{Delay: time.Millisecond, MaxAttempts: 3, OnHedge: func() { hedges.Add(1) }}
			v, err := Hedge(context.Background(), cfg, func(ctx context.Context) (int, error) {
				select {
				case <-time.After(time.Duration(g%5) * time.Millisecond):
					return g, nil
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			})
			assert.NoError(t, err)
			assert.Equal(t, g, v)
		}()
	}
	wg.Wait()
}
