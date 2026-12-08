package testkit

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// defaultCallTimeout vale para chamadas cujo contexto não tem prazo próprio.
const defaultCallTimeout = 30 * time.Second

// Response é uma resposta HTTP já lida por inteiro.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// JSON decodifica o corpo em v.
func (r Response) JSON(v any) error {
	if err := json.Unmarshal(r.Body, v); err != nil {
		return fmt.Errorf("decode json body (status %d): %w; body=%s", r.Status, err, r.snippet())
	}
	return nil
}

// ErrorDetail devolve o erro no formato contracts.ErrorBody, se o corpo o tiver.
func (r Response) ErrorDetail() (contracts.ErrorDetail, bool) {
	var eb contracts.ErrorBody
	if err := json.Unmarshal(r.Body, &eb); err != nil || eb.Error.Code == "" {
		return contracts.ErrorDetail{}, false
	}
	return eb.Error, true
}

// ErrorCode devolve o code do contracts.ErrorBody, ou "" se não houver.
func (r Response) ErrorCode() string {
	d, _ := r.ErrorDetail()
	return d.Code
}

// String resume a resposta para mensagens de falha.
func (r Response) String() string { return fmt.Sprintf("HTTP %d %s", r.Status, r.snippet()) }

func (r Response) snippet() string {
	s := strings.TrimSpace(string(r.Body))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

// Do executa uma requisição com o cliente dado e lê o corpo. Sem prazo no
// contexto, aplica defaultCallTimeout. body nil significa sem corpo.
func Do(ctx context.Context, hc *http.Client, method, url string, header map[string]string, body []byte) (Response, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultCallTimeout)
		defer cancel()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return Response{}, err
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return Response{}, fmt.Errorf("read response body: %w", err)
	}
	return Response{Status: resp.StatusCode, Header: resp.Header, Body: b}, nil
}

// NewIdempotencyKey gera um valor aleatório para o cabeçalho Idempotency-Key.
func NewIdempotencyKey() string { return randomHex(16) }

// RandomSuffix devolve n bytes aleatórios em hexadecimal (2n caracteres), para
// nomes únicos de chaves e pagadores nos testes.
func RandomSuffix(n int) string { return randomHex(n) }

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand não falha em plataformas suportadas
	}
	return hex.EncodeToString(b)
}
