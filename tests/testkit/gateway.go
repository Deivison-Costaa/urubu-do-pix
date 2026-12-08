package testkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// Client fala com o gateway (Envoy) em nome dos usuários do seed: injeta o
// token do Keycloak e roteia para /psp-<slug>/ conforme o PSP do usuário. Nunca
// envia X-User: quem o define é o gateway, a partir do JWT.
type Client struct {
	env  *Env
	http *http.Client
}

func newClient(env *Env) *Client {
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          1024,
		MaxIdleConnsPerHost:   512,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	return &Client{env: env, http: &http.Client{Transport: tr}}
}

// ErrNotFinal indica que um pagamento não chegou a um estado final no prazo.
var ErrNotFinal = errors.New("payment did not reach a final state in time")

// Raw envia uma requisição crua ao gateway, sem token automático: token vazio
// não envia Authorization. Serve aos testes de segurança, que forjam
// cabeçalhos e tokens. path começa com "/" (ex.: /psp-a/v1/me).
func (c *Client) Raw(ctx context.Context, method, path, token string, header map[string]string, body []byte) (Response, error) {
	h := make(map[string]string, len(header)+2)
	for k, v := range header {
		h[k] = v
	}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	if body != nil {
		if _, ok := h["Content-Type"]; !ok {
			h["Content-Type"] = "application/json"
		}
	}
	return Do(ctx, c.http, method, c.env.GatewayURL+path, h, body)
}

// call faz uma chamada autenticada como o usuário no PSP dele.
func (c *Client) call(ctx context.Context, user, method, route string, header map[string]string, body []byte) (Response, error) {
	slug, err := SlugOf(user)
	if err != nil {
		return Response{}, err
	}
	token, err := c.env.Token(ctx, user)
	if err != nil {
		return Response{}, err
	}
	return c.Raw(ctx, method, "/psp-"+slug+route, token, header, body)
}

// Me devolve a conta do usuário (GET /v1/me).
func (c *Client) Me(ctx context.Context, user string) (contracts.AccountView, error) {
	resp, err := c.call(ctx, user, http.MethodGet, "/v1/me", nil, nil)
	if err != nil {
		return contracts.AccountView{}, err
	}
	if resp.Status != http.StatusOK {
		return contracts.AccountView{}, fmt.Errorf("GET /v1/me as %s: %s", user, resp)
	}
	var acc contracts.AccountView
	if err := resp.JSON(&acc); err != nil {
		return contracts.AccountView{}, err
	}
	return acc, nil
}

// Balance devolve o saldo atual do usuário, em centavos.
func (c *Client) Balance(ctx context.Context, user string) (int64, error) {
	acc, err := c.Me(ctx, user)
	if err != nil {
		return 0, err
	}
	return acc.BalanceCents, nil
}

// WaitBalance espera o saldo do usuário chegar a want (consulta a cada 250 ms).
// Útil para o lado recebedor, cujo crédito acontece depois do COMPLETED do
// pagador. Em caso de prazo estourado, o erro traz o último saldo visto.
func (c *Client) WaitBalance(ctx context.Context, user string, want int64, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last int64 = -1
	var lastErr error
	for {
		bal, err := c.Balance(ctx, user)
		if err == nil {
			last = bal
			if bal == want {
				return nil
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr != nil && last < 0 {
				return fmt.Errorf("balance of %s never read: %w", user, lastErr)
			}
			return fmt.Errorf("balance of %s is %d cents after %s, want %d", user, last, timeout, want)
		}
		if err := sleepCtx(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
}

// Statement devolve o extrato do usuário (GET /v1/statement?limit=n).
func (c *Client) Statement(ctx context.Context, user string, limit int) ([]contracts.StatementEntry, error) {
	resp, err := c.call(ctx, user, http.MethodGet, "/v1/statement?limit="+strconv.Itoa(limit), nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.Status != http.StatusOK {
		return nil, fmt.Errorf("GET /v1/statement as %s: %s", user, resp)
	}
	var entries []contracts.StatementEntry
	if err := resp.JSON(&entries); err != nil {
		// Aceita também o formato embrulhado {"items":[...]} caso o PSP o use.
		var wrapped struct {
			Items []contracts.StatementEntry `json:"items"`
		}
		if err2 := resp.JSON(&wrapped); err2 != nil {
			return nil, err
		}
		return wrapped.Items, nil
	}
	return entries, nil
}

// PayResponse é a resposta bruta de POST /v1/payments.
type PayResponse struct {
	Response
	// View é o PaymentView do corpo, com Reason preenchido a partir de
	// Error.Code quando a rejeição veio no formato contracts.ErrorBody e
	// Status = REJECTED quando o HTTP é 422 e o corpo não traz estado.
	View contracts.PaymentView
	// Error é o contracts.ErrorBody do corpo, se houver.
	Error *contracts.ErrorDetail
}

// PayRaw cria um pagamento e devolve a resposta HTTP completa (cabeçalhos
// inclusive). Um status HTTP diferente de 2xx não é erro: o chamador decide.
func (c *Client) PayRaw(ctx context.Context, user, pixKey string, amountCents int64, idemKey string) (PayResponse, error) {
	body, err := json.Marshal(contracts.PaymentRequest{PixKey: pixKey, AmountCents: amountCents})
	if err != nil {
		return PayResponse{}, err
	}
	hdr := map[string]string{}
	if idemKey != "" {
		hdr[contracts.HeaderIdempotencyKey] = idemKey
	}
	resp, err := c.call(ctx, user, http.MethodPost, "/v1/payments", hdr, body)
	if err != nil {
		return PayResponse{}, err
	}
	pr := PayResponse{Response: resp}
	// Os dois formatos possíveis do corpo (PaymentView ou ErrorBody) são
	// tentados; o que não casar fica zerado.
	_ = json.Unmarshal(resp.Body, &pr.View)
	if d, ok := resp.ErrorDetail(); ok {
		pr.Error = &d
		if pr.View.Reason == "" {
			pr.View.Reason = contracts.RejectReason(d.Code)
		}
	}
	if resp.Status == http.StatusUnprocessableEntity && pr.View.Status == "" {
		pr.View.Status = contracts.PaymentRejected
	}
	return pr, nil
}

// Pay cria um pagamento do usuário para a chave Pix informada. O erro só
// cobre falhas de transporte; rejeições (422) voltam como status, com
// view.Reason preenchido.
func (c *Client) Pay(ctx context.Context, user, pixKey string, amountCents int64, idemKey string) (contracts.PaymentView, int, error) {
	pr, err := c.PayRaw(ctx, user, pixKey, amountCents, idemKey)
	if err != nil {
		return contracts.PaymentView{}, 0, err
	}
	return pr.View, pr.Status, nil
}

// Payment consulta um pagamento do usuário (GET /v1/payments/{e2e}).
func (c *Client) Payment(ctx context.Context, user, e2e string) (contracts.PaymentView, error) {
	resp, err := c.call(ctx, user, http.MethodGet, "/v1/payments/"+url.PathEscape(e2e), nil, nil)
	if err != nil {
		return contracts.PaymentView{}, err
	}
	if resp.Status != http.StatusOK {
		return contracts.PaymentView{}, fmt.Errorf("GET /v1/payments/%s as %s: %s", e2e, user, resp)
	}
	var v contracts.PaymentView
	if err := resp.JSON(&v); err != nil {
		return contracts.PaymentView{}, err
	}
	return v, nil
}

// WaitFinal consulta o pagamento a cada 200 ms até o estado deixar de ser
// PENDING. Falhas transitórias de consulta (404, 5xx, rede) são toleradas até o
// prazo, pois os testes de caos consultam durante quedas. No estouro devolve
// o último estado visto e ErrNotFinal.
func (c *Client) WaitFinal(ctx context.Context, user, e2e string, timeout time.Duration) (contracts.PaymentView, error) {
	deadline := time.Now().Add(timeout)
	var last contracts.PaymentView
	var lastErr error
	for {
		v, err := c.Payment(ctx, user, e2e)
		if err == nil {
			last, lastErr = v, nil
			if v.Status.Final() && v.Status != "" {
				return v, nil
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return last, fmt.Errorf("%w: payment %s after %s: %w", ErrNotFinal, e2e, timeout, lastErr)
			}
			return last, fmt.Errorf("%w: payment %s still %s after %s", ErrNotFinal, e2e, last.Status, timeout)
		}
		if err := sleepCtx(ctx, 200*time.Millisecond); err != nil {
			return last, err
		}
	}
}

// FinalOutcome é o resultado da consulta de um pagamento até o estado final.
type FinalOutcome struct {
	Payment CreatedPayment
	View    contracts.PaymentView
	// FinalAt é o instante em que a consulta viu o estado final (zero se não viu).
	FinalAt time.Time
	// Err é o último erro de consulta quando o pagamento não ficou final.
	Err error
}

// IsFinal informa se o pagamento foi visto em estado final.
func (o FinalOutcome) IsFinal() bool { return !o.FinalAt.IsZero() }

// PollFinal consulta todos os pagamentos em rodadas (a cada interval) com
// workers consultas simultâneas, até todos ficarem finais ou o prazo vencer.
// O FinalAt de cada resultado é o instante da consulta que viu o estado final,
// o que permite medir o tempo de convergência após uma falha.
func (c *Client) PollFinal(ctx context.Context, payments []CreatedPayment, timeout time.Duration, workers int, interval time.Duration) []FinalOutcome {
	if workers < 1 {
		workers = 16
	}
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	out := make([]FinalOutcome, len(payments))
	pending := make([]int, len(payments))
	for i, p := range payments {
		out[i].Payment = p
		pending[i] = i
	}
	deadline := time.Now().Add(timeout)

	for len(pending) > 0 {
		roundStart := time.Now()
		var mu sync.Mutex
		var next []int
		idx := make(chan int)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range idx {
					v, err := c.Payment(ctx, out[i].Payment.Payer, out[i].Payment.EndToEndID)
					now := time.Now()
					mu.Lock()
					switch {
					case err != nil:
						out[i].Err = err
						next = append(next, i)
					case v.Status != "" && v.Status.Final():
						out[i].View, out[i].FinalAt, out[i].Err = v, now, nil
					default:
						out[i].View, out[i].Err = v, nil
						next = append(next, i)
					}
					mu.Unlock()
				}
			}()
		}
		for _, i := range pending {
			idx <- i
		}
		close(idx)
		wg.Wait()

		pending = next
		if len(pending) == 0 || ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		if wait := interval - time.Since(roundStart); wait > 0 {
			if err := sleepCtx(ctx, wait); err != nil {
				break
			}
		}
	}
	return out
}

// SummarizeOutcomes conta os pagamentos por estado final observado. Os que não
// ficaram finais aparecem em notFinal.
func SummarizeOutcomes(outcomes []FinalOutcome) (byStatus map[contracts.PaymentStatus]int, notFinal int) {
	byStatus = make(map[contracts.PaymentStatus]int)
	for _, o := range outcomes {
		if o.IsFinal() {
			byStatus[o.View.Status]++
		} else {
			notFinal++
		}
	}
	return byStatus, notFinal
}

// sleepCtx dorme d ou até o contexto terminar.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Sleep dorme d ou até o contexto terminar; exportado para os testes.
func Sleep(ctx context.Context, d time.Duration) error { return sleepCtx(ctx, d) }
