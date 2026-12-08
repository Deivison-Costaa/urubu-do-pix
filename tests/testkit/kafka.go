package testkit

import (
	"context"
	"fmt"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// produceChunk é o tamanho de cada lote enviado por ProduceMany, para não
// estourar o buffer do produtor ao publicar dezenas de milhares de registros.
const produceChunk = 2000

// Kafka é um produtor kgo ligado aos brokers do host (localhost:19092). Serve
// para injetar mensagens nos tópicos (reenvios duplicados do teste de C2).
type Kafka struct {
	Client *kgo.Client
}

// NewKafka cria o produtor. Feche com Close.
func (e *Env) NewKafka() (*Kafka, error) {
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(e.KafkaBrokers...),
		kgo.ProducerLinger(5*time.Millisecond),
		kgo.MaxBufferedRecords(2*produceChunk),
		kgo.RecordDeliveryTimeout(60*time.Second),
	)
	if err != nil {
		return nil, fmt.Errorf("create kafka client: %w", err)
	}
	return &Kafka{Client: cl}, nil
}

// Close encerra o cliente.
func (k *Kafka) Close() { k.Client.Close() }

// Ping verifica se algum broker responde.
func (k *Kafka) Ping(ctx context.Context) error { return k.Client.Ping(ctx) }

// Record monta um registro no formato dos serviços: chave = EndToEndID e
// cabeçalhos type e message_id (contracts.KafkaHeader*).
func Record(topic string, env contracts.Envelope) (*kgo.Record, error) {
	value, err := env.Marshal()
	if err != nil {
		return nil, err
	}
	return &kgo.Record{
		Topic: topic,
		Key:   []byte(env.EndToEndID),
		Value: value,
		Headers: []kgo.RecordHeader{
			{Key: contracts.KafkaHeaderType, Value: []byte(env.Type)},
			{Key: contracts.KafkaHeaderMessageID, Value: []byte(env.MessageID)},
		},
	}, nil
}

// Publish envia um envelope ao tópico e espera a confirmação do broker.
func (k *Kafka) Publish(ctx context.Context, topic string, env contracts.Envelope) error {
	rec, err := Record(topic, env)
	if err != nil {
		return err
	}
	return k.Client.ProduceSync(ctx, rec).FirstErr()
}

// ProduceMany envia os registros em lotes e espera a confirmação de todos.
// Devolve o primeiro erro de entrega.
func (k *Kafka) ProduceMany(ctx context.Context, recs []*kgo.Record) error {
	for start := 0; start < len(recs); start += produceChunk {
		end := min(start+produceChunk, len(recs))
		if err := k.Client.ProduceSync(ctx, recs[start:end]...).FirstErr(); err != nil {
			return fmt.Errorf("produce records %d..%d: %w", start, end, err)
		}
	}
	return nil
}
