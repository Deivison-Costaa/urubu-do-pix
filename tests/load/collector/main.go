// Comando collector registra, a cada intervalo, as evidências de uma rodada de
// carga no cluster urubu-k8s: taxa alvo e obtida, erros, p99 de criação e fim a
// fim (Prometheus do cluster), réplicas e CPU por Deployment, atraso (lag) do SPI,
// estado dos bancos (pg_stat_activity) e memória do host. Uma linha de CSV por
// amostra.
//
// Também é o freio de segurança da rodada: se a RAM livre do Windows cair abaixo
// de -min-free-gb ou os nós do kind somarem mais de -max-nodes-gb, apaga o Job do
// k6 (-abort-job) e registra ABORT.
//
//	go run ./tests/load/collector -out docs/resultados/rampa-B-evidencias.csv -t0-file /tmp/t0
//
// O instante em que a rampa começa (fim do setup do k6) é lido de -t0-file (epoch
// em segundos); antes disso a coluna target_rate é 0.
package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// apps são os Deployments com autoscaling (e, portanto, com colunas de réplicas).
var apps = []string{"psp-a", "psp-b", "psp-c", "spi", "dict", "antifraude", "gateway", "opa"}

// cpuGroups agrupa os pods pelo nome do Deployment/StatefulSet para a coluna de CPU.
var cpuGroups = []string{"psp-a", "psp-b", "psp-c", "spi", "dict", "antifraude", "gateway", "opa",
	"pg-psp-a", "pg-psp-b", "pg-psp-c", "pg-spi", "pg-dict", "redpanda", "redis", "keycloak", "jaeger", "prometheus", "k6-ramp"}

var pgs = []string{"psp-a", "psp-b", "psp-c", "spi", "dict"}

type config struct {
	out        string
	interval   time.Duration
	prom       string
	kctx       string
	t0File     string
	steps      []float64
	stepSec    float64
	downSec    float64
	tailSec    float64
	transition float64
	minFreeGB  float64
	maxNodesGB float64
	abortJob   string
	maxRuntime time.Duration
}

func main() {
	var c config
	var steps string
	flag.StringVar(&c.out, "out", "evidencias.csv", "CSV de saída")
	flag.DurationVar(&c.interval, "interval", 10*time.Second, "intervalo entre amostras")
	flag.StringVar(&c.prom, "prom", "http://localhost:29090", "URL do Prometheus do cluster (NodePort)")
	flag.StringVar(&c.kctx, "context", "kind-urubu-k8s", "contexto do kubectl")
	flag.StringVar(&c.t0File, "t0-file", "", "arquivo com o epoch (s) do início da rampa")
	flag.StringVar(&steps, "steps", "100,500,1000,1500,2000,2500,3000", "degraus da rampa (pagamentos/s)")
	flag.Float64Var(&c.stepSec, "step-seconds", 120, "duração de cada degrau")
	flag.Float64Var(&c.downSec, "down-seconds", 180, "duração da descida")
	flag.Float64Var(&c.tailSec, "tail-seconds", 180, "duração do patamar final")
	flag.Float64Var(&c.transition, "transition-seconds", 10, "transição entre degraus")
	flag.Float64Var(&c.minFreeGB, "min-free-gb", 3, "RAM livre mínima do Windows (GB) antes de abortar")
	flag.Float64Var(&c.maxNodesGB, "max-nodes-gb", 14, "soma máxima de memória dos nós do kind (GB)")
	flag.StringVar(&c.abortJob, "abort-job", "k6-ramp", "Job do k6 a apagar no ABORT")
	flag.DurationVar(&c.maxRuntime, "max-runtime", 2*time.Hour, "tempo máximo de execução")
	flag.Parse()
	for _, s := range strings.Split(steps, ",") {
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			log.Fatalf("steps inválido: %v", err)
		}
		c.steps = append(c.steps, v)
	}
	if err := run(c); err != nil {
		log.Fatal(err)
	}
}

func run(c config) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, c.maxRuntime)
	defer cancel()

	f, err := os.Create(c.out)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)

	cols := columns()
	if err := w.Write(cols); err != nil {
		return err
	}
	w.Flush()

	sat := 0
	start := time.Now()
	tick := time.NewTicker(c.interval)
	defer tick.Stop()
	for {
		row := sample(ctx, c, start)
		rec := make([]string, len(cols))
		for i, k := range cols {
			rec[i] = row[k]
		}
		if err := w.Write(rec); err != nil {
			return err
		}
		w.Flush()

		reason := safety(c, row)
		// Saturação: p99 fim a fim acima de 10 s por 3 amostras seguidas (30 s) durante a rampa.
		if v, err := strconv.ParseFloat(row["e2e_p99_s"], 64); err == nil && v > 10 && row["ramp_t_s"] != "0" {
			sat++
		} else if row["e2e_p99_s"] != "" {
			sat = 0
		}
		if reason == "" && sat >= 3 {
			reason = "SATURACAO: p99 fim a fim > 10 s por 30 s"
		}
		if reason != "" {
			log.Printf("PARANDO: %s", reason)
			// SIGTERM no k6: ele encerra a rampa e ainda imprime o resumo (o pod permanece com os logs).
			if pod, err := kubectlOut(ctx, c, "-n", "pix", "get", "pod", "-l", "job-name="+c.abortJob, "-o", "jsonpath={.items[0].metadata.name}"); err == nil && pod != "" {
				_ = kubectl(ctx, c, "-n", "pix", "exec", pod, "--", "kill", "-TERM", "1")
			}
			_ = os.WriteFile(c.out+".abort", []byte(reason+"\n"), 0o644) //nolint:gosec // arquivo de log local
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

func columns() []string {
	cols := []string{"t_s", "time", "ramp_t_s", "target_rate",
		"rate_2xx", "rate_4xx", "rate_5xx", "psp_post_202_rate", "e2e_completed_rate",
		"create_p99_s", "e2e_p50_s", "e2e_p99_s", "spi_lag", "spi_consume_rate",
		"outbox_pending_psp_max", "outbox_pending_spi_max"}
	for _, a := range apps {
		cols = append(cols, "replicas_"+a, "desired_"+a)
	}
	for _, g := range cpuGroups {
		cols = append(cols, "cpu_m_"+g)
	}
	for _, p := range pgs {
		cols = append(cols, "pg_"+p+"_active", "pg_"+p+"_walsync", "pg_"+p+"_lock", "pg_"+p+"_conns")
	}
	cols = append(cols, "rps_by_pod_antifraude", "rps_by_pod_dict", "rps_by_pod_gateway", "rps_by_pod_opa", "rps_by_pod_spi_consume",
		"host_free_gb", "host_cpu_pct", "nodes_mem_gb", "nodes_cpu_cores")
	return cols
}

// sample coleta todas as fontes em paralelo.
func sample(ctx context.Context, c config, start time.Time) map[string]string {
	row := map[string]string{}
	var mu sync.Mutex
	set := func(k, v string) { mu.Lock(); row[k] = v; mu.Unlock() }
	now := time.Now()
	set("t_s", fmt.Sprintf("%.0f", now.Sub(start).Seconds()))
	set("time", now.Format("15:04:05"))
	ramp := 0.0
	if b, err := os.ReadFile(c.t0File); err == nil {
		if t0, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64); err == nil {
			ramp = float64(now.Unix()) - t0
		}
	}
	set("ramp_t_s", fmt.Sprintf("%.0f", ramp))
	set("target_rate", fmt.Sprintf("%.0f", c.target(ramp)))

	var wg sync.WaitGroup
	do := func(fn func()) { wg.Add(1); go func() { defer wg.Done(); fn() }() }

	do(func() { promScalars(ctx, c, set) })
	do(func() { promByPod(ctx, c, set) })
	do(func() { deployments(ctx, c, set) })
	do(func() { top(ctx, c, set) })
	do(func() { lag(ctx, c, set) })
	for _, p := range pgs {
		do(func() { pgStats(ctx, c, p, set) })
	}
	do(func() { hostMem(ctx, set) })
	do(func() { nodesMem(ctx, set) })
	wg.Wait()
	return row
}

// target devolve a taxa alvo (interpolação linear dos estágios do ramp.js) no instante t da rampa.
func (c config) target(t float64) float64 {
	if t <= 0 {
		return 0
	}
	prev := c.steps[0]
	at := 0.0
	type seg struct{ dur, to float64 }
	var segs []seg
	for _, s := range c.steps {
		segs = append(segs, seg{c.transition, s}, seg{c.stepSec - c.transition, s})
	}
	segs = append(segs, seg{c.downSec, c.steps[0]}, seg{c.tailSec, c.steps[0]})
	for _, s := range segs {
		if t < at+s.dur {
			return prev + (s.to-prev)*(t-at)/s.dur
		}
		at += s.dur
		prev = s.to
	}
	return 0
}

func safety(c config, row map[string]string) string {
	if v, err := strconv.ParseFloat(row["host_free_gb"], 64); err == nil && v < c.minFreeGB {
		return fmt.Sprintf("RAM livre do Windows %.1f GB < %.1f GB", v, c.minFreeGB)
	}
	if v, err := strconv.ParseFloat(row["nodes_mem_gb"], 64); err == nil && v > c.maxNodesGB {
		return fmt.Sprintf("memória dos nós %.1f GB > %.1f GB", v, c.maxNodesGB)
	}
	return ""
}

// ---------------------------------------------------------------- Prometheus

var httpClient = &http.Client{Timeout: 8 * time.Second}

type promResult struct {
	Metric map[string]string `json:"metric"`
	Value  [2]any            `json:"value"`
}

func promQuery(ctx context.Context, c config, q string) ([]promResult, error) {
	u := c.prom + "/api/v1/query?query=" + url.QueryEscape(q)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var body struct {
		Status string                        `json:"status"`
		Data   struct{ Result []promResult } `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	return body.Data.Result, nil
}

func (r promResult) val() string {
	s, _ := r.Value[1].(string)
	if s == "NaN" || s == "+Inf" || s == "-Inf" {
		return ""
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return s
}

func promScalars(ctx context.Context, c config, set func(k, v string)) {
	qs := map[string]string{
		"rate_2xx":           `sum(rate(envoy_http_downstream_rq_xx{envoy_http_conn_manager_prefix="gateway",envoy_response_code_class="2"}[20s]))`,
		"rate_4xx":           `sum(rate(envoy_http_downstream_rq_xx{envoy_http_conn_manager_prefix="gateway",envoy_response_code_class="4"}[20s]))`,
		"rate_5xx":           `sum(rate(envoy_http_downstream_rq_xx{envoy_http_conn_manager_prefix="gateway",envoy_response_code_class="5"}[20s]))`,
		"psp_post_202_rate":  `sum(rate(http_server_requests_total{route="POST /v1/payments",code="202"}[20s]))`,
		"e2e_completed_rate": `sum(rate(pix_e2e_latency_seconds_count[20s]))`,
		"create_p99_s":       `histogram_quantile(0.99, sum by (le) (rate(http_server_request_duration_seconds_bucket{route="POST /v1/payments"}[20s])))`,
		"e2e_p50_s":          `histogram_quantile(0.50, sum by (le) (rate(pix_e2e_latency_seconds_bucket[30s])))`,
		"e2e_p99_s":          `histogram_quantile(0.99, sum by (le) (rate(pix_e2e_latency_seconds_bucket[30s])))`,
		"spi_consume_rate":   `sum(rate(kafka_consumed_total{service="spi",result="ok"}[20s]))`,
		// Gauges repetidos por réplica: max, nunca sum.
		"outbox_pending_psp_max": `max(outbox_pending{service=~"psp-.*"})`,
		"outbox_pending_spi_max": `max(outbox_pending{service="spi"})`,
	}
	var wg sync.WaitGroup
	for k, q := range qs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res, err := promQuery(ctx, c, q); err == nil && len(res) > 0 {
				set(k, res[0].val())
			}
		}()
	}
	wg.Wait()
}

// promByPod grava "pod=taxa;..." para provar que as réplicas recebem tráfego.
func promByPod(ctx context.Context, c config, set func(k, v string)) {
	qs := map[string]string{
		"rps_by_pod_antifraude":  `sum by (pod) (rate(http_server_requests_total{service="antifraude",route!~".*(healthz|readyz).*"}[20s]))`,
		"rps_by_pod_dict":        `sum by (pod) (rate(http_server_requests_total{service="dict"}[20s]))`,
		"rps_by_pod_gateway":     `sum by (pod) (rate(envoy_http_downstream_rq_total{envoy_http_conn_manager_prefix="gateway"}[20s]))`,
		"rps_by_pod_opa":         `sum by (pod) (rate(grpc_request_duration_seconds_count[20s]))`,
		"rps_by_pod_spi_consume": `sum by (pod) (rate(kafka_consumed_total{service="spi",result="ok"}[20s]))`,
	}
	for k, q := range qs {
		res, err := promQuery(ctx, c, q)
		if err != nil {
			continue
		}
		var parts []string
		for _, r := range res {
			v := r.val()
			if v == "" {
				continue
			}
			f, _ := strconv.ParseFloat(v, 64)
			parts = append(parts, fmt.Sprintf("%s=%.0f", shortPod(r.Metric["pod"]), f))
		}
		sort.Strings(parts)
		set(k, strings.Join(parts, ";"))
	}
}

var podSuffix = regexp.MustCompile(`^(.*)-[a-z0-9]{8,10}-([a-z0-9]{5})$`)

// shortPod encurta "antifraude-5c9dcb4f5b-7cwhk" para "antifraude-7cwhk".
func shortPod(p string) string {
	if m := podSuffix.FindStringSubmatch(p); m != nil {
		return m[1] + "-" + m[2]
	}
	return p
}

// ---------------------------------------------------------------- kubectl

func kubectl(ctx context.Context, c config, args ...string) error {
	_, err := kubectlOut(ctx, c, args...)
	return err
}

func kubectlOut(ctx context.Context, c config, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--context", c.kctx}, args...)...)
	cmd.Env = append(os.Environ(), "MSYS_NO_PATHCONV=1")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func deployments(ctx context.Context, c config, set func(k, v string)) {
	out, err := kubectlOut(ctx, c, "-n", "pix", "get", "deploy", "-o", "json")
	if err != nil {
		return
	}
	var l struct {
		Items []struct {
			Metadata struct{ Name string }
			Spec     struct{ Replicas int }
			Status   struct{ ReadyReplicas int }
		}
	}
	if json.Unmarshal([]byte(out), &l) != nil {
		return
	}
	for _, it := range l.Items {
		set("replicas_"+it.Metadata.Name, strconv.Itoa(it.Status.ReadyReplicas))
		// spec.replicas é o valor decidido pelo HPA/KEDA (os pods novos podem ainda não estar prontos).
		set("desired_"+it.Metadata.Name, strconv.Itoa(it.Spec.Replicas))
	}
}

func top(ctx context.Context, c config, set func(k, v string)) {
	out, err := kubectlOut(ctx, c, "-n", "pix", "top", "pods", "--no-headers")
	if err != nil {
		return
	}
	sums := map[string]int{}
	for _, ln := range strings.Split(out, "\n") {
		f := strings.Fields(ln)
		if len(f) < 3 {
			continue
		}
		cpu, err := strconv.Atoi(strings.TrimSuffix(f[1], "m"))
		if err != nil {
			continue
		}
		g := ""
		for _, cand := range cpuGroups {
			if strings.HasPrefix(f[0], cand+"-") && len(cand) > len(g) {
				g = cand // o maior prefixo vence
			}
		}
		if g == "" {
			continue
		}
		sums[g] += cpu
	}
	for _, g := range cpuGroups {
		set("cpu_m_"+g, strconv.Itoa(sums[g]))
	}
}

// lag soma o atraso do grupo "spi" em pix.orders e pix.responses: marca d'água alta do tópico menos o offset
// confirmado pelo grupo. (O "rpk group describe" não calcula o LAG neste Redpanda: "missing from list offsets".)
func lag(ctx context.Context, c config, set func(k, v string)) {
	committed := map[string]int64{}
	out, err := kubectlOut(ctx, c, "-n", "pix", "exec", "redpanda-0", "--", "rpk", "group", "describe", "spi")
	if err != nil {
		return
	}
	for _, ln := range strings.Split(out, "\n") {
		f := strings.Fields(ln)
		if len(f) > 3 && (f[0] == "pix.orders" || f[0] == "pix.responses") {
			if v, err := strconv.ParseInt(f[2], 10, 64); err == nil {
				committed[f[0]] += v
			}
		}
	}
	var total int64
	for _, topic := range []string{"pix.orders", "pix.responses"} {
		out, err := kubectlOut(ctx, c, "-n", "pix", "exec", "redpanda-0", "--", "rpk", "topic", "describe", topic, "-p")
		if err != nil {
			return
		}
		var hwm int64
		for _, ln := range strings.Split(out, "\n") {
			f := strings.Fields(ln)
			if len(f) >= 6 {
				if v, err := strconv.ParseInt(f[5], 10, 64); err == nil {
					if _, perr := strconv.Atoi(f[0]); perr == nil {
						hwm += v
					}
				}
			}
		}
		if d := hwm - committed[topic]; d > 0 {
			total += d
		}
	}
	set("spi_lag", strconv.FormatInt(total, 10))
}

func pgStats(ctx context.Context, c config, name string, set func(k, v string)) {
	q := `select count(*) filter (where state='active'), count(*) filter (where wait_event in ('WalSync','WALWrite')),` +
		` count(*) filter (where wait_event_type='Lock'), count(*) from pg_stat_activity where backend_type='client backend'`
	out, err := kubectlOut(ctx, c, "-n", "pix", "exec", "pg-"+name+"-0", "--", "psql", "-U", "urubu", "-d", name, "-At", "-F", ",", "-c", q)
	if err != nil {
		return
	}
	f := strings.Split(strings.TrimSpace(out), ",")
	if len(f) != 4 {
		return
	}
	set("pg_"+name+"_active", f[0])
	set("pg_"+name+"_walsync", f[1])
	set("pg_"+name+"_lock", f[2])
	set("pg_"+name+"_conns", f[3])
}

// ---------------------------------------------------------------- host

func hostMem(ctx context.Context, set func(k, v string)) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command",
		"$m=[math]::Round((Get-CimInstance Win32_OperatingSystem).FreePhysicalMemory/1MB,2);"+
			"$c=(Get-CimInstance Win32_Processor | Measure-Object -Property LoadPercentage -Average).Average;"+
			"\"$m;$c\"").Output()
	if err != nil {
		return
	}
	f := strings.Split(strings.ReplaceAll(strings.TrimSpace(string(out)), ",", "."), ";")
	set("host_free_gb", f[0])
	if len(f) > 1 {
		set("host_cpu_pct", f[1])
	}
}

func nodesMem(ctx context.Context, set func(k, v string)) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "stats", "--no-stream", "--format", "{{.Name}} {{.MemUsage}} {{.CPUPerc}}",
		"urubu-k8s-control-plane", "urubu-k8s-worker", "urubu-k8s-worker2").Output()
	if err != nil {
		return
	}
	total := 0.0
	for _, ln := range strings.Split(string(out), "\n") {
		f := strings.Fields(ln)
		if len(f) < 2 {
			continue
		}
		total += toGB(f[1])
	}
	set("nodes_mem_gb", fmt.Sprintf("%.2f", total))
}

// toGB converte "1.262GiB" ou "883.8MiB" em GiB.
func toGB(s string) float64 {
	switch {
	case strings.HasSuffix(s, "GiB"):
		v, _ := strconv.ParseFloat(strings.TrimSuffix(s, "GiB"), 64)
		return v
	case strings.HasSuffix(s, "MiB"):
		v, _ := strconv.ParseFloat(strings.TrimSuffix(s, "MiB"), 64)
		return v / 1024
	case strings.HasSuffix(s, "KiB"):
		v, _ := strconv.ParseFloat(strings.TrimSuffix(s, "KiB"), 64)
		return v / 1024 / 1024
	}
	return 0
}
