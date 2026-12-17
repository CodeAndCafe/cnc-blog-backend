package comment

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

func strPtr(s string) *string        { return &s }
func uuidPtr(u uuid.UUID) *uuid.UUID { return &u }

func TestSanitizeCommentContent(t *testing.T) {
	cleaned, err := SanitizeCommentContent("  <script>alert(1)</script>\r\nXin chào @hieulm!\x00\x07\nDòng 2  ")
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(cleaned, "<>\x00\x07") || !strings.Contains(cleaned, "\nXin chào @hieulm!\nDòng 2") {
		t.Fatalf("cleaned = %q", cleaned)
	}
	for _, bad := range []string{"", "   \n\t  ", "<<<>>>", "\x00\x01\x02"} {
		if _, err := SanitizeCommentContent(bad); err == nil || err.StatusCode() != 400 {
			t.Errorf("expected 400 for %q, got %v", bad, err)
		}
	}
	long := strings.Repeat("ệ", 4500)
	capped, err := SanitizeCommentContent(long)
	if err != nil || utf8.RuneCountInString(capped) != MaxCommentChars {
		t.Fatalf("capped runes = %d err=%v", utf8.RuneCountInString(capped), err)
	}
}

func TestExtractMentionedUsernames(t *testing.T) {
	found := ExtractMentionedUsernames("Chào @hieulm, cảm ơn @HieuLM và @alice.dev-1! Liên hệ test@example.com hoặc (@bob_99).")
	want := []string{"hieulm", "alice.dev-1", "bob_99"}
	if !slices.Equal(found, want) {
		t.Fatalf("found = %v, want %v", found, want)
	}
	if empty := ExtractMentionedUsernames("No mentions here @ or @."); empty == nil || len(empty) != 0 {
		t.Fatalf("empty = %#v", empty)
	}
	var parts []string
	for i := 1; i <= 30; i++ {
		parts = append(parts, fmt.Sprintf("@user%d", i))
	}
	limited := ExtractMentionedUsernames(strings.Join(parts, " "))
	if len(limited) != MaxMentions || limited[0] != "user1" || limited[19] != "user20" {
		t.Fatalf("limited = len %d %v", len(limited), limited)
	}
}

func TestBuildCommentTree(t *testing.T) {
	postID := uuid.MustParse("00000000-0000-0000-0000-00000000000a")
	u1 := uuid.MustParse("00000000-0000-0000-0000-000000000065")
	u2 := uuid.MustParse("00000000-0000-0000-0000-000000000066")
	rootA := uuid.MustParse("00000000-0000-0000-0000-0000000003e9")
	rootB := uuid.MustParse("00000000-0000-0000-0000-0000000003ea")
	reply1 := uuid.MustParse("00000000-0000-0000-0000-0000000007d1")
	reply2 := uuid.MustParse("00000000-0000-0000-0000-0000000007d2")

	mk := func(id, uid uuid.UUID, parent, replyTo, replyUID *uuid.UUID, rName, rFull *string, ms int64) CommentDoc {
		dt := time.UnixMilli(ms).UTC()
		return CommentDoc{
			ID: id, PostID: postID, PostSlug: "rust-realtime-guide", UserID: uid,
			AuthorUsername: "hieulm", AuthorFullName: "Hiếu Lương Minh", AuthorAvatarURL: "https://example.com/h.png",
			ParentID: parent, ReplyToCommentID: replyTo, ReplyToUserID: replyUID, ReplyToUsername: rName, ReplyToFullName: rFull,
			Content: "Hello", CreatedAt: dt, UpdatedAt: dt,
		}
	}
	r2 := mk(reply2, u1, uuidPtr(rootA), uuidPtr(reply1), uuidPtr(u2), strPtr("alice"), strPtr("Alice Nguyen"), 4000)
	r2.LikeUserIDs = []uuid.UUID{u2}
	r1 := mk(reply1, u2, uuidPtr(rootA), uuidPtr(rootA), uuidPtr(u1), strPtr("hieulm"), strPtr("Hiếu Lương Minh"), 3000)
	b := mk(rootB, u2, nil, nil, nil, nil, nil, 2000)
	a := mk(rootA, u1, nil, nil, nil, nil, nil, 1000)

	tree := BuildCommentTree([]CommentDoc{r2, b, r1, a}, &u2)
	if len(tree) != 2 || tree[0].ID != rootA || tree[0].IsOwner || len(tree[0].Replies) != 2 {
		t.Fatalf("tree = %+v", tree)
	}
	if tree[0].Replies[0].ID != reply1 || !tree[0].Replies[0].IsOwner || tree[0].Replies[0].ReplyToUser.Username != "hieulm" {
		t.Fatalf("reply0 = %+v", tree[0].Replies[0])
	}
	if tree[0].Replies[1].ID != reply2 || !tree[0].Replies[1].HasLiked || tree[0].Replies[1].LikeCount != 1 {
		t.Fatalf("reply1 = %+v", tree[0].Replies[1])
	}
	if tree[1].ID != rootB || tree[1].Replies == nil || len(tree[1].Replies) != 0 {
		t.Fatalf("rootB = %+v", tree[1])
	}
}
