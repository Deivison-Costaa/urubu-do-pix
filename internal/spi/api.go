package spi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Handler devolve as rotas HTTP do SPI (a API de auditoria). peers é o
// middleware que restringe quem pode chamar (app.RequirePeers("auditor",
// "tester")); com TLS desligado ele não faz nada.
//
//	GET /internal/v1/audit/snapshot   contracts.SPISnapshot
//	GET /internal/v1/audit/transfers  contracts.TransferPage (?after=<e2e>&limit=<n>)
func (s *Service) Handler(peers func(http.Handler) http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /internal/v1/audit/snapshot", peers(http.HandlerFunc(s.handleSnapshot)))
	mux.Handle("GET /internal/v1/audit/transfers", peers(http.HandlerFunc(s.handleTransfers)))
	return mux
}

func (s *Service) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	snap, err := s.Snapshot(r.Context())
	switch {
	case errors.Is(err, errNotBootstrapped):
		platform.WriteError(w, http.StatusServiceUnavailable, contracts.CodeUnavailable, err.Error())
	case err != nil:
		platform.LoggerFrom(r.Context()).ErrorContext(r.Context(), "audit snapshot failed", "error", err.Error())
		platform.WriteError(w, http.StatusInternalServerError, contracts.CodeInternal, "internal error")
	default:
		platform.WriteJSON(w, http.StatusOK, snap)
	}
}

func (s *Service) handleTransfers(w http.ResponseWriter, r *http.Request) {
	after := r.URL.Query().Get("after")
	if len(after) > 128 || strings.ContainsRune(after, 0) {
		platform.WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", "invalid after cursor")
		return
	}
	limit, err := parseLimit(r.URL.Query().Get("limit"))
	if err != nil {
		platform.WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	page, err := s.TransfersPage(r.Context(), after, limit)
	if err != nil {
		platform.LoggerFrom(r.Context()).ErrorContext(r.Context(), "audit transfers failed", "error", err.Error())
		platform.WriteError(w, http.StatusInternalServerError, contracts.CodeInternal, "internal error")
		return
	}
	platform.WriteJSON(w, http.StatusOK, page)
}

// parseLimit interpreta o parâmetro limit: ausente vale 1000, acima de 10000 é
// reduzido a 10000, e abaixo de 1 ou não numérico é erro.
func parseLimit(raw string) (int, error) {
	if raw == "" {
		return defaultPageLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, errors.New("limit must be a positive integer")
	}
	return min(n, maxPageLimit), nil
}
