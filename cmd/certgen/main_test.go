package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var defaultServiceNames = strings.Split(defaultNames, ",")

// runCertgen executa run com os argumentos dados e devolve o que foi impresso.
func runCertgen(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	err := run(args, &buf)
	return buf.String(), err
}

// expectedFiles lista os arquivos gerados para os serviços dados.
func expectedFiles(names []string) []string {
	files := []string{"ca.crt", "ca.key"}
	for _, n := range names {
		files = append(files, n+".crt", n+".key")
	}
	return files
}

func readFiles(t *testing.T, dir string, files []string) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte, len(files))
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f))
		require.NoError(t, err, f)
		out[f] = data
	}
	return out
}

func loadCertFile(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	block, _ := pem.Decode(data)
	require.NotNil(t, block, path)
	require.Equal(t, "CERTIFICATE", block.Type, path)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err, path)
	return cert
}

// loadKeyFile lê uma chave PKCS#8 ECDSA P-256 e confere o modo do arquivo.
func loadKeyFile(t *testing.T, path string) *ecdsa.PrivateKey {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	block, _ := pem.Decode(data)
	require.NotNil(t, block, path)
	require.Equal(t, "PRIVATE KEY", block.Type, path)
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	require.NoError(t, err, path)
	key, ok := parsed.(*ecdsa.PrivateKey)
	require.True(t, ok, path)
	assert.Equal(t, elliptic.P256(), key.Curve, path)

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), path)
	}
	return key
}

func caPool(t *testing.T, dir string) *x509.CertPool {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(data))
	return pool
}

func TestGeneratesCAAndServiceCerts(t *testing.T) {
	dir := t.TempDir()
	out, err := runCertgen(t, "-out", dir)
	require.NoError(t, err)

	files := expectedFiles(defaultServiceNames)
	assert.Equal(t, len(files), strings.Count(out, "\n"), "one line per file")
	for _, f := range files {
		assert.Contains(t, out, statusGenerated+" ")
		assert.Contains(t, out, filepath.Join(dir, f))
	}

	ca := loadCertFile(t, filepath.Join(dir, "ca.crt"))
	assert.Equal(t, caCommonName, ca.Subject.CommonName)
	assert.True(t, ca.IsCA)
	assert.True(t, ca.BasicConstraintsValid)
	assert.Equal(t, x509.KeyUsageCertSign|x509.KeyUsageCRLSign, ca.KeyUsage)
	assert.WithinDuration(t, time.Now().AddDate(caYears, 0, 0), ca.NotAfter, time.Minute)
	caKey := loadKeyFile(t, filepath.Join(dir, "ca.key"))
	assert.True(t, caKey.PublicKey.Equal(ca.PublicKey), "ca.key must match ca.crt")

	pool := caPool(t, dir)
	serials := make(map[string]bool)
	for _, name := range defaultServiceNames {
		cert := loadCertFile(t, filepath.Join(dir, name+".crt"))
		key := loadKeyFile(t, filepath.Join(dir, name+".key"))

		assert.False(t, cert.IsCA, name)
		assert.Equal(t, name, cert.Subject.CommonName, name)
		assert.Equal(t, []string{name, "localhost"}, cert.DNSNames, name)
		require.Len(t, cert.IPAddresses, 1, name)
		assert.True(t, cert.IPAddresses[0].Equal(net.IPv4(127, 0, 0, 1)), name)
		assert.Equal(t, x509.KeyUsageDigitalSignature, cert.KeyUsage, name)
		assert.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, cert.ExtKeyUsage, name)
		assert.WithinDuration(t, time.Now().AddDate(0, 0, defaultDays), cert.NotAfter, time.Minute, name)
		assert.True(t, key.PublicKey.Equal(cert.PublicKey), "%s.key must match %s.crt", name, name)

		assert.Equal(t, 1, cert.SerialNumber.Sign(), name)
		assert.LessOrEqual(t, cert.SerialNumber.BitLen(), 128, name)
		assert.False(t, serials[cert.SerialNumber.String()], "serial repeated for %s", name)
		serials[cert.SerialNumber.String()] = true

		_, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
		require.NoError(t, err, name)
		for _, host := range []string{name, "localhost"} {
			_, err := cert.Verify(x509.VerifyOptions{Roots: pool, DNSName: host, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
			require.NoError(t, err, "%s for host %s", name, host)
		}
		require.NoError(t, cert.VerifyHostname("127.0.0.1"), name)
	}
}

func TestRerunWithoutForceKeepsExistingFiles(t *testing.T) {
	dir := t.TempDir()
	_, err := runCertgen(t, "-out", dir)
	require.NoError(t, err)

	files := expectedFiles(defaultServiceNames)
	before := readFiles(t, dir, files)

	out, err := runCertgen(t, "-out", dir)
	require.NoError(t, err)
	assert.NotContains(t, out, statusGenerated)
	assert.Equal(t, len(files), strings.Count(out, statusReused+" "))
	assert.Equal(t, before, readFiles(t, dir, files))
}

func TestForceRegeneratesEverything(t *testing.T) {
	dir := t.TempDir()
	_, err := runCertgen(t, "-out", dir)
	require.NoError(t, err)

	files := expectedFiles(defaultServiceNames)
	before := readFiles(t, dir, files)

	out, err := runCertgen(t, "-out", dir, "-force")
	require.NoError(t, err)
	assert.Equal(t, len(files), strings.Count(out, statusGenerated+" "))

	after := readFiles(t, dir, files)
	for _, f := range files {
		assert.NotEqual(t, before[f], after[f], "%s should have changed with -force", f)
	}
}

func TestMissingServiceFilesAreGeneratedAlone(t *testing.T) {
	dir := t.TempDir()
	_, err := runCertgen(t, "-out", dir)
	require.NoError(t, err)

	files := expectedFiles(defaultServiceNames)
	before := readFiles(t, dir, files)
	require.NoError(t, os.Remove(filepath.Join(dir, "psp-a.crt")))
	require.NoError(t, os.Remove(filepath.Join(dir, "psp-a.key")))

	out, err := runCertgen(t, "-out", dir)
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(out, statusGenerated+" "))
	assert.Equal(t, len(files)-2, strings.Count(out, statusReused+" "))

	after := readFiles(t, dir, files)
	for _, f := range files {
		if f == "psp-a.crt" || f == "psp-a.key" {
			assert.NotEqual(t, before[f], after[f], f)
			continue
		}
		assert.Equal(t, before[f], after[f], "%s must not be overwritten", f)
	}

	// O certificado regenerado continua válido sob a CA original.
	cert := loadCertFile(t, filepath.Join(dir, "psp-a.crt"))
	_, err = cert.Verify(x509.VerifyOptions{Roots: caPool(t, dir), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	require.NoError(t, err)
}

func TestInvalidInputsFail(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"empty names", []string{"-names", ""}},
		{"uppercase name", []string{"-names", "Gateway"}},
		{"name with underscore", []string{"-names", "psp_a"}},
		{"reserved ca name", []string{"-names", "ca"}},
		{"duplicate name", []string{"-names", "spi,spi"}},
		{"zero days", []string{"-days", "0"}},
		{"days beyond CA lifetime", []string{"-days", "4000"}},
		{"unknown flag", []string{"-nope"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := runCertgen(t, append([]string{"-out", t.TempDir()}, c.args...)...)
			assert.Error(t, err)
		})
	}
}

func TestIncompletePairFails(t *testing.T) {
	t.Run("only ca.crt present", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crt"), []byte("x"), 0o644))
		_, err := runCertgen(t, "-out", dir)
		require.ErrorContains(t, err, "incomplete")
	})

	t.Run("service key missing", func(t *testing.T) {
		dir := t.TempDir()
		_, err := runCertgen(t, "-out", dir)
		require.NoError(t, err)
		require.NoError(t, os.Remove(filepath.Join(dir, "gateway.key")))
		_, err = runCertgen(t, "-out", dir)
		require.ErrorContains(t, err, "incomplete")
	})
}

func TestCAKeyMismatchFails(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	_, err := runCertgen(t, "-out", dirA, "-names", "gateway")
	require.NoError(t, err)
	_, err = runCertgen(t, "-out", dirB, "-names", "gateway")
	require.NoError(t, err)

	otherKey, err := os.ReadFile(filepath.Join(dirB, "ca.key"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dirA, "ca.key"), otherKey, 0o644))

	_, err = runCertgen(t, "-out", dirA, "-names", "gateway")
	require.ErrorContains(t, err, "does not match")
}

// TestMTLSHandshake sobe um servidor com psp-a exigindo certificado de cliente
// assinado pela CA gerada, e confere que o gateway entra e um cliente anônimo não.
func TestMTLSHandshake(t *testing.T) {
	dir := t.TempDir()
	_, err := runCertgen(t, "-out", dir, "-names", "gateway,psp-a")
	require.NoError(t, err)
	pool := caPool(t, dir)

	serverCert, err := tls.LoadX509KeyPair(filepath.Join(dir, "psp-a.crt"), filepath.Join(dir, "psp-a.key"))
	require.NoError(t, err)
	gatewayCert, err := tls.LoadX509KeyPair(filepath.Join(dir, "gateway.crt"), filepath.Join(dir, "gateway.key"))
	require.NoError(t, err)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "client certificate required", http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, r.TLS.PeerCertificates[0].Subject.CommonName)
	}))
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	t.Run("gateway client is accepted", func(t *testing.T) {
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs:      pool,
			Certificates: []tls.Certificate{gatewayCert},
		}}}
		t.Cleanup(client.CloseIdleConnections)

		resp, err := client.Get(srv.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "gateway", string(body), "server must see the gateway identity (CN)")
	})

	t.Run("client without certificate is rejected", func(t *testing.T) {
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: pool,
		}}}
		t.Cleanup(client.CloseIdleConnections)

		resp, err := client.Get(srv.URL)
		if err == nil {
			resp.Body.Close()
		}
		require.Error(t, err)
	})
}
