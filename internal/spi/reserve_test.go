package spi

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

func TestShardOfIsDeterministicAndInRange(t *testing.T) {
	id := contracts.NewEndToEndID(ispbA, time.Now())
	first := shardOf(id, ReserveShards)
	for range 100 {
		require.Equal(t, first, shardOf(id, ReserveShards), "the same id must always map to the same shard")
	}
	for _, shards := range []int{-3, 0, 1} {
		assert.Zero(t, shardOf(id, shards), "a single shard (or none) always maps to 0")
	}
	for i := range 10_000 {
		got := shardOf(fmt.Sprintf("E%s%d", ispbA, i), ReserveShards)
		require.GreaterOrEqual(t, got, 0)
		require.Less(t, got, ReserveShards)
	}
}

// Os EndToEndIDs de um mesmo minuto e participante só diferem nos 11 últimos
// caracteres: o hash precisa espalhá-los de forma quase uniforme, ou a
// "reserva em 16 shards" voltaria a ser uma conta quente em 2 ou 3 shards.
func TestShardOfSpreadsRealEndToEndIDsEvenly(t *testing.T) {
	const n = 160_000
	now := time.Now()
	counts := make([]int, ReserveShards)
	for range n {
		counts[shardOf(contracts.NewEndToEndID(ispbA, now), ReserveShards)]++
	}
	expected := float64(n) / ReserveShards
	for shard, c := range counts {
		// 5% de tolerância: o desvio-padrão esperado é ~1%.
		assert.InEpsilon(t, expected, float64(c), 0.05, "shard %d got %d of %d ids", shard, c, n)
	}
}

// Também para ids sequenciais (o pior caso de hashes fracos).
func TestShardOfSpreadsSequentialIDsEvenly(t *testing.T) {
	const n = 160_000
	counts := make([]int, ReserveShards)
	for i := range n {
		counts[shardOf(fmt.Sprintf("E00000001202601011200%011d", i), ReserveShards)]++
	}
	expected := float64(n) / ReserveShards
	for shard, c := range counts {
		assert.InEpsilon(t, expected, float64(c), 0.05, "shard %d got %d of %d ids", shard, c, n)
	}
}

func TestPlanDebits(t *testing.T) {
	balances := func(cents ...int64) []shardBalance {
		out := make([]shardBalance, len(cents))
		for i, c := range cents {
			out[i] = shardBalance{shard: int32(i), cents: c}
		}
		return out
	}
	tests := []struct {
		name       string
		balances   []shardBalance
		amount     int64
		shards     int
		start      int
		wantShards []int32
		wantCents  []int64
		wantOK     bool
	}{
		{"um shard cobre", balances(100, 100, 100, 100), 80, 4, 2, []int32{2}, []int64{80}, true},
		{"junta shards em sequência circular", balances(100, 100, 100, 100), 250, 4, 3, []int32{3, 0, 1}, []int64{100, 100, 50}, true},
		{"valor igual à soma esvazia tudo", balances(10, 20, 30), 60, 3, 1, []int32{1, 2, 0}, []int64{20, 30, 10}, true},
		{"pula shards vazios", balances(0, 50, 0, 50), 100, 4, 0, []int32{1, 3}, []int64{50, 50}, true},
		{"soma insuficiente", balances(10, 20, 30), 61, 3, 0, []int32{0, 1, 2}, []int64{10, 20, 30}, false},
		{"sem shards", nil, 1, 4, 0, nil, nil, false},
		{"shard ausente conta como zero", []shardBalance{{shard: 2, cents: 70}}, 70, 4, 0, []int32{2}, []int64{70}, true},
		{"um shard só", balances(500), 500, 1, 0, []int32{0}, []int64{500}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotShards, gotCents, ok := planDebits(tc.balances, tc.amount, tc.shards, tc.start)
			assert.Equal(t, tc.wantOK, ok)
			if ok {
				assert.Equal(t, tc.wantShards, gotShards)
				assert.Equal(t, tc.wantCents, gotCents)
				var sum int64
				for _, c := range gotCents {
					sum += c
				}
				assert.Equal(t, tc.amount, sum, "the plan debits exactly the amount")
			}
		})
	}
}

func TestReserveDeltasAggregatePerShard(t *testing.T) {
	d := newReserveDeltas(ReserveShards)
	id := contracts.NewEndToEndID(ispbA, time.Now())
	d.add(ispbA, id, 100)
	d.add(ispbA, id, 50) // mesmo (ispb, shard): agrega
	d.add(ispbB, id, 7)  // outro ispb, mesmo shard: linha diferente
	assert.Len(t, d.cents, 2)
	assert.EqualValues(t, 150, d.cents[shardKey{ispbA, shardOf(id, ReserveShards)}])
	assert.EqualValues(t, 7, d.cents[shardKey{ispbB, shardOf(id, ReserveShards)}])
}
