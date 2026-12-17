package user

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
)

func TestSanitizeImageURL(t *testing.T) {
	if got := SanitizeImageURL("https://example.com/avatar.png"); got != "https://example.com/avatar.png" {
		t.Fatalf("got %q", got)
	}
	if got := SanitizeImageURL("  http://localhost:3001/images/pic.jpg  "); got != "http://localhost:3001/images/pic.jpg" {
		t.Fatalf("got %q", got)
	}
	if got := SanitizeImageURL("/images/hieulm.webp"); got != "/images/hieulm.webp" {
		t.Fatalf("got %q", got)
	}
	for _, rejected := range []string{
		"", "   ", "//evil.com/x.png", `/\evil.com/x.png`,
		"mailto:hieulm@example.com", "tel:+84901234567",
		"javascript:alert(1)", "JAVASCRIPT:alert(1)",
		"data:image/svg+xml,<svg/>", "ftp://example.com/a.png",
		"relative/path.png", "https://", "https://example.com/a.png\r\nX-Inject: 1",
	} {
		if got := SanitizeImageURL(rejected); got != "" {
			t.Errorf("expected rejection for %q, got %q", rejected, got)
		}
	}
}

func TestEscapeLikePattern(t *testing.T) {
	if got := EscapeLikePattern(`hieu_lm%\1`); got != `hieu\_lm\%\\1` {
		t.Fatalf("got %q", got)
	}
}

func TestEmptySliceShortCircuits(t *testing.T) {
	ctx := context.Background()
	pool, err := db.CreateLazyPool(ctx, "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if users, appErr := FindByIDs(ctx, pool, nil); appErr != nil || users == nil || len(users) != 0 {
		t.Fatalf("FindByIDs empty = (%#v, %v)", users, appErr)
	}
	if users, appErr := FindByUsernamesCaseInsensitive(ctx, pool, []string{"  "}); appErr != nil || users == nil || len(users) != 0 {
		t.Fatalf("FindByUsernamesCaseInsensitive blank = (%#v, %v)", users, appErr)
	}
	if m, appErr := TouchLastSeenAtBatchClient(ctx, pool, []uuid.UUID{}); appErr != nil || m == nil || len(m) != 0 {
		t.Fatalf("TouchLastSeenAtBatchClient empty = (%#v, %v)", m, appErr)
	}
	if m, appErr := ListLastSeenAtClient(ctx, pool, nil); appErr != nil || m == nil || len(m) != 0 {
		t.Fatalf("ListLastSeenAtClient empty = (%#v, %v)", m, appErr)
	}
}
