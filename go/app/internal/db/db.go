// Package db manages the PostgreSQL pgxpool lifecycle, fail-fast health check,
// and idempotent version-gated schema initialization matching rust/app/src/units/util/db.rs.
package db

import (
	"context"
	_ "embed"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
)

// PgPool aliases *pgxpool.Pool for callers migrating from Rust deadpool_postgres::Pool.
type PgPool = *pgxpool.Pool

const (
	DefaultConnectTimeout = 5 * time.Second
	KeepalivesIdle        = 30 * time.Second
	KeepalivesInterval    = 10 * time.Second
	KeepalivesRetries     = 3
	PoolWaitTimeout       = 5 * time.Second
	PoolCreateTimeout     = 5 * time.Second
	PoolRecycleTimeout    = 3 * time.Second
	PoolMaxSize           = 16
	SchemaAdvisoryLockID  = 738291045

	// Migration versions recorded in schema_migrations to avoid redundant full-table scans on warm boots.
	MigrationSchemaDDL       = "20261229_01_schema_ddl_v2"
	MigrationUUIDv7Backfill  = "20261229_02_uuid_v4_to_v7"
	MigrationProfileBackfill = "20261229_03_profile_avatar_backfill"
	MigrationMinigameSchema        = "20261229_04_minigame_monopoly"
	MigrationMinigameGunnySchema   = "20261230_05_minigame_gunny"
	MigrationMinigameUnoSchema     = "20261231_06_minigame_uno"
	MigrationMinigameKittensSchema = "20261231_07_minigame_kittens"
)

//go:embed migrate_uuid_v4_to_v7.sql
var UUIDv7MigrationSQL string

func hasExplicitConnectTimeout(databaseURL string) bool {
	trimmed := strings.TrimSpace(databaseURL)
	if strings.Contains(trimmed, "://") {
		if u, err := url.Parse(trimmed); err == nil {
			return u.Query().Get("connect_timeout") != ""
		}
	}
	return strings.Contains(trimmed, "connect_timeout=")
}

// BuildPoolConfig parses databaseURL and configures pool sizing, keepalives, and default timeouts.
func BuildPoolConfig(databaseURL string) (*pgxpool.Config, error) {
	poolCfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid PostgreSQL connection URL: %w", err)
	}

	poolCfg.MaxConns = PoolMaxSize
	if !hasExplicitConnectTimeout(databaseURL) || poolCfg.ConnConfig.ConnectTimeout == 0 {
		if !hasExplicitConnectTimeout(databaseURL) {
			poolCfg.ConnConfig.ConnectTimeout = DefaultConnectTimeout
		}
	}

	dialTimeout := poolCfg.ConnConfig.ConnectTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultConnectTimeout
	}
	dialer := &net.Dialer{
		Timeout: dialTimeout,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     KeepalivesIdle,
			Interval: KeepalivesInterval,
			Count:    KeepalivesRetries,
		},
	}
	poolCfg.ConnConfig.DialFunc = dialer.DialContext

	// Maintain warm connections and verify idle connections in the background rather than
	// executing a synchronous round-trip Ping() on every pool Acquire.
	poolCfg.MinConns = 2
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.HealthCheckPeriod = 30 * time.Second
	poolCfg.BeforeAcquire = func(_ context.Context, conn *pgx.Conn) bool {
		return !conn.IsClosed()
	}

	return poolCfg, nil
}

// CreateLazyPool validates databaseURL and constructs a lazy pgxpool.Pool without opening a socket.
func CreateLazyPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	poolCfg, err := BuildPoolConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to build PostgreSQL pool: %w", err)
	}
	return pool, nil
}

// ConnectDB connects to PostgreSQL, verifies connectivity with a fail-fast SELECT 1,
// and ensures all schema tables and indexes exist under an advisory transaction lock.
func ConnectDB(ctx context.Context, cfg *config.AppConfig) (*pgxpool.Pool, error) {
	pool, err := CreateLazyPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}

	acqCtx, cancel := context.WithTimeout(ctx, PoolWaitTimeout)
	defer cancel()
	conn, err := pool.Acquire(acqCtx)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("failed to acquire PostgreSQL connection: %w", err)
	}
	defer conn.Release()

	var one int
	if err := conn.QueryRow(acqCtx, "SELECT 1").Scan(&one); err != nil {
		pool.Close()
		return nil, fmt.Errorf("PostgreSQL health check failed: %w", err)
	}

	if err := EnsureSchema(ctx, conn); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func loadAppliedMigrations(ctx context.Context, tx pgx.Tx, versions []string) (map[string]bool, error) {
	applied := make(map[string]bool, len(versions))
	var tableExists bool
	err := tx.QueryRow(
		ctx,
		"SELECT EXISTS ( "+
			"SELECT 1 FROM pg_class c "+
			"JOIN pg_namespace n ON n.oid = c.relnamespace "+
			"WHERE n.nspname = current_schema() "+
			"AND c.relname = 'schema_migrations' "+
			"AND c.relkind IN ('r', 'p') "+
			")",
	).Scan(&tableExists)
	if err != nil || !tableExists {
		return applied, err
	}

	rows, err := tx.Query(ctx, "SELECT version FROM schema_migrations WHERE version = ANY($1)", versions)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var v string
		if scanErr := rows.Scan(&v); scanErr != nil {
			return nil, scanErr
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return applied, nil
}

func recordMigration(ctx context.Context, tx pgx.Tx, version string) error {
	_, err := tx.Exec(
		ctx,
		"INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT (version) DO NOTHING",
		version,
	)
	return err
}

func hasSeededRowsForBackfill(ctx context.Context, tx pgx.Tx) (bool, error) {
	var hasRows bool
	err := tx.QueryRow(
		ctx,
		"SELECT ("+
			"EXISTS (SELECT 1 FROM users LIMIT 1) "+
			"OR EXISTS (SELECT 1 FROM posts LIMIT 1) "+
			"OR EXISTS (SELECT 1 FROM blogs LIMIT 1) "+
			"OR EXISTS (SELECT 1 FROM interviews LIMIT 1) "+
			"OR EXISTS (SELECT 1 FROM chat_messages LIMIT 1)"+
			")",
	).Scan(&hasRows)
	return hasRows, err
}

// EnsureSchema creates all PostgreSQL tables, covering/trigram indexes, and UUID v7 defaults,
// gating one-time full-table migrations behind schema_migrations under a transaction advisory lock
// so warm server boots execute zero table scans.
func EnsureSchema(ctx context.Context, conn *pgxpool.Conn) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin PostgreSQL schema transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, fmt.Sprintf("SELECT pg_advisory_xact_lock(%d)", SchemaAdvisoryLockID)); err != nil {
		return fmt.Errorf("failed to acquire PostgreSQL schema advisory lock: %w", err)
	}

	required := []string{
		MigrationSchemaDDL,
		MigrationUUIDv7Backfill,
		MigrationProfileBackfill,
		MigrationMinigameSchema,
		MigrationMinigameGunnySchema,
		MigrationMinigameUnoSchema,
		MigrationMinigameKittensSchema,
	}
	applied, err := loadAppliedMigrations(ctx, tx, required)
	if err != nil {
		return fmt.Errorf("failed to inspect schema_migrations: %w", err)
	}

	// Warm boot fast path: all DDL and one-time data backfills are already recorded.
	if applied[MigrationSchemaDDL] && applied[MigrationUUIDv7Backfill] && applied[MigrationProfileBackfill] && applied[MigrationMinigameSchema] && applied[MigrationMinigameGunnySchema] && applied[MigrationMinigameUnoSchema] && applied[MigrationMinigameKittensSchema] {
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("failed to commit PostgreSQL schema fast-path check: %w", err)
		}
		return nil
	}

	if !applied[MigrationSchemaDDL] {
		if _, err := tx.Exec(ctx, SchemaSQL); err != nil {
			return fmt.Errorf("failed to initialize PostgreSQL schema: %w", err)
		}
		if err := recordMigration(ctx, tx, MigrationSchemaDDL); err != nil {
			return fmt.Errorf("failed to record schema DDL migration: %w", err)
		}
	}

	if !applied[MigrationMinigameSchema] {
		if _, err := tx.Exec(ctx, MinigameSchemaSQL); err != nil {
			return fmt.Errorf("failed to initialize minigame PostgreSQL schema: %w", err)
		}
		if err := recordMigration(ctx, tx, MigrationMinigameSchema); err != nil {
			return fmt.Errorf("failed to record minigame schema migration: %w", err)
		}
	}

	if !applied[MigrationMinigameGunnySchema] {
		if _, err := tx.Exec(ctx, MinigameGunnySchemaSQL); err != nil {
			return fmt.Errorf("failed to initialize gunny minigame PostgreSQL schema: %w", err)
		}
		if err := recordMigration(ctx, tx, MigrationMinigameGunnySchema); err != nil {
			return fmt.Errorf("failed to record gunny minigame schema migration: %w", err)
		}
	}

	if !applied[MigrationMinigameUnoSchema] {
		if _, err := tx.Exec(ctx, MinigameUnoSchemaSQL); err != nil {
			return fmt.Errorf("failed to initialize uno minigame PostgreSQL schema: %w", err)
		}
		if err := recordMigration(ctx, tx, MigrationMinigameUnoSchema); err != nil {
			return fmt.Errorf("failed to record uno minigame schema migration: %w", err)
		}
	}

	if !applied[MigrationMinigameKittensSchema] {
		if _, err := tx.Exec(ctx, MinigameKittensSchemaSQL); err != nil {
			return fmt.Errorf("failed to initialize kittens minigame PostgreSQL schema: %w", err)
		}
		if err := recordMigration(ctx, tx, MigrationMinigameKittensSchema); err != nil {
			return fmt.Errorf("failed to record kittens minigame schema migration: %w", err)
		}
	}

	if !applied[MigrationUUIDv7Backfill] || !applied[MigrationProfileBackfill] {
		hasRows, err := hasSeededRowsForBackfill(ctx, tx)
		if err != nil {
			return fmt.Errorf("failed to inspect tables for one-time migrations: %w", err)
		}
		if hasRows {
			if !applied[MigrationUUIDv7Backfill] {
				if _, err := tx.Exec(ctx, UUIDv7MigrationSQL); err != nil {
					return fmt.Errorf("failed to execute UUID v7 migration: %w", err)
				}
				if err := recordMigration(ctx, tx, MigrationUUIDv7Backfill); err != nil {
					return fmt.Errorf("failed to record UUID v7 migration: %w", err)
				}
			}
			if !applied[MigrationProfileBackfill] {
				if _, err := tx.Exec(ctx, ProfileBackfillSQL); err != nil {
					return fmt.Errorf("failed to execute profile backfill migration: %w", err)
				}
				if err := recordMigration(ctx, tx, MigrationProfileBackfill); err != nil {
					return fmt.Errorf("failed to record profile backfill migration: %w", err)
				}
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit PostgreSQL schema initialization: %w", err)
	}
	return nil
}

// AcquireWithTimeout acquires a pooled connection bounded by PoolWaitTimeout (matching deadpool wait timeout).
func AcquireWithTimeout(ctx context.Context, pool *pgxpool.Pool) (*pgxpool.Conn, error) {
	acqCtx, cancel := context.WithTimeout(ctx, PoolWaitTimeout)
	defer cancel()
	return pool.Acquire(acqCtx)
}
