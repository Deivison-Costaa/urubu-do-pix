// Comando loadgen é o gerador de carga contínuo do experimento de canary
// (critério C7). Roda DENTRO do cluster kind e chama POST /v1/score do Service
// do antifraude a uma taxa fixa (padrão 50 req/s), com mTLS e o certificado do
// psp-a, como um PSP de verdade faria.
//
// Escolhas que importam para o canary:
//
//   - Taxa aberta (open loop): as requisições saem no ritmo do relógio, mesmo
//     que o servidor demore ou falhe. Assim a carga não diminui sozinha quando o
//     canary degrada.
//   - Sem keep-alive: o kube-proxy balanceia por CONEXÃO, não por requisição.
//     Com conexões persistentes, cada uma ficaria presa a um pod e o pod canary
//     (que nasce depois) quase não receberia tráfego. Uma conexão por requisição
//     faz a divisão acompanhar o número de pods de cada versão.
//   - Uma linha de log JSON por janela (padrão 5s) com a contagem por código de
//     status e por model_version devolvido pelo antifraude: é a prova, vista de
//     fora, de que a carga voltou 100% para a versão estável.
//
// Só usa a biblioteca padrão, para a imagem ficar pequena e sem dependências.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// config reúne as variáveis de ambiente do gerador.
type config struct {
	targetURL   string        // TARGET_URL: endpoint completo do POST /v1/score
	rate        int           // RATE: requisições por segundo
	timeout     time.Duration // TIMEOUT: prazo de cada requisição
	window      time.Duration // REPORT_INTERVAL: janela de cada linha de log
	maxInflight int           // MAX_INFLIGHT: teto de requisições simultâneas
	caFile      string        // TLS_CA_FILE
	certFile    string        // TLS_CERT_FILE (CN psp-a)
	keyFile     string        // TLS_KEY_FILE
	serverName  string        // TLS_SERVER_NAME: nome esperado no certificado do servidor
}

func loadConfig() (config, error) {
	cfg := config{
		targetURL:   env("TARGET_URL", "https://antifraude:8443/v1/score"),
		rate:        envInt("RATE", 50),
		timeout:     envDuration("TIMEOUT", 2*time.Second),
		window:      envDuration("REPORT_INTERVAL", 5*time.Second),
		maxInflight: envInt("MAX_INFLIGHT", 256),
		caFile:      env("TLS_CA_FILE", ""),
		certFile:    env("TLS_CERT_FILE", ""),
		keyFile:     env("TLS_KEY_FILE", ""),
		serverName:  env("TLS_SERVER_NAME", "antifraude"),
	}
	switch {
	case cfg.rate < 1:
		return cfg, fmt.Errorf("RATE must be at least 1, got %d", cfg.rate)
	case cfg.window <= 0:
		return cfg, fmt.Errorf("REPORT_INTERVAL must be positive, got %s", cfg.window)
	case cfg.maxInflight < 1:
		return cfg, fmt.Errorf("MAX_INFLIGHT must be at least 1, got %d", cfg.maxInflight)
	}
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	cfg, err := loadConfig()
	if err != nil {
		logger.Error("invalid config", "error", err.Error())
		os.Exit(1)
	}
	client, err := newClient(cfg)
	if err != nil {
		logger.Error("build http client", "error", err.Error())
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger.Info("loadgen starting", "target", cfg.targetURL, "rate_rps", cfg.rate,
		"window", cfg.window.String(), "keep_alive", false)
	run(ctx, cfg, client, logger)
}

// newClient monta o cliente HTTP com mTLS (TLS 1.3) e SEM keep-alive.
func newClient(cfg config) (*http.Client, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: cfg.serverName}
	if cfg.caFile != "" || cfg.certFile != "" || cfg.keyFile != "" {
		caPEM, err := os.ReadFile(cfg.caFile)
		if err != nil {
			return nil, fmt.Errorf("read ca file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("no valid certificate in %q", cfg.caFile)
		}
		pair, err := tls.LoadX509KeyPair(cfg.certFile, cfg.keyFile)
		if err != nil {
			return nil, fmt.Errorf("load key pair: %w", err)
		}
		tlsCfg.RootCAs = pool
		tlsCfg.Certificates = []tls.Certificate{pair}
	}
	return &http.Client{
		Timeout: cfg.timeout,
		Transport: &http.Transport{
			TLSClientConfig:   tlsCfg,
			DisableKeepAlives: true,
			DialContext:       (&net.Dialer{Timeout: cfg.timeout}).DialContext,
		},
	}, nil
}

// run dispara cfg.rate requisições por segundo até ctx ser cancelado, e imprime
// uma linha de resumo por janela.
func run(ctx context.Context, cfg config, client *http.Client, logger *slog.Logger) {
	stats := newStats()
	inflight := make(chan struct{}, cfg.maxInflight)
	var wg sync.WaitGroup

	reportDone := make(chan struct{})
	go func() {
		defer close(reportDone)
		t := time.NewTicker(cfg.window)
		defer t.Stop()
		last := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				logWindow(logger, stats.drain(), now.Sub(last))
				last = now
			}
		}
	}()

	tick := time.NewTicker(time.Second / time.Duration(cfg.rate))
	defer tick.Stop()
	var seq uint64
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-tick.C:
		}
		seq++
		select {
		case inflight <- struct{}{}:
		default:
			// Servidor lento demais: não acumula goroutines, só conta o descarte.
			stats.record(result{kind: "dropped"})
			continue
		}
		wg.Add(1)
		go func(n uint64) {
			defer wg.Done()
			defer func() { <-inflight }()
			stats.record(fire(ctx, client, cfg.targetURL, n))
		}(seq)
	}

	wg.Wait()
	<-reportDone
	logWindow(logger, stats.drain(), 0)
	logger.Info("loadgen stopped", "requests_sent", seq)
}

// result é o desfecho de uma requisição.
type result struct {
	kind         string // "ok" (respondeu), "transport" (rede/timeout) ou "dropped"
	status       int    // código HTTP quando kind == "ok"
	modelVersion string // model_version do corpo, quando 200
	latency      time.Duration
}

// scoreRequest espelha contracts.ScoreRequest (só os campos usados).
type scoreRequest struct {
	EndToEndID   string `json:"end_to_end_id"`
	PayerISPB    string `json:"payer_ispb"`
	PayerAccount string `json:"payer_account"`
	PayerID      string `json:"payer_id"`
	PayeeISPB    string `json:"payee_ispb"`
	PayeeAccount string `json:"payee_account"`
	AmountCents  int64  `json:"amount_cents"`
}

// newScoreRequest monta a n-ésima requisição: EndToEndID único e valor variado
// (R$ 1,00 a R$ 3.000,00), para o score não ser sempre o mesmo.
func newScoreRequest(n uint64) scoreRequest {
	return scoreRequest{
		EndToEndID:   fmt.Sprintf("E00000001%08d%012d", time.Now().Unix()%100000000, n),
		PayerISPB:    "00000001",
		PayerAccount: fmt.Sprintf("%04d", rand.IntN(50)),
		PayerID:      "loadgen",
		PayeeISPB:    "00000002",
		PayeeAccount: fmt.Sprintf("%04d", rand.IntN(50)),
		AmountCents:  100 + rand.Int64N(300000),
	}
}

// fire faz uma chamada e a classifica. O corpo é sempre lido até o fim.
func fire(ctx context.Context, client *http.Client, url string, n uint64) result {
	body, _ := json.Marshal(newScoreRequest(n))
	// A requisição não herda o cancelamento do desligamento: as que já saíram
	// terminam e entram na contagem final.
	req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return result{kind: "transport"}
	}
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return result{kind: "transport", latency: time.Since(start)}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	res := result{kind: "ok", status: resp.StatusCode, latency: time.Since(start)}
	if resp.StatusCode == http.StatusOK {
		var out struct {
			ModelVersion string `json:"model_version"`
		}
		if err := json.Unmarshal(raw, &out); err == nil {
			res.modelVersion = out.ModelVersion
		}
	}
	return res
}

// windowStats é o resumo de uma janela de tempo.
type windowStats struct {
	Total        int
	Status       map[string]int // "200", "500", ...
	ModelVersion map[string]int // só respostas 200
	Transport    int
	Dropped      int
	latencies    []time.Duration
}

// stats acumula resultados entre dois relatórios.
type stats struct {
	mu  sync.Mutex
	cur windowStats
}

func newStats() *stats { return &stats{cur: newWindow()} }

func newWindow() windowStats {
	return windowStats{Status: map[string]int{}, ModelVersion: map[string]int{}}
}

func (s *stats) record(r result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur.Total++
	switch r.kind {
	case "dropped":
		s.cur.Dropped++
		return
	case "transport":
		s.cur.Transport++
	default:
		s.cur.Status[strconv.Itoa(r.status)]++
		if r.modelVersion != "" {
			s.cur.ModelVersion[r.modelVersion]++
		}
	}
	s.cur.latencies = append(s.cur.latencies, r.latency)
}

// drain devolve a janela acumulada e começa uma nova.
func (s *stats) drain() windowStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.cur
	s.cur = newWindow()
	return w
}

// percentile devolve o percentil p (0 a 1) de lat, ou 0 se vazio.
func percentile(lat []time.Duration, p float64) time.Duration {
	if len(lat) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), lat...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func logWindow(logger *slog.Logger, w windowStats, elapsed time.Duration) {
	if w.Total == 0 {
		return
	}
	rps := 0.0
	if elapsed > 0 {
		rps = float64(w.Total) / elapsed.Seconds()
	}
	// Erro 5xx = respostas do servidor com código >= 500; falha de rede/timeout
	// aparece separada em transport_errors.
	errors5xx := 0
	for code, n := range w.Status {
		if c, err := strconv.Atoi(code); err == nil && c >= 500 {
			errors5xx += n
		}
	}
	logger.Info("window",
		"requests", w.Total,
		"rps", float64(int(rps*10))/10,
		"status", w.Status,
		"model_version", w.ModelVersion,
		"errors_5xx", errors5xx,
		"transport_errors", w.Transport,
		"dropped", w.Dropped,
		"p99_ms", float64(percentile(w.latencies, 0.99).Microseconds())/1000)
}
