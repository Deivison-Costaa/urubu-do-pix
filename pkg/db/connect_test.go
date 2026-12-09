package db

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestBuildConfigMaxConns(t *testing.T) {
	const url = "postgres://u:p@localhost:5432/app?sslmode=disable"

	cfg, err := buildConfig(url, envFrom(nil))
	require.NoError(t, err)
	assert.EqualValues(t, 20, cfg.MaxConns, "padrão")

	cfg, err = buildConfig(url, envFrom(map[string]string{"DB_MAX_CONNS": "7"}))
	require.NoError(t, err)
	assert.EqualValues(t, 7, cfg.MaxConns, "variável de ambiente")

	cfg, err = buildConfig(url+"&pool_max_conns=11", envFrom(nil))
	require.NoError(t, err)
	assert.EqualValues(t, 11, cfg.MaxConns, "parâmetro da URL quando a variável não existe")

	cfg, err = buildConfig(url+"&pool_max_conns=11", envFrom(map[string]string{"DB_MAX_CONNS": "3"}))
	require.NoError(t, err)
	assert.EqualValues(t, 3, cfg.MaxConns, "a variável vence a URL")
}

func TestBuildConfigErrors(t *testing.T) {
	const url = "postgres://u:p@localhost:5432/app"
	for _, bad := range []string{"abc", "0", "-4", "1.5"} {
		_, err := buildConfig(url, envFrom(map[string]string{"DB_MAX_CONNS": bad}))
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "DB_MAX_CONNS")
	}
	_, err := buildConfig("://not a url", envFrom(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parse database url")
}

// closedPort devolve um endereço local onde nada escuta.
func closedPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

func fastConnect(t *testing.T, total time.Duration) {
	t.Helper()
	oldT, oldA, oldI, oldM := connectTimeout, connectAttemptTimeout, connectInitialBackoff, connectMaxBackoff
	connectTimeout, connectAttemptTimeout = total, time.Second
	connectInitialBackoff, connectMaxBackoff = 10*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() {
		connectTimeout, connectAttemptTimeout, connectInitialBackoff, connectMaxBackoff = oldT, oldA, oldI, oldM
	})
}

func TestConnectGivesUpWhenDatabaseNeverAnswers(t *testing.T) {
	fastConnect(t, 400*time.Millisecond)
	url := "postgres://u:p@" + closedPort(t) + "/app?sslmode=disable"

	start := time.Now()
	pool, err := Connect(context.Background(), url, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.Error(t, err)
	assert.Nil(t, pool)
	assert.Contains(t, err.Error(), "connect to database")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestConnectStopsWhenContextIsCancelled(t *testing.T) {
	fastConnect(t, time.Minute)
	url := "postgres://u:p@" + closedPort(t) + "/app?sslmode=disable"

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Connect(ctx, url, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestConnectRejectsInvalidMaxConnsEnv(t *testing.T) {
	t.Setenv("DB_MAX_CONNS", "muitas")
	_, err := Connect(context.Background(), "postgres://u:p@127.0.0.1:1/app", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DB_MAX_CONNS")
}
