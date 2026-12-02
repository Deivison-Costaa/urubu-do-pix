package psp

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/outbox"
)

// As migrações vão dentro do binário (go:embed): o contêiner não precisa de
// arquivos soltos e a versão do esquema sempre acompanha a versão do código.
//
//go:embed migrations/*.sql
var migrationsFS embed.FS

// Migrate prepara o banco do PSP: aplica as migrações do esquema e depois cria
// as tabelas outbox e inbox da pkg/outbox. É seguro chamar a cada subida.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("embedded migrations: %w", err)
	}
	if err := db.Migrate(ctx, pool, sub); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// A outbox/inbox não é uma migração nossa: a pkg/outbox é dona do esquema
	// dela e o cria de forma idempotente.
	return outbox.EnsureSchema(ctx, pool)
}
