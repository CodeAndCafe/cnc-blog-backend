package post

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

func TestPostCreateAndReadJSONExactKeyOrder(t *testing.T) {
	dt := time.UnixMilli(1764694766000).UTC()
	postUUID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440011")
	userUUID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440001")

	doc := PostDoc{
		ID:            postUUID,
		UserID:        &userUUID,
		Title:         "T",
		Content:       "C",
		Description:   "D",
		Image:         "I",
		Categories:    []string{"Rust"},
		Slug:          "t",
		DefaultLocale: DefaultPostLocale,
		Translations:  PostTranslations{},
		Deleted:       false,
		DeletedAt:     nil,
		CreatedAt:     dt,
		UpdatedAt:     dt,
		Version:       0,
	}

	cb, err := apperr.MarshalJSONNoEscape(doc.ToCreateJSON())
	if err != nil {
		t.Fatal(err)
	}
	wantCreate := `{"user_id":"550e8400-e29b-41d4-a716-446655440001","title":"T","content":"C","description":"D","image":"I","categories":["Rust"],"id":"550e8400-e29b-41d4-a716-446655440011","_id":"550e8400-e29b-41d4-a716-446655440011","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"t","post_id":"550e8400-e29b-41d4-a716-446655440011","defaultLocale":"vi","availableLocales":["vi"],"translations":{"vi":{"title":"T","description":"D","content":"C"}},"__v":0}`
	if string(cb) != wantCreate {
		t.Fatalf("create:\ngot:  %s\nwant: %s", cb, wantCreate)
	}

	rb, err := apperr.MarshalJSONNoEscape(doc.ToReadJSON())
	if err != nil {
		t.Fatal(err)
	}
	wantRead := `{"id":"550e8400-e29b-41d4-a716-446655440011","_id":"550e8400-e29b-41d4-a716-446655440011","user_id":"550e8400-e29b-41d4-a716-446655440001","title":"T","content":"C","description":"D","image":"I","categories":["Rust"],"deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"t","post_id":"550e8400-e29b-41d4-a716-446655440011","defaultLocale":"vi","availableLocales":["vi"],"translations":{"vi":{"title":"T","description":"D","content":"C"}},"__v":0}`
	if string(rb) != wantRead {
		t.Fatalf("read:\ngot:  %s\nwant: %s", rb, wantRead)
	}

	delDoc := doc
	delDoc.Deleted = true
	delDoc.DeletedAt = &dt
	dbBytes, err := apperr.MarshalJSONNoEscape(delDoc.ToReadJSON())
	if err != nil {
		t.Fatal(err)
	}
	wantDel := `{"id":"550e8400-e29b-41d4-a716-446655440011","_id":"550e8400-e29b-41d4-a716-446655440011","user_id":"550e8400-e29b-41d4-a716-446655440001","title":"T","content":"C","description":"D","image":"I","categories":["Rust"],"deleted":true,"deletedAt":"2025-12-02T16:59:26.000Z","createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"t","post_id":"550e8400-e29b-41d4-a716-446655440011","defaultLocale":"vi","availableLocales":["vi"],"translations":{"vi":{"title":"T","description":"D","content":"C"}},"__v":0}`
	if string(dbBytes) != wantDel {
		t.Fatalf("deleted:\ngot:  %s\nwant: %s", dbBytes, wantDel)
	}

	// Nil categories serialize as [] not null.
	nilCat := doc
	nilCat.Categories = nil
	if len(nilCat.ToReadJSON().Categories) != 0 || nilCat.ToReadJSON().Categories == nil {
		t.Fatal("expected non-nil empty categories slice")
	}
}

func TestListJSONOmitsContentAndSummaryPreservesLocales(t *testing.T) {
	dt := time.UnixMilli(1764694766000).UTC()
	uid := uuid.MustParse("00000000-0000-0000-0000-000000002222")
	doc := PostDoc{
		ID:            uuid.MustParse("00000000-0000-0000-0000-000000001111"),
		UserID:        &uid,
		Title:         "Nhập môn Rust",
		Content:       "<p>Nội dung tiếng Việt</p>",
		Description:   "Hướng dẫn cơ bản",
		Image:         "https://example.com/rust.png",
		Categories:    []string{"Rust"},
		Slug:          "nhap-mon-rust",
		DefaultLocale: "vi",
		Translations: PostTranslations{
			"ja": {Title: "Rust入門", Description: "初心者向けガイド", Content: "<p>日本語の本文</p>"},
			"en": {Title: "Rust Intro", Description: "Beginner guide", Content: "<p>English body</p>"},
			"vi": {Title: "Nhập môn Rust", Description: "Hướng dẫn cơ bản", Content: "<p>Nội dung tiếng Việt</p>"},
		},
		CreatedAt: dt,
		UpdatedAt: dt,
		Version:   1,
	}
	if !slices.Equal(doc.AvailableLocales(), []string{"vi", "en", "ja"}) {
		t.Fatalf("available = %v", doc.AvailableLocales())
	}

	read := doc.ToReadJSON()
	if read.Translations["en"].Content != "<p>English body</p>" {
		t.Fatalf("read en = %+v", read.Translations["en"])
	}

	list := doc.ToListJSON()
	if list.Content != "" || !slices.Equal(list.AvailableLocales, []string{"vi", "en", "ja"}) {
		t.Fatalf("list = %+v", list)
	}
	rawList, _ := apperr.MarshalJSONNoEscape(list)
	var parsed map[string]any
	_ = json.Unmarshal(rawList, &parsed)
	trs := parsed["translations"].(map[string]any)
	for _, loc := range []string{"vi", "en", "ja"} {
		entry := trs[loc].(map[string]any)
		if _, hasContent := entry["content"]; hasContent {
			t.Errorf("list translation %s must omit content", loc)
		}
	}

	summaryTr := DecodeSummaryTranslationsJSON(map[string]any{
		"vi": map[string]any{"title": "Nhập môn Rust", "description": "Hướng dẫn cơ bản"},
		"en": map[string]any{"title": "Rust Intro", "description": "Beginner guide"},
		"ja": map[string]any{"title": "Rust入門", "description": "初心者向けガイド"},
	})
	summaryDoc := doc
	summaryDoc.Content = ""
	summaryDoc.Translations = summaryTr
	summaryList := summaryDoc.ToListJSON()
	if summaryList.Content != "" || !slices.Equal(summaryList.AvailableLocales, []string{"vi", "en", "ja"}) || summaryList.Translations["en"].Title != "Rust Intro" {
		t.Fatalf("summaryList = %+v", summaryList)
	}
}

func TestDecodeTranslationsAndLegacySynthesis(t *testing.T) {
	if len(DecodeTranslationsJSON(map[string]any{})) != 0 ||
		len(DecodeTranslationsJSON(nil)) != 0 ||
		len(DecodeTranslationsJSON([]any{"unexpected"})) != 0 {
		t.Fatal("expected empty on malformed")
	}

	decoded := DecodeTranslationsJSON(map[string]any{
		"EN": map[string]any{"title": "English", "description": "Summary", "content": "<p>Body</p>"},
		"fr": map[string]any{"title": "French", "description": "Ignored", "content": "<p>Ignored</p>"},
		"ja": "malformed-string",
		"vi": map[string]any{"title": "", "description": "Empty", "content": ""},
	})
	if len(decoded) != 1 || decoded["en"] != (PostTranslation{Title: "English", Description: "Summary", Content: "<p>Body</p>"}) {
		t.Fatalf("decoded = %+v", decoded)
	}

	legacy := PostDoc{
		ID:            uuid.MustParse("00000000-0000-0000-0000-000000003333"),
		Title:         "Legacy Title",
		Content:       "<p>Legacy Content</p>",
		Description:   "Legacy Desc",
		Slug:          "legacy-title",
		DefaultLocale: "unknown",
	}
	if legacy.EffectiveDefaultLocale() != "vi" || !slices.Equal(legacy.AvailableLocales(), []string{"vi"}) {
		t.Fatalf("legacy = %s %v", legacy.EffectiveDefaultLocale(), legacy.AvailableLocales())
	}
	if legacy.EffectiveTranslations()["vi"].Title != "Legacy Title" {
		t.Fatalf("legacy tr = %+v", legacy.EffectiveTranslations())
	}
}

func TestPostMetaAndEmptyLookupShortCircuit(t *testing.T) {
	ctx := context.Background()
	pool, err := db.CreateLazyPool(ctx, "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if meta, appErr := FindMetaActiveByIDOrSlug(ctx, pool, "   "); appErr != nil || meta != nil {
		t.Fatalf("meta blank = (%v, %v)", meta, appErr)
	}
	if list, appErr := ListActiveSummaries(ctx, pool, &LimitOffset{Limit: 0, Offset: 0}); appErr != nil || list == nil || len(list) != 0 {
		t.Fatalf("limit 0 = (%#v, %v)", list, appErr)
	}
}

func TestDistinctMatchingCategoriesAndActiveCountLivePostgreSQL(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live post SQL test: %v", err)
	}
	conn, err := adminPool.Acquire(ctx)
	if err != nil {
		adminPool.Close()
		t.Skipf("skipping live post SQL test (DB unreachable): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_post_sql_%d", time.Now().UnixNano())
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

	now := time.Now().UTC().Truncate(time.Millisecond)
	p1 := PostDoc{ID: base.GenerateUUID(), Title: "Go Guide", Content: "C", Description: "D", Image: "I", Categories: []string{"Go", "Docker"}, Slug: "go-guide", DefaultLocale: "vi", CreatedAt: now.Add(-2 * time.Minute), UpdatedAt: now}
	p2 := PostDoc{ID: base.GenerateUUID(), Title: "Rust Guide", Content: "C", Description: "D", Image: "I", Categories: []string{"Rust", "Systems"}, Slug: "rust-guide", DefaultLocale: "vi", CreatedAt: now.Add(-1 * time.Minute), UpdatedAt: now}
	p3 := PostDoc{ID: base.GenerateUUID(), Title: "Deleted Post", Content: "C", Description: "D", Image: "I", Categories: []string{"RustLegacy"}, Slug: "deleted-post", DefaultLocale: "vi", Deleted: true, CreatedAt: now, UpdatedAt: now}
	for _, p := range []*PostDoc{&p1, &p2, &p3} {
		if appErr := p.Insert(ctx, pool); appErr != nil {
			t.Fatalf("insert %s: %v", p.Slug, appErr)
		}
	}

	// Plain literal search excludes deleted posts and returns all categories of matching active posts.
	cats, appErr := DistinctMatchingCategories(ctx, pool, "rust")
	if appErr != nil || !slices.Equal(cats, []string{"Rust", "Systems"}) {
		t.Fatalf("DistinctMatchingCategories(rust) = (%v, %v), want [Rust Systems]", cats, appErr)
	}
	// Regex with alternation (no anchors).
	catsOr, appErr := DistinctMatchingCategories(ctx, pool, "go|rust")
	if appErr != nil || !slices.Equal(catsOr, []string{"Docker", "Go", "Rust", "Systems"}) {
		t.Fatalf("DistinctMatchingCategories(go|rust) = (%v, %v)", catsOr, appErr)
	}
	// Regex with anchors.
	catsAnchor, appErr := DistinctMatchingCategories(ctx, pool, "^Rust$")
	if appErr != nil || !slices.Equal(catsAnchor, []string{"Rust", "Systems"}) {
		t.Fatalf("DistinctMatchingCategories(^Rust$) = (%v, %v)", catsAnchor, appErr)
	}

	// Paginated active summaries returns exact active_row_counts total (2, excluding p3).
	rows, total, appErr := ListActiveSummariesWithAuthorPage(ctx, pool, 1, 0)
	if appErr != nil || len(rows) != 1 || total != 2 {
		t.Fatalf("ListActiveSummariesWithAuthorPage = (len=%d, total=%d, err=%v), want (1, 2, nil)", len(rows), total, appErr)
	}
}
