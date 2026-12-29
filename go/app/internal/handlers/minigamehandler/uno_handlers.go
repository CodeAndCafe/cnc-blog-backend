package minigamehandler

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/uno"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

func registerUnoJSONRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/minigames/uno/rooms", func(w http.ResponseWriter, r *http.Request) {
		listUnoRooms(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/uno/rooms", func(w http.ResponseWriter, r *http.Request) {
		createUnoRoom(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/uno/rooms/{id}", func(w http.ResponseWriter, r *http.Request) {
		getUnoRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/uno/rooms/{id}/join", func(w http.ResponseWriter, r *http.Request) {
		joinUnoRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/uno/rooms/{id}/config", func(w http.ResponseWriter, r *http.Request) {
		updateUnoRoomConfig(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/uno/rooms/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		startUnoRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/uno/rooms/{id}/action", func(w http.ResponseWriter, r *http.Request) {
		submitUnoAction(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/uno/rooms/{id}/step-ai", func(w http.ResponseWriter, r *http.Request) {
		stepUnoAI(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/uno/rooms/{id}/leave", func(w http.ResponseWriter, r *http.Request) {
		leaveUnoRoom(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/uno/leaderboard", func(w http.ResponseWriter, r *http.Request) {
		getUnoLeaderboard(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/uno/history", func(w http.ResponseWriter, r *http.Request) {
		getUnoHistory(w, r, st)
	})
}

func mapUnoEngineError(err error) *apperr.AppError {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, uno.ErrNotYourTurn):
		return apperr.StatusMessage(http.StatusForbidden, err.Error())
	case errors.Is(err, uno.ErrInvalidPhase),
		errors.Is(err, uno.ErrGameAlreadyOver),
		errors.Is(err, uno.ErrStaleDiscardVersion),
		errors.Is(err, uno.ErrUnoGracePeriod):
		return apperr.StatusMessage(http.StatusConflict, err.Error())
	default:
		return apperr.StatusMessage(http.StatusBadRequest, err.Error())
	}
}

type unoRoomsListResponse struct {
	Rooms []UnoRoomSnapshotDTO `json:"rooms"`
}

type unoRoomEnvelopeResponse struct {
	Room UnoRoomSnapshotDTO `json:"room"`
}

type unoStepAIResponse struct {
	Room  UnoRoomSnapshotDTO `json:"room"`
	Acted bool               `json:"acted"`
}

type unoLeaveRoomResponse struct {
	OK   bool                `json:"ok"`
	Room *UnoRoomSnapshotDTO `json:"room,omitempty"`
}

type unoHistoryResponse struct {
	Matches []mgmodel.UnoMatchHistoryItem `json:"matches"`
	Total   int                           `json:"total"`
}

// GET /api/minigames/uno/rooms
func listUnoRooms(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := unoManagerForState(st)
	rooms := mgr.listPublicRooms(ident)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, unoRoomsListResponse{Rooms: rooms})
}

type createUnoRoomRequest struct {
	Name           string           `json:"name,omitempty"`
	Mode           string           `json:"mode"`
	Rules          *uno.RulesConfig `json:"rules,omitempty"`
	MaxPlayers     int              `json:"maxPlayers,omitempty"`
	TableTheme     string           `json:"tableTheme,omitempty"`
	AvatarID       string           `json:"avatarId,omitempty"`
	IsPrivate      bool             `json:"isPrivate,omitempty"`
	IsSoloAI       bool             `json:"isSoloAi,omitempty"`
	AICount        *int             `json:"aiCount,omitempty"`
	AIDifficulty   string           `json:"aiDifficulty,omitempty"`
	TargetScore    *int             `json:"targetScore,omitempty"`
	TurnTimeoutSec *int             `json:"turnTimeoutSec,omitempty"`
	AutoStart      *bool            `json:"autoStart,omitempty"`
}

// POST /api/minigames/uno/rooms
func createUnoRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:uno:room:create", redisclient.ClientIP(r), 20, 5*time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[createUnoRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	mode := uno.Mode(strings.ToLower(strings.TrimSpace(body.Mode)))
	if !uno.IsValidMode(mode) {
		mode = uno.ModeClassic
	}

	var rules uno.RulesConfig
	if body.Rules != nil {
		rules = *body.Rules
		if rules.Mode == "" {
			rules.Mode = mode
		}
	} else {
		rules = uno.DefaultRulesForMode(mode)
	}
	if body.TargetScore != nil {
		rules.TargetScore = *body.TargetScore
	}
	if body.TurnTimeoutSec != nil {
		rules.TurnTimeoutSec = *body.TurnTimeoutSec
	}
	rules = uno.NormalizeRules(rules)
	mode = rules.Mode

	maxPlayers := body.MaxPlayers
	if maxPlayers == 0 {
		maxPlayers = uno.MaxPlayers
	}
	if maxPlayers < uno.MinPlayers {
		maxPlayers = uno.MinPlayers
	}
	if maxPlayers > uno.MaxPlayers {
		maxPlayers = uno.MaxPlayers
	}

	theme := uno.TableTheme(strings.ToLower(strings.TrimSpace(body.TableTheme)))
	if !uno.IsValidTableTheme(theme) {
		theme = uno.DefaultTableThemeForMode(mode)
	}

	diff := uno.AIDifficulty(strings.ToLower(strings.TrimSpace(body.AIDifficulty)))
	if !uno.IsValidDifficulty(diff) {
		diff = uno.AIMedium
	}

	av := uno.AvatarID(strings.ToLower(strings.TrimSpace(body.AvatarID)))
	if !uno.IsValidAvatarID(av) {
		av = uno.AvatarFox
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

	mgr := unoManagerForState(st)
	mgr.mu.Lock()
	if len(mgr.byID) >= maxActiveRooms {
		mgr.mu.Unlock()
		apperr.StatusMessage(http.StatusServiceUnavailable, "Hệ thống phòng chơi UNO đang quá tải, vui lòng thử lại sau").WriteResponse(w)
		return
	}
	roomID := base.GenerateUUID()
	code := mgr.allocateUniqueCodeLocked()
	roomName := mgmodel.SanitizeGuestDisplayName(body.Name)
	if roomName == "" {
		roomName = fmt.Sprintf("Bàn UNO %s", code)
	}
	hostID := ident.PlayerID.String()
	now := time.Now().UTC()

	rm := &unoRoom{
		ID:           roomID,
		Code:         code,
		Name:         roomName,
		HostActorID:  hostID,
		Status:       "waiting",
		Mode:         mode,
		Rules:        rules,
		TableTheme:   theme,
		MaxPlayers:   maxPlayers,
		IsPrivate:    body.IsPrivate,
		IsSoloAI:     body.IsSoloAI,
		RequestedAI:  requestedAI,
		AIDifficulty: diff,
		Players: []UnoRoomPlayerSummaryDTO{{
			ID:          hostID,
			SeatIndex:   0,
			PlayerType:  uno.PlayerType(ident.PlayerType),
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
		if targetTotal < uno.MinPlayers {
			targetTotal = rm.MaxPlayers
		}
		if targetTotal > rm.MaxPlayers {
			targetTotal = rm.MaxPlayers
		}
		appendUnoBotsLocked(rm, targetTotal)
		if startErr := startUnoGameLocked(r.Context(), st, rm); startErr != nil {
			rm.mu.Unlock()
			mgr.deleteRoom(rm)
			startErr.WriteResponse(w)
			return
		}
	}
	snap := rm.snapshotLocked(hostID)
	ver := rm.Version
	rm.mu.Unlock()

	publishUnoRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusCreated, unoRoomEnvelopeResponse{Room: snap})
}

// GET /api/minigames/uno/rooms/{id}
func getUnoRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := unoManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi UNO").WriteResponse(w)
		return
	}
	viewerID := ""
	if ident != nil {
		viewerID = ident.PlayerID.String()
	}
	snap := rm.SnapshotForViewer(viewerID)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, unoRoomEnvelopeResponse{Room: snap})
}

type joinUnoRoomRequest struct {
	AvatarID string `json:"avatarId,omitempty"`
}

// POST /api/minigames/uno/rooms/{id}/join
func joinUnoRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[joinUnoRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := unoManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi UNO").WriteResponse(w)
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
			apperr.WriteExpressJSON(w, http.StatusOK, unoRoomEnvelopeResponse{Room: snap})
			return
		}
	}
	if rm.Status != "waiting" {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Phòng chơi UNO đã bắt đầu hoặc đã kết thúc").WriteResponse(w)
		return
	}
	if len(rm.Players) >= rm.MaxPlayers {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Phòng chơi UNO đã đủ người chơi").WriteResponse(w)
		return
	}

	av := pickUnusedUnoAvatar(rm.Players, uno.AvatarID(strings.ToLower(strings.TrimSpace(body.AvatarID))))
	rm.Players = append(rm.Players, UnoRoomPlayerSummaryDTO{
		ID:          callerID,
		SeatIndex:   len(rm.Players),
		PlayerType:  uno.PlayerType(ident.PlayerType),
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

	publishUnoRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, unoRoomEnvelopeResponse{Room: snap})
}

type configUnoRoomRequest struct {
	Mode           string           `json:"mode,omitempty"`
	Rules          *uno.RulesConfig `json:"rules,omitempty"`
	MaxPlayers     *int             `json:"maxPlayers,omitempty"`
	TableTheme     string           `json:"tableTheme,omitempty"`
	AvatarID       string           `json:"avatarId,omitempty"`
	AIDifficulty   string           `json:"aiDifficulty,omitempty"`
	AICount        *int             `json:"aiCount,omitempty"`
	TargetScore    *int             `json:"targetScore,omitempty"`
	TurnTimeoutSec *int             `json:"turnTimeoutSec,omitempty"`
	IsPrivate      *bool            `json:"isPrivate,omitempty"`
	Ready          *bool            `json:"ready,omitempty"`
}

// POST /api/minigames/uno/rooms/{id}/config
func updateUnoRoomConfig(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[configUnoRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := unoManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi UNO").WriteResponse(w)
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
		apperr.StatusMessage(http.StatusForbidden, "Bạn không ở trong phòng chơi UNO này").WriteResponse(w)
		return
	}

	// Any seated player can update own avatar and ready state.
	if avRaw := strings.ToLower(strings.TrimSpace(body.AvatarID)); avRaw != "" {
		if uno.IsValidAvatarID(uno.AvatarID(avRaw)) {
			rm.Players[seatIdx].AvatarID = uno.AvatarID(avRaw)
		}
	}
	if body.Ready != nil {
		rm.Players[seatIdx].Ready = *body.Ready
	}

	// Host-only lobby settings.
	if rm.HostActorID == callerID {
		rules := rm.Rules
		modeChanged := false
		if mRaw := strings.ToLower(strings.TrimSpace(body.Mode)); mRaw != "" {
			if m := uno.Mode(mRaw); uno.IsValidMode(m) && m != rm.Mode {
				rm.Mode = m
				rules = uno.DefaultRulesForMode(m)
				rules.TargetScore = rm.Rules.TargetScore
				rules.TurnTimeoutSec = rm.Rules.TurnTimeoutSec
				modeChanged = true
			}
		}
		if body.Rules != nil {
			rules = *body.Rules
			if rules.Mode == "" {
				rules.Mode = rm.Mode
			}
		}
		if body.TargetScore != nil {
			rules.TargetScore = *body.TargetScore
		}
		if body.TurnTimeoutSec != nil {
			rules.TurnTimeoutSec = *body.TurnTimeoutSec
		}
		rm.Rules = uno.NormalizeRules(rules)
		rm.Mode = rm.Rules.Mode

		if thRaw := strings.ToLower(strings.TrimSpace(body.TableTheme)); thRaw != "" {
			if uno.IsValidTableTheme(uno.TableTheme(thRaw)) {
				rm.TableTheme = uno.TableTheme(thRaw)
			}
		} else if modeChanged {
			rm.TableTheme = uno.DefaultTableThemeForMode(rm.Mode)
		}

		if body.MaxPlayers != nil {
			mp := *body.MaxPlayers
			if mp < uno.MinPlayers {
				mp = uno.MinPlayers
			}
			if mp > uno.MaxPlayers {
				mp = uno.MaxPlayers
			}
			if mp >= len(rm.Players) {
				rm.MaxPlayers = mp
			}
		}
		if dRaw := strings.ToLower(strings.TrimSpace(body.AIDifficulty)); dRaw != "" {
			if uno.IsValidDifficulty(uno.AIDifficulty(dRaw)) {
				rm.AIDifficulty = uno.AIDifficulty(dRaw)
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
		if body.IsPrivate != nil {
			rm.IsPrivate = *body.IsPrivate
		}
	}

	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	snap := rm.snapshotLocked(callerID)
	ver := rm.Version
	rm.mu.Unlock()

	publishUnoRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, unoRoomEnvelopeResponse{Room: snap})
}

type startUnoRoomRequest struct {
	FillAI   bool `json:"fillAi,omitempty"`
	FillBots bool `json:"fillBots,omitempty"`
}

// POST /api/minigames/uno/rooms/{id}/start
func startUnoRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[startUnoRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := unoManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi UNO").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.HostActorID != callerID {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusForbidden, "Chỉ chủ phòng mới có quyền bắt đầu ván UNO").WriteResponse(w)
		return
	}
	if rm.Status != "waiting" {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Ván đấu UNO đã bắt đầu").WriteResponse(w)
		return
	}

	if body.FillAI || body.FillBots || len(rm.Players) < uno.MinPlayers {
		appendUnoBotsLocked(rm, rm.MaxPlayers)
	} else if rm.RequestedAI > 0 && len(rm.Players) < rm.MaxPlayers {
		target := len(rm.Players) + rm.RequestedAI
		if target > rm.MaxPlayers {
			target = rm.MaxPlayers
		}
		appendUnoBotsLocked(rm, target)
	}

	if startErr := startUnoGameLocked(r.Context(), st, rm); startErr != nil {
		rm.mu.Unlock()
		startErr.WriteResponse(w)
		return
	}
	snap := rm.snapshotLocked(callerID)
	ver := rm.Version
	rm.mu.Unlock()

	publishUnoRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, unoRoomEnvelopeResponse{Room: snap})
}

// POST /api/minigames/uno/rooms/{id}/action
func submitUnoAction(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:uno:action", redisclient.ClientIP(r), 240, time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[unoWireActionRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	mgr := unoManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi UNO").WriteResponse(w)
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
		apperr.StatusMessage(http.StatusForbidden, "Bạn không phải người chơi trong phòng UNO này").WriteResponse(w)
		return
	}

	// Lightweight cosmetic emote reaction: never mutates turn state, works in lobby or live game!
	if payload.Action == uno.ActionSendEmote {
		if !uno.IsValidEmoteID(payload.EmoteID) {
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
			rm.LastEmote = &uno.EmoteEvent{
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

		publishUnoRoomUpdate(st, rm.ID, ver, "emote")
		apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
		apperr.WriteExpressJSON(w, http.StatusOK, unoRoomEnvelopeResponse{Room: snap})
		return
	}

	if rm.Game == nil {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Ván đấu UNO chưa bắt đầu").WriteResponse(w)
		return
	}

	if err := rm.Game.ApplyAction(callerID, payload); err != nil {
		rm.mu.Unlock()
		mapUnoEngineError(err).WriteResponse(w)
		return
	}
	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	persistCompletedUnoMatchIfNeeded(r.Context(), st, mgr, rm)
	snap := rm.snapshotLocked(callerID)
	ver := rm.Version
	rm.mu.Unlock()

	publishUnoRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, unoRoomEnvelopeResponse{Room: snap})
}

// POST /api/minigames/uno/rooms/{id}/step-ai
func stepUnoAI(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:uno:step-ai", redisclient.ClientIP(r), 300, time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	mgr := unoManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi UNO").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Game == nil {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Ván đấu UNO chưa bắt đầu").WriteResponse(w)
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
		apperr.StatusMessage(http.StatusForbidden, "Bạn không có quyền điều khiển phòng UNO này").WriteResponse(w)
		return
	}

	acted, err := rm.Game.StepAI()
	if err != nil {
		rm.mu.Unlock()
		mapUnoEngineError(err).WriteResponse(w)
		return
	}
	if acted {
		rm.Version++
		rm.UpdatedAt = time.Now().UTC()
		persistCompletedUnoMatchIfNeeded(r.Context(), st, mgr, rm)
	}
	snap := rm.snapshotLocked(callerID)
	ver := rm.Version
	rm.mu.Unlock()

	if acted {
		publishUnoRoomUpdate(st, rm.ID, ver, "state_changed")
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, unoStepAIResponse{Room: snap, Acted: acted})
}

// POST /api/minigames/uno/rooms/{id}/leave
func leaveUnoRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	mgr := unoManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi UNO").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Status == "waiting" {
		nextPlayers := make([]UnoRoomPlayerSummaryDTO, 0, len(rm.Players))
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
			apperr.WriteExpressJSON(w, http.StatusOK, unoLeaveRoomResponse{OK: true, Room: nil})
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

		publishUnoRoomUpdate(st, rm.ID, ver, "state_changed")
		apperr.WriteExpressJSON(w, http.StatusOK, unoLeaveRoomResponse{OK: true, Room: &snap})
		return
	}

	// Active or finished match: convert leaving human into AI bot takeover so online match continues.
	remainingHumans := 0
	for i := range rm.Players {
		if rm.Players[i].ID == callerID {
			rm.Players[i].Connected = false
			rm.Players[i].IsAI = true
			rm.Players[i].PlayerType = uno.PlayerTypeBot
			rm.Players[i].AIDifficulty = uno.AIMedium
		}
		if !rm.Players[i].IsAI {
			remainingHumans++
		}
	}
	if rm.Game != nil {
		for i := range rm.Game.Players {
			if rm.Game.Players[i].ID == callerID {
				rm.Game.Players[i].IsAI = true
				rm.Game.Players[i].PlayerType = uno.PlayerTypeBot
				rm.Game.Players[i].AIDifficulty = uno.AIMedium
			}
		}
	}
	if remainingHumans == 0 {
		rm.mu.Unlock()
		mgr.deleteRoom(rm)
		apperr.WriteExpressJSON(w, http.StatusOK, unoLeaveRoomResponse{OK: true, Room: nil})
		return
	}
	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	snap := rm.snapshotLocked("")
	ver := rm.Version
	rm.mu.Unlock()

	publishUnoRoomUpdate(st, rm.ID, ver, "state_changed")
	apperr.WriteExpressJSON(w, http.StatusOK, unoLeaveRoomResponse{OK: true, Room: &snap})
}

