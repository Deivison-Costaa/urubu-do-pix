package dict

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Estes testes usam certificados mTLS de verdade para exercitar o caminho de
// produção: platform.RequirePeers + platform.PeerIdentity (CN do certificado)
// + a autorização por ISPB do DICT.

type testPKI struct {
	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey
	pool  *x509.CertPool
}

func newTestPKI(t *testing.T) *testPKI {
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
	ca, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return &testPKI{ca: ca, caKey: key, pool: pool}
}

var certSerial = big.NewInt(100)

// issue emite um certificado com o CN dado, para servidor ou cliente.
func (p *testPKI) issue(t *testing.T, cn string, usage x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	certSerial = new(big.Int).Add(certSerial, big.NewInt(1))
	tmpl := &x509.Certificate{
		SerialNumber: certSerial,
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, &key.PublicKey, p.caKey)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func (p *testPKI) client(t *testing.T, cn string) *http.Client {
	t.Helper()
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: p.pool}
	if cn != "" {
		cfg.Certificates = []tls.Certificate{p.issue(t, cn, x509.ExtKeyUsageClientAuth)}
	}
	tr := &http.Transport{TLSClientConfig: cfg}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func TestMTLS_AutorizacaoPeloCNDoCertificado(t *testing.T) {
	pki := newTestPKI(t)
	store, cache, lim := newFakeStore(), newFakeCache(), &fakeLimiter{}
	srv := NewServer(Options{
		Config: testConfig(), Store: store, Cache: cache, Limiter: lim,
		Registry:   prometheus.NewRegistry(),
		TLSEnabled: true, // Peer padrão: platform.PeerIdentity
	})
	ts := httptest.NewUnstartedServer(srv.Handler(platform.RequirePeers(true, "psp-*", "tester")))
	ts.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{pki.issue(t, "dict", x509.ExtKeyUsageServerAuth)},
		ClientCAs:    pki.pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	ts.StartTLS()
	defer ts.Close()

	pspA, pspB, tester := pki.client(t, "psp-a"), pki.client(t, "psp-b"), pki.client(t, "tester")

	call := func(c *http.Client, method, key string, body any, payer string) (int, []byte) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			rd = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, ts.URL+keyPath(key), rd)
		require.NoError(t, err)
		if payer != "" {
			req.Header.Set(contracts.HeaderPayerID, payer)
		}
		resp, err := c.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, raw
	}

	// PSP registra só o próprio ISPB.
	code, body := call(pspA, http.MethodPut, emailKey, emailReq(ispbA), "")
	require.Equal(t, http.StatusCreated, code, string(body))
	code, _ = call(pspA, http.MethodPut, "outra@urubu.pix", emailReq(ispbB), "")
	assert.Equal(t, http.StatusForbidden, code, "psp-a não registra chave do ISPB de b")
	assert.False(t, store.has("outra@urubu.pix"))

	// O tester registra para qualquer ISPB.
	code, _ = call(tester, http.MethodPut, "cliente-c@urubu.pix", emailReq(ispbC), "")
	assert.Equal(t, http.StatusCreated, code)

	// Qualquer PSP consulta; o balde do limitador usa o ISPB do CN.
	code, body = call(pspB, http.MethodGet, emailKey, nil, "cliente-b-001")
	require.Equal(t, http.StatusOK, code, string(body))
	assert.Equal(t, []string{"payer:00000002:cliente-b-001", "psp:00000002"}, lim.takeKeys())
	code, _ = call(tester, http.MethodGet, emailKey, nil, "t-1")
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, lim.takeKeys(), "psp:tester")

	// Só o dono remove (o tester remove de qualquer um).
	code, _ = call(pspB, http.MethodDelete, emailKey, nil, "")
	assert.Equal(t, http.StatusForbidden, code, "psp-b não remove chave de a")
	assert.True(t, store.has(emailKey))
	code, _ = call(pspA, http.MethodDelete, emailKey, nil, "")
	assert.Equal(t, http.StatusNoContent, code)
	code, _ = call(tester, http.MethodDelete, "cliente-c@urubu.pix", nil, "")
	assert.Equal(t, http.StatusNoContent, code)

	// Certificado válido, mas de um serviço que não pode usar o DICT.
	gateway := pki.client(t, "gateway")
	code, _ = call(gateway, http.MethodGet, emailKey, nil, "x")
	assert.Equal(t, http.StatusForbidden, code, "RequirePeers recusa CN fora de psp-* e tester")

	// Sem certificado cliente, nem o handshake completa.
	anonymous := pki.client(t, "")
	req, err := http.NewRequest(http.MethodGet, ts.URL+keyPath(emailKey), nil)
	require.NoError(t, err)
	resp, err := anonymous.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	assert.Error(t, err, "mTLS exige certificado cliente")
}
