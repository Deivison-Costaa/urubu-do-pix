package dict

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// ---------------------------------------------------------------- config

func setEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for _, k := range []string{
		"DATABASE_URL", "REDIS_ADDR", "DICT_CACHE_TTL", "DICT_PAYER_BURST", "DICT_PAYER_RATE",
		"DICT_PSP_BURST", "DICT_PSP_RATE", "DICT_MISS_PENALTY",
	} {
		t.Setenv(k, "") // vazio = ausente para platform.Env
	}
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

func TestLoadConfig_Padroes(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": "postgres://x", "REDIS_ADDR": "redis:6379"})
	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, Config{
		DatabaseURL: "postgres://x", RedisAddr: "redis:6379",
		CacheTTL:   5 * time.Minute,
		PayerBurst: 100, PayerRate: 10,
		PSPBurst: 5000, PSPRate: 2000,
		MissPenalty: 20,
	}, cfg)
}

func TestLoadConfig_LeDoAmbiente(t *testing.T) {
	setEnv(t, map[string]string{
		"DATABASE_URL": "postgres://x", "REDIS_ADDR": "localhost:6379",
		"DICT_CACHE_TTL": "30s", "DICT_PAYER_BURST": "7", "DICT_PAYER_RATE": "0.5",
		"DICT_PSP_BURST": "9", "DICT_PSP_RATE": "3", "DICT_MISS_PENALTY": "0",
	})
	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, cfg.CacheTTL)
	assert.Equal(t, 7.0, cfg.PayerBurst)
	assert.Equal(t, 0.5, cfg.PayerRate)
	assert.Equal(t, 9.0, cfg.PSPBurst)
	assert.Equal(t, 3.0, cfg.PSPRate)
	assert.Equal(t, 0.0, cfg.MissPenalty)
}

func TestLoadConfig_Invalida(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://x", "REDIS_ADDR": "redis:6379"}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for bk, bv := range base {
			m[bk] = bv
		}
		m[k] = v
		return m
	}
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"sem banco", map[string]string{"REDIS_ADDR": "redis:6379"}, "DATABASE_URL is required"},
		{"sem redis", map[string]string{"DATABASE_URL": "postgres://x"}, "REDIS_ADDR is required"},
		{"ttl zero", with("DICT_CACHE_TTL", "0s"), "DICT_CACHE_TTL must be positive"},
		{"burst zero", with("DICT_PAYER_BURST", "0"), "DICT_PAYER_BURST must be positive"},
		{"taxa negativa", with("DICT_PSP_RATE", "-1"), "DICT_PSP_RATE must be positive"},
		{"penalidade negativa", with("DICT_MISS_PENALTY", "-5"), "DICT_MISS_PENALTY must not be negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.env)
			_, err := LoadConfig()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// ---------------------------------------------------------------- sampler

func TestSampler_UmEventoPorIntervalo(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := newSampler(10 * time.Second)
	s.now = func() time.Time { return now }

	ok, suppressed := s.allow()
	assert.True(t, ok, "o primeiro sempre passa")
	assert.Zero(t, suppressed)

	for range 5 {
		now = now.Add(time.Second)
		ok, _ := s.allow()
		assert.False(t, ok)
	}

	now = now.Add(10 * time.Second)
	ok, suppressed = s.allow()
	assert.True(t, ok)
	assert.Equal(t, 5, suppressed, "informa quantos foram descartados")

	now = now.Add(time.Second)
	ok, _ = s.allow()
	assert.False(t, ok, "o contador recomeça")
}

// ---------------------------------------------------------------- guard

func TestGuard_QuarentenaDepoisDeFalha(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	g := newRedisGuard()
	g.now = func() time.Time { return now }

	var calls int
	ok := func(context.Context) error { calls++; return nil }
	fail := func(context.Context) error { calls++; return errRedisDown }

	require.NoError(t, g.call(context.Background(), ok))
	require.ErrorIs(t, g.call(context.Background(), fail), errRedisDown)
	assert.Equal(t, 2, calls)

	// Em quarentena: nem tenta.
	require.ErrorIs(t, g.call(context.Background(), ok), errRedisSkipped)
	assert.Equal(t, 2, calls)

	// Passada a quarentena, volta a tentar e, tendo sucesso, segue normal.
	now = now.Add(g.cooldown)
	require.NoError(t, g.call(context.Background(), ok))
	require.NoError(t, g.call(context.Background(), ok))
	assert.Equal(t, 4, calls)
}

func TestGuard_ClienteQueDesisteNaoAbreQuarentena(t *testing.T) {
	g := newRedisGuard()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := g.call(ctx, func(ctx context.Context) error { return ctx.Err() })
	require.ErrorIs(t, err, context.Canceled)
	assert.NoError(t, g.call(context.Background(), func(context.Context) error { return nil }))
}

func TestGuard_AplicaOPrazoPorChamada(t *testing.T) {
	g := newRedisGuard()
	g.timeout = 20 * time.Millisecond

	start := time.Now()
	err := g.call(context.Background(), func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second)
	require.ErrorIs(t, g.call(context.Background(), func(context.Context) error { return nil }), errRedisSkipped)
}

// ---------------------------------------------------------------- adaptadores sobre um Redis inalcançável

// unreachableRedis aponta para uma porta onde ninguém escuta.
func unreachableRedis(t *testing.T) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{
		Addr: "127.0.0.1:1", DialTimeout: 200 * time.Millisecond,
		ReadTimeout: 200 * time.Millisecond, WriteTimeout: 200 * time.Millisecond, MaxRetries: -1,
	})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestAdaptadores_RedisInalcancavelFalhamRapidoEPulamDepois(t *testing.T) {
	client := unreachableRedis(t)
	guard := newRedisGuard()
	cache := NewRedisCache(client, time.Minute, guard)
	limiter := NewRedisLimiter(client, guard)

	_, found, err := cache.Get(context.Background(), "k")
	require.Error(t, err)
	assert.False(t, found)
	require.NotErrorIs(t, err, errRedisSkipped, "a primeira falha é real")

	// Daqui em diante o guard poupa o Redis (cache e limitador compartilham a quarentena).
	start := time.Now()
	_, err = limiter.Take(context.Background(), "k", 1, 10, 1)
	require.ErrorIs(t, err, errRedisSkipped)
	require.ErrorIs(t, limiter.Penalize(context.Background(), "k", 1, 10, 1), errRedisSkipped)
	require.ErrorIs(t, cache.Set(context.Background(), contracts.KeyEntry{Key: "k"}), errRedisSkipped)
	require.ErrorIs(t, cache.Delete(context.Background(), "k"), errRedisSkipped)
	assert.Less(t, time.Since(start), 50*time.Millisecond)
}

// ---------------------------------------------------------------- Run: configuração inválida

func TestRun_FalhaSemConfiguracao(t *testing.T) {
	setEnv(t, nil)
	err := Run(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "load config")
}
