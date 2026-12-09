package resilience

// Request hedging.
//
// Em sistemas distribuídos a latência tem "cauda longa": a maioria das chamadas
// responde em 5 ms, mas uma pequena fração (1%, 0,1%) demora 500 ms por causa
// de uma réplica lenta, uma pausa de GC, uma fila momentânea. Como cada pedido
// de pagamento faz várias chamadas, a cauda de cada uma vira a mediana do
// conjunto. Hedging ("The Tail at Scale", Dean e Barroso, 2013) ataca isso:
//
//  1. dispara a primeira tentativa;
//  2. se ela não respondeu em Delay (escolha um valor perto do p95 da
//     dependência), dispara uma segunda, sem cancelar a primeira;
//  3. usa a primeira resposta bem-sucedida e cancela as outras.
//
// O custo é um pouco de carga extra (só nos poucos casos lentos) e, por isso,
// Hedge só serve para operações idempotentes: a mesma requisição pode ser
// executada mais de uma vez no servidor.
//
// Diferença para o Retry: o retry espera a tentativa falhar ou estourar o
// timeout para tentar de novo; o hedging não espera, corre em paralelo.
// Uma falha rápida também dispara a próxima tentativa na hora, sem esperar o
// Delay, porque não há motivo para ficar parado depois de um erro.

import (
	"context"
	"errors"
	"sync"
	"time"
)

// defaultHedgeAttempts é o total de tentativas quando MaxAttempts é zero.
const defaultHedgeAttempts = 2

// HedgeConfig parametriza Hedge.
type HedgeConfig struct {
	// Delay é quanto esperar por uma resposta antes de disparar a próxima
	// tentativa. Zero (ou negativo) dispara todas as tentativas de uma vez.
	Delay time.Duration
	// MaxAttempts é o total de tentativas, contando a primeira (padrão 2).
	// 1 desliga o hedging: fn roda uma única vez.
	MaxAttempts int
	// OnHedge, se não nulo, é chamado a cada tentativa extra disparada (inclusive
	// as disparadas por falha rápida). Serve para a métrica de hedges.
	OnHedge func()
}

// attemptResult é o desfecho de uma tentativa.
type attemptResult[T any] struct {
	value T
	err   error
}

// Hedge executa fn com request hedging (ver descrição acima).
//
// As tentativas recebem um contexto derivado de ctx, cancelado assim que Hedge
// decide o resultado (é assim que as perdedoras são interrompidas); fn DEVE
// respeitá-lo (as chamadas HTTP e de banco do Go fazem isso). Hedge só retorna
// depois que todas as goroutines das tentativas terminaram, então nenhuma fica
// viva para trás nem escreve em variáveis do chamador depois do retorno. O
// preço é que uma fn que ignora o contexto atrasa o retorno até terminar.
//
// Retornos:
//   - o valor da primeira tentativa bem-sucedida;
//   - se todas falharem, o errors.Join dos erros (na ordem em que chegaram);
//   - se ctx terminar antes de haver sucesso, ctx.Err() unido aos erros das
//     tentativas que já tinham falhado.
func Hedge[T any](ctx context.Context, cfg HedgeConfig, fn func(ctx context.Context) (T, error)) (T, error) {
	var zero T
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = defaultHedgeAttempts
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}

	// A ordem dos defers importa (executam de baixo para cima): primeiro
	// cancel(), que avisa as tentativas perdedoras para pararem, depois
	// wg.Wait(), que espera todas terminarem.
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// O canal tem capacidade para todas as tentativas: nenhuma goroutine fica
	// presa tentando enviar o resultado depois que Hedge parou de ler.
	results := make(chan attemptResult[T], cfg.MaxAttempts)

	launched, inFlight := 0, 0
	timer := time.NewTimer(cfg.Delay)
	defer timer.Stop()

	launch := func() {
		launched++
		inFlight++
		wg.Add(1)
		go func() {
			defer wg.Done()
			value, err := fn(ctx)
			results <- attemptResult[T]{value: value, err: err}
		}()
	}
	// launchHedge dispara uma tentativa extra e rearma (ou desarma) o timer da
	// próxima.
	launchHedge := func() {
		if cfg.OnHedge != nil {
			cfg.OnHedge()
		}
		launch()
		if launched < cfg.MaxAttempts {
			timer.Reset(cfg.Delay)
		} else {
			timer.Stop()
		}
	}

	launch()
	if launched >= cfg.MaxAttempts {
		timer.Stop()
	}

	var errs []error
	for {
		select {
		case <-ctx.Done():
			// Só o ctx do chamador pode terminar aqui: o cancel() local só
			// roda no retorno.
			return zero, joinHedgeErrors(ctx, errs)

		case <-timer.C:
			// Nada respondeu em Delay: dispara outra em paralelo.
			if launched < cfg.MaxAttempts {
				launchHedge()
			}

		case r := <-results:
			inFlight--
			if r.err == nil {
				return r.value, nil
			}
			errs = append(errs, r.err)
			if launched < cfg.MaxAttempts && ctx.Err() == nil {
				// Falha rápida: não espera o Delay.
				launchHedge()
			} else if inFlight == 0 {
				return zero, joinHedgeErrors(ctx, errs)
			}
		}
	}
}

// joinHedgeErrors une os erros das tentativas e, se o contexto terminou,
// garante que o erro de contexto faça parte do resultado (errors.Is funciona).
func joinHedgeErrors(ctx context.Context, errs []error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		errs = append([]error{ctxErr}, errs...)
		// Evita repetir "context canceled" quando uma tentativa já o devolveu.
		for _, err := range errs[1:] {
			if errors.Is(err, ctxErr) {
				errs = errs[1:]
				break
			}
		}
	}
	return errors.Join(errs...)
}
