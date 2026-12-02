package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// pki é uma CA de laboratório que emite certificados de serviço (CN =
// identidade), válidos para 127.0.0.1, como o certgen faz para o Compose.
type pki struct {
	dir    string
	caCert *x509.Certificate
	caKey  *ecdsa.PrivateKey
	caFile string
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "urubu-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	p := &pki{dir: t.TempDir(), caCert: cert, caKey: key}
	p.caFile = filepath.Join(p.dir, "ca.crt")
	require.NoError(t, os.WriteFile(p.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return p
}

// issue emite o certificado de cn e devolve os caminhos do certificado e da chave.
func (p *pki) issue(t *testing.T, cn string) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn, "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, &key.PublicKey, p.caKey)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	certFile = filepath.Join(p.dir, cn+".crt")
	keyFile = filepath.Join(p.dir, cn+".key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certFile, keyFile
}

// tlsServer inicia um servidor mTLS do mesmo jeito que os serviços reais: exige
// certificado cliente da CA e só deixa passar o auditor e o tester (como as
// rotas /internal/v1/audit dos PSPs e do SPI).
func (p *pki) tlsServer(t *testing.T, cn string) func(http.Handler) *httptest.Server {
	t.Helper()
	certFile, keyFile := p.issue(t, cn)
	return func(h http.Handler) *httptest.Server {
		cfg := platform.TLSConfig{Enabled: true, CAFile: p.caFile, CertFile: certFile, KeyFile: keyFile}
		tlsCfg, err := platform.ServerTLS(cfg)
		require.NoError(t, err)
		srv := httptest.NewUnstartedServer(platform.RequirePeers(true, "auditor", "tester")(h))
		srv.TLS = tlsCfg
		srv.StartTLS()
		return srv
	}
}

// useTLSEnv aponta o ambiente do CLI para os certificados de cn.
func (p *pki) useTLSEnv(t *testing.T, cn string) {
	t.Helper()
	certFile, keyFile := p.issue(t, cn)
	t.Setenv("TLS_ENABLED", "true")
	t.Setenv("TLS_CA_FILE", p.caFile)
	t.Setenv("TLS_CERT_FILE", certFile)
	t.Setenv("TLS_KEY_FILE", keyFile)
}

func TestRunCheck_MTLS(t *testing.T) {
	ca := newPKI(t)
	newSystemWith(t, ca.tlsServer(t, "fonte"))
	ca.useTLSEnv(t, "auditor")

	code, stdout, stderr := check(t)

	assert.Equal(t, 0, code, "stderr=%q", stderr)
	assert.True(t, decodeReport(t, stdout).OK)
}

func TestRunCheck_MTLSWithACallerTheSourcesDoNotAcceptExitsOne(t *testing.T) {
	ca := newPKI(t)
	newSystemWith(t, ca.tlsServer(t, "fonte"))
	ca.useTLSEnv(t, "psp-b") // certificado válido da CA, mas de quem não pode auditar

	code, stdout, stderr := check(t)

	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "status 403")
}

func TestRunCheck_MTLSWithACertificateFromAnotherCAExitsOne(t *testing.T) {
	ca := newPKI(t)
	newSystemWith(t, ca.tlsServer(t, "fonte"))
	rogue := newPKI(t)
	certFile, keyFile := rogue.issue(t, "auditor")
	t.Setenv("TLS_ENABLED", "true")
	t.Setenv("TLS_CA_FILE", ca.caFile)
	t.Setenv("TLS_CERT_FILE", certFile)
	t.Setenv("TLS_KEY_FILE", keyFile)

	code, stdout, stderr := check(t)

	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.NotEmpty(t, stderr)
}

func TestRunCheck_MTLSRefusesASourceWithACertificateFromAnotherCA(t *testing.T) {
	ca := newPKI(t)
	rogue := newPKI(t)
	newSystemWith(t, rogue.tlsServer(t, "fonte")) // as fontes se apresentam com certificado de outra CA
	ca.useTLSEnv(t, "auditor")

	code, stdout, stderr := check(t)

	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "certificate")
}

func TestRunServer_MTLSOnlyTesterCanReadTheReport(t *testing.T) {
	ca := newPKI(t)
	newSystemWith(t, ca.tlsServer(t, "fonte"))
	t.Setenv("AUDITOR_INTERVAL", "1h")
	certFile, keyFile := ca.issue(t, "auditor")
	addr := freeAddr(t)
	reg := platform.NewRegistry()
	app := &platform.App{
		Name: "auditor",
		Config: platform.Common{
			ServiceName: "auditor",
			HTTPAddr:    addr,
			TLS:         platform.TLSConfig{Enabled: true, CAFile: ca.caFile, CertFile: certFile, KeyFile: keyFile},
		},
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registry: reg,
		Ops:      platform.NewOps(reg),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runServer(ctx, app) }()

	clientAs := func(cn string) *http.Client {
		cert, key := ca.issue(t, cn)
		tlsCfg, err := platform.ClientTLS(platform.TLSConfig{Enabled: true, CAFile: ca.caFile, CertFile: cert, KeyFile: key}, "127.0.0.1")
		require.NoError(t, err)
		return platform.NewHTTPClient(tlsCfg, 20*time.Second)
	}
	tester := clientAs("tester")

	var rep contracts.AuditReport
	require.Eventually(t, func() bool {
		resp, err := tester.Get("https://" + addr + "/v1/report?wait=5s")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&rep) == nil
	}, 10*time.Second, 50*time.Millisecond, "o tester deve conseguir ler o relatório")
	assert.True(t, rep.OK)
	assert.True(t, rep.Quiescent)

	for _, cn := range []string{"psp-a", "gateway", "auditor"} {
		resp, err := clientAs(cn).Get("https://" + addr + "/v1/report")
		require.NoError(t, err, cn)
		var body bytes.Buffer
		_, _ = body.ReadFrom(resp.Body)
		resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, "%s não pode ler o relatório: %s", cn, body.String())
	}

	// Sem certificado cliente o handshake é recusado.
	plain := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: poolOf(t, ca), MinVersion: tls.VersionTLS13}}}
	if resp, err := plain.Get("https://" + addr + "/v1/report"); err == nil {
		resp.Body.Close()
		t.Error("a connection without a client certificate must be refused")
	}

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("runServer did not stop")
	}
}

func poolOf(t *testing.T, p *pki) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(p.caCert)
	return pool
}
