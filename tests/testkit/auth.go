package testkit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// tokenRefreshMargin é a folga antes do vencimento em que o token em cache já
// é considerado velho.
const tokenRefreshMargin = 30 * time.Second

type tokenEntry struct {
	mu      sync.Mutex
	token   string
	expires time.Time
}

// TokenURL é o endpoint de token (password grant) do Keycloak.
func (e *Env) TokenURL() string {
	if strings.Contains(e.KeycloakURL, "/protocol/openid-connect/token") {
		return e.KeycloakURL
	}
	return e.KeycloakURL + "/realms/" + e.KeycloakRealm + "/protocol/openid-connect/token"
}

// Token devolve um access token do usuário (password grant com cache). Chamadas
// simultâneas para o mesmo usuário compartilham uma única ida ao Keycloak.
func (e *Env) Token(ctx context.Context, user string) (string, error) {
	e.mu.Lock()
	ent, ok := e.tokens[user]
	if !ok {
		ent = &tokenEntry{}
		e.tokens[user] = ent
	}
	e.mu.Unlock()

	ent.mu.Lock()
	defer ent.mu.Unlock()
	if ent.token != "" && time.Until(ent.expires) > tokenRefreshMargin {
		return ent.token, nil
	}
	tok, ttl, err := e.FetchToken(ctx, user, e.Password)
	if err != nil {
		return "", err
	}
	ent.token = tok
	ent.expires = time.Now().Add(ttl)
	return tok, nil
}

// InvalidateToken descarta o token em cache do usuário.
func (e *Env) InvalidateToken(user string) {
	e.mu.Lock()
	delete(e.tokens, user)
	e.mu.Unlock()
}

// FetchToken faz o password grant sem usar o cache e devolve o token e seu
// tempo de vida.
func (e *Env) FetchToken(ctx context.Context, user, password string) (string, time.Duration, error) {
	form := url.Values{
		"grant_type": {"password"},
		"client_id":  {e.ClientID},
		"username":   {user},
		"password":   {password},
	}
	resp, err := Do(ctx, e.httpc, http.MethodPost, e.TokenURL(),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, []byte(form.Encode()))
	if err != nil {
		return "", 0, fmt.Errorf("keycloak token for %s: %w", user, err)
	}
	if resp.Status != http.StatusOK {
		return "", 0, fmt.Errorf("keycloak token for %s: %s", user, resp)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil || out.AccessToken == "" {
		return "", 0, fmt.Errorf("keycloak token for %s: unexpected body: %s", user, resp)
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return out.AccessToken, ttl, nil
}

// WarmTokens obtém (e guarda em cache) os tokens de vários usuários com no
// máximo parallel pedidos simultâneos ao Keycloak. Usado antes de uma carga
// para que o login não entre na latência medida.
func (e *Env) WarmTokens(ctx context.Context, users []string, parallel int) error {
	if parallel < 1 {
		parallel = 1
	}
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	var once sync.Once
	var firstErr error
	for _, u := range users {
		wg.Add(1)
		sem <- struct{}{}
		go func(user string) {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := e.Token(ctx, user); err != nil {
				once.Do(func() { firstErr = err })
			}
		}(u)
	}
	wg.Wait()
	return firstErr
}
