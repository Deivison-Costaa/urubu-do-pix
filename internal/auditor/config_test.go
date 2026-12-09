package auditor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadConfig_Defaults(t *testing.T) {
	for _, k := range []string{"AUDITOR_SPI_URL", "AUDITOR_PSP_URLS", "AUDITOR_INTERVAL", "AUDITOR_PAGE_SIZE"} {
		t.Setenv(k, "")
	}

	cfg, err := LoadConfig()

	require.NoError(t, err)
	assert.Equal(t, "https://spi:8443", cfg.SPIURL)
	assert.Equal(t, 15*time.Second, cfg.Interval)
	assert.Equal(t, 5000, cfg.PageSize)
	assert.Equal(t, []PSPTarget{
		{ISPB: "00000001", URL: "https://psp-a:8443"},
		{ISPB: "00000002", URL: "https://psp-b:8443"},
		{ISPB: "00000003", URL: "https://psp-c:8443"},
	}, cfg.PSPs)
}

func TestLoadConfig_FromEnvironment(t *testing.T) {
	t.Setenv("AUDITOR_SPI_URL", "http://localhost:9000/")
	t.Setenv("AUDITOR_PSP_URLS", " 00000002=http://localhost:9002 , 00000001=http://localhost:9001 ")
	t.Setenv("AUDITOR_INTERVAL", "2s")
	t.Setenv("AUDITOR_PAGE_SIZE", "100")

	cfg, err := LoadConfig()

	require.NoError(t, err)
	assert.Equal(t, "http://localhost:9000/", cfg.SPIURL)
	assert.Equal(t, 2*time.Second, cfg.Interval)
	assert.Equal(t, 100, cfg.PageSize)
	assert.Equal(t, []PSPTarget{
		{ISPB: "00000001", URL: "http://localhost:9001"},
		{ISPB: "00000002", URL: "http://localhost:9002"},
	}, cfg.PSPs, "ordenados por ISPB")
}

func TestLoadConfig_NonPositiveValuesFallBackToDefaults(t *testing.T) {
	t.Setenv("AUDITOR_INTERVAL", "-3s")
	t.Setenv("AUDITOR_PAGE_SIZE", "0")

	cfg, err := LoadConfig()

	require.NoError(t, err)
	assert.Equal(t, DefaultInterval, cfg.Interval)
	assert.Equal(t, DefaultPageSize, cfg.PageSize)
}

func TestLoadConfig_Invalid(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"item sem URL", map[string]string{"AUDITOR_PSP_URLS": "00000001"}, "AUDITOR_PSP_URLS"},
		{"item sem ISPB", map[string]string{"AUDITOR_PSP_URLS": "=https://psp-a:8443"}, "want <ispb>=<url>"},
		{"ISPB repetido", map[string]string{"AUDITOR_PSP_URLS": "00000001=https://a:1,00000001=https://b:1"}, "configured twice"},
		{"URL do PSP sem esquema", map[string]string{"AUDITOR_PSP_URLS": "00000001=psp-a:8443"}, "invalid url"},
		{"URL do SPI invalida", map[string]string{"AUDITOR_SPI_URL": "spi:8443"}, "spi url"},
		{"URL com esquema ftp", map[string]string{"AUDITOR_SPI_URL": "ftp://spi"}, "spi url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AUDITOR_SPI_URL", "")
			t.Setenv("AUDITOR_PSP_URLS", "")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			_, err := LoadConfig()

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestConfigValidate_NoPSP(t *testing.T) {
	err := Config{SPIURL: "https://spi:8443"}.Validate()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no psp configured")
}

func TestServerName(t *testing.T) {
	assert.Equal(t, "psp-a", serverName("https://psp-a:8443"))
	assert.Equal(t, "spi", serverName("https://spi:8443/x"))
	assert.Equal(t, "127.0.0.1", serverName("http://127.0.0.1:1234"))
}
