package dict

import (
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// Limites de tamanho. maxKeyLen é o da maior chave válida (e-mail); qualquer
// chave maior que isso não pode existir e nem chega ao cache ou ao banco.
const (
	maxEmailLen     = 77
	maxKeyLen       = maxEmailLen
	maxAccountLen   = 64
	maxOwnerIDLen   = 128
	maxOwnerNameLen = 140
)

var (
	phoneRe = regexp.MustCompile(`^\+55\d{10,11}$`)
	cpfRe   = regexp.MustCompile(`^\d{11}$`)
)

// validateKey confere se key tem o formato do tipo t.
func validateKey(t contracts.KeyType, key string) error {
	switch t {
	case contracts.KeyEmail:
		if !validEmail(key) {
			return fmt.Errorf("key is not a valid email (needs @, ascii only, up to %d characters)", maxEmailLen)
		}
	case contracts.KeyPhone:
		if !phoneRe.MatchString(key) {
			return errors.New("key is not a valid phone (want +55 followed by 10 or 11 digits)")
		}
	case contracts.KeyCPF:
		if !cpfRe.MatchString(key) {
			return errors.New("key is not a valid cpf (want 11 digits)")
		}
	case contracts.KeyEVP:
		if !validEVP(key) {
			return errors.New("key is not a valid evp (want a lowercase uuid)")
		}
	default:
		return fmt.Errorf("unknown key_type %q", t)
	}
	return nil
}

// validEmail aceita um endereço simples: ASCII imprimível, sem nome de exibição,
// com @, e no máximo maxEmailLen caracteres.
func validEmail(s string) bool {
	if s == "" || len(s) > maxEmailLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return false
		}
	}
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Address != s {
		return false
	}
	at := strings.LastIndexByte(s, '@')
	return at > 0 && at < len(s)-1
}

// validEVP exige o UUID na forma canônica em minúsculas (uuid.Parse sozinho
// aceitaria chaves com chaves, prefixo urn: ou sem hífens, que seriam outra
// chave para o mesmo UUID).
func validEVP(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

// validateRegistration valida o corpo de um PUT /v1/keys/{key}.
func validateRegistration(key string, req contracts.RegisterKeyRequest) error {
	if err := validateKey(req.KeyType, key); err != nil {
		return err
	}
	if _, ok := contracts.ParticipantByISPB(req.ISPB); !ok {
		return fmt.Errorf("unknown ispb %q", req.ISPB)
	}
	for _, f := range []struct {
		name string
		val  string
		max  int
	}{
		{"account", req.Account, maxAccountLen},
		{"owner_id", req.OwnerID, maxOwnerIDLen},
		{"owner_name", req.OwnerName, maxOwnerNameLen},
	} {
		if strings.TrimSpace(f.val) == "" {
			return fmt.Errorf("%s is required", f.name)
		}
		if len(f.val) > f.max {
			return fmt.Errorf("%s is longer than %d bytes", f.name, f.max)
		}
	}
	return nil
}
