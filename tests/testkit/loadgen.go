package testkit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// LoadConfig configura o gerador de carga. Campos zerados recebem o padrão.
type LoadConfig struct {
	// Rate é o número de pagamentos por segundo (obrigatório).
	Rate float64
	// Duration é o tempo de geração (obrigatório). O total de pagamentos
	// disparados é round(Rate x Duration).
	Duration time.Duration
	// SamePSPFraction é a fração (0..1) de pagamentos cujo recebedor é do mesmo
	// PSP do pagador (transferência interna). O resto cruza PSPs.
	SamePSPFraction float64
	// MinCents e MaxCents delimitam o valor sorteado (uniforme). Padrão: R$ 1 a
	// R$ 50. AmountFunc, se definida, tem precedência.
	MinCents, MaxCents int64
	AmountFunc         func(r *rand.Rand) int64
	// PayerSlugs e PayeeSlugs limitam os PSPs dos pagadores e dos recebedores
	// (padrão: a, b, c). Com PayeeSlugs sem nenhum PSP diferente do pagador, o
	// pagamento vira interno.
	PayerSlugs, PayeeSlugs []string
	// FirstAccount e LastAccount delimitam as contas sorteadas (padrão 1..40).
	// As contas 41..50 ficam livres para os testes determinísticos.
	FirstAccount, LastAccount int
	// RequestTimeout é o prazo de cada POST (padrão 10 s).
	RequestTimeout time.Duration
	// MaxInFlight limita requisições simultâneas; as que passariam do limite
	// são descartadas e contadas em Dropped (padrão 2000).
	MaxInFlight int
	// Seed fixa o sorteio (0 = aleatório).
	Seed uint64
}

func (c LoadConfig) withDefaults() LoadConfig {
	if c.MinCents <= 0 {
		c.MinCents = 100
	}
	if c.MaxCents < c.MinCents {
		c.MaxCents = max(5000, c.MinCents)
	}
	if len(c.PayerSlugs) == 0 {
		c.PayerSlugs = AllSlugs()
	}
	if len(c.PayeeSlugs) == 0 {
		c.PayeeSlugs = AllSlugs()
	}
	if c.FirstAccount <= 0 {
		c.FirstAccount = 1
	}
	if c.LastAccount < c.FirstAccount {
		c.LastAccount = max(40, c.FirstAccount)
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = 10 * time.Second
	}
	if c.MaxInFlight <= 0 {
		c.MaxInFlight = 2000
	}
	return c
}

// CreatedPayment é um pagamento aceito pelo PSP pagador (HTTP 202 ou 200).
type CreatedPayment struct {
	EndToEndID  string
	Payer       string // usuário pagador (cliente-a-001)
	PayeeKey    string
	AmountCents int64
	HTTPStatus  int
	Internal    bool
	// At é o instante em que a resposta chegou.
	At time.Time
}

// LoadResult resume uma execução do gerador.
type LoadResult struct {
	Started, Finished time.Time

	Sent    int // requisições disparadas
	Dropped int // descartadas por MaxInFlight

	Accepted    int // 202 ou 200
	Rejected    int // 422
	RateLimited int // 429
	Errors      int // erro de transporte, 5xx ou outro status

	RejectedByReason map[contracts.RejectReason]int
	StatusCounts     map[int]int // 0 = erro de transporte
	ErrorSamples     []string

	// Payments são os pagamentos aceitos, na ordem de chegada da resposta.
	Payments []CreatedPayment

	// Latencies são as durações da criação (POST) de toda requisição que
	// recebeu resposta HTTP, ordenadas.
	Latencies []time.Duration
}

// Percentile devolve o percentil p (0..1) da latência de criação; 0 sem amostras.
func (r LoadResult) Percentile(p float64) time.Duration {
	n := len(r.Latencies)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(n))) - 1
	idx = min(max(idx, 0), n-1)
	return r.Latencies[idx]
}

// P50 e P99 são atalhos de Percentile.
func (r LoadResult) P50() time.Duration { return r.Percentile(0.50) }
func (r LoadResult) P99() time.Duration { return r.Percentile(0.99) }

// Max devolve a maior latência de criação.
func (r LoadResult) Max() time.Duration {
	if len(r.Latencies) == 0 {
		return 0
	}
	return r.Latencies[len(r.Latencies)-1]
}

// Summary resume o resultado numa linha.
func (r LoadResult) Summary() string {
	var reasons []string
	for k, v := range r.RejectedByReason {
		reasons = append(reasons, fmt.Sprintf("%s=%d", k, v))
	}
	sort.Strings(reasons)
	return fmt.Sprintf("sent=%d accepted=%d rejected=%d (%s) rate_limited=%d errors=%d dropped=%d create_latency p50=%s p99=%s max=%s",
		r.Sent, r.Accepted, r.Rejected, strings.Join(reasons, ","), r.RateLimited, r.Errors, r.Dropped,
		r.P50().Round(time.Millisecond), r.P99().Round(time.Millisecond), r.Max().Round(time.Millisecond))
}

// LoadGenerator dispara pagamentos a uma taxa constante (aberta: não espera as
// respostas para disparar os seguintes).
type LoadGenerator struct {
	env *Env
	cfg LoadConfig
}

// NewLoadGenerator cria o gerador.
func NewLoadGenerator(env *Env, cfg LoadConfig) *LoadGenerator {
	return &LoadGenerator{env: env, cfg: cfg.withDefaults()}
}

// Config devolve a configuração efetiva (com os padrões aplicados).
func (g *LoadGenerator) Config() LoadConfig { return g.cfg }

// pickedPayment é a escolha de um pagamento, feita só pela goroutine do agendador.
type pickedPayment struct {
	payer    string
	payeeKey string
	amount   int64
	idemKey  string
}

// pickPayment sorteia pagador, recebedor e valor.
func (g *LoadGenerator) pickPayment(r *rand.Rand) pickedPayment {
	cfg := g.cfg
	paySlug := cfg.PayerSlugs[r.IntN(len(cfg.PayerSlugs))]
	n := cfg.LastAccount - cfg.FirstAccount + 1
	payerIdx := cfg.FirstAccount + r.IntN(n)

	var peeSlug string
	if r.Float64() < cfg.SamePSPFraction {
		peeSlug = paySlug
	} else {
		var others []string
		for _, s := range cfg.PayeeSlugs {
			if s != paySlug {
				others = append(others, s)
			}
		}
		if len(others) == 0 {
			peeSlug = paySlug
		} else {
			peeSlug = others[r.IntN(len(others))]
		}
	}
	peeIdx := cfg.FirstAccount + r.IntN(n)
	if peeSlug == paySlug && peeIdx == payerIdx && n > 1 {
		peeIdx = cfg.FirstAccount + (peeIdx-cfg.FirstAccount+1+r.IntN(n-1))%n
	}

	var amount int64
	if cfg.AmountFunc != nil {
		amount = cfg.AmountFunc(r)
	} else {
		amount = cfg.MinCents + r.Int64N(cfg.MaxCents-cfg.MinCents+1)
	}
	return pickedPayment{
		payer:    User(paySlug, payerIdx),
		payeeKey: PixKeyOf(User(peeSlug, peeIdx)),
		amount:   amount,
		idemKey:  NewIdempotencyKey(),
	}
}

// Users lista todos os usuários que podem ser pagadores nesta configuração.
func (g *LoadGenerator) Users() []string {
	var users []string
	for _, s := range g.cfg.PayerSlugs {
		for i := g.cfg.FirstAccount; i <= g.cfg.LastAccount; i++ {
			users = append(users, User(s, i))
		}
	}
	return users
}

// LoadRun é uma execução em andamento do gerador.
type LoadRun struct {
	gen    *LoadGenerator
	client *Client
	parent context.Context
	cancel context.CancelFunc
	done   chan struct{}

	wg sync.WaitGroup

	mu       sync.Mutex
	res      LoadResult
	lats     []time.Duration
	inFlight int
}

// Start aquece os tokens dos pagadores e começa a disparar em segundo plano. A
// geração para quando a duração acaba, Stop é chamado ou ctx termina. As
// requisições já disparadas respeitam ctx (e não Stop).
func (g *LoadGenerator) Start(ctx context.Context) (*LoadRun, error) {
	cfg := g.cfg
	if cfg.Rate <= 0 || cfg.Duration <= 0 {
		return nil, errors.New("load generator needs Rate > 0 and Duration > 0")
	}
	for _, s := range append(append([]string{}, cfg.PayerSlugs...), cfg.PayeeSlugs...) {
		if _, ok := ISPBOfSlug(s); !ok {
			return nil, fmt.Errorf("unknown psp slug %q", s)
		}
	}
	if err := g.env.WarmTokens(ctx, g.Users(), 8); err != nil {
		return nil, fmt.Errorf("warm up tokens: %w", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	r := &LoadRun{
		gen:    g,
		client: g.env.Gateway(),
		parent: ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	r.res.Started = time.Now()
	r.res.RejectedByReason = make(map[contracts.RejectReason]int)
	r.res.StatusCounts = make(map[int]int)

	go r.schedule(runCtx)
	return r, nil
}

// Run é Start seguido de Wait.
func (g *LoadGenerator) Run(ctx context.Context) (LoadResult, error) {
	run, err := g.Start(ctx)
	if err != nil {
		return LoadResult{}, err
	}
	return run.Wait(), nil
}

// schedule dispara os pagamentos nos instantes start + i/Rate. Se o timer
// atrasar (Windows tem resolução grossa), recupera disparando os atrasados.
func (r *LoadRun) schedule(ctx context.Context) {
	defer close(r.done)
	cfg := r.gen.cfg
	var rng *rand.Rand
	if cfg.Seed != 0 {
		rng = rand.New(rand.NewPCG(cfg.Seed, cfg.Seed^0x9e3779b97f4a7c15))
	} else {
		rng = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	}

	total := int(math.Round(cfg.Rate * cfg.Duration.Seconds()))
	interval := time.Duration(float64(time.Second) / cfg.Rate)
	tick := time.NewTicker(max(min(interval, 10*time.Millisecond), time.Millisecond))
	defer tick.Stop()

	start := time.Now()
	launched := 0
loop:
	for launched < total {
		select {
		case <-ctx.Done():
			break loop
		case <-tick.C:
		}
		due := min(int(time.Since(start)/interval)+1, total)
		for ; launched < due; launched++ {
			r.launch(r.gen.pickPayment(rng))
		}
	}
	r.wg.Wait()
	r.mu.Lock()
	r.res.Finished = time.Now()
	r.mu.Unlock()
}

func (r *LoadRun) launch(p pickedPayment) {
	r.mu.Lock()
	r.res.Sent++
	if r.inFlight >= r.gen.cfg.MaxInFlight {
		r.res.Dropped++
		r.mu.Unlock()
		return
	}
	r.inFlight++
	r.mu.Unlock()

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		ctx, cancel := context.WithTimeout(r.parent, r.gen.cfg.RequestTimeout)
		defer cancel()
		t0 := time.Now()
		pr, err := r.client.PayRaw(ctx, p.payer, p.payeeKey, p.amount, p.idemKey)
		lat := time.Since(t0)
		r.record(p, pr, err, lat)
	}()
}

func (r *LoadRun) record(p pickedPayment, pr PayResponse, err error, lat time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inFlight--
	if err != nil {
		r.res.Errors++
		r.res.StatusCounts[0]++
		r.sampleError("transport error: " + err.Error())
		return
	}
	r.lats = append(r.lats, lat)
	r.res.StatusCounts[pr.Status]++
	switch {
	case pr.Status == http.StatusAccepted || pr.Status == http.StatusOK:
		r.res.Accepted++
		if pr.View.EndToEndID != "" {
			r.res.Payments = append(r.res.Payments, CreatedPayment{
				EndToEndID:  pr.View.EndToEndID,
				Payer:       p.payer,
				PayeeKey:    p.payeeKey,
				AmountCents: p.amount,
				HTTPStatus:  pr.Status,
				Internal:    pr.View.Internal,
				At:          time.Now(),
			})
		}
	case pr.Status == http.StatusUnprocessableEntity:
		r.res.Rejected++
		r.res.RejectedByReason[pr.View.Reason]++
	case pr.Status == http.StatusTooManyRequests:
		r.res.RateLimited++
	default:
		r.res.Errors++
		r.sampleError(fmt.Sprintf("status %d: %s", pr.Status, pr.snippet()))
	}
}

func (r *LoadRun) sampleError(s string) {
	if len(r.res.ErrorSamples) < 10 {
		r.res.ErrorSamples = append(r.res.ErrorSamples, s)
	}
}

// Snapshot devolve uma cópia do resultado parcial (seguro durante a execução).
func (r *LoadRun) Snapshot() LoadResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.res
	out.Payments = append([]CreatedPayment(nil), r.res.Payments...)
	out.ErrorSamples = append([]string(nil), r.res.ErrorSamples...)
	out.RejectedByReason = make(map[contracts.RejectReason]int, len(r.res.RejectedByReason))
	for k, v := range r.res.RejectedByReason {
		out.RejectedByReason[k] = v
	}
	out.StatusCounts = make(map[int]int, len(r.res.StatusCounts))
	for k, v := range r.res.StatusCounts {
		out.StatusCounts[k] = v
	}
	out.Latencies = append([]time.Duration(nil), r.lats...)
	sort.Slice(out.Latencies, func(i, j int) bool { return out.Latencies[i] < out.Latencies[j] })
	return out
}

// Stop interrompe a geração; as requisições em andamento terminam normalmente.
func (r *LoadRun) Stop() { r.cancel() }

// Done é fechado quando a geração acabou e todas as respostas chegaram.
func (r *LoadRun) Done() <-chan struct{} { return r.done }

// Wait espera o fim da execução e devolve o resultado final.
func (r *LoadRun) Wait() LoadResult {
	<-r.done
	r.cancel()
	return r.Snapshot()
}
