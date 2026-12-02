package auditor

import (
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Valores padrão da configuração (seção 8 de docs/arquitetura/contratos.md).
const (
	DefaultSPIURL   = "https://spi:8443"
	DefaultInterval = 15 * time.Second
	DefaultPageSize = 5000
)

// DefaultPSPURLs é o valor padrão de AUDITOR_PSP_URLS.
var DefaultPSPURLs = []string{
	"00000001=https://psp-a:8443",
	"00000002=https://psp-b:8443",
	"00000003=https://psp-c:8443",
}

// PSPTarget é um PSP auditado: seu ISPB e a URL base da API interna.
type PSPTarget struct {
	ISPB string
	URL  string
}

// Config é a configuração do auditor.
type Config struct {
	SPIURL   string        // AUDITOR_SPI_URL
	PSPs     []PSPTarget   // AUDITOR_PSP_URLS
	Interval time.Duration // AUDITOR_INTERVAL
	PageSize int           // AUDITOR_PAGE_SIZE
}

// LoadConfig lê a configuração do ambiente e a valida.
func LoadConfig() (Config, error) {
	cfg := Config{
		SPIURL:   platform.Env("AUDITOR_SPI_URL", DefaultSPIURL),
		Interval: platform.EnvDuration("AUDITOR_INTERVAL", DefaultInterval),
		PageSize: platform.EnvInt("AUDITOR_PAGE_SIZE", DefaultPageSize),
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.PageSize <= 0 {
		cfg.PageSize = DefaultPageSize
	}
	psps, err := ParsePSPTargets(platform.EnvList("AUDITOR_PSP_URLS", DefaultPSPURLs))
	if err != nil {
		return Config{}, fmt.Errorf("AUDITOR_PSP_URLS: %w", err)
	}
	cfg.PSPs = psps
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ParsePSPTargets converte itens "ISPB=URL" em alvos, ordenados por ISPB.
func ParsePSPTargets(items []string) ([]PSPTarget, error) {
	targets := make([]PSPTarget, 0, len(items))
	for _, item := range items {
		ispb, rawURL, ok := strings.Cut(item, "=")
		ispb, rawURL = strings.TrimSpace(ispb), strings.TrimSpace(rawURL)
		if !ok || ispb == "" || rawURL == "" {
			return nil, fmt.Errorf("invalid item %q: want <ispb>=<url>", item)
		}
		targets = append(targets, PSPTarget{ISPB: ispb, URL: rawURL})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].ISPB < targets[j].ISPB })
	return targets, nil
}

// Validate confere URLs e unicidade dos ISPBs.
func (c Config) Validate() error {
	if _, err := baseURL(c.SPIURL); err != nil {
		return fmt.Errorf("spi url: %w", err)
	}
	if len(c.PSPs) == 0 {
		return errors.New("no psp configured")
	}
	seen := map[string]bool{}
	for _, p := range c.PSPs {
		if seen[p.ISPB] {
			return fmt.Errorf("psp %s configured twice", p.ISPB)
		}
		seen[p.ISPB] = true
		if _, err := baseURL(p.URL); err != nil {
			return fmt.Errorf("psp %s url: %w", p.ISPB, err)
		}
	}
	return nil
}

// baseURL valida uma URL base http(s) e a devolve sem a barra final.
func baseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid url %q: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid url %q: want http(s)://host[:port]", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

// serverName é o nome que o certificado do servidor deve ter (o host da URL:
// psp-a, spi...). É o ServerName do mTLS.
func serverName(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
