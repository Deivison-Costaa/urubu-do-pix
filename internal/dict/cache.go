package dict

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// cacheKeyPrefix prefixa as chaves de cache no Redis: "dict:key:<chave pix>".
const cacheKeyPrefix = "dict:key:"

// Cache é o cache-aside das consultas. Só entradas existentes são guardadas
// (não há cache negativo).
type Cache interface {
	// Get devolve a entrada em cache; found=false é um miss, sem erro.
	Get(ctx context.Context, key string) (entry contracts.KeyEntry, found bool, err error)
	// Set guarda a entrada pelo TTL configurado.
	Set(ctx context.Context, entry contracts.KeyEntry) error
	// Delete invalida a chave.
	Delete(ctx context.Context, key string) error
}

// RedisCache implementa Cache sobre o Redis.
type RedisCache struct {
	client redis.Cmdable
	ttl    time.Duration
	guard  *redisGuard
}

// NewRedisCache cria um Cache com entradas válidas por ttl.
func NewRedisCache(client redis.Cmdable, ttl time.Duration, guard *redisGuard) *RedisCache {
	if guard == nil {
		guard = newRedisGuard()
	}
	return &RedisCache{client: client, ttl: ttl, guard: guard}
}

func cacheKey(key string) string { return cacheKeyPrefix + key }

func (c *RedisCache) Get(ctx context.Context, key string) (contracts.KeyEntry, bool, error) {
	var (
		raw   []byte
		found bool
	)
	err := c.guard.call(ctx, func(ctx context.Context) error {
		b, err := c.client.Get(ctx, cacheKey(key)).Bytes()
		if errors.Is(err, redis.Nil) {
			return nil // miss não é falha
		}
		raw, found = b, err == nil
		return err
	})
	if err != nil {
		return contracts.KeyEntry{}, false, fmt.Errorf("cache get: %w", err)
	}
	if !found {
		return contracts.KeyEntry{}, false, nil
	}
	var entry contracts.KeyEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		// Valor corrompido: quem chama trata como miss e o Set seguinte sobrescreve.
		return contracts.KeyEntry{}, false, fmt.Errorf("cache decode: %w", err)
	}
	return entry, true, nil
}

func (c *RedisCache) Set(ctx context.Context, entry contracts.KeyEntry) error {
	raw, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("cache encode: %w", err)
	}
	err = c.guard.call(ctx, func(ctx context.Context) error {
		return c.client.Set(ctx, cacheKey(entry.Key), raw, c.ttl).Err()
	})
	if err != nil {
		return fmt.Errorf("cache set: %w", err)
	}
	return nil
}

func (c *RedisCache) Delete(ctx context.Context, key string) error {
	err := c.guard.call(ctx, func(ctx context.Context) error {
		return c.client.Del(ctx, cacheKey(key)).Err()
	})
	if err != nil {
		return fmt.Errorf("cache delete: %w", err)
	}
	return nil
}
