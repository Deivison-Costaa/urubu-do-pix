package psp

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var configEnvKeys = []string{
	"PSP_ISPB", "DATABASE_URL", "KAFKA_BROKERS", "SEED_ACCOUNTS", "SEED_BALANCE_CENTS", "DICT_URL",
	"ANTIFRAUDE_URL", "ANTIFRAUDE_TLS_SERVER_NAME", "ANTIFRAUDE_TIMEOUT", "ANTIFRAUDE_HEDGE_DELAY",
	"FRAUD_FALLBACK_LIMIT_CENTS", "CB_FAILURE_RATIO", "CB_MIN_REQUESTS", "CB_WINDOW", "CB_OPEN_TIMEOUT",
	"CB_CONSECUTIVE_FAILURES",
}

// setEnv limpa as variáveis do PSP, aplica o mínimo obrigatório e depois env;
// t.Setenv restaura tudo no fim do teste.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, k := range configEnvKeys {
		t.Setenv(k, "")
	}
	base := map[string]string{
		"PSP_ISPB":       "00000002",
		"DATABASE_URL":   "postgres://u:p@db:5432/psp-b",
		"KAFKA_BROKERS":  "redpanda:9092, other:9092",
		"DICT_URL":       "https://dict:8443",
		"ANTIFRAUDE_URL": "https://toxiproxy:28443",
	}
	for k, v := range base {
		t.Setenv(k, v)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	setEnv(t, nil)

	cfg, err := LoadConfig()

	require.NoError(t, err)
	assert.Equal(t, "00000002", cfg.ISPB)
	assert.Equal(t, "b", cfg.Participant.Slug)
	assert.Equal(t, "psp-b", cfg.ServiceName())
	assert.Equal(t, "psp-00000002", cfg.ConsumerGroup())
	assert.Equal(t, "pix.psp.00000002", cfg.InboundTopic())
	assert.Equal(t, []string{"redpanda:9092", "other:9092"}, cfg.KafkaBrokers)
	assert.Equal(t, 50, cfg.SeedAccounts)
	assert.Equal(t, int64(1_000_000), cfg.SeedBalanceCents)
	assert.Equal(t, "", cfg.AntifraudeTLSServerName)
	assert.Equal(t, 300*time.Millisecond, cfg.AntifraudeTimeout)
	assert.Equal(t, 80*time.Millisecond, cfg.AntifraudeHedgeDelay)
	assert.Equal(t, int64(100_000), cfg.FraudFallbackLimitCents)
	assert.Equal(t, 0.5, cfg.Breaker.FailureRatio)
	assert.Equal(t, 10, cfg.Breaker.MinRequests)
	assert.Equal(t, 10*time.Second, cfg.Breaker.Window)
	assert.Equal(t, 5*time.Second, cfg.Breaker.OpenTimeout)
	assert.Equal(t, 5, cfg.Breaker.ConsecutiveFailures)
}

func TestLoadConfigOverrides(t *testing.T) {
	setEnv(t, map[string]string{
		"SEED_ACCOUNTS": "3", "SEED_BALANCE_CENTS": "999", "ANTIFRAUDE_TLS_SERVER_NAME": "antifraude",
		"ANTIFRAUDE_TIMEOUT": "1s", "ANTIFRAUDE_HEDGE_DELAY": "10ms", "FRAUD_FALLBACK_LIMIT_CENTS": "5",
		"CB_FAILURE_RATIO": "0.8", "CB_MIN_REQUESTS": "20", "CB_WINDOW": "30s", "CB_OPEN_TIMEOUT": "1s",
		"CB_CONSECUTIVE_FAILURES": "0",
	})

	cfg, err := LoadConfig()

	require.NoError(t, err)
	assert.Equal(t, 3, cfg.SeedAccounts)
	assert.Equal(t, int64(999), cfg.SeedBalanceCents)
	assert.Equal(t, "antifraude", cfg.AntifraudeTLSServerName)
	assert.Equal(t, time.Second, cfg.AntifraudeTimeout)
	assert.Equal(t, 10*time.Millisecond, cfg.AntifraudeHedgeDelay)
	assert.Equal(t, int64(5), cfg.FraudFallbackLimitCents)
	assert.Equal(t, 0.8, cfg.Breaker.FailureRatio)
	assert.Equal(t, 20, cfg.Breaker.MinRequests)
	assert.Equal(t, 30*time.Second, cfg.Breaker.Window)
	assert.Equal(t, time.Second, cfg.Breaker.OpenTimeout)
	assert.Equal(t, 0, cfg.Breaker.ConsecutiveFailures)
}

func TestLoadConfigErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"ISPB ausente", map[string]string{"PSP_ISPB": ""}, "PSP_ISPB"},
		{"ISPB desconhecido", map[string]string{"PSP_ISPB": "99999999"}, "not a known participant"},
		{"sem banco", map[string]string{"DATABASE_URL": ""}, "DATABASE_URL"},
		{"sem kafka", map[string]string{"KAFKA_BROKERS": " , "}, "KAFKA_BROKERS"},
		{"sem dict", map[string]string{"DICT_URL": ""}, "DICT_URL"},
		{"sem antifraude", map[string]string{"ANTIFRAUDE_URL": ""}, "ANTIFRAUDE_URL"},
		{"seed negativo", map[string]string{"SEED_ACCOUNTS": "-1"}, "SEED_ACCOUNTS"},
		{"seed grande demais", map[string]string{"SEED_ACCOUNTS": "1000000"}, "SEED_ACCOUNTS"},
		{"saldo negativo", map[string]string{"SEED_BALANCE_CENTS": "-1"}, "SEED_BALANCE_CENTS"},
		{"timeout zero", map[string]string{"ANTIFRAUDE_TIMEOUT": "0s"}, "ANTIFRAUDE_TIMEOUT"},
		{"hedge negativo", map[string]string{"ANTIFRAUDE_HEDGE_DELAY": "-1ms"}, "ANTIFRAUDE_HEDGE_DELAY"},
		{"limite negativo", map[string]string{"FRAUD_FALLBACK_LIMIT_CENTS": "-1"}, "FRAUD_FALLBACK_LIMIT_CENTS"},
		{"razão zero", map[string]string{"CB_FAILURE_RATIO": "0"}, "CB_FAILURE_RATIO"},
		{"razão maior que 1", map[string]string{"CB_FAILURE_RATIO": "1.5"}, "CB_FAILURE_RATIO"},
		{"min requests zero", map[string]string{"CB_MIN_REQUESTS": "0"}, "CB_MIN_REQUESTS"},
		{"janela negativa", map[string]string{"CB_WINDOW": "-1s"}, "CB_WINDOW"},
		{"open timeout zero", map[string]string{"CB_OPEN_TIMEOUT": "0s"}, "CB_OPEN_TIMEOUT"},
		{"consecutivas negativas", map[string]string{"CB_CONSECUTIVE_FAILURES": "-1"}, "CB_CONSECUTIVE_FAILURES"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.env)
			_, err := LoadConfig()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestSeedNaming(t *testing.T) {
	assert.Equal(t, "000001", SeedAccountID(1))
	assert.Equal(t, "000050", SeedAccountID(50))
	assert.Equal(t, "cliente-a-001", SeedOwnerID("a", 1))
	assert.Equal(t, "cliente-c-050", SeedOwnerID("c", 50))
	assert.Equal(t, "Cliente A 001", SeedOwnerName("a", 1))
	assert.Equal(t, "Cliente B 042", SeedOwnerName("b", 42))
	assert.Equal(t, "cliente-a-001@urubu.pix", SeedPixKey("cliente-a-001"))
}

func TestRunComponentsCancelsEveryoneWhenOneFails(t *testing.T) {
	boom := errors.New("boom")
	stopped := make(chan string, 2)
	waiter := func(name string) Component {
		return Component{Name: name, Run: func(ctx context.Context) error {
			<-ctx.Done()
			stopped <- name
			return ctx.Err() // devolver Canceled depois do cancelamento não é falha
		}}
	}

	err := RunComponents(context.Background(),
		waiter("a"), waiter("b"),
		Component{Name: "bad", Run: func(context.Context) error { return boom }},
	)

	require.ErrorIs(t, err, boom)
	assert.Contains(t, err.Error(), "bad")
	assert.ElementsMatch(t, []string{"a", "b"}, []string{<-stopped, <-stopped})
}

func TestRunComponentsTreatsUnexpectedStopAsFailure(t *testing.T) {
	err := RunComponents(context.Background(),
		Component{Name: "quitter", Run: func(context.Context) error { return nil }},
		Component{Name: "other", Run: func(ctx context.Context) error { <-ctx.Done(); return nil }},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "quitter: stopped unexpectedly")
}

func TestRunComponentsCleanShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunComponents(ctx, Component{Name: "x", Run: func(ctx context.Context) error { <-ctx.Done(); return nil }})
	}()
	cancel()

	select {
	case err := <-done:
		assert.NoError(t, err, "encerramento pedido de fora não é erro")
	case <-time.After(5 * time.Second):
		t.Fatal("RunComponents did not return")
	}
}
