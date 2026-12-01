// Comando realmgen gera o realm "urubu" do Keycloak (deploy/keycloak/realm-urubu.json).
//
// O realm contém o client público "urubu-app" (password grant para os testes
// e fluxo padrão para uso interativo), o papel de realm "cliente" e, para cada
// participante de contracts.Participants, N usuários cliente-<slug>-NNN com o
// atributo "ispb" do banco. O arquivo gerado é versionado; regenere com:
//
//	go run ./cmd/realmgen
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

const (
	// RealmName é o nome do realm; o issuer fica em <KC_HOSTNAME>/realms/urubu.
	RealmName = "urubu"
	// ClientID é o client público usado por testes e aplicações.
	ClientID = "urubu-app"
	// RoleCliente é o papel de realm que o OPA exige.
	RoleCliente = "cliente"
	// AttrISPB é o atributo de usuário (e a claim) com o ISPB do banco do cliente.
	AttrISPB = "ispb"
	// defaultOutput é o destino padrão, relativo à raiz do repositório.
	defaultOutput = "deploy/keycloak/realm-urubu.json"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "realmgen:", err)
		os.Exit(1)
	}
}

// run interpreta os argumentos, gera o realm e o grava no destino pedido
// (ou em stdout quando -o é "-"). Mensagens de progresso vão para stdout.
func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("realmgen", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	out := fs.String("o", defaultOutput, `arquivo de saída ("-" escreve o JSON em stdout)`)
	users := fs.Int("users", 50, "usuários por participante")
	password := fs.String("password", "urubu123", "senha (definitiva) de todos os usuários")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return nil
		}
		return err
	}
	if *users < 1 || *users > 999 {
		return fmt.Errorf("users deve estar entre 1 e 999, recebido %d", *users)
	}
	if *password == "" {
		return errors.New("password não pode ser vazia")
	}

	realm, err := buildRealm(contracts.Participants, *users, *password)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(realm, "", "  ")
	if err != nil {
		return fmt.Errorf("serializando o realm: %w", err)
	}
	data = append(data, '\n')

	if *out == "-" {
		_, err = stdout.Write(data)
		return err
	}
	if dir := filepath.Dir(*out); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // diretório versionado no repositório
			return fmt.Errorf("criando diretório de saída: %w", err)
		}
	}
	// 0644: o arquivo é versionado e montado só-leitura no contêiner do Keycloak,
	// que roda com outro usuário; as senhas são de laboratório (urubu123).
	if err := os.WriteFile(*out, data, 0o644); err != nil { //nolint:gosec // ver comentário acima
		return fmt.Errorf("gravando %s: %w", *out, err)
	}
	fmt.Fprintf(stdout, "realm %q gerado em %s: %d usuários (%d por participante)\n",
		RealmName, *out, len(realm.Users), *users)
	return nil
}

// ---------------------------------------------------------------- modelo JSON

// Realm é o subconjunto da representação de realm do Keycloak que usamos.
// Structs (e não mapas) mantêm a ordem dos campos e o arquivo estável no Git.
type Realm struct {
	Realm                  string                 `json:"realm"`
	DisplayName            string                 `json:"displayName"`
	Enabled                bool                   `json:"enabled"`
	SSLRequired            string                 `json:"sslRequired"`
	RegistrationAllowed    bool                   `json:"registrationAllowed"`
	LoginWithEmailAllowed  bool                   `json:"loginWithEmailAllowed"`
	DuplicateEmailsAllowed bool                   `json:"duplicateEmailsAllowed"`
	BruteForceProtected    bool                   `json:"bruteForceProtected"`
	AccessTokenLifespan    int                    `json:"accessTokenLifespan"`
	SSOSessionIdleTimeout  int                    `json:"ssoSessionIdleTimeout"`
	SSOSessionMaxLifespan  int                    `json:"ssoSessionMaxLifespan"`
	Roles                  Roles                  `json:"roles"`
	Clients                []Client               `json:"clients"`
	Users                  []User                 `json:"users"`
	Components             map[string][]Component `json:"components"`
}

// Roles agrupa os papéis do realm.
type Roles struct {
	Realm []Role `json:"realm"`
}

// Role é um papel de realm.
type Role struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Client é um client OpenID Connect.
type Client struct {
	ClientID                  string           `json:"clientId"`
	Name                      string           `json:"name"`
	Enabled                   bool             `json:"enabled"`
	Protocol                  string           `json:"protocol"`
	PublicClient              bool             `json:"publicClient"`
	StandardFlowEnabled       bool             `json:"standardFlowEnabled"`
	DirectAccessGrantsEnabled bool             `json:"directAccessGrantsEnabled"`
	ImplicitFlowEnabled       bool             `json:"implicitFlowEnabled"`
	ServiceAccountsEnabled    bool             `json:"serviceAccountsEnabled"`
	FullScopeAllowed          bool             `json:"fullScopeAllowed"`
	RedirectURIs              []string         `json:"redirectUris"`
	WebOrigins                []string         `json:"webOrigins"`
	DefaultClientScopes       []string         `json:"defaultClientScopes"`
	OptionalClientScopes      []string         `json:"optionalClientScopes"`
	ProtocolMappers           []ProtocolMapper `json:"protocolMappers"`
}

// ProtocolMapper transforma dados do usuário/sessão em claims do token.
type ProtocolMapper struct {
	Name            string            `json:"name"`
	Protocol        string            `json:"protocol"`
	ProtocolMapper  string            `json:"protocolMapper"`
	ConsentRequired bool              `json:"consentRequired"`
	Config          map[string]string `json:"config"`
}

// User é um usuário do realm.
type User struct {
	Username        string              `json:"username"`
	Enabled         bool                `json:"enabled"`
	Email           string              `json:"email"`
	EmailVerified   bool                `json:"emailVerified"`
	FirstName       string              `json:"firstName"`
	LastName        string              `json:"lastName"`
	Attributes      map[string][]string `json:"attributes"`
	Credentials     []Credential        `json:"credentials"`
	RealmRoles      []string            `json:"realmRoles"`
	RequiredActions []string            `json:"requiredActions"`
}

// Credential é uma credencial de senha.
type Credential struct {
	Type      string `json:"type"`
	Value     string `json:"value"`
	Temporary bool   `json:"temporary"`
}

// Component é um componente de realm (aqui, só o user profile).
type Component struct {
	ProviderID    string              `json:"providerId"`
	SubComponents map[string][]string `json:"subComponents"`
	Config        map[string][]string `json:"config"`
}

// ---------------------------------------------------------------- construção

// buildRealm monta o realm a partir da lista de participantes.
func buildRealm(participants []contracts.Participant, usersPer int, password string) (*Realm, error) {
	profile, err := userProfileConfig()
	if err != nil {
		return nil, err
	}
	realm := &Realm{
		Realm:                  RealmName,
		DisplayName:            "Urubu do Pix",
		Enabled:                true,
		SSLRequired:            "none", // ambiente local sobre HTTP simples
		RegistrationAllowed:    false,
		LoginWithEmailAllowed:  true,
		DuplicateEmailsAllowed: false,
		// Sem bloqueio por tentativas: os testes de carga fazem muitos logins.
		BruteForceProtected: false,
		// Tokens de 1h para os testes de carga longos não precisarem renovar.
		AccessTokenLifespan:   3600,
		SSOSessionIdleTimeout: 36000,
		SSOSessionMaxLifespan: 36000,
		Roles: Roles{Realm: []Role{{
			Name:        RoleCliente,
			Description: "Cliente final de um PSP; único papel aceito pela política do OPA",
		}}},
		Clients: []Client{urubuApp()},
		Components: map[string][]Component{
			// Keycloak 26: o user profile está sempre ativo e descarta, na
			// importação, atributos que ele não declara. Declarar "ispb" aqui
			// é o que faz o atributo sobreviver.
			"org.keycloak.userprofile.UserProfileProvider": {{
				ProviderID:    "declarative-user-profile",
				SubComponents: map[string][]string{},
				Config:        map[string][]string{"kc.user.profile.config": {profile}},
			}},
		},
	}
	for _, p := range participants {
		for i := 1; i <= usersPer; i++ {
			realm.Users = append(realm.Users, newUser(p, i, password))
		}
	}
	return realm, nil
}

// urubuApp devolve o client público usado pelos testes e pelos clientes.
func urubuApp() Client {
	return Client{
		ClientID:                  ClientID,
		Name:                      "Urubu do Pix (app e testes)",
		Enabled:                   true,
		Protocol:                  "openid-connect",
		PublicClient:              true,
		StandardFlowEnabled:       true,
		DirectAccessGrantsEnabled: true, // password grant: usado pelos testes
		FullScopeAllowed:          true,
		RedirectURIs:              []string{"http://localhost:*"},
		WebOrigins:                []string{"+"},
		DefaultClientScopes:       []string{"basic", "profile", "roles", "email", "web-origins", "acr"},
		OptionalClientScopes:      []string{"offline_access"},
		ProtocolMappers: []ProtocolMapper{
			// ispb: atributo do usuário -> claim string no access e no id token.
			{
				Name:           "ispb",
				Protocol:       "openid-connect",
				ProtocolMapper: "oidc-usermodel-attribute-mapper",
				Config: map[string]string{
					"user.attribute":            AttrISPB,
					"claim.name":                AttrISPB,
					"jsonType.label":            "String",
					"access.token.claim":        "true",
					"id.token.claim":            "true",
					"userinfo.token.claim":      "true",
					"introspection.token.claim": "true",
					"multivalued":               "false",
					"aggregate.attrs":           "false",
				},
			},
			// preferred_username e realm_access.roles também vêm dos escopos
			// padrão "profile" e "roles"; declarar aqui garante que continuem
			// no access token mesmo se os escopos do realm forem alterados.
			{
				Name:           "preferred_username",
				Protocol:       "openid-connect",
				ProtocolMapper: "oidc-usermodel-attribute-mapper",
				Config: map[string]string{
					"user.attribute":            "username",
					"claim.name":                "preferred_username",
					"jsonType.label":            "String",
					"access.token.claim":        "true",
					"id.token.claim":            "true",
					"userinfo.token.claim":      "true",
					"introspection.token.claim": "true",
				},
			},
			{
				Name:           "realm_access_roles",
				Protocol:       "openid-connect",
				ProtocolMapper: "oidc-usermodel-realm-role-mapper",
				Config: map[string]string{
					"claim.name":                "realm_access.roles",
					"jsonType.label":            "String",
					"multivalued":               "true",
					"access.token.claim":        "true",
					"id.token.claim":            "false",
					"userinfo.token.claim":      "false",
					"introspection.token.claim": "true",
				},
			},
		},
	}
}

// newUser monta o usuário cliente-<slug>-NNN do participante p.
func newUser(p contracts.Participant, n int, password string) User {
	username := fmt.Sprintf("cliente-%s-%03d", p.Slug, n)
	return User{
		Username:      username,
		Enabled:       true,
		Email:         username + "@urubu.pix",
		EmailVerified: true,
		FirstName:     "Cliente",
		LastName:      fmt.Sprintf("%s %03d", strings.ToUpper(p.Slug), n),
		Attributes:    map[string][]string{AttrISPB: {p.ISPB}},
		Credentials: []Credential{{
			Type:      "password",
			Value:     password,
			Temporary: false,
		}},
		RealmRoles:      []string{RoleCliente},
		RequiredActions: []string{},
	}
}

// ---------------------------------------------------------------- user profile

type (
	profileConfig struct {
		Attributes []profileAttribute `json:"attributes"`
		Groups     []profileGroup     `json:"groups"`
	}
	profileGroup struct {
		Name               string `json:"name"`
		DisplayHeader      string `json:"displayHeader"`
		DisplayDescription string `json:"displayDescription"`
	}
	profileAttribute struct {
		Name        string                    `json:"name"`
		DisplayName string                    `json:"displayName"`
		Validations map[string]map[string]any `json:"validations,omitempty"`
		Required    *profileRequired          `json:"required,omitempty"`
		Permissions profilePermissions        `json:"permissions"`
		Multivalued bool                      `json:"multivalued"`
	}
	profileRequired struct {
		Roles []string `json:"roles"`
	}
	profilePermissions struct {
		View []string `json:"view"`
		Edit []string `json:"edit"`
	}
)

// userProfileConfig devolve o JSON (como string, do jeito que o Keycloak
// espera em kc.user.profile.config) com os atributos padrão do Keycloak mais
// o atributo customizado "ispb", editável só por administradores.
func userProfileConfig() (string, error) {
	userAndAdmin := []string{"admin", "user"}
	cfg := profileConfig{
		Attributes: []profileAttribute{
			{
				Name:        "username",
				DisplayName: "${username}",
				Validations: map[string]map[string]any{
					"length":                         {"min": 3, "max": 255},
					"username-prohibited-characters": {},
					"up-username-not-idn-homograph":  {},
				},
				Permissions: profilePermissions{View: userAndAdmin, Edit: userAndAdmin},
			},
			{
				Name:        "email",
				DisplayName: "${email}",
				Validations: map[string]map[string]any{"email": {}, "length": {"max": 255}},
				Required:    &profileRequired{Roles: []string{"user"}},
				Permissions: profilePermissions{View: userAndAdmin, Edit: userAndAdmin},
			},
			{
				Name:        "firstName",
				DisplayName: "${firstName}",
				Validations: map[string]map[string]any{
					"length":                            {"max": 255},
					"person-name-prohibited-characters": {},
				},
				Required:    &profileRequired{Roles: []string{"user"}},
				Permissions: profilePermissions{View: userAndAdmin, Edit: userAndAdmin},
			},
			{
				Name:        "lastName",
				DisplayName: "${lastName}",
				Validations: map[string]map[string]any{
					"length":                            {"max": 255},
					"person-name-prohibited-characters": {},
				},
				Required:    &profileRequired{Roles: []string{"user"}},
				Permissions: profilePermissions{View: userAndAdmin, Edit: userAndAdmin},
			},
			{
				Name:        AttrISPB,
				DisplayName: "ISPB do banco",
				Validations: map[string]map[string]any{
					"pattern": {"pattern": "^[0-9]{8}$", "error-message": "ISPB deve ter 8 dígitos"},
				},
				// O usuário vê o próprio ISPB mas só o administrador altera.
				Permissions: profilePermissions{View: userAndAdmin, Edit: []string{"admin"}},
			},
		},
		Groups: []profileGroup{{
			Name:               "user-metadata",
			DisplayHeader:      "User metadata",
			DisplayDescription: "Attributes, which refer to user metadata",
		}},
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("serializando o user profile: %w", err)
	}
	return string(b), nil
}
