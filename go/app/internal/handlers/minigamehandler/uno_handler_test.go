package minigamehandler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/uno"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
)

// threadSafeRecorder wraps httptest.ResponseRecorder with a mutex so we can safely
// inspect SSE wire bytes while the handler goroutine flushes live events.
type threadSafeRecorder struct {
	mu  sync.Mutex
	rec *httptest.ResponseRecorder
}

func newThreadSafeRecorder() *threadSafeRecorder {
	return &threadSafeRecorder{rec: httptest.NewRecorder()}
}

func (r *threadSafeRecorder) Header() http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec.Header()
}

func (r *threadSafeRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec.Write(p)
}

func (r *threadSafeRecorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rec.WriteHeader(code)
}

func (r *threadSafeRecorder) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rec.Flush()
}

func (r *threadSafeRecorder) BodyString() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec.Body.String()
}

func parseUnoSSEFrames(t *testing.T, raw string) []struct {
	Event string
	Env   unoSSEEnvelope
} {
	t.Helper()
	var out []struct {
		Event string
		Env   unoSSEEnvelope
	}
	for _, block := range strings.Split(raw, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" || strings.HasPrefix(block, ":") {
			continue
		}
		var evName, data string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "event: ") {
				evName = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			} else if strings.HasPrefix(line, "data: ") {
				data += strings.TrimPrefix(line, "data: ")
			}
		}
		if evName != "connected" && evName != "state_update" {
			continue
		}
		var env unoSSEEnvelope
		if err := json.Unmarshal([]byte(data), &env); err != nil {
			t.Fatalf("decode SSE %s JSON: %v (raw=%q)", evName, err, data)
		}
		out = append(out, struct {
			Event string
			Env   unoSSEEnvelope
		}{Event: evName, Env: env})
	}
	return out
}

func TestUnoOnline2PLifecycleZeroLeakSSEAndGuestClaim(t *testing.T) {
	st := newTestState(t)
	mux := newTestMux(st)

	p1ID, p1JWT := signUserJWT(t, st, "uno_host_p1")
	p1Hdrs := map[string]string{"Authorization": "Bearer " + p1JWT}

	guestRec := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session", map[string]any{
		"displayName": "Khách UNO P2",
	}, nil)
	if guestRec.Code != http.StatusCreated {
		t.Fatalf("create guest P2 failed: %d %s", guestRec.Code, guestRec.Body.String())
	}
	var guestSess guestSessionResponse
	_ = json.Unmarshal(guestRec.Body.Bytes(), &guestSess)
	p2ID := guestSess.Profile.ID
	p2Hdrs := map[string]string{guestTokenHeader: guestSess.GuestToken}

	// 1. P1 creates an online Classic 2P room.
	recCreate := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms", map[string]any{
		"mode":           "classic",
		"maxPlayers":     2,
		"tableTheme":     "royal",
		"avatarId":       "fox",
		"targetScore":    0,
		"turnTimeoutSec": 20,
	}, p1Hdrs)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("create uno room = %d %s", recCreate.Code, recCreate.Body.String())
	}
	var created unoRoomEnvelopeResponse
	_ = json.Unmarshal(recCreate.Body.Bytes(), &created)
	if created.Room.Status != "waiting" || len(created.Room.RoomCode) != 6 || created.Room.HostActorID != p1ID.String() {
		t.Fatalf("unexpected created uno room: %+v", created.Room)
	}

	// 2. Public GET /api/minigames/uno/rooms lists the open waiting room.
	recList := doJSON(t, mux, http.MethodGet, "/api/minigames/uno/rooms", nil, nil)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), created.Room.RoomCode) {
		t.Fatalf("list uno rooms = %d %s", recList.Code, recList.Body.String())
	}

	// 3. P2 joins by room code, both update lobby config via /config.
	recJoin := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.RoomCode+"/join", map[string]any{
		"avatarId": "shiba",
	}, p2Hdrs)
	if recJoin.Code != http.StatusOK {
		t.Fatalf("join uno room = %d %s", recJoin.Code, recJoin.Body.String())
	}
	recCfg := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/config", map[string]any{
		"avatarId": "owl",
		"ready":    true,
	}, p2Hdrs)
	if recCfg.Code != http.StatusOK {
		t.Fatalf("config uno room = %d %s", recCfg.Code, recCfg.Body.String())
	}

	// 4. Open 3 simultaneous SSE streams (P1, P2, Spectator) BEFORE start!
	sseCtx, cancelSSE := context.WithCancel(context.Background())
	p1SSE := newThreadSafeRecorder()
	p2SSE := newThreadSafeRecorder()
	specSSE := newThreadSafeRecorder()

	var sseWG sync.WaitGroup
	startSSE := func(rec *threadSafeRecorder, query string) {
		sseWG.Add(1)
		go func() {
			defer sseWG.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/minigames/uno/rooms/"+created.Room.ID+"/stream"+query, nil).WithContext(sseCtx)
			mux.ServeHTTP(rec, req)
		}()
	}
	startSSE(p1SSE, "?token="+url.QueryEscape(p1JWT))
	startSSE(p2SSE, "?guestToken="+url.QueryEscape(guestSess.GuestToken))
	startSSE(specSSE, "")
	time.Sleep(50 * time.Millisecond)

	// 5. P1 starts the match + P2 sends a cosmetic emote!
	recStart := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/start", map[string]any{}, p1Hdrs)
	if recStart.Code != http.StatusOK {
		t.Fatalf("start uno room = %d %s", recStart.Code, recStart.Body.String())
	}
	recEmote := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/action", map[string]any{
		"action":  "send_emote",
		"emoteId": "uno",
	}, p2Hdrs)
	if recEmote.Code != http.StatusOK {
		t.Fatalf("send_emote = %d %s", recEmote.Code, recEmote.Body.String())
	}
	time.Sleep(60 * time.Millisecond)

	// 6. CRITICAL ZERO-LEAK AUDIT on initial deal (HTTP GET + SSE raw wire bytes)!
	mgr := unoManagerForState(st)
	rm := mgr.getRoom(created.Room.ID)
	rm.mu.RLock()
	p1HandIDs := make([]string, len(rm.Game.Players[0].Hand))
	for i, c := range rm.Game.Players[0].Hand {
		p1HandIDs[i] = c.ID
	}
	p2HandIDs := make([]string, len(rm.Game.Players[1].Hand))
	for i, c := range rm.Game.Players[1].Hand {
		p2HandIDs[i] = c.ID
	}
	drawPileIDs := make([]string, len(rm.Game.DrawPile))
	for i, c := range rm.Game.DrawPile {
		drawPileIDs[i] = c.ID
	}
	rm.mu.RUnlock()

	recGetP1 := doJSON(t, mux, http.MethodGet, "/api/minigames/uno/rooms/"+created.Room.ID, nil, p1Hdrs)
	recGetP2 := doJSON(t, mux, http.MethodGet, "/api/minigames/uno/rooms/"+created.Room.ID, nil, p2Hdrs)
	recGetSpec := doJSON(t, mux, http.MethodGet, "/api/minigames/uno/rooms/"+created.Room.ID, nil, nil)

	p1RawAll := recStart.Body.String() + "\n" + recGetP1.Body.String() + "\n" + p1SSE.BodyString()
	p2RawAll := recEmote.Body.String() + "\n" + recGetP2.Body.String() + "\n" + p2SSE.BodyString()
	specRawAll := recGetSpec.Body.String() + "\n" + specSSE.BodyString()

	// ZERO cards from P2's hand or DrawPile may appear anywhere in P1's raw HTTP/SSE wire bytes!
	for _, cid := range p2HandIDs {
		if strings.Contains(p1RawAll, cid) {
			t.Fatalf("SECURITY LEAK: P2 hand card %q appeared in P1 HTTP/SSE payload!", cid)
		}
		if strings.Contains(specRawAll, cid) {
			t.Fatalf("SECURITY LEAK: P2 hand card %q appeared in Spectator HTTP/SSE payload!", cid)
		}
	}
	for _, cid := range p1HandIDs {
		if strings.Contains(p2RawAll, cid) {
			t.Fatalf("SECURITY LEAK: P1 hand card %q appeared in P2 HTTP/SSE payload!", cid)
		}
		if strings.Contains(specRawAll, cid) {
			t.Fatalf("SECURITY LEAK: P1 hand card %q appeared in Spectator HTTP/SSE payload!", cid)
		}
	}
	for _, cid := range drawPileIDs {
		if strings.Contains(p1RawAll, cid) {
			t.Fatalf("SECURITY LEAK: DrawPile card %q appeared in P1 HTTP/SSE payload!", cid)
		}
		if strings.Contains(p2RawAll, cid) {
			t.Fatalf("SECURITY LEAK: DrawPile card %q appeared in P2 HTTP/SSE payload!", cid)
		}
		if strings.Contains(specRawAll, cid) {
			t.Fatalf("SECURITY LEAK: DrawPile card %q appeared in Spectator HTTP/SSE payload!", cid)
		}
	}
	if strings.Contains(p1RawAll, `"drawPile":`) || strings.Contains(p2RawAll, `"drawPile":`) {
		t.Fatalf("SECURITY LEAK: drawPile field serialized on wire!")
	}

	// Every P1 card MUST be visible to P1, and every P2 card MUST be visible to P2!
	for _, cid := range p1HandIDs {
		if !strings.Contains(recGetP1.Body.String(), cid) {
			t.Fatalf("P1 missing own card %q in GET response", cid)
		}
	}
	for _, cid := range p2HandIDs {
		if !strings.Contains(recGetP2.Body.String(), cid) {
			t.Fatalf("P2 missing own card %q in GET response", cid)
		}
	}

	// 7. Play controlled Wild+4 bluff challenge + UNO pre-arm + catch + match finish through REST API!
	simNow := int64(50_000)
	rm.mu.Lock()
	rm.Game.NowMsFn = func() int64 { return simNow }
	// Arrange deterministic conserved state for P1 Wild+4 guilty bluff -> P2 challenge -> P2 wins!
	deck := uno.BuildDeck(uno.ModeClassic)
	byID := map[string]uno.Card{}
	for _, c := range deck {
		byID[c.ID] = c
	}
	used := map[string]bool{}
	take := func(id string) uno.Card {
		used[id] = true
		return byID[id]
	}
	rm.Game.Phase = uno.PhaseWaitingTurn
	rm.Game.CurrentPlayerIndex = 0
	rm.Game.Direction = 1
	rm.Game.ActiveColor = uno.ColorRed
	rm.Game.PendingDrawCount = 0
	rm.Game.StackMinPenalty = 0
	rm.Game.PendingChallenge = nil
	rm.Game.PendingWild = nil
	rm.Game.OpeningWildPending = false
	rm.Game.DiscardPile = []uno.Card{take("R_1_1")}
	rm.Game.Players[0].Hand = []uno.Card{take("W_WD4_1"), take("R_8_1")} // holds matching Red -> bluff!
	rm.Game.Players[1].Hand = []uno.Card{take("Y_3_1"), take("Y_7_1")}   // 2 cards -> plays down to 1, then wins!
	rm.Game.DrawPile = nil
	for _, c := range deck {
		if !used[c.ID] {
			rm.Game.DrawPile = append(rm.Game.DrawPile, c)
		}
	}
	rm.mu.Unlock()

	// P1 bluffs WD4 choosing Yellow.
	recWD4 := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/action", map[string]any{
		"action":      "play_card",
		"cardId":      "W_WD4_1",
		"chosenColor": "Y",
	}, p1Hdrs)
	if recWD4.Code != http.StatusOK {
		t.Fatalf("P1 WD4 = %d %s", recWD4.Code, recWD4.Body.String())
	}
	// P2 challenges WD4 -> P1 is guilty (+4 cards), P2 keeps turn!
	recCh := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "challenge_wild4",
	}, p2Hdrs)
	if recCh.Code != http.StatusOK {
		t.Fatalf("P2 challenge_wild4 = %d %s", recCh.Code, recCh.Body.String())
	}
	var chEnv unoRoomEnvelopeResponse
	_ = json.Unmarshal(recCh.Body.Bytes(), &chEnv)
	if chEnv.Room.GameState.LastChallengeResult == nil || !chEnv.Room.GameState.LastChallengeResult.Guilty {
		t.Fatalf("expected guilty challenge result, got %+v", chEnv.Room.GameState.LastChallengeResult)
	}

	// P2 plays Y_3_1 WITHOUT calling UNO -> vulnerable! Wait 1500ms -> P1 catches P2 (+2 cards)!
	recP2Drop := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "play_card",
		"cardId": "Y_3_1",
	}, p2Hdrs)
	if recP2Drop.Code != http.StatusOK {
		t.Fatalf("P2 play Y_3_1 = %d %s", recP2Drop.Code, recP2Drop.Body.String())
	}
	simNow += 1500
	recCatch := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/action", map[string]any{
		"action":         "catch_uno",
		"targetPlayerId": p2ID,
	}, p1Hdrs)
	if recCatch.Code != http.StatusOK {
		t.Fatalf("P1 catch_uno = %d %s", recCatch.Code, recCatch.Body.String())
	}

	// Now let P2 win cleanly: P1 draws 1 (or plays), then give P2 a winning Yellow play -> finish match!
	recP1Draw := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "draw_card",
	}, p1Hdrs)
	if recP1Draw.Code != http.StatusOK {
		t.Fatalf("P1 draw_card = %d %s", recP1Draw.Code, recP1Draw.Body.String())
	}
	// If P1 drew a playable card, keep_and_pass so turn passes to P2.
	var afterDraw unoRoomEnvelopeResponse
	_ = json.Unmarshal(recP1Draw.Body.Bytes(), &afterDraw)
	if afterDraw.Room.GameState.Phase == uno.PhaseAwaitingDrawnDecision {
		recKeep := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/action", map[string]any{
			"action": "keep_and_pass",
		}, p1Hdrs)
		if recKeep.Code != http.StatusOK {
			t.Fatalf("P1 keep_and_pass = %d %s", recKeep.Code, recKeep.Body.String())
		}
	}

	// Keep only Y_7_1 in P2's hand (returning extra 2 caught cards to drawPile) so P2 wins on this turn!
	rm.mu.Lock()
	var kept []uno.Card
	for _, c := range rm.Game.Players[1].Hand {
		if c.ID == "Y_7_1" {
			kept = append(kept, c)
		} else {
			rm.Game.DrawPile = append(rm.Game.DrawPile, c)
		}
	}
	rm.Game.Players[1].Hand = kept
	rm.Game.Players[1].UnoCalled = true
	rm.Game.Players[1].UnoVulnerable = false
	rm.mu.Unlock()

	recWin := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "play_card",
		"cardId": "Y_7_1",
	}, p2Hdrs)
	if recWin.Code != http.StatusOK {
		t.Fatalf("P2 winning play = %d %s", recWin.Code, recWin.Body.String())
	}
	var winEnv unoRoomEnvelopeResponse
	_ = json.Unmarshal(recWin.Body.Bytes(), &winEnv)
	if winEnv.Room.Status != "finished" || winEnv.Room.GameState.Phase != uno.PhaseMatchOver || winEnv.Room.GameState.MatchWinnerID != p2ID {
		t.Fatalf("expected P2 match win, got status=%s phase=%s winner=%s",
			winEnv.Room.Status, winEnv.Room.GameState.Phase, winEnv.Room.GameState.MatchWinnerID)
	}

	// 8. Stop SSE streams and verify EVERY SINGLE SSE frame preserved per-viewer isolation & myActorId!
	time.Sleep(60 * time.Millisecond)
	cancelSSE()
	sseWG.Wait()

	p1Frames := parseUnoSSEFrames(t, p1SSE.BodyString())
	p2Frames := parseUnoSSEFrames(t, p2SSE.BodyString())
	specFrames := parseUnoSSEFrames(t, specSSE.BodyString())

	if len(p1Frames) < 3 || len(p2Frames) < 3 || len(specFrames) < 3 {
		t.Fatalf("expected >= 3 SSE frames per stream, got p1=%d p2=%d spec=%d", len(p1Frames), len(p2Frames), len(specFrames))
	}
	for i, f := range p1Frames {
		if f.Env.Room.MyActorID == nil || *f.Env.Room.MyActorID != p1ID.String() {
			t.Fatalf("P1 SSE frame #%d (%s) hijacked myActorId=%v, want %s", i, f.Event, f.Env.Room.MyActorID, p1ID.String())
		}
		if f.Env.Room.GameState != nil {
			if len(f.Env.Room.GameState.Players[1].Hand) != 0 {
				t.Fatalf("P1 SSE frame #%d leaked P2 hand (%d cards)", i, len(f.Env.Room.GameState.Players[1].Hand))
			}
		}
	}
	for i, f := range p2Frames {
		if f.Env.Room.MyActorID == nil || *f.Env.Room.MyActorID != p2ID {
			t.Fatalf("P2 SSE frame #%d (%s) hijacked myActorId=%v, want %s", i, f.Event, f.Env.Room.MyActorID, p2ID)
		}
		if f.Env.Room.GameState != nil {
			if len(f.Env.Room.GameState.Players[0].Hand) != 0 {
				t.Fatalf("P2 SSE frame #%d leaked P1 hand (%d cards)", i, len(f.Env.Room.GameState.Players[0].Hand))
			}
		}
	}
	for i, f := range specFrames {
		if f.Env.Room.MyActorID != nil {
			t.Fatalf("Spectator SSE frame #%d leaked myActorId=%q", i, *f.Env.Room.MyActorID)
		}
		if f.Env.Room.GameState != nil {
			for seat, pl := range f.Env.Room.GameState.Players {
				if len(pl.Hand) != 0 {
					t.Fatalf("Spectator SSE frame #%d leaked seat %d hand", i, seat)
				}
			}
		}
	}

	// 9. Verify Leaderboard, Search, Guest Rename, History, and Atomic Guest Claim!
	recRename := doJSON(t, mux, http.MethodPatch, "/api/minigames/guest-session", map[string]any{
		"displayName": "Vua Bài UNO",
	}, p2Hdrs)
	if recRename.Code != http.StatusOK {
		t.Fatalf("rename guest = %d %s", recRename.Code, recRename.Body.String())
	}

	recLB := doJSON(t, mux, http.MethodGet, "/api/minigames/uno/leaderboard?mode=classic&search=Vua", nil, p2Hdrs)
	if recLB.Code != http.StatusOK {
		t.Fatalf("uno leaderboard = %d %s", recLB.Code, recLB.Body.String())
	}
	var lb mgmodel.UnoLeaderboardResponse
	_ = json.Unmarshal(recLB.Body.Bytes(), &lb)
	if lb.Total != 1 || len(lb.Entries) != 1 || lb.Entries[0].DisplayName != "Vua Bài UNO" || lb.Entries[0].ClassicWins != 1 || lb.MyEntry == nil || lb.MyEntry.EloRating <= 1200 {
		t.Fatalf("unexpected uno leaderboard after rename: %+v", lb)
	}

	// Claim guest P2 into a new registered user -> moves UNO stats & history atomically!
	claimUserID, claimJWT := signUserJWT(t, st, "uno_claimed_member")
	claimHdrs := map[string]string{"Authorization": "Bearer " + claimJWT}
	recClaim := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session/claim", map[string]any{
		"guestToken": guestSess.GuestToken,
	}, claimHdrs)
	if recClaim.Code != http.StatusOK {
		t.Fatalf("claim guest = %d %s", recClaim.Code, recClaim.Body.String())
	}
	var claimResp claimGuestResponse
	_ = json.Unmarshal(recClaim.Body.Bytes(), &claimResp)
	if !claimResp.Claimed || claimResp.MergedGames != 1 {
		t.Fatalf("expected 1 merged UNO game on claim, got %+v", claimResp)
	}

	recMemberLB := doJSON(t, mux, http.MethodGet, "/api/minigames/uno/leaderboard?filter=member&mode=classic", nil, claimHdrs)
	var mlb mgmodel.UnoLeaderboardResponse
	_ = json.Unmarshal(recMemberLB.Body.Bytes(), &mlb)
	if mlb.Total != 1 || mlb.Entries[0].PlayerID != claimUserID.String() {
		t.Fatalf("unexpected member uno leaderboard after claim: %+v", mlb)
	}

	recHist := doJSON(t, mux, http.MethodGet, "/api/minigames/uno/history?limit=10", nil, claimHdrs)
	if recHist.Code != http.StatusOK {
		t.Fatalf("uno history = %d %s", recHist.Code, recHist.Body.String())
	}
	var hist unoHistoryResponse
	_ = json.Unmarshal(recHist.Body.Bytes(), &hist)
	if hist.Total != 1 || len(hist.Matches) != 1 || hist.Matches[0].RoomCode != created.Room.RoomCode || !hist.Matches[0].Won {
		t.Fatalf("unexpected uno history after claim: %+v", hist)
	}
}

func TestUnoSoloAINoMercyStepAIAndLeave(t *testing.T) {
	st := newTestState(t)
	mux := newTestMux(st)

	_, userJWT := signUserJWT(t, st, "uno_solo_nm")
	hdrs := map[string]string{"Authorization": "Bearer " + userJWT}

	rec := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms", map[string]any{
		"mode":         "no_mercy",
		"maxPlayers":   4,
		"isSoloAi":     true,
		"aiDifficulty": "hard",
		"avatarId":     "oni",
	}, hdrs)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create solo no_mercy = %d %s", rec.Code, rec.Body.String())
	}
	var created unoRoomEnvelopeResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	gs := created.Room.GameState
	if created.Room.Status != "playing" || gs == nil || len(gs.Players) != 4 || gs.Rules.MercyLimit != 25 {
		t.Fatalf("unexpected solo no_mercy room: %+v", created.Room)
	}
	totalCards := gs.DrawPileCount + gs.DiscardCount
	for _, pl := range gs.Players {
		totalCards += pl.CardCount
	}
	if totalCards != 168 {
		t.Fatalf("no_mercy total cards = %d, want 168", totalCards)
	}

	// Step AI once (or draw/select color if human starts, then step AI).
	if gs.CurrentPlayerID == *created.Room.MyActorID {
		if gs.Phase == uno.PhaseAwaitingColor {
			_ = doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/action", map[string]any{
				"action": "select_color", "chosenColor": "R",
			}, hdrs)
		}
		_ = doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/action", map[string]any{
			"action": "draw_card",
		}, hdrs)
	}
	recStep := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/step-ai", map[string]any{}, hdrs)
	if recStep.Code != http.StatusOK {
		t.Fatalf("step-ai = %d %s", recStep.Code, recStep.Body.String())
	}

	// Leave solo room -> deleted immediately when 0 humans remain.
	recLeave := doJSON(t, mux, http.MethodPost, "/api/minigames/uno/rooms/"+created.Room.ID+"/leave", map[string]any{}, hdrs)
	if recLeave.Code != http.StatusOK {
		t.Fatalf("leave = %d %s", recLeave.Code, recLeave.Body.String())
	}
	recGone := doJSON(t, mux, http.MethodGet, "/api/minigames/uno/rooms/"+created.Room.ID, nil, hdrs)
	if recGone.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after leaving solo room, got %d", recGone.Code)
	}

	// Sanity check uuid package is imported cleanly for potential room lookup checks.
	if _, err := uuid.Parse(created.Room.ID); err != nil {
		t.Fatalf("room id is not valid uuid: %v", err)
	}
}

func TestUnoBackendInvariantsZeroDashesAndLineLimits(t *testing.T) {
	roots := []string{
		filepath.Join("..", "..", "db", "schema_minigame_uno.go"),
		filepath.Join("..", "..", "db", "db.go"),
		filepath.Join("..", "..", "db", "db_test.go"),
		filepath.Join("..", "..", "redisclient", "keys.go"),
		filepath.Join("..", "..", "models", "minigame", "uno_models.go"),
		filepath.Join("..", "..", "models", "minigame", "uno_queries.go"),
		filepath.Join("..", "..", "models", "minigame", "queries.go"),
		filepath.Join("..", "..", "models", "minigame", "uno_models_test.go"),
		filepath.Join("..", "..", "minigame", "uno"),
		filepath.Join("uno_dto.go"),
		filepath.Join("uno_room_store.go"),
		filepath.Join("uno_handlers.go"),
		filepath.Join("uno_stats_handlers.go"),
		filepath.Join("uno_sse.go"),
		filepath.Join("uno_handler_test.go"),
		filepath.Join("handlers.go"),
		filepath.Join("identity.go"),
		filepath.Join("room_store.go"),
	}

	checkFile := func(path string, maxLines int) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(raw)
		if strings.ContainsAny(text, "\u2014\u2013") {
			t.Errorf("file %s contains forbidden Unicode em-dash or en-dash", path)
		}
		lines := strings.Count(text, "\n") + 1
		if lines > maxLines {
			t.Errorf("file %s has %d lines (limit <= %d)", path, lines, maxLines)
		}
	}

	for _, r := range roots {
		info, err := os.Stat(r)
		if err != nil {
			t.Fatalf("stat %s: %v", r, err)
		}
		if info.IsDir() {
			entries, err := os.ReadDir(r)
			if err != nil {
				t.Fatalf("readdir %s: %v", r, err)
			}
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
					limit := 900
					if strings.HasSuffix(e.Name(), "_test.go") {
						limit = 1000
					}
					checkFile(filepath.Join(r, e.Name()), limit)
				}
			}
		} else {
			limit := 1000
			if !strings.HasSuffix(r, "_test.go") && strings.Contains(filepath.Base(r), "uno_") {
				limit = 900
			}
			checkFile(r, limit)
		}
	}
}
