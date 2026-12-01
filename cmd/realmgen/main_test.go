package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// geraRealm executa run e devolve o realm decodificado e os bytes gerados.
func geraRealm(t *testing.T, args ...string) (map[string]any, []byte) {
	t.Helper()
	var stdout bytes.Buffer
	require.NoError(t, run(append(args, "-o", "-"), &stdout))
	var realm map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &realm))
	return realm, stdout.Bytes()
}

func TestRealmGerado(t *testing.T) {
	realm, _ := geraRealm(t)

	require.Equal(t, "urubu", realm["realm"])
	require.Equal(t, true, realm["enabled"])
	require.EqualValues(t, 3600, realm["accessTokenLifespan"])

	// papel de realm "cliente"
	roles := realm["roles"].(map[string]any)["realm"].([]any)
	require.Len(t, roles, 1)
	require.Equal(t, "cliente", roles[0].(map[string]any)["name"])

	// client público com password grant e fluxo padrão
	clients := realm["clients"].([]any)
	require.Len(t, clients, 1)
	c := clients[0].(map[string]any)
	require.Equal(t, "urubu-app", c["clientId"])
	require.Equal(t, true, c["publicClient"])
	require.Equal(t, true, c["directAccessGrantsEnabled"])
	require.Equal(t, true, c["standardFlowEnabled"])
	require.Equal(t, []any{"http://localhost:*"}, c["redirectUris"])

	// mapeadores: ispb, preferred_username e realm_access.roles no access token
	mappers := map[string]map[string]any{}
	for _, m := range c["protocolMappers"].([]any) {
		mm := m.(map[string]any)
		mappers[mm["name"].(string)] = mm["config"].(map[string]any)
	}
	require.Equal(t, "ispb", mappers["ispb"]["claim.name"])
	require.Equal(t, "ispb", mappers["ispb"]["user.attribute"])
	require.Equal(t, "String", mappers["ispb"]["jsonType.label"])
	require.Equal(t, "true", mappers["ispb"]["access.token.claim"])
	require.Equal(t, "true", mappers["ispb"]["id.token.claim"])
	require.Equal(t, "preferred_username", mappers["preferred_username"]["claim.name"])
	require.Equal(t, "true", mappers["preferred_username"]["access.token.claim"])
	require.Equal(t, "realm_access.roles", mappers["realm_access_roles"]["claim.name"])
	require.Equal(t, "true", mappers["realm_access_roles"]["access.token.claim"])
}

func TestUsuarios(t *testing.T) {
	realm, _ := geraRealm(t)
	users := realm["users"].([]any)
	require.Len(t, users, 50*len(contracts.Participants))

	vistos := map[string]bool{}
	i := 0
	for _, p := range contracts.Participants {
		for n := 1; n <= 50; n++ {
			u := users[i].(map[string]any)
			i++

			username := "cliente-" + p.Slug + "-" + threeDigits(n)
			require.Equal(t, username, u["username"])
			require.False(t, vistos[username], "usuário duplicado %s", username)
			vistos[username] = true

			require.Equal(t, true, u["enabled"])
			require.Equal(t, username+"@urubu.pix", u["email"])
			require.Equal(t, true, u["emailVerified"])
			require.Equal(t, "Cliente", u["firstName"])
			require.Equal(t, strings.ToUpper(p.Slug)+" "+threeDigits(n), u["lastName"])
			require.Equal(t, map[string]any{"ispb": []any{p.ISPB}}, u["attributes"])
			require.Equal(t, []any{"cliente"}, u["realmRoles"])

			creds := u["credentials"].([]any)
			require.Len(t, creds, 1)
			cred := creds[0].(map[string]any)
			require.Equal(t, "password", cred["type"])
			require.Equal(t, "urubu123", cred["value"])
			require.Equal(t, false, cred["temporary"])
		}
	}
	require.True(t, vistos["cliente-b-007"])
}

func TestUserProfileDeclaraISPB(t *testing.T) {
	realm, _ := geraRealm(t)
	comps := realm["components"].(map[string]any)["org.keycloak.userprofile.UserProfileProvider"].([]any)
	require.Len(t, comps, 1)
	raw := comps[0].(map[string]any)["config"].(map[string]any)["kc.user.profile.config"].([]any)
	require.Len(t, raw, 1)

	var cfg struct {
		Attributes []struct {
			Name string `json:"name"`
		} `json:"attributes"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw[0].(string)), &cfg))
	var nomes []string
	for _, a := range cfg.Attributes {
		nomes = append(nomes, a.Name)
	}
	require.Contains(t, nomes, "ispb", "sem declarar ispb o Keycloak 26 descarta o atributo na importação")
	require.Contains(t, nomes, "username")
	require.Contains(t, nomes, "email")
}

func TestSaidaDeterministica(t *testing.T) {
	_, a := geraRealm(t)
	_, b := geraRealm(t)
	require.Equal(t, a, b)
}

func TestGravaArquivo(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "sub", "realm.json")
	var stdout bytes.Buffer
	require.NoError(t, run([]string{"-o", dest, "-users", "2"}, &stdout))
	require.Contains(t, stdout.String(), "6 usuários")

	data, err := os.ReadFile(dest)
	require.NoError(t, err)
	var realm struct {
		Users []struct{ Username string } `json:"users"`
	}
	require.NoError(t, json.Unmarshal(data, &realm))
	require.Len(t, realm.Users, 2*len(contracts.Participants))
	require.True(t, bytes.HasSuffix(data, []byte("}\n")))
}

func TestArgumentosInvalidos(t *testing.T) {
	var stdout bytes.Buffer
	require.Error(t, run([]string{"-users", "0"}, &stdout))
	require.Error(t, run([]string{"-users", "1000"}, &stdout))
	require.Error(t, run([]string{"-password", ""}, &stdout))
	require.Error(t, run([]string{"-nao-existe"}, &stdout))
}

// threeDigits formata n com três dígitos (1 -> "001").
func threeDigits(n int) string { return fmt.Sprintf("%03d", n) }
