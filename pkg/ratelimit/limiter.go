// Package ratelimit implementa um limitador de taxa distribuído do tipo token
// bucket (balde de fichas) sobre o Redis.
//
// O modelo: cada chave (por exemplo, um pagador) tem um balde com capacidade
// `burst` fichas, que começa cheio. O balde é reabastecido continuamente a
// `ratePerSec` fichas por segundo, sem passar da capacidade. Cada operação
// custa `cost` fichas; se o balde tem fichas suficientes, elas são debitadas e
// a operação passa; senão é recusada e quem chamou fica sabendo em quanto
// tempo tentar de novo (RetryAfter).
//
// O token bucket permite rajadas de até `burst` operações de uma vez e,
// a longo prazo, limita a média a `ratePerSec`. É o que se quer para uma API:
// um cliente legítimo pode fazer algumas consultas seguidas, mas um robô que
// varre milhares de chaves esgota o balde e é contido.
//
// No DICT, o custo é variável: uma consulta que acha a chave custa 1 ficha;
// uma que dá 404 custa mais (Penalize), porque varredura de chaves gera
// justamente muitos 404. Assim quem tenta adivinhar chaves esgota o balde muito
// mais depressa do que quem consulta chaves reais.
//
// O estado fica no Redis, então todas as instâncias do serviço compartilham os
// mesmos baldes. A atomicidade e o relógio único vêm de um script Lua (ver
// script.go).
package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Modos do script Lua.
const (
	modeTake     = "take"
	modePenalize = "penalize"
)

// scriptReplyLen é o número de elementos da resposta do script: permitido,
// fichas restantes e espera em microssegundos.
const scriptReplyLen = 3

// takeScript é o script compartilhado. redis.NewScript calcula o SHA1; Run
// usa EVALSHA e, se o Redis ainda não conhece o script (NOSCRIPT, por exemplo
// depois de um restart ou failover), recarrega-o com EVAL automaticamente.
var takeScript = redis.NewScript(bucketScript)

// Limiter é um token bucket distribuído no Redis. É seguro para uso concorrente.
type Limiter struct {
	client redis.UniversalClient
	prefix string
}

// NewRedisLimiter cria um Limiter que guarda os baldes no Redis com chaves
// "<prefix>:<key>". Um prefixo por finalidade evita colisões entre limitadores
// diferentes no mesmo Redis (ex.: "dict:ratelimit").
func NewRedisLimiter(client redis.UniversalClient, prefix string) *Limiter {
	return &Limiter{client: client, prefix: strings.TrimSuffix(prefix, ":")}
}

// Result é o resultado de Take.
type Result struct {
	// Allowed diz se a operação pode prosseguir (as fichas foram debitadas).
	Allowed bool
	// Remaining é quantas fichas sobraram no balde (nunca negativo).
	Remaining float64
	// RetryAfter, quando Allowed é falso, é o tempo até o balde ter fichas
	// suficientes para o custo pedido. Zero quando Allowed é verdadeiro.
	RetryAfter time.Duration
}

// Take tenta debitar `cost` fichas do balde de `key`. O balde tem capacidade
// `burst` e é reposto a `ratePerSec` fichas por segundo.
//
// Se houver fichas, devolve Allowed=true. Se não houver, devolve Allowed=false
// e em RetryAfter o tempo até haver; nada é debitado. Um custo maior que
// `burst` nunca é permitido (o balde jamais acumula tanto), mas RetryAfter é
// calculado do mesmo jeito.
//
// Os parâmetros são enviados a cada chamada; quem chama pode mudar burst e taxa
// a qualquer momento (o saldo é ajustado à nova capacidade na próxima chamada).
// Um erro de Redis é devolvido para quem chama decidir entre fail-open e
// fail-closed.
func (l *Limiter) Take(ctx context.Context, key string, cost, burst, ratePerSec float64) (Result, error) {
	return l.run(ctx, modeTake, key, cost, burst, ratePerSec)
}

// Penalize debita `cost` fichas do balde de `key` sem verificar se há saldo.
// O saldo pode ficar negativo, até o mínimo de -burst; enquanto estiver
// negativo (ou insuficiente), Take recusa, e o RetryAfter inclui a "dívida".
func (l *Limiter) Penalize(ctx context.Context, key string, cost, burst, ratePerSec float64) error {
	_, err := l.run(ctx, modePenalize, key, cost, burst, ratePerSec)
	return err
}

// redisKey monta a chave completa do balde no Redis.
func (l *Limiter) redisKey(key string) string {
	if l.prefix == "" {
		return key
	}
	return l.prefix + ":" + key
}

func (l *Limiter) run(ctx context.Context, mode, key string, cost, burst, ratePerSec float64) (Result, error) {
	if err := validate(cost, burst, ratePerSec); err != nil {
		return Result{}, err
	}

	raw, err := takeScript.Run(ctx, l.client, []string{l.redisKey(key)},
		formatFloat(cost), formatFloat(burst), formatFloat(ratePerSec), mode).Slice()
	if err != nil {
		return Result{}, fmt.Errorf("ratelimit %s %q: %w", mode, key, err)
	}
	res, err := parseResult(raw)
	if err != nil {
		return Result{}, fmt.Errorf("ratelimit %s %q: %w", mode, key, err)
	}
	return res, nil
}

// validate rejeita parâmetros que não têm significado para um token bucket.
func validate(cost, burst, ratePerSec float64) error {
	switch {
	case !isFinite(cost) || cost < 0:
		return fmt.Errorf("ratelimit: invalid cost %v", cost)
	case !isFinite(burst) || burst <= 0:
		return fmt.Errorf("ratelimit: invalid burst %v", burst)
	case !isFinite(ratePerSec) || ratePerSec <= 0:
		return fmt.Errorf("ratelimit: invalid rate %v", ratePerSec)
	}
	return nil
}

func isFinite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// formatFloat escreve o número no formato que o tonumber do Lua entende, sem
// perder precisão.
func formatFloat(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// parseResult converte a resposta do script: {permitido, fichas, espera em µs}.
func parseResult(raw []any) (Result, error) {
	if len(raw) != scriptReplyLen {
		return Result{}, fmt.Errorf("unexpected script reply with %d elements", len(raw))
	}
	allowed, ok := raw[0].(int64)
	if !ok {
		return Result{}, fmt.Errorf("unexpected script reply: allowed is %T", raw[0])
	}
	remaining, err := parseFloatField(raw[1])
	if err != nil {
		return Result{}, fmt.Errorf("parsing remaining tokens: %w", err)
	}
	retryMicros, err := parseFloatField(raw[2])
	if err != nil {
		return Result{}, fmt.Errorf("parsing retry after: %w", err)
	}
	return Result{
		Allowed:    allowed == 1,
		Remaining:  remaining,
		RetryAfter: microsToDuration(retryMicros),
	}, nil
}

func parseFloatField(v any) (float64, error) {
	s, ok := v.(string)
	if !ok {
		return 0, errors.New("not a string")
	}
	return strconv.ParseFloat(s, 64)
}

// microsToDuration converte microssegundos em time.Duration, saturando em vez
// de estourar o int64 quando a espera é astronômica (taxa minúscula).
func microsToDuration(micros float64) time.Duration {
	const maxMicros = float64(math.MaxInt64 / int64(time.Microsecond))
	if micros >= maxMicros {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(micros) * time.Microsecond
}
