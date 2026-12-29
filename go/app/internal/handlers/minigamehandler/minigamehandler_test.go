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
