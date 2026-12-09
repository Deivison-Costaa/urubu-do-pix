package resilience

// Retry com backoff exponencial e full jitter.
//
// Por que repetir? Muitas falhas em sistemas distribuídos são transitórias
// (timeout de rede, réplica reiniciando, pico de carga). Tentar de novo costuma
// resolver, mas há dois cuidados:
//
//  1. Backoff exponencial: esperar cada vez mais entre as tentativas
//     (Initial, Initial*Multiplier, Initial*Multiplier^2, ... até Max). Assim
//     não martelamos uma dependência que já está com problemas.
//  2. Jitter: sortear a espera em vez de usar o valor exato. Se mil clientes
//     falham ao mesmo tempo e todos esperam exatamente 200 ms, os mil voltam
//     juntos e derrubam o servidor de novo (thundering herd). Com "full jitter"
//     (AWS Architecture Blog, "Exponential Backoff And Jitter") a espera é
//     sorteada uniformemente em [0, teto), onde o teto é o valor exponencial.
//
// Nem todo erro merece nova tentativa: erro de validação ou conflito de negócio
// vai dar o mesmo resultado sempre. Quem sabe disso marca o erro com Permanent.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"time"
)

// Valores usados quando o campo correspondente de RetryPolicy é zero.
const (
	defaultRetryInitial    = 100 * time.Millisecond
	defaultRetryMax        = 10 * time.Second
	defaultRetryMultiplier = 2.0
)

// RetryPolicy descreve quantas vezes e com que espera uma operação é repetida.
type RetryPolicy struct {
	// MaxAttempts é o total de execuções, contando a primeira. 1 significa
	// "sem repetição". Zero (ou negativo) significa ilimitado: só para quando
	// der certo, o erro for Permanent ou o contexto terminar.
	MaxAttempts int
	// Initial é o teto da espera depois da primeira falha (padrão 100ms).
	Initial time.Duration
	// Max limita o teto da espera, não importa quantas falhas (padrão 10s).
	Max time.Duration
	// Multiplier é o fator de crescimento do teto a cada falha (padrão 2).
	// Valores menores que 1 são tratados como o padrão.
	Multiplier float64
}

// withDefaults devolve a política com os padrões aplicados aos campos zerados.
func (p RetryPolicy) withDefaults() RetryPolicy {
	if p.Initial <= 0 {
		p.Initial = defaultRetryInitial
	}
	if p.Max <= 0 {
		p.Max = defaultRetryMax
	}
	if p.Max < p.Initial {
		p.Max = p.Initial
	}
	if p.Multiplier < 1 {
		p.Multiplier = defaultRetryMultiplier
	}
	return p
}

// ceiling é o teto da espera depois da falha número `failures` (1 = primeira
// falha): Initial * Multiplier^(failures-1), limitado a Max. O cálculo é feito
// em float64 para não estourar o int64 de time.Duration quando o expoente cresce.
func (p RetryPolicy) ceiling(failures int) time.Duration {
	c := float64(p.Initial) * math.Pow(p.Multiplier, float64(failures-1))
	if math.IsNaN(c) || c >= float64(p.Max) {
		return p.Max
	}
	return time.Duration(c)
}

// permanentError marca um erro como definitivo: não adianta tentar de novo.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent marca err como definitivo. Retry devolve o erro original (sem a
// marca) assim que o recebe, sem gastar as tentativas restantes. Permanent(nil)
// é nil.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

// IsPermanent diz se err (ou algum erro que ele embrulha) foi marcado com Permanent.
func IsPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}

// Retry executa fn até ela devolver nil, devolver um erro Permanent, esgotar
// p.MaxAttempts ou o ctx terminar.
//
// Retornos:
//   - nil se alguma tentativa deu certo;
//   - o erro original (sem a marca) se fn devolveu um erro Permanent;
//   - ctx.Err() unido (errors.Join) ao último erro de fn se o contexto terminou,
//     tanto durante a espera quanto antes de uma tentativa; errors.Is funciona
//     para os dois;
//   - o último erro de fn, embrulhado com o número de tentativas, se esgotou
//     MaxAttempts.
//
// fn recebe o mesmo ctx e deve respeitá-lo: Retry não interrompe uma tentativa
// em andamento por conta própria.
func Retry(ctx context.Context, p RetryPolicy, fn func(ctx context.Context) error) error {
	return retry(ctx, p, rand.Float64, sleepContext, fn)
}

// retry é Retry com o sorteio e a espera injetáveis, para os testes não
// dependerem de relógio nem de aleatoriedade.
func retry(
	ctx context.Context,
	p RetryPolicy,
	jitter func() float64, // devolve um valor em [0, 1)
	wait func(ctx context.Context, d time.Duration) error,
	fn func(ctx context.Context) error,
) error {
	p = p.withDefaults()

	var lastErr error
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return joinContextError(err, lastErr)
		}

		err := fn(ctx)
		if err == nil {
			return nil
		}
		var perm *permanentError
		if errors.As(err, &perm) {
			return perm.err
		}
		lastErr = err

		if p.MaxAttempts > 0 && attempt >= p.MaxAttempts {
			return fmt.Errorf("giving up after %d attempts: %w", attempt, lastErr)
		}

		// Full jitter: espera sorteada em [0, teto).
		delay := time.Duration(jitter() * float64(p.ceiling(attempt)))
		if err := wait(ctx, delay); err != nil {
			return joinContextError(err, lastErr)
		}
	}
}

// sleepContext espera d ou até o ctx terminar, o que vier primeiro. Devolve
// ctx.Err() se foi interrompida.
func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// joinContextError une o erro de contexto ao último erro da operação, sem
// duplicar a mensagem quando o último erro já é o próprio erro de contexto.
func joinContextError(ctxErr, last error) error {
	switch {
	case last == nil:
		return ctxErr
	case errors.Is(last, ctxErr):
		return last
	default:
		return errors.Join(ctxErr, last)
	}
}
