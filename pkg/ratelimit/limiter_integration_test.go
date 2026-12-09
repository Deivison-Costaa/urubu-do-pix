//go:build integration

package ratelimit

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
)

// Testes de integração contra um Redis real (Testcontainers). Um único
// contêiner serve a todos os testes do pacote; cada teste usa um prefixo único,
// então os baldes não se misturam.
//
//	go test -race -tags integration ./pkg/ratelimit/...

const redisImage = "redis:8.8.3-alpine"

var testClient *redis.Client

func TestMain(m *testing.M) {
	os.Exit(runWithRedis(m))
}

func runWithRedis(m *testing.M) int {
	ctx := context.Background()

	container, err := tcredis.Run(ctx, redisImage)
	if err != nil {
		fmt.Fprintln(os.Stderr, "starting redis container:", err)
		return 1
	}
	defer func() {
		if err := testcontainers.TerminateContainer(container); err != nil {
			fmt.Fprintln(os.Stderr, "terminating redis container:", err)
		}
	}()

	uri, err := container.ConnectionString(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "redis connection string:", err)
		return 1
	}
	opts, err := redis.ParseURL(uri)
	if err != nil {
		fmt.Fprintln(os.Stderr, "parsing redis url:", err)
		return 1
	}
	testClient = redis.NewClient(opts)
	defer testClient.Close()

	return m.Run()
}

// newLimiter devolve um Limiter com prefixo exclusivo do teste.
func newLimiter(t *testing.T) *Limiter {
	t.Helper()
	return NewRedisLimiter(testClient, fmt.Sprintf("it:%s:%d", t.Name(), time.Now().UnixNano()))
}

// mustTake faz Take e falha o teste se houver erro de Redis.
func mustTake(t *testing.T, l *Limiter, key string, cost, burst, rate float64) Result {
	t.Helper()
	res, err := l.Take(context.Background(), key, cost, burst, rate)
	require.NoError(t, err)
	return res
}

func mustPenalize(t *testing.T, l *Limiter, key string, cost, burst, rate float64) {
	t.Helper()
	require.NoError(t, l.Penalize(context.Background(), key, cost, burst, rate))
}

// slowRate é uma taxa tão baixa (1 ficha a cada ~17 min) que a reposição durante
// o teste é desprezível: o balde se comporta como um contador fixo.
const slowRate = 0.001

func TestIntegration_BurstPermitidoDepoisBloqueado(t *testing.T) {
	l := newLimiter(t)
	const burst = 5

	for i := range burst {
		res := mustTake(t, l, "k", 1, burst, slowRate)
		assert.True(t, res.Allowed, "ficha %d de %d", i+1, burst)
		assert.Zero(t, res.RetryAfter)
		assert.InDelta(t, float64(burst-i-1), res.Remaining, 0.01)
	}

	res := mustTake(t, l, "k", 1, burst, slowRate)
	assert.False(t, res.Allowed, "o balde esvaziou")
	assert.InDelta(t, 0, res.Remaining, 0.01)
	assert.Greater(t, res.RetryAfter, time.Duration(0))
}

func TestIntegration_NegadoNaoDebita(t *testing.T) {
	l := newLimiter(t)

	mustTake(t, l, "k", 3, 5, slowRate) // sobram 2
	denied := mustTake(t, l, "k", 4, 5, slowRate)
	assert.False(t, denied.Allowed)
	assert.InDelta(t, 2, denied.Remaining, 0.01)

	// As 2 fichas continuam lá.
	assert.True(t, mustTake(t, l, "k", 2, 5, slowRate).Allowed)
}

func TestIntegration_ReposicaoAoLongoDoTempo(t *testing.T) {
	l := newLimiter(t)
	const burst, rate = 4, 20.0 // 1 ficha a cada 50 ms

	assert.True(t, mustTake(t, l, "k", burst, burst, rate).Allowed)
	assert.False(t, mustTake(t, l, "k", 1, burst, rate).Allowed, "esvaziado")

	time.Sleep(200 * time.Millisecond) // repõe ~4 fichas (folga: basta 3 para o teste)
	res := mustTake(t, l, "k", 3, burst, rate)
	assert.True(t, res.Allowed, "depois de 200 ms o balde já repôs fichas; sobraram %.3f", res.Remaining)
}

func TestIntegration_ReposicaoNaoPassaDaCapacidade(t *testing.T) {
	l := newLimiter(t)
	const burst, rate = 3, 100.0

	mustTake(t, l, "k", 3, burst, rate)
	time.Sleep(150 * time.Millisecond) // reporia 15 fichas se não houvesse teto

	res := mustTake(t, l, "k", 1, burst, rate)
	assert.True(t, res.Allowed)
	assert.LessOrEqual(t, res.Remaining, float64(burst-1), "o saldo nunca passa de burst")
}

func TestIntegration_RetryAfterCoerente(t *testing.T) {
	l := newLimiter(t)
	const burst, rate = 10, 10.0 // 10 fichas/s

	require.True(t, mustTake(t, l, "k", burst, burst, rate).Allowed)

	res := mustTake(t, l, "k", 5, burst, rate)
	require.False(t, res.Allowed)
	// 5 fichas a 10/s = 500 ms, menos o pouco que passou entre as duas chamadas.
	assert.LessOrEqual(t, res.RetryAfter, 500*time.Millisecond)
	assert.Greater(t, res.RetryAfter, 300*time.Millisecond)

	// Esperando o RetryAfter (mais uma folga para o relógio) a operação passa.
	time.Sleep(res.RetryAfter + 30*time.Millisecond)
	assert.True(t, mustTake(t, l, "k", 5, burst, rate).Allowed)
}

func TestIntegration_CustoMaiorQueBurstNuncaPassa(t *testing.T) {
	l := newLimiter(t)
	const burst, rate = 10, 2.0

	res := mustTake(t, l, "k", 11, burst, rate)
	assert.False(t, res.Allowed)
	// (11 - 10 fichas) / 2 por segundo = 500 ms, calculado mesmo sendo impossível.
	assert.InDelta(t, 500*time.Millisecond, res.RetryAfter, float64(50*time.Millisecond))

	// Mesmo depois de esperar, continua negado: o balde nunca acumula 11.
	time.Sleep(100 * time.Millisecond)
	assert.False(t, mustTake(t, l, "k", 11, burst, rate).Allowed)

	// E nada foi debitado: o balde segue cheio para custos possíveis.
	assert.True(t, mustTake(t, l, "k", 10, burst, rate).Allowed)
}

func TestIntegration_Penalize(t *testing.T) {
	t.Run("debita sem verificar", func(t *testing.T) {
		l := newLimiter(t)
		mustPenalize(t, l, "k", 4, 10, slowRate)

		assert.False(t, mustTake(t, l, "k", 7, 10, slowRate).Allowed, "só sobraram 6")
		res := mustTake(t, l, "k", 6, 10, slowRate)
		assert.True(t, res.Allowed)
		assert.InDelta(t, 0, res.Remaining, 0.01)
	})

	t.Run("saldo negativo bloqueia e conta como dívida no RetryAfter", func(t *testing.T) {
		l := newLimiter(t)
		const burst, rate = 10, 1.0

		mustTake(t, l, "k", 10, burst, rate)       // esvazia
		mustPenalize(t, l, "k", 5, burst, rate)    // saldo ~ -5
		res := mustTake(t, l, "k", 1, burst, rate) // precisa chegar a +1: ~6 s
		require.False(t, res.Allowed)
		assert.InDelta(t, 6*time.Second, res.RetryAfter, float64(500*time.Millisecond))
		assert.Zero(t, res.Remaining, "Remaining nunca é negativo")
	})

	t.Run("piso em -burst", func(t *testing.T) {
		l := newLimiter(t)
		const burst, rate = 10, 1.0

		mustPenalize(t, l, "k", 1000, burst, rate) // sem piso seria -990

		res := mustTake(t, l, "k", 1, burst, rate)
		require.False(t, res.Allowed)
		// Saldo -10 até +1 = 11 fichas a 1/s. Sem o piso seriam ~991 s.
		assert.InDelta(t, 11*time.Second, res.RetryAfter, float64(500*time.Millisecond))
	})

	t.Run("repõe a partir do saldo negativo", func(t *testing.T) {
		l := newLimiter(t)
		const burst, rate = 5, 50.0

		mustPenalize(t, l, "k", 10, burst, rate) // saldo -5
		time.Sleep(200 * time.Millisecond)       // +10 fichas -> volta a +5 (teto)

		assert.True(t, mustTake(t, l, "k", 1, burst, rate).Allowed)
	})
}

// TestIntegration_VarreduraDeChavesEhContidaMaisCedo reproduz o uso do DICT:
// cada consulta custa 1 ficha e, se der 404, a penalidade custa mais 20.
func TestIntegration_VarreduraDeChavesEhContidaMaisCedo(t *testing.T) {
	const burst, rate, missPenalty = 100, slowRate, 20

	lookups := func(l *Limiter, key string, found bool) int {
		n := 0
		for n < 1000 {
			if !mustTake(t, l, key, 1, burst, rate).Allowed {
				return n
			}
			n++
			if !found {
				mustPenalize(t, l, key, missPenalty, burst, rate)
			}
		}
		return n
	}

	legit := lookups(newLimiter(t), "payer", true)
	scanner := lookups(newLimiter(t), "payer", false)

	assert.Equal(t, 100, legit, "consultas que acham a chave gastam 1 ficha cada")
	// Cada consulta que erra gasta 21 fichas: 5 passam (1+20 = 21, 5*21 = 105 > 100).
	assert.Equal(t, 5, scanner)
}

func TestIntegration_ChavesEPrefixosSaoIndependentes(t *testing.T) {
	l := newLimiter(t)
	other := NewRedisLimiter(testClient, l.prefix+":other")

	require.True(t, mustTake(t, l, "a", 3, 3, slowRate).Allowed)
	assert.False(t, mustTake(t, l, "a", 1, 3, slowRate).Allowed, "a esvaziou")

	assert.True(t, mustTake(t, l, "b", 1, 3, slowRate).Allowed, "outra chave tem o próprio balde")
	assert.True(t, mustTake(t, other, "a", 1, 3, slowRate).Allowed, "outro prefixo tem o próprio balde")
}

// TestIntegration_ConcorrenciaNaoExcedeOBurst: 50 goroutines disputam o mesmo
// balde; o total permitido tem que ser exatamente o burst, nem uma ficha a mais.
func TestIntegration_ConcorrenciaNaoExcedeOBurst(t *testing.T) {
	l := newLimiter(t)
	const (
		goroutines = 50
		attempts   = 4 // 200 tentativas para 20 fichas
		burst      = 20
	)

	var allowed, denied atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range attempts {
				res, err := l.Take(context.Background(), "shared", 1, burst, slowRate)
				if !assert.NoError(t, err) {
					return
				}
				if res.Allowed {
					allowed.Add(1)
				} else {
					denied.Add(1)
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.EqualValues(t, burst, allowed.Load(), "exatamente o burst passa")
	assert.EqualValues(t, goroutines*attempts-burst, denied.Load())
}

func TestIntegration_ConcorrenciaComPenalidades(t *testing.T) {
	// Penalize concorrente não perde débitos: 20 x 1 ficha tiram 20 do balde de 100.
	l := newLimiter(t)

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, l.Penalize(context.Background(), "k", 1, 100, slowRate))
		}()
	}
	wg.Wait()

	res := mustTake(t, l, "k", 1, 100, slowRate)
	assert.InDelta(t, 79, res.Remaining, 0.1)
}

func TestIntegration_ExpiracaoDaChave(t *testing.T) {
	ctx := context.Background()

	t.Run("expira quando o balde estaria cheio, com margem", func(t *testing.T) {
		l := newLimiter(t)
		mustTake(t, l, "k", 10, 10, 5) // esvazia: 10 fichas a 5/s = 2 s para encher

		ttl, err := testClient.PTTL(ctx, l.redisKey("k")).Result()
		require.NoError(t, err)
		assert.Greater(t, ttl, 2*time.Second, "pelo menos o tempo para encher")
		assert.LessOrEqual(t, ttl, 3*time.Second+100*time.Millisecond, "enchimento + 1 s de margem")
	})

	t.Run("saldo negativo alonga a expiração", func(t *testing.T) {
		l := newLimiter(t)
		mustPenalize(t, l, "k", 1000, 10, 5) // saldo -10: 20 fichas a 5/s = 4 s para encher

		ttl, err := testClient.PTTL(ctx, l.redisKey("k")).Result()
		require.NoError(t, err)
		assert.Greater(t, ttl, 4*time.Second)
		assert.LessOrEqual(t, ttl, 5*time.Second+100*time.Millisecond)
	})

	t.Run("chave expirada equivale a balde cheio", func(t *testing.T) {
		l := newLimiter(t)
		mustTake(t, l, "k", 2, 2, 20) // encheria em 100 ms; TTL ~1,1 s
		time.Sleep(1300 * time.Millisecond)

		exists, err := testClient.Exists(ctx, l.redisKey("k")).Result()
		require.NoError(t, err)
		assert.Zero(t, exists, "a chave foi removida pelo Redis")
		assert.True(t, mustTake(t, l, "k", 2, 2, 20).Allowed)
	})

	t.Run("consulta negada não cria chave", func(t *testing.T) {
		l := newLimiter(t)
		require.False(t, mustTake(t, l, "k", 50, 10, 5).Allowed)

		exists, err := testClient.Exists(ctx, l.redisKey("k")).Result()
		require.NoError(t, err)
		assert.Zero(t, exists)
	})
}

func TestIntegration_UsaORelogioDoRedis(t *testing.T) {
	l := newLimiter(t)
	ctx := context.Background()

	before, err := testClient.Time(ctx).Result()
	require.NoError(t, err)
	mustTake(t, l, "k", 1, 10, 1)
	after, err := testClient.Time(ctx).Result()
	require.NoError(t, err)

	stored, err := testClient.HGet(ctx, l.redisKey("k"), "ts").Result()
	require.NoError(t, err)
	micros, err := strconv.ParseInt(stored, 10, 64)
	require.NoError(t, err)

	assert.GreaterOrEqual(t, micros, before.UnixMicro())
	assert.LessOrEqual(t, micros, after.UnixMicro())
}

func TestIntegration_RecarregaOScriptSeORedisEsqueceu(t *testing.T) {
	l := newLimiter(t)
	ctx := context.Background()
	require.True(t, mustTake(t, l, "k", 1, 5, slowRate).Allowed)

	// Simula restart/failover: o cache de scripts do Redis é esvaziado, então o
	// EVALSHA devolve NOSCRIPT e o cliente tem que recarregar sozinho.
	require.NoError(t, testClient.ScriptFlush(ctx).Err())

	res := mustTake(t, l, "k", 1, 5, slowRate)
	assert.True(t, res.Allowed)
	assert.InDelta(t, 3, res.Remaining, 0.01, "o estado do balde sobreviveu")
}

func TestIntegration_MudarBurstAjustaOSaldo(t *testing.T) {
	l := newLimiter(t)

	mustTake(t, l, "k", 1, 100, slowRate) // ~99 fichas

	// Configuração reduzida: o saldo não pode passar da nova capacidade.
	res := mustTake(t, l, "k", 1, 10, slowRate)
	assert.True(t, res.Allowed)
	assert.InDelta(t, 9, res.Remaining, 0.01)
}
