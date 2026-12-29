package minigamehandler

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/kittens"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

func registerKittensJSONRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/minigames/kittens/rooms", func(w http.ResponseWriter, r *http.Request) {
		listKittensRooms(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/kittens/rooms", func(w http.ResponseWriter, r *http.Request) {
		createKittensRoom(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/kittens/rooms/{id}", func(w http.ResponseWriter, r *http.Request) {
		getKittensRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/kittens/rooms/{id}/join", func(w http.ResponseWriter, r *http.Request) {
		joinKittensRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/kittens/rooms/{id}/config", func(w http.ResponseWriter, r *http.Request) {
		updateKittensRoomConfig(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/kittens/rooms/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		startKittensRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/kittens/rooms/{id}/action", func(w http.ResponseWriter, r *http.Request) {
		submitKittensAction(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/kittens/rooms/{id}/step-ai", func(w http.ResponseWriter, r *http.Request) {
		stepKittensAI(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/kittens/rooms/{id}/leave", func(w http.ResponseWriter, r *http.Request) {
		leaveKittensRoom(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/kittens/leaderboard", func(w http.ResponseWriter, r *http.Request) {
		getKittensLeaderboard(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/kittens/history", func(w http.ResponseWriter, r *http.Request) {
		getKittensHistory(w, r, st)
	})
}

func mapKittensEngineError(err error) *apperr.AppError {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, kittens.ErrNotYourTurn):
		return apperr.StatusMessage(http.StatusForbidden, err.Error())
	case errors.Is(err, kittens.ErrInvalidPhase),
		errors.Is(err, kittens.ErrGameAlreadyOver),
		errors.Is(err, kittens.ErrNopeWindowActive),
		errors.Is(err, kittens.ErrPlayerEliminated):
		return apperr.StatusMessage(http.StatusConflict, err.Error())
	default:
		return apperr.StatusMessage(http.StatusBadRequest, err.Error())
	}
}

type kittensRoomsListResponse struct {
	Rooms []KittensRoomSnapshotDTO `json:"rooms"`
}

type kittensRoomEnvelopeResponse struct {
	Room KittensRoomSnapshotDTO `json:"room"`
}

type kittensStepAIResponse struct {
	Room  KittensRoomSnapshotDTO `json:"room"`
	Acted bool                   `json:"acted"`
}

type kittensLeaveRoomResponse struct {
	OK   bool                    `json:"ok"`
	Room *KittensRoomSnapshotDTO `json:"room,omitempty"`
}

type kittensHistoryResponse struct {
	Matches []mgmodel.KittensMatchHistoryItem `json:"matches"`
	Total   int                               `json:"total"`
}

// GET /api/minigames/kittens/rooms
func listKittensRooms(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := kittensManagerForState(st)
	rooms := mgr.listPublicRooms(ident)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, kittensRoomsListResponse{Rooms: rooms})
}

type createKittensRoomRequest struct {
	Name           string `json:"name,omitempty"`
	Mode           string `json:"mode"`
	MaxPlayers     int    `json:"maxPlayers,omitempty"`
	TableTheme     string `json:"tableTheme,omitempty"`
	AvatarID       string `json:"avatarId,omitempty"`
	IsPrivate      bool   `json:"isPrivate,omitempty"`
	IsSoloAI       bool   `json:"isSoloAi,omitempty"`
	AICount        *int   `json:"aiCount,omitempty"`
	AIDifficulty   string `json:"aiDifficulty,omitempty"`
	TurnTimeoutSec *int   `json:"turnTimeoutSec,omitempty"`
	NopeWindowMs   *int   `json:"nopeWindowMs,omitempty"`
	AutoStart      *bool  `json:"autoStart,omitempty"`
}

// POST /api/minigames/kittens/rooms
func createKittensRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:kittens:room:create", redisclient.ClientIP(r), 20, 5*time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[createKittensRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	mode := kittens.Mode(strings.ToLower(strings.TrimSpace(body.Mode)))
	if !kittens.IsValidMode(mode) {
		mode = kittens.ModeClassic
	}

	maxPlayers := body.MaxPlayers
	if maxPlayers == 0 {
		maxPlayers = 4
	}
	if maxPlayers < kittens.MinPlayers {
		maxPlayers = kittens.MinPlayers
	}
	if maxPlayers > kittens.MaxPlayers {
		maxPlayers = kittens.MaxPlayers
	}

	theme := kittens.TableTheme(strings.ToLower(strings.TrimSpace(body.TableTheme)))
	if !kittens.IsValidTableTheme(theme) {
		theme = kittens.DefaultTableThemeForMode(mode)
	}

	diff := kittens.AIDifficulty(strings.ToLower(strings.TrimSpace(body.AIDifficulty)))
	if !kittens.IsValidDifficulty(diff) {
		diff = kittens.AIMedium
	}

	av := kittens.AvatarID(strings.ToLower(strings.TrimSpace(body.AvatarID)))
	if !kittens.IsValidAvatarID(av) {
		av = kittens.AvatarBomber
	}

	timeoutSec := kittens.DefaultTurnTimeout
	if body.TurnTimeoutSec != nil {
		timeoutSec = kittens.NormalizeTurnTimeoutSec(*body.TurnTimeoutSec)
	}
	nopeMs := kittens.DefaultNopeWindowMs
	if body.NopeWindowMs != nil {
		nopeMs = kittens.NormalizeNopeWindowMs(*body.NopeWindowMs)
	}

	requestedAI := 0
	if body.AICount != nil && *body.AICount > 0 {
		requestedAI = *body.AICount
		if requestedAI > maxPlayers-1 {
			requestedAI = maxPlayers - 1
		}
	} else if body.IsSoloAI {
		requestedAI = maxPlayers - 1
	}

	mgr := kittensManagerForState(st)
	mgr.mu.Lock()
	if len(mgr.byID) >= maxActiveRooms {
		mgr.mu.Unlock()
		apperr.StatusMessage(http.StatusServiceUnavailable, "Hệ thống phòng chơi Mèo Nổ đang quá tải, vui lòng thử lại sau").WriteResponse(w)
		return
	}
	roomID := base.GenerateUUID()
	code := mgr.allocateUniqueCodeLocked()
	roomName := mgmodel.SanitizeGuestDisplayName(body.Name)
	if roomName == "" {
		roomName = fmt.Sprintf("Bàn Mèo Nổ %s", code)
	}
	hostID := ident.PlayerID.String()
	now := time.Now().UTC()

	rm := &kittensRoom{
		ID:             roomID,
		Code:           code,
		Name:           roomName,
		HostActorID:    hostID,
		Status:         "waiting",
		Mode:           mode,
		TableTheme:     theme,
		MaxPlayers:     maxPlayers,
		TurnTimeoutSec: timeoutSec,
		NopeWindowMs:   nopeMs,
		IsPrivate:      body.IsPrivate,
		IsSoloAI:       body.IsSoloAI,
		RequestedAI:    requestedAI,
		AIDifficulty:   diff,
		Players: []KittensRoomPlayerSummaryDTO{{
			ID:          hostID,
			SeatIndex:   0,
			PlayerType:  kittens.PlayerType(ident.PlayerType),
			PlayerID:    &hostID,
			DisplayName: ident.DisplayName,
			Username:    optStringPtr(ident.Username),
			AvatarURL:   optStringPtr(ident.AvatarURL),
			AvatarSeed:  optStringPtr(ident.AvatarSeed),
			AvatarID:    av,
			IsHost:      true,
			IsAI:        false,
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

	shouldAutoStart := body.IsSoloAI || (body.AutoStart != nil && *body.AutoStart)
	if body.AutoStart != nil && !*body.AutoStart {
		shouldAutoStart = false
	}

	rm.mu.Lock()
	if shouldAutoStart {
		targetTotal := 1 + requestedAI
		if targetTotal < kittens.MinPlayers {
			targetTotal = rm.MaxPlayers
		}
		if targetTotal > rm.MaxPlayers {
			targetTotal = rm.MaxPlayers
		}
		appendKittensBotsLocked(rm, targetTotal)
		if startErr := startKittensGameLocked(r.Context(), st, rm); startErr != nil {
			rm.mu.Unlock()
			mgr.deleteRoom(rm)
			startErr.WriteResponse(w)
			return
		}
	}
	snap := rm.snapshotLocked(hostID)
	ver := rm.Version
	rm.mu.Unlock()

	publishKittensRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusCreated, kittensRoomEnvelopeResponse{Room: snap})
}

// GET /api/minigames/kittens/rooms/{id}
func getKittensRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := kittensManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Mèo Nổ").WriteResponse(w)
		return
	}
	viewerID := ""
	if ident != nil {
		viewerID = ident.PlayerID.String()
	}
	snap := rm.SnapshotForViewer(viewerID)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, kittensRoomEnvelopeResponse{Room: snap})
}

type joinKittensRoomRequest struct {
	AvatarID string `json:"avatarId,omitempty"`
}

// POST /api/minigames/kittens/rooms/{id}/join
func joinKittensRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[joinKittensRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := kittensManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Mèo Nổ").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	for i := range rm.Players {
		if rm.Players[i].ID == callerID {
			rm.Players[i].Connected = true
			snap := rm.snapshotLocked(callerID)
			rm.mu.Unlock()
			apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
			apperr.WriteExpressJSON(w, http.StatusOK, kittensRoomEnvelopeResponse{Room: snap})
			return
		}
	}
	if rm.Status != "waiting" {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Phòng chơi Mèo Nổ đã bắt đầu hoặc đã kết thúc").WriteResponse(w)
		return
	}
	if len(rm.Players) >= rm.MaxPlayers {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Phòng chơi Mèo Nổ đã đủ người chơi").WriteResponse(w)
		return
	}

	av := pickUnusedKittensAvatar(rm.Players, kittens.AvatarID(strings.ToLower(strings.TrimSpace(body.AvatarID))))
	rm.Players = append(rm.Players, KittensRoomPlayerSummaryDTO{
		ID:          callerID,
		SeatIndex:   len(rm.Players),
		PlayerType:  kittens.PlayerType(ident.PlayerType),
		PlayerID:    &callerID,
		DisplayName: ident.DisplayName,
		Username:    optStringPtr(ident.Username),
		AvatarURL:   optStringPtr(ident.AvatarURL),
		AvatarSeed:  optStringPtr(ident.AvatarSeed),
		AvatarID:    av,
		IsHost:      false,
		IsAI:        false,
		Ready:       true,
		Connected:   true,
	})
	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	snap := rm.snapshotLocked(callerID)
	ver := rm.Version
	rm.mu.Unlock()

	publishKittensRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, kittensRoomEnvelopeResponse{Room: snap})
}

type configKittensRoomRequest struct {
	Mode           string `json:"mode,omitempty"`
	MaxPlayers     *int   `json:"maxPlayers,omitempty"`
	TableTheme     string `json:"tableTheme,omitempty"`
	AvatarID       string `json:"avatarId,omitempty"`
	AIDifficulty   string `json:"aiDifficulty,omitempty"`
	AICount        *int   `json:"aiCount,omitempty"`
	TurnTimeoutSec *int   `json:"turnTimeoutSec,omitempty"`
	NopeWindowMs   *int   `json:"nopeWindowMs,omitempty"`
	IsPrivate      *bool  `json:"isPrivate,omitempty"`
	Ready          *bool  `json:"ready,omitempty"`
}

// POST /api/minigames/kittens/rooms/{id}/config
func updateKittensRoomConfig(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[configKittensRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := kittensManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Mèo Nổ").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Status != "waiting" {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Không thể đổi cấu hình khi ván đấu đã bắt đầu").WriteResponse(w)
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
		apperr.StatusMessage(http.StatusForbidden, "Bạn không ở trong phòng chơi Mèo Nổ này").WriteResponse(w)
		return
	}

	// Any seated player can update own avatar and ready state.
	if avRaw := strings.ToLower(strings.TrimSpace(body.AvatarID)); avRaw != "" {
		if kittens.IsValidAvatarID(kittens.AvatarID(avRaw)) {
			rm.Players[seatIdx].AvatarID = kittens.AvatarID(avRaw)
		}
	}
	if body.Ready != nil {
		rm.Players[seatIdx].Ready = *body.Ready
	}

	// Host-only lobby settings.
	if rm.HostActorID == callerID {
		modeChanged := false
		if mRaw := strings.ToLower(strings.TrimSpace(body.Mode)); mRaw != "" {
			if m := kittens.Mode(mRaw); kittens.IsValidMode(m) && m != rm.Mode {
				rm.Mode = m
				modeChanged = true
			}
		}
		if thRaw := strings.ToLower(strings.TrimSpace(body.TableTheme)); thRaw != "" {
			if kittens.IsValidTableTheme(kittens.TableTheme(thRaw)) {
				rm.TableTheme = kittens.TableTheme(thRaw)
			}
		} else if modeChanged {
			rm.TableTheme = kittens.DefaultTableThemeForMode(rm.Mode)
		}
		if body.MaxPlayers != nil {
			mp := *body.MaxPlayers
			if mp < kittens.MinPlayers {
				mp = kittens.MinPlayers
			}
			if mp > kittens.MaxPlayers {
				mp = kittens.MaxPlayers
			}
			if mp >= len(rm.Players) {
				rm.MaxPlayers = mp
			}
		}
		if dRaw := strings.ToLower(strings.TrimSpace(body.AIDifficulty)); dRaw != "" {
			if kittens.IsValidDifficulty(kittens.AIDifficulty(dRaw)) {
				rm.AIDifficulty = kittens.AIDifficulty(dRaw)
			}
		}
		if body.AICount != nil {
			ai := *body.AICount
			if ai < 0 {
				ai = 0
			}
			if ai > rm.MaxPlayers-1 {
				ai = rm.MaxPlayers - 1
			}
			rm.RequestedAI = ai
		}
		if body.TurnTimeoutSec != nil {
			rm.TurnTimeoutSec = kittens.NormalizeTurnTimeoutSec(*body.TurnTimeoutSec)
		}
		if body.NopeWindowMs != nil {
			rm.NopeWindowMs = kittens.NormalizeNopeWindowMs(*body.NopeWindowMs)
		}
		if body.IsPrivate != nil {
			rm.IsPrivate = *body.IsPrivate
		}
	}

	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	snap := rm.snapshotLocked(callerID)
	ver := rm.Version
	rm.mu.Unlock()

	publishKittensRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, kittensRoomEnvelopeResponse{Room: snap})
}

type startKittensRoomRequest struct {
	FillAI   bool `json:"fillAi,omitempty"`
	FillBots bool `json:"fillBots,omitempty"`
}

// POST /api/minigames/kittens/rooms/{id}/start
func startKittensRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[startKittensRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := kittensManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Mèo Nổ").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.HostActorID != callerID {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusForbidden, "Chỉ chủ phòng mới có quyền bắt đầu ván Mèo Nổ").WriteResponse(w)
		return
	}
	if rm.Status != "waiting" {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Ván đấu Mèo Nổ đã bắt đầu").WriteResponse(w)
		return
	}

	if body.FillAI || body.FillBots || len(rm.Players) < kittens.MinPlayers {
		appendKittensBotsLocked(rm, rm.MaxPlayers)
	} else if rm.RequestedAI > 0 && len(rm.Players) < rm.MaxPlayers {
		target := len(rm.Players) + rm.RequestedAI
		if target > rm.MaxPlayers {
			target = rm.MaxPlayers
		}
		appendKittensBotsLocked(rm, target)
	}

	if startErr := startKittensGameLocked(r.Context(), st, rm); startErr != nil {
		rm.mu.Unlock()
		startErr.WriteResponse(w)
		return
	}
	snap := rm.snapshotLocked(callerID)
	ver := rm.Version
	rm.mu.Unlock()

	publishKittensRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, kittensRoomEnvelopeResponse{Room: snap})
}

// POST /api/minigames/kittens/rooms/{id}/action
func submitKittensAction(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:kittens:action", redisclient.ClientIP(r), 240, time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[kittensWireActionRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	mgr := kittensManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Mèo Nổ").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	payload := body.toEngineAction()

	rm.mu.Lock()
	seatIdx := -1
	for i := range rm.Players {
		if rm.Players[i].ID == callerID {
			seatIdx = i
			break
		}
	}
	if seatIdx < 0 {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusForbidden, "Bạn không phải người chơi trong phòng Mèo Nổ này").WriteResponse(w)
		return
	}

	// Lightweight cosmetic emote reaction: never mutates turn state, works in lobby or live match.
	if payload.Action == kittens.ActionSendEmote {
		if !kittens.IsValidEmoteID(payload.EmoteID) {
			rm.mu.Unlock()
			apperr.StatusMessage(http.StatusBadRequest, "Biểu cảm không hợp lệ").WriteResponse(w)
			return
		}
		if rm.Game != nil {
			_ = rm.Game.ApplyAction(callerID, payload)
			if rm.Game.LastEmote != nil {
				cp := *rm.Game.LastEmote
				rm.LastEmote = &cp
			}
		} else {
			nowMs := time.Now().UTC().UnixMilli()
			rm.EmoteSeq++
			rm.LastEmote = &kittens.EmoteEvent{
				Seq:         rm.EmoteSeq,
				ActorID:     callerID,
				PlayerID:    callerID,
				DisplayName: rm.Players[seatIdx].DisplayName,
				EmoteID:     payload.EmoteID,
				SentAtMs:    nowMs,
				TimestampMs: nowMs,
			}
		}
		rm.Version++
		rm.UpdatedAt = time.Now().UTC()
		snap := rm.snapshotLocked(callerID)
		ver := rm.Version
		rm.mu.Unlock()

		publishKittensRoomUpdate(st, rm.ID, ver, "emote")
		apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
		apperr.WriteExpressJSON(w, http.StatusOK, kittensRoomEnvelopeResponse{Room: snap})
		return
	}

	if rm.Game == nil {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Ván đấu Mèo Nổ chưa bắt đầu").WriteResponse(w)
		return
	}

	if err := rm.Game.ApplyAction(callerID, payload); err != nil {
		rm.mu.Unlock()
		mapKittensEngineError(err).WriteResponse(w)
		return
	}
	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	persistCompletedKittensMatchIfNeeded(r.Context(), st, mgr, rm)
	snap := rm.snapshotLocked(callerID)
	ver := rm.Version
	rm.mu.Unlock()

	publishKittensRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, kittensRoomEnvelopeResponse{Room: snap})
}

// POST /api/minigames/kittens/rooms/{id}/step-ai
func stepKittensAI(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:kittens:step-ai", redisclient.ClientIP(r), 300, time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	mgr := kittensManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Mèo Nổ").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Game == nil {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Ván đấu Mèo Nổ chưa bắt đầu").WriteResponse(w)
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
		apperr.StatusMessage(http.StatusForbidden, "Bạn không có quyền điều khiển phòng Mèo Nổ này").WriteResponse(w)
		return
	}

	acted, err := rm.Game.StepAI()
	if err != nil {
		rm.mu.Unlock()
		mapKittensEngineError(err).WriteResponse(w)
		return
	}
	if acted {
		rm.Version++
		rm.UpdatedAt = time.Now().UTC()
		persistCompletedKittensMatchIfNeeded(r.Context(), st, mgr, rm)
	}
	snap := rm.snapshotLocked(callerID)
	ver := rm.Version
	rm.mu.Unlock()

	if acted {
		publishKittensRoomUpdate(st, rm.ID, ver, "state_changed")
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, kittensStepAIResponse{Room: snap, Acted: acted})
}

// POST /api/minigames/kittens/rooms/{id}/leave
func leaveKittensRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	mgr := kittensManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Mèo Nổ").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Status == "waiting" {
		nextPlayers := make([]KittensRoomPlayerSummaryDTO, 0, len(rm.Players))
		for _, p := range rm.Players {
			if p.ID != callerID {
				p.SeatIndex = len(nextPlayers)
				nextPlayers = append(nextPlayers, p)
			}
		}
		rm.Players = nextPlayers
		remainingHumans := 0
		newHost := ""
		for i := range rm.Players {
			if !rm.Players[i].IsAI {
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
			apperr.WriteExpressJSON(w, http.StatusOK, kittensLeaveRoomResponse{OK: true, Room: nil})
			return
		}
		if rm.HostActorID == callerID && newHost != "" {
			rm.HostActorID = newHost
		}
		rm.Version++
		rm.UpdatedAt = time.Now().UTC()
		snap := rm.snapshotLocked("")
		ver := rm.Version
		rm.mu.Unlock()

		publishKittensRoomUpdate(st, rm.ID, ver, "state_changed")
		apperr.WriteExpressJSON(w, http.StatusOK, kittensLeaveRoomResponse{OK: true, Room: &snap})
		return
	}

	// Active or finished match: convert leaving human into AI bot takeover so online match continues.
	remainingHumans := 0
	for i := range rm.Players {
		if rm.Players[i].ID == callerID {
			rm.Players[i].Connected = false
			rm.Players[i].IsAI = true
			rm.Players[i].PlayerType = kittens.PlayerTypeBot
			rm.Players[i].AIDifficulty = kittens.AIMedium
		}
		if !rm.Players[i].IsAI {
			remainingHumans++
		}
	}
	if rm.Game != nil {
		for i := range rm.Game.Players {
			if rm.Game.Players[i].ID == callerID {
				rm.Game.Players[i].IsAI = true
				rm.Game.Players[i].PlayerType = kittens.PlayerTypeBot
				rm.Game.Players[i].AIDifficulty = kittens.AIMedium
			}
		}
	}
	if remainingHumans == 0 {
		rm.mu.Unlock()
		mgr.deleteRoom(rm)
		apperr.WriteExpressJSON(w, http.StatusOK, kittensLeaveRoomResponse{OK: true, Room: nil})
		return
	}
	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	snap := rm.snapshotLocked("")
	ver := rm.Version
	rm.mu.Unlock()

	publishKittensRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.WriteExpressJSON(w, http.StatusOK, kittensLeaveRoomResponse{OK: true, Room: &snap})
}
