package messaging

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
)

func eventually(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	require.Eventually(t, cond, 10*time.Second, 5*time.Millisecond, msg)
}

func records(topic string, partition int32, from, to int64) []*kgo.Record {
	var recs []*kgo.Record
	for off := from; off <= to; off++ {
		recs = append(recs, testRecord(topic, partition, off, "k"))
	}
	return recs
}

func TestWorkersKeepOrderPerPartition(t *testing.T) {
	var mu sync.Mutex
	seen := map[int32][]int64{}
	c, ops, _ := testConsumer(t, func(_ context.Context, m Message) error {
		mu.Lock()
		defer mu.Unlock()
		seen[m.Partition] = append(seen[m.Partition], m.Offset)
		return nil
	})

	const parts, perPart = 4, 200
	// Lotes pequenos e intercalados entre as partições, como num poll real.
	for off := int64(0); off < perPart; off += 10 {
		for p := int32(0); p < parts; p++ {
			c.dispatch(context.Background(), topicPartition{"orders", p}, records("orders", p, off, off+9))
		}
	}

	for p := int32(0); p < parts; p++ {
		eventually(t, func() bool { return ops.lastCommit("orders", p) == perPart-1 }, "partição deve ser toda commitada")
	}
	mu.Lock()
	defer mu.Unlock()
	for p := int32(0); p < parts; p++ {
		require.Len(t, seen[p], perPart)
		for i, off := range seen[p] {
			require.EqualValues(t, i, off, "partição %d fora de ordem", p)
		}
	}
	ops.mu.Lock()
	defer ops.mu.Unlock()
	for tp, offs := range ops.commits {
		for i := 1; i < len(offs); i++ {
			require.Greater(t, offs[i], offs[i-1], "commits de %v nunca podem voltar atrás", tp)
		}
	}
}

func TestStuckPartitionDoesNotBlockOthers(t *testing.T) {
	release := make(chan struct{})
	var stuckAttempts atomic.Int32
	var mu sync.Mutex
	var stuckOrder []int64
	c, ops, _ := testConsumer(t, func(_ context.Context, m Message) error {
		if m.Partition != 0 {
			return nil
		}
		select {
		case <-release:
			mu.Lock()
			stuckOrder = append(stuckOrder, m.Offset)
			mu.Unlock()
			return nil
		default:
			stuckAttempts.Add(1)
			return errors.New("transient failure on partition 0")
		}
	})

	c.dispatch(context.Background(), topicPartition{"orders", 0}, records("orders", 0, 0, 2))
	c.dispatch(context.Background(), topicPartition{"orders", 1}, records("orders", 1, 0, 49))

	eventually(t, func() bool { return ops.lastCommit("orders", 1) == 49 }, "partição 1 anda enquanto a 0 está presa")
	eventually(t, func() bool { return stuckAttempts.Load() >= 3 }, "partição 0 está em retry")
	require.EqualValues(t, -1, ops.lastCommit("orders", 0), "nada foi processado na partição 0")

	// Mais mensagens na partição 1 continuam fluindo com a 0 ainda presa.
	c.dispatch(context.Background(), topicPartition{"orders", 1}, records("orders", 1, 50, 99))
	eventually(t, func() bool { return ops.lastCommit("orders", 1) == 99 }, "partição 1 segue andando")
	require.EqualValues(t, -1, ops.lastCommit("orders", 0))

	close(release)
	eventually(t, func() bool { return ops.lastCommit("orders", 0) == 2 }, "partição 0 termina quando destrava")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []int64{0, 1, 2}, stuckOrder, "o registro preso bloqueia os seguintes da mesma partição")
}

// blockAt devolve um handler que processa normalmente, mas fica preso em erro
// transitório no offset dado (na partição 0). processed conta os sucessos.
func blockAt(offset int64, processed *atomic.Int32, blocked *atomic.Int32) Handler {
	return func(_ context.Context, m Message) error {
		if m.Offset == offset {
			blocked.Add(1)
			return errors.New("transient")
		}
		processed.Add(1)
		return nil
	}
}

func TestRevokeCommitsOnlyProcessedPrefix(t *testing.T) {
	var processed, blocked atomic.Int32
	c, ops, dlq := testConsumer(t, blockAt(3, &processed, &blocked))

	c.dispatch(context.Background(), topicPartition{"orders", 0}, records("orders", 0, 0, 5))
	eventually(t, func() bool { return blocked.Load() > 0 }, "worker chegou ao registro 3")
	require.EqualValues(t, 3, processed.Load())

	c.onPartitionsRevoked(context.Background(), nil, map[string][]int32{"orders": {0}})

	require.EqualValues(t, 2, ops.lastCommit("orders", 0), "só 0..2 foram processados; o 3 e os seguintes seguem pendentes")
	require.Equal(t, []int64{2}, ops.commits[topicPartition{"orders", 0}])
	require.EqualValues(t, 3, processed.Load(), "nada depois do registro preso foi processado")
	require.Empty(t, dlq.published())
	c.mu.Lock()
	require.Empty(t, c.workers, "worker removido")
	c.mu.Unlock()
}

func TestLostPartitionDoesNotCommit(t *testing.T) {
	var processed, blocked atomic.Int32
	c, ops, _ := testConsumer(t, blockAt(3, &processed, &blocked))

	c.dispatch(context.Background(), topicPartition{"orders", 0}, records("orders", 0, 0, 5))
	eventually(t, func() bool { return blocked.Load() > 0 }, "worker chegou ao registro 3")

	c.onPartitionsLost(context.Background(), nil, map[string][]int32{"orders": {0}})

	require.EqualValues(t, -1, ops.lastCommit("orders", 0), "partição perdida: o commit não pertence mais a este membro")
}

func TestStopAllWorkersCommitsProcessedPrefix(t *testing.T) {
	var processed, blocked atomic.Int32
	c, ops, _ := testConsumer(t, blockAt(2, &processed, &blocked))

	c.dispatch(context.Background(), topicPartition{"orders", 0}, records("orders", 0, 0, 4))
	c.dispatch(context.Background(), topicPartition{"orders", 1}, records("orders", 1, 10, 12))
	eventually(t, func() bool { return blocked.Load() > 0 && ops.lastCommit("orders", 1) == 12 }, "partição 1 completa e 0 presa")

	c.stopAllWorkers()

	require.EqualValues(t, 1, ops.lastCommit("orders", 0))
	require.EqualValues(t, 12, ops.lastCommit("orders", 1))
}

func TestRevokeOnlyAffectsRevokedPartitions(t *testing.T) {
	var processed, blocked atomic.Int32
	c, ops, _ := testConsumer(t, blockAt(1, &processed, &blocked))

	c.dispatch(context.Background(), topicPartition{"orders", 0}, records("orders", 0, 0, 3))
	c.dispatch(context.Background(), topicPartition{"orders", 1}, records("orders", 1, 100, 109))
	eventually(t, func() bool { return blocked.Load() > 0 }, "partição 0 presa no offset 1")
	eventually(t, func() bool { return ops.lastCommit("orders", 1) == 109 }, "partição 1 completa")

	// Rebalance cooperativo: só a partição 0 é revogada; a 1 continua com o worker.
	c.onPartitionsRevoked(context.Background(), nil, map[string][]int32{"orders": {0}})

	c.mu.Lock()
	_, has0 := c.workers[topicPartition{"orders", 0}]
	_, has1 := c.workers[topicPartition{"orders", 1}]
	c.mu.Unlock()
	require.False(t, has0)
	require.True(t, has1)

	c.dispatch(context.Background(), topicPartition{"orders", 1}, records("orders", 1, 110, 112))
	eventually(t, func() bool { return ops.lastCommit("orders", 1) == 112 }, "partição 1 segue funcionando")
}

func TestFetchPausedWhenQueueGrowsAndResumedWhenDrained(t *testing.T) {
	gate := make(chan struct{})
	var started atomic.Int32
	c, ops, _ := testConsumer(t, func(ctx context.Context, _ Message) error {
		started.Add(1)
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	tp := topicPartition{"orders", 0}

	// O primeiro registro prende o worker no handler; os seguintes ficam na fila.
	c.dispatch(context.Background(), tp, records("orders", 0, 0, 0))
	eventually(t, func() bool { return started.Load() == 1 }, "worker preso no handler")

	var next int64 = 1
	for queued := 0; queued < maxQueuedRecords-100; queued += 100 {
		c.dispatch(context.Background(), tp, records("orders", 0, next, next+99))
		next += 100
	}
	paused, _ := ops.pauseResume()
	require.Zero(t, paused, "abaixo do limite a busca não é pausada")

	c.dispatch(context.Background(), tp, records("orders", 0, next, next+99))
	next += 100
	c.dispatch(context.Background(), tp, records("orders", 0, next, next+99))
	next += 100
	paused, resumed := ops.pauseResume()
	require.Equal(t, 1, paused, "ao passar do limite a busca da partição é pausada, uma única vez")
	require.Zero(t, resumed)

	close(gate)
	eventually(t, func() bool { return ops.lastCommit("orders", 0) == next-1 }, "tudo processado")
	_, resumed = ops.pauseResume()
	require.Equal(t, 1, resumed, "fila esvaziou: a busca volta")
}

func TestStopResumesPausedPartition(t *testing.T) {
	var started atomic.Int32
	c, ops, _ := testConsumer(t, func(ctx context.Context, _ Message) error {
		started.Add(1)
		<-ctx.Done()
		return ctx.Err()
	})
	tp := topicPartition{"orders", 0}

	c.dispatch(context.Background(), tp, records("orders", 0, 0, 0))
	eventually(t, func() bool { return started.Load() == 1 }, "worker preso no handler")
	c.dispatch(context.Background(), tp, records("orders", 0, 1, maxQueuedRecords+1))
	paused, _ := ops.pauseResume()
	require.Equal(t, 1, paused)

	// A pausa persiste no cliente; um próximo dono da partição não pode herdá-la.
	c.onPartitionsRevoked(context.Background(), nil, map[string][]int32{"orders": {0}})
	_, resumed := ops.pauseResume()
	require.Equal(t, 1, resumed)
}

func TestWorkerContextFollowsRunContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var handlerCtxDone atomic.Bool
	started := make(chan struct{})
	c, _, _ := testConsumer(t, func(ctx context.Context, _ Message) error {
		close(started)
		<-ctx.Done()
		handlerCtxDone.Store(true)
		return ctx.Err()
	})

	c.dispatch(ctx, topicPartition{"orders", 0}, records("orders", 0, 0, 1))
	<-started
	cancel()
	c.stopAllWorkers()
	require.True(t, handlerCtxDone.Load(), "o ctx do handler é cancelado junto com o do Run")
}
