package psp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Limites de validação da entrada.
const (
	maxIdempotencyKeyLen = 255
	maxPixKeyLen         = 256
	// writeTimeout é o prazo da gravação do pagamento (a parte que mexe em
	// dinheiro). Ela roda desvinculada do cancelamento da requisição: ver
	// CreatePayment.
	writeTimeout = 10 * time.Second
)

// Service implementa o fluxo de POST /v1/payments. Ele orquestra as
// dependências externas (DICT, antifraude) e delega TODA a escrita de dinheiro
// ao Store, que a faz em transações.
type Service struct {
	cfg     Config
	store   Store
	dict    KeyResolver
	fraud   FraudScorer
	metrics *Metrics
	now     func() time.Time
}

// NewService cria o serviço de pagamentos.
func NewService(cfg Config, store Store, dict KeyResolver, fraud FraudScorer, metrics *Metrics) *Service {
	return &Service{cfg: cfg, store: store, dict: dict, fraud: fraud, metrics: metrics, now: time.Now}
}

// Outcome é o resultado de CreatePayment.
type Outcome struct {
	Payment Payment
	// Status é o código HTTP: 202 pagamento novo, 200 repetição da mesma
	// Idempotency-Key, 422 recusado.
	Status int
}

// CreatePayment executa o fluxo do pagamento (seção 6.1 dos contratos):
//
//	valida -> conta do pagador -> idempotência -> DICT -> antifraude
//	       -> transação de débito (ou transferência interna)
//
// Erros que o cliente deve ver como 4xx/503 voltam como *APIError.
func (s *Service) CreatePayment(ctx context.Context, user, idempotencyKey string, req contracts.PaymentRequest) (Outcome, error) {
	// 1. Validação.
	req.PixKey = strings.TrimSpace(req.PixKey)
	if err := validatePayment(idempotencyKey, req); err != nil {
		return Outcome{}, err
	}

	// 2. Conta do pagador.
	payer, err := s.store.AccountByOwner(ctx, user)
	if errors.Is(err, ErrNotFound) {
		return Outcome{}, &APIError{Status: http.StatusNotFound, Code: contracts.CodeNotFound, Message: "no account for this user"}
	}
	if err != nil {
		return Outcome{}, err
	}

	// 3. Idempotência (caminho rápido). Repetição devolve o pagamento que já
	// existe, sem falar com o DICT ou o antifraude e sem debitar de novo.
	existing, err := s.store.FindPayment(ctx, payer.ID, idempotencyKey)
	if err == nil {
		return Outcome{Payment: existing, Status: http.StatusOK}, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Outcome{}, err
	}

	now := s.now().UTC()
	pay := Payment{
		// O EndToEndID nasce agora porque o antifraude o exige na consulta. Se
		// outra requisição ganhar a corrida da idempotência, este id é jogado fora.
		EndToEndID:     contracts.NewEndToEndID(s.cfg.ISPB, now),
		IdempotencyKey: idempotencyKey,
		PayerAccount:   payer.ID,
		PixKey:         req.PixKey,
		AmountCents:    req.AmountCents,
		Description:    req.Description,
		Status:         contracts.PaymentPending,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	// 4. DICT: chave -> ISPB/conta do recebedor.
	entry, err := s.dict.Resolve(ctx, req.PixKey, payer.OwnerID)
	var rateLimited *RateLimitedError
	switch {
	case errors.Is(err, ErrKeyNotFound):
		return s.reject(ctx, pay, contracts.ReasonKeyNotFound)
	case errors.As(err, &rateLimited):
		// Não gravamos: o pagador ainda pode tentar de novo depois do Retry-After.
		return Outcome{}, &APIError{
			Status: http.StatusTooManyRequests, Code: contracts.CodeRateLimited,
			Message: "too many key lookups, try again later", RetryAfter: rateLimited.RetryAfter,
		}
	case err != nil:
		if ctx.Err() != nil {
			return Outcome{}, ctx.Err()
		}
		platform.LoggerFrom(ctx).ErrorContext(ctx, "dict lookup failed", "error", err.Error())
		return Outcome{}, unavailable("pix key directory is unavailable")
	}
	if entry.ISPB == "" || entry.Account == "" {
		platform.LoggerFrom(ctx).ErrorContext(ctx, "dict returned an incomplete entry", "key_type", entry.KeyType)
		return Outcome{}, unavailable("pix key directory returned an invalid entry")
	}
	pay.PayeeISPB = entry.ISPB
	pay.PayeeAccount = entry.Account
	pay.PayeeName = entry.OwnerName
	pay.Internal = entry.ISPB == s.cfg.ISPB

	// Pagar a si mesmo não faz sentido (e a transferência interna travaria a
	// mesma conta duas vezes).
	if pay.Internal && entry.Account == payer.ID {
		return s.reject(ctx, pay, contracts.ReasonInvalidRequest)
	}

	// 5. Antifraude (vale também para transferência interna: o risco existe).
	verdict, err := s.checkFraud(ctx, pay, payer)
	if err != nil {
		return Outcome{}, err
	}
	pay.FraudScore = verdict.score
	pay.FraudFallback = verdict.fallback
	if verdict.reason != "" {
		return s.reject(ctx, pay, verdict.reason)
	}

	// 6. Transação de débito. A partir daqui o pagamento já foi aprovado: se o
	// cliente desistir (cancelar a requisição) no meio, interromper a gravação
	// só deixaria a dúvida "debitou ou não?". A transação é atômica de qualquer
	// jeito, mas é melhor terminar o trabalho; o prazo próprio evita travar.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	var res CreateResult
	if pay.Internal {
		res, err = s.store.CreateInternal(wctx, pay, payer)
	} else {
		res, err = s.store.CreateExternal(wctx, pay, payer)
	}
	if err != nil {
		return Outcome{}, err
	}
	return s.outcome(res), nil
}

// reject grava um pagamento REJECTED (nada é debitado) e monta o resultado.
func (s *Service) reject(ctx context.Context, pay Payment, reason contracts.RejectReason) (Outcome, error) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	res, err := s.store.RecordRejected(wctx, pay.rejected(reason))
	if err != nil {
		return Outcome{}, err
	}
	return s.outcome(res), nil
}

// outcome traduz o resultado da gravação em código HTTP e conta a métrica.
// Repetição de Idempotency-Key (Created=false) responde 200 e NÃO conta de
// novo: o pagamento já foi contado quando nasceu.
func (s *Service) outcome(res CreateResult) Outcome {
	if !res.Created {
		return Outcome{Payment: res.Payment, Status: http.StatusOK}
	}
	s.metrics.CountPayment(res.Payment.Status, res.Payment.Reason)
	status := http.StatusAccepted
	if res.Payment.Status == contracts.PaymentRejected {
		status = http.StatusUnprocessableEntity
	}
	return Outcome{Payment: res.Payment, Status: status}
}

// fraudVerdict é a decisão sobre o risco do pagamento.
type fraudVerdict struct {
	score    *int
	fallback bool                   // aprovado SEM antifraude (circuito aberto ou erro)
	reason   contracts.RejectReason // vazio = aprovado
}

// checkFraud consulta o antifraude e decide. O erro devolvido só existe quando
// o cliente desistiu da requisição; falhas do antifraude viram fallback.
//
// Fallback: com o antifraude fora (erro, timeout, circuito aberto), bloquear
// todo pagamento seria pior que arriscar os pequenos. Por isso valores até
// FRAUD_FALLBACK_LIMIT_CENTS passam, marcados com fraud_fallback=true para
// revisão posterior, e os maiores são recusados.
func (s *Service) checkFraud(ctx context.Context, pay Payment, payer Account) (fraudVerdict, error) {
	resp, err := s.fraud.Score(ctx, contracts.ScoreRequest{
		EndToEndID:   pay.EndToEndID,
		PayerISPB:    s.cfg.ISPB,
		PayerAccount: payer.ID,
		PayerID:      payer.OwnerID,
		PayeeISPB:    pay.PayeeISPB,
		PayeeAccount: pay.PayeeAccount,
		AmountCents:  pay.AmountCents,
	})
	if err == nil {
		score := resp.Score
		switch resp.Decision {
		case contracts.FraudApprove:
			return fraudVerdict{score: &score}, nil
		case contracts.FraudReject:
			return fraudVerdict{score: &score, reason: contracts.ReasonFraudSuspected}, nil
		default:
			err = fmt.Errorf("unexpected antifraude decision %q", resp.Decision)
		}
	}
	if ctx.Err() != nil {
		return fraudVerdict{}, ctx.Err() // ninguém está esperando a resposta
	}

	logger := platform.LoggerFrom(ctx)
	if pay.AmountCents <= s.cfg.FraudFallbackLimitCents {
		s.metrics.AntifraudeCalls.WithLabelValues(ResultFallbackApproved).Inc()
		logger.WarnContext(ctx, "antifraude unavailable, approving by fallback",
			"end_to_end_id", pay.EndToEndID, "amount_cents", pay.AmountCents, "error", err.Error())
		return fraudVerdict{fallback: true}, nil
	}
	s.metrics.AntifraudeCalls.WithLabelValues(ResultFallbackRejected).Inc()
	logger.WarnContext(ctx, "antifraude unavailable, rejecting amount above fallback limit",
		"end_to_end_id", pay.EndToEndID, "amount_cents", pay.AmountCents, "error", err.Error())
	return fraudVerdict{reason: contracts.ReasonFraudUnavailable}, nil
}

// validatePayment confere os campos do pedido (400 INVALID_REQUEST).
func validatePayment(idempotencyKey string, req contracts.PaymentRequest) error {
	switch {
	case idempotencyKey == "":
		return badRequest("Idempotency-Key header is required")
	case len(idempotencyKey) > maxIdempotencyKeyLen:
		return badRequest(fmt.Sprintf("Idempotency-Key is longer than %d characters", maxIdempotencyKeyLen))
	case req.AmountCents <= 0:
		return badRequest("amount_cents must be positive")
	case req.PixKey == "":
		return badRequest("pix_key is required")
	case len(req.PixKey) > maxPixKeyLen:
		return badRequest(fmt.Sprintf("pix_key is longer than %d characters", maxPixKeyLen))
	}
	return nil
}

func unavailable(msg string) *APIError {
	return &APIError{Status: http.StatusServiceUnavailable, Code: contracts.CodeUnavailable, Message: msg}
}
