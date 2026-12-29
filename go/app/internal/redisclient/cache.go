package redisclient

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

const (
	asyncWriteQueueSize = 512
	asyncWriteWorkers   = 4
)

type asyncWriteTask struct {
	client *Client
	key    string
	data   []byte
	ttl    time.Duration
}

var (
	asyncWriteOnce sync.Once
	asyncWriteCh   chan asyncWriteTask
)

func ensureAsyncWriters() chan asyncWriteTask {
	asyncWriteOnce.Do(func() {
		asyncWriteCh = make(chan asyncWriteTask, asyncWriteQueueSize)
		for i := 0; i < asyncWriteWorkers; i++ {
			go runAsyncWriteWorker(asyncWriteCh)
		}
	})
	return asyncWriteCh
}

func runAsyncWriteWorker(ch <-chan asyncWriteTask) {
	for task := range ch {
		if task.client == nil || !task.client.allowCacheOp() || task.key == "" {
			continue
		}
		wctx, cancel := context.WithTimeout(context.Background(), DefaultOpTimeout)
		err := task.client.Raw().Set(wctx, task.key, task.data, task.ttl).Err()
		cancel()
		if err != nil {
			if errors.Is(err, goredis.ErrClosed) || task.client.closed.Load() {
				continue
			}
			task.client.recordCacheFailure()
			warnRedisErr("SET_ASYNC", task.key, err)
		} else {
			task.client.recordCacheSuccess()
		}
	}
}

func opCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, DefaultOpTimeout)
}

func cacheReadCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, CacheReadOpTimeout)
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
		c.recordCacheFailure()
		warnRedisErr("SET", key, err)
		return false
	}
	c.recordCacheSuccess()
	return true
}

// GetBytesFast reads raw binary bytes from Redis with a tight read timeout and fail-fast circuit breaker.
func GetBytesFast(ctx context.Context, c *Client, key string) ([]byte, bool) {
	if key == "" || !c.allowCacheOp() {
		return nil, false
	}
	cctx, cancel := cacheReadCtx(ctx)
	defer cancel()

	val, err := c.Raw().Get(cctx, key).Bytes()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			c.recordCacheSuccess()
		} else {
			c.recordCacheFailure()
			warnRedisErr("GET", key, err)
		}
		return nil, false
	}
	c.recordCacheSuccess()
	return val, true
}

// GetVersionFast reads an integer cache version epoch with a tight read timeout and fail-fast circuit breaker.
func GetVersionFast(ctx context.Context, c *Client, key string) (uint64, bool) {
	if key == "" || !c.allowCacheOp() {
		return 0, false
	}
	cctx, cancel := cacheReadCtx(ctx)
	defer cancel()

	raw, err := c.Raw().Get(cctx, key).Result()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			c.recordCacheSuccess()
			return 0, true
		}
		c.recordCacheFailure()
		warnRedisErr("GET", key, err)
		return 0, false
	}
	c.recordCacheSuccess()
	v, parseErr := strconv.ParseUint(raw, 10, 64)
	if parseErr != nil {
		warnRedisErr("PARSE_UINT", key, parseErr)
		return 0, false
	}
	return v, true
}

// SetBytesAsync enqueues a best-effort non-blocking Redis SET on a bounded worker pool.
// Never blocks the caller; drops cleanly if the queue is saturated or the cache circuit is open.
func SetBytesAsync(c *Client, key string, val []byte, ttl time.Duration) {
	if key == "" || !c.allowCacheOp() {
		return
	}
	cp := make([]byte, len(val))
	copy(cp, val)
	ch := ensureAsyncWriters()
	select {
	case ch <- asyncWriteTask{client: c, key: key, data: cp, ttl: ttl}:
	default:
	}
}

// SetBytesAsyncJittered enqueues a best-effort non-blocking Redis SET with downward-only jitter up to ttl.
func SetBytesAsyncJittered(c *Client, key string, val []byte, ttl time.Duration) {
	SetBytesAsync(c, key, val, withJitter(ttl))
}

// SetJSONExactAsync marshals val and enqueues a best-effort non-blocking Redis SET with exact ttl.
func SetJSONExactAsync(c *Client, key string, val any, ttl time.Duration) {
	if key == "" || !c.allowCacheOp() {
		return
	}
	data, err := json.Marshal(val)
	if err != nil {
		warnRedisErr("MARSHAL", key, err)
		return
	}
	SetBytesAsync(c, key, data, ttl)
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

// SetUint64Batch writes multiple decimal uint64 entries in a single Redis pipeline,
// respecting the cache circuit breaker and failing open on error.
func SetUint64Batch(ctx context.Context, c *Client, entries map[string]uint64, ttl time.Duration) {
	if len(entries) == 0 || !c.allowCacheOp() {
		return
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	pipe := c.Raw().Pipeline()
	queued := 0
	for k, v := range entries {
		if k == "" {
			continue
		}
		pipe.Set(cctx, k, strconv.FormatUint(v, 10), ttl)
		queued++
	}
	if queued == 0 {
		return
	}
	if _, err := pipe.Exec(cctx); err != nil {
		c.recordCacheFailure()
		warnRedisErr("SET_UINT64_BATCH", "", err)
		return
	}
	c.recordCacheSuccess()
}

// SetJSONBatch marshals and writes multiple JSON entries in a single Redis pipeline
// with downward-only jitter up to ttl, respecting the cache circuit breaker and failing open.
func SetJSONBatch(ctx context.Context, c *Client, entries map[string]any, ttl time.Duration) {
	if len(entries) == 0 || !c.allowCacheOp() {
		return
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	pipe := c.Raw().Pipeline()
	queued := 0
	for k, v := range entries {
		if k == "" {
			continue
		}
		data, err := json.Marshal(v)
		if err != nil {
			warnRedisErr("MARSHAL", k, err)
			continue
		}
		pipe.Set(cctx, k, data, withJitter(ttl))
		queued++
	}
	if queued == 0 {
		return
	}
	if _, err := pipe.Exec(cctx); err != nil {
		c.recordCacheFailure()
		warnRedisErr("SET_JSON_BATCH", "", err)
		return
	}
	c.recordCacheSuccess()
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
	_, _ = BumpVersionReturn(ctx, c, key)
}

// BumpVersionReturn atomically increments a version key via INCR and returns the new epoch.
func BumpVersionReturn(ctx context.Context, c *Client, key string) (uint64, bool) {
	if c == nil || c.Raw() == nil || key == "" {
		return 0, false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	v, err := c.Raw().Incr(cctx, key).Result()
	if err != nil {
		warnRedisErr("INCR", key, err)
		return 0, false
	}
	c.recordCacheSuccess()
	if v < 0 {
		return 0, true
	}
	return uint64(v), true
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

// Exists checks whether key exists in Redis with a tight 250ms read timeout and circuit breaker,
// returning false on nil client, open circuit, or error (fail-open).
func Exists(ctx context.Context, c *Client, key string) bool {
	if key == "" || !c.allowCacheOp() {
		return false
	}
	cctx, cancel := cacheReadCtx(ctx)
	defer cancel()

	n, err := c.Raw().Exists(cctx, key).Result()
	if err != nil {
		c.recordCacheFailure()
		warnRedisErr("EXISTS", key, err)
		return false
	}
	c.recordCacheSuccess()
	return n > 0
}

// ScanKeysWithTTL scans keys matching pattern and returns their remaining positive TTLs using pipelined PTTL.
// Intended for bounded startup/reconnect synchronization (e.g. revoked JWT JTIs).
func ScanKeysWithTTL(ctx context.Context, c *Client, pattern string, maxKeys int) (map[string]time.Duration, bool) {
	if pattern == "" || !c.allowCacheOp() {
		return nil, false
	}
	if maxKeys <= 0 {
		maxKeys = 10000
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw := c.Raw()
	var (
		cursor uint64
		keys   []string
	)
	for {
		batch, nextCursor, err := raw.Scan(ctx, cursor, pattern, 250).Result()
		if err != nil {
			c.recordCacheFailure()
			warnRedisErr("SCAN", pattern, err)
			return nil, false
		}
		if len(batch) > 0 {
			remaining := maxKeys - len(keys)
			if len(batch) > remaining {
				batch = batch[:remaining]
			}
			keys = append(keys, batch...)
		}
		cursor = nextCursor
		if cursor == 0 || len(keys) >= maxKeys {
			break
		}
	}
	c.recordCacheSuccess()
	if len(keys) == 0 {
		return map[string]time.Duration{}, true
	}

	out := make(map[string]time.Duration, len(keys))
	const pttlChunk = 256
	for start := 0; start < len(keys); start += pttlChunk {
		end := start + pttlChunk
		if end > len(keys) {
			end = len(keys)
		}
		chunk := keys[start:end]
		pipe := raw.Pipeline()
		cmds := make([]*goredis.DurationCmd, len(chunk))
		for i, k := range chunk {
			cmds[i] = pipe.PTTL(ctx, k)
		}
		if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, goredis.Nil) {
			c.recordCacheFailure()
			warnRedisErr("PTTL_PIPE", pattern, err)
			return nil, false
		}
		for i, k := range chunk {
			ttl, err := cmds[i].Result()
			if err == nil && ttl > 0 {
				out[k] = ttl
			}
		}
	}
	return out, true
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
