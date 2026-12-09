package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

const (
	// producerLinger é quanto o produtor espera por mais registros antes de
	// enviar um lote. Curto de propósito: a latência fim a fim importa mais
	// que o tamanho do lote.
	producerLinger = 2 * time.Millisecond

	// Backoff entre tentativas internas do franz-go (ex.: troca de líder).
	clientRetryBase = 50 * time.Millisecond
	clientRetryMax  = time.Second
)

// recordProducer é o que o consumidor precisa do produtor para enviar à DLQ.
// Existe para os testes unitários poderem trocar o produtor por um falso.
type recordProducer interface {
	produce(ctx context.Context, recs []*kgo.Record) error
}

// Producer publica registros no Redpanda com entrega idempotente e acks=all.
type Producer struct {
	cl   *kgo.Client
	once sync.Once
}

// NewProducer cria um produtor idempotente (sem duplicatas nem reordenação por
// retry) com acks=all e linger baixo. A conexão com o broker é preguiçosa: o
// produtor pode ser criado antes de o Redpanda estar no ar.
func NewProducer(brokers []string, clientID string, logger *slog.Logger) (*Producer, error) {
	if len(brokers) == 0 {
		return nil, errors.New("messaging: at least one broker is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ClientID(clientID),
		kgo.WithLogger(newKgoLogger(logger.With("component", "kafka-producer", "client_id", clientID))),
		// Idempotência já é o padrão do franz-go (não usamos DisableIdempotentWrite)
		// e exige acks de todas as réplicas em sincronia.
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProducerLinger(producerLinger),
		kgo.RetryBackoffFn(clientRetryBackoff),
	)
	if err != nil {
		return nil, fmt.Errorf("messaging: create producer: %w", err)
	}
	return &Producer{cl: cl}, nil
}

// clientRetryBackoff é o backoff das tentativas internas do franz-go:
// exponencial curto, para recuperar rápido de uma eleição de líder.
func clientRetryBackoff(tries int) time.Duration {
	return retryDelay(clientRetryBase, clientRetryMax, tries, jitterFrac())
}

// ProduceSync publica todos os registros e espera todos os acks. Devolve erro
// se qualquer um falhar. Registros de mesma chave são gravados na ordem em que
// foram passados.
//
// Se devolver erro, parte dos registros pode ter sido gravada: quem repete a
// chamada (como a outbox) deve contar com duplicatas e os consumidores
// precisam ser idempotentes, como já exige a entrega at-least-once.
//
// O contexto de trace de ctx é injetado nos cabeçalhos (W3C traceparent, pelo
// propagador global do OpenTelemetry) somente nos registros que ainda não têm
// "traceparent": a outbox grava o da transação original e ele é preservado. O
// mapa Headers do Record do chamador nunca é alterado.
func (p *Producer) ProduceSync(ctx context.Context, recs ...Record) error {
	if len(recs) == 0 {
		return nil
	}
	krecs := make([]*kgo.Record, len(recs))
	for i, r := range recs {
		if r.Topic == "" {
			return fmt.Errorf("messaging: record %d has no topic", i)
		}
		kr := &kgo.Record{
			Topic:   r.Topic,
			Value:   r.Value,
			Headers: injectTrace(ctx, headersToKgo(r.Headers)),
		}
		if r.Key != "" {
			kr.Key = []byte(r.Key)
		}
		krecs[i] = kr
	}
	return p.produce(ctx, krecs)
}

// produce envia registros já no formato do franz-go e espera todos os acks.
func (p *Producer) produce(ctx context.Context, recs []*kgo.Record) error {
	var (
		failed int
		first  error
	)
	for _, res := range p.cl.ProduceSync(ctx, recs...) {
		if res.Err == nil {
			continue
		}
		failed++
		if first == nil {
			first = fmt.Errorf("topic %s key %q: %w", res.Record.Topic, res.Record.Key, res.Err)
		}
	}
	if first != nil {
		return fmt.Errorf("messaging: produce failed for %d of %d records, first: %w", failed, len(recs), first)
	}
	return nil
}

// Ping verifica se algum broker responde.
func (p *Producer) Ping(ctx context.Context) error {
	if err := p.cl.Ping(ctx); err != nil {
		return fmt.Errorf("messaging: ping brokers: %w", err)
	}
	return nil
}

// Close encerra o produtor. Pode ser chamado mais de uma vez.
func (p *Producer) Close() {
	p.once.Do(p.cl.Close)
}
