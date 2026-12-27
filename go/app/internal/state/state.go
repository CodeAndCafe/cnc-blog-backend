// Package state holds the shared AppState struct and eager startup initialization
// matching rust/app/src/units/util/state.rs.
package state

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/mailer"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/media"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/s3"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

// AppState is the shared application state injected into every HTTP handler.
type AppState struct {
	Config             *config.AppConfig
	DB                 db.PgPool
	HTTPClient         *http.Client
	CookieSigner       *middleware.CookieSigner
	StartTime          time.Time
	ImagesDir          string
	Realtime           *realtime.RealtimeHub
	Presence           *presence.PresenceHub
	S3                 *s3.S3Client
	Redis              *redisclient.Client
	Mailer             *mailer.Client
	StickerRateLimiter *stickers.StickerRateLimiter
	MediaCache         *media.VariantCache
	MediaHTTPClient    *http.Client
	PostCache          *postcache.Cache
}

// Close releases pooled database and Redis resources. Safe to call on a partially-initialized AppState.
func (s *AppState) Close() {
	if s == nil {
		return
	}
	if s.Realtime != nil {
		s.Realtime.TriggerShutdown()
	}
	if s.Redis != nil {
		_ = s.Redis.Close()
	}
	if s.DB != nil {
		s.DB.Close()
	}
}

// DeriveCookieKey derives a deterministic CookieSigner from an arbitrarily short SESSION_SECRET.
func DeriveCookieKey(sessionSecret string) *middleware.CookieSigner {
	return middleware.DeriveCookieKey(sessionSecret)
}

// BuildOIDCHTTPClient builds the Rauthy OIDC HTTP client with redirects disabled and a 15-second timeout.
func BuildOIDCHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

var initLoggerOnce sync.Once

// InitLogging initializes the global slog default logger once (idempotent).
func InitLogging() {
	initLoggerOnce.Do(func() {
		level := slog.LevelInfo
		switch os.Getenv("RUST_LOG") {
		case "debug", "trace":
			level = slog.LevelDebug
		case "warn", "warning":
			level = slog.LevelWarn
		case "error":
			level = slog.LevelError
		}
		handler := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level})
		slog.SetDefault(slog.New(handler))
	})
}

// BuildStateWithConfig initializes logging, creates images_dir, connects PostgreSQL
// (health check + idempotent schema), initializes optional S3Client, and returns AppState.
func BuildStateWithConfig(ctx context.Context, cfg *config.AppConfig) (*AppState, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config must not be nil")
	}
	InitLogging()

	if err := os.MkdirAll(cfg.ImagesDir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create images directory: %w", err)
	}

	pool, err := db.ConnectDB(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to PostgreSQL: %w", err)
	}

	httpClient := BuildOIDCHTTPClient()
	var s3Client *s3.S3Client
	if cfg.S3 != nil {
		s3Client, err = s3.NewS3Client(*cfg.S3)
		if err != nil {
			pool.Close()
			return nil, err
		}
	}

	var redisClient *redisclient.Client
	if cfg.Redis != nil {
		redisClient, err = redisclient.New(*cfg.Redis)
		if err != nil {
			pool.Close()
			return nil, fmt.Errorf("failed to initialize Redis/Valkey client: %w", err)
		}
		pingCtx, cancel := context.WithTimeout(ctx, redisclient.DefaultPingTimeout)
		pingErr := redisClient.Ping(pingCtx)
		cancel()
		if pingErr != nil {
			slog.Warn("Redis/Valkey initial ping failed; continuing with lazy reconnect",
				"host", redisClient.Host(),
				"error", pingErr,
			)
		} else {
			slog.Info("Connected to Redis/Valkey", "host", redisClient.Host())
		}
	}

	realtimeHub := realtime.NewRealtimeHub()
	presenceHub := presence.NewPresenceHub()
	postCache := postcache.New()
	realtimeHub.RegisterCacheInvalidator(postCache.ApplyRemoteInvalidation)
	mailerClient := mailer.NewClient(cfg.Resend)
	if mailerClient.Enabled() {
		slog.Info("Resend transactional mailer enabled", "from", mailerClient.From())
	}
	stickerLimiter := stickers.NewStickerRateLimiter()
	if redisClient != nil {
		presenceHub.AttachRedis(redisClient)
		rc := redisClient
		stickerLimiter.SetDistributedLimiter(func(userID, conversationID string, now time.Time) (uint64, bool, bool) {
			opCtx, cancelOp := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancelOp()
			retryMs, allowed, usedRedis := redisclient.AllowSticker(
				opCtx,
				rc,
				userID,
				conversationID,
				stickers.StickerCooldown,
				stickers.StickerBurstWindow,
				stickers.StickerBurstMax,
				now,
			)
			return retryMs, allowed, usedRedis
		})
	}

	return &AppState{
		Config:             cfg,
		DB:                 pool,
		HTTPClient:         httpClient,
		CookieSigner:       DeriveCookieKey(cfg.SessionSecret),
		StartTime:          time.Now(),
		ImagesDir:          cfg.ImagesDir,
		Realtime:           realtimeHub,
		Presence:           presenceHub,
		S3:                 s3Client,
		Redis:              redisClient,
		Mailer:             mailerClient,
		StickerRateLimiter: stickerLimiter,
		MediaCache:         media.NewVariantCache(),
		MediaHTTPClient:    media.NewSafePublicHTTPClient(),
		PostCache:          postCache,
	}, nil
}

// BuildState loads & validates env config, creates images_dir, connects PostgreSQL, and builds AppState.
func BuildState(ctx context.Context) (*AppState, error) {
	cfg, err := config.FromEnvValidated()
	if err != nil {
		return nil, err
	}
	return BuildStateWithConfig(ctx, cfg)
}
