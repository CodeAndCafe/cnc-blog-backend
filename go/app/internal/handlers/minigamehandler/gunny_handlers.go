package minigamehandler

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/gunny"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

func registerGunnyJSONRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/minigames/gunny/rooms", func(w http.ResponseWriter, r *http.Request) {
		listGunnyRooms(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/gunny/rooms", func(w http.ResponseWriter, r *http.Request) {
		createGunnyRoom(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/gunny/rooms/{id}", func(w http.ResponseWriter, r *http.Request) {
		getGunnyRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/gunny/rooms/{id}/join", func(w http.ResponseWriter, r *http.Request) {
		joinGunnyRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/gunny/rooms/{id}/loadout", func(w http.ResponseWriter, r *http.Request) {
		updateGunnyLoadout(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/gunny/rooms/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		startGunnyRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/gunny/rooms/{id}/action", func(w http.ResponseWriter, r *http.Request) {
		submitGunnyAction(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/gunny/rooms/{id}/step-ai", func(w http.ResponseWriter, r *http.Request) {
		stepGunnyAI(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/gunny/rooms/{id}/leave", func(w http.ResponseWriter, r *http.Request) {
		leaveGunnyRoom(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/gunny/leaderboard", func(w http.ResponseWriter, r *http.Request) {
		getGunnyLeaderboard(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/gunny/history", func(w http.ResponseWriter, r *http.Request) {
		getGunnyHistory(w, r, st)
	})
}

func mapGunnyEngineError(err error) *apperr.AppError {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, gunny.ErrNotYourTurn):
		return apperr.StatusMessage(http.StatusForbidden, err.Error())
	case errors.Is(err, gunny.ErrGameAlreadyOver):
		return apperr.StatusMessage(http.StatusConflict, err.Error())
	default:
		return apperr.StatusMessage(http.StatusBadRequest, err.Error())
	}
}

type gunnyRoomsListResponse struct {
	Rooms []GunnyRoomSnapshotDTO `json:"rooms"`
}

type gunnyRoomEnvelopeResponse struct {
	Room GunnyRoomSnapshotDTO `json:"room"`
}

type gunnyStepAIResponse struct {
	Room  GunnyRoomSnapshotDTO `json:"room"`
	Acted bool                 `json:"acted"`
}

type gunnyLeaveRoomResponse struct {
	OK   bool                  `json:"ok"`
	Room *GunnyRoomSnapshotDTO `json:"room,omitempty"`
}

type gunnyHistoryResponse struct {
	Matches []mgmodel.GunnyMatchHistoryItem `json:"matches"`
	Total   int                             `json:"total"`
}

// GET /api/minigames/gunny/rooms
func listGunnyRooms(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := gunnyManagerForState(st)
	rooms := mgr.listPublicRooms(ident)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, gunnyRoomsListResponse{Rooms: rooms})
}

type createGunnyRoomRequest struct {
	Mode           string `json:"mode"`
	MapID          string `json:"mapId"`
	BossID         string `json:"bossId,omitempty"`
	MaxPlayers     int    `json:"maxPlayers"`
	BotDifficulty  string `json:"botDifficulty,omitempty"`
	WeaponID       string `json:"weaponId"`
	AvatarID       string `json:"avatarId"`
	IsPrivate      bool   `json:"isPrivate,omitempty"`
	IncludeAllyBot bool   `json:"includeAllyBot,omitempty"`
	AutoStart      *bool  `json:"autoStart,omitempty"`
}

// POST /api/minigames/gunny/rooms
func createGunnyRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:gunny:room:create", redisclient.ClientIP(r), 20, 5*time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[createGunnyRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	rawMode := strings.ToLower(strings.TrimSpace(body.Mode))
	mode := gunny.ModeSoloPvP
	switch rawMode {
	case "online_pvp", "online", "pvp":
		mode = gunny.ModeOnlinePvP
	case "boss_raid", "boss", "pve":
		mode = gunny.ModeBossRaid
	default:
		mode = gunny.ModeSoloPvP
	}

	bossID := gunny.BossID(strings.ToLower(strings.TrimSpace(body.BossID)))
	mapID := gunny.MapID(strings.ToLower(strings.TrimSpace(body.MapID)))
	if mode == gunny.ModeBossRaid {
		if !gunny.IsValidBossID(bossID) {
			bossID = gunny.BossAntQueen
		}
		if !gunny.IsValidMapID(mapID) {
			mapID = gunny.GetBossSpec(bossID).MapID
		}
	} else {
		bossID = ""
		if !gunny.IsValidMapID(mapID) {
			mapID = gunny.MapBridge
		}
	}

	diff := gunny.BotDifficulty(strings.ToLower(strings.TrimSpace(body.BotDifficulty)))
	if diff != gunny.BotEasy && diff != gunny.BotMedium && diff != gunny.BotHard {
		diff = gunny.BotMedium
	}

	wID := gunny.WeaponID(strings.ToLower(strings.TrimSpace(body.WeaponID)))
	if !gunny.IsValidWeaponID(wID) {
		wID = gunny.WeaponLuudan
	}
	aID := gunny.AvatarID(strings.ToLower(strings.TrimSpace(body.AvatarID)))
	if !gunny.IsValidAvatarID(aID) {
		aID = gunny.AvatarKnight
	}

	maxPlayers := body.MaxPlayers
	if mode == gunny.ModeBossRaid {
		if maxPlayers <= 0 {
			maxPlayers = 1
		}
		if maxPlayers > 2 {
			maxPlayers = 2
		}
	} else {
		if maxPlayers < 2 {
			maxPlayers = 2
		}
		if maxPlayers > 4 {
			maxPlayers = 4
		}
		// Keep PvP balanced (2 for 1v1 or 4 for 2v2).
		if maxPlayers == 3 {
			maxPlayers = 4
		}
	}

	mgr := gunnyManagerForState(st)
	mgr.mu.Lock()
	if len(mgr.byID) >= maxActiveRooms {
		mgr.mu.Unlock()
		apperr.StatusMessage(http.StatusServiceUnavailable, "Hệ thống phòng chơi Gunny đang quá tải, vui lòng thử lại sau").WriteResponse(w)
		return
	}
	roomID := base.GenerateUUID()
	code := mgr.allocateUniqueCodeLocked()
	hostID := ident.PlayerID.String()
	now := time.Now().UTC()

	rm := &gunnyRoom{
		ID:            roomID,
		Code:          code,
		HostActorID:   hostID,
		Status:        "waiting",
		Mode:          mode,
		MapID:         mapID,
		BossID:        bossID,
		MaxPlayers:    maxPlayers,
		IsPrivate:     body.IsPrivate,
		BotDifficulty: diff,
		Players: []GunnyRoomPlayerSummaryDTO{{
			ID:          hostID,
			PlayerType:  gunny.PlayerType(ident.PlayerType),
			PlayerID:    &hostID,
			DisplayName: ident.DisplayName,
			Username:    optStringPtr(ident.Username),
			AvatarURL:   optStringPtr(ident.AvatarURL),
			AvatarSeed:  optStringPtr(ident.AvatarSeed),
			Team:        1,
			WeaponID:    wID,
			AvatarID:    aID,
			IsHost:      true,
			IsBot:       false,
			Ready:       true,
			Connected:   true,
		}},
		Version:   1,
		CreatedAt: now,
		StartedAt: now,
		UpdatedAt: now,
	}

	mgr.byID[roomID] = rm
	mgr.byCode[code] = rm
	mgr.mu.Unlock()

	shouldAutoStart := mode == gunny.ModeSoloPvP ||
		(mode == gunny.ModeBossRaid && (maxPlayers == 1 || body.IncludeAllyBot || (body.AutoStart != nil && *body.AutoStart)))
	if body.AutoStart != nil && !*body.AutoStart {
		shouldAutoStart = false
	}

	rm.mu.Lock()
	if shouldAutoStart {
		if mode == gunny.ModeSoloPvP {
			appendGunnyBotsLocked(rm, rm.MaxPlayers)
		} else if mode == gunny.ModeBossRaid && body.IncludeAllyBot && len(rm.Players) < 2 {
			rm.MaxPlayers = 2
			appendGunnyBotsLocked(rm, 2)
		}
		if startErr := startGunnyGameLocked(r.Context(), st, rm); startErr != nil {
			rm.mu.Unlock()
			mgr.deleteRoom(rm)
			startErr.WriteResponse(w)
			return
		}
	}
	snap := rm.snapshotLocked(hostID)
	rm.mu.Unlock()

	publishGunnyRoomUpdate(st, snap)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusCreated, gunnyRoomEnvelopeResponse{Room: snap})
}

// GET /api/minigames/gunny/rooms/{id}
func getGunnyRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := gunnyManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Gunny").WriteResponse(w)
		return
	}
	callerID := ""
	if ident != nil {
		callerID = ident.PlayerID.String()
	}
	rm.mu.Lock()
	snap := rm.snapshotLocked(callerID)
	rm.mu.Unlock()

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, gunnyRoomEnvelopeResponse{Room: snap})
}

type joinGunnyRoomRequest struct {
	WeaponID string `json:"weaponId,omitempty"`
	AvatarID string `json:"avatarId,omitempty"`
	Team     int    `json:"team,omitempty"`
}

// POST /api/minigames/gunny/rooms/{id}/join
func joinGunnyRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[joinGunnyRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := gunnyManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Gunny").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	for i := range rm.Players {
		if rm.Players[i].ID == callerID {
			rm.Players[i].Connected = true
			snap := rm.snapshotLocked(callerID)
			rm.mu.Unlock()
			apperr.WriteExpressJSON(w, http.StatusOK, gunnyRoomEnvelopeResponse{Room: snap})
			return
		}
	}
	if rm.Status != "waiting" {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Phòng đấu đã bắt đầu hoặc đã kết thúc").WriteResponse(w)
		return
	}
	if len(rm.Players) >= rm.MaxPlayers {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Phòng đấu đã đủ số lượng xạ thủ").WriteResponse(w)
		return
	}

	wID := gunny.WeaponID(strings.ToLower(strings.TrimSpace(body.WeaponID)))
	if !gunny.IsValidWeaponID(wID) {
		wID = gunny.WeaponLuudan
	}
	aID := gunny.AvatarID(strings.ToLower(strings.TrimSpace(body.AvatarID)))
	if !gunny.IsValidAvatarID(aID) {
		aID = gunny.AvatarRanger
	}
	team := body.Team
	if rm.Mode == gunny.ModeBossRaid {
		team = 1
	} else if team != 1 && team != 2 {
		team = balancedGunnyTeam(rm.Players, rm.Mode)
	}

	rm.Players = append(rm.Players, GunnyRoomPlayerSummaryDTO{
		ID:          callerID,
		PlayerType:  gunny.PlayerType(ident.PlayerType),
		PlayerID:    &callerID,
		DisplayName: ident.DisplayName,
		Username:    optStringPtr(ident.Username),
		AvatarURL:   optStringPtr(ident.AvatarURL),
		AvatarSeed:  optStringPtr(ident.AvatarSeed),
		Team:        team,
		WeaponID:    wID,
		AvatarID:    aID,
		IsHost:      false,
		IsBot:       false,
		Ready:       true,
		Connected:   true,
	})
	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	snap := rm.snapshotLocked(callerID)
	rm.mu.Unlock()

	publishGunnyRoomUpdate(st, snap)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, gunnyRoomEnvelopeResponse{Room: snap})
}

type updateGunnyLoadoutRequest struct {
	WeaponID string `json:"weaponId,omitempty"`
	AvatarID string `json:"avatarId,omitempty"`
	MapID    string `json:"mapId,omitempty"`
	BossID   string `json:"bossId,omitempty"`
	Team     int    `json:"team,omitempty"`
}

// POST /api/minigames/gunny/rooms/{id}/loadout
func updateGunnyLoadout(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[updateGunnyLoadoutRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := gunnyManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Gunny").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Status != "waiting" {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Không thể đổi trang bị khi trận đấu đã bắt đầu").WriteResponse(w)
		return
	}
	seatIdx := -1
	for i := range rm.Players {
		if rm.Players[i].ID == callerID {
			seatIdx = i
			break
		}
	}
	if seatIdx < 0 {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusForbidden, "Bạn không ở trong phòng đấu này").WriteResponse(w)
		return
	}

	if wRaw := strings.ToLower(strings.TrimSpace(body.WeaponID)); wRaw != "" {
		if gunny.IsValidWeaponID(gunny.WeaponID(wRaw)) {
			rm.Players[seatIdx].WeaponID = gunny.WeaponID(wRaw)
		}
	}
	if aRaw := strings.ToLower(strings.TrimSpace(body.AvatarID)); aRaw != "" {
		if gunny.IsValidAvatarID(gunny.AvatarID(aRaw)) {
			rm.Players[seatIdx].AvatarID = gunny.AvatarID(aRaw)
		}
	}
	if (body.Team == 1 || body.Team == 2) && rm.Mode != gunny.ModeBossRaid {
		rm.Players[seatIdx].Team = body.Team
	}
	if rm.HostActorID == callerID {
		if mRaw := strings.ToLower(strings.TrimSpace(body.MapID)); mRaw != "" {
			if gunny.IsValidMapID(gunny.MapID(mRaw)) {
				rm.MapID = gunny.MapID(mRaw)
			}
		}
		if bRaw := strings.ToLower(strings.TrimSpace(body.BossID)); bRaw != "" && rm.Mode == gunny.ModeBossRaid {
			if gunny.IsValidBossID(gunny.BossID(bRaw)) {
				rm.BossID = gunny.BossID(bRaw)
			}
		}
	}

	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	snap := rm.snapshotLocked(callerID)
	rm.mu.Unlock()

	publishGunnyRoomUpdate(st, snap)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, gunnyRoomEnvelopeResponse{Room: snap})
}

type startGunnyRoomRequest struct {
	FillBots bool `json:"fillBots,omitempty"`
}

// POST /api/minigames/gunny/rooms/{id}/start
func startGunnyRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[startGunnyRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := gunnyManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Gunny").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.HostActorID != callerID {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusForbidden, "Chỉ chủ phòng mới có quyền bắt đầu trận đấu").WriteResponse(w)
		return
	}
	if rm.Status != "waiting" {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Trận đấu đã bắt đầu").WriteResponse(w)
		return
	}

	if body.FillBots || (rm.Mode != gunny.ModeBossRaid && len(rm.Players) < 2) {
		appendGunnyBotsLocked(rm, rm.MaxPlayers)
	}

	if startErr := startGunnyGameLocked(r.Context(), st, rm); startErr != nil {
		rm.mu.Unlock()
		startErr.WriteResponse(w)
		return
	}
	snap := rm.snapshotLocked(callerID)
	rm.mu.Unlock()

	publishGunnyRoomUpdate(st, snap)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, gunnyRoomEnvelopeResponse{Room: snap})
}

// POST /api/minigames/gunny/rooms/{id}/action
func submitGunnyAction(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:gunny:action", redisclient.ClientIP(r), 180, time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[gunnyWireActionRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	mgr := gunnyManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Gunny").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Game == nil {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Trận đấu chưa bắt đầu").WriteResponse(w)
		return
	}
	isMember := false
	for _, p := range rm.Players {
		if p.ID == callerID {
			isMember = true
			break
		}
	}
	if !isMember {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusForbidden, "Bạn không phải xạ thủ trong phòng này").WriteResponse(w)
		return
	}

	if err := rm.Game.ApplyAction(callerID, body.toEngineAction()); err != nil {
		rm.mu.Unlock()
		mapGunnyEngineError(err).WriteResponse(w)
		return
	}
	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	persistCompletedGunnyMatchIfNeeded(r.Context(), st, mgr, rm)
	snap := rm.snapshotLocked(callerID)
	rm.mu.Unlock()

	publishGunnyRoomUpdate(st, snap)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, gunnyRoomEnvelopeResponse{Room: snap})
}

// POST /api/minigames/gunny/rooms/{id}/step-ai
func stepGunnyAI(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:gunny:step-ai", redisclient.ClientIP(r), 240, time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	mgr := gunnyManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Gunny").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Game == nil {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Trận đấu chưa bắt đầu").WriteResponse(w)
		return
	}
	isMember := false
	for _, p := range rm.Players {
		if p.ID == callerID {
			isMember = true
			break
		}
	}
	if !isMember {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusForbidden, "Bạn không có quyền điều khiển phòng này").WriteResponse(w)
		return
	}

	acted, err := rm.Game.StepAI()
	if err != nil {
		rm.mu.Unlock()
		mapGunnyEngineError(err).WriteResponse(w)
		return
	}
	if acted {
		rm.Version++
		rm.UpdatedAt = time.Now().UTC()
		persistCompletedGunnyMatchIfNeeded(r.Context(), st, mgr, rm)
	}
	snap := rm.snapshotLocked(callerID)
	rm.mu.Unlock()

	if acted {
		publishGunnyRoomUpdate(st, snap)
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, gunnyStepAIResponse{Room: snap, Acted: acted})
}

// POST /api/minigames/gunny/rooms/{id}/leave
func leaveGunnyRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	mgr := gunnyManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Gunny").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Status == "waiting" {
		nextPlayers := make([]GunnyRoomPlayerSummaryDTO, 0, len(rm.Players))
		for _, p := range rm.Players {
			if p.ID != callerID {
				nextPlayers = append(nextPlayers, p)
			}
		}
		rm.Players = nextPlayers
		remainingHumans := 0
		newHost := ""
		for i := range rm.Players {
			if !rm.Players[i].IsBot {
				remainingHumans++
				if newHost == "" {
					newHost = rm.Players[i].ID
					rm.Players[i].IsHost = true
				}
			}
		}
		if remainingHumans == 0 {
			rm.mu.Unlock()
			mgr.deleteRoom(rm)
			apperr.WriteExpressJSON(w, http.StatusOK, gunnyLeaveRoomResponse{OK: true, Room: nil})
			return
		}
		if rm.HostActorID == callerID && newHost != "" {
			rm.HostActorID = newHost
		}
		rm.Version++
		rm.UpdatedAt = time.Now().UTC()
		snap := rm.snapshotLocked("")
		rm.mu.Unlock()
		publishGunnyRoomUpdate(st, snap)
		apperr.WriteExpressJSON(w, http.StatusOK, gunnyLeaveRoomResponse{OK: true, Room: &snap})
		return
	}

	// Active or finished match: convert leaving human into bot takeover so online match continues.
	remainingHumans := 0
	for i := range rm.Players {
		if rm.Players[i].ID == callerID {
			rm.Players[i].Connected = false
			rm.Players[i].IsBot = true
			rm.Players[i].PlayerType = gunny.PlayerTypeBot
			rm.Players[i].BotDifficulty = gunny.BotMedium
		}
		if !rm.Players[i].IsBot {
			remainingHumans++
		}
	}
	if rm.Game != nil {
		for i := range rm.Game.Actors {
			if rm.Game.Actors[i].ID == callerID {
				rm.Game.Actors[i].IsBot = true
				rm.Game.Actors[i].PlayerType = gunny.PlayerTypeBot
				rm.Game.Actors[i].BotDifficulty = gunny.BotMedium
			}
		}
	}
	if remainingHumans == 0 {
		rm.mu.Unlock()
		mgr.deleteRoom(rm)
		apperr.WriteExpressJSON(w, http.StatusOK, gunnyLeaveRoomResponse{OK: true, Room: nil})
		return
	}
	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	snap := rm.snapshotLocked("")
	rm.mu.Unlock()

	publishGunnyRoomUpdate(st, snap)
	apperr.WriteExpressJSON(w, http.StatusOK, gunnyLeaveRoomResponse{OK: true, Room: &snap})
}

// GET /api/minigames/gunny/leaderboard
func getGunnyLeaderboard(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	params := mgmodel.GunnyLeaderboardQuery{
		Filter: r.URL.Query().Get("filter"),
		Sort:   r.URL.Query().Get("sort"),
		Limit:  parseIntQueryParam(r, "limit", mgmodel.DefaultGunnyLeaderboardSize),
		Offset: parseIntQueryParam(r, "offset", 0),
	}.Normalize()

	mgr := gunnyManagerForState(st)
	if st == nil || st.DB == nil {
		resp := mgr.queryMemGunnyLeaderboard(params, ident)
		apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
		apperr.WriteExpressJSON(w, http.StatusOK, resp)
		return
	}

	ctx := r.Context()
	var page mgmodel.GunnyLeaderboardPage
	cachedHit := false
	cacheKey := ""
	if st.Redis != nil {
		ver := redisclient.GetVersion(ctx, st.Redis, redisclient.KeyMinigameGunnyLeaderboardVersion)
		cacheKey = redisclient.KeyMinigameGunnyLeaderboard(ver, params.CacheSignature())
		if cached, ok := redisclient.GetJSON[mgmodel.GunnyLeaderboardPage](ctx, st.Redis, cacheKey); ok {
			page = cached
			cachedHit = true
		}
	}
	if !cachedHit {
		loaded, qErr := mgmodel.QueryGunnyLeaderboard(ctx, st.DB, params)
		if qErr != nil {
			qErr.WriteResponse(w)
			return
		}
		page = loaded
		if st.Redis != nil && cacheKey != "" {
			redisclient.SetJSONExactAsync(st.Redis, cacheKey, page, redisclient.TTLMinigameLeaderboard)
		}
	}

	var myEntry *mgmodel.GunnyLeaderboardEntry
	if ident != nil {
		me, meErr := mgmodel.QueryMyGunnyLeaderboardEntry(ctx, st.DB, params, ident.PlayerType, ident.PlayerID)
		if meErr == nil {
			myEntry = me
		}
	}

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, mgmodel.GunnyLeaderboardResponse{
		Entries: page.Entries,
		MyEntry: myEntry,
		Total:   page.Total,
		Limit:   page.Limit,
		Offset:  page.Offset,
		Filter:  page.Filter,
		Sort:    page.Sort,
	})
}

// GET /api/minigames/gunny/history
func getGunnyHistory(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	limit := parseIntQueryParam(r, "limit", 20)
	offset := parseIntQueryParam(r, "offset", 0)
	if ident == nil {
		apperr.WriteExpressJSON(w, http.StatusOK, gunnyHistoryResponse{Matches: []mgmodel.GunnyMatchHistoryItem{}, Total: 0})
		return
	}

	mgr := gunnyManagerForState(st)
	if st == nil || st.DB == nil {
		key := ident.PlayerType + ":" + ident.PlayerID.String()
		mgr.memMu.RLock()
		all := mgr.memHistory[key]
		mgr.memMu.RUnlock()
		if offset > len(all) {
			offset = len(all)
		}
		end := offset + limit
		if end > len(all) {
			end = len(all)
		}
		slice := append([]mgmodel.GunnyMatchHistoryItem{}, all[offset:end]...)
		apperr.WriteExpressJSON(w, http.StatusOK, gunnyHistoryResponse{Matches: slice, Total: len(all)})
		return
	}

	matches, qErr := mgmodel.QueryGunnyMatchHistory(r.Context(), st.DB, ident.PlayerType, ident.PlayerID, limit, offset)
	if qErr != nil {
		qErr.WriteResponse(w)
		return
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, gunnyHistoryResponse{
		Matches: matches,
		Total:   len(matches),
	})
}
