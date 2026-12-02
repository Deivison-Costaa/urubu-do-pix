//go:build integration

package spi

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/redpanda"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db/dbtest"
)

// Os testes de integração usam um PostgreSQL (pkg/db/dbtest, um banco novo por
// teste) e, só nos testes de Kafka, um Redpanda compartilhado que sobe sob
// demanda. Ambos os contêineres terminam no fim do pacote.

const redpandaImage = "docker.redpanda.com/redpandadata/redpanda:v26.2.4"

var (
	rpOnce    sync.Once
	rpCtr     *redpanda.Container
	rpBrokers []string
	rpErr     error
)

func TestMain(m *testing.M) {
	code := m.Run()
	terminateRedpanda()
	terminateDurablePostgres()
	dbtest.Terminate()
	os.Exit(code)
}

// testLogger descarta os logs; defina SPI_TEST_LOG=1 para vê-los.
var testLogger = func() *slog.Logger {
	if os.Getenv("SPI_TEST_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}()

// redpandaBrokers devolve o endereço do Redpanda compartilhado, subindo-o na
// primeira chamada.
func redpandaBrokers(t testing.TB) []string {
	t.Helper()
	rpOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		rpCtr, rpErr = redpanda.Run(ctx, redpandaImage)
		if rpErr != nil {
			rpErr = fmt.Errorf("start redpanda container: %w", rpErr)
			return
		}
		broker, err := rpCtr.KafkaSeedBroker(ctx)
		if err != nil {
			rpErr = fmt.Errorf("redpanda seed broker: %w", err)
			return
		}
		rpBrokers = []string{broker}
	})
	if rpErr != nil {
		t.Fatalf("%v", rpErr)
	}
	return rpBrokers
}

func terminateRedpanda() {
	if rpCtr == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = testcontainers.TerminateContainer(rpCtr, testcontainers.StopContext(ctx))
	rpCtr = nil
}

// ---------------------------------------------------------------- ambiente

// initialReserveCents é a reserva de cada banco nos testes (a mesma do Compose).
const initialReserveCents int64 = 50_000_000

var testReserves = []Reserve{
	{ISPB: ispbA, BalanceCents: initialReserveCents},
	{ISPB: ispbB, BalanceCents: initialReserveCents},
	{ISPB: ispbC, BalanceCents: initialReserveCents},
}

// env é um SPI de teste: banco novo e migrado, reservas criadas e um Service.
type env struct {
	t    *testing.T
	pool *pgxpool.Pool
	svc  *Service
	reg  *prometheus.Registry
	cfg  Config
}

// newEnv cria um SPI sobre um banco novo. mods ajustam a Config antes do
// bootstrap (por exemplo, um prazo curto de aceite).
func newEnv(t *testing.T, mods ...func(*Config)) *env {
	t.Helper()
	cfg := Config{
		Reserves:      testReserves,
		AcceptTimeout: 10 * time.Second,
		SweepInterval: 20 * time.Millisecond,
	}
	for _, mod := range mods {
		mod(&cfg)
	}
	pool := dbtest.Pool(t)
	ctx := ctxT(t)
	require.NoError(t, Migrate(ctx, pool))
	_, err := Bootstrap(ctx, pool, cfg.Reserves, testLogger)
	require.NoError(t, err)

	reg := prometheus.NewRegistry()
	return &env{t: t, pool: pool, svc: NewService(pool, cfg, NewMetrics(reg), testLogger), reg: reg, cfg: cfg}
}

func withTimeout(d time.Duration) func(*Config) { return func(c *Config) { c.AcceptTimeout = d } }

func ctxT(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// ---------------------------------------------------------------- mensagens

// newOrder cria uma PaymentOrder válida de payer para payee.
func newOrder(payer, payee string, amount int64) contracts.PaymentOrder {
	return contracts.PaymentOrder{
		EndToEndID:   contracts.NewEndToEndID(payer, time.Now()),
		PayerISPB:    payer,
		PayerAccount: "000001",
		PayerName:    "Cliente " + payer,
		PayeeISPB:    payee,
		PayeeAccount: "000002",
		PixKey:       "chave@urubu.pix",
		AmountCents:  amount,
		CreatedAt:    time.Now().UTC(),
	}
}

func orderEnvelope(t testing.TB, o contracts.PaymentOrder) contracts.Envelope {
	t.Helper()
	env, err := contracts.NewEnvelope(contracts.MsgPaymentOrder, o.EndToEndID, "psp-"+o.PayerISPB, o)
	require.NoError(t, err)
	return env
}

func responseEnvelope(t testing.TB, r contracts.CreditResponse) contracts.Envelope {
	t.Helper()
	env, err := contracts.NewEnvelope(contracts.MsgCreditResponse, r.EndToEndID, "psp-"+r.PayeeISPB, r)
	require.NoError(t, err)
	return env
}

// place entrega a ordem ao SPI num envelope novo (message_id novo).
func (e *env) place(o contracts.PaymentOrder) error {
	return e.svc.HandleOrder(context.Background(), orderEnvelope(e.t, o))
}

// accept e refuse entregam a resposta do recebedor num envelope novo.
func (e *env) accept(o contracts.PaymentOrder) error {
	return e.respond(contracts.CreditResponse{EndToEndID: o.EndToEndID, PayeeISPB: o.PayeeISPB, Accepted: true})
}

func (e *env) refuse(o contracts.PaymentOrder, reason contracts.RejectReason) error {
	return e.respond(contracts.CreditResponse{EndToEndID: o.EndToEndID, PayeeISPB: o.PayeeISPB, Accepted: false, Reason: reason})
}

func (e *env) respond(r contracts.CreditResponse) error {
	return e.svc.HandleResponse(context.Background(), responseEnvelope(e.t, r))
}

// ---------------------------------------------------------------- leitura do banco

func scalar[T any](t testing.TB, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	require.NoError(t, pool.QueryRow(context.Background(), sql, args...).Scan(&v))
	return v
}

// reserve é a reserva do participante: a soma dos seus shards.
func (e *env) reserve(ispb string) int64 {
	e.t.Helper()
	return scalar[int64](e.t, e.pool, "SELECT COALESCE(sum(balance_cents), 0)::bigint FROM reserve_shards WHERE ispb = $1", ispb)
}

func (e *env) transferCount() int {
	e.t.Helper()
	return scalar[int](e.t, e.pool, "SELECT count(*) FROM transfers")
}

func (e *env) getTransfer(endToEndID string) transfer {
	e.t.Helper()
	row := e.pool.QueryRow(context.Background(),
		"SELECT "+transferColumns+" FROM transfers WHERE end_to_end_id = $1", endToEndID)
	tr, err := scanTransfer(row)
	require.NoError(e.t, err, "transfer %s must exist", endToEndID)
	return tr
}

func (e *env) ledgerCount(endToEndID, kind string) int {
	e.t.Helper()
	return scalar[int](e.t, e.pool,
		"SELECT count(*) FROM ledger_entries WHERE end_to_end_id = $1 AND kind = $2", endToEndID, kind)
}

func (e *env) ledgerSum(endToEndID, kind string) int64 {
	e.t.Helper()
	return scalar[int64](e.t, e.pool,
		"SELECT COALESCE(sum(delta_cents), 0)::bigint FROM ledger_entries WHERE end_to_end_id = $1 AND kind = $2", endToEndID, kind)
}

// outMsg é uma linha da outbox já decodificada.
type outMsg struct {
	ID    int64
	Topic string
	Key   string
	Env   contracts.Envelope
}

func (m outMsg) request(t testing.TB) contracts.CreditRequest {
	t.Helper()
	require.Equal(t, contracts.MsgCreditRequest, m.Env.Type)
	var r contracts.CreditRequest
	require.NoError(t, m.Env.Decode(&r))
	return r
}

func (m outMsg) notice(t testing.TB) contracts.SettlementNotice {
	t.Helper()
	require.Equal(t, contracts.MsgSettlementNotice, m.Env.Type)
	var n contracts.SettlementNotice
	require.NoError(t, m.Env.Decode(&n))
	return n
}

// outbox devolve todas as mensagens da outbox, na ordem de id.
func (e *env) outbox() []outMsg {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), "SELECT id, topic, key, value FROM outbox ORDER BY id")
	require.NoError(e.t, err)
	defer rows.Close()
	var out []outMsg
	for rows.Next() {
		var (
			m     outMsg
			value []byte
		)
		require.NoError(e.t, rows.Scan(&m.ID, &m.Topic, &m.Key, &value))
		m.Env, err = contracts.UnmarshalEnvelope(value)
		require.NoError(e.t, err)
		out = append(out, m)
	}
	require.NoError(e.t, rows.Err())
	return out
}

// outboxOf devolve as mensagens da outbox de um EndToEndID.
func (e *env) outboxOf(endToEndID string) []outMsg {
	e.t.Helper()
	var out []outMsg
	for _, m := range e.outbox() {
		if m.Key == endToEndID {
			out = append(out, m)
		}
	}
	return out
}

// notices devolve os SettlementNotice de um EndToEndID, com o tópico de cada um.
func (e *env) notices(endToEndID string) []noticeAt {
	e.t.Helper()
	var out []noticeAt
	for _, m := range e.outboxOf(endToEndID) {
		if m.Env.Type == contracts.MsgSettlementNotice {
			out = append(out, noticeAt{Topic: m.Topic, Notice: m.notice(e.t), Env: m.Env})
		}
	}
	return out
}

type noticeAt struct {
	Topic  string
	Notice contracts.SettlementNotice
	Env    contracts.Envelope
}

// noticeFor devolve o único notice do papel dado, falhando se não houver
// exatamente um.
func noticeFor(t testing.TB, ns []noticeAt, role contracts.Role) noticeAt {
	t.Helper()
	var found []noticeAt
	for _, n := range ns {
		if n.Notice.Role == role {
			found = append(found, n)
		}
	}
	require.Len(t, found, 1, "exactly one notice for role %s", role)
	return found[0]
}

// ---------------------------------------------------------------- invariantes

// assertConserved confere, pelo snapshot (REPEATABLE READ), que
// Σ reservas + held = total inicial.
func (e *env) assertConserved() contracts.SPISnapshot {
	e.t.Helper()
	snap, err := e.svc.Snapshot(context.Background())
	require.NoError(e.t, err)
	assertSnapshotConserved(e.t, snap)
	return snap
}

func assertSnapshotConserved(t testing.TB, snap contracts.SPISnapshot) {
	t.Helper()
	var sum int64
	for _, v := range snap.Reserves {
		sum += v
	}
	assert.Equal(t, snap.InitialTotalCents, sum+snap.HeldCents,
		"conservation broken: reserves=%d held=%d initial=%d", sum, snap.HeldCents, snap.InitialTotalCents)
}

// assertLedgerMatchesReserves confere que, para cada banco, a soma do razão é
// igual ao saldo da reserva (todo movimento está registrado).
func (e *env) assertLedgerMatchesReserves() {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `
SELECT r.ispb, r.balance_cents, COALESCE((SELECT sum(l.delta_cents) FROM ledger_entries l WHERE l.ispb = r.ispb), 0)::bigint
  FROM (SELECT ispb, sum(balance_cents)::bigint AS balance_cents FROM reserve_shards GROUP BY ispb) r`)
	require.NoError(e.t, err)
	defer rows.Close()
	for rows.Next() {
		var ispb string
		var balance, ledger int64
		require.NoError(e.t, rows.Scan(&ispb, &balance, &ledger))
		assert.Equal(e.t, balance, ledger, "ledger of %s does not add up to its reserve", ispb)
	}
	require.NoError(e.t, rows.Err())
}

// ---------------------------------------------------------------- métricas

func (e *env) transfersMetric(status contracts.TransferStatus, reason contracts.RejectReason) float64 {
	return testutil.ToFloat64(e.svc.m.transfers.WithLabelValues(string(status), string(reason)))
}

func (e *env) duplicatesMetric() float64 { return testutil.ToFloat64(e.svc.m.duplicates) }
