package dict

import (
	"errors"
	"fmt"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Valores padrão da configuração (seção 6.3 dos contratos).
const (
	defaultCacheTTL    = 5 * time.Minute
	defaultPayerBurst  = 100.0
	defaultPayerRate   = 10.0
	defaultPSPBurst    = 5000.0
	defaultPSPRate     = 2000.0
	defaultMissPenalty = 20.0
)

// Config reúne os parâmetros específicos do DICT (a configuração comum a todos
// os serviços fica em platform.Common).
type Config struct {
	DatabaseURL string // DATABASE_URL (obrigatória)
	RedisAddr   string // REDIS_ADDR, host:porta (obrigatória)

	CacheTTL time.Duration // DICT_CACHE_TTL: validade das entradas no cache

	// Token bucket por pagador e por PSP: capacidade (burst) e reposição por segundo.
	PayerBurst float64 // DICT_PAYER_BURST
	PayerRate  float64 // DICT_PAYER_RATE
	PSPBurst   float64 // DICT_PSP_BURST
	PSPRate    float64 // DICT_PSP_RATE

	// MissPenalty é a quantidade extra de fichas cobrada do pagador quando a
	// consulta dá 404 (anti-varredura). DICT_MISS_PENALTY.
	MissPenalty float64
}

// LoadConfig lê a configuração do ambiente e a valida.
func LoadConfig() (Config, error) {
	cfg := Config{
		DatabaseURL: platform.Env("DATABASE_URL", ""),
		RedisAddr:   platform.Env("REDIS_ADDR", ""),
		CacheTTL:    platform.EnvDuration("DICT_CACHE_TTL", defaultCacheTTL),
		PayerBurst:  platform.EnvFloat("DICT_PAYER_BURST", defaultPayerBurst),
		PayerRate:   platform.EnvFloat("DICT_PAYER_RATE", defaultPayerRate),
		PSPBurst:    platform.EnvFloat("DICT_PSP_BURST", defaultPSPBurst),
		PSPRate:     platform.EnvFloat("DICT_PSP_RATE", defaultPSPRate),
		MissPenalty: platform.EnvFloat("DICT_MISS_PENALTY", defaultMissPenalty),
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate rejeita configurações que o serviço não consegue usar. O Redis é
// opcional em tempo de execução (fail-open), mas o endereço é obrigatório:
// subir sem ele desligaria o anti-varredura sem ninguém perceber.
func (c Config) Validate() error {
	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.RedisAddr == "" {
		errs = append(errs, errors.New("REDIS_ADDR is required"))
	}
	if c.CacheTTL <= 0 {
		errs = append(errs, fmt.Errorf("DICT_CACHE_TTL must be positive, got %s", c.CacheTTL))
	}
	for _, p := range []struct {
		name string
		val  float64
	}{
		{"DICT_PAYER_BURST", c.PayerBurst},
		{"DICT_PAYER_RATE", c.PayerRate},
		{"DICT_PSP_BURST", c.PSPBurst},
		{"DICT_PSP_RATE", c.PSPRate},
	} {
		if p.val <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive, got %v", p.name, p.val))
		}
	}
	if c.MissPenalty < 0 {
		errs = append(errs, fmt.Errorf("DICT_MISS_PENALTY must not be negative, got %v", c.MissPenalty))
	}
	return errors.Join(errs...)
}
