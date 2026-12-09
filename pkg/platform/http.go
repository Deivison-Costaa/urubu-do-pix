package platform

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// maxBodyBytes é o tamanho máximo aceito por DecodeJSON (1 MiB).
const maxBodyBytes = 1 << 20

// Erros devolvidos por DecodeJSON; use errors.Is para diferenciá-los.
var (
	ErrEmptyBody    = errors.New("request body is empty")
	ErrBodyTooLarge = errors.New("request body too large")
	ErrTrailingData = errors.New("request body has data after the json value")
)

// WriteJSON serializa v como JSON e responde com o status dado. Se v não puder
// ser serializado, responde 500 INTERNAL. Status sem corpo (1xx, 204, 304)
// escrevem só o cabeçalho.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	if status < 200 || status == http.StatusNoContent || status == http.StatusNotModified {
		w.WriteHeader(status)
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		slog.Error("encode json response", "error", err.Error())
		status = http.StatusInternalServerError
		buf.Reset()
		_ = enc.Encode(errorBody(contracts.CodeInternal, "internal error"))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Falha de escrita só acontece se o cliente já foi embora; não há o que fazer.
	_, _ = w.Write(buf.Bytes())
}

// WriteError responde com o corpo de erro padrão (contracts.ErrorBody).
func WriteError(w http.ResponseWriter, status int, code, msg string) {
	WriteJSON(w, status, errorBody(code, msg))
}

func errorBody(code, msg string) contracts.ErrorBody {
	return contracts.ErrorBody{Error: contracts.ErrorDetail{Code: code, Message: msg}}
}

// DecodeJSON lê o corpo da requisição em v. O corpo é limitado a 1 MiB, campos
// desconhecidos são rejeitados, e é erro o corpo vazio (ErrEmptyBody) ou com
// qualquer coisa depois do valor JSON (ErrTrailingData).
func DecodeJSON(r *http.Request, v any) error {
	if r.Body == nil || r.Body == http.NoBody {
		return ErrEmptyBody
	}
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return classifyDecodeError(err)
	}
	// Depois do valor só pode haver espaço em branco: o próximo Decode precisa
	// chegar ao fim do corpo.
	var extra json.RawMessage
	switch err := dec.Decode(&extra); {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return ErrTrailingData
	default:
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return ErrBodyTooLarge
		}
		return ErrTrailingData
	}
}

func classifyDecodeError(err error) error {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, io.EOF):
		return ErrEmptyBody
	case errors.As(err, &tooLarge):
		return ErrBodyTooLarge
	default:
		return fmt.Errorf("invalid json: %w", err)
	}
}

// NewHTTPClient cria um cliente HTTP para chamadas entre serviços. O transporte
// propaga o contexto de trace (otelhttp), mantém até 256 conexões ociosas por
// host e usa tlsCfg para mTLS; tlsCfg nil significa HTTP simples (ou TLS com as
// configurações padrão). timeout vale para a requisição inteira.
func NewHTTPClient(tlsCfg *tls.Config, timeout time.Duration) *http.Client {
	return NewHTTPClientWithOptions(tlsCfg, timeout, ClientOptions{})
}

// ClientOptions ajusta como o cliente distribui as requisições entre as réplicas
// de um Service do Kubernetes. O kube-proxy balanceia por CONEXÃO: um cliente
// com uma conexão HTTP/2 de longa duração fala sempre com o mesmo pod, e
// réplicas criadas pelo autoscaling não recebem tráfego dele. Os dois campos
// abaixo corrigem isso; o zero de cada um mantém o comportamento original.
type ClientOptions struct {
	// HTTP1Only desliga o HTTP/2: o pool HTTP/1.1 abre uma conexão por requisição
	// concorrente, e o kube-proxy espalha essas conexões entre os pods.
	HTTP1Only bool
	// MaxConnAge, se positivo, renova o transporte (e portanto todas as
	// conexões) a cada MaxConnAge. Requisições em andamento terminam nas
	// conexões antigas, que são fechadas depois; as novas escolhem pods de novo.
	MaxConnAge time.Duration
}

// NewHTTPClientWithOptions é o NewHTTPClient com ClientOptions.
func NewHTTPClientWithOptions(tlsCfg *tls.Config, timeout time.Duration, opts ClientOptions) *http.Client {
	build := func() *http.Transport { return newTransport(tlsCfg, opts.HTTP1Only) }
	var rt http.RoundTripper
	if opts.MaxConnAge > 0 {
		rt = &rotatingTransport{build: build, maxAge: opts.MaxConnAge, grace: timeout + time.Second, cur: build(), born: time.Now()}
	} else {
		rt = build()
	}
	return &http.Client{Transport: otelhttp.NewTransport(rt), Timeout: timeout}
}

func newTransport(tlsCfg *tls.Config, http1Only bool) *http.Transport {
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     !http1Only,
		MaxIdleConns:          1024,
		MaxIdleConnsPerHost:   256,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	if tlsCfg != nil {
		tr.TLSClientConfig = tlsCfg.Clone()
	}
	if http1Only {
		// Mapa vazio desliga o HTTP/2 automático; o ALPN também não pode oferecer "h2".
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		if tr.TLSClientConfig != nil {
			tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
		}
	}
	return tr
}

// rotatingTransport troca o *http.Transport a cada maxAge. O transporte antigo
// só perde as conexões ociosas (CloseIdleConnections) depois de grace, quando
// as requisições que ele ainda atendia já terminaram por timeout.
type rotatingTransport struct {
	build  func() *http.Transport
	maxAge time.Duration
	grace  time.Duration

	mu   sync.Mutex
	cur  *http.Transport
	born time.Time
}

func (r *rotatingTransport) current() *http.Transport {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.born) >= r.maxAge {
		old := r.cur
		r.cur, r.born = r.build(), time.Now()
		time.AfterFunc(r.grace, old.CloseIdleConnections)
	}
	return r.cur
}

// RoundTrip implementa http.RoundTripper.
func (r *rotatingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return r.current().RoundTrip(req)
}

// CloseIdleConnections implementa a interface usada por http.Client.CloseIdleConnections.
func (r *rotatingTransport) CloseIdleConnections() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cur.CloseIdleConnections()
}

// NewServer cria um http.Server com timeouts sensatos. Com tlsCfg não nil ele
// deve ser iniciado com ListenAndServeTLS("", "") (ou Serve, que faz isso).
func NewServer(addr string, h http.Handler, tlsCfg *tls.Config) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		// O auditor segura GET /v1/report por até 60s esperando quiescência,
		// então a escrita precisa de folga.
		WriteTimeout:   2 * time.Minute,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 1 << 20,
		ErrorLog:       slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
}

// ---------------------------------------------------------------- Instrument

type requestIDKey struct{}

// RequestIDFrom devolve o X-Request-Id da requisição em andamento, ou "".
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// Instrument envolve next com a observabilidade padrão do servidor HTTP:
//
//   - X-Request-Id: usa o do cliente se for válido, senão gera um; devolve na
//     resposta e coloca um logger com request_id no contexto (LoggerFrom);
//   - span do servidor (otelhttp), continuando o trace que veio em traceparent;
//   - recuperação de panic: loga com stack e responde 500 INTERNAL;
//   - métricas http_server_requests_total e http_server_request_duration_seconds,
//     registradas em reg, com route = padrão do ServeMux.
//
// Chamar Instrument mais de uma vez com o mesmo service e registry é seguro:
// os coletores existentes são reaproveitados.
func Instrument(service string, reg prometheus.Registerer, next http.Handler) http.Handler {
	m := newHTTPMetrics(reg)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveObserved(service, m, next, w, r)
	})
	traced := otelhttp.NewHandler(inner, service)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := requestID(r)
		w.Header().Set(contracts.HeaderRequestID, id)
		ctx := context.WithValue(r.Context(), requestIDKey{}, id)
		ctx = ContextWithLogger(ctx, slog.Default().With("request_id", id))
		traced.ServeHTTP(w, r.WithContext(ctx))
	})
}

// serveObserved roda next medindo a requisição e convertendo panic em 500.
//
// O ServeMux preenche r.Pattern no *http.Request que recebe, então r é passado
// adiante sem cópia (nada de r.WithContext aqui) e o Pattern é lido do mesmo
// ponteiro depois que next retorna.
func serveObserved(service string, m *httpMetrics, next http.Handler, w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w}
	ctx := r.Context()
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("request.id", RequestIDFrom(ctx)))

	defer func() {
		rec := recover()
		recErr, _ := rec.(error)
		abort := recErr != nil && errors.Is(recErr, http.ErrAbortHandler)
		if rec != nil && !abort {
			LoggerFrom(ctx).ErrorContext(ctx, "panic serving request",
				"panic", fmt.Sprint(rec), "method", r.Method, "path", r.URL.Path, "stack", string(debug.Stack()))
			span := trace.SpanFromContext(ctx)
			span.RecordError(fmt.Errorf("panic: %v", rec))
			span.SetStatus(codes.Error, "panic")
			if sw.wrote {
				// A resposta já começou: não dá para trocar o status, então
				// derruba a conexão em vez de entregar um corpo truncado.
				abort = true
			} else {
				WriteError(sw, http.StatusInternalServerError, contracts.CodeInternal, "internal error")
			}
		}

		code := sw.statusCode()
		if abort {
			code = 499 // conexão abortada; convenção do nginx para "cliente foi embora"
		}
		route := r.Pattern
		if route == "" {
			route = "unmatched"
		}
		method := methodLabel(r.Method)
		elapsed := time.Since(start)
		m.requests.WithLabelValues(service, route, method, strconv.Itoa(code)).Inc()
		m.duration.WithLabelValues(service, route, method).Observe(elapsed.Seconds())
		if logger := LoggerFrom(ctx); logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, "http request",
				"method", r.Method, "route", route, "status", code, "duration_ms", float64(elapsed.Microseconds())/1000)
		}

		if abort {
			panic(http.ErrAbortHandler)
		}
	}()

	next.ServeHTTP(sw, r)
}

// requestID reaproveita o X-Request-Id do cliente quando é seguro registrá-lo
// em log, e gera um novo caso contrário.
func requestID(r *http.Request) string {
	if id := r.Header.Get(contracts.HeaderRequestID); validRequestID(id) {
		return id
	}
	return uuid.NewString()
}

func validRequestID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.', c == ':':
		default:
			return false
		}
	}
	return true
}

// methodLabel limita a cardinalidade do rótulo method: métodos fora do padrão
// (que um cliente poderia inventar à vontade) viram "OTHER".
func methodLabel(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return m
	}
	return "OTHER"
}

// statusWriter registra o status escrito pelo handler.
type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	// 1xx informativos (exceto 101) não encerram a resposta.
	if (code < 100 || code >= 200 || code == http.StatusSwitchingProtocols) && !w.wrote {
		w.status, w.wrote = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status, w.wrote = http.StatusOK, true
	}
	return w.ResponseWriter.Write(b)
}

// Flush mantém http.Flusher disponível (streaming).
func (w *statusWriter) Flush() {
	if !w.wrote {
		w.status, w.wrote = http.StatusOK, true
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap permite que http.ResponseController alcance o ResponseWriter real.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) statusCode() int {
	if !w.wrote {
		return http.StatusOK // net/http responde 200 quando o handler não escreve nada
	}
	return w.status
}
