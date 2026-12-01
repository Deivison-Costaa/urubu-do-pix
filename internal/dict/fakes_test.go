package dict

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/ratelimit"
)

// ---------------------------------------------------------------- fakeStore

type fakeRow struct {
	entry   contracts.KeyEntry
	ownerID string
}

// fakeStore é um Store em memória com a mesma semântica do PgStore.
type fakeStore struct {
	mu   sync.Mutex
	rows map[string]fakeRow
	err  error // quando não nulo, toda operação falha com ele

	registerCalls, getCalls, deleteCalls int
}

func newFakeStore() *fakeStore { return &fakeStore{rows: map[string]fakeRow{}} }

func (s *fakeStore) put(e contracts.KeyEntry, ownerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[e.Key] = fakeRow{entry: e, ownerID: ownerID}
}

func (s *fakeStore) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.rows[key]
	return ok
}

func (s *fakeStore) Register(_ context.Context, key string, req contracts.RegisterKeyRequest) (contracts.KeyEntry, RegisterOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registerCalls++
	if s.err != nil {
		return contracts.KeyEntry{}, 0, s.err
	}
	row, ok := s.rows[key]
	if !ok {
		e := contracts.KeyEntry{
			Key: key, KeyType: req.KeyType, ISPB: req.ISPB, Account: req.Account,
			OwnerName: req.OwnerName, CreatedAt: time.Now().UTC(),
		}
		s.rows[key] = fakeRow{entry: e, ownerID: req.OwnerID}
		return e, RegisterCreated, nil
	}
	if row.entry.ISPB != req.ISPB || row.entry.Account != req.Account || row.ownerID != req.OwnerID {
		return row.entry, RegisterConflict, nil
	}
	row.entry.OwnerName = req.OwnerName
	s.rows[key] = row
	return row.entry, RegisterUnchanged, nil
}

func (s *fakeStore) Get(_ context.Context, key string) (contracts.KeyEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getCalls++
	if s.err != nil {
		return contracts.KeyEntry{}, s.err
	}
	row, ok := s.rows[key]
	if !ok {
		return contracts.KeyEntry{}, ErrNotFound
	}
	return row.entry, nil
}

func (s *fakeStore) Delete(_ context.Context, key, ownerISPB string) (DeleteOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteCalls++
	if s.err != nil {
		return 0, s.err
	}
	row, ok := s.rows[key]
	if !ok {
		return DeleteNotFound, nil
	}
	if ownerISPB != "" && row.entry.ISPB != ownerISPB {
		return DeleteNotOwner, nil
	}
	delete(s.rows, key)
	return DeleteDone, nil
}

// ---------------------------------------------------------------- fakeCache

// fakeCache é um Cache em memória que registra o que recebeu.
type fakeCache struct {
	mu      sync.Mutex
	entries map[string]contracts.KeyEntry

	getErr, setErr, delErr error

	getCalls, setCalls int
	deleted            []string
}

func newFakeCache() *fakeCache { return &fakeCache{entries: map[string]contracts.KeyEntry{}} }

func (c *fakeCache) Get(_ context.Context, key string) (contracts.KeyEntry, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getCalls++
	if c.getErr != nil {
		return contracts.KeyEntry{}, false, c.getErr
	}
	e, ok := c.entries[key]
	return e, ok, nil
}

func (c *fakeCache) Set(_ context.Context, e contracts.KeyEntry) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setCalls++
	if c.setErr != nil {
		return c.setErr
	}
	c.entries[e.Key] = e
	return nil
}

func (c *fakeCache) Delete(_ context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleted = append(c.deleted, key)
	if c.delErr != nil {
		return c.delErr
	}
	delete(c.entries, key)
	return nil
}

func (c *fakeCache) has(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.entries[key]
	return ok
}

// ---------------------------------------------------------------- fakeLimiter

// bucketCall é uma chamada Take ou Penalize registrada.
type bucketCall struct {
	key              string
	cost, burst, rps float64
}

// fakeLimiter registra as chamadas e decide o resultado de cada Take com takeFn
// (padrão: sempre permite).
type fakeLimiter struct {
	mu        sync.Mutex
	takes     []bucketCall
	penalties []bucketCall

	takeFn      func(key string) (ratelimit.Result, error)
	penalizeErr error
}

func (l *fakeLimiter) Take(_ context.Context, key string, cost, burst, rps float64) (ratelimit.Result, error) {
	l.mu.Lock()
	l.takes = append(l.takes, bucketCall{key, cost, burst, rps})
	fn := l.takeFn
	l.mu.Unlock()
	if fn != nil {
		return fn(key)
	}
	return ratelimit.Result{Allowed: true, Remaining: burst - cost}, nil
}

func (l *fakeLimiter) Penalize(_ context.Context, key string, cost, burst, rps float64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.penalties = append(l.penalties, bucketCall{key, cost, burst, rps})
	return l.penalizeErr
}

func (l *fakeLimiter) takeKeys() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	keys := make([]string, len(l.takes))
	for i, c := range l.takes {
		keys[i] = c.key
	}
	return keys
}

var errRedisDown = errors.New("dial tcp: connection refused")
