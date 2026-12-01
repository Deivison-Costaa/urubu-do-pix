package platform

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// startMTLSServer sobe um servidor httptest com ServerTLS e RequirePeers; o
// handler responde com a identidade do chamador.
func startMTLSServer(t *testing.T, serverCfg TLSConfig, allowed ...string) *httptest.Server {
	t.Helper()
	serverTLS, err := ServerTLS(serverCfg)
	require.NoError(t, err)

	whoami := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, PeerIdentity(r))
	})
	srv := httptest.NewUnstartedServer(RequirePeers(true, allowed...)(whoami))
	srv.TLS = serverTLS
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func mtlsClient(t *testing.T, cfg TLSConfig, serverName string) *http.Client {
	t.Helper()
	tlsCfg, err := ClientTLS(cfg, serverName)
	require.NoError(t, err)
	c := NewHTTPClient(tlsCfg, 5*time.Second)
	t.Cleanup(c.CloseIdleConnections)
	return c
}

func TestMTLSPeerAuthorization(t *testing.T) {
	pki := newTestPKI(t)
	serverCfg := pki.issue(t, "dict")
	srv := startMTLSServer(t, serverCfg, "gateway", "psp-*")

	t.Run("cliente gateway passa", func(t *testing.T) {
		client := mtlsClient(t, pki.issue(t, "gateway"), "")
		resp, err := client.Get(srv.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "gateway", string(body))
	})

	t.Run("curinga psp-* aceita psp-b", func(t *testing.T) {
		client := mtlsClient(t, pki.issue(t, "psp-b"), "")
		resp, err := client.Get(srv.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "psp-b", string(body))
	})

	t.Run("cliente intruso recebe 403 FORBIDDEN", func(t *testing.T) {
		client := mtlsClient(t, pki.issue(t, "intruso"), "")
		resp, err := client.Get(srv.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Content-Type"), "application/json")

		var body contracts.ErrorBody
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		assert.Equal(t, contracts.CodeForbidden, body.Error.Code)
		assert.NotEmpty(t, body.Error.Message)
	})

	t.Run("prefixo sem o traço do curinga não casa", func(t *testing.T) {
		client := mtlsClient(t, pki.issue(t, "pspx"), "")
		resp, err := client.Get(srv.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	t.Run("cliente sem certificado falha no handshake", func(t *testing.T) {
		noCert := NewHTTPClient(&tls.Config{
			MinVersion: tls.VersionTLS13,
			RootCAs:    mustPool(t, pki.caFile),
		}, 5*time.Second)
		t.Cleanup(noCert.CloseIdleConnections)

		resp, err := noCert.Get(srv.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err, "o servidor exige certificado cliente")
	})

	t.Run("certificado de outra CA é rejeitado", func(t *testing.T) {
		// O cliente confia na CA do servidor (senão o erro seria do lado do
		// cliente), mas apresenta um certificado emitido por outra CA.
		other := newTestPKI(t)
		cfg := other.issue(t, "gateway")
		cfg.CAFile = pki.caFile
		client := mtlsClient(t, cfg, "")

		resp, err := client.Get(srv.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)
	})

	t.Run("TLS 1.2 é recusado", func(t *testing.T) {
		cfg := pki.issue(t, "gateway2")
		tlsCfg, err := ClientTLS(cfg, "")
		require.NoError(t, err)
		tlsCfg.MinVersion = tls.VersionTLS12
		tlsCfg.MaxVersion = tls.VersionTLS12
		client := NewHTTPClient(tlsCfg, 5*time.Second)
		t.Cleanup(client.CloseIdleConnections)

		resp, err := client.Get(srv.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)
	})
}

func TestClientTLSServerName(t *testing.T) {
	pki := newTestPKI(t)
	srv := startMTLSServer(t, pki.issue(t, "dict"), "gateway")
	cfg := pki.issue(t, "gateway")

	// "dict" consta nos SANs do certificado do servidor.
	resp, err := mtlsClient(t, cfg, "dict").Get(srv.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Um nome que não consta no certificado falha na verificação.
	resp, err = mtlsClient(t, cfg, "outro-host").Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
}

func TestServerAndClientTLSConfig(t *testing.T) {
	pki := newTestPKI(t)
	cfg := pki.issue(t, "psp-a")

	s, err := ServerTLS(cfg)
	require.NoError(t, err)
	assert.Equal(t, uint16(tls.VersionTLS13), s.MinVersion)
	assert.Equal(t, tls.RequireAndVerifyClientCert, s.ClientAuth)
	assert.NotNil(t, s.ClientCAs)
	assert.Len(t, s.Certificates, 1)

	c, err := ClientTLS(cfg, "dict")
	require.NoError(t, err)
	assert.Equal(t, uint16(tls.VersionTLS13), c.MinVersion)
	assert.Equal(t, "dict", c.ServerName)
	assert.NotNil(t, c.RootCAs)
	assert.Len(t, c.Certificates, 1)
}

func TestTLSConfigErrors(t *testing.T) {
	pki := newTestPKI(t)
	good := pki.issue(t, "psp-a")
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "lixo.pem")
	require.NoError(t, os.WriteFile(notPEM, []byte("isto não é PEM"), 0o600))

	tests := []struct {
		name string
		cfg  TLSConfig
	}{
		{"vazio", TLSConfig{}},
		{"sem chave", TLSConfig{CAFile: good.CAFile, CertFile: good.CertFile}},
		{"ca inexistente", TLSConfig{CAFile: filepath.Join(dir, "nao-existe"), CertFile: good.CertFile, KeyFile: good.KeyFile}},
		{"ca inválida", TLSConfig{CAFile: notPEM, CertFile: good.CertFile, KeyFile: good.KeyFile}},
		{"cert inválido", TLSConfig{CAFile: good.CAFile, CertFile: notPEM, KeyFile: good.KeyFile}},
		{"chave não bate com o cert", TLSConfig{CAFile: good.CAFile, CertFile: good.CertFile, KeyFile: pki.issue(t, "outra").KeyFile}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ServerTLS(tt.cfg)
			assert.Error(t, err)
			_, err = ClientTLS(tt.cfg, "")
			assert.Error(t, err)
		})
	}
}

func TestPeerIdentityWithoutTLS(t *testing.T) {
	assert.Equal(t, "", PeerIdentity(httptest.NewRequest(http.MethodGet, "/", nil)))
	assert.Equal(t, "", PeerIdentity(nil))

	// Certificado apresentado mas não verificado não conta como identidade.
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.TLS = &tls.ConnectionState{}
	assert.Equal(t, "", PeerIdentity(r))
}

func TestRequirePeersDisabledIsNoop(t *testing.T) {
	h := RequirePeers(false, "ninguem")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusNoContent, rec.Code)
}

func TestRequirePeersEnabledWithoutPeerIsForbidden(t *testing.T) {
	called := false
	h := RequirePeers(true, "*")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.False(t, called)
}

func TestPeerAllowed(t *testing.T) {
	tests := []struct {
		cn      string
		allowed []string
		want    bool
	}{
		{"gateway", []string{"gateway"}, true},
		{"gateway", []string{"gateway", "tester"}, true},
		{"tester", []string{"gateway", "tester"}, true},
		{"gateway-2", []string{"gateway"}, false},
		{"psp-a", []string{"psp-*"}, true},
		{"psp-", []string{"psp-*"}, true},
		{"psp", []string{"psp-*"}, false},
		{"xpsp-a", []string{"psp-*"}, false},
		{"anything", []string{"*"}, true},
		{"gateway", nil, false},
		{"gateway", []string{}, false},
		{"psp-*", []string{"psp-a"}, false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, peerAllowed(tt.cn, tt.allowed), "cn=%q allowed=%v", tt.cn, tt.allowed)
	}
}
