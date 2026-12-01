package dict

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// Parâmetros padrão do redisGuard.
const (
	// redisCallTimeout é o prazo de cada operação no Redis. Em condições normais
	// elas levam menos de 1 ms; passar disso é sinal de Redis doente.
	redisCallTimeout = 300 * time.Millisecond
	// redisCooldown é por quanto tempo, depois de uma falha, as operações no
	// Redis são puladas sem nem tentar.
	redisCooldown = time.Second
)

// errRedisSkipped indica que a chamada nem foi tentada porque uma falha recente
// colocou o Redis em quarentena.
var errRedisSkipped = errors.New("redis marked unavailable, call skipped")

// redisGuard protege o caminho de consulta de um Redis lento ou fora do ar.
//
// Sem ele, com o Redis travado (partição de rede, processo parado) cada consulta
// pagaria o timeout de até três operações (limite do pagador, limite do PSP e
// cache) antes de cair no Postgres. O guard limita cada operação a um prazo
// curto e, depois de uma falha, pula o Redis por redisCooldown: o serviço opera
// direto no banco e volta a testar o Redis sozinho quando a quarentena acaba.
//
// É seguro para uso concorrente.
type redisGuard struct {
	timeout   time.Duration
	cooldown  time.Duration
	now       func() time.Time
	downUntil atomic.Int64 // instante (UnixNano) até o qual o Redis é pulado
}

func newRedisGuard() *redisGuard {
	return &redisGuard{timeout: redisCallTimeout, cooldown: redisCooldown, now: time.Now}
}

// call executa fn com o prazo do guard. Devolve errRedisSkipped, sem executar
// fn, durante a quarentena. Uma falha de fn inicia a quarentena, exceto quando o
// próprio ctx do chamador terminou (cliente que desistiu não é culpa do Redis).
func (g *redisGuard) call(ctx context.Context, fn func(ctx context.Context) error) error {
	if g.now().UnixNano() < g.downUntil.Load() {
		return errRedisSkipped
	}
	cctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	err := fn(cctx)
	if err != nil && ctx.Err() == nil {
		g.downUntil.Store(g.now().Add(g.cooldown).UnixNano())
	}
	return err
}
