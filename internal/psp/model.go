package psp

import (
	"errors"
	"net/http"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// ErrNotFound indica que a linha procurada não existe.
var ErrNotFound = errors.New("not found")

// APIError é um erro que já sabe como virar resposta HTTP. O serviço devolve
// *APIError para tudo que é culpa do chamador ou de uma dependência (400, 404,
// 429, 503); qualquer outro erro vira 500.
type APIError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter string // valor do cabeçalho Retry-After (429), quando houver
}

func (e *APIError) Error() string { return e.Message }

func badRequest(msg string) *APIError {
	return &APIError{Status: http.StatusBadRequest, Code: string(contracts.ReasonInvalidRequest), Message: msg}
}

// Account é uma conta de cliente.
type Account struct {
	ID           string
	OwnerID      string
	OwnerName    string
	BalanceCents int64
}

// Payment é uma linha da tabela payments: um pagamento de saída.
type Payment struct {
	EndToEndID     string
	IdempotencyKey string
	PayerAccount   string
	PayeeISPB      string
	PayeeAccount   string
	PayeeName      string
	PixKey         string
	AmountCents    int64
	Description    string
	Status         contracts.PaymentStatus
	Reason         contracts.RejectReason
	Internal       bool
	FraudScore     *int
	FraudFallback  bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
	CompletedAt    *time.Time
}

// View converte o pagamento na representação da API. ispb é o do próprio PSP
// (o pagador).
func (p Payment) View(ispb string) contracts.PaymentView {
	v := contracts.PaymentView{
		EndToEndID:    p.EndToEndID,
		Status:        p.Status,
		Reason:        p.Reason,
		Internal:      p.Internal,
		PayerISPB:     ispb,
		PayerAccount:  p.PayerAccount,
		PayeeISPB:     p.PayeeISPB,
		PayeeAccount:  p.PayeeAccount,
		PayeeName:     p.PayeeName,
		PixKey:        p.PixKey,
		AmountCents:   p.AmountCents,
		Description:   p.Description,
		FraudFallback: p.FraudFallback,
		CreatedAt:     p.CreatedAt.UTC(),
		UpdatedAt:     p.UpdatedAt.UTC(),
	}
	if p.FraudScore != nil {
		score := *p.FraudScore
		v.FraudScore = &score
	}
	if p.CompletedAt != nil {
		t := p.CompletedAt.UTC()
		v.CompletedAt = &t
	}
	return v
}

// rejected devolve uma cópia do pagamento recusada pelo motivo dado. Recusa
// acontece antes de qualquer débito: nenhum dinheiro se move. O campo Internal
// é preservado: uma recusa de pagamento entre contas do mesmo PSP continua
// sendo "interna" (e nunca terá transferência no SPI).
func (p Payment) rejected(reason contracts.RejectReason) Payment {
	p.Status = contracts.PaymentRejected
	p.Reason = reason
	p.CompletedAt = nil
	return p
}

// CreateResult é o resultado de gravar um pagamento.
type CreateResult struct {
	Payment Payment
	// Created é false quando já existia um pagamento com a mesma
	// Idempotency-Key: nada foi gravado e Payment é o que já existia.
	Created bool
}
