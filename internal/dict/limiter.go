package dict

import (
	"context"

	"github.com/redis/go-redis/v9"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/ratelimit"
)

// limiterPrefix prefixa os baldes no Redis: "dict:ratelimit:psp:<ispb>" e
// "dict:ratelimit:payer:<ispb>:<payer_id>".
const limiterPrefix = "dict:ratelimit"

// Limiter é o token bucket distribuído usado contra varredura de chaves. É o
// subconjunto de *ratelimit.Limiter de que o handler precisa.
type Limiter interface {
	// Take debita cost fichas do balde key, se houver.
	Take(ctx context.Context, key string, cost, burst, ratePerSec float64) (ratelimit.Result, error)
	// Penalize debita cost fichas sem verificar saldo (o balde pode ficar negativo).
	Penalize(ctx context.Context, key string, cost, burst, ratePerSec float64) error
}

// RedisLimiter é o Limiter de produção: o token bucket de pkg/ratelimit, com as
// chamadas protegidas pelo redisGuard.
type RedisLimiter struct {
	inner *ratelimit.Limiter
	guard *redisGuard
}

// NewRedisLimiter cria o limitador sobre client.
func NewRedisLimiter(client redis.UniversalClient, guard *redisGuard) *RedisLimiter {
	if guard == nil {
		guard = newRedisGuard()
	}
	return &RedisLimiter{inner: ratelimit.NewRedisLimiter(client, limiterPrefix), guard: guard}
}

func (l *RedisLimiter) Take(ctx context.Context, key string, cost, burst, ratePerSec float64) (ratelimit.Result, error) {
	var res ratelimit.Result
	err := l.guard.call(ctx, func(ctx context.Context) error {
		var err error
		res, err = l.inner.Take(ctx, key, cost, burst, ratePerSec)
		return err
	})
	return res, err
}

func (l *RedisLimiter) Penalize(ctx context.Context, key string, cost, burst, ratePerSec float64) error {
	return l.guard.call(ctx, func(ctx context.Context) error {
		return l.inner.Penalize(ctx, key, cost, burst, ratePerSec)
	})
}
