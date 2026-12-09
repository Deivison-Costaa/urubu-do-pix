package testkit

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// TesterCert é o nome do certificado cliente que os testes usam nas APIs
// internas (CN=tester, autorizado nas rotas de auditoria e de consulta).
const TesterCert = "tester"

// CAPool carrega a CA do ambiente (CERTS_DIR/ca.crt).
func (e *Env) CAPool() (*x509.CertPool, error) {
	pem, err := os.ReadFile(filepath.Join(e.CertsDir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("read ca certificate: %w (rode make up para gerar os certificados)", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no valid certificate in %s", filepath.Join(e.CertsDir, "ca.crt"))
	}
	return pool, nil
}

// LoadCert carrega o par CERTS_DIR/<name>.crt e <name>.key.
func (e *Env) LoadCert(name string) (tls.Certificate, error) {
	crt := filepath.Join(e.CertsDir, name+".crt")
	key := filepath.Join(e.CertsDir, name+".key")
	pair, err := tls.LoadX509KeyPair(crt, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load client certificate %q: %w (rode make up para gerar os certificados)", name, err)
	}
	return pair, nil
}

// MTLSClient devolve um cliente HTTP com o certificado do tester. serverName é
// o nome do serviço no certificado do servidor (psp-a, spi, dict...), pois o
// host da URL é localhost. O cliente não tem Timeout próprio: use um contexto
// com prazo (Do aplica 30 s se faltar).
func (e *Env) MTLSClient(serverName string) (*http.Client, error) {
	return e.MTLSClientAs(TesterCert, serverName)
}

// MTLSClientAs devolve um cliente HTTP que se apresenta com o certificado de
// outro serviço (CERTS_DIR/<certName>.crt), para os testes negativos de
// autorização: por exemplo, o certificado psp-b chamando uma rota que só o
// auditor pode chamar.
func (e *Env) MTLSClientAs(certName, serverName string) (*http.Client, error) {
	key := certName + "|" + serverName
	e.mu.Lock()
	if hc, ok := e.mtls[key]; ok {
		e.mu.Unlock()
		return hc, nil
	}
	e.mu.Unlock()

	pool, err := e.CAPool()
	if err != nil {
		return nil, err
	}
	pair, err := e.LoadCert(certName)
	if err != nil {
		return nil, err
	}
	hc := newTLSClient(&tls.Config{
		MinVersion:   tls.VersionTLS12,
		RootCAs:      pool,
		ServerName:   serverName,
		Certificates: []tls.Certificate{pair},
	})
	e.mu.Lock()
	e.mtls[key] = hc
	e.mu.Unlock()
	return hc, nil
}

// NoCertClient devolve um cliente que confia na CA do ambiente mas não
// apresenta certificado cliente: o handshake do mTLS deve ser recusado.
func (e *Env) NoCertClient(serverName string) (*http.Client, error) {
	pool, err := e.CAPool()
	if err != nil {
		return nil, err
	}
	return newTLSClient(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: serverName}), nil
}

// RogueCAClient devolve um cliente que confia na CA do ambiente (para
// validar o servidor) mas apresenta um certificado com CN commonName assinado
// por uma CA estranha, gerada agora. O servidor deve recusar o handshake
// mesmo com o CN de um serviço legítimo.
func (e *Env) RogueCAClient(serverName, commonName string) (*http.Client, error) {
	pool, err := e.CAPool()
	if err != nil {
		return nil, err
	}
	pair, err := GenerateRogueClientCert(commonName)
	if err != nil {
		return nil, err
	}
	return newTLSClient(&tls.Config{
		MinVersion:   tls.VersionTLS12,
		RootCAs:      pool,
		ServerName:   serverName,
		Certificates: []tls.Certificate{pair},
	}), nil
}

// newTLSClient cria um cliente HTTP sem reaproveitamento de conexão entre
// clientes e com HTTP/2 permitido.
func newTLSClient(cfg *tls.Config) *http.Client {
	tr := &http.Transport{
		TLSClientConfig:       cfg,
		ForceAttemptHTTP2:     true,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 3 * time.Minute,
	}
	return &http.Client{Transport: tr}
}

// GenerateRogueClientCert gera uma CA descartável e um certificado cliente com
// o CN dado assinado por ela. Nenhum servidor do ambiente confia nessa CA.
func GenerateRogueClientCert(commonName string) (tls.Certificate, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(now.UnixNano()),
		Subject:               pkix.Name{CommonName: "Urubu Rogue CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return tls.Certificate{}, err
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano() + 1),
		Subject:      pkix.Name{CommonName: commonName},
		DNSNames:     []string{commonName},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}, nil
}

// ---------------------------------------------------------------- APIs internas

// GetInternal faz GET numa API interna do serviço (mTLS, certificado tester).
func (e *Env) GetInternal(ctx context.Context, service, path string) (Response, error) {
	hc, err := e.MTLSClient(service)
	if err != nil {
		return Response{}, err
	}
	return Do(ctx, hc, http.MethodGet, e.API(service)+path, nil, nil)
}

func (e *Env) getInternalJSON(ctx context.Context, service, path string, out any) error {
	resp, err := e.GetInternal(ctx, service, path)
	if err != nil {
		return fmt.Errorf("GET %s%s: %w", service, path, err)
	}
	if resp.Status != http.StatusOK {
		return fmt.Errorf("GET %s%s: %s", service, path, resp)
	}
	return resp.JSON(out)
}

// PSPSnapshot lê o snapshot contábil de um PSP (psp-a, psp-b, psp-c).
func (e *Env) PSPSnapshot(ctx context.Context, service string) (contracts.PSPSnapshot, error) {
	var s contracts.PSPSnapshot
	err := e.getInternalJSON(ctx, service, "/internal/v1/audit/snapshot", &s)
	return s, err
}

// SPISnapshot lê o snapshot contábil do SPI.
func (e *Env) SPISnapshot(ctx context.Context) (contracts.SPISnapshot, error) {
	var s contracts.SPISnapshot
	err := e.getInternalJSON(ctx, "spi", "/internal/v1/audit/snapshot", &s)
	return s, err
}

// SPITransfers lê todas as transferências do SPI, página por página.
func (e *Env) SPITransfers(ctx context.Context) ([]contracts.AuditTransfer, error) {
	var all []contracts.AuditTransfer
	after := ""
	for {
		q := url.Values{"limit": {strconv.Itoa(1000)}}
		if after != "" {
			q.Set("after", after)
		}
		var page contracts.TransferPage
		if err := e.getInternalJSON(ctx, "spi", "/internal/v1/audit/transfers?"+q.Encode(), &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.Next == "" || page.Next == after || len(page.Items) == 0 {
			return all, nil
		}
		after = page.Next
	}
}

// PSPAuditPayments lê todos os pagamentos de um PSP numa direção ("out" ou
// "in"), página por página.
func (e *Env) PSPAuditPayments(ctx context.Context, service, direction string) ([]contracts.AuditPayment, error) {
	var all []contracts.AuditPayment
	after := ""
	for {
		q := url.Values{"direction": {direction}, "limit": {strconv.Itoa(1000)}}
		if after != "" {
			q.Set("after", after)
		}
		var page contracts.AuditPage
		if err := e.getInternalJSON(ctx, service, "/internal/v1/audit/payments?"+q.Encode(), &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.Next == "" || page.Next == after || len(page.Items) == 0 {
			return all, nil
		}
		after = page.Next
	}
}
