package minigamehandler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/gunny"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
)

func TestGunnyOnlinePvPLobbyLoadoutJoinStartActionSSEAndLeave(t *testing.T) {
	st := newTestState(t)
	mux := newTestMux(st)

	hostID, hostJWT := signUserJWT(t, st, "gunny_host")
	guestRec := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session", map[string]any{
		"displayName": "Xạ Thủ Khách",
	}, nil)
	if guestRec.Code != http.StatusCreated {
		t.Fatalf("create guest failed: %d %s", guestRec.Code, guestRec.Body.String())
	}
	var guestSess guestSessionResponse
	_ = json.Unmarshal(guestRec.Body.Bytes(), &guestSess)

	// 1. Host creates an online_pvp room (starts in waiting lobby).
	recCreate := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms", map[string]any{
		"mode":          "online_pvp",
		"mapId":         "bridge",
		"maxPlayers":    2,
		"botDifficulty": "medium",
		"weaponId":      "lugach",
		"avatarId":      "knight",
	}, map[string]string{"Authorization": "Bearer " + hostJWT})
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("create gunny room = %d %s", recCreate.Code, recCreate.Body.String())
	}
	var created gunnyRoomEnvelopeResponse
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode gunny room: %v", err)
	}
	if created.Room.Status != "waiting" || len(created.Room.RoomCode) != 6 || created.Room.HostActorID != hostID.String() {
		t.Fatalf("unexpected waiting gunny room: %+v", created.Room)
	}

	// 2. Public GET /api/minigames/gunny/rooms lists the waiting room.
	recList := doJSON(t, mux, http.MethodGet, "/api/minigames/gunny/rooms", nil, nil)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), created.Room.RoomCode) {
		t.Fatalf("list gunny rooms = %d %s", recList.Code, recList.Body.String())
	}

	// 3. Open SSE stream BEFORE guest joins to verify live connected + state_update events!
	sseCtx, cancelSSE := context.WithCancel(context.Background())
	sseReq := httptest.NewRequest(http.MethodGet, "/api/minigames/gunny/rooms/"+created.Room.RoomCode+"/stream?guestToken="+guestSess.GuestToken, nil).WithContext(sseCtx)
	sseRec := httptest.NewRecorder()
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		mux.ServeHTTP(sseRec, sseReq)
	}()
	time.Sleep(40 * time.Millisecond)

	// 4. Guest joins by 6-char room code!
	recJoin := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms/"+created.Room.RoomCode+"/join", map[string]any{
		"weaponId": "samset",
		"avatarId": "ranger",
	}, map[string]string{guestTokenHeader: guestSess.GuestToken})
	if recJoin.Code != http.StatusOK {
		t.Fatalf("join gunny room = %d %s", recJoin.Code, recJoin.Body.String())
	}
	var joined gunnyRoomEnvelopeResponse
	_ = json.Unmarshal(recJoin.Body.Bytes(), &joined)
	if len(joined.Room.Players) != 2 || joined.Room.Players[1].Team != 2 {
		t.Fatalf("unexpected joined players: %+v", joined.Room.Players)
	}

	// 5. Guest updates weapon & avatar via /loadout; host changes mapId to icepeak!
	recLoadoutGuest := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms/"+created.Room.ID+"/loadout", map[string]any{
		"weaponId": "boomerang",
		"avatarId": "cyber",
	}, map[string]string{guestTokenHeader: guestSess.GuestToken})
	if recLoadoutGuest.Code != http.StatusOK {
		t.Fatalf("guest loadout = %d %s", recLoadoutGuest.Code, recLoadoutGuest.Body.String())
	}
	recLoadoutHost := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms/"+created.Room.ID+"/loadout", map[string]any{
		"mapId": "icepeak",
	}, map[string]string{"Authorization": "Bearer " + hostJWT})
	if recLoadoutHost.Code != http.StatusOK {
		t.Fatalf("host loadout = %d %s", recLoadoutHost.Code, recLoadoutHost.Body.String())
	}
	var loadedEnv gunnyRoomEnvelopeResponse
	_ = json.Unmarshal(recLoadoutHost.Body.Bytes(), &loadedEnv)
	if loadedEnv.Room.MapID != gunny.MapIcePeak || loadedEnv.Room.Players[1].WeaponID != gunny.WeaponBoomerang {
		t.Fatalf("loadout did not apply: map=%s p1Weapon=%s", loadedEnv.Room.MapID, loadedEnv.Room.Players[1].WeaponID)
	}

	// 6. Host starts the match!
	recStart := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms/"+created.Room.ID+"/start", map[string]any{}, map[string]string{
		"Authorization": "Bearer " + hostJWT,
	})
	if recStart.Code != http.StatusOK {
		t.Fatalf("start gunny room = %d %s", recStart.Code, recStart.Body.String())
	}
	var started gunnyRoomEnvelopeResponse
	_ = json.Unmarshal(recStart.Body.Bytes(), &started)
	if started.Room.Status != "playing" || started.Room.GameState == nil || len(started.Room.GameState.Actors) != 2 {
		t.Fatalf("unexpected started gunny room: %+v", started.Room)
	}

	// 7. Active player executes move, use_item (+1), and fire -> verify lastShotReplay!
	activeID := started.Room.GameState.ActiveActorID
	hdrs := map[string]string{"Authorization": "Bearer " + hostJWT}
	if activeID == guestSess.Profile.ID {
		hdrs = map[string]string{guestTokenHeader: guestSess.GuestToken}
	}

	recMove := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms/"+created.Room.ID+"/action", map[string]any{
		"type":      "move",
		"direction": 1,
		"steps":     4,
	}, hdrs)
	if recMove.Code != http.StatusOK {
		t.Fatalf("move action = %d %s", recMove.Code, recMove.Body.String())
	}

	recItem := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms/"+created.Room.ID+"/action", map[string]any{
		"type":   "use_item",
		"itemId": "add_one",
	}, hdrs)
	if recItem.Code != http.StatusOK {
		t.Fatalf("use_item action = %d %s", recItem.Code, recItem.Body.String())
	}

	recFire := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms/"+created.Room.ID+"/action", map[string]any{
		"type":            "fire",
		"angle":           45,
		"power":           65,
		"turnSecondsUsed": 4,
	}, hdrs)
	if recFire.Code != http.StatusOK {
		t.Fatalf("fire action = %d %s", recFire.Code, recFire.Body.String())
	}
	var fired gunnyRoomEnvelopeResponse
	_ = json.Unmarshal(recFire.Body.Bytes(), &fired)
	replay := fired.Room.GameState.LastShotReplay
	if replay == nil || replay.ShooterID != activeID || len(replay.Projectiles) != 2 || len(replay.Projectiles[0].Points) < 2 {
		t.Fatalf("unexpected lastShotReplay after +1 fire: %+v", replay)
	}

	// Verify SSE received connected + state_update frames, and that broadcast state_update
	// frames NEVER leak another caller's myActorId onto subscribers!
	time.Sleep(50 * time.Millisecond)
	cancelSSE()
	<-sseDone
	sseBody := sseRec.Body.String()
	if !strings.Contains(sseBody, "event: connected\n") || !strings.Contains(sseBody, "event: state_update\n") {
		t.Fatalf("SSE stream missing connected/state_update: %q", sseBody)
	}
	for _, block := range strings.Split(sseBody, "\n\n") {
		if !strings.Contains(block, "event: state_update\n") {
			continue
		}
		for _, line := range strings.Split(block, "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var ev struct {
				Room GunnyRoomSnapshotDTO `json:"room"`
			}
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
				t.Fatalf("decode SSE state_update: %v", err)
			}
			if ev.Room.MyActorID != nil {
				t.Fatalf("broadcast SSE state_update leaked myActorId=%q (must be nil)", *ev.Room.MyActorID)
			}
		}
	}

	// 8. Guest leaves -> bot takeover keeps room alive for host; then host leaves -> room deleted!
	recLeaveG := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms/"+created.Room.ID+"/leave", map[string]any{}, map[string]string{
		guestTokenHeader: guestSess.GuestToken,
	})
	if recLeaveG.Code != http.StatusOK {
		t.Fatalf("guest leave = %d %s", recLeaveG.Code, recLeaveG.Body.String())
	}
	recLeaveH := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms/"+created.Room.ID+"/leave", map[string]any{}, map[string]string{
		"Authorization": "Bearer " + hostJWT,
	})
	if recLeaveH.Code != http.StatusOK {
		t.Fatalf("host leave = %d %s", recLeaveH.Code, recLeaveH.Body.String())
	}
	recGone := doJSON(t, mux, http.MethodGet, "/api/minigames/gunny/rooms/"+created.Room.ID, nil, nil)
	if recGone.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after all humans left Gunny room, got %d", recGone.Code)
	}
}

func TestGunnySoloBossRaidLeaderboardHistoryAndGuestClaim(t *testing.T) {
	st := newTestState(t)
	mux := newTestMux(st)

	guestRec := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session", map[string]any{
		"displayName": "Gà Con Tí Hon",
	}, nil)
	var guestSess guestSessionResponse
	_ = json.Unmarshal(guestRec.Body.Bytes(), &guestSess)
	guestHdrs := map[string]string{guestTokenHeader: guestSess.GuestToken}

	// 1. Create Boss Raid (auto-starts immediately for solo 1 player + Gulu King!).
	recBoss := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms", map[string]any{
		"mode":          "boss_raid",
		"mapId":         "gulu",
		"bossId":        "gulu_king",
		"maxPlayers":    1,
		"botDifficulty": "medium",
		"weaponId":      "ronglua",
		"avatarId":      "mage",
	}, guestHdrs)
	if recBoss.Code != http.StatusCreated {
		t.Fatalf("create boss_raid room = %d %s", recBoss.Code, recBoss.Body.String())
	}
	var bossEnv gunnyRoomEnvelopeResponse
	_ = json.Unmarshal(recBoss.Body.Bytes(), &bossEnv)
	if bossEnv.Room.Status != "playing" || bossEnv.Room.GameState == nil || bossEnv.Room.BossID != gunny.BossGuluKing {
		t.Fatalf("expected playing boss_raid room: %+v", bossEnv.Room)
	}

	// Let player take a turn and step boss AI once via /step-ai!
	if bossEnv.Room.GameState.ActiveActorID == guestSess.Profile.ID {
		recSkip := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms/"+bossEnv.Room.ID+"/action", map[string]any{
			"type": "skip",
		}, guestHdrs)
		if recSkip.Code != http.StatusOK {
			t.Fatalf("skip turn failed: %d %s", recSkip.Code, recSkip.Body.String())
		}
	}
	recStep := doJSON(t, mux, http.MethodPost, "/api/minigames/gunny/rooms/"+bossEnv.Room.ID+"/step-ai", map[string]any{}, guestHdrs)
	if recStep.Code != http.StatusOK {
		t.Fatalf("step-ai failed: %d %s", recStep.Code, recStep.Body.String())
	}

	// 2. Record finished Gunny matches for Guest + Member and verify Leaderboard filters/sorts/history/claim!
	guestUUID := uuid.MustParse(guestSess.Profile.ID)
	userID, userJWT := signUserJWT(t, st, "gunny_legend")
	gmgr := gunnyManagerForState(st)
	now := time.Now().UTC()

	gmgr.recordMemGunnyMatch(mgmodel.GunnyMatchRecordInput{
		MatchID: base.GenerateUUID(), RoomCode: "BOSS01", Mode: "boss_raid", MapID: "mathias", BossID: "mathias",
		BotDifficulty: "hard", WinnerPlayerType: "guest", WinnerPlayerID: &guestUUID, WinnerName: "Gà Con Tí Hon",
		TotalTurns: 18, DurationSeconds: 210, CreatedAt: now.Add(-4 * time.Minute), FinishedAt: now,
		Players: []mgmodel.GunnyMatchPlayerInput{{
			PlayerType: "guest", PlayerID: &guestUUID, DisplayName: "Gà Con Tí Hon",
			Team: 1, WeaponID: "ronglua", AvatarID: "mage", Placement: 1,
			DamageDealt: 6850, Kills: 4, PitKOs: 2, BestHit: 720, BossKilled: true, Score: 18500, EloDelta: 28,
		}},
	})

	// Rename guest -> syncs Gunny leaderboard name!
	recRename := doJSON(t, mux, http.MethodPatch, "/api/minigames/guest-session", map[string]any{
		"displayName": "Huyền Thoại Gà",
	}, guestHdrs)
	if recRename.Code != http.StatusOK {
		t.Fatalf("rename guest = %d %s", recRename.Code, recRename.Body.String())
	}

	recLB := doJSON(t, mux, http.MethodGet, "/api/minigames/gunny/leaderboard?filter=guest&sort=pit_kos&limit=20&offset=0", nil, guestHdrs)
	if recLB.Code != http.StatusOK {
		t.Fatalf("gunny leaderboard = %d %s", recLB.Code, recLB.Body.String())
	}
	var lb mgmodel.GunnyLeaderboardResponse
	_ = json.Unmarshal(recLB.Body.Bytes(), &lb)
	if lb.Total != 1 || len(lb.Entries) != 1 || lb.Entries[0].DisplayName != "Huyền Thoại Gà" || lb.Entries[0].PitKOs != 2 || lb.Entries[0].BossClears != 1 || lb.MyEntry == nil {
		t.Fatalf("unexpected gunny guest leaderboard: %+v", lb)
	}

	// Claim guest session -> atomically moves Gunny stats & history into registered member!
	recClaim := doJSON(t, mux, http.MethodPost, "/api/minigames/guest-session/claim", map[string]any{
		"guestToken": guestSess.GuestToken,
	}, map[string]string{"Authorization": "Bearer " + userJWT})
	if recClaim.Code != http.StatusOK {
		t.Fatalf("claim guest = %d %s", recClaim.Code, recClaim.Body.String())
	}
	var claimResp claimGuestResponse
	_ = json.Unmarshal(recClaim.Body.Bytes(), &claimResp)
	if !claimResp.Claimed || claimResp.MergedGames != 1 {
		t.Fatalf("expected 1 merged Gunny game on claim, got %+v", claimResp)
	}

	recMemberLB := doJSON(t, mux, http.MethodGet, "/api/minigames/gunny/leaderboard?filter=member&sort=boss_clears", nil, map[string]string{
		"Authorization": "Bearer " + userJWT,
	})
	var mlb mgmodel.GunnyLeaderboardResponse
	_ = json.Unmarshal(recMemberLB.Body.Bytes(), &mlb)
	if mlb.Total != 1 || mlb.Entries[0].PlayerID != userID.String() || mlb.Entries[0].BossClears != 1 {
		t.Fatalf("unexpected member leaderboard after claim: %+v", mlb)
	}

	recHist := doJSON(t, mux, http.MethodGet, "/api/minigames/gunny/history?limit=20", nil, map[string]string{
		"Authorization": "Bearer " + userJWT,
	})
	if recHist.Code != http.StatusOK {
		t.Fatalf("gunny history = %d %s", recHist.Code, recHist.Body.String())
	}
	var hist gunnyHistoryResponse
	_ = json.Unmarshal(recHist.Body.Bytes(), &hist)
	if hist.Total != 1 || len(hist.Matches) != 1 || hist.Matches[0].RoomCode != "BOSS01" || !hist.Matches[0].BossKilled {
		t.Fatalf("unexpected gunny history after claim: %+v", hist)
	}
}

func TestGunnyBackendInvariantsZeroDashesAndLineLimits(t *testing.T) {
	roots := []string{
		filepath.Join("..", "..", "db", "schema_minigame_gunny.go"),
		filepath.Join("..", "..", "models", "minigame", "gunny_models.go"),
		filepath.Join("..", "..", "models", "minigame", "gunny_queries.go"),
		filepath.Join("..", "..", "minigame", "gunny"),
		filepath.Join("gunny_dto.go"),
		filepath.Join("gunny_room_store.go"),
		filepath.Join("gunny_handlers.go"),
		filepath.Join("gunny_sse.go"),
	}

	checkFile := func(path string) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(raw)
		if strings.ContainsAny(text, "\u2014\u2013") {
			t.Errorf("file %s contains forbidden Unicode em-dash or en-dash", path)
		}
		if !strings.HasSuffix(path, "_test.go") {
			lines := strings.Count(text, "\n") + 1
			if lines > 900 {
				t.Errorf("non-test file %s has %d lines (limit <= 900)", path, lines)
			}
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
					checkFile(filepath.Join(r, e.Name()))
				}
			}
		} else {
			checkFile(r)
		}
	}
}
