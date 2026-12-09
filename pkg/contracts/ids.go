package contracts

import (
	"crypto/rand"
	"regexp"
	"time"
)

// O EndToEndID segue o formato do Pix: "E" + ISPB do pagador (8 dígitos) +
// data e hora UTC yyyyMMddHHmm (12) + 11 caracteres alfanuméricos aleatórios,
// num total de 32 caracteres. É a chave de idempotência em todas as etapas.
var endToEndRe = regexp.MustCompile(`^E[0-9]{8}[0-9]{12}[A-Za-z0-9]{11}$`)

// NewEndToEndID gera um EndToEndID para um pagamento iniciado pelo ISPB dado.
func NewEndToEndID(ispb string, now time.Time) string {
	// rand.Text usa o alfabeto base32 (A-Z, 2-7): todos os caracteres são alfanuméricos.
	return "E" + ispb + now.UTC().Format("200601021504") + rand.Text()[:11]
}

// IsEndToEndID informa se s tem o formato de um EndToEndID.
func IsEndToEndID(s string) bool {
	return endToEndRe.MatchString(s)
}

// ISPBFromEndToEndID extrai o ISPB do pagador de um EndToEndID válido.
func ISPBFromEndToEndID(s string) (string, bool) {
	if !IsEndToEndID(s) {
		return "", false
	}
	return s[1:9], true
}
