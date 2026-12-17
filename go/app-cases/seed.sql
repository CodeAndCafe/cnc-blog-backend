-- Auto-generated from rust/app/src/units/util/db.rs + deterministic parity fixtures.
BEGIN;
SELECT pg_advisory_xact_lock(738291045);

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


TRUNCATE TABLE
  chat_message_reactions,
  chat_attachments,
  chat_call_participants,
  chat_calls,
  chat_messages,
  chat_members,
  chat_conversations,
  notifications,
  comments,
  interviews,
  cvs,
  blogs,
  posts,
  users
CASCADE;

INSERT INTO users (id, username, email, password, full_name, date_of_birth, avatar_image_url, auth_provider, auth_provider_id, is_sso_user, last_seen_at, created_at, updated_at, version) VALUES
  ('11111111-1111-4111-8111-111111111101', 'alice', 'alice@example.com', '$2b$10$xXUiD278ZmXqTlFfcs0sUOATlCPzpoWBs.JGl2czZoTK3mNGkwKia', 'Alice Nguyen', '1995-05-15', 'https://example.com/alice.png', 'local', NULL, FALSE, NULL, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', 0),
  ('11111111-1111-4111-8111-111111111102', 'bob', 'bob@example.com', '$2b$10$xXUiD278ZmXqTlFfcs0sUOATlCPzpoWBs.JGl2czZoTK3mNGkwKia', 'Bob Tran', '1996-06-16', 'https://example.com/bob.png', 'local', NULL, FALSE, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', 0),
  ('11111111-1111-4111-8111-111111111103', 'outsider', 'outsider@example.com', '$2b$10$xXUiD278ZmXqTlFfcs0sUOATlCPzpoWBs.JGl2czZoTK3mNGkwKia', 'Outsider Le', '1997-07-17', 'https://example.com/outsider.png', 'local', NULL, FALSE, NULL, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', 0),
  ('11111111-1111-4111-8111-111111111104', 'ssouser', 'sso@example.com', NULL, 'SSO User', '1998-08-18', 'https://example.com/sso.png', 'rauthy', 'sub-sso-1', TRUE, NULL, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', 0);

INSERT INTO posts (id, user_id, title, content, description, image, categories, slug, default_locale, translations, deleted, deleted_at, created_at, updated_at, version) VALUES
  ('22222222-2222-4222-8222-222222222201', '11111111-1111-4111-8111-111111111101', 'Seeded Rust Post', '<p>Hello &amp; <strong>Rust</strong></p>', 'First seeded post', 'https://example.com/p1.png', ARRAY['RustLang','Backend'], 'seeded-rust-post', 'vi',
   '{"vi":{"title":"Seeded Rust Post","description":"First seeded post","content":"<p>Hello &amp; <strong>Rust</strong></p>"},"en":{"title":"Seeded Rust Post EN","description":"English desc","content":"<p>English body</p>"}}'::jsonb,
   FALSE, NULL, '2026-01-01T01:00:00.000Z', '2026-01-01T01:00:00.000Z', 0),
  ('22222222-2222-4222-8222-222222222202', '11111111-1111-4111-8111-111111111101', 'Second Seeded Post', '<p>Delete me later</p>', 'Second desc', 'https://example.com/p2.png', ARRAY['GoLang','DevOps'], 'second-seeded-post', 'vi',
   '{"vi":{"title":"Second Seeded Post","description":"Second desc","content":"<p>Delete me later</p>"}}'::jsonb,
   FALSE, NULL, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', 0),
  ('22222222-2222-4222-8222-222222222203', '11111111-1111-4111-8111-111111111101', 'Soft Deleted Post', '<p>Gone</p>', 'Gone desc', 'https://example.com/p3.png', ARRAY['SoftDeletedCat','SiblingHidden'], 'soft-deleted-post', 'vi',
   '{}'::jsonb,
   TRUE, '2026-01-01T01:00:00.000Z', '2026-01-01T00:00:00.000Z', '2026-01-01T01:00:00.000Z', 0);

INSERT INTO blogs (id, user_id, name, description, image, level, slug, deleted, deleted_at, created_at, updated_at, version) VALUES
  ('33333333-3333-4333-8333-333333333301', '11111111-1111-4111-8111-111111111101', 'Alice Seed Blog', 'Alice description', NULL, 'beginner', 'alice-seed-blog-alice-description', FALSE, NULL, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', 0),
  ('33333333-3333-4333-8333-333333333302', '11111111-1111-4111-8111-111111111102', 'Bob Seed Blog', 'Bob description', 'https://example.com/b.png', 'intermediate', 'bob-seed-blog-bob-description', FALSE, NULL, '2026-01-01T01:00:00.000Z', '2026-01-01T01:00:00.000Z', 0);

INSERT INTO comments (id, post_id, post_slug, user_id, author_username, author_full_name, author_avatar_url, parent_id, reply_to_comment_id, reply_to_user_id, reply_to_username, reply_to_full_name, mentioned_usernames, content, like_user_ids, deleted, created_at, updated_at) VALUES
  ('44444444-4444-4444-8444-444444444401', '22222222-2222-4222-8222-222222222201', 'seeded-rust-post', '11111111-1111-4111-8111-111111111101', 'alice', 'Alice Nguyen', 'https://example.com/alice.png', NULL, NULL, NULL, NULL, NULL, ARRAY[]::text[], 'Top level seeded comment', ARRAY[]::uuid[], FALSE, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z'),
  ('44444444-4444-4444-8444-444444444403', '22222222-2222-4222-8222-222222222201', 'seeded-rust-post', '11111111-1111-4111-8111-111111111102', 'bob', 'Bob Tran', 'https://example.com/bob.png', '44444444-4444-4444-8444-444444444401', '44444444-4444-4444-8444-444444444401', '11111111-1111-4111-8111-111111111101', 'alice', 'Alice Nguyen', ARRAY['alice'], 'Reply from @alice fan', ARRAY[]::uuid[], FALSE, '2026-01-01T01:00:00.000Z', '2026-01-01T01:00:00.000Z'),
  ('44444444-4444-4444-8444-444444444402', '22222222-2222-4222-8222-222222222201', 'seeded-rust-post', '11111111-1111-4111-8111-111111111101', 'alice', 'Alice Nguyen', 'https://example.com/alice.png', NULL, NULL, NULL, NULL, NULL, ARRAY[]::text[], 'Comment to delete', ARRAY[]::uuid[], FALSE, '2026-01-01T02:00:00.000Z', '2026-01-01T02:00:00.000Z');

INSERT INTO notifications (id, recipient_user_id, actor_user_id, actor_username, actor_full_name, actor_avatar_url, kind, post_id, post_slug, post_title, comment_id, preview, is_read, created_at) VALUES
  ('44444444-4444-4444-8444-444444444501', '11111111-1111-4111-8111-111111111101', '11111111-1111-4111-8111-111111111102', 'bob', 'Bob Tran', 'https://example.com/bob.png', 'reply', '22222222-2222-4222-8222-222222222201', 'seeded-rust-post', 'Seeded Rust Post', '44444444-4444-4444-8444-444444444403', 'Reply from @alice fan', FALSE, '2026-01-01T01:00:00.000Z'),
  ('44444444-4444-4444-8444-444444444502', '11111111-1111-4111-8111-111111111101', '11111111-1111-4111-8111-111111111102', 'bob', 'Bob Tran', 'https://example.com/bob.png', 'mention', '22222222-2222-4222-8222-222222222201', 'seeded-rust-post', 'Seeded Rust Post', '44444444-4444-4444-8444-444444444403', 'Second unread notif', FALSE, '2026-01-01T02:00:00.000Z');

INSERT INTO cvs (user_id, username, username_lower, is_published, profile, created_at, updated_at) VALUES
  ('11111111-1111-4111-8111-111111111102', 'bob', 'bob', FALSE,
   '{"isPublished":false,"fullName":"Bob Private","headline":"Hidden","tagline":"","bio":"","location":"","availability":"","avatarUrl":"","publicEmail":"","phone":"","website":"","resumePdfUrl":"","theme":{"layout":"minimal","accentColor":"#6941c6","coverStyle":"minimal","coverImageUrl":"","showPosts":true,"compactMode":false,"themePreset":"sync","accentMode":"preset","visitorPolarity":"auto"},"socialLinks":[],"blocks":[]}'::jsonb,
   '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z');

INSERT INTO interviews (id, user_id, author_username, author_full_name, author_avatar_url, is_anonymous, company, role, level, location, interview_date, difficulty, outcome, rounds_summary, questions, content, tips, salary_range, tags, slug, helpful_user_ids, deleted, created_at, updated_at) VALUES
  ('44444444-4444-4444-8444-444444444601', '11111111-1111-4111-8111-111111111101', 'alice', 'Alice Nguyen', 'https://example.com/alice.png', FALSE, 'Acme Corp', 'Backend Engineer', 'Senior', 'Ha Noi', '2026-01', 'Hard', 'Offer', 'HR -> Tech',
   '[{"question":"Explain MVCC","answerHint":"Snapshots"}]'::jsonb,
   '<p>Great loop</p>', 'Read PG docs', '50M+', ARRAY['Go','PostgreSQL'], 'acme-corp-backend-engineer-44444444', ARRAY[]::uuid[], FALSE, '2026-01-01T01:00:00.000Z', '2026-01-01T01:00:00.000Z'),
  ('44444444-4444-4444-8444-444444444602', '11111111-1111-4111-8111-111111111101', 'alice', 'Alice Nguyen', 'https://example.com/alice.png', FALSE, 'Beta Labs', 'SWE', 'Mid-Level', 'HCMC', '2026-01', 'Easy', 'Rejected', '1 round',
   '[]'::jsonb,
   '<p>Short loop</p>', '', '', ARRAY['SQL'], 'beta-labs-swe-44444444', ARRAY[]::uuid[], FALSE, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z');

INSERT INTO chat_conversations (id, kind, title, avatar_url, direct_pair_key, creator_id, last_message_id, last_message_preview, last_message_sender_id, last_message_at, created_at, updated_at) VALUES
  ('55555555-5555-4555-8555-555555555501', 'direct', '', '', '11111111-1111-4111-8111-111111111101:11111111-1111-4111-8111-111111111102', '11111111-1111-4111-8111-111111111101', '66666666-6666-4666-8666-666666666601', 'Seeded hello', '11111111-1111-4111-8111-111111111101', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z'),
  ('55555555-5555-4555-8555-555555555502', 'group', 'Seeded Group', '', NULL, '11111111-1111-4111-8111-111111111101', NULL, '', NULL, '2026-01-01T01:00:00.000Z', '2026-01-01T01:00:00.000Z', '2026-01-01T01:00:00.000Z');

INSERT INTO chat_members (conversation_id, user_id, role, nickname, joined_at, last_read_at) VALUES
  ('55555555-5555-4555-8555-555555555501', '11111111-1111-4111-8111-111111111101', 'member', '', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z'),
  ('55555555-5555-4555-8555-555555555501', '11111111-1111-4111-8111-111111111102', 'member', '', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z'),
  ('55555555-5555-4555-8555-555555555502', '11111111-1111-4111-8111-111111111101', 'admin', '', '2026-01-01T01:00:00.000Z', '2026-01-01T01:00:00.000Z'),
  ('55555555-5555-4555-8555-555555555502', '11111111-1111-4111-8111-111111111102', 'member', '', '2026-01-01T01:00:00.000Z', '2026-01-01T01:00:00.000Z');

INSERT INTO chat_messages (id, conversation_id, sender_id, sender_username, sender_full_name, sender_avatar_url, content, shared_post_id, shared_post_categories, created_at) VALUES
  ('66666666-6666-4666-8666-666666666601', '55555555-5555-4555-8555-555555555501', '11111111-1111-4111-8111-111111111101', 'alice', 'Alice Nguyen', 'https://example.com/alice.png', 'Seeded hello', NULL, ARRAY[]::text[], '2026-01-01T00:00:00.000Z');

INSERT INTO chat_attachments (id, conversation_id, message_id, uploader_id, storage_backend, storage_bucket, storage_key, file_name, mime_type, size_bytes, kind, created_at) VALUES
  ('77777777-7777-4777-8777-777777777701', '55555555-5555-4555-8555-555555555501', '66666666-6666-4666-8666-666666666601', '11111111-1111-4111-8111-111111111101', 'local', '', 'chat-attachments/55555555-5555-4555-8555-555555555501/77777777-7777-4777-8777-777777777701', 'alphabet.txt', 'text/plain', 26, 'file', '2026-01-01T00:00:00.000Z'),
  ('77777777-7777-4777-8777-777777777702', '55555555-5555-4555-8555-555555555501', '66666666-6666-4666-8666-666666666601', '11111111-1111-4111-8111-111111111101', 'local', '', 'chat-attachments/55555555-5555-4555-8555-555555555501/77777777-7777-4777-8777-777777777702', 'pixel.png', 'image/png', 68, 'image', '2026-01-01T00:00:00.000Z');

INSERT INTO chat_calls (id, conversation_id, room_name, call_type, status, initiator_id, started_at, answered_at, ended_at, end_reason, created_at, updated_at) VALUES
  ('88888888-8888-4888-8888-888888888801', '55555555-5555-4555-8555-555555555502', 'cnc-call-88888888-8888-4888-8888-888888888801', 'audio', 'ringing', '11111111-1111-4111-8111-111111111101', '2099-01-01T00:00:00.000Z', NULL, NULL, NULL, '2026-01-01T01:00:00.000Z', '2026-01-01T01:00:00.000Z');

INSERT INTO chat_call_participants (call_id, user_id, state, joined_at, left_at, updated_at) VALUES
  ('88888888-8888-4888-8888-888888888801', '11111111-1111-4111-8111-111111111101', 'joined', '2026-01-01T01:00:00.000Z', NULL, '2026-01-01T01:00:00.000Z'),
  ('88888888-8888-4888-8888-888888888801', '11111111-1111-4111-8111-111111111102', 'invited', NULL, NULL, '2026-01-01T01:00:00.000Z');

COMMIT;
