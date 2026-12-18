package redisclient

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

var slidingWindowScript = goredis.NewScript(`
local key = KEYS[1]
local now = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local member = ARGV[4]
local cutoff = now - window

redis.call('ZREMRANGEBYSCORE', key, '-inf', cutoff)
local count = redis.call('ZCARD', key)
if count >= limit then
	local oldest = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
	local retry = 1
	if #oldest >= 2 then
		local candidate = tonumber(oldest[2]) + window - now
		if candidate > retry then
			retry = candidate
		end
	end
	return {0, math.ceil(retry)}
end

redis.call('ZADD', key, now, member)
redis.call('PEXPIRE', key, window + 1000)
return {1, 0}
`)

var stickerRateLimitScript = goredis.NewScript(`
local key = KEYS[1]
local now = tonumber(ARGV[1])
local cooldown = tonumber(ARGV[2])
local window = tonumber(ARGV[3])
local burstMax = tonumber(ARGV[4])
local member = ARGV[5]
local cutoff = now - window

redis.call('ZREMRANGEBYSCORE', key, '-inf', cutoff)

local retryWait = 0
local hasWait = false

local latest = redis.call('ZREVRANGE', key, 0, 0, 'WITHSCORES')
if #latest >= 2 then
	local elapsed = now - tonumber(latest[2])
	if elapsed < cooldown then
		local wait = cooldown - elapsed
		if not hasWait or wait > retryWait then
			retryWait = wait
			hasWait = true
		end
	end
end

local count = redis.call('ZCARD', key)
if count >= burstMax then
	local oldest = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
	if #oldest >= 2 then
		local elapsedOldest = now - tonumber(oldest[2])
		if elapsedOldest < window then
			local wait = window - elapsedOldest
			if not hasWait or wait > retryWait then
				retryWait = wait
				hasWait = true
			end
		end
	end
end

if hasWait then
	return {0, math.max(1, math.ceil(retryWait))}
end

redis.call('ZADD', key, now, member)
redis.call('PEXPIRE', key, window + 1000)
return {1, 0}
`)

func uniqueMember(nowMs int64) string {
	return fmt.Sprintf("%d:%016x", nowMs, rand.Uint64())
}

func parseLimitScriptResult(res any) (retryAfterMs uint64, allowed bool, valid bool) {
	arr, ok := res.([]any)
	if !ok || len(arr) < 2 {
		return 0, true, false
	}
	allowedInt, ok0 := asInt64(arr[0])
	retryInt, ok1 := asInt64(arr[1])
	if !ok0 || !ok1 {
		return 0, true, false
	}
	if retryInt < 0 {
		retryInt = 0
	}
	return uint64(retryInt), allowedInt == 1, true
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case uint64:
		return int64(x), true
	case string:
		p, err := strconv.ParseInt(x, 10, 64)
		return p, err == nil
	default:
		return 0, false
	}
}

// AllowSlidingWindow runs an atomic ZSET sliding-window check in Redis, failing open on errors.
func AllowSlidingWindow(
	ctx context.Context,
	c *Client,
	key string,
	limit int,
	window time.Duration,
	now time.Time,
) (retryAfterMs uint64, allowed bool, usedRedis bool) {
	if c == nil || c.Raw() == nil || key == "" || limit <= 0 || window <= 0 {
		return 0, true, false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	nowMs := now.UnixMilli()
	windowMs := window.Milliseconds()
	if windowMs < 1 {
		windowMs = 1
	}

	res, err := slidingWindowScript.Run(
		cctx,
		c.Raw(),
		[]string{key},
		nowMs,
		windowMs,
		limit,
		uniqueMember(nowMs),
	).Result()
	if err != nil {
		warnRedisErr("RL_SLIDING_WINDOW", key, err)
		return 0, true, false
	}
	retry, allow, valid := parseLimitScriptResult(res)
	if !valid {
		return 0, true, false
	}
	return retry, allow, true
}

// AllowSticker checks per-(userID, conversationID) sticker cooldown and sliding burst cap atomically.
func AllowSticker(
	ctx context.Context,
	c *Client,
	userID, convID string,
	cooldown, burstWindow time.Duration,
	burstMax int,
	now time.Time,
) (retryAfterMs uint64, allowed bool, usedRedis bool) {
	if c == nil || c.Raw() == nil || userID == "" || convID == "" || burstMax <= 0 {
		return 0, true, false
	}
	cctx, cancel := opCtx(ctx)
	defer cancel()

	nowMs := now.UnixMilli()
	cooldownMs := cooldown.Milliseconds()
	if cooldownMs < 0 {
		cooldownMs = 0
	}
	windowMs := burstWindow.Milliseconds()
	if windowMs < 1 {
		windowMs = 1
	}

	key := KeyStickerRateLimit(userID, convID)
	res, err := stickerRateLimitScript.Run(
		cctx,
		c.Raw(),
		[]string{key},
		nowMs,
		cooldownMs,
		windowMs,
		burstMax,
		uniqueMember(nowMs),
	).Result()
	if err != nil {
		warnRedisErr("RL_STICKER", key, err)
		return 0, true, false
	}
	retry, allow, valid := parseLimitScriptResult(res)
	if !valid {
		return 0, true, false
	}
	return retry, allow, true
}

// ClientIP extracts the validated client IP from CF-Connecting-IP, X-Forwarded-For, or RemoteAddr.
func ClientIP(r *http.Request) string {
	if r == nil {
		return "unknown"
	}
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
		if addr, err := netip.ParseAddr(cf); err == nil {
			return addr.String()
		}
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		first = strings.TrimSpace(first)
		if addr, err := netip.ParseAddr(first); err == nil {
			return addr.String()
		}
	}
	if remote := strings.TrimSpace(r.RemoteAddr); remote != "" {
		if host, _, err := net.SplitHostPort(remote); err == nil && host != "" {
			return host
		}
		return remote
	}
	return "unknown"
}

// EnforceRateLimit checks a distributed sliding window and writes HTTP 429 when exceeded.
func EnforceRateLimit(
	w http.ResponseWriter,
	r *http.Request,
	c *Client,
	route, subject string,
	limit int,
	window time.Duration,
) bool {
	if c == nil || c.Raw() == nil {
		return true
	}
	var ctx context.Context
	if r != nil {
		ctx = r.Context()
	}
	retryAfterMs, allowed, usedRedis := AllowSlidingWindow(
		ctx, c, KeyRateLimit(route, subject), limit, window, time.Now(),
	)
	if !usedRedis || allowed {
		return true
	}
	secs := (retryAfterMs + 999) / 1000
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.FormatUint(secs, 10))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte(`{"status":429,"message":"Too many requests, please try again shortly"}`))
	return false
}
