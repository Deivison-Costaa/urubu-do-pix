//go:build canary

package canary

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	ns           = "urubu"
	rolloutName  = "antifraude"
	manifestPath = "../../deploy/k8s/antifraude.yaml"
	hashLabel    = "rollouts-pod-template-hash"
	replicas     = 5

	// Prazos generosos: a análise de cada passo leva ~60s e o abort ~1 min.
	healthyTimeout = 6 * time.Minute
	abortTimeout   = 4 * time.Minute
)

// kubectl roda kubectl com args e devolve stdout (stderr entra no erro).
func kubectl(args ...string) (string, error) {
	cmd := exec.Command("kubectl", args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func mustKubectl(t *testing.T, args ...string) string {
	t.Helper()
	out, err := kubectl(args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// describe devolve a saída de `kubectl argo rollouts get rollout`, sem cores.
func describe(t *testing.T) string {
	t.Helper()
	return ansi.ReplaceAllString(mustKubectl(t, "argo", "rollouts", "get", "rollout", rolloutName, "-n", ns), "")
}

type envVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type rollout struct {
	Spec struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Env []envVar `json:"env"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		Phase          string `json:"phase"`
		Message        string `json:"message"`
		Abort          bool   `json:"abort"`
		StableRS       string `json:"stableRS"`
		CurrentPodHash string `json:"currentPodHash"`
		ReadyReplicas  int    `json:"readyReplicas"`
	} `json:"status"`
}

func getRollout() (rollout, error) {
	var r rollout
	out, err := kubectl("get", "rollout", rolloutName, "-n", ns, "-o", "json")
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal([]byte(out), &r)
}

// envIndex acha o índice de uma variável de ambiente pelo nome.
func (r rollout) envIndex(name string) int {
	for i, e := range r.Spec.Template.Spec.Containers[0].Env {
		if e.Name == name {
			return i
		}
	}
	return -1
}

func (r rollout) envValue(name string) string {
	if i := r.envIndex(name); i >= 0 {
		return r.Spec.Template.Spec.Containers[0].Env[i].Value
	}
	return ""
}

// setVersion cria uma nova versão do antifraude (um novo template de pod),
// trocando MODEL_VERSION e ANTIFRAUDE_ERROR_RATE com um JSON patch (Rollout é
// CRD: não aceita strategic merge). Devolve o instante do patch.
func setVersion(t *testing.T, model, errorRate string) time.Time {
	t.Helper()
	r, err := getRollout()
	if err != nil {
		t.Fatal(err)
	}
	im, ie := r.envIndex("MODEL_VERSION"), r.envIndex("ANTIFRAUDE_ERROR_RATE")
	if im < 0 || ie < 0 {
		t.Fatalf("env MODEL_VERSION/ANTIFRAUDE_ERROR_RATE ausentes no Rollout")
	}
	patch := fmt.Sprintf(`[{"op":"replace","path":"/spec/template/spec/containers/0/env/%d/value","value":%q},`+
		`{"op":"replace","path":"/spec/template/spec/containers/0/env/%d/value","value":%q}]`, im, model, ie, errorRate)
	start := time.Now()
	mustKubectl(t, "patch", "rollout", rolloutName, "-n", ns, "--type=json", "-p", patch)
	return start
}

// poll chama cond a cada segundo até ela ser verdadeira ou o prazo estourar.
func poll(timeout time.Duration, cond func() (bool, error)) (time.Duration, error) {
	start := time.Now()
	for {
		ok, err := cond()
		if err == nil && ok {
			return time.Since(start), nil
		}
		if time.Since(start) > timeout {
			if err != nil {
				return time.Since(start), err
			}
			return time.Since(start), fmt.Errorf("prazo de %s estourado", timeout)
		}
		time.Sleep(time.Second)
	}
}

// healthy: Rollout Healthy, estável == atual e as 5 réplicas prontas.
func healthy() (bool, error) {
	r, err := getRollout()
	if err != nil {
		return false, err
	}
	s := r.Status
	return s.Phase == "Healthy" && s.StableRS != "" && s.StableRS == s.CurrentPodHash && s.ReadyReplicas == replicas, nil
}

// resetBaseline reaplica o manifesto do Git (estável v1, sem erro) e espera
// ficar Healthy. Se o Rollout estava numa versão diferente, o Argo trata como
// volta direta ao ReplicaSet estável (sem repassar pelos passos do canary).
func resetBaseline(t *testing.T) {
	t.Helper()
	mustKubectl(t, "apply", "-f", manifestPath)
	if _, err := poll(healthyTimeout, healthy); err != nil {
		t.Fatalf("o Rollout não voltou a Healthy na versão base: %v\n%s", err, describe(t))
	}
	r, _ := getRollout()
	if r.envValue("MODEL_VERSION") != "v1" || r.envValue("ANTIFRAUDE_ERROR_RATE") != "0" {
		t.Fatalf("base inesperada: MODEL_VERSION=%s ANTIFRAUDE_ERROR_RATE=%s",
			r.envValue("MODEL_VERSION"), r.envValue("ANTIFRAUDE_ERROR_RATE"))
	}
}

type pod struct {
	Metadata struct {
		Name              string            `json:"name"`
		Labels            map[string]string `json:"labels"`
		DeletionTimestamp *string           `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		Containers []struct {
			Env []envVar `json:"env"`
		} `json:"containers"`
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

// antifraudePods lista os pods do antifraude que não estão sendo encerrados.
func antifraudePods() ([]pod, error) {
	out, err := kubectl("get", "pods", "-n", ns, "-l", "app=antifraude", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []pod `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, err
	}
	var live []pod
	for _, p := range list.Items {
		if p.Metadata.DeletionTimestamp == nil {
			live = append(live, p)
		}
	}
	return live, nil
}

func (p pod) env(name string) string {
	for _, e := range p.Spec.Containers[0].Env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

// onlyHash confere que todos os pods vivos têm o hash dado e devolve a contagem.
func onlyHash(hash string) (int, bool, error) {
	pods, err := antifraudePods()
	if err != nil {
		return 0, false, err
	}
	for _, p := range pods {
		if p.Metadata.Labels[hashLabel] != hash {
			return len(pods), false, nil
		}
	}
	return len(pods), true, nil
}

type analysisRun struct {
	Metadata struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Status struct {
		Phase   string `json:"phase"`
		Message string `json:"message"`
	} `json:"status"`
}

// analysisRuns devolve as AnalysisRuns do ReplicaSet de hash dado.
func analysisRuns(t *testing.T, hash string) []analysisRun {
	t.Helper()
	out := mustKubectl(t, "get", "analysisrun", "-n", ns, "-o", "json")
	var list struct {
		Items []analysisRun `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	var runs []analysisRun
	for _, ar := range list.Items {
		if strings.Contains(ar.Metadata.Name, hash) {
			runs = append(runs, ar)
		}
	}
	return runs
}

// loadgenWindows soma as janelas de log do gerador de carga desde since.
type loadTotals struct {
	Requests, Errors5xx, Transport int
	ByModel                        map[string]int
}

func loadgenSince(t *testing.T, since time.Time) loadTotals {
	t.Helper()
	out := mustKubectl(t, "logs", "-n", ns, "deploy/loadgen", "--since-time="+since.UTC().Format(time.RFC3339))
	tot := loadTotals{ByModel: map[string]int{}}
	for _, line := range strings.Split(out, "\n") {
		var w struct {
			Msg       string         `json:"msg"`
			Requests  int            `json:"requests"`
			Errors5xx int            `json:"errors_5xx"`
			Transport int            `json:"transport_errors"`
			Model     map[string]int `json:"model_version"`
		}
		if json.Unmarshal([]byte(line), &w) != nil || w.Msg != "window" {
			continue
		}
		tot.Requests += w.Requests
		tot.Errors5xx += w.Errors5xx
		tot.Transport += w.Transport
		for k, v := range w.Model {
			tot.ByModel[k] += v
		}
	}
	return tot
}

// promQuery consulta o Prometheus do cluster pelo proxy do API server e devolve
// o primeiro valor do vetor (ou ok=false se vazio).
func promQuery(t *testing.T, query string) (float64, bool) {
	t.Helper()
	raw := "/api/v1/namespaces/" + ns + "/services/prometheus:web/proxy/api/v1/query?query=" + url.QueryEscape(query)
	out := mustKubectl(t, "get", "--raw", raw)
	var resp struct {
		Data struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data.Result) == 0 {
		return 0, false
	}
	v, _ := strconv.ParseFloat(fmt.Sprint(resp.Data.Result[0].Value[1]), 64)
	return v, true
}

func TestMain(m *testing.M) {
	if _, err := kubectl("get", "rollout", rolloutName, "-n", ns); err != nil {
		fmt.Println("cluster do canary fora do ar (rode: bash deploy/k8s/setup.sh):", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// TestCanaryBom: v2 sem erro passa pelas duas análises e vira a versão estável.
func TestCanaryBom(t *testing.T) {
	resetBaseline(t)
	before, _ := getRollout()
	oldStable := before.Status.StableRS

	start := setVersion(t, "v2", "0")
	took, err := poll(healthyTimeout, func() (bool, error) {
		ok, err := healthy()
		if !ok || err != nil {
			return false, err
		}
		r, _ := getRollout()
		return r.Status.StableRS != oldStable && r.envValue("MODEL_VERSION") == "v2", nil
	})
	if err != nil {
		t.Fatalf("o canary bom não foi promovido: %v\n%s", err, describe(t))
	}
	t.Logf("canary bom promovido a 100%% e Healthy em %s", took.Round(time.Second))
	t.Logf("\n%s", describe(t))

	after, _ := getRollout()
	n, all, err := onlyHash(after.Status.StableRS)
	if err != nil || !all || n != replicas {
		t.Errorf("pods: %d vivos, todos no ReplicaSet estável novo = %v (err %v), want %d", n, all, err, replicas)
	}
	pods, _ := antifraudePods()
	for _, p := range pods {
		if p.env("MODEL_VERSION") != "v2" || p.env("ANTIFRAUDE_ERROR_RATE") != "0" {
			t.Errorf("pod %s não está na v2 sem erro", p.Metadata.Name)
		}
	}
	runs := analysisRuns(t, after.Status.StableRS)
	ok := 0
	for _, ar := range runs {
		t.Logf("AnalysisRun %s: %s", ar.Metadata.Name, ar.Status.Phase)
		if ar.Status.Phase == "Successful" {
			ok++
		}
	}
	if ok < 2 {
		t.Errorf("AnalysisRuns Successful = %d, want 2 (uma por passo de análise)", ok)
	}
	tot := loadgenSince(t, start)
	t.Logf("carga durante o rollout: %+v", tot)
	if tot.Errors5xx != 0 {
		t.Errorf("o gerador viu %d erros 5xx durante um canary bom", tot.Errors5xx)
	}
}

// TestCanaryRuim: v2 com 5% de 500 reprova na análise; o Argo aborta e o
// tráfego volta 100% para a versão estável anterior, sem intervenção.
func TestCanaryRuim(t *testing.T) {
	resetBaseline(t)
	before, _ := getRollout()
	stable := before.Status.StableRS

	start := setVersion(t, "v2", "0.05")
	var abortedAt time.Time
	took, err := poll(abortTimeout, func() (bool, error) {
		r, err := getRollout()
		if err != nil {
			return false, err
		}
		if r.Status.Abort {
			abortedAt = time.Now()
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("o rollout ruim não foi abortado: %v\n%s", err, describe(t))
	}
	t.Logf("TEMPO do início do rollout (patch) até o abort: %s", took.Round(100*time.Millisecond))

	cleanTook, err := poll(2*time.Minute, func() (bool, error) {
		n, all, err := onlyHash(stable)
		return all && n >= replicas, err
	})
	if err != nil {
		t.Fatalf("sobraram pods fora da versão estável: %v\n%s", err, describe(t))
	}
	trafficBack := abortedAt.Add(cleanTook).Sub(start)
	t.Logf("TEMPO do início até só restarem pods estáveis (tráfego 100%% estável): %s", trafficBack.Round(100*time.Millisecond))
	t.Logf("\n%s", describe(t))

	after, _ := getRollout()
	t.Logf("status: phase=%s abort=%v message=%q", after.Status.Phase, after.Status.Abort, after.Status.Message)
	if after.Status.Phase != "Degraded" {
		t.Errorf("phase = %s, want Degraded (abortado)", after.Status.Phase)
	}
	if after.Status.StableRS != stable {
		t.Errorf("stableRS mudou de %s para %s: a versão estável não deveria trocar", stable, after.Status.StableRS)
	}
	pods, _ := antifraudePods()
	for _, p := range pods {
		if p.env("MODEL_VERSION") != "v1" || p.env("ANTIFRAUDE_ERROR_RATE") != "0" {
			t.Errorf("pod %s não é a versão estável v1", p.Metadata.Name)
		}
	}
	failed := false
	for _, ar := range analysisRuns(t, after.Status.CurrentPodHash) {
		t.Logf("AnalysisRun %s: %s (%s)", ar.Metadata.Name, ar.Status.Phase, ar.Status.Message)
		failed = failed || ar.Status.Phase == "Failed"
	}
	if !failed {
		t.Errorf("nenhum AnalysisRun Failed para o canary")
	}

	// Prova de tráfego: depois de uma folga para a janela do Prometheus andar,
	// o canary não recebe mais requisições e o gerador só vê a v1, sem 5xx.
	time.Sleep(25 * time.Second)
	canaryRate, has := promQuery(t, fmt.Sprintf(
		`sum(rate(http_server_requests_total{rollouts_pod_template_hash=%q,route="POST /v1/score"}[15s]))`, after.Status.CurrentPodHash))
	t.Logf("req/s no hash do canary (janela 15s): %v (série existe: %v)", canaryRate, has)
	if has && canaryRate > 0 {
		t.Errorf("o hash do canary ainda recebe %.3f req/s", canaryRate)
	}
	stableRate, _ := promQuery(t, fmt.Sprintf(
		`sum(rate(http_server_requests_total{rollouts_pod_template_hash=%q,route="POST /v1/score"}[15s]))`, stable))
	t.Logf("req/s no hash estável (janela 15s): %.1f", stableRate)
	if stableRate < 40 {
		t.Errorf("o estável recebe só %.1f req/s, esperado ~50", stableRate)
	}
	tail := loadgenSince(t, time.Now().Add(-15*time.Second))
	t.Logf("gerador de carga nos últimos 15s: %+v", tail)
	if len(tail.ByModel) != 1 || tail.ByModel["v1"] == 0 || tail.Errors5xx != 0 {
		t.Errorf("o gerador deveria ver só v1 e 0 erros 5xx: %+v", tail)
	}
	during := loadgenSince(t, start)
	t.Logf("carga desde o patch (inclui a janela do canary): %+v", during)

	// Volta o Rollout para Healthy declarando de novo a versão estável do Git.
	resetBaseline(t)
	t.Logf("Rollout restaurado:\n%s", describe(t))
}
