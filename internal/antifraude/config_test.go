package antifraude

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var configEnvKeys = []string{"MODEL_VERSION", "FRAUD_REJECT_SCORE", "ANTIFRAUDE_LATENCY_MS", "ANTIFRAUDE_ERROR_RATE"}

// setEnv limpa as variáveis do serviço e aplica env; t.Setenv restaura no fim.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, k := range configEnvKeys {
		t.Setenv(k, "")
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	setEnv(t, nil)

	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, Config{ModelVersion: ModelV1, RejectScore: 80, Latency: 0, ErrorRate: 0}, cfg)
}

func TestLoadConfigReadsEnv(t *testing.T) {
	setEnv(t, map[string]string{
		"MODEL_VERSION":         "v2",
		"FRAUD_REJECT_SCORE":    "70",
		"ANTIFRAUDE_LATENCY_MS": "300",
		"ANTIFRAUDE_ERROR_RATE": "0.25",
	})

	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, Config{ModelVersion: ModelV2, RejectScore: 70, Latency: 300 * time.Millisecond, ErrorRate: 0.25}, cfg)
}

func TestLoadConfigRejectsInvalidValues(t *testing.T) {
	cases := map[string]map[string]string{
		"versao desconhecida": {"MODEL_VERSION": "v9"},
		"limite acima de 100": {"FRAUD_REJECT_SCORE": "101"},
		"limite negativo":     {"FRAUD_REJECT_SCORE": "-1"},
		"latencia negativa":   {"ANTIFRAUDE_LATENCY_MS": "-5"},
		"taxa acima de 1":     {"ANTIFRAUDE_ERROR_RATE": "1.5"},
		"taxa NaN":            {"ANTIFRAUDE_ERROR_RATE": "NaN"},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			setEnv(t, env)
			_, err := LoadConfig()
			assert.Error(t, err)
		})
	}
}
