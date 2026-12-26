package redisclient

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

func opCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, DefaultOpTimeout)
}

func withJitter(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return 0
	}
	if ttl < 2*time.Second {
		return ttl
	}
	maxJitter := int64(ttl / 10)
	if maxJitter <= 0 {
		return ttl
	}
	jittered := ttl - time.Duration(rand.Int64N(maxJitter+1))
	if jittered < time.Second {
		return time.Second
	}
	return jittered
}

func warnRedisErr(op, key string, err error) {
	slog.Warn("Redis operation failed; failing open", "op", op, "key", key, "error", err)
}

// GetJSON reads and unmarshals a cached JSON payload, failing open on nil client, miss, or error.
func GetJSON[T any](ctx context.Context, c *Client, key string) (T, bool) {
	var zero T
	if c == nil || c.Raw() == nil || key == "" {
		return zero, false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	raw, err := c.Raw().Get(cctx, key).Bytes()
	if err != nil {
		if !errors.Is(err, goredis.Nil) {
			warnRedisErr("GET", key, err)
		}
		return zero, false
	}
	var out T
	if uErr := json.Unmarshal(raw, &out); uErr != nil {
		warnRedisErr("UNMARSHAL", key, uErr)
		return zero, false
	}
	return out, true
}

func setJSONInternal(ctx context.Context, c *Client, key string, val any, ttl time.Duration) {
	if c == nil || c.Raw() == nil || key == "" {
		return
	}
	data, err := json.Marshal(val)
	if err != nil {
		warnRedisErr("MARSHAL", key, err)
		return
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	if setErr := c.Raw().Set(cctx, key, data, ttl).Err(); setErr != nil {
		warnRedisErr("SET", key, setErr)
	}
}

// SetJSON marshals val and stores it under key with downward-only jitter up to ttl.
func SetJSON(ctx context.Context, c *Client, key string, val any, ttl time.Duration) {
	setJSONInternal(ctx, c, key, val, withJitter(ttl))
}

// SetJSONExact marshals val and stores it under key with exact ttl (0 stores without expiration).
func SetJSONExact(ctx context.Context, c *Client, key string, val any, ttl time.Duration) {
	setJSONInternal(ctx, c, key, val, ttl)
}

// GetString reads a string value from Redis, returning ("", false) on miss or error.
func GetString(ctx context.Context, c *Client, key string) (string, bool) {
	if c == nil || c.Raw() == nil || key == "" {
		return "", false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	val, err := c.Raw().Get(cctx, key).Result()
	if err != nil {
		if !errors.Is(err, goredis.Nil) {
			warnRedisErr("GET", key, err)
		}
		return "", false
	}
	return val, true
}

// SetString stores val under key with exact ttl, returning true if persisted cleanly.
func SetString(ctx context.Context, c *Client, key, val string, ttl time.Duration) bool {
	if c == nil || c.Raw() == nil || key == "" {
		return false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	if err := c.Raw().Set(cctx, key, val, ttl).Err(); err != nil {
		warnRedisErr("SET", key, err)
		return false
	}
	return true
}

// GetBytes reads raw binary bytes from Redis, returning (nil, false) on nil client, miss, or error.
func GetBytes(ctx context.Context, c *Client, key string) ([]byte, bool) {
	if c == nil || c.Raw() == nil || key == "" {
		return nil, false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	val, err := c.Raw().Get(cctx, key).Bytes()
	if err != nil {
		if !errors.Is(err, goredis.Nil) {
			warnRedisErr("GET", key, err)
		}
		return nil, false
	}
	return val, true
}

// SetBytes stores raw binary bytes under key with exact ttl, returning true if persisted cleanly.
func SetBytes(ctx context.Context, c *Client, key string, val []byte, ttl time.Duration) bool {
	if c == nil || c.Raw() == nil || key == "" {
		return false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	if err := c.Raw().Set(cctx, key, val, ttl).Err(); err != nil {
		warnRedisErr("SET", key, err)
		return false
	}
	return true
}

// GetDelString atomically reads and deletes key via GETDEL (for one-time consumption).
func GetDelString(ctx context.Context, c *Client, key string) (string, bool) {
	if c == nil || c.Raw() == nil || key == "" {
		return "", false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	val, err := c.Raw().GetDel(cctx, key).Result()
	if err != nil {
		if !errors.Is(err, goredis.Nil) {
			warnRedisErr("GETDEL", key, err)
		}
		return "", false
	}
	return val, true
}

// GetUint64 parses a cached decimal uint64 counter, returning (0, false) on miss or error.
func GetUint64(ctx context.Context, c *Client, key string) (uint64, bool) {
	raw, ok := GetString(ctx, c, key)
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		warnRedisErr("PARSE_UINT", key, err)
		return 0, false
	}
	return v, true
}

// SetUint64 stores a decimal uint64 counter with exact ttl.
func SetUint64(ctx context.Context, c *Client, key string, val uint64, ttl time.Duration) {
	_ = SetString(ctx, c, key, strconv.FormatUint(val, 10), ttl)
}

// GetVersion reads an integer cache version epoch (returns 0 on nil client, miss, or error).
func GetVersion(ctx context.Context, c *Client, key string) uint64 {
	v, ok := GetUint64(ctx, c, key)
	if !ok {
		return 0
	}
	return v
}

// BumpVersion atomically increments a version key via INCR so prior entries become unreachable in O(1).
func BumpVersion(ctx context.Context, c *Client, key string) {
	if c == nil || c.Raw() == nil || key == "" {
		return
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	if err := c.Raw().Incr(cctx, key).Err(); err != nil {
		warnRedisErr("INCR", key, err)
	}
}

// Delete removes one or more keys (ignoring empty keys, nil client, and errors).
func Delete(ctx context.Context, c *Client, keys ...string) {
	if c == nil || c.Raw() == nil || len(keys) == 0 {
		return
	}
	filtered := make([]string, 0, len(keys))
	for _, k := range keys {
		if k != "" {
			filtered = append(filtered, k)
		}
	}
	if len(filtered) == 0 {
		return
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	if err := c.Raw().Del(cctx, filtered...).Err(); err != nil {
		warnRedisErr("DEL", filtered[0], err)
	}
}

// SetNX attempts to set key only if absent, returning (acquired, redisReachable).
func SetNX(ctx context.Context, c *Client, key, val string, ttl time.Duration) (bool, bool) {
	if c == nil || c.Raw() == nil || key == "" {
		return false, false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	acquired, err := c.Raw().SetNX(cctx, key, val, ttl).Result()
	if err != nil {
		warnRedisErr("SETNX", key, err)
		return false, false
	}
	return acquired, true
}

// Exists checks whether key exists in Redis, returning false on nil client or error (fail-open).
func Exists(ctx context.Context, c *Client, key string) bool {
	if c == nil || c.Raw() == nil || key == "" {
		return false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	n, err := c.Raw().Exists(cctx, key).Result()
	if err != nil {
		warnRedisErr("EXISTS", key, err)
		return false
	}
	return n > 0
}

// MGetStrings batch-fetches raw string entries by key, returning nil elements on individual misses.
func MGetStrings(ctx context.Context, c *Client, keys []string) ([]*string, bool) {
	if c == nil || c.Raw() == nil || len(keys) == 0 {
		return nil, false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	rawVals, err := c.Raw().MGet(cctx, keys...).Result()
	if err != nil {
		warnRedisErr("MGET", keys[0], err)
		return nil, false
	}
	out := make([]*string, len(rawVals))
	for i, item := range rawVals {
		switch v := item.(type) {
		case string:
			cp := v
			out[i] = &cp
		case []byte:
			cp := string(v)
			out[i] = &cp
		}
	}
	return out, true
}
