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

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/kittens"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
)

func parseKittensSSEFrames(t *testing.T, raw string) []struct {
	Event string
	Env   kittensSSEEnvelope
} {
	t.Helper()
	var out []struct {
		Event string
		Env   kittensSSEEnvelope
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
		var env kittensSSEEnvelope
		if err := json.Unmarshal([]byte(data), &env); err != nil {
			t.Fatalf("decode kittens SSE %s JSON: %v (raw=%q)", evName, err, data)
		}
		out = append(out, struct {
			Event string
			Env   kittensSSEEnvelope
		}{Event: evName, Env: env})
	}
	return out
}

func TestKittensOnline2PLifecycleZeroLeakSSEAndGuestClaim(t *testing.T) {
	st := newTestState(t)
	mux := newTestMux(st)

	p1ID, p1JWT := signUserJWT(t, st, "kittens_host_p1")
	p1Hdrs := map[string]string{"Authorization": "Bearer " + p1JWT}

	guestRec := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session", map[string]any{
		"displayName": "Khách Mèo Nổ P2",
	}, nil)
	if guestRec.Code != http.StatusCreated {
		t.Fatalf("create guest P2 failed: %d %s", guestRec.Code, guestRec.Body.String())
	}
	var guestSess guestSessionResponse
	_ = json.Unmarshal(guestRec.Body.Bytes(), &guestSess)
	p2ID := guestSess.Profile.ID
	p2Hdrs := map[string]string{guestTokenHeader: guestSess.GuestToken}

	// 1. P1 creates an online Chaos 2P room.
	recCreate := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms", map[string]any{
		"mode":           "chaos",
		"maxPlayers":     2,
		"tableTheme":     "bomb_bunker",
		"avatarId":       "bomber",
		"turnTimeoutSec": 20,
		"nopeWindowMs":   4000,
	}, p1Hdrs)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("create kittens room = %d %s", recCreate.Code, recCreate.Body.String())
	}
	var created kittensRoomEnvelopeResponse
	_ = json.Unmarshal(recCreate.Body.Bytes(), &created)
	if created.Room.Status != "waiting" || len(created.Room.RoomCode) != 6 || created.Room.HostActorID != p1ID.String() {
		t.Fatalf("unexpected created kittens room: %+v", created.Room)
	}

	// 2. Public GET /api/minigames/kittens/rooms lists the open waiting room.
	recList := doJSON(t, mux, http.MethodGet, "/api/minigames/kittens/rooms", nil, nil)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), created.Room.RoomCode) {
		t.Fatalf("list kittens rooms = %d %s", recList.Code, recList.Body.String())
	}

	// 3. P2 joins by room code and updates avatar via /config.
	recJoin := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.RoomCode+"/join", map[string]any{
		"avatarId": "defuser",
	}, p2Hdrs)
	if recJoin.Code != http.StatusOK {
		t.Fatalf("join kittens room = %d %s", recJoin.Code, recJoin.Body.String())
	}
	recCfg := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/config", map[string]any{
		"avatarId": "ninja",
		"ready":    true,
	}, p2Hdrs)
	if recCfg.Code != http.StatusOK {
		t.Fatalf("config kittens room = %d %s", recCfg.Code, recCfg.Body.String())
	}

	// 4. Open 3 simultaneous SSE streams (P1, P2, Spectator) BEFORE start!
	sseCtx, cancelSSE := context.WithCancel(context.Background())
	p1SSE := newThreadSafeRecorder()
	p2SSE := newThreadSafeRecorder()
	specSSE := newThreadSafeRecorder()
	var sseWG sync.WaitGroup

	startStream := func(rec *threadSafeRecorder, rawURL string, authHeader string) {
		sseWG.Add(1)
		go func() {
			defer sseWG.Done()
			req := httptest.NewRequest(http.MethodGet, rawURL, nil).WithContext(sseCtx)
			if authHeader != "" {
				req.Header.Set("Authorization", authHeader)
			}
			mux.ServeHTTP(rec, req)
		}()
	}

	streamBase := "/api/minigames/kittens/rooms/" + created.Room.ID + "/stream"
	startStream(p1SSE, streamBase, "Bearer "+p1JWT)
	startStream(p2SSE, streamBase+"?guestToken="+url.QueryEscape(guestSess.GuestToken), "")
	startStream(specSSE, streamBase, "")

	waitFrames := func(rec *threadSafeRecorder, want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if len(parseKittensSSEFrames(t, rec.BodyString())) >= want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d SSE frames; got %d raw=%q", want, len(parseKittensSSEFrames(t, rec.BodyString())), rec.BodyString())
	}

	waitFrames(p1SSE, 1)
	waitFrames(p2SSE, 1)
	waitFrames(specSSE, 1)

	// 5. P1 starts match.
	recStart := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/start", map[string]any{}, p1Hdrs)
	if recStart.Code != http.StatusOK {
		t.Fatalf("start kittens room = %d %s", recStart.Code, recStart.Body.String())
	}

	// Replace live hands & drawPile deterministically so we can test EVERY sensitive secret!
	// Secret unique sentinel card IDs:
	// - P1-only secret hand card: "rainbow_ralph_99"
	// - P2-only secret hand card: "hairy_potato_88"
	// - DrawPile secret cards (top 3 seen ONLY by P1 via see_future!):
	//   [0] = "exploding_kitten_77"
	//   [1] = "catermelon_66"
	//   [2] = "beard_cat_55"
	//   [3] = "tacocat_44" (never even peeked!)
	mgr := kittensManagerForState(st)
	rm := mgr.getRoom(created.Room.ID)
	rm.mu.Lock()
	rm.Game.Players[0].Hand = []kittens.Card{
		{ID: "see_future_1", Code: kittens.CodeSeeFuture, Category: kittens.CategoryAction},
		{ID: "attack_1", Code: kittens.CodeAttack, Category: kittens.CategoryAction},
		{ID: "nope_1", Code: kittens.CodeNope, Category: kittens.CategoryInterrupt},
		{ID: "rainbow_ralph_99", Code: kittens.CodeRainbowRalph, Category: kittens.CategoryCat},
	}
	rm.Game.Players[1].Hand = []kittens.Card{
		{ID: "nope_2", Code: kittens.CodeNope, Category: kittens.CategoryInterrupt},
		{ID: "defuse_2", Code: kittens.CodeDefuse, Category: kittens.CategoryDefense},
		{ID: "hairy_potato_88", Code: kittens.CodeHairyPotato, Category: kittens.CategoryCat},
	}
	rm.Game.DrawPile = []kittens.Card{
		{ID: "exploding_kitten_77", Code: kittens.CodeExplodingKitten, Category: kittens.CategoryHazard},
		{ID: "catermelon_66", Code: kittens.CodeCatermelon, Category: kittens.CategoryCat},
		{ID: "beard_cat_55", Code: kittens.CodeBeardCat, Category: kittens.CategoryCat},
		{ID: "tacocat_44", Code: kittens.CodeTacocat, Category: kittens.CategoryCat},
	}
	rm.Game.DiscardPile = []kittens.Card{}
	rm.Game.TotalDeckSize = 11
	rm.Game.CurrentPlayerIndex = 0
	rm.Game.TurnsRemaining = 1
	rm.Game.Phase = kittens.PhaseWaitingTurn
	rm.Version++
	ver := rm.Version
	rm.mu.Unlock()
	publishKittensRoomUpdate(st, rm.ID, ver, "state_changed")

	// 6. P1 plays see_future -> P2 passes -> ONLY P1 sees privatePeekCards!
	rSee := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "play_card",
		"cardId": "see_future_1",
	}, p1Hdrs)
	if rSee.Code != http.StatusOK {
		t.Fatalf("play see_future = %d %s", rSee.Code, rSee.Body.String())
	}
	rPass1 := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "pass_nope",
	}, p2Hdrs)
	if rPass1.Code != http.StatusOK {
		t.Fatalf("p2 pass_nope = %d %s", rPass1.Code, rPass1.Body.String())
	}
	// Verify P2's HTTP response to pass_nope does NOT leak P1's privatePeekCards!
	if strings.Contains(rPass1.Body.String(), "catermelon_66") || strings.Contains(rPass1.Body.String(), "beard_cat_55") || strings.Contains(rPass1.Body.String(), "exploding_kitten_77") {
		t.Fatalf("HTTP ZERO-LEAK FAILURE: P2 response leaked P1's privatePeekCards: %s", rPass1.Body.String())
	}
	// Verify P1 GET sees own privatePeekCards (3 cards) and NEVER sees tacocat_44 or hairy_potato_88!
	rGetP1 := doJSON(t, mux, http.MethodGet, "/api/minigames/kittens/rooms/"+created.Room.ID, nil, p1Hdrs)
	var p1Room kittensRoomEnvelopeResponse
	_ = json.Unmarshal(rGetP1.Body.Bytes(), &p1Room)
	if len(p1Room.Room.GameState.PrivatePeekCards) != 3 || p1Room.Room.GameState.PrivatePeekCards[0].ID != "exploding_kitten_77" {
		t.Fatalf("P1 should see 3 privatePeekCards, got %+v", p1Room.Room.GameState.PrivatePeekCards)
	}
	if strings.Contains(rGetP1.Body.String(), "hairy_potato_88") || strings.Contains(rGetP1.Body.String(), "tacocat_44") {
		t.Fatalf("HTTP ZERO-LEAK FAILURE: P1 saw P2 hand or deep drawPile: %s", rGetP1.Body.String())
	}

	// 7. P1 plays attack -> P2 plays NOPE -> P1 plays YUP -> P2 passes -> P2 gets 2 turns!
	if r := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "play_card", "cardId": "attack_1",
	}, p1Hdrs); r.Code != http.StatusOK {
		t.Fatalf("play attack = %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "play_nope", "cardId": "nope_2",
	}, p2Hdrs); r.Code != http.StatusOK {
		t.Fatalf("p2 nope = %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "play_nope", "cardId": "nope_1",
	}, p1Hdrs); r.Code != http.StatusOK {
		t.Fatalf("p1 yup = %d %s", r.Code, r.Body.String())
	}
	rPass2 := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "pass_nope",
	}, p2Hdrs)
	if rPass2.Code != http.StatusOK {
		t.Fatalf("p2 pass yup = %d %s", rPass2.Code, rPass2.Body.String())
	}
	var afterAttack kittensRoomEnvelopeResponse
	_ = json.Unmarshal(rPass2.Body.Bytes(), &afterAttack)
	if afterAttack.Room.GameState.CurrentPlayerID != p2ID || afterAttack.Room.GameState.TurnsRemaining != 2 {
		t.Fatalf("after Yup'd attack, expected P2 with 2 turns, got cur=%s turns=%d",
			afterAttack.Room.GameState.CurrentPlayerID, afterAttack.Room.GameState.TurnsRemaining)
	}

	// 8. P2 draws exploding_kitten_77 -> auto-Defuses (defuse_2) -> places bomb at insertIndex 1!
	rDrawBomb := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "draw_card",
	}, p2Hdrs)
	if rDrawBomb.Code != http.StatusOK {
		t.Fatalf("p2 draw bomb = %d %s", rDrawBomb.Code, rDrawBomb.Body.String())
	}
	rPlace := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action":      "place_bomb",
		"insertIndex": 1,
	}, p2Hdrs)
	if rPlace.Code != http.StatusOK {
		t.Fatalf("p2 place_bomb = %d %s", rPlace.Code, rPlace.Body.String())
	}
	// P2 has 1 stacked turn remaining -> P2 draws catermelon_66 (safe!) -> turn passes to P1!
	if r := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "draw_card",
	}, p2Hdrs); r.Code != http.StatusOK {
		t.Fatalf("p2 second draw = %d %s", r.Code, r.Body.String())
	}

	// 9. P1 draws exploding_kitten_77 with NO Defuse -> KA-BOOM! P2 wins!
	rBoom := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "draw_card",
	}, p1Hdrs)
	if rBoom.Code != http.StatusOK {
		t.Fatalf("p1 draw fatal bomb = %d %s", rBoom.Code, rBoom.Body.String())
	}
	var finished kittensRoomEnvelopeResponse
	_ = json.Unmarshal(rBoom.Body.Bytes(), &finished)
	if finished.Room.Status != "finished" || finished.Room.GameState.Phase != kittens.PhaseMatchOver || finished.Room.GameState.WinnerID != p2ID {
		t.Fatalf("expected P2 victory, got status=%s phase=%s winner=%s",
			finished.Room.Status, finished.Room.GameState.Phase, finished.Room.GameState.WinnerID)
	}

	// Let SSE subscribers drain final state_update, then cancel streams cleanly.
	time.Sleep(80 * time.Millisecond)
	cancelSSE()
	sseWG.Wait()

	// === ZERO-LEAK SSE WIRE AUDIT ===
	p1Raw := p1SSE.BodyString()
	p2Raw := p2SSE.BodyString()
	specRaw := specSSE.BodyString()

	// 0 opponent hand leaks:
	// Note: once P1 exploded, P1's remaining hand (rainbow_ralph_99) publicly entered DiscardPile on elimination,
	// so verify BEFORE elimination (all non-match_over frames) AND check P2's surviving secret card (hairy_potato_88)
	// NEVER appeared anywhere in P1 or Spectator raw wire bytes!
	if strings.Contains(p1Raw, "hairy_potato_88") {
		t.Fatalf("SSE ZERO-LEAK FAILURE: P1 wire stream leaked P2 hand card hairy_potato_88")
	}
	if strings.Contains(specRaw, "hairy_potato_88") {
		t.Fatalf("SSE ZERO-LEAK FAILURE: Spectator wire stream leaked P2 hand card hairy_potato_88")
	}
	// 0 drawPile card leaks: tacocat_44 stayed in drawPile all match -> NEVER in P1, P2, or Spectator!
	for label, raw := range map[string]string{"P1": p1Raw, "P2": p2Raw, "Spectator": specRaw} {
		if strings.Contains(raw, "tacocat_44") {
			t.Fatalf("SSE ZERO-LEAK FAILURE: %s wire stream leaked drawPile card tacocat_44", label)
		}
		if strings.Contains(raw, "beard_cat_55") && label != "P1" {
			t.Fatalf("SSE ZERO-LEAK FAILURE: %s wire stream leaked P1 privatePeekCards beard_cat_55", label)
		}
		if strings.Contains(raw, "insertIndex") {
			t.Fatalf("SSE ZERO-LEAK FAILURE: %s wire stream leaked secret insertIndex", label)
		}
	}

	// Strict frame-by-frame myActorId + empty opponent hand + empty privatePeekCards verification!
	for _, fr := range parseKittensSSEFrames(t, p1Raw) {
		if fr.Env.Room.MyActorID == nil || *fr.Env.Room.MyActorID != p1ID.String() {
			t.Fatalf("P1 SSE frame myActorId mismatch: %v", fr.Env.Room.MyActorID)
		}
		if fr.Env.Room.GameState != nil {
			for _, pl := range fr.Env.Room.GameState.Players {
				if pl.ID != p1ID.String() && len(pl.Hand) != 0 {
					t.Fatalf("P1 SSE frame exposed opponent %s hand (%d cards)", pl.ID, len(pl.Hand))
				}
			}
		}
	}
	for _, fr := range parseKittensSSEFrames(t, p2Raw) {
		if fr.Env.Room.MyActorID == nil || *fr.Env.Room.MyActorID != p2ID {
			t.Fatalf("P2 SSE frame myActorId mismatch: %v", fr.Env.Room.MyActorID)
		}
		if fr.Env.Room.GameState != nil {
			if len(fr.Env.Room.GameState.PrivatePeekCards) != 0 {
				t.Fatalf("P2 SSE frame leaked privatePeekCards: %+v", fr.Env.Room.GameState.PrivatePeekCards)
			}
			for _, pl := range fr.Env.Room.GameState.Players {
				if pl.ID != p2ID && len(pl.Hand) != 0 {
					t.Fatalf("P2 SSE frame exposed opponent %s hand (%d cards)", pl.ID, len(pl.Hand))
				}
			}
		}
	}
	for _, fr := range parseKittensSSEFrames(t, specRaw) {
		if fr.Env.Room.MyActorID != nil {
			t.Fatalf("Spectator SSE frame must have nil myActorId, got %q", *fr.Env.Room.MyActorID)
		}
		if fr.Env.Room.GameState != nil {
			if len(fr.Env.Room.GameState.PrivatePeekCards) != 0 {
				t.Fatalf("Spectator SSE frame leaked privatePeekCards")
			}
			for _, pl := range fr.Env.Room.GameState.Players {
				if len(pl.Hand) != 0 {
					t.Fatalf("Spectator SSE frame exposed player %s hand", pl.ID)
				}
			}
		}
	}

	// 10. Verify Leaderboard, History, Guest Rename, and Guest Claim!
	lbRec := doJSON(t, mux, http.MethodGet, "/api/minigames/kittens/leaderboard?mode=chaos&sort=elo", nil, p2Hdrs)
	if lbRec.Code != http.StatusOK {
		t.Fatalf("kittens leaderboard = %d %s", lbRec.Code, lbRec.Body.String())
	}
	var lbResp mgmodel.KittensLeaderboardResponse
	_ = json.Unmarshal(lbRec.Body.Bytes(), &lbResp)
	if lbResp.Total != 1 || lbResp.MyEntry == nil || lbResp.MyEntry.PlayerID != p2ID || lbResp.MyEntry.ChaosWins != 1 || lbResp.MyEntry.DefusesUsed != 1 {
		t.Fatalf("unexpected kittens leaderboard: %+v myEntry=%+v", lbResp, lbResp.MyEntry)
	}

	// Rename guest -> verify reflected on Kittens leaderboard.
	if r := doJSON(t, mux, http.MethodPatch, "/api/minigames/guest-session", map[string]any{
		"displayName": "Mèo Bất Tử VIP",
	}, p2Hdrs); r.Code != http.StatusOK {
		t.Fatalf("patch guest name = %d %s", r.Code, r.Body.String())
	}
	lbRenamed := doJSON(t, mux, http.MethodGet, "/api/minigames/kittens/leaderboard?search=B%E1%BA%A5t+T%E1%BB%AD", nil, nil)
	if lbRenamed.Code != http.StatusOK || !strings.Contains(lbRenamed.Body.String(), "Mèo Bất Tử VIP") {
		t.Fatalf("renamed guest missing from kittens leaderboard: %d %s", lbRenamed.Code, lbRenamed.Body.String())
	}

	// Match history for P2 guest.
	histRec := doJSON(t, mux, http.MethodGet, "/api/minigames/kittens/history?limit=10", nil, p2Hdrs)
	var histResp kittensHistoryResponse
	_ = json.Unmarshal(histRec.Body.Bytes(), &histResp)
	if histRec.Code != http.StatusOK || len(histResp.Matches) != 1 || !histResp.Matches[0].Won || !histResp.Matches[0].Survived {
		t.Fatalf("unexpected kittens history: %d %+v", histRec.Code, histResp)
	}

	// Guest claim -> transfers Kittens stats & history to registered user!
	p2NewUserID, p2NewUserJWT := signUserJWT(t, st, "claimed_kittens_hero")
	claimRec := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session/claim", map[string]any{
		"guestToken": guestSess.GuestToken,
	}, map[string]string{"Authorization": "Bearer " + p2NewUserJWT})
	if claimRec.Code != http.StatusOK {
		t.Fatalf("claim guest = %d %s", claimRec.Code, claimRec.Body.String())
	}
	var claimResp claimGuestResponse
	_ = json.Unmarshal(claimRec.Body.Bytes(), &claimResp)
	if !claimResp.Claimed || claimResp.MergedGames < 1 || claimResp.UserID != p2NewUserID.String() {
		t.Fatalf("unexpected claim response: %+v", claimResp)
	}
	histClaimed := doJSON(t, mux, http.MethodGet, "/api/minigames/kittens/history?limit=10", nil, map[string]string{
		"Authorization": "Bearer " + p2NewUserJWT,
	})
	var claimedHist kittensHistoryResponse
	_ = json.Unmarshal(histClaimed.Body.Bytes(), &claimedHist)
	if len(claimedHist.Matches) != 1 || !claimedHist.Matches[0].Won {
		t.Fatalf("claimed user missing kittens history: %+v", claimedHist)
	}
}

func TestKittensSoloAIEmoteAndLeaveTakeover(t *testing.T) {
	st := newTestState(t)
	mux := newTestMux(st)

	_, jwtTok := signUserJWT(t, st, "kittens_solo_p1")
	hdrs := map[string]string{"Authorization": "Bearer " + jwtTok}

	// Create Solo AI match (auto-starts with 3 AI opponents in Imploding mode).
	rec := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms", map[string]any{
		"mode":         "imploding",
		"maxPlayers":   4,
		"isSoloAi":     true,
		"aiDifficulty": "hard",
		"avatarId":     "wizard",
	}, hdrs)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create solo kittens = %d %s", rec.Code, rec.Body.String())
	}
	var created kittensRoomEnvelopeResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.Room.Status != "playing" || len(created.Room.Players) != 4 || created.Room.GameState == nil {
		t.Fatalf("unexpected solo kittens room: %+v", created.Room)
	}

	// Emote works cleanly without breaking game state.
	rEmote := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action":  "send_emote",
		"emoteId": "boom",
	}, hdrs)
	if rEmote.Code != http.StatusOK || !strings.Contains(rEmote.Body.String(), `"emoteId":"boom"`) {
		t.Fatalf("send_emote failed: %d %s", rEmote.Code, rEmote.Body.String())
	}

	// Draw card on human turn, then step AI.
	rDraw := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
		"action": "draw_card",
	}, hdrs)
	if rDraw.Code != http.StatusOK {
		t.Fatalf("draw_card = %d %s", rDraw.Code, rDraw.Body.String())
	}
	var afterDraw kittensRoomEnvelopeResponse
	_ = json.Unmarshal(rDraw.Body.Bytes(), &afterDraw)
	if afterDraw.Room.GameState.Phase == kittens.PhaseAwaitingDefusePlace {
		_ = doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
			"action": "place_bomb", "insertIndex": 0,
		}, hdrs)
	} else if afterDraw.Room.GameState.Phase == kittens.PhaseAwaitingImplodingPlace {
		_ = doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/action", map[string]any{
			"action": "place_imploding", "insertIndex": 0,
		}, hdrs)
	}

	rStep := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/step-ai", map[string]any{}, hdrs)
	if rStep.Code != http.StatusOK {
		t.Fatalf("step-ai = %d %s", rStep.Code, rStep.Body.String())
	}

	// Leave deletes solo room cleanly since 0 humans remain.
	rLeave := doJSON(t, mux, http.MethodPost, "/api/minigames/kittens/rooms/"+created.Room.ID+"/leave", map[string]any{}, hdrs)
	if rLeave.Code != http.StatusOK {
		t.Fatalf("leave = %d %s", rLeave.Code, rLeave.Body.String())
	}
}

func TestKittensBackendZeroEmEnDashesAndLineLimits(t *testing.T) {
	files := []string{
		filepath.Join("..", "..", "db", "schema_minigame_kittens.go"),
		filepath.Join("..", "..", "db", "db.go"),
		filepath.Join("..", "..", "redisclient", "keys.go"),
		filepath.Join("..", "..", "models", "minigame", "kittens_models.go"),
		filepath.Join("..", "..", "models", "minigame", "kittens_queries.go"),
		filepath.Join("..", "..", "models", "minigame", "queries.go"),
		filepath.Join("..", "..", "minigame", "kittens", "types.go"),
		filepath.Join("..", "..", "minigame", "kittens", "decks.go"),
		filepath.Join("..", "..", "minigame", "kittens", "rules.go"),
		filepath.Join("..", "..", "minigame", "kittens", "engine.go"),
		filepath.Join("..", "..", "minigame", "kittens", "actions.go"),
		filepath.Join("..", "..", "minigame", "kittens", "combos.go"),
		filepath.Join("..", "..", "minigame", "kittens", "projection.go"),
		filepath.Join("..", "..", "minigame", "kittens", "ai_bot.go"),
		filepath.Join("..", "..", "minigame", "kittens", "scoring.go"),
		"kittens_dto.go",
		"kittens_room_store.go",
		"kittens_handlers.go",
		"kittens_stats_handlers.go",
		"kittens_sse.go",
	}

	for _, rel := range files {
		raw, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		text := string(raw)
		if strings.ContainsAny(text, "\u2014\u2013") {
			t.Errorf("%s contains forbidden em/en dash", rel)
		}
		lines := strings.Count(text, "\n") + 1
		if lines > 1000 {
			t.Errorf("%s has %d lines (exceeds 1000-line cap)", rel, lines)
		}
	}
}
