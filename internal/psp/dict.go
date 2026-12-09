package psp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/resilience"
)

// Limites do cliente do DICT.
const (
	// dictLookupTimeout é o prazo de CADA tentativa de consulta. O pagamento
	// espera por esta resposta, então ela não pode demorar.
	dictLookupTimeout = time.Second
	// maxResponseBytes limita quanto lemos de qualquer resposta de outro serviço.
	maxResponseBytes = 1 << 20
)

// ErrKeyNotFound: a chave não existe no DICT (HTTP 404).
var ErrKeyNotFound = errors.New("pix key not found")

// RateLimitedError: o DICT recusou a consulta por excesso de chamadas (HTTP 429,
// a proteção anti-varredura). RetryAfter é o cabeçalho Retry-After, repassado
// ao cliente do PSP.
type RateLimitedError struct{ RetryAfter string }

func (e *RateLimitedError) Error() string { return "dict rate limit exceeded" }

// KeyResolver consulta uma chave Pix no DICT. É a interface pequena que o
// serviço usa (e que os testes trocam por um falso).
type KeyResolver interface {
	// Resolve devolve o vínculo da chave. payerID identifica quem consulta
	// (cabeçalho X-Payer-Id, base do limite anti-varredura). Devolve
	// ErrKeyNotFound, *RateLimitedError ou outro erro (DICT indisponível).
	Resolve(ctx context.Context, key, payerID string) (contracts.KeyEntry, error)
}

// DictClient é o cliente HTTP do DICT.
type DictClient struct {
	baseURL string
	client  *http.Client
}

// NewDictClient cria o cliente. client deve ser o cliente mTLS
// (app.HTTPClient); baseURL é o DICT_URL.
func NewDictClient(baseURL string, client *http.Client) *DictClient {
	return &DictClient{baseURL: strings.TrimRight(baseURL, "/"), client: client}
}

var _ KeyResolver = (*DictClient)(nil)

func (c *DictClient) keyURL(key string) string {
	return c.baseURL + "/v1/keys/" + url.PathEscape(key)
}

// networkError marca uma falha de transporte (conexão recusada, reset,
// timeout): a única que vale a pena repetir. Um 404 ou um 429 são respostas
// definitivas do DICT e repetir só gastaria fichas do limitador.
type networkError struct{ err error }

func (e *networkError) Error() string { return e.err.Error() }
func (e *networkError) Unwrap() error { return e.err }

// Resolve consulta a chave com timeout de 1s por tentativa e UMA repetição em
// caso de erro de rede.
func (c *DictClient) Resolve(ctx context.Context, key, payerID string) (contracts.KeyEntry, error) {
	var entry contracts.KeyEntry
	policy := resilience.RetryPolicy{MaxAttempts: 2, Initial: 25 * time.Millisecond, Max: 100 * time.Millisecond}
	err := resilience.Retry(ctx, policy, func(ctx context.Context) error {
		e, err := c.lookupOnce(ctx, key, payerID)
		if err == nil {
			entry = e
			return nil
		}
		var netErr *networkError
		if errors.As(err, &netErr) {
			return err // transitório: o Retry tenta de novo
		}
		return resilience.Permanent(err) // resposta definitiva do DICT
	})
	if err != nil {
		return contracts.KeyEntry{}, err
	}
	return entry, nil
}

func (c *DictClient) lookupOnce(ctx context.Context, key, payerID string) (contracts.KeyEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, dictLookupTimeout)
	defer cancel()

	// O host vem da configuração (DICT_URL); a chave digitada pelo usuário só
	// entra como um segmento de caminho escapado (url.PathEscape).
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.keyURL(key), nil) //nolint:gosec // G704: host fixo da configuração
	if err != nil {
		return contracts.KeyEntry{}, fmt.Errorf("build dict request: %w", err)
	}
	req.Header.Set(contracts.HeaderPayerID, payerID)

	resp, err := c.client.Do(req) //nolint:gosec,bodyclose // G704: host fixo da configuração; corpo fechado por drainAndClose
	if err != nil {
		return contracts.KeyEntry{}, &networkError{err: fmt.Errorf("dict lookup: %w", err)}
	}
	defer drainAndClose(resp.Body)

	switch resp.StatusCode {
	case http.StatusOK:
		var entry contracts.KeyEntry
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&entry); err != nil {
			// Corpo cortado no meio (conexão caiu) também é falha de transporte.
			return contracts.KeyEntry{}, &networkError{err: fmt.Errorf("decode dict response: %w", err)}
		}
		return entry, nil
	case http.StatusNotFound:
		return contracts.KeyEntry{}, ErrKeyNotFound
	case http.StatusTooManyRequests:
		return contracts.KeyEntry{}, &RateLimitedError{RetryAfter: resp.Header.Get("Retry-After")}
	default:
		return contracts.KeyEntry{}, fmt.Errorf("dict lookup: unexpected status %d", resp.StatusCode)
	}
}

// RegisterResult é o desfecho de um PUT /v1/keys/{key}.
type RegisterResult int

const (
	// RegisterOK: a chave está registrada para esta conta (201 nova ou 200 idêntica).
	RegisterOK RegisterResult = iota
	// RegisterConflict: a chave já pertence a outro titular (409). Definitivo.
	RegisterConflict
)

// Register registra a chave no DICT (PUT idempotente). Qualquer resposta que
// não seja 200/201/409, ou qualquer falha de rede, devolve erro: o registrador
// tenta de novo mais tarde.
func (c *DictClient) Register(ctx context.Context, key string, body contracts.RegisterKeyRequest) (RegisterResult, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, fmt.Errorf("marshal register request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.keyURL(key), bytes.NewReader(payload))
	if err != nil {
		return 0, fmt.Errorf("build dict request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req) //nolint:bodyclose // fechado por drainAndClose
	if err != nil {
		return 0, fmt.Errorf("dict register: %w", err)
	}
	defer drainAndClose(resp.Body)

	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		return RegisterOK, nil
	case http.StatusConflict:
		return RegisterConflict, nil
	default:
		return 0, fmt.Errorf("dict register: unexpected status %d", resp.StatusCode)
	}
}

// drainAndClose lê o que sobrou do corpo antes de fechá-lo, para a conexão
// voltar ao pool de keep-alive em vez de ser descartada.
func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxResponseBytes))
	_ = body.Close()
}
