package interviews

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/interview"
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
			AccessTokenSecret: "interviews-test-secret",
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

func TestRoutesRequireAuthAndRegisterCleanly(t *testing.T) {
	st := lazyTestState(t)
	mux := http.NewServeMux()
	RegisterRoutes(mux, st)

	for _, tc := range [][2]string{
		{http.MethodGet, "/api/interviews"},
		{http.MethodPost, "/api/interviews"},
		{http.MethodGet, "/api/interviews/abc"},
		{http.MethodPut, "/api/interviews/abc"},
		{http.MethodDelete, "/api/interviews/abc"},
		{http.MethodPost, "/api/interviews/abc/helpful"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc[0], tc[1], nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s expected 401, got %d", tc[0], tc[1], rec.Code)
		}
	}

	// Authenticated POST with empty body -> 400 mandatory fields (before DB lookup).
	tok, _ := middleware.SignJWT(middleware.JwtUser{Username: "u", Email: "u@e.com", ID: base.GenerateUUID()}, st.Config.AccessTokenSecret)
	req := httptest.NewRequest(http.MethodPost, "/api/interviews", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty body, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestComputeStats(t *testing.T) {
	empty := computeStats(nil)
	if empty.Total != 0 || empty.CompaniesCount != 0 || empty.OfferRate != 0 {
		t.Fatalf("empty stats = %+v", empty)
	}
	docs := []interview.InterviewDoc{
		{Company: "CNC", Outcome: "Offer"},
		{Company: "cnc", Outcome: "Passed"},
		{Company: "Acme", Outcome: "Rejected"},
	}
	stats := computeStats(docs)
	if stats.Total != 3 || stats.CompaniesCount != 2 || stats.OfferRate != 66 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestParseInterviewPagination(t *testing.T) {
	reqDefault := httptest.NewRequest(http.MethodGet, "/api/interviews", nil)
	if lim, off := parseInterviewPagination(reqDefault.URL.Query()); lim != defaultInterviewsLimit || off != 0 {
		t.Fatalf("default = (%d, %d)", lim, off)
	}
	reqPage := httptest.NewRequest(http.MethodGet, "/api/interviews?page=3&pageSize=25", nil)
	if lim, off := parseInterviewPagination(reqPage.URL.Query()); lim != 25 || off != 50 {
		t.Fatalf("page=3&pageSize=25 = (%d, %d)", lim, off)
	}
	reqClamped := httptest.NewRequest(http.MethodGet, "/api/interviews?limit=9999&offset=-5", nil)
	if lim, off := parseInterviewPagination(reqClamped.URL.Query()); lim != maxInterviewsLimit || off != 0 {
		t.Fatalf("clamped = (%d, %d)", lim, off)
	}
}
