package contracts

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// MessageType identifica o tipo do payload de um Envelope.
type MessageType string

const (
	MsgPaymentOrder     MessageType = "PaymentOrder"     // PSP pagador -> SPI (TopicOrders)
	MsgCreditRequest    MessageType = "CreditRequest"    // SPI -> PSP recebedor (PSPTopic)
	MsgCreditResponse   MessageType = "CreditResponse"   // PSP recebedor -> SPI (TopicResponses)
	MsgSettlementNotice MessageType = "SettlementNotice" // SPI -> PSP pagador e recebedor (PSPTopic)
)

// Cabeçalhos dos registros Kafka. O contexto de trace (traceparent) também
// viaja nos cabeçalhos, injetado pelo propagador do OpenTelemetry.
const (
	KafkaHeaderType      = "type"
	KafkaHeaderMessageID = "message_id"
	KafkaHeaderError     = "dlq_error" // motivo do envio para a DLQ
	KafkaHeaderAttempts  = "dlq_attempts"
)

// Envelope é o formato JSON de toda mensagem nos tópicos.
type Envelope struct {
	MessageID  string          `json:"message_id"` // UUID único; chave de deduplicação na inbox
	Type       MessageType     `json:"type"`
	EndToEndID string          `json:"end_to_end_id"` // também é a chave do registro Kafka
	Source     string          `json:"source"`        // serviço emissor (psp-a, spi...)
	OccurredAt time.Time       `json:"occurred_at"`
	Payload    json.RawMessage `json:"payload"`
}

// NewEnvelope cria um envelope com MessageID novo e o payload serializado.
func NewEnvelope(t MessageType, endToEndID, source string, payload any) (Envelope, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return Envelope{}, fmt.Errorf("marshal payload %s: %w", t, err)
	}
	return Envelope{
		MessageID:  uuid.NewString(),
		Type:       t,
		EndToEndID: endToEndID,
		Source:     source,
		OccurredAt: time.Now().UTC(),
		Payload:    raw,
	}, nil
}

// Marshal serializa o envelope.
func (e Envelope) Marshal() ([]byte, error) { return json.Marshal(e) }

// Decode desserializa o payload em v.
func (e Envelope) Decode(v any) error {
	if err := json.Unmarshal(e.Payload, v); err != nil {
		return fmt.Errorf("decode payload %s: %w", e.Type, err)
	}
	return nil
}

// ErrInvalidEnvelope indica uma mensagem que nunca será processável (vai direto para a DLQ).
var ErrInvalidEnvelope = errors.New("invalid envelope")

// UnmarshalEnvelope desserializa e valida os campos obrigatórios.
func UnmarshalEnvelope(b []byte) (Envelope, error) {
	var e Envelope
	if err := json.Unmarshal(b, &e); err != nil {
		return Envelope{}, fmt.Errorf("%w: %w", ErrInvalidEnvelope, err)
	}
	if e.MessageID == "" || e.Type == "" || e.EndToEndID == "" || len(e.Payload) == 0 {
		return Envelope{}, fmt.Errorf("%w: missing required fields", ErrInvalidEnvelope)
	}
	return e, nil
}

// PaymentOrder é a ordem de pagamento que o PSP pagador envia ao SPI depois de
// debitar o cliente.
type PaymentOrder struct {
	EndToEndID   string    `json:"end_to_end_id"`
	PayerISPB    string    `json:"payer_ispb"`
	PayerAccount string    `json:"payer_account"`
	PayerName    string    `json:"payer_name"`
	PayeeISPB    string    `json:"payee_ispb"`
	PayeeAccount string    `json:"payee_account"`
	PixKey       string    `json:"pix_key"`
	AmountCents  int64     `json:"amount_cents"`
	Description  string    `json:"description,omitempty"`
	CreatedAt    time.Time `json:"created_at"` // instante do débito no PSP pagador: início da latência fim a fim
}

// CreditRequest pergunta ao PSP recebedor se ele aceita o crédito. O valor já
// está bloqueado na reserva do pagador; o recebedor NÃO credita nesta etapa.
type CreditRequest struct {
	EndToEndID     string    `json:"end_to_end_id"`
	PayerISPB      string    `json:"payer_ispb"`
	PayerAccount   string    `json:"payer_account"`
	PayerName      string    `json:"payer_name"`
	PayeeISPB      string    `json:"payee_ispb"`
	PayeeAccount   string    `json:"payee_account"`
	AmountCents    int64     `json:"amount_cents"`
	OrderCreatedAt time.Time `json:"order_created_at"`
	Deadline       time.Time `json:"deadline"` // depois disso o SPI rejeita por TIMEOUT
}

// CreditResponse é a resposta do PSP recebedor ao CreditRequest.
type CreditResponse struct {
	EndToEndID string       `json:"end_to_end_id"`
	PayeeISPB  string       `json:"payee_ispb"`
	Accepted   bool         `json:"accepted"`
	Reason     RejectReason `json:"reason,omitempty"`
}

// SettlementNotice comunica o resultado final de uma transferência ao PSP
// pagador (Role=PAYER) e ao recebedor (Role=PAYEE). Pode chegar repetido.
type SettlementNotice struct {
	EndToEndID     string         `json:"end_to_end_id"`
	Role           Role           `json:"role"`
	Status         TransferStatus `json:"status"` // SETTLED ou REJECTED
	Reason         RejectReason   `json:"reason,omitempty"`
	PayerISPB      string         `json:"payer_ispb"`
	PayerAccount   string         `json:"payer_account"`
	PayeeISPB      string         `json:"payee_ispb"`
	PayeeAccount   string         `json:"payee_account"`
	AmountCents    int64          `json:"amount_cents"`
	OrderCreatedAt time.Time      `json:"order_created_at"`
	SettledAt      *time.Time     `json:"settled_at,omitempty"`
}
