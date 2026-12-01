// Command certgen gera a CA de laboratório e os certificados mTLS de cada
// serviço do Urubu do Pix.
//
// Uso:
//
//	go run ./cmd/certgen [-out deploy/certs] [-names ...] [-force] [-days 825]
//
// Sem -force o comando é idempotente: reutiliza ca.crt/ca.key quando existem
// e gera apenas os certificados que estão faltando. Por isso pode rodar em
// toda subida do Compose.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	defaultOut   = "deploy/certs"
	defaultNames = "gateway,psp-a,psp-b,psp-c,spi,dict,antifraude,auditor,tester"
	defaultDays  = 825

	caBaseName   = "ca"
	caCommonName = "Urubu do Pix Lab CA"
	caYears      = 10

	// clockSkew recua o início da validade para tolerar diferença de relógio
	// entre o host e os contêineres.
	clockSkew = time.Hour

	// fileMode é 0644 também para as chaves: é um ambiente de laboratório e os
	// contêineres rodam como usuário não-root, precisando ler as chaves
	// montadas. Em produção seriam 0600, com as chaves num secret manager.
	fileMode os.FileMode = 0o644
	dirMode  os.FileMode = 0o755

	statusGenerated = "gerado"
	statusReused    = "reutilizado"
)

// validName aceita rótulos DNS em minúsculas (até 63 caracteres). Minúsculas
// evitam colisão com ca.* em sistemas de arquivos sem distinção de caixa.
var validName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// keyPair é um certificado com a chave privada correspondente.
type keyPair struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "certgen: %v\n", err)
		os.Exit(1)
	}
}

// run interpreta os argumentos, gera ou reutiliza a CA e os certificados dos
// serviços, e escreve uma linha por arquivo em stdout.
func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("certgen", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // erros de parsing são impressos por main

	outDir := fs.String("out", defaultOut, "diretório de saída dos certificados")
	namesFlag := fs.String("names", defaultNames, "serviços separados por vírgula")
	force := fs.Bool("force", false, "regenera tudo, inclusive a CA")
	days := fs.Int("days", defaultDays, "validade dos certificados de serviço, em dias")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return nil
		}
		return err
	}

	names, err := parseNames(*namesFlag)
	if err != nil {
		return err
	}
	if *days < 1 {
		return fmt.Errorf("-days must be at least 1, got %d", *days)
	}

	now := time.Now()
	if err := os.MkdirAll(*outDir, dirMode); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}

	ca, err := ensureCA(*outDir, *force, now, stdout)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ensureService(*outDir, name, *force, ca, now, *days, stdout); err != nil {
			return err
		}
	}
	return nil
}

// parseNames separa e valida a lista de serviços.
func parseNames(list string) ([]string, error) {
	seen := make(map[string]bool)
	var names []string
	for _, raw := range strings.Split(list, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if !validName.MatchString(name) {
			return nil, fmt.Errorf("invalid service name %q: use lowercase letters, digits and hyphens (max 63 chars)", name)
		}
		if name == caBaseName {
			return nil, fmt.Errorf("service name %q is reserved for the CA files", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate service name %q", name)
		}
		seen[name] = true
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, errors.New("no service names given")
	}
	return names, nil
}

// ensureCA reutiliza a CA existente (sem -force) ou gera um par novo.
func ensureCA(dir string, force bool, now time.Time, w io.Writer) (*keyPair, error) {
	certPath := filepath.Join(dir, caBaseName+".crt")
	keyPath := filepath.Join(dir, caBaseName+".key")

	exists := false
	if !force {
		var err error
		if exists, err = pairExists(certPath, keyPath); err != nil {
			return nil, err
		}
	}
	if exists {
		ca, err := loadCA(certPath, keyPath)
		if err != nil {
			return nil, err
		}
		if err := report(w, statusReused, certPath, keyPath); err != nil {
			return nil, err
		}
		return ca, nil
	}

	ca, certPEM, keyPEM, err := newCA(now)
	if err != nil {
		return nil, fmt.Errorf("generate ca: %w", err)
	}
	if err := writeFile(certPath, certPEM); err != nil {
		return nil, err
	}
	if err := writeFile(keyPath, keyPEM); err != nil {
		return nil, err
	}
	if err := report(w, statusGenerated, certPath, keyPath); err != nil {
		return nil, err
	}
	return ca, nil
}

// ensureService gera o certificado de um serviço, a menos que o par já exista.
func ensureService(dir, name string, force bool, ca *keyPair, now time.Time, days int, w io.Writer) error {
	certPath := filepath.Join(dir, name+".crt")
	keyPath := filepath.Join(dir, name+".key")

	exists := false
	if !force {
		var err error
		if exists, err = pairExists(certPath, keyPath); err != nil {
			return err
		}
	}
	if exists {
		return report(w, statusReused, certPath, keyPath)
	}

	notAfter := now.AddDate(0, 0, days)
	if notAfter.After(ca.cert.NotAfter) {
		return fmt.Errorf("%s: certificate would expire after the CA (%s); use a smaller -days, or -force to regenerate the CA",
			name, ca.cert.NotAfter.Format(time.DateOnly))
	}

	tmpl := &x509.Certificate{
		Subject:     pkix.Name{CommonName: name},
		DNSNames:    []string{name, "localhost"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:   now.Add(-clockSkew),
		NotAfter:    notAfter,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	_, certPEM, keyPEM, err := issue(tmpl, ca)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := writeFile(certPath, certPEM); err != nil {
		return err
	}
	if err := writeFile(keyPath, keyPEM); err != nil {
		return err
	}
	return report(w, statusGenerated, certPath, keyPath)
}

// newCA gera a CA autoassinada de laboratório.
func newCA(now time.Time) (*keyPair, []byte, []byte, error) {
	tmpl := &x509.Certificate{
		Subject:               pkix.Name{CommonName: caCommonName},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              now.AddDate(caYears, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	return issue(tmpl, nil)
}

// issue gera uma chave ECDSA P-256 e um certificado para ela a partir do
// template. Sem signer o certificado é autoassinado (caso da CA). Devolve o
// par já parseado e os PEMs do certificado e da chave em PKCS#8.
func issue(tmpl *x509.Certificate, signer *keyPair) (*keyPair, []byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("generate key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("generate serial: %w", err)
	}
	tmpl.SerialNumber = serial

	parent, parentKey := tmpl, key
	if signer != nil {
		parent, parentKey = signer.cert, signer.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("parse certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("marshal key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return &keyPair{cert: cert, key: key}, certPEM, keyPEM, nil
}

// loadCA lê a CA gravada em disco e confere que a chave corresponde ao certificado.
func loadCA(certPath, keyPath string) (*keyPair, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("read ca certificate: %w", err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%s: no PEM certificate block", certPath)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", certPath, err)
	}
	if !cert.IsCA {
		return nil, fmt.Errorf("%s: not a CA certificate", certPath)
	}

	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read ca key: %w", err)
	}
	block, _ = pem.Decode(keyPEM)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("%s: no PEM PKCS#8 private key block", keyPath)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", keyPath, err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s: ca key is not ECDSA", keyPath)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return nil, fmt.Errorf("%s does not match %s", keyPath, certPath)
	}
	return &keyPair{cert: cert, key: key}, nil
}

// pairExists informa se o par de arquivos existe por completo. Um arquivo
// sozinho é erro: normalmente sobra de uma execução interrompida.
func pairExists(certPath, keyPath string) (bool, error) {
	certOK, err := fileExists(certPath)
	if err != nil {
		return false, err
	}
	keyOK, err := fileExists(keyPath)
	if err != nil {
		return false, err
	}
	if certOK != keyOK {
		return false, fmt.Errorf("incomplete pair: %s and %s must exist together (or use -force)", certPath, keyPath)
	}
	return certOK, nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("stat %s: %w", path, err)
	}
}

// writeFile grava o arquivo com fileMode explícito, sem depender do umask.
func writeFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, fileMode); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return os.Chmod(path, fileMode)
}

// newSerial gera um número de série aleatório de 128 bits, positivo.
func newSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	for {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return nil, err
		}
		if n.Sign() > 0 {
			return n, nil
		}
	}
}

// report imprime uma linha por arquivo.
func report(w io.Writer, status string, paths ...string) error {
	for _, p := range paths {
		if _, err := fmt.Fprintf(w, "%-12s %s\n", status, p); err != nil {
			return err
		}
	}
	return nil
}
