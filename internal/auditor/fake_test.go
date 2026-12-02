package auditor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// fakeCluster simula o SPI e os três PSPs com httptest (TLS desligado),
// servindo os dados de in e paginando as listas por EndToEndID como os
// serviços reais devem fazer. Os ganchos rodam com o mutex travado, antes de a
// requisição ser respondida, e podem alterar f.in para simular o sistema em
// movimento.
type fakeCluster struct {
	t  *testing.T
	mu sync.Mutex

	in Input // dados servidos; Input.Quiescent é ignorado

	servers map[string]*httptest.Server // "spi" e ISPBs

	snapshotCalls map[string]int // por fonte
	requests      []string       // "<fonte> <path>?<query>" das listas
	status        map[string]int // fonte -> status HTTP forçado

	snapshotHook func(source string, n int)
	listHook     func(source string, n int) // n = requisição de lista nº n da fonte
	listCalls    map[string]int
}

func newFakeCluster(t *testing.T, in Input) *fakeCluster {
	t.Helper()
	f := &fakeCluster{
		t:             t,
		in:            in,
		servers:       map[string]*httptest.Server{},
		snapshotCalls: map[string]int{},
		listCalls:     map[string]int{},
		status:        map[string]int{},
	}
	for _, source := range []string{"spi", ispbA, ispbB, ispbC} {
		srv := httptest.NewServer(f.handler(source))
		t.Cleanup(srv.Close)
		f.servers[source] = srv
	}
	return f
}

func (f *fakeCluster) config(pageSize int) Config {
	cfg := Config{SPIURL: f.servers["spi"].URL, PageSize: pageSize, Interval: 10 * time.Millisecond}
	for _, ispb := range []string{ispbA, ispbB, ispbC} {
		cfg.PSPs = append(cfg.PSPs, PSPTarget{ISPB: ispb, URL: f.servers[ispb].URL})
	}
	return cfg
}

func (f *fakeCluster) collector(pageSize int) *Collector {
	f.t.Helper()
	col, err := NewCollector(f.config(pageSize), func(string) (*http.Client, error) {
		return &http.Client{Timeout: 5 * time.Second}, nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return col
}

// fastOptions encurta as esperas do Checker para os testes.
func fastOptions() Options {
	return Options{PollInterval: 5 * time.Millisecond, StableGap: 20 * time.Millisecond, RecheckDelay: 5 * time.Millisecond}
}

func (f *fakeCluster) checker(opts Options) *Checker {
	f.t.Helper()
	return NewChecker(f.collector(0), opts)
}

// locked executa fn com o mutex travado (para ler ou alterar o estado).
func (f *fakeCluster) locked(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeCluster) snapshotRounds() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshotCalls["spi"]
}

func (f *fakeCluster) listRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeCluster) handler(source string) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET "+pathSnapshot, func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.snapshotCalls[source]++
		if f.snapshotHook != nil {
			f.snapshotHook(source, f.snapshotCalls[source])
		}
		if f.forced(w, source) {
			return
		}
		if source == "spi" {
			snap := f.in.SPI
			snap.TakenAt = time.Now()
			writeFakeJSON(w, snap)
			return
		}
		for _, p := range f.in.PSPs {
			if p.ISPB == source {
				p.TakenAt = time.Now()
				writeFakeJSON(w, p)
				return
			}
		}
		http.NotFound(w, nil)
	})

	mux.HandleFunc("GET "+pathTransfers, func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.noteList(source, r)
		if f.forced(w, source) {
			return
		}
		items, next := fakePage(f.in.Transfers, func(t contracts.AuditTransfer) string { return t.EndToEndID }, r)
		writeFakeJSON(w, contracts.TransferPage{Items: items, Next: next})
	})

	mux.HandleFunc("GET "+pathPayments, func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.noteList(source, r)
		if f.forced(w, source) {
			return
		}
		wantIn := r.URL.Query().Get("direction") == "in"
		var subset []contracts.AuditPayment
		for _, p := range f.in.Payments[source] {
			if (p.Direction == contracts.DirectionIn) == wantIn {
				subset = append(subset, p)
			}
		}
		items, next := fakePage(subset, func(p contracts.AuditPayment) string { return p.EndToEndID }, r)
		writeFakeJSON(w, contracts.AuditPage{Items: items, Next: next})
	})
	return mux
}

// forced responde com o status forçado da fonte, se houver (mutex travado).
func (f *fakeCluster) forced(w http.ResponseWriter, source string) bool {
	if code := f.status[source]; code != 0 {
		http.Error(w, "forced failure", code)
		return true
	}
	return false
}

// noteList registra a requisição de lista e roda o gancho (mutex travado).
func (f *fakeCluster) noteList(source string, r *http.Request) {
	f.requests = append(f.requests, source+" "+r.URL.Path+"?"+r.URL.RawQuery)
	f.listCalls[source]++
	if f.listHook != nil {
		f.listHook(source, f.listCalls[source])
	}
}

// fakePage ordena por chave, descarta o que é <= after e devolve até limit
// itens, com Next = chave do último item se ainda sobrar algum.
func fakePage[T any](all []T, key func(T) string, r *http.Request) ([]T, string) {
	after := r.URL.Query().Get("after")
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit <= 0 {
		limit = 1 << 30
	}
	sorted := append([]T(nil), all...)
	sort.SliceStable(sorted, func(i, j int) bool { return key(sorted[i]) < key(sorted[j]) })

	var rest []T
	for _, it := range sorted {
		if key(it) > after {
			rest = append(rest, it)
		}
	}
	if len(rest) <= limit {
		return rest, ""
	}
	page := rest[:limit]
	return page, key(page[len(page)-1])
}

func writeFakeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeCluster) snapshotCount(source string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshotCalls[source]
}

// read lê v com o mutex travado (v é escrita pelos ganchos).
func (f *fakeCluster) read(v *int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *v
}
