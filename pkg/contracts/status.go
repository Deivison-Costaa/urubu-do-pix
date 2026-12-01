package contracts

// PaymentStatus é o estado de um pagamento de saída no PSP pagador.
type PaymentStatus string

const (
	// PaymentPending: cliente debitado e ordem enviada ao SPI (ou ainda na outbox), sem resultado final.
	PaymentPending PaymentStatus = "PENDING"
	// PaymentCompleted: liquidado pelo SPI (ou transferência interna concluída).
	PaymentCompleted PaymentStatus = "COMPLETED"
	// PaymentRefunded: o SPI rejeitou depois do débito e o valor voltou ao cliente (devolução).
	PaymentRefunded PaymentStatus = "REFUNDED"
	// PaymentRejected: recusado antes do débito (saldo, antifraude, chave); nenhum dinheiro se moveu.
	PaymentRejected PaymentStatus = "REJECTED"
)

// Final informa se o estado é terminal.
func (s PaymentStatus) Final() bool { return s != PaymentPending }

// InboundStatus é o estado de um pagamento de entrada no PSP recebedor.
type InboundStatus string

const (
	// InboundAccepted: o recebedor aceitou o crédito e aguarda a liquidação; ainda não creditou.
	InboundAccepted InboundStatus = "ACCEPTED"
	// InboundRejected: recusado pelo recebedor ou rejeitado pelo SPI (ex.: prazo esgotado).
	InboundRejected InboundStatus = "REJECTED"
	// InboundCompleted: liquidado pelo SPI e creditado ao cliente.
	InboundCompleted InboundStatus = "COMPLETED"
)

// Final informa se o estado é terminal.
func (s InboundStatus) Final() bool { return s != InboundAccepted }

// TransferStatus é o estado de uma transferência no SPI.
type TransferStatus string

const (
	// TransferAwaitingAccept: valor bloqueado (hold) na reserva do pagador, aguardando o recebedor.
	TransferAwaitingAccept TransferStatus = "AWAITING_ACCEPT"
	// TransferSettled: valor movido da reserva do pagador para a do recebedor.
	TransferSettled TransferStatus = "SETTLED"
	// TransferRejected: transferência recusada; bloqueio (se houve) devolvido à reserva do pagador.
	TransferRejected TransferStatus = "REJECTED"
)

// Final informa se o estado é terminal.
func (s TransferStatus) Final() bool { return s != TransferAwaitingAccept }

// RejectReason explica por que um pagamento não foi concluído.
type RejectReason string

const (
	ReasonInvalidRequest      RejectReason = "INVALID_REQUEST"         // PSP: dados inválidos
	ReasonInsufficientFunds   RejectReason = "INSUFFICIENT_FUNDS"      // PSP: saldo do cliente
	ReasonFraudSuspected      RejectReason = "FRAUD_SUSPECTED"         // PSP: antifraude recusou
	ReasonFraudUnavailable    RejectReason = "FRAUD_CHECK_UNAVAILABLE" // PSP: antifraude fora e valor acima do limite
	ReasonKeyNotFound         RejectReason = "KEY_NOT_FOUND"           // PSP: chave inexistente no DICT
	ReasonInsufficientReserve RejectReason = "INSUFFICIENT_RESERVE"    // SPI: reserva do PSP pagador
	ReasonUnknownParticipant  RejectReason = "UNKNOWN_PARTICIPANT"     // SPI: ISPB desconhecido
	ReasonInvalidOrder        RejectReason = "INVALID_ORDER"           // SPI: ordem malformada
	ReasonAccountNotFound     RejectReason = "ACCOUNT_NOT_FOUND"       // recebedor: conta inexistente
	ReasonTimeout             RejectReason = "TIMEOUT"                 // SPI: recebedor não respondeu no prazo
)

// Role indica o papel do PSP destinatário de um SettlementNotice.
type Role string

const (
	RolePayer Role = "PAYER"
	RolePayee Role = "PAYEE"
)
