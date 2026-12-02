package spi

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Valores padrão da configuração.
const (
	DefaultAcceptTimeout = 10 * time.Second
	DefaultSweepInterval = time.Second
)

// Reserve é o saldo inicial da conta de reserva de um banco.
type Reserve struct {
	ISPB         string
	BalanceCents int64
}

// Config é a configuração específica do SPI (a comum, como DATABASE_URL e
// KAFKA_BROKERS, é lida por Run).
type Config struct {
	// Reserves são as reservas criadas no bootstrap (SPI_INITIAL_RESERVES),
	// ordenadas por ISPB. Só valem na primeira subida: depois disso o que
	// manda é o que está gravado no banco.
	Reserves []Reserve
	// AcceptTimeout é o prazo que o recebedor tem para responder ao
	// CreditRequest (SPI_ACCEPT_TIMEOUT).
	AcceptTimeout time.Duration
	// SweepInterval é o intervalo da varredura de prazos vencidos
	// (SPI_SWEEP_INTERVAL).
	SweepInterval time.Duration
}

// LoadConfig lê SPI_INITIAL_RESERVES, SPI_ACCEPT_TIMEOUT e SPI_SWEEP_INTERVAL
// do ambiente.
func LoadConfig() (Config, error) {
	reserves, err := ParseReserves(platform.Env("SPI_INITIAL_RESERVES", ""))
	if err != nil {
		return Config{}, fmt.Errorf("SPI_INITIAL_RESERVES: %w", err)
	}
	cfg := Config{
		Reserves:      reserves,
		AcceptTimeout: platform.EnvDuration("SPI_ACCEPT_TIMEOUT", DefaultAcceptTimeout),
		SweepInterval: platform.EnvDuration("SPI_SWEEP_INTERVAL", DefaultSweepInterval),
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) validate() error {
	if c.AcceptTimeout <= 0 {
		return fmt.Errorf("SPI_ACCEPT_TIMEOUT must be positive, got %s", c.AcceptTimeout)
	}
	if c.SweepInterval <= 0 {
		return fmt.Errorf("SPI_SWEEP_INTERVAL must be positive, got %s", c.SweepInterval)
	}
	return nil
}

// ParseReserves interpreta "ISPB:centavos,ISPB:centavos,...", por exemplo
// "00000001:50000000,00000002:50000000". O texto vazio devolve nil (nada
// configurado). Cada ISPB precisa existir em contracts.Participants e não
// pode repetir, os valores não podem ser negativos e a soma precisa caber em
// int64. O resultado vem ordenado por ISPB.
func ParseReserves(s string) ([]Reserve, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var (
		out   []Reserve
		seen  = make(map[string]bool)
		total int64
	)
	for _, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		ispb, amount, ok := strings.Cut(item, ":")
		ispb, amount = strings.TrimSpace(ispb), strings.TrimSpace(amount)
		if !ok || ispb == "" || amount == "" {
			return nil, fmt.Errorf("invalid reserve %q: want ISPB:cents", item)
		}
		if _, known := contracts.ParticipantByISPB(ispb); !known {
			return nil, fmt.Errorf("invalid reserve %q: unknown participant ISPB %q", item, ispb)
		}
		if seen[ispb] {
			return nil, fmt.Errorf("invalid reserve %q: duplicate ISPB %q", item, ispb)
		}
		seen[ispb] = true
		cents, err := strconv.ParseInt(amount, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid reserve %q: amount is not an integer number of cents", item)
		}
		if cents < 0 {
			return nil, fmt.Errorf("invalid reserve %q: amount must not be negative", item)
		}
		if total > math.MaxInt64-cents {
			return nil, errors.New("sum of the initial reserves overflows int64")
		}
		total += cents
		out = append(out, Reserve{ISPB: ispb, BalanceCents: cents})
	}
	if len(out) == 0 {
		return nil, errors.New("no reserves listed")
	}
	slices.SortFunc(out, func(a, b Reserve) int { return strings.Compare(a.ISPB, b.ISPB) })
	return out, nil
}

// totalCents soma as reservas (ParseReserves já garante que não estoura).
func totalCents(reserves []Reserve) int64 {
	var total int64
	for _, r := range reserves {
		total += r.BalanceCents
	}
	return total
}
