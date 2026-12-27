// Package redisclient provides a pure-Go Redis / Valkey client wrapper with connection pooling,
// fail-safe redaction, and Valkey 9 compatibility defaults.
package redisclient

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
)

const (
	// DefaultPingTimeout bounds startup and readiness checks against Redis / Valkey.
	DefaultPingTimeout = 5 * time.Second

	defaultDialTimeout     = 5 * time.Second
	defaultReadTimeout     = 3 * time.Second
	defaultWriteTimeout    = 3 * time.Second
	defaultPoolTimeout     = 4 * time.Second
	defaultPoolSize        = 16
	defaultMinIdleConns    = 2
	defaultConnMaxIdleTime = 5 * time.Minute
	defaultConnMaxLifetime = 30 * time.Minute
	defaultMaxRetries      = 2
	defaultClientName      = "cnc-blog-api"

	cacheCircuitFailureThreshold = 3
	cacheCircuitCooldown         = 3 * time.Second
)

// BuildOptions parses rawURL (supporting redis://, rediss://, valkey://, valkeys://)
// and applies pooling, timeout, and Valkey 9 compatibility defaults without leaking credentials.
func BuildOptions(rawURL string) (*goredis.Options, error) {
	norm, ok := config.NormalizeRedisURL(rawURL)
	if !ok {
		return nil, errors.New("invalid Redis/Valkey connection URL")
	}

	opts, err := goredis.ParseURL(norm)
	if err != nil {
		return nil, errors.New("invalid Redis/Valkey connection URL")
	}

	if opts.ClientName == "" {
		opts.ClientName = defaultClientName
	}
	if opts.DialTimeout == 0 {
		opts.DialTimeout = defaultDialTimeout
	}
	if opts.ReadTimeout == 0 {
		opts.ReadTimeout = defaultReadTimeout
	}
	if opts.WriteTimeout == 0 {
		opts.WriteTimeout = defaultWriteTimeout
	}
	if opts.PoolTimeout == 0 {
		opts.PoolTimeout = defaultPoolTimeout
	}
	if opts.PoolSize == 0 {
		opts.PoolSize = defaultPoolSize
	}
	if opts.MinIdleConns == 0 {
		opts.MinIdleConns = defaultMinIdleConns
	}
	if opts.ConnMaxIdleTime == 0 {
		opts.ConnMaxIdleTime = defaultConnMaxIdleTime
	}
	if opts.ConnMaxLifetime == 0 {
		opts.ConnMaxLifetime = defaultConnMaxLifetime
	}
	if opts.MaxRetries == 0 {
		opts.MaxRetries = defaultMaxRetries
	}

	// Valkey does not implement Redis Enterprise CLIENT MAINT_NOTIFICATIONS.
	opts.MaintNotificationsConfig = &maintnotifications.Config{
		Mode: maintnotifications.ModeDisabled,
	}

	return opts, nil
}

// Client wraps a pooled *goredis.Client and redacted RedisConfig metadata.
type Client struct {
	cfg             config.RedisConfig
	raw             *goredis.Client
	closed          atomic.Bool
	cacheFailStreak atomic.Int32
	cacheOpenUntil  atomic.Int64
}

func (c *Client) allowCacheOp() bool {
	if c == nil || c.raw == nil || c.closed.Load() {
		return false
	}
	if until := c.cacheOpenUntil.Load(); until > 0 && time.Now().UnixNano() < until {
		return false
	}
	return true
}

func (c *Client) recordCacheSuccess() {
	if c == nil {
		return
	}
	if c.cacheFailStreak.Load() != 0 {
		c.cacheFailStreak.Store(0)
	}
	if c.cacheOpenUntil.Load() != 0 {
		c.cacheOpenUntil.Store(0)
	}
}

func (c *Client) recordCacheFailure() {
	if c == nil {
		return
	}
	if c.cacheFailStreak.Add(1) >= cacheCircuitFailureThreshold {
		c.cacheOpenUntil.Store(time.Now().Add(cacheCircuitCooldown).UnixNano())
	}
}

// New constructs a Client configured from cfg without requiring a blocking dial during New.
func New(cfg config.RedisConfig) (*Client, error) {
	opts, err := BuildOptions(cfg.URL)
	if err != nil {
		return nil, err
	}
	norm, _ := config.NormalizeRedisURL(cfg.URL)
	cfg.URL = norm

	return &Client{
		cfg: cfg,
		raw: goredis.NewClient(opts),
	}, nil
}

func (c *Client) String() string {
	if c == nil {
		return "<nil>"
	}
	return fmt.Sprintf("RedisClient{%s}", c.cfg.String())
}

func (c *Client) GoString() string { return c.String() }

func (c *Client) LogValue() slog.Value {
	return slog.StringValue(c.String())
}

// Host returns the parsed host[:port] without userinfo, or "" when c is nil.
func (c *Client) Host() string {
	if c == nil {
		return ""
	}
	return c.cfg.Host()
}

// Raw returns the underlying *goredis.Client, or nil when c is nil.
func (c *Client) Raw() *goredis.Client {
	if c == nil {
		return nil
	}
	return c.raw
}

// Ping verifies Redis / Valkey connectivity with ctx.
func (c *Client) Ping(ctx context.Context) error {
	if c == nil || c.raw == nil {
		return errors.New("redis client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return c.raw.Ping(ctx).Err()
}

// Close closes the underlying Redis / Valkey connection pool cleanly.
func (c *Client) Close() error {
	if c == nil || c.raw == nil {
		return nil
	}
	c.closed.Store(true)
	return c.raw.Close()
}
