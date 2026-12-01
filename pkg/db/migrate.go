package db

import (
	"context"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// migrationLockKey é a chave do pg_advisory_lock que serializa o Migrate entre
// instâncias do mesmo serviço (0x7572756275706978 = "urubupix" em ASCII). O
// lock vale por banco, e cada serviço tem o seu.
const migrationLockKey int64 = 0x7572756275706978

// migrationName reconhece "NNNN_nome.sql". Exatamente quatro dígitos, para que a
// ordem lexical coincida com a ordem numérica.
var migrationName = regexp.MustCompile(`^(\d{4})_.+\.sql$`)

type migration struct {
	version string // nome do arquivo sem ".sql", ex.: "0001_init"
	sql     string
}

// Migrate aplica as migrações SQL da raiz de fsys ao banco.
//
// Os arquivos devem se chamar "NNNN_nome.sql" e são aplicados em ordem
// lexical, cada um em sua própria transação, junto com o registro da versão em
// schema_migrations. Versões já registradas são ignoradas, então chamar Migrate
// a cada subida é seguro. Um pg_advisory_lock faz com que várias instâncias
// subindo ao mesmo tempo apliquem cada migração uma única vez (as demais
// esperam e depois não encontram nada a fazer).
//
// Como cada arquivo roda numa transação, ele não pode conter BEGIN/COMMIT nem
// comandos que proíbem transação (CREATE INDEX CONCURRENTLY). Arquivos que não
// terminam em ".sql" e diretórios são ignorados.
//
// Os serviços normalmente embutem as migrações no binário:
//
//	//go:embed migrations/*.sql
//	var migrationsFS embed.FS
//	sub, _ := fs.Sub(migrationsFS, "migrations")
//	err := db.Migrate(ctx, pool, sub)
func Migrate(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS) error {
	migrations, err := loadMigrations(fsys)
	if err != nil {
		return err
	}

	// Lock de sessão e migrações usam a mesma conexão dedicada.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for migrations: %w", err)
	}
	defer unlockAndRelease(ctx, conn)

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLockKey); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    text PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	applied, err := appliedVersions(ctx, conn)
	if err != nil {
		return err
	}

	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		if err := applyMigration(ctx, conn, m); err != nil {
			return err
		}
	}
	return nil
}

func appliedVersions(ctx context.Context, conn *pgxpool.Conn) (map[string]bool, error) {
	rows, err := conn.Query(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("list applied migrations: %w", err)
	}
	defer rows.Close()
	applied := make(map[string]bool)
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("scan applied migration: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list applied migrations: %w", err)
	}
	return applied, nil
}

func applyMigration(ctx context.Context, conn *pgxpool.Conn, m migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin migration %s: %w", m.version, err)
	}
	committed := false
	defer func() {
		if !committed {
			rollback(ctx, tx)
		}
	}()

	if _, err := tx.Exec(ctx, m.sql); err != nil {
		return fmt.Errorf("apply migration %s: %w", m.version, err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1)", m.version); err != nil {
		return fmt.Errorf("record migration %s: %w", m.version, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit migration %s: %w", m.version, err)
	}
	committed = true
	return nil
}

// unlockAndRelease solta o lock de sessão e devolve a conexão ao pool. Se não
// der para soltar o lock (conexão quebrada, contexto cancelado no meio de uma
// consulta), a conexão é fechada em vez de voltar ao pool com o lock preso;
// fechar a sessão também libera o lock no servidor.
func unlockAndRelease(ctx context.Context, conn *pgxpool.Conn) {
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", migrationLockKey); err != nil {
		_ = conn.Hijack().Close(unlockCtx)
		return
	}
	conn.Release()
}

// loadMigrations lê e valida as migrações de fsys, em ordem lexical.
func loadMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("read migrations: %w", err)
	}
	var migrations []migration
	seenNumber := make(map[string]string)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		match := migrationName.FindStringSubmatch(name)
		if match == nil {
			return nil, fmt.Errorf("invalid migration file name %q: want NNNN_name.sql", name)
		}
		if other, dup := seenNumber[match[1]]; dup {
			return nil, fmt.Errorf("duplicate migration number %s: %q and %q", match[1], other, name)
		}
		seenNumber[match[1]] = name

		body, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", name, err)
		}
		if strings.TrimSpace(string(body)) == "" {
			return nil, fmt.Errorf("empty migration file %q", name)
		}
		migrations = append(migrations, migration{
			version: strings.TrimSuffix(name, ".sql"),
			sql:     string(body),
		})
	}
	sort.Slice(migrations, func(i, j int) bool { return migrations[i].version < migrations[j].version })
	return migrations, nil
}
