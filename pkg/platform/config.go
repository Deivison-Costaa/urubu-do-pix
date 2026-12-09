// Package platform é a base comum de todos os serviços do Urubu do Pix:
// configuração por variáveis de ambiente, logs estruturados, mTLS, servidor e
// cliente HTTP instrumentados, endpoints operacionais (/metrics, /healthz,
// /readyz), tracing distribuído e o runner que amarra tudo (Run).
package platform

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

// Env devolve o valor da variável de ambiente key, ou def quando ela não está
// definida ou está vazia (só espaços também conta como vazia).
func Env(key, def string) string {
	v, ok := os.LookupEnv(key)
	if !ok {
		return def
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return def
	}
	return v
}

// EnvInt lê um inteiro da variável key. Valor ausente ou inválido devolve def
// (o valor inválido é registrado em log para não esconder erro de configuração).
func EnvInt(key string, def int) int {
	v := Env(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		warnInvalidEnv(key, v, err)
		return def
	}
	return n
}

// EnvInt64 lê um inteiro de 64 bits da variável key (ex.: valores em centavos).
func EnvInt64(key string, def int64) int64 {
	v := Env(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		warnInvalidEnv(key, v, err)
		return def
	}
	return n
}

// EnvFloat lê um número de ponto flutuante da variável key.
func EnvFloat(key string, def float64) float64 {
	v := Env(key, "")
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		warnInvalidEnv(key, v, err)
		return def
	}
	return f
}

// EnvBool lê um booleano da variável key. Aceita as formas de strconv.ParseBool
// (1, t, true, 0, f, false, em qualquer caixa) e também yes/no, y/n e on/off.
func EnvBool(key string, def bool) bool {
	v := Env(key, "")
	if v == "" {
		return def
	}
	switch strings.ToLower(v) {
	case "yes", "y", "on":
		return true
	case "no", "n", "off":
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		warnInvalidEnv(key, v, err)
		return def
	}
	return b
}

// EnvDuration lê uma duração da variável key no formato de time.ParseDuration
// ("300ms", "5s", "1m30s").
func EnvDuration(key string, def time.Duration) time.Duration {
	v := Env(key, "")
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		warnInvalidEnv(key, v, err)
		return def
	}
	return d
}

// EnvList lê uma lista separada por vírgulas da variável key. Cada item passa
// por trim e itens vazios são descartados. Se a variável não existe ou não
// sobra nenhum item, devolve def.
func EnvList(key string, def []string) []string {
	v := Env(key, "")
	if v == "" {
		return def
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return def
	}
	return out
}

func warnInvalidEnv(key, value string, err error) {
	slog.Warn("invalid environment value, using default", "key", key, "value", value, "error", err.Error())
}

// TLSConfig descreve os arquivos de mTLS de um serviço. Com Enabled=false o
// serviço fala HTTP simples (usado nos testes).
type TLSConfig struct {
	Enabled  bool
	CAFile   string // CA que assina todos os certificados da malha
	CertFile string // certificado do serviço (o CN é a identidade, ex.: psp-a)
	KeyFile  string // chave privada do serviço
}

// Common reúne a configuração que todo serviço compartilha.
type Common struct {
	ServiceName  string
	LogLevel     string
	HTTPAddr     string  // API (HTTPS com mTLS quando TLS.Enabled)
	OpsAddr      string  // /metrics, /healthz, /readyz (HTTP simples)
	OTLPEndpoint string  // vazio desliga o tracing
	SampleRatio  float64 // fração de traces amostrados (0 a 1)
	TLS          TLSConfig
}

// LoadCommon lê a configuração comum do ambiente. defaultName é usado quando
// SERVICE_NAME não está definido.
func LoadCommon(defaultName string) Common {
	return Common{
		ServiceName:  Env("SERVICE_NAME", defaultName),
		LogLevel:     Env("LOG_LEVEL", "info"),
		HTTPAddr:     Env("HTTP_ADDR", ":8443"),
		OpsAddr:      Env("OPS_ADDR", ":9100"),
		OTLPEndpoint: Env("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		SampleRatio:  EnvFloat("OTEL_SAMPLE_RATIO", 1.0),
		TLS: TLSConfig{
			Enabled:  EnvBool("TLS_ENABLED", false),
			CAFile:   Env("TLS_CA_FILE", ""),
			CertFile: Env("TLS_CERT_FILE", ""),
			KeyFile:  Env("TLS_KEY_FILE", ""),
		},
	}
}
