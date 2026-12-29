package minigamehandler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/monopoly"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

func newTestState(t *testing.T) *state.AppState {
	t.Helper()
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		AccessTokenSecret: "minigame-test-jwt-secret",
		SessionSecret:     "minigame-test-session-secret",
		CorsOrigin:        "http://localhost:3000",
		AppURL:            "http://localhost:3000",
		ImagesDir:         t.TempDir(),
	}
	return &state.AppState{
		Config:       cfg,
		CookieSigner: state.DeriveCookieKey(cfg.SessionSecret),
		StartTime:    time.Now(),
		ImagesDir:    cfg.ImagesDir,
		Realtime:     realtime.NewRealtimeHub(),
		Presence:     presence.NewPresenceHub(),
	}
}

func newTestMux(st *state.AppState) *http.ServeMux {
	mux := http.NewServeMux()
	RegisterJSONRoutes(mux, st)
	RegisterSSERoutes(mux, st)
	return mux
}

func signUserJWT(t *testing.T, st *state.AppState, username string) (uuid.UUID, string) {
	t.Helper()
	uid := base.GenerateUUID()
	tok, err := middleware.SignJWT(middleware.JwtUser{
		ID:       uid,
		Username: username,
		Email:    username + "@codeandcafe.com",
	}, st.Config.AccessTokenSecret)
	if err != nil {
		t.Fatalf("SignJWT failed: %v", err)
	}
	return uid, tok
}

func doJSON(t *testing.T, mux http.Handler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("marshal body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestGuestSessionLifecycleAndClaimIntoRegisteredAccount(t *testing.T) {
	st := newTestState(t)
	mux := newTestMux(st)

	// 1. POST /api/minigames/guest-session creates a signed guest profile and sets cookie.
	rec := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session", map[string]any{
		"displayName": "Minh Khách",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST guest-session = %d %s", rec.Code, rec.Body.String())
	}
	var created guestSessionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode guest-session: %v", err)
	}
	if created.GuestToken == "" || created.Profile.DisplayName != "Minh Khách" {
		t.Fatalf("unexpected created guest: %+v", created)
	}
	setCookie := rec.Header().Get("Set-Cookie")
	if !strings.Contains(setCookie, guestCookieName+"=") {
		t.Fatalf("missing %s Set-Cookie header: %q", guestCookieName, setCookie)
	}

	// 2. GET /api/minigames/guest-session verifies signed X-Guest-Token header.
	recGet := doJSON(t, mux, http.MethodGet, "/api/minigames/guest-session", nil, map[string]string{
		guestTokenHeader: created.GuestToken,
	})
	if recGet.Code != http.StatusOK || !strings.Contains(recGet.Body.String(), "Minh Khách") {
		t.Fatalf("GET guest-session = %d %s", recGet.Code, recGet.Body.String())
	}

	// Tampered guest token must fail with 401.
	recBad := doJSON(t, mux, http.MethodGet, "/api/minigames/guest-session", nil, map[string]string{
		guestTokenHeader: "tampered-signature-value",
	})
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("tampered guest token = %d, want 401", recBad.Code)
	}

	// 3. PATCH /api/minigames/guest-session renames guest profile cleanly.
	recPatch := doJSON(t, mux, http.MethodPatch, "/api/minigames/guest-session", map[string]any{
		"displayName": "Tỷ Phú Sài Gòn",
	}, map[string]string{guestTokenHeader: created.GuestToken})
	if recPatch.Code != http.StatusOK || !strings.Contains(recPatch.Body.String(), "Tỷ Phú Sài Gòn") {
		t.Fatalf("PATCH guest-session = %d %s", recPatch.Code, recPatch.Body.String())
	}

	// Seed a finished match for this guest so claiming merges stats & leaderboard cleanly.
	guestUUID := uuid.MustParse(created.Profile.ID)
	mgr := managerForState(st)
	mgr.recordMemMatch(mgmodel.MatchRecordInput{
		MatchID:          base.GenerateUUID(),
		RoomCode:         "SOLO01",
		Mode:             "solo_ai",
		RuleMode:         "official",
		BotDifficulty:    "hard",
		WinnerPlayerType: "guest",
		WinnerPlayerID:   &guestUUID,
		WinnerName:       "Tỷ Phú Sài Gòn",
		TotalTurns:       42,
		DurationSeconds:  300,
		CreatedAt:        time.Now().Add(-5 * time.Minute),
		FinishedAt:       time.Now(),
		Players: []mgmodel.MatchPlayerInput{{
			PlayerType:            "guest",
			PlayerID:              &guestUUID,
			DisplayName:           "Tỷ Phú Sài Gòn",
			TokenID:               "dragon",
			Placement:             1,
			NetWorth:              42000,
			FinalCash:             18000,
			PropertiesOwned:       12,
			MonopoliesCount:       3,
			BankruptciesInflicted: 1,
			Score:                 65000,
			EloDelta:              28,
		}},
	})

	// 4. POST /api/minigames/guest-session/claim merges guest stats into registered user!
	userID, jwtTok := signUserJWT(t, st, "hieulm")
	recClaim := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session/claim", map[string]any{
		"guestToken": created.GuestToken,
	}, map[string]string{"Authorization": "Bearer " + jwtTok})
	if recClaim.Code != http.StatusOK {
		t.Fatalf("claim failed: %d %s", recClaim.Code, recClaim.Body.String())
	}
	var claimResp claimGuestResponse
	_ = json.Unmarshal(recClaim.Body.Bytes(), &claimResp)
	if !claimResp.Claimed || claimResp.MergedGames != 1 || claimResp.UserID != userID.String() {
		t.Fatalf("unexpected claimResp: %+v", claimResp)
	}

	// Verify leaderboard now shows registered user and 0 duplicate guest entries!
	recLB := doJSON(t, mux, http.MethodGet, "/api/minigames/monopoly/leaderboard?filter=registered&ruleMode=official&sort=elo", nil, map[string]string{
		"Authorization": "Bearer " + jwtTok,
	})
	if recLB.Code != http.StatusOK {
		t.Fatalf("leaderboard = %d %s", recLB.Code, recLB.Body.String())
	}
	var lb mgmodel.LeaderboardResponse
	_ = json.Unmarshal(recLB.Body.Bytes(), &lb)
	if lb.Total != 1 || len(lb.Entries) != 1 || lb.Entries[0].PlayerID != userID.String() || lb.MyEntry == nil || lb.MyEntry.Rank != 1 {
		t.Fatalf("unexpected registered leaderboard after claim: %+v", lb)
	}
	recGuestLB := doJSON(t, mux, http.MethodGet, "/api/minigames/monopoly/leaderboard?filter=guest&ruleMode=official", nil, nil)
	var glb mgmodel.LeaderboardResponse
	_ = json.Unmarshal(recGuestLB.Body.Bytes(), &glb)
	if glb.Total != 0 {
		t.Fatalf("expected guest row deleted after claim, got total=%d", glb.Total)
	}
}

func TestOnlineRoomJoinStartActionStepAIAndSSEStream(t *testing.T) {
	st := newTestState(t)
	mux := newTestMux(st)

	// Registered host + Signed guest opponent!
	_, hostJWT := signUserJWT(t, st, "host_user")
	guestRec := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session", map[string]any{
		"displayName": "Khách Mời",
	}, nil)
	var guestSess guestSessionResponse
	_ = json.Unmarshal(guestRec.Body.Bytes(), &guestSess)

	// 1. Host creates an online room (waiting lobby).
	recCreate := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms", map[string]any{
		"name":          "Phòng VIP Hà Nội",
		"mode":          "online_mixed",
		"maxPlayers":    3,
		"botCount":      1,
		"botDifficulty": "medium",
		"tokenId":       "dragon",
	}, map[string]string{"Authorization": "Bearer " + hostJWT})
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("create room = %d %s", recCreate.Code, recCreate.Body.String())
	}
	var env roomEnvelopeResponse
	if err := json.Unmarshal(recCreate.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode room: %v", err)
	}
	if env.Room.Status != "waiting" || len(env.Room.Code) != 6 || len(env.Room.Players) != 1 {
		t.Fatalf("unexpected waiting room: %+v", env.Room)
	}

	// 2. Public GET /rooms lists the waiting room.
	recList := doJSON(t, mux, http.MethodGet, "/api/minigames/monopoly/rooms", nil, nil)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), env.Room.Code) {
		t.Fatalf("list rooms = %d %s", recList.Code, recList.Body.String())
	}

	// 3. Open SSE stream BEFORE guest joins to verify live `connected` + `state_update` frames!
	sseCtx, cancelSSE := context.WithCancel(context.Background())
	sseReq := httptest.NewRequest(http.MethodGet, "/api/minigames/monopoly/rooms/"+env.Room.Code+"/stream?guestToken="+guestSess.GuestToken, nil).WithContext(sseCtx)
	sseRec := httptest.NewRecorder()
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		mux.ServeHTTP(sseRec, sseReq)
	}()

	// Wait briefly for SSE subscriber to attach and emit `event: connected`.
	time.Sleep(40 * time.Millisecond)

	// 4. Guest joins by 6-char room code!
	recJoin := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+env.Room.Code+"/join", map[string]any{
		"tokenId": "lotus",
	}, map[string]string{guestTokenHeader: guestSess.GuestToken})
	if recJoin.Code != http.StatusOK {
		t.Fatalf("join room = %d %s", recJoin.Code, recJoin.Body.String())
	}
	var joinedEnv roomEnvelopeResponse
	_ = json.Unmarshal(recJoin.Body.Bytes(), &joinedEnv)
	if len(joinedEnv.Room.Players) != 2 {
		t.Fatalf("expected 2 players after join, got %d", len(joinedEnv.Room.Players))
	}

	// 5. Host starts the match (adds 1 AI bot -> 3 players total!).
	recStart := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+env.Room.ID+"/start", map[string]any{}, map[string]string{
		"Authorization": "Bearer " + hostJWT,
	})
	if recStart.Code != http.StatusOK {
		t.Fatalf("start room = %d %s", recStart.Code, recStart.Body.String())
	}
	var startedEnv roomEnvelopeResponse
	_ = json.Unmarshal(recStart.Body.Bytes(), &startedEnv)
	if startedEnv.Room.Status != "playing" || startedEnv.Room.GameState == nil || len(startedEnv.Room.GameState.Players) != 3 {
		t.Fatalf("unexpected started room: status=%s players=%d", startedEnv.Room.Status, len(startedEnv.Room.Players))
	}

	// Allow SSE goroutine to flush state_update frames, then close stream cleanly.
	time.Sleep(50 * time.Millisecond)
	cancelSSE()
	<-sseDone

	sseBody := sseRec.Body.String()
	if !strings.Contains(sseBody, "event: connected\n") {
		t.Fatalf("SSE stream missing connected event: %q", sseBody)
	}
	if !strings.Contains(sseBody, "event: state_update\n") {
		t.Fatalf("SSE stream missing live state_update event: %q", sseBody)
	}

	// 6. Test Solo-AI auto-start + action + step-ai + history!
	recSolo := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms", map[string]any{
		"mode":          "solo_ai",
		"maxPlayers":    2,
		"botDifficulty": "easy",
		"tokenId":       "nonla",
		"rules": map[string]any{
			"freeParkingPot": false,
			"doubleGoSalary": false,
			"turnLimit":      0,
		},
	}, map[string]string{guestTokenHeader: guestSess.GuestToken})
	if recSolo.Code != http.StatusCreated {
		t.Fatalf("create solo room = %d %s", recSolo.Code, recSolo.Body.String())
	}
	var soloEnv roomEnvelopeResponse
	_ = json.Unmarshal(recSolo.Body.Bytes(), &soloEnv)
	if soloEnv.Room.Status != "playing" || soloEnv.Room.GameState == nil || soloEnv.Room.RuleMode != monopoly.RuleOfficial {
		t.Fatalf("unexpected solo room: %+v", soloEnv.Room)
	}

	// If bot won roll-off, call step-ai until it's the guest's turn, then guest rolls!
	for step := 0; step < 15; step++ {
		gs := soloEnv.Room.GameState
		cur := gs.Players[gs.CurrentPlayerIndex]
		if cur.PlayerType != monopoly.PlayerTypeBot && gs.Phase == "pre_roll" {
			break
		}
		recStep := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+soloEnv.Room.ID+"/step-ai", map[string]any{}, map[string]string{
			guestTokenHeader: guestSess.GuestToken,
		})
		if recStep.Code != http.StatusOK {
			t.Fatalf("step-ai failed: %d %s", recStep.Code, recStep.Body.String())
		}
		var stepResp stepAIResponse
		_ = json.Unmarshal(recStep.Body.Bytes(), &stepResp)
		soloEnv.Room = stepResp.Room
		if soloEnv.Room.GameState.Phase == "auction" && soloEnv.Room.GameState.ActiveAuction != nil &&
			soloEnv.Room.GameState.ActiveAuction.CurrentBidderID != nil &&
			*soloEnv.Room.GameState.ActiveAuction.CurrentBidderID == guestSess.Profile.ID {
			recPass := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+soloEnv.Room.ID+"/action", map[string]any{
				"type": "auction_pass",
			}, map[string]string{guestTokenHeader: guestSess.GuestToken})
			if recPass.Code != http.StatusOK {
				t.Fatalf("guest auction_pass failed: %d %s", recPass.Code, recPass.Body.String())
			}
			_ = json.Unmarshal(recPass.Body.Bytes(), &soloEnv)
		}
	}

	// Guest rolls dice using action endpoint!
	if soloEnv.Room.GameState.Players[soloEnv.Room.GameState.CurrentPlayerIndex].ID == guestSess.Profile.ID {
		recRoll := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+soloEnv.Room.ID+"/action", map[string]any{
			"type": "roll_dice",
		}, map[string]string{guestTokenHeader: guestSess.GuestToken})
		if recRoll.Code != http.StatusOK {
			t.Fatalf("guest roll_dice = %d %s", recRoll.Code, recRoll.Body.String())
		}
		var afterRoll roomEnvelopeResponse
		_ = json.Unmarshal(recRoll.Body.Bytes(), &afterRoll)
		if afterRoll.Room.GameState.LastDice == nil || len(afterRoll.Room.GameState.LastDice) != 2 {
			t.Fatalf("expected non-empty LastDice after roll_dice: %+v", afterRoll.Room.GameState)
		}
	}

	// Guest leaves solo room -> room cleaned up!
	recLeave := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+soloEnv.Room.ID+"/leave", map[string]any{}, map[string]string{
		guestTokenHeader: guestSess.GuestToken,
	})
	if recLeave.Code != http.StatusOK {
		t.Fatalf("leave room = %d %s", recLeave.Code, recLeave.Body.String())
	}
	recGone := doJSON(t, mux, http.MethodGet, "/api/minigames/monopoly/rooms/"+soloEnv.Room.ID, nil, nil)
	if recGone.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after solo player left, got %d", recGone.Code)
	}
}

func TestLeaderboardFiltersSortingAndHistory(t *testing.T) {
	st := newTestState(t)
	mux := newTestMux(st)
	mgr := managerForState(st)

	userID, userJWT := signUserJWT(t, st, "typhu_pro")
	guestRec := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session", map[string]any{"displayName": "Khách Pro"}, nil)
	var gs guestSessionResponse
	_ = json.Unmarshal(guestRec.Body.Bytes(), &gs)
	guestID := uuid.MustParse(gs.Profile.ID)

	now := time.Now().UTC()
	// Official match won by guest (higher score) + House match won by registered user.
	mgr.recordMemMatch(mgmodel.MatchRecordInput{
		MatchID: base.GenerateUUID(), RoomCode: "OFF001", Mode: "online_pvp", RuleMode: "official",
		BotDifficulty: "medium", WinnerPlayerType: "guest", WinnerPlayerID: &guestID, WinnerName: "Khách Pro",
		TotalTurns: 35, DurationSeconds: 400, CreatedAt: now.Add(-10 * time.Minute), FinishedAt: now.Add(-2 * time.Minute),
		Players: []mgmodel.MatchPlayerInput{
			{PlayerType: "guest", PlayerID: &guestID, DisplayName: "Khách Pro", TokenID: "lotus", Placement: 1, NetWorth: 38000, Score: 52000, EloDelta: 30},
			{PlayerType: "user", PlayerID: &userID, DisplayName: "typhu_pro", Username: "typhu_pro", TokenID: "vespa", Placement: 2, NetWorth: 12000, Score: 15000, EloDelta: -18},
		},
	})
	mgr.recordMemMatch(mgmodel.MatchRecordInput{
		MatchID: base.GenerateUUID(), RoomCode: "HSE001", Mode: "solo_ai", RuleMode: "house",
		BotDifficulty: "easy", WinnerPlayerType: "user", WinnerPlayerID: &userID, WinnerName: "typhu_pro",
		TotalTurns: 60, DurationSeconds: 200, CreatedAt: now.Add(-5 * time.Minute), FinishedAt: now,
		Players: []mgmodel.MatchPlayerInput{
			{PlayerType: "user", PlayerID: &userID, DisplayName: "typhu_pro", Username: "typhu_pro", TokenID: "vespa", Placement: 1, NetWorth: 55000, Score: 60000, EloDelta: 20},
		},
	})

	// Sort by peak_net_worth across all players -> user (55,000K) beats guest (38,000K)!
	recNW := doJSON(t, mux, http.MethodGet, "/api/minigames/monopoly/leaderboard?filter=all&ruleMode=all&sort=peak_net_worth", nil, map[string]string{
		"Authorization": "Bearer " + userJWT,
	})
	if recNW.Code != http.StatusOK {
		t.Fatalf("leaderboard peak_net_worth = %d %s", recNW.Code, recNW.Body.String())
	}
	var lbNW mgmodel.LeaderboardResponse
	_ = json.Unmarshal(recNW.Body.Bytes(), &lbNW)
	if len(lbNW.Entries) != 2 || lbNW.Entries[0].PlayerID != userID.String() || lbNW.MyEntry == nil || lbNW.MyEntry.Rank != 1 {
		t.Fatalf("unexpected peak_net_worth ranking: %+v", lbNW)
	}

	// Filter=guest with sort=elo -> returns only guest!
	recG := doJSON(t, mux, http.MethodGet, "/api/minigames/monopoly/leaderboard?filter=guest&ruleMode=official&sort=elo", nil, map[string]string{
		guestTokenHeader: gs.GuestToken,
	})
	var lbG mgmodel.LeaderboardResponse
	_ = json.Unmarshal(recG.Body.Bytes(), &lbG)
	if len(lbG.Entries) != 1 || lbG.Entries[0].PlayerType != "guest" || lbG.MyEntry == nil || lbG.MyEntry.Rank != 1 {
		t.Fatalf("unexpected guest filter ranking: %+v", lbG)
	}

	// GET /api/minigames/monopoly/history returns 2 matches for user and 1 for guest!
	recHist := doJSON(t, mux, http.MethodGet, "/api/minigames/monopoly/history", nil, map[string]string{
		"Authorization": "Bearer " + userJWT,
	})
	var hist historyResponse
	_ = json.Unmarshal(recHist.Body.Bytes(), &hist)
	if hist.Total != 2 || len(hist.Items) != 2 {
		t.Fatalf("expected 2 history items for user, got %+v", hist)
	}
}

func TestPrivateRoomVisibilityAndWireEventTypeMapping(t *testing.T) {
	st := newTestState(t)
	mux := newTestMux(st)

	_, hostJWT := signUserJWT(t, st, "private_host")
	guestRec := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session", map[string]any{"displayName": "Khách Ngoài"}, nil)
	var gs guestSessionResponse
	_ = json.Unmarshal(guestRec.Body.Bytes(), &gs)

	// Host creates a private online room.
	recCreate := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms", map[string]any{
		"name":       "Phòng Riêng Tư",
		"mode":       "online_pvp",
		"maxPlayers": 2,
		"isPrivate":  true,
		"tokenId":    "dragon",
	}, map[string]string{"Authorization": "Bearer " + hostJWT})
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("create private room = %d %s", recCreate.Code, recCreate.Body.String())
	}
	var created roomEnvelopeResponse
	_ = json.Unmarshal(recCreate.Body.Bytes(), &created)
	if !created.Room.IsPrivate {
		t.Fatalf("expected room.isPrivate=true")
	}

	// Unseated outsider MUST NOT see private room in public GET /rooms.
	recPublicList := doJSON(t, mux, http.MethodGet, "/api/minigames/monopoly/rooms", nil, map[string]string{
		guestTokenHeader: gs.GuestToken,
	})
	if strings.Contains(recPublicList.Body.String(), created.Room.Code) {
		t.Fatalf("private room leaked in public room listing: %s", recPublicList.Body.String())
	}

	// Seated host DOES see their private room in GET /rooms, and outsider CAN still join by 6-char code!
	recHostList := doJSON(t, mux, http.MethodGet, "/api/minigames/monopoly/rooms", nil, map[string]string{
		"Authorization": "Bearer " + hostJWT,
	})
	if !strings.Contains(recHostList.Body.String(), created.Room.Code) {
		t.Fatalf("host should see own private room in GET /rooms")
	}
	recJoin := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+created.Room.Code+"/join", map[string]any{
		"tokenId": "lotus",
	}, map[string]string{guestTokenHeader: gs.GuestToken})
	if recJoin.Code != http.StatusOK {
		t.Fatalf("join private room by code failed: %d %s", recJoin.Code, recJoin.Body.String())
	}

	// Verify canonical wire event type mapping matches web SFX & FloatingFxLayer switch cases.
	wantMappings := map[string]string{
		"go_salary":                     "passed_go",
		"rent_charged":                  "rent_paid",
		"utility_card_rent":             "rent_paid",
		"no_rent_owner_in_jail":         "rent_waived",
		"tax_due":                       "tax_paid",
		"free_parking_pot":              "free_parking_won",
		"build_house":                   "house_built",
		"sell_house":                    "house_sold",
		"sell_house_shortage":           "house_sold",
		"mortgage":                      "property_mortgaged",
		"unmortgage":                    "property_unmortgaged",
		"mortgage_transfer_kept":        "mortgage_transfer_resolved",
		"mortgage_transfer_unmortgaged": "mortgage_transfer_resolved",
		"auction_no_bids":               "auction_unsold",
		"jail_bail_paid":                "left_jail",
		"jail_goojf_used":               "left_jail",
		"jail_doubles_escape":           "left_jail",
		"jail_forced_bail":              "left_jail",
		"bankruptcy":                    "player_bankrupt",
		"bankruptcy_bank":               "player_bankrupt",
		"bankruptcy_multi_creditor":     "player_bankrupt",
	}
	for raw, want := range wantMappings {
		if got := mapWireEventType(raw); got != want {
			t.Errorf("mapWireEventType(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestHTTPNewPhasesCardRevealJailConfirmTaxChoiceAndVNRules(t *testing.T) {
	st := newTestState(t)
	mux := newTestMux(st)
	mgr := managerForState(st)

	guestRec := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session", map[string]any{
		"displayName": "Tỷ Phú Hà Nội",
	}, nil)
	if guestRec.Code != http.StatusCreated {
		t.Fatalf("create guest = %d %s", guestRec.Code, guestRec.Body.String())
	}
	var guestSess guestSessionResponse
	_ = json.Unmarshal(guestRec.Body.Bytes(), &guestSess)
	hdrs := map[string]string{guestTokenHeader: guestSess.GuestToken}

	// 1. Create room with Vietnamese Classic + ZingPlay toggles + turnLimit=20 (must normalize to 35!).
	recCreate := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms", map[string]any{
		"mode":          "solo_ai",
		"maxPlayers":    2,
		"botDifficulty": "medium",
		"tokenId":       "dragon",
		"rules": map[string]any{
			"freeParkingPot":       true,
			"doubleGoSalary":       true,
			"turnLimit":            20,
			"incomeTaxChoice":      true,
			"noRentInJail":         true,
			"skipAuctionOnDecline": true,
			"vietnamQuickWin":      true,
		},
	}, hdrs)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("create VN rules room = %d %s", recCreate.Code, recCreate.Body.String())
	}
	var env roomEnvelopeResponse
	_ = json.Unmarshal(recCreate.Body.Bytes(), &env)
	if env.Room.RuleMode != monopoly.RuleHouse || env.Room.Rules.TurnLimit != 35 ||
		!env.Room.Rules.IncomeTaxChoice || !env.Room.Rules.NoRentInJail ||
		!env.Room.Rules.SkipAuctionOnDecline || !env.Room.Rules.VietnamQuickWin {
		t.Fatalf("unexpected normalized VN rules: mode=%s rules=%+v", env.Room.RuleMode, env.Room.Rules)
	}

	// Prepare deterministic game state inside the room so we can drive every new HTTP phase cleanly!
	rm := mgr.getRoom(env.Room.ID)
	if rm == nil {
		t.Fatal("room not found")
	}
	rm.mu.Lock()
	g := rm.Game
	humanIdx := -1
	botIdx := -1
	for i := range g.Players {
		if g.Players[i].ID == guestSess.Profile.ID {
			humanIdx = i
		} else {
			botIdx = i
		}
	}
	if humanIdx < 0 || botIdx < 0 {
		rm.mu.Unlock()
		t.Fatalf("missing human/bot players: %+v", g.Players)
	}
	botID := g.Players[botIdx].ID

	// Helper to position human as active player in pre_roll with fixed dice.
	prepHumanTurn := func(pos int, d1, d2 int) {
		rm.mu.Lock()
		defer rm.mu.Unlock()
		g.CurrentPlayerIdx = humanIdx
		g.Phase = monopoly.PhasePreRoll
		g.ConsecutiveDoubles = 0
		g.HasExtraRoll = false
		g.Players[humanIdx].InJail = false
		g.Players[humanIdx].Position = pos
		g.SetDiceRoller(func() (int, int) { return d1, d2 })
	}
	rm.mu.Unlock()

	// 2. HTTP Deferred Card Reveal -> Utility Card Roll -> roll_utility_dice!
	rm.mu.Lock()
	g.Properties[12].OwnerID = botID // Opponent owns Cong Ty Dien Luc (tile 12)
	g.ChanceDeck = []string{"CH08"}
	rm.mu.Unlock()
	prepHumanTurn(0, 3, 4) // Lands on tile 7 (Co Hoi)

	recRoll1 := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+env.Room.ID+"/action", map[string]any{
		"type": "roll_dice",
	}, hdrs)
	if recRoll1.Code != http.StatusOK {
		t.Fatalf("roll to Chance failed: %d %s", recRoll1.Code, recRoll1.Body.String())
	}
	var cardEnv roomEnvelopeResponse
	_ = json.Unmarshal(recRoll1.Body.Bytes(), &cardEnv)
	gs1 := cardEnv.Room.GameState
	if gs1.Phase != "card_reveal" || gs1.LastDrawnCard == nil || gs1.LastDrawnCard.Card.ID != "CH08" ||
		gs1.LastDrawnCard.Sentiment != monopoly.SentimentNegative || gs1.LastDrawnCard.TileIndex == nil || *gs1.LastDrawnCard.TileIndex != 7 ||
		gs1.PendingUtilityRoll {
		t.Fatalf("unexpected card_reveal DTO: phase=%s drawn=%+v util=%v", gs1.Phase, gs1.LastDrawnCard, gs1.PendingUtilityRoll)
	}

	// Acknowledge CH08 -> enters utility_card_roll with pendingUtilityRoll=true!
	recAck1 := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+env.Room.ID+"/action", map[string]any{
		"type": "acknowledge_card",
	}, hdrs)
	if recAck1.Code != http.StatusOK {
		t.Fatalf("acknowledge CH08 failed: %d %s", recAck1.Code, recAck1.Body.String())
	}
	var utilEnv roomEnvelopeResponse
	_ = json.Unmarshal(recAck1.Body.Bytes(), &utilEnv)
	if utilEnv.Room.GameState.Phase != "utility_card_roll" || !utilEnv.Room.GameState.PendingUtilityRoll {
		t.Fatalf("expected utility_card_roll with pendingUtilityRoll=true, got phase=%s util=%v",
			utilEnv.Room.GameState.Phase, utilEnv.Room.GameState.PendingUtilityRoll)
	}

	// Roll utility dice via roll_utility_dice!
	recUtil := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+env.Room.ID+"/action", map[string]any{
		"type": "roll_utility_dice",
	}, hdrs)
	if recUtil.Code != http.StatusOK {
		t.Fatalf("roll_utility_dice failed: %d %s", recUtil.Code, recUtil.Body.String())
	}
	var afterUtil roomEnvelopeResponse
	_ = json.Unmarshal(recUtil.Body.Bytes(), &afterUtil)
	if afterUtil.Room.GameState.Phase != "turn_end" || afterUtil.Room.GameState.PendingUtilityRoll {
		t.Fatalf("expected turn_end after roll_utility_dice, got phase=%s util=%v",
			afterUtil.Room.GameState.Phase, afterUtil.Room.GameState.PendingUtilityRoll)
	}

	// 3. HTTP Explicit Jail-Entry GOOJF Confirmation (use via use_jail_card alias AND decline via decline_jail_goojf)!
	rm.mu.Lock()
	g.Players[humanIdx].GOOJFCards = []monopoly.GOOJFCard{
		{CardID: "CH10", Deck: monopoly.DeckChance},
	}
	rm.mu.Unlock()
	prepHumanTurn(25, 2, 3) // Lands on tile 30 (Vao Tu)

	recJail1 := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+env.Room.ID+"/action", map[string]any{
		"type": "roll_dice",
	}, hdrs)
	if recJail1.Code != http.StatusOK {
		t.Fatalf("roll to GoToJail failed: %d %s", recJail1.Code, recJail1.Body.String())
	}
	var jailPromptEnv roomEnvelopeResponse
	_ = json.Unmarshal(recJail1.Body.Bytes(), &jailPromptEnv)
	if jailPromptEnv.Room.GameState.Phase != "jail_entry_confirm" || jailPromptEnv.Room.GameState.PendingJailEntry == nil ||
		jailPromptEnv.Room.GameState.PendingJailEntry.Source != "go_to_jail_tile" ||
		jailPromptEnv.Room.GameState.PendingJailEntry.GoojfCount != 1 {
		t.Fatalf("expected jail_entry_confirm DTO, got phase=%s pending=%+v",
			jailPromptEnv.Room.GameState.Phase, jailPromptEnv.Room.GameState.PendingJailEntry)
	}

	// Decline via alias "decline_jail_goojf" -> enters Jail and keeps card!
	recDeclineJail := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+env.Room.ID+"/action", map[string]any{
		"type": "decline_jail_goojf",
	}, hdrs)
	if recDeclineJail.Code != http.StatusOK {
		t.Fatalf("decline_jail_goojf failed: %d %s", recDeclineJail.Code, recDeclineJail.Body.String())
	}
	var enteredJailEnv roomEnvelopeResponse
	_ = json.Unmarshal(recDeclineJail.Body.Bytes(), &enteredJailEnv)
	hp := enteredJailEnv.Room.GameState.Players[humanIdx]
	if enteredJailEnv.Room.GameState.Phase != "turn_end" || !hp.InJail || len(hp.GOOJFCards) != 1 || enteredJailEnv.Room.GameState.PendingJailEntry != nil {
		t.Fatalf("expected human in jail keeping 1 GOOJF, phase=%s inJail=%v cards=%v",
			enteredJailEnv.Room.GameState.Phase, hp.InJail, hp.GOOJFCards)
	}

	// Trigger again and confirm using GOOJF via "use_jail_card" alias!
	prepHumanTurn(25, 2, 3)
	_ = doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+env.Room.ID+"/action", map[string]any{
		"type": "roll_dice",
	}, hdrs)
	recUseJail := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+env.Room.ID+"/action", map[string]any{
		"type": "use_jail_card",
	}, hdrs)
	if recUseJail.Code != http.StatusOK {
		t.Fatalf("use_jail_card during jail_entry_confirm failed: %d %s", recUseJail.Code, recUseJail.Body.String())
	}
	var usedEnv roomEnvelopeResponse
	_ = json.Unmarshal(recUseJail.Body.Bytes(), &usedEnv)
	hp2 := usedEnv.Room.GameState.Players[humanIdx]
	if usedEnv.Room.GameState.Phase != "turn_end" || hp2.InJail || hp2.Position != monopoly.JailTileIndex || len(hp2.GOOJFCards) != 0 {
		t.Fatalf("expected human Just Visiting with 0 GOOJF after use_jail_card, phase=%s inJail=%v pos=%d cards=%v",
			usedEnv.Room.GameState.Phase, hp2.InJail, hp2.Position, hp2.GOOJFCards)
	}

	// 4. HTTP Vietnamese Income Tax Choice (tax_choice -> choose_income_tax with taxChoice="percent")!
	rm.mu.Lock()
	g.Players[humanIdx].Cash = 10000 // 10% = 1000K vs 2000K fixed
	rm.mu.Unlock()
	prepHumanTurn(0, 1, 3) // Tile 4 (Thue Thu Nhap)

	recTaxRoll := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+env.Room.ID+"/action", map[string]any{
		"type": "roll_dice",
	}, hdrs)
	if recTaxRoll.Code != http.StatusOK {
		t.Fatalf("roll to tile 4 failed: %d %s", recTaxRoll.Code, recTaxRoll.Body.String())
	}
	var taxPromptEnv roomEnvelopeResponse
	_ = json.Unmarshal(recTaxRoll.Body.Bytes(), &taxPromptEnv)
	if taxPromptEnv.Room.GameState.Phase != "tax_choice" || taxPromptEnv.Room.GameState.PendingTaxChoice == nil ||
		taxPromptEnv.Room.GameState.PendingTaxChoice.TileIndex != 4 ||
		taxPromptEnv.Room.GameState.PendingTaxChoice.FixedAmount != 2000 ||
		taxPromptEnv.Room.GameState.PendingTaxChoice.PercentAmount != 1000 {
		t.Fatalf("unexpected tax_choice DTO: phase=%s pending=%+v",
			taxPromptEnv.Room.GameState.Phase, taxPromptEnv.Room.GameState.PendingTaxChoice)
	}

	recTaxChoice := doJSON(t, mux, http.MethodPost, "/api/minigames/monopoly/rooms/"+env.Room.ID+"/action", map[string]any{
		"type":      "choose_income_tax",
		"taxChoice": "percent",
	}, hdrs)
	if recTaxChoice.Code != http.StatusOK {
		t.Fatalf("choose_income_tax failed: %d %s", recTaxChoice.Code, recTaxChoice.Body.String())
	}
	var afterTaxEnv roomEnvelopeResponse
	_ = json.Unmarshal(recTaxChoice.Body.Bytes(), &afterTaxEnv)
	if afterTaxEnv.Room.GameState.Phase != "turn_end" || afterTaxEnv.Room.GameState.PendingTaxChoice != nil ||
		afterTaxEnv.Room.GameState.Players[humanIdx].Cash != 9000 || afterTaxEnv.Room.GameState.FreeParkingPot != 1000 {
		t.Fatalf("unexpected state after choose_income_tax: phase=%s cash=%d pot=%d",
			afterTaxEnv.Room.GameState.Phase, afterTaxEnv.Room.GameState.Players[humanIdx].Cash, afterTaxEnv.Room.GameState.FreeParkingPot)
	}
}
