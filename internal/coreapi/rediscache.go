package coreapi

// RedisCache Cache 接口的 go-redis 实现（控制面装配用）。
// 语义对齐：键不存在 → ErrCacheMiss（errors.Is 判定）；Lua 返回 false → ErrCacheMiss。

import (
	"context"
	"errors"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// RedisCache 适配 go-redis v9 客户端。
type RedisCache struct {
	R *goredis.Client
}

// NewRedisCache 包装已有客户端（生命周期由调用方管理）。
func NewRedisCache(r *goredis.Client) *RedisCache { return &RedisCache{R: r} }

// Get 键不存在返回 ErrCacheMiss。
func (c *RedisCache) Get(ctx context.Context, key string) (string, error) {
	v, err := c.R.Get(ctx, key).Result()
	if errors.Is(err, goredis.Nil) {
		return "", ErrCacheMiss
	}
	return v, err
}

// SetNX 原子占位（join token 签发路径）。
func (c *RedisCache) SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	return c.R.SetNX(ctx, key, value, ttl).Result()
}

// Eval 执行 Lua；Lua false（nil 回复）映射 ErrCacheMiss（token 一次性消费路径）。
func (c *RedisCache) Eval(ctx context.Context, script string, keys []string, args ...any) (any, error) {
	v, err := c.R.Eval(ctx, script, keys, args...).Result()
	if errors.Is(err, goredis.Nil) {
		return nil, ErrCacheMiss
	}
	return v, err
}
