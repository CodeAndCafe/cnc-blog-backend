package db

// SchemaSQL creates the PostgreSQL schema idempotently with RFC 9562 UUID v7 defaults,
// covering/trigram indexes, and statement-level active post count triggers.
const SchemaSQL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version TEXT PRIMARY KEY,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS active_row_counts (
    table_name TEXT PRIMARY KEY,
    row_count BIGINT NOT NULL DEFAULT 0
);

CREATE OR REPLACE FUNCTION cnc_uuidv7(ts TIMESTAMPTZ DEFAULT clock_timestamp())
RETURNS UUID
LANGUAGE sql
VOLATILE
AS $$
    WITH ms AS (
        SELECT
            LEAST(
                GREATEST(floor(extract(epoch FROM COALESCE(ts, clock_timestamp())) * 1000)::bigint, 0),
                281474976710655::bigint
            ) AS val,
            uuid_send(gen_random_uuid()) AS rnd
    ),
    patched AS (
        SELECT overlay(
            rnd
            placing substring(int8send(val) FROM 3 FOR 6)
            from 1 for 6
        ) AS b
        FROM ms
    )
    SELECT encode(
        set_byte(
            set_byte(b, 6, (get_byte(b, 6) & 15) | 112),
            8, (get_byte(b, 8) & 63) | 128
        ),
        'hex'
    )::uuid
    FROM patched;
$$;

CREATE OR REPLACE FUNCTION cnc_uuidv4_to_v7(tbl TEXT, old_id UUID, ts TIMESTAMPTZ)
RETURNS UUID
LANGUAGE sql
STABLE
STRICT
AS $$
    WITH raw AS (
        SELECT overlay(
            substring(sha256(convert_to(tbl || ':' || old_id::text, 'UTF8')) FROM 1 FOR 16)
            placing substring(int8send(LEAST(
                GREATEST(floor(extract(epoch FROM ts) * 1000)::bigint, 0),
                281474976710655::bigint
            )) FROM 3 FOR 6)
            from 1 for 6
        ) AS b
    )
    SELECT encode(
        set_byte(
            set_byte(b, 6, (get_byte(b, 6) & 15) | 112),
            8, (get_byte(b, 8) & 63) | 128
        ),
        'hex'
    )::uuid
    FROM raw;
$$;

CREATE OR REPLACE FUNCTION cnc_categories_search_text(cats TEXT[])
RETURNS TEXT
LANGUAGE sql
IMMUTABLE
AS $$
    SELECT COALESCE(array_to_string(cats, E'\n'), '');
$$;

CREATE OR REPLACE FUNCTION cnc_interview_search_text(
    p_company TEXT,
    p_role TEXT,
    p_level TEXT,
    p_location TEXT,
    p_rounds_summary TEXT,
    p_content TEXT,
    p_tips TEXT,
    p_tags TEXT[],
    p_questions JSONB
)
RETURNS TEXT
LANGUAGE sql
IMMUTABLE
AS $$
    SELECT LOWER(
           COALESCE(p_company, '') || E'\n' ||
           COALESCE(p_role, '') || E'\n' ||
           COALESCE(p_level, '') || E'\n' ||
           COALESCE(p_location, '') || E'\n' ||
           COALESCE(p_rounds_summary, '') || E'\n' ||
           COALESCE(p_content, '') || E'\n' ||
           COALESCE(p_tips, '') || E'\n' ||
           COALESCE(array_to_string(p_tags, E'\n'), '') || E'\n' ||
           COALESCE(
               (SELECT string_agg(COALESCE(elem->>'question', ''), E'\n')
                FROM jsonb_array_elements(
                    CASE WHEN jsonb_typeof(p_questions) = 'array' THEN p_questions ELSE '[]'::jsonb END
                ) AS elem),
               ''
           )
    );
$$;

CREATE TABLE IF NOT EXISTS users (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
    username TEXT NOT NULL,
    email TEXT UNIQUE NOT NULL,
    password TEXT,
    full_name TEXT NOT NULL DEFAULT '',
    date_of_birth TEXT,
    avatar_image_url TEXT,
    auth_provider TEXT DEFAULT 'local',
    auth_provider_id TEXT,
    is_sso_user BOOLEAN NOT NULL DEFAULT FALSE,
    email_verified BOOLEAN NOT NULL DEFAULT FALSE,
    email_verified_at TIMESTAMPTZ,
    last_seen_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version INTEGER NOT NULL DEFAULT 0
);

ALTER TABLE users ADD COLUMN IF NOT EXISTS last_seen_at TIMESTAMPTZ;
ALTER TABLE users ADD COLUMN IF NOT EXISTS email_verified BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE users ADD COLUMN IF NOT EXISTS email_verified_at TIMESTAMPTZ;
UPDATE users SET email_verified_at = COALESCE(email_verified_at, created_at) WHERE email_verified = TRUE AND email_verified_at IS NULL;
ALTER TABLE users ALTER COLUMN email_verified SET DEFAULT FALSE;

CREATE INDEX IF NOT EXISTS idx_users_username ON users (username);
CREATE INDEX IF NOT EXISTS idx_users_username_lower ON users (LOWER(username));
CREATE INDEX IF NOT EXISTS idx_users_email_lower ON users (LOWER(email));
CREATE INDEX IF NOT EXISTS idx_users_sso ON users (auth_provider, auth_provider_id) WHERE auth_provider_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_users_verified_directory_order
    ON users (LOWER(CASE WHEN full_name <> '' THEN full_name ELSE username END) ASC, username ASC)
    WHERE email_verified = TRUE;

CREATE TABLE IF NOT EXISTS password_reset_tokens (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash TEXT UNIQUE NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    used_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_password_reset_tokens_user_active
    ON password_reset_tokens (user_id, expires_at) WHERE used_at IS NULL;

CREATE TABLE IF NOT EXISTS email_verification_tokens (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash TEXT UNIQUE NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    used_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_email_verification_tokens_user_active
    ON email_verification_tokens (user_id, expires_at) WHERE used_at IS NULL;

CREATE TABLE IF NOT EXISTS posts (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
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
ALTER TABLE posts ADD COLUMN IF NOT EXISTS translations_summary JSONB;

CREATE OR REPLACE FUNCTION cnc_extract_post_translations_summary(raw_translations JSONB)
RETURNS JSONB
LANGUAGE sql
IMMUTABLE
AS $$
    SELECT COALESCE(
        jsonb_object_agg(
            kv.k,
            jsonb_build_object(
                'title', COALESCE(kv.v->>'title', ''),
                'description', COALESCE(kv.v->>'description', '')
            )
        ),
        '{}'::jsonb
    )
    FROM jsonb_each(
        CASE WHEN jsonb_typeof(raw_translations) = 'object' THEN raw_translations ELSE '{}'::jsonb END
    ) AS kv(k, v)
    WHERE jsonb_typeof(kv.v) = 'object'
      AND btrim(COALESCE(kv.v->>'title', '')) <> ''
      AND btrim(COALESCE(kv.v->>'content', '')) <> '';
$$;

CREATE OR REPLACE FUNCTION cnc_sync_post_translations_summary()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    NEW.translations_summary := cnc_extract_post_translations_summary(NEW.translations);
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_posts_translations_summary ON posts;
CREATE TRIGGER trg_posts_translations_summary
    BEFORE INSERT OR UPDATE OF translations ON posts
    FOR EACH ROW
    EXECUTE FUNCTION cnc_sync_post_translations_summary();

UPDATE posts
SET translations_summary = cnc_extract_post_translations_summary(translations)
WHERE translations_summary IS NULL;

ALTER TABLE posts ALTER COLUMN translations_summary SET DEFAULT '{}'::jsonb;
ALTER TABLE posts ALTER COLUMN translations_summary SET NOT NULL;

CREATE OR REPLACE FUNCTION cnc_posts_active_count_ins()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    v_delta BIGINT;
BEGIN
    SELECT COUNT(*)::BIGINT INTO v_delta FROM new_rows WHERE deleted = FALSE;
    IF v_delta <> 0 THEN
        INSERT INTO active_row_counts (table_name, row_count)
        VALUES ('posts', v_delta)
        ON CONFLICT (table_name) DO UPDATE
        SET row_count = GREATEST(0, active_row_counts.row_count + v_delta);
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION cnc_posts_active_count_del()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    v_delta BIGINT;
BEGIN
    SELECT COUNT(*)::BIGINT INTO v_delta FROM old_rows WHERE deleted = FALSE;
    IF v_delta <> 0 THEN
        UPDATE active_row_counts
        SET row_count = GREATEST(0, row_count - v_delta)
        WHERE table_name = 'posts';
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION cnc_posts_active_count_upd()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    v_delta BIGINT;
BEGIN
    SELECT
        (SELECT COUNT(*)::BIGINT FROM new_rows WHERE deleted = FALSE)
        - (SELECT COUNT(*)::BIGINT FROM old_rows WHERE deleted = FALSE)
    INTO v_delta;
    IF v_delta <> 0 THEN
        INSERT INTO active_row_counts (table_name, row_count)
        VALUES ('posts', GREATEST(0, v_delta))
        ON CONFLICT (table_name) DO UPDATE
        SET row_count = GREATEST(0, active_row_counts.row_count + v_delta);
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION cnc_posts_active_count_trunc()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    INSERT INTO active_row_counts (table_name, row_count)
    VALUES ('posts', 0)
    ON CONFLICT (table_name) DO UPDATE SET row_count = 0;
    RETURN NULL;
END;
$$;

DROP TRIGGER IF EXISTS trg_posts_active_count_ins ON posts;
CREATE TRIGGER trg_posts_active_count_ins
    AFTER INSERT ON posts
    REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT
    EXECUTE FUNCTION cnc_posts_active_count_ins();

DROP TRIGGER IF EXISTS trg_posts_active_count_del ON posts;
CREATE TRIGGER trg_posts_active_count_del
    AFTER DELETE ON posts
    REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT
    EXECUTE FUNCTION cnc_posts_active_count_del();

DROP TRIGGER IF EXISTS trg_posts_active_count_upd ON posts;
CREATE TRIGGER trg_posts_active_count_upd
    AFTER UPDATE ON posts
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT
    EXECUTE FUNCTION cnc_posts_active_count_upd();

DROP TRIGGER IF EXISTS trg_posts_active_count_trunc ON posts;
CREATE TRIGGER trg_posts_active_count_trunc
    AFTER TRUNCATE ON posts
    FOR EACH STATEMENT
    EXECUTE FUNCTION cnc_posts_active_count_trunc();

INSERT INTO active_row_counts (table_name, row_count)
VALUES ('posts', (SELECT COUNT(*)::BIGINT FROM posts WHERE deleted = FALSE))
ON CONFLICT (table_name) DO UPDATE SET row_count = EXCLUDED.row_count;

CREATE INDEX IF NOT EXISTS idx_posts_active_created ON posts (created_at DESC, id DESC) WHERE deleted = FALSE;
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM pg_class c
        JOIN pg_index i ON i.indexrelid = c.oid
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE c.relname = 'idx_posts_slug_active'
          AND n.nspname = current_schema()
          AND NOT i.indisunique
    ) THEN
        DROP INDEX idx_posts_slug_active;
    END IF;

    IF NOT EXISTS (
        SELECT 1
        FROM pg_class c
        JOIN pg_index i ON i.indexrelid = c.oid
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE c.relname = 'idx_posts_slug_active'
          AND n.nspname = current_schema()
          AND i.indisunique
    ) THEN
        WITH ranked AS (
            SELECT id,
                   slug,
                   ROW_NUMBER() OVER (PARTITION BY slug ORDER BY created_at ASC, id ASC) AS rn
            FROM posts
            WHERE deleted = FALSE
        )
        UPDATE posts p
        SET slug = r.slug || '-' || right(replace(p.id::text, '-', ''), 8)
        FROM ranked r
        WHERE p.id = r.id
          AND r.rn > 1;

        CREATE UNIQUE INDEX idx_posts_slug_active ON posts (slug) WHERE deleted = FALSE;
    END IF;
END $$;
CREATE INDEX IF NOT EXISTS idx_posts_user_id_active ON posts (user_id, created_at DESC, id DESC) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_posts_categories_gin ON posts USING GIN (categories) WHERE deleted = FALSE;

CREATE TABLE IF NOT EXISTS post_slug_history (
    slug TEXT PRIMARY KEY,
    post_id UUID NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_post_slug_history_post_id ON post_slug_history (post_id);

CREATE TABLE IF NOT EXISTS blogs (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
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
CREATE INDEX IF NOT EXISTS idx_cvs_user_published ON cvs (user_id) INCLUDE (is_published, updated_at);

CREATE TABLE IF NOT EXISTS interviews (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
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

ALTER TABLE interviews ADD COLUMN IF NOT EXISTS search_text TEXT;

CREATE OR REPLACE FUNCTION cnc_sync_interview_search_text()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    NEW.search_text := cnc_interview_search_text(
        NEW.company,
        NEW.role,
        NEW.level,
        NEW.location,
        NEW.rounds_summary,
        NEW.content,
        NEW.tips,
        NEW.tags,
        NEW.questions
    );
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_interviews_search_text ON interviews;
CREATE TRIGGER trg_interviews_search_text
    BEFORE INSERT OR UPDATE OF company, role, level, location, rounds_summary, content, tips, tags, questions ON interviews
    FOR EACH ROW
    EXECUTE FUNCTION cnc_sync_interview_search_text();

UPDATE interviews
SET search_text = cnc_interview_search_text(
    company, role, level, location, rounds_summary, content, tips, tags, questions
)
WHERE search_text IS NULL;

ALTER TABLE interviews ALTER COLUMN search_text SET DEFAULT '';
ALTER TABLE interviews ALTER COLUMN search_text SET NOT NULL;

CREATE INDEX IF NOT EXISTS idx_interviews_active_created ON interviews (created_at DESC, id DESC) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_interviews_slug_active ON interviews (slug) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_interviews_company_lower ON interviews (LOWER(company)) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_interviews_user_id ON interviews (user_id);
CREATE INDEX IF NOT EXISTS idx_interviews_active_stats
    ON interviews (company, outcome) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_interviews_tags_gin ON interviews USING GIN (tags) WHERE deleted = FALSE;

CREATE TABLE IF NOT EXISTS comments (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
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
CREATE INDEX IF NOT EXISTS idx_comments_user_id ON comments (user_id);

CREATE TABLE IF NOT EXISTS notifications (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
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
CREATE INDEX IF NOT EXISTS idx_notifications_post_id ON notifications (post_id);
CREATE INDEX IF NOT EXISTS idx_notifications_actor_user_id ON notifications (actor_user_id);

CREATE TABLE IF NOT EXISTS chat_conversations (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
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
CREATE INDEX IF NOT EXISTS idx_chat_members_user_last_read
    ON chat_members (user_id, conversation_id) INCLUDE (last_read_at);

CREATE TABLE IF NOT EXISTS chat_messages (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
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
    reply_to_message_id UUID REFERENCES chat_messages(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS sticker_pack_id TEXT;
ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS sticker_id TEXT;
ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS reply_to_message_id UUID REFERENCES chat_messages(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_chat_messages_conversation_created ON chat_messages (conversation_id, created_at ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_chat_messages_conv_created_sender
    ON chat_messages (conversation_id, created_at DESC, id DESC) INCLUDE (sender_id);
CREATE INDEX IF NOT EXISTS idx_chat_messages_sender_id ON chat_messages (sender_id);
CREATE INDEX IF NOT EXISTS idx_chat_messages_reply_to ON chat_messages (reply_to_message_id) WHERE reply_to_message_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_chat_messages_shared_post_id ON chat_messages (shared_post_id) WHERE shared_post_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS chat_calls (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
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
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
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

DELETE FROM interviews
WHERE user_id IS NULL
  AND id IN (
      'a1b2c3d4-0001-4000-8000-000000000101'::uuid,
      'a1b2c3d4-0002-4000-8000-000000000102'::uuid,
      'a1b2c3d4-0003-4000-8000-000000000103'::uuid
  );

ALTER TABLE users ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE password_reset_tokens ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE email_verification_tokens ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE posts ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE blogs ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE interviews ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE comments ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE notifications ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE chat_conversations ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE chat_messages ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE chat_calls ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE chat_attachments ALTER COLUMN id SET DEFAULT cnc_uuidv7();

DO $$
DECLARE
    v_trgm_schema TEXT;
    v_cur_schema TEXT := current_schema();
BEGIN
    BEGIN
        CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;
    EXCEPTION WHEN insufficient_privilege OR undefined_file OR feature_not_supported OR invalid_schema_name OR object_not_in_prerequisite_state THEN
        NULL;
    END;

    SELECT n.nspname INTO v_trgm_schema
    FROM pg_extension e
    JOIN pg_namespace n ON n.oid = e.extnamespace
    WHERE e.extname = 'pg_trgm'
      AND n.nspname NOT LIKE 'test_%'
    LIMIT 1;

    IF v_trgm_schema IS NOT NULL THEN
        EXECUTE format(
            'CREATE INDEX IF NOT EXISTS idx_users_username_trgm ON users USING GIN (username %I.gin_trgm_ops) WHERE email_verified = TRUE',
            v_trgm_schema
        );
        EXECUTE format(
            'CREATE INDEX IF NOT EXISTS idx_users_full_name_trgm ON users USING GIN (full_name %I.gin_trgm_ops) WHERE email_verified = TRUE',
            v_trgm_schema
        );
        EXECUTE format(
            'CREATE INDEX IF NOT EXISTS idx_posts_categories_trgm ON posts USING GIN (%I.cnc_categories_search_text(categories) %I.gin_trgm_ops) WHERE deleted = FALSE',
            v_cur_schema,
            v_trgm_schema
        );
        EXECUTE format(
            'CREATE INDEX IF NOT EXISTS idx_interviews_search_trgm ON interviews USING GIN (search_text %I.gin_trgm_ops) WHERE deleted = FALSE',
            v_trgm_schema
        );
    END IF;
END $$;

DO $$
DECLARE
    v_hieulm_id UUID;
    v_minhnguyen_id UUID;
    v_group_id UUID := cnc_uuidv7();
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
`

// ProfileBackfillSQL runs once (gated by schema_migrations) to backfill user avatars from CVs
// and sync denormalized author/sender/actor snapshots across chat_messages, comments, notifications,
// and interviews.
const ProfileBackfillSQL = `
DO $$
BEGIN
    UPDATE users u
    SET
        avatar_image_url = NULLIF(BTRIM(cv.profile->>'avatarUrl'), ''),
        updated_at = NOW()
    FROM cvs cv
    WHERE cv.user_id = u.id
      AND NULLIF(BTRIM(cv.profile->>'avatarUrl'), '') IS NOT NULL
      AND BTRIM(cv.profile->>'avatarUrl') !~* '^https?://([^/]+\.)?dicebear\.com/'
      AND (
          NULLIF(BTRIM(COALESCE(u.avatar_image_url, '')), '') IS NULL
          OR BTRIM(u.avatar_image_url) ~* '^https?://([^/]+\.)?dicebear\.com/'
      )
      AND u.avatar_image_url IS DISTINCT FROM NULLIF(BTRIM(cv.profile->>'avatarUrl'), '');

    UPDATE chat_messages m
    SET
        sender_avatar_url = COALESCE(NULLIF(BTRIM(u.avatar_image_url), ''), m.sender_avatar_url),
        sender_full_name = COALESCE(NULLIF(BTRIM(u.full_name), ''), m.sender_full_name)
    FROM users u
    WHERE u.id = m.sender_id
      AND (
          (NULLIF(BTRIM(u.avatar_image_url), '') IS NOT NULL AND m.sender_avatar_url IS DISTINCT FROM BTRIM(u.avatar_image_url))
          OR (NULLIF(BTRIM(u.full_name), '') IS NOT NULL AND m.sender_full_name IS DISTINCT FROM BTRIM(u.full_name))
      );

    UPDATE comments c
    SET
        author_avatar_url = COALESCE(NULLIF(BTRIM(u.avatar_image_url), ''), c.author_avatar_url),
        author_full_name = COALESCE(NULLIF(BTRIM(u.full_name), ''), c.author_full_name)
    FROM users u
    WHERE u.id = c.user_id
      AND (
          (NULLIF(BTRIM(u.avatar_image_url), '') IS NOT NULL AND c.author_avatar_url IS DISTINCT FROM BTRIM(u.avatar_image_url))
          OR (NULLIF(BTRIM(u.full_name), '') IS NOT NULL AND c.author_full_name IS DISTINCT FROM BTRIM(u.full_name))
      );

    UPDATE notifications n
    SET
        actor_avatar_url = COALESCE(NULLIF(BTRIM(u.avatar_image_url), ''), n.actor_avatar_url),
        actor_full_name = COALESCE(NULLIF(BTRIM(u.full_name), ''), n.actor_full_name)
    FROM users u
    WHERE u.id = n.actor_user_id
      AND (
          (NULLIF(BTRIM(u.avatar_image_url), '') IS NOT NULL AND n.actor_avatar_url IS DISTINCT FROM BTRIM(u.avatar_image_url))
          OR (NULLIF(BTRIM(u.full_name), '') IS NOT NULL AND n.actor_full_name IS DISTINCT FROM BTRIM(u.full_name))
      );

    UPDATE interviews i
    SET
        author_avatar_url = COALESCE(NULLIF(BTRIM(u.avatar_image_url), ''), i.author_avatar_url),
        author_full_name = COALESCE(NULLIF(BTRIM(u.full_name), ''), i.author_full_name)
    FROM users u
    WHERE u.id = i.user_id
      AND (
          (NULLIF(BTRIM(u.avatar_image_url), '') IS NOT NULL AND i.author_avatar_url IS DISTINCT FROM BTRIM(u.avatar_image_url))
          OR (NULLIF(BTRIM(u.full_name), '') IS NOT NULL AND i.author_full_name IS DISTINCT FROM BTRIM(u.full_name))
      );
END $$;
`
