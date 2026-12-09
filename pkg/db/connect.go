package db

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// EnvMaxConns é a variável de ambiente que define o tamanho máximo do pool.
	EnvMaxConns = "DB_MAX_CONNS"
	// DefaultMaxConns é o tamanho do pool quando nem a variável nem a URL dizem outra coisa.
	DefaultMaxConns = 20
)

// Parâmetros do retry de Connect. São variáveis (e não constantes) só para os
// testes poderem encurtá-los.
var (
	connectTimeout        = 60 * time.Second // tempo total que Connect espera o banco responder
	connectAttemptTimeout = 5 * time.Second  // limite de cada tentativa de ping
	connectInitialBackoff = 250 * time.Millisecond
	connectMaxBackoff     = 3 * time.Second
)

// Connect cria o pool de conexões e só retorna quando o banco responde a um
// ping. Enquanto o banco não estiver pronto (típico na subida do Compose) tenta
// de novo com backoff exponencial, por até ~60s ou até ctx terminar.
//
// O tamanho máximo do pool vem da variável DB_MAX_CONNS (padrão 20); um
// parâmetro pool_max_conns na própria URL é respeitado quando a variável não
// está definida.
func Connect(ctx context.Context, url string, logger *slog.Logger) (*pgxpool.Pool, error) {
	if logger == nil {
		logger = slog.Default()
	}
	cfg, err := buildConfig(url, os.Getenv)
	if err != nil {
		return nil, err
	}
	// O pool conecta de forma preguiçosa: criar não falha se o banco estiver fora.
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create connection pool: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	backoff := connectInitialBackoff
	for attempt := 1; ; attempt++ {
		pingCtx, pingCancel := context.WithTimeout(ctx, connectAttemptTimeout)
		err = pool.Ping(pingCtx)
		pingCancel()
		if err == nil {
			if attempt > 1 {
				logger.Info("database is ready", "attempts", attempt)
			}
			return pool, nil
		}
		if ctx.Err() != nil {
			pool.Close()
			return nil, fmt.Errorf("connect to database: %w (last error: %w)", ctx.Err(), err)
		}
		logger.Warn("database not ready, retrying",
			"attempt", attempt, "retry_in", backoff.String(), "error", err)
		if !sleepCtx(ctx, backoff) {
			pool.Close()
			return nil, fmt.Errorf("connect to database: %w (last error: %w)", ctx.Err(), err)
		}
		backoff = min(backoff*2, connectMaxBackoff)
	}
}

// buildConfig interpreta a URL e aplica o tamanho do pool. Separado de Connect
// para ser testável sem banco.
// maxPoolConns limita DB_MAX_CONNS.
const maxPoolConns = 1000

func buildConfig(url string, getenv func(string) string) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if v := strings.TrimSpace(getenv(EnvMaxConns)); v != "" {
		n, err := strconv.Atoi(v)
		// Teto explícito: além de evitar estouro no int32 do pgxpool, nenhum
		// Postgres deste ambiente aceita mais que algumas centenas de conexões.
		if err != nil || n < 1 || n > maxPoolConns {
			return nil, fmt.Errorf("invalid %s %q: must be an integer between 1 and %d", EnvMaxConns, v, maxPoolConns)
		}
		cfg.MaxConns = int32(n) //nolint:gosec // n validado acima: 1..maxPoolConns
	} else if !strings.Contains(url, "pool_max_conns") {
		cfg.MaxConns = DefaultMaxConns
	}
	return cfg, nil
}
