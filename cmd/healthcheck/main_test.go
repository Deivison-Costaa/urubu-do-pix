package main

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statusServer devolve um servidor que responde sempre com o status dado.
func statusServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRun_StatusCodes(t *testing.T) {
	tests := []struct {
		name   string
		status int
		want   int
	}{
		{"200 ok", http.StatusOK, 0},
		{"204 sem conteudo", http.StatusNoContent, 0},
		{"299 limite superior de 2xx", 299, 0},
		{"301 redirect nao e seguido", http.StatusMovedPermanently, 1},
		{"404 nao encontrado", http.StatusNotFound, 1},
		{"500 erro interno", http.StatusInternalServerError, 1},
		{"503 indisponivel", http.StatusServiceUnavailable, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := statusServer(t, tt.status)
			var stderr bytes.Buffer

			got := run([]string{srv.URL + "/readyz"}, time.Second, &stderr)

			assert.Equal(t, tt.want, got)
			if tt.want != 0 {
				assert.Contains(t, stderr.String(), "healthcheck:")
			} else {
				assert.Empty(t, stderr.String())
			}
		})
	}
}

func TestRun_FazGETNoCaminhoInformado(t *testing.T) {
	var method, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
	}))
	t.Cleanup(srv.Close)

	got := run([]string{srv.URL + "/readyz"}, time.Second, &bytes.Buffer{})

	require.Equal(t, 0, got)
	assert.Equal(t, http.MethodGet, method)
	assert.Equal(t, "/readyz", path)
}

func TestRun_Timeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	start := time.Now()
	got := run([]string{srv.URL}, 100*time.Millisecond, &bytes.Buffer{})

	assert.Equal(t, 1, got)
	assert.Less(t, time.Since(start), 2*time.Second, "deve abortar perto do timeout, nao esperar o servidor")
}

func TestRun_ConexaoRecusada(t *testing.T) {
	// Reserva uma porta livre e a libera em seguida, para ninguem escutar nela.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())

	var stderr bytes.Buffer
	got := run([]string{"http://" + addr + "/readyz"}, time.Second, &stderr)

	assert.Equal(t, 1, got)
	assert.NotEmpty(t, stderr.String())
}

func TestRun_ArgumentosInvalidos(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"sem argumentos", nil},
		{"argumentos demais", []string{"http://localhost:1", "http://localhost:2"}},
		{"sem esquema", []string{"localhost:9100/readyz"}},
		{"esquema nao http", []string{"ftp://localhost/readyz"}},
		{"sem host", []string{"http:///readyz"}},
		{"vazio", []string{""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer

			got := run(tt.args, time.Second, &stderr)

			assert.Equal(t, 1, got)
			assert.NotEmpty(t, stderr.String())
		})
	}
}
