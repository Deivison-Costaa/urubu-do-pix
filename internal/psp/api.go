package psp

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Limites do extrato.
const (
	defaultStatementLimit = 50
	maxStatementLimit     = 200
)

// RequirePeers é o tipo do middleware de autorização por CN do certificado
// mTLS: em produção, app.RequirePeers.
type RequirePeers func(allowed ...string) func(http.Handler) http.Handler

// API é a API HTTP do PSP: a pública (clientes, via gateway) e a interna (auditor).
type API struct {
	cfg     Config
	service *Service
	store   Store
	audit   *Audit
}

// NewHandler monta todas as rotas do PSP. requirePeers restringe quem pode
// chamar cada grupo de rotas; nil não restringe (testes).
func NewHandler(cfg Config, service *Service, store Store, audit *Audit, requirePeers RequirePeers) http.Handler {
	if requirePeers == nil {
		requirePeers = func(...string) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler { return next }
		}
	}
	a := &API{cfg: cfg, service: service, store: store, audit: audit}

	// O gateway autentica o usuário (JWT) e repassa o nome no cabeçalho X-User;
	// por isso só ele (e o tester) pode chamar a API pública.
	public := requirePeers("gateway", "tester")
	// O auditor lê os números do PSP para conferir as invariantes.
	internal := requirePeers("auditor", "tester")

	mux := http.NewServeMux()
	mux.Handle("GET /v1/me", public(http.HandlerFunc(a.me)))
	mux.Handle("GET /v1/statement", public(http.HandlerFunc(a.statement)))
	mux.Handle("GET /v1/payments/{e2e}", public(http.HandlerFunc(a.getPayment)))
	mux.Handle("POST /v1/payments", public(http.HandlerFunc(a.createPayment)))
	mux.Handle("GET /internal/v1/audit/snapshot", internal(http.HandlerFunc(a.snapshot)))
	mux.Handle("GET /internal/v1/audit/payments", internal(http.HandlerFunc(a.auditPayments)))
	return mux
}

// user devolve o usuário autenticado (cabeçalho X-User). Sem ele, responde 401.
func (a *API) user(w http.ResponseWriter, r *http.Request) (string, bool) {
	user := strings.TrimSpace(r.Header.Get(contracts.HeaderUser))
	if user == "" {
		platform.WriteError(w, http.StatusUnauthorized, contracts.CodeUnauthorized, "missing X-User header")
		return "", false
	}
	return user, true
}

// fail traduz um erro do serviço ou do banco em resposta HTTP.
func (a *API) fail(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *APIError
	switch {
	case errors.As(err, &apiErr):
		if apiErr.RetryAfter != "" {
			w.Header().Set("Retry-After", apiErr.RetryAfter)
		}
		platform.WriteError(w, apiErr.Status, apiErr.Code, apiErr.Message)
	case errors.Is(err, ErrNotFound):
		platform.WriteError(w, http.StatusNotFound, contracts.CodeNotFound, "not found")
	case errors.Is(err, context.Canceled):
		// O cliente foi embora; ninguém lerá a resposta, mas o status fica nas métricas.
		platform.WriteError(w, http.StatusServiceUnavailable, contracts.CodeUnavailable, "request cancelled")
	default:
		platform.LoggerFrom(r.Context()).ErrorContext(r.Context(), "request failed",
			"method", r.Method, "path", r.URL.Path, "error", err.Error())
		platform.WriteError(w, http.StatusInternalServerError, contracts.CodeInternal, "internal error")
	}
}

func (a *API) me(w http.ResponseWriter, r *http.Request) {
	user, ok := a.user(w, r)
	if !ok {
		return
	}
	view, err := a.store.AccountView(r.Context(), user)
	if errors.Is(err, ErrNotFound) {
		platform.WriteError(w, http.StatusNotFound, contracts.CodeNotFound, "no account for this user")
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	platform.WriteJSON(w, http.StatusOK, view)
}

func (a *API) statement(w http.ResponseWriter, r *http.Request) {
	user, ok := a.user(w, r)
	if !ok {
		return
	}
	limit := defaultStatementLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			platform.WriteError(w, http.StatusBadRequest, string(contracts.ReasonInvalidRequest), "limit must be a positive integer")
			return
		}
		limit = min(n, maxStatementLimit)
	}
	account, err := a.store.AccountByOwner(r.Context(), user)
	if errors.Is(err, ErrNotFound) {
		platform.WriteError(w, http.StatusNotFound, contracts.CodeNotFound, "no account for this user")
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	entries, err := a.store.Statement(r.Context(), account.ID, limit)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	platform.WriteJSON(w, http.StatusOK, entries)
}

func (a *API) getPayment(w http.ResponseWriter, r *http.Request) {
	user, ok := a.user(w, r)
	if !ok {
		return
	}
	account, err := a.store.AccountByOwner(r.Context(), user)
	if errors.Is(err, ErrNotFound) {
		platform.WriteError(w, http.StatusNotFound, contracts.CodeNotFound, "no account for this user")
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	// A consulta filtra por conta pagadora: o pagamento de outro usuário é
	// indistinguível de um que não existe (404), para não vazar a existência.
	p, err := a.store.GetPayment(r.Context(), account.ID, r.PathValue("e2e"))
	if errors.Is(err, ErrNotFound) {
		platform.WriteError(w, http.StatusNotFound, contracts.CodeNotFound, "payment not found")
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	platform.WriteJSON(w, http.StatusOK, p.View(a.cfg.ISPB))
}

// rejectedBody é o corpo do 422: o PaymentView do pagamento recusado (que tem o
// EndToEndID, o status e o reason) acrescido do bloco "error" padrão, para
// servir tanto a quem lê o corpo como PaymentView quanto a quem lê como
// contracts.ErrorBody.
type rejectedBody struct {
	contracts.PaymentView
	Error contracts.ErrorDetail `json:"error"`
}

func (a *API) createPayment(w http.ResponseWriter, r *http.Request) {
	user, ok := a.user(w, r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.Header.Get(contracts.HeaderIdempotencyKey))
	if key == "" {
		platform.WriteError(w, http.StatusBadRequest, string(contracts.ReasonInvalidRequest), "Idempotency-Key header is required")
		return
	}
	var req contracts.PaymentRequest
	if err := platform.DecodeJSON(r, &req); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, platform.ErrBodyTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		platform.WriteError(w, status, string(contracts.ReasonInvalidRequest), err.Error())
		return
	}

	out, err := a.service.CreatePayment(r.Context(), user, key, req)
	if err != nil {
		a.fail(w, r, err)
		return
	}

	view := out.Payment.View(a.cfg.ISPB)
	if out.Status == http.StatusUnprocessableEntity {
		platform.WriteJSON(w, out.Status, rejectedBody{
			PaymentView: view,
			Error:       contracts.ErrorDetail{Code: string(out.Payment.Reason), Message: rejectionMessage(out.Payment.Reason)},
		})
		return
	}
	platform.WriteJSON(w, out.Status, view)
}

// rejectionMessage descreve o motivo de uma recusa para quem lê o erro.
func rejectionMessage(reason contracts.RejectReason) string {
	switch reason {
	case contracts.ReasonKeyNotFound:
		return "pix key not found"
	case contracts.ReasonInsufficientFunds:
		return "insufficient funds"
	case contracts.ReasonFraudSuspected:
		return "payment refused by fraud analysis"
	case contracts.ReasonFraudUnavailable:
		return "fraud analysis unavailable and amount above the fallback limit"
	case contracts.ReasonAccountNotFound:
		return "payee account not found"
	case contracts.ReasonInvalidRequest:
		return "invalid payment request"
	default:
		return "payment rejected"
	}
}
