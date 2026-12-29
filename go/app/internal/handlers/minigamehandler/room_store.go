package minigamehandler

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/monopoly"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

const (
	roomWaitingTTL   = 2 * time.Hour
	roomPlayingTTL   = 4 * time.Hour
	roomFinishedTTL  = 30 * time.Minute
	roomSweepPeriod  = 5 * time.Minute
	maxActiveRooms   = 500
	roomCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

var vietnameseBotNames = []string{
	"Tỷ Phú Minh Khôi",
	"Đại Gia Thảo Vy",
	"Chủ Tịch Hoàng Nam",
	"Nữ Hoàng Lan Anh",
}

type monopolyRoom struct {
	mu              sync.Mutex
	ID              uuid.UUID
	Code            string
	Name            string
	HostPlayerID    string
	Status          string // "waiting" | "playing" | "finished"
	Mode            monopoly.GameMode
	WireMode        string // "solo_ai" | "online_pvp" | "online_mixed"
	Rules           monopoly.GameRulesConfig
	MaxPlayers      int
	IsPrivate       bool
	RequestedBots   int
	BotDifficulty   monopoly.BotDifficulty
	Players         []RoomPlayerSummaryDTO
	Game            *monopoly.GameState
	Version         int64
	MatchPersisted  bool
	CreatedAt       time.Time
	StartedAt       time.Time
	UpdatedAt       time.Time
	FinishedAt      *time.Time
}

func (rm *monopolyRoom) snapshotLocked() RoomSnapshotDTO {
	players := make([]RoomPlayerSummaryDTO, len(rm.Players))
	copy(players, rm.Players)
	var gs *MonopolyGameStateDTO
	if rm.Game != nil {
		gs = buildGameStateDTO(rm, rm.Game)
	}
	return RoomSnapshotDTO{
		ID:            rm.ID.String(),
		Code:          rm.Code,
		Name:          rm.Name,
		HostPlayerID:  rm.HostPlayerID,
		Status:        rm.Status,
		Mode:          rm.WireMode,
		RuleMode:      rm.Rules.RuleMode(),
		Rules:         rm.Rules,
		MaxPlayers:    rm.MaxPlayers,
		IsPrivate:     rm.IsPrivate,
		BotDifficulty: rm.BotDifficulty,
		Players:       players,
		GameState:     gs,
		Version:       rm.Version,
		CreatedAt:     formatTimeISO(rm.CreatedAt),
		UpdatedAt:     formatTimeISO(rm.UpdatedAt),
	}
}

type memLeaderboardRow struct {
	entry mgmodel.LeaderboardEntry
}

// RoomManager coordinates active Monopoly rooms and provides in-memory fallback
// persistence when st.DB is nil (unit tests).
type RoomManager struct {
	mu       sync.RWMutex
	byID     map[uuid.UUID]*monopolyRoom
	byCode   map[string]*monopolyRoom

	memMu      sync.RWMutex
	memGuests  map[uuid.UUID]*mgmodel.GuestProfileDoc
	memLB      map[string]*memLeaderboardRow // key: playerType + ":" + playerID
	memHistory map[string][]mgmodel.MatchHistoryItem
}

func newRoomManager() *RoomManager {
	return &RoomManager{
		byID:       make(map[uuid.UUID]*monopolyRoom),
		byCode:     make(map[string]*monopolyRoom),
		memGuests:  make(map[uuid.UUID]*mgmodel.GuestProfileDoc),
		memLB:      make(map[string]*memLeaderboardRow),
		memHistory: make(map[string][]mgmodel.MatchHistoryItem),
	}
}

var managersByState sync.Map // map[*state.AppState]*RoomManager

func managerForState(st *state.AppState) *RoomManager {
	if val, ok := managersByState.Load(st); ok {
		return val.(*RoomManager)
	}
	fresh := newRoomManager()
	actual, _ := managersByState.LoadOrStore(st, fresh)
	return actual.(*RoomManager)
}

func generateRoomCode() string {
	var buf [6]byte
	_, _ = rand.Read(buf[:])
	var b strings.Builder
	b.Grow(6)
	for _, v := range buf {
		b.WriteByte(roomCodeAlphabet[int(v)%len(roomCodeAlphabet)])
	}
	return b.String()
}

func (m *RoomManager) allocateUniqueCodeLocked() string {
	for i := 0; i < 32; i++ {
		code := generateRoomCode()
		if _, exists := m.byCode[code]; !exists {
			return code
		}
	}
	return strings.ToUpper(base.UUIDRandomSuffix(base.GenerateUUID(), 6))
}

func (m *RoomManager) getRoom(idOrCode string) *monopolyRoom {
	trimmed := strings.TrimSpace(idOrCode)
	if trimmed == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if uid, err := uuid.Parse(trimmed); err == nil {
		if rm, ok := m.byID[uid]; ok {
			return rm
		}
	}
	return m.byCode[strings.ToUpper(trimmed)]
}

func (m *RoomManager) deleteRoom(rm *monopolyRoom) {
	if rm == nil {
		return
	}
	m.mu.Lock()
	delete(m.byID, rm.ID)
	delete(m.byCode, rm.Code)
	m.mu.Unlock()
}

func (m *RoomManager) listPublicRooms(caller *CallerIdentity) []RoomSnapshotDTO {
	m.mu.RLock()
	rooms := make([]*monopolyRoom, 0, len(m.byID))
	for _, rm := range m.byID {
		rooms = append(rooms, rm)
	}
	m.mu.RUnlock()

	callerID := ""
	if caller != nil {
		callerID = caller.PlayerID.String()
	}

	out := make([]RoomSnapshotDTO, 0, len(rooms))
	for _, rm := range rooms {
		rm.mu.Lock()
		include := false
		if rm.Status == "waiting" && rm.Mode == monopoly.ModeOnline && !rm.IsPrivate {
			include = true
		} else if callerID != "" {
			for _, p := range rm.Players {
				if p.ID == callerID {
					include = true
					break
				}
			}
		}
		if include {
			out = append(out, rm.snapshotLocked())
		}
		rm.mu.Unlock()
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out
}

func (m *RoomManager) sweepExpired(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, rm := range m.byID {
		rm.mu.Lock()
		age := now.Sub(rm.UpdatedAt)
		expired := (rm.Status == "waiting" && age > roomWaitingTTL) ||
			(rm.Status == "playing" && age > roomPlayingTTL) ||
			(rm.Status == "finished" && age > roomFinishedTTL)
		rm.mu.Unlock()
		if expired {
			delete(m.byID, id)
			delete(m.byCode, rm.Code)
		}
	}
}

// SpawnRoomSweeper starts a shutdown-aware goroutine that prunes expired in-memory
// Monopoly, Gunny, UNO, and Exploding Kittens rooms.
func SpawnRoomSweeper(ctx context.Context, st *state.AppState) {
	if st == nil {
		return
	}
	mgr := managerForState(st)
	gunnyMgr := gunnyManagerForState(st)
	unoMgr := unoManagerForState(st)
	kittensMgr := kittensManagerForState(st)
	var shutdownCh <-chan struct{}
	if st.Realtime != nil {
		shutdownCh = st.Realtime.ShutdownChan()
	}
	go func() {
		ticker := time.NewTicker(roomSweepPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-shutdownCh:
				return
			case now := <-ticker.C:
				nowUTC := now.UTC()
				mgr.sweepExpired(nowUTC)
				gunnyMgr.sweepExpired(nowUTC)
				unoMgr.sweepExpired(nowUTC)
				kittensMgr.sweepExpired(nowUTC)
			}
		}
	}()
}

func pickUnusedToken(existing []RoomPlayerSummaryDTO, preferred monopoly.TokenID) monopoly.TokenID {
	used := make(map[monopoly.TokenID]bool, len(existing))
	for _, p := range existing {
		used[p.TokenID] = true
	}
	if monopoly.IsValidTokenID(preferred) && !used[preferred] {
		return preferred
	}
	for _, spec := range monopoly.CollectibleTokens {
		if !used[spec.ID] {
			return spec.ID
		}
	}
	return monopoly.DefaultTokenForSeat(len(existing))
}

func appendBotsLocked(rm *monopolyRoom, count int) {
	botIdx := 0
	for _, p := range rm.Players {
		if p.PlayerType == monopoly.PlayerTypeBot {
			botIdx++
		}
	}
	for i := 0; i < count && len(rm.Players) < rm.MaxPlayers; i++ {
		tok := pickUnusedToken(rm.Players, "")
		name := vietnameseBotNames[botIdx%len(vietnameseBotNames)]
		botIdx++
		rm.Players = append(rm.Players, RoomPlayerSummaryDTO{
			ID:            fmt.Sprintf("bot_%s_%d", rm.Code, botIdx),
			PlayerType:    monopoly.PlayerTypeBot,
			PlayerID:      nil,
			DisplayName:   name,
			TokenID:       tok,
			BotDifficulty: rm.BotDifficulty,
			IsHost:        false,
			Ready:         true,
			Connected:     true,
		})
	}
}

func startGameLocked(ctx context.Context, st *state.AppState, rm *monopolyRoom) *apperr.AppError {
	if len(rm.Players) < monopoly.MinPlayers {
		return apperr.StatusMessage(http.StatusBadRequest, "Cần ít nhất 2 người chơi để bắt đầu ván đấu")
	}

	// Batch-load real ELO ratings for human participants before match creation.
	var eloKeys []mgmodel.PlayerKey
	for _, pl := range rm.Players {
		if pl.PlayerType != monopoly.PlayerTypeBot {
			if uid, err := uuid.Parse(pl.ID); err == nil {
				eloKeys = append(eloKeys, mgmodel.PlayerKey{
					PlayerType: string(pl.PlayerType),
					PlayerID:   uid,
				})
			}
		}
	}
	eloMap := map[mgmodel.PlayerKey]int{}
	if st != nil && st.DB != nil && len(eloKeys) > 0 {
		eloMap = mgmodel.LookupPlayerELOs(ctx, st.DB, eloKeys)
	}

	cfgs := make([]monopoly.PlayerConfig, len(rm.Players))
	for i, pl := range rm.Players {
		curELO := 0
		if pl.PlayerType != monopoly.PlayerTypeBot {
			if uid, err := uuid.Parse(pl.ID); err == nil {
				curELO = eloMap[mgmodel.PlayerKey{PlayerType: string(pl.PlayerType), PlayerID: uid}]
			}
		}
		uname, avURL, avSeed := "", "", ""
		if pl.Username != nil {
			uname = *pl.Username
		}
		if pl.AvatarURL != nil {
			avURL = *pl.AvatarURL
		}
		if pl.AvatarSeed != nil {
			avSeed = *pl.AvatarSeed
		}
		cfgs[i] = monopoly.PlayerConfig{
			ID:            pl.ID,
			PlayerType:    pl.PlayerType,
			DisplayName:   pl.DisplayName,
			Username:      uname,
			AvatarURL:     avURL,
			AvatarSeed:    avSeed,
			TokenID:       pl.TokenID,
			BotDifficulty: pl.BotDifficulty,
			CurrentELO:    curELO,
		}
	}

	game, err := monopoly.NewGame(
		base.GenerateUUID().String(),
		rm.Mode,
		rm.Rules,
		rm.BotDifficulty,
		cfgs,
		0,
		nil,
	)
	if err != nil {
		return apperr.BadRequest(err.Error())
	}

	now := time.Now().UTC()
	rm.Game = game
	rm.Status = "playing"
	rm.StartedAt = now
	rm.UpdatedAt = now
	rm.Version++
	return nil
}

func publishRoomUpdate(st *state.AppState, snap RoomSnapshotDTO) {
	if st == nil || st.Realtime == nil {
		return
	}
	roomUUID, err := uuid.Parse(snap.ID)
	if err != nil {
		return
	}
	st.Realtime.PublishMinigameRoom(realtime.MinigameRoomEvent{
		RoomID:  roomUUID,
		Kind:    "state_update",
		Version: snap.Version,
		Room:    snap,
	})
}

func persistCompletedMatchIfNeeded(ctx context.Context, st *state.AppState, mgr *RoomManager, rm *monopolyRoom) {
	if rm.Game == nil || rm.Game.Phase != monopoly.PhaseGameOver || rm.MatchPersisted {
		return
	}
	now := time.Now().UTC()
	rm.Status = "finished"
	rm.FinishedAt = &now
	rm.UpdatedAt = now
	rm.MatchPersisted = true

	matchID, err := uuid.Parse(rm.Game.ID)
	if err != nil {
		matchID = base.GenerateUUID()
	}
	rulesBytes, _ := json.Marshal(rm.Rules)

	winnerType := ""
	var winnerID *uuid.UUID
	winnerName := ""
	if len(rm.Game.FinalStandings) > 0 {
		top := rm.Game.FinalStandings[0]
		winnerType = string(top.PlayerType)
		winnerName = top.DisplayName
		if top.PlayerType != monopoly.PlayerTypeBot {
			if uid, uErr := uuid.Parse(top.PlayerID); uErr == nil {
				winnerID = &uid
			}
		}
	}

	players := make([]mgmodel.MatchPlayerInput, len(rm.Game.FinalStandings))
	for i, s := range rm.Game.FinalStandings {
		var pid *uuid.UUID
		if s.PlayerType != monopoly.PlayerTypeBot {
			if uid, uErr := uuid.Parse(s.PlayerID); uErr == nil {
				pid = &uid
			}
		}
		players[i] = mgmodel.MatchPlayerInput{
			PlayerType:            string(s.PlayerType),
			PlayerID:              pid,
			DisplayName:           s.DisplayName,
			Username:              s.Username,
			AvatarURL:             s.AvatarURL,
			AvatarSeed:            s.AvatarSeed,
			TokenID:               string(s.TokenID),
			Placement:             s.Placement,
			NetWorth:              s.NetWorth,
			FinalCash:             s.FinalCash,
			PropertiesOwned:       s.PropertiesOwned,
			MonopoliesCount:       s.MonopoliesCount,
			BankruptciesInflicted: s.BankruptciesInflicted,
			Score:                 s.Score,
			EloDelta:              s.EloDelta,
		}
	}

	rec := mgmodel.MatchRecordInput{
		MatchID:          matchID,
		RoomCode:         rm.Code,
		Mode:             rm.WireMode,
		RuleMode:         string(rm.Game.RuleMode),
		BotDifficulty:    string(rm.BotDifficulty),
		RulesJSON:        rulesBytes,
		WinnerPlayerType: winnerType,
		WinnerPlayerID:   winnerID,
		WinnerName:       winnerName,
		TotalTurns:       rm.Game.TurnNumber,
		DurationSeconds:  formatDurationSecs(rm.StartedAt, now),
		CreatedAt:        rm.StartedAt,
		FinishedAt:       now,
		Players:          players,
	}

	if st != nil && st.DB != nil {
		if persistErr := mgmodel.RecordCompletedMatch(ctx, st.DB, rec); persistErr != nil {
			slog.Error("Failed persisting completed Monopoly match", "matchId", rec.MatchID, "error", persistErr.Message)
			return
		}
		redisclient.BumpVersion(ctx, st.Redis, redisclient.KeyMinigameLeaderboardVersion)
		return
	}
	mgr.recordMemMatch(rec)
}

// --- In-memory fallback helpers (used only when st.DB == nil in unit tests) ---

func (m *RoomManager) createMemGuest(displayName string) *mgmodel.GuestProfileDoc {
	doc, _ := mgmodel.CreateGuestProfile(context.Background(), nil, displayName)
	m.memMu.Lock()
	m.memGuests[doc.ID] = doc
	m.memMu.Unlock()
	return doc
}

func (m *RoomManager) getMemGuest(id uuid.UUID) *mgmodel.GuestProfileDoc {
	m.memMu.RLock()
	doc := m.memGuests[id]
	m.memMu.RUnlock()
	if doc == nil {
		return nil
	}
	cp := *doc
	return &cp
}

func (m *RoomManager) updateMemGuestName(id uuid.UUID, cleanName string) *mgmodel.GuestProfileDoc {
	m.memMu.Lock()
	defer m.memMu.Unlock()
	doc, ok := m.memGuests[id]
	if !ok {
		return nil
	}
	doc.DisplayName = cleanName
	doc.UpdatedAt = time.Now().UTC()
	key := "guest:" + id.String()
	if row, exists := m.memLB[key]; exists {
		row.entry.DisplayName = cleanName
	}
	cp := *doc
	return &cp
}

func (m *RoomManager) claimMemGuestToUser(guestID uuid.UUID, reg CallerIdentity) (int, *apperr.AppError) {
	m.memMu.Lock()
	defer m.memMu.Unlock()
	doc, ok := m.memGuests[guestID]
	if !ok {
		return 0, apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phiên khách để liên kết")
	}
	if doc.ClaimedByUserID != nil && *doc.ClaimedByUserID != reg.PlayerID {
		return 0, apperr.StatusMessage(http.StatusConflict, "Phiên khách này đã được liên kết với tài khoản khác")
	}
	uid := reg.PlayerID
	doc.ClaimedByUserID = &uid
	doc.UpdatedAt = time.Now().UTC()

	gKey := "guest:" + guestID.String()
	uKey := "user:" + reg.PlayerID.String()
	merged := 0
	if gRow, exists := m.memLB[gKey]; exists {
		merged = gRow.entry.GamesPlayed
		if uRow, hasU := m.memLB[uKey]; hasU {
			uRow.entry.GamesPlayed += gRow.entry.GamesPlayed
			uRow.entry.OfficialGamesPlayed += gRow.entry.OfficialGamesPlayed
			uRow.entry.Wins += gRow.entry.Wins
			uRow.entry.TotalScore += gRow.entry.TotalScore
			if gRow.entry.BestScore > uRow.entry.BestScore {
				uRow.entry.BestScore = gRow.entry.BestScore
			}
			if gRow.entry.PeakNetWorth > uRow.entry.PeakNetWorth {
				uRow.entry.PeakNetWorth = gRow.entry.PeakNetWorth
			}
			if gRow.entry.ELO > uRow.entry.ELO {
				uRow.entry.ELO = gRow.entry.ELO
			}
			uRow.entry.WinRate = math.Round((float64(uRow.entry.Wins)/float64(uRow.entry.GamesPlayed))*1000) / 10
		} else {
			moved := gRow.entry
			moved.PlayerType = "user"
			moved.PlayerID = reg.PlayerID.String()
			moved.DisplayName = reg.DisplayName
			moved.Username = optStringPtr(reg.Username)
			moved.AvatarURL = optStringPtr(reg.AvatarURL)
			m.memLB[uKey] = &memLeaderboardRow{entry: moved}
		}
		delete(m.memLB, gKey)
	}
	if hist := m.memHistory[gKey]; len(hist) > 0 {
		m.memHistory[uKey] = append(hist, m.memHistory[uKey]...)
		delete(m.memHistory, gKey)
		if merged < len(hist) {
			merged = len(hist)
		}
	}
	return merged, nil
}

func (m *RoomManager) recordMemMatch(rec mgmodel.MatchRecordInput) {
	m.memMu.Lock()
	defer m.memMu.Unlock()
	finishedISO := formatTimeISO(rec.FinishedAt)
	for _, pl := range rec.Players {
		if (pl.PlayerType != "user" && pl.PlayerType != "guest") || pl.PlayerID == nil {
			continue
		}
		key := pl.PlayerType + ":" + pl.PlayerID.String()
		row, ok := m.memLB[key]
		if !ok {
			row = &memLeaderboardRow{
				entry: mgmodel.LeaderboardEntry{
					PlayerType:  pl.PlayerType,
					PlayerID:    pl.PlayerID.String(),
					DisplayName: pl.DisplayName,
					Username:    optStringPtr(pl.Username),
					AvatarURL:   optStringPtr(pl.AvatarURL),
					AvatarSeed:  optStringPtr(pl.AvatarSeed),
					ELO:         1200,
				},
			}
			m.memLB[key] = row
		}
		row.entry.DisplayName = pl.DisplayName
		row.entry.ELO += pl.EloDelta
		if row.entry.ELO < monopoly.MinELO {
			row.entry.ELO = monopoly.MinELO
		}
		row.entry.GamesPlayed++
		if rec.RuleMode == "official" {
			row.entry.OfficialGamesPlayed++
		}
		if pl.Placement == 1 {
			row.entry.Wins++
			if rec.TotalTurns > 0 && (row.entry.BestTurnWin == nil || rec.TotalTurns < *row.entry.BestTurnWin) {
				t := rec.TotalTurns
				row.entry.BestTurnWin = &t
			}
		}
		if pl.Score > row.entry.BestScore {
			row.entry.BestScore = pl.Score
		}
		row.entry.TotalScore += int64(pl.Score)
		if pl.NetWorth > row.entry.PeakNetWorth {
			row.entry.PeakNetWorth = pl.NetWorth
		}
		row.entry.BankruptciesInflicted += pl.BankruptciesInflicted
		row.entry.WinRate = math.Round((float64(row.entry.Wins)/float64(row.entry.GamesPlayed))*1000) / 10
		row.entry.LastPlayedAt = &finishedISO

		bd := rec.BotDifficulty
		m.memHistory[key] = append([]mgmodel.MatchHistoryItem{{
			MatchID:          rec.MatchID.String(),
			RoomCode:         rec.RoomCode,
			Mode:             rec.Mode,
			RuleMode:         rec.RuleMode,
			BotDifficulty:    &bd,
			WinnerName:       rec.WinnerName,
			WinnerPlayerType: rec.WinnerPlayerType,
			TotalTurns:       rec.TotalTurns,
			DurationSeconds:  rec.DurationSeconds,
			MyPlacement:      pl.Placement,
			MyScore:          pl.Score,
			MyNetWorth:       pl.NetWorth,
			MyEloDelta:       pl.EloDelta,
			MyTokenID:        pl.TokenID,
			FinishedAt:       finishedISO,
		}}, m.memHistory[key]...)
	}
}

func (m *RoomManager) queryMemLeaderboard(params mgmodel.LeaderboardQuery, caller *CallerIdentity) mgmodel.LeaderboardResponse {
	p := params.Normalize()
	m.memMu.RLock()
	rows := make([]mgmodel.LeaderboardEntry, 0, len(m.memLB))
	for _, r := range m.memLB {
		e := r.entry
		if p.RuleMode == "official" && e.OfficialGamesPlayed <= 0 {
			continue
		}
		if p.Filter == "registered" && e.PlayerType != "user" {
			continue
		}
		if p.Filter == "guest" && e.PlayerType != "guest" {
			continue
		}
		rows = append(rows, e)
	}
	m.memMu.RUnlock()

	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch p.Sort {
		case "best_score":
			if a.BestScore != b.BestScore {
				return a.BestScore > b.BestScore
			}
		case "wins":
			if a.Wins != b.Wins {
				return a.Wins > b.Wins
			}
		case "peak_net_worth":
			if a.PeakNetWorth != b.PeakNetWorth {
				return a.PeakNetWorth > b.PeakNetWorth
			}
		}
		if a.ELO != b.ELO {
			return a.ELO > b.ELO
		}
		if a.BestScore != b.BestScore {
			return a.BestScore > b.BestScore
		}
		return a.PlayerID < b.PlayerID
	})

	var myEntry *mgmodel.LeaderboardEntry
	for idx := range rows {
		rows[idx].Rank = idx + 1
		if caller != nil && rows[idx].PlayerType == caller.PlayerType && rows[idx].PlayerID == caller.PlayerID.String() {
			cp := rows[idx]
			myEntry = &cp
		}
	}

	total := len(rows)
	start := p.Offset
	if start > total {
		start = total
	}
	end := start + p.Limit
	if end > total {
		end = total
	}
	return mgmodel.LeaderboardResponse{
		Entries:  rows[start:end],
		Total:    total,
		Limit:    p.Limit,
		Offset:   p.Offset,
		Filter:   p.Filter,
		RuleMode: p.RuleMode,
		Sort:     p.Sort,
		MyEntry:  myEntry,
	}
}
