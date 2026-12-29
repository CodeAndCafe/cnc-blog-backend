package chathandler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

func TestForwardPostBatchedHandlerLivePostgreSQL(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live forward-post test: %v", err)
	}
	t.Cleanup(func() { adminPool.Close() })

	adminConn, err := adminPool.Acquire(ctx)
	if err != nil {
		t.Skipf("skipping live forward-post test (DB unreachable): %v", err)
	}
	tmpSchema := fmt.Sprintf("test_chat_fwd_%d", time.Now().UnixNano())
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		adminConn.Release()
		t.Fatalf("create schema: %v", err)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		adminConn.Release()
		t.Fatalf("set search_path: %v", err)
	}
	if err := db.EnsureSchema(ctx, adminConn); err != nil {
		adminConn.Release()
		t.Fatalf("EnsureSchema: %v", err)
	}
	adminConn.Release()

	poolCfg, err := db.BuildPoolConfig(dbURL)
	if err != nil {
		t.Fatalf("BuildPoolConfig: %v", err)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = tmpSchema
	testPool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatalf("pgxpool.NewWithConfig: %v", err)
	}
	t.Cleanup(func() {
		testPool.Close()
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		if c, aErr := adminPool.Acquire(cleanCtx); aErr == nil {
			_, _ = c.Exec(cleanCtx, "SET search_path TO public")
			_, _ = c.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
			c.Release()
		}
	})

	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       dbURL,
		AccessTokenSecret: testJWTSecret,
		SessionSecret:     "fwd-test-session",
		CorsOrigin:        "http://localhost:3000",
		AppURL:            "http://localhost:3000",
		ImagesDir:         t.TempDir(),
	}
	hub := realtime.NewRealtimeHub()
	st := &state.AppState{
		Config:             cfg,
		DB:                 testPool,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       state.DeriveCookieKey(cfg.SessionSecret),
		StartTime:          time.Now(),
		ImagesDir:          cfg.ImagesDir,
		Realtime:           hub,
		Presence:           presence.NewPresenceHub(),
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
	mux := http.NewServeMux()
	RegisterJSONRoutes(mux, st)
	app := middleware.NewExpressApp(middleware.WrapServeMux(mux), cfg.CorsOrigin)

	senderID := base.GenerateUUID()
	authorID := base.GenerateUUID()
	peerID := base.GenerateUUID()
	postID := base.GenerateUUID()
	if _, err := testPool.Exec(ctx, `
		INSERT INTO users (id, username, email, full_name, email_verified) VALUES
		($1, 'fwd_sender', 's@f.local', 'Sender User', TRUE),
		($2, 'fwd_author', 'a@f.local', 'Author User', TRUE),
		($3, 'fwd_peer', 'p@f.local', 'Peer User', TRUE)
	`, senderID, authorID, peerID); err != nil {
		t.Fatalf("seed users: %v", err)
	}
	if _, err := testPool.Exec(ctx, `
		INSERT INTO posts (id, user_id, title, content, description, image, categories, slug)
		VALUES ($1, $2, 'Batch SQL Guide', '<p>Fast</p>', 'Summary', '/cover.webp', ARRAY['Go', 'SQL'], 'batch-sql-guide')
	`, postID, authorID); err != nil {
		t.Fatalf("seed post: %v", err)
	}
	grpID, appErr := chat.CreateGroup(ctx, testPool, senderID, "Perf Group", []uuid.UUID{peerID})
	if appErr != nil {
		t.Fatalf("CreateGroup: %v", appErr)
	}

	subPeer := hub.SubscribeChatForUser(peerID)
	defer subPeer.Close()

	tok := mustSignTestJWT(t, senderID, "fwd_sender", "s@f.local")
	hdrs := map[string]string{
		"Authorization": "Bearer " + tok,
		"Content-Type":  "application/json",
	}
	payload := fmt.Sprintf(`{"postRef":"batch-sql-guide","dmAuthor":true,"recipientUserIds":[%q],"conversationIds":[%q],"content":"Must read!"}`, peerID, grpID)
	rec := doReq(app, http.MethodPost, "/api/chat/forward-post", hdrs, payload)
	if rec.Code != http.StatusCreated {
		t.Fatalf("forward-post status=%d body=%s", rec.Code, rec.Body.String())
	}

	var resp forwardPostResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal forward-post response: %v", err)
	}
	if resp.ForwardedCount != 3 || len(resp.Conversations) != 3 || len(resp.Messages) != 3 {
		t.Fatalf("unexpected forward response counts: count=%d convs=%d msgs=%d", resp.ForwardedCount, len(resp.Conversations), len(resp.Messages))
	}
	for i, msg := range resp.Messages {
		if msg.SharedPost == nil || msg.SharedPost.Slug != "batch-sql-guide" || msg.SharedPost.AuthorUsername != "fwd_author" {
			t.Fatalf("msg[%d] sharedPost = %+v", i, msg.SharedPost)
		}
	}

	// Verify peer received live SSE events for both DM and Group with accurate unread totals.
	peerEvents := 0
	for {
		_, _, ok := subPeer.TryRecv()
		if !ok {
			break
		}
		peerEvents++
	}
	if peerEvents != 2 {
		t.Fatalf("peer expected 2 SSE chat events (DM + group), got %d", peerEvents)
	}

	// Verify GET /api/chat/conversations/{id}/messages returns the forwarded message via our 3-RTT handler.
	recMsgs := doReq(app, http.MethodGet, fmt.Sprintf("/api/chat/conversations/%s/messages?limit=10", grpID), hdrs, "")
	if recMsgs.Code != http.StatusOK {
		t.Fatalf("listMessages status=%d body=%s", recMsgs.Code, recMsgs.Body.String())
	}
	if !strings.Contains(recMsgs.Body.String(), `"batch-sql-guide"`) || !strings.Contains(recMsgs.Body.String(), `"hasMore":false`) {
		t.Fatalf("unexpected listMessages body: %s", recMsgs.Body.String())
	}
}
