package testkit

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sampleJWT monta um token com cara de RS256 do Keycloak (assinatura de 256 bytes).
func sampleJWT(t *testing.T) string {
	t.Helper()
	h, err := encodeJSONPart(map[string]any{"alg": "RS256", "typ": "JWT", "kid": "abc"})
	require.NoError(t, err)
	p, err := encodeJSONPart(map[string]any{
		"preferred_username": "cliente-a-001", "ispb": "00000001", "iss": "http://localhost:8180/realms/urubu",
		"realm_access": map[string]any{"roles": []any{"cliente"}},
	})
	require.NoError(t, err)
	sig := make([]byte, 256)
	for i := range sig {
		sig[i] = byte(i)
	}
	return h + "." + p + "." + b64url(sig)
}

func TestTamperSignature(t *testing.T) {
	tok := sampleJWT(t)
	bad, err := TamperSignature(tok)
	require.NoError(t, err)
	h1, p1, s1, _ := SplitJWT(tok)
	h2, p2, s2, _ := SplitJWT(bad)
	assert.Equal(t, h1, h2)
	assert.Equal(t, p1, p2)
	assert.NotEqual(t, s1, s2)
	raw1, _ := base64.RawURLEncoding.DecodeString(s1)
	raw2, _ := base64.RawURLEncoding.DecodeString(s2)
	assert.Len(t, raw2, len(raw1))
	assert.NotEqual(t, raw1[0], raw2[0])
	assert.Equal(t, raw1[1:], raw2[1:])
}

func TestTamperPayloadKeepsSignature(t *testing.T) {
	tok := sampleJWT(t)
	bad, err := TamperPayload(tok, func(c map[string]any) { c["preferred_username"] = "cliente-b-001" })
	require.NoError(t, err)
	_, _, s1, _ := SplitJWT(tok)
	_, _, s2, _ := SplitJWT(bad)
	assert.Equal(t, s1, s2)
	claims, err := JWTClaims(bad)
	require.NoError(t, err)
	assert.Equal(t, "cliente-b-001", claims["preferred_username"])
	assert.Equal(t, "00000001", claims["ispb"], "as demais claims ficam como estavam")
}

func TestForgeHS256(t *testing.T) {
	tok := sampleJWT(t)
	forged, err := ForgeHS256(tok, "segredo", func(c map[string]any) { c["exp"] = 4102444800.0 })
	require.NoError(t, err)
	h, p, s, err := SplitJWT(forged)
	require.NoError(t, err)

	header, err := decodeJSONPart(h)
	require.NoError(t, err)
	assert.Equal(t, "HS256", header["alg"])

	mac := hmac.New(sha256.New, []byte("segredo"))
	mac.Write([]byte(h + "." + p))
	assert.Equal(t, b64url(mac.Sum(nil)), s)

	claims, err := JWTClaims(forged)
	require.NoError(t, err)
	assert.Equal(t, "cliente-a-001", claims["preferred_username"])
	assert.EqualValues(t, 4102444800.0, claims["exp"])
}

func TestForgeNoneAlg(t *testing.T) {
	forged, err := ForgeNoneAlg(sampleJWT(t), func(c map[string]any) { c["ispb"] = "00000002" })
	require.NoError(t, err)
	h, _, s, err := SplitJWT(forged)
	require.NoError(t, err)
	assert.Empty(t, s)
	header, err := decodeJSONPart(h)
	require.NoError(t, err)
	assert.Equal(t, "none", header["alg"])
}

func TestJWTErrors(t *testing.T) {
	_, err := TamperSignature("not-a-jwt")
	assert.Error(t, err)
	_, err = JWTClaims("a.b")
	assert.Error(t, err)
	_, err = TamperPayload("a.!!!.c", func(map[string]any) {})
	assert.Error(t, err)
}
