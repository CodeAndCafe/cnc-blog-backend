package comments

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

func lazyTestState(t *testing.T) *state.AppState {
	t.Helper()
	pool, err := db.CreateLazyPool(context.Background(), "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &state.AppState{
		Config: &config.AppConfig{
			Port:              3001,
			HostName:          "127.0.0.1",
			AccessTokenSecret: "comments-test-secret",
			SessionSecret:     "s",
			CorsOrigin:        "http://localhost:3000",
			AppURL:            "http://localhost:3000",
			ImagesDir:         t.TempDir(),
		},
		DB:                 pool,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       middleware.DeriveCookieKey("s"),
		StartTime:          time.Now(),
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
}

func TestRoutesRegisterAndAuthAndUUIDValidation(t *testing.T) {
	st := lazyTestState(t)
	mux := http.NewServeMux()
	RegisterJSONRoutes(mux, st)
	RegisterSSERoutes(mux, st)

	for _, tc := range [][2]string{
		{http.MethodPost, "/api/posts/my-post/comments"},
		{http.MethodPut, "/api/comments/bad-id"},
		{http.MethodDelete, "/api/comments/bad-id"},
		{http.MethodPost, "/api/comments/bad-id/like"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc[0], tc[1], nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s expected 401, got %d", tc[0], tc[1], rec.Code)
		}
	}

	tok, _ := middleware.SignJWT(middleware.JwtUser{Username: "u", Email: "u@e.com", ID: base.GenerateUUID()}, st.Config.AccessTokenSecret)
	req := httptest.NewRequest(http.MethodDelete, "/api/comments/not-a-uuid", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid Comment UUID: not-a-uuid") {
		t.Fatalf("expected 400 invalid uuid, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestServeCommentSSEFiltersAndShutsDown(t *testing.T) {
	hub := realtime.NewRealtimeHub()
	postID := base.GenerateUUID()
	otherPostID := base.GenerateUUID()
	rec := httptest.NewRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		serveCommentSSE(rec, ctx, hub, postID, "hello-post", 50*time.Millisecond)
	}()

	time.Sleep(15 * time.Millisecond)
	hub.PublishComment(realtime.CommentStreamEvent{
		Kind:        "comment_liked",
		PostID:      otherPostID,
		PostSlug:    "other",
		CommentID:   base.GenerateUUID(),
		ActorUserID: base.GenerateUUID(),
	})
	hub.PublishComment(realtime.CommentStreamEvent{
		Kind:        "comment_liked",
		PostID:      postID,
		PostSlug:    "hello-post",
		CommentID:   base.GenerateUUID(),
		ActorUserID: base.GenerateUUID(),
	})
	time.Sleep(15 * time.Millisecond)
	hub.TriggerShutdown()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SSE did not terminate on shutdown")
	}

	if rec.Header().Get("Content-Type") != "text/event-stream" ||
		rec.Header().Get("Cache-Control") != "no-cache, no-transform" ||
		rec.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("headers = %v", rec.Header())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: connected\n") || !strings.Contains(body, "event: comment\n") || strings.Contains(body, `"other"`) {
		t.Fatalf("body = %q", body)
	}
}
