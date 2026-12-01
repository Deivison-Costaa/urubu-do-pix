package platform

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// ServerTLS monta a configuração TLS de um servidor com mTLS: TLS 1.3 no
// mínimo, apresenta o certificado do serviço e exige que o cliente apresente
// um certificado assinado pela CA configurada.
func ServerTLS(cfg TLSConfig) (*tls.Config, error) {
	pair, pool, err := loadMaterial(cfg)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{pair},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}, nil
}

// ClientTLS monta a configuração TLS de um cliente com mTLS: TLS 1.3 no
// mínimo, confia só na CA configurada e apresenta o certificado do serviço.
//
// serverName é o nome esperado no certificado do servidor (SNI e verificação).
// Vazio significa "usar o host da URL", que é o padrão do http.Transport; é
// necessário informá-lo ao falar com o servidor por um proxy ou alias de rede
// (ex.: Toxiproxy), cujo host não consta no certificado.
func ClientTLS(cfg TLSConfig, serverName string) (*tls.Config, error) {
	pair, pool, err := loadMaterial(cfg)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{pair},
		RootCAs:      pool,
		ServerName:   serverName,
	}, nil
}

// loadMaterial lê a CA e o par certificado/chave do serviço.
func loadMaterial(cfg TLSConfig) (tls.Certificate, *x509.CertPool, error) {
	if cfg.CAFile == "" || cfg.CertFile == "" || cfg.KeyFile == "" {
		return tls.Certificate{}, nil, errors.New("tls: ca, cert and key files must be configured")
	}
	caPEM, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("tls: read ca file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return tls.Certificate{}, nil, fmt.Errorf("tls: no valid certificate in ca file %q", cfg.CAFile)
	}
	pair, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("tls: load key pair: %w", err)
	}
	return pair, pool, nil
}

// PeerIdentity devolve o CN do certificado do cliente, já verificado pelo
// handshake mTLS, ou "" quando a requisição não veio por TLS com certificado
// cliente verificado.
func PeerIdentity(r *http.Request) string {
	if r == nil || r.TLS == nil {
		return ""
	}
	for _, chain := range r.TLS.VerifiedChains {
		if len(chain) > 0 {
			return chain[0].Subject.CommonName
		}
	}
	return ""
}

// RequirePeers devolve um middleware que só deixa passar chamadores cujo CN
// (veja PeerIdentity) esteja em allowed; os demais recebem 403 FORBIDDEN no
// formato contracts.ErrorBody.
//
// Um item de allowed que termina em "*" casa por prefixo ("psp-*" aceita
// psp-a, psp-b...). Sem itens, nenhum chamador é aceito. Com enabled=false (TLS
// desligado, como nos testes) o middleware não faz nada.
func RequirePeers(enabled bool, allowed ...string) func(http.Handler) http.Handler {
	if !enabled {
		return func(next http.Handler) http.Handler { return next }
	}
	allowed = append([]string(nil), allowed...)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cn := PeerIdentity(r)
			if cn == "" || !peerAllowed(cn, allowed) {
				LoggerFrom(r.Context()).WarnContext(r.Context(), "peer not allowed",
					"peer", cn, "method", r.Method) // sem o path: ele pode conter dados pessoais (ex.: a chave Pix no DICT)
				WriteError(w, http.StatusForbidden, contracts.CodeForbidden, "caller is not allowed to use this endpoint")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func peerAllowed(cn string, allowed []string) bool {
	for _, p := range allowed {
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			if strings.HasPrefix(cn, prefix) {
				return true
			}
		} else if cn == p {
			return true
		}
	}
	return false
}
