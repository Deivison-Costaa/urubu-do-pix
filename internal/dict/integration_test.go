//go:build integration

package dict

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/platform"
)

// Testes de integração do DICT contra Postgres e Redis reais (Testcontainers).
//
//	go test -race -tags integration ./internal/dict/...

const redisImage = "redis:8.8.3-alpine"

// redisAddr é o host:porta do Redis compartilhado pelos testes do pacote.
var redisAddr string

func TestMain(m *testing.M) { os.Exit(runIntegration(m)) }

func runIntegration(m *testing.M) int {
	ctx := context.Background()
	container, err := tcredis.Run(ctx, redisImage)
	if err != nil {
		fmt.Fprintln(os.Stderr, "starting redis container:", err)
		return 1
	}
	defer func() {
		if err := testcontainers.TerminateContainer(container); err != nil {
			fmt.Fprintln(os.Stderr, "terminating redis container:", err)
		}
	}()
	redisAddr, err = container.Endpoint(ctx, "")
	if err != nil {
		fmt.Fprintln(os.Stderr, "redis endpoint:", err)
		return 1
	}
	return dbtest.RunMain(m) // o Postgres sobe sob demanda e é derrubado no fim
}

// ---------------------------------------------------------------- infraestrutura dos testes

// newRedisClient cria um cliente com as mesmas opções de Run.
func newRedisClient(t *testing.T, addr string) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{
		Addr: addr, DialTimeout: redisCallTimeout, ReadTimeout: redisCallTimeout,
		WriteTimeout: redisCallTimeout, MaxRetries: -1,
	})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func migrate(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	sub, err := fs.Sub(migrationsFS, "migrations")
	require.NoError(t, err)
	require.NoError(t, db.Migrate(context.Background(), pool, sub))
}

type itEnv struct {
	t    *testing.T
	pool *pgxpool.Pool
	rdb  *redis.Client // cliente de inspeção, sempre no Redis real
	srv  *Server
	ts   *httptest.Server
	cfg  Config
}

// newItEnv sobe um Server completo (Postgres, Redis, limitador) num banco novo.
func newItEnv(t *testing.T, mods ...func(*Config)) *itEnv {
	return newItEnvRedis(t, "", mods...)
}

// newItEnvRedis é como newItEnv, mas o Server fala com o Redis em serverRedis
// ("" é o Redis real). O cliente de inspeção dos testes sempre usa o Redis real.
func newItEnvRedis(t *testing.T, serverRedis string, mods ...func(*Config)) *itEnv {
	t.Helper()
	ctx := context.Background()

	pool := dbtest.Pool(t)
	migrate(t, pool)

	inspect := newRedisClient(t, redisAddr)
	require.NoError(t, inspect.FlushAll(ctx).Err())

	if serverRedis == "" {
		serverRedis = redisAddr
	}
	serverClient := newRedisClient(t, serverRedis)

	cfg := testConfig()
	for _, m := range mods {
		m(&cfg)
	}
	guard := newRedisGuard()
	srv := NewServer(Options{
		Config:   cfg,
		Store:    NewPgStore(pool),
		Cache:    NewRedisCache(serverClient, cfg.CacheTTL, guard),
		Limiter:  NewRedisLimiter(serverClient, guard),
		Registry: prometheus.NewRegistry(),
	})
	ts := httptest.NewServer(srv.Handler(nil))
	t.Cleanup(ts.Close)
	return &itEnv{t: t, pool: pool, rdb: inspect, srv: srv, ts: ts, cfg: cfg}
}

// apiResult é o que os testes precisam de uma resposta HTTP, já com o corpo lido
// e fechado.
type apiResult struct {
	StatusCode int
	Header     http.Header
}

func (e *itEnv) do(method, key string, body any, headers ...string) (apiResult, []byte) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(e.t, err)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.ts.URL+keyPath(key), rd)
	require.NoError(e.t, err)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := e.ts.Client().Do(req)
	require.NoError(e.t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(e.t, err)
	return apiResult{StatusCode: resp.StatusCode, Header: resp.Header}, raw
}

func (e *itEnv) put(key string, req contracts.RegisterKeyRequest) apiResult {
	e.t.Helper()
	resp, _ := e.do(http.MethodPut, key, req)
	return resp
}

func (e *itEnv) get(key, payer string) (apiResult, []byte) {
	e.t.Helper()
	return e.do(http.MethodGet, key, nil, contracts.HeaderPayerID, payer)
}

func (e *itEnv) del(key string) apiResult {
	e.t.Helper()
	resp, _ := e.do(http.MethodDelete, key, nil)
	return resp
}

func (e *itEnv) lookups(result string) float64 {
	return testutil.ToFloat64(e.srv.metrics.lookups.WithLabelValues(result))
}

func (e *itEnv) rowName(key string) (string, bool) {
	e.t.Helper()
	var name string
	err := e.pool.QueryRow(context.Background(), `SELECT owner_name FROM pix_keys WHERE key = $1`, key).Scan(&name)
	if err != nil {
		return "", false
	}
	return name, true
}

func (e *itEnv) cached(key string) bool {
	e.t.Helper()
	n, err := e.rdb.Exists(context.Background(), cacheKey(key)).Result()
	require.NoError(e.t, err)
	return n == 1
}

func decodeBodyEntry(t *testing.T, raw []byte) contracts.KeyEntry {
	t.Helper()
	var entry contracts.KeyEntry
	require.NoError(t, json.Unmarshal(raw, &entry), string(raw))
	return entry
}

// ---------------------------------------------------------------- fluxo ponta a ponta

func TestIntegration_FluxoPutGetMissGetHitDeleteGet404(t *testing.T) {
	e := newItEnv(t)
	ctx := context.Background()
	const payer = "cliente-b-001"

	// PUT -> 201, gravado no Postgres, nada no cache ainda.
	resp := e.put(emailKey, emailReq(ispbA))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	name, ok := e.rowName(emailKey)
	require.True(t, ok)
	assert.Equal(t, "Cliente A 001", name)
	assert.False(t, e.cached(emailKey))

	// GET #1 -> miss: vai ao banco e popula o cache com o TTL configurado.
	resp, raw := e.get(emailKey, payer)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	entry := decodeBodyEntry(t, raw)
	assert.Equal(t, emailKey, entry.Key)
	assert.Equal(t, contracts.KeyEmail, entry.KeyType)
	assert.Equal(t, ispbA, entry.ISPB, "char(8) volta sem preenchimento extra")
	assert.Equal(t, "000001", entry.Account)
	assert.Equal(t, "Cliente A 001", entry.OwnerName)
	assert.False(t, entry.CreatedAt.IsZero())
	assert.Equal(t, 1.0, e.lookups(resultMiss))
	assert.Equal(t, 0.0, e.lookups(resultHit))
	require.True(t, e.cached(emailKey))
	ttl, err := e.rdb.PTTL(ctx, cacheKey(emailKey)).Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, e.cfg.CacheTTL-30*time.Second)
	assert.LessOrEqual(t, ttl, e.cfg.CacheTTL)

	// GET #2 -> hit. Para provar que o cache respondeu, muda a linha direto no
	// banco (sem passar pela API, que invalidaria o cache): o GET segue vendo o valor antigo.
	_, err = e.pool.Exec(ctx, `UPDATE pix_keys SET owner_name = 'Mudou No Banco' WHERE key = $1`, emailKey)
	require.NoError(t, err)
	resp, raw = e.get(emailKey, payer)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "Cliente A 001", decodeBodyEntry(t, raw).OwnerName, "veio do cache")
	assert.Equal(t, 1.0, e.lookups(resultHit))

	// PUT idempotente com o nome certo invalida o cache: o GET seguinte já vê o banco.
	resp = e.put(emailKey, emailReq(ispbA))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.False(t, e.cached(emailKey), "PUT invalida o cache")
	resp, raw = e.get(emailKey, payer)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "Cliente A 001", decodeBodyEntry(t, raw).OwnerName, "o PUT restaurou o nome")
	assert.Equal(t, 2.0, e.lookups(resultMiss))

	// DELETE -> 204, some do banco e do cache; GET -> 404.
	require.True(t, e.cached(emailKey))
	resp = e.del(emailKey)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	_, ok = e.rowName(emailKey)
	assert.False(t, ok)
	assert.False(t, e.cached(emailKey), "DELETE invalida o cache")

	resp, raw = e.get(emailKey, payer)
	require.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))
	assert.Equal(t, 1.0, e.lookups(resultNotFound))
	assert.False(t, e.cached(emailKey), "404 não é cacheado")

	// DELETE de novo -> 404.
	assert.Equal(t, http.StatusNotFound, e.del(emailKey).StatusCode)
}

func TestIntegration_PutIdempotenteEConflito(t *testing.T) {
	e := newItEnv(t)

	require.Equal(t, http.StatusCreated, e.put(emailKey, emailReq(ispbA)).StatusCode)
	require.Equal(t, http.StatusOK, e.put(emailKey, emailReq(ispbA)).StatusCode)

	other := emailReq(ispbB)
	assert.Equal(t, http.StatusConflict, e.put(emailKey, other).StatusCode)
	other = emailReq(ispbA)
	other.Account = "000002"
	assert.Equal(t, http.StatusConflict, e.put(emailKey, other).StatusCode)

	_, raw := e.get(emailKey, "p")
	got := decodeBodyEntry(t, raw)
	assert.Equal(t, ispbA, got.ISPB)
	assert.Equal(t, "000001", got.Account)
}

func TestIntegration_PutConcorrenteTemUmUnicoVencedor(t *testing.T) {
	const workers = 20

	run := func(t *testing.T, request func(i int) contracts.RegisterKeyRequest) map[int]int {
		e := newItEnv(t)
		codes := make([]int, workers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				codes[i] = e.put(emailKey, request(i)).StatusCode
			}()
		}
		close(start)
		wg.Wait()

		var rows int
		require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT count(*) FROM pix_keys`).Scan(&rows))
		assert.Equal(t, 1, rows)

		count := map[int]int{}
		for _, c := range codes {
			count[c]++
		}
		return count
	}

	t.Run("vinculos diferentes: um 201 e o resto 409", func(t *testing.T) {
		count := run(t, func(i int) contracts.RegisterKeyRequest {
			r := emailReq(ispbA)
			r.Account = fmt.Sprintf("%06d", i+1)
			return r
		})
		assert.Equal(t, map[int]int{http.StatusCreated: 1, http.StatusConflict: workers - 1}, count)
	})

	t.Run("mesmo vinculo: um 201 e o resto 200", func(t *testing.T) {
		count := run(t, func(int) contracts.RegisterKeyRequest { return emailReq(ispbA) })
		assert.Equal(t, map[int]int{http.StatusCreated: 1, http.StatusOK: workers - 1}, count)
	})
}

// ---------------------------------------------------------------- anti-varredura

func TestIntegration_VarreduraEhBloqueadaAntesDe10TentativasEOutroPagadorNaoSofre(t *testing.T) {
	e := newItEnv(t) // limites padrão: burst 100, penalidade 20
	require.Equal(t, http.StatusCreated, e.put(emailKey, emailReq(ispbA)).StatusCode)

	// O varredor tenta chaves que não existem.
	blockedAt := 0
	var retryAfter string
	for attempt := 1; attempt <= 30; attempt++ {
		resp, raw := e.get(fmt.Sprintf("varredura-%02d@urubu.pix", attempt), "varredor")
		if resp.StatusCode == http.StatusTooManyRequests {
			blockedAt, retryAfter = attempt, resp.Header.Get("Retry-After")
			assert.Contains(t, string(raw), "RATE_LIMITED")
			break
		}
		require.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))
	}
	require.NotZero(t, blockedAt, "o varredor nunca foi bloqueado")
	assert.Less(t, blockedAt, 10, "bloqueado antes de 10 tentativas")
	t.Logf("varredor bloqueado na tentativa %d (Retry-After: %ss)", blockedAt, retryAfter)

	secs, err := strconv.Atoi(retryAfter)
	require.NoError(t, err, "Retry-After tem que ser um inteiro em segundos")
	assert.GreaterOrEqual(t, secs, 1)

	// Continua bloqueado inclusive para uma chave que existe.
	resp, _ := e.get(emailKey, "varredor")
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)

	// Outro pagador (mesmo PSP) segue consultando normalmente.
	for i := range 20 {
		resp, raw := e.get(emailKey, "pagador-legitimo")
		require.Equal(t, http.StatusOK, resp.StatusCode, "consulta %d do pagador legítimo: %s", i+1, raw)
	}
	assert.GreaterOrEqual(t, e.lookups(resultRateLimited), 2.0)
}

func TestIntegration_ConsultasQueAcham_CustamSoUmaFicha(t *testing.T) {
	e := newItEnv(t)
	require.Equal(t, http.StatusCreated, e.put(emailKey, emailReq(ispbA)).StatusCode)

	// Com burst 100 e reposição de 10/s, 90 consultas rápidas ainda cabem.
	for i := range 90 {
		resp, _ := e.get(emailKey, "pagador")
		require.Equal(t, http.StatusOK, resp.StatusCode, "consulta %d", i+1)
	}
}

func TestIntegration_LimiteDoPSPBarraTodosOsPagadores(t *testing.T) {
	e := newItEnv(t, func(c *Config) { c.PSPBurst, c.PSPRate = 5, 0.001 })
	require.Equal(t, http.StatusCreated, e.put(emailKey, emailReq(ispbA)).StatusCode)

	for i := range 5 {
		resp, _ := e.get(emailKey, fmt.Sprintf("pagador-%d", i))
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	// O balde do PSP esvaziou: qualquer pagador, mesmo novo, é barrado.
	resp, _ := e.get(emailKey, "pagador-novo")
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.NotEmpty(t, resp.Header.Get("Retry-After"))
}

// ---------------------------------------------------------------- Redis com defeito

func TestIntegration_RedisInalcancavelFailOpen(t *testing.T) {
	e := newItEnvRedis(t, "127.0.0.1:1") // ninguém escuta nessa porta
	require.Equal(t, http.StatusCreated, e.put(emailKey, emailReq(ispbA)).StatusCode,
		"PUT segue funcionando mesmo sem conseguir invalidar o cache")

	start := time.Now()
	for i := range 150 { // bem mais que o burst: sem Redis ninguém é barrado
		resp, raw := e.get(emailKey, "pagador")
		require.Equal(t, http.StatusOK, resp.StatusCode, "consulta %d: %s", i+1, raw)
	}
	for i := range 150 {
		resp, _ := e.get(fmt.Sprintf("nao-existe-%d@urubu.pix", i), "varredor")
		require.Equal(t, http.StatusNotFound, resp.StatusCode, "sem Redis, nem o varredor é barrado (fail-open)")
	}
	assert.Less(t, time.Since(start), 5*time.Second, "o guard evita pagar o timeout do Redis a cada consulta")

	assert.Greater(t, testutil.ToFloat64(e.srv.metrics.limiterErrs), 0.0)
	assert.Greater(t, testutil.ToFloat64(e.srv.metrics.cacheErrs), 0.0)
	assert.Equal(t, 0.0, e.lookups(resultRateLimited))
	assert.Equal(t, 150.0, e.lookups(resultMiss), "sem cache, todas as consultas existentes vão ao banco")
	assert.Equal(t, 150.0, e.lookups(resultNotFound))
}

// chaosProxy é um proxy TCP que simula o Redis saudável ou travado.
type chaosProxy struct {
	ln     net.Listener
	target string
	hang   atomic.Bool

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func newChaosProxy(t *testing.T, target string) *chaosProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &chaosProxy{ln: ln, target: target, conns: map[net.Conn]struct{}{}}
	go p.accept()
	t.Cleanup(func() { _ = ln.Close(); p.dropAll() })
	return p
}

func (p *chaosProxy) addr() string { return p.ln.Addr().String() }

func (p *chaosProxy) accept() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.handle(c)
	}
}

func (p *chaosProxy) track(c net.Conn) {
	p.mu.Lock()
	p.conns[c] = struct{}{}
	p.mu.Unlock()
}

func (p *chaosProxy) handle(c net.Conn) {
	p.track(c)
	defer c.Close()
	if p.hang.Load() {
		_, _ = io.Copy(io.Discard, c) // aceita e lê, mas nunca responde
		return
	}
	up, err := net.Dial("tcp", p.target)
	if err != nil {
		return
	}
	p.track(up)
	defer up.Close()
	go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
	_, _ = io.Copy(c, up)
}

func (p *chaosProxy) dropAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.conns = map[net.Conn]struct{}{}
}

// setHang liga/desliga o modo travado e derruba as conexões abertas, como numa
// partição de rede: os clientes só descobrem pelos timeouts.
func (p *chaosProxy) setHang(hang bool) {
	p.hang.Store(hang)
	p.dropAll()
}

func TestIntegration_RedisTravadoDegradaRapidoERecupera(t *testing.T) {
	proxy := newChaosProxy(t, redisAddr)
	e := newItEnvRedis(t, proxy.addr())
	require.Equal(t, http.StatusCreated, e.put(emailKey, emailReq(ispbA)).StatusCode)

	// 1. Saudável: cache e limitador funcionam.
	resp, _ := e.get(emailKey, "pagador")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, e.cached(emailKey))
	assert.Equal(t, 0.0, testutil.ToFloat64(e.srv.metrics.limiterErrs))

	// 2. Travado (aceita conexões e não responde): as consultas continuam
	// saindo do banco, e o guard impede que cada uma pague o timeout.
	proxy.setHang(true)
	start := time.Now()
	for i := range 60 {
		resp, raw := e.get(emailKey, "pagador")
		require.Equal(t, http.StatusOK, resp.StatusCode, "consulta %d: %s", i+1, raw)
	}
	elapsed := time.Since(start)
	assert.Less(t, elapsed, 4*time.Second, "60 consultas com Redis travado levaram %s", elapsed)
	assert.Greater(t, testutil.ToFloat64(e.srv.metrics.limiterErrs), 0.0)
	assert.Equal(t, 0.0, e.lookups(resultRateLimited))

	// 3. Recuperado: depois da quarentena o anti-varredura volta a valer.
	proxy.setHang(false)
	time.Sleep(redisCooldown + 200*time.Millisecond)
	blocked := false
	for i := range 20 {
		resp, _ := e.get(fmt.Sprintf("varredura-%d@urubu.pix", i), "varredor")
		if resp.StatusCode == http.StatusTooManyRequests {
			blocked = true
			break
		}
	}
	assert.True(t, blocked, "o limitador voltou a funcionar depois que o Redis se recuperou")
}

// ---------------------------------------------------------------- PgStore

func TestIntegration_PgStore(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.Pool(t)
	migrate(t, pool)
	store := NewPgStore(pool)
	req := emailReq(ispbA)

	// Chave nova.
	entry, outcome, err := store.Register(ctx, emailKey, req)
	require.NoError(t, err)
	assert.Equal(t, RegisterCreated, outcome)
	assert.False(t, entry.CreatedAt.IsZero())

	// Repetida: mesma entrada, mesmo created_at, sem alterar updated_at.
	var updatedBefore time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT updated_at FROM pix_keys WHERE key = $1`, emailKey).Scan(&updatedBefore))
	again, outcome, err := store.Register(ctx, emailKey, req)
	require.NoError(t, err)
	assert.Equal(t, RegisterUnchanged, outcome)
	assert.True(t, entry.CreatedAt.Equal(again.CreatedAt))
	var updatedAfter time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT updated_at FROM pix_keys WHERE key = $1`, emailKey).Scan(&updatedAfter))
	assert.True(t, updatedBefore.Equal(updatedAfter), "repetição idêntica não mexe na linha")

	// Mesmo vínculo com novo nome: atualiza nome e updated_at.
	renamed := req
	renamed.OwnerName = "Novo Nome"
	got, outcome, err := store.Register(ctx, emailKey, renamed)
	require.NoError(t, err)
	assert.Equal(t, RegisterUnchanged, outcome)
	assert.Equal(t, "Novo Nome", got.OwnerName)
	require.NoError(t, pool.QueryRow(ctx, `SELECT updated_at FROM pix_keys WHERE key = $1`, emailKey).Scan(&updatedAfter))
	assert.True(t, updatedAfter.After(updatedBefore))

	// Outro vínculo: conflito, devolvendo quem ocupa a chave.
	clash := emailReq(ispbB)
	occupant, outcome, err := store.Register(ctx, emailKey, clash)
	require.NoError(t, err)
	assert.Equal(t, RegisterConflict, outcome)
	assert.Equal(t, ispbA, occupant.ISPB)

	// Get.
	found, err := store.Get(ctx, emailKey)
	require.NoError(t, err)
	assert.Equal(t, "Novo Nome", found.OwnerName)
	assert.Equal(t, contracts.KeyEmail, found.KeyType)
	_, err = store.Get(ctx, "nao-existe@urubu.pix")
	assert.ErrorIs(t, err, ErrNotFound)

	// Delete: outro dono, dono, vazio (qualquer um), inexistente.
	out, err := store.Delete(ctx, emailKey, ispbB)
	require.NoError(t, err)
	assert.Equal(t, DeleteNotOwner, out)
	_, err = store.Get(ctx, emailKey)
	require.NoError(t, err, "DeleteNotOwner não remove")

	out, err = store.Delete(ctx, emailKey, ispbA)
	require.NoError(t, err)
	assert.Equal(t, DeleteDone, out)

	out, err = store.Delete(ctx, emailKey, ispbA)
	require.NoError(t, err)
	assert.Equal(t, DeleteNotFound, out)

	_, _, err = store.Register(ctx, "+5511987654321", contracts.RegisterKeyRequest{
		KeyType: contracts.KeyPhone, ISPB: ispbC, Account: "000009", OwnerID: "o", OwnerName: "n",
	})
	require.NoError(t, err)
	out, err = store.Delete(ctx, "+5511987654321", "") // vazio = tester
	require.NoError(t, err)
	assert.Equal(t, DeleteDone, out)
}

func TestIntegration_MigracaoCriaTabelaEIndice(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.Pool(t)
	migrate(t, pool)
	migrate(t, pool) // idempotente

	var idx int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes WHERE tablename = 'pix_keys' AND indexname = 'pix_keys_ispb_account_idx'`).Scan(&idx))
	assert.Equal(t, 1, idx)

	// O CHECK recusa um tipo fora do conjunto conhecido.
	_, err := pool.Exec(ctx,
		`INSERT INTO pix_keys (key, key_type, ispb, account, owner_id, owner_name) VALUES ('k', 'RG', '00000001', 'a', 'o', 'n')`)
	assert.Error(t, err)
}

// ---------------------------------------------------------------- Run (fiação completa)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

// startRun sobe dict.Run com um App montado à mão e espera o /readyz. Devolve o
// App, a URL base da API e uma função que encerra e confere que Run saiu limpo.
func startRun(t *testing.T, redisAddress string) (*platform.App, string, func()) {
	t.Helper()
	t.Setenv("DATABASE_URL", dbtest.URL(t))
	t.Setenv("REDIS_ADDR", redisAddress)

	addr := freeAddr(t)
	reg := platform.NewRegistry()
	app := &platform.App{
		Name:     "dict",
		Config:   platform.Common{ServiceName: "dict", HTTPAddr: addr},
		Logger:   slog.Default(),
		Registry: reg,
		Ops:      platform.NewOps(reg),
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, app) }()

	// A API só começa a escutar depois de conectar, migrar e criar o cliente
	// Redis; o /readyz sozinho não basta (antes de Run registrar o check ele
	// responde 200 sem verificar nada).
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
		rec := httptest.NewRecorder()
		app.Ops.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		return rec.Code == http.StatusOK
	}, 30*time.Second, 50*time.Millisecond, "o serviço nunca ficou pronto")

	stop := func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err, "Run deve encerrar sem erro ao cancelar o contexto")
		case <-time.After(15 * time.Second):
			t.Error("Run não encerrou depois de cancelar o contexto")
		}
	}
	t.Cleanup(cancel)
	return app, "http://" + addr, stop
}

func apiCall(t *testing.T, method, url string, body any, headers ...string) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rd)
	require.NoError(t, err)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, raw
}

func TestIntegration_RunSobeOServicoCompleto(t *testing.T) {
	app, base, stop := startRun(t, redisAddr)
	url := base + keyPath(emailKey)

	code, body := apiCall(t, http.MethodPut, url, emailReq(ispbA))
	require.Equal(t, http.StatusCreated, code, string(body))
	code, body = apiCall(t, http.MethodGet, url, nil, contracts.HeaderPayerID, "cliente-b-001")
	require.Equal(t, http.StatusOK, code, string(body))
	assert.Equal(t, emailKey, decodeBodyEntry(t, body).Key)
	code, _ = apiCall(t, http.MethodGet, url, nil)
	assert.Equal(t, http.StatusBadRequest, code, "sem X-Payer-Id")

	// As métricas saem no /metrics do Ops, junto com as HTTP da plataforma.
	rec := httptest.NewRecorder()
	app.Ops.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	metrics := rec.Body.String()
	assert.Contains(t, metrics, `dict_lookups_total{result="miss"} 1`)
	assert.Contains(t, metrics, `dict_lookups_total{result="hit"} 0`)
	assert.Contains(t, metrics, `dict_lookups_total{result="not_found"} 0`)
	assert.Contains(t, metrics, `dict_lookups_total{result="rate_limited"} 0`)
	assert.Contains(t, metrics, "dict_ratelimit_errors_total 0")
	assert.Contains(t, metrics, `http_server_requests_total{code="201",method="PUT",route="PUT /v1/keys/{key}",service="dict"} 1`)

	stop()
}

func TestIntegration_RunComRedisForaContinuaPronto(t *testing.T) {
	app, base, stop := startRun(t, "127.0.0.1:1")
	url := base + keyPath(emailKey)

	code, body := apiCall(t, http.MethodPut, url, emailReq(ispbA))
	require.Equal(t, http.StatusCreated, code, string(body))
	code, body = apiCall(t, http.MethodGet, url, nil, contracts.HeaderPayerID, "cliente-b-001")
	require.Equal(t, http.StatusOK, code, string(body))

	// O Redis não faz parte do readiness.
	rec := httptest.NewRecorder()
	app.Ops.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"postgres":"ok"`)

	rec = httptest.NewRecorder()
	app.Ops.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	assert.NotContains(t, rec.Body.String(), "dict_ratelimit_errors_total 0")
	stop()
}
