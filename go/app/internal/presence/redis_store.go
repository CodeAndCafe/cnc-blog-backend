package presence

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
)

const redisPresenceOpTimeout = 500 * time.Millisecond

var presenceHeartbeatScript = goredis.NewScript(`
local uKey = KEYS[1]
local activeKey = KEYS[2]
local uid = ARGV[1]
local sessionID = ARGV[2]
local client = ARGV[3]
local active = tonumber(ARGV[4])
local nowMs = tonumber(ARGV[5])
local ttlMs = tonumber(ARGV[6])
local maxSessions = tonumber(ARGV[7])

local entries = redis.call('HGETALL', uKey)
local prevMobile, prevWeb = 0, 0
local valid = {}
local validCount = 0

for i = 1, #entries, 2 do
	local sid = entries[i]
	local raw = entries[i + 1]
	local sep = string.find(raw, '|', 1, true)
	if sep then
		local cl = string.sub(raw, 1, sep - 1)
		local ts = tonumber(string.sub(raw, sep + 1)) or 0
		if cl == 'mobile' then
			prevMobile = 1
		elseif cl == 'web' then
			prevWeb = 1
		end
		if (nowMs - ts) > ttlMs then
			redis.call('HDEL', uKey, sid)
		else
			valid[sid] = {cl, ts}
			validCount = validCount + 1
		end
	else
		redis.call('HDEL', uKey, sid)
	end
end

if active == 1 then
	if valid[sessionID] == nil and validCount >= maxSessions then
		local oldestSid = nil
		local oldestTs = nil
		for sid, info in pairs(valid) do
			if not oldestTs or info[2] < oldestTs then
				oldestTs = info[2]
				oldestSid = sid
			end
		end
		if oldestSid ~= nil then
			valid[oldestSid] = nil
			redis.call('HDEL', uKey, oldestSid)
		end
	end
	valid[sessionID] = {client, nowMs}
	redis.call('HSET', uKey, sessionID, client .. '|' .. tostring(nowMs))
else
	if valid[sessionID] ~= nil then
		valid[sessionID] = nil
	end
	redis.call('HDEL', uKey, sessionID)
end

local nextMobile, nextWeb = 0, 0
local minTs = nil
for _, info in pairs(valid) do
	local cl, ts = info[1], info[2]
	if cl == 'mobile' then
		nextMobile = 1
	elseif cl == 'web' then
		nextWeb = 1
	end
	if not minTs or ts < minTs then
		minTs = ts
	end
end

if minTs == nil then
	redis.call('DEL', uKey)
	redis.call('ZREM', activeKey, uid)
else
	redis.call('PEXPIRE', uKey, ttlMs + 60000)
	redis.call('ZADD', activeKey, minTs + ttlMs, uid)
end

return {prevMobile, prevWeb, nextMobile, nextWeb}
`)

var presencePruneScript = goredis.NewScript(`
local uKey = KEYS[1]
local activeKey = KEYS[2]
local uid = ARGV[1]
local nowMs = tonumber(ARGV[2])
local ttlMs = tonumber(ARGV[3])

local entries = redis.call('HGETALL', uKey)
local prevMobile, prevWeb = 0, 0
local nextMobile, nextWeb = 0, 0
local minTs = nil
local changed = 0

for i = 1, #entries, 2 do
	local sid = entries[i]
	local raw = entries[i + 1]
	local sep = string.find(raw, '|', 1, true)
	if sep then
		local cl = string.sub(raw, 1, sep - 1)
		local ts = tonumber(string.sub(raw, sep + 1)) or 0
		if cl == 'mobile' then
			prevMobile = 1
		elseif cl == 'web' then
			prevWeb = 1
		end
		if (nowMs - ts) > ttlMs then
			redis.call('HDEL', uKey, sid)
			changed = 1
		else
			if cl == 'mobile' then
				nextMobile = 1
			elseif cl == 'web' then
				nextWeb = 1
			end
			if not minTs or ts < minTs then
				minTs = ts
			end
		end
	else
		redis.call('HDEL', uKey, sid)
		changed = 1
	end
end

if minTs == nil then
	if #entries > 0 then
		redis.call('DEL', uKey)
	end
	redis.call('ZREM', activeKey, uid)
else
	redis.call('PEXPIRE', uKey, ttlMs + 60000)
	redis.call('ZADD', activeKey, minTs + ttlMs, uid)
end

return {prevMobile, prevWeb, nextMobile, nextWeb, changed}
`)

// AttachRedis enables shared Valkey-backed presence storage on h with fail-open fallback.
func (h *PresenceHub) AttachRedis(c *redisclient.Client) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.redis = c
	h.mu.Unlock()
}

func (h *PresenceHub) getRedis() *redisclient.Client {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	rc := h.redis
	h.mu.RUnlock()
	return rc
}

func snapshotFromFlags(hasMobile, hasWeb bool) PresenceSnapshot {
	clients := make([]string, 0, 2)
	if hasMobile {
		clients = append(clients, string(ClientMobile))
	}
	if hasWeb {
		clients = append(clients, string(ClientWeb))
	}
	return PresenceSnapshot{
		IsOnline:      len(clients) > 0,
		OnlineClients: clients,
	}
}

func snapshotFromRedisHash(fields map[string]string, nowMs, ttlMs int64) PresenceSnapshot {
	if len(fields) == 0 {
		return PresenceSnapshot{IsOnline: false, OnlineClients: []string{}}
	}
	var hasMobile, hasWeb bool
	for _, raw := range fields {
		cl, tsRaw, ok := strings.Cut(raw, "|")
		if !ok {
			continue
		}
		tsMs, err := strconv.ParseInt(tsRaw, 10, 64)
		if err != nil {
			continue
		}
		diff := nowMs - tsMs
		if diff < 0 {
			diff = 0
		}
		if diff > ttlMs {
			continue
		}
		if cl == string(ClientMobile) {
			hasMobile = true
		} else if cl == string(ClientWeb) {
			hasWeb = true
		}
	}
	return snapshotFromFlags(hasMobile, hasWeb)
}

func parseRedisTransition(userID uuid.UUID, vals []any) (PresenceTransition, bool) {
	if len(vals) < 4 {
		return PresenceTransition{}, false
	}
	asBool := func(v any) (bool, bool) {
		switch x := v.(type) {
		case int64:
			return x == 1, true
		case int:
			return x == 1, true
		case string:
			return x == "1", true
		default:
			return false, false
		}
	}
	pm, ok0 := asBool(vals[0])
	pw, ok1 := asBool(vals[1])
	nm, ok2 := asBool(vals[2])
	nw, ok3 := asBool(vals[3])
	if !ok0 || !ok1 || !ok2 || !ok3 {
		return PresenceTransition{}, false
	}
	prev := snapshotFromFlags(pm, pw)
	next := snapshotFromFlags(nm, nw)
	return PresenceTransition{
		UserID:      userID,
		Prev:        prev,
		Next:        next,
		Changed:     !prev.Equal(next),
		WentOffline: prev.IsOnline && !next.IsOnline,
	}, true
}

func (h *PresenceHub) redisHeartbeatAt(
	rc *redisclient.Client,
	userID uuid.UUID,
	sessionID string,
	client PresenceClient,
	active bool,
	now time.Time,
) (PresenceTransition, bool) {
	raw := rc.Raw()
	if raw == nil {
		return PresenceTransition{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), redisPresenceOpTimeout)
	defer cancel()

	activeFlag := 0
	if active {
		activeFlag = 1
	}
	ttlMs := max(h.ttl.Milliseconds(), 0)
	res, err := presenceHeartbeatScript.Run(
		ctx,
		raw,
		[]string{redisclient.KeyPresenceUser(userID), redisclient.KeyPresenceActive},
		userID.String(),
		sessionID,
		string(client),
		activeFlag,
		now.UnixMilli(),
		ttlMs,
		maxSessionsPerUser,
	).Result()
	if err != nil {
		slog.Warn("Redis presence heartbeat failed; falling back to local memory", "user_id", userID, "error", err)
		return PresenceTransition{}, false
	}
	arr, ok := res.([]any)
	if !ok {
		return PresenceTransition{}, false
	}
	tr, valid := parseRedisTransition(userID, arr)
	if !valid {
		return PresenceTransition{}, false
	}
	return tr, true
}

func (h *PresenceHub) redisSnapshotAt(rc *redisclient.Client, userID uuid.UUID, now time.Time) (PresenceSnapshot, bool) {
	raw := rc.Raw()
	if raw == nil {
		return PresenceSnapshot{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), redisPresenceOpTimeout)
	defer cancel()

	fields, err := raw.HGetAll(ctx, redisclient.KeyPresenceUser(userID)).Result()
	if err != nil {
		slog.Warn("Redis presence snapshot failed; falling back to local memory", "user_id", userID, "error", err)
		return PresenceSnapshot{}, false
	}
	return snapshotFromRedisHash(fields, now.UnixMilli(), max(h.ttl.Milliseconds(), 0)), true
}

func (h *PresenceHub) redisSnapshotsAt(rc *redisclient.Client, uniqueIDs []uuid.UUID, now time.Time) (map[uuid.UUID]PresenceSnapshot, bool) {
	raw := rc.Raw()
	if raw == nil || len(uniqueIDs) == 0 {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), redisPresenceOpTimeout)
	defer cancel()

	pipe := raw.Pipeline()
	cmds := make([]*goredis.MapStringStringCmd, len(uniqueIDs))
	for i, uid := range uniqueIDs {
		cmds[i] = pipe.HGetAll(ctx, redisclient.KeyPresenceUser(uid))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		slog.Warn("Redis presence batch pipeline failed; falling back to local memory", "error", err)
		return nil, false
	}

	nowMs := now.UnixMilli()
	ttlMs := max(h.ttl.Milliseconds(), 0)
	out := make(map[uuid.UUID]PresenceSnapshot, len(uniqueIDs))
	for i, uid := range uniqueIDs {
		fields, err := cmds[i].Result()
		if err != nil {
			out[uid] = PresenceSnapshot{IsOnline: false, OnlineClients: []string{}}
			continue
		}
		out[uid] = snapshotFromRedisHash(fields, nowMs, ttlMs)
	}
	return out, true
}

func (h *PresenceHub) redisSweepExpiredAt(rc *redisclient.Client, now time.Time) ([]PresenceTransition, bool) {
	raw := rc.Raw()
	if raw == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), redisPresenceOpTimeout)
	defer cancel()

	nowMs := now.UnixMilli()
	ttlMs := max(h.ttl.Milliseconds(), 0)
	candidates, err := raw.ZRangeByScore(ctx, redisclient.KeyPresenceActive, &goredis.ZRangeBy{
		Min:    "-inf",
		Max:    fmt.Sprintf("(%d", nowMs),
		Offset: 0,
		Count:  200,
	}).Result()
	if err != nil {
		slog.Warn("Redis presence ZRANGEBYSCORE failed; falling back to local memory", "error", err)
		return nil, false
	}
	if len(candidates) == 0 {
		return nil, true
	}

	validIDs := make([]uuid.UUID, 0, len(candidates))
	var invalidIDs []any
	for _, uidStr := range candidates {
		uid, parseErr := uuid.Parse(uidStr)
		if parseErr != nil {
			invalidIDs = append(invalidIDs, uidStr)
			continue
		}
		validIDs = append(validIDs, uid)
	}

	if len(invalidIDs) > 0 {
		_ = raw.ZRem(ctx, redisclient.KeyPresenceActive, invalidIDs...).Err()
	}
	if len(validIDs) == 0 {
		return nil, true
	}

	runPrunePipeline := func() ([]*goredis.Cmd, bool) {
		pipe := raw.Pipeline()
		cmds := make([]*goredis.Cmd, len(validIDs))
		for i, uid := range validIDs {
			cmds[i] = presencePruneScript.EvalSha(
				ctx,
				pipe,
				[]string{redisclient.KeyPresenceUser(uid), redisclient.KeyPresenceActive},
				uid.String(),
				nowMs,
				ttlMs,
			)
		}
		_, execErr := pipe.Exec(ctx)
		if execErr != nil {
			for _, cmd := range cmds {
				if cmdErr := cmd.Err(); cmdErr != nil && strings.Contains(cmdErr.Error(), "NOSCRIPT") {
					return cmds, true
				}
			}
		}
		return cmds, false
	}

	cmds, needLoad := runPrunePipeline()
	if needLoad {
		if _, loadErr := presencePruneScript.Load(ctx, raw).Result(); loadErr != nil {
			slog.Warn("Redis presence prune script load failed", "error", loadErr)
			return nil, false
		}
		cmds, _ = runPrunePipeline()
	}

	var transitions []PresenceTransition
	for i, uid := range validIDs {
		res, pruneErr := cmds[i].Result()
		if pruneErr != nil {
			slog.Warn("Redis presence prune failed", "user_id", uid, "error", pruneErr)
			continue
		}
		arr, ok := res.([]any)
		if !ok {
			continue
		}
		tr, valid := parseRedisTransition(uid, arr)
		if valid && tr.Changed {
			transitions = append(transitions, tr)
		}
	}
	return transitions, true
}
