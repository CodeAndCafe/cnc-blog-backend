package cvhandler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/cv"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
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

func TestPublicCVExcludesUnverifiedAccounts(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live PostgreSQL cvhandler test: %v", err)
	}
	conn, err := adminPool.Acquire(ctx)
	if err != nil {
		adminPool.Close()
		t.Skipf("skipping live PostgreSQL cvhandler test (DB unreachable): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_cv_verified_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		conn.Release()
		adminPool.Close()
		t.Fatalf("create temp schema: %v", err)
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

	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	pool, err := db.CreateLazyPool(ctx, dbURL+sep+"search_path="+tmpSchema)
	if err != nil {
		adminPool.Close()
		t.Fatalf("scoped pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = adminPool.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
		adminPool.Close()
	})

	now := time.Now().UTC()
	verifiedAt := now
	unverifiedUser := user.UserDoc{
		ID:            base.GenerateUUID(),
		Username:      "hidden_unverified",
		Email:         "hidden@example.com",
		FullName:      "Hidden Unverified",
		EmailVerified: false,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	verifiedUser := user.UserDoc{
		ID:              base.GenerateUUID(),
		Username:        "public_verified",
		Email:           "public@example.com",
		FullName:        "Public Verified",
		EmailVerified:   true,
		EmailVerifiedAt: &verifiedAt,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if appErr := unverifiedUser.Insert(ctx, pool); appErr != nil {
		t.Fatalf("insert unverifiedUser: %v", appErr)
	}
	if appErr := verifiedUser.Insert(ctx, pool); appErr != nil {
		t.Fatalf("insert verifiedUser: %v", appErr)
	}

	st := &state.AppState{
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
		PostCache:          postcache.New(),
	}

	mux := http.NewServeMux()
	RegisterRoutes(mux, st)

	// Unverified user CV must return 404.
	recHidden := httptest.NewRecorder()
	mux.ServeHTTP(recHidden, httptest.NewRequest(http.MethodGet, "/api/cv/hidden_unverified", nil))
	if recHidden.Code != http.StatusNotFound {
		t.Fatalf("GET /api/cv/hidden_unverified = %d, want 404 (body=%s)", recHidden.Code, recHidden.Body.String())
	}

	// Verified user CV must return 200 and populate L1 precompressed cache.
	recPublic := httptest.NewRecorder()
	mux.ServeHTTP(recPublic, httptest.NewRequest(http.MethodGet, "/api/cv/public_verified", nil))
	if recPublic.Code != http.StatusOK {
		t.Fatalf("GET /api/cv/public_verified = %d, want 200 (body=%s)", recPublic.Code, recPublic.Body.String())
	}
	if _, ok := st.PostCache.GetCVDetail("public_verified", true); !ok {
		t.Fatal("expected GET /api/cv/public_verified to populate L1 CV detail cache")
	}

	// Public CV index must include only verified users and populate L1 index cache.
	recIndex := httptest.NewRecorder()
	mux.ServeHTTP(recIndex, httptest.NewRequest(http.MethodGet, "/api/cv", nil))
	if recIndex.Code != http.StatusOK {
		t.Fatalf("GET /api/cv = %d, want 200 (body=%s)", recIndex.Code, recIndex.Body.String())
	}
	if _, ok := st.PostCache.GetCVIndex(); !ok {
		t.Fatal("expected GET /api/cv to populate L1 CV index cache")
	}
	if strings.Contains(recIndex.Body.String(), "hidden_unverified") {
		t.Fatalf("GET /api/cv leaked unverified user: %s", recIndex.Body.String())
	}
	if !strings.Contains(recIndex.Body.String(), "public_verified") {
		t.Fatalf("GET /api/cv missing verified user: %s", recIndex.Body.String())
	}

	// Updating CV to private immediately evicts public L1 CV detail and index caches.
	ownerTok, _ := middleware.SignJWT(middleware.JwtUser{
		ID:       verifiedUser.ID,
		Username: verifiedUser.Username,
		Email:    verifiedUser.Email,
	}, st.Config.AccessTokenSecret)
	putReq := httptest.NewRequest(http.MethodPut, "/api/me/cv", strings.NewReader(`{"isPublished":false,"fullName":"Public Verified","headline":"Private Now"}`))
	putReq.Header.Set("Content-Type", "application/json")
	putReq.Header.Set("Authorization", "Bearer "+ownerTok)
	recPut := httptest.NewRecorder()
	mux.ServeHTTP(recPut, putReq)
	if recPut.Code != http.StatusOK {
		t.Fatalf("PUT /api/me/cv = %d (%s)", recPut.Code, recPut.Body.String())
	}
	if _, ok := st.PostCache.GetCVDetail("public_verified", true); ok {
		t.Fatal("expected unpublishing CV to evict L1 CV detail cache")
	}
	if _, ok := st.PostCache.GetCVIndex(); ok {
		t.Fatal("expected PUT /api/me/cv to evict L1 CV index cache")
	}
	recAfterPrivate := httptest.NewRecorder()
	mux.ServeHTTP(recAfterPrivate, httptest.NewRequest(http.MethodGet, "/api/cv/public_verified", nil))
	if recAfterPrivate.Code != http.StatusNotFound {
		t.Fatalf("GET /api/cv/public_verified after unpublish = %d, want 404", recAfterPrivate.Code)
	}
}
