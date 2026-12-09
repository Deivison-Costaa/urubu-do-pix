//go:build integration

package psp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/outbox"
)

// startRelay publica a outbox do banco no Redpanda até o fim do teste.
func startRelay(t *testing.T, pool *pgxpool.Pool, brokers []string) {
	t.Helper()
	require.NoError(t, messaging.EnsureTopics(ctxT(t), brokers,
		messaging.TopicSpec{Name: contracts.TopicOrders},
		messaging.TopicSpec{Name: contracts.TopicResponses},
	))
	producer, err := messaging.NewProducer(brokers, "psp-a-test", nil)
	require.NoError(t, err)
	t.Cleanup(producer.Close)

	relay := outbox.NewRelay(pool, producer, outbox.RelayConfig{
		Service: "psp-a", PollInterval: 10 * time.Millisecond, Registerer: prometheus.NewRegistry(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = relay.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// readUntilKey lê o tópico desde o início até achar um registro com a chave dada.
func readUntilKey(t *testing.T, broker, topic, key string) *kgo.Record {
	t.Helper()
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(broker),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
	)
	require.NoError(t, err)
	defer cl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	for {
		fetches := cl.PollFetches(ctx)
		require.NoError(t, ctx.Err(), "timeout waiting for key %s on %s", key, topic)
		var found *kgo.Record
		fetches.EachRecord(func(r *kgo.Record) {
			if string(r.Key) == key && found == nil {
				found = r
			}
		})
		if found != nil {
			return found
		}
	}
}

func header(r *kgo.Record, key string) string {
	for _, h := range r.Headers {
		if h.Key == key {
			return string(h.Value)
		}
	}
	return ""
}

// Um POST de pagamento externo termina como uma PaymentOrder no tópico
// pix.orders, publicada pelo relay da outbox.
func TestKafkaPaymentOrderAppearsInPixOrders(t *testing.T) {
	broker := kafkaBroker(t)
	env := newServiceEnv(t, 3)
	startRelay(t, env.pool, []string{broker})
	h := &harness{t: t, cfg: env.cfg, handler: NewHandler(env.cfg, env.svc, env.store, NewAudit(env.pool, env.cfg.ISPB), nil)}

	rec := h.do(http.MethodPost, "/v1/payments", "cliente-a-001", "kafka-1",
		contracts.PaymentRequest{PixKey: externalKey, AmountCents: 33_300, Description: "via kafka"})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	view := decodeView(t, rec)

	record := readUntilKey(t, broker, contracts.TopicOrders, view.EndToEndID)

	assert.Equal(t, string(contracts.MsgPaymentOrder), header(record, contracts.KafkaHeaderType))
	env2, err := contracts.UnmarshalEnvelope(record.Value)
	require.NoError(t, err)
	assert.Equal(t, env2.MessageID, header(record, contracts.KafkaHeaderMessageID))
	assert.Equal(t, "psp-a", env2.Source)
	var order contracts.PaymentOrder
	require.NoError(t, env2.Decode(&order))
	assert.Equal(t, view.EndToEndID, order.EndToEndID)
	assert.Equal(t, "00000001", order.PayerISPB)
	assert.Equal(t, "000001", order.PayerAccount)
	assert.Equal(t, "Cliente A 001", order.PayerName)
	assert.Equal(t, "00000002", order.PayeeISPB)
	assert.Equal(t, "000007", order.PayeeAccount)
	assert.Equal(t, externalKey, order.PixKey)
	assert.Equal(t, int64(33_300), order.AmountCents)
	assert.Equal(t, "via kafka", order.Description)
	assert.WithinDuration(t, view.CreatedAt, order.CreatedAt, time.Millisecond)

	// O relay marca como publicada depois da confirmação do broker.
	require.Eventually(t, func() bool {
		n, err := outbox.Pending(context.Background(), env.pool)
		return err == nil && n == 0
	}, 10*time.Second, 20*time.Millisecond, "outbox deve esvaziar")
}

// O PSP como RECEBEDOR, de ponta a ponta com Kafka de verdade: um "SPI" de
// mentira manda CreditRequest e SettlementNotice (repetidos) pelo tópico do PSP,
// e as respostas aparecem em pix.responses.
func TestKafkaPayeeRoundTrip(t *testing.T) {
	broker := kafkaBroker(t)
	brokers := []string{broker}
	e := newConsumerEnv(t)
	startRelay(t, e.pool, brokers)

	// Tópico de entrada exclusivo do teste (o nome real, pix.psp.<ISPB>, é
	// compartilhado entre testes e traria mensagens de outros bancos de teste).
	inTopic := "pix.psp.test-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	require.NoError(t, messaging.EnsureTopics(ctxT(t), brokers,
		messaging.TopicSpec{Name: inTopic, Partitions: 3},
		messaging.TopicSpec{Name: contracts.DLQTopic(inTopic), Partitions: 1},
	))
	consumerReg := prometheus.NewRegistry()
	consumer, err := messaging.NewConsumer(messaging.ConsumerConfig{
		Brokers: brokers, Group: "psp-test-" + uuid.NewString(), Topics: []string{inTopic},
		Service: "psp-a", RetryBackoff: 10 * time.Millisecond, Registerer: consumerReg,
	}, e.h.Handle)
	require.NoError(t, err)
	runCtx, stop := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- consumer.Run(runCtx) }()
	t.Cleanup(func() {
		stop()
		require.NoError(t, <-runDone, "Run devolve nil depois do cancelamento")
		consumer.Close()
	})

	spi, err := messaging.NewProducer(brokers, "fake-spi", nil)
	require.NoError(t, err)
	t.Cleanup(spi.Close)
	send := func(env contracts.Envelope) {
		t.Helper()
		value, err := env.Marshal()
		require.NoError(t, err)
		require.NoError(t, spi.ProduceSync(ctxT(t), messaging.Record{
			Topic: inTopic, Key: env.EndToEndID, Value: value,
			Headers: map[string]string{contracts.KafkaHeaderType: string(env.Type), contracts.KafkaHeaderMessageID: env.MessageID},
		}))
	}
	consumedOK := func() float64 {
		return metricSum(t, consumerReg, "kafka_consumed_total", map[string]string{"result": "ok"})
	}

	// 1. CreditRequest -> o PSP aceita e responde em pix.responses, sem creditar.
	e2e := newE2E()
	send(mustEnv(t, contracts.MsgCreditRequest, e2e, creditRequest(e2e, "000003", 5_000)))
	record := readUntilKey(t, broker, contracts.TopicResponses, e2e)
	respEnv, err := contracts.UnmarshalEnvelope(record.Value)
	require.NoError(t, err)
	assert.Equal(t, contracts.MsgCreditResponse, respEnv.Type)
	var resp contracts.CreditResponse
	require.NoError(t, respEnv.Decode(&resp))
	assert.Equal(t, contracts.CreditResponse{EndToEndID: e2e, PayeeISPB: "00000001", Accepted: true}, resp)
	assert.Equal(t, int64(1_000_000), balanceOf(t, e.pool, "000003"), "aceitar não credita")

	// 2. SettlementNotice SETTLED, entregue três vezes: duas com o mesmo
	// message_id e uma com outro. Credita uma única vez.
	settled := mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferSettled, "000003", 5_000))
	send(settled)
	send(settled)
	send(mustEnv(t, contracts.MsgSettlementNotice, e2e, notice(e2e, contracts.RolePayee, contracts.TransferSettled, "000003", 5_000)))
	require.Eventually(t, func() bool { return consumedOK() == 4 }, 30*time.Second, 20*time.Millisecond,
		"as 4 mensagens (1 pedido + 3 avisos) devem ser processadas")

	assert.Equal(t, int64(1_005_000), balanceOf(t, e.pool, "000003"), "creditou uma vez só")
	assert.Equal(t, 1, ledgerCount(t, e.pool, "CREDIT", e2e))
	st, _ := e.inbound(t, e2e)
	assert.Equal(t, inboundState{Status: "COMPLETED", Credited: true}, st)
	requireConsistent(t, e.pool)

	// 3. Mensagem venenosa: vai direto para a DLQ, sem travar a partição, e o
	// próximo pedido da mesma chave ainda é processado.
	poison := messaging.Record{Topic: inTopic, Key: e2e, Value: []byte("{definitely not an envelope")}
	require.NoError(t, spi.ProduceSync(ctxT(t), poison))
	e2e2 := newE2E()
	send(mustEnv(t, contracts.MsgCreditRequest, e2e2, creditRequest(e2e2, "000004", 1_000)))
	require.Eventually(t, func() bool {
		_, ok := e.inbound(t, e2e2)
		return ok
	}, 30*time.Second, 20*time.Millisecond, "a mensagem seguinte à venenosa deve ser processada")
	assert.Equal(t, float64(1), metricSum(t, consumerReg, "kafka_consumed_total", map[string]string{"result": "dlq"}))
	dlq := readUntilKey(t, broker, contracts.DLQTopic(inTopic), e2e)
	assert.Equal(t, "{definitely not an envelope", string(dlq.Value))
	assert.NotEmpty(t, header(dlq, contracts.KafkaHeaderError))

	// A resposta do segundo pedido também chegou ao Kafka.
	second := readUntilKey(t, broker, contracts.TopicResponses, e2e2)
	var secondEnv contracts.Envelope
	require.NoError(t, json.Unmarshal(second.Value, &secondEnv))
	assert.Equal(t, contracts.MsgCreditResponse, secondEnv.Type)
}
