package testkit

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// Sample é uma série do formato texto do Prometheus: nome, rótulos e valor.
type Sample struct {
	Name   string
	Labels map[string]string
	Value  float64
}

// MetricSet é o resultado de uma leitura de /metrics.
type MetricSet struct {
	Samples []Sample
	byKey   map[string]float64
}

// Series monta a chave canônica de uma série, com os rótulos em ordem
// alfabética: Series("circuit_breaker_state", "name", "antifraude") devolve
// `circuit_breaker_state{name="antifraude"}`.
func Series(name string, kv ...string) string {
	return seriesKey(name, pairsToMap(kv))
}

func pairsToMap(kv []string) map[string]string {
	if len(kv)%2 != 0 {
		panic("testkit: label pairs must come as key, value, key, value...")
	}
	m := make(map[string]string, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func seriesKey(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(labels[k]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func escapeLabelValue(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return r.Replace(v)
}

// Map devolve as séries indexadas pela chave canônica (veja Series).
func (m MetricSet) Map() map[string]float64 {
	out := make(map[string]float64, len(m.byKey))
	for k, v := range m.byKey {
		out[k] = v
	}
	return out
}

// Get lê uma série pela chave canônica exata.
func (m MetricSet) Get(series string) (float64, bool) {
	v, ok := m.byKey[series]
	return v, ok
}

// Find soma as séries de nome name cujos rótulos incluem todos os pares kv
// (rótulos extras são ignorados) e informa se alguma casou. Para um gauge com
// rótulos completos devolve o valor da série; para somar um counter por um
// rótulo, informe só os demais.
func (m MetricSet) Find(name string, kv ...string) (float64, bool) {
	want := pairsToMap(kv)
	var sum float64
	found := false
	for _, s := range m.Samples {
		if s.Name != name || !labelsContain(s.Labels, want) {
			continue
		}
		sum += s.Value
		found = true
	}
	return sum, found
}

// Sum é Find sem o indicador de presença: 0 quando nenhuma série casa.
func (m MetricSet) Sum(name string, kv ...string) float64 {
	v, _ := m.Find(name, kv...)
	return v
}

func labelsContain(have, want map[string]string) bool {
	for k, v := range want {
		if hv, ok := have[k]; !ok || hv != v {
			return false
		}
	}
	return true
}

// Metrics lê e interpreta o /metrics de um serviço. opsURL pode ser a URL
// completa (http://localhost:9101/metrics) ou só a base (http://localhost:9101).
func Metrics(ctx context.Context, opsURL string) (MetricSet, error) {
	u := strings.TrimRight(opsURL, "/")
	if !strings.HasSuffix(u, "/metrics") {
		u += "/metrics"
	}
	resp, err := Do(ctx, &http.Client{}, http.MethodGet, u, nil, nil)
	if err != nil {
		return MetricSet{}, fmt.Errorf("GET %s: %w", u, err)
	}
	if resp.Status != http.StatusOK {
		return MetricSet{}, fmt.Errorf("GET %s: %s", u, resp)
	}
	return ParseMetrics(bytes.NewReader(resp.Body))
}

// ServiceMetrics lê o /metrics de um serviço do Compose pelo nome.
func (e *Env) ServiceMetrics(ctx context.Context, service string) (MetricSet, error) {
	return Metrics(ctx, e.Ops(service))
}

// ParseMetrics interpreta o formato texto do Prometheus (versão 0.0.4):
// linhas `nome{rótulo="valor",...} valor [timestamp]`; comentários e linhas em
// branco são ignorados. Linhas malformadas geram erro com o número da linha.
func ParseMetrics(r io.Reader) (MetricSet, error) {
	ms := MetricSet{byKey: make(map[string]float64)}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		s, err := parseSample(line)
		if err != nil {
			return MetricSet{}, fmt.Errorf("metrics line %d: %w", lineNo, err)
		}
		ms.Samples = append(ms.Samples, s)
		ms.byKey[seriesKey(s.Name, s.Labels)] = s.Value
	}
	if err := sc.Err(); err != nil {
		return MetricSet{}, err
	}
	return ms, nil
}

func parseSample(line string) (Sample, error) {
	i := 0
	for i < len(line) && isNameChar(line[i]) {
		i++
	}
	if i == 0 {
		return Sample{}, fmt.Errorf("missing metric name in %q", line)
	}
	s := Sample{Name: line[:i]}
	rest := line[i:]
	if strings.HasPrefix(rest, "{") {
		labels, after, err := parseLabels(rest)
		if err != nil {
			return Sample{}, err
		}
		s.Labels, rest = labels, after
	}
	fields := strings.Fields(rest)
	if len(fields) < 1 {
		return Sample{}, fmt.Errorf("missing value in %q", line)
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return Sample{}, fmt.Errorf("invalid value %q: %w", fields[0], err)
	}
	s.Value = v
	return s, nil
}

func isNameChar(c byte) bool {
	return c == '_' || c == ':' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// parseLabels lê `{a="1",b="2"}` no início de s e devolve o restante da linha.
func parseLabels(s string) (map[string]string, string, error) {
	labels := make(map[string]string)
	i := 1 // depois de '{'
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == ',') {
			i++
		}
		if i >= len(s) {
			return nil, "", fmt.Errorf("unterminated label set in %q", s)
		}
		if s[i] == '}' {
			return labels, s[i+1:], nil
		}
		start := i
		for i < len(s) && isNameChar(s[i]) {
			i++
		}
		if i == start || i+1 >= len(s) || s[i] != '=' || s[i+1] != '"' {
			return nil, "", fmt.Errorf("malformed label in %q", s)
		}
		name := s[start:i]
		i += 2 // pula ="
		var val strings.Builder
		closed := false
		for i < len(s) {
			c := s[i]
			if c == '\\' && i+1 < len(s) {
				switch s[i+1] {
				case 'n':
					val.WriteByte('\n')
				default: // \\ e \" (e qualquer outro caractere escapado)
					val.WriteByte(s[i+1])
				}
				i += 2
				continue
			}
			if c == '"' {
				closed = true
				i++
				break
			}
			val.WriteByte(c)
			i++
		}
		if !closed {
			return nil, "", fmt.Errorf("unterminated label value in %q", s)
		}
		labels[name] = val.String()
	}
}
