package blogsme

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/blog"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

func strPtr(s string) *string        { return &s }
func uuidPtr(u uuid.UUID) *uuid.UUID { return &u }

func mustParseJSON(t *testing.T, raw string) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("failed to decode JSON %q: %v", raw, err)
	}
	return v
}

func testExpressApp(t *testing.T, secret string) *middleware.ExpressApp {
	t.Helper()
	databaseURL := "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test"
	pool, err := db.CreateLazyPool(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("CreateLazyPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       databaseURL,
		AccessTokenSecret: secret,
		SessionSecret:     "test-session-secret",
		IsProduction:      false,
		CorsOrigin:        "http://localhost:3000",
		BackendURL:        nil,
		AppURL:            "http://localhost:3000",
		ImagesDir:         "src/images",
		Rauthy:            nil,
		LiveKit:           nil,
		S3:                nil,
	}
	st := &state.AppState{
		CookieSigner:       state.DeriveCookieKey(cfg.SessionSecret),
		Config:             cfg,
		DB:                 pool,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		StartTime:          time.Now(),
		ImagesDir:          "src/images",
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		S3:                 nil,
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
	mux := http.NewServeMux()
	RegisterRoutes(mux, st)
	mux.HandleFunc("/", middleware.ExpressNotFoundHandler)
	return middleware.NewExpressApp(middleware.WrapServeMux(mux), "http://localhost:3000")
}

func TestRegisterRoutesNoPanic(t *testing.T) {
	mux := http.NewServeMux()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("RegisterRoutes panicked: %v", r)
		}
	}()
	RegisterRoutes(mux, &state.AppState{})

	expected := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodGet, "/api/blogs", "GET /api/blogs"},
		{http.MethodPost, "/api/blogs", "POST /api/blogs"},
		{http.MethodGet, "/api/blogs/550e8400-e29b-41d4-a716-446655440001", "GET /api/blogs/{id}"},
		{http.MethodPut, "/api/blogs/550e8400-e29b-41d4-a716-446655440001", "PUT /api/blogs/{id}"},
		{http.MethodDelete, "/api/blogs/550e8400-e29b-41d4-a716-446655440001", "DELETE /api/blogs/{id}"},
		{http.MethodPatch, "/api/blogs/550e8400-e29b-41d4-a716-446655440001/restore", "PATCH /api/blogs/{id}/restore"},
		{http.MethodDelete, "/api/blogs/550e8400-e29b-41d4-a716-446655440001/force", "DELETE /api/blogs/{id}/force"},
		{http.MethodGet, "/api/me/stored/blogs", "GET /api/me/stored/blogs"},
		{http.MethodGet, "/api/me/trash/blogs", "GET /api/me/trash/blogs"},
	}
	for _, tc := range expected {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		_, pattern := mux.Handler(req)
		if pattern != tc.want {
			t.Errorf("%s %s matched pattern %q, want %q", tc.method, tc.path, pattern, tc.want)
		}
	}
}

func TestExtractRequiredBlogFieldsEnforcesJSTruthinessAndCasting(t *testing.T) {
	okBody := mustParseJSON(t, `{"name":"New Rust Blog","description":"Migrating Express to Axum","level":"intermediate"}`)
	got, appErr := extractRequiredBlogFields(okBody)
	if appErr != nil {
		t.Fatalf("unexpected error: %v", appErr)
	}
	want := createBlogFields{
		name:        "New Rust Blog",
		description: "Migrating Express to Axum",
		level:       "intermediate",
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	// Numeric and whitespace-only values are JS-truthy; numeric casts to string.
	coerced := mustParseJSON(t, `{"name":" ","description":true,"level":1}`)
	got, appErr = extractRequiredBlogFields(coerced)
	if appErr != nil {
		t.Fatalf("unexpected error for coerced: %v", appErr)
	}
	wantCoerced := createBlogFields{name: " ", description: "true", level: "1"}
	if got != wantCoerced {
		t.Fatalf("coerced: got %+v, want %+v", got, wantCoerced)
	}

	// Array/object is JS-truthy but fails Mongoose string cast with 500.
	badCast := mustParseJSON(t, `{"name":[],"description":"Y","level":"1"}`)
	if _, appErr := extractRequiredBlogFields(badCast); appErr == nil || appErr.StatusCode() != http.StatusInternalServerError {
		t.Fatalf("expected 500 cast error for array name, got %v", appErr)
	}

	// Missing or JS-falsy values (empty string, null, false, 0) return 400.
	badPayloads := []string{
		`{}`,
		`{"name":"X"}`,
		`{"name":"","description":"Y","level":"1"}`,
		`{"name":"X","description":null,"level":"1"}`,
		`{"name":"X","description":"Y","level":false}`,
		`{"name":"X","description":"Y","level":0}`,
		`null`,
	}
	for _, raw := range badPayloads {
		_, appErr := extractRequiredBlogFields(mustParseJSON(t, raw))
		if appErr == nil {
			t.Errorf("expected 400 error for %s", raw)
			continue
		}
		if appErr.StatusCode() != http.StatusBadRequest {
			t.Errorf("for %s: got status %d, want 400", raw, appErr.StatusCode())
		}
	}
}

func TestOwnershipCheckComparesUserUUIDs(t *testing.T) {
	owner := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	other := uuid.MustParse("00000000-0000-0000-0000-000000000063")

	if isUnauthorizedOwner(&owner, owner) {
		t.Error("owner must be authorized")
	}
	if !isUnauthorizedOwner(&other, owner) {
		t.Error("other user must be unauthorized")
	}
	if isUnauthorizedOwner(nil, owner) {
		t.Error("nil blog user_id must not be unauthorized")
	}
}

func TestSanitizeBlogUpdateBodyWhitelistsFieldsAndBlocksInjection(t *testing.T) {
	targetUID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440042")
	payload := mustParseJSON(t, `{
		"name": "Updated Seeded Blog",
		"level": "intermediate",
		"user_id": "`+targetUID.String()+`",
		"blogId": "ignored-immutable",
		"image": null,
		"_id": "550e8400-e29b-41d4-a716-446655440099",
		"createdAt": "2020-01-01T00:00:00.000Z",
		"updatedAt": "2020-01-01T00:00:00.000Z",
		"deleted": true,
		"deletedAt": "2020-01-01T00:00:00.000Z",
		"__v": 99,
		"$unset": { "name": 1 },
		"unknownField": "ignored"
	}`)
	got, appErr := sanitizeBlogUpdateBody(payload)
	if appErr != nil {
		t.Fatalf("unexpected error: %v", appErr)
	}
	want := blog.BlogUpdatePatch{
		Name:   base.SomeString("Updated Seeded Blog"),
		Image:  base.NullString(),
		Level:  base.SomeString("intermediate"),
		UserID: base.SomeUUID(targetUID),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	got2, appErr := sanitizeBlogUpdateBody(mustParseJSON(t, `{"user_id":"","description":"","slug":123}`))
	if appErr != nil {
		t.Fatalf("unexpected error: %v", appErr)
	}
	want2 := blog.BlogUpdatePatch{
		Description: base.SomeString(""),
		Slug:        base.SomeString("123"),
		UserID:      base.NullUUID(),
	}
	if !reflect.DeepEqual(got2, want2) {
		t.Fatalf("got2 %+v, want2 %+v", got2, want2)
	}

	empty, appErr := sanitizeBlogUpdateBody(mustParseJSON(t, `{}`))
	if appErr != nil {
		t.Fatalf("unexpected error on empty: %v", appErr)
	}
	if !empty.IsEmpty() {
		t.Fatalf("expected empty patch, got %+v", empty)
	}

	if _, appErr := sanitizeBlogUpdateBody(mustParseJSON(t, `["not-an-object"]`)); appErr == nil || appErr.StatusCode() != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-object body, got %v", appErr)
	}

	// Invalid UUID for user_id returns 400 Bad Request
	for _, raw := range []string{`{"user_id":"not-a-uuid"}`, `{"user_id":42}`} {
		if _, appErr := sanitizeBlogUpdateBody(mustParseJSON(t, raw)); appErr == nil || appErr.StatusCode() != http.StatusBadRequest {
			t.Errorf("expected 400 for %s, got %v", raw, appErr)
		}
	}
}

func TestMeResponseEnvelopesPreserveExactKeyOrderAndRestoredDeletedDefault(t *testing.T) {
	dt := time.UnixMilli(1_764_694_766_000).UTC()
	b1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440001")
	b2 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440002")
	u1 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440101")
	u2 := uuid.MustParse("550e8400-e29b-41d4-a716-446655440199")

	restoredDoc := blog.BlogDoc{
		ID:          b2,
		UserID:      uuidPtr(u2),
		Name:        "Other User Blog",
		Description: nil,
		Image:       nil,
		Level:       nil,
		Slug:        "other-user-blog",
		Deleted:     false,
		DeletedAt:   nil,
		CreatedAt:   dt,
		UpdatedAt:   dt,
		Version:     0,
	}
	stored := storedBlogsResponse{
		DeletedCount: 1,
		Blogs:        renderBlogDocs([]blog.BlogDoc{restoredDoc}),
	}
	gotStored, err := apperr.MarshalJSONNoEscape(stored)
	if err != nil {
		t.Fatalf("marshal stored failed: %v", err)
	}
	wantStored := `{"deletedCount":1,"blogs":[{"_id":"550e8400-e29b-41d4-a716-446655440002","id":"550e8400-e29b-41d4-a716-446655440002","user_id":"550e8400-e29b-41d4-a716-446655440199","name":"Other User Blog","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"other-user-blog","blogId":"550e8400-e29b-41d4-a716-446655440002","__v":0}]}`
	if string(gotStored) != wantStored {
		t.Fatalf("stored:\ngot:  %s\nwant: %s", gotStored, wantStored)
	}

	trashedDoc := blog.BlogDoc{
		ID:          b1,
		UserID:      uuidPtr(u1),
		Name:        "Updated Seeded Blog",
		Description: strPtr("First seeded blog"),
		Image:       nil,
		Level:       strPtr("intermediate"),
		Slug:        "seeded-blog-one-first-seeded-blog",
		Deleted:     true,
		DeletedAt:   &dt,
		CreatedAt:   dt,
		UpdatedAt:   dt,
		Version:     0,
	}
	trash := trashBlogsResponse{
		Blogs: renderBlogDocs([]blog.BlogDoc{trashedDoc}),
	}
	gotTrash, err := apperr.MarshalJSONNoEscape(trash)
	if err != nil {
		t.Fatalf("marshal trash failed: %v", err)
	}
	wantTrash := `{"blogs":[{"_id":"550e8400-e29b-41d4-a716-446655440001","id":"550e8400-e29b-41d4-a716-446655440001","user_id":"550e8400-e29b-41d4-a716-446655440101","name":"Updated Seeded Blog","description":"First seeded blog","level":"intermediate","deleted":true,"deletedAt":"2025-12-02T16:59:26.000Z","createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"seeded-blog-one-first-seeded-blog","blogId":"550e8400-e29b-41d4-a716-446655440001","__v":0}]}`
	if string(gotTrash) != wantTrash {
		t.Fatalf("trash:\ngot:  %s\nwant: %s", gotTrash, wantTrash)
	}

	// Empty lists must serialize as [] (never null)
	emptyStored, err := apperr.MarshalJSONNoEscape(storedBlogsResponse{DeletedCount: 0, Blogs: renderBlogDocs(nil)})
	if err != nil {
		t.Fatalf("marshal empty stored failed: %v", err)
	}
	if string(emptyStored) != `{"deletedCount":0,"blogs":[]}` {
		t.Fatalf("empty stored: got %s", emptyStored)
	}
}

func TestAuthenticatedRoutesEnforceJWTValidationAndUUIDValidation(t *testing.T) {
	secret := "test-recording-secret-key"
	app := testExpressApp(t, secret)

	// POST /api/Blogs without Authorization -> 401
	{
		req := httptest.NewRequest(http.MethodPost, "/api/Blogs", strings.NewReader(`{"name":"X","description":"Y","level":"1"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("no-auth POST status: got %d, want 401", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Errorf("Content-Type: got %q", ct)
		}
		if rec.Header().Get("ETag") == "" {
			t.Error("expected ETag header")
		}
		if acao := rec.Header().Get("Access-Control-Allow-Origin"); acao != "http://localhost:3000" {
			t.Errorf("Access-Control-Allow-Origin: got %q", acao)
		}
		want := `{"status":401,"message":"User is not authorized or token is missing"}`
		if got := rec.Body.String(); got != want {
			t.Errorf("body: got %s, want %s", got, want)
		}
	}

	// All remaining 5 protected /api/Blogs/{id}* routes reject missing Authorization with 401.
	sampleUUID := "550e8400-e29b-41d4-a716-446655440001"
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/Blogs/" + sampleUUID},
		{http.MethodPut, "/api/Blogs/" + sampleUUID},
		{http.MethodDelete, "/api/Blogs/" + sampleUUID},
		{http.MethodPatch, "/api/Blogs/" + sampleUUID + "/restore"},
		{http.MethodDelete, "/api/Blogs/" + sampleUUID + "/force"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s: expected 401, got %d", tc.method, tc.path, rec.Code)
		}
	}

	token, appErr := middleware.SignJWT(middleware.JwtUser{
		Username: "testuser",
		Email:    "test@example.com",
		ID:       base.GenerateUUID(),
	}, secret)
	if appErr != nil || token == "" {
		t.Fatalf("SignJWT failed: %v", appErr)
	}
	authHeader := "Bearer " + token

	// POST /api/Blogs with auth + missing fields (or empty body) -> 400 exact JSON.
	for _, bodyPayload := range []string{`{"name":"X"}`, ""} {
		req := httptest.NewRequest(http.MethodPost, "/api/Blogs", strings.NewReader(bodyPayload))
		req.Header.Set("Authorization", authHeader)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %q: expected 400, got %d", bodyPayload, rec.Code)
		}
		if got, want := rec.Body.String(), `{"status":400,"message":"All fields are required!"}`; got != want {
			t.Errorf("body %q: got %s, want %s", bodyPayload, got, want)
		}
	}

	// Invalid UUID on all 5 /:id* routes returns 400 Bad Request.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/Blogs/not-a-valid-uuid"},
		{http.MethodPut, "/api/Blogs/not-a-valid-uuid"},
		{http.MethodDelete, "/api/Blogs/not-a-valid-uuid"},
		{http.MethodPatch, "/api/Blogs/not-a-valid-uuid/restore"},
		{http.MethodDelete, "/api/Blogs/not-a-valid-uuid/force"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", authHeader)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s: expected 400, got %d", tc.method, tc.path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "Invalid Blog UUID: not-a-valid-uuid") {
			t.Errorf("%s %s: unexpected body %s", tc.method, tc.path, rec.Body.String())
		}
	}
}
