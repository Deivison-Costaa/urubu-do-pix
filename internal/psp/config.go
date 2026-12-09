package psp

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/resilience"
)

// maxSeedAccounts é o maior número de contas que o seed aceita: o account_id
// tem seis dígitos (%06d), então 999999 é o último identificador possível.
const maxSeedAccounts = 999999

// Config são as variáveis de ambiente do PSP (seção 8 dos contratos). O mesmo
// binário roda como psp-a, psp-b e psp-c: o que muda é só PSP_ISPB (e o banco).
type Config struct {
	ISPB        string
	Participant contracts.Participant // cadastro do ISPB: slug (a, b, c) e nome do serviço (psp-a)

	DatabaseURL  string
	KafkaBrokers []string

	SeedAccounts     int   // SEED_ACCOUNTS: quantas contas criar na primeira subida
	SeedBalanceCents int64 // SEED_BALANCE_CENTS: saldo inicial de cada conta

	DictURL                 string
	AntifraudeURL           string
	AntifraudeTLSServerName string        // vazio = usa o host da URL
	AntifraudeTimeout       time.Duration // timeout de CADA tentativa (o hedging pode fazer duas)
	AntifraudeHedgeDelay    time.Duration // quanto esperar antes de disparar a segunda tentativa

	// FraudFallbackLimitCents é o maior valor aprovado sem antifraude quando
	// ele está fora do ar (circuito aberto ou erro): acima disso, o pagamento
	// é recusado com FRAUD_CHECK_UNAVAILABLE.
	FraudFallbackLimitCents int64

	// Breaker é o circuit breaker do antifraude: parte de
	// resilience.DefaultBreakerConfig() e é sobrescrito pelas variáveis CB_*.
	// O OnStateChange é preenchido por NewAntifraudeClient.
	Breaker resilience.BreakerConfig
}

// LoadConfig lê a configuração do ambiente. Valores inválidos ou ausentes que
// são obrigatórios viram erro na subida, para que um engano de configuração
// não vire dinheiro no lugar errado.
func LoadConfig() (Config, error) {
	breaker := resilience.DefaultBreakerConfig()
	breaker.FailureRatio = platform.EnvFloat("CB_FAILURE_RATIO", breaker.FailureRatio)
	breaker.MinRequests = platform.EnvInt("CB_MIN_REQUESTS", breaker.MinRequests)
	breaker.Window = platform.EnvDuration("CB_WINDOW", breaker.Window)
	breaker.OpenTimeout = platform.EnvDuration("CB_OPEN_TIMEOUT", breaker.OpenTimeout)
	breaker.ConsecutiveFailures = platform.EnvInt("CB_CONSECUTIVE_FAILURES", breaker.ConsecutiveFailures)

	cfg := Config{
		ISPB:                    platform.Env("PSP_ISPB", ""),
		DatabaseURL:             platform.Env("DATABASE_URL", ""),
		KafkaBrokers:            platform.EnvList("KAFKA_BROKERS", nil),
		SeedAccounts:            platform.EnvInt("SEED_ACCOUNTS", 50),
		SeedBalanceCents:        platform.EnvInt64("SEED_BALANCE_CENTS", 1_000_000),
		DictURL:                 platform.Env("DICT_URL", ""),
		AntifraudeURL:           platform.Env("ANTIFRAUDE_URL", ""),
		AntifraudeTLSServerName: platform.Env("ANTIFRAUDE_TLS_SERVER_NAME", ""),
		AntifraudeTimeout:       platform.EnvDuration("ANTIFRAUDE_TIMEOUT", 300*time.Millisecond),
		AntifraudeHedgeDelay:    platform.EnvDuration("ANTIFRAUDE_HEDGE_DELAY", 80*time.Millisecond),
		FraudFallbackLimitCents: platform.EnvInt64("FRAUD_FALLBACK_LIMIT_CENTS", 100_000),
		Breaker:                 breaker,
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate confere a configuração e preenche Participant a partir do ISPB.
// Ela tem ponteiro como receptor porque completa o próprio cadastro.
func (c *Config) Validate() error {
	p, ok := contracts.ParticipantByISPB(c.ISPB)
	if !ok {
		return fmt.Errorf("invalid PSP_ISPB %q: not a known participant", c.ISPB)
	}
	c.Participant = p

	// Lista na ordem fixa para a mensagem de erro ser estável.
	var missing []string
	for _, v := range []struct{ name, value string }{
		{"DATABASE_URL", c.DatabaseURL},
		{"KAFKA_BROKERS", strings.Join(c.KafkaBrokers, "")},
		{"DICT_URL", c.DictURL},
		{"ANTIFRAUDE_URL", c.AntifraudeURL},
	} {
		if strings.TrimSpace(v.value) == "" {
			missing = append(missing, v.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}

	switch {
	case c.SeedAccounts < 0 || c.SeedAccounts > maxSeedAccounts:
		return fmt.Errorf("invalid SEED_ACCOUNTS %d: want 0..%d", c.SeedAccounts, maxSeedAccounts)
	case c.SeedBalanceCents < 0:
		return fmt.Errorf("invalid SEED_BALANCE_CENTS %d: must not be negative", c.SeedBalanceCents)
	case c.AntifraudeTimeout <= 0:
		return fmt.Errorf("invalid ANTIFRAUDE_TIMEOUT %s: must be positive", c.AntifraudeTimeout)
	case c.AntifraudeHedgeDelay < 0:
		return fmt.Errorf("invalid ANTIFRAUDE_HEDGE_DELAY %s: must not be negative", c.AntifraudeHedgeDelay)
	case c.FraudFallbackLimitCents < 0:
		return fmt.Errorf("invalid FRAUD_FALLBACK_LIMIT_CENTS %d: must not be negative", c.FraudFallbackLimitCents)
	}
	return c.validateBreaker()
}

func (c *Config) validateBreaker() error {
	b := c.Breaker
	// A negação também rejeita NaN.
	if !(b.FailureRatio > 0 && b.FailureRatio <= 1) {
		return fmt.Errorf("invalid CB_FAILURE_RATIO %v: want a value in (0, 1]", b.FailureRatio)
	}
	switch {
	case b.MinRequests < 1:
		return fmt.Errorf("invalid CB_MIN_REQUESTS %d: must be at least 1", b.MinRequests)
	case b.Window <= 0:
		return fmt.Errorf("invalid CB_WINDOW %s: must be positive", b.Window)
	case b.OpenTimeout <= 0:
		return fmt.Errorf("invalid CB_OPEN_TIMEOUT %s: must be positive", b.OpenTimeout)
	case b.ConsecutiveFailures < 0:
		return errors.New("invalid CB_CONSECUTIVE_FAILURES: must not be negative (0 disables the trigger)")
	}
	return nil
}

// ServiceName é o nome do serviço no Compose e o CN do certificado (psp-a);
// também é o campo Source dos envelopes que este PSP produz.
func (c Config) ServiceName() string { return c.Participant.Service }

// ConsumerGroup é o grupo Kafka do PSP e o nome do consumidor na inbox
// (seção 5 dos contratos: psp-<ISPB>).
func (c Config) ConsumerGroup() string { return "psp-" + c.ISPB }

// InboundTopic é o tópico por onde o SPI fala com este PSP.
func (c Config) InboundTopic() string { return contracts.PSPTopic(c.ISPB) }
