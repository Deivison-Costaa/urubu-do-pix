package dict

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/Deivison-Costaa/urubu-do-pix/pkg/db"
)

// ErrNotFound é devolvido por Store.Get quando a chave não existe.
var ErrNotFound = errors.New("key not found")

// RegisterOutcome é o resultado de Store.Register.
type RegisterOutcome int

const (
	// RegisterCreated: a chave não existia e foi criada (HTTP 201).
	RegisterCreated RegisterOutcome = iota + 1
	// RegisterUnchanged: a chave já existia com o mesmo vínculo (HTTP 200).
	RegisterUnchanged
	// RegisterConflict: a chave pertence a outro vínculo (HTTP 409).
	RegisterConflict
)

// DeleteOutcome é o resultado de Store.Delete.
type DeleteOutcome int

const (
	DeleteDone     DeleteOutcome = iota + 1 // removida
	DeleteNotFound                          // a chave não existe
	DeleteNotOwner                          // existe, mas é de outro ISPB
)

// Store é o armazenamento durável dos vínculos (Postgres em produção).
type Store interface {
	// Register cria o vínculo ou reconhece que ele já existe. Em
	// RegisterCreated e RegisterUnchanged devolve a entrada gravada; em
	// RegisterConflict devolve a entrada que já ocupa a chave.
	Register(ctx context.Context, key string, req contracts.RegisterKeyRequest) (contracts.KeyEntry, RegisterOutcome, error)
	// Get devolve a entrada da chave, ou ErrNotFound.
	Get(ctx context.Context, key string) (contracts.KeyEntry, error)
	// Delete remove a chave. ownerISPB, quando não vazio, restringe a remoção
	// ao dono da chave (DeleteNotOwner caso contrário); vazio remove de qualquer um.
	Delete(ctx context.Context, key, ownerISPB string) (DeleteOutcome, error)
}

// PgStore implementa Store sobre o PostgreSQL.
type PgStore struct {
	pool *pgxpool.Pool
}

// NewPgStore cria um Store que usa pool.
func NewPgStore(pool *pgxpool.Pool) *PgStore { return &PgStore{pool: pool} }

// registerAttempts limita as repetições de Register quando a linha em conflito
// some entre o INSERT e a leitura (remoção concorrente).
const registerAttempts = 3

var errRowVanished = errors.New("row vanished during register")

const (
	insertKeySQL = `INSERT INTO pix_keys (key, key_type, ispb, account, owner_id, owner_name)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (key) DO NOTHING
		RETURNING created_at`

	selectKeyForUpdateSQL = `SELECT key_type, ispb, account, owner_id, owner_name, created_at
		FROM pix_keys WHERE key = $1 FOR UPDATE`

	updateOwnerNameSQL = `UPDATE pix_keys SET owner_name = $2, updated_at = now() WHERE key = $1`

	selectKeySQL = `SELECT key, key_type, ispb, account, owner_name, created_at
		FROM pix_keys WHERE key = $1`
)

// Register é idempotente: repetir o mesmo vínculo devolve RegisterUnchanged.
// Se o vínculo é o mesmo mas o nome do titular mudou, o nome é atualizado.
func (s *PgStore) Register(ctx context.Context, key string, req contracts.RegisterKeyRequest) (contracts.KeyEntry, RegisterOutcome, error) {
	for range registerAttempts {
		var (
			entry   contracts.KeyEntry
			outcome RegisterOutcome
		)
		err := db.WithTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			entry, outcome, err = registerTx(ctx, tx, key, req)
			return err
		})
		if errors.Is(err, errRowVanished) {
			continue
		}
		if err != nil {
			return contracts.KeyEntry{}, 0, fmt.Errorf("register key: %w", err)
		}
		return entry, outcome, nil
	}
	return contracts.KeyEntry{}, 0, errors.New("register key: row kept disappearing during concurrent deletes")
}

func registerTx(ctx context.Context, tx pgx.Tx, key string, req contracts.RegisterKeyRequest) (contracts.KeyEntry, RegisterOutcome, error) {
	entry := contracts.KeyEntry{
		Key: key, KeyType: req.KeyType, ISPB: req.ISPB, Account: req.Account, OwnerName: req.OwnerName,
	}

	// Caminho comum: a chave é nova.
	err := tx.QueryRow(ctx, insertKeySQL,
		key, string(req.KeyType), req.ISPB, req.Account, req.OwnerID, req.OwnerName).Scan(&entry.CreatedAt)
	if err == nil {
		return entry, RegisterCreated, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return contracts.KeyEntry{}, 0, err
	}

	// A chave já existe: trava a linha e compara o vínculo.
	var (
		keyType, ispb, account, ownerID, ownerName string
		createdAt                                  time.Time
	)
	err = tx.QueryRow(ctx, selectKeyForUpdateSQL, key).
		Scan(&keyType, &ispb, &account, &ownerID, &ownerName, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return contracts.KeyEntry{}, 0, errRowVanished
	}
	if err != nil {
		return contracts.KeyEntry{}, 0, err
	}
	existing := contracts.KeyEntry{
		Key: key, KeyType: contracts.KeyType(keyType), ISPB: ispb, Account: account,
		OwnerName: ownerName, CreatedAt: createdAt,
	}
	if ispb != req.ISPB || account != req.Account || ownerID != req.OwnerID {
		return existing, RegisterConflict, nil
	}
	if ownerName != req.OwnerName {
		if _, err := tx.Exec(ctx, updateOwnerNameSQL, key, req.OwnerName); err != nil {
			return contracts.KeyEntry{}, 0, err
		}
		existing.OwnerName = req.OwnerName
	}
	return existing, RegisterUnchanged, nil
}

// Get devolve a entrada da chave ou ErrNotFound.
func (s *PgStore) Get(ctx context.Context, key string) (contracts.KeyEntry, error) {
	var (
		e       contracts.KeyEntry
		keyType string
	)
	err := s.pool.QueryRow(ctx, selectKeySQL, key).
		Scan(&e.Key, &keyType, &e.ISPB, &e.Account, &e.OwnerName, &e.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return contracts.KeyEntry{}, ErrNotFound
	}
	if err != nil {
		return contracts.KeyEntry{}, fmt.Errorf("get key: %w", err)
	}
	e.KeyType = contracts.KeyType(keyType)
	return e, nil
}

// Delete remove a chave, respeitando o dono quando ownerISPB não é vazio.
func (s *PgStore) Delete(ctx context.Context, key, ownerISPB string) (DeleteOutcome, error) {
	var outcome DeleteOutcome
	err := db.WithTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var ispb string
		err := tx.QueryRow(ctx, `SELECT ispb FROM pix_keys WHERE key = $1 FOR UPDATE`, key).Scan(&ispb)
		if errors.Is(err, pgx.ErrNoRows) {
			outcome = DeleteNotFound
			return nil
		}
		if err != nil {
			return err
		}
		if ownerISPB != "" && ispb != ownerISPB {
			outcome = DeleteNotOwner
			return nil
		}
		if _, err := tx.Exec(ctx, `DELETE FROM pix_keys WHERE key = $1`, key); err != nil {
			return err
		}
		outcome = DeleteDone
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("delete key: %w", err)
	}
	return outcome, nil
}
