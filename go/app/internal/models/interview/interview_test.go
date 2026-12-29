package interview

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

func sampleDoc(isAnon bool) InterviewDoc {
	now := time.Now().UTC()
	uid := uuid.MustParse("00000000-0000-0000-0000-000000000007")
	return InterviewDoc{
		ID:              uuid.MustParse("00000000-0000-0000-0000-0000000003e7"),
		UserID:          &uid,
		AuthorUsername:  "hieulm",
		AuthorFullName:  "Hiếu Lương Minh",
		AuthorAvatarURL: "https://example.com/avatar.png",
		IsAnonymous:     isAnon,
		Company:         "CNC Studio",
		Role:            "Rust Engineer",
		Level:           "Senior",
		Location:        "Hà Nội",
		InterviewDate:   "2026-12",
		Difficulty:      "Hard",
		Outcome:         "Offer",
		RoundsSummary:   "3 rounds",
		Questions:       []InterviewQuestionItem{{Question: "Explain lifetimes", AnswerHint: "Borrow checker regions"}},
		Content:         "<p>Great process</p>",
		Tips:            "Practice async Rust",
		SalaryRange:     "50M+",
		Tags:            []string{"Rust"},
		Slug:            "cnc-studio-rust-engineer-a1b2c3d4",
		HelpfulUserIDs:  []uuid.UUID{uuid.MustParse("00000000-0000-0000-0000-000000000001"), uid},
		CreatedAt:       now,
		UpdatedAt:       now,
	}
}

func TestAnonymousMasking(t *testing.T) {
	owner := uuid.MustParse("00000000-0000-0000-0000-000000000007")
	other := uuid.MustParse("00000000-0000-0000-0000-00000000002a")
	anon := sampleDoc(true)
	ov := anon.ToViewJSON(owner)
	if !ov.IsOwner || !ov.HasMarkedHelpful || ov.HelpfulCount != 2 || !ov.Author.IsAnonymous || ov.Author.Username != "" || ov.Author.FullName != "Thành viên ẩn danh" || ov.Author.AvatarURL != "" {
		t.Fatalf("owner view = %+v", ov)
	}
	xv := anon.ToViewJSON(other)
	if xv.IsOwner || xv.HasMarkedHelpful || xv.Author.Username != "" {
		t.Fatalf("other view = %+v", xv)
	}
	pubDoc := sampleDoc(false)
	pub := pubDoc.ToViewJSON(other)
	if pub.Author.IsAnonymous || pub.Author.Username != "hieulm" || pub.Author.FullName != "Hiếu Lương Minh" {
		t.Fatalf("public view = %+v", pub)
	}
}

func TestValidateAndSanitizeInput(t *testing.T) {
	if _, err := ValidateAndSanitizeInput(CreateInterviewInput{Company: "   ", Role: "Dev", Content: "Details"}); err == nil || err.StatusCode() != 400 {
		t.Fatalf("expected 400, got %v", err)
	}
	v, err := ValidateAndSanitizeInput(CreateInterviewInput{
		Company:     "  TechCorp  ",
		Role:        "  Rust Dev ",
		Level:       "senior",
		Difficulty:  "HARD",
		Outcome:     "invalid",
		Content:     "<p>Good</p><script>alert(1)</script><img src=x onerror=alert(2)>",
		Tips:        "Read docs <svg/onload=alert(3)>",
		Questions:   []InterviewQuestionItem{{Question: "What is Pin?", AnswerHint: "Futures"}, {Question: "   ", AnswerHint: "Ignored"}},
		Tags:        []string{"Rust", "rust", "Axum"},
		IsAnonymous: true,
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if v.Company != "TechCorp" || v.Role != "Rust Dev" || v.Level != "Senior" || v.Difficulty != "Hard" || v.Outcome != "Offer" || !v.IsAnonymous {
		t.Fatalf("v = %+v", v)
	}
	if strings.Contains(strings.ToLower(v.Content), "<script") || strings.Contains(strings.ToLower(v.Content), "onerror") || strings.Contains(strings.ToLower(v.Tips), "<svg") {
		t.Fatalf("xss left: content=%q tips=%q", v.Content, v.Tips)
	}
	if len(v.Questions) != 1 || !slices.Equal(v.Tags, []string{"Rust", "Axum"}) {
		t.Fatalf("qs/tags = %+v %v", v.Questions, v.Tags)
	}
}

func TestListFilteredAndComputeStatsLivePostgreSQL(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live interview SQL test: %v", err)
	}
	conn, err := adminPool.Acquire(ctx)
	if err != nil {
		adminPool.Close()
		t.Skipf("skipping live interview SQL test (DB unreachable): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_iv_sql_%d", time.Now().UnixNano())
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

	u1 := base.GenerateUUID()
	u2 := base.GenerateUUID()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, email, full_name, email_verified) VALUES ($1, 'iv_u1', 'iv1@test.local', 'IV One', TRUE), ($2, 'iv_u2', 'iv2@test.local', 'IV Two', TRUE)`, u1, u2); err != nil {
		t.Fatalf("seed users: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	d1 := InterviewDoc{
		ID: base.GenerateUUID(), UserID: &u1, AuthorUsername: "iv_u1", AuthorFullName: "IV One",
		Company: "CNC Studio", Role: "Backend Go", Level: "Senior", Location: "Hanoi",
		Difficulty: "Hard", Outcome: "Offer", RoundsSummary: "3 rounds",
		Questions: []InterviewQuestionItem{{Question: "Explain Kubernetes scheduling", AnswerHint: "Filters"}},
		Content:   "Deep system design discussion", Tips: "Study concurrency",
		Tags: []string{"Go", "Distributed"}, Slug: "cnc-go-1",
		HelpfulUserIDs: []uuid.UUID{u2}, CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now,
	}
	d2 := InterviewDoc{
		ID: base.GenerateUUID(), UserID: &u2, AuthorUsername: "iv_u2", AuthorFullName: "IV Two",
		Company: "cnc studio", Role: "Frontend React", Level: "Mid-Level", Location: "HCMC",
		Difficulty: "Medium", Outcome: "Passed", RoundsSummary: "2 rounds",
		Questions: []InterviewQuestionItem{{Question: "React fiber reconciliation", AnswerHint: "Tree diff"}},
		Content:   "UI architecture and performance", Tips: "Know hooks",
		Tags: []string{"React", "TypeScript"}, Slug: "cnc-react-2",
		HelpfulUserIDs: []uuid.UUID{u1, u2}, CreatedAt: now.Add(-1 * time.Hour), UpdatedAt: now,
	}
	d3 := InterviewDoc{
		ID: base.GenerateUUID(), UserID: &u2, AuthorUsername: "iv_u2", AuthorFullName: "IV Two",
		Company: "Acme Corp", Role: "SRE", Level: "Junior", Location: "Remote",
		Difficulty: "Easy", Outcome: "Rejected", RoundsSummary: "1 round",
		Questions: []InterviewQuestionItem{{Question: "Linux networking", AnswerHint: "TCP"}},
		Content:   "Basic Linux ops", Tips: "Practice bash",
		Tags: []string{"Linux"}, Slug: "acme-sre-3",
		HelpfulUserIDs: []uuid.UUID{}, CreatedAt: now, UpdatedAt: now,
	}
	for _, doc := range []*InterviewDoc{&d1, &d2, &d3} {
		if appErr := doc.Insert(ctx, pool); appErr != nil {
			t.Fatalf("insert %s: %v", doc.Slug, appErr)
		}
	}

	stats, appErr := ComputeStats(ctx, pool)
	if appErr != nil || stats.Total != 3 || stats.CompaniesCount != 2 || stats.OfferRate != 66 {
		t.Fatalf("ComputeStats = (%+v, %v), want total=3 companies=2 offerRate=66", stats, appErr)
	}

	// Search inside JSONB questions[].question (case-insensitive).
	byQ, appErr := ListFiltered(ctx, pool, InterviewFilterOptions{Search: "kubernetes", Limit: 50})
	if appErr != nil || len(byQ) != 1 || byQ[0].ID != d1.ID {
		t.Fatalf("search kubernetes = (%d, %v)", len(byQ), appErr)
	}

	// Sort helpful puts d2 (2 helpful) before d1 (1 helpful) before d3 (0 helpful).
	byHelpful, appErr := ListFiltered(ctx, pool, InterviewFilterOptions{SortMode: "helpful", Limit: 50})
	if appErr != nil || len(byHelpful) != 3 || byHelpful[0].ID != d2.ID || byHelpful[1].ID != d1.ID || byHelpful[2].ID != d3.ID {
		t.Fatalf("sort helpful order mismatch: got %v err=%v", len(byHelpful), appErr)
	}

	// Sort mine filters to u1 only.
	byMine, appErr := ListFiltered(ctx, pool, InterviewFilterOptions{SortMode: "mine", MineUserID: &u1, Limit: 50})
	if appErr != nil || len(byMine) != 1 || byMine[0].ID != d1.ID {
		t.Fatalf("sort mine = (%d, %v)", len(byMine), appErr)
	}

	// Tag + difficulty + pagination.
	byTag, appErr := ListFiltered(ctx, pool, InterviewFilterOptions{Tag: "typescript", Difficulty: "medium", Limit: 10})
	if appErr != nil || len(byTag) != 1 || byTag[0].ID != d2.ID {
		t.Fatalf("tag+difficulty = (%d, %v)", len(byTag), appErr)
	}
	paged, appErr := ListFiltered(ctx, pool, InterviewFilterOptions{Limit: 1, Offset: 1})
	if appErr != nil || len(paged) != 1 || paged[0].ID != d2.ID {
		t.Fatalf("limit=1 offset=1 = (%+v, %v), want d2", paged, appErr)
	}
}
