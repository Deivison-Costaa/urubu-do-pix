package psp

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/outbox"
)

// Store é o que a API pública precisa do banco. A interface existe para os
// testes unitários do fluxo do POST rodarem com um falso em memória; a
// implementação de verdade é o PGStore, coberta pelos testes de integração.
//
// Todas as escritas de dinheiro estão aqui, cada uma numa única transação.
type Store interface {
	AccountByOwner(ctx context.Context, ownerID string) (Account, error)
	// FindPayment procura pelo par (conta pagadora, Idempotency-Key).
	FindPayment(ctx context.Context, payerAccount, idempotencyKey string) (Payment, error)
	// GetPayment procura um pagamento pelo EndToEndID, só se for da conta.
	GetPayment(ctx context.Context, payerAccount, endToEndID string) (Payment, error)

	// RecordRejected grava um pagamento REJECTED (nada é debitado).
	RecordRejected(ctx context.Context, p Payment) (CreateResult, error)
	// CreateExternal debita o pagador, cria o pagamento PENDING e enfileira a
	// PaymentOrder na outbox, tudo na mesma transação. Saldo insuficiente grava
	// REJECTED INSUFFICIENT_FUNDS.
	CreateExternal(ctx context.Context, p Payment, payer Account) (CreateResult, error)
	// CreateInternal move o dinheiro entre duas contas do mesmo PSP e grava o
	// pagamento COMPLETED (internal), numa transação só.
	CreateInternal(ctx context.Context, p Payment, payer Account) (CreateResult, error)

	AccountView(ctx context.Context, ownerID string) (contracts.AccountView, error)
	Statement(ctx context.Context, accountID string, limit int) ([]contracts.StatementEntry, error)
}

// PGStore implementa Store sobre o PostgreSQL do PSP.
type PGStore struct {
	pool   *pgxpool.Pool
	ispb   string
	source string // campo Source dos envelopes (psp-a)
}

// NewPGStore cria o Store do PSP de ISPB ispb; source identifica o serviço nos
// envelopes que ele produz.
func NewPGStore(pool *pgxpool.Pool, ispb, source string) *PGStore {
	return &PGStore{pool: pool, ispb: ispb, source: source}
}

var _ Store = (*PGStore)(nil)

// rowQuerier é o pedaço comum de *pgxpool.Pool e pgx.Tx de que as consultas
// de leitura precisam, para servirem dentro e fora de uma transação.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ---------------------------------------------------------------- leituras

func (s *PGStore) AccountByOwner(ctx context.Context, ownerID string) (Account, error) {
	var a Account
	err := s.pool.QueryRow(ctx,
		`SELECT account_id, owner_id, owner_name, balance_cents FROM accounts WHERE owner_id = $1`,
		ownerID).Scan(&a.ID, &a.OwnerID, &a.OwnerName, &a.BalanceCents)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	if err != nil {
		return Account{}, fmt.Errorf("select account by owner: %w", err)
	}
	return a, nil
}

// paymentColumns lista as colunas na ordem de scanPayment. Os textos opcionais
// vêm com COALESCE para que NULL vire "" sem precisar de ponteiros.
const paymentColumns = `end_to_end_id, idempotency_key, payer_account,
	COALESCE(payee_ispb, ''), COALESCE(payee_account, ''), COALESCE(payee_name, ''), COALESCE(pix_key, ''),
	amount_cents, COALESCE(description, ''), status, COALESCE(reason, ''), internal,
	fraud_score, fraud_fallback, created_at, updated_at, completed_at`

func scanPayment(row pgx.Row) (Payment, error) {
	var (
		p              Payment
		status, reason string
	)
	err := row.Scan(&p.EndToEndID, &p.IdempotencyKey, &p.PayerAccount,
		&p.PayeeISPB, &p.PayeeAccount, &p.PayeeName, &p.PixKey,
		&p.AmountCents, &p.Description, &status, &reason, &p.Internal,
		&p.FraudScore, &p.FraudFallback, &p.CreatedAt, &p.UpdatedAt, &p.CompletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Payment{}, ErrNotFound
	}
	if err != nil {
		return Payment{}, fmt.Errorf("scan payment: %w", err)
	}
	p.Status = contracts.PaymentStatus(status)
	p.Reason = contracts.RejectReason(reason)
	return p, nil
}

func findPayment(ctx context.Context, q rowQuerier, payerAccount, idempotencyKey string) (Payment, error) {
	return scanPayment(q.QueryRow(ctx,
		`SELECT `+paymentColumns+` FROM payments WHERE payer_account = $1 AND idempotency_key = $2`,
		payerAccount, idempotencyKey))
}

func (s *PGStore) FindPayment(ctx context.Context, payerAccount, idempotencyKey string) (Payment, error) {
	return findPayment(ctx, s.pool, payerAccount, idempotencyKey)
}

func (s *PGStore) GetPayment(ctx context.Context, payerAccount, endToEndID string) (Payment, error) {
	return scanPayment(s.pool.QueryRow(ctx,
		`SELECT `+paymentColumns+` FROM payments WHERE end_to_end_id = $1 AND payer_account = $2`,
		endToEndID, payerAccount))
}

func (s *PGStore) AccountView(ctx context.Context, ownerID string) (contracts.AccountView, error) {
	v := contracts.AccountView{ISPB: s.ispb, PixKeys: []string{}}
	err := s.pool.QueryRow(ctx,
		`SELECT account_id, owner_id, owner_name, balance_cents FROM accounts WHERE owner_id = $1`,
		ownerID).Scan(&v.AccountID, &v.OwnerID, &v.OwnerName, &v.BalanceCents)
	if errors.Is(err, pgx.ErrNoRows) {
		return contracts.AccountView{}, ErrNotFound
	}
	if err != nil {
		return contracts.AccountView{}, fmt.Errorf("select account view: %w", err)
	}
	rows, err := s.pool.Query(ctx, `SELECT key FROM pix_keys WHERE account_id = $1 ORDER BY key`, v.AccountID)
	if err != nil {
		return contracts.AccountView{}, fmt.Errorf("select pix keys: %w", err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return contracts.AccountView{}, fmt.Errorf("collect pix keys: %w", err)
	}
	v.PixKeys = append(v.PixKeys, keys...)
	return v, nil
}

func (s *PGStore) Statement(ctx context.Context, accountID string, limit int) ([]contracts.StatementEntry, error) {
	// O índice (account_id, id desc) serve exatamente esta consulta.
	rows, err := s.pool.Query(ctx,
		`SELECT COALESCE(end_to_end_id, ''), delta_cents, kind, created_at
		   FROM ledger_entries WHERE account_id = $1 ORDER BY id DESC LIMIT $2`,
		accountID, limit)
	if err != nil {
		return nil, fmt.Errorf("select statement: %w", err)
	}
	entries, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (contracts.StatementEntry, error) {
		var e contracts.StatementEntry
		err := row.Scan(&e.EndToEndID, &e.DeltaCents, &e.Kind, &e.CreatedAt)
		e.CreatedAt = e.CreatedAt.UTC()
		return e, err
	})
	if err != nil {
		return nil, fmt.Errorf("collect statement: %w", err)
	}
	if entries == nil {
		entries = []contracts.StatementEntry{}
	}
	return entries, nil
}

// ---------------------------------------------------------------- escritas

// insertPaymentSQL grava o pagamento. ON CONFLICT DO NOTHING no par
// (payer_account, idempotency_key) é o coração da idempotência: se outra
// requisição com a mesma chave já gravou (ou está gravando, e ainda não deu
// COMMIT), este INSERT não faz nada e RowsAffected volta 0. O PostgreSQL espera
// o desfecho da transação concorrente antes de decidir, então não há janela em
// que as duas gravem.
const insertPaymentSQL = `
INSERT INTO payments (end_to_end_id, idempotency_key, payer_account, payee_ispb, payee_account, payee_name,
                      pix_key, amount_cents, description, status, reason, internal, fraud_score,
                      fraud_fallback, created_at, updated_at, completed_at)
VALUES ($1, $2, $3, NULLIF($4::text, ''), NULLIF($5::text, ''), NULLIF($6::text, ''),
        NULLIF($7::text, ''), $8, NULLIF($9::text, ''), $10, NULLIF($11::text, ''), $12, $13,
        $14, $15, $16, $17)
ON CONFLICT (payer_account, idempotency_key) DO NOTHING`

// insertPayment devolve false quando a Idempotency-Key já tinha um pagamento.
func insertPayment(ctx context.Context, tx pgx.Tx, p Payment) (bool, error) {
	tag, err := tx.Exec(ctx, insertPaymentSQL,
		p.EndToEndID, p.IdempotencyKey, p.PayerAccount, p.PayeeISPB, p.PayeeAccount, p.PayeeName,
		p.PixKey, p.AmountCents, p.Description, string(p.Status), string(p.Reason), p.Internal, p.FraudScore,
		p.FraudFallback, p.CreatedAt, p.UpdatedAt, p.CompletedAt)
	if err != nil {
		return false, fmt.Errorf("insert payment %s: %w", p.EndToEndID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// lockBalance trava a linha da conta (SELECT ... FOR UPDATE) até o fim da
// transação e devolve o saldo. Enquanto o lock estiver preso, nenhuma outra
// transação consegue debitar ou creditar a conta: é o que impede que 50
// débitos simultâneos leiam o mesmo saldo e gastem o mesmo dinheiro.
func lockBalance(ctx context.Context, tx pgx.Tx, accountID string) (int64, error) {
	var balance int64
	err := tx.QueryRow(ctx,
		`SELECT balance_cents FROM accounts WHERE account_id = $1 FOR UPDATE`, accountID).Scan(&balance)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("lock account %s: %w", accountID, err)
	}
	return balance, nil
}

// applyDelta soma delta ao saldo e grava o lançamento correspondente, sempre
// juntos: é a única forma de mexer em saldo neste serviço. A conta já deve
// estar travada pela transação (ou ser atualizada numa única instrução).
func applyDelta(ctx context.Context, tx pgx.Tx, accountID, endToEndID string, delta int64, kind string) error {
	tag, err := tx.Exec(ctx,
		`UPDATE accounts SET balance_cents = balance_cents + $1, updated_at = now() WHERE account_id = $2`,
		delta, accountID)
	if err != nil {
		return fmt.Errorf("update balance of %s: %w", accountID, err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("update balance of %s: %w", accountID, ErrNotFound)
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO ledger_entries (account_id, end_to_end_id, delta_cents, kind)
		 VALUES ($1, NULLIF($2::text, ''), $3, $4)`,
		accountID, endToEndID, delta, kind)
	if err != nil {
		return fmt.Errorf("insert ledger entry for %s: %w", accountID, err)
	}
	return nil
}

func (s *PGStore) RecordRejected(ctx context.Context, p Payment) (CreateResult, error) {
	p.Status = contracts.PaymentRejected
	p.CompletedAt = nil

	var res CreateResult
	err := db.WithTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		res = CreateResult{}
		inserted, err := insertPayment(ctx, tx, p)
		if err != nil {
			return err
		}
		if inserted {
			res = CreateResult{Payment: p, Created: true}
			return nil
		}
		// Perdemos a corrida da idempotência: devolve o pagamento vencedor.
		existing, err := findPayment(ctx, tx, p.PayerAccount, p.IdempotencyKey)
		if err != nil {
			return fmt.Errorf("find winning payment: %w", err)
		}
		res = CreateResult{Payment: existing}
		return nil
	})
	return res, err
}

func (s *PGStore) CreateExternal(ctx context.Context, p Payment, payer Account) (CreateResult, error) {
	var res CreateResult
	err := db.WithTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		// WithTx pode repetir esta função (deadlock/serialização): começa do zero,
		// inclusive com uma cópia nova do pagamento (p := p).
		res = CreateResult{}
		p := p

		// 1. Trava a conta. Daqui em diante este é o ÚNICO tx mexendo no saldo.
		balance, err := lockBalance(ctx, tx, p.PayerAccount)
		if err != nil {
			return err
		}

		// 2. Decide o estado: saldo insuficiente vira uma recusa registrada.
		p.Status = contracts.PaymentPending
		p.Reason = ""
		p.CompletedAt = nil
		insufficient := balance < p.AmountCents
		if insufficient {
			p = p.rejected(contracts.ReasonInsufficientFunds)
		}

		// 3. Grava o pagamento ANTES de mexer no saldo. Se a Idempotency-Key já
		// tinha dono, nada foi alterado ainda: basta devolver o vencedor e
		// terminar a transação vazia. Gravar primeiro evita fazer (e desfazer)
		// um débito à toa.
		inserted, err := insertPayment(ctx, tx, p)
		if err != nil {
			return err
		}
		if !inserted {
			existing, err := findPayment(ctx, tx, p.PayerAccount, p.IdempotencyKey)
			if err != nil {
				return fmt.Errorf("find winning payment: %w", err)
			}
			res = CreateResult{Payment: existing}
			return nil
		}
		if insufficient {
			res = CreateResult{Payment: p, Created: true}
			return nil
		}

		// 4. Débito + lançamento. O CHECK (balance_cents >= 0) é a rede de
		// segurança caso algum dia esta checagem de saldo seja esquecida.
		if err := applyDelta(ctx, tx, p.PayerAccount, p.EndToEndID, -p.AmountCents, "DEBIT"); err != nil {
			return err
		}

		// 5. Transactional Outbox: a ordem para o SPI nasce na MESMA transação
		// do débito. Ou débito e ordem existem juntos, ou nenhum dos dois; o
		// relay publica no Kafka depois, quantas vezes for preciso.
		order := contracts.PaymentOrder{
			EndToEndID:   p.EndToEndID,
			PayerISPB:    s.ispb,
			PayerAccount: p.PayerAccount,
			PayerName:    payer.OwnerName,
			PayeeISPB:    p.PayeeISPB,
			PayeeAccount: p.PayeeAccount,
			PixKey:       p.PixKey,
			AmountCents:  p.AmountCents,
			Description:  p.Description,
			CreatedAt:    p.CreatedAt,
		}
		env, err := contracts.NewEnvelope(contracts.MsgPaymentOrder, p.EndToEndID, s.source, order)
		if err != nil {
			return err
		}
		if err := outbox.EnqueueEnvelope(ctx, tx, contracts.TopicOrders, env); err != nil {
			return err
		}
		res = CreateResult{Payment: p, Created: true}
		return nil
	})
	return res, err
}

func (s *PGStore) CreateInternal(ctx context.Context, p Payment, payer Account) (CreateResult, error) {
	if p.PayeeAccount == p.PayerAccount {
		return CreateResult{}, errors.New("internal transfer to the same account")
	}
	p.Internal = true

	var res CreateResult
	err := db.WithTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		res = CreateResult{}
		p := p // cópia por tentativa: WithTx pode repetir esta função

		// Trava as DUAS contas em ordem crescente de account_id. Se duas
		// transferências cruzadas (A->B e B->A) travassem na ordem em que
		// aparecem, cada uma seguraria uma conta esperando a outra: deadlock.
		// Com uma ordem global todas disputam a menor conta primeiro e só a
		// vencedora avança.
		first, second := p.PayerAccount, p.PayeeAccount
		if first > second {
			first, second = second, first
		}
		balances := make(map[string]int64, 2)
		missing := ""
		for _, id := range []string{first, second} {
			balance, err := lockBalance(ctx, tx, id)
			if errors.Is(err, ErrNotFound) {
				missing = id
				continue
			}
			if err != nil {
				return err
			}
			balances[id] = balance
		}

		p.Status = contracts.PaymentCompleted
		p.Reason = ""
		p.CompletedAt = &p.CreatedAt
		rejectReason := contracts.RejectReason("")
		switch {
		case missing != "":
			// O DICT apontou para uma conta que não existe aqui.
			rejectReason = contracts.ReasonAccountNotFound
		case balances[p.PayerAccount] < p.AmountCents:
			rejectReason = contracts.ReasonInsufficientFunds
		}
		if rejectReason != "" {
			p = p.rejected(rejectReason)
		}

		inserted, err := insertPayment(ctx, tx, p)
		if err != nil {
			return err
		}
		if !inserted {
			existing, err := findPayment(ctx, tx, p.PayerAccount, p.IdempotencyKey)
			if err != nil {
				return fmt.Errorf("find winning payment: %w", err)
			}
			res = CreateResult{Payment: existing}
			return nil
		}
		if rejectReason != "" {
			res = CreateResult{Payment: p, Created: true}
			return nil
		}

		if err := applyDelta(ctx, tx, p.PayerAccount, p.EndToEndID, -p.AmountCents, "DEBIT"); err != nil {
			return err
		}
		if err := applyDelta(ctx, tx, p.PayeeAccount, p.EndToEndID, p.AmountCents, "CREDIT"); err != nil {
			return err
		}
		res = CreateResult{Payment: p, Created: true}
		return nil
	})
	return res, err
}
