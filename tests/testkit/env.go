package testkit

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Service descreve onde um serviço do Compose é alcançado a partir do host.
type Service struct {
	Name   string // nome no Compose e CN do certificado mTLS (psp-a, spi...)
	APIURL string // API com mTLS (https://localhost:1844x)
	OpsURL string // ops em HTTP simples (/metrics, /healthz, /readyz)
}

// serviceDefaults são as portas de host da seção 7 de docs/arquitetura/contratos.md.
var serviceDefaults = []struct {
	name    string
	apiPort string
	opsPort string
}{
	{"psp-a", "18441", "9101"},
	{"psp-b", "18442", "9102"},
	{"psp-c", "18443", "9103"},
	{"spi", "18444", "9104"},
	{"dict", "18445", "9105"},
	{"antifraude", "18446", "9106"},
	{"auditor", "18447", "9107"},
}

// Env guarda as URLs e credenciais do ambiente. Todos os campos podem ser
// sobrescritos por variáveis de ambiente (veja NewEnv) e ajustados depois da
// construção, o que é útil nos testes do próprio kit.
type Env struct {
	// RepoRoot é a raiz do repositório (onde está o go.mod).
	RepoRoot string
	// CertsDir tem ca.crt e <serviço>.crt/.key (gerados pelo cmd/certgen).
	CertsDir string

	// GatewayURL é a borda HTTP (Envoy): http://localhost:8080.
	GatewayURL string
	// KeycloakURL é a base do Keycloak (http://localhost:8180) ou a URL
	// completa do endpoint de token.
	KeycloakURL string
	// KeycloakRealm e ClientID montam o endpoint de token e o password grant.
	KeycloakRealm string
	ClientID      string
	// Password é a senha de todos os usuários do seed.
	Password string

	// ToxiproxyURL é a API do Toxiproxy: http://localhost:8474.
	ToxiproxyURL string
	// KafkaBrokers são os brokers vistos do host (localhost:19092).
	KafkaBrokers []string

	// ComposeProject é o nome do projeto Compose (rótulo dos contêineres).
	ComposeProject string
	// ComposeNetwork é a rede a desconectar nos testes de partição (padrão:
	// a rede do núcleo); vazio significa descobrir pelo docker inspect.
	ComposeNetwork string

	// Services indexa os serviços por nome (psp-a, spi, dict, ...).
	Services map[string]Service

	httpc *http.Client

	mu      sync.Mutex
	tokens  map[string]*tokenEntry
	mtls    map[string]*http.Client
	gateway *Client
	docker  *Docker
	toxi    *Toxiproxy
}

// NewEnv lê o ambiente. Variáveis reconhecidas (valor padrão entre parênteses):
//
//	GATEWAY_URL (http://localhost:8080)
//	KEYCLOAK_URL (http://localhost:8180), KEYCLOAK_REALM (urubu), KEYCLOAK_CLIENT_ID (urubu-app), USER_PASSWORD (urubu123)
//	CERTS_DIR (deploy/certs relativo à raiz do repositório)
//	TOXIPROXY_URL (http://localhost:8474)
//	KAFKA_BROKERS (localhost:19092, separados por vírgula)
//	COMPOSE_PROJECT (urubu), COMPOSE_NETWORK (urubu_nucleo)
//	<SERVIÇO>_API_URL e <SERVIÇO>_OPS_URL, com o serviço em maiúsculas e "-"
//	trocado por "_": PSP_A_API_URL (https://localhost:18441), PSP_A_OPS_URL
//	(http://localhost:9101), SPI_API_URL, DICT_OPS_URL, AUDITOR_API_URL...
func NewEnv() *Env {
	root := FindRepoRoot()
	e := &Env{
		RepoRoot:       root,
		GatewayURL:     trimSlash(getenv("GATEWAY_URL", "http://localhost:8080")),
		KeycloakURL:    trimSlash(getenv("KEYCLOAK_URL", "http://localhost:8180")),
		KeycloakRealm:  getenv("KEYCLOAK_REALM", "urubu"),
		ClientID:       getenv("KEYCLOAK_CLIENT_ID", "urubu-app"),
		Password:       getenv("USER_PASSWORD", DefaultPassword),
		ToxiproxyURL:   trimSlash(getenv("TOXIPROXY_URL", "http://localhost:8474")),
		ComposeProject: getenv("COMPOSE_PROJECT", "urubu"),
		ComposeNetwork: getenv("COMPOSE_NETWORK", "urubu_nucleo"),
		Services:       make(map[string]Service, len(serviceDefaults)),
		httpc:          &http.Client{Timeout: 15 * time.Second},
		tokens:         make(map[string]*tokenEntry),
		mtls:           make(map[string]*http.Client),
	}

	certs := getenv("CERTS_DIR", filepath.Join("deploy", "certs"))
	if !filepath.IsAbs(certs) {
		certs = filepath.Join(root, certs)
	}
	e.CertsDir = certs

	for _, b := range strings.Split(getenv("KAFKA_BROKERS", "localhost:19092"), ",") {
		if b = strings.TrimSpace(b); b != "" {
			e.KafkaBrokers = append(e.KafkaBrokers, b)
		}
	}

	for _, d := range serviceDefaults {
		prefix := strings.ToUpper(strings.ReplaceAll(d.name, "-", "_"))
		e.Services[d.name] = Service{
			Name:   d.name,
			APIURL: trimSlash(getenv(prefix+"_API_URL", "https://localhost:"+d.apiPort)),
			OpsURL: trimSlash(getenv(prefix+"_OPS_URL", "http://localhost:"+d.opsPort)),
		}
	}
	return e
}

// Service devolve o serviço pelo nome; panic se o nome não existir (erro de
// digitação num teste).
func (e *Env) Service(name string) Service {
	s, ok := e.Services[name]
	if !ok {
		panic("testkit: unknown service " + name)
	}
	return s
}

// API devolve a URL base (mTLS) do serviço.
func (e *Env) API(service string) string { return e.Service(service).APIURL }

// Ops devolve a URL base de operação (HTTP simples) do serviço.
func (e *Env) Ops(service string) string { return e.Service(service).OpsURL }

// HTTP devolve o cliente HTTP simples (sem mTLS) usado para Keycloak, Toxiproxy
// e ops.
func (e *Env) HTTP() *http.Client { return e.httpc }

// Gateway devolve o cliente do gateway (um por Env).
func (e *Env) Gateway() *Client {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.gateway == nil {
		e.gateway = newClient(e)
	}
	return e.gateway
}

// Docker devolve o auxiliar do CLI do Docker (um por Env).
func (e *Env) Docker() *Docker {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.docker == nil {
		e.docker = newDocker(e)
	}
	return e.docker
}

// Toxiproxy devolve o cliente da API do Toxiproxy (um por Env).
func (e *Env) Toxiproxy() *Toxiproxy {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.toxi == nil {
		e.toxi = newToxiproxy(e)
	}
	return e.toxi
}

// FindRepoRoot sobe a partir do diretório atual (e, na falta, do arquivo-fonte
// deste pacote) até achar o go.mod. Sem go.mod, devolve o diretório atual.
func FindRepoRoot() string {
	var starts []string
	if wd, err := os.Getwd(); err == nil {
		starts = append(starts, wd)
	}
	if _, file, _, ok := runtime.Caller(0); ok {
		starts = append(starts, filepath.Dir(file))
	}
	for _, dir := range starts {
		for {
			if st, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil && !st.IsDir() {
				return dir
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	wd, _ := os.Getwd()
	return wd
}

func getenv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func trimSlash(s string) string { return strings.TrimRight(s, "/") }
