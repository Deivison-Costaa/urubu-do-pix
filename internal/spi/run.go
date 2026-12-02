package spi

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

const (
	// gaugeInterval é a frequência de atualização de spi_reserve_balance_cents.
	gaugeInterval = 2 * time.Second
	// topicsTimeout é quanto a subida espera o Redpanda aceitar a criação dos tópicos.
	topicsTimeout = 2 * time.Minute
)

// Topics devolve os tópicos que o SPI garante na subida: os que consome
// (pix.orders, pix.responses), os que produz (um pix.psp.<ISPB> por
// participante) e as DLQs dos que consome. Todos com 12 partições.
func Topics() []messaging.TopicSpec {
	names := []string{
		contracts.TopicOrders, contracts.TopicResponses,
		contracts.DLQTopic(contracts.TopicOrders), contracts.DLQTopic(contracts.TopicResponses),
	}
	for _, p := range contracts.Participants {
		names = append(names, contracts.PSPTopic(p.ISPB))
	}
	specs := make([]messaging.TopicSpec, len(names))
	for i, n := range names {
		specs[i] = messaging.TopicSpec{Name: n, ReplicationFactor: 1} // partições: messaging.DefaultPartitions()
	}
	return specs
}

// Run é o serviço SPI inteiro. Sobe, nesta ordem: banco (conexão, migrações,
// outbox/inbox), bootstrap das reservas, produtor Kafka, tópicos, e então os
// componentes, cada um em sua goroutine:
//
//   - relay da outbox (publica CreditRequest e SettlementNotice no Kafka);
//   - consumidor de pix.orders e pix.responses (grupo "spi");
//   - varredura de prazo;
//   - atualização periódica dos gauges;
//   - a API HTTP de auditoria.
//
// Se um componente falhar, o contexto é cancelado, os demais encerram e Run
// devolve o erro. Run só retorna depois de todos terminarem.
func Run(ctx context.Context, app *platform.App) error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	dbURL := platform.Env("DATABASE_URL", "")
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	brokers := platform.EnvList("KAFKA_BROKERS", nil)
	if len(brokers) == 0 {
		return errors.New("KAFKA_BROKERS is required")
	}
	log := app.Logger
	log.Info("spi configuring", "accept_timeout", cfg.AcceptTimeout.String(), "sweep_interval", cfg.SweepInterval.String(),
		"initial_reserves", len(cfg.Reserves), "brokers", brokers)

	// Enquanto a subida não termina, o /readyz responde 503: ninguém deve
	// mandar tráfego a um SPI sem reservas ou sem tópicos.
	var ready atomic.Bool
	app.Ops.AddReadiness("init", func(context.Context) error {
		if !ready.Load() {
			return errors.New("starting")
		}
		return nil
	})

	pool, err := db.Connect(ctx, dbURL, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := Migrate(ctx, pool); err != nil {
		return err
	}
	if _, err := Bootstrap(ctx, pool, cfg.Reserves, log); err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}

	producer, err := messaging.NewProducer(brokers, consumerName, log)
	if err != nil {
		return err
	}
	defer producer.Close()

	topicsCtx, cancelTopics := context.WithTimeout(ctx, topicsTimeout)
	err = messaging.EnsureTopics(topicsCtx, brokers, Topics()...)
	cancelTopics()
	if err != nil {
		return err
	}

	svc := NewService(pool, cfg, NewMetrics(app.Registry), log)
	relay := outbox.NewRelay(pool, producer, outbox.RelayConfig{
		Service:    consumerName,
		Logger:     log,
		Registerer: app.Registry,
	})
	consumer, err := messaging.NewConsumer(messaging.ConsumerConfig{
		Brokers: brokers,
		Group:   consumerName,
		Topics:  []string{contracts.TopicOrders, contracts.TopicResponses},
		Service: consumerName,
		// MaxRetries 0 = retry infinito: nesta fila vão ordens de dinheiro, e
		// é melhor travar a partição e alertar do que descartar uma mensagem.
		Logger:     log,
		Registerer: app.Registry,
	}, svc.HandleMessage)
	if err != nil {
		return err
	}
	defer consumer.Close()

	app.Ops.AddReadiness("db", db.Ping(pool))
	app.Ops.AddReadiness("kafka", producer.Ping)

	// Primeira leitura dos gauges já na subida (não espera o primeiro tick).
	if err := svc.UpdateReserveGauges(ctx); err != nil {
		log.Warn("cannot read reserve balances", "error", err.Error())
	}
	ready.Store(true)

	return runAll(ctx,
		component{"outbox relay", relay.Run},
		component{"consumer", consumer.Run},
		component{"deadline sweeper", func(ctx context.Context) error { return svc.RunSweeper(ctx, cfg.SweepInterval) }},
		component{"reserve gauges", func(ctx context.Context) error { return svc.RunReserveGauges(ctx, gaugeInterval) }},
		component{"http api", func(ctx context.Context) error {
			return app.ServeAPI(ctx, svc.Handler(app.RequirePeers("auditor", "tester")))
		}},
	)
}

// component é uma parte do serviço que roda até o contexto ser cancelado.
type component struct {
	name string
	run  func(ctx context.Context) error
}

// runAll executa os componentes, cada um numa goroutine. Quando um deles
// termina com erro, cancela o contexto dos outros; runAll espera todos
// terminarem e devolve o primeiro erro (nil se todos terminaram limpos).
func runAll(ctx context.Context, components ...component) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errc := make(chan error, len(components))
	var wg sync.WaitGroup
	for _, c := range components {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				errc <- fmt.Errorf("%s: %w", c.name, err)
				cancel()
			}
		}()
	}
	wg.Wait()

	select {
	case err := <-errc:
		return err
	default:
		return nil
	}
}

// UpdateReserveGauges lê as reservas (a soma dos shards de cada participante,
// num único comando, portanto de um instante só) e atualiza
// spi_reserve_balance_cents.
func (s *Service) UpdateReserveGauges(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, reserveBalancesSQL)
	if err != nil {
		return fmt.Errorf("read reserves: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			ispb    string
			balance int64
		)
		if err := rows.Scan(&ispb, &balance); err != nil {
			return fmt.Errorf("scan reserve: %w", err)
		}
		s.m.reserveBalance.WithLabelValues(ispb).Set(float64(balance))
	}
	return rows.Err()
}

// RunReserveGauges atualiza os gauges a cada interval até ctx terminar. Falhas
// são logadas e não derrubam o serviço (é só observabilidade).
func (s *Service) RunReserveGauges(ctx context.Context, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if err := s.UpdateReserveGauges(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("cannot update reserve gauges", "error", err.Error())
		}
	}
}
