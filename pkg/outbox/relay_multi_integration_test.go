//go:build integration

package outbox

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
)

// pubEvent é uma publicação observada: quando, por qual produtor e qual
// mensagem (seq = ordem de enfileiramento, que coincide com a ordem do id).
type pubEvent struct {
	at       time.Time
	producer string
	seq      int
	key      string
}

// sharedLog é o "broker" comum a todos os produtores fake, protegido por mutex.
type sharedLog struct {
	mu     sync.Mutex
	events []pubEvent
}

func (l *sharedLog) add(ev ...pubEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, ev...)
}

func (l *sharedLog) snapshot() []pubEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]pubEvent(nil), l.events...)
}

// logProducer é um produtor independente por relay que grava no log comum.
// Se failAfter > 0, a partir da chamada failAfter publica só a primeira metade
// do lote e devolve erro (falha no meio do lote), para sempre.
type logProducer struct {
	name      string
	log       *sharedLog
	failAfter int

	mu    sync.Mutex
	calls int
	count int
}

func (p *logProducer) ProduceSync(_ context.Context, recs ...messaging.Record) error {
	p.mu.Lock()
	p.calls++
	fail := p.failAfter > 0 && p.calls >= p.failAfter
	p.mu.Unlock()

	// Uma pequena demora dá chance real de os outros relays disputarem o lock.
	time.Sleep(time.Millisecond)
	if fail {
		recs = recs[:len(recs)/2]
	}
	evs := make([]pubEvent, len(recs))
	now := time.Now()
	for i, r := range recs {
		seq, _ := strconv.Atoi(string(r.Value))
		evs[i] = pubEvent{at: now, producer: p.name, seq: seq, key: r.Key}
	}
	p.log.add(evs...)
	p.mu.Lock()
	p.count += len(evs)
	p.mu.Unlock()
	if fail {
		return errors.New("broker caiu no meio do lote")
	}
	return nil
}

func (p *logProducer) published() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.count
}

// enqueueSeq enfileira as mensagens [from,to) uma transação por vez (ids em
// ordem de seq), com 50 chaves, em lotes de perTx por transação.
func enqueueSeq(ctx context.Context, pool *pgxpool.Pool, from, to, perTx int, pause time.Duration) error {
	for start := from; start < to; start += perTx {
		end := min(start+perTx, to)
		err := db.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
			for i := start; i < end; i++ {
				if err := Enqueue(ctx, tx, messaging.Record{
					Topic: "t", Key: fmt.Sprintf("E%02d", i%50), Value: []byte(strconv.Itoa(i)),
				}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		time.Sleep(pause)
	}
	return nil
}

func TestMultipleRelaysPreserveGlobalOrder(t *testing.T) {
	pool := newPool(t)
	const total = 5000

	log := &sharedLog{}
	reg := prometheus.NewRegistry() // compartilhado: os três relays reaproveitam os coletores
	prods := []*logProducer{{name: "a", log: log}, {name: "b", log: log}, {name: "c", log: log}}
	for _, p := range prods {
		startRelay(t, pool, p, RelayConfig{
			Service: "svc", BatchSize: 40, PollInterval: 2 * time.Millisecond, Registerer: reg,
		})
	}

	// Enfileira enquanto os relays rodam.
	require.NoError(t, enqueueSeq(ctxT(t), pool, 0, total, 25, 2*time.Millisecond))

	require.Eventually(t, func() bool { return len(log.snapshot()) >= total }, 90*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool { return published(t, pool) == total }, 30*time.Second, 50*time.Millisecond)

	evs := log.snapshot()
	require.Len(t, evs, total, "sem duplicatas quando nada falha")
	for i := 1; i < len(evs); i++ {
		if evs[i].seq <= evs[i-1].seq {
			t.Fatalf("inversão na posição %d: seq %d (%s) depois de %d (%s)",
				i, evs[i].seq, evs[i].producer, evs[i-1].seq, evs[i-1].producer)
		}
	}

	active := 0
	for _, p := range prods {
		if p.published() > 0 {
			active++
		}
		t.Logf("relay %s publicou %d mensagens", p.name, p.published())
	}
	assert.Greater(t, active, 1, "o lock deve alternar entre as réplicas")

	// Métricas: lotes somam o total publicado; houve disputa pelo lock.
	batches := testutil.ToFloat64(newRelayMetrics(reg, "svc", nil).batches)
	contended := testutil.ToFloat64(newRelayMetrics(reg, "svc", nil).contended)
	t.Logf("lotes=%v disputas=%v", batches, contended)
	assert.Positive(t, batches)
	assert.Positive(t, contended, "com três relays alguma tentativa tem de encontrar o lock ocupado")
}

func TestRelayFailingMidBatchDoesNotBlockOthers(t *testing.T) {
	pool := newPool(t)
	const total = 1500

	log := &sharedLog{}
	// "ruim" falha (parcialmente) a partir do 2o lote; "bom1"/"bom2" seguem normais.
	bad := &logProducer{name: "ruim", log: log, failAfter: 2}
	good1 := &logProducer{name: "bom1", log: log}
	good2 := &logProducer{name: "bom2", log: log}
	for _, p := range []*logProducer{bad, good1, good2} {
		startRelay(t, pool, p, RelayConfig{BatchSize: 30, PollInterval: 2 * time.Millisecond})
	}

	require.NoError(t, enqueueSeq(ctxT(t), pool, 0, total, 25, time.Millisecond))
	require.Eventually(t, func() bool { return published(t, pool) == total }, 60*time.Second, 50*time.Millisecond)

	evs := log.snapshot()
	// Nenhuma perda; duplicatas são aceitáveis (metade do lote que falhou).
	seen := make(map[int]bool, total)
	last := -1
	for _, ev := range evs {
		if !seen[ev.seq] {
			// A primeira vez de cada mensagem tem de respeitar a ordem do id.
			if ev.seq < last {
				t.Fatalf("primeira publicação fora de ordem: %d depois de %d", ev.seq, last)
			}
			last = ev.seq
			seen[ev.seq] = true
		}
	}
	assert.Len(t, seen, total, "nenhuma mensagem perdida")
	assert.GreaterOrEqual(t, len(evs), total)
	assert.Positive(t, good1.published()+good2.published(), "outro relay assumiu")
	t.Logf("publicações=%d (duplicatas=%d), ruim=%d, bom1=%d, bom2=%d",
		len(evs), len(evs)-total, bad.published(), good1.published(), good2.published())
}
