package ratelimit

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Testes que não precisam de Redis: validação de parâmetros, montagem de chaves
// e conversão da resposta do script. O comportamento do balde é testado contra
// um Redis de verdade em limiter_integration_test.go (build tag integration).

// unreachableClient aponta para uma porta onde nada escuta, sem tentativas extras.
func unreachableClient() *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:         "127.0.0.1:1",
		MaxRetries:   -1,
		DialTimeout:  200 * time.Millisecond,
		ReadTimeout:  200 * time.Millisecond,
		WriteTimeout: 200 * time.Millisecond,
	})
}

func TestValidate(t *testing.T) {
	nan, inf := math.NaN(), math.Inf(1)
	tests := []struct {
		name              string
		cost, burst, rate float64
		wantErr           string
	}{
		{"válido", 1, 100, 10, ""},
		{"custo zero é válido", 0, 100, 10, ""},
		{"custo maior que burst é válido", 200, 100, 10, ""},
		{"custo negativo", -1, 100, 10, "invalid cost"},
		{"custo NaN", nan, 100, 10, "invalid cost"},
		{"custo infinito", inf, 100, 10, "invalid cost"},
		{"burst zero", 1, 0, 10, "invalid burst"},
		{"burst negativo", 1, -5, 10, "invalid burst"},
		{"burst NaN", 1, nan, 10, "invalid burst"},
		{"taxa zero", 1, 100, 0, "invalid rate"},
		{"taxa negativa", 1, 100, -1, "invalid rate"},
		{"taxa infinita", 1, 100, inf, "invalid rate"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validate(tc.cost, tc.burst, tc.rate)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestTakeEPenalize_RejeitamParametrosInvalidosSemTocarNoRedis(t *testing.T) {
	// O cliente aponta para o nada: se a validação não vier antes, o erro seria
	// de conexão, não de parâmetro.
	l := NewRedisLimiter(unreachableClient(), "test")

	_, err := l.Take(context.Background(), "k", 1, 0, 10)
	assert.ErrorContains(t, err, "invalid burst")

	err = l.Penalize(context.Background(), "k", -3, 10, 10)
	assert.ErrorContains(t, err, "invalid cost")
}

func TestTake_RedisForaDoArDevolveErro(t *testing.T) {
	l := NewRedisLimiter(unreachableClient(), "test")

	res, err := l.Take(context.Background(), "k", 1, 10, 1)

	require.Error(t, err, "o chamador decide entre fail-open e fail-closed")
	assert.False(t, res.Allowed)
	assert.ErrorContains(t, err, `ratelimit take "k"`)

	err = l.Penalize(context.Background(), "k", 1, 10, 1)
	assert.ErrorContains(t, err, `ratelimit penalize "k"`)
}

func TestRedisKey(t *testing.T) {
	tests := []struct {
		prefix, key, want string
	}{
		{"dict:ratelimit", "payer:00000001:cliente-a-001", "dict:ratelimit:payer:00000001:cliente-a-001"},
		{"dict:ratelimit:", "k", "dict:ratelimit:k"}, // dois-pontos final não duplica
		{"", "k", "k"},
	}
	for _, tc := range tests {
		l := NewRedisLimiter(nil, tc.prefix)
		assert.Equal(t, tc.want, l.redisKey(tc.key))
	}
}

func TestParseResult(t *testing.T) {
	t.Run("permitido", func(t *testing.T) {
		res, err := parseResult([]any{int64(1), "4.5", "0"})
		require.NoError(t, err)
		assert.Equal(t, Result{Allowed: true, Remaining: 4.5}, res)
	})
	t.Run("negado com espera", func(t *testing.T) {
		res, err := parseResult([]any{int64(0), "0.25", "1500000"})
		require.NoError(t, err)
		assert.Equal(t, Result{Allowed: false, Remaining: 0.25, RetryAfter: 1500 * time.Millisecond}, res)
	})
	t.Run("formato científico do Lua", func(t *testing.T) {
		res, err := parseResult([]any{int64(1), "1.0000000000000001e-05", "0"})
		require.NoError(t, err)
		assert.InDelta(t, 1e-5, res.Remaining, 1e-12)
	})
	t.Run("respostas malformadas", func(t *testing.T) {
		for name, raw := range map[string][]any{
			"tamanho errado":    {int64(1)},
			"permitido não int": {"1", "0", "0"},
			"fichas não string": {int64(1), int64(3), "0"},
			"fichas ilegíveis":  {int64(1), "abc", "0"},
			"espera ilegível":   {int64(1), "0", "abc"},
			"espera não string": {int64(1), "0", int64(5)},
		} {
			_, err := parseResult(raw)
			assert.Error(t, err, name)
		}
	})
}

func TestMicrosToDuration(t *testing.T) {
	assert.Equal(t, time.Duration(0), microsToDuration(0))
	assert.Equal(t, 2*time.Second, microsToDuration(2_000_000))
	assert.Equal(t, time.Duration(math.MaxInt64), microsToDuration(1e30), "satura em vez de estourar")
	assert.Equal(t, time.Duration(math.MaxInt64), microsToDuration(math.MaxFloat64))
}

func TestFormatFloat(t *testing.T) {
	assert.Equal(t, "100", formatFloat(100))
	assert.Equal(t, "0.1", formatFloat(0.1))
	assert.Equal(t, "1e-05", formatFloat(1e-5))
}
