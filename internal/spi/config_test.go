package spi

import (
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseReserves(t *testing.T) {
	t.Run("composicao padrao do compose", func(t *testing.T) {
		got, err := ParseReserves("00000001:50000000,00000002:50000000,00000003:50000000")
		require.NoError(t, err)
		assert.Equal(t, []Reserve{
			{ISPB: "00000001", BalanceCents: 50_000_000},
			{ISPB: "00000002", BalanceCents: 50_000_000},
			{ISPB: "00000003", BalanceCents: 50_000_000},
		}, got)
		assert.EqualValues(t, 150_000_000, totalCents(got))
	})

	t.Run("espacos, itens vazios e ordenacao por ISPB", func(t *testing.T) {
		got, err := ParseReserves(" 00000003 : 30 , ,00000001:10,")
		require.NoError(t, err)
		assert.Equal(t, []Reserve{{ISPB: "00000001", BalanceCents: 10}, {ISPB: "00000003", BalanceCents: 30}}, got)
	})

	t.Run("saldo zero e permitido", func(t *testing.T) {
		got, err := ParseReserves("00000001:0")
		require.NoError(t, err)
		assert.Equal(t, []Reserve{{ISPB: "00000001"}}, got)
	})

	t.Run("vazio significa nao configurado", func(t *testing.T) {
		for _, s := range []string{"", "   "} {
			got, err := ParseReserves(s)
			require.NoError(t, err)
			assert.Nil(t, got)
		}
	})

	errCases := map[string]string{
		"sem dois pontos":     "00000001",
		"valor vazio":         "00000001:",
		"ispb vazio":          ":100",
		"ispb desconhecido":   "99999999:100",
		"ispb repetido":       "00000001:1,00000001:2",
		"valor nao inteiro":   "00000001:1.5",
		"valor texto":         "00000001:abc",
		"valor negativo":      "00000001:-1",
		"so virgulas":         " , ,",
		"estouro de int64":    "00000001:" + strconv.FormatInt(math.MaxInt64, 10) + ",00000002:1",
		"valor maior q int64": "00000001:99999999999999999999",
	}
	for name, in := range errCases {
		t.Run("erro: "+name, func(t *testing.T) {
			got, err := ParseReserves(in)
			assert.Error(t, err)
			assert.Nil(t, got)
		})
	}
}

func TestLoadConfig(t *testing.T) {
	t.Run("padroes", func(t *testing.T) {
		t.Setenv("SPI_INITIAL_RESERVES", "")
		t.Setenv("SPI_ACCEPT_TIMEOUT", "")
		t.Setenv("SPI_SWEEP_INTERVAL", "")
		cfg, err := LoadConfig()
		require.NoError(t, err)
		assert.Nil(t, cfg.Reserves)
		assert.Equal(t, 10*time.Second, cfg.AcceptTimeout)
		assert.Equal(t, time.Second, cfg.SweepInterval)
	})

	t.Run("valores do ambiente", func(t *testing.T) {
		t.Setenv("SPI_INITIAL_RESERVES", "00000001:100,00000002:200")
		t.Setenv("SPI_ACCEPT_TIMEOUT", "250ms")
		t.Setenv("SPI_SWEEP_INTERVAL", "50ms")
		cfg, err := LoadConfig()
		require.NoError(t, err)
		assert.Equal(t, []Reserve{{ISPB: "00000001", BalanceCents: 100}, {ISPB: "00000002", BalanceCents: 200}}, cfg.Reserves)
		assert.Equal(t, 250*time.Millisecond, cfg.AcceptTimeout)
		assert.Equal(t, 50*time.Millisecond, cfg.SweepInterval)
	})

	t.Run("reservas invalidas", func(t *testing.T) {
		t.Setenv("SPI_INITIAL_RESERVES", "99999999:1")
		_, err := LoadConfig()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "SPI_INITIAL_RESERVES")
	})

	t.Run("duracoes nao positivas", func(t *testing.T) {
		t.Setenv("SPI_INITIAL_RESERVES", "")
		t.Setenv("SPI_ACCEPT_TIMEOUT", "0s")
		_, err := LoadConfig()
		assert.Error(t, err)

		t.Setenv("SPI_ACCEPT_TIMEOUT", "5s")
		t.Setenv("SPI_SWEEP_INTERVAL", "-1s")
		_, err = LoadConfig()
		assert.Error(t, err)
	})
}
