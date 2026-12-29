package chat

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

func openIsolatedChatSchemaPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live chat SQL test: %v", err)
	}
	conn, err := adminPool.Acquire(ctx)
	if err != nil {
		adminPool.Close()
		t.Skipf("skipping live chat SQL test (DB unreachable): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_chat_sql_%d", time.Now().UnixNano())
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
	return pool
}

func TestChatBulkInsertsLateralUnreadAndBatchHydrationLivePostgreSQL(t *testing.T) {
	pool := openIsolatedChatSchemaPool(t)
	ctx := context.Background()

	u1 := base.GenerateUUID()
	u2 := base.GenerateUUID()
	u3 := base.GenerateUUID()
	u4 := base.GenerateUUID()
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, username, email, full_name, email_verified) VALUES
		($1, 'alice', 'alice@c.local', 'Alice', TRUE),
		($2, 'bob', 'bob@c.local', 'Bob', TRUE),
		($3, 'carol', 'carol@c.local', 'Carol', TRUE),
		($4, 'dave', 'dave@c.local', 'Dave', TRUE)
	`, u1, u2, u3, u4); err != nil {
		t.Fatalf("seed users: %v", err)
	}

	// 1. CreateGroup bulk unnest insert + AddMembers bulk unnest insert.
	grpID, appErr := CreateGroup(ctx, pool, u1, "Core Team", []uuid.UUID{u2})
	if appErr != nil {
		t.Fatalf("CreateGroup: %v", appErr)
	}
	if appErr := AddMembers(ctx, pool, grpID, []uuid.UUID{u3, u4}); appErr != nil {
		t.Fatalf("AddMembers: %v", appErr)
	}
	membersMap, appErr := ListMembersForConversationsClient(ctx, pool, []uuid.UUID{grpID})
	if appErr != nil || len(membersMap[grpID]) != 4 {
		t.Fatalf("members count = %d (err=%v), want 4", len(membersMap[grpID]), appErr)
	}

	// 2. InsertMessageWithAttachmentsAndTouchConversationClient bulk unnest attachments preserving order.
	sender := ChatUserDirectoryJSON{ID: u1, Username: "alice", FullName: "Alice", OnlineClients: []string{}}
	att1 := ChatAttachmentInsert{ID: base.GenerateUUID(), StorageBackend: "s3", StorageBucket: "b", StorageKey: "k1", FileName: "first.png", MimeType: "image/png", SizeBytes: 100, Kind: "image"}
	att2 := ChatAttachmentInsert{ID: base.GenerateUUID(), StorageBackend: "s3", StorageBucket: "b", StorageKey: "k2", FileName: "second.pdf", MimeType: "application/pdf", SizeBytes: 200, Kind: "file"}
	m1, _, insAtts, appErr := InsertMessageWithAttachmentsAndTouchConversationClient(ctx, pool, grpID, &sender, "With files", "With files", nil, []ChatAttachmentInsert{att1, att2})
	if appErr != nil || len(insAtts) != 2 || insAtts[0].FileName != "first.png" || insAtts[1].FileName != "second.pdf" {
		t.Fatalf("bulk attachments = (%+v, %v)", insAtts, appErr)
	}

	// 3. Reply to m1 and add a reaction so HydrateMessagesPageBatchClient exercises all 3 batch queries.
	m2, _, appErr := InsertMessageAndTouchConversationClient(ctx, pool, grpID, &sender, "Replying to files", nil, nil, &m1.ID, "Replying to files")
	if appErr != nil {
		t.Fatalf("insert reply msg: %v", appErr)
	}
	if _, _, appErr := ToggleMessageReactionClient(ctx, pool, m1.ID, u2, "🔥"); appErr != nil {
		t.Fatalf("toggle reaction: %v", appErr)
	}

	// 4. Verify CROSS JOIN LATERAL unread counts (u1 sent both -> 0; u2/u3/u4 -> 2 each).
	u1Total, appErr := CountTotalUnreadClient(ctx, pool, u1)
	if appErr != nil || u1Total != 0 {
		t.Fatalf("u1 unread = (%d, %v), want 0", u1Total, appErr)
	}
	u2Total, appErr := CountTotalUnreadClient(ctx, pool, u2)
	if appErr != nil || u2Total != 2 {
		t.Fatalf("u2 unread = (%d, %v), want 2", u2Total, appErr)
	}
	convUnreadU2, appErr := CountUnreadForUserInConversationClient(ctx, pool, grpID, u2)
	if appErr != nil || convUnreadU2 != 2 {
		t.Fatalf("u2 conv unread = (%d, %v), want 2", convUnreadU2, appErr)
	}
	bothMap, appErr := CountConvAndTotalUnreadForUsersClient(ctx, pool, grpID, []uuid.UUID{u1, u2, u3})
	if appErr != nil || bothMap[u1].Total != 0 || bothMap[u2].Conversation != 2 || bothMap[u2].Total != 2 || bothMap[u3].Total != 2 {
		t.Fatalf("CountConvAndTotalUnreadForUsersClient = (%+v, %v)", bothMap, appErr)
	}

	// 5. LoadConversationMembersAndUnreadForCallerClient returns 404, 403, and 200+unread in 1 RTT.
	if _, _, _, err404 := LoadConversationMembersAndUnreadForCallerClient(ctx, pool, base.GenerateUUID(), u2); err404 == nil || err404.StatusCode() != http.StatusNotFound {
		t.Fatalf("expected 404, got %v", err404)
	}
	outsider := base.GenerateUUID()
	if _, _, _, err403 := LoadConversationMembersAndUnreadForCallerClient(ctx, pool, grpID, outsider); err403 == nil || err403.StatusCode() != http.StatusForbidden {
		t.Fatalf("expected 403, got %v", err403)
	}
	loadedConv, loadedMembers, loadedUnread, appErr := LoadConversationMembersAndUnreadForCallerClient(ctx, pool, grpID, u2)
	if appErr != nil || loadedConv.ID != grpID || len(loadedMembers) != 4 || loadedUnread != 2 {
		t.Fatalf("LoadConversationMembersAndUnreadForCallerClient = (conv=%v members=%d unread=%d err=%v)", loadedConv, len(loadedMembers), loadedUnread, appErr)
	}

	// 6. HydrateMessagesPageBatchClient hydrates attachments, reactions, and reply preview in 1 pgx.Batch RTT.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire conn: %v", err)
	}
	defer conn.Release()

	hydrated, appErr := HydrateMessagesPageBatchClient(
		ctx, conn, grpID,
		[]uuid.UUID{m1.ID, m2.ID},
		[]uuid.UUID{m1.ID},
		u2,
		nil,
		stickers.DefaultStickerBaseURL,
	)
	if appErr != nil {
		t.Fatalf("HydrateMessagesPageBatchClient: %v", appErr)
	}
	if len(hydrated.Attachments[m1.ID]) != 2 || hydrated.Attachments[m1.ID][0].FileName != "first.png" {
		t.Fatalf("hydrated attachments = %+v", hydrated.Attachments[m1.ID])
	}
	if len(hydrated.Reactions[m1.ID]) != 1 || !hydrated.Reactions[m1.ID][0].ReactedByMe || hydrated.Reactions[m1.ID][0].Emoji != "🔥" {
		t.Fatalf("hydrated reactions = %+v", hydrated.Reactions[m1.ID])
	}
	rp, ok := hydrated.ReplyPreviews[m1.ID]
	if !ok || rp.AttachmentCount != 2 || rp.FirstAttachment == nil || rp.FirstAttachment.FileName != "first.png" {
		t.Fatalf("hydrated reply preview = (%+v, ok=%v)", rp, ok)
	}

	// 7. FindOrCreateDirectBatchClient + InsertForwardedMessagesBatchClient + CountUnreadForConversationsAndUsersBatchClient.
	dmBatch, appErr := FindOrCreateDirectBatchClient(ctx, conn, u1, []uuid.UUID{u2, u3})
	if appErr != nil || len(dmBatch.ConvIDByPeer) != 2 || len(dmBatch.CreatedPeerIDs) != 2 {
		t.Fatalf("FindOrCreateDirectBatchClient #1 = (%+v, %v)", dmBatch, appErr)
	}
	// Second call finds existing DMs with 0 newly created peers.
	dmBatch2, appErr := FindOrCreateDirectBatchClient(ctx, conn, u1, []uuid.UUID{u2, u4})
	if appErr != nil || dmBatch2.ConvIDByPeer[u2] != dmBatch.ConvIDByPeer[u2] || len(dmBatch2.CreatedPeerIDs) != 1 || dmBatch2.CreatedPeerIDs[0] != u4 {
		t.Fatalf("FindOrCreateDirectBatchClient #2 = (%+v, %v)", dmBatch2, appErr)
	}

	targetConvs := []uuid.UUID{dmBatch.ConvIDByPeer[u2], dmBatch.ConvIDByPeer[u3], grpID}
	verifyMap, appErr := VerifyConversationsMembershipClient(ctx, conn, targetConvs, u1)
	if appErr != nil || len(verifyMap) != 3 || !verifyMap[grpID] {
		t.Fatalf("VerifyConversationsMembershipClient = (%+v, %v)", verifyMap, appErr)
	}

	postID := base.GenerateUUID()
	if _, err := pool.Exec(ctx, `INSERT INTO posts (id, user_id, title, content, description, image, categories, slug) VALUES ($1, $2, 'Go Perf', 'C', 'Fast', '/img.png', ARRAY['Go'], 'go-perf')`, postID, u1); err != nil {
		t.Fatalf("seed shared post: %v", err)
	}
	shared := SharedPostInsert{
		ID: postID, Slug: "go-perf", Title: "Go Perf",
		Description: "Fast", Image: "/img.png", Categories: []string{"Go"},
		AuthorUsername: "alice", AuthorFullName: "Alice",
	}
	fwdItems, appErr := InsertForwardedMessagesBatchClient(ctx, conn, targetConvs, &sender, "Check this out", &shared, "Check this out")
	if appErr != nil || len(fwdItems) != 3 {
		t.Fatalf("InsertForwardedMessagesBatchClient = (len=%d, err=%v)", len(fwdItems), appErr)
	}
	for i, cid := range targetConvs {
		if fwdItems[i].Conversation.ID != cid || fwdItems[i].Message.ConversationID != cid {
			t.Fatalf("forward order mismatch at %d: got %s want %s", i, fwdItems[i].Conversation.ID, cid)
		}
	}

	perConv, totals, appErr := CountUnreadForConversationsAndUsersBatchClient(ctx, conn, targetConvs, []uuid.UUID{u1, u2, u3})
	if appErr != nil {
		t.Fatalf("CountUnreadForConversationsAndUsersBatchClient: %v", appErr)
	}
	// u2 has 3 unread in grpID (m1, m2, fwd) + 1 in DM = 4 total.
	if perConv[grpID][u2] != 3 || perConv[dmBatch.ConvIDByPeer[u2]][u2] != 1 || totals[u2] != 4 || totals[u1] != 0 {
		t.Fatalf("batch unread mismatch: perConv=%+v totals=%+v", perConv, totals)
	}
}
