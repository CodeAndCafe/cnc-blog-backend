package postscategories

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/comment"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/slug"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

func mustJSON(t *testing.T, raw string) any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("mustJSON(%s): %v", raw, err)
	}
	return v
}

func toJSONString(t *testing.T, v any) string {
	t.Helper()
	b, err := apperr.MarshalJSONNoEscape(v)
	if err != nil {
		t.Fatalf("MarshalJSONNoEscape: %v", err)
	}
	return string(b)
}

func uuidPtr(id uuid.UUID) *uuid.UUID { return &id }

func uuidFromU128(hi, lo uint64) uuid.UUID {
	var u uuid.UUID
	for i := 7; i >= 0; i-- {
		u[i] = byte(hi)
		hi >>= 8
	}
	for i := 15; i >= 8; i-- {
		u[i] = byte(lo)
		lo >>= 8
	}
	return u
}

func sampleExistingPost(owner *uuid.UUID) post.PostDoc {
	dt := time.UnixMilli(1_764_694_766_000).UTC()
	return post.PostDoc{
		ID:            uuid.MustParse("550e8400-e29b-41d4-a716-446655440099"),
		UserID:        owner,
		Title:         "Original Post Title",
		Content:       "<p>Original body</p>",
		Description:   "Original summary",
		Image:         "https://api.codeandcafe.com/images/cover.png",
		Categories:    []string{"Rust", "Backend"},
		Slug:          "original-post-title",
		DefaultLocale: post.DefaultPostLocale,
		Translations:  post.PostTranslations{},
		Deleted:       false,
		DeletedAt:     nil,
		CreatedAt:     dt,
		UpdatedAt:     dt,
		Version:       0,
	}
}

func newTestState(secret string) *state.AppState {
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test",
		AccessTokenSecret: secret,
		SessionSecret:     "post-test-session",
		IsProduction:      false,
		CorsOrigin:        "http://localhost:3000",
		AppURL:            "http://localhost:3000",
		ImagesDir:         "src/images",
	}
	return &state.AppState{
		Config:       cfg,
		CookieSigner: state.DeriveCookieKey(cfg.SessionSecret),
		StartTime:    time.Now(),
		ImagesDir:    "src/images",
	}
}

func TestRegisterRoutesNoConflictAndDoubleSlash404(t *testing.T) {
	mux := http.NewServeMux()
	st := newTestState("reg-secret")
	RegisterRoutes(mux, st)
	// Ensure no conflict with sibling comment and /me routes.
	mux.HandleFunc("GET /api/posts/{slug}/comments", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /api/me/cv", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/", middleware.ExpressNotFoundHandler)

	app := middleware.NewExpressApp(middleware.WrapServeMux(mux), "http://localhost:3000")

	// Double trailing slash normalizes to /api/posts/ -> Express 404 HTML.
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/Posts//", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Cannot GET /api/Posts//") {
		t.Fatalf("GET /api/Posts// = %d %q", rec.Code, rec.Body.String())
	}

	// Unsupported method on /api/categories/{slug} -> Express 404 HTML (not 405).
	recDel := httptest.NewRecorder()
	app.ServeHTTP(recDel, httptest.NewRequest(http.MethodDelete, "/api/Categories/rust", nil))
	if recDel.Code != http.StatusNotFound || !strings.Contains(recDel.Body.String(), "Cannot DELETE /api/Categories/rust") {
		t.Fatalf("DELETE /api/Categories/rust = %d %q", recDel.Code, recDel.Body.String())
	}
}

func TestParsePaginationQueryHandlesSingleEmptyEncodedAndDuplicateKeys(t *testing.T) {
	pn, ps := parsePaginationQuery("")
	if pn != (jsQueryParam{kind: jsQueryMissing}) || ps != (jsQueryParam{kind: jsQueryMissing}) {
		t.Fatalf("empty = (%+v, %+v)", pn, ps)
	}
	pn, ps = parsePaginationQuery("pageNumber=1&pageSize=2")
	if pn != (jsQueryParam{kind: jsQuerySingle, value: "1"}) || ps != (jsQueryParam{kind: jsQuerySingle, value: "2"}) {
		t.Fatalf("1,2 = (%+v, %+v)", pn, ps)
	}
	pn, ps = parsePaginationQuery("pageNumber=&pageSize=2")
	if pn != (jsQueryParam{kind: jsQuerySingle, value: ""}) || ps != (jsQueryParam{kind: jsQuerySingle, value: "2"}) {
		t.Fatalf("empty,2 = (%+v, %+v)", pn, ps)
	}
	pn, ps = parsePaginationQuery("pageNumber=+&pageSize=2")
	if pn != (jsQueryParam{kind: jsQuerySingle, value: " "}) || ps != (jsQueryParam{kind: jsQuerySingle, value: "2"}) {
		t.Fatalf("plus,2 = (%+v, %+v)", pn, ps)
	}
	pn, ps = parsePaginationQuery("pageNumber=1&pageNumber=2&pageSize=2")
	if pn.kind != jsQueryMultiple || ps != (jsQueryParam{kind: jsQuerySingle, value: "2"}) {
		t.Fatalf("dup = (%+v, %+v)", pn, ps)
	}
	// Duplicate empty params still form a 2-element JS array (truthy, Number -> NaN).
	pn, ps = parsePaginationQuery("pageNumber=&pageNumber=&pageSize=2")
	if !pn.isTruthy() || !math.IsNaN(pn.toJSNumber()) || !ps.isTruthy() {
		t.Fatalf("dup empty = (%+v, %+v)", pn, ps)
	}
	// Invalid percent encoding preserved without dropping other keys.
	pn, ps = parsePaginationQuery("bad=%ZZ&pageNumber=3&pageSize=4")
	if pn.value != "3" || ps.value != "4" {
		t.Fatalf("invalid pct = (%+v, %+v)", pn, ps)
	}
}

func TestJSStringToNumberMatchesECMA262EdgeCases(t *testing.T) {
	exact := []struct {
		in   string
		want float64
	}{
		{"", 0.0},
		{"  \t\uFEFF\u00A0 ", 0.0},
		{"42", 42.0},
		{"-1.9", -1.9},
		{"1e3", 1000.0},
		{"1e999", math.Inf(1)},
		{"Infinity", math.Inf(1)},
		{"+Infinity", math.Inf(1)},
		{"-Infinity", math.Inf(-1)},
		{"0x10", 16.0},
		{"0Xff", 255.0},
		{"0b101", 5.0},
		{"0o10", 8.0},
	}
	for _, tc := range exact {
		if got := jsStringToNumber(tc.in); got != tc.want {
			t.Errorf("jsStringToNumber(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
	nans := []string{"inf", "infinity", "-inf", "NaN", "nan", "-0x10", "+0x10", "0x", "0b2", "0o8", "abc", "1_000"}
	for _, in := range nans {
		if got := jsStringToNumber(in); !math.IsNaN(got) {
			t.Errorf("jsStringToNumber(%q) = %v, want NaN", in, got)
		}
	}
}

func TestPaginationMatchesAllNodeEmpiricalParityCases(t *testing.T) {
	items := []string{"p0", "p1", "p2", "p3", "p4"}
	s := func(v string) jsQueryParam { return jsQueryParam{kind: jsQuerySingle, value: v} }
	missing := jsQueryParam{kind: jsQueryMissing}
	multi := jsQueryParam{kind: jsQueryMultiple}

	if _, ok := computePagination(len(items), missing, missing); ok {
		t.Fatal("expected unpaginated for missing params")
	}
	if _, ok := computePagination(len(items), s(""), s("2")); ok {
		t.Fatal("expected unpaginated for empty pageNumber")
	}

	check := func(length int, pn, ps jsQueryParam, wantSlice []string, wantTotalPage, wantCurrentPage string) {
		t.Helper()
		p, ok := computePagination(length, pn, ps)
		if !ok {
			t.Fatalf("expected paginated branch for (%+v, %+v)", pn, ps)
		}
		gotSlice := items[:length][p.start:p.end]
		if len(gotSlice) == 0 && len(wantSlice) == 0 {
			// ok
		} else if !reflect.DeepEqual(gotSlice, wantSlice) {
			t.Errorf("(%+v,%+v) slice = %v, want %v", pn, ps, gotSlice, wantSlice)
		}
		if p.totalPosts != length {
			t.Errorf("(%+v,%+v) totalPosts = %d, want %d", pn, ps, p.totalPosts, length)
		}
		if got := toJSONString(t, p.totalPage); got != wantTotalPage {
			t.Errorf("(%+v,%+v) totalPage = %s, want %s", pn, ps, got, wantTotalPage)
		}
		if got := toJSONString(t, p.currentPage); got != wantCurrentPage {
			t.Errorf("(%+v,%+v) currentPage = %s, want %s", pn, ps, got, wantCurrentPage)
		}
	}

	check(5, s("1"), s("2"), []string{"p0", "p1"}, "3", "1")
	check(5, s("4"), s("2"), nil, "3", "4")
	check(5, s("0"), s("2"), nil, "3", "0")
	check(5, s("-1"), s("2"), []string{"p1", "p2"}, "3", "-1")
	check(5, s("-2"), s("2"), []string{"p0"}, "3", "-2")
	check(5, s("1"), s("-2"), []string{"p0", "p1", "p2"}, "-2", "1")
	check(5, s("2"), s("-2"), nil, "-2", "2")
	check(5, s("1"), s("0"), nil, "null", "1")
	check(0, s("1"), s("0"), nil, "null", "1")
	check(5, s("abc"), s("2"), nil, "3", "null")
	check(5, s(" "), s("2"), nil, "3", "0")
	check(5, s("1.9"), s("2"), []string{"p1", "p2"}, "3", "1.9")
	check(5, s("0.5"), s("10"), items, "1", "0.5")
	check(5, s("1"), s("Infinity"), nil, "0", "1")
	check(5, multi, s("2"), nil, "3", "null")
}

func TestJSSliceBoundsTruncatesNegativeFractionsTowardZero(t *testing.T) {
	if a, b := jsSliceBounds(5, -1.9, 4.0); a != 0 || b != 0 {
		t.Fatalf("got (%d,%d), want (0,0)", a, b)
	}
	if a, b := jsSliceBounds(5, math.Inf(-1), math.Inf(1)); a != 0 || b != 5 {
		t.Fatalf("got (%d,%d), want (0,5)", a, b)
	}
	if a, b := jsSliceBounds(0, -10.0, 10.0); a != 0 || b != 0 {
		t.Fatalf("got (%d,%d), want (0,0)", a, b)
	}
}

func TestPaginatedAndUnpaginatedResponsesPreserveExactKeyOrder(t *testing.T) {
	paginated := paginatedPostsResponse{
		Posts:       []enrichedPostListJSON{},
		TotalPosts:  3,
		TotalPage:   base.JSF64ToJSON(1.0),
		CurrentPage: base.JSF64ToJSON(99.0),
	}
	if got := toJSONString(t, paginated); got != `{"posts":[],"totalPosts":3,"totalPage":1,"currentPage":99}` {
		t.Fatalf("paginated = %s", got)
	}
	unpaginated := postsListResponse{Posts: []enrichedPostListJSON{}}
	if got := toJSONString(t, unpaginated); got != `{"posts":[]}` {
		t.Fatalf("unpaginated = %s", got)
	}
}

func TestParseCreatePostInputEnforcesJSTruthinessAndCastsFields(t *testing.T) {
	if _, appErr := parseCreatePostInput(mustJSON(t, `{"title":"Missing Content"}`)); appErr == nil || appErr.StatusCode() != 400 {
		t.Fatalf("missing fields = %v", appErr)
	}
	for _, falsy := range []string{`""`, `null`, `false`, `0`, `0.0`} {
		raw := `{"title":` + falsy + `,"content":"c","description":"d","image":"i","categories":["Rust"]}`
		if _, appErr := parseCreatePostInput(mustJSON(t, raw)); appErr == nil || appErr.StatusCode() != 400 {
			t.Errorf("expected 400 for falsy title %s, got %v", falsy, appErr)
		}
	}
	// Empty array [] IS truthy in JS.
	emptyCats, appErr := parseCreatePostInput(mustJSON(t, `{"title":"T","content":"C","description":"D","image":"I","categories":[]}`))
	if appErr != nil {
		t.Fatalf("empty cats failed: %v", appErr)
	}
	wantEmpty := createPostInput{
		title:         "T",
		content:       "C",
		description:   "D",
		image:         "I",
		categories:    []string{},
		defaultLocale: "vi",
		translations: post.PostTranslations{
			"vi": {Title: "T", Description: "D", Content: "C"},
		},
	}
	if !reflect.DeepEqual(emptyCats, wantEmpty) {
		t.Fatalf("emptyCats = %+v, want %+v", emptyCats, wantEmpty)
	}
	// Full Vietnamese payload (case 026).
	viInput, appErr := parseCreatePostInput(mustJSON(t, `{
		"title": "Học Lập Trình Rust Cơ Bản",
		"content": "<p>Nội dung bài viết Rust</p>",
		"description": "Hướng dẫn Rust cho người mới",
		"image": "https://example.com/rust.png",
		"categories": ["Rust", "Backend"]
	}`))
	if appErr != nil {
		t.Fatalf("vi payload failed: %v", appErr)
	}
	if viInput.title != "Học Lập Trình Rust Cơ Bản" || viInput.defaultLocale != "vi" || len(viInput.categories) != 2 {
		t.Fatalf("viInput = %+v", viInput)
	}
	// Object cast failure returns 500 matching Mongoose validation error.
	_, castErr := parseCreatePostInput(mustJSON(t, `{"title":{"a":1},"content":"C","description":"D","image":"I","categories":["R"]}`))
	if castErr == nil || castErr.StatusCode() != 500 || !strings.Contains(castErr.Message, `Cast to string failed`) {
		t.Fatalf("expected 500 cast error, got %v", castErr)
	}
	// Numeric scalar preserves exact lexeme via json.Number.
	numInput, appErr := parseCreatePostInput(mustJSON(t, `{"title":1000000,"content":"C","description":true,"image":"I","categories":42}`))
	if appErr != nil || numInput.title != "1000000" || numInput.description != "true" || !reflect.DeepEqual(numInput.categories, []string{"42"}) {
		t.Fatalf("numInput = (%+v, %v)", numInput, appErr)
	}
	// Form-urlencoded repeated categories decoded cleanly via decodeBodyValue.
	formReq := httptest.NewRequest(http.MethodPost, "/api/posts", strings.NewReader(
		"title=Form+Post&content=Hello&description=Desc&image=https%3A%2F%2Fexample.com%2Ff.png&categories=Alpha&categories=Beta",
	))
	formReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	decoded, decErr := decodeBodyValue(formReq)
	if decErr != nil {
		t.Fatalf("decodeBodyValue form: %v", decErr)
	}
	formInput, appErr := parseCreatePostInput(decoded)
	if appErr != nil || !reflect.DeepEqual(formInput.categories, []string{"Alpha", "Beta"}) {
		t.Fatalf("formInput = (%+v, %v)", formInput, appErr)
	}
}

func TestCreatePostResponseMatchesRecorded201JSONKeyOrderAndSlugs(t *testing.T) {
	dt := time.UnixMilli(1_764_694_766_000).UTC()
	postUUID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440026")
	userUUID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440001")
	title := "Café & Rust 🚀 \u2014 100% Fast!"
	doc := post.PostDoc{
		ID:            postUUID,
		UserID:        &userUUID,
		Title:         title,
		Content:       "<p>Unicode & emoji trap</p>",
		Description:   "Non-ASCII symbols test",
		Image:         "https://example.com/cafe.png",
		Categories:    []string{"Café", "Performance"},
		Slug:          slug.GeneratePostSlug(title),
		DefaultLocale: post.DefaultPostLocale,
		Translations:  post.PostTranslations{},
		Deleted:       false,
		CreatedAt:     dt,
		UpdatedAt:     dt,
		Version:       0,
	}
	resp := createPostResponse{
		Message: "Post created successfully",
		Post:    doc.ToCreateJSON(),
	}
	want := `{"message":"Post created successfully","post":{"user_id":"550e8400-e29b-41d4-a716-446655440001","title":"Café & Rust 🚀 ` + "\u2014" + ` 100% Fast!","content":"<p>Unicode & emoji trap</p>","description":"Non-ASCII symbols test","image":"https://example.com/cafe.png","categories":["Café","Performance"],"id":"550e8400-e29b-41d4-a716-446655440026","_id":"550e8400-e29b-41d4-a716-446655440026","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"cafe-rust-100-fast","post_id":"550e8400-e29b-41d4-a716-446655440026","defaultLocale":"vi","availableLocales":["vi"],"translations":{"vi":{"title":"Café & Rust 🚀 ` + "\u2014" + ` 100% Fast!","description":"Non-ASCII symbols test","content":"<p>Unicode & emoji trap</p>"}},"__v":0}}`
	if got := toJSONString(t, resp); got != want {
		t.Fatalf("createPostResponse mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestDetailSlugNormalizationUsesUtilRSPortAndMatchesRecordedCases(t *testing.T) {
	cases := [][2]string{
		{"Học Lập Trình Rust Cơ Bản", "hoc-lap-trinh-rust-co-ban"},
		{"Bài Viết Đọc Ghi MongoDB", "bai-viet-doc-ghi-mongodb"},
		{"Café & Rust 🚀 \u2014 100% Fast!", "cafe-rust-100-fast"},
	}
	for _, tc := range cases {
		if got := utilrs.FormatSlugStr(tc[0]); got != tc[1] {
			t.Errorf("FormatSlugStr(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}

func TestParseUpdatePostInputHandlesPutPatchSanitizationAndImmutableFields(t *testing.T) {
	owner := uuidFromU128(0, 1)
	existing := sampleExistingPost(&owner)

	// 1. PUT requires title, description, content; preserves image/categories; strips XSS; ignores immutable fields.
	putBody := mustJSON(t, `{
		"title": "  Updated Post Title  ",
		"description": "  Updated description  ",
		"content": "<h2>Hello</h2><p>Body</p><script>alert(1)</script><img src=\"https://example.com/a.png\" onerror=\"alert(2)\">",
		"slug": "hijacked-slug",
		"user_id": "00000000-0000-0000-0000-0000000003e7",
		"deleted": true,
		"status": 1
	}`)
	putOK, appErr := parseUpdatePostInput(putBody, &existing, false)
	if appErr != nil {
		t.Fatalf("PUT failed: %v", appErr)
	}
	if putOK.Title != "Updated Post Title" || putOK.Description != "Updated description" ||
		!strings.Contains(putOK.Content, "<h2>Hello</h2>") ||
		strings.Contains(strings.ToLower(putOK.Content), "<script") ||
		strings.Contains(strings.ToLower(putOK.Content), "onerror") ||
		putOK.Image != existing.Image ||
		!reflect.DeepEqual(putOK.Categories, existing.Categories) {
		t.Fatalf("unexpected PUT result: %+v", putOK)
	}

	// 2. PUT rejects missing required fields or Quill empty placeholder.
	for _, raw := range []string{
		`{"title":"Only title"}`,
		`{"title":"T","description":"D","content":"<p><br></p>"}`,
		`{"title":"   ","description":"D","content":"<p>Body</p>"}`,
		`{"title":"T","description":"","content":"<p>Body</p>"}`,
		`["not-an-object"]`,
	} {
		if _, err := parseUpdatePostInput(mustJSON(t, raw), &existing, false); err == nil || err.StatusCode() != 400 {
			t.Errorf("expected PUT 400 for %s, got %v", raw, err)
		}
	}

	// 3. PATCH allows partial updates, keeping omitted fields, deduping categories case-insensitively.
	patchOK, appErr := parseUpdatePostInput(mustJSON(t, `{
		"title": "Patched Title",
		"categories": [" Rust ", "rust", "", "Axum", "AXUM"]
	}`), &existing, true)
	if appErr != nil {
		t.Fatalf("PATCH failed: %v", appErr)
	}
	wantPatch := post.PostUpdateInput{
		Title:         "Patched Title",
		Content:       existing.Content,
		Description:   existing.Description,
		Image:         existing.Image,
		Categories:    []string{"Rust", "Axum"},
		DefaultLocale: "vi",
		Translations: post.PostTranslations{
			"vi": {Title: "Patched Title", Description: existing.Description, Content: existing.Content},
		},
	}
	if !reflect.DeepEqual(patchOK, wantPatch) {
		t.Fatalf("patchOK = %+v, want %+v", patchOK, wantPatch)
	}

	// 4. PATCH rejects explicitly empty title/content or dangerous image URLs.
	for _, raw := range []string{
		`{"title":"   "}`,
		`{"content":"<p> <br /> </p>"}`,
		`{"image":"javascript:alert(1)"}`,
		`{"image":"data:image/svg+xml,<svg onload=alert(1)/>"}`,
		`{"image":"//evil.example.com/x.png"}`,
		`{"categories":{"bad":true}}`,
	} {
		if _, err := parseUpdatePostInput(mustJSON(t, raw), &existing, true); err == nil || err.StatusCode() != 400 {
			t.Errorf("expected PATCH 400 for %s, got %v", raw, err)
		}
	}

	// 5. Safe raster data URI, relative /images/..., and empty string are accepted.
	for _, validImg := range []string{
		"https://api.codeandcafe.com/images/new.webp",
		"/images/local.png",
		"data:image/png;base64,iVBORw0KGgo=",
		"",
	} {
		raw, _ := json.Marshal(map[string]string{"image": validImg})
		okRes, err := parseUpdatePostInput(mustJSON(t, string(raw)), &existing, true)
		if err != nil || okRes.Image != validImg {
			t.Errorf("valid image %q -> (%q, %v)", validImg, okRes.Image, err)
		}
	}

	// 6. Legacy post with non-standard image string keeps it unchanged when editing text.
	legacy := sampleExistingPost(&owner)
	legacy.Image = "legacy-cover.jpg"
	legacyOK, err := parseUpdatePostInput(mustJSON(t, `{
		"title": "Updated Legacy Title",
		"description": "Updated Legacy Desc",
		"content": "<p>Updated Legacy Content</p>",
		"image": "legacy-cover.jpg"
	}`), &legacy, false)
	if err != nil || legacyOK.Image != "legacy-cover.jpg" {
		t.Fatalf("legacy image -> (%q, %v)", legacyOK.Image, err)
	}
}

func TestAttachAuthorProfileSetsViewerAwareIsOwnerAndCanEdit(t *testing.T) {
	owner := uuidFromU128(0, 10)
	other := uuidFromU128(0, 20)
	doc := sampleExistingPost(&owner)
	orphan := sampleExistingPost(nil)
	badAvatar := "javascript:alert(1)"
	u := &user.UserDoc{
		ID:             owner,
		Username:       "hieulm",
		FullName:       "   ",
		AvatarImageURL: &badAvatar,
	}
	sanitizedProfile := postAuthorProfileFromUser(u)
	if sanitizedProfile.FullName != "hieulm" || sanitizedProfile.AvatarURL != "" {
		t.Fatalf("postAuthorProfileFromUser = %+v", sanitizedProfile)
	}

	authors := map[uuid.UUID]postAuthorProfileJSON{
		owner: {
			ID:        owner,
			Username:  "hieulm",
			FullName:  "Hiếu Lương Minh",
			AvatarURL: "https://example.com/avatar.png",
		},
	}

	asOwner := attachAuthorProfileRead(&doc, authors, &owner)
	if !asOwner.IsOwner || !asOwner.CanEdit || asOwner.AuthorProfile == nil || asOwner.AuthorProfile.Username != "hieulm" {
		t.Fatalf("asOwner = %+v", asOwner)
	}
	// Verify authorProfile, isOwner, canEdit appear immediately after __v in serialized JSON.
	raw := toJSONString(t, asOwner)
	const tail = `,"__v":0,"authorProfile":{"id":"00000000-0000-0000-0000-00000000000a","username":"hieulm","fullName":"Hiếu Lương Minh","avatarUrl":"https://example.com/avatar.png"},"isOwner":true,"canEdit":true}`
	if !strings.HasSuffix(raw, tail) {
		t.Fatalf("expected suffix %s, got %s", tail, raw)
	}

	asOther := attachAuthorProfileRead(&doc, authors, &other)
	if asOther.IsOwner || asOther.CanEdit {
		t.Fatalf("asOther = %+v", asOther)
	}

	asAnon := attachAuthorProfileRead(&doc, authors, nil)
	if asAnon.IsOwner || asAnon.CanEdit {
		t.Fatalf("asAnon = %+v", asAnon)
	}

	orphanView := attachAuthorProfileRead(&orphan, authors, &owner)
	if orphanView.IsOwner || orphanView.CanEdit || orphanView.AuthorProfile != nil {
		t.Fatalf("orphanView = %+v", orphanView)
	}
	if strings.Contains(toJSONString(t, orphanView), `"authorProfile"`) {
		t.Fatalf("orphanView should omit authorProfile")
	}
}

func TestMultilingualCreateParses123LocalesSanitizesXSSAndOmitsEmptyTabs(t *testing.T) {
	// 1-locale create omitting top-level fields.
	one, appErr := parseCreatePostInput(mustJSON(t, `{
		"defaultLocale": "en",
		"translations": {
			"en": {
				"title": "  Building with Rust  ",
				"description": "  Clean backend guide  ",
				"content": "<h2>Intro</h2><p>Fast &amp; safe</p><script>alert(1)</script><img src=\"https://example.com/x.png\" onerror=\"alert(2)\">"
			},
			"ja": {"title": "", "description": "  ", "content": "<p><br></p>"},
			"fr": {"title": "Ignored", "description": "Ignored", "content": "<p>Ignored</p>"}
		},
		"image": "https://example.com/cover.png",
		"categories": ["Rust"]
	}`))
	if appErr != nil {
		t.Fatalf("1-locale create failed: %v", appErr)
	}
	if one.defaultLocale != "en" || one.title != "Building with Rust" || one.description != "Clean backend guide" ||
		!strings.Contains(one.content, "<h2>Intro</h2>") ||
		strings.Contains(strings.ToLower(one.content), "<script") ||
		strings.Contains(strings.ToLower(one.content), "onerror") ||
		len(one.translations) != 1 {
		t.Fatalf("1-locale = %+v", one)
	}

	// 2-locale create merging top-level default locale with secondary translation.
	two, appErr := parseCreatePostInput(mustJSON(t, `{
		"defaultLocale": "vi",
		"title": "Bài viết tiếng Việt",
		"description": "Mô tả tiếng Việt",
		"content": "<p>Nội dung tiếng Việt</p>",
		"translations": {
			"en": {"title": "English Version", "description": "English summary", "content": "<p>English body</p>"}
		},
		"image": "https://example.com/cover.png",
		"categories": ["Rust"]
	}`))
	if appErr != nil || len(two.translations) != 2 || two.translations["vi"].Title != "Bài viết tiếng Việt" || two.translations["en"].Title != "English Version" {
		t.Fatalf("2-locale = (%+v, %v)", two, appErr)
	}

	// 3-locale create with all supported locales (vi, en, ja).
	three, appErr := parseCreatePostInput(mustJSON(t, `{
		"defaultLocale": "ja",
		"translations": {
			"vi": {"title": "Tiêu đề VI", "description": "Mô tả VI", "content": "<p>Nội dung VI</p>"},
			"en": {"title": "Title EN", "description": "Desc EN", "content": "<p>Body EN</p>"},
			"ja": {"title": "日本語タイトル", "description": "日本語の概要", "content": "<p>日本語の本文</p><script>evil()</script>"}
		},
		"image": "https://example.com/cover.png",
		"categories": ["Rust", "i18n"]
	}`))
	if appErr != nil || three.defaultLocale != "ja" || three.title != "日本語タイトル" || three.content != "<p>日本語の本文</p>" || len(three.translations) != 3 {
		t.Fatalf("3-locale = (%+v, %v)", three, appErr)
	}

	// Reject partial secondary locales, invalid defaultLocale, and XSS-only translation content with 400.
	for _, raw := range []string{
		`{"defaultLocale":"vi","translations":{"vi":{"title":"VI","description":"D","content":"<p>C</p>"},"en":{"title":"Half EN","description":"","content":""}},"image":"https://example.com/cover.png","categories":["Rust"]}`,
		`{"defaultLocale":"vi","translations":{"vi":{"title":"VI","description":"D","content":"<p>C</p>"},"ja":{"title":"JA","description":"D","content":"<p><br></p>"}},"image":"https://example.com/cover.png","categories":["Rust"]}`,
		`{"defaultLocale":"vi","translations":{"vi":{"title":"VI","description":"D","content":"<p>C</p>"},"en":{"title":"EN","description":"D","content":"<script>alert(1)</script>"}},"image":"https://example.com/cover.png","categories":["Rust"]}`,
		`{"defaultLocale":"fr","translations":{"vi":{"title":"VI","description":"D","content":"<p>C</p>"}},"image":"https://example.com/cover.png","categories":["Rust"]}`,
		`{"defaultLocale":"en","translations":{"vi":{"title":"VI","description":"D","content":"<p>C</p>"}},"image":"https://example.com/cover.png","categories":["Rust"]}`,
	} {
		if _, err := parseCreatePostInput(mustJSON(t, raw)); err == nil || err.StatusCode() != 400 {
			t.Errorf("expected 400 for %s, got %v", raw, err)
		}
	}
}

func TestMultilingualUpdatePreservesLegacyLocalesAndValidatesTranslations(t *testing.T) {
	owner := uuidFromU128(0, 42)
	existing := sampleExistingPost(&owner)
	existing.DefaultLocale = "vi"
	existing.Translations = post.PostTranslations{
		"vi": {Title: "Original Post Title", Description: "Original summary", Content: "<p>Original body</p>"},
		"en": {Title: "English Title", Description: "English summary", Content: "<p>English body</p>"},
		"ja": {Title: "日本語タイトル", Description: "日本語概要", Content: "<p>日本語本文</p>"},
	}

	// 1. Legacy PUT without translations updates default locale (vi) and preserves en & ja.
	legacyPut, appErr := parseUpdatePostInput(mustJSON(t, `{
		"title": "Updated VI Title",
		"description": "Updated VI Desc",
		"content": "<p>Updated VI Body</p>"
	}`), &existing, false)
	if appErr != nil || legacyPut.DefaultLocale != "vi" || len(legacyPut.Translations) != 3 ||
		legacyPut.Translations["vi"].Title != "Updated VI Title" ||
		legacyPut.Translations["en"].Title != "English Title" ||
		legacyPut.Translations["ja"].Title != "日本語タイトル" {
		t.Fatalf("legacyPut = (%+v, %v)", legacyPut, appErr)
	}

	// 2. Multilingual PUT switches defaultLocale to en, strips XSS in ja, and omits empty vi.
	multiPut, appErr := parseUpdatePostInput(mustJSON(t, `{
		"defaultLocale": "en",
		"translations": {
			"vi": {"title": "", "description": "", "content": "<p><br></p>"},
			"en": {"title": "New English Title", "description": "New English Desc", "content": "<p>Clean EN</p><img src=\"https://example.com/a.png\" onload=\"alert(1)\">"},
			"ja": {"title": "新しいタイトル", "description": "新しい概要", "content": "<p>安全なHTML</p><script>alert('xss')</script>"}
		}
	}`), &existing, false)
	if appErr != nil || multiPut.DefaultLocale != "en" || len(multiPut.Translations) != 2 ||
		strings.Contains(strings.ToLower(multiPut.Content), "onload") ||
		multiPut.Translations["ja"].Content != "<p>安全なHTML</p>" {
		t.Fatalf("multiPut = (%+v, %v)", multiPut, appErr)
	}
	if _, hasVI := multiPut.Translations["vi"]; hasVI {
		t.Fatalf("expected empty vi omitted")
	}

	// 3. PUT with translations missing defaultLocale merges top-level fields into translations[defaultLocale].
	mergedPut, appErr := parseUpdatePostInput(mustJSON(t, `{
		"defaultLocale": "vi",
		"title": "Top VI Title",
		"description": "Top VI Desc",
		"content": "<p>Top VI Content</p>",
		"translations": {
			"en": {"title": "Secondary EN", "description": "Secondary EN Desc", "content": "<p>Secondary EN Body</p>"}
		}
	}`), &existing, false)
	if appErr != nil || len(mergedPut.Translations) != 2 ||
		mergedPut.Translations["vi"].Title != "Top VI Title" ||
		mergedPut.Translations["en"].Title != "Secondary EN" {
		t.Fatalf("mergedPut = (%+v, %v)", mergedPut, appErr)
	}

	// 4. Reject partial secondary locale, invalid defaultLocale, or missing defaultLocale translation with 400.
	for _, raw := range []string{
		`{"defaultLocale":"vi","translations":{"vi":{"title":"VI","description":"D","content":"<p>C</p>"},"en":{"title":"Partial EN","description":"D","content":""}}}`,
		`{"defaultLocale":"de","title":"T","description":"D","content":"<p>C</p>"}`,
		`{"defaultLocale":"ja","translations":{"vi":{"title":"VI","description":"D","content":"<p>C</p>"}}}`,
	} {
		if _, err := parseUpdatePostInput(mustJSON(t, raw), &existing, false); err == nil || err.StatusCode() != 400 {
			t.Errorf("expected 400 for %s, got %v", raw, err)
		}
	}

	// 5. List vs detail author-enriched JSON: list omits translation content, detail includes full content.
	authors := map[uuid.UUID]postAuthorProfileJSON{}
	listJSON := attachAuthorProfileList(&existing, authors, nil)
	if !reflect.DeepEqual(listJSON.AvailableLocales, []string{"vi", "en", "ja"}) {
		t.Fatalf("availableLocales = %v", listJSON.AvailableLocales)
	}
	var listMap map[string]any
	_ = json.Unmarshal([]byte(toJSONString(t, listJSON)), &listMap)
	enList := listMap["translations"].(map[string]any)["en"].(map[string]any)
	if _, hasContent := enList["content"]; hasContent || enList["title"] != "English Title" {
		t.Fatalf("list en translation = %+v", enList)
	}

	detailJSON := attachAuthorProfileRead(&existing, authors, nil)
	if detailJSON.Translations["en"].Content != "<p>English body</p>" ||
		detailJSON.Translations["ja"].Content != "<p>日本語本文</p>" {
		t.Fatalf("detail translations = %+v", detailJSON.Translations)
	}
}

func TestPostEditAndMePostsRoutesRequireValidJWT(t *testing.T) {
	mux := http.NewServeMux()
	RegisterRoutes(mux, newTestState("post-edit-test-secret"))
	mux.HandleFunc("/", middleware.ExpressNotFoundHandler)
	app := middleware.NewExpressApp(middleware.WrapServeMux(mux), "http://localhost:3000")

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/Posts"},
		{http.MethodPut, "/api/Posts/some-old-post"},
		{http.MethodPatch, "/api/Posts/some-old-post"},
		{http.MethodDelete, "/api/Posts/some-old-post"},
		{http.MethodGet, "/api/Me/Posts"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(`{"title":"New","description":"D","content":"<p>C</p>"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401 for unauthenticated %s %s, got %d (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestDeletePostResponseSerializesExactCamelCaseJSON(t *testing.T) {
	postID := uuid.MustParse("550e8400-e29b-41d4-a716-4466554400ab")
	resp := deletePostResponse{
		Message: "Post deleted successfully",
		Deleted: true,
		PostID:  postID,
		Slug:    "rust-axum-guide",
	}
	want := `{"message":"Post deleted successfully","deleted":true,"postId":"550e8400-e29b-41d4-a716-4466554400ab","slug":"rust-axum-guide"}`
	if got := toJSONString(t, resp); got != want {
		t.Fatalf("deletePostResponse = %s, want %s", got, want)
	}
}

func TestDeletePostRouteIsRegisteredCaseInsensitiveAndRequiresJWT(t *testing.T) {
	st := newTestState("post-delete-test-secret")
	directMux := http.NewServeMux()
	RegisterRoutes(directMux, st)

	directRec := httptest.NewRecorder()
	directMux.ServeHTTP(directRec, httptest.NewRequest(http.MethodDelete, "/api/posts/my-article-slug", nil))
	if directRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 (not 405) on DELETE /api/posts/{slug}, got %d", directRec.Code)
	}

	mux := http.NewServeMux()
	RegisterRoutes(mux, st)
	mux.HandleFunc("/", middleware.ExpressNotFoundHandler)
	app := middleware.NewExpressApp(middleware.WrapServeMux(mux), "http://localhost:3000")

	for _, uri := range []string{
		"/api/posts/My-Article-Slug",
		"/api/Posts/My-Article-Slug",
		"/api/POSTS/My-Article-Slug/",
	} {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, uri, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401 on unauthenticated DELETE %s, got %d", uri, rec.Code)
		}
	}

	pre := httptest.NewRequest(http.MethodOptions, "/api/Posts/My-Article-Slug", nil)
	pre.Header.Set("Origin", "http://localhost:3000")
	pre.Header.Set("Access-Control-Request-Method", "DELETE")
	pre.Header.Set("Access-Control-Request-Headers", "authorization")
	preRec := httptest.NewRecorder()
	app.ServeHTTP(preRec, pre)
	if preRec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", preRec.Code)
	}
	allowMethods := preRec.Header().Get("Access-Control-Allow-Methods")
	hasDelete := false
	for _, m := range strings.Split(allowMethods, ",") {
		if strings.TrimSpace(m) == "DELETE" {
			hasDelete = true
			break
		}
	}
	if !hasDelete {
		t.Fatalf("expected DELETE in Access-Control-Allow-Methods, got %q", allowMethods)
	}
}

func TestFastSQLPaginationBoundsAndCacheControlGuardsAuth(t *testing.T) {
	s := func(v string) jsQueryParam { return jsQueryParam{kind: jsQuerySingle, value: v} }
	checkFast := func(pn, ps jsQueryParam, wantLim, wantOff int64, wantCur, wantPer float64) {
		t.Helper()
		lim, off, cur, per, ok := computeFastSQLPageBounds(pn, ps)
		if !ok || lim != wantLim || off != wantOff || cur != wantCur || per != wantPer {
			t.Errorf("(%+v,%+v) = (%d,%d,%v,%v,%v), want (%d,%d,%v,%v,true)",
				pn, ps, lim, off, cur, per, ok, wantLim, wantOff, wantCur, wantPer)
		}
	}
	checkFast(s("1"), s("6"), 6, 0, 1.0, 6.0)
	checkFast(s("2"), s("6"), 6, 6, 2.0, 6.0)
	checkFast(s("1.9"), s("2"), 2, 1, 1.9, 2.0)
	checkFast(s("1"), s("0.5"), 0, 0, 1.0, 0.5)

	for _, pair := range [][2]jsQueryParam{
		{s("0"), s("6")},
		{s("-1"), s("6")},
		{s("1"), s("0")},
		{s("1"), s("Infinity")},
		{s("abc"), s("6")},
		{{kind: jsQueryMissing}, s("6")},
		{s("1e20"), s("10")},
	} {
		if _, _, _, _, ok := computeFastSQLPageBounds(pair[0], pair[1]); ok {
			t.Errorf("expected fallback (ok=false) for (%+v, %+v)", pair[0], pair[1])
		}
	}

	anon := http.Header{}
	if got := publicOrPrivateCacheControl(anon, nil); got != apperr.CacheControlPublicSWR {
		t.Errorf("anon cache-control = %q", got)
	}
	if got := publicOrPrivateCacheControl(anon, uuidPtr(uuidFromU128(0, 1))); got != apperr.CacheControlPrivateNoStore {
		t.Errorf("viewer cache-control = %q", got)
	}
	authHdr := http.Header{"Authorization": []string{"Bearer fake.jwt"}}
	if got := publicOrPrivateCacheControl(authHdr, nil); got != apperr.CacheControlPrivateNoStore {
		t.Errorf("auth header cache-control = %q", got)
	}
	emptyAuthHdr := http.Header{"Authorization": []string{""}}
	if got := publicOrPrivateCacheControl(emptyAuthHdr, nil); got != apperr.CacheControlPrivateNoStore {
		t.Errorf("empty auth header cache-control = %q", got)
	}
}

func TestBuildUniquePostSlug(t *testing.T) {
	id1 := uuid.MustParse("01960101-aaaa-7000-8000-1122a1b2c3d4")
	id2 := uuid.MustParse("01960101-aaaa-7000-8000-1122ffeeddcc")

	// 1. Standard title appends trailing 8 random hex chars (not leading timestamp chars).
	got1 := buildUniquePostSlug(id1, "Kiến trúc Code & Cafe 2026", nil)
	want1 := "kien-truc-code-cafe-2026-a1b2c3d4"
	if got1 != want1 {
		t.Fatalf("buildUniquePostSlug standard = %q, want %q", got1, want1)
	}

	// 2. Two distinct UUIDs with identical titles produce distinct slugs.
	got2 := buildUniquePostSlug(id2, "Kiến trúc Code & Cafe 2026", nil)
	want2 := "kien-truc-code-cafe-2026-ffeeddcc"
	if got2 != want2 || got2 == got1 {
		t.Fatalf("buildUniquePostSlug distinct UUIDs = %q vs %q, want %q", got2, got1, want2)
	}

	// 3. Non-ASCII-only primary title falls back to localized English title + -<8hex>.
	tr := post.PostTranslations{
		"en": {
			Title:       "Go + Valkey Architecture",
			Description: "Desc",
			Content:     "<p>Body</p>",
		},
	}
	got3 := buildUniquePostSlug(id1, "日本語タイトル", tr)
	want3 := "go-valkey-architecture-a1b2c3d4"
	if got3 != want3 {
		t.Fatalf("buildUniquePostSlug localized fallback = %q, want %q", got3, want3)
	}

	// 4. Non-ASCII-only title without fallback produces post-<8hex>.
	got4 := buildUniquePostSlug(id1, "日本語タイトル", nil)
	want4 := "post-a1b2c3d4"
	if got4 != want4 {
		t.Fatalf("buildUniquePostSlug empty fallback = %q, want %q", got4, want4)
	}
}

func TestCanonicalPostsQueryKeyAndLegacyEnvelopeCompatibility(t *testing.T) {
	pn1, ps1 := parsePaginationQuery("pageNumber=1&pageSize=6")
	pn2, ps2 := parsePaginationQuery("pageSize=6&pageNumber=1&utm_source=fb")
	if canonicalPostsQueryKey(pn1, ps1) != canonicalPostsQueryKey(pn2, ps2) {
		t.Fatalf("expected identical canonical key for reordered/extra query params: %q vs %q",
			canonicalPostsQueryKey(pn1, ps1), canonicalPostsQueryKey(pn2, ps2))
	}

	pnEmpty, psEmpty := parsePaginationQuery("pageNumber=&pageSize=6")
	if canonicalPostsQueryKey(pnEmpty, psEmpty) == canonicalPostsQueryKey(pn1, ps1) {
		t.Fatal("expected empty pageNumber to differ from pageNumber=1")
	}

	// Direct response JSON passes through untouched.
	direct := []byte(`{"posts":[],"totalPosts":0,"totalPage":0,"currentPage":1}`)
	if got, ok := decodeCachedPostsListBytes(direct); !ok || string(got) != string(direct) {
		t.Fatalf("direct decode = (%q, %v)", string(got), ok)
	}

	// Legacy cachedPostsListPayload envelope decodes cleanly for rolling-deploy compatibility.
	legacy := []byte(`{"paginated":true,"page":{"posts":[],"totalPosts":5,"totalPage":1,"currentPage":1}}`)
	if got, ok := decodeCachedPostsListBytes(legacy); !ok || string(got) != `{"posts":[],"totalPosts":5,"totalPage":1,"currentPage":1}` {
		t.Fatalf("legacy decode = (%q, %v)", string(got), ok)
	}

	// page & limit aliases fall back cleanly and share the exact canonical key with pageNumber & pageSize.
	pnAlias, psAlias := parsePaginationQuery("page=1&limit=10")
	pnCanon, psCanon := parsePaginationQuery("pageNumber=1&pageSize=10")
	if canonicalPostsQueryKey(pnAlias, psAlias) != canonicalPostsQueryKey(pnCanon, psCanon) {
		t.Fatalf("alias key %q != canonical key %q",
			canonicalPostsQueryKey(pnAlias, psAlias), canonicalPostsQueryKey(pnCanon, psCanon))
	}
	// Primary pageNumber/pageSize take strict precedence over page/limit when both are supplied.
	pnMix, psMix := parsePaginationQuery("page=9&limit=99&pageNumber=2&pageSize=6")
	if pnMix.value != "2" || psMix.value != "6" {
		t.Fatalf("primary precedence failed: pn=%+v ps=%+v", pnMix, psMix)
	}
}

func TestPostsListDetailWarmupSingleflightAndTargetedInvalidationLiveDB(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Use an isolated temporary schema so local dev tables are never touched.
	tmpSchema := fmt.Sprintf("test_post_perf_%d", time.Now().UnixNano())
	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live DB perf test: %v", err)
	}
	adminConn, err := adminPool.Acquire(ctx)
	if err != nil {
		adminPool.Close()
		t.Skipf("skipping live DB perf test (DB unreachable): %v", err)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		adminConn.Release()
		adminPool.Close()
		t.Fatalf("create schema: %v", err)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		adminConn.Release()
		adminPool.Close()
		t.Fatalf("set search_path: %v", err)
	}
	if err := db.EnsureSchema(ctx, adminConn); err != nil {
		adminConn.Release()
		adminPool.Close()
		t.Fatalf("EnsureSchema: %v", err)
	}
	adminConn.Release()

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = adminPool.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
		adminPool.Close()
	})

	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	scopedURL := dbURL + sep + "search_path=" + tmpSchema
	pool, err := db.CreateLazyPool(ctx, scopedURL)
	if err != nil {
		t.Fatalf("scoped pool: %v", err)
	}
	t.Cleanup(pool.Close)

	// Seed 1 author, 12 posts with multilingual HTML content, and 2 comments on post 1.
	authorID := base.GenerateUUID()
	avatar := "https://s3.codeandcafe.com/cnc-blog/blog/images/author.png"
	u := user.UserDoc{
		ID:             authorID,
		Username:       "perfauthor",
		Email:          "perfauthor@example.com",
		FullName:       "Perf Author",
		AvatarImageURL: &avatar,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	if appErr := u.Insert(ctx, pool); appErr != nil {
		t.Fatalf("insert user: %v", appErr)
	}

	var firstSlug string
	var firstID uuid.UUID
	bigBody := "<p>" + strings.Repeat("Go PostgreSQL Valkey cache performance body text. ", 200) + "</p>"
	baseTS := time.Now().UTC().Add(-2 * time.Hour)
	for i := 0; i < 12; i++ {
		pid := base.GenerateUUID()
		pslug := fmt.Sprintf("perf-post-%02d", i)
		ts := baseTS.Add(time.Duration(i) * time.Minute)
		p := post.PostDoc{
			ID:            pid,
			UserID:        &authorID,
			Title:         fmt.Sprintf("Perf Post %02d", i),
			Content:       bigBody,
			Description:   fmt.Sprintf("Summary %02d", i),
			Image:         "https://s3.codeandcafe.com/cnc-blog/blog/images/cover.png",
			Categories:    []string{"Go", "Perf"},
			Slug:          pslug,
			DefaultLocale: "vi",
			Translations: post.PostTranslations{
				"vi": {Title: fmt.Sprintf("Perf Post %02d", i), Description: fmt.Sprintf("Summary %02d", i), Content: bigBody},
				"en": {Title: fmt.Sprintf("Perf Post EN %02d", i), Description: fmt.Sprintf("Summary EN %02d", i), Content: bigBody},
			},
			CreatedAt: ts,
			UpdatedAt: ts,
		}
		if appErr := p.Insert(ctx, pool); appErr != nil {
			t.Fatalf("insert post %d: %v", i, appErr)
		}
		if i == 11 {
			firstSlug = pslug
			firstID = pid
		}
	}

	cmt := comment.CommentDoc{
		ID:                 base.GenerateUUID(),
		PostID:             firstID,
		PostSlug:           firstSlug,
		UserID:             authorID,
		AuthorUsername:     u.Username,
		AuthorFullName:     u.FullName,
		AuthorAvatarURL:    avatar,
		Content:            "First seeded comment",
		MentionedUsernames: []string{},
		LikeUserIDs:        []uuid.UUID{authorID},
		CreatedAt:          time.Now().UTC(),
		UpdatedAt:          time.Now().UTC(),
	}
	if appErr := cmt.Insert(ctx, pool); appErr != nil {
		t.Fatalf("insert comment: %v", appErr)
	}

	st := newTestState("live-perf-secret")
	st.DB = pool
	st.Realtime = realtime.NewRealtimeHub()
	st.PostCache = postcache.New()

	mux := http.NewServeMux()
	RegisterRoutes(mux, st)
	app := middleware.NewExpressApp(middleware.CompressionMiddleware(middleware.WrapServeMux(mux)), "http://localhost:3000")

	// 1. Cold concurrent singleflight GET /api/posts/:slug returns valid authorProfile, ETag, and compresses.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/posts/"+firstSlug, nil)
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"username":"perfauthor"`) || !strings.Contains(rec.Body.String(), `"isOwner":false`) {
				t.Errorf("concurrent detail = %d len=%d", rec.Code, rec.Body.Len())
			}
		}()
	}
	wg.Wait()

	// 2. Detail lookup by UUID hits the dual-key L1 cache populated by the slug request.
	if _, ok := st.PostCache.GetDetail(firstID.String()); !ok {
		t.Fatalf("expected detail cached under UUID %s after slug fetch", firstID)
	}

	// 3. Authenticated viewer gets isOwner=true, canEdit=true, private no-store without poisoning anonymous L1 cache.
	tok, _ := middleware.SignJWT(middleware.JwtUser{Username: u.Username, Email: u.Email, ID: authorID}, st.Config.AccessTokenSecret)
	authReq := httptest.NewRequest(http.MethodGet, "/api/posts/"+firstSlug, nil)
	authReq.Header.Set("Authorization", "Bearer "+tok)
	authRec := httptest.NewRecorder()
	app.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK ||
		!strings.Contains(authRec.Body.String(), `"isOwner":true,"canEdit":true`) ||
		authRec.Header().Get("Cache-Control") != apperr.CacheControlPrivateNoStore {
		t.Fatalf("authed detail = %d cc=%q", authRec.Code, authRec.Header().Get("Cache-Control"))
	}

	// Anonymous follow-up still sees isOwner=false and supports 304 Not Modified via cached ETag.
	anonReq := httptest.NewRequest(http.MethodGet, "/api/posts/"+firstSlug, nil)
	anonRec := httptest.NewRecorder()
	app.ServeHTTP(anonRec, anonReq)
	if anonRec.Code != http.StatusOK || !strings.Contains(anonRec.Body.String(), `"isOwner":false,"canEdit":false`) {
		t.Fatalf("anon detail after auth = %d", anonRec.Code)
	}
	etag := anonRec.Header().Get("ETag")
	condReq := httptest.NewRequest(http.MethodGet, "/api/posts/"+firstSlug, nil)
	condReq.Header.Set("If-None-Match", etag)
	condRec := httptest.NewRecorder()
	app.ServeHTTP(condRec, condReq)
	if condRec.Code != http.StatusNotModified || condRec.Body.Len() != 0 {
		t.Fatalf("expected 304 on cached ETag, got %d len=%d", condRec.Code, condRec.Body.Len())
	}

	// 4. Startup WarmRecentPostsCache warms page 1/2 lists, all 12 post details, and comments in one batch.
	st.PostCache.InvalidateAll()
	warmed := WarmRecentPostsCache(ctx, st, 30, true)
	if warmed != 12 {
		t.Fatalf("WarmRecentPostsCache warmed=%d, want 12", warmed)
	}
	if _, ok := st.PostCache.GetList(canonicalPostsQueryKey(jsQueryParam{kind: jsQuerySingle, value: "1"}, jsQueryParam{kind: jsQuerySingle, value: "6"})); !ok {
		t.Fatal("expected page 1 (size 6) warmed in L1")
	}
	if _, ok := st.PostCache.GetDetail("perf-post-00"); !ok {
		t.Fatal("expected oldest post perf-post-00 warmed in L1")
	}
	if _, ok := st.PostCache.GetComments(firstSlug); !ok {
		t.Fatal("expected comments for firstSlug warmed in L1")
	}

	// 5. Creating a new post invalidates lists ONLY while keeping existing post details warm!
	createBody := `{"title":"Brand New Post","description":"Desc","content":"<p>Body</p>","image":"https://s3.codeandcafe.com/cnc-blog/blog/images/new.png","categories":["Go"]}`
	createReq := httptest.NewRequest(http.MethodPost, "/api/posts", strings.NewReader(createBody))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("Authorization", "Bearer "+tok)
	createRec := httptest.NewRecorder()
	app.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/posts = %d %s", createRec.Code, createRec.Body.String())
	}
	if _, ok := st.PostCache.GetDetail("perf-post-00"); !ok {
		t.Fatal("creating a new post must NOT evict unrelated cached post detail perf-post-00")
	}

	// 6. Single-query comment lookup returns exact post + comments in 1 query.
	lookup, appErr := comment.FindPostAndListActiveByIDOrSlug(ctx, pool, firstSlug)
	if appErr != nil || lookup == nil || lookup.PostID != firstID || len(lookup.Comments) != 1 || lookup.Comments[0].Content != "First seeded comment" {
		t.Fatalf("FindPostAndListActiveByIDOrSlug = (%+v, %v)", lookup, appErr)
	}
}

func TestL2BackfillPreservesOwnerMetaForAuthenticatedFastPath(t *testing.T) {
	ownerID := uuid.Must(uuid.NewV7())
	otherViewer := uuid.Must(uuid.NewV7())
	items := make([]enrichedPostListJSON, 10)
	ownerStr := ownerID.String()
	for i := range items {
		items[i] = enrichedPostListJSON{
			PostListJSON: post.PostListJSON{
				ID:            uuid.Must(uuid.NewV7()).String(),
				OID:           uuid.Must(uuid.NewV7()).String(),
				UserID:        &ownerStr,
				Title:         fmt.Sprintf("Post %d", i),
				Description:   "L2 backfill owner metadata fast path test description",
				Slug:          fmt.Sprintf("post-%d", i),
				Categories:    []string{"Go", "Performance"},
				DefaultLocale: "vi",
			},
		}
	}
	rawBody, err := apperr.MarshalJSONNoEscape(paginatedPostsResponse{
		Posts:       items,
		TotalPosts:  10,
		TotalPage:   1,
		CurrentPage: 1,
	})
	if err != nil {
		t.Fatalf("MarshalJSONNoEscape: %v", err)
	}

	owners, ok := postcache.ExtractPostListOwners(rawBody)
	if !ok || len(owners) == 0 {
		t.Fatalf("ExtractPostListOwners = (%v, %v)", owners, ok)
	}
	payload := postcache.NewOwnedCachedPayload(rawBody, "", owners)
	payload.Precompress()

	// Authenticated non-owner gets precompressed Brotli directly with private, no-store.
	reqNonOwner := httptest.NewRequest(http.MethodGet, "/api/posts?pageNumber=1&pageSize=10", nil)
	reqNonOwner.Header.Set("Accept-Encoding", "br")
	recNonOwner := httptest.NewRecorder()
	if appErr := servePostsListPayload(recNonOwner, reqNonOwner, payload, &otherViewer, apperr.CacheControlPrivateNoStore); appErr != nil {
		t.Fatalf("servePostsListPayload non-owner: %v", appErr)
	}
	if recNonOwner.Header().Get("Content-Encoding") != "br" || recNonOwner.Header().Get("Cache-Control") != apperr.CacheControlPrivateNoStore {
		t.Fatalf("expected precompressed br + private no-store for auth non-owner, hdr=%v", recNonOwner.Header())
	}

	// Authenticated owner still receives personalized isOwner=true, canEdit=true.
	reqOwner := httptest.NewRequest(http.MethodGet, "/api/posts?pageNumber=1&pageSize=10", nil)
	recOwner := httptest.NewRecorder()
	if appErr := servePostsListPayload(recOwner, reqOwner, payload, &ownerID, apperr.CacheControlPrivateNoStore); appErr != nil {
		t.Fatalf("servePostsListPayload owner: %v", appErr)
	}
	if !strings.Contains(recOwner.Body.String(), `"isOwner":true,"canEdit":true`) {
		t.Fatalf("expected isOwner=true for post owner, body=%s", recOwner.Body.String())
	}
}

func BenchmarkPrecompressedL2OwnerMeta(b *testing.B) {
	ownerID := uuid.Must(uuid.NewV7())
	otherViewer := uuid.Must(uuid.NewV7())
	ownerStr := ownerID.String()
	items := make([]enrichedPostListJSON, 10)
	for i := range items {
		items[i] = enrichedPostListJSON{
			PostListJSON: post.PostListJSON{
				ID:            uuid.Must(uuid.NewV7()).String(),
				OID:           uuid.Must(uuid.NewV7()).String(),
				UserID:        &ownerStr,
				Title:         fmt.Sprintf("Benchmark Post Title %d", i),
				Description:   strings.Repeat("Fast precompressed L1/L2 cached blog post summary text. ", 6),
				Slug:          fmt.Sprintf("benchmark-post-%d", i),
				Categories:    []string{"Go", "Valkey", "Performance"},
				DefaultLocale: "vi",
			},
		}
	}
	rawBody, err := apperr.MarshalJSONNoEscape(paginatedPostsResponse{
		Posts:       items,
		TotalPosts:  10,
		TotalPage:   1,
		CurrentPage: 1,
	})
	if err != nil {
		b.Fatal(err)
	}
	owners, ok := postcache.ExtractPostListOwners(rawBody)
	if !ok {
		b.Fatal("ExtractPostListOwners failed")
	}
	ownedPayload := postcache.NewOwnedCachedPayload(rawBody, "", owners)
	ownedPayload.Precompress()

	unownedPayload := postcache.NewCachedPayload(rawBody, "")
	unownedPayload.Precompress()

	b.Run("WithOwnerMetaFastPath", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "/api/posts?pageNumber=1&pageSize=10", nil)
		req.Header.Set("Accept-Encoding", "br")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rec := httptest.NewRecorder()
			if appErr := servePostsListPayload(rec, req, ownedPayload, &otherViewer, apperr.CacheControlPrivateNoStore); appErr != nil {
				b.Fatal(appErr)
			}
		}
	})

	b.Run("WithoutOwnerMetaLegacyFallback", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "/api/posts?pageNumber=1&pageSize=10", nil)
		req.Header.Set("Accept-Encoding", "br")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rec := httptest.NewRecorder()
			if appErr := servePostsListPayload(rec, req, unownedPayload, &otherViewer, apperr.CacheControlPrivateNoStore); appErr != nil {
				b.Fatal(appErr)
			}
		}
	})
}
