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
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/kittens"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

var kittensBotNames = []string{
	"Mèo Nổ Ninja",
	"Mèo Gỡ Bom Pro",
	"Mèo Taco Chiến Thuật",
	"Pháp Sư Mèo Đen",
}

type kittensRoom struct {
	mu             sync.RWMutex
	ID             uuid.UUID
	Code           string
	Name           string
	HostActorID    string
	Status         string // "waiting" | "playing" | "finished"
	Mode           kittens.Mode
	TableTheme     kittens.TableTheme
	MaxPlayers     int
	TurnTimeoutSec int
	NopeWindowMs   int
	IsPrivate      bool
	IsSoloAI       bool
	RequestedAI    int
	AIDifficulty   kittens.AIDifficulty
	Players        []KittensRoomPlayerSummaryDTO
	Game           *kittens.GameState
	LastEmote      *kittens.EmoteEvent
	EmoteSeq       int64
	Version        int64
	MatchPersisted bool
	CreatedAt      time.Time
	StartedAt      time.Time
	UpdatedAt      time.Time
	FinishedAt     *time.Time
}

// SnapshotForViewer safely takes a read lock and returns a strictly viewer-projected snapshot.
func (rm *kittensRoom) SnapshotForViewer(viewerActorID string) KittensRoomSnapshotDTO {
	rm.mu.RLock()
	defer rm.mu.RUnlock()
	return rm.snapshotLocked(viewerActorID)
}

func (rm *kittensRoom) snapshotLocked(viewerActorID string) KittensRoomSnapshotDTO {
	players := make([]KittensRoomPlayerSummaryDTO, len(rm.Players))
	copy(players, rm.Players)

	var myID *string
	if viewerActorID != "" {
		for _, p := range rm.Players {
			if p.ID == viewerActorID {
				cp := viewerActorID
				myID = &cp
				break
			}
		}
	}

	var gs *kittens.ProjectedGameState
	if rm.Game != nil {
		gs = rm.Game.ProjectForViewer(viewerActorID)
	}

	var lastEmote *kittens.EmoteEvent
	if rm.LastEmote != nil {
		cp := *rm.LastEmote
		lastEmote = &cp
	} else if gs != nil && gs.LastEmote != nil {
		cp := *gs.LastEmote
		lastEmote = &cp
	}

	return KittensRoomSnapshotDTO{
		ID:             rm.ID.String(),
		RoomCode:       rm.Code,
		Name:           rm.Name,
		Status:         rm.Status,
		Mode:           rm.Mode,
		TableTheme:     rm.TableTheme,
		MaxPlayers:     rm.MaxPlayers,
		TurnTimeoutSec: rm.TurnTimeoutSec,
		NopeWindowMs:   rm.NopeWindowMs,
		IsPrivate:      rm.IsPrivate,
		IsSoloAI:       rm.IsSoloAI,
		RequestedAI:    rm.RequestedAI,
		AIDifficulty:   rm.AIDifficulty,
		HostActorID:    rm.HostActorID,
		MyActorID:      myID,
		Players:        players,
		GameState:      gs,
		LastEmote:      lastEmote,
		TurnStartedAt:  rm.UpdatedAt.UnixMilli(),
		Version:        rm.Version,
		CreatedAt:      formatTimeISO(rm.CreatedAt),
		UpdatedAt:      formatTimeISO(rm.UpdatedAt),
	}
}

type memKittensLBRow struct {
	entry mgmodel.KittensLeaderboardEntry
}

// KittensRoomManager coordinates active Exploding Kittens rooms and provides in-memory
// fallback persistence when st.DB is nil (unit tests).
type KittensRoomManager struct {
	mu     sync.RWMutex
	byID   map[uuid.UUID]*kittensRoom
	byCode map[string]*kittensRoom

	memMu      sync.RWMutex
	memLB      map[string]*memKittensLBRow // key: playerType + ":" + playerID
	memHistory map[string][]mgmodel.KittensMatchHistoryItem
}

func newKittensRoomManager() *KittensRoomManager {
	return &KittensRoomManager{
		byID:       make(map[uuid.UUID]*kittensRoom),
		byCode:     make(map[string]*kittensRoom),
		memLB:      make(map[string]*memKittensLBRow),
		memHistory: make(map[string][]mgmodel.KittensMatchHistoryItem),
	}
}

var kittensManagersByState sync.Map // map[*state.AppState]*KittensRoomManager

func kittensManagerForState(st *state.AppState) *KittensRoomManager {
	if val, ok := kittensManagersByState.Load(st); ok {
		return val.(*KittensRoomManager)
	}
	fresh := newKittensRoomManager()
	actual, _ := kittensManagersByState.LoadOrStore(st, fresh)
	return actual.(*KittensRoomManager)
}

func (m *KittensRoomManager) allocateUniqueCodeLocked() string {
	for i := 0; i < 32; i++ {
		code := generateRoomCode()
		if _, exists := m.byCode[code]; !exists {
			return code
		}
	}
	return strings.ToUpper(base.UUIDRandomSuffix(base.GenerateUUID(), 6))
}

func (m *KittensRoomManager) getRoom(idOrCode string) *kittensRoom {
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

func (m *KittensRoomManager) deleteRoom(rm *kittensRoom) {
	if rm == nil {
		return
	}
	m.mu.Lock()
	delete(m.byID, rm.ID)
	delete(m.byCode, rm.Code)
	m.mu.Unlock()
}

func (m *KittensRoomManager) listPublicRooms(caller *CallerIdentity) []KittensRoomSnapshotDTO {
	m.mu.RLock()
	rooms := make([]*kittensRoom, 0, len(m.byID))
	for _, rm := range m.byID {
		rooms = append(rooms, rm)
	}
	m.mu.RUnlock()

	callerID := ""
	if caller != nil {
		callerID = caller.PlayerID.String()
	}

	out := make([]KittensRoomSnapshotDTO, 0, len(rooms))
	for _, rm := range rooms {
		rm.mu.RLock()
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
		rm.mu.RUnlock()
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out
}

func (m *KittensRoomManager) sweepExpired(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, rm := range m.byID {
		rm.mu.RLock()
		age := now.Sub(rm.UpdatedAt)
		expired := (rm.Status == "waiting" && age > roomWaitingTTL) ||
			(rm.Status == "playing" && age > roomPlayingTTL) ||
			(rm.Status == "finished" && age > roomFinishedTTL)
		rm.mu.RUnlock()
		if expired {
			delete(m.byID, id)
			delete(m.byCode, rm.Code)
		}
	}
}

func pickUnusedKittensAvatar(players []KittensRoomPlayerSummaryDTO, preferred kittens.AvatarID) kittens.AvatarID {
	used := make(map[kittens.AvatarID]bool, len(players))
	for _, p := range players {
		used[p.AvatarID] = true
	}
	if kittens.IsValidAvatarID(preferred) {
		return preferred
	}
	for _, av := range kittens.OrderedAvatarIDs {
		if !used[av] {
			return av
		}
	}
	return kittens.OrderedAvatarIDs[len(players)%len(kittens.OrderedAvatarIDs)]
}

func appendKittensBotsLocked(rm *kittensRoom, targetTotal int) {
	botIdx := 0
	for _, p := range rm.Players {
		if p.IsAI {
			botIdx++
		}
	}
	for len(rm.Players) < targetTotal && len(rm.Players) < rm.MaxPlayers {
		av := pickUnusedKittensAvatar(rm.Players, "")
		name := kittensBotNames[botIdx%len(kittensBotNames)]
		botIdx++
		rm.Players = append(rm.Players, KittensRoomPlayerSummaryDTO{
			ID:           fmt.Sprintf("kbot_%s_%d", rm.Code, botIdx),
			SeatIndex:    len(rm.Players),
			PlayerType:   kittens.PlayerTypeBot,
			PlayerID:     nil,
			DisplayName:  name,
			AvatarID:     av,
			IsHost:       false,
			IsAI:         true,
			AIDifficulty: rm.AIDifficulty,
			Ready:        true,
			Connected:    true,
		})
	}
}

func startKittensGameLocked(ctx context.Context, st *state.AppState, rm *kittensRoom) *apperr.AppError {
	if len(rm.Players) < kittens.MinPlayers {
		return apperr.StatusMessage(http.StatusBadRequest, "Cần ít nhất 2 người chơi để bắt đầu ván Mèo Nổ")
	}

	var eloKeys []mgmodel.PlayerKey
	for _, pl := range rm.Players {
		if !pl.IsAI {
			if uid, err := uuid.Parse(pl.ID); err == nil {
				eloKeys = append(eloKeys, mgmodel.PlayerKey{
					PlayerType: string(pl.PlayerType),
					PlayerID:   uid,
				})
			}
		}
	}
	statsMap := map[mgmodel.PlayerKey]mgmodel.KittensPlayerStats{}
	if st != nil && st.DB != nil && len(eloKeys) > 0 {
		statsMap = mgmodel.LookupKittensPlayerStats(ctx, st.DB, eloKeys)
	}

	cfgs := make([]kittens.PlayerConfig, len(rm.Players))
	for i := range rm.Players {
		rm.Players[i].SeatIndex = i
		pl := rm.Players[i]
		curELO := 0
		played := 0
		if !pl.IsAI {
			if uid, err := uuid.Parse(pl.ID); err == nil {
				if ps, ok := statsMap[mgmodel.PlayerKey{PlayerType: string(pl.PlayerType), PlayerID: uid}]; ok {
					curELO = ps.EloRating
					played = ps.MatchesPlayed
				}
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
		cfgs[i] = kittens.PlayerConfig{
			ID:            pl.ID,
			PlayerType:    pl.PlayerType,
			DisplayName:   pl.DisplayName,
			Username:      uname,
			AvatarURL:     avURL,
			AvatarSeed:    avSeed,
			AvatarID:      pl.AvatarID,
			IsAI:          pl.IsAI,
			AIDifficulty:  pl.AIDifficulty,
			CurrentELO:    curELO,
			MatchesPlayed: played,
		}
	}

	now := time.Now().UTC()
	game, err := kittens.NewGame(kittens.NewGameConfig{
		MatchID:        base.GenerateUUID().String(),
		RoomCode:       rm.Code,
		Mode:           rm.Mode,
		TableTheme:     rm.TableTheme,
		TurnTimeoutSec: rm.TurnTimeoutSec,
		NopeWindowMs:   rm.NopeWindowMs,
		Seed:           now.UnixNano(),
		Players:        cfgs,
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

// publishKittensRoomUpdate publishes ONLY a lightweight public wake-up trigger with ZERO hand cards,
// ZERO drawPile, ZERO privatePeekCards, and ZERO myActorId! Each SSE subscriber projects its own
// viewer-scoped snapshot under RLock.
func publishKittensRoomUpdate(st *state.AppState, roomID uuid.UUID, version int64, kind string) {
	if st == nil || st.Realtime == nil {
		return
	}
	if kind == "" {
		kind = "state_changed"
	}
	st.Realtime.PublishMinigameRoom(realtime.MinigameRoomEvent{
		RoomID:  roomID,
		Kind:    kind,
		Version: version,
		Room:    nil,
	})
}

func persistCompletedKittensMatchIfNeeded(ctx context.Context, st *state.AppState, mgr *KittensRoomManager, rm *kittensRoom) {
	if rm.Game == nil || rm.Game.Phase != kittens.PhaseMatchOver || rm.MatchPersisted {
		return
	}
	now := time.Now().UTC()
	rm.Status = "finished"
	rm.FinishedAt = &now
	rm.UpdatedAt = now
	rm.MatchPersisted = true

	matchID, err := uuid.Parse(rm.Game.MatchID)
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
		if !top.IsAI {
			if uid, uErr := uuid.Parse(top.PlayerID); uErr == nil {
				winnerID = &uid
			}
		}
	}

	players := make([]mgmodel.KittensMatchPlayerInput, len(rm.Game.FinalStandings))
	for i, s := range rm.Game.FinalStandings {
		var pid *uuid.UUID
		if !s.IsAI {
			if uid, uErr := uuid.Parse(s.PlayerID); uErr == nil {
				pid = &uid
			}
		}
		players[i] = mgmodel.KittensMatchPlayerInput{
			SeatIndex:    s.SeatIndex,
			PlayerType:   string(s.PlayerType),
			PlayerID:     pid,
			DisplayName:  s.DisplayName,
			Username:     s.Username,
			AvatarURL:    s.AvatarURL,
			AvatarSeed:   s.AvatarSeed,
			AvatarID:     string(s.AvatarID),
			IsAI:         s.IsAI,
			AIDifficulty: string(s.AIDifficulty),
			FinalRank:    s.FinalRank,
			Survived:     s.Survived,
			DefusesUsed:  s.DefusesUsed,
			NopesPlayed:  s.NopesPlayed,
			CombosPlayed: s.CombosPlayed,
			CardsDrawn:   s.CardsDrawn,
			EliminatedBy: s.EliminatedBy,
			EloBefore:    s.EloBefore,
			EloAfter:     s.EloAfter,
			EloDelta:     s.EloDelta,
		}
	}

	rec := mgmodel.KittensMatchRecordInput{
		MatchID:          matchID,
		RoomCode:         rm.Code,
		Mode:             string(rm.Mode),
		Status:           "finished",
		TurnsPlayed:      rm.Game.TurnNumber,
		NopesPlayed:      rm.Game.NopesPlayed,
		DefusesUsed:      rm.Game.DefusesUsed,
		WinnerPlayerType: winnerType,
		WinnerPlayerID:   winnerID,
		WinnerName:       winnerName,
		DurationSec:      formatKittensDurationSecs(rm.StartedAt, now),
		StartedAt:        rm.StartedAt,
		FinishedAt:       now,
		Players:          players,
	}

	if st != nil && st.DB != nil {
		if persistErr := mgmodel.RecordCompletedKittensMatch(ctx, st.DB, rec); persistErr != nil {
			slog.Error("Failed persisting completed Kittens match", "matchId", rec.MatchID, "error", persistErr.Message)
			return
		}
		redisclient.BumpVersion(ctx, st.Redis, redisclient.KeyMinigameKittensLeaderboardVersion)
		return
	}
	mgr.recordMemKittensMatch(rec)
}

// --- In-memory fallback helpers (used when st.DB == nil in unit tests) ---

func (m *KittensRoomManager) updateMemKittensGuestName(id uuid.UUID, cleanName string) {
	m.memMu.Lock()
	defer m.memMu.Unlock()
	key := "guest:" + id.String()
	if row, exists := m.memLB[key]; exists {
		row.entry.DisplayName = cleanName
	}
}

func (m *KittensRoomManager) claimMemKittensGuestToUser(guestID uuid.UUID, reg CallerIdentity) int {
	m.memMu.Lock()
	defer m.memMu.Unlock()

	gKey := "guest:" + guestID.String()
	uKey := "user:" + reg.PlayerID.String()
	merged := 0

	if gRow, exists := m.memLB[gKey]; exists {
		merged = gRow.entry.MatchesPlayed
		if uRow, hasU := m.memLB[uKey]; hasU {
			uRow.entry.MatchesPlayed += gRow.entry.MatchesPlayed
			uRow.entry.Wins += gRow.entry.Wins
			uRow.entry.Losses += gRow.entry.Losses
			uRow.entry.ClassicWins += gRow.entry.ClassicWins
			uRow.entry.ImplodingWins += gRow.entry.ImplodingWins
			uRow.entry.ChaosWins += gRow.entry.ChaosWins
			uRow.entry.DefusesUsed += gRow.entry.DefusesUsed
			uRow.entry.NopesPlayed += gRow.entry.NopesPlayed
			uRow.entry.CombosPlayed += gRow.entry.CombosPlayed
			if gRow.entry.BestStreak > uRow.entry.BestStreak {
				uRow.entry.BestStreak = gRow.entry.BestStreak
			}
			if gRow.entry.EloRating > uRow.entry.EloRating {
				uRow.entry.EloRating = gRow.entry.EloRating
			}
			if gRow.entry.PeakElo > uRow.entry.PeakElo {
				uRow.entry.PeakElo = gRow.entry.PeakElo
			}
			if uRow.entry.MatchesPlayed > 0 {
				uRow.entry.WinRate = math.Round((float64(uRow.entry.Wins)/float64(uRow.entry.MatchesPlayed))*1000) / 10
			}
		} else {
			moved := gRow.entry
			moved.PlayerType = "user"
			moved.PlayerID = reg.PlayerID.String()
			moved.DisplayName = reg.DisplayName
			moved.Username = optStringPtr(reg.Username)
			moved.AvatarURL = optStringPtr(reg.AvatarURL)
			m.memLB[uKey] = &memKittensLBRow{entry: moved}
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

func (m *KittensRoomManager) recordMemKittensMatch(rec mgmodel.KittensMatchRecordInput) {
	m.memMu.Lock()
	defer m.memMu.Unlock()
	finishedISO := formatTimeISO(rec.FinishedAt)
	for _, pl := range rec.Players {
		if pl.IsAI || (pl.PlayerType != "user" && pl.PlayerType != "guest") || pl.PlayerID == nil {
			continue
		}
		key := pl.PlayerType + ":" + pl.PlayerID.String()
		row, ok := m.memLB[key]
		if !ok {
			row = &memKittensLBRow{
				entry: mgmodel.KittensLeaderboardEntry{
					PlayerType:  pl.PlayerType,
					PlayerID:    pl.PlayerID.String(),
					DisplayName: pl.DisplayName,
					Username:    optStringPtr(pl.Username),
					AvatarURL:   optStringPtr(pl.AvatarURL),
					AvatarSeed:  optStringPtr(pl.AvatarSeed),
					EloRating:   kittens.DefaultInitialELO,
					PeakElo:     kittens.DefaultInitialELO,
				},
			}
			m.memLB[key] = row
		}
		row.entry.DisplayName = pl.DisplayName
		row.entry.EloRating += pl.EloDelta
		if row.entry.EloRating < kittens.MinELO {
			row.entry.EloRating = kittens.MinELO
		}
		if row.entry.EloRating > row.entry.PeakElo {
			row.entry.PeakElo = row.entry.EloRating
		}
		row.entry.MatchesPlayed++
		if pl.FinalRank == 1 {
			row.entry.Wins++
			row.entry.CurrentStreak++
			if row.entry.CurrentStreak > row.entry.BestStreak {
				row.entry.BestStreak = row.entry.CurrentStreak
			}
			switch rec.Mode {
			case "classic":
				row.entry.ClassicWins++
			case "imploding":
				row.entry.ImplodingWins++
			case "chaos":
				row.entry.ChaosWins++
			}
		} else {
			row.entry.Losses++
			row.entry.CurrentStreak = 0
		}
		row.entry.DefusesUsed += pl.DefusesUsed
		row.entry.NopesPlayed += pl.NopesPlayed
		row.entry.CombosPlayed += pl.CombosPlayed
		row.entry.WinRate = math.Round((float64(row.entry.Wins)/float64(row.entry.MatchesPlayed))*1000) / 10
		row.entry.LastPlayedAt = &finishedISO

		m.memHistory[key] = append([]mgmodel.KittensMatchHistoryItem{{
			ID:               rec.MatchID.String(),
			MatchID:          rec.MatchID.String(),
			RoomCode:         rec.RoomCode,
			Mode:             rec.Mode,
			Status:           rec.Status,
			TurnsPlayed:      rec.TurnsPlayed,
			MatchNopes:       rec.NopesPlayed,
			MatchDefuses:     rec.DefusesUsed,
			WinnerName:       rec.WinnerName,
			WinnerPlayerType: rec.WinnerPlayerType,
			Won:              pl.FinalRank == 1,
			Survived:         pl.Survived,
			DurationSec:      rec.DurationSec,
			SeatIndex:        pl.SeatIndex,
			AvatarID:         pl.AvatarID,
			FinalRank:        pl.FinalRank,
			DefusesUsed:      pl.DefusesUsed,
			NopesPlayed:      pl.NopesPlayed,
			CombosPlayed:     pl.CombosPlayed,
			CardsDrawn:       pl.CardsDrawn,
			EliminatedBy:     pl.EliminatedBy,
			EloBefore:        pl.EloBefore,
			EloAfter:         pl.EloAfter,
			EloDelta:         pl.EloDelta,
			FinishedAt:       finishedISO,
		}}, m.memHistory[key]...)
	}
}

func (m *KittensRoomManager) queryMemKittensLeaderboard(params mgmodel.KittensLeaderboardQuery, caller *CallerIdentity) mgmodel.KittensLeaderboardResponse {
	p := params.Normalize()
	searchLower := strings.ToLower(p.Search)

	m.memMu.RLock()
	allEligible := make([]mgmodel.KittensLeaderboardEntry, 0, len(m.memLB))
	for _, r := range m.memLB {
		e := r.entry
		if p.Filter == "member" && e.PlayerType != "user" {
			continue
		}
		if p.Filter == "guest" && e.PlayerType != "guest" {
			continue
		}
		if p.Mode == "classic" && e.ClassicWins <= 0 {
			continue
		}
		if p.Mode == "imploding" && e.ImplodingWins <= 0 {
			continue
		}
		if p.Mode == "chaos" && e.ChaosWins <= 0 {
			continue
		}
		allEligible = append(allEligible, e)
	}
	m.memMu.RUnlock()

	sort.Slice(allEligible, func(i, j int) bool {
		a, b := allEligible[i], allEligible[j]
		switch p.Sort {
		case "wins":
			if a.Wins != b.Wins {
				return a.Wins > b.Wins
			}
		case "chaos_wins":
			if a.ChaosWins != b.ChaosWins {
				return a.ChaosWins > b.ChaosWins
			}
		case "defuses_used":
			if a.DefusesUsed != b.DefusesUsed {
				return a.DefusesUsed > b.DefusesUsed
			}
		case "nopes_played":
			if a.NopesPlayed != b.NopesPlayed {
				return a.NopesPlayed > b.NopesPlayed
			}
		case "best_streak":
			if a.BestStreak != b.BestStreak {
				return a.BestStreak > b.BestStreak
			}
		}
		if a.EloRating != b.EloRating {
			return a.EloRating > b.EloRating
		}
		if a.Wins != b.Wins {
			return a.Wins > b.Wins
		}
		return a.PlayerID < b.PlayerID
	})

	var myEntry *mgmodel.KittensLeaderboardEntry
	filtered := make([]mgmodel.KittensLeaderboardEntry, 0, len(allEligible))
	for idx := range allEligible {
		allEligible[idx].Rank = idx + 1
		if caller != nil && allEligible[idx].PlayerType == caller.PlayerType && allEligible[idx].PlayerID == caller.PlayerID.String() {
			cp := allEligible[idx]
			myEntry = &cp
		}
		if searchLower != "" {
			nameMatch := strings.Contains(strings.ToLower(allEligible[idx].DisplayName), searchLower)
			userMatch := allEligible[idx].Username != nil && strings.Contains(strings.ToLower(*allEligible[idx].Username), searchLower)
			if !nameMatch && !userMatch {
				continue
			}
		}
		filtered = append(filtered, allEligible[idx])
	}

	total := len(filtered)
	start := p.Offset
	if start > total {
		start = total
	}
	end := start + p.Limit
	if end > total {
		end = total
	}
	return mgmodel.KittensLeaderboardResponse{
		Entries: filtered[start:end],
		MyEntry: myEntry,
		Total:   total,
		Limit:   p.Limit,
		Offset:  p.Offset,
		Filter:  p.Filter,
		Mode:    p.Mode,
		Sort:    p.Sort,
		Search:  p.Search,
	}
}
