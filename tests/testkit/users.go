// Package testkit reúne o que os testes ponta a ponta (tests/e2e) e de caos
// (tests/chaos) precisam para falar com o ambiente do Docker Compose: URLs,
// tokens do Keycloak, cliente do gateway, mTLS direto nos serviços, auditor,
// métricas, Toxiproxy, Docker, gerador de carga e produtor Kafka.
//
// Nada aqui depende de pkg/platform ou pkg/messaging: o cliente mTLS usa só
// crypto/tls, de modo que o kit continua compilando enquanto os serviços ainda
// estão sendo escritos. O pacote não tem build tag para que `go build` e
// `go vet` o verifiquem sempre; os testes que o usam é que são marcados com
// `e2e` ou `chaos`.
package testkit

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// Constantes do seed (docs/arquitetura/contratos.md, seção 3).
const (
	// DefaultPassword é a senha de todos os usuários do Keycloak.
	DefaultPassword = "urubu123"
	// AccountsPerPSP é o número de contas criadas por PSP na primeira subida.
	AccountsPerPSP = 50
	// SeedBalanceCents é o saldo inicial de cada conta (R$ 10.000,00).
	SeedBalanceCents int64 = 1_000_000
)

// User devolve o nome do usuário (owner_id) da conta i (1..50) do PSP slug.
func User(slug string, i int) string {
	return fmt.Sprintf("cliente-%s-%03d", slug, i)
}

// ParseUser separa um nome de usuário "cliente-<slug>-<nnn>" em slug e índice.
func ParseUser(user string) (slug string, index int, err error) {
	parts := strings.Split(user, "-")
	if len(parts) != 3 || parts[0] != "cliente" || parts[1] == "" {
		return "", 0, fmt.Errorf("testkit: invalid user name %q (want cliente-<slug>-<nnn>)", user)
	}
	n, err := strconv.Atoi(parts[2])
	if err != nil || n < 1 {
		return "", 0, fmt.Errorf("testkit: invalid account number in user %q", user)
	}
	return parts[1], n, nil
}

// SlugOf devolve o slug do PSP do usuário (a, b, c).
func SlugOf(user string) (string, error) {
	slug, _, err := ParseUser(user)
	return slug, err
}

// MustSlug é SlugOf com panic, para nomes de usuário fixos nos testes.
func MustSlug(user string) string {
	slug, err := SlugOf(user)
	if err != nil {
		panic(err)
	}
	return slug
}

// AccountID devolve o account_id da conta i (%06d).
func AccountID(i int) string { return fmt.Sprintf("%06d", i) }

// PixKeyOf devolve a chave Pix (e-mail) de um usuário do seed.
func PixKeyOf(user string) string { return user + "@urubu.pix" }

// ISPBOfSlug devolve o ISPB do PSP identificado pelo slug.
func ISPBOfSlug(slug string) (string, bool) {
	p, ok := contracts.ParticipantBySlug(slug)
	return p.ISPB, ok
}

// ServiceOfSlug devolve o nome do serviço (psp-a...) do PSP identificado pelo slug.
func ServiceOfSlug(slug string) string { return "psp-" + slug }

// AllSlugs lista os slugs dos PSPs do ambiente (a, b, c).
func AllSlugs() []string {
	slugs := make([]string, 0, len(contracts.Participants))
	for _, p := range contracts.Participants {
		slugs = append(slugs, p.Slug)
	}
	return slugs
}
