package cvhandler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/cv"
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
			AccessTokenSecret: "cv-handler-test-secret",
			SessionSecret:     "cv-handler-test-session",
			CorsOrigin:        "http://localhost:3000",
			AppURL:            "http://localhost:3000",
			ImagesDir:         t.TempDir(),
		},
		DB:                 pool,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       middleware.DeriveCookieKey("cv-handler-test-session"),
		StartTime:          time.Now(),
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
}

func TestPublicCVIndexResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	writePublicCVIndexResponse(rec, []cv.PublicCVIndexEntry{
		{Username: "alex.rivera", UpdatedAt: "2025-12-02T16:59:26.000Z"},
	})
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
		rec.Header().Get("Cache-Control") != "public, max-age=60" || rec.Header().Get("ETag") == "" {
		t.Fatalf("resp = %d %v", rec.Code, rec.Header())
	}
	var parsed map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != `{"cvs":[{"username":"alex.rivera","updatedAt":"2025-12-02T16:59:26.000Z"}]}` {
		t.Fatalf("body = %s", rec.Body.String())
	}

	empty := httptest.NewRecorder()
	writePublicCVIndexResponse(empty, nil)
	if empty.Code != 200 || empty.Header().Get("Cache-Control") != "public, max-age=60" || empty.Body.String() != `{"cvs":[]}` {
		t.Fatalf("empty = %d %s", empty.Code, empty.Body.String())
	}
}

func TestCVRoutesCoexistAndProtectOwnerAndReservedSlugs(t *testing.T) {
	st := lazyTestState(t)
	mux := http.NewServeMux()
	RegisterRoutes(mux, st)
	app := middleware.NewExpressApp(middleware.WrapServeMux(mux), "http://localhost:3000")

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(method, "/api/cv", nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s /api/cv expected 404 (via WrapServeMux), got %d", method, rec.Code)
		}
	}

	for _, method := range []string{http.MethodGet, http.MethodPut} {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(method, "/api/me/cv", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s /api/me/cv expected 401, got %d", method, rec.Code)
		}
	}

	for _, reserved := range []string{
		"manifest.webmanifest", "manifest.json", "icon.png", "apple-icon.png",
		"OPENGRAPH-IMAGE", "twitter-image", "messenger", "runtime-env.js",
		"brand", "ICONS", "me",
	} {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/cv/"+reserved, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET /api/cv/%s expected 404, got %d", reserved, rec.Code)
		}
	}
}

func TestShouldIncludePosts(t *testing.T) {
	if !shouldIncludePosts("", false) || !shouldIncludePosts("", true) || !shouldIncludePosts("true", true) || !shouldIncludePosts("1", true) {
		t.Fatal("expected true")
	}
	for _, f := range []string{"false", "FALSE", " false ", "0"} {
		if shouldIncludePosts(f, true) {
			t.Errorf("expected false for %q", f)
		}
	}
}
