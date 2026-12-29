package minigamehandler

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/monopoly"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

// RegisterJSONRoutes mounts all Mini Game JSON REST routes on jsonMux.
func RegisterJSONRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("POST /api/minigames/guest-session", func(w http.ResponseWriter, r *http.Request) {
		createOrResumeGuestSession(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/guest-session", func(w http.ResponseWriter, r *http.Request) {
		getGuestSession(w, r, st)
	})
	mux.HandleFunc("PATCH /api/minigames/guest-session", func(w http.ResponseWriter, r *http.Request) {
		patchGuestSession(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/guest-session/claim", func(w http.ResponseWriter, r *http.Request) {
		claimGuestSession(w, r, st)
	})

	mux.HandleFunc("GET /api/minigames/monopoly/rooms", func(w http.ResponseWriter, r *http.Request) {
		listRooms(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/monopoly/rooms", func(w http.ResponseWriter, r *http.Request) {
		createRoom(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/monopoly/rooms/{id}", func(w http.ResponseWriter, r *http.Request) {
		getRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/monopoly/rooms/{id}/join", func(w http.ResponseWriter, r *http.Request) {
		joinRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/monopoly/rooms/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		startRoom(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/monopoly/rooms/{id}/action", func(w http.ResponseWriter, r *http.Request) {
		submitAction(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/monopoly/rooms/{id}/step-ai", func(w http.ResponseWriter, r *http.Request) {
		stepAI(w, r, st)
	})
	mux.HandleFunc("POST /api/minigames/monopoly/rooms/{id}/leave", func(w http.ResponseWriter, r *http.Request) {
		leaveRoom(w, r, st)
	})

	mux.HandleFunc("GET /api/minigames/monopoly/leaderboard", func(w http.ResponseWriter, r *http.Request) {
		getLeaderboard(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/monopoly/history", func(w http.ResponseWriter, r *http.Request) {
		getHistory(w, r, st)
	})

	registerGunnyJSONRoutes(mux, st)
	registerUnoJSONRoutes(mux, st)
	registerKittensJSONRoutes(mux, st)
}

// RegisterSSERoutes mounts uncompressed Mini Game SSE stream routes on sseMux.
func RegisterSSERoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/minigames/monopoly/rooms/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		streamRoom(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/gunny/rooms/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		streamGunnyRoom(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/uno/rooms/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		streamUnoRoom(w, r, st)
	})
	mux.HandleFunc("GET /api/minigames/kittens/rooms/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		streamKittensRoom(w, r, st)
	})
}

func requireCallerIdentity(w http.ResponseWriter, r *http.Request, st *state.AppState) (*CallerIdentity, bool) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return nil, false
	}
	if ident == nil {
		apperr.StatusMessage(http.StatusUnauthorized, "Vui lòng đăng nhập hoặc tạo phiên khách trước khi chơi").WriteResponse(w)
		return nil, false
	}
	return ident, true
}

func mapEngineError(err error) *apperr.AppError {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, monopoly.ErrNotYourTurn):
		return apperr.StatusMessage(http.StatusForbidden, err.Error())
	case errors.Is(err, monopoly.ErrInvalidPhase), errors.Is(err, monopoly.ErrGameAlreadyOver):
		return apperr.StatusMessage(http.StatusConflict, err.Error())
	default:
		return apperr.StatusMessage(http.StatusBadRequest, err.Error())
	}
}

type roomsListResponse struct {
	Rooms []RoomSnapshotDTO `json:"rooms"`
}

type roomEnvelopeResponse struct {
	Room RoomSnapshotDTO `json:"room"`
}

type stepAIResponse struct {
	Room  RoomSnapshotDTO `json:"room"`
	Acted bool            `json:"acted"`
}

type leaveRoomResponse struct {
	OK   bool             `json:"ok"`
	Room *RoomSnapshotDTO `json:"room"`
}

// GET /api/minigames/monopoly/rooms
func listRooms(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := managerForState(st)
	rooms := mgr.listPublicRooms(ident)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, roomsListResponse{Rooms: rooms})
}

type createRoomRequest struct {
	Name          string                    `json:"name"`
	Mode          string                    `json:"mode"`
	MaxPlayers    int                       `json:"maxPlayers"`
	IsPrivate     bool                      `json:"isPrivate"`
	BotCount      *int                      `json:"botCount,omitempty"`
	BotDifficulty string                    `json:"botDifficulty"`
	TokenID       string                    `json:"tokenId"`
	Rules         *monopoly.GameRulesConfig `json:"rules,omitempty"`
}

// POST /api/minigames/monopoly/rooms
func createRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:room:create", redisclient.ClientIP(r), 20, 5*time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[createRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	maxPlayers := body.MaxPlayers
	if maxPlayers < monopoly.MinPlayers {
		maxPlayers = monopoly.MinPlayers
	}
	if maxPlayers > monopoly.MaxPlayers {
		maxPlayers = monopoly.MaxPlayers
	}

	var rules monopoly.GameRulesConfig
	if body.Rules != nil {
		rules = *body.Rules
	}
	rules = rules.Normalize()

	diff := monopoly.BotDifficulty(strings.ToLower(strings.TrimSpace(body.BotDifficulty)))
	if diff != monopoly.BotEasy && diff != monopoly.BotMedium && diff != monopoly.BotHard {
		diff = monopoly.BotMedium
	}

	rawMode := strings.ToLower(strings.TrimSpace(body.Mode))
	engineMode := monopoly.ModeSoloAI
	wireMode := "solo_ai"
	switch rawMode {
	case "online", "online_pvp", "multiplayer":
		engineMode = monopoly.ModeOnline
		wireMode = "online_pvp"
	case "online_mixed":
		engineMode = monopoly.ModeOnline
		wireMode = "online_mixed"
	default:
		engineMode = monopoly.ModeSoloAI
		wireMode = "solo_ai"
	}

	requestedBots := 0
	if body.BotCount != nil && *body.BotCount > 0 {
		requestedBots = *body.BotCount
		if requestedBots > maxPlayers-1 {
			requestedBots = maxPlayers - 1
		}
	} else if engineMode == monopoly.ModeSoloAI {
		requestedBots = maxPlayers - 1
	}

	mgr := managerForState(st)
	mgr.mu.Lock()
	if len(mgr.byID) >= maxActiveRooms {
		mgr.mu.Unlock()
		apperr.StatusMessage(http.StatusServiceUnavailable, "Hệ thống phòng chơi đang quá tải, vui lòng thử lại sau").WriteResponse(w)
		return
	}
	roomID := base.GenerateUUID()
	code := mgr.allocateUniqueCodeLocked()
	roomName := mgmodel.SanitizeGuestDisplayName(body.Name)
	if roomName == "" {
		roomName = fmt.Sprintf("Bàn Tỷ Phú %s", code)
	}
	token := pickUnusedToken(nil, monopoly.TokenID(strings.ToLower(strings.TrimSpace(body.TokenID))))
	hostID := ident.PlayerID.String()
	now := time.Now().UTC()

	rm := &monopolyRoom{
		ID:            roomID,
		Code:          code,
		Name:          roomName,
		HostPlayerID:  hostID,
		Status:        "waiting",
		Mode:          engineMode,
		WireMode:      wireMode,
		Rules:         rules,
		MaxPlayers:    maxPlayers,
		IsPrivate:     body.IsPrivate,
		RequestedBots: requestedBots,
		BotDifficulty: diff,
		Players: []RoomPlayerSummaryDTO{{
			ID:          hostID,
			PlayerType:  monopoly.PlayerType(ident.PlayerType),
			PlayerID:    &hostID,
			DisplayName: ident.DisplayName,
			Username:    optStringPtr(ident.Username),
			AvatarURL:   optStringPtr(ident.AvatarURL),
			AvatarSeed:  optStringPtr(ident.AvatarSeed),
			TokenID:     token,
			IsHost:      true,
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

	rm.mu.Lock()
	if engineMode == monopoly.ModeSoloAI {
		appendBotsLocked(rm, requestedBots)
		if startErr := startGameLocked(r.Context(), st, rm); startErr != nil {
			rm.mu.Unlock()
			mgr.deleteRoom(rm)
			startErr.WriteResponse(w)
			return
		}
	}
	snap := rm.snapshotLocked()
	rm.mu.Unlock()

	publishRoomUpdate(st, snap)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusCreated, roomEnvelopeResponse{Room: snap})
}

// GET /api/minigames/monopoly/rooms/{id}
func getRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	mgr := managerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi").WriteResponse(w)
		return
	}
	rm.mu.Lock()
	snap := rm.snapshotLocked()
	rm.mu.Unlock()

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, roomEnvelopeResponse{Room: snap})
}

type joinRoomRequest struct {
	TokenID string `json:"tokenId"`
}

// POST /api/minigames/monopoly/rooms/{id}/join
func joinRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[joinRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := managerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	// Idempotent rejoin if player is already seated.
	for i := range rm.Players {
		if rm.Players[i].ID == callerID {
			rm.Players[i].Connected = true
			snap := rm.snapshotLocked()
			rm.mu.Unlock()
			apperr.WriteExpressJSON(w, http.StatusOK, roomEnvelopeResponse{Room: snap})
			return
		}
	}
	if rm.Status != "waiting" {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Phòng chơi đã bắt đầu hoặc đã kết thúc").WriteResponse(w)
		return
	}
	if len(rm.Players) >= rm.MaxPlayers {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Phòng chơi đã đủ số lượng người chơi").WriteResponse(w)
		return
	}

	tok := pickUnusedToken(rm.Players, monopoly.TokenID(strings.ToLower(strings.TrimSpace(body.TokenID))))
	rm.Players = append(rm.Players, RoomPlayerSummaryDTO{
		ID:          callerID,
		PlayerType:  monopoly.PlayerType(ident.PlayerType),
		PlayerID:    &callerID,
		DisplayName: ident.DisplayName,
		Username:    optStringPtr(ident.Username),
		AvatarURL:   optStringPtr(ident.AvatarURL),
		AvatarSeed:  optStringPtr(ident.AvatarSeed),
		TokenID:     tok,
		IsHost:      false,
		Ready:       true,
		Connected:   true,
	})
	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	snap := rm.snapshotLocked()
	rm.mu.Unlock()

	publishRoomUpdate(st, snap)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, roomEnvelopeResponse{Room: snap})
}

type startRoomRequest struct {
	FillBots bool `json:"fillBots"`
}

// POST /api/minigames/monopoly/rooms/{id}/start
func startRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[startRoomRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := managerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi").WriteResponse(w)
		return
	}

	rm.mu.Lock()
	if rm.HostPlayerID != ident.PlayerID.String() {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusForbidden, "Chỉ chủ phòng mới có quyền bắt đầu ván đấu").WriteResponse(w)
		return
	}
	if rm.Status != "waiting" {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Ván đấu đã bắt đầu").WriteResponse(w)
		return
	}

	if body.FillBots || rm.WireMode == "online_mixed" || rm.RequestedBots > 0 {
		need := rm.MaxPlayers - len(rm.Players)
		if !body.FillBots && rm.RequestedBots > 0 && rm.RequestedBots < need {
			need = rm.RequestedBots
		}
		if need > 0 {
			appendBotsLocked(rm, need)
			if rm.WireMode == "online_pvp" {
				rm.WireMode = "online_mixed"
			}
		}
	}

	if startErr := startGameLocked(r.Context(), st, rm); startErr != nil {
		rm.mu.Unlock()
		startErr.WriteResponse(w)
		return
	}
	snap := rm.snapshotLocked()
	rm.mu.Unlock()

	publishRoomUpdate(st, snap)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, roomEnvelopeResponse{Room: snap})
}

// POST /api/minigames/monopoly/rooms/{id}/action
func submitAction(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:action", redisclient.ClientIP(r), 120, time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	body, appErr := apperr.DecodeAppJSON[wireActionRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	mgr := managerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Game == nil {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Ván đấu chưa bắt đầu").WriteResponse(w)
		return
	}
	isSeat := false
	for _, p := range rm.Game.Players {
		if p.ID == callerID {
			isSeat = true
			break
		}
	}
	if !isSeat {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusForbidden, "Bạn không phải người chơi trong phòng này").WriteResponse(w)
		return
	}

	payload, isNoOp := body.toEngineAction(rm.Game)
	if !isNoOp {
		if _, err := rm.Game.ApplyAction(callerID, payload); err != nil {
			rm.mu.Unlock()
			mapEngineError(err).WriteResponse(w)
			return
		}
		rm.Version++
		rm.UpdatedAt = time.Now().UTC()
		persistCompletedMatchIfNeeded(r.Context(), st, mgr, rm)
	}
	snap := rm.snapshotLocked()
	rm.mu.Unlock()

	if !isNoOp {
		publishRoomUpdate(st, snap)
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, roomEnvelopeResponse{Room: snap})
}

// POST /api/minigames/monopoly/rooms/{id}/step-ai
func stepAI(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:step-ai", redisclient.ClientIP(r), 180, time.Minute) {
		return
	}
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	mgr := managerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Game == nil {
		rm.mu.Unlock()
		apperr.StatusMessage(http.StatusConflict, "Ván đấu chưa bắt đầu").WriteResponse(w)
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

	_, acted, err := rm.Game.StepAI()
	if err != nil {
		rm.mu.Unlock()
		mapEngineError(err).WriteResponse(w)
		return
	}
	if acted {
		rm.Version++
		rm.UpdatedAt = time.Now().UTC()
		persistCompletedMatchIfNeeded(r.Context(), st, mgr, rm)
	}
	snap := rm.snapshotLocked()
	rm.mu.Unlock()

	if acted {
		publishRoomUpdate(st, snap)
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, stepAIResponse{Room: snap, Acted: acted})
}

// POST /api/minigames/monopoly/rooms/{id}/leave
func leaveRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, ok := requireCallerIdentity(w, r, st)
	if !ok {
		return
	}
	mgr := managerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi").WriteResponse(w)
		return
	}

	callerID := ident.PlayerID.String()
	rm.mu.Lock()
	if rm.Status == "waiting" {
		nextPlayers := make([]RoomPlayerSummaryDTO, 0, len(rm.Players))
		for _, p := range rm.Players {
			if p.ID != callerID {
				nextPlayers = append(nextPlayers, p)
			}
		}
		rm.Players = nextPlayers
		remainingHumans := 0
		newHost := ""
		for i := range rm.Players {
			if rm.Players[i].PlayerType != monopoly.PlayerTypeBot {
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
			apperr.WriteExpressJSON(w, http.StatusOK, leaveRoomResponse{OK: true, Room: nil})
			return
		}
		if rm.HostPlayerID == callerID && newHost != "" {
			rm.HostPlayerID = newHost
		}
		rm.Version++
		rm.UpdatedAt = time.Now().UTC()
		snap := rm.snapshotLocked()
		rm.mu.Unlock()
		publishRoomUpdate(st, snap)
		apperr.WriteExpressJSON(w, http.StatusOK, leaveRoomResponse{OK: true, Room: &snap})
		return
	}

	// Active or finished match: convert leaving human into AI bot takeover so online match continues.
	remainingHumans := 0
	for i := range rm.Players {
		if rm.Players[i].ID == callerID {
			rm.Players[i].Connected = false
			rm.Players[i].PlayerType = monopoly.PlayerTypeBot
			rm.Players[i].BotDifficulty = monopoly.BotMedium
		}
		if rm.Players[i].PlayerType != monopoly.PlayerTypeBot {
			remainingHumans++
		}
	}
	if rm.Game != nil {
		for i := range rm.Game.Players {
			if rm.Game.Players[i].ID == callerID {
				rm.Game.Players[i].PlayerType = monopoly.PlayerTypeBot
				rm.Game.Players[i].BotDifficulty = monopoly.BotMedium
			}
		}
	}
	if remainingHumans == 0 {
		rm.mu.Unlock()
		mgr.deleteRoom(rm)
		apperr.WriteExpressJSON(w, http.StatusOK, leaveRoomResponse{OK: true, Room: nil})
		return
	}
	rm.Version++
	rm.UpdatedAt = time.Now().UTC()
	snap := rm.snapshotLocked()
	rm.mu.Unlock()

	publishRoomUpdate(st, snap)
	apperr.WriteExpressJSON(w, http.StatusOK, leaveRoomResponse{OK: true, Room: &snap})
}

func parseIntQueryParam(r *http.Request, name string, fallback int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return v
}

// GET /api/minigames/monopoly/leaderboard
func getLeaderboard(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	params := mgmodel.LeaderboardQuery{
		Filter:   r.URL.Query().Get("filter"),
		RuleMode: r.URL.Query().Get("ruleMode"),
		Sort:     r.URL.Query().Get("sort"),
		Limit:    parseIntQueryParam(r, "limit", mgmodel.DefaultLeaderboardSize),
		Offset:   parseIntQueryParam(r, "offset", 0),
	}.Normalize()

	mgr := managerForState(st)
	if st == nil || st.DB == nil {
		resp := mgr.queryMemLeaderboard(params, ident)
		apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
		apperr.WriteExpressJSON(w, http.StatusOK, resp)
		return
	}

	ctx := r.Context()
	var page mgmodel.LeaderboardPage
	cachedHit := false
	cacheKey := ""
	if st.Redis != nil {
		ver := redisclient.GetVersion(ctx, st.Redis, redisclient.KeyMinigameLeaderboardVersion)
		cacheKey = redisclient.KeyMinigameLeaderboard(ver, params.CacheSignature())
		if cached, ok := redisclient.GetJSON[mgmodel.LeaderboardPage](ctx, st.Redis, cacheKey); ok {
			page = cached
			cachedHit = true
		}
	}
	if !cachedHit {
		loaded, qErr := mgmodel.QueryLeaderboard(ctx, st.DB, params)
		if qErr != nil {
			qErr.WriteResponse(w)
			return
		}
		page = loaded
		if st.Redis != nil && cacheKey != "" {
			redisclient.SetJSONExactAsync(st.Redis, cacheKey, page, redisclient.TTLMinigameLeaderboard)
		}
	}

	var myEntry *mgmodel.LeaderboardEntry
	if ident != nil {
		me, meErr := mgmodel.QueryMyLeaderboardEntry(ctx, st.DB, params, ident.PlayerType, ident.PlayerID)
		if meErr == nil {
			myEntry = me
		}
	}

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, mgmodel.LeaderboardResponse{
		Entries:  page.Entries,
		Total:    page.Total,
		Limit:    page.Limit,
		Offset:   page.Offset,
		Filter:   page.Filter,
		RuleMode: page.RuleMode,
		Sort:     page.Sort,
		MyEntry:  myEntry,
	})
}

type historyResponse struct {
	Items []mgmodel.MatchHistoryItem `json:"items"`
	Total int                        `json:"total"`
}

// GET /api/minigames/monopoly/history
func getHistory(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	limit := parseIntQueryParam(r, "limit", 15)
	offset := parseIntQueryParam(r, "offset", 0)
	if ident == nil {
		apperr.WriteExpressJSON(w, http.StatusOK, historyResponse{Items: []mgmodel.MatchHistoryItem{}, Total: 0})
		return
	}

	mgr := managerForState(st)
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
		slice := append([]mgmodel.MatchHistoryItem{}, all[offset:end]...)
		apperr.WriteExpressJSON(w, http.StatusOK, historyResponse{Items: slice, Total: len(all)})
		return
	}

	items, qErr := mgmodel.QueryMatchHistory(r.Context(), st.DB, ident.PlayerType, ident.PlayerID, limit, offset)
	if qErr != nil {
		qErr.WriteResponse(w)
		return
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, historyResponse{
		Items: items,
		Total: len(items),
	})
}
