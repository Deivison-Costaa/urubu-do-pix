package antifraude

import (
	"fmt"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Config são as variáveis de ambiente do antifraude (seção 8 dos contratos).
type Config struct {
	ModelVersion string        // MODEL_VERSION: "v1" ou "v2"
	RejectScore  int           // FRAUD_REJECT_SCORE: REJECT quando score >= este valor
	Latency      time.Duration // ANTIFRAUDE_LATENCY_MS: atraso injetado em cada chamada
	ErrorRate    float64       // ANTIFRAUDE_ERROR_RATE: fração (0 a 1) das chamadas que devolvem 500
}

// LoadConfig lê a configuração do ambiente. Valores inválidos são erro na subida,
// para que um engano de configuração não apareça só nas respostas.
func LoadConfig() (Config, error) {
	cfg := Config{
		ModelVersion: platform.Env("MODEL_VERSION", ModelV1),
		RejectScore:  platform.EnvInt("FRAUD_REJECT_SCORE", 80),
		Latency:      time.Duration(platform.EnvInt("ANTIFRAUDE_LATENCY_MS", 0)) * time.Millisecond,
		ErrorRate:    platform.EnvFloat("ANTIFRAUDE_ERROR_RATE", 0),
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate devolve erro para uma configuração fora dos limites aceitos.
func (c Config) Validate() error {
	switch c.ModelVersion {
	case ModelV1, ModelV2:
	default:
		return fmt.Errorf("invalid MODEL_VERSION %q: want %s or %s", c.ModelVersion, ModelV1, ModelV2)
	}
	if c.RejectScore < scoreMin || c.RejectScore > scoreMax {
		return fmt.Errorf("invalid FRAUD_REJECT_SCORE %d: want %d..%d", c.RejectScore, scoreMin, scoreMax)
	}
	if c.Latency < 0 {
		return fmt.Errorf("invalid ANTIFRAUDE_LATENCY_MS %s: must not be negative", c.Latency)
	}
	// A negação também rejeita NaN.
	if !(c.ErrorRate >= 0 && c.ErrorRate <= 1) {
		return fmt.Errorf("invalid ANTIFRAUDE_ERROR_RATE %v: want 0..1", c.ErrorRate)
	}
	return nil
}
