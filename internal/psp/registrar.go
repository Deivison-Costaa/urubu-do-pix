package psp

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// Cadência do registrador de chaves.
const (
	registerFastInterval = 2 * time.Second  // enquanto sobrar chave sem registrar
	registerSlowInterval = 30 * time.Second // tudo registrado: só vigia chaves novas
	registerBatchSize    = 200              // chaves por rodada
	registerConcurrency  = 8                // PUTs simultâneos no DICT
)

// KeyRegistrar registra no DICT as chaves Pix do PSP, em segundo plano.
//
// O PSP sobe ao mesmo tempo que o DICT (e antes dele, às vezes), então o
// registro não pode ser uma chamada que "tem que dar certo na subida". Em vez
// disso o estado vive no banco (pix_keys.registered_at) e este laço tenta até
// não sobrar nada. É seguro repetir: o PUT do DICT é idempotente.
type KeyRegistrar struct {
	pool     *pgxpool.Pool
	dict     *DictClient
	ispb     string
	log      *slog.Logger
	fastWait time.Duration
	slowWait time.Duration
}

// NewKeyRegistrar cria o registrador das chaves do PSP de ISPB ispb.
func NewKeyRegistrar(pool *pgxpool.Pool, dict *DictClient, ispb string, logger *slog.Logger) *KeyRegistrar {
	if logger == nil {
		logger = slog.Default()
	}
	return &KeyRegistrar{
		pool:     pool,
		dict:     dict,
		ispb:     ispb,
		log:      logger.With("component", "key-registrar"),
		fastWait: registerFastInterval,
		slowWait: registerSlowInterval,
	}
}

// Run registra chaves até ctx ser cancelado. A cada 2s enquanto restar alguma
// chave pendente; depois, a cada 30s.
func (r *KeyRegistrar) Run(ctx context.Context) error {
	for {
		pending, err := r.RegisterPending(ctx)
		if err != nil && ctx.Err() == nil {
			r.log.Warn("registering pix keys failed, will retry", "error", err.Error())
		}
		wait := r.slowWait
		if err != nil || pending > 0 {
			wait = r.fastWait
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

type pendingKey struct {
	key, keyType, account, ownerID, ownerName string
}

// RegisterPending faz uma rodada: tenta registrar as chaves pendentes e
// devolve quantas ainda restam (sem contar as que deram conflito).
func (r *KeyRegistrar) RegisterPending(ctx context.Context) (int, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT k.key, k.key_type, k.account_id, a.owner_id, a.owner_name
		  FROM pix_keys k JOIN accounts a ON a.account_id = k.account_id
		 WHERE k.registered_at IS NULL AND NOT k.dict_conflict
		 ORDER BY k.key
		 LIMIT $1`, registerBatchSize)
	if err != nil {
		return 0, fmt.Errorf("select pending pix keys: %w", err)
	}
	batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (pendingKey, error) {
		var k pendingKey
		err := row.Scan(&k.key, &k.keyType, &k.account, &k.ownerID, &k.ownerName)
		return k, err
	})
	if err != nil {
		return 0, fmt.Errorf("collect pending pix keys: %w", err)
	}
	if len(batch) == 0 {
		return 0, nil
	}

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		failed   int
		firstErr error
		slots    = make(chan struct{}, registerConcurrency)
	)
	for _, k := range batch {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if err := r.registerOne(ctx, k); err != nil {
				mu.Lock()
				failed++
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	if failed > 0 {
		// Um único log por rodada: com o DICT fora do ar, 50 linhas a cada 2s
		// só atrapalhariam.
		r.log.Warn("some pix keys could not be registered yet",
			"failed", failed, "batch", len(batch), "first_error", firstErr.Error())
	}
	return r.countPending(ctx)
}

// registerOne registra uma chave e grava o desfecho no banco.
func (r *KeyRegistrar) registerOne(ctx context.Context, k pendingKey) error {
	result, err := r.dict.Register(ctx, k.key, contracts.RegisterKeyRequest{
		KeyType:   contracts.KeyType(k.keyType),
		ISPB:      r.ispb,
		Account:   k.account,
		OwnerID:   k.ownerID,
		OwnerName: k.ownerName,
	})
	if err != nil {
		return err // rede, 5xx, 429...: fica pendente para a próxima rodada
	}

	switch result {
	case RegisterConflict:
		// A chave é de outra conta: insistir não adianta. Marca como conflito
		// para o registrador (e a readiness) seguirem em frente, e grita no log.
		r.log.Error("pix key already registered to another account in dict", "key", k.key, "account", k.account)
		_, err = r.pool.Exec(ctx, `UPDATE pix_keys SET dict_conflict = true WHERE key = $1`, k.key)
	default:
		_, err = r.pool.Exec(ctx, `UPDATE pix_keys SET registered_at = now() WHERE key = $1`, k.key)
	}
	if err != nil {
		return fmt.Errorf("record dict result for %s: %w", k.key, err)
	}
	return nil
}

func (r *KeyRegistrar) countPending(ctx context.Context) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx,
		`SELECT count(*) FROM pix_keys WHERE registered_at IS NULL AND NOT dict_conflict`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count pending pix keys: %w", err)
	}
	return n, nil
}

// CheckRegistered é a verificação de readiness "chaves registradas no DICT":
// falha enquanto houver chave pendente. Assim o `docker compose up --wait` só
// libera quando o banco de chaves do DICT já conhece todos os clientes.
func (r *KeyRegistrar) CheckRegistered(ctx context.Context) error {
	n, err := r.countPending(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%d pix keys not registered in dict yet", n)
	}
	return nil
}
