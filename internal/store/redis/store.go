package redis

import (
	"context"

	"github.com/opendatahub-io/ai-metering-service/internal/store"
	"github.com/redis/go-redis/v9"
)

type RedisStore struct {
	client *redis.Client
}

func New(client *redis.Client) *RedisStore {
	return &RedisStore{client: client}
}

func wrapRedisError(err error, message string) store.StoreError {
	if err == nil {
		return nil
	}
	if err == redis.Nil {
		return store.NewErrNotFound(message)
	}
	return store.NewErrInternal(message, err)
}

func (r *RedisStore) SetKey(ctx context.Context, tenantID, key string, value string) store.StoreError {
	if err := r.client.Set(ctx, key, value, 0).Err(); err != nil {
		return store.NewErrInternal("set key", err)
	}
	return nil
}

func (r *RedisStore) SetKeyNX(ctx context.Context, tenantID, key string, value string) (bool, store.StoreError) {
	set, err := r.client.SetNX(ctx, key, value, 0).Result()
	if err != nil {
		return false, store.NewErrInternal("setnx key", err)
	}
	return set, nil
}

func (r *RedisStore) GetKey(ctx context.Context, tenantID, key string) (string, store.StoreError) {
	val, err := r.client.Get(ctx, key).Result()
	if err != nil {
		return "", wrapRedisError(err, "key not found")
	}
	return val, nil
}

func (r *RedisStore) DeleteKey(ctx context.Context, tenantID, key string) store.StoreError {
	if err := r.client.Del(ctx, key).Err(); err != nil {
		return store.NewErrInternal("delete key", err)
	}
	return nil
}

func (r *RedisStore) DecrKey(ctx context.Context, tenantID, key string, value int64) (int64, store.StoreError) {
	val, err := r.client.DecrBy(ctx, key, value).Result()
	if err != nil {
		return 0, store.NewErrInternal("decrement key", err)
	}
	return val, nil
}
