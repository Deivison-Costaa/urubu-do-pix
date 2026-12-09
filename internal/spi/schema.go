package spi

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/outbox"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Migrate cria (ou atualiza) o esquema do SPI: as migrações embutidas e, em
// seguida, as tabelas outbox e inbox de pkg/outbox. É seguro chamar a cada
// subida e de várias instâncias ao mesmo tempo.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("open embedded migrations: %w", err)
	}
	if err := db.Migrate(ctx, pool, sub); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return outbox.EnsureSchema(ctx, pool)
}
