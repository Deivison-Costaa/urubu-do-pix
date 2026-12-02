package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPercentile(t *testing.T) {
	lat := []time.Duration{50, 10, 40, 20, 30}
	if got := percentile(lat, 0.99); got != 40 {
		t.Errorf("p99 = %v, want 40", got)
	}
	if got := percentile(lat, 0); got != 10 {
		t.Errorf("p0 = %v, want 10", got)
	}
	if got := percentile(nil, 0.99); got != 0 {
		t.Errorf("p99 of empty = %v, want 0", got)
	}
	// A entrada não pode ser reordenada.
	if lat[0] != 50 {
		t.Errorf("percentile mutated its input: %v", lat)
	}
}

func TestStatsDrainStartsNewWindow(t *testing.T) {
	s := newStats()
	s.record(result{kind: "ok", status: 200, modelVersion: "v1", latency: time.Millisecond})
	s.record(result{kind: "ok", status: 500, latency: time.Millisecond})
	s.record(result{kind: "transport"})
	s.record(result{kind: "dropped"})

	w := s.drain()
	if w.Total != 4 || w.Status["200"] != 1 || w.Status["500"] != 1 || w.ModelVersion["v1"] != 1 {
		t.Errorf("unexpected window: %+v", w)
	}
	if w.Transport != 1 || w.Dropped != 1 {
		t.Errorf("transport/dropped = %d/%d, want 1/1", w.Transport, w.Dropped)
	}
	if again := s.drain(); again.Total != 0 {
		t.Errorf("second drain Total = %d, want 0", again.Total)
	}
}

func TestNewScoreRequestIsValid(t *testing.T) {
	seen := map[string]bool{}
	for n := range uint64(200) {
		r := newScoreRequest(n)
		if r.EndToEndID == "" || r.AmountCents <= 0 {
			t.Fatalf("invalid request: %+v", r)
		}
		if seen[r.EndToEndID] {
			t.Fatalf("duplicate EndToEndID %q", r.EndToEndID)
		}
		seen[r.EndToEndID] = true
	}
}

func TestFireClassifiesResponses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/boom" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"model_version": "v2"})
	}))
	defer srv.Close()

	ctx := context.Background()
	ok := fire(ctx, srv.Client(), srv.URL+"/ok", 1)
	if ok.kind != "ok" || ok.status != 200 || ok.modelVersion != "v2" {
		t.Errorf("ok result = %+v", ok)
	}
	bad := fire(ctx, srv.Client(), srv.URL+"/boom", 2)
	if bad.kind != "ok" || bad.status != 500 || bad.modelVersion != "" {
		t.Errorf("500 result = %+v", bad)
	}
	srv.Close()
	down := fire(ctx, srv.Client(), srv.URL+"/ok", 3)
	if down.kind != "transport" {
		t.Errorf("closed server result = %+v, want transport error", down)
	}
}
