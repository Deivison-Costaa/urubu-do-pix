package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	// fetchMaxWait é quanto o broker segura um fetch esperando dados. O padrão
	// do Kafka (5s) mataria a latência fim a fim; 50ms a mantém baixa.
	fetchMaxWait = 50 * time.Millisecond
	// maxPollRecords limita quantos registros cada poll devolve.
	maxPollRecords = 500
	// fetchErrorPause evita um laço apertado quando o poll só devolve erros.
	fetchErrorPause = 100 * time.Millisecond

	// Tempos do grupo: um membro que morre sem sair (kill -9, queda do
	// contêiner) é expulso depois de sessionTimeout, e só então suas partições
	// passam adiante. O padrão do franz-go (45s) deixaria um serviço reiniciado
	// parado por quase um minuto.
	sessionTimeout    = 10 * time.Second
	heartbeatInterval = 2 * time.Second
	rebalanceTimeout  = 30 * time.Second
	// metadataMaxAge faz o cliente reconferir os tópicos de tempos em tempos,
	// para achar um tópico criado depois da subida do consumidor.
	metadataMaxAge = 15 * time.Second

	// maxDLQErrorLen limita o tamanho do cabeçalho dlq_error.
	maxDLQErrorLen = 1024

	tracerName = "github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
)

// Message é uma mensagem entregue ao Handler.
type Message struct {
	Topic     string
	Partition int32
	Offset    int64
	Key       string
	Value     []byte
	Headers   map[string]string
	Timestamp time.Time
}

// Handler processa uma mensagem. Devolver nil confirma o processamento;
// devolver erro dispara retry (erro transitório) ou DLQ (erro marcado com
// Permanent). O handler pode ser chamado mais de uma vez para a mesma mensagem
// (entrega at-least-once) e precisa ser idempotente.
//
// O ctx traz o span da mensagem (filho do contexto de trace do produtor) e é
// cancelado quando o consumidor para ou perde a partição.
type Handler func(ctx context.Context, msg Message) error

// ConsumerConfig configura um Consumer.
type ConsumerConfig struct {
	Brokers []string
	Group   string
	Topics  []string
	// Service é o rótulo "service" das métricas e o clientID Kafka.
	Service string
	// MaxRetries é o número máximo de novas tentativas para erros transitórios.
	// 0 significa retry infinito, o padrão recomendado para mensagens que movem
	// dinheiro: melhor travar a partição e alertar do que descartar. Com
	// MaxRetries>0, esgotadas as tentativas a mensagem vai para a DLQ.
	MaxRetries int
	// RetryBackoff é o backoff inicial (padrão 100ms); cresce exponencialmente,
	// com jitter, até 5s.
	RetryBackoff time.Duration
	// Logger recebe os logs do consumidor e do cliente Kafka (padrão slog.Default()).
	Logger *slog.Logger
	// Registerer recebe as métricas (padrão prometheus.DefaultRegisterer).
	Registerer prometheus.Registerer
}

func (cfg ConsumerConfig) validate() error {
	switch {
	case len(cfg.Brokers) == 0:
		return errors.New("messaging: at least one broker is required")
	case cfg.Group == "":
		return errors.New("messaging: consumer group is required")
	case len(cfg.Topics) == 0:
		return errors.New("messaging: at least one topic is required")
	case cfg.Service == "":
		return errors.New("messaging: service name is required")
	case cfg.MaxRetries < 0:
		return errors.New("messaging: max retries must not be negative")
	}
	return nil
}

// Consumer consome tópicos com semântica at-least-once: o offset de uma
// mensagem só é commitado depois que o handler a processou com sucesso ou que
// ela foi para a DLQ.
//
// Cada partição é processada por uma goroutine própria, em ordem. Partições
// diferentes andam em paralelo e um erro transitório bloqueia apenas a
// partição afetada.
type Consumer struct {
	cfg     ConsumerConfig
	handler Handler
	log     *slog.Logger
	tracer  trace.Tracer
	metrics *consumerMetrics

	cl  *kgo.Client // nil nos testes unitários
	ops kafkaOps
	dlq recordProducer
	// closeDLQ fecha o produtor da DLQ.
	closeDLQ func()

	closeCtx    context.Context
	closeCancel context.CancelFunc
	closeOnce   sync.Once

	mu      sync.Mutex
	workers map[topicPartition]*partitionWorker
	started bool
	closed  bool
	runDone chan struct{}
}

// NewConsumer cria o consumidor e entra no grupo em segundo plano. Nenhuma
// mensagem é entregue ao handler antes de Run. A conexão com o broker é
// preguiçosa: o consumidor pode ser criado antes de o Redpanda estar no ar.
func NewConsumer(cfg ConsumerConfig, h Handler) (*Consumer, error) {
	if h == nil {
		return nil, errors.New("messaging: handler is required")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = defaultRetryBackoff
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Registerer == nil {
		cfg.Registerer = prometheus.DefaultRegisterer
	}

	metrics, err := newConsumerMetrics(cfg.Registerer)
	if err != nil {
		return nil, err
	}
	metrics.initTopics(cfg.Service, cfg.Topics)

	dlq, err := NewProducer(cfg.Brokers, cfg.Service+"-dlq", cfg.Logger)
	if err != nil {
		return nil, err
	}

	c := newConsumer(cfg, h, metrics, dlq)
	c.closeDLQ = dlq.Close

	cl, err := kgo.NewClient(
		kgo.SeedBrokers(cfg.Brokers...),
		kgo.ClientID(cfg.Service),
		kgo.WithLogger(newKgoLogger(cfg.Logger.With("component", "kafka-consumer", "client_id", cfg.Service))),
		kgo.ConsumerGroup(cfg.Group),
		kgo.ConsumeTopics(cfg.Topics...),
		// Grupo novo começa do início do tópico: nada publicado antes da
		// primeira entrada do grupo pode ser perdido.
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxWait(fetchMaxWait),
		// O commit é manual e só do que foi processado.
		kgo.DisableAutoCommit(),
		// Garante que o enfileiramento de um poll não se misture com um
		// rebalance: depois de uma revogação nenhum registro velho da
		// partição revogada chega a um worker (ver Run).
		kgo.BlockRebalanceOnPoll(),
		kgo.OnPartitionsRevoked(c.onPartitionsRevoked),
		kgo.OnPartitionsLost(c.onPartitionsLost),
		kgo.SessionTimeout(sessionTimeout),
		kgo.HeartbeatInterval(heartbeatInterval),
		kgo.RebalanceTimeout(rebalanceTimeout),
		kgo.MetadataMaxAge(metadataMaxAge),
		kgo.RetryBackoffFn(clientRetryBackoff),
	)
	if err != nil {
		dlq.Close()
		return nil, fmt.Errorf("messaging: create consumer: %w", err)
	}
	c.cl = cl
	c.ops = cl
	return c, nil
}

// newConsumer monta o Consumer sem cliente Kafka (os testes unitários
// completam ops e dlq com falsos).
func newConsumer(cfg ConsumerConfig, h Handler, metrics *consumerMetrics, dlq recordProducer) *Consumer {
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &Consumer{
		cfg:         cfg,
		handler:     h,
		log:         cfg.Logger,
		tracer:      otel.GetTracerProvider().Tracer(tracerName),
		metrics:     metrics,
		dlq:         dlq,
		closeDLQ:    func() {},
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
		workers:     make(map[topicPartition]*partitionWorker),
	}
}

// Run consome até ctx ser cancelado (ou Close ser chamado) e então devolve nil,
// depois de os workers terminarem e de o que já foi processado ser commitado.
// Um registro que estava em retry no cancelamento não é commitado.
//
// Run só pode ser chamado uma vez; depois dele, chame Close.
func (c *Consumer) Run(ctx context.Context) error {
	c.mu.Lock()
	switch {
	case c.closed:
		c.mu.Unlock()
		return errors.New("messaging: consumer is closed")
	case c.started:
		c.mu.Unlock()
		return errors.New("messaging: consumer already started")
	}
	c.started = true
	done := make(chan struct{})
	c.runDone = done
	c.mu.Unlock()
	defer close(done)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Close cancela o Run; assim Close espera um encerramento limpo.
	defer context.AfterFunc(c.closeCtx, cancel)()
	defer c.stopAllWorkers()

	for {
		fetches := c.cl.PollRecords(ctx, maxPollRecords)
		if fetches.IsClientClosed() {
			return nil
		}
		if ctx.Err() != nil {
			c.cl.AllowRebalance()
			return nil
		}

		failed := c.logFetchErrors(fetches)
		polled := 0
		// Enfileirar é rápido e nunca espera o handler. Como o rebalance fica
		// bloqueado entre o poll e o AllowRebalance, uma revogação nunca cai
		// no meio desta distribuição.
		fetches.EachPartition(func(p kgo.FetchTopicPartition) {
			if len(p.Records) == 0 {
				return
			}
			polled += len(p.Records)
			c.dispatch(ctx, topicPartition{p.Topic, p.Partition}, p.Records)
		})
		c.cl.AllowRebalance()

		if failed && polled == 0 {
			sleepCtx(ctx, fetchErrorPause)
		}
	}
}

// logFetchErrors registra os erros do poll e informa se houve algum.
func (c *Consumer) logFetchErrors(fetches kgo.Fetches) bool {
	failed := false
	fetches.EachError(func(topic string, partition int32, err error) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		failed = true
		c.log.Warn("kafka fetch error", "topic", topic, "partition", partition, "error", err)
	})
	return failed
}

// dispatch entrega registros ao worker da partição, criando-o na primeira vez.
func (c *Consumer) dispatch(ctx context.Context, tp topicPartition, recs []*kgo.Record) {
	c.mu.Lock()
	w, ok := c.workers[tp]
	if !ok {
		w = newPartitionWorker(ctx, c, tp)
		c.workers[tp] = w
		go w.run()
		c.log.Info("consuming partition", "group", c.cfg.Group, "topic", tp.topic, "partition", tp.partition)
	}
	c.mu.Unlock()
	w.enqueue(recs)
}

// onPartitionsRevoked para os workers das partições revogadas. Cada um
// commita o que já processou antes de parar, para o novo dono continuar dali.
func (c *Consumer) onPartitionsRevoked(_ context.Context, _ *kgo.Client, revoked map[string][]int32) {
	if len(revoked) > 0 {
		c.log.Info("partitions revoked", "group", c.cfg.Group, "partitions", revoked)
	}
	c.stopWorkers(revoked, true)
}

// onPartitionsLost para os workers das partições perdidas (sessão expirada).
// Não commita: o commit já não vale para este membro.
func (c *Consumer) onPartitionsLost(_ context.Context, _ *kgo.Client, lost map[string][]int32) {
	if len(lost) > 0 {
		c.log.Warn("partitions lost", "group", c.cfg.Group, "partitions", lost)
	}
	c.stopWorkers(lost, false)
}

// stopWorkers para e espera os workers das partições dadas.
func (c *Consumer) stopWorkers(parts map[string][]int32, commit bool) {
	var stopped []*partitionWorker
	c.mu.Lock()
	for topic, ps := range parts {
		for _, p := range ps {
			tp := topicPartition{topic, p}
			if w, ok := c.workers[tp]; ok {
				delete(c.workers, tp)
				stopped = append(stopped, w)
			}
		}
	}
	c.mu.Unlock()
	stopWorkerList(stopped, commit)
}

// stopAllWorkers para e espera todos os workers, commitando o já processado.
func (c *Consumer) stopAllWorkers() {
	c.mu.Lock()
	stopped := make([]*partitionWorker, 0, len(c.workers))
	for tp, w := range c.workers {
		delete(c.workers, tp)
		stopped = append(stopped, w)
	}
	c.mu.Unlock()
	stopWorkerList(stopped, true)
}

func stopWorkerList(ws []*partitionWorker, commit bool) {
	for _, w := range ws {
		w.signalStop(commit)
	}
	for _, w := range ws {
		w.wait()
	}
}

// Ping verifica se algum broker responde.
func (c *Consumer) Ping(ctx context.Context) error {
	if err := c.cl.Ping(ctx); err != nil {
		return fmt.Errorf("messaging: ping brokers: %w", err)
	}
	return nil
}

// Close encerra o consumidor: interrompe o Run (se estiver rodando) e espera
// ele terminar e commitar o processado, sai do grupo e fecha as conexões. Pode
// ser chamado mais de uma vez. Não chame de dentro do handler.
func (c *Consumer) Close() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		done := c.runDone
		c.mu.Unlock()

		c.closeCancel()
		if done != nil {
			<-done
		}
		if c.cl != nil {
			// Com BlockRebalanceOnPoll, Close puro poderia travar esperando um
			// AllowRebalance que não virá mais.
			c.cl.CloseAllowingRebalance()
		}
		c.closeDLQ()
	})
}

// newMessage converte um registro do franz-go na mensagem do handler.
func newMessage(rec *kgo.Record) Message {
	return Message{
		Topic:     rec.Topic,
		Partition: rec.Partition,
		Offset:    rec.Offset,
		Key:       string(rec.Key),
		Value:     rec.Value,
		Headers:   headersFromKgo(rec.Headers),
		Timestamp: rec.Timestamp,
	}
}

// processRecord leva um registro até o fim: chama o handler, repete em erro
// transitório e envia à DLQ o que não tem jeito. Devolve true quando o registro
// foi resolvido (processado ou enviado à DLQ) e false se o ctx foi cancelado
// antes disso (o registro não pode ser commitado).
func (c *Consumer) processRecord(ctx context.Context, rec *kgo.Record) bool {
	msg := newMessage(rec)
	// O contexto remoto vem dos cabeçalhos, uma vez por registro: todas as
	// tentativas são irmãs, filhas do span do produtor.
	parent := extractTrace(ctx, msg.Headers)

	for attempt := 1; ; attempt++ {
		err := c.attempt(parent, msg, attempt)
		if err == nil {
			c.count(msg.Topic, resultOK)
			return true
		}
		if ctx.Err() != nil {
			c.log.Debug("message processing interrupted",
				"topic", msg.Topic, "partition", msg.Partition, "offset", msg.Offset, "error", err)
			return false
		}

		exhausted := c.cfg.MaxRetries > 0 && attempt > c.cfg.MaxRetries
		if IsPermanent(err) || exhausted {
			return c.deadLetter(ctx, rec, err, attempt)
		}

		c.count(msg.Topic, resultRetry)
		delay := retryDelay(c.cfg.RetryBackoff, maxRetryBackoff, attempt, jitterFrac())
		c.log.Warn("handler failed, will retry",
			"topic", msg.Topic, "partition", msg.Partition, "offset", msg.Offset, "key", msg.Key,
			"attempt", attempt, "retry_in", delay, "error", err)
		if !sleepCtx(ctx, delay) {
			return false
		}
	}
}

func (c *Consumer) count(topic, result string) {
	c.metrics.consumed.WithLabelValues(c.cfg.Service, topic, result).Inc()
}

// attempt chama o handler uma vez, dentro de um span consumer "<topic> process".
// Pânico do handler vira erro (transitório) em vez de derrubar o processo.
func (c *Consumer) attempt(parent context.Context, msg Message, attempt int) (err error) {
	ctx, span := c.tracer.Start(parent, msg.Topic+" process",
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("messaging.system", "kafka"),
			attribute.String("messaging.operation.type", "process"),
			attribute.String("messaging.destination.name", msg.Topic),
			attribute.String("messaging.destination.partition.id", strconv.Itoa(int(msg.Partition))),
			attribute.Int64("messaging.kafka.message.offset", msg.Offset),
			attribute.String("messaging.kafka.message.key", msg.Key),
			attribute.String("messaging.consumer.group.name", c.cfg.Group),
			attribute.Int("messaging.attempt", attempt),
		))
	start := time.Now()
	defer func() {
		c.metrics.duration.WithLabelValues(c.cfg.Service, msg.Topic).Observe(time.Since(start).Seconds())
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	defer func() {
		if r := recover(); r != nil {
			c.log.Error("handler panicked",
				"topic", msg.Topic, "partition", msg.Partition, "offset", msg.Offset,
				"panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			err = fmt.Errorf("handler panic: %v", r)
		}
	}()
	return c.handler(ctx, msg)
}

// deadLetter publica o registro na DLQ do tópico de origem. Só devolve true
// quando a DLQ confirmou: sem isso o registro não pode ser commitado. Se a
// publicação falhar, tenta de novo com backoff até dar certo ou o ctx acabar.
func (c *Consumer) deadLetter(ctx context.Context, rec *kgo.Record, cause error, attempts int) bool {
	for try := 1; ; try++ {
		err := c.dlq.produce(ctx, []*kgo.Record{newDLQRecord(rec, cause, attempts)})
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return false
		}
		delay := retryDelay(c.cfg.RetryBackoff, maxRetryBackoff, try, jitterFrac())
		c.log.Error("publish to dead letter queue failed, will retry",
			"topic", rec.Topic, "partition", rec.Partition, "offset", rec.Offset,
			"dlq_topic", contracts.DLQTopic(rec.Topic), "retry_in", delay, "error", err)
		if !sleepCtx(ctx, delay) {
			return false
		}
	}
	c.count(rec.Topic, resultDLQ)
	c.log.Error("message sent to dead letter queue",
		"topic", rec.Topic, "partition", rec.Partition, "offset", rec.Offset, "key", string(rec.Key),
		"dlq_topic", contracts.DLQTopic(rec.Topic), "attempts", attempts, "error", cause)
	return true
}

// newDLQRecord monta o registro da DLQ: mesma chave, valor e cabeçalhos do
// original, mais dlq_error e dlq_attempts (que substituem os de um eventual
// envio anterior à DLQ).
func newDLQRecord(rec *kgo.Record, cause error, attempts int) *kgo.Record {
	headers := make([]kgo.RecordHeader, 0, len(rec.Headers)+2)
	for _, h := range rec.Headers {
		if h.Key == contracts.KafkaHeaderError || h.Key == contracts.KafkaHeaderAttempts {
			continue
		}
		headers = append(headers, kgo.RecordHeader{Key: h.Key, Value: h.Value})
	}
	headers = append(headers,
		kgo.RecordHeader{Key: contracts.KafkaHeaderError, Value: []byte(truncateError(cause.Error()))},
		kgo.RecordHeader{Key: contracts.KafkaHeaderAttempts, Value: []byte(strconv.Itoa(attempts))},
	)
	return &kgo.Record{
		Topic:   contracts.DLQTopic(rec.Topic),
		Key:     rec.Key,
		Value:   rec.Value,
		Headers: headers,
	}
}

// truncateError corta a mensagem de erro em maxDLQErrorLen bytes sem partir um
// caractere UTF-8 ao meio.
func truncateError(s string) string {
	if len(s) <= maxDLQErrorLen {
		return s
	}
	s = s[:maxDLQErrorLen]
	for !utf8.ValidString(s) && len(s) > 0 {
		s = s[:len(s)-1]
	}
	return strings.TrimSpace(s) + "..."
}
