//go:build integration

package db

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
)

func TestMain(m *testing.M) { os.Exit(dbtest.RunMain(m)) }

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func scalar[T any](t *testing.T, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	require.NoError(t, pool.QueryRow(context.Background(), sql, args...).Scan(&v))
	return v
}

func versions(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT version FROM schema_migrations ORDER BY version")
	require.NoError(t, err)
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return got
}

func mapFS(files map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{}
	for name, body := range files {
		fsys[name] = &fstest.MapFile{Data: []byte(body)}
	}
	return fsys
}

// ---- Connect e Ping ----

func TestConnectAndPing(t *testing.T) {
	dbURL := dbtest.URL(t)

	t.Setenv("DB_MAX_CONNS", "")
	pool, err := Connect(ctxT(t), dbURL, nil)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	assert.EqualValues(t, 20, pool.Config().MaxConns, "padrão sem DB_MAX_CONNS")
	require.NoError(t, Ping(pool)(ctxT(t)))

	t.Setenv("DB_MAX_CONNS", "3")
	small, err := Connect(ctxT(t), dbURL, nil)
	require.NoError(t, err)
	t.Cleanup(small.Close)
	assert.EqualValues(t, 3, small.Config().MaxConns)

	small.Close()
	assert.Error(t, Ping(small)(ctxT(t)), "pool fechado não está pronto")
}

// flakyProxy é um proxy TCP que derruba as conexões até open() ser chamado,
// simulando um banco que ainda está subindo.
type flakyProxy struct {
	addr     string
	attempts atomic.Int64
	ready    atomic.Bool
}

func (p *flakyProxy) open() { p.ready.Store(true) }

func startFlakyProxy(t *testing.T, target string) *flakyProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &flakyProxy{addr: ln.Addr().String()}

	var mu sync.Mutex
	var conns []net.Conn
	track := func(c ...net.Conn) {
		mu.Lock()
		conns = append(conns, c...)
		mu.Unlock()
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.attempts.Add(1)
			if !p.ready.Load() {
				_ = c.Close()
				continue
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			track(c, up)
			go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
			go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return p
}

func TestConnectRetriesUntilDatabaseIsUp(t *testing.T) {
	u, err := url.Parse(dbtest.URL(t))
	require.NoError(t, err)
	proxy := startFlakyProxy(t, u.Host)
	u.Host = proxy.addr

	fastConnect(t, 30*time.Second)
	connectInitialBackoff, connectMaxBackoff = 50*time.Millisecond, 100*time.Millisecond

	const downtime = 800 * time.Millisecond
	time.AfterFunc(downtime, proxy.open)

	start := time.Now()
	pool, err := Connect(ctxT(t), u.String(), nil)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	assert.GreaterOrEqual(t, time.Since(start), downtime-100*time.Millisecond, "só conecta depois que o banco responde")
	assert.GreaterOrEqual(t, proxy.attempts.Load(), int64(2), "houve tentativas fracassadas antes")
	require.NoError(t, pool.Ping(ctxT(t)))
}

// ---- Migrate ----

func TestMigrateAppliesInOrderAndIsIdempotent(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx := ctxT(t)
	files := map[string]string{
		// a ordem lexical importa: 0002 só funciona depois de 0001
		"0002_seed.sql":   "INSERT INTO items (name) VALUES ('a'), ('b');",
		"0001_schema.sql": "CREATE TABLE items (id serial PRIMARY KEY, name text NOT NULL);",
	}
	require.NoError(t, Migrate(ctx, pool, mapFS(files)))
	assert.Equal(t, []string{"0001_schema", "0002_seed"}, versions(t, pool))
	assert.EqualValues(t, 2, scalar[int64](t, pool, "SELECT count(*) FROM items"))

	appliedAt := scalar[time.Time](t, pool, "SELECT applied_at FROM schema_migrations WHERE version = '0002_seed'")

	// Segunda chamada: nada muda (o seed não roda de novo).
	require.NoError(t, Migrate(ctx, pool, mapFS(files)))
	assert.Equal(t, []string{"0001_schema", "0002_seed"}, versions(t, pool))
	assert.EqualValues(t, 2, scalar[int64](t, pool, "SELECT count(*) FROM items"))
	assert.True(t, appliedAt.Equal(scalar[time.Time](t, pool, "SELECT applied_at FROM schema_migrations WHERE version = '0002_seed'")))

	// Uma migração nova entra sozinha.
	files["0003_more.sql"] = "INSERT INTO items (name) VALUES ('c');"
	require.NoError(t, Migrate(ctx, pool, mapFS(files)))
	assert.Equal(t, []string{"0001_schema", "0002_seed", "0003_more"}, versions(t, pool))
	assert.EqualValues(t, 3, scalar[int64](t, pool, "SELECT count(*) FROM items"))
}

func TestMigrateWithSubFS(t *testing.T) {
	pool := dbtest.Pool(t)
	embedded := mapFS(map[string]string{
		"migrations/0001_init.sql": "CREATE TABLE t (id int);",
		"outro/0002_nao.sql":       "CREATE TABLE nao (id int);",
	})
	sub, err := fs.Sub(embedded, "migrations")
	require.NoError(t, err)
	require.NoError(t, Migrate(ctxT(t), pool, sub))
	assert.Equal(t, []string{"0001_init"}, versions(t, pool))
}

func TestMigrateFailureRollsBackOnlyThatMigration(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx := ctxT(t)
	files := map[string]string{
		"0001_ok.sql":   "CREATE TABLE ok (id int);",
		"0002_bad.sql":  "CREATE TABLE half (id int); SELECT 1/0;",
		"0003_late.sql": "CREATE TABLE late (id int);",
	}
	err := Migrate(ctx, pool, mapFS(files))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "0002_bad")

	assert.Equal(t, []string{"0001_ok"}, versions(t, pool), "a anterior fica, a falha e as seguintes não")
	assert.Nil(t, scalar[*string](t, pool, "SELECT to_regclass('half')::text"), "a transação da migração falha foi desfeita por inteiro")
	assert.Nil(t, scalar[*string](t, pool, "SELECT to_regclass('late')::text"))

	// Corrigida a migração, a próxima subida segue de onde parou.
	files["0002_bad.sql"] = "CREATE TABLE half (id int);"
	require.NoError(t, Migrate(ctx, pool, mapFS(files)))
	assert.Equal(t, []string{"0001_ok", "0002_bad", "0003_late"}, versions(t, pool))
}

func TestMigrateConcurrentInstances(t *testing.T) {
	dbURL := dbtest.URL(t)
	pools := []*pgxpool.Pool{dbtest.PoolFor(t, dbURL), dbtest.PoolFor(t, dbURL), dbtest.PoolFor(t, dbURL)}
	files := mapFS(map[string]string{
		// Sem o lock, a segunda instância esbarraria em "table already exists" ou duplicaria a linha.
		"0001_runs.sql": "CREATE TABLE runs (id serial PRIMARY KEY, who text NOT NULL);",
		"0002_slow.sql": "SELECT pg_sleep(0.3); INSERT INTO runs (who) VALUES ('m2');",
		"0003_fast.sql": "INSERT INTO runs (who) VALUES ('m3');",
	})

	ctx := ctxT(t)
	const perPool = 3
	errs := make(chan error, perPool*len(pools))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, p := range pools {
		for range perPool {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs <- Migrate(ctx, p, files)
			}()
		}
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	assert.Equal(t, []string{"0001_runs", "0002_slow", "0003_fast"}, versions(t, pools[0]))
	assert.EqualValues(t, 2, scalar[int64](t, pools[0], "SELECT count(*) FROM runs"), "cada migração rodou uma única vez")
}

func TestMigrateStopsWaitingForLockWhenContextEnds(t *testing.T) {
	pool := dbtest.Pool(t)
	files := mapFS(map[string]string{"0001_init.sql": "CREATE TABLE t (id int);"})

	// Outra "instância" segura o lock.
	holder, err := pool.Acquire(ctxT(t))
	require.NoError(t, err)
	_, err = holder.Exec(ctxT(t), "SELECT pg_advisory_lock($1)", migrationLockKey)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = Migrate(ctx, pool, files)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 10*time.Second)

	// Solta o lock; o pool continua saudável e a migração agora passa.
	_, err = holder.Exec(ctxT(t), "SELECT pg_advisory_unlock($1)", migrationLockKey)
	require.NoError(t, err)
	holder.Release()
	require.NoError(t, Migrate(ctxT(t), pool, files))
	assert.Equal(t, []string{"0001_init"}, versions(t, pool))

	// Nenhuma conexão do pool ficou com o lock preso.
	assert.EqualValues(t, 0, scalar[int64](t, pool, "SELECT count(*) FROM pg_locks WHERE locktype = 'advisory'"))
}

// ---- WithTx ----

func TestWithTxCommitsAndRollsBack(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx := ctxT(t)
	_, err := pool.Exec(ctx, "CREATE TABLE t (v int)")
	require.NoError(t, err)

	require.NoError(t, WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO t (v) VALUES (1)")
		return err
	}))
	assert.EqualValues(t, 1, scalar[int64](t, pool, "SELECT count(*) FROM t"))

	boom := errors.New("boom")
	err = WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO t (v) VALUES (2)"); err != nil {
			return err
		}
		return boom
	})
	assert.Same(t, boom, err)
	assert.EqualValues(t, 1, scalar[int64](t, pool, "SELECT count(*) FROM t"), "o insert do rollback não persiste")

	assert.Panics(t, func() {
		_ = WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, "INSERT INTO t (v) VALUES (3)")
			panic("kaboom")
		})
	})
	assert.EqualValues(t, 1, scalar[int64](t, pool, "SELECT count(*) FROM t"), "pânico também desfaz")
	assert.EqualValues(t, 0, pool.Stat().AcquiredConns(), "nenhuma conexão ficou presa")
}

func TestWithTxRetriesServerSideSerializationFailure(t *testing.T) {
	fastBackoff(t)
	pool := dbtest.Pool(t)
	ctx := ctxT(t)
	_, err := pool.Exec(ctx, "CREATE TABLE t (v int)")
	require.NoError(t, err)

	attempts := 0
	err = WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		attempts++
		if _, err := tx.Exec(ctx, "INSERT INTO t (v) VALUES ($1)", attempts); err != nil {
			return err
		}
		if attempts < 3 {
			// O servidor devolve um 40001 de verdade.
			_, err := tx.Exec(ctx, `DO $$ BEGIN RAISE EXCEPTION 'conflict' USING ERRCODE = '40001'; END $$`)
			return err
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 3, attempts)
	assert.EqualValues(t, 1, scalar[int64](t, pool, "SELECT count(*) FROM t"), "só a última tentativa persistiu")
	assert.EqualValues(t, 3, scalar[int64](t, pool, "SELECT v FROM t"))
}

func TestWithTxRetriesRealDeadlock(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx := ctxT(t)
	_, err := pool.Exec(ctx, "CREATE TABLE acc (id int PRIMARY KEY, v int NOT NULL); INSERT INTO acc VALUES (1, 0), (2, 0)")
	require.NoError(t, err)

	var calls atomic.Int64
	var barrier sync.WaitGroup
	barrier.Add(2)

	worker := func(first, second int) error {
		firstAttempt := true
		return WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
			calls.Add(1)
			if _, err := tx.Exec(ctx, "UPDATE acc SET v = v + 1 WHERE id = $1", first); err != nil {
				return err
			}
			if firstAttempt {
				firstAttempt = false
				barrier.Done()
				barrier.Wait() // as duas já seguram a primeira linha: o próximo UPDATE cruza e dá deadlock
			}
			_, err := tx.Exec(ctx, "UPDATE acc SET v = v + 1 WHERE id = $1", second)
			return err
		})
	}

	errs := make(chan error, 2)
	go func() { errs <- worker(1, 2) }()
	go func() { errs <- worker(2, 1) }()
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)

	assert.GreaterOrEqual(t, calls.Load(), int64(3), "uma das transações foi refeita após o deadlock")
	assert.EqualValues(t, 2, scalar[int64](t, pool, "SELECT v FROM acc WHERE id = 1"))
	assert.EqualValues(t, 2, scalar[int64](t, pool, "SELECT v FROM acc WHERE id = 2"))
}

func TestWithTxOptionsRetriesSerializationConflict(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx := ctxT(t)
	_, err := pool.Exec(ctx, "CREATE TABLE t (v int)")
	require.NoError(t, err)

	var calls atomic.Int64
	var barrier sync.WaitGroup
	barrier.Add(2)

	// Cada transação lê o total de linhas e insere o valor lido. Com as duas
	// lendo antes de qualquer escrita (write skew), o SERIALIZABLE aborta uma.
	worker := func() error {
		firstAttempt := true
		return WithTxOptions(ctx, pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(ctx context.Context, tx pgx.Tx) error {
			calls.Add(1)
			var n int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil {
				return err
			}
			if firstAttempt {
				firstAttempt = false
				barrier.Done()
				barrier.Wait()
			}
			_, err := tx.Exec(ctx, "INSERT INTO t (v) VALUES ($1)", n)
			return err
		})
	}

	errs := make(chan error, 2)
	go func() { errs <- worker() }()
	go func() { errs <- worker() }()
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)

	assert.GreaterOrEqual(t, calls.Load(), int64(3), "uma das transações foi refeita")
	rows, err := pool.Query(ctx, "SELECT v FROM t ORDER BY v")
	require.NoError(t, err)
	got, err := pgx.CollectRows(rows, pgx.RowTo[int])
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1}, got, "a refeita enxergou a linha da outra")
}

func TestIsUniqueViolationAgainstServer(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx := ctxT(t)
	_, err := pool.Exec(ctx, "CREATE TABLE u (id int PRIMARY KEY, name text NOT NULL)")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "INSERT INTO u VALUES (1, 'a')")
	require.NoError(t, err)

	_, err = pool.Exec(ctx, "INSERT INTO u VALUES (1, 'b')")
	require.Error(t, err)
	assert.True(t, IsUniqueViolation(err))

	_, err = pool.Exec(ctx, "INSERT INTO u VALUES (2, NULL)")
	require.Error(t, err)
	assert.False(t, IsUniqueViolation(err), "violação de NOT NULL é outra coisa")
}
