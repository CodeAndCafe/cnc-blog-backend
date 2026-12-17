// Package db manages the PostgreSQL pgxpool lifecycle, fail-fast health check,
// and idempotent schema initialization matching rust/app/src/units/util/db.rs.
package db

import (
	"context"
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
)

// SchemaSQL is the verbatim idempotent PostgreSQL DDL + migrations + seed guard from rust/app/src/units/util/db.rs.
const SchemaSQL = `
CREATE TABLE IF NOT EXISTS users (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    username TEXT NOT NULL,
    email TEXT UNIQUE NOT NULL,
    password TEXT,
    full_name TEXT NOT NULL DEFAULT '',
    date_of_birth TEXT,
    avatar_image_url TEXT,
    auth_provider TEXT DEFAULT 'local',
    auth_provider_id TEXT,
    is_sso_user BOOLEAN NOT NULL DEFAULT FALSE,
    last_seen_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version INTEGER NOT NULL DEFAULT 0
);

ALTER TABLE users ADD COLUMN IF NOT EXISTS last_seen_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_users_username ON users (username);
CREATE INDEX IF NOT EXISTS idx_users_username_lower ON users (LOWER(username));
CREATE INDEX IF NOT EXISTS idx_users_email_lower ON users (LOWER(email));
CREATE INDEX IF NOT EXISTS idx_users_sso ON users (auth_provider, auth_provider_id) WHERE auth_provider_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS posts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    title TEXT NOT NULL,
    content TEXT NOT NULL,
    description TEXT NOT NULL,
    image TEXT NOT NULL,
    categories TEXT[] NOT NULL DEFAULT '{}',
    slug TEXT NOT NULL,
    default_locale TEXT NOT NULL DEFAULT 'vi',
    translations JSONB NOT NULL DEFAULT '{}'::jsonb,
    deleted BOOLEAN NOT NULL DEFAULT FALSE,
    deleted_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version INTEGER NOT NULL DEFAULT 0
);

ALTER TABLE posts ADD COLUMN IF NOT EXISTS default_locale TEXT NOT NULL DEFAULT 'vi';
ALTER TABLE posts ADD COLUMN IF NOT EXISTS translations JSONB NOT NULL DEFAULT '{}'::jsonb;

CREATE INDEX IF NOT EXISTS idx_posts_active_created ON posts (created_at DESC, id DESC) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_posts_slug_active ON posts (slug) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_posts_user_id_active ON posts (user_id, created_at DESC, id DESC) WHERE deleted = FALSE;

CREATE TABLE IF NOT EXISTS blogs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    name TEXT NOT NULL,
    description TEXT,
    image TEXT,
    level TEXT,
    slug TEXT NOT NULL,
    deleted BOOLEAN NOT NULL DEFAULT FALSE,
    deleted_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_blogs_deleted ON blogs (deleted);

CREATE TABLE IF NOT EXISTS cvs (
    user_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    username TEXT NOT NULL,
    username_lower TEXT NOT NULL,
    is_published BOOLEAN NOT NULL DEFAULT TRUE,
    profile JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_cvs_username_lower ON cvs (username_lower);

CREATE TABLE IF NOT EXISTS interviews (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    author_username TEXT NOT NULL DEFAULT '',
    author_full_name TEXT NOT NULL DEFAULT '',
    author_avatar_url TEXT NOT NULL DEFAULT '',
    is_anonymous BOOLEAN NOT NULL DEFAULT FALSE,
    company TEXT NOT NULL,
    role TEXT NOT NULL,
    level TEXT NOT NULL DEFAULT 'Mid-Level',
    location TEXT NOT NULL DEFAULT '',
    interview_date TEXT NOT NULL DEFAULT '',
    difficulty TEXT NOT NULL DEFAULT 'Medium',
    outcome TEXT NOT NULL DEFAULT 'Offer',
    rounds_summary TEXT NOT NULL DEFAULT '',
    questions JSONB NOT NULL DEFAULT '[]'::jsonb,
    content TEXT NOT NULL,
    tips TEXT NOT NULL DEFAULT '',
    salary_range TEXT NOT NULL DEFAULT '',
    tags TEXT[] NOT NULL DEFAULT '{}',
    slug TEXT NOT NULL,
    helpful_user_ids UUID[] NOT NULL DEFAULT '{}',
    deleted BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_interviews_active_created ON interviews (created_at DESC, id DESC) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_interviews_slug_active ON interviews (slug) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_interviews_company_lower ON interviews (LOWER(company)) WHERE deleted = FALSE;

CREATE TABLE IF NOT EXISTS comments (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    post_id UUID NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    post_slug TEXT NOT NULL,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    author_username TEXT NOT NULL,
    author_full_name TEXT NOT NULL DEFAULT '',
    author_avatar_url TEXT NOT NULL DEFAULT '',
    parent_id UUID REFERENCES comments(id) ON DELETE CASCADE,
    reply_to_comment_id UUID REFERENCES comments(id) ON DELETE SET NULL,
    reply_to_user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    reply_to_username TEXT,
    reply_to_full_name TEXT,
    mentioned_usernames TEXT[] NOT NULL DEFAULT '{}',
    content TEXT NOT NULL,
    like_user_ids UUID[] NOT NULL DEFAULT '{}',
    deleted BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_comments_post_id_active ON comments (post_id, created_at ASC, id ASC) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_comments_parent_id_active ON comments (parent_id, created_at ASC, id ASC) WHERE deleted = FALSE;

CREATE TABLE IF NOT EXISTS notifications (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    recipient_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    actor_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    actor_username TEXT NOT NULL,
    actor_full_name TEXT NOT NULL DEFAULT '',
    actor_avatar_url TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL,
    post_id UUID NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    post_slug TEXT NOT NULL,
    post_title TEXT NOT NULL DEFAULT '',
    comment_id UUID NOT NULL REFERENCES comments(id) ON DELETE CASCADE,
    preview TEXT NOT NULL DEFAULT '',
    is_read BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_notifications_recipient_created ON notifications (recipient_user_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_notifications_recipient_unread ON notifications (recipient_user_id) WHERE is_read = FALSE;

CREATE TABLE IF NOT EXISTS chat_conversations (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    kind TEXT NOT NULL CHECK (kind IN ('direct', 'group')),
    title TEXT NOT NULL DEFAULT '',
    avatar_url TEXT NOT NULL DEFAULT '',
    direct_pair_key TEXT,
    creator_id UUID REFERENCES users(id) ON DELETE SET NULL,
    last_message_id UUID,
    last_message_preview TEXT NOT NULL DEFAULT '',
    last_message_sender_id UUID REFERENCES users(id) ON DELETE SET NULL,
    last_message_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE chat_conversations ADD COLUMN IF NOT EXISTS avatar_url TEXT NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_conversations_direct_pair ON chat_conversations (direct_pair_key) WHERE direct_pair_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_chat_conversations_last_message ON chat_conversations (last_message_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS chat_members (
    conversation_id UUID NOT NULL REFERENCES chat_conversations(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL DEFAULT 'member',
    nickname TEXT NOT NULL DEFAULT '',
    joined_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_read_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (conversation_id, user_id)
);

ALTER TABLE chat_members ADD COLUMN IF NOT EXISTS nickname TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_chat_members_user_id ON chat_members (user_id, conversation_id);

CREATE TABLE IF NOT EXISTS chat_messages (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    conversation_id UUID NOT NULL REFERENCES chat_conversations(id) ON DELETE CASCADE,
    sender_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    sender_username TEXT NOT NULL,
    sender_full_name TEXT NOT NULL DEFAULT '',
    sender_avatar_url TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL DEFAULT '',
    shared_post_id UUID REFERENCES posts(id) ON DELETE SET NULL,
    shared_post_slug TEXT,
    shared_post_title TEXT,
    shared_post_description TEXT,
    shared_post_image TEXT,
    shared_post_categories TEXT[] NOT NULL DEFAULT '{}',
    shared_post_author_username TEXT,
    shared_post_author_full_name TEXT,
    sticker_pack_id TEXT,
    sticker_id TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS sticker_pack_id TEXT;
ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS sticker_id TEXT;

CREATE INDEX IF NOT EXISTS idx_chat_messages_conversation_created ON chat_messages (conversation_id, created_at ASC, id ASC);

CREATE TABLE IF NOT EXISTS chat_calls (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    conversation_id UUID NOT NULL REFERENCES chat_conversations(id) ON DELETE CASCADE,
    room_name TEXT NOT NULL UNIQUE,
    call_type TEXT NOT NULL CHECK (call_type IN ('audio', 'video')),
    status TEXT NOT NULL CHECK (status IN ('ringing', 'active', 'ended', 'missed', 'declined')),
    initiator_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    answered_at TIMESTAMPTZ,
    ended_at TIMESTAMPTZ,
    end_reason TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_calls_one_live_per_conversation
    ON chat_calls (conversation_id)
    WHERE status IN ('ringing', 'active');

CREATE INDEX IF NOT EXISTS idx_chat_calls_conversation_created
    ON chat_calls (conversation_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_chat_calls_status_started
    ON chat_calls (status, started_at DESC)
    WHERE status IN ('ringing', 'active');

CREATE TABLE IF NOT EXISTS chat_call_participants (
    call_id UUID NOT NULL REFERENCES chat_calls(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    state TEXT NOT NULL CHECK (state IN ('invited', 'joined', 'left', 'declined', 'missed')),
    joined_at TIMESTAMPTZ,
    left_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (call_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_chat_call_participants_user_state
    ON chat_call_participants (user_id, state);

CREATE TABLE IF NOT EXISTS chat_attachments (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    conversation_id UUID NOT NULL REFERENCES chat_conversations(id) ON DELETE CASCADE,
    message_id UUID NOT NULL REFERENCES chat_messages(id) ON DELETE CASCADE,
    uploader_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    storage_backend TEXT NOT NULL DEFAULT 's3' CHECK (storage_backend IN ('s3', 'local')),
    storage_bucket TEXT NOT NULL DEFAULT '',
    storage_key TEXT NOT NULL,
    file_name TEXT NOT NULL,
    mime_type TEXT NOT NULL,
    size_bytes BIGINT NOT NULL CHECK (size_bytes >= 0),
    kind TEXT NOT NULL CHECK (kind IN ('image', 'video', 'audio', 'file')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE chat_attachments ADD COLUMN IF NOT EXISTS storage_bucket TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_chat_attachments_message_id
    ON chat_attachments (message_id, created_at ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_chat_attachments_conversation_created
    ON chat_attachments (conversation_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS chat_message_reactions (
    message_id UUID NOT NULL REFERENCES chat_messages(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    emoji TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (message_id, user_id, emoji)
);

CREATE INDEX IF NOT EXISTS idx_chat_message_reactions_message_id
    ON chat_message_reactions (message_id, created_at ASC);

DO $$
DECLARE
    v_hieulm_id UUID;
    v_minhnguyen_id UUID;
    v_group_id UUID := 'c0c0a111-0001-4000-8000-000000000201'::uuid;
BEGIN
    SELECT id INTO v_hieulm_id FROM users WHERE username = 'hieulm' LIMIT 1;
    SELECT id INTO v_minhnguyen_id FROM users WHERE username = 'minhnguyen' LIMIT 1;
    IF v_hieulm_id IS NOT NULL
       AND v_minhnguyen_id IS NOT NULL
       AND NOT EXISTS (
           SELECT 1 FROM chat_conversations
           WHERE kind = 'group' AND title = 'Cộng đồng CNC Tech'
       )
    THEN
        INSERT INTO chat_conversations (
            id, kind, title, direct_pair_key, creator_id, last_message_preview
        ) VALUES (
            v_group_id,
            'group',
            'Cộng đồng CNC Tech',
            NULL,
            v_hieulm_id,
            'Chào mừng đến nhóm thảo luận Cộng đồng CNC Tech!'
        )
        ON CONFLICT (id) DO NOTHING;

        INSERT INTO chat_members (conversation_id, user_id, role)
        VALUES
            (v_group_id, v_hieulm_id, 'admin'),
            (v_group_id, v_minhnguyen_id, 'member')
        ON CONFLICT (conversation_id, user_id) DO NOTHING;
    END IF;
END $$;

DELETE FROM interviews
WHERE user_id IS NULL
  AND id IN (
      'a1b2c3d4-0001-4000-8000-000000000101'::uuid,
      'a1b2c3d4-0002-4000-8000-000000000102'::uuid,
      'a1b2c3d4-0003-4000-8000-000000000103'::uuid
  );
`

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

	// Match deadpool_postgres RecyclingMethod::Verified (ping idle connections before reuse).
	poolCfg.BeforeAcquire = func(ctx context.Context, conn *pgx.Conn) bool {
		pingCtx, cancel := context.WithTimeout(ctx, PoolRecycleTimeout)
		defer cancel()
		return conn.Ping(pingCtx) == nil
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

// EnsureSchema creates all PostgreSQL tables and indexes idempotently using a transaction advisory lock.
func EnsureSchema(ctx context.Context, conn *pgxpool.Conn) error {
	lockedSQL := fmt.Sprintf("BEGIN;\nSELECT pg_advisory_xact_lock(%d);\n%s\nCOMMIT;", SchemaAdvisoryLockID, SchemaSQL)
	if _, err := conn.Exec(ctx, lockedSQL); err != nil {
		_, _ = conn.Exec(ctx, "ROLLBACK;")
		return fmt.Errorf("failed to initialize PostgreSQL schema: %w", err)
	}
	return nil
}

// AcquireWithTimeout acquires a pooled connection bounded by PoolWaitTimeout (matching deadpool wait timeout).
func AcquireWithTimeout(ctx context.Context, pool *pgxpool.Pool) (*pgxpool.Conn, error) {
	acqCtx, cancel := context.WithTimeout(ctx, PoolWaitTimeout)
	defer cancel()
	return pool.Acquire(acqCtx)
}
