package chathandler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

func TestConversationMessagesPageResponseSerializesAdditiveCamelCaseMetadata(t *testing.T) {
	beforeID := uuidFromU128(0x0194_50e8_4000_71d4, 0xa716_4466_5544_0010)
	afterID := uuidFromU128(0x0194_50e8_4000_71d4, 0xa716_4466_5544_0020)
	convID := uuidFromLow(1)

	resp := conversationMessagesPageResponse{
		conversationMessagesResponse: conversationMessagesResponse{
			Conversation: chat.ChatConversationViewJSON{
				ID:            convID,
				Kind:          "direct",
				Title:         "Alice",
				Members:       []chat.ChatParticipantJSON{},
				LastMessageAt: "2026-12-29T00:00:00.000Z",
				CreatedAt:     "2026-12-29T00:00:00.000Z",
				UpdatedAt:     "2026-12-29T00:00:00.000Z",
			},
			Messages: []chat.ChatMessageViewJSON{},
		},
		HasMore:      true,
		NextBeforeID: &beforeID,
		HasNewer:     true,
		NextAfterID:  &afterID,
	}

	raw, err := apperr.MarshalJSONNoEscape(resp)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	s := string(raw)
	orderedKeys := []string{`"conversation"`, `"messages"`, `"hasMore"`, `"nextBeforeId"`, `"hasNewer"`, `"nextAfterId"`}
	prev := -1
	for _, k := range orderedKeys {
		idx := strings.Index(s, k)
		if idx <= prev {
			t.Fatalf("key %s missing or out of order in %s", k, s)
		}
		prev = idx
	}

	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded["hasMore"] != true || decoded["nextBeforeId"] != beforeID.String() ||
		decoded["hasNewer"] != true || decoded["nextAfterId"] != afterID.String() {
		t.Fatalf("unexpected decoded pagination metadata: %+v", decoded)
	}

	emptyResp := resp
	emptyResp.HasMore = false
	emptyResp.NextBeforeID = nil
	emptyResp.HasNewer = false
	emptyResp.NextAfterID = nil
	rawEmpty, err := apperr.MarshalJSONNoEscape(emptyResp)
	if err != nil {
		t.Fatalf("marshal empty response: %v", err)
	}
	if !strings.Contains(string(rawEmpty), `"nextBeforeId":null`) || !strings.Contains(string(rawEmpty), `"nextAfterId":null`) {
		t.Fatalf("expected explicit null cursor IDs, got %s", string(rawEmpty))
	}
}

func TestListMessagesRejectsInvalidParamsAndCombinedCursorsBeforeDB(t *testing.T) {
	app, _ := buildChatTestAppWithState(t, nil)
	convID := uuidFromU128(0x0194_50e8_4000_71d4, 0xa716_4466_5544_00aa)
	m1 := uuidFromU128(0x0194_50e8_4000_71d4, 0xa716_4466_5544_0001)
	m2 := uuidFromU128(0x0194_50e8_4000_71d4, 0xa716_4466_5544_0002)
	tok := mustSignTestJWT(t, base.GenerateUUID(), "alice", "alice@example.test")
	hdrs := map[string]string{"Authorization": "Bearer " + tok}

	// Unauthenticated -> 401.
	recUnauth := doReq(app, http.MethodGet, fmt.Sprintf("/api/chat/conversations/%s/messages", convID), nil, "")
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: got %d, want 401", recUnauth.Code)
	}

	badRequests := []struct {
		name    string
		path    string
		wantSub string
	}{
		{
			name:    "invalid conversation UUID",
			path:    "/api/chat/conversations/not-a-uuid/messages",
			wantSub: "Invalid Conversation UUID",
		},
		{
			name:    "invalid limit",
			path:    fmt.Sprintf("/api/chat/conversations/%s/messages?limit=abc", convID),
			wantSub: "invalid limit",
		},
		{
			name:    "invalid before UUID",
			path:    fmt.Sprintf("/api/chat/conversations/%s/messages?before=not-a-uuid", convID),
			wantSub: "Invalid before message UUID",
		},
		{
			name:    "empty before UUID",
			path:    fmt.Sprintf("/api/chat/conversations/%s/messages?before=", convID),
			wantSub: "Invalid before message UUID",
		},
		{
			name:    "invalid after UUID",
			path:    fmt.Sprintf("/api/chat/conversations/%s/messages?after=12345", convID),
			wantSub: "Invalid after message UUID",
		},
		{
			name:    "invalid around UUID",
			path:    fmt.Sprintf("/api/chat/conversations/%s/messages?around=xyz", convID),
			wantSub: "Invalid around message UUID",
		},
		{
			name:    "empty around UUID",
			path:    fmt.Sprintf("/api/chat/conversations/%s/messages?around=", convID),
			wantSub: "Invalid around message UUID",
		},
		{
			name:    "combine before and around",
			path:    fmt.Sprintf("/api/chat/conversations/%s/messages?before=%s&around=%s", convID, m1, m2),
			wantSub: "Cannot combine before, after, and around query parameters",
		},
		{
			name:    "combine before and after",
			path:    fmt.Sprintf("/api/chat/conversations/%s/messages?before=%s&after=%s", convID, m1, m2),
			wantSub: "Cannot combine before, after, and around query parameters",
		},
		{
			name:    "combine after and around",
			path:    fmt.Sprintf("/api/chat/conversations/%s/messages?after=%s&around=%s", convID, m1, m2),
			wantSub: "Cannot combine before, after, and around query parameters",
		},
		{
			name:    "combine all three cursors",
			path:    fmt.Sprintf("/api/chat/conversations/%s/messages?before=%s&after=%s&around=%s", convID, m1, m2, m1),
			wantSub: "Cannot combine before, after, and around query parameters",
		},
	}

	for _, tc := range badRequests {
		rec := doReq(app, http.MethodGet, tc.path, hdrs, "")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.wantSub) {
			t.Fatalf("%s: got status=%d body=%s, want 400 containing %q", tc.name, rec.Code, rec.Body.String(), tc.wantSub)
		}
	}
}

func TestListMessagesCursorPaginationLivePostgreSQL(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live PostgreSQL cursor pagination test (pool config): %v", err)
	}
	t.Cleanup(func() { adminPool.Close() })

	adminConn, err := adminPool.Acquire(ctx)
	if err != nil {
		t.Skipf("skipping live PostgreSQL cursor pagination test (DB unreachable): %v", err)
	}
	var one int
	if err := adminConn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		adminConn.Release()
		t.Skipf("skipping live PostgreSQL cursor pagination test (ping failed): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_chat_cursor_%d", time.Now().UnixNano())
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		adminConn.Release()
		t.Fatalf("create temp schema: %v", err)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		adminConn.Release()
		t.Fatalf("set search_path: %v", err)
	}
	if err := db.EnsureSchema(ctx, adminConn); err != nil {
		adminConn.Release()
		t.Fatalf("EnsureSchema failed: %v", err)
	}
	adminConn.Release()

	poolCfg, err := db.BuildPoolConfig(dbURL)
	if err != nil {
		t.Fatalf("BuildPoolConfig: %v", err)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = tmpSchema
	testPool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatalf("pgxpool.NewWithConfig: %v", err)
	}
	t.Cleanup(func() {
		testPool.Close()
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		if c, aErr := adminPool.Acquire(cleanCtx); aErr == nil {
			_, _ = c.Exec(cleanCtx, "SET search_path TO public")
			_, _ = c.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
			c.Release()
		}
	})

	imagesDir := t.TempDir()
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       dbURL,
		AccessTokenSecret: testJWTSecret,
		SessionSecret:     "cursor-test-session",
		IsProduction:      false,
		CorsOrigin:        "http://localhost:3000",
		AppURL:            "http://localhost:3000",
		ImagesDir:         imagesDir,
	}
	st := &state.AppState{
		Config:             cfg,
		DB:                 testPool,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       state.DeriveCookieKey(cfg.SessionSecret),
		StartTime:          time.Now(),
		ImagesDir:          imagesDir,
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		S3:                 nil,
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
	mux := http.NewServeMux()
	RegisterJSONRoutes(mux, st)
	app := middleware.NewExpressApp(middleware.WrapServeMux(mux), "http://localhost:3000")

	mustExec := func(sqlStmt string, args ...any) {
		t.Helper()
		if _, e := testPool.Exec(ctx, sqlStmt, args...); e != nil {
			t.Fatalf("exec failed (%s): %v", sqlStmt, e)
		}
	}

	aliceID := base.GenerateUUID()
	bobID := base.GenerateUUID()
	charlieID := base.GenerateUUID()
	convA := base.GenerateUUID()
	convB := base.GenerateUUID()
	convEmpty := base.GenerateUUID()

	mustExec(`INSERT INTO users (id, username, email, full_name, avatar_image_url) VALUES
		($1, 'alice', 'alice@cursor.test', 'Alice Nguyen', ''),
		($2, 'bob', 'bob@cursor.test', 'Bob Tran', ''),
		($3, 'charlie', 'charlie@cursor.test', 'Charlie Le', '')`, aliceID, bobID, charlieID)

	mustExec(`INSERT INTO chat_conversations (id, kind, title, creator_id) VALUES
		($1, 'group', 'Pagination Lab', $4),
		($2, 'direct', '', $4),
		($3, 'direct', '', $4)`, convA, convB, convEmpty, aliceID)

	mustExec(`INSERT INTO chat_members (conversation_id, user_id, role, nickname) VALUES
		($1, $4, 'admin', 'Lead Alice'),
		($1, $5, 'member', 'Dev Bob'),
		($2, $4, 'member', ''),
		($2, $6, 'member', ''),
		($3, $4, 'member', ''),
		($3, $5, 'member', '')`, convA, convB, convEmpty, aliceID, bobID, charlieID)

	// Seed 120 messages in convA with deterministic timestamps, including a 5-way same-timestamp
	// tie at indices 50..54 (so limit=17 backward pages slice straight through the tie!).
	const totalConvA = 120
	baseTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	tieTime := baseTime.Add(50 * time.Second)
	convAIDs := make([]uuid.UUID, totalConvA)

	for i := range totalConvA {
		// Deterministic strictly ascending UUIDs so (created_at, id) matches index i even on ties.
		id := uuidFromU128(0x0194_50e8_4000_7000, uint64(0x8000_0000_0000_0001)+uint64(i))
		convAIDs[i] = id

		ts := baseTime.Add(time.Duration(i) * time.Second)
		if i >= 50 && i <= 54 {
			ts = tieTime
		}

		senderID := aliceID
		senderUser := "alice"
		senderName := "Alice Nguyen"
		if i%2 == 1 {
			senderID = bobID
			senderUser = "bob"
			senderName = "Bob Tran"
		}

		var replyTo *uuid.UUID
		if i == 118 {
			// Recent message quoting an old message beyond the 50-message default window (index 10).
			target := convAIDs[10]
			replyTo = &target
		}

		mustExec(`INSERT INTO chat_messages (
			id, conversation_id, sender_id, sender_username, sender_full_name, sender_avatar_url,
			content, reply_to_message_id, created_at
		) VALUES ($1, $2, $3, $4, $5, '', $6, $7, $8)`,
			id, convA, senderID, senderUser, senderName, fmt.Sprintf("msg-%03d", i), replyTo, ts)
	}

	// Attach a file and reaction onto old quote target (index 10) to verify full hydration in ?around=.
	attID := base.GenerateUUID()
	mustExec(`INSERT INTO chat_attachments (
		id, conversation_id, message_id, uploader_id, storage_backend, storage_bucket,
		storage_key, file_name, mime_type, size_bytes, kind, created_at
	) VALUES ($1, $2, $3, $4, 'local', '', 'chat/a/old.png', 'old.png', 'image/png', 1024, 'image', $5)`,
		attID, convA, convAIDs[10], aliceID, baseTime.Add(10*time.Second))
	mustExec(`INSERT INTO chat_message_reactions (message_id, user_id, emoji, created_at) VALUES ($1, $2, '👍', $3)`,
		convAIDs[10], bobID, baseTime.Add(11*time.Second))

	// Seed 3 messages in convB for cross-conversation isolation checks.
	convBIDs := make([]uuid.UUID, 3)
	for i := range 3 {
		id := uuidFromU128(0x0194_50e8_4000_7000, uint64(0x9000_0000_0000_0001)+uint64(i))
		convBIDs[i] = id
		mustExec(`INSERT INTO chat_messages (
			id, conversation_id, sender_id, sender_username, sender_full_name, sender_avatar_url,
			content, created_at
		) VALUES ($1, $2, $3, 'charlie', 'Charlie Le', '', $4, $5)`,
			id, convB, charlieID, fmt.Sprintf("convB-%d", i), baseTime.Add(time.Duration(i)*time.Second))
	}

	aliceTok := mustSignTestJWT(t, aliceID, "alice", "alice@cursor.test")
	charlieTok := mustSignTestJWT(t, charlieID, "charlie", "charlie@cursor.test")

	getMessages := func(tok string, conv uuid.UUID, rawQuery string) (int, map[string]any, string) {
		t.Helper()
		path := fmt.Sprintf("/api/chat/conversations/%s/messages", conv)
		if rawQuery != "" {
			path += "?" + rawQuery
		}
		rec := doReq(app, http.MethodGet, path, map[string]string{
			"Authorization": "Bearer " + tok,
		}, "")
		var parsed map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
		return rec.Code, parsed, rec.Body.String()
	}

	extractIDs := func(payload map[string]any) []uuid.UUID {
		t.Helper()
		rawMsgs, ok := payload["messages"].([]any)
		if !ok {
			t.Fatalf("messages missing or not array: %+v", payload)
		}
		ids := make([]uuid.UUID, len(rawMsgs))
		for i, item := range rawMsgs {
			idStr := item.(map[string]any)["id"].(string)
			parsed, err := uuid.Parse(idStr)
			if err != nil {
				t.Fatalf("parse msg id %q: %v", idStr, err)
			}
			ids[i] = parsed
		}
		return ids
	}

	// 1. Empty conversation returns [] and all pagination flags false/null.
	code, emptyRes, body := getMessages(aliceTok, convEmpty, "")
	if code != http.StatusOK {
		t.Fatalf("empty conv: %d %s", code, body)
	}
	if len(extractIDs(emptyRes)) != 0 || emptyRes["hasMore"] != false || emptyRes["nextBeforeId"] != nil ||
		emptyRes["hasNewer"] != false || emptyRes["nextAfterId"] != nil {
		t.Fatalf("unexpected empty conv payload: %+v", emptyRes)
	}
	if emptyRes["conversation"].(map[string]any)["id"] != convEmpty.String() {
		t.Fatalf("conversation metadata missing on empty conv")
	}

	// 2. Default listing (no params -> limit=50) returns latest 50 messages chronologically ascending.
	code, defRes, body := getMessages(aliceTok, convA, "")
	if code != http.StatusOK {
		t.Fatalf("default list: %d %s", code, body)
	}
	defIDs := extractIDs(defRes)
	if len(defIDs) != 50 {
		t.Fatalf("default list len=%d, want 50", len(defIDs))
	}
	for i := range 50 {
		if defIDs[i] != convAIDs[70+i] {
			t.Fatalf("default list[%d]=%s, want %s", i, defIDs[i], convAIDs[70+i])
		}
	}
	if defRes["hasMore"] != true || defRes["nextBeforeId"] != convAIDs[70].String() ||
		defRes["hasNewer"] != false || defRes["nextAfterId"] != nil {
		t.Fatalf("unexpected default pagination meta: hasMore=%v nextBefore=%v hasNewer=%v nextAfter=%v",
			defRes["hasMore"], defRes["nextBeforeId"], defRes["hasNewer"], defRes["nextAfterId"])
	}
	// Verify replyTo hydration on msg-118 pointing to msg-010 (outside the 50-message page!).
	msg118 := defRes["messages"].([]any)[48].(map[string]any)
	if msg118["id"] != convAIDs[118].String() ||
		msg118["replyTo"].(map[string]any)["id"] != convAIDs[10].String() ||
		msg118["replyTo"].(map[string]any)["attachmentCount"] != float64(1) {
		t.Fatalf("expected hydrated replyTo for older quoted message on msg-118, got %+v", msg118)
	}

	// 3. Limit clamping: limit=0 -> 1, limit=500 -> 100.
	code, clampLow, _ := getMessages(aliceTok, convA, "limit=0")
	if code != http.StatusOK || len(extractIDs(clampLow)) != 1 || clampLow["hasMore"] != true {
		t.Fatalf("limit=0 clamp failed: code=%d res=%+v", code, clampLow)
	}
	code, clampHigh, _ := getMessages(aliceTok, convA, "limit=500")
	if code != http.StatusOK || len(extractIDs(clampHigh)) != 100 || clampHigh["hasMore"] != true ||
		clampHigh["nextBeforeId"] != convAIDs[20].String() {
		t.Fatalf("limit=500 clamp failed: code=%d len=%d", code, len(extractIDs(clampHigh)))
	}

	// 4. Full backward walk via ?before=<nextBeforeId>&limit=17 cutting through the 5-way timestamp tie.
	allWalked := make([]uuid.UUID, 0, totalConvA)
	code, pageRes, body := getMessages(aliceTok, convA, "limit=17")
	if code != http.StatusOK {
		t.Fatalf("initial limit=17: %d %s", code, body)
	}
	allWalked = append(allWalked, extractIDs(pageRes)...)
	pagesCount := 1
	for pageRes["hasMore"] == true {
		cursor, ok := pageRes["nextBeforeId"].(string)
		if !ok || cursor == "" {
			t.Fatalf("hasMore=true but nextBeforeId=%v", pageRes["nextBeforeId"])
		}
		code, pageRes, body = getMessages(aliceTok, convA, fmt.Sprintf("limit=17&before=%s", cursor))
		if code != http.StatusOK {
			t.Fatalf("before=%s: %d %s", cursor, code, body)
		}
		if pageRes["hasNewer"] != true {
			t.Fatalf("before page must have hasNewer=true, got %v", pageRes["hasNewer"])
		}
		pageIDs := extractIDs(pageRes)
		if len(pageIDs) == 0 {
			t.Fatalf("unexpected empty before page while hasMore was true")
		}
		allWalked = append(pageIDs, allWalked...)
		pagesCount++
		if pagesCount > 20 {
			t.Fatalf("pagination loop did not terminate")
		}
	}
	if pageRes["nextBeforeId"] != nil {
		t.Fatalf("expected nextBeforeId=nil on oldest page, got %v", pageRes["nextBeforeId"])
	}
	if len(allWalked) != totalConvA {
		t.Fatalf("backward walk collected %d messages, want %d", len(allWalked), totalConvA)
	}
	for i := range totalConvA {
		if allWalked[i] != convAIDs[i] {
			t.Fatalf("backward walk mismatch at %d: got %s want %s", i, allWalked[i], convAIDs[i])
		}
	}

	// ?before=<oldest_message> returns 200 empty with hasMore=false, nextBeforeId=null.
	code, beforeOldest, body := getMessages(aliceTok, convA, fmt.Sprintf("before=%s&limit=10", convAIDs[0]))
	if code != http.StatusOK {
		t.Fatalf("before oldest: %d %s", code, body)
	}
	if len(extractIDs(beforeOldest)) != 0 || beforeOldest["hasMore"] != false ||
		beforeOldest["nextBeforeId"] != nil || beforeOldest["hasNewer"] != true || beforeOldest["nextAfterId"] != nil {
		t.Fatalf("unexpected beforeOldest response: %+v", beforeOldest)
	}

	// 5. ?around=<old_quote_target> (index 10, limit=25) rebalances to m[0..24] and hydrates attachments/reactions/nicknames.
	code, aroundQuote, body := getMessages(aliceTok, convA, fmt.Sprintf("around=%s&limit=25", convAIDs[10]))
	if code != http.StatusOK {
		t.Fatalf("around quote target: %d %s", code, body)
	}
	quoteWinIDs := extractIDs(aroundQuote)
	if len(quoteWinIDs) != 25 {
		t.Fatalf("around quote len=%d, want 25", len(quoteWinIDs))
	}
	for i := range 25 {
		if quoteWinIDs[i] != convAIDs[i] {
			t.Fatalf("around quote[%d]=%s, want %s", i, quoteWinIDs[i], convAIDs[i])
		}
	}
	if aroundQuote["hasMore"] != false || aroundQuote["nextBeforeId"] != nil ||
		aroundQuote["hasNewer"] != true || aroundQuote["nextAfterId"] != convAIDs[24].String() {
		t.Fatalf("unexpected aroundQuote meta: %+v", aroundQuote)
	}
	targetMsg := aroundQuote["messages"].([]any)[10].(map[string]any)
	if targetMsg["sender"].(map[string]any)["nickname"] != "Lead Alice" ||
		len(targetMsg["attachments"].([]any)) != 1 ||
		len(targetMsg["reactions"].([]any)) != 1 {
		t.Fatalf("around target message missing hydrated metadata: %+v", targetMsg)
	}

	// ?around inside the 5-way same-timestamp tie (index 52, limit=3) -> [51, 52, 53].
	code, aroundTie, body := getMessages(aliceTok, convA, fmt.Sprintf("around=%s&limit=3", convAIDs[52]))
	if code != http.StatusOK {
		t.Fatalf("around tie: %d %s", code, body)
	}
	tieWinIDs := extractIDs(aroundTie)
	if len(tieWinIDs) != 3 || tieWinIDs[0] != convAIDs[51] || tieWinIDs[1] != convAIDs[52] || tieWinIDs[2] != convAIDs[53] ||
		aroundTie["hasMore"] != true || aroundTie["nextBeforeId"] != convAIDs[51].String() ||
		aroundTie["hasNewer"] != true || aroundTie["nextAfterId"] != convAIDs[53].String() {
		t.Fatalf("unexpected aroundTie response: ids=%v res=%+v", tieWinIDs, aroundTie)
	}

	// ?around at newest boundary (index 119, limit=5) -> [115..119], hasMore=true, hasNewer=false.
	code, aroundEnd, body := getMessages(aliceTok, convA, fmt.Sprintf("around=%s&limit=5", convAIDs[119]))
	if code != http.StatusOK {
		t.Fatalf("around end: %d %s", code, body)
	}
	endWinIDs := extractIDs(aroundEnd)
	if len(endWinIDs) != 5 || endWinIDs[0] != convAIDs[115] || endWinIDs[4] != convAIDs[119] ||
		aroundEnd["hasMore"] != true || aroundEnd["nextBeforeId"] != convAIDs[115].String() ||
		aroundEnd["hasNewer"] != false || aroundEnd["nextAfterId"] != nil {
		t.Fatalf("unexpected aroundEnd response: ids=%v", endWinIDs)
	}

	// ?around with limit=1 at index 60 -> [60], both hasMore and hasNewer true.
	code, aroundOne, body := getMessages(aliceTok, convA, fmt.Sprintf("around=%s&limit=1", convAIDs[60]))
	if code != http.StatusOK {
		t.Fatalf("around limit=1: %d %s", code, body)
	}
	oneIDs := extractIDs(aroundOne)
	if len(oneIDs) != 1 || oneIDs[0] != convAIDs[60] ||
		aroundOne["hasMore"] != true || aroundOne["nextBeforeId"] != convAIDs[60].String() ||
		aroundOne["hasNewer"] != true || aroundOne["nextAfterId"] != convAIDs[60].String() {
		t.Fatalf("unexpected aroundOne response: %+v", aroundOne)
	}

	// 6. Forward ?after=<nextAfterId> walk from aroundQuote (ends at index 24) to index 119.
	fwdIDs := make([]uuid.UUID, 0, totalConvA-25)
	nextAfter := aroundQuote["nextAfterId"].(string)
	for {
		code, fRes, fBody := getMessages(aliceTok, convA, fmt.Sprintf("after=%s&limit=23", nextAfter))
		if code != http.StatusOK {
			t.Fatalf("after=%s: %d %s", nextAfter, code, fBody)
		}
		if fRes["hasMore"] != true {
			t.Fatalf("after page must have hasMore=true")
		}
		fwdIDs = append(fwdIDs, extractIDs(fRes)...)
		if fRes["hasNewer"] != true {
			if fRes["nextAfterId"] != nil {
				t.Fatalf("expected nextAfterId=nil when hasNewer=false")
			}
			break
		}
		nextAfter = fRes["nextAfterId"].(string)
	}
	if len(fwdIDs) != totalConvA-25 {
		t.Fatalf("forward walk len=%d, want %d", len(fwdIDs), totalConvA-25)
	}
	for i := range fwdIDs {
		if fwdIDs[i] != convAIDs[25+i] {
			t.Fatalf("forward walk[%d]=%s, want %s", i, fwdIDs[i], convAIDs[25+i])
		}
	}

	// ?after=<newest_message> returns 200 empty with hasNewer=false, nextAfterId=null.
	code, afterNewest, body := getMessages(aliceTok, convA, fmt.Sprintf("after=%s&limit=10", convAIDs[119]))
	if code != http.StatusOK {
		t.Fatalf("after newest: %d %s", code, body)
	}
	if len(extractIDs(afterNewest)) != 0 || afterNewest["hasMore"] != true ||
		afterNewest["nextBeforeId"] != nil || afterNewest["hasNewer"] != false || afterNewest["nextAfterId"] != nil {
		t.Fatalf("unexpected afterNewest response: %+v", afterNewest)
	}

	// 7. Membership check MUST run BEFORE querying anchor (charlie is NOT a member of convA).
	for _, q := range []string{
		fmt.Sprintf("around=%s", convAIDs[10]),
		fmt.Sprintf("before=%s", convAIDs[10]),
		fmt.Sprintf("around=%s", convBIDs[0]),
		fmt.Sprintf("around=%s", base.GenerateUUID()),
	} {
		code, _, body = getMessages(charlieTok, convA, q)
		if code != http.StatusForbidden || !strings.Contains(body, "You are not a member of this conversation") {
			t.Fatalf("non-member charlie (%s): got %d %s, want 403", q, code, body)
		}
	}

	// 8. Cross-conversation isolation: alice (member of BOTH convA and convB) querying convA
	// with a convB message UUID gets the exact same 404 as a nonexistent UUID, never leaking convB.
	nonexistentID := base.GenerateUUID()
	for _, targetID := range []uuid.UUID{convBIDs[0], nonexistentID} {
		for _, param := range []string{"before", "after", "around"} {
			code, _, body = getMessages(aliceTok, convA, fmt.Sprintf("%s=%s", param, targetID))
			if code != http.StatusNotFound || !strings.Contains(body, "Message not found in this conversation") {
				t.Fatalf("alice convA %s=%s: got %d %s, want 404", param, targetID, code, body)
			}
		}
	}

	// Nonexistent conversation returns 404 Conversation not found even with a valid message UUID.
	code, _, body = getMessages(aliceTok, base.GenerateUUID(), fmt.Sprintf("around=%s", convAIDs[10]))
	if code != http.StatusNotFound || !strings.Contains(body, "Conversation not found") {
		t.Fatalf("missing conv: got %d %s, want 404 Conversation not found", code, body)
	}
}
