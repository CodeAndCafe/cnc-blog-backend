package notification

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

func TestMakeNotificationPreview(t *testing.T) {
	if got := MakeNotificationPreview("  Chào   @hieulm\n\nBài viết rất hay!  "); got != "Chào @hieulm Bài viết rất hay!" {
		t.Fatalf("got %q", got)
	}
	long := strings.Repeat("a", 200)
	preview := MakeNotificationPreview(long)
	if utf8.RuneCountInString(preview) != MaxPreviewChars+1 || !strings.HasSuffix(preview, "…") {
		t.Fatalf("preview len=%d %q", utf8.RuneCountInString(preview), preview)
	}
}

func TestNotificationViewJSON(t *testing.T) {
	dt := time.UnixMilli(1764694766000).UTC()
	doc := NotificationDoc{
		ID:              uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		RecipientUserID: uuid.MustParse("00000000-0000-0000-0000-000000000002"),
		ActorUserID:     uuid.MustParse("00000000-0000-0000-0000-000000000003"),
		ActorUsername:   "hieulm",
		ActorFullName:   "Hiếu Lương Minh",
		ActorAvatarURL:  "javascript:alert(1)",
		Kind:            "reply",
		PostID:          uuid.MustParse("00000000-0000-0000-0000-000000000004"),
		PostSlug:        "rust-sse",
		PostTitle:       "Rust SSE",
		CommentID:       uuid.MustParse("00000000-0000-0000-0000-000000000005"),
		Preview:         "@alice thanks!",
		IsRead:          false,
		CreatedAt:       dt,
	}
	view := doc.ToViewJSON()
	if view.Actor.FullName != "Hiếu Lương Minh" || view.Actor.AvatarURL != "" {
		t.Fatalf("actor = %+v", view.Actor)
	}
	raw, _ := json.Marshal(view)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["postSlug"] != "rust-sse" || m["postTitle"] != "Rust SSE" || m["isRead"] != false || m["createdAt"] != "2025-12-02T16:59:26.000Z" {
		t.Fatalf("json = %s", raw)
	}
}

func TestNotificationBatchInsertCountAndListCTELivePostgreSQL(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live notification SQL test: %v", err)
	}
	conn, err := adminPool.Acquire(ctx)
	if err != nil {
		adminPool.Close()
		t.Skipf("skipping live notification SQL test (DB unreachable): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_notif_sql_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		conn.Release()
		adminPool.Close()
		t.Fatalf("create schema: %v", err)
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		conn.Release()
		adminPool.Close()
		t.Fatalf("set search_path: %v", err)
	}
	if err := db.EnsureSchema(ctx, conn); err != nil {
		conn.Release()
		adminPool.Close()
		t.Fatalf("EnsureSchema: %v", err)
	}
	conn.Release()

	poolCfg, err := db.BuildPoolConfig(dbURL)
	if err != nil {
		adminPool.Close()
		t.Fatalf("BuildPoolConfig: %v", err)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = tmpSchema
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		adminPool.Close()
		t.Fatalf("pgxpool.NewWithConfig: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = adminPool.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
		adminPool.Close()
	})

	uActor := base.GenerateUUID()
	uRec1 := base.GenerateUUID()
	uRec2 := base.GenerateUUID()
	postID := base.GenerateUUID()
	cmtID := base.GenerateUUID()

	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, email, full_name, email_verified) VALUES ($1, 'actor_u', 'a@n.local', 'Actor Live', TRUE), ($2, 'rec1_u', 'r1@n.local', 'Rec 1', TRUE), ($3, 'rec2_u', 'r2@n.local', 'Rec 2', TRUE)`, uActor, uRec1, uRec2); err != nil {
		t.Fatalf("seed users: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO posts (id, user_id, title, content, description, image, categories, slug) VALUES ($1, $2, 'Notif Post', 'C', 'D', 'I', ARRAY['Go'], 'notif-post')`, postID, uRec1); err != nil {
		t.Fatalf("seed post: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO comments (id, post_id, post_slug, user_id, author_username, content) VALUES ($1, $2, 'notif-post', $3, 'actor_u', 'Hi @rec1_u @rec2_u')`, cmtID, postID, uActor); err != nil {
		t.Fatalf("seed comment: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	batch := []NotificationDoc{
		{ID: base.GenerateUUID(), RecipientUserID: uRec1, ActorUserID: uActor, ActorUsername: "stale", ActorFullName: "Stale", Kind: "mention", PostID: postID, PostSlug: "notif-post", PostTitle: "Notif Post", CommentID: cmtID, Preview: "Hi 1", CreatedAt: now.Add(-time.Second)},
		{ID: base.GenerateUUID(), RecipientUserID: uRec1, ActorUserID: uActor, ActorUsername: "stale", ActorFullName: "Stale", Kind: "post_comment", PostID: postID, PostSlug: "notif-post", PostTitle: "Notif Post", CommentID: cmtID, Preview: "Hi 2", CreatedAt: now},
		{ID: base.GenerateUUID(), RecipientUserID: uRec2, ActorUserID: uActor, ActorUsername: "stale", ActorFullName: "Stale", Kind: "mention", PostID: postID, PostSlug: "notif-post", PostTitle: "Notif Post", CommentID: cmtID, Preview: "Hi 3", CreatedAt: now},
	}
	if appErr := InsertBatch(ctx, pool, batch); appErr != nil {
		t.Fatalf("InsertBatch: %v", appErr)
	}

	counts, appErr := CountUnreadForUsers(ctx, pool, []uuid.UUID{uRec1, uRec2})
	if appErr != nil || counts[uRec1] != 2 || counts[uRec2] != 1 {
		t.Fatalf("CountUnreadForUsers = (%v, %v), want r1=2 r2=1", counts, appErr)
	}

	listed, appErr := ListForRecipient(ctx, pool, uRec1, 1)
	if appErr != nil || len(listed) != 1 || listed[0].Preview != "Hi 2" || listed[0].ActorFullName != "Actor Live" {
		t.Fatalf("ListForRecipient(limit=1) = (%+v, %v)", listed, appErr)
	}
}
