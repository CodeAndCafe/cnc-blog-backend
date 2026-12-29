package db

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
)

func TestCreateLazyPoolValidatesURIsAndConfig(t *testing.T) {
	ctx := context.Background()
	p1, err := CreateLazyPool(ctx, "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog")
	if err != nil {
		t.Fatalf("valid uri failed: %v", err)
	}
	p1.Close()

	p2, err := CreateLazyPool(ctx, "postgresql://postgres:postgres@localhost:5432/test?connect_timeout=2")
	if err != nil {
		t.Fatalf("valid postgresql uri failed: %v", err)
	}
	if p2.Config().ConnConfig.ConnectTimeout != 2*time.Second {
		t.Fatalf("connect timeout = %v, want 2s", p2.Config().ConnConfig.ConnectTimeout)
	}
	p2.Close()

	if _, err := CreateLazyPool(ctx, "not-a-valid-postgres-uri://[::1"); err == nil {
		t.Fatal("expected invalid uri error")
	}
	if _, err := CreateLazyPool(ctx, "postgres://user@127.0.0.1:notaport/db"); err == nil {
		t.Fatal("expected invalid port error")
	}

	cfg, err := BuildPoolConfig("postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog")
	if err != nil {
		t.Fatalf("BuildPoolConfig: %v", err)
	}
	if cfg.MaxConns != PoolMaxSize {
		t.Fatalf("MaxConns = %d, want %d", cfg.MaxConns, PoolMaxSize)
	}
	if cfg.ConnConfig.ConnectTimeout != DefaultConnectTimeout {
		t.Fatalf("ConnectTimeout = %v, want %v", cfg.ConnConfig.ConnectTimeout, DefaultConnectTimeout)
	}
	if cfg.MinConns != 2 {
		t.Fatalf("MinConns = %d, want 2", cfg.MinConns)
	}
	if cfg.HealthCheckPeriod != 30*time.Second {
		t.Fatalf("HealthCheckPeriod = %v, want 30s", cfg.HealthCheckPeriod)
	}
	if cfg.MaxConnIdleTime != 5*time.Minute {
		t.Fatalf("MaxConnIdleTime = %v, want 5m", cfg.MaxConnIdleTime)
	}
	if cfg.MaxConnLifetime != 30*time.Minute {
		t.Fatalf("MaxConnLifetime = %v, want 30m", cfg.MaxConnLifetime)
	}
	if cfg.BeforeAcquire == nil {
		t.Fatal("expected BeforeAcquire connection state hook")
	}

	// Ensure SchemaSQL and UUIDv7MigrationSQL have no em/en dashes, use cnc_uuidv7 defaults,
	// and define all 14 tables + ALTER COLUMN DEFAULT statements.
	if strings.ContainsAny(SchemaSQL, "\u2014\u2013") {
		t.Fatal("SchemaSQL contains em/en dash")
	}
	if strings.ContainsAny(ProfileBackfillSQL, "\u2014\u2013") {
		t.Fatal("ProfileBackfillSQL contains em/en dash")
	}
	if strings.ContainsAny(UUIDv7MigrationSQL, "\u2014\u2013") {
		t.Fatal("UUIDv7MigrationSQL contains em/en dash")
	}
	if strings.ContainsAny(MinigameSchemaSQL, "\u2014\u2013") {
		t.Fatal("MinigameSchemaSQL contains em/en dash")
	}
	if strings.ContainsAny(MinigameGunnySchemaSQL, "\u2014\u2013") {
		t.Fatal("MinigameGunnySchemaSQL contains em/en dash")
	}
	if strings.ContainsAny(MinigameUnoSchemaSQL, "\u2014\u2013") {
		t.Fatal("MinigameUnoSchemaSQL contains em/en dash")
	}
	if strings.ContainsAny(MinigameKittensSchemaSQL, "\u2014\u2013") {
		t.Fatal("MinigameKittensSchemaSQL contains em/en dash")
	}
	for _, tbl := range []string{
		"minigame_guest_profiles",
		"minigame_monopoly_matches",
		"minigame_monopoly_match_players",
		"minigame_monopoly_leaderboard",
	} {
		if !strings.Contains(MinigameSchemaSQL, "CREATE TABLE IF NOT EXISTS "+tbl) {
			t.Errorf("missing table %s in MinigameSchemaSQL", tbl)
		}
	}
	if strings.Contains(MinigameSchemaSQL, "DEFAULT gen_random_uuid()") {
		t.Fatal("MinigameSchemaSQL must use cnc_uuidv7(), not gen_random_uuid()")
	}
	for _, tbl := range []string{
		"minigame_gunny_matches",
		"minigame_gunny_match_players",
		"minigame_gunny_leaderboard",
	} {
		if !strings.Contains(MinigameGunnySchemaSQL, "CREATE TABLE IF NOT EXISTS "+tbl) {
			t.Errorf("missing table %s in MinigameGunnySchemaSQL", tbl)
		}
	}
	if strings.Contains(MinigameGunnySchemaSQL, "DEFAULT gen_random_uuid()") {
		t.Fatal("MinigameGunnySchemaSQL must use cnc_uuidv7(), not gen_random_uuid()")
	}
	for _, tbl := range []string{
		"minigame_gunny_matches",
		"minigame_gunny_match_players",
	} {
		wantAlter := fmt.Sprintf("ALTER TABLE %s ALTER COLUMN id SET DEFAULT cnc_uuidv7();", tbl)
		if !strings.Contains(MinigameGunnySchemaSQL, wantAlter) {
			t.Errorf("MinigameGunnySchemaSQL missing %q", wantAlter)
		}
	}
	for _, tbl := range []string{"minigame_uno_matches", "minigame_uno_match_players", "minigame_uno_leaderboard"} {
		if !strings.Contains(MinigameUnoSchemaSQL, "CREATE TABLE IF NOT EXISTS "+tbl) {
			t.Errorf("missing table %s in MinigameUnoSchemaSQL", tbl)
		}
	}
	if strings.Contains(MinigameUnoSchemaSQL, "DEFAULT gen_random_uuid()") {
		t.Fatal("MinigameUnoSchemaSQL must use cnc_uuidv7(), not gen_random_uuid()")
	}
	for _, tbl := range []string{"minigame_uno_matches", "minigame_uno_match_players"} {
		wantAlter := fmt.Sprintf("ALTER TABLE %s ALTER COLUMN id SET DEFAULT cnc_uuidv7();", tbl)
		if !strings.Contains(MinigameUnoSchemaSQL, wantAlter) {
			t.Errorf("MinigameUnoSchemaSQL missing %q", wantAlter)
		}
	}
	for _, tbl := range []string{"minigame_kittens_matches", "minigame_kittens_match_players", "minigame_kittens_leaderboard"} {
		if !strings.Contains(MinigameKittensSchemaSQL, "CREATE TABLE IF NOT EXISTS "+tbl) {
			t.Errorf("missing table %s in MinigameKittensSchemaSQL", tbl)
		}
	}
	if strings.Contains(MinigameKittensSchemaSQL, "DEFAULT gen_random_uuid()") {
		t.Fatal("MinigameKittensSchemaSQL must use cnc_uuidv7(), not gen_random_uuid()")
	}
	for _, tbl := range []string{"minigame_kittens_matches", "minigame_kittens_match_players"} {
		wantAlter := fmt.Sprintf("ALTER TABLE %s ALTER COLUMN id SET DEFAULT cnc_uuidv7();", tbl)
		if !strings.Contains(MinigameKittensSchemaSQL, wantAlter) {
			t.Errorf("MinigameKittensSchemaSQL missing %q", wantAlter)
		}
	}
	if !strings.Contains(SchemaSQL, "CREATE OR REPLACE FUNCTION cnc_uuidv7(") {
		t.Fatal("SchemaSQL missing cnc_uuidv7 function")
	}
	if !strings.Contains(SchemaSQL, "CREATE OR REPLACE FUNCTION cnc_uuidv4_to_v7(") {
		t.Fatal("SchemaSQL missing cnc_uuidv4_to_v7 function")
	}
	if strings.Contains(SchemaSQL, "DEFAULT gen_random_uuid()") {
		t.Fatal("SchemaSQL still contains DEFAULT gen_random_uuid()")
	}
	for _, tbl := range []string{
		"users", "password_reset_tokens", "email_verification_tokens",
		"posts", "post_slug_history", "blogs", "cvs", "interviews", "comments", "notifications",
		"chat_conversations", "chat_members", "chat_messages", "chat_calls",
		"chat_call_participants", "chat_attachments", "chat_message_reactions",
	} {
		if !strings.Contains(SchemaSQL, "CREATE TABLE IF NOT EXISTS "+tbl) {
			t.Errorf("missing table %s in SchemaSQL", tbl)
		}
	}
	for _, tbl := range []string{
		"users", "password_reset_tokens", "email_verification_tokens",
		"posts", "blogs", "interviews", "comments", "notifications",
		"chat_conversations", "chat_messages", "chat_calls", "chat_attachments",
	} {
		wantAlter := fmt.Sprintf("ALTER TABLE %s ALTER COLUMN id SET DEFAULT cnc_uuidv7();", tbl)
		if !strings.Contains(SchemaSQL, wantAlter) {
			t.Errorf("SchemaSQL missing %q", wantAlter)
		}
	}
	for _, wantFrag := range []string{
		"ALTER TABLE users ADD COLUMN IF NOT EXISTS email_verified BOOLEAN NOT NULL DEFAULT TRUE;",
		"ALTER TABLE users ADD COLUMN IF NOT EXISTS email_verified_at TIMESTAMPTZ;",
		"ALTER TABLE users ALTER COLUMN email_verified SET DEFAULT FALSE;",
		"idx_email_verification_tokens_user_active",
	} {
		if !strings.Contains(SchemaSQL, wantFrag) {
			t.Errorf("SchemaSQL missing %q", wantFrag)
		}
	}
	if !strings.Contains(SchemaSQL, "CREATE UNIQUE INDEX idx_posts_slug_active ON posts (slug) WHERE deleted = FALSE;") {
		t.Fatal("SchemaSQL missing UNIQUE idx_posts_slug_active")
	}
	if strings.Contains(SchemaSQL, "CREATE INDEX IF NOT EXISTS idx_posts_slug_active") {
		t.Fatal("SchemaSQL still contains non-unique idx_posts_slug_active")
	}
	if !strings.Contains(SchemaSQL, "ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS reply_to_message_id UUID REFERENCES chat_messages(id) ON DELETE SET NULL;") {
		t.Fatal("SchemaSQL missing idempotent reply_to_message_id ALTER TABLE")
	}
	if !strings.Contains(SchemaSQL, "CREATE INDEX IF NOT EXISTS idx_chat_messages_reply_to ON chat_messages (reply_to_message_id) WHERE reply_to_message_id IS NOT NULL;") {
		t.Fatal("SchemaSQL missing partial idx_chat_messages_reply_to index")
	}
	if !strings.Contains(SchemaSQL, "CREATE INDEX IF NOT EXISTS idx_post_slug_history_post_id ON post_slug_history (post_id);") {
		t.Fatal("SchemaSQL missing idx_post_slug_history_post_id index")
	}
}

func TestConnectDBFailsFastOnUnreachableURI(t *testing.T) {
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1",
		AccessTokenSecret: "test",
		SessionSecret:     "test",
		CorsOrigin:        "http://localhost:3000",
		AppURL:            "http://localhost:3000",
		ImagesDir:         t.TempDir(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := ConnectDB(ctx, cfg); err == nil {
		t.Fatal("expected unreachable DB to fail")
	}
}

func extractUUIDv7Time(id uuid.UUID) time.Time {
	var buf [8]byte
	copy(buf[2:], id[:6])
	ms := int64(binary.BigEndian.Uint64(buf[:]))
	return time.UnixMilli(ms).UTC()
}

func TestEnsureSchemaMigratesUUIDv4ToV7Idempotently(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live PostgreSQL migration test (pool config): %v", err)
	}
	t.Cleanup(func() { pool.Close() })

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Skipf("skipping live PostgreSQL migration test (DB unreachable): %v", err)
	}

	var one int
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		conn.Release()
		t.Skipf("skipping live PostgreSQL migration test (ping failed): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_uuidv7_mig_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = conn.Exec(cleanCtx, "SET search_path TO public")
		_, _ = conn.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
		conn.Release()
	})

	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		t.Fatalf("create temp schema: %v", err)
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		t.Fatalf("set search_path: %v", err)
	}

	// 1. Initialize schema in isolated temp schema.
	if err := EnsureSchema(ctx, conn); err != nil {
		t.Fatalf("initial EnsureSchema failed: %v", err)
	}

	// 2. Seed legacy UUID v4 rows across all 14 tables with distinct millisecond timestamps.
	u1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440001")
	u2 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440002")
	p1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440011")
	b1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440021")
	iv1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440031")
	c1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440041")
	c2 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440042")
	n1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440051")
	convDM := uuid.MustParse("550e8400-e29b-41d4-a716-446655440061")
	convGrp := uuid.MustParse("c0c0a111-0001-4000-8000-000000000201")
	m1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440071")
	m2 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440072")
	call1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440081")
	att1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440091")
	prt1 := uuid.MustParse("550e8400-e29b-41d4-a716-4466554400a1")
	evt1 := uuid.MustParse("550e8400-e29b-41d4-a716-4466554400b1")

	tsU1 := time.Date(2025, 11, 1, 10, 0, 0, 123_000_000, time.UTC)
	tsU2 := time.Date(2025, 11, 1, 11, 0, 0, 456_000_000, time.UTC)
	tsP1 := time.Date(2025, 11, 2, 8, 15, 30, 789_000_000, time.UTC)
	tsB1 := time.Date(2025, 11, 3, 9, 0, 0, 111_000_000, time.UTC)
	tsIv1 := time.Date(2025, 11, 4, 12, 30, 45, 222_000_000, time.UTC)
	tsC1 := time.Date(2025, 11, 5, 13, 0, 0, 333_000_000, time.UTC)
	tsC2 := time.Date(2025, 11, 5, 13, 5, 0, 444_000_000, time.UTC)
	tsN1 := time.Date(2025, 11, 5, 13, 6, 0, 555_000_000, time.UTC)
	tsConvDM := time.Date(2025, 11, 6, 14, 0, 0, 666_000_000, time.UTC)
	tsConvGrp := time.Date(2025, 11, 6, 14, 10, 0, 777_000_000, time.UTC)
	tsM1 := time.Date(2025, 11, 7, 15, 0, 0, 888_000_000, time.UTC)
	tsM2 := time.Date(2025, 11, 7, 15, 1, 0, 111_000_000, time.UTC)
	tsCall1 := time.Date(2025, 11, 8, 16, 0, 0, 999_000_000, time.UTC)
	tsAtt1 := time.Date(2025, 11, 7, 15, 0, 1, 123_000_000, time.UTC)
	tsPrt1 := time.Date(2025, 11, 9, 10, 0, 0, 321_000_000, time.UTC)
	tsEvt1 := time.Date(2025, 11, 9, 11, 0, 0, 654_000_000, time.UTC)

	seedExec := func(sqlStmt string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sqlStmt, args...); err != nil {
			t.Fatalf("seed SQL failed (%s): %v", sqlStmt, err)
		}
	}

	customAvatarA := "https://s3.codeandcafe.com/cnc-blog/blog/images/custom-a.png"
	customAvatarB := "https://s3.codeandcafe.com/cnc-blog/blog/images/custom-b.png"
	seedExec(`INSERT INTO users (id, username, email, full_name, avatar_image_url, created_at, updated_at) VALUES ($1, 'mig_user_a', 'a@mig.test', 'User A', 'https://api.dicebear.com/7.x/avataaars/svg?seed=old', $2, $2), ($3, 'mig_user_b', 'b@mig.test', 'User B', $4, $5, $5)`,
		u1, tsU1, u2, customAvatarB, tsU2)
	seedExec(`INSERT INTO posts (id, user_id, title, content, description, image, categories, slug, created_at, updated_at) VALUES ($1, $2, 'Title', '<p>Body</p>', 'Desc', 'img.png', ARRAY['Go'], 'mig-post', $3, $3)`,
		p1, u1, tsP1)
	seedExec(`INSERT INTO post_slug_history (slug, post_id, created_at) VALUES ('mig-post-old', $1, $2)`, p1, tsP1)
	seedExec(`INSERT INTO blogs (id, user_id, name, description, level, slug, created_at, updated_at) VALUES ($1, $2, 'Blog A', 'Desc', 'beginner', 'mig-blog', $3, $3)`,
		b1, u1, tsB1)
	seedExec(`INSERT INTO cvs (user_id, username, username_lower, is_published, profile, created_at, updated_at) VALUES ($1, 'mig_user_a', 'mig_user_a', TRUE, jsonb_build_object('avatarUrl', $2::text), $3, $3)`,
		u1, customAvatarA, tsU1)
	seedExec(`INSERT INTO interviews (id, user_id, author_username, author_full_name, author_avatar_url, company, role, content, slug, helpful_user_ids, created_at, updated_at) VALUES ($1, $2, 'mig_user_a', 'Old Name', 'https://stale.example/iv.png', 'Acme', 'Backend', 'Great', 'mig-iv', ARRAY[$3::uuid, $2::uuid], $4, $4)`,
		iv1, u1, u2, tsIv1)
	seedExec(`INSERT INTO comments (id, post_id, post_slug, user_id, author_username, author_full_name, author_avatar_url, content, like_user_ids, created_at, updated_at) VALUES ($1, $2, 'mig-post', $3, 'mig_user_a', 'Old Name', 'https://stale.example/c1.png', 'Root', ARRAY[$4::uuid], $5, $5)`,
		c1, p1, u1, u2, tsC1)
	seedExec(`INSERT INTO comments (id, post_id, post_slug, user_id, author_username, author_full_name, author_avatar_url, parent_id, reply_to_comment_id, reply_to_user_id, content, like_user_ids, created_at, updated_at) VALUES ($1, $2, 'mig-post', $3, 'mig_user_b', 'Old B', 'https://stale.example/c2.png', $4, $4, $5, 'Reply', ARRAY[$5::uuid, $3::uuid], $6, $6)`,
		c2, p1, u2, c1, u1, tsC2)
	seedExec(`INSERT INTO notifications (id, recipient_user_id, actor_user_id, actor_username, actor_full_name, actor_avatar_url, kind, post_id, post_slug, post_title, comment_id, preview, created_at) VALUES ($1, $2, $3, 'mig_user_b', 'Old B', 'https://stale.example/n1.png', 'reply', $4, 'mig-post', 'Title', $5, 'Reply', $6)`,
		n1, u1, u2, p1, c2, tsN1)
	seedExec(`INSERT INTO chat_conversations (id, kind, title, direct_pair_key, creator_id, last_message_id, last_message_preview, last_message_sender_id, last_message_at, created_at, updated_at) VALUES ($1, 'direct', '', $2, $3, $4, 'hi', $3, $5, $5, $5), ($6, 'group', 'Test Group', NULL, $3, NULL, '', NULL, $7, $7, $7)`,
		convDM, u1.String()+":"+u2.String(), u1, m1, tsConvDM, convGrp, tsConvGrp)
	seedExec(`INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) VALUES ($1, $2, 'member', $3, $3), ($1, $4, 'member', $3, $3), ($5, $2, 'admin', $6, $6), ($5, $4, 'member', $6, $6)`,
		convDM, u1, tsConvDM, u2, convGrp, tsConvGrp)
	seedExec(`INSERT INTO chat_messages (id, conversation_id, sender_id, sender_username, sender_full_name, sender_avatar_url, content, shared_post_id, created_at) VALUES ($1, $2, $3, 'mig_user_a', 'Old Name', 'https://stale.example/m1.png', 'hello', $4, $5)`,
		m1, convDM, u1, p1, tsM1)
	seedExec(`INSERT INTO chat_messages (id, conversation_id, sender_id, sender_username, sender_full_name, sender_avatar_url, content, reply_to_message_id, created_at) VALUES ($1, $2, $3, 'mig_user_b', 'User B', '', 'reply hello', $4, $5)`,
		m2, convDM, u2, m1, tsM2)
	seedExec(`INSERT INTO chat_calls (id, conversation_id, room_name, call_type, status, initiator_id, started_at, created_at, updated_at) VALUES ($1, $2, $3, 'video', 'ended', $4, $5, $5, $5)`,
		call1, convGrp, "cnc-call-"+call1.String(), u1, tsCall1)
	seedExec(`INSERT INTO chat_call_participants (call_id, user_id, state, joined_at, updated_at) VALUES ($1, $2, 'joined', $3, $3), ($1, $4, 'missed', NULL, $3)`,
		call1, u1, tsCall1, u2)
	seedExec(`INSERT INTO chat_attachments (id, conversation_id, message_id, uploader_id, storage_backend, storage_bucket, storage_key, file_name, mime_type, size_bytes, kind, created_at) VALUES ($1, $2, $3, $4, 's3', 'cnc-blog', 'chat/old-conv/old-att/pic.png', 'pic.png', 'image/png', 128, 'image', $5)`,
		att1, convDM, m1, u1, tsAtt1)
	seedExec(`INSERT INTO chat_message_reactions (message_id, user_id, emoji, created_at) VALUES ($1, $2, '🔥', $3)`,
		m1, u2, tsM1)
	seedExec(`INSERT INTO password_reset_tokens (id, user_id, token_hash, expires_at, created_at) VALUES ($1, $2, 'mig_prt_hash', $3, $4)`,
		prt1, u1, tsPrt1.Add(30*time.Minute), tsPrt1)
	seedExec(`INSERT INTO email_verification_tokens (id, user_id, token_hash, expires_at, created_at) VALUES ($1, $2, 'mig_evt_hash', $3, $4)`,
		evt1, u2, tsEvt1.Add(24*time.Hour), tsEvt1)

	// 3. First EnsureSchema pass executes the v4 -> v7 data migration.
	if err := EnsureSchema(ctx, conn); err != nil {
		t.Fatalf("EnsureSchema migration run #1 failed: %v", err)
	}

	assertV7 := func(label string, oldID, newID uuid.UUID, wantTS time.Time) {
		t.Helper()
		if newID == oldID {
			t.Fatalf("%s was not migrated (still %s)", label, oldID)
		}
		if newID.Version() != 7 || newID.Variant() != uuid.RFC4122 {
			t.Fatalf("%s expected v7/RFC4122, got v%d/%v (%s)", label, newID.Version(), newID.Variant(), newID)
		}
		gotTS := extractUUIDv7Time(newID)
		if !gotTS.Equal(wantTS.Truncate(time.Millisecond)) {
			t.Fatalf("%s timestamp = %s, want %s", label, gotTS, wantTS.Truncate(time.Millisecond))
		}
	}

	var newU1, newU2 uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT id FROM users WHERE username = 'mig_user_a'`).Scan(&newU1); err != nil {
		t.Fatalf("query newU1: %v", err)
	}
	if err := conn.QueryRow(ctx, `SELECT id FROM users WHERE username = 'mig_user_b'`).Scan(&newU2); err != nil {
		t.Fatalf("query newU2: %v", err)
	}
	assertV7("u1", u1, newU1, tsU1)
	assertV7("u2", u2, newU2, tsU2)

	var newP1, p1User uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT id, user_id FROM posts WHERE slug = 'mig-post'`).Scan(&newP1, &p1User); err != nil {
		t.Fatalf("query posts: %v", err)
	}
	assertV7("p1", p1, newP1, tsP1)
	if p1User != newU1 {
		t.Fatalf("posts.user_id = %s, want %s", p1User, newU1)
	}
	var histPostID uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT post_id FROM post_slug_history WHERE slug = 'mig-post-old'`).Scan(&histPostID); err != nil || histPostID != newP1 {
		t.Fatalf("post_slug_history.post_id = %s (err=%v), want %s", histPostID, err, newP1)
	}

	var newB1, b1User uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT id, user_id FROM blogs WHERE slug = 'mig-blog'`).Scan(&newB1, &b1User); err != nil {
		t.Fatalf("query blogs: %v", err)
	}
	assertV7("b1", b1, newB1, tsB1)
	if b1User != newU1 {
		t.Fatalf("blogs.user_id = %s, want %s", b1User, newU1)
	}

	var cvUser uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT user_id FROM cvs WHERE username_lower = 'mig_user_a'`).Scan(&cvUser); err != nil {
		t.Fatalf("query cvs: %v", err)
	}
	if cvUser != newU1 {
		t.Fatalf("cvs.user_id = %s, want %s", cvUser, newU1)
	}

	var newIv1, ivUser uuid.UUID
	var helpfulIDs []uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT id, user_id, helpful_user_ids FROM interviews WHERE slug = 'mig-iv'`).Scan(&newIv1, &ivUser, &helpfulIDs); err != nil {
		t.Fatalf("query interviews: %v", err)
	}
	assertV7("iv1", iv1, newIv1, tsIv1)
	if ivUser != newU1 || !slices.Equal(helpfulIDs, []uuid.UUID{newU2, newU1}) {
		t.Fatalf("interviews mismatch: user=%s helpful=%v, want [%s %s]", ivUser, helpfulIDs, newU2, newU1)
	}

	var newC1, newC2, c2Post, c2User, c2Parent, c2ReplyC, c2ReplyU uuid.UUID
	var c1Likes, c2Likes []uuid.UUID
	var syncedU1Avatar, syncedIvAvatar, syncedC1Avatar, syncedC2Avatar, syncedN1Avatar, syncedM1Avatar string
	if err := conn.QueryRow(ctx, `SELECT avatar_image_url FROM users WHERE username = 'mig_user_a'`).Scan(&syncedU1Avatar); err != nil {
		t.Fatalf("query u1 avatar: %v", err)
	}
	if err := conn.QueryRow(ctx, `SELECT author_avatar_url FROM interviews WHERE slug = 'mig-iv'`).Scan(&syncedIvAvatar); err != nil {
		t.Fatalf("query iv avatar: %v", err)
	}
	if err := conn.QueryRow(ctx, `SELECT id, like_user_ids, author_avatar_url FROM comments WHERE content = 'Root'`).Scan(&newC1, &c1Likes, &syncedC1Avatar); err != nil {
		t.Fatalf("query c1: %v", err)
	}
	assertV7("c1", c1, newC1, tsC1)
	if !slices.Equal(c1Likes, []uuid.UUID{newU2}) {
		t.Fatalf("c1.like_user_ids = %v, want [%s]", c1Likes, newU2)
	}
	if err := conn.QueryRow(ctx, `SELECT id, post_id, user_id, parent_id, reply_to_comment_id, reply_to_user_id, like_user_ids, author_avatar_url FROM comments WHERE content = 'Reply'`).Scan(&newC2, &c2Post, &c2User, &c2Parent, &c2ReplyC, &c2ReplyU, &c2Likes, &syncedC2Avatar); err != nil {
		t.Fatalf("query c2: %v", err)
	}
	assertV7("c2", c2, newC2, tsC2)
	if c2Post != newP1 || c2User != newU2 || c2Parent != newC1 || c2ReplyC != newC1 || c2ReplyU != newU1 || !slices.Equal(c2Likes, []uuid.UUID{newU1, newU2}) {
		t.Fatalf("c2 refs mismatch: post=%s user=%s parent=%s rc=%s ru=%s likes=%v", c2Post, c2User, c2Parent, c2ReplyC, c2ReplyU, c2Likes)
	}

	var newN1, nRec, nAct, nPost, nCmt uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT id, recipient_user_id, actor_user_id, post_id, comment_id, actor_avatar_url FROM notifications`).Scan(&newN1, &nRec, &nAct, &nPost, &nCmt, &syncedN1Avatar); err != nil {
		t.Fatalf("query notifications: %v", err)
	}
	assertV7("n1", n1, newN1, tsN1)
	if nRec != newU1 || nAct != newU2 || nPost != newP1 || nCmt != newC2 {
		t.Fatalf("notifications refs mismatch")
	}

	var newM1, mConv, mSender, mSharedPost uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT id, conversation_id, sender_id, shared_post_id, sender_avatar_url FROM chat_messages WHERE content = 'hello'`).Scan(&newM1, &mConv, &mSender, &mSharedPost, &syncedM1Avatar); err != nil {
		t.Fatalf("query chat_messages m1: %v", err)
	}
	assertV7("m1", m1, newM1, tsM1)
	var newM2, m2ReplyTo uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT id, reply_to_message_id FROM chat_messages WHERE content = 'reply hello'`).Scan(&newM2, &m2ReplyTo); err != nil {
		t.Fatalf("query chat_messages m2: %v", err)
	}
	assertV7("m2", m2, newM2, tsM2)
	if m2ReplyTo != newM1 {
		t.Fatalf("m2.reply_to_message_id = %s, want %s", m2ReplyTo, newM1)
	}
	if syncedU1Avatar != customAvatarA || syncedIvAvatar != customAvatarA || syncedC1Avatar != customAvatarA || syncedM1Avatar != customAvatarA || syncedC2Avatar != customAvatarB || syncedN1Avatar != customAvatarB {
		t.Fatalf("avatar backfill mismatch: u1=%q iv=%q c1=%q m1=%q c2=%q n1=%q", syncedU1Avatar, syncedIvAvatar, syncedC1Avatar, syncedM1Avatar, syncedC2Avatar, syncedN1Avatar)
	}

	var newConvDM, dmCreator, dmLastMsg, dmLastSender uuid.UUID
	var dmPairKey string
	if err := conn.QueryRow(ctx, `SELECT id, direct_pair_key, creator_id, last_message_id, last_message_sender_id FROM chat_conversations WHERE kind = 'direct'`).Scan(&newConvDM, &dmPairKey, &dmCreator, &dmLastMsg, &dmLastSender); err != nil {
		t.Fatalf("query direct conv: %v", err)
	}
	assertV7("convDM", convDM, newConvDM, tsConvDM)
	wantPairKey := newU1.String() + ":" + newU2.String()
	if strings.Compare(newU2.String(), newU1.String()) < 0 {
		wantPairKey = newU2.String() + ":" + newU1.String()
	}
	if dmPairKey != wantPairKey || dmCreator != newU1 || dmLastMsg != newM1 || dmLastSender != newU1 {
		t.Fatalf("direct conv mismatch: pair=%q (want %q) creator=%s lastMsg=%s lastSender=%s", dmPairKey, wantPairKey, dmCreator, dmLastMsg, dmLastSender)
	}
	if mConv != newConvDM || mSender != newU1 || mSharedPost != newP1 {
		t.Fatalf("chat_messages refs mismatch")
	}

	var newConvGrp, grpCreator uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT id, creator_id FROM chat_conversations WHERE kind = 'group'`).Scan(&newConvGrp, &grpCreator); err != nil {
		t.Fatalf("query group conv: %v", err)
	}
	assertV7("convGrp", convGrp, newConvGrp, tsConvGrp)
	if grpCreator != newU1 {
		t.Fatalf("group creator = %s, want %s", grpCreator, newU1)
	}

	var memberCount int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM chat_members WHERE (conversation_id = $1 OR conversation_id = $2) AND user_id IN ($3, $4)`, newConvDM, newConvGrp, newU1, newU2).Scan(&memberCount); err != nil || memberCount != 4 {
		t.Fatalf("chat_members count=%d err=%v, want 4", memberCount, err)
	}

	var newCall1, callConv, callInit uuid.UUID
	var roomName string
	if err := conn.QueryRow(ctx, `SELECT id, conversation_id, room_name, initiator_id FROM chat_calls`).Scan(&newCall1, &callConv, &roomName, &callInit); err != nil {
		t.Fatalf("query chat_calls: %v", err)
	}
	assertV7("call1", call1, newCall1, tsCall1)
	if callConv != newConvGrp || callInit != newU1 || roomName != "cnc-call-"+newCall1.String() {
		t.Fatalf("chat_calls mismatch: conv=%s init=%s room=%q", callConv, callInit, roomName)
	}

	var callPartCount int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM chat_call_participants WHERE call_id = $1 AND user_id IN ($2, $3)`, newCall1, newU1, newU2).Scan(&callPartCount); err != nil || callPartCount != 2 {
		t.Fatalf("chat_call_participants count=%d err=%v", callPartCount, err)
	}

	var newAtt1, attConv, attMsg, attUp uuid.UUID
	var attStorageKey string
	if err := conn.QueryRow(ctx, `SELECT id, conversation_id, message_id, uploader_id, storage_key FROM chat_attachments`).Scan(&newAtt1, &attConv, &attMsg, &attUp, &attStorageKey); err != nil {
		t.Fatalf("query chat_attachments: %v", err)
	}
	assertV7("att1", att1, newAtt1, tsAtt1)
	if attConv != newConvDM || attMsg != newM1 || attUp != newU1 || attStorageKey != "chat/old-conv/old-att/pic.png" {
		t.Fatalf("chat_attachments mismatch: conv=%s msg=%s up=%s key=%q", attConv, attMsg, attUp, attStorageKey)
	}

	var reactionCount int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM chat_message_reactions WHERE message_id = $1 AND user_id = $2 AND emoji = '🔥'`, newM1, newU2).Scan(&reactionCount); err != nil || reactionCount != 1 {
		t.Fatalf("chat_message_reactions count=%d err=%v", reactionCount, err)
	}

	var newPrt1, prtUser uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT id, user_id FROM password_reset_tokens WHERE token_hash = 'mig_prt_hash'`).Scan(&newPrt1, &prtUser); err != nil {
		t.Fatalf("query password_reset_tokens: %v", err)
	}
	assertV7("prt1", prt1, newPrt1, tsPrt1)
	if prtUser != newU1 {
		t.Fatalf("password_reset_tokens.user_id = %s, want %s", prtUser, newU1)
	}

	var newEvt1, evtUser uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT id, user_id FROM email_verification_tokens WHERE token_hash = 'mig_evt_hash'`).Scan(&newEvt1, &evtUser); err != nil {
		t.Fatalf("query email_verification_tokens: %v", err)
	}
	assertV7("evt1", evt1, newEvt1, tsEvt1)
	if evtUser != newU2 {
		t.Fatalf("email_verification_tokens.user_id = %s, want %s", evtUser, newU2)
	}

	// Verify all 38 FKs are restored cleanly in temp schema (33 core + 2 monopoly + 1 gunny + 1 uno + 1 kittens).
	var fkCount int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_constraint con JOIN pg_class c ON c.oid = con.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = current_schema() AND con.contype = 'f'`).Scan(&fkCount); err != nil || fkCount != 38 {
		t.Fatalf("FK count = %d (err=%v), want 38", fkCount, err)
	}

	// Verify column default cnc_uuidv7() produces a v7 UUID when inserting without explicit id.
	var defaultUserID uuid.UUID
	if err := conn.QueryRow(ctx, `INSERT INTO users (username, email) VALUES ('default_v7', 'default_v7@mig.test') RETURNING id`).Scan(&defaultUserID); err != nil {
		t.Fatalf("default insert users failed: %v", err)
	}
	if defaultUserID.Version() != 7 {
		t.Fatalf("default user id expected v7, got v%d (%s)", defaultUserID.Version(), defaultUserID)
	}

	// 4. Second EnsureSchema pass must be strictly idempotent (every ID identical).
	if err := EnsureSchema(ctx, conn); err != nil {
		t.Fatalf("EnsureSchema migration run #2 failed: %v", err)
	}

	checkSame := func(label, query string, want uuid.UUID) {
		t.Helper()
		var got uuid.UUID
		if err := conn.QueryRow(ctx, query).Scan(&got); err != nil || got != want {
			t.Fatalf("idempotency mismatch for %s: got=%s err=%v want=%s", label, got, err, want)
		}
	}
	checkSame("u1", `SELECT id FROM users WHERE username = 'mig_user_a'`, newU1)
	checkSame("u2", `SELECT id FROM users WHERE username = 'mig_user_b'`, newU2)
	checkSame("defaultUser", `SELECT id FROM users WHERE username = 'default_v7'`, defaultUserID)
	checkSame("p1", `SELECT id FROM posts WHERE slug = 'mig-post'`, newP1)
	checkSame("p1_hist", `SELECT post_id FROM post_slug_history WHERE slug = 'mig-post-old'`, newP1)
	checkSame("b1", `SELECT id FROM blogs WHERE slug = 'mig-blog'`, newB1)
	checkSame("iv1", `SELECT id FROM interviews WHERE slug = 'mig-iv'`, newIv1)
	checkSame("c1", `SELECT id FROM comments WHERE content = 'Root'`, newC1)
	checkSame("c2", `SELECT id FROM comments WHERE content = 'Reply'`, newC2)
	checkSame("n1", `SELECT id FROM notifications LIMIT 1`, newN1)
	checkSame("convDM", `SELECT id FROM chat_conversations WHERE kind = 'direct'`, newConvDM)
	checkSame("convGrp", `SELECT id FROM chat_conversations WHERE kind = 'group'`, newConvGrp)
	checkSame("m1", `SELECT id FROM chat_messages WHERE content = 'hello'`, newM1)
	checkSame("m2", `SELECT id FROM chat_messages WHERE content = 'reply hello'`, newM2)
	checkSame("m2.reply_to_message_id", `SELECT reply_to_message_id FROM chat_messages WHERE content = 'reply hello'`, newM1)
	checkSame("call1", `SELECT id FROM chat_calls LIMIT 1`, newCall1)
	checkSame("att1", `SELECT id FROM chat_attachments LIMIT 1`, newAtt1)
	checkSame("prt1", `SELECT id FROM password_reset_tokens WHERE token_hash = 'mig_prt_hash'`, newPrt1)
	checkSame("evt1", `SELECT id FROM email_verification_tokens WHERE token_hash = 'mig_evt_hash'`, newEvt1)
}

func TestEnsureSchemaEmailVerifiedMigrationPreservesExistingUsers(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live PostgreSQL migration test (pool config): %v", err)
	}
	t.Cleanup(func() { pool.Close() })

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Skipf("skipping live PostgreSQL migration test (DB unreachable): %v", err)
	}

	var one int
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		conn.Release()
		t.Skipf("skipping live PostgreSQL migration test (ping failed): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_email_verified_mig_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = conn.Exec(cleanCtx, "SET search_path TO public")
		_, _ = conn.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
		conn.Release()
	})

	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		t.Fatalf("create temp schema: %v", err)
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		t.Fatalf("set search_path: %v", err)
	}

	// Simulate a pre-migration production users table without email_verified columns.
	legacyCreatedAt := time.Date(2025, 6, 15, 8, 30, 0, 0, time.UTC)
	legacyUserID := uuid.Must(uuid.NewV7())
	if _, err := conn.Exec(ctx, `
		CREATE TABLE users (
			id UUID PRIMARY KEY,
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
	`); err != nil {
		t.Fatalf("create legacy users table: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO users (id, username, email, full_name, created_at, updated_at) VALUES ($1, 'legacy_prod_user', 'legacy@codeandcafe.com', 'Legacy User', $2, $2)`,
		legacyUserID, legacyCreatedAt,
	); err != nil {
		t.Fatalf("seed legacy user: %v", err)
	}

	// Run EnsureSchema migration #1.
	if err := EnsureSchema(ctx, conn); err != nil {
		t.Fatalf("EnsureSchema #1 failed: %v", err)
	}

	var legacyVerified bool
	var legacyVerifiedAt *time.Time
	if err := conn.QueryRow(ctx, `SELECT email_verified, email_verified_at FROM users WHERE id = $1`, legacyUserID).Scan(&legacyVerified, &legacyVerifiedAt); err != nil {
		t.Fatalf("query legacy user: %v", err)
	}
	if !legacyVerified {
		t.Fatal("existing production user must stay email_verified = TRUE after migration")
	}
	if legacyVerifiedAt == nil || !legacyVerifiedAt.UTC().Equal(legacyCreatedAt) {
		t.Fatalf("expected legacy email_verified_at = %v, got %v", legacyCreatedAt, legacyVerifiedAt)
	}

	// Inserting a new user omitting email_verified must default to FALSE.
	var newVerified bool
	var newVerifiedAt *time.Time
	if err := conn.QueryRow(ctx,
		`INSERT INTO users (username, email) VALUES ('fresh_local_user', 'fresh@codeandcafe.com') RETURNING email_verified, email_verified_at`,
	).Scan(&newVerified, &newVerifiedAt); err != nil {
		t.Fatalf("insert fresh user: %v", err)
	}
	if newVerified || newVerifiedAt != nil {
		t.Fatalf("new user default expected (false, nil), got (%v, %v)", newVerified, newVerifiedAt)
	}

	// Re-running EnsureSchema must preserve both legacy verified and fresh unverified rows.
	if err := EnsureSchema(ctx, conn); err != nil {
		t.Fatalf("EnsureSchema #2 failed: %v", err)
	}
	if err := conn.QueryRow(ctx, `SELECT email_verified FROM users WHERE username = 'legacy_prod_user'`).Scan(&legacyVerified); err != nil || !legacyVerified {
		t.Fatalf("legacy user after rerun: verified=%v err=%v", legacyVerified, err)
	}
	if err := conn.QueryRow(ctx, `SELECT email_verified, email_verified_at FROM users WHERE username = 'fresh_local_user'`).Scan(&newVerified, &newVerifiedAt); err != nil || newVerified || newVerifiedAt != nil {
		t.Fatalf("fresh user after rerun: verified=%v verifiedAt=%v err=%v", newVerified, newVerifiedAt, err)
	}
}

func TestEnsureSchemaWarmBootZeroTableScansAndCoveringIndexes(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live PostgreSQL index/warm-boot test: %v", err)
	}
	t.Cleanup(func() { pool.Close() })

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Skipf("skipping live PostgreSQL index/warm-boot test (DB unreachable): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_warm_boot_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = conn.Exec(cleanCtx, "SET search_path TO public")
		_, _ = conn.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
		conn.Release()
	})

	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		t.Fatalf("create temp schema: %v", err)
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		t.Fatalf("set search_path: %v", err)
	}

	if err := EnsureSchema(ctx, conn); err != nil {
		t.Fatalf("EnsureSchema #1: %v", err)
	}

	// Verify all required covering and missing FK indexes exist.
	wantIndexes := []string{
		"idx_chat_messages_conv_created_sender",
		"idx_chat_members_user_last_read",
		"idx_chat_messages_sender_id",
		"idx_notifications_actor_user_id",
		"idx_interviews_user_id",
		"idx_interviews_active_stats",
		"idx_interviews_tags_gin",
		"idx_users_verified_directory_order",
		"idx_cvs_user_published",
		"idx_minigame_lb_elo",
		"idx_minigame_lb_best_score",
		"idx_minigame_lb_wins",
		"idx_minigame_lb_peak_net_worth",
		"idx_minigame_lb_type_elo",
		"idx_minigame_gunny_lb_elo",
		"idx_minigame_gunny_lb_wins",
		"idx_minigame_gunny_lb_boss_clears",
		"idx_minigame_gunny_lb_pit_kos",
		"idx_minigame_gunny_lb_type_elo",
		"idx_minigame_uno_lb_elo",
		"idx_minigame_uno_lb_wins",
		"idx_minigame_uno_lb_no_mercy_wins",
		"idx_minigame_uno_lb_uno_catches",
		"idx_minigame_uno_lb_type_elo",
		"idx_minigame_kittens_lb_elo",
		"idx_minigame_kittens_lb_wins",
		"idx_minigame_kittens_lb_chaos_wins",
		"idx_minigame_kittens_lb_defuses_used",
		"idx_minigame_kittens_lb_type_elo",
	}
	for _, idxName := range wantIndexes {
		var exists bool
		if err := conn.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1)`,
			idxName,
		).Scan(&exists); err != nil || !exists {
			t.Fatalf("expected index %s to exist (err=%v)", idxName, err)
		}
	}

	// Verify pg_trgm indexes exist whenever pg_trgm extension is installed.
	var hasTrgm bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm')`).Scan(&hasTrgm); err == nil && hasTrgm {
		for _, idxName := range []string{
			"idx_users_username_trgm",
			"idx_users_full_name_trgm",
			"idx_posts_categories_trgm",
			"idx_interviews_search_trgm",
		} {
			var exists bool
			if err := conn.QueryRow(
				ctx,
				`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1)`,
				idxName,
			).Scan(&exists); err != nil || !exists {
				t.Fatalf("expected pg_trgm index %s to exist (err=%v)", idxName, err)
			}
		}
	}

	// Seed rows so one-time data migrations execute and record themselves in schema_migrations.
	var uid uuid.UUID
	if err := conn.QueryRow(ctx, `INSERT INTO users (username, email, full_name, email_verified) VALUES ('warm_u', 'warm@test.local', 'Warm User', TRUE) RETURNING id`).Scan(&uid); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	var p1, p2 uuid.UUID
	if err := conn.QueryRow(ctx, `INSERT INTO posts (user_id, title, content, description, image, categories, slug) VALUES ($1, 'P1', 'C1', 'D1', 'I1', ARRAY['Go'], 'p1') RETURNING id`, uid).Scan(&p1); err != nil {
		t.Fatalf("seed p1: %v", err)
	}
	if err := conn.QueryRow(ctx, `INSERT INTO posts (user_id, title, content, description, image, categories, slug) VALUES ($1, 'P2', 'C2', 'D2', 'I2', ARRAY['Rust'], 'p2') RETURNING id`, uid).Scan(&p2); err != nil {
		t.Fatalf("seed p2: %v", err)
	}

	// Verify active_row_counts trigger tracks INSERT, no-op UPDATE, soft-delete, restore, and DELETE.
	assertPostCount := func(want int64) {
		t.Helper()
		var got int64
		if err := conn.QueryRow(ctx, `SELECT row_count FROM active_row_counts WHERE table_name = 'posts'`).Scan(&got); err != nil || got != want {
			t.Fatalf("active_row_counts(posts) = %d (err=%v), want %d", got, err, want)
		}
	}
	assertPostCount(2)
	if _, err := conn.Exec(ctx, `UPDATE posts SET title = 'P1 Edited' WHERE id = $1`, p1); err != nil {
		t.Fatalf("edit post: %v", err)
	}
	assertPostCount(2)
	if _, err := conn.Exec(ctx, `UPDATE posts SET deleted = TRUE WHERE id = $1`, p1); err != nil {
		t.Fatalf("soft-delete post: %v", err)
	}
	assertPostCount(1)
	if _, err := conn.Exec(ctx, `UPDATE posts SET deleted = FALSE WHERE id = $1`, p1); err != nil {
		t.Fatalf("restore post: %v", err)
	}
	assertPostCount(2)
	if _, err := conn.Exec(ctx, `DELETE FROM posts WHERE id = $1`, p2); err != nil {
		t.Fatalf("delete post: %v", err)
	}
	assertPostCount(1)

	// Run #2 completes and records all 7 migrations in schema_migrations.
	if err := EnsureSchema(ctx, conn); err != nil {
		t.Fatalf("EnsureSchema #2: %v", err)
	}
	var migCount int
	if err := conn.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ANY($1)`, []string{
		MigrationSchemaDDL,
		MigrationUUIDv7Backfill,
		MigrationProfileBackfill,
		MigrationMinigameSchema,
		MigrationMinigameGunnySchema,
		MigrationMinigameUnoSchema,
		MigrationMinigameKittensSchema,
	}).Scan(&migCount); err != nil || migCount != 7 {
		t.Fatalf("schema_migrations count = %d (err=%v), want 7", migCount, err)
	}

	// Flush backend-local cumulative stats from Run #2 before snapshotting baseline counts
	// (PostgreSQL 15+ batches stat flushes on a 500ms timer unless pg_stat_force_next_flush() is called).
	const seqScanQuery = `SELECT COALESCE(SUM(seq_scan), 0) FROM pg_stat_user_tables WHERE schemaname = current_schema() AND relname IN ('users', 'posts', 'chat_messages', 'comments', 'notifications', 'interviews')`
	flushAndReadScans := func(label string) int64 {
		t.Helper()
		if _, err := conn.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatalf("%s pg_stat_force_next_flush: %v", label, err)
		}
		if _, err := conn.Exec(ctx, `SELECT pg_stat_clear_snapshot()`); err != nil {
			t.Fatalf("%s pg_stat_clear_snapshot: %v", label, err)
		}
		var scans int64
		if err := conn.QueryRow(ctx, seqScanQuery).Scan(&scans); err != nil {
			t.Fatalf("%s seq_scan query: %v", label, err)
		}
		return scans
	}

	// Run #3 is a warm boot and must execute zero scans on users/posts/chat_messages/etc.
	beforeScans := flushAndReadScans("before warm boot")
	if beforeScans == 0 {
		t.Fatalf("expected non-zero baseline seq_scan count after EnsureSchema #2 flush, got 0")
	}

	warmStart := time.Now()
	if err := EnsureSchema(ctx, conn); err != nil {
		t.Fatalf("EnsureSchema #3 warm boot: %v", err)
	}
	warmElapsed := time.Since(warmStart)

	afterScans := flushAndReadScans("after warm boot")
	if afterScans != beforeScans {
		t.Fatalf("warm boot EnsureSchema caused seq_scan delta %d (before=%d after=%d)", afterScans-beforeScans, beforeScans, afterScans)
	}
	t.Logf("Warm boot EnsureSchema completed in %v with 0 table scans (baseline=%d after=%d)", warmElapsed, beforeScans, afterScans)
}
