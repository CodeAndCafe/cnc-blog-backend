package db_test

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
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/interview"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/notification"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
)

func runExplain(t *testing.T, ctx context.Context, conn *pgxpool.Conn, label, sql string, args ...any) {
	t.Helper()
	rows, err := conn.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+sql, args...)
	if err != nil {
		t.Fatalf("%s EXPLAIN failed: %v", label, err)
	}
	defer rows.Close()
	var sb strings.Builder
	sb.WriteString("\n=== " + label + " ===\n")
	for rows.Next() {
		var line string
		_ = rows.Scan(&line)
		sb.WriteString("  " + line + "\n")
	}
	t.Log(sb.String())
}

// TestPG18ExplainAnalyzePerfSuite runs live PG 18 EXPLAIN (ANALYZE, BUFFERS) benchmarks on a
// realistic synthetic scale dataset in an isolated temporary schema when RUN_PERF_EXPLAIN=1.
func TestPG18ExplainAnalyzePerfSuite(t *testing.T) {
	if os.Getenv("RUN_PERF_EXPLAIN") != "1" {
		t.Skip("set RUN_PERF_EXPLAIN=1 to run live PG 18 EXPLAIN (ANALYZE, BUFFERS) suite")
	}
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=5"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Fatalf("CreateLazyPool: %v", err)
	}
	defer adminPool.Close()

	conn, err := adminPool.Acquire(ctx)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	tmpSchema := fmt.Sprintf("bench_perf_sql_%d", time.Now().UnixNano())
	defer func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer ccancel()
		_, _ = conn.Exec(cctx, "SET search_path TO public")
		_, _ = conn.Exec(cctx, "DROP SCHEMA IF EXISTS "+tmpSchema+" CASCADE")
		conn.Release()
	}()

	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %s: %v", sql, err)
		}
	}

	mustExec("CREATE SCHEMA " + tmpSchema)
	mustExec("SET search_path TO " + tmpSchema + ", public")
	if err := db.EnsureSchema(ctx, conn); err != nil {
		t.Fatalf("EnsureSchema #1: %v", err)
	}

	// 1. Seed 2,000 users
	mustExec(`
		INSERT INTO users (id, username, email, password, full_name, avatar_image_url, email_verified, created_at, updated_at)
		SELECT
			cnc_uuidv7(NOW() - (g || ' seconds')::interval),
			CASE WHEN g = 42 THEN 'alice_perf' ELSE 'user_' || g END,
			'user_' || g || '@bench.local',
			'$2b$10$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
			CASE WHEN g = 42 THEN 'Alice Nguyen' ELSE 'Member Full Name ' || g END,
			'https://s3.example.com/avatar_' || g || '.webp',
			TRUE,
			NOW() - (g || ' seconds')::interval,
			NOW() - (g || ' seconds')::interval
		FROM generate_series(1, 2000) AS g
	`)

	var userIDs []uuid.UUID
	uRows, err := conn.Query(ctx, `SELECT id FROM users ORDER BY username ASC LIMIT 50`)
	if err != nil {
		t.Fatalf("query users: %v", err)
	}
	for uRows.Next() {
		var id uuid.UUID
		_ = uRows.Scan(&id)
		userIDs = append(userIDs, id)
	}
	uRows.Close()
	mainUser := userIDs[0]

	// 2. Seed 50 group conversations with 10 members each
	convIDs := make([]uuid.UUID, 50)
	for i := range convIDs {
		cid := base.GenerateUUID()
		convIDs[i] = cid
		mustExec(`INSERT INTO chat_conversations (id, kind, title, creator_id, last_message_at) VALUES ($1, 'group', $2, $3, NOW() - ($4::int * INTERVAL '1 second'))`, cid, fmt.Sprintf("Conv %d", i), mainUser, i)
		mustExec(`
			INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at)
			SELECT $1, uid, CASE WHEN uid = $2 THEN 'admin' ELSE 'member' END,
			       NOW() - INTERVAL '30 days',
			       NOW() - INTERVAL '10 minutes'
			FROM unnest($3::uuid[]) AS uid
		`, cid, mainUser, userIDs[:10])
	}

	// 3. Seed 50,000 chat_messages (1,000 per conv; 6 recent unread per conv)
	mustExec(`
		INSERT INTO chat_messages (id, conversation_id, sender_id, sender_username, sender_full_name, content, created_at)
		SELECT
			cnc_uuidv7(ts),
			cid,
			sender_id,
			'sender',
			'Sender',
			'Benchmark message body ' || seq,
			ts
		FROM (
			SELECT
				c_arr[1 + ((g - 1) % 50)] AS cid,
				u_arr[1 + ((g - 1) % 10)] AS sender_id,
				g AS seq,
				CASE WHEN ((g - 1) / 50) >= 994
					THEN NOW() - ((1000 - ((g - 1) / 50)) || ' seconds')::interval
					ELSE NOW() - INTERVAL '1 day' - (g || ' milliseconds')::interval
				END AS ts
			FROM generate_series(1, 50000) AS g
			CROSS JOIN (SELECT $1::uuid[] AS c_arr, $2::uuid[] AS u_arr) arrs
		) s
	`, convIDs, userIDs[:10])

	// 4. Seed 3,000 posts (2,900 active + 100 deleted)
	mustExec(`
		INSERT INTO posts (id, user_id, title, content, description, image, categories, slug, deleted, created_at, updated_at)
		SELECT
			cnc_uuidv7(NOW() - (g || ' minutes')::interval),
			$1,
			'Blog Post ' || g,
			repeat('<p>Rich article content paragraph. </p>', 40),
			'Description for post ' || g,
			'/images/cover.webp',
			CASE
				WHEN g % 100 = 0 THEN ARRAY['Rust', 'Systems', 'Performance']
				WHEN g % 10 = 0 THEN ARRAY['Go', 'Backend']
				ELSE ARRAY['TypeScript', 'Web', 'Frontend']
			END,
			'bench-post-' || g,
			(g > 2900),
			NOW() - (g || ' minutes')::interval,
			NOW() - (g || ' minutes')::interval
		FROM generate_series(1, 3000) AS g
	`, mainUser)

	// 5. Seed 1,500 interviews
	mustExec(`
		INSERT INTO interviews (id, user_id, author_username, author_full_name, company, role, level, location, difficulty, outcome, rounds_summary, questions, content, tips, tags, slug, helpful_user_ids, created_at, updated_at)
		SELECT
			cnc_uuidv7(NOW() - (g || ' minutes')::interval),
			$1,
			'alice_perf',
			'Alice Nguyen',
			'Company_' || (g % 80),
			CASE WHEN g % 30 = 0 THEN 'Staff Backend Engineer' ELSE 'Software Engineer ' || (g % 10) END,
			'Senior',
			'Hanoi',
			CASE WHEN g % 3 = 0 THEN 'Hard' WHEN g % 3 = 1 THEN 'Medium' ELSE 'Easy' END,
			CASE WHEN g % 2 = 0 THEN 'Offer' ELSE 'Rejected' END,
			'3 technical rounds + system design',
			CASE WHEN g % 50 = 0
				THEN '[{"question":"Explain Kubernetes scheduler scoring","answerHint":"Plugins"}]'::jsonb
				ELSE '[{"question":"Explain TCP handshake","answerHint":"SYN ACK"}]'::jsonb
			END,
			repeat('Detailed interview experience paragraph with architecture notes. ', 60),
			'Practice distributed systems and coding fundamentals.',
			CASE WHEN g % 20 = 0 THEN ARRAY['Go', 'Kubernetes'] ELSE ARRAY['Java', 'Spring'] END,
			'bench-iv-' || g,
			CASE WHEN g % 10 = 0 THEN $2::uuid[] ELSE '{}'::uuid[] END,
			NOW() - (g || ' minutes')::interval,
			NOW() - (g || ' minutes')::interval
		FROM generate_series(1, 1500) AS g
	`, mainUser, userIDs[:3])

	// 6. Seed 10,000 notifications
	var firstPostID uuid.UUID
	_ = conn.QueryRow(ctx, `SELECT id FROM posts WHERE deleted = FALSE LIMIT 1`).Scan(&firstPostID)
	firstCommentID := base.GenerateUUID()
	mustExec(`INSERT INTO comments (id, post_id, post_slug, user_id, author_username, content) VALUES ($1, $2, 'bench-post-1', $3, 'alice_perf', 'Bench comment')`, firstCommentID, firstPostID, mainUser)
	mustExec(`
		INSERT INTO notifications (id, recipient_user_id, actor_user_id, actor_username, actor_full_name, kind, post_id, post_slug, post_title, comment_id, preview, is_read, created_at)
		SELECT
			cnc_uuidv7(NOW() - (g || ' seconds')::interval),
			CASE WHEN g <= 200 THEN $1::uuid ELSE $2::uuid END,
			$3::uuid,
			'actor',
			'Actor',
			'mention',
			$4::uuid,
			'bench-post-1',
			'Blog Post 1',
			$5::uuid,
			'Mentioned you in comment ' || g,
			(g > 50),
			NOW() - (g || ' seconds')::interval
		FROM generate_series(1, 10000) AS g
	`, mainUser, userIDs[1], userIDs[2], firstPostID, firstCommentID)

	mustExec("VACUUM ANALYZE users, posts, interviews, notifications, chat_conversations, chat_members, chat_messages")

	// 1. CountTotalUnread BEFORE vs AFTER
	runExplain(t, ctx, conn, "1A. CountTotalUnread BEFORE (JOIN)",
		`SELECT COUNT(msg.id)::BIGINT FROM chat_members m JOIN chat_messages msg ON msg.conversation_id = m.conversation_id AND msg.created_at > m.last_read_at AND msg.sender_id <> m.user_id WHERE m.user_id = $1`,
		mainUser,
	)
	runExplain(t, ctx, conn, "1B. CountTotalUnread AFTER (CROSS JOIN LATERAL + covering indexes)",
		`SELECT COALESCE(SUM(u.cnt), 0)::BIGINT FROM chat_members m CROSS JOIN LATERAL (SELECT COUNT(*) AS cnt FROM chat_messages msg WHERE msg.conversation_id = m.conversation_id AND msg.created_at > m.last_read_at AND msg.sender_id <> m.user_id) u WHERE m.user_id = $1`,
		mainUser,
	)

	// 2. CountConvAndTotalUnreadForUsers (10 members) BEFORE vs AFTER
	runExplain(t, ctx, conn, "2A. CountConvAndTotalUnreadForUsers (10 members) BEFORE",
		`SELECT m.user_id, COUNT(msg.id) FILTER (WHERE m.conversation_id = $1)::BIGINT, COUNT(msg.id)::BIGINT FROM chat_members m JOIN chat_messages msg ON msg.conversation_id = m.conversation_id AND msg.created_at > m.last_read_at AND msg.sender_id <> m.user_id WHERE m.user_id = ANY($2) GROUP BY m.user_id`,
		convIDs[0], userIDs[:10],
	)
	runExplain(t, ctx, conn, "2B. CountConvAndTotalUnreadForUsers (10 members) AFTER",
		`SELECT m.user_id, COALESCE(SUM(u.cnt) FILTER (WHERE m.conversation_id = $1), 0)::BIGINT, COALESCE(SUM(u.cnt), 0)::BIGINT FROM chat_members m CROSS JOIN LATERAL (SELECT COUNT(*) AS cnt FROM chat_messages msg WHERE msg.conversation_id = m.conversation_id AND msg.created_at > m.last_read_at AND msg.sender_id <> m.user_id) u WHERE m.user_id = ANY($2) GROUP BY m.user_id HAVING COALESCE(SUM(u.cnt), 0) > 0`,
		convIDs[0], userIDs[:10],
	)

	// 3. ListConversationsForUserClient AFTER (covering index)
	runExplain(t, ctx, conn, "3. ListConversationsForUserClient AFTER (covering index)",
		`SELECT c.id, (SELECT COUNT(*)::BIGINT FROM chat_messages msg WHERE msg.conversation_id = c.id AND msg.created_at > my_m.last_read_at AND msg.sender_id <> $1) AS unread_count FROM chat_conversations c JOIN chat_members my_m ON my_m.conversation_id = c.id AND my_m.user_id = $1 ORDER BY c.last_message_at DESC, c.id DESC LIMIT 50`,
		mainUser,
	)

	// 4. GET /api/posts?pageNumber=1&pageSize=10 cold COUNT(*) BEFORE vs AFTER
	runExplain(t, ctx, conn, "4A. ListActiveSummariesWithAuthorPage BEFORE (COUNT(*))",
		`WITH page AS (SELECT id, user_id, title, description, image, categories, slug, default_locale, translations_summary, deleted, deleted_at, created_at, updated_at, version FROM posts WHERE deleted = FALSE ORDER BY created_at DESC, id DESC LIMIT 10 OFFSET 0) SELECT p.id, (SELECT COUNT(*)::BIGINT FROM posts WHERE deleted = FALSE) AS total_count, u.id FROM page p LEFT JOIN users u ON u.id = p.user_id ORDER BY p.created_at DESC, p.id DESC`,
	)
	runExplain(t, ctx, conn, "4B. ListActiveSummariesWithAuthorPage AFTER (active_row_counts O(1))",
		`WITH page AS (SELECT id, user_id, title, description, image, categories, slug, default_locale, translations_summary, deleted, deleted_at, created_at, updated_at, version FROM posts WHERE deleted = FALSE ORDER BY created_at DESC, id DESC LIMIT 10 OFFSET 0) SELECT p.id, COALESCE((SELECT row_count FROM active_row_counts WHERE table_name = 'posts'), (SELECT COUNT(*)::BIGINT FROM posts WHERE deleted = FALSE)) AS total_count, u.id FROM page p LEFT JOIN users u ON u.id = p.user_id ORDER BY p.created_at DESC, p.id DESC`,
	)

	// 5. GET /api/categories/{pattern} BEFORE vs AFTER
	runExplain(t, ctx, conn, "5A. DistinctMatchingCategories('rust') BEFORE",
		`SELECT DISTINCT unnest(p.categories) AS cat FROM posts p WHERE EXISTS (SELECT 1 FROM unnest(p.categories) AS c WHERE c ~* $1) ORDER BY cat ASC`,
		"rust",
	)
	runExplain(t, ctx, conn, "5B. DistinctMatchingCategories('rust') AFTER (deleted=FALSE + pg_trgm GIN)",
		`WITH matched AS (SELECT p.categories FROM posts p WHERE p.deleted = FALSE AND cnc_categories_search_text(p.categories) ILIKE $1 ESCAPE '\' AND EXISTS (SELECT 1 FROM unnest(p.categories) AS c WHERE c ILIKE $1 ESCAPE '\')) SELECT DISTINCT cat FROM matched, LATERAL unnest(matched.categories) AS cat ORDER BY cat ASC`,
		"%rust%",
	)

	// 6. GET /api/interviews BEFORE vs AFTER
	runExplain(t, ctx, conn, "6A. Interviews ListActive BEFORE (full-table load)",
		`SELECT i.id, i.content FROM interviews i LEFT JOIN users u ON u.id = i.user_id WHERE i.deleted = FALSE ORDER BY i.created_at DESC, i.id DESC`,
	)
	runExplain(t, ctx, conn, "6B. Interviews ListFiltered(search='kubernetes', difficulty='Hard', sort='helpful') AFTER",
		`WITH page AS (SELECT id, user_id, company, role, difficulty, outcome, helpful_user_ids, created_at FROM interviews WHERE deleted = FALSE AND LOWER(difficulty) = LOWER($1) AND search_text LIKE $2 ESCAPE '\' ORDER BY cardinality(helpful_user_ids) DESC, created_at DESC, id DESC LIMIT 200) SELECT i.id, u.username FROM page i LEFT JOIN users u ON u.id = i.user_id ORDER BY cardinality(i.helpful_user_ids) DESC, i.created_at DESC, i.id DESC`,
		"Hard", "%kubernetes%",
	)
	runExplain(t, ctx, conn, "6C. Interviews ComputeStats AFTER (idx_interviews_active_stats)",
		`SELECT COUNT(*)::INT, COUNT(DISTINCT NULLIF(LOWER(BTRIM(company)), ''))::INT, COUNT(*) FILTER (WHERE LOWER(outcome) IN ('offer', 'passed'))::BIGINT FROM interviews WHERE deleted = FALSE`,
	)

	// 7. GET /api/notifications BEFORE vs AFTER
	runExplain(t, ctx, conn, "7A. Notifications ListForRecipient BEFORE",
		`SELECT n.id, u.username FROM notifications n LEFT JOIN users u ON u.id = n.actor_user_id WHERE n.recipient_user_id = $1 ORDER BY n.created_at DESC, n.id DESC LIMIT 30`,
		mainUser,
	)
	runExplain(t, ctx, conn, "7B. Notifications ListForRecipient AFTER (CTE LIMIT 30)",
		`WITH page AS (SELECT id, actor_user_id, created_at FROM notifications WHERE recipient_user_id = $1 ORDER BY created_at DESC, id DESC LIMIT 30) SELECT n.id, u.username FROM page n LEFT JOIN users u ON u.id = n.actor_user_id ORDER BY n.created_at DESC, n.id DESC`,
		mainUser,
	)

	// 8. GET /api/chat/users?q=alice AFTER
	runExplain(t, ctx, conn, "8. SearchDirectory('alice') AFTER (pg_trgm GIN + no password)",
		`SELECT id, username, full_name, avatar_image_url, email_verified, last_seen_at, created_at, updated_at FROM users WHERE id <> $1 AND email_verified = TRUE AND (username ILIKE $2 ESCAPE '\' OR full_name ILIKE $2 ESCAPE '\') ORDER BY (LOWER(username) = LOWER($3)) DESC, (username ILIKE $4 ESCAPE '\') DESC, LOWER(CASE WHEN full_name <> '' THEN full_name ELSE username END) ASC, username ASC LIMIT 20`,
		userIDs[1], "%alice%", "alice", "alice%",
	)

	// 9. UpdateProfileSyncClient propagation AFTER (in rolled-back tx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	uRows9, err := tx.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS) WITH u_msg AS (UPDATE chat_messages SET sender_full_name = $1 WHERE sender_id = $2 AND sender_full_name IS DISTINCT FROM $1), u_cmt AS (UPDATE comments SET author_full_name = $1 WHERE user_id = $2 AND author_full_name IS DISTINCT FROM $1), u_notif AS (UPDATE notifications SET actor_full_name = $1 WHERE actor_user_id = $2 AND actor_full_name IS DISTINCT FROM $1) UPDATE interviews SET author_full_name = $1 WHERE user_id = $2 AND author_full_name IS DISTINCT FROM $1`, "New Name", userIDs[9])
	if err != nil {
		t.Fatalf("EXPLAIN UpdateProfileSyncClient: %v", err)
	}
	var sb9 strings.Builder
	sb9.WriteString("\n=== 9. UpdateProfileSyncClient AFTER (1 writable CTE + sender_id/actor_user_id/user_id indexes) ===\n")
	for uRows9.Next() {
		var line string
		_ = uRows9.Scan(&line)
		sb9.WriteString("  " + line + "\n")
	}
	uRows9.Close()
	_ = tx.Rollback(ctx)
	t.Log(sb9.String())

	// 10. EnsureSchema cold backfill vs warm boot
	tCold := time.Now()
	if err := db.EnsureSchema(ctx, conn); err != nil {
		t.Fatalf("EnsureSchema #2: %v", err)
	}
	coldDur := time.Since(tCold)
	tWarm := time.Now()
	if err := db.EnsureSchema(ctx, conn); err != nil {
		t.Fatalf("EnsureSchema #3 warm: %v", err)
	}
	warmDur := time.Since(tWarm)
	t.Logf("\n=== 10. EnsureSchema one-time backfill=%v -> WARM BOOT=%v ===", coldDur, warmDur)

	// 11. End-to-end Go model timings on the live 50k/3k/1.5k/10k dataset
	t1 := time.Now()
	tot, aErr := chat.CountTotalUnreadClient(ctx, conn, mainUser)
	t.Logf("chat.CountTotalUnreadClient: total=%d in %v (err=%v)", tot, time.Since(t1), aErr)

	t2 := time.Now()
	ivDocs, aErr := interview.ListFiltered(ctx, conn, interview.InterviewFilterOptions{Search: "kubernetes", Difficulty: "Hard", SortMode: "helpful", Limit: 200})
	t2List := time.Since(t2)
	t2s := time.Now()
	ivStats, _ := interview.ComputeStats(ctx, conn)
	t.Logf("interview.ListFiltered=%v (%d matches) + ComputeStats=%v (stats=%+v, err=%v)", t2List, len(ivDocs), time.Since(t2s), ivStats, aErr)

	// Measure GET /api/chat/conversations/{id}/messages 3-RTT path vs old 8-query serial path
	tMsgAfter := time.Now()
	_, mMembers, mUnread, _ := chat.LoadConversationMembersAndUnreadForCallerClient(ctx, conn, convIDs[0], mainUser)
	mPage, _ := chat.ListMessagesPageClient(ctx, conn, convIDs[0], chat.MessagePageOptions{Limit: 50})
	mIDs := make([]uuid.UUID, len(mPage.Messages))
	for i := range mPage.Messages {
		mIDs[i] = mPage.Messages[i].ID
	}
	_, _ = chat.HydrateMessagesPageBatchClient(ctx, conn, convIDs[0], mIDs, nil, mainUser, nil, "")
	durMsgAfter := time.Since(tMsgAfter)

	tMsgBefore := time.Now()
	_, _ = chat.FindConversationByIDClient(ctx, conn, convIDs[0])
	_, _ = chat.IsMemberClient(ctx, conn, convIDs[0], mainUser)
	_, _ = chat.ListMessagesPageClient(ctx, conn, convIDs[0], chat.MessagePageOptions{Limit: 50})
	_, _ = chat.ListMembersForConversationsClient(ctx, conn, []uuid.UUID{convIDs[0]})
	_, _ = chat.CountUnreadPerMemberClient(ctx, conn, convIDs[0])
	_, _ = chat.ListAttachmentsForMessagesClient(ctx, conn, mIDs)
	_, _ = chat.ListReactionsForMessagesClient(ctx, conn, mIDs, mainUser)
	durMsgBefore := time.Since(tMsgBefore)
	t.Logf("chat messages load (50 msgs, 10 members): serial 7-8 RTT=%v vs batched 3 RTT=%v (members=%d unread=%d)", durMsgBefore, durMsgAfter, len(mMembers), mUnread)

	// Measure UpdateProfileSyncClient no-op save (same fullName & avatar)
	var curName, curAvatar string
	_ = conn.QueryRow(ctx, `SELECT full_name, COALESCE(avatar_image_url, '') FROM users WHERE id = $1`, mainUser).Scan(&curName, &curAvatar)
	tNoop := time.Now()
	_ = user.UpdateProfileSyncClient(ctx, conn, mainUser, &curName, &curAvatar)
	t.Logf("user.UpdateProfileSyncClient no-op save elapsed: %v", time.Since(tNoop))

	t3 := time.Now()
	cats, aErr := post.DistinctMatchingCategories(ctx, conn, "rust")
	t.Logf("post.DistinctMatchingCategories('rust'): %v in %v (err=%v)", cats, time.Since(t3), aErr)

	t4 := time.Now()
	_, pTotal, aErr := post.ListActiveSummariesWithAuthorPage(ctx, conn, 10, 0)
	t.Logf("post.ListActiveSummariesWithAuthorPage(10,0): total=%d in %v (err=%v)", pTotal, time.Since(t4), aErr)

	t5 := time.Now()
	notifs, aErr := notification.ListForRecipient(ctx, conn, mainUser, 30)
	t.Logf("notification.ListForRecipient(30): len=%d in %v (err=%v)", len(notifs), time.Since(t5), aErr)

	qAlice := "alice"
	t6 := time.Now()
	uFound, aErr := user.SearchDirectory(ctx, conn, userIDs[1], &qAlice, 20)
	t.Logf("user.SearchDirectory('alice'): len=%d in %v (err=%v)", len(uFound), time.Since(t6), aErr)
}
