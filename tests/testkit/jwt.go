package testkit

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// Funções para fabricar JWTs adulterados nos testes negativos de segurança. Os
// tokens resultantes NUNCA devem ser aceitos pelo gateway.

// SplitJWT separa um JWT compacto em cabeçalho, payload e assinatura.
func SplitJWT(tok string) (header, payload, sig string, err error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", "", "", fmt.Errorf("jwt has %d parts, want 3", len(parts))
	}
	return parts[0], parts[1], parts[2], nil
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func decodeJSONPart(part string) (map[string]any, error) {
	raw, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return nil, fmt.Errorf("decode jwt part: %w", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode jwt json: %w", err)
	}
	return m, nil
}

func encodeJSONPart(m map[string]any) (string, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return b64url(raw), nil
}

// JWTClaims devolve as claims (payload) de um JWT, sem validar nada.
func JWTClaims(tok string) (map[string]any, error) {
	_, p, _, err := SplitJWT(tok)
	if err != nil {
		return nil, err
	}
	return decodeJSONPart(p)
}

// TamperSignature inverte um bit do primeiro byte da assinatura. O primeiro
// byte é sempre significativo: o último caractere base64 de uma assinatura
// carrega bits sem uso, e trocá-lo poderia não alterar a assinatura.
func TamperSignature(tok string) (string, error) {
	h, p, s, err := SplitJWT(tok)
	if err != nil {
		return "", err
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(raw) == 0 {
		return "", fmt.Errorf("jwt signature is not base64url: %w", err)
	}
	raw[0] ^= 0x01
	return h + "." + p + "." + b64url(raw), nil
}

// TamperPayload altera claims e mantém cabeçalho e assinatura originais.
func TamperPayload(tok string, mutate func(claims map[string]any)) (string, error) {
	h, _, s, err := SplitJWT(tok)
	if err != nil {
		return "", err
	}
	claims, err := JWTClaims(tok)
	if err != nil {
		return "", err
	}
	mutate(claims)
	p, err := encodeJSONPart(claims)
	if err != nil {
		return "", err
	}
	return h + "." + p + "." + s, nil
}

// ForgeHS256 monta um token HS256 assinado com secret (do atacante), copiando
// as claims do token legítimo (emissor, papel, ispb...) e aplicando mutate.
func ForgeHS256(tok, secret string, mutate func(claims map[string]any)) (string, error) {
	claims, err := JWTClaims(tok)
	if err != nil {
		return "", err
	}
	mutate(claims)
	h, err := encodeJSONPart(map[string]any{"alg": "HS256", "typ": "JWT"})
	if err != nil {
		return "", err
	}
	p, err := encodeJSONPart(claims)
	if err != nil {
		return "", err
	}
	signing := h + "." + p
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(signing))
	return signing + "." + b64url(mac.Sum(nil)), nil
}

// ForgeNoneAlg monta um token sem assinatura (alg=none) com as claims do token
// legítimo alteradas por mutate.
func ForgeNoneAlg(tok string, mutate func(claims map[string]any)) (string, error) {
	claims, err := JWTClaims(tok)
	if err != nil {
		return "", err
	}
	mutate(claims)
	h, err := encodeJSONPart(map[string]any{"alg": "none", "typ": "JWT"})
	if err != nil {
		return "", err
	}
	p, err := encodeJSONPart(claims)
	if err != nil {
		return "", err
	}
	return h + "." + p + ".", nil
}
