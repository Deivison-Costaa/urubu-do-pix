package platform

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestEnv(t *testing.T) {
	t.Setenv("PLAT_STR", "valor")
	t.Setenv("PLAT_SPACES", "  com espacos  ")
	t.Setenv("PLAT_EMPTY", "")
	t.Setenv("PLAT_BLANK", "   ")

	assert.Equal(t, "valor", Env("PLAT_STR", "def"))
	assert.Equal(t, "com espacos", Env("PLAT_SPACES", "def"))
	assert.Equal(t, "def", Env("PLAT_EMPTY", "def"), "vazia usa o default")
	assert.Equal(t, "def", Env("PLAT_BLANK", "def"), "só espaços usa o default")
	assert.Equal(t, "def", Env("PLAT_UNSET_XYZ", "def"))
}

func TestEnvInt(t *testing.T) {
	t.Setenv("PLAT_INT", "42")
	t.Setenv("PLAT_NEG", " -7 ")
	t.Setenv("PLAT_BAD", "abc")
	t.Setenv("PLAT_FLOATY", "1.5")

	assert.Equal(t, 42, EnvInt("PLAT_INT", 1))
	assert.Equal(t, -7, EnvInt("PLAT_NEG", 1))
	assert.Equal(t, 1, EnvInt("PLAT_BAD", 1), "inválido usa o default")
	assert.Equal(t, 1, EnvInt("PLAT_FLOATY", 1))
	assert.Equal(t, 9, EnvInt("PLAT_UNSET_XYZ", 9))
}

func TestEnvInt64(t *testing.T) {
	t.Setenv("PLAT_I64", "9000000000")
	t.Setenv("PLAT_BAD", "9x")

	assert.Equal(t, int64(9_000_000_000), EnvInt64("PLAT_I64", 1))
	assert.Equal(t, int64(100000), EnvInt64("PLAT_BAD", 100000))
	assert.Equal(t, int64(5), EnvInt64("PLAT_UNSET_XYZ", 5))
}

func TestEnvFloat(t *testing.T) {
	t.Setenv("PLAT_F", "0.25")
	t.Setenv("PLAT_BAD", "um")

	assert.InDelta(t, 0.25, EnvFloat("PLAT_F", 1), 1e-9)
	assert.InDelta(t, 1.0, EnvFloat("PLAT_BAD", 1), 1e-9)
	assert.InDelta(t, 0.5, EnvFloat("PLAT_UNSET_XYZ", 0.5), 1e-9)
}

func TestEnvBool(t *testing.T) {
	for _, v := range []string{"1", "t", "true", "TRUE", "True", "yes", "Y", "on"} {
		t.Setenv("PLAT_B", v)
		assert.True(t, EnvBool("PLAT_B", false), "valor %q", v)
	}
	for _, v := range []string{"0", "f", "false", "FALSE", "no", "N", "off"} {
		t.Setenv("PLAT_B", v)
		assert.False(t, EnvBool("PLAT_B", true), "valor %q", v)
	}
	t.Setenv("PLAT_B", "talvez")
	assert.True(t, EnvBool("PLAT_B", true), "inválido usa o default")
	assert.False(t, EnvBool("PLAT_B", false), "inválido usa o default")
	assert.True(t, EnvBool("PLAT_UNSET_XYZ", true))
}

func TestEnvDuration(t *testing.T) {
	t.Setenv("PLAT_D1", "300ms")
	t.Setenv("PLAT_D2", "5s")
	t.Setenv("PLAT_D3", "1m30s")
	t.Setenv("PLAT_BAD", "cinco")
	t.Setenv("PLAT_NOUNIT", "5")

	assert.Equal(t, 300*time.Millisecond, EnvDuration("PLAT_D1", time.Second))
	assert.Equal(t, 5*time.Second, EnvDuration("PLAT_D2", time.Second))
	assert.Equal(t, 90*time.Second, EnvDuration("PLAT_D3", time.Second))
	assert.Equal(t, time.Second, EnvDuration("PLAT_BAD", time.Second))
	assert.Equal(t, time.Second, EnvDuration("PLAT_NOUNIT", time.Second), "sem unidade é inválido")
	assert.Equal(t, 2*time.Second, EnvDuration("PLAT_UNSET_XYZ", 2*time.Second))
}

func TestEnvList(t *testing.T) {
	def := []string{"a", "b"}
	t.Setenv("PLAT_L1", "x,y,z")
	t.Setenv("PLAT_L2", " x , , y,,z ,")
	t.Setenv("PLAT_L3", " , ,")
	t.Setenv("PLAT_L4", "unico")

	assert.Equal(t, []string{"x", "y", "z"}, EnvList("PLAT_L1", def))
	assert.Equal(t, []string{"x", "y", "z"}, EnvList("PLAT_L2", def), "trim e itens vazios ignorados")
	assert.Equal(t, def, EnvList("PLAT_L3", def), "só vazios usa o default")
	assert.Equal(t, []string{"unico"}, EnvList("PLAT_L4", def))
	assert.Equal(t, def, EnvList("PLAT_UNSET_XYZ", def))
	assert.Nil(t, EnvList("PLAT_UNSET_XYZ", nil))
}

func TestLoadCommonDefaults(t *testing.T) {
	for _, k := range []string{
		"SERVICE_NAME", "LOG_LEVEL", "HTTP_ADDR", "OPS_ADDR", "OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_SAMPLE_RATIO", "TLS_ENABLED", "TLS_CA_FILE", "TLS_CERT_FILE", "TLS_KEY_FILE",
	} {
		t.Setenv(k, "") // vazia equivale a ausente
	}

	c := LoadCommon("psp")
	assert.Equal(t, Common{
		ServiceName: "psp",
		LogLevel:    "info",
		HTTPAddr:    ":8443",
		OpsAddr:     ":9100",
		SampleRatio: 1.0,
	}, c)
	assert.False(t, c.TLS.Enabled)
}

func TestLoadCommonFromEnv(t *testing.T) {
	t.Setenv("SERVICE_NAME", "psp-b")
	t.Setenv("LOG_LEVEL", "debug")
	t.Setenv("HTTP_ADDR", ":9443")
	t.Setenv("OPS_ADDR", ":9200")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://jaeger:4318")
	t.Setenv("OTEL_SAMPLE_RATIO", "0.1")
	t.Setenv("TLS_ENABLED", "true")
	t.Setenv("TLS_CA_FILE", "/certs/ca.crt")
	t.Setenv("TLS_CERT_FILE", "/certs/psp-b.crt")
	t.Setenv("TLS_KEY_FILE", "/certs/psp-b.key")

	c := LoadCommon("psp")
	assert.Equal(t, Common{
		ServiceName:  "psp-b",
		LogLevel:     "debug",
		HTTPAddr:     ":9443",
		OpsAddr:      ":9200",
		OTLPEndpoint: "http://jaeger:4318",
		SampleRatio:  0.1,
		TLS: TLSConfig{
			Enabled:  true,
			CAFile:   "/certs/ca.crt",
			CertFile: "/certs/psp-b.crt",
			KeyFile:  "/certs/psp-b.key",
		},
	}, c)
}
