// Package dict implementa o DICT, o diretório de chaves Pix: guarda o vínculo
// chave -> (ISPB, conta, titular) no PostgreSQL, serve consultas por um
// cache-aside no Redis e protege o diretório contra varredura de chaves com um
// token bucket por pagador e por PSP.
package dict

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Run sobe o DICT e bloqueia até ctx ser cancelado. É o corpo de cmd/dict.
func Run(ctx context.Context, app *platform.App) error {
	cfg, err := LoadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// O readiness é registrado antes de conectar: até o banco responder e as
	// migrações terminarem, o /readyz tem que dizer "não pronto" (sem nenhuma
	// verificação registrada ele responderia 200).
	var ready atomic.Pointer[pgxpool.Pool]
	app.Ops.AddReadiness("postgres", func(ctx context.Context) error {
		pool := ready.Load()
		if pool == nil {
			return errors.New("database not ready yet")
		}
		return db.Ping(pool)(ctx)
	})
	// O Redis não entra no readiness de propósito: sem ele o DICT continua
	// útil (fail-open e consulta direto no banco).

	pool, err := db.Connect(ctx, cfg.DatabaseURL, app.Logger)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()

	migrations, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("embedded migrations: %w", err)
	}
	if err := db.Migrate(ctx, pool, migrations); err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	ready.Store(pool)

	rdb := redis.NewClient(&redis.Options{
		Addr:         cfg.RedisAddr,
		DialTimeout:  redisCallTimeout,
		ReadTimeout:  redisCallTimeout,
		WriteTimeout: redisCallTimeout,
		MaxRetries:   -1, // sem retry: falhou, o redisGuard decide; o fallback é o banco
	})
	defer func() { _ = rdb.Close() }()

	guard := newRedisGuard()
	srv := NewServer(Options{
		Config:     cfg,
		Store:      NewPgStore(pool),
		Cache:      NewRedisCache(rdb, cfg.CacheTTL, guard),
		Limiter:    NewRedisLimiter(rdb, guard),
		Registry:   app.Registry,
		TLSEnabled: app.Config.TLS.Enabled,
	})
	app.Logger.Info("dict ready",
		"cache_ttl", cfg.CacheTTL.String(),
		"payer_burst", cfg.PayerBurst, "payer_rate", cfg.PayerRate,
		"psp_burst", cfg.PSPBurst, "psp_rate", cfg.PSPRate, "miss_penalty", cfg.MissPenalty)

	return app.ServeAPI(ctx, srv.Handler(app.RequirePeers("psp-*", "tester")))
}
