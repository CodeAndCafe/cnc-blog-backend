package router

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

func newTestAppState(t *testing.T) *state.AppState {
	t.Helper()
	imagesDir := t.TempDir()
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test",
		AccessTokenSecret: "router-test-jwt-secret",
		SessionSecret:     "router-test-session-secret",
		IsProduction:      false,
		CorsOrigin:        "http://localhost:3000, https://codeandcafe.com",
		AppURL:            "http://localhost:3000",
		ImagesDir:         imagesDir,
	}
	return &state.AppState{
		Config:             cfg,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       state.DeriveCookieKey(cfg.SessionSecret),
		StartTime:          time.Now().Add(-500 * time.Millisecond),
		ImagesDir:          imagesDir,
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
}

func TestBuildAppHandlerRegistersAllGroupsWithoutConflictAndSelectsCorrectGroup(t *testing.T) {
	st := newTestAppState(t)
	groups, _ := buildAppHandlerWithGroups(st)

	if len(groups) != 6 {
		t.Fatalf("expected 6 route groups, got %d", len(groups))
	}

	cases := []struct {
		method string
		path   string
		want   string
	}{
		// json_api_routes
		{http.MethodGet, "/health", "json_api_routes"},
		{http.MethodHead, "/health", "json_api_routes"},
		{http.MethodGet, "/health/ready", "json_api_routes"},
		{http.MethodHead, "/health/ready", "json_api_routes"},
		{http.MethodGet, "/api/mobile-app/release", "json_api_routes"},
		{http.MethodHead, "/api/mobile-app/release", "json_api_routes"},
		{http.MethodGet, "/api/about", "json_api_routes"},
		{http.MethodPost, "/api/about/extra", "json_api_routes"},
		{http.MethodPost, "/api/users", "json_api_routes"},
		{http.MethodPost, "/api/users/login", "json_api_routes"},
		{http.MethodPost, "/api/users/verify-email", "json_api_routes"},
		{http.MethodPost, "/api/auth/verify-email", "json_api_routes"},
		{http.MethodPost, "/api/users/resend-verification", "json_api_routes"},
		{http.MethodPost, "/api/auth/resend-verification", "json_api_routes"},
		{http.MethodPost, "/api/users/forgot-password", "json_api_routes"},
		{http.MethodPost, "/api/auth/forgot-password", "json_api_routes"},
		{http.MethodPost, "/api/users/reset-password", "json_api_routes"},
		{http.MethodPost, "/api/auth/reset-password", "json_api_routes"},
		{http.MethodGet, "/api/users/profile", "json_api_routes"},
		{http.MethodGet, "/auth/rauthy", "json_api_routes"},
		{http.MethodGet, "/auth/rauthy/callback", "json_api_routes"},
		{http.MethodGet, "/auth/sso-callback", "json_api_routes"},
		{http.MethodGet, "/auth/logout", "json_api_routes"},
		{http.MethodGet, "/api/blogs", "json_api_routes"},
		{http.MethodPost, "/api/blogs", "json_api_routes"},
		{http.MethodGet, "/api/blogs/11111111-1111-4111-8111-111111111111", "json_api_routes"},
		{http.MethodPut, "/api/blogs/11111111-1111-4111-8111-111111111111", "json_api_routes"},
		{http.MethodDelete, "/api/blogs/11111111-1111-4111-8111-111111111111", "json_api_routes"},
		{http.MethodPatch, "/api/blogs/11111111-1111-4111-8111-111111111111/restore", "json_api_routes"},
		{http.MethodDelete, "/api/blogs/11111111-1111-4111-8111-111111111111/force", "json_api_routes"},
		{http.MethodGet, "/api/me/stored/blogs", "json_api_routes"},
		{http.MethodGet, "/api/me/trash/blogs", "json_api_routes"},
		{http.MethodGet, "/api/posts/my-slug/comments", "json_api_routes"},
		{http.MethodPost, "/api/posts/my-slug/comments", "json_api_routes"},
		{http.MethodPut, "/api/comments/11111111-1111-4111-8111-111111111111", "json_api_routes"},
		{http.MethodDelete, "/api/comments/11111111-1111-4111-8111-111111111111", "json_api_routes"},
		{http.MethodPost, "/api/comments/11111111-1111-4111-8111-111111111111/like", "json_api_routes"},
		{http.MethodGet, "/api/notifications", "json_api_routes"},
		{http.MethodPost, "/api/notifications/read-all", "json_api_routes"},
		{http.MethodPatch, "/api/notifications/11111111-1111-4111-8111-111111111111/read", "json_api_routes"},
		{http.MethodGet, "/api/chat/stickers", "json_api_routes"},
		{http.MethodGet, "/api/chat/users", "json_api_routes"},
		{http.MethodGet, "/api/chat/presence", "json_api_routes"},
		{http.MethodPost, "/api/chat/presence/heartbeat", "json_api_routes"},
		{http.MethodGet, "/api/chat/conversations", "json_api_routes"},
		{http.MethodPost, "/api/chat/direct", "json_api_routes"},
		{http.MethodPost, "/api/chat/groups", "json_api_routes"},
		{http.MethodPost, "/api/chat/conversations/11111111-1111-4111-8111-111111111111/members", "json_api_routes"},
		{http.MethodPatch, "/api/chat/conversations/11111111-1111-4111-8111-111111111111/members/22222222-2222-4222-8222-222222222222/nickname", "json_api_routes"},
		{http.MethodGet, "/api/chat/conversations/11111111-1111-4111-8111-111111111111/messages", "json_api_routes"},
		{http.MethodPost, "/api/chat/conversations/11111111-1111-4111-8111-111111111111/messages", "json_api_routes"},
		{http.MethodPost, "/api/chat/conversations/11111111-1111-4111-8111-111111111111/read", "json_api_routes"},
		{http.MethodPost, "/api/chat/messages/11111111-1111-4111-8111-111111111111/reactions", "json_api_routes"},
		{http.MethodPost, "/api/chat/forward-post", "json_api_routes"},
		{http.MethodGet, "/api/chat/calls/config", "json_api_routes"},
		{http.MethodGet, "/api/chat/calls/active", "json_api_routes"},
		{http.MethodGet, "/api/chat/conversations/11111111-1111-4111-8111-111111111111/call/active", "json_api_routes"},
		{http.MethodPost, "/api/chat/conversations/11111111-1111-4111-8111-111111111111/call/start", "json_api_routes"},
		{http.MethodPost, "/api/chat/calls/11111111-1111-4111-8111-111111111111/join", "json_api_routes"},
		{http.MethodPost, "/api/chat/calls/11111111-1111-4111-8111-111111111111/decline", "json_api_routes"},
		{http.MethodPost, "/api/chat/calls/11111111-1111-4111-8111-111111111111/leave", "json_api_routes"},
		{http.MethodPost, "/api/chat/calls/11111111-1111-4111-8111-111111111111/end", "json_api_routes"},
		{http.MethodPost, "/api/minigames/guest-session", "json_api_routes"},
		{http.MethodGet, "/api/minigames/guest-session", "json_api_routes"},
		{http.MethodPatch, "/api/minigames/guest-session", "json_api_routes"},
		{http.MethodPost, "/api/minigames/guest-session/claim", "json_api_routes"},
		{http.MethodGet, "/api/minigames/monopoly/rooms", "json_api_routes"},
		{http.MethodPost, "/api/minigames/monopoly/rooms", "json_api_routes"},
		{http.MethodGet, "/api/minigames/monopoly/rooms/ABC123", "json_api_routes"},
		{http.MethodPost, "/api/minigames/monopoly/rooms/ABC123/join", "json_api_routes"},
		{http.MethodPost, "/api/minigames/monopoly/rooms/ABC123/start", "json_api_routes"},
		{http.MethodPost, "/api/minigames/monopoly/rooms/ABC123/action", "json_api_routes"},
		{http.MethodPost, "/api/minigames/monopoly/rooms/ABC123/step-ai", "json_api_routes"},
		{http.MethodPost, "/api/minigames/monopoly/rooms/ABC123/leave", "json_api_routes"},
		{http.MethodGet, "/api/minigames/monopoly/leaderboard", "json_api_routes"},
		{http.MethodGet, "/api/minigames/monopoly/history", "json_api_routes"},
		{http.MethodGet, "/api/minigames/gunny/rooms", "json_api_routes"},
		{http.MethodPost, "/api/minigames/gunny/rooms", "json_api_routes"},
		{http.MethodGet, "/api/minigames/gunny/rooms/ABC123", "json_api_routes"},
		{http.MethodPost, "/api/minigames/gunny/rooms/ABC123/join", "json_api_routes"},
		{http.MethodPost, "/api/minigames/gunny/rooms/ABC123/loadout", "json_api_routes"},
		{http.MethodPost, "/api/minigames/gunny/rooms/ABC123/start", "json_api_routes"},
		{http.MethodPost, "/api/minigames/gunny/rooms/ABC123/action", "json_api_routes"},
		{http.MethodPost, "/api/minigames/gunny/rooms/ABC123/step-ai", "json_api_routes"},
		{http.MethodPost, "/api/minigames/gunny/rooms/ABC123/leave", "json_api_routes"},
		{http.MethodGet, "/api/minigames/gunny/leaderboard", "json_api_routes"},
		{http.MethodGet, "/api/minigames/gunny/history", "json_api_routes"},

		// sse_routes
		{http.MethodGet, "/api/posts/my-slug/comments/stream", "sse_routes"},
		{http.MethodGet, "/api/notifications/stream", "sse_routes"},
		{http.MethodGet, "/api/chat/stream", "sse_routes"},
		{http.MethodGet, "/api/chat/events", "sse_routes"},
		{http.MethodGet, "/api/minigames/monopoly/rooms/ABC123/stream", "sse_routes"},
		{http.MethodGet, "/api/minigames/gunny/rooms/ABC123/stream", "sse_routes"},

		// download_routes
		{http.MethodGet, "/api/chat/attachments/11111111-1111-4111-8111-111111111111/download", "download_routes"},
		{http.MethodGet, "/api/media/image", "download_routes"},
		{http.MethodHead, "/api/media/image", "download_routes"},

		// rich_content_routes
		{http.MethodGet, "/api/me/cv", "rich_content_routes"},
		{http.MethodPut, "/api/me/cv", "rich_content_routes"},
		{http.MethodGet, "/api/cv", "rich_content_routes"},
		{http.MethodGet, "/api/cv/alice", "rich_content_routes"},
		{http.MethodGet, "/api/interviews", "rich_content_routes"},
		{http.MethodPost, "/api/interviews", "rich_content_routes"},
		{http.MethodGet, "/api/interviews/11111111-1111-4111-8111-111111111111", "rich_content_routes"},
		{http.MethodPut, "/api/interviews/11111111-1111-4111-8111-111111111111", "rich_content_routes"},
		{http.MethodDelete, "/api/interviews/11111111-1111-4111-8111-111111111111", "rich_content_routes"},
		{http.MethodPost, "/api/interviews/11111111-1111-4111-8111-111111111111/helpful", "rich_content_routes"},
		{http.MethodGet, "/api/posts", "rich_content_routes"},
		{http.MethodPost, "/api/posts", "rich_content_routes"},
		{http.MethodGet, "/api/posts/my-slug", "rich_content_routes"},
		{http.MethodPut, "/api/posts/my-slug", "rich_content_routes"},
		{http.MethodPatch, "/api/posts/my-slug", "rich_content_routes"},
		{http.MethodDelete, "/api/posts/my-slug", "rich_content_routes"},
		{http.MethodGet, "/api/me/posts", "rich_content_routes"},
		{http.MethodGet, "/api/categories/rust", "rich_content_routes"},

		// upload_routes
		{http.MethodPost, "/api/upload/images", "upload_routes"},
		{http.MethodPost, "/api/chat/conversations/11111111-1111-4111-8111-111111111111/attachments", "upload_routes"},
		{http.MethodPost, "/api/chat/conversations/11111111-1111-4111-8111-111111111111/avatar", "upload_routes"},
		{http.MethodDelete, "/api/chat/conversations/11111111-1111-4111-8111-111111111111/avatar", "upload_routes"},

		// webhook_routes
		{http.MethodPost, "/api/livekit/webhook", "webhook_routes"},

		// unmatched -> nil (404)
		{http.MethodDelete, "/api/posts", ""},
		{http.MethodGet, "/auth/authentik", ""},
		{http.MethodGet, "/api/does-not-exist", ""},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		g := matchGroup(groups, req)
		got := ""
		if g != nil {
			got = g.name
		}
		if got != tc.want {
			t.Errorf("%s %s matched group %q, want %q", tc.method, tc.path, got, tc.want)
		}
	}
}

func TestBuildExpressAppEndToEndRoutingMiddlewareAndStaticImages(t *testing.T) {
	st := newTestAppState(t)
	if err := os.WriteFile(filepath.Join(st.ImagesDir, "hello.txt"), []byte("hi-static"), 0o644); err != nil {
		t.Fatal(err)
	}
	app := BuildExpressApp(st)

	// 1. GET /HeAlTh -> 200 JSON with CORS headers.
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/HeAlTh", nil))
	if rec.Code != http.StatusOK ||
		!strings.HasPrefix(rec.Body.String(), `{"status":"ok","uptime":`) ||
		rec.Header().Get("Access-Control-Allow-Origin") != "http://localhost:3000" {
		t.Fatalf("GET /HeAlTh = %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}

	// 2. Public /api/chat/stickers -> 200 with CompressionMiddleware Vary: accept-encoding, Origin.
	recStickers := httptest.NewRecorder()
	app.ServeHTTP(recStickers, httptest.NewRequest(http.MethodGet, "/api/Chat/Stickers", nil))
	if recStickers.Code != http.StatusOK || !strings.Contains(recStickers.Body.String(), `"packs"`) ||
		recStickers.Header().Get("Vary") != "accept-encoding, Origin" {
		t.Fatalf("GET /api/Chat/Stickers = %d vary=%q", recStickers.Code, recStickers.Header().Get("Vary"))
	}

	// 3. Static /images hit + percent-encoded traversal -> Express 404 HTML (never 301).
	recStatic := httptest.NewRecorder()
	app.ServeHTTP(recStatic, httptest.NewRequest(http.MethodGet, "/IMAGES/hello.txt", nil))
	if recStatic.Code != http.StatusOK || recStatic.Body.String() != "hi-static" {
		t.Fatalf("GET /IMAGES/hello.txt = %d %q", recStatic.Code, recStatic.Body.String())
	}
	recTrav := httptest.NewRecorder()
	app.ServeHTTP(recTrav, httptest.NewRequest(http.MethodGet, "/images/%2e%2e/Cargo.toml", nil))
	if recTrav.Code != http.StatusNotFound || !strings.Contains(recTrav.Body.String(), "Cannot GET /images/%2e%2e/Cargo.toml") {
		t.Fatalf("traversal = %d %q", recTrav.Code, recTrav.Body.String())
	}

	// 4. Double trailing slash & wrong method -> Express 404 HTML (never 301/405).
	recDbl := httptest.NewRecorder()
	app.ServeHTTP(recDbl, httptest.NewRequest(http.MethodGet, "/api/Posts//", nil))
	if recDbl.Code != http.StatusNotFound || !strings.Contains(recDbl.Body.String(), "Cannot GET /api/Posts//") {
		t.Fatalf("double slash = %d %q", recDbl.Code, recDbl.Body.String())
	}
	recMethod := httptest.NewRecorder()
	app.ServeHTTP(recMethod, httptest.NewRequest(http.MethodDelete, "/health", nil))
	if recMethod.Code != http.StatusNotFound || !strings.Contains(recMethod.Body.String(), "Cannot DELETE /health") ||
		recMethod.Header().Get("Allow") != "GET,HEAD" {
		t.Fatalf("wrong method DELETE /health = %d allow=%q %q", recMethod.Code, recMethod.Header().Get("Allow"), recMethod.Body.String())
	}
	recPostHealth := httptest.NewRecorder()
	app.ServeHTTP(recPostHealth, httptest.NewRequest(http.MethodPost, "/health", nil))
	if recPostHealth.Code != http.StatusNotFound ||
		recPostHealth.Header().Get("Allow") != "GET,HEAD" ||
		recPostHealth.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
		!strings.Contains(recPostHealth.Body.String(), "Cannot POST /health") {
		t.Fatalf("POST /health = %d allow=%q ct=%q %q", recPostHealth.Code, recPostHealth.Header().Get("Allow"), recPostHealth.Header().Get("Content-Type"), recPostHealth.Body.String())
	}
	recUnknown := httptest.NewRecorder()
	app.ServeHTTP(recUnknown, httptest.NewRequest(http.MethodGet, "/api/does-not-exist", nil))
	if recUnknown.Code != http.StatusNotFound || recUnknown.Header().Get("Allow") != "" {
		t.Fatalf("unknown route should not set Allow: %d allow=%q", recUnknown.Code, recUnknown.Header().Get("Allow"))
	}

	// 5. Webhook 256 KiB limit enforced (413) while upload_routes has no outer JSON body limit.
	oversizedWebhook := httptest.NewRequest(http.MethodPost, "/api/livekit/webhook", bytes.NewReader(bytes.Repeat([]byte("a"), int(middleware.LiveKitWebhookBodyLimitBytes)+16)))
	recHook := httptest.NewRecorder()
	app.ServeHTTP(recHook, oversizedWebhook)
	if recHook.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized webhook = %d, want 413", recHook.Code)
	}

	// 6. Unsupported Content-Encoding on JSON group -> 415 with empty body & Accept-Encoding header.
	badEnc := httptest.NewRequest(http.MethodPost, "/api/users/login", strings.NewReader("payload"))
	badEnc.Header.Set("Content-Encoding", "zstd")
	recEnc := httptest.NewRecorder()
	app.ServeHTTP(recEnc, badEnc)
	if recEnc.Code != http.StatusUnsupportedMediaType || recEnc.Body.Len() != 0 ||
		recEnc.Header().Get("Accept-Encoding") != "gzip,deflate,br" {
		t.Fatalf("unsupported encoding = %d len=%d ae=%q", recEnc.Code, recEnc.Body.Len(), recEnc.Header().Get("Accept-Encoding"))
	}

	// 7. OPTIONS preflight -> 204 with second allowed origin.
	pre := httptest.NewRequest(http.MethodOptions, "/api/Posts", nil)
	pre.Header.Set("Origin", "https://codeandcafe.com")
	pre.Header.Set("X-Forwarded-Proto", "https")
	recPre := httptest.NewRecorder()
	app.ServeHTTP(recPre, pre)
	if recPre.Code != http.StatusNoContent ||
		recPre.Header().Get("Access-Control-Allow-Origin") != "https://codeandcafe.com" ||
		recPre.Header().Get("X-Content-Type-Options") != "nosniff" ||
		recPre.Header().Get("Strict-Transport-Security") != middleware.StrictTransportSecurityValue {
		t.Fatalf("preflight = %d %v", recPre.Code, recPre.Header())
	}

	// 8. /api/media/image wired on download_routes rejects SSRF hosts and emits security headers.
	ssrfReq := httptest.NewRequest(http.MethodGet, "/api/media/image?url=https%3A%2F%2Fevil.example%2Fsecret.png&w=96", nil)
	ssrfReq.Header.Set("X-Forwarded-Proto", "https")
	recSSRF := httptest.NewRecorder()
	app.ServeHTTP(recSSRF, ssrfReq)
	if recSSRF.Code != http.StatusForbidden ||
		recSSRF.Header().Get("X-Content-Type-Options") != "nosniff" ||
		recSSRF.Header().Get("Strict-Transport-Security") != middleware.StrictTransportSecurityValue {
		t.Fatalf("SSRF media proxy = %d %v %q", recSSRF.Code, recSSRF.Header(), recSSRF.Body.String())
	}
}

func BenchmarkRouterStickersAnd404(b *testing.B) {
	imagesDir := b.TempDir()
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_bench",
		AccessTokenSecret: "router-bench-secret",
		SessionSecret:     "router-bench-session",
		CorsOrigin:        "http://localhost:3000",
		AppURL:            "http://localhost:3000",
		ImagesDir:         imagesDir,
	}
	st := &state.AppState{
		Config:             cfg,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       state.DeriveCookieKey(cfg.SessionSecret),
		StartTime:          time.Now(),
		ImagesDir:          imagesDir,
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
	app := BuildExpressApp(st)

	origLogger := slog.Default()
	b.Cleanup(func() { slog.SetDefault(origLogger) })

	b.Run("StickersSilentLog", func(b *testing.B) {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})))
		req := httptest.NewRequest(http.MethodGet, "/api/chat/stickers", nil)
		req.Header.Set("Accept-Encoding", "br")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("status=%d", rec.Code)
			}
		}
	})

	b.Run("StickersMorganInfo", func(b *testing.B) {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo})))
		req := httptest.NewRequest(http.MethodGet, "/api/chat/stickers", nil)
		req.Header.Set("Accept-Encoding", "br")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("status=%d", rec.Code)
			}
		}
	})

	b.Run("NotFound404", func(b *testing.B) {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})))
		req := httptest.NewRequest(http.MethodGet, "/api/does-not-exist", nil)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				b.Fatalf("status=%d", rec.Code)
			}
		}
	})
}
