package redisclient

import (
	"context"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

var releaseLockScript = goredis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`)

func noopRelease() {}

// AcquireLock attempts to acquire a short-lived distributed lock for background workers.
// Fails open (run=true) when Redis is unconfigured or unreachable so idempotent jobs keep running.
func AcquireLock(ctx context.Context, c *Client, name, owner string, ttl time.Duration) (release func(), run bool) {
	if c == nil || c.Raw() == nil || name == "" {
		return noopRelease, true
	}
	key := KeyLock(name)
	acquired, ok := SetNX(ctx, c, key, owner, ttl)
	if !ok {
		return noopRelease, true
	}
	if !acquired {
		return noopRelease, false
	}
	return func() {
		relCtx, cancel := context.WithTimeout(context.Background(), DefaultOpTimeout)
		defer cancel()
		_ = releaseLockScript.Run(relCtx, c.Raw(), []string{key}, owner).Err()
	}, true
}
