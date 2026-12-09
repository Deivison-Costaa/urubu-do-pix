// Package resilience reúne os três padrões de resiliência do Urubu do Pix,
// implementados do zero (sem bibliotecas de circuit breaker):
//
//   - Retry: repete uma operação que falhou, esperando mais a cada tentativa
//     (backoff exponencial) e sorteando o tempo de espera (full jitter) para que
//     clientes diferentes não tentem de novo todos no mesmo instante.
//   - CircuitBreaker: para de chamar uma dependência que está falhando, para
//     não gastar recursos (threads, conexões, tempo do cliente) com chamadas
//     que provavelmente vão falhar, e dá tempo para a dependência se recuperar.
//   - Hedge: dispara uma tentativa extra quando a primeira demora demais e
//     usa a resposta que chegar primeiro, cortando a latência de cauda.
//
// Os padrões são independentes e se compõem. No PSP, a chamada ao antifraude é
// protegida assim (o breaker por fora, o hedging por dentro):
//
//	err := breaker.Execute(ctx, func(ctx context.Context) error {
//		score, err = resilience.Hedge(ctx, hedgeCfg, callAntifraude)
//		return err
//	})
//
// Cada chamada ao breaker conta como UMA unidade, não importa quantas tentativas
// o Hedge fez lá dentro. Hedge só serve para operações idempotentes, porque a
// mesma requisição pode chegar duas vezes ao servidor.
package resilience
