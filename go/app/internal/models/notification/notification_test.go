package notification

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

func TestMakeNotificationPreview(t *testing.T) {
	if got := MakeNotificationPreview("  Chào   @hieulm\n\nBài viết rất hay!  "); got != "Chào @hieulm Bài viết rất hay!" {
		t.Fatalf("got %q", got)
	}
	long := strings.Repeat("a", 200)
	preview := MakeNotificationPreview(long)
	if utf8.RuneCountInString(preview) != MaxPreviewChars+1 || !strings.HasSuffix(preview, "…") {
		t.Fatalf("preview len=%d %q", utf8.RuneCountInString(preview), preview)
	}
}

func TestNotificationViewJSON(t *testing.T) {
	dt := time.UnixMilli(1764694766000).UTC()
	doc := NotificationDoc{
		ID:              uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		RecipientUserID: uuid.MustParse("00000000-0000-0000-0000-000000000002"),
		ActorUserID:     uuid.MustParse("00000000-0000-0000-0000-000000000003"),
		ActorUsername:   "hieulm",
		ActorFullName:   "Hiếu Lương Minh",
		ActorAvatarURL:  "javascript:alert(1)",
		Kind:            "reply",
		PostID:          uuid.MustParse("00000000-0000-0000-0000-000000000004"),
		PostSlug:        "rust-sse",
		PostTitle:       "Rust SSE",
		CommentID:       uuid.MustParse("00000000-0000-0000-0000-000000000005"),
		Preview:         "@alice thanks!",
		IsRead:          false,
		CreatedAt:       dt,
	}
	view := doc.ToViewJSON()
	if view.Actor.FullName != "Hiếu Lương Minh" || view.Actor.AvatarURL != "" {
		t.Fatalf("actor = %+v", view.Actor)
	}
	raw, _ := json.Marshal(view)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["postSlug"] != "rust-sse" || m["postTitle"] != "Rust SSE" || m["isRead"] != false || m["createdAt"] != "2025-12-02T16:59:26.000Z" {
		t.Fatalf("json = %s", raw)
	}
}
