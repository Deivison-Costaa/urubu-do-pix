package dict

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

const (
	// peerTester é o CN do certificado usado pelos testes e2e/caos; pode agir
	// em nome de qualquer participante.
	peerTester = "tester"
	// testerISPB é o "ISPB" do chamador nos baldes do limitador quando a
	// chamada vem do tester (ou quando o TLS está desligado e não há CN).
	testerISPB = "tester"

	// maxPayerIDLen limita o X-Payer-Id, que vira parte de uma chave no Redis.
	maxPayerIDLen = 128

	// logSampleInterval é o intervalo mínimo entre dois logs de falha do Redis.
	logSampleInterval = 10 * time.Second
)

// Options são as dependências do Server.
type Options struct {
	Config   Config
	Store    Store
	Cache    Cache
	Limiter  Limiter
	Registry prometheus.Registerer // onde registrar as métricas; nil não registra

	// TLSEnabled liga a autorização por CN (PSP só mexe nas chaves do próprio
	// ISPB). Com false (testes) a checagem é pulada e todo chamador age como tester.
	TLSEnabled bool
	// Peer devolve o CN do chamador. Padrão: platform.PeerIdentity. Existe para
	// os testes poderem simular certificados.
	Peer func(*http.Request) string
}

// Server é a API HTTP do DICT.
type Server struct {
	cfg        Config
	store      Store
	cache      Cache
	limiter    Limiter
	metrics    *metrics
	tlsEnabled bool
	peer       func(*http.Request) string

	limiterLog *sampler // amostragem dos logs de falha do limitador
	cacheLog   *sampler // amostragem dos logs de falha do cache
}

// NewServer monta o Server.
func NewServer(o Options) *Server {
	peer := o.Peer
	if peer == nil {
		peer = platform.PeerIdentity
	}
	return &Server{
		cfg:        o.Config,
		store:      o.Store,
		cache:      o.Cache,
		limiter:    o.Limiter,
		metrics:    newMetrics(o.Registry),
		tlsEnabled: o.TLSEnabled,
		peer:       peer,
		limiterLog: newSampler(logSampleInterval),
		cacheLog:   newSampler(logSampleInterval),
	}
}

// Handler devolve as rotas do DICT. peers é o middleware que restringe quem
// pode chamar (app.RequirePeers("psp-*", "tester")); nil não restringe.
func (s *Server) Handler(peers func(http.Handler) http.Handler) http.Handler {
	if peers == nil {
		peers = func(next http.Handler) http.Handler { return next }
	}
	mux := http.NewServeMux()
	mux.Handle("PUT /v1/keys/{key}", peers(http.HandlerFunc(s.putKey)))
	mux.Handle("GET /v1/keys/{key}", peers(http.HandlerFunc(s.getKey)))
	mux.Handle("DELETE /v1/keys/{key}", peers(http.HandlerFunc(s.deleteKey)))
	// O que sobra também responde no formato de erro do contrato (o padrão do
	// ServeMux seria texto puro).
	mux.HandleFunc("/", fallback)
	return mux
}

// fallback responde 405 para método não suportado em /v1/keys/{key} e 404 para
// qualquer outra rota.
func fallback(w http.ResponseWriter, r *http.Request) {
	if key, ok := strings.CutPrefix(r.URL.Path, "/v1/keys/"); ok && key != "" {
		w.Header().Set("Allow", "GET, PUT, DELETE")
		platform.WriteError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	platform.WriteError(w, http.StatusNotFound, contracts.CodeNotFound, "route not found")
}

// ---------------------------------------------------------------- autorização

// caller é quem fez a chamada, já resolvido para um ISPB.
type caller struct {
	ispb string // ISPB do PSP, ou testerISPB
	any  bool   // pode agir em nome de qualquer ISPB (tester, ou TLS desligado)
}

// owns diz se o chamador pode registrar/remover chaves do ispb.
func (c caller) owns(ispb string) bool { return c.any || c.ispb == ispb }

// identify resolve o chamador a partir do CN do certificado. Devolve false para
// um CN que não é o tester nem um participante conhecido (ex.: "psp-z", que
// passa pelo prefixo "psp-*" mas não tem ISPB).
func (s *Server) identify(r *http.Request) (caller, bool) {
	if !s.tlsEnabled {
		return caller{ispb: testerISPB, any: true}, true
	}
	cn := s.peer(r)
	if cn == peerTester {
		return caller{ispb: testerISPB, any: true}, true
	}
	if p, ok := contracts.ParticipantByService(cn); ok {
		return caller{ispb: p.ISPB}, true
	}
	return caller{}, false
}

// ---------------------------------------------------------------- PUT

func (s *Server) putKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, ok := s.identify(r)
	if !ok {
		writeForbidden(w, "caller is not a known participant")
		return
	}
	key := r.PathValue("key")

	var req contracts.RegisterKeyRequest
	if err := platform.DecodeJSON(r, &req); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, platform.ErrBodyTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		writeInvalid(w, status, err.Error())
		return
	}
	if err := validateRegistration(key, req); err != nil {
		writeInvalid(w, http.StatusBadRequest, err.Error())
		return
	}
	if !c.owns(req.ISPB) {
		platform.LoggerFrom(ctx).WarnContext(ctx, "register denied: key belongs to another participant",
			"caller_ispb", c.ispb, "key_ispb", req.ISPB)
		writeForbidden(w, "a participant may only register keys for its own ispb")
		return
	}

	entry, outcome, err := s.store.Register(ctx, key, req)
	if err != nil {
		s.storeFailed(w, r, "register key", err)
		return
	}
	switch outcome {
	case RegisterCreated:
		s.invalidate(ctx, key)
		platform.LoggerFrom(ctx).InfoContext(ctx, "key registered", "key_type", entry.KeyType, "ispb", entry.ISPB)
		platform.WriteJSON(w, http.StatusCreated, entry)
	case RegisterUnchanged:
		s.invalidate(ctx, key) // o nome do titular pode ter mudado
		platform.WriteJSON(w, http.StatusOK, entry)
	default: // RegisterConflict
		platform.LoggerFrom(ctx).InfoContext(ctx, "register rejected: key belongs to another binding",
			"key_type", entry.KeyType, "owner_ispb", entry.ISPB, "requested_ispb", req.ISPB)
		platform.WriteError(w, http.StatusConflict, contracts.CodeConflict, "key is already registered to another account")
	}
}

// ---------------------------------------------------------------- DELETE

func (s *Server) deleteKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, ok := s.identify(r)
	if !ok {
		writeForbidden(w, "caller is not a known participant")
		return
	}
	key := r.PathValue("key")

	owner := c.ispb
	if c.any {
		owner = "" // tester remove a chave de qualquer participante
	}
	outcome, err := s.store.Delete(ctx, key, owner)
	if err != nil {
		s.storeFailed(w, r, "delete key", err)
		return
	}
	// Também invalida quando a chave não existia: se sobrou uma entrada órfã
	// no cache, ela deixa de responder por uma chave que não existe mais.
	if outcome != DeleteNotOwner {
		s.invalidate(ctx, key)
	}
	switch outcome {
	case DeleteDone:
		w.WriteHeader(http.StatusNoContent)
	case DeleteNotOwner:
		writeForbidden(w, "a participant may only delete its own keys")
	default: // DeleteNotFound
		platform.WriteError(w, http.StatusNotFound, contracts.CodeNotFound, "key not found")
	}
}

// ---------------------------------------------------------------- GET

// getKey resolve uma chave. A ordem importa:
//
//  1. limite de taxa (pagador e PSP): quem esgotou as fichas não gasta cache nem banco;
//  2. cache no Redis;
//  3. banco, repovoando o cache;
//  4. 404: além de responder, o pagador é penalizado (anti-varredura).
func (s *Server) getKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, ok := s.identify(r)
	if !ok {
		writeForbidden(w, "caller is not a known participant")
		return
	}
	payer := strings.TrimSpace(r.Header.Get(contracts.HeaderPayerID))
	if payer == "" {
		writeInvalid(w, http.StatusBadRequest, "missing "+contracts.HeaderPayerID+" header")
		return
	}
	if len(payer) > maxPayerIDLen {
		writeInvalid(w, http.StatusBadRequest, contracts.HeaderPayerID+" header is too long")
		return
	}
	key := r.PathValue("key")

	if retryAfter, limited := s.rateLimited(ctx, c.ispb, payer); limited {
		s.metrics.lookups.WithLabelValues(resultRateLimited).Inc()
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(retryAfter)))
		platform.WriteError(w, http.StatusTooManyRequests, contracts.CodeRateLimited, "too many lookups, retry later")
		return
	}

	entry, result, err := s.lookup(ctx, key)
	if err != nil {
		s.storeFailed(w, r, "get key", err)
		return
	}
	s.metrics.lookups.WithLabelValues(result).Inc()
	if result == resultNotFound {
		s.penalize(ctx, c.ispb, payer)
		platform.WriteError(w, http.StatusNotFound, contracts.CodeNotFound, "key not found")
		return
	}
	platform.WriteJSON(w, http.StatusOK, entry)
}

func payerBucket(ispb, payer string) string { return "payer:" + ispb + ":" + payer }
func pspBucket(ispb string) string          { return "psp:" + ispb }

// rateLimited cobra uma ficha do pagador e outra do PSP. Devolve true e o
// tempo de espera se algum dos baldes está sem fichas.
//
// O pagador vem primeiro de propósito: um pagador já bloqueado não deve seguir
// consumindo fichas do PSP com requisições que serão negadas de qualquer jeito,
// senão um único varredor esgotaria o balde do PSP e derrubaria os outros
// pagadores dele.
//
// Falha do Redis é fail-open: a consulta passa (a segurança do anti-varredura
// cede à disponibilidade) e a falha vira métrica e log amostrado.
func (s *Server) rateLimited(ctx context.Context, ispb, payer string) (time.Duration, bool) {
	res, err := s.limiter.Take(ctx, payerBucket(ispb, payer), 1, s.cfg.PayerBurst, s.cfg.PayerRate)
	if err != nil {
		s.limiterFailed(ctx, "take payer", err)
		return 0, false
	}
	if !res.Allowed {
		return res.RetryAfter, true
	}
	res, err = s.limiter.Take(ctx, pspBucket(ispb), 1, s.cfg.PSPBurst, s.cfg.PSPRate)
	if err != nil {
		s.limiterFailed(ctx, "take psp", err)
		return 0, false
	}
	if !res.Allowed {
		return res.RetryAfter, true
	}
	return 0, false
}

// penalize cobra do pagador a penalidade extra de uma consulta que deu 404.
func (s *Server) penalize(ctx context.Context, ispb, payer string) {
	if s.cfg.MissPenalty <= 0 {
		return
	}
	err := s.limiter.Penalize(ctx, payerBucket(ispb, payer), s.cfg.MissPenalty, s.cfg.PayerBurst, s.cfg.PayerRate)
	if err != nil {
		s.limiterFailed(ctx, "penalize payer", err)
	}
}

// lookup procura a chave no cache e, se não achar, no banco. result é hit
// (cache), miss (banco) ou not_found.
func (s *Server) lookup(ctx context.Context, key string) (contracts.KeyEntry, string, error) {
	// Nenhuma chave válida passa disso: nem vale incomodar o cache e o banco.
	if len(key) > maxKeyLen {
		return contracts.KeyEntry{}, resultNotFound, nil
	}

	entry, found, err := s.cache.Get(ctx, key)
	if err != nil {
		s.cacheFailed(ctx, "get", err)
	} else if found {
		return entry, resultHit, nil
	}

	entry, err = s.store.Get(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return contracts.KeyEntry{}, resultNotFound, nil
	}
	if err != nil {
		return contracts.KeyEntry{}, "", err
	}
	if err := s.cache.Set(ctx, entry); err != nil {
		s.cacheFailed(ctx, "set", err)
	}
	return entry, resultMiss, nil
}

// retryAfterSeconds converte a espera para segundos inteiros, arredondando
// para cima e nunca abaixo de 1 (Retry-After: 0 convidaria a insistir já).
func retryAfterSeconds(d time.Duration) int {
	secs := int(math.Ceil(d.Seconds()))
	return max(secs, 1)
}

// ---------------------------------------------------------------- falhas do Redis e do banco

// invalidate remove a chave do cache depois de uma escrita no banco. Roda sem o
// cancelamento do cliente: o banco já mudou, então a invalidação não pode ser
// abandonada só porque o PSP desistiu de esperar a resposta. Se falhar, a
// entrada velha vive até o TTL, então a falha é sempre logada.
func (s *Server) invalidate(ctx context.Context, key string) {
	ctx = context.WithoutCancel(ctx)
	if err := s.cache.Delete(ctx, key); err != nil {
		s.metrics.cacheErrs.Inc()
		platform.LoggerFrom(ctx).WarnContext(ctx, "cache invalidation failed, entry may be stale until ttl",
			"error", err.Error())
	}
}

// cacheFailed registra uma falha do cache numa consulta. A consulta segue pelo banco.
func (s *Server) cacheFailed(ctx context.Context, op string, err error) {
	if ctx.Err() != nil {
		return // o cliente desistiu; não é falha do Redis
	}
	s.metrics.cacheErrs.Inc()
	s.warnSampled(ctx, s.cacheLog, "cache unavailable, falling back to database", op, err)
}

// limiterFailed registra uma falha do limitador. A consulta segue (fail-open).
func (s *Server) limiterFailed(ctx context.Context, op string, err error) {
	if ctx.Err() != nil {
		return
	}
	s.metrics.limiterErrs.Inc()
	s.warnSampled(ctx, s.limiterLog, "rate limiter unavailable, failing open", op, err)
}

// warnSampled loga no máximo uma vez por logSampleInterval. Chamadas puladas
// pelo redisGuard não são logadas: a falha que abriu a quarentena já foi.
func (s *Server) warnSampled(ctx context.Context, sm *sampler, msg, op string, err error) {
	if errors.Is(err, errRedisSkipped) {
		return
	}
	if ok, suppressed := sm.allow(); ok {
		platform.LoggerFrom(ctx).WarnContext(ctx, msg,
			slog.String("op", op), slog.String("error", err.Error()), slog.Int("suppressed", suppressed))
	}
}

// storeFailed responde 503 a uma falha do banco.
func (s *Server) storeFailed(w http.ResponseWriter, r *http.Request, op string, err error) {
	ctx := r.Context()
	if ctx.Err() == nil { // cliente que desistiu não é erro do serviço
		platform.LoggerFrom(ctx).ErrorContext(ctx, "database operation failed", "op", op, "error", err.Error())
	}
	platform.WriteError(w, http.StatusServiceUnavailable, contracts.CodeUnavailable, "database unavailable")
}

// ---------------------------------------------------------------- respostas de erro

func writeInvalid(w http.ResponseWriter, status int, msg string) {
	platform.WriteError(w, status, string(contracts.ReasonInvalidRequest), msg)
}

func writeForbidden(w http.ResponseWriter, msg string) {
	platform.WriteError(w, http.StatusForbidden, contracts.CodeForbidden, msg)
}
