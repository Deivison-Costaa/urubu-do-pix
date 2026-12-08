package testkit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

// Nomes dos proxies definidos em deploy/toxiproxy/toxiproxy.json.
const (
	// ProxyAntifraude fica entre os PSPs e o antifraude.
	ProxyAntifraude = "antifraude"
	// ProxyDict fica na frente do DICT.
	ProxyDict = "dict"
)

// latencyToxicName é o nome do toxic de latência criado por AddLatency.
const latencyToxicName = "urubu-latency"

// Toxiproxy é um cliente mínimo da API do Toxiproxy (porta 8474).
type Toxiproxy struct {
	base string
	hc   *http.Client
}

func newToxiproxy(env *Env) *Toxiproxy {
	return &Toxiproxy{base: env.ToxiproxyURL, hc: env.HTTP()}
}

// ProxyInfo é o que a API devolve sobre um proxy.
type ProxyInfo struct {
	Name     string `json:"name"`
	Listen   string `json:"listen"`
	Upstream string `json:"upstream"`
	Enabled  bool   `json:"enabled"`
}

// ToxicInfo descreve um toxic ativo.
type ToxicInfo struct {
	Name     string         `json:"name"`
	Type     string         `json:"type"`
	Stream   string         `json:"stream"`
	Toxicity float64        `json:"toxicity"`
	Attrs    map[string]any `json:"attributes"`
}

func (t *Toxiproxy) call(ctx context.Context, method, path string, body any, wantStatus ...int) (Response, error) {
	var raw []byte
	var hdr map[string]string
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return Response{}, err
		}
		raw, hdr = b, map[string]string{"Content-Type": "application/json"}
	}
	resp, err := Do(ctx, t.hc, method, t.base+path, hdr, raw)
	if err != nil {
		return Response{}, fmt.Errorf("toxiproxy %s %s: %w", method, path, err)
	}
	for _, s := range wantStatus {
		if resp.Status == s {
			return resp, nil
		}
	}
	if len(wantStatus) == 0 && resp.Status >= 200 && resp.Status < 300 {
		return resp, nil
	}
	return resp, fmt.Errorf("toxiproxy %s %s: %s", method, path, resp)
}

// Proxies lista os proxies existentes.
func (t *Toxiproxy) Proxies(ctx context.Context) (map[string]ProxyInfo, error) {
	resp, err := t.call(ctx, http.MethodGet, "/proxies", nil)
	if err != nil {
		return nil, err
	}
	var out map[string]ProxyInfo
	if err := resp.JSON(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// Disable derruba o proxy: conexões abertas são fechadas e novas são recusadas.
func (t *Toxiproxy) Disable(ctx context.Context, proxy string) error {
	_, err := t.call(ctx, http.MethodPost, "/proxies/"+url.PathEscape(proxy), map[string]any{"enabled": false})
	return err
}

// Enable religa o proxy.
func (t *Toxiproxy) Enable(ctx context.Context, proxy string) error {
	_, err := t.call(ctx, http.MethodPost, "/proxies/"+url.PathEscape(proxy), map[string]any{"enabled": true})
	return err
}

// AddLatency acrescenta latencyMs (± jitterMs) às respostas do upstream
// (sentido downstream: upstream para o cliente). Substitui um toxic de latência
// criado antes por esta função.
func (t *Toxiproxy) AddLatency(ctx context.Context, proxy string, latencyMs, jitterMs int) error {
	p := "/proxies/" + url.PathEscape(proxy) + "/toxics"
	// 404 = não existia toxic anterior: ok.
	if _, err := t.call(ctx, http.MethodDelete, p+"/"+latencyToxicName, nil, http.StatusNoContent, http.StatusNotFound); err != nil {
		return err
	}
	_, err := t.call(ctx, http.MethodPost, p, map[string]any{
		"name":     latencyToxicName,
		"type":     "latency",
		"stream":   "downstream",
		"toxicity": 1.0,
		"attributes": map[string]any{
			"latency": latencyMs,
			"jitter":  jitterMs,
		},
	})
	return err
}

// Toxics lista os toxics ativos de um proxy.
func (t *Toxiproxy) Toxics(ctx context.Context, proxy string) ([]ToxicInfo, error) {
	resp, err := t.call(ctx, http.MethodGet, "/proxies/"+url.PathEscape(proxy)+"/toxics", nil)
	if err != nil {
		return nil, err
	}
	var out []ToxicInfo
	if err := resp.JSON(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// RemoveToxics apaga todos os toxics do proxy.
func (t *Toxiproxy) RemoveToxics(ctx context.Context, proxy string) error {
	toxics, err := t.Toxics(ctx, proxy)
	if err != nil {
		return err
	}
	for _, tx := range toxics {
		path := "/proxies/" + url.PathEscape(proxy) + "/toxics/" + url.PathEscape(tx.Name)
		if _, err := t.call(ctx, http.MethodDelete, path, nil, http.StatusNoContent, http.StatusNotFound); err != nil {
			return err
		}
	}
	return nil
}

// Reset religa todos os proxies e remove todos os toxics (POST /reset).
func (t *Toxiproxy) Reset(ctx context.Context) error {
	_, err := t.call(ctx, http.MethodPost, "/reset", nil)
	return err
}
