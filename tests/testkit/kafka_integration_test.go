package testkit

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// freePort devolve uma porta TCP livre do host.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// TestKafkaProducerAgainstRealRedpanda publica 12.000 envelopes duplicados num
// Redpanda descartável (como o teste de C2 faz) e os lê de volta, conferindo
// chave, cabeçalhos e message_ids. Só roda com TESTKIT_DOCKER=1.
func TestKafkaProducerAgainstRealRedpanda(t *testing.T) {
	if os.Getenv("TESTKIT_DOCKER") != "1" {
		t.Skip("defina TESTKIT_DOCKER=1 para testar o produtor Kafka contra um Redpanda real")
	}
	port := freePort(t)
	addr := "localhost:" + strconv.Itoa(port)
	name := "tkit-rp-" + RandomSuffix(3)

	dockerCLI(t, "run", "-d", "--name", name, "-p", "127.0.0.1:"+strconv.Itoa(port)+":"+strconv.Itoa(port),
		"docker.redpanda.com/redpandadata/redpanda:v26.2.4",
		"redpanda", "start", "--mode=dev-container", "--smp=1", "--memory=512M", "--reserve-memory=0M",
		"--overprovisioned", "--node-id=0",
		"--kafka-addr=external://0.0.0.0:"+strconv.Itoa(port),
		"--advertise-kafka-addr=external://"+addr,
		"--rpc-addr=0.0.0.0:33145", "--advertise-rpc-addr=localhost:33145")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })

	env := NewEnv()
	env.KafkaBrokers = []string{addr}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	k, err := env.NewKafka()
	require.NoError(t, err)
	defer k.Close()
	require.Eventually(t, func() bool {
		cctx, c := context.WithTimeout(ctx, 3*time.Second)
		defer c()
		return k.Ping(cctx) == nil
	}, 90*time.Second, time.Second, "redpanda não subiu")

	// Cria o tópico com 12 partições, como os serviços fazem.
	require.Eventually(t, func() bool {
		return exec.Command("docker", "exec", name, "rpk", "topic", "create", contracts.TopicOrders, "-p", "12").Run() == nil
	}, 60*time.Second, 2*time.Second)

	order := contracts.PaymentOrder{
		EndToEndID: "E00000001202610081200ABCDEFGHJKL", PayerISPB: "00000001", PayerAccount: "000047", PayerName: "Cliente A 047",
		PayeeISPB: "00000002", PayeeAccount: "000047", PixKey: "cliente-b-047@urubu.pix", AmountCents: 1500, CreatedAt: time.Now().UTC(),
	}
	fixed, err := contracts.NewEnvelope(contracts.MsgPaymentOrder, order.EndToEndID, "psp-a", order)
	require.NoError(t, err)

	const sameID, newIDs = 5000, 7000
	recs := make([]*kgo.Record, 0, sameID+newIDs)
	for range sameID {
		r, err := Record(contracts.TopicOrders, fixed)
		require.NoError(t, err)
		recs = append(recs, r)
	}
	for range newIDs {
		e, err := contracts.NewEnvelope(contracts.MsgPaymentOrder, order.EndToEndID, "psp-a", order)
		require.NoError(t, err)
		r, err := Record(contracts.TopicOrders, e)
		require.NoError(t, err)
		recs = append(recs, r)
	}
	start := time.Now()
	require.NoError(t, k.ProduceMany(ctx, recs))
	t.Logf("%d registros publicados e confirmados em %s", len(recs), time.Since(start).Round(time.Millisecond))

	consumer, err := kgo.NewClient(kgo.SeedBrokers(addr), kgo.ConsumeTopics(contracts.TopicOrders),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	require.NoError(t, err)
	defer consumer.Close()

	ids := map[string]int{}
	got := 0
	for got < len(recs) {
		cctx, c := context.WithTimeout(ctx, 30*time.Second)
		fetches := consumer.PollFetches(cctx)
		c()
		require.NoError(t, fetches.Err(), "consumo")
		fetches.EachRecord(func(r *kgo.Record) {
			got++
			assert.Equal(t, order.EndToEndID, string(r.Key))
			headers := map[string]string{}
			for _, h := range r.Headers {
				headers[h.Key] = string(h.Value)
			}
			env, err := contracts.UnmarshalEnvelope(r.Value)
			if assert.NoError(t, err) {
				assert.Equal(t, headers[contracts.KafkaHeaderMessageID], env.MessageID)
				assert.Equal(t, string(contracts.MsgPaymentOrder), headers[contracts.KafkaHeaderType])
				ids[env.MessageID]++
			}
		})
	}
	assert.Equal(t, len(recs), got)
	assert.Equal(t, sameID, ids[fixed.MessageID], "o message_id repetido deve aparecer %d vezes", sameID)
	assert.Len(t, ids, newIDs+1, "message_ids distintos")
	assert.True(t, strings.HasPrefix(order.EndToEndID, "E"))
}
