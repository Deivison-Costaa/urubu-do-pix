package dict

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

func TestValidateKey(t *testing.T) {
	cases := []struct {
		t     contracts.KeyType
		key   string
		valid bool
	}{
		{contracts.KeyEmail, "cliente-a-001@urubu.pix", true},
		{contracts.KeyEmail, "a@b", true},
		{contracts.KeyEmail, "a.b+c@sub.dominio.com.br", true},
		{contracts.KeyEmail, "@urubu.pix", false},
		{contracts.KeyEmail, "cliente@", false},
		{contracts.KeyEmail, "cliente", false},
		{contracts.KeyEmail, "", false},
		{contracts.KeyEmail, "a@b@c.com", false},
		{contracts.KeyEmail, "ação@urubu.pix", false}, // só ASCII
		{contracts.KeyEmail, "a\x00b@urubu.pix", false},
		{contracts.KeyEmail, strings.Repeat("x", 67) + "@urubu.pix", true},  // 77
		{contracts.KeyEmail, strings.Repeat("x", 68) + "@urubu.pix", false}, // 78

		{contracts.KeyPhone, "+5511987654321", true},
		{contracts.KeyPhone, "+551133334444", true},
		{contracts.KeyPhone, "+55119876543", false},
		{contracts.KeyPhone, "+5511987654321 ", false},
		{contracts.KeyPhone, "+55 11 98765-4321", false},
		{contracts.KeyPhone, "", false},

		{contracts.KeyCPF, "00000000000", true}, // só o formato é validado
		{contracts.KeyCPF, "1234567890", false},
		{contracts.KeyCPF, "12345678 01", false},
		{contracts.KeyCPF, "", false},

		{contracts.KeyEVP, "123e4567-e89b-12d3-a456-426614174000", true},
		{contracts.KeyEVP, "00000000-0000-0000-0000-000000000000", true},
		{contracts.KeyEVP, "{123e4567-e89b-12d3-a456-426614174000}", false},
		{contracts.KeyEVP, "urn:uuid:123e4567-e89b-12d3-a456-426614174000", false},
		{contracts.KeyEVP, "123E4567-E89B-12D3-A456-426614174000", false},
		{contracts.KeyEVP, "", false},
	}
	for _, tc := range cases {
		err := validateKey(tc.t, tc.key)
		if tc.valid {
			assert.NoError(t, err, "%s %q", tc.t, tc.key)
		} else {
			assert.Error(t, err, "%s %q", tc.t, tc.key)
		}
	}
}

func TestValidateKey_TipoDesconhecido(t *testing.T) {
	err := validateKey(contracts.KeyType("RG"), "123")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown key_type")
}

func TestValidateRegistration_ExigeParticipanteConhecido(t *testing.T) {
	for _, p := range contracts.Participants {
		req := emailReq(p.ISPB)
		assert.NoError(t, validateRegistration(emailKey, req), p.ISPB)
	}
	err := validateRegistration(emailKey, emailReq("12345678"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown ispb")
}
