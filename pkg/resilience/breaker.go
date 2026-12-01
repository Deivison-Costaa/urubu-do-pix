package resilience

// Circuit breaker (disjuntor).
//
// Quando uma dependência (aqui, o antifraude) está fora do ar ou lenta demais,
// continuar chamando-a piora tudo: cada chamada ocupa uma goroutine, uma
// conexão e o tempo do cliente até estourar o timeout, e ainda sobrecarrega uma
// dependência que tenta se recuperar. O circuit breaker funciona como o
// disjuntor de uma casa: depois de falhas demais, "desarma" e passa a recusar
// as chamadas na hora (ErrCircuitOpen), sem tocar na dependência. Assim o
// chamador pode escolher rápido uma alternativa (no PSP, o fallback do
// antifraude) e a dependência ganha fôlego.
//
// Máquina de estados:
//
//	                 falhas demais
//	  +--------+ ------------------> +------+ <-----------+
//	  | Closed |                     | Open |             |
//	  +--------+ <---------+         +------+             |
//	                       |            |                 |
//	                       |            | OpenTimeout     | uma falha
//	      HalfOpenMaxCalls |            v                 |
//	      sucessos         |       +----------+           |
//	                       +-------| HalfOpen |-----------+
//	                               +----------+
//
//   - Closed (fechado): tudo passa normalmente; os resultados alimentam uma
//     janela deslizante (window.go). O circuito abre quando, na janela, há pelo
//     menos MinRequests chamadas e a fração de falhas chega a FailureRatio, OU
//     quando ocorrem ConsecutiveFailures falhas seguidas. O gatilho por falhas
//     consecutivas é independente da janela e garante que, mesmo com pouco
//     tráfego, o circuito abra depressa quando a dependência cai de vez.
//   - Open (aberto): toda chamada é recusada com ErrCircuitOpen, sem executar
//     a função, até passar OpenTimeout.
//   - HalfOpen (meio-aberto): passado o OpenTimeout o circuito deixa passar uma
//     amostra pequena (HalfOpenMaxCalls chamadas) para testar se a dependência
//     voltou. Se todas dão certo, fecha; se uma falha, reabre e o relógio do
//     OpenTimeout recomeça. Chamadas além da amostra são recusadas.
//
// Detalhes de implementação que importam:
//
//   - A função do usuário roda FORA do mutex; o lock só protege os contadores
//     e é segurado por poucas instruções, então centenas de goroutines
//     concorrentes não se serializam em cima da chamada de rede.
//   - Geração: toda mudança de estado incrementa um contador. Cada chamada
//     guarda a geração em que foi admitida, e um resultado que chega com a
//     geração velha é descartado. Sem isso, uma chamada lenta iniciada quando o
//     circuito estava fechado poderia terminar já no meio-aberto e ser contada
//     como se fosse um teste de recuperação.
//   - A transição Open -> HalfOpen é preguiçosa: acontece na próxima chamada ao
//     breaker (Execute ou State) depois do OpenTimeout, sem goroutine nem timer.
//   - OnStateChange é chamado fora do lock e em ordem (ver deliver).

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// State é o estado do circuit breaker. Os valores numéricos são os publicados
// na métrica circuit_breaker_state (0 fechado, 1 meio-aberto, 2 aberto).
type State int

const (
	StateClosed   State = 0
	StateHalfOpen State = 1
	StateOpen     State = 2
)

// String devolve o nome do estado em inglês, para logs e rótulos.
func (s State) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateHalfOpen:
		return "half-open"
	case StateOpen:
		return "open"
	default:
		return fmt.Sprintf("unknown(%d)", int(s))
	}
}

// ErrCircuitOpen é devolvido por Execute, sem chamar a função, quando o
// circuito está aberto (ou meio-aberto com a amostra de testes já esgotada).
var ErrCircuitOpen = errors.New("circuit breaker is open")

// Valores padrão de BreakerConfig (DefaultBreakerConfig).
const (
	defaultBreakerWindow              = 10 * time.Second
	defaultBreakerBuckets             = 10
	defaultBreakerMinRequests         = 10
	defaultBreakerFailureRatio        = 0.5
	defaultBreakerConsecutiveFailures = 5
	defaultBreakerOpenTimeout         = 5 * time.Second
	defaultBreakerHalfOpenMaxCalls    = 3
)

// BreakerConfig parametriza um CircuitBreaker. Campos zerados recebem o
// padrão indicado, com uma exceção: ConsecutiveFailures zero DESLIGA o gatilho
// (use DefaultBreakerConfig como ponto de partida para ter o padrão 5).
type BreakerConfig struct {
	// Window é a duração da janela deslizante usada para calcular a taxa de
	// falhas (padrão 10s).
	Window time.Duration
	// Buckets é em quantas fatias a janela é dividida (padrão 10). A janela
	// desliza em passos de Window/Buckets.
	Buckets int
	// MinRequests é o mínimo de chamadas na janela para a taxa de falhas ser
	// avaliada (padrão 10). Evita abrir por 1 falha em 1 chamada.
	MinRequests int
	// FailureRatio: o circuito abre se falhas/total >= FailureRatio (padrão 0.5).
	FailureRatio float64
	// ConsecutiveFailures: o circuito abre também após N falhas seguidas,
	// independentemente da janela e de MinRequests. Zero (ou negativo) desliga.
	ConsecutiveFailures int
	// OpenTimeout é quanto tempo o circuito fica aberto antes de passar a
	// meio-aberto (padrão 5s).
	OpenTimeout time.Duration
	// HalfOpenMaxCalls é o tamanho da amostra de testes no meio-aberto (padrão
	// 3): são admitidas no máximo essas chamadas; todas com sucesso fecham o
	// circuito, uma falha o reabre.
	HalfOpenMaxCalls int
	// IsFailure classifica o erro devolvido pela função. O padrão é
	// err != nil && !errors.Is(err, context.Canceled). Erros que NÃO são falha
	// contam como sucesso (a dependência respondeu), exceto context.Canceled:
	// cancelamento por quem chama não diz nada sobre a saúde da dependência,
	// então não conta nem como sucesso nem como falha (e libera a vaga de
	// teste do meio-aberto).
	IsFailure func(error) bool
	// OnStateChange é chamado a cada mudança de estado, de forma síncrona, fora
	// do lock do breaker (pode chamar State()) e em ordem. Não deve bloquear
	// nem entrar em pânico.
	OnStateChange func(name string, from, to State)
	// Now é o relógio; injetável para testes (padrão time.Now).
	Now func() time.Time
}

// DefaultBreakerConfig devolve a configuração com todos os padrões documentados.
func DefaultBreakerConfig() BreakerConfig {
	return BreakerConfig{
		Window:              defaultBreakerWindow,
		Buckets:             defaultBreakerBuckets,
		MinRequests:         defaultBreakerMinRequests,
		FailureRatio:        defaultBreakerFailureRatio,
		ConsecutiveFailures: defaultBreakerConsecutiveFailures,
		OpenTimeout:         defaultBreakerOpenTimeout,
		HalfOpenMaxCalls:    defaultBreakerHalfOpenMaxCalls,
	}
}

// withDefaults preenche os campos zerados (menos ConsecutiveFailures, ver acima).
func (c BreakerConfig) withDefaults() BreakerConfig {
	if c.Window <= 0 {
		c.Window = defaultBreakerWindow
	}
	if c.Buckets <= 0 {
		c.Buckets = defaultBreakerBuckets
	}
	if c.MinRequests <= 0 {
		c.MinRequests = defaultBreakerMinRequests
	}
	if c.FailureRatio <= 0 {
		c.FailureRatio = defaultBreakerFailureRatio
	}
	if c.OpenTimeout <= 0 {
		c.OpenTimeout = defaultBreakerOpenTimeout
	}
	if c.HalfOpenMaxCalls <= 0 {
		c.HalfOpenMaxCalls = defaultBreakerHalfOpenMaxCalls
	}
	if c.IsFailure == nil {
		c.IsFailure = defaultIsFailure
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

func defaultIsFailure(err error) bool {
	return err != nil && !errors.Is(err, context.Canceled)
}

// outcome é como o breaker enxerga o resultado de uma chamada.
type outcome int

const (
	outcomeSuccess outcome = iota
	outcomeFailure
	outcomeIgnored // cancelamento: não diz nada sobre a dependência
)

// stateChange é uma mudança de estado esperando para ser notificada.
type stateChange struct{ from, to State }

// CircuitBreaker protege chamadas a uma dependência. É seguro para uso
// concorrente; crie um por dependência com NewCircuitBreaker.
type CircuitBreaker struct {
	name string
	cfg  BreakerConfig

	mu         sync.Mutex // protege tudo abaixo
	state      State
	generation uint64         // incrementa a cada mudança de estado
	window     *slidingWindow // só usada no estado Closed

	consecutiveFailures int       // falhas seguidas no estado Closed
	openedAt            time.Time // quando entrou em Open
	halfOpenAdmitted    int       // vagas de teste ocupadas ou já usadas com sucesso
	halfOpenSuccesses   int       // testes concluídos com sucesso

	pending    []stateChange // notificações ainda não entregues
	delivering bool          // alguém está esvaziando pending
}

// NewCircuitBreaker cria um breaker fechado. name identifica o breaker nos
// callbacks e nas métricas.
func NewCircuitBreaker(name string, cfg BreakerConfig) *CircuitBreaker {
	cfg = cfg.withDefaults()
	return &CircuitBreaker{
		name:   name,
		cfg:    cfg,
		state:  StateClosed,
		window: newSlidingWindow(cfg.Now(), cfg.Window, cfg.Buckets),
	}
}

// Name devolve o nome dado na criação.
func (b *CircuitBreaker) Name() string { return b.name }

// State devolve o estado atual. Se o circuito está aberto e o OpenTimeout já
// passou, ele passa a meio-aberto agora (a transição é preguiçosa).
func (b *CircuitBreaker) State() State {
	b.mu.Lock()
	b.advance(b.cfg.Now())
	s := b.state
	b.unlockAndNotify()
	return s
}

// Execute roda fn se o circuito permitir e registra o resultado. Se o circuito
// está aberto (ou o meio-aberto está lotado) devolve ErrCircuitOpen sem chamar
// fn. Caso contrário devolve o erro de fn, intacto. Se fn entrar em pânico, a
// chamada conta como falha e o pânico segue seu curso.
func (b *CircuitBreaker) Execute(ctx context.Context, fn func(ctx context.Context) error) error {
	generation, err := b.admit()
	if err != nil {
		return err
	}

	returned := false
	defer func() {
		if !returned { // fn não retornou: pânico (ou runtime.Goexit)
			b.record(generation, outcomeFailure)
		}
	}()

	err = fn(ctx)
	returned = true
	b.record(generation, b.classify(err))
	return err
}

// ExecuteValue é Execute para funções que devolvem um valor. Se o circuito
// recusar a chamada, devolve o valor zero de T e ErrCircuitOpen.
//
// O breaker vem antes do ctx porque métodos Go não aceitam parâmetros de tipo:
// esta função genérica precisa ser livre, e a assinatura é o contrato combinado
// com os serviços.
//
//nolint:revive // context-as-argument: ordem (b, ctx, fn) definida pelo contrato
func ExecuteValue[T any](b *CircuitBreaker, ctx context.Context, fn func(ctx context.Context) (T, error)) (T, error) {
	var value T
	err := b.Execute(ctx, func(ctx context.Context) error {
		var err error
		value, err = fn(ctx)
		return err
	})
	return value, err
}

// classify traduz o erro de fn em sucesso, falha ou "ignorado". É chamado fora
// do lock porque IsFailure é código do usuário.
func (b *CircuitBreaker) classify(err error) outcome {
	switch {
	case err == nil:
		return outcomeSuccess
	case b.cfg.IsFailure(err):
		return outcomeFailure
	case errors.Is(err, context.Canceled):
		return outcomeIgnored
	default:
		return outcomeSuccess // erro "esperado" (ex.: 404): a dependência respondeu
	}
}

// admit decide se uma nova chamada pode executar. Devolve a geração em que a
// chamada foi admitida, usada depois por record.
func (b *CircuitBreaker) admit() (uint64, error) {
	b.mu.Lock()
	b.advance(b.cfg.Now())

	var err error
	switch b.state {
	case StateOpen:
		err = ErrCircuitOpen
	case StateHalfOpen:
		if b.halfOpenAdmitted >= b.cfg.HalfOpenMaxCalls {
			err = ErrCircuitOpen // amostra de testes lotada
		} else {
			b.halfOpenAdmitted++
		}
	}
	generation := b.generation

	b.unlockAndNotify()
	return generation, err
}

// record registra o resultado de uma chamada admitida na geração `generation`.
func (b *CircuitBreaker) record(generation uint64, out outcome) {
	b.mu.Lock()
	// Resultado de uma chamada admitida antes da última mudança de estado:
	// pertence a um "regime" que já acabou e é descartado.
	if generation == b.generation {
		now := b.cfg.Now()
		switch b.state {
		case StateClosed:
			b.recordClosed(now, out)
		case StateHalfOpen:
			b.recordHalfOpen(now, out)
		}
	}
	b.unlockAndNotify()
}

// recordClosed trata um resultado no estado fechado. Requer b.mu.
func (b *CircuitBreaker) recordClosed(now time.Time, out outcome) {
	switch out {
	case outcomeSuccess:
		b.window.record(now, false)
		b.consecutiveFailures = 0
	case outcomeFailure:
		b.window.record(now, true)
		b.consecutiveFailures++
		if b.shouldTrip(now) {
			b.transition(StateOpen, now)
		}
	}
}

// recordHalfOpen trata um resultado de teste no estado meio-aberto. Requer b.mu.
func (b *CircuitBreaker) recordHalfOpen(now time.Time, out outcome) {
	switch out {
	case outcomeSuccess:
		b.halfOpenSuccesses++
		if b.halfOpenSuccesses >= b.cfg.HalfOpenMaxCalls {
			b.transition(StateClosed, now)
		}
	case outcomeFailure:
		b.transition(StateOpen, now)
	case outcomeIgnored:
		b.halfOpenAdmitted-- // o teste não disse nada: devolve a vaga
	}
}

// shouldTrip diz se o circuito fechado deve abrir. Requer b.mu.
func (b *CircuitBreaker) shouldTrip(now time.Time) bool {
	if n := b.cfg.ConsecutiveFailures; n > 0 && b.consecutiveFailures >= n {
		return true
	}
	successes, failures := b.window.totals(now)
	total := successes + failures
	return total >= b.cfg.MinRequests &&
		float64(failures)/float64(total) >= b.cfg.FailureRatio
}

// advance faz a transição preguiçosa Open -> HalfOpen. Requer b.mu.
func (b *CircuitBreaker) advance(now time.Time) {
	if b.state == StateOpen && !now.Before(b.openedAt.Add(b.cfg.OpenTimeout)) {
		b.transition(StateHalfOpen, now)
	}
}

// transition muda de estado, zera os contadores do novo estado e enfileira a
// notificação. Requer b.mu.
func (b *CircuitBreaker) transition(to State, now time.Time) {
	from := b.state
	if from == to {
		return
	}
	b.state = to
	b.generation++

	switch to {
	case StateClosed:
		b.window.reset()
		b.consecutiveFailures = 0
	case StateOpen:
		b.openedAt = now
	case StateHalfOpen:
		b.halfOpenAdmitted = 0
		b.halfOpenSuccesses = 0
	}

	if b.cfg.OnStateChange != nil {
		b.pending = append(b.pending, stateChange{from: from, to: to})
	}
}

// unlockAndNotify solta b.mu e, se houve mudança de estado, entrega as
// notificações. Deve ser chamado com b.mu travado, no lugar de b.mu.Unlock().
func (b *CircuitBreaker) unlockAndNotify() {
	hasPending := len(b.pending) > 0
	b.mu.Unlock()
	if hasPending {
		b.deliver()
	}
}

// deliver entrega as notificações pendentes, uma por vez, fora do lock.
//
// Chamar o callback dentro do lock arriscaria deadlock se ele chamasse o
// breaker (ex.: State()); chamá-lo depois de soltar o lock, sem mais cuidado,
// permitiria que duas goroutines entregassem transições fora de ordem (e o
// gauge circuit_breaker_state ficaria com o valor errado). A solução é uma fila
// com um único "entregador" por vez: quem chega e encontra outro entregando
// apenas deixa a notificação na fila, e o entregador a leva em seguida, na
// mesma ordem em que as transições aconteceram. O teste "não há notificação
// pendente" e a troca de `delivering` para false acontecem na mesma seção
// crítica, então nenhuma notificação fica esquecida.
func (b *CircuitBreaker) deliver() {
	b.mu.Lock()
	if b.delivering {
		b.mu.Unlock()
		return
	}
	b.delivering = true
	for len(b.pending) > 0 {
		change := b.pending[0]
		b.pending = b.pending[1:]
		b.mu.Unlock()
		b.cfg.OnStateChange(b.name, change.from, change.to)
		b.mu.Lock()
	}
	b.delivering = false
	b.mu.Unlock()
}
