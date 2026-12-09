package psp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/outbox"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// dictClientTimeout é o timeout total do cliente HTTP do DICT (o registro de
// chaves usa este; a consulta de um pagamento usa 1s por tentativa, por contexto).
const dictClientTimeout = 2 * time.Second

// Run sobe o PSP inteiro e bloqueia até o encerramento. É o corpo do
// platform.Run("psp", ...) de cmd/psp/main.go.
//
// Ordem de subida:
//
//	banco (conecta, migra, outbox/inbox) -> seed -> produtor Kafka -> tópicos
//	-> [relay da outbox | consumidor | registrador de chaves | API HTTP]
//
// O /readyz só fica verde quando o banco responde, o Kafka responde E todas as
// chaves Pix foram registradas no DICT: assim o `docker compose up --wait`
// só libera o ambiente quando o PSP está pronto de verdade para pagar.
func Run(ctx context.Context, app *platform.App) error {
	cfg, err := LoadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	logger := app.Logger.With("ispb", cfg.ISPB)
	logger.Info("psp configured",
		"name", cfg.Participant.Name, "seed_accounts", cfg.SeedAccounts,
		"fraud_fallback_limit_cents", cfg.FraudFallbackLimitCents,
		"antifraude_timeout", cfg.AntifraudeTimeout.String(), "antifraude_hedge_delay", cfg.AntifraudeHedgeDelay.String())

	// Enquanto a subida não termina o /readyz fica vermelho. Sem esta trava, ele
	// responderia "ok" (nenhuma verificação registrada ainda) durante a migração.
	var started atomic.Bool
	app.Ops.AddReadiness("startup", func(context.Context) error {
		if !started.Load() {
			return errors.New("starting up")
		}
		return nil
	})

	pool, err := db.Connect(ctx, cfg.DatabaseURL, logger)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := Migrate(ctx, pool); err != nil {
		return err
	}
	if _, err := Seed(ctx, pool, cfg, logger); err != nil {
		return err
	}

	producer, err := messaging.NewProducer(cfg.KafkaBrokers, cfg.ServiceName(), logger)
	if err != nil {
		return err
	}
	defer producer.Close()
	if err := messaging.EnsureTopics(ctx, cfg.KafkaBrokers,
		messaging.TopicSpec{Name: contracts.TopicOrders},
		messaging.TopicSpec{Name: contracts.TopicResponses},
		messaging.TopicSpec{Name: cfg.InboundTopic()},
		messaging.TopicSpec{Name: contracts.DLQTopic(cfg.InboundTopic())},
	); err != nil {
		return err
	}

	metrics := NewMetrics(app.Registry, cfg.ISPB)

	// "dict" é o nome (CN) no certificado do DICT. O antifraude é chamado
	// através do Toxiproxy, cujo host não está no certificado, por isso o
	// ServerName vem da configuração. O timeout do cliente HTTP é só uma rede
	// de segurança: o prazo de cada tentativa é o ANTIFRAUDE_TIMEOUT, por contexto.
	dictHTTP, err := app.HTTPClient("dict", dictClientTimeout)
	if err != nil {
		return err
	}
	fraudHTTP, err := app.HTTPClient(cfg.AntifraudeTLSServerName, 2*cfg.AntifraudeTimeout)
	if err != nil {
		return err
	}
	dict := NewDictClient(cfg.DictURL, dictHTTP)
	fraud := NewAntifraudeClient(cfg, fraudHTTP, metrics, logger)

	store := NewPGStore(pool, cfg.ISPB, cfg.ServiceName())
	service := NewService(cfg, store, dict, fraud, metrics)
	handler := NewHandler(cfg, service, store, NewAudit(pool, cfg.ISPB), app.RequirePeers)

	relay := outbox.NewRelay(pool, producer, outbox.RelayConfig{
		Service:    app.Config.ServiceName,
		Logger:     logger,
		Registerer: app.Registry,
	})
	consumer, err := messaging.NewConsumer(messaging.ConsumerConfig{
		Brokers:    cfg.KafkaBrokers,
		Group:      cfg.ConsumerGroup(),
		Topics:     []string{cfg.InboundTopic()},
		Service:    app.Config.ServiceName,
		Logger:     logger,
		Registerer: app.Registry,
	}, NewEventHandler(pool, cfg, metrics, logger).Handle)
	if err != nil {
		return err
	}
	defer consumer.Close()
	registrar := NewKeyRegistrar(pool, dict, cfg.ISPB, logger)

	app.Ops.AddReadiness("db", db.Ping(pool))
	app.Ops.AddReadiness("kafka", producer.Ping)
	app.Ops.AddReadiness("dict_keys", registrar.CheckRegistered)
	started.Store(true)

	return RunComponents(ctx,
		Component{"outbox relay", relay.Run},
		Component{"consumer", consumer.Run},
		Component{"key registrar", registrar.Run},
		Component{"http api", func(ctx context.Context) error { return app.ServeAPI(ctx, handler) }},
	)
}

// Component é uma parte do serviço que roda até o contexto ser cancelado.
type Component struct {
	Name string
	Run  func(ctx context.Context) error
}

// RunComponents roda os componentes em goroutines. Se um deles falhar (ou
// parar antes de o contexto ser cancelado, o que também é uma falha), cancela
// todos os outros, espera cada um terminar e devolve o primeiro erro. Um
// serviço que continua de pé com o relay da outbox morto, por exemplo,
// aceitaria pagamentos que nunca chegariam ao SPI.
func RunComponents(ctx context.Context, components ...Component) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for _, c := range components {
		wg.Go(func() {
			err := c.Run(ctx)
			if err == nil && ctx.Err() == nil {
				err = errors.New("stopped unexpectedly")
			}
			if err != nil && !(ctx.Err() != nil && errors.Is(err, context.Canceled)) {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", c.Name, err)
				}
				mu.Unlock()
			}
			cancel() // um componente que termina derruba os demais
		})
	}
	wg.Wait()
	return firstErr
}
