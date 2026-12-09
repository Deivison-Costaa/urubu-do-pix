package psp

import (
	"context"
	"sync"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// testConfig devolve a configuração de um PSP de teste (psp-a, ISPB 00000001).
func testConfig() Config {
	p, _ := contracts.ParticipantByISPB("00000001")
	return Config{
		ISPB:                    p.ISPB,
		Participant:             p,
		SeedAccounts:            50,
		SeedBalanceCents:        1_000_000,
		AntifraudeTimeout:       300 * time.Millisecond,
		AntifraudeHedgeDelay:    80 * time.Millisecond,
		FraudFallbackLimitCents: 100_000,
	}
}

// ---------------------------------------------------------------- DICT falso

type fakeDict struct {
	mu      sync.Mutex
	entries map[string]contracts.KeyEntry // chave -> vínculo
	err     error                         // se não nulo, toda consulta falha com ele
	calls   int
	payers  []string // X-Payer-Id recebido em cada consulta
}

func (f *fakeDict) Resolve(_ context.Context, key, payerID string) (contracts.KeyEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.payers = append(f.payers, payerID)
	if f.err != nil {
		return contracts.KeyEntry{}, f.err
	}
	e, ok := f.entries[key]
	if !ok {
		return contracts.KeyEntry{}, ErrKeyNotFound
	}
	return e, nil
}

func (f *fakeDict) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// ---------------------------------------------------------------- antifraude falso

type fakeFraud struct {
	mu    sync.Mutex
	resp  contracts.ScoreResponse
	err   error
	calls int
	last  contracts.ScoreRequest
}

func (f *fakeFraud) Score(_ context.Context, req contracts.ScoreRequest) (contracts.ScoreResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.last = req
	if f.err != nil {
		return contracts.ScoreResponse{}, f.err
	}
	resp := f.resp
	resp.EndToEndID = req.EndToEndID
	return resp, nil
}

func (f *fakeFraud) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func approve(score int) contracts.ScoreResponse {
	return contracts.ScoreResponse{Score: score, Decision: contracts.FraudApprove, ModelVersion: "v1"}
}

// ---------------------------------------------------------------- Store falso

// fakeStore é um Store em memória com as mesmas regras do PGStore (idempotência
// por (conta, chave), saldo, status), para testar o fluxo do POST sem banco.
// Os métodos não usados pelos testes (AccountView, Statement) ficam por conta
// do campo Store embutido: chamá-los sem definir o teste dá pânico de propósito.
type fakeStore struct {
	Store

	mu         sync.Mutex
	accounts   map[string]*Account // por owner_id
	payments   []Payment
	orders     int // PaymentOrders enfileiradas
	statements map[string][]contracts.StatementEntry
	lastLimit  int
}

func newFakeStore(accounts ...Account) *fakeStore {
	s := &fakeStore{accounts: map[string]*Account{}, statements: map[string][]contracts.StatementEntry{}}
	for _, a := range accounts {
		a := a
		s.accounts[a.OwnerID] = &a
	}
	return s
}

func (s *fakeStore) byID(id string) *Account {
	for _, a := range s.accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

func (s *fakeStore) balance(owner string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accounts[owner].BalanceCents
}

func (s *fakeStore) paymentCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.payments)
}

func (s *fakeStore) AccountByOwner(_ context.Context, ownerID string) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.accounts[ownerID]
	if !ok {
		return Account{}, ErrNotFound
	}
	return *a, nil
}

func (s *fakeStore) findLocked(payer, key string) (Payment, bool) {
	for _, p := range s.payments {
		if p.PayerAccount == payer && p.IdempotencyKey == key {
			return p, true
		}
	}
	return Payment{}, false
}

func (s *fakeStore) FindPayment(_ context.Context, payer, key string) (Payment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.findLocked(payer, key); ok {
		return p, nil
	}
	return Payment{}, ErrNotFound
}

func (s *fakeStore) GetPayment(_ context.Context, payer, e2e string) (Payment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.payments {
		if p.EndToEndID == e2e && p.PayerAccount == payer {
			return p, nil
		}
	}
	return Payment{}, ErrNotFound
}

func (s *fakeStore) RecordRejected(_ context.Context, p Payment) (CreateResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.findLocked(p.PayerAccount, p.IdempotencyKey); ok {
		return CreateResult{Payment: old}, nil
	}
	p.Status = contracts.PaymentRejected
	s.payments = append(s.payments, p)
	return CreateResult{Payment: p, Created: true}, nil
}

func (s *fakeStore) CreateExternal(_ context.Context, p Payment, payer Account) (CreateResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.findLocked(p.PayerAccount, p.IdempotencyKey); ok {
		return CreateResult{Payment: old}, nil
	}
	acct := s.byID(p.PayerAccount)
	if acct.BalanceCents < p.AmountCents {
		p = p.rejected(contracts.ReasonInsufficientFunds)
		s.payments = append(s.payments, p)
		return CreateResult{Payment: p, Created: true}, nil
	}
	acct.BalanceCents -= p.AmountCents
	p.Status = contracts.PaymentPending
	s.payments = append(s.payments, p)
	s.orders++
	return CreateResult{Payment: p, Created: true}, nil
}

func (s *fakeStore) CreateInternal(_ context.Context, p Payment, payer Account) (CreateResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.findLocked(p.PayerAccount, p.IdempotencyKey); ok {
		return CreateResult{Payment: old}, nil
	}
	p.Internal = true
	from, to := s.byID(p.PayerAccount), s.byID(p.PayeeAccount)
	switch {
	case to == nil:
		p = p.rejected(contracts.ReasonAccountNotFound)
	case from.BalanceCents < p.AmountCents:
		p = p.rejected(contracts.ReasonInsufficientFunds)
	default:
		from.BalanceCents -= p.AmountCents
		to.BalanceCents += p.AmountCents
		p.Status = contracts.PaymentCompleted
		now := p.CreatedAt
		p.CompletedAt = &now
	}
	s.payments = append(s.payments, p)
	return CreateResult{Payment: p, Created: true}, nil
}

func (s *fakeStore) Statement(_ context.Context, accountID string, limit int) ([]contracts.StatementEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastLimit = limit
	out := s.statements[accountID]
	if out == nil {
		out = []contracts.StatementEntry{}
	}
	return out, nil
}

func (s *fakeStore) AccountView(_ context.Context, ownerID string) (contracts.AccountView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.accounts[ownerID]
	if !ok {
		return contracts.AccountView{}, ErrNotFound
	}
	return contracts.AccountView{
		ISPB: "00000001", AccountID: a.ID, OwnerID: a.OwnerID, OwnerName: a.OwnerName,
		BalanceCents: a.BalanceCents, PixKeys: []string{a.OwnerID + "@urubu.pix"},
	}, nil
}
