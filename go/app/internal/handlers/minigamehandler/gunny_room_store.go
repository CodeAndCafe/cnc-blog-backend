package minigamehandler

import (
	"context"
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
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/gunny"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

var gunnyBotNames = []string{
	"Xạ Thủ Gà Rừng",
	"Thần Công Bão Lửa",
	"Cung Thủ Tuyết Sơn",
	"Kỵ Sĩ Pháo Đài",
}

type gunnyRoom struct {
	mu             sync.Mutex
	ID             uuid.UUID
	Code           string
	HostActorID    string
	Status         string // "waiting" | "playing" | "finished"
	Mode           gunny.GameMode
	MapID          gunny.MapID
	BossID         gunny.BossID
	MaxPlayers     int
	IsPrivate      bool
	BotDifficulty  gunny.BotDifficulty
	Players        []GunnyRoomPlayerSummaryDTO
	Game           *gunny.GameState
	Version        int64
	MatchPersisted bool
	CreatedAt      time.Time
	StartedAt      time.Time
	UpdatedAt      time.Time
	FinishedAt     *time.Time
}

func (rm *gunnyRoom) snapshotLocked(callerID string) GunnyRoomSnapshotDTO {
	players := make([]GunnyRoomPlayerSummaryDTO, len(rm.Players))
	copy(players, rm.Players)
	var gs *GunnyGameStateDTO
	if rm.Game != nil {
		gs = buildGunnyGameStateDTO(rm, rm.Game)
	}
	var myID *string
	if callerID != "" {
		for _, p := range rm.Players {
			if p.ID == callerID {
				cp := callerID
				myID = &cp
				break
			}
		}
	}
	return GunnyRoomSnapshotDTO{
		ID:            rm.ID.String(),
		RoomCode:      rm.Code,
		Status:        rm.Status,
		Mode:          rm.Mode,
		MapID:         rm.MapID,
		BossID:        rm.BossID,
		MaxPlayers:    rm.MaxPlayers,
		BotDifficulty: rm.BotDifficulty,
		IsPrivate:     rm.IsPrivate,
		HostActorID:   rm.HostActorID,
		MyActorID:     myID,
		Players:       players,
		GameState:     gs,
		Version:       rm.Version,
		CreatedAt:     formatTimeISO(rm.CreatedAt),
		UpdatedAt:     formatTimeISO(rm.UpdatedAt),
	}
}

type memGunnyLBRow struct {
	entry mgmodel.GunnyLeaderboardEntry
}

// GunnyRoomManager coordinates active Gunny II rooms and provides in-memory fallback
// persistence when st.DB is nil (unit tests).
type GunnyRoomManager struct {
	mu     sync.RWMutex
	byID   map[uuid.UUID]*gunnyRoom
	byCode map[string]*gunnyRoom

	memMu      sync.RWMutex
	memLB      map[string]*memGunnyLBRow // key: playerType + ":" + playerID
	memHistory map[string][]mgmodel.GunnyMatchHistoryItem
}

func newGunnyRoomManager() *GunnyRoomManager {
	return &GunnyRoomManager{
		byID:       make(map[uuid.UUID]*gunnyRoom),
		byCode:     make(map[string]*gunnyRoom),
		memLB:      make(map[string]*memGunnyLBRow),
		memHistory: make(map[string][]mgmodel.GunnyMatchHistoryItem),
	}
}

var gunnyManagersByState sync.Map // map[*state.AppState]*GunnyRoomManager

func gunnyManagerForState(st *state.AppState) *GunnyRoomManager {
	if val, ok := gunnyManagersByState.Load(st); ok {
		return val.(*GunnyRoomManager)
	}
	fresh := newGunnyRoomManager()
	actual, _ := gunnyManagersByState.LoadOrStore(st, fresh)
	return actual.(*GunnyRoomManager)
}

func (m *GunnyRoomManager) allocateUniqueCodeLocked() string {
	for i := 0; i < 32; i++ {
		code := generateRoomCode()
		if _, exists := m.byCode[code]; !exists {
			return code
		}
	}
	return strings.ToUpper(base.UUIDRandomSuffix(base.GenerateUUID(), 6))
}

func (m *GunnyRoomManager) getRoom(idOrCode string) *gunnyRoom {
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

func (m *GunnyRoomManager) deleteRoom(rm *gunnyRoom) {
	if rm == nil {
		return
	}
	m.mu.Lock()
	delete(m.byID, rm.ID)
	delete(m.byCode, rm.Code)
	m.mu.Unlock()
}

func (m *GunnyRoomManager) listPublicRooms(caller *CallerIdentity) []GunnyRoomSnapshotDTO {
	m.mu.RLock()
	rooms := make([]*gunnyRoom, 0, len(m.byID))
	for _, rm := range m.byID {
		rooms = append(rooms, rm)
	}
	m.mu.RUnlock()

	callerID := ""
	if caller != nil {
		callerID = caller.PlayerID.String()
	}

	out := make([]GunnyRoomSnapshotDTO, 0, len(rooms))
	for _, rm := range rooms {
		rm.mu.Lock()
		include := false
		if rm.Status == "waiting" && !rm.IsPrivate {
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
			out = append(out, rm.snapshotLocked(callerID))
		}
		rm.mu.Unlock()
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out
}

func (m *GunnyRoomManager) sweepExpired(now time.Time) {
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

func balancedGunnyTeam(players []GunnyRoomPlayerSummaryDTO, mode gunny.GameMode) int {
	if mode == gunny.ModeBossRaid {
		return 1
	}
	t1, t2 := 0, 0
	for _, p := range players {
		if p.Team == 2 {
			t2++
		} else {
			t1++
		}
	}
	if t2 < t1 {
		return 2
	}
	return 1
}

func appendGunnyBotsLocked(rm *gunnyRoom, targetTotal int) {
	botIdx := 0
	for _, p := range rm.Players {
		if p.IsBot {
			botIdx++
		}
	}
	for len(rm.Players) < targetTotal && len(rm.Players) < rm.MaxPlayers {
		team := balancedGunnyTeam(rm.Players, rm.Mode)
		wID := gunny.OrderedWeaponIDs[(botIdx+2)%len(gunny.OrderedWeaponIDs)]
		aID := gunny.OrderedAvatarIDs[(botIdx+1)%len(gunny.OrderedAvatarIDs)]
		name := gunnyBotNames[botIdx%len(gunnyBotNames)]
		botIdx++
		rm.Players = append(rm.Players, GunnyRoomPlayerSummaryDTO{
			ID:            fmt.Sprintf("gbot_%s_%d", rm.Code, botIdx),
			PlayerType:    gunny.PlayerTypeBot,
			PlayerID:      nil,
			DisplayName:   name,
			Team:          team,
			WeaponID:      wID,
			AvatarID:      aID,
			IsHost:        false,
			IsBot:         true,
			BotDifficulty: rm.BotDifficulty,
			Ready:         true,
			Connected:     true,
		})
	}
}

func startGunnyGameLocked(ctx context.Context, st *state.AppState, rm *gunnyRoom) *apperr.AppError {
	if rm.Mode != gunny.ModeBossRaid && len(rm.Players) < 2 {
		return apperr.StatusMessage(http.StatusBadRequest, "Cần ít nhất 2 xạ thủ để bắt đầu trận đấu")
	}
	if len(rm.Players) < 1 {
		return apperr.StatusMessage(http.StatusBadRequest, "Cần ít nhất 1 xạ thủ để bắt đầu")
	}

	var eloKeys []mgmodel.PlayerKey
	for _, pl := range rm.Players {
		if !pl.IsBot {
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
		eloMap = mgmodel.LookupGunnyPlayerELOs(ctx, st.DB, eloKeys)
	}

	cfgs := make([]gunny.PlayerConfig, len(rm.Players))
	for i, pl := range rm.Players {
		curELO := 0
		if !pl.IsBot {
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
		cfgs[i] = gunny.PlayerConfig{
			ID:            pl.ID,
			PlayerType:    pl.PlayerType,
			DisplayName:   pl.DisplayName,
			Username:      uname,
			AvatarURL:     avURL,
			AvatarSeed:    avSeed,
			Team:          pl.Team,
			IsBot:         pl.IsBot,
			BotDifficulty: pl.BotDifficulty,
			WeaponID:      pl.WeaponID,
			AvatarID:      pl.AvatarID,
			CurrentELO:    curELO,
		}
	}

	now := time.Now().UTC()
	game, err := gunny.NewGame(gunny.NewGameConfig{
		GameID:        base.GenerateUUID().String(),
		RoomCode:      rm.Code,
		Mode:          rm.Mode,
		MapID:         rm.MapID,
		BossID:        rm.BossID,
		BotDifficulty: rm.BotDifficulty,
		Seed:          now.UnixNano(),
		Players:       cfgs,
	})
	if err != nil {
		return apperr.BadRequest(err.Error())
	}

	rm.Game = game
	rm.Status = "playing"
	rm.StartedAt = now
	rm.UpdatedAt = now
	rm.Version++
	return nil
}

func publishGunnyRoomUpdate(st *state.AppState, snap GunnyRoomSnapshotDTO) {
	if st == nil || st.Realtime == nil {
		return
	}
	roomUUID, err := uuid.Parse(snap.ID)
	if err != nil {
		return
	}
	// Shared room broadcasts reach every subscriber in the room and must NEVER
	// carry one caller's myActorId (direct HTTP responses & SSE connected retain it).
	snap.MyActorID = nil
	st.Realtime.PublishMinigameRoom(realtime.MinigameRoomEvent{
		RoomID:  roomUUID,
		Kind:    "state_update",
		Version: snap.Version,
		Room:    snap,
	})
}

func persistCompletedGunnyMatchIfNeeded(ctx context.Context, st *state.AppState, mgr *GunnyRoomManager, rm *gunnyRoom) {
	if rm.Game == nil || rm.Game.Phase != gunny.PhaseGameOver || rm.MatchPersisted {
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

	winnerType := ""
	var winnerID *uuid.UUID
	winnerName := ""
	if len(rm.Game.FinalStandings) > 0 {
		top := rm.Game.FinalStandings[0]
		winnerType = string(top.PlayerType)
		winnerName = top.DisplayName
		if !top.IsBot {
			if uid, uErr := uuid.Parse(top.PlayerID); uErr == nil {
				winnerID = &uid
			}
		}
	}

	players := make([]mgmodel.GunnyMatchPlayerInput, len(rm.Game.FinalStandings))
	for i, s := range rm.Game.FinalStandings {
		var pid *uuid.UUID
		if !s.IsBot {
			if uid, uErr := uuid.Parse(s.PlayerID); uErr == nil {
				pid = &uid
			}
		}
		players[i] = mgmodel.GunnyMatchPlayerInput{
			PlayerType:  string(s.PlayerType),
			PlayerID:    pid,
			DisplayName: s.DisplayName,
			Username:    s.Username,
			AvatarURL:   s.AvatarURL,
			AvatarSeed:  s.AvatarSeed,
			Team:        s.Team,
			WeaponID:    string(s.WeaponID),
			AvatarID:    string(s.AvatarID),
			Placement:   s.Placement,
			DamageDealt: s.DamageDealt,
			Kills:       s.Kills,
			PitKOs:      s.PitKOs,
			BestHit:     s.BestHit,
			BossKilled:  s.BossKilled,
			Score:       s.Score,
			EloDelta:    s.EloDelta,
			IsBot:       s.IsBot,
		}
	}

	rec := mgmodel.GunnyMatchRecordInput{
		MatchID:          matchID,
		RoomCode:         rm.Code,
		Mode:             string(rm.Mode),
		MapID:            string(rm.MapID),
		BossID:           string(rm.BossID),
		BotDifficulty:    string(rm.BotDifficulty),
		WinnerPlayerType: winnerType,
		WinnerPlayerID:   winnerID,
		WinnerName:       winnerName,
		TotalTurns:       rm.Game.TurnNumber,
		DurationSeconds:  formatGunnyDurationSecs(rm.StartedAt, now),
		CreatedAt:        rm.StartedAt,
		FinishedAt:       now,
		Players:          players,
	}

	if st != nil && st.DB != nil {
		if persistErr := mgmodel.RecordCompletedGunnyMatch(ctx, st.DB, rec); persistErr != nil {
			slog.Error("Failed persisting completed Gunny match", "matchId", rec.MatchID, "error", persistErr.Message)
			return
		}
		redisclient.BumpVersion(ctx, st.Redis, redisclient.KeyMinigameGunnyLeaderboardVersion)
		return
	}
	mgr.recordMemGunnyMatch(rec)
}

// --- In-memory fallback helpers (used when st.DB == nil in unit tests) ---

func (m *GunnyRoomManager) updateMemGunnyGuestName(id uuid.UUID, cleanName string) {
	m.memMu.Lock()
	defer m.memMu.Unlock()
	key := "guest:" + id.String()
	if row, exists := m.memLB[key]; exists {
		row.entry.DisplayName = cleanName
	}
}

func (m *GunnyRoomManager) claimMemGunnyGuestToUser(guestID uuid.UUID, reg CallerIdentity) int {
	m.memMu.Lock()
	defer m.memMu.Unlock()

	gKey := "guest:" + guestID.String()
	uKey := "user:" + reg.PlayerID.String()
	merged := 0

	if gRow, exists := m.memLB[gKey]; exists {
		merged = gRow.entry.GamesPlayed
		if uRow, hasU := m.memLB[uKey]; hasU {
			uRow.entry.GamesPlayed += gRow.entry.GamesPlayed
			uRow.entry.Wins += gRow.entry.Wins
			uRow.entry.BossClears += gRow.entry.BossClears
			uRow.entry.TotalDamage += gRow.entry.TotalDamage
			uRow.entry.PitKOs += gRow.entry.PitKOs
			if gRow.entry.BestHit > uRow.entry.BestHit {
				uRow.entry.BestHit = gRow.entry.BestHit
			}
			if gRow.entry.BestScore > uRow.entry.BestScore {
				uRow.entry.BestScore = gRow.entry.BestScore
			}
			if gRow.entry.EloRating > uRow.entry.EloRating {
				uRow.entry.EloRating = gRow.entry.EloRating
			}
			if uRow.entry.GamesPlayed > 0 {
				uRow.entry.WinRate = math.Round((float64(uRow.entry.Wins)/float64(uRow.entry.GamesPlayed))*1000) / 10
			}
		} else {
			moved := gRow.entry
			moved.PlayerType = "user"
			moved.PlayerID = reg.PlayerID.String()
			moved.DisplayName = reg.DisplayName
			moved.Username = optStringPtr(reg.Username)
			moved.AvatarURL = optStringPtr(reg.AvatarURL)
			m.memLB[uKey] = &memGunnyLBRow{entry: moved}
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
	return merged
}

func (m *GunnyRoomManager) recordMemGunnyMatch(rec mgmodel.GunnyMatchRecordInput) {
	m.memMu.Lock()
	defer m.memMu.Unlock()
	finishedISO := formatTimeISO(rec.FinishedAt)
	for _, pl := range rec.Players {
		if pl.IsBot || (pl.PlayerType != "user" && pl.PlayerType != "guest") || pl.PlayerID == nil {
			continue
		}
		key := pl.PlayerType + ":" + pl.PlayerID.String()
		row, ok := m.memLB[key]
		if !ok {
			row = &memGunnyLBRow{
				entry: mgmodel.GunnyLeaderboardEntry{
					PlayerType:  pl.PlayerType,
					PlayerID:    pl.PlayerID.String(),
					DisplayName: pl.DisplayName,
					Username:    optStringPtr(pl.Username),
					AvatarURL:   optStringPtr(pl.AvatarURL),
					AvatarSeed:  optStringPtr(pl.AvatarSeed),
					EloRating:   gunny.DefaultInitialELO,
				},
			}
			m.memLB[key] = row
		}
		row.entry.DisplayName = pl.DisplayName
		row.entry.EloRating += pl.EloDelta
		if row.entry.EloRating < gunny.MinELO {
			row.entry.EloRating = gunny.MinELO
		}
		row.entry.GamesPlayed++
		if pl.Placement == 1 {
			row.entry.Wins++
		}
		if pl.BossKilled {
			row.entry.BossClears++
		}
		row.entry.TotalDamage += int64(pl.DamageDealt)
		row.entry.PitKOs += pl.PitKOs
		if pl.BestHit > row.entry.BestHit {
			row.entry.BestHit = pl.BestHit
		}
		if pl.Score > row.entry.BestScore {
			row.entry.BestScore = pl.Score
		}
		row.entry.WinRate = math.Round((float64(row.entry.Wins)/float64(row.entry.GamesPlayed))*1000) / 10
		row.entry.LastPlayedAt = &finishedISO

		var bossPtr *string
		if rec.BossID != "" {
			b := rec.BossID
			bossPtr = &b
		}
		bd := rec.BotDifficulty
		m.memHistory[key] = append([]mgmodel.GunnyMatchHistoryItem{{
			ID:               rec.MatchID.String(),
			MatchID:          rec.MatchID.String(),
			RoomCode:         rec.RoomCode,
			Mode:             rec.Mode,
			MapID:            rec.MapID,
			BossID:           bossPtr,
			BotDifficulty:    &bd,
			WinnerName:       rec.WinnerName,
			WinnerPlayerType: rec.WinnerPlayerType,
			Won:              pl.Placement == 1,
			TotalTurns:       rec.TotalTurns,
			DurationSeconds:  rec.DurationSeconds,
			Team:             pl.Team,
			WeaponID:         pl.WeaponID,
			AvatarID:         pl.AvatarID,
			Placement:        pl.Placement,
			DamageDealt:      pl.DamageDealt,
			Kills:            pl.Kills,
			PitKOs:           pl.PitKOs,
			BossKilled:       pl.BossKilled,
			Score:            pl.Score,
			EloDelta:         pl.EloDelta,
			FinishedAt:       finishedISO,
		}}, m.memHistory[key]...)
	}
}

func (m *GunnyRoomManager) queryMemGunnyLeaderboard(params mgmodel.GunnyLeaderboardQuery, caller *CallerIdentity) mgmodel.GunnyLeaderboardResponse {
	p := params.Normalize()
	m.memMu.RLock()
	rows := make([]mgmodel.GunnyLeaderboardEntry, 0, len(m.memLB))
	for _, r := range m.memLB {
		e := r.entry
		if p.Filter == "member" && e.PlayerType != "user" {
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
		case "wins":
			if a.Wins != b.Wins {
				return a.Wins > b.Wins
			}
		case "boss_clears":
			if a.BossClears != b.BossClears {
				return a.BossClears > b.BossClears
			}
		case "pit_kos":
			if a.PitKOs != b.PitKOs {
				return a.PitKOs > b.PitKOs
			}
		case "best_score":
			if a.BestScore != b.BestScore {
				return a.BestScore > b.BestScore
			}
		}
		if a.EloRating != b.EloRating {
			return a.EloRating > b.EloRating
		}
		if a.BestScore != b.BestScore {
			return a.BestScore > b.BestScore
		}
		return a.PlayerID < b.PlayerID
	})

	var myEntry *mgmodel.GunnyLeaderboardEntry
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
	return mgmodel.GunnyLeaderboardResponse{
		Entries: rows[start:end],
		MyEntry: myEntry,
		Total:   total,
		Limit:   p.Limit,
		Offset:  p.Offset,
		Filter:  p.Filter,
		Sort:    p.Sort,
	}
}
