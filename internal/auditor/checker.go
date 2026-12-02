package auditor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// Valores padrão do Checker.
const (
	defaultPollInterval    = 500 * time.Millisecond
	defaultStableGap       = time.Second
	defaultRecheckAttempts = 2
	defaultRecheckDelay    = 300 * time.Millisecond
)

// Options ajusta o Checker. O valor zero de cada campo usa o padrão; existem
// para os testes não precisarem esperar segundos de verdade.
type Options struct {
	// PollInterval é o intervalo entre coletas enquanto espera a quiescência.
	PollInterval time.Duration
	// StableGap é o tempo mínimo entre as duas coletas quiescentes e idênticas
	// que provam o repouso.
	StableGap time.Duration
	// RecheckAttempts é quantas vezes, no máximo, uma invariante "sempre"
	// violada é relida antes de ser reportada. Negativo desliga a releitura.
	RecheckAttempts int
	// RecheckDelay é a pausa antes de cada releitura.
	RecheckDelay time.Duration
}

func (o Options) withDefaults() Options {
	if o.PollInterval <= 0 {
		o.PollInterval = defaultPollInterval
	}
	if o.StableGap <= 0 {
		o.StableGap = defaultStableGap
	}
	if o.RecheckAttempts == 0 {
		o.RecheckAttempts = defaultRecheckAttempts
	}
	if o.RecheckAttempts < 0 {
		o.RecheckAttempts = 0
	}
	if o.RecheckDelay <= 0 {
		o.RecheckDelay = defaultRecheckDelay
	}
	return o
}

// Checker coleta os dados, espera a quiescência quando pedido e produz o
// relatório. É seguro para uso concorrente.
type Checker struct {
	col  *Collector
	opts Options
	now  func() time.Time
}

// NewChecker cria o Checker sobre um Collector.
func NewChecker(col *Collector, opts Options) *Checker {
	return &Checker{col: col, opts: opts.withDefaults(), now: time.Now}
}

// Collector devolve o coletor usado (para o readiness do serviço).
func (c *Checker) Collector() *Collector { return c.col }

// Check produz o relatório de auditoria.
//
// Com wait > 0 espera o sistema entrar em repouso por até wait; se não entrar,
// avalia só as invariantes "sempre" e marca as de quiescência como violadas
// ("not quiescent within <wait>"). Com wait == 0 não espera: se o sistema
// estiver parado no momento da leitura (confirmado por duas coletas
// consecutivas), avalia tudo; senão avalia só as invariantes "sempre" e omite
// as de quiescência (não foram avaliadas).
//
// Devolve erro se alguma fonte não responder: sem os dados o auditor não
// pode afirmar nada.
func (c *Checker) Check(ctx context.Context, wait time.Duration) (contracts.AuditReport, error) {
	wait = max(wait, 0)

	st, err := c.settle(ctx, wait)
	if err != nil {
		return contracts.AuditReport{}, err
	}

	in := Input{SPI: st.snaps.SPI, PSPs: st.snaps.PSPs, Quiescent: st.quiescent}
	if st.quiescent {
		in.Transfers, in.Payments = st.lists.Transfers, st.lists.Payments
	}
	snaps := st.snaps
	results := Evaluate(in)

	if !st.quiescent {
		snaps, results, err = c.recheck(ctx, snaps, results)
		if err != nil {
			return contracts.AuditReport{}, err
		}
		if wait > 0 {
			results = append(results, notQuiescentResults(wait, st.blockers)...)
		}
	}

	ok := true
	for _, r := range results {
		ok = ok && r.OK
	}
	// Quem pediu para esperar quer a prova de que o sistema está parado.
	if wait > 0 && !st.quiescent {
		ok = false
	}

	return contracts.AuditReport{
		TakenAt:    c.now().UTC(),
		Quiescent:  st.quiescent,
		OK:         ok,
		Invariants: results,
		SPI:        snaps.SPI,
		PSPs:       snaps.PSPs,
	}, nil
}

// settled é o resultado de settle.
type settled struct {
	snaps     Snapshots
	lists     Lists
	quiescent bool
	// blockers explica por que não houve repouso (quando quiescent é false).
	blockers string
}

// settle decide se o sistema está em repouso e, se estiver, já traz as listas
// completas consistentes com os snapshots.
//
// Os snapshots vêm de serviços diferentes em instantes diferentes, então uma
// única leitura quiescente não prova nada (um pagamento pode estar entre dois
// serviços). O repouso só é declarado quando duas leituras quiescentes e
// idênticas estão separadas por StableGap; e, depois de ler as listas
// paginadas, uma leitura final dos snapshots precisa continuar idêntica, para
// que as listas e os snapshots descrevam o mesmo estado.
func (c *Checker) settle(ctx context.Context, wait time.Duration) (settled, error) {
	start := c.now()
	deadline := start.Add(wait)
	// Uma confirmação já iniciada pode passar do prazo, mas não indefinidamente.
	// A folga cobre uma janela de estabilidade inteira mais o atraso dos timers:
	// sob carga um sleep pode acordar vários ms depois, e uma margem de só
	// 2×PollInterval fazia a prova de repouso estourar o prazo à toa.
	hardStop := deadline.Add(2*c.opts.StableGap + 4*c.opts.PollInterval)

	var (
		anchor   Snapshots // primeira leitura quiescente da sequência atual
		anchored bool
		anchorAt time.Time
	)
	for {
		cur, err := c.col.Snapshots(ctx)
		if err != nil {
			return settled{}, err
		}
		last := cur

		switch {
		case !cur.Quiescent():
			anchored = false
		case !anchored || !cur.Stable(anchor):
			anchor, anchorAt, anchored = cur, c.now(), true
		case c.now().Sub(anchorAt) >= c.opts.StableGap:
			lists, err := c.col.Lists(ctx)
			if err != nil {
				return settled{}, err
			}
			post, err := c.col.Snapshots(ctx)
			if err != nil {
				return settled{}, err
			}
			last = post
			if post.Quiescent() && post.Stable(cur) {
				return settled{snaps: post, lists: lists, quiescent: true}, nil
			}
			// O sistema se mexeu enquanto as listas eram lidas: recomeça a
			// prova de repouso a partir da leitura mais recente.
			anchor, anchorAt, anchored = post, c.now(), post.Quiescent()
		}

		now := c.now()
		if now.After(hardStop) || (!anchored && !now.Before(deadline)) {
			return settled{snaps: last, blockers: blockers(last)}, nil
		}
		pause := c.opts.PollInterval
		if anchored {
			pause = min(pause, max(c.opts.StableGap-now.Sub(anchorAt), 0))
		} else {
			pause = min(pause, max(deadline.Sub(now), time.Millisecond))
		}
		if err := sleep(ctx, pause); err != nil {
			return settled{}, err
		}
	}
}

// recheck relê os snapshots quando alguma invariante "sempre" falhou. Essas
// violações são permanentes (dinheiro criado ou perdido não se corrige
// sozinho), então uma que desaparece na releitura era só uma leitura torta de
// um serviço em movimento. Só é reportada a violação que persiste.
func (c *Checker) recheck(ctx context.Context, snaps Snapshots, results []contracts.InvariantResult) (Snapshots, []contracts.InvariantResult, error) {
	for attempt := 0; attempt < c.opts.RecheckAttempts && !allOK(results); attempt++ {
		if err := sleep(ctx, c.opts.RecheckDelay); err != nil {
			return Snapshots{}, nil, err
		}
		next, err := c.col.Snapshots(ctx)
		if err != nil {
			return Snapshots{}, nil, err
		}
		snaps = next
		results = Evaluate(Input{SPI: next.SPI, PSPs: next.PSPs})
	}
	return snaps, results, nil
}

func allOK(results []contracts.InvariantResult) bool {
	for _, r := range results {
		if !r.OK {
			return false
		}
	}
	return true
}

// notQuiescentResults são as invariantes de quiescência de um relatório em que
// o sistema não entrou em repouso no prazo: não puderam ser avaliadas, e um
// juiz não aprova o que não verificou.
func notQuiescentResults(wait time.Duration, why string) []contracts.InvariantResult {
	detail := "not quiescent within " + formatWait(wait)
	if why != "" {
		detail += ": " + why
	}
	out := make([]contracts.InvariantResult, 0, len(QuiescentInvariants))
	for _, name := range QuiescentInvariants {
		out = append(out, contracts.InvariantResult{Name: name, OK: false, Detail: detail})
	}
	return out
}

// blockers diz, em texto, o que impediu o repouso na última leitura: os
// estados intermediários que ela mostra ou, se não há nenhum, o fato de os
// números não terem parado de mudar.
func blockers(last Snapshots) string {
	if states := intermediateStates(last.SPI, sortedPSPs(last.PSPs)); len(states) > 0 {
		return strings.Join(states, "; ")
	}
	return "snapshots kept changing between reads"
}

// formatWait escreve a espera como o usuário a digita: 60s, 1500ms.
func formatWait(d time.Duration) string {
	switch {
	case d%time.Second == 0:
		return fmt.Sprintf("%ds", int64(d/time.Second))
	case d%time.Millisecond == 0:
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return d.String()
}

// sleep espera d ou até o contexto terminar (e então devolve o erro dele).
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
