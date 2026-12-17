package interview

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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
