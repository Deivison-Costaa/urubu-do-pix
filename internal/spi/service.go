package spi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/messaging"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/outbox"
)

const (
	// consumerName identifica o SPI na inbox (outbox.MarkProcessed) e é o
	// grupo de consumidores Kafka.
	consumerName = "spi"
	// source é o campo Source dos envelopes que o SPI produz.
	source = "spi"
)

// Service reúne a lógica de negócio do SPI. Todos os métodos que mudam estado
// fazem tudo (inbox, transferência, reservas, razão, outbox) numa única
// transação do banco: ou a mensagem foi processada por inteiro, ou nada
// aconteceu.
type Service struct {
	pool *pgxpool.Pool
	cfg  Config
	log  *slog.Logger
	m    *Metrics
	// shards é em quantos shards a reserva de cada participante é espalhada
	// (ReserveShards). Fica num campo, e não só na constante, para o benchmark
	// poder simular a reserva de uma linha só e comparar. Em produção é sempre
	// ReserveShards.
	shards int
}

// NewService cria o serviço. logger e m podem ser nil (logger padrão, métricas
// não expostas).
func NewService(pool *pgxpool.Pool, cfg Config, m *Metrics, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	if m == nil {
		m = NewMetrics(nil)
	}
	return &Service{pool: pool, cfg: cfg, log: logger, m: m, shards: ReserveShards}
}

// HandleMessage é o messaging.Handler do consumidor: decodifica o envelope e
// encaminha para o handler do tipo certo. Mensagem malformada, ou de tipo
// inesperado para o tópico, é irrecuperável (Permanent): vai direto para a DLQ.
func (s *Service) HandleMessage(ctx context.Context, msg messaging.Message) error {
	env, err := contracts.UnmarshalEnvelope(msg.Value)
	if err != nil {
		return messaging.Permanent(err)
	}
	switch {
	case msg.Topic == contracts.TopicOrders && env.Type == contracts.MsgPaymentOrder:
		return s.HandleOrder(ctx, env)
	case msg.Topic == contracts.TopicResponses && env.Type == contracts.MsgCreditResponse:
		return s.HandleResponse(ctx, env)
	default:
		return messaging.Permanent(fmt.Errorf("unexpected message type %q on topic %s", env.Type, msg.Topic))
	}
}

// runTx executa fn numa transação (com o retry de db.WithTx para deadlock e
// falha de serialização). fn recebe um effects limpo a cada tentativa; as
// métricas só são aplicadas se a transação for confirmada.
func (s *Service) runTx(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx, eff *effects) error) error {
	var eff effects
	err := db.WithTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		eff = effects{}
		return fn(ctx, tx, &eff)
	})
	if err != nil {
		return classifyError(err)
	}
	eff.apply(s.m)
	return nil
}

// classifyError marca como permanente o erro de dado do PostgreSQL (classe 22:
// caractere inválido, valor fora da faixa...). Repetir não resolve, e retry
// infinito travaria a partição inteira por causa de uma mensagem; ela vai para
// a DLQ para inspeção manual.
func classifyError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "22") {
		return messaging.Permanent(err)
	}
	return err
}

// markProcessed é o primeiro passo de todo handler: registra o message_id na
// inbox, dentro da transação. false = mensagem repetida (o handler retorna nil
// sem fazer nada).
func markProcessed(ctx context.Context, tx pgx.Tx, env contracts.Envelope) (bool, error) {
	return outbox.MarkProcessed(ctx, tx, consumerName, env.MessageID)
}

// enqueue grava na outbox, na transação do chamador, uma mensagem para o
// tópico do PSP ispb. A chave do registro é o EndToEndID.
func enqueue(ctx context.Context, tx pgx.Tx, ispb string, typ contracts.MessageType, endToEndID string, payload any) error {
	env, err := contracts.NewEnvelope(typ, endToEndID, source, payload)
	if err != nil {
		return err
	}
	return outbox.EnqueueEnvelope(ctx, tx, contracts.PSPTopic(ispb), env)
}

// notify enfileira um SettlementNotice para o PSP do papel indicado (pagador
// ou recebedor). Todos os campos da transferência vão preenchidos. Se o ISPB
// do destinatário não é um participante conhecido, não há para onde enviar e
// nada é feito.
func notify(ctx context.Context, tx pgx.Tx, t transfer, role contracts.Role, status contracts.TransferStatus, reason contracts.RejectReason, settledAt *time.Time) error {
	dest := t.PayerISPB
	if role == contracts.RolePayee {
		dest = t.PayeeISPB
	}
	if !isKnownParticipant(dest) {
		return nil
	}
	n := contracts.SettlementNotice{
		EndToEndID:     t.EndToEndID,
		Role:           role,
		Status:         status,
		Reason:         reason,
		PayerISPB:      t.PayerISPB,
		PayerAccount:   t.PayerAccount,
		PayeeISPB:      t.PayeeISPB,
		PayeeAccount:   t.PayeeAccount,
		AmountCents:    t.AmountCents,
		OrderCreatedAt: t.OrderCreatedAt.UTC(),
	}
	if settledAt != nil {
		at := settledAt.UTC()
		n.SettledAt = &at
	}
	return enqueue(ctx, tx, dest, contracts.MsgSettlementNotice, t.EndToEndID, n)
}

// notifyBoth avisa o pagador e o recebedor do mesmo desfecho.
func notifyBoth(ctx context.Context, tx pgx.Tx, t transfer, status contracts.TransferStatus, reason contracts.RejectReason, settledAt *time.Time) error {
	if err := notify(ctx, tx, t, contracts.RolePayer, status, reason, settledAt); err != nil {
		return err
	}
	return notify(ctx, tx, t, contracts.RolePayee, status, reason, settledAt)
}

// settle liquida a transferência (AWAITING_ACCEPT -> SETTLED): o valor que
// estava bloqueado vai para a reserva do recebedor (no shard do hash do
// EndToEndID). A linha da transferência já está travada pelo chamador. O
// crédito na reserva fica em deltas, aplicado pelo chamador no fim da transação.
func settle(ctx context.Context, tx pgx.Tx, t transfer, deltas *reserveDeltas, eff *effects) error {
	settledAt, err := finishTransfer(ctx, tx, t.EndToEndID, contracts.TransferSettled, "")
	if err != nil {
		return err
	}
	if err := addLedger(ctx, tx, t.EndToEndID, t.PayeeISPB, t.AmountCents, ledgerSettle); err != nil {
		return err
	}
	if err := notifyBoth(ctx, tx, t, contracts.TransferSettled, "", settledAt); err != nil {
		return err
	}
	deltas.add(t.PayeeISPB, t.EndToEndID, t.AmountCents)
	eff.transition(contracts.TransferSettled, "")
	return nil
}

// rejectHeld rejeita uma transferência que tem dinheiro bloqueado
// (AWAITING_ACCEPT -> REJECTED) e devolve o bloqueio à reserva do pagador
// (RELEASE), no mesmo shard de onde o HOLD o tirou. Serve à recusa do
// recebedor e ao estouro de prazo. Mesmo contrato de settle quanto a locks e a
// deltas.
func rejectHeld(ctx context.Context, tx pgx.Tx, t transfer, reason contracts.RejectReason, deltas *reserveDeltas, eff *effects) error {
	if _, err := finishTransfer(ctx, tx, t.EndToEndID, contracts.TransferRejected, reason); err != nil {
		return err
	}
	if err := addLedger(ctx, tx, t.EndToEndID, t.PayerISPB, t.AmountCents, ledgerRelease); err != nil {
		return err
	}
	if err := notifyBoth(ctx, tx, t, contracts.TransferRejected, reason, nil); err != nil {
		return err
	}
	deltas.add(t.PayerISPB, t.EndToEndID, t.AmountCents)
	eff.transition(contracts.TransferRejected, reason)
	return nil
}
