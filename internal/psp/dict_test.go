package psp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

func dictEntry() contracts.KeyEntry {
	return contracts.KeyEntry{
		Key: "bob@banco-b.pix", KeyType: contracts.KeyEmail, ISPB: "00000002", Account: "000007",
		OwnerName: "Cliente B 007", CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
}

func TestDictClientResolve(t *testing.T) {
	var gotPayer, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPayer = r.Header.Get(contracts.HeaderPayerID)
		gotPath = r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(dictEntry())
	}))
	defer srv.Close()
	c := NewDictClient(srv.URL+"/", srv.Client())

	entry, err := c.Resolve(context.Background(), "bob@banco-b.pix", "cliente-a-001")

	require.NoError(t, err)
	assert.Equal(t, dictEntry(), entry)
	assert.Equal(t, "cliente-a-001", gotPayer)
	assert.Equal(t, "/v1/keys/bob@banco-b.pix", gotPath)
}

func TestDictClientEscapesTheKeyInThePath(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c := NewDictClient(srv.URL, srv.Client())

	_, err := c.Resolve(context.Background(), "a/b c?d", "p")

	require.ErrorIs(t, err, ErrKeyNotFound)
	assert.Equal(t, "/v1/keys/a%2Fb%20c%3Fd", gotPath, "a chave não pode escapar do segmento de caminho")
}

func TestDictClientStatusMapping(t *testing.T) {
	tests := []struct {
		name   string
		status int
		header map[string]string
		check  func(t *testing.T, err error)
	}{
		{"404 é chave inexistente", 404, nil, func(t *testing.T, err error) { assert.ErrorIs(t, err, ErrKeyNotFound) }},
		{"429 repassa o Retry-After", 429, map[string]string{"Retry-After": "3"}, func(t *testing.T, err error) {
			var rl *RateLimitedError
			require.ErrorAs(t, err, &rl)
			assert.Equal(t, "3", rl.RetryAfter)
		}},
		{"500 é indisponível", 500, nil, func(t *testing.T, err error) {
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrKeyNotFound)
			var rl *RateLimitedError
			assert.False(t, errors.As(err, &rl))
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				for k, v := range tc.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			c := NewDictClient(srv.URL, srv.Client())

			_, err := c.Resolve(context.Background(), "k@x.pix", "p")

			tc.check(t, err)
			assert.Equal(t, int32(1), hits.Load(), "resposta definitiva do DICT não é repetida")
		})
	}
}

// Erro de rede (conexão derrubada no meio) é repetido UMA vez.
func TestDictClientRetriesOnceOnNetworkError(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			_ = conn.Close() // derruba a conexão sem responder
			return
		}
		_ = json.NewEncoder(w).Encode(dictEntry())
	}))
	defer srv.Close()
	c := NewDictClient(srv.URL, srv.Client())

	entry, err := c.Resolve(context.Background(), "bob@banco-b.pix", "p")

	require.NoError(t, err)
	assert.Equal(t, "000007", entry.Account)
	assert.Equal(t, int32(2), hits.Load())
}

func TestDictClientGivesUpAfterTwoNetworkErrors(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	}))
	defer srv.Close()
	c := NewDictClient(srv.URL, srv.Client())

	_, err := c.Resolve(context.Background(), "bob@banco-b.pix", "p")

	require.Error(t, err)
	assert.Equal(t, int32(2), hits.Load(), "uma tentativa e uma repetição")
}

func TestDictClientLookupTimesOut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer srv.Close()
	c := NewDictClient(srv.URL, srv.Client())

	start := time.Now()
	_, err := c.Resolve(context.Background(), "bob@banco-b.pix", "p")

	require.Error(t, err)
	// 2 tentativas de 1s; com folga para a máquina lenta.
	assert.Less(t, time.Since(start), 4*time.Second)
}

func TestDictClientRegister(t *testing.T) {
	tests := []struct {
		status int
		want   RegisterResult
		err    bool
	}{
		{http.StatusCreated, RegisterOK, false},
		{http.StatusOK, RegisterOK, false},
		{http.StatusConflict, RegisterConflict, false},
		{http.StatusInternalServerError, 0, true},
		{http.StatusTooManyRequests, 0, true},
		{http.StatusBadRequest, 0, true},
	}
	for _, tc := range tests {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var got contracts.RegisterKeyRequest
			var gotPath, gotMethod string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotMethod = r.URL.Path, r.Method
				require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			c := NewDictClient(srv.URL, srv.Client())
			body := contracts.RegisterKeyRequest{
				KeyType: contracts.KeyEmail, ISPB: "00000001", Account: "000001", OwnerID: "cliente-a-001", OwnerName: "Cliente A 001",
			}

			res, err := c.Register(context.Background(), "cliente-a-001@urubu.pix", body)

			assert.Equal(t, http.MethodPut, gotMethod)
			assert.Equal(t, "/v1/keys/cliente-a-001@urubu.pix", gotPath)
			assert.Equal(t, body, got)
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, res)
		})
	}
}
