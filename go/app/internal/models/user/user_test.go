package user

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

func openIsolatedUserSchemaPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live PostgreSQL user model test (pool config): %v", err)
	}
	conn, err := adminPool.Acquire(ctx)
	if err != nil {
		adminPool.Close()
		t.Skipf("skipping live PostgreSQL user model test (DB unreachable): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_user_model_%d", time.Now().UnixNano())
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
		t.Fatalf("EnsureSchema failed: %v", err)
	}
	conn.Release()

	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	scopedPool, err := db.CreateLazyPool(ctx, dbURL+sep+"search_path="+tmpSchema)
	if err != nil {
		adminPool.Close()
		t.Fatalf("scoped pool failed: %v", err)
	}

	t.Cleanup(func() {
		scopedPool.Close()
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = adminPool.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
		adminPool.Close()
	})

	return scopedPool
}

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

func TestEmailVerificationLifecycleSearchDirectoryAndAntiSquatting(t *testing.T) {
	pool := openIsolatedUserSchemaPool(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	verifiedAt := now.Add(-1 * time.Hour)
	pwHash := "$2b$10$examplehashvalue"
	local := "local"

	viewer := UserDoc{
		ID:              base.GenerateUUID(),
		Username:        "viewer_user",
		Email:           "viewer@example.com",
		Password:        &pwHash,
		FullName:        "Viewer User",
		AuthProvider:    &local,
		EmailVerified:   true,
		EmailVerifiedAt: &verifiedAt,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if appErr := viewer.Insert(ctx, pool); appErr != nil {
		t.Fatalf("insert viewer: %v", appErr)
	}

	verifiedPeer := UserDoc{
		ID:              base.GenerateUUID(),
		Username:        "verified_peer",
		Email:           "verified@example.com",
		Password:        &pwHash,
		FullName:        "Verified Peer",
		AuthProvider:    &local,
		EmailVerified:   true,
		EmailVerifiedAt: &verifiedAt,
		CreatedAt:       now.Add(-48 * time.Hour),
		UpdatedAt:       now,
	}
	if appErr := verifiedPeer.Insert(ctx, pool); appErr != nil {
		t.Fatalf("insert verifiedPeer: %v", appErr)
	}

	unverifiedPeer := UserDoc{
		ID:              base.GenerateUUID(),
		Username:        "pending_peer",
		Email:           "pending@example.com",
		Password:        &pwHash,
		FullName:        "Pending Peer",
		AuthProvider:    &local,
		EmailVerified:   false,
		EmailVerifiedAt: nil,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if appErr := unverifiedPeer.Insert(ctx, pool); appErr != nil {
		t.Fatalf("insert unverifiedPeer: %v", appErr)
	}

	// 1. SearchDirectory excludes unverified users (both unfiltered and filtered).
	dirAll, appErr := SearchDirectory(ctx, pool, viewer.ID, nil, 50)
	if appErr != nil {
		t.Fatalf("SearchDirectory all: %v", appErr)
	}
	if len(dirAll) != 1 || dirAll[0].ID != verifiedPeer.ID {
		t.Fatalf("SearchDirectory all expected only verifiedPeer, got %+v", dirAll)
	}
	qPending := "pending"
	dirFiltered, appErr := SearchDirectory(ctx, pool, viewer.ID, &qPending, 50)
	if appErr != nil {
		t.Fatalf("SearchDirectory filtered: %v", appErr)
	}
	if len(dirFiltered) != 0 {
		t.Fatalf("SearchDirectory filtered expected empty for unverified user, got %+v", dirFiltered)
	}

	// 2. Password reset token cannot be consumed for an unverified user.
	if appErr := CreatePasswordResetToken(ctx, pool, unverifiedPeer.ID, "pw_hash_unverified", now.Add(30*time.Minute)); appErr != nil {
		t.Fatalf("CreatePasswordResetToken: %v", appErr)
	}
	if uid, appErr := ConsumePasswordResetToken(ctx, pool, "pw_hash_unverified", now); appErr != nil || uid != uuid.Nil {
		t.Fatalf("expected unverified password reset token rejected, got uid=%s err=%v", uid, appErr)
	}

	// 3. Create verification token #1, then issue token #2 (invalidates #1).
	if appErr := CreateEmailVerificationToken(ctx, pool, unverifiedPeer.ID, "tok_hash_1", now.Add(24*time.Hour)); appErr != nil {
		t.Fatalf("CreateEmailVerificationToken #1: %v", appErr)
	}
	if appErr := CreateEmailVerificationToken(ctx, pool, unverifiedPeer.ID, "tok_hash_2", now.Add(24*time.Hour)); appErr != nil {
		t.Fatalf("CreateEmailVerificationToken #2: %v", appErr)
	}
	if got, appErr := ConsumeEmailVerificationTokenAndActivateUser(ctx, pool, "tok_hash_1", now); appErr != nil || got != nil {
		t.Fatalf("expected superseded token #1 rejected, got (%+v, %v)", got, appErr)
	}

	// Expired token check (now after expires_at).
	if got, appErr := ConsumeEmailVerificationTokenAndActivateUser(ctx, pool, "tok_hash_2", now.Add(25*time.Hour)); appErr != nil || got != nil {
		t.Fatalf("expected expired token rejected, got (%+v, %v)", got, appErr)
	}

	// Valid consumption activates user and returns updated UserDoc.
	activateTime := now.Add(5 * time.Minute)
	activated, appErr := ConsumeEmailVerificationTokenAndActivateUser(ctx, pool, "tok_hash_2", activateTime)
	if appErr != nil || activated == nil {
		t.Fatalf("expected token #2 activation success, got (%+v, %v)", activated, appErr)
	}
	if !activated.EmailVerified || activated.EmailVerifiedAt == nil || !activated.EmailVerifiedAt.Equal(activateTime) {
		t.Fatalf("unexpected activated user fields: verified=%v at=%v", activated.EmailVerified, activated.EmailVerifiedAt)
	}

	// Second consumption of same token fails (single-use).
	if again, appErr := ConsumeEmailVerificationTokenAndActivateUser(ctx, pool, "tok_hash_2", activateTime.Add(time.Second)); appErr != nil || again != nil {
		t.Fatalf("expected second token use rejected, got (%+v, %v)", again, appErr)
	}

	// Activated user now appears in SearchDirectory.
	dirAfter, appErr := SearchDirectory(ctx, pool, viewer.ID, &qPending, 50)
	if appErr != nil || len(dirAfter) != 1 || dirAfter[0].ID != unverifiedPeer.ID {
		t.Fatalf("expected activated user in SearchDirectory, got (%+v, %v)", dirAfter, appErr)
	}

	// 4. Anti-squatting cleanup deletes only expired (>24h) unverified users.
	oldUnverified := UserDoc{
		ID:            base.GenerateUUID(),
		Username:      "squatter_old",
		Email:         "squatter_old@example.com",
		Password:      &pwHash,
		FullName:      "Old Squatter",
		AuthProvider:  &local,
		EmailVerified: false,
		CreatedAt:     now.Add(-25 * time.Hour),
		UpdatedAt:     now.Add(-25 * time.Hour),
	}
	if appErr := oldUnverified.Insert(ctx, pool); appErr != nil {
		t.Fatalf("insert oldUnverified: %v", appErr)
	}
	freshUnverified := UserDoc{
		ID:            base.GenerateUUID(),
		Username:      "squatter_fresh",
		Email:         "squatter_fresh@example.com",
		Password:      &pwHash,
		FullName:      "Fresh Squatter",
		AuthProvider:  &local,
		EmailVerified: false,
		CreatedAt:     now.Add(-2 * time.Hour),
		UpdatedAt:     now.Add(-2 * time.Hour),
	}
	if appErr := freshUnverified.Insert(ctx, pool); appErr != nil {
		t.Fatalf("insert freshUnverified: %v", appErr)
	}

	cutoff := now.Add(-24 * time.Hour)
	// Verified old user must NOT be deleted.
	if deleted, appErr := DeleteExpiredUnverifiedUserByUsernameOrEmail(ctx, pool, verifiedPeer.Username, verifiedPeer.Email, cutoff); appErr != nil || deleted != 0 {
		t.Fatalf("verified user must not be deleted: deleted=%d err=%v", deleted, appErr)
	}
	// Fresh unverified user (<24h) must NOT be deleted.
	if deleted, appErr := DeleteExpiredUnverifiedUserByUsernameOrEmail(ctx, pool, freshUnverified.Username, freshUnverified.Email, cutoff); appErr != nil || deleted != 0 {
		t.Fatalf("fresh unverified user must not be deleted: deleted=%d err=%v", deleted, appErr)
	}
	// Expired unverified user (>24h) MUST be deleted (case-insensitive).
	if deleted, appErr := DeleteExpiredUnverifiedUserByUsernameOrEmail(ctx, pool, "SQUATTER_OLD", "other@example.com", cutoff); appErr != nil || deleted != 1 {
		t.Fatalf("expired unverified user must be deleted: deleted=%d err=%v", deleted, appErr)
	}

	// 5. UpgradeUnverifiedUserToSSO clears local password, marks email_verified=TRUE, and invalidates pending tokens.
	if appErr := CreateEmailVerificationToken(ctx, pool, freshUnverified.ID, "sso_pending_tok", now.Add(24*time.Hour)); appErr != nil {
		t.Fatalf("CreateEmailVerificationToken for SSO test: %v", appErr)
	}
	if appErr := UpgradeUnverifiedUserToSSO(ctx, pool, freshUnverified.ID, "Real SSO Owner", "rauthy", "sub-real-1"); appErr != nil {
		t.Fatalf("UpgradeUnverifiedUserToSSO: %v", appErr)
	}
	upgraded, appErr := FindByID(ctx, pool, freshUnverified.ID)
	if appErr != nil || upgraded == nil {
		t.Fatalf("FindByID upgraded: (%+v, %v)", upgraded, appErr)
	}
	if !upgraded.EmailVerified || upgraded.EmailVerifiedAt == nil || !upgraded.IsSSOUser || upgraded.Password != nil {
		t.Fatalf("upgraded SSO user must be verified with nil password: %+v", upgraded)
	}
	if got, appErr := ConsumeEmailVerificationTokenAndActivateUser(ctx, pool, "sso_pending_tok", now); appErr != nil || got != nil {
		t.Fatalf("pending verification token must be invalidated after SSO upgrade: (%+v, %v)", got, appErr)
	}
}

func TestSearchDirectoryOmitsPasswordAndUpdateProfileSyncLivePostgreSQL(t *testing.T) {
	pool := openIsolatedUserSchemaPool(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	verifiedAt := now.Add(-time.Hour)
	pwHash := "$2b$10$supersecretbcrypthashvalue"
	local := "local"
	avatarOld := "https://example.com/old.png"
	avatarNew := "https://example.com/new.png"

	viewer := UserDoc{
		ID:              base.GenerateUUID(),
		Username:        "dir_viewer",
		Email:           "dir_viewer@example.com",
		Password:        &pwHash,
		FullName:        "Dir Viewer",
		AuthProvider:    &local,
		EmailVerified:   true,
		EmailVerifiedAt: &verifiedAt,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if appErr := viewer.Insert(ctx, pool); appErr != nil {
		t.Fatalf("insert viewer: %v", appErr)
	}

	peer := UserDoc{
		ID:              base.GenerateUUID(),
		Username:        "trgm_alice",
		Email:           "trgm_alice@example.com",
		Password:        &pwHash,
		FullName:        "Alice Nguyen",
		AvatarImageURL:  &avatarOld,
		AuthProvider:    &local,
		EmailVerified:   true,
		EmailVerifiedAt: &verifiedAt,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if appErr := peer.Insert(ctx, pool); appErr != nil {
		t.Fatalf("insert peer: %v", appErr)
	}

	// SearchDirectory must NOT return bcrypt password hash.
	q := "alice"
	found, appErr := SearchDirectory(ctx, pool, viewer.ID, &q, 20)
	if appErr != nil || len(found) != 1 || found[0].ID != peer.ID {
		t.Fatalf("SearchDirectory(%q) = (%+v, %v)", q, found, appErr)
	}
	if found[0].Password != nil {
		t.Fatalf("SearchDirectory leaked password hash: %v", *found[0].Password)
	}

	// Seed a chat_messages and interviews row for peer with old profile fields.
	convID := base.GenerateUUID()
	if _, err := pool.Exec(ctx, `INSERT INTO chat_conversations (id, kind, title, creator_id) VALUES ($1, 'group', 'SyncGrp', $2)`, convID, peer.ID); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO chat_messages (conversation_id, sender_id, sender_username, sender_full_name, sender_avatar_url, content) VALUES ($1, $2, $3, 'Alice Nguyen', $4, 'hi')`, convID, peer.ID, peer.Username, avatarOld); err != nil {
		t.Fatalf("seed msg: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO interviews (user_id, author_username, author_full_name, author_avatar_url, company, role, content, slug) VALUES ($1, $2, 'Alice Nguyen', $3, 'CNC', 'Go', 'Great', 'sync-iv-1')`, peer.ID, peer.Username, avatarOld); err != nil {
		t.Fatalf("seed interview: %v", err)
	}

	// No-op UpdateProfileSyncClient (same fullName & avatar) succeeds cleanly without modifying denormalized snapshots.
	sameName := "Alice Nguyen"
	if appErr := UpdateProfileSyncClient(ctx, pool, peer.ID, &sameName, &avatarOld); appErr != nil {
		t.Fatalf("no-op UpdateProfileSyncClient: %v", appErr)
	}

	// Real update propagates both name and avatar across tables.
	newName := "Alice Tran"
	if appErr := UpdateProfileSyncClient(ctx, pool, peer.ID, &newName, &avatarNew); appErr != nil {
		t.Fatalf("real UpdateProfileSyncClient: %v", appErr)
	}

	var msgName, msgAvatar, ivName, ivAvatar string
	if err := pool.QueryRow(ctx, `SELECT sender_full_name, sender_avatar_url FROM chat_messages WHERE sender_id = $1`, peer.ID).Scan(&msgName, &msgAvatar); err != nil {
		t.Fatalf("query chat_messages: %v", err)
	}
	if msgName != newName || msgAvatar != avatarNew {
		t.Fatalf("chat_messages sync = (%q, %q), want (%q, %q)", msgName, msgAvatar, newName, avatarNew)
	}
	if err := pool.QueryRow(ctx, `SELECT author_full_name, author_avatar_url FROM interviews WHERE user_id = $1`, peer.ID).Scan(&ivName, &ivAvatar); err != nil {
		t.Fatalf("query interviews: %v", err)
	}
	if ivName != newName || ivAvatar != avatarNew {
		t.Fatalf("interviews sync = (%q, %q), want (%q, %q)", ivName, ivAvatar, newName, avatarNew)
	}
}
