package messaging

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

const (
	// maxQueuedRecords é quantos registros uma partição pode ter na fila,
	// esperando o handler, antes de o consumidor pausar a busca dela.
	maxQueuedRecords = 1000
	// commitTimeout limita cada commit de offsets.
	commitTimeout = 10 * time.Second
)

// kafkaOps é o que o consumidor usa do cliente Kafka depois do poll. Existe
// para os testes unitários poderem trocar o cliente por um falso.
type kafkaOps interface {
	CommitRecords(ctx context.Context, rs ...*kgo.Record) error
	PauseFetchPartitions(topicPartitions map[string][]int32) map[string][]int32
	ResumeFetchPartitions(topicPartitions map[string][]int32)
}

type topicPartition struct {
	topic     string
	partition int32
}

// partitionWorker processa, em ordem, os registros de uma partição. Cada
// partição tem o seu: um registro preso em retry bloqueia só a própria
// partição, nunca as outras.
//
// O laço de poll apenas enfileira (enqueue) e nunca espera o handler. Se a
// fila de uma partição crescer demais, a busca dessa partição é pausada no
// cliente Kafka até o worker esvaziá-la, o que mantém a memória limitada sem
// travar as demais partições.
type partitionWorker struct {
	c      *Consumer
	tp     topicPartition
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{} // fechado quando a goroutine termina
	notify chan struct{} // acorda o worker quando entra algo na fila

	// noCommit impede o commit do que foi processado (partição perdida: o
	// commit já não pertence a este membro).
	noCommit atomic.Bool

	mu     sync.Mutex
	queue  [][]*kgo.Record
	queued int
	paused bool
}

func newPartitionWorker(ctx context.Context, c *Consumer, tp topicPartition) *partitionWorker {
	wctx, cancel := context.WithCancel(ctx)
	return &partitionWorker{
		c:      c,
		tp:     tp,
		ctx:    wctx,
		cancel: cancel,
		done:   make(chan struct{}),
		notify: make(chan struct{}, 1),
	}
}

func (w *partitionWorker) partitions() map[string][]int32 {
	return map[string][]int32{w.tp.topic: {w.tp.partition}}
}

// enqueue entrega registros ao worker. Nunca bloqueia.
func (w *partitionWorker) enqueue(recs []*kgo.Record) {
	w.mu.Lock()
	w.queue = append(w.queue, recs)
	w.queued += len(recs)
	if !w.paused && w.queued >= maxQueuedRecords {
		w.paused = true
		w.c.ops.PauseFetchPartitions(w.partitions())
		w.c.log.Debug("partition fetch paused: handler is behind",
			"topic", w.tp.topic, "partition", w.tp.partition, "queued", w.queued)
	}
	w.mu.Unlock()

	select {
	case w.notify <- struct{}{}:
	default:
	}
}

// next devolve tudo o que está na fila, como um único lote, esperando se
// estiver vazia. Devolve false quando o worker foi cancelado.
func (w *partitionWorker) next() ([]*kgo.Record, bool) {
	for {
		if w.ctx.Err() != nil {
			return nil, false
		}
		w.mu.Lock()
		if len(w.queue) > 0 {
			batch := w.queue[0]
			if len(w.queue) > 1 {
				batch = make([]*kgo.Record, 0, w.queued)
				for _, b := range w.queue {
					batch = append(batch, b...)
				}
			}
			w.queue = nil
			w.queued = 0
			w.resumeLocked()
			w.mu.Unlock()
			return batch, true
		}
		w.mu.Unlock()

		select {
		case <-w.notify:
		case <-w.ctx.Done():
			return nil, false
		}
	}
}

// resumeLocked retoma a busca da partição se ela estava pausada. É chamada
// quando o worker esvazia a fila. Exige w.mu.
func (w *partitionWorker) resumeLocked() {
	if w.paused {
		w.paused = false
		w.c.ops.ResumeFetchPartitions(w.partitions())
		w.c.log.Debug("partition fetch resumed", "topic", w.tp.topic, "partition", w.tp.partition)
	}
}

// run é o laço do worker: processa um lote, commita o que foi processado e
// espera o próximo.
func (w *partitionWorker) run() {
	defer close(w.done)
	for {
		batch, ok := w.next()
		if !ok {
			return
		}
		var last *kgo.Record
		for _, rec := range batch {
			if !w.c.processRecord(w.ctx, rec) {
				break // cancelado: este registro não foi processado
			}
			last = rec
		}
		// Só o prefixo processado é commitado; o registro interrompido e os
		// seguintes serão entregues de novo.
		if last != nil {
			w.commit(last)
		}
	}
}

// commit grava o offset logo após rec. Usa um contexto próprio: o do worker
// pode já estar cancelado (revogação, encerramento) e mesmo assim o que foi
// processado precisa ser commitado.
func (w *partitionWorker) commit(rec *kgo.Record) {
	if w.noCommit.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(w.ctx), commitTimeout)
	defer cancel()
	if err := w.c.ops.CommitRecords(ctx, rec); err != nil {
		// Não é fatal: o próximo commit desta partição cobre este offset. No
		// pior caso, após uma queda, as mensagens serão entregues de novo.
		w.c.log.Warn("commit offset failed",
			"topic", w.tp.topic, "partition", w.tp.partition, "offset", rec.Offset, "error", err)
	}
}

// signalStop pede que o worker pare. Com commit=false, o que ele já processou
// não é commitado.
func (w *partitionWorker) signalStop(commit bool) {
	if !commit {
		w.noCommit.Store(true)
	}
	w.cancel()
}

// wait espera a goroutine terminar e garante que a busca da partição não fique
// pausada para um futuro dono (o estado de pausa persiste no cliente).
func (w *partitionWorker) wait() {
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.paused {
		w.paused = false
		w.c.ops.ResumeFetchPartitions(w.partitions())
	}
}
