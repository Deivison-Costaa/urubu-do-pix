package contracts

import "time"

// Cabeçalhos HTTP compartilhados.
const (
	// HeaderUser é injetado pelo gateway a partir do JWT (claim preferred_username).
	// Os PSPs só confiam nele quando a chamada vem do gateway (mTLS, CN=gateway).
	HeaderUser = "X-User"
	// HeaderUserISPB é injetado pelo gateway a partir da claim "ispb" do JWT.
	HeaderUserISPB = "X-User-Ispb"
	// HeaderIdempotencyKey é obrigatório em POST /v1/payments.
	HeaderIdempotencyKey = "Idempotency-Key"
	// HeaderPayerID identifica o pagador numa consulta ao DICT (limite anti-varredura).
	HeaderPayerID = "X-Payer-Id"
	// HeaderRequestID correlaciona logs de uma mesma requisição.
	HeaderRequestID = "X-Request-Id"
)

// ErrorBody é o corpo de toda resposta de erro HTTP.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail descreve o erro. Code é estável (ex.: INSUFFICIENT_FUNDS, RATE_LIMITED).
type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Códigos de erro HTTP que não são RejectReason.
const (
	CodeUnauthorized = "UNAUTHORIZED"
	CodeForbidden    = "FORBIDDEN"
	CodeNotFound     = "NOT_FOUND"
	CodeConflict     = "CONFLICT"
	CodeRateLimited  = "RATE_LIMITED"
	CodeUnavailable  = "UNAVAILABLE"
	CodeInternal     = "INTERNAL"
)

// ---------------------------------------------------------------- DICT

// KeyType é o tipo de uma chave Pix.
type KeyType string

const (
	KeyEmail KeyType = "EMAIL"
	KeyPhone KeyType = "PHONE"
	KeyCPF   KeyType = "CPF"
	KeyEVP   KeyType = "EVP" // chave aleatória
)

// RegisterKeyRequest é o corpo de PUT /v1/keys/{key} no DICT.
type RegisterKeyRequest struct {
	KeyType   KeyType `json:"key_type"`
	ISPB      string  `json:"ispb"`
	Account   string  `json:"account"`
	OwnerID   string  `json:"owner_id"`
	OwnerName string  `json:"owner_name"`
}

// KeyEntry é um vínculo chave -> conta, devolvido por GET /v1/keys/{key}.
type KeyEntry struct {
	Key       string    `json:"key"`
	KeyType   KeyType   `json:"key_type"`
	ISPB      string    `json:"ispb"`
	Account   string    `json:"account"`
	OwnerName string    `json:"owner_name"`
	CreatedAt time.Time `json:"created_at"`
}

// ---------------------------------------------------------------- Antifraude

// FraudDecision é a decisão do antifraude.
type FraudDecision string

const (
	FraudApprove FraudDecision = "APPROVE"
	FraudReject  FraudDecision = "REJECT"
)

// ScoreRequest é o corpo de POST /v1/score. A consulta é idempotente: a mesma
// requisição produz a mesma resposta, por isso pode ser repetida (hedging).
type ScoreRequest struct {
	EndToEndID   string `json:"end_to_end_id"`
	PayerISPB    string `json:"payer_ispb"`
	PayerAccount string `json:"payer_account"`
	PayerID      string `json:"payer_id"`
	PayeeISPB    string `json:"payee_ispb"`
	PayeeAccount string `json:"payee_account"`
	AmountCents  int64  `json:"amount_cents"`
}

// ScoreResponse é a resposta do antifraude.
type ScoreResponse struct {
	EndToEndID   string        `json:"end_to_end_id"`
	Score        int           `json:"score"` // 0 (seguro) a 100 (fraude certa)
	Decision     FraudDecision `json:"decision"`
	Reasons      []string      `json:"reasons,omitempty"`
	ModelVersion string        `json:"model_version"`
}

// ---------------------------------------------------------------- PSP (API pública)

// PaymentRequest é o corpo de POST /v1/payments. O pagador é o dono da conta
// identificado pelo cabeçalho X-User.
type PaymentRequest struct {
	PixKey      string `json:"pix_key"`
	AmountCents int64  `json:"amount_cents"`
	Description string `json:"description,omitempty"`
}

// PaymentView é a representação de um pagamento de saída.
type PaymentView struct {
	EndToEndID    string        `json:"end_to_end_id"`
	Status        PaymentStatus `json:"status"`
	Reason        RejectReason  `json:"reason,omitempty"`
	Internal      bool          `json:"internal"` // pagador e recebedor no mesmo PSP (não passa pelo SPI)
	PayerISPB     string        `json:"payer_ispb"`
	PayerAccount  string        `json:"payer_account"`
	PayeeISPB     string        `json:"payee_ispb"`
	PayeeAccount  string        `json:"payee_account"`
	PayeeName     string        `json:"payee_name"`
	PixKey        string        `json:"pix_key"`
	AmountCents   int64         `json:"amount_cents"`
	Description   string        `json:"description,omitempty"`
	FraudScore    *int          `json:"fraud_score,omitempty"`
	FraudFallback bool          `json:"fraud_fallback"` // aprovado sem antifraude (circuito aberto)
	CreatedAt     time.Time     `json:"created_at"`
	UpdatedAt     time.Time     `json:"updated_at"`
	CompletedAt   *time.Time    `json:"completed_at,omitempty"`
}

// AccountView é a conta do usuário autenticado (GET /v1/me).
type AccountView struct {
	ISPB         string   `json:"ispb"`
	AccountID    string   `json:"account_id"`
	OwnerID      string   `json:"owner_id"`
	OwnerName    string   `json:"owner_name"`
	BalanceCents int64    `json:"balance_cents"`
	PixKeys      []string `json:"pix_keys"`
}

// StatementEntry é um lançamento do extrato (GET /v1/statement).
type StatementEntry struct {
	EndToEndID string    `json:"end_to_end_id,omitempty"`
	DeltaCents int64     `json:"delta_cents"`
	Kind       string    `json:"kind"` // SEED, DEBIT, CREDIT, REFUND
	CreatedAt  time.Time `json:"created_at"`
}

// ---------------------------------------------------------------- Auditoria

// StatusTotals agrega quantidade e soma de valores de um estado.
type StatusTotals struct {
	Count       int64 `json:"count"`
	AmountCents int64 `json:"amount_cents"`
}

// PSPSnapshot é a fotografia contábil de um PSP (GET /internal/v1/audit/snapshot).
type PSPSnapshot struct {
	ISPB                 string                         `json:"ispb"`
	TakenAt              time.Time                      `json:"taken_at"`
	AccountsCount        int64                          `json:"accounts_count"`
	CustomerBalanceCents int64                          `json:"customer_balance_cents"` // Σ saldos dos clientes
	LedgerBalanceCents   int64                          `json:"ledger_balance_cents"`   // Σ lançamentos (deve igualar o anterior)
	Outbound             map[PaymentStatus]StatusTotals `json:"outbound"`               // inclui transferências internas
	Inbound              map[InboundStatus]StatusTotals `json:"inbound"`
	OutboxPending        int64                          `json:"outbox_pending"`
}

// Direções de AuditPayment.
const (
	DirectionOut      = "OUT"      // pagamento de saída via SPI
	DirectionInternal = "INTERNAL" // pagamento de saída dentro do mesmo PSP
	DirectionIn       = "IN"       // pagamento de entrada via SPI
)

// AuditPayment é um pagamento visto por um PSP, para conciliação com o SPI.
type AuditPayment struct {
	EndToEndID       string `json:"end_to_end_id"`
	Direction        string `json:"direction"`
	Status           string `json:"status"` // PaymentStatus (OUT/INTERNAL) ou InboundStatus (IN)
	AmountCents      int64  `json:"amount_cents"`
	CounterpartyISPB string `json:"counterparty_ispb"`
}

// AuditPage é uma página de GET /internal/v1/audit/payments?direction=out|in&after=<e2e>&limit=<n>.
// Os itens vêm ordenados por EndToEndID; Next é o cursor da próxima página ("" no fim).
type AuditPage struct {
	Items []AuditPayment `json:"items"`
	Next  string         `json:"next"`
}

// SPISnapshot é a fotografia contábil do SPI (GET /internal/v1/audit/snapshot).
type SPISnapshot struct {
	TakenAt              time.Time                       `json:"taken_at"`
	InitialTotalCents    int64                           `json:"initial_total_cents"` // total criado no bootstrap
	Reserves             map[string]int64                `json:"reserves"`            // ISPB -> saldo da reserva
	HeldCents            int64                           `json:"held_cents"`          // Σ bloqueios em AWAITING_ACCEPT
	Transfers            map[TransferStatus]StatusTotals `json:"transfers"`
	DuplicateSettlements int64                           `json:"duplicate_settlements"` // e2e liquidados mais de uma vez (deve ser 0)
	OutboxPending        int64                           `json:"outbox_pending"`
}

// AuditTransfer é uma transferência vista pelo SPI.
type AuditTransfer struct {
	EndToEndID  string         `json:"end_to_end_id"`
	PayerISPB   string         `json:"payer_ispb"`
	PayeeISPB   string         `json:"payee_ispb"`
	AmountCents int64          `json:"amount_cents"`
	Status      TransferStatus `json:"status"`
	Reason      RejectReason   `json:"reason,omitempty"`
}

// TransferPage é uma página de GET /internal/v1/audit/transfers?after=<e2e>&limit=<n>.
type TransferPage struct {
	Items []AuditTransfer `json:"items"`
	Next  string          `json:"next"`
}

// InvariantResult é o resultado de uma verificação do auditor.
type InvariantResult struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// AuditReport é o relatório do auditor (GET /v1/report?wait=60s).
type AuditReport struct {
	TakenAt    time.Time         `json:"taken_at"`
	Quiescent  bool              `json:"quiescent"` // nenhum pagamento em estado intermediário e outboxes vazias
	OK         bool              `json:"ok"`
	Invariants []InvariantResult `json:"invariants"`
	SPI        SPISnapshot       `json:"spi"`
	PSPs       []PSPSnapshot     `json:"psps"`
}
