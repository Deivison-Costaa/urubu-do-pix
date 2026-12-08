package testkit

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMTLSClientsWithGeneratedCerts exercita os clientes mTLS do kit com os
// certificados reais do cmd/certgen (deploy/certs), contra um servidor local
// que se apresenta como o DICT. Pula se os certificados ainda não foram gerados.
func TestMTLSClientsWithGeneratedCerts(t *testing.T) {
	env := NewEnv()
	for _, f := range []string{"ca.crt", "dict.crt", "dict.key", "tester.crt", "psp-b.crt", "psp-b.key"} {
		if _, err := os.Stat(filepath.Join(env.CertsDir, f)); err != nil {
			t.Skipf("certificados do certgen ausentes (%s): rode make up", f)
		}
	}

	pool, err := env.CAPool()
	require.NoError(t, err)
	serverPair, err := tls.LoadX509KeyPair(filepath.Join(env.CertsDir, "dict.crt"), filepath.Join(env.CertsDir, "dict.key"))
	require.NoError(t, err)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cn := r.TLS.PeerCertificates[0].Subject.CommonName
		if cn != "tester" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13, // igual ao pkg/platform.ServerTLS
		Certificates: []tls.Certificate{serverPair},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
	}
	srv.StartTLS()
	defer srv.Close()

	ctx := context.Background()
	get := func(hc *http.Client) (Response, error) {
		return Do(ctx, hc, http.MethodGet, srv.URL+"/v1/keys/x", nil, nil)
	}

	hc, err := env.MTLSClient("dict")
	require.NoError(t, err)
	resp, err := get(hc)
	require.NoError(t, err, "o certificado tester deve passar com ServerName=dict")
	assert.Equal(t, http.StatusOK, resp.Status)

	hc, err = env.MTLSClientAs("psp-b", "dict")
	require.NoError(t, err)
	resp, err = get(hc)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, resp.Status, "o servidor enxerga o CN psp-b")

	hc, err = env.NoCertClient("dict")
	require.NoError(t, err)
	_, err = get(hc)
	assert.Error(t, err, "sem certificado cliente a conexão precisa falhar")
	t.Logf("sem certificado: %v", err)

	for _, cn := range []string{"tester", "psp-a"} {
		hc, err = env.RogueCAClient("dict", cn)
		require.NoError(t, err)
		_, err = get(hc)
		assert.Error(t, err, "CA estranha (CN=%s) precisa falhar", cn)
		t.Logf("CA estranha CN=%s: %v", cn, err)
	}

	// Servidor com nome errado no certificado é recusado pelo cliente.
	hc, err = env.MTLSClient("spi")
	require.NoError(t, err)
	_, err = get(hc)
	assert.Error(t, err)
}
