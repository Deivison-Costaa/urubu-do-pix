// Package dbtest sobe um PostgreSQL descartável (Testcontainers) para os testes
// de integração. Um único contêiner é compartilhado por todos os testes do
// binário de teste, e cada teste recebe um banco novo e vazio dentro dele.
//
// Uso típico, num arquivo com a build tag integration:
//
//	func TestMain(m *testing.M) { os.Exit(dbtest.RunMain(m)) }
//
//	func TestAlgo(t *testing.T) {
//		pool := dbtest.Pool(t)
//		...
//	}
//
// Este pacote só deve ser importado por testes. Se o Ryuk do Testcontainers
// causar problemas no Windows, defina TESTCONTAINERS_RYUK_DISABLED=true (RunMain
// já termina o contêiner ao fim da execução).
package dbtest

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

// Image é a imagem do PostgreSQL usada nos testes (a mesma do Compose).
const Image = "postgres:18.6-alpine"

var (
	startOnce sync.Once
	container *postgres.PostgresContainer
	adminURL  string
	startErr  error
	dbSeq     atomic.Int64
)

func start() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	container, startErr = postgres.Run(ctx, Image,
		// Substitui o comando padrão do módulo para subir o limite de conexões:
		// vários testes mantêm pools abertos ao mesmo tempo.
		testcontainers.WithCmd("postgres", "-c", "fsync=off", "-c", "max_connections=500"),
		postgres.BasicWaitStrategies(),
	)
	if startErr != nil {
		startErr = fmt.Errorf("start postgres container: %w", startErr)
		return
	}
	adminURL, startErr = container.ConnectionString(ctx, "sslmode=disable")
	if startErr != nil {
		startErr = fmt.Errorf("postgres connection string: %w", startErr)
	}
}

// RunMain executa os testes e depois termina o contêiner compartilhado. Use em
// TestMain: os.Exit(dbtest.RunMain(m)).
func RunMain(m *testing.M) int {
	code := m.Run()
	Terminate()
	return code
}

// Terminate para e remove o contêiner compartilhado, se ele chegou a subir.
func Terminate() {
	if container == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = container.Terminate(ctx)
	container = nil
}

// URL cria um banco novo e vazio no contêiner compartilhado e devolve a URL de
// conexão. O banco não é removido ao fim do teste (o contêiner inteiro é).
func URL(t testing.TB) string {
	t.Helper()
	startOnce.Do(start)
	if startErr != nil {
		t.Fatalf("dbtest: %v", startErr)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatalf("dbtest: connect admin: %v", err)
	}
	defer admin.Close(ctx)

	name := fmt.Sprintf("t%d", dbSeq.Add(1))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("dbtest: create database: %v", err)
	}

	u, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("dbtest: parse url: %v", err)
	}
	u.Path = "/" + name
	return u.String()
}

// Pool cria um banco novo e vazio e devolve um pool conectado a ele, fechado
// automaticamente ao fim do teste.
func Pool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	return PoolFor(t, URL(t))
}

// PoolFor abre um pool (até 20 conexões) para a URL informada, fechado ao fim
// do teste. Útil para simular várias instâncias de um serviço sobre o mesmo
// banco.
func PoolFor(t testing.TB, dbURL string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		t.Fatalf("dbtest: parse pool config: %v", err)
	}
	cfg.MaxConns = 20
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("dbtest: create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("dbtest: ping: %v", err)
	}
	return pool
}
