package chat

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func compareMessageOrder(a, b ChatMessageDoc) int {
	if a.CreatedAt.Before(b.CreatedAt) {
		return -1
	}
	if a.CreatedAt.After(b.CreatedAt) {
		return 1
	}
	return strings.Compare(a.ID.String(), b.ID.String())
}

func makeSyntheticMessages(convID, senderID uuid.UUID, n int) []ChatMessageDoc {
	baseTime := time.Unix(1_760_000_000, 0).UTC()
	out := make([]ChatMessageDoc, n)
	for i := range n {
		out[i] = ChatMessageDoc{
			ID:                   uuidFromLow(uint64(1000 + i)),
			ConversationID:       convID,
			SenderID:             senderID,
			SenderUsername:       "alice",
			SenderFullName:       "Alice",
			Content:              "msg",
			SharedPostCategories: []string{},
			CreatedAt:            baseTime.Add(time.Duration(i) * time.Second),
		}
	}
	return out
}

func TestAssembleAroundWindowRebalancingAndBoundaries(t *testing.T) {
	convID := uuidFromLow(1)
	senderID := uuidFromLow(2)

	for total := 1; total <= 15; total++ {
		all := makeSyntheticMessages(convID, senderID, total)
		for anchorIdx := range total {
			for limit := int64(1); limit <= 20; limit++ {
				// Simulate SQL LIMIT limit on older (closest limit rows before anchor, ASC)
				// and newer (closest limit rows after anchor, ASC).
				olderStart := max(0, anchorIdx-int(limit))
				olderAsc := append([]ChatMessageDoc(nil), all[olderStart:anchorIdx]...)

				newerEnd := min(total, anchorIdx+1+int(limit))
				newerAsc := append([]ChatMessageDoc(nil), all[anchorIdx+1:newerEnd]...)

				res := assembleAroundWindow(all[anchorIdx], olderAsc, newerAsc, limit)

				wantLen := min(int(limit), total)
				if len(res.Messages) != wantLen {
					t.Fatalf("total=%d idx=%d limit=%d: len=%d want=%d", total, anchorIdx, limit, len(res.Messages), wantLen)
				}

				// Locate res.Messages[0] in all and assert exact contiguous chronological slice.
				firstIdx := -1
				for j := range all {
					if all[j].ID == res.Messages[0].ID {
						firstIdx = j
						break
					}
				}
				if firstIdx < 0 {
					t.Fatalf("total=%d idx=%d limit=%d: first message %s not in corpus", total, anchorIdx, limit, res.Messages[0].ID)
				}
				anchorFoundAt := -1
				for k := range res.Messages {
					if res.Messages[k].ID != all[firstIdx+k].ID {
						t.Fatalf("total=%d idx=%d limit=%d: non-contiguous order at k=%d", total, anchorIdx, limit, k)
					}
					if res.Messages[k].ID == all[anchorIdx].ID {
						anchorFoundAt = k
					}
				}
				if anchorFoundAt < 0 {
					t.Fatalf("total=%d idx=%d limit=%d: anchor missing from window", total, anchorIdx, limit)
				}

				wantHasMore := firstIdx > 0
				wantHasNewer := firstIdx+wantLen < total
				if res.HasMore != wantHasMore {
					t.Fatalf("total=%d idx=%d limit=%d: hasMore=%v want=%v", total, anchorIdx, limit, res.HasMore, wantHasMore)
				}
				if res.HasNewer != wantHasNewer {
					t.Fatalf("total=%d idx=%d limit=%d: hasNewer=%v want=%v", total, anchorIdx, limit, res.HasNewer, wantHasNewer)
				}
				if wantHasMore {
					if res.NextBeforeID == nil || *res.NextBeforeID != res.Messages[0].ID {
						t.Fatalf("total=%d idx=%d limit=%d: nextBeforeId=%v want=%s", total, anchorIdx, limit, res.NextBeforeID, res.Messages[0].ID)
					}
				} else if res.NextBeforeID != nil {
					t.Fatalf("total=%d idx=%d limit=%d: expected nil nextBeforeId, got %s", total, anchorIdx, limit, *res.NextBeforeID)
				}
				if wantHasNewer {
					lastID := res.Messages[len(res.Messages)-1].ID
					if res.NextAfterID == nil || *res.NextAfterID != lastID {
						t.Fatalf("total=%d idx=%d limit=%d: nextAfterId=%v want=%s", total, anchorIdx, limit, res.NextAfterID, lastID)
					}
				} else if res.NextAfterID != nil {
					t.Fatalf("total=%d idx=%d limit=%d: expected nil nextAfterId, got %s", total, anchorIdx, limit, *res.NextAfterID)
				}

				// When plenty of messages exist on both sides, anchor must be centered at (limit-1)/2.
				wantOlderHalf := (int(limit) - 1) / 2
				wantNewerHalf := int(limit) - 1 - wantOlderHalf
				if anchorIdx >= wantOlderHalf && (total-1-anchorIdx) >= wantNewerHalf {
					if anchorFoundAt != wantOlderHalf {
						t.Fatalf("total=%d idx=%d limit=%d: anchor at %d, want centered %d", total, anchorIdx, limit, anchorFoundAt, wantOlderHalf)
					}
				}
			}
		}
	}
}

type mockPageDB struct {
	queryCalls    int
	queryRowCalls int
	messages      []ChatMessageDoc
}

func (db *mockPageDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (db *mockPageDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	db.queryRowCalls++
	msgID := args[0].(uuid.UUID)
	convID := args[1].(uuid.UUID)
	for i := range db.messages {
		m := db.messages[i]
		if m.ID == msgID && m.ConversationID == convID {
			if strings.Contains(sql, "SELECT m.id, m.created_at") {
				return &mockRow{vals: []any{m.ID, m.CreatedAt}}
			}
			return &mockRow{vals: messageRowVals(m)}
		}
	}
	return &mockRow{err: pgx.ErrNoRows}
}

func (db *mockPageDB) sortedForConv(convID uuid.UUID) []ChatMessageDoc {
	out := make([]ChatMessageDoc, 0)
	for _, m := range db.messages {
		if m.ConversationID == convID {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, compareMessageOrder)
	return out
}

func (db *mockPageDB) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	db.queryCalls++
	convID := args[0].(uuid.UUID)
	all := db.sortedForConv(convID)

	if strings.Contains(sql, "UNION ALL") {
		anchorAt := args[1].(time.Time).UTC()
		anchorID := args[2].(uuid.UUID)
		limit := int(args[3].(int64))
		anchorKey := ChatMessageDoc{ID: anchorID, CreatedAt: anchorAt}

		older := make([]ChatMessageDoc, 0)
		newer := make([]ChatMessageDoc, 0)
		for _, m := range all {
			cmp := compareMessageOrder(m, anchorKey)
			if cmp < 0 {
				older = append(older, m)
			} else if cmp > 0 {
				newer = append(newer, m)
			}
		}
		if len(older) > limit {
			older = older[len(older)-limit:]
		}
		if len(newer) > limit {
			newer = newer[:limit]
		}
		rows := make([][]any, 0, len(older)+len(newer))
		for _, m := range older {
			rows = append(rows, append([]any{int64(-1)}, messageRowVals(m)...))
		}
		for _, m := range newer {
			rows = append(rows, append([]any{int64(1)}, messageRowVals(m)...))
		}
		return &mockRows{rows: rows}, nil
	}

	if strings.Contains(sql, "(m.created_at, m.id) < ($2, $3)") {
		anchorAt := args[1].(time.Time).UTC()
		anchorID := args[2].(uuid.UUID)
		limit := int(args[3].(int64))
		anchorKey := ChatMessageDoc{ID: anchorID, CreatedAt: anchorAt}

		older := make([]ChatMessageDoc, 0)
		for _, m := range all {
			if compareMessageOrder(m, anchorKey) < 0 {
				older = append(older, m)
			}
		}
		slices.Reverse(older)
		if len(older) > limit {
			older = older[:limit]
		}
		rows := make([][]any, 0, len(older))
		for _, m := range older {
			rows = append(rows, messageRowVals(m))
		}
		return &mockRows{rows: rows}, nil
	}

	if strings.Contains(sql, "(m.created_at, m.id) > ($2, $3)") {
		anchorAt := args[1].(time.Time).UTC()
		anchorID := args[2].(uuid.UUID)
		limit := int(args[3].(int64))
		anchorKey := ChatMessageDoc{ID: anchorID, CreatedAt: anchorAt}

		newer := make([]ChatMessageDoc, 0)
		for _, m := range all {
			if compareMessageOrder(m, anchorKey) > 0 {
				newer = append(newer, m)
			}
		}
		if len(newer) > limit {
			newer = newer[:limit]
		}
		rows := make([][]any, 0, len(newer))
		for _, m := range newer {
			rows = append(rows, messageRowVals(m))
		}
		return &mockRows{rows: rows}, nil
	}

	// Default latest query (ORDER BY created_at DESC, id DESC LIMIT $2).
	limit := int(args[1].(int64))
	desc := append([]ChatMessageDoc(nil), all...)
	slices.Reverse(desc)
	if len(desc) > limit {
		desc = desc[:limit]
	}
	rows := make([][]any, 0, len(desc))
	for _, m := range desc {
		rows = append(rows, messageRowVals(m))
	}
	return &mockRows{rows: rows}, nil
}

func TestListMessagesPageClientValidationTiesAndCrossConvIsolation(t *testing.T) {
	ctx := context.Background()
	convA := uuidFromLow(0xA0)
	convB := uuidFromLow(0xB0)
	convEmpty := uuidFromLow(0xE0)
	sender := uuidFromLow(0x01)

	t1 := time.Unix(1_760_000_001, 0).UTC()
	tTie := time.Unix(1_760_000_002, 0).UTC()
	t3 := time.Unix(1_760_000_003, 0).UTC()

	// 7 messages in convA including a 3-way same-timestamp tie (m2, m3, m4) + 1 message in convB.
	convAMsgs := []ChatMessageDoc{
		{ID: uuidFromLow(1), ConversationID: convA, SenderID: sender, SenderUsername: "a", Content: "m0", SharedPostCategories: []string{}, CreatedAt: t1},
		{ID: uuidFromLow(2), ConversationID: convA, SenderID: sender, SenderUsername: "a", Content: "m1", SharedPostCategories: []string{}, CreatedAt: t1.Add(500 * time.Millisecond)},
		{ID: uuidFromLow(3), ConversationID: convA, SenderID: sender, SenderUsername: "a", Content: "tie-0", SharedPostCategories: []string{}, CreatedAt: tTie},
		{ID: uuidFromLow(4), ConversationID: convA, SenderID: sender, SenderUsername: "a", Content: "tie-1", SharedPostCategories: []string{}, CreatedAt: tTie},
		{ID: uuidFromLow(5), ConversationID: convA, SenderID: sender, SenderUsername: "a", Content: "tie-2", SharedPostCategories: []string{}, CreatedAt: tTie},
		{ID: uuidFromLow(6), ConversationID: convA, SenderID: sender, SenderUsername: "a", Content: "m5", SharedPostCategories: []string{}, CreatedAt: t3},
		{ID: uuidFromLow(7), ConversationID: convA, SenderID: sender, SenderUsername: "a", Content: "m6", SharedPostCategories: []string{}, CreatedAt: t3.Add(500 * time.Millisecond)},
	}
	convBMsg := ChatMessageDoc{
		ID: uuidFromLow(99), ConversationID: convB, SenderID: sender, SenderUsername: "a", Content: "secret", SharedPostCategories: []string{}, CreatedAt: tTie,
	}

	mdb := &mockPageDB{messages: append(append([]ChatMessageDoc(nil), convAMsgs...), convBMsg)}

	// 1. Combining cursors fails with 400 and 0 DB calls.
	u1 := convAMsgs[0].ID
	u2 := convAMsgs[1].ID
	for _, opts := range []MessagePageOptions{
		{Limit: 10, BeforeID: &u1, AroundID: &u2},
		{Limit: 10, BeforeID: &u1, AfterID: &u2},
		{Limit: 10, AfterID: &u1, AroundID: &u2},
		{Limit: 10, BeforeID: &u1, AfterID: &u2, AroundID: &u1},
	} {
		if _, err := ListMessagesPageClient(ctx, mdb, convA, opts); err == nil || err.StatusCode() != http.StatusBadRequest {
			t.Fatalf("expected 400 for combined cursors %+v, got %v", opts, err)
		}
	}
	if mdb.queryCalls != 0 || mdb.queryRowCalls != 0 {
		t.Fatalf("expected 0 DB calls on combined cursor rejection, got q=%d qr=%d", mdb.queryCalls, mdb.queryRowCalls)
	}

	// 2. uuid.Nil cursor fails with 404 and 0 DB calls.
	nilID := uuid.Nil
	for _, opts := range []MessagePageOptions{
		{Limit: 10, BeforeID: &nilID},
		{Limit: 10, AfterID: &nilID},
		{Limit: 10, AroundID: &nilID},
	} {
		if _, err := ListMessagesPageClient(ctx, mdb, convA, opts); err == nil || err.StatusCode() != http.StatusNotFound {
			t.Fatalf("expected 404 for uuid.Nil cursor %+v, got %v", opts, err)
		}
	}
	if mdb.queryCalls != 0 || mdb.queryRowCalls != 0 {
		t.Fatalf("expected 0 DB calls on uuid.Nil rejection, got q=%d qr=%d", mdb.queryCalls, mdb.queryRowCalls)
	}

	// 3. Empty conversation default listing returns empty non-nil slice and false cursors.
	emptyPage, appErr := ListMessagesPage(ctx, mdb, convEmpty, MessagePageOptions{Limit: 50})
	if appErr != nil || emptyPage.Messages == nil || len(emptyPage.Messages) != 0 ||
		emptyPage.HasMore || emptyPage.NextBeforeID != nil || emptyPage.HasNewer || emptyPage.NextAfterID != nil {
		t.Fatalf("unexpected empty page: %+v err=%v", emptyPage, appErr)
	}

	// 4. Full backward pagination across the 3-way same-timestamp tie with limit=3.
	var collected []ChatMessageDoc
	page, appErr := ListMessagesPageClient(ctx, mdb, convA, MessagePageOptions{Limit: 3})
	if appErr != nil {
		t.Fatalf("default page failed: %v", appErr)
	}
	if len(page.Messages) != 3 || !page.HasMore || page.NextBeforeID == nil || page.HasNewer || page.NextAfterID != nil {
		t.Fatalf("unexpected first page: %+v", page)
	}
	// First page must be [tie-2, m5, m6] -> cutting right inside the tie cluster!
	if page.Messages[0].ID != convAMsgs[4].ID || page.Messages[2].ID != convAMsgs[6].ID {
		t.Fatalf("unexpected first page slice: %+v", page.Messages)
	}
	collected = append([]ChatMessageDoc(nil), page.Messages...)

	for page.HasMore {
		prevCursor := *page.NextBeforeID
		page, appErr = ListMessagesPageClient(ctx, mdb, convA, MessagePageOptions{Limit: 3, BeforeID: &prevCursor})
		if appErr != nil {
			t.Fatalf("before=%s failed: %v", prevCursor, appErr)
		}
		if !page.HasNewer {
			t.Fatalf("expected hasNewer=true on before page")
		}
		collected = append(append([]ChatMessageDoc(nil), page.Messages...), collected...)
	}
	if len(collected) != len(convAMsgs) {
		t.Fatalf("reconstructed %d messages, want %d", len(collected), len(convAMsgs))
	}
	for i := range convAMsgs {
		if collected[i].ID != convAMsgs[i].ID {
			t.Fatalf("mismatch at index %d: got %s want %s", i, collected[i].ID, convAMsgs[i].ID)
		}
	}

	// 5. before on very oldest message returns empty page cleanly.
	oldestID := convAMsgs[0].ID
	beforeOldest, appErr := ListMessagesPageClient(ctx, mdb, convA, MessagePageOptions{Limit: 3, BeforeID: &oldestID})
	if appErr != nil || len(beforeOldest.Messages) != 0 || beforeOldest.HasMore || beforeOldest.NextBeforeID != nil ||
		!beforeOldest.HasNewer || beforeOldest.NextAfterID != nil {
		t.Fatalf("unexpected beforeOldest page: %+v err=%v", beforeOldest, appErr)
	}

	// 6. Full forward pagination via after across same-timestamp tie with limit=3.
	afterCursor := convAMsgs[0].ID
	var forwardCollected []ChatMessageDoc
	for {
		fPage, fErr := ListMessagesPageClient(ctx, mdb, convA, MessagePageOptions{Limit: 3, AfterID: &afterCursor})
		if fErr != nil {
			t.Fatalf("after=%s failed: %v", afterCursor, fErr)
		}
		if !fPage.HasMore {
			t.Fatalf("expected hasMore=true on after page")
		}
		forwardCollected = append(forwardCollected, fPage.Messages...)
		if !fPage.HasNewer {
			if fPage.NextAfterID != nil {
				t.Fatalf("expected nil nextAfterId when hasNewer=false")
			}
			break
		}
		if fPage.NextAfterID == nil {
			t.Fatalf("expected non-nil nextAfterId when hasNewer=true")
		}
		afterCursor = *fPage.NextAfterID
	}
	if len(forwardCollected) != len(convAMsgs)-1 {
		t.Fatalf("forward reconstructed %d messages, want %d", len(forwardCollected), len(convAMsgs)-1)
	}
	for i := range forwardCollected {
		if forwardCollected[i].ID != convAMsgs[i+1].ID {
			t.Fatalf("forward mismatch at %d: got %s want %s", i, forwardCollected[i].ID, convAMsgs[i+1].ID)
		}
	}

	// 7. after on newest message returns empty page cleanly.
	newestID := convAMsgs[len(convAMsgs)-1].ID
	afterNewest, appErr := ListMessagesPageClient(ctx, mdb, convA, MessagePageOptions{Limit: 3, AfterID: &newestID})
	if appErr != nil || len(afterNewest.Messages) != 0 || !afterNewest.HasMore || afterNewest.NextBeforeID != nil ||
		afterNewest.HasNewer || afterNewest.NextAfterID != nil {
		t.Fatalf("unexpected afterNewest page: %+v err=%v", afterNewest, appErr)
	}

	// 8. around on middle of timestamp tie (tie-1, index 3) with limit=3 returns [tie-0, tie-1, tie-2].
	tieMidID := convAMsgs[3].ID
	aroundTie, appErr := ListMessagesPageClient(ctx, mdb, convA, MessagePageOptions{Limit: 3, AroundID: &tieMidID})
	if appErr != nil {
		t.Fatalf("around tie failed: %v", appErr)
	}
	if len(aroundTie.Messages) != 3 ||
		aroundTie.Messages[0].ID != convAMsgs[2].ID ||
		aroundTie.Messages[1].ID != convAMsgs[3].ID ||
		aroundTie.Messages[2].ID != convAMsgs[4].ID ||
		!aroundTie.HasMore || aroundTie.NextBeforeID == nil || *aroundTie.NextBeforeID != convAMsgs[2].ID ||
		!aroundTie.HasNewer || aroundTie.NextAfterID == nil || *aroundTie.NextAfterID != convAMsgs[4].ID {
		t.Fatalf("unexpected aroundTie page: %+v", aroundTie)
	}

	// 9. Cross-conversation isolation: convB message queried against convA returns 404 for all 3 cursors.
	otherID := convBMsg.ID
	missingID := uuidFromLow(777777)
	for _, target := range []uuid.UUID{otherID, missingID} {
		tID := target
		for _, opts := range []MessagePageOptions{
			{Limit: 10, BeforeID: &tID},
			{Limit: 10, AfterID: &tID},
			{Limit: 10, AroundID: &tID},
		} {
			_, err := ListMessagesPageClient(ctx, mdb, convA, opts)
			if err == nil || err.StatusCode() != http.StatusNotFound || err.Message != messageNotFoundInConversationMsg {
				t.Fatalf("expected 404 %q for target=%s opts=%+v, got %v", messageNotFoundInConversationMsg, tID, opts, err)
			}
		}
	}
}
