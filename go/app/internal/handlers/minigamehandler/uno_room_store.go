package minigamehandler

import (
	"context"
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
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/uno"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

var unoBotNames = []string{
	"Cáo Lửa UNO",
	"Shiba Siêu Tốc",
	"Quỷ Đỏ No Mercy",
	"Gấu Trúc Chiến Thuật",
}

type unoRoom struct {
	mu             sync.RWMutex
	ID             uuid.UUID
	Code           string
	Name           string
	HostActorID    string
	Status         string // "waiting" | "playing" | "finished"
	Mode           uno.Mode
	Rules          uno.RulesConfig
	TableTheme     uno.TableTheme
	MaxPlayers     int
	IsPrivate      bool
	IsSoloAI       bool
	RequestedAI    int
	AIDifficulty   uno.AIDifficulty
	Players        []UnoRoomPlayerSummaryDTO
	Game           *uno.GameState
	LastEmote      *uno.EmoteEvent
	EmoteSeq       int64
	Version        int64
	MatchPersisted bool
	CreatedAt      time.Time
	StartedAt      time.Time
	UpdatedAt      time.Time
	FinishedAt     *time.Time
}

// SnapshotForViewer safely takes a read lock and returns a strictly viewer-projected snapshot.
func (rm *unoRoom) SnapshotForViewer(viewerActorID string) UnoRoomSnapshotDTO {
	rm.mu.RLock()
	defer rm.mu.RUnlock()
	return rm.snapshotLocked(viewerActorID)
}

func (rm *unoRoom) snapshotLocked(viewerActorID string) UnoRoomSnapshotDTO {
	players := make([]UnoRoomPlayerSummaryDTO, len(rm.Players))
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

	var gs *uno.ProjectedGameState
	if rm.Game != nil {
		gs = rm.Game.ProjectForViewer(viewerActorID)
	}

	var lastEmote *uno.EmoteEvent
	if rm.LastEmote != nil {
		cp := *rm.LastEmote
		lastEmote = &cp
	} else if gs != nil && gs.LastEmote != nil {
		cp := *gs.LastEmote
		lastEmote = &cp
	}

	return UnoRoomSnapshotDTO{
		ID:            rm.ID.String(),
		RoomCode:      rm.Code,
		Name:          rm.Name,
		Status:        rm.Status,
		Mode:          rm.Mode,
		Rules:         rm.Rules,
		TableTheme:    rm.TableTheme,
		MaxPlayers:    rm.MaxPlayers,
		IsPrivate:     rm.IsPrivate,
		IsSoloAI:      rm.IsSoloAI,
		RequestedAI:   rm.RequestedAI,
		AIDifficulty:  rm.AIDifficulty,
		HostActorID:   rm.HostActorID,
		MyActorID:     myID,
		Players:       players,
		GameState:     gs,
		LastEmote:     lastEmote,
		TurnStartedAt: rm.UpdatedAt.UnixMilli(),
		Version:       rm.Version,
		CreatedAt:     formatTimeISO(rm.CreatedAt),
		UpdatedAt:     formatTimeISO(rm.UpdatedAt),
	}
}

type memUnoLBRow struct {
	entry mgmodel.UnoLeaderboardEntry
}

// UnoRoomManager coordinates active UNO Studio-HD rooms and provides in-memory fallback
// persistence when st.DB is nil (unit tests).
type UnoRoomManager struct {
	mu     sync.RWMutex
	byID   map[uuid.UUID]*unoRoom
	byCode map[string]*unoRoom

	memMu      sync.RWMutex
	memLB      map[string]*memUnoLBRow // key: playerType + ":" + playerID
	memHistory map[string][]mgmodel.UnoMatchHistoryItem
}

func newUnoRoomManager() *UnoRoomManager {
	return &UnoRoomManager{
		byID:       make(map[uuid.UUID]*unoRoom),
		byCode:     make(map[string]*unoRoom),
		memLB:      make(map[string]*memUnoLBRow),
		memHistory: make(map[string][]mgmodel.UnoMatchHistoryItem),
	}
}

var unoManagersByState sync.Map // map[*state.AppState]*UnoRoomManager

func unoManagerForState(st *state.AppState) *UnoRoomManager {
	if val, ok := unoManagersByState.Load(st); ok {
		return val.(*UnoRoomManager)
	}
	fresh := newUnoRoomManager()
	actual, _ := unoManagersByState.LoadOrStore(st, fresh)
	return actual.(*UnoRoomManager)
}

func (m *UnoRoomManager) allocateUniqueCodeLocked() string {
	for i := 0; i < 32; i++ {
		code := generateRoomCode()
		if _, exists := m.byCode[code]; !exists {
			return code
		}
	}
	return strings.ToUpper(base.UUIDRandomSuffix(base.GenerateUUID(), 6))
}

func (m *UnoRoomManager) getRoom(idOrCode string) *unoRoom {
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

func (m *UnoRoomManager) deleteRoom(rm *unoRoom) {
	if rm == nil {
		return
	}
	m.mu.Lock()
	delete(m.byID, rm.ID)
	delete(m.byCode, rm.Code)
	m.mu.Unlock()
}

func (m *UnoRoomManager) listPublicRooms(caller *CallerIdentity) []UnoRoomSnapshotDTO {
	m.mu.RLock()
	rooms := make([]*unoRoom, 0, len(m.byID))
	for _, rm := range m.byID {
		rooms = append(rooms, rm)
	}
	m.mu.RUnlock()

	callerID := ""
	if caller != nil {
		callerID = caller.PlayerID.String()
	}

	out := make([]UnoRoomSnapshotDTO, 0, len(rooms))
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

func (m *UnoRoomManager) sweepExpired(now time.Time) {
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

func pickUnusedUnoAvatar(players []UnoRoomPlayerSummaryDTO, preferred uno.AvatarID) uno.AvatarID {
	used := make(map[uno.AvatarID]bool, len(players))
	for _, p := range players {
		used[p.AvatarID] = true
	}
	if uno.IsValidAvatarID(preferred) {
		return preferred
	}
	for _, av := range uno.OrderedAvatarIDs {
		if !used[av] {
			return av
		}
	}
	return uno.OrderedAvatarIDs[len(players)%len(uno.OrderedAvatarIDs)]
}

func appendUnoBotsLocked(rm *unoRoom, targetTotal int) {
	botIdx := 0
	for _, p := range rm.Players {
		if p.IsAI {
			botIdx++
		}
	}
	for len(rm.Players) < targetTotal && len(rm.Players) < rm.MaxPlayers {
		av := pickUnusedUnoAvatar(rm.Players, "")
		name := unoBotNames[botIdx%len(unoBotNames)]
		botIdx++
		rm.Players = append(rm.Players, UnoRoomPlayerSummaryDTO{
			ID:           fmt.Sprintf("ubot_%s_%d", rm.Code, botIdx),
			SeatIndex:    len(rm.Players),
			PlayerType:   uno.PlayerTypeBot,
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

func startUnoGameLocked(ctx context.Context, st *state.AppState, rm *unoRoom) *apperr.AppError {
	if len(rm.Players) < uno.MinPlayers {
		return apperr.StatusMessage(http.StatusBadRequest, "Cần ít nhất 2 người chơi để bắt đầu ván UNO")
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
	statsMap := map[mgmodel.PlayerKey]mgmodel.UnoPlayerStats{}
	if st != nil && st.DB != nil && len(eloKeys) > 0 {
		statsMap = mgmodel.LookupUnoPlayerStats(ctx, st.DB, eloKeys)
	}

	cfgs := make([]uno.PlayerConfig, len(rm.Players))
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
		cfgs[i] = uno.PlayerConfig{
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
	game, err := uno.NewGame(uno.NewGameConfig{
		MatchID:    base.GenerateUUID().String(),
		RoomCode:   rm.Code,
		Rules:      rm.Rules,
		TableTheme: rm.TableTheme,
		Seed:       now.UnixNano(),
		Players:    cfgs,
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

// publishUnoRoomUpdate publishes ONLY a lightweight public wake-up trigger with ZERO hand cards
// and ZERO myActorId! Each SSE subscriber builds its own viewer-projected snapshot under RLock.
func publishUnoRoomUpdate(st *state.AppState, roomID uuid.UUID, version int64, kind string) {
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

func persistCompletedUnoMatchIfNeeded(ctx context.Context, st *state.AppState, mgr *UnoRoomManager, rm *unoRoom) {
	if rm.Game == nil || rm.Game.Phase != uno.PhaseMatchOver || rm.MatchPersisted {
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

	rulesRaw, _ := json.Marshal(rm.Rules)
	winnerType := ""
	var winnerID *uuid.UUID
	winnerName := ""
	winningScore := 0
	if len(rm.Game.FinalStandings) > 0 {
		top := rm.Game.FinalStandings[0]
		winnerType = string(top.PlayerType)
		winnerName = top.DisplayName
		winningScore = top.FinalScore
		if !top.IsAI {
			if uid, uErr := uuid.Parse(top.PlayerID); uErr == nil {
				winnerID = &uid
			}
		}
	}

	players := make([]mgmodel.UnoMatchPlayerInput, len(rm.Game.FinalStandings))
	for i, s := range rm.Game.FinalStandings {
		var pid *uuid.UUID
		if !s.IsAI {
			if uid, uErr := uuid.Parse(s.PlayerID); uErr == nil {
				pid = &uid
			}
		}
		players[i] = mgmodel.UnoMatchPlayerInput{
			SeatIndex:       s.SeatIndex,
			PlayerType:      string(s.PlayerType),
			PlayerID:        pid,
			DisplayName:     s.DisplayName,
			Username:        s.Username,
			AvatarURL:       s.AvatarURL,
			AvatarSeed:      s.AvatarSeed,
			AvatarID:        string(s.AvatarID),
			IsAI:            s.IsAI,
			AIDifficulty:    string(s.AIDifficulty),
			FinalRank:       s.FinalRank,
			FinalScore:      s.FinalScore,
			BestRoundScore:  s.BestRoundScore,
			CardsRemaining:  s.CardsRemaining,
			CardsPlayed:     s.CardsPlayed,
			UnoCalls:        s.UnoCalls,
			UnoCatches:      s.UnoCatches,
			MercyEliminated: s.MercyEliminated,
			MercyKOs:        s.MercyKOs,
			EloBefore:       s.EloBefore,
			EloAfter:        s.EloAfter,
			EloDelta:        s.EloDelta,
		}
	}

	rec := mgmodel.UnoMatchRecordInput{
		MatchID:          matchID,
		RoomCode:         rm.Code,
		Mode:             string(rm.Mode),
		RulesJSON:        rulesRaw,
		Status:           "finished",
		RoundsPlayed:     rm.Game.RoundNumber,
		TurnsPlayed:      rm.Game.TurnNumber,
		WinnerPlayerType: winnerType,
		WinnerPlayerID:   winnerID,
		WinnerName:       winnerName,
		WinningScore:     winningScore,
		DurationSec:      formatUnoDurationSecs(rm.StartedAt, now),
		StartedAt:        rm.StartedAt,
		FinishedAt:       now,
		Players:          players,
	}

	if st != nil && st.DB != nil {
		if persistErr := mgmodel.RecordCompletedUnoMatch(ctx, st.DB, rec); persistErr != nil {
			slog.Error("Failed persisting completed UNO match", "matchId", rec.MatchID, "error", persistErr.Message)
			return
		}
		redisclient.BumpVersion(ctx, st.Redis, redisclient.KeyMinigameUnoLeaderboardVersion)
		return
	}
	mgr.recordMemUnoMatch(rec)
}

// --- In-memory fallback helpers (used when st.DB == nil in unit tests) ---

func (m *UnoRoomManager) updateMemUnoGuestName(id uuid.UUID, cleanName string) {
	m.memMu.Lock()
	defer m.memMu.Unlock()
	key := "guest:" + id.String()
	if row, exists := m.memLB[key]; exists {
		row.entry.DisplayName = cleanName
	}
}

func (m *UnoRoomManager) claimMemUnoGuestToUser(guestID uuid.UUID, reg CallerIdentity) int {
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
			uRow.entry.PartyWins += gRow.entry.PartyWins
			uRow.entry.NoMercyWins += gRow.entry.NoMercyWins
			uRow.entry.UnoCatches += gRow.entry.UnoCatches
			uRow.entry.MercyKOs += gRow.entry.MercyKOs
			uRow.entry.TotalPoints += gRow.entry.TotalPoints
			if gRow.entry.BestRoundScore > uRow.entry.BestRoundScore {
				uRow.entry.BestRoundScore = gRow.entry.BestRoundScore
			}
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
			m.memLB[uKey] = &memUnoLBRow{entry: moved}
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

func (m *UnoRoomManager) recordMemUnoMatch(rec mgmodel.UnoMatchRecordInput) {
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
			row = &memUnoLBRow{
				entry: mgmodel.UnoLeaderboardEntry{
					PlayerType:  pl.PlayerType,
					PlayerID:    pl.PlayerID.String(),
					DisplayName: pl.DisplayName,
					Username:    optStringPtr(pl.Username),
					AvatarURL:   optStringPtr(pl.AvatarURL),
					AvatarSeed:  optStringPtr(pl.AvatarSeed),
					EloRating:   uno.DefaultInitialELO,
					PeakElo:     uno.DefaultInitialELO,
				},
			}
			m.memLB[key] = row
		}
		row.entry.DisplayName = pl.DisplayName
		row.entry.EloRating += pl.EloDelta
		if row.entry.EloRating < uno.MinELO {
			row.entry.EloRating = uno.MinELO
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
			case "party":
				row.entry.PartyWins++
			case "no_mercy":
				row.entry.NoMercyWins++
			}
		} else {
			row.entry.Losses++
			row.entry.CurrentStreak = 0
		}
		row.entry.UnoCatches += pl.UnoCatches
		row.entry.MercyKOs += pl.MercyKOs
		if pl.BestRoundScore > row.entry.BestRoundScore {
			row.entry.BestRoundScore = pl.BestRoundScore
		}
		if pl.FinalScore > row.entry.BestRoundScore {
			row.entry.BestRoundScore = pl.FinalScore
		}
		row.entry.TotalPoints += int64(pl.FinalScore)
		row.entry.WinRate = math.Round((float64(row.entry.Wins)/float64(row.entry.MatchesPlayed))*1000) / 10
		row.entry.LastPlayedAt = &finishedISO

		m.memHistory[key] = append([]mgmodel.UnoMatchHistoryItem{{
			ID:               rec.MatchID.String(),
			MatchID:          rec.MatchID.String(),
			RoomCode:         rec.RoomCode,
			Mode:             rec.Mode,
			Status:           rec.Status,
			RoundsPlayed:     rec.RoundsPlayed,
			TurnsPlayed:      rec.TurnsPlayed,
			WinnerName:       rec.WinnerName,
			WinnerPlayerType: rec.WinnerPlayerType,
			Won:              pl.FinalRank == 1,
			WinningScore:     rec.WinningScore,
			DurationSec:      rec.DurationSec,
			SeatIndex:        pl.SeatIndex,
			AvatarID:         pl.AvatarID,
			FinalRank:        pl.FinalRank,
			FinalScore:       pl.FinalScore,
			CardsRemaining:   pl.CardsRemaining,
			CardsPlayed:      pl.CardsPlayed,
			UnoCalls:         pl.UnoCalls,
			UnoCatches:       pl.UnoCatches,
			MercyEliminated:  pl.MercyEliminated,
			EloBefore:        pl.EloBefore,
			EloAfter:         pl.EloAfter,
			EloDelta:         pl.EloDelta,
			FinishedAt:       finishedISO,
		}}, m.memHistory[key]...)
	}
}

func (m *UnoRoomManager) queryMemUnoLeaderboard(params mgmodel.UnoLeaderboardQuery, caller *CallerIdentity) mgmodel.UnoLeaderboardResponse {
	p := params.Normalize()
	searchLower := strings.ToLower(p.Search)

	m.memMu.RLock()
	allEligible := make([]mgmodel.UnoLeaderboardEntry, 0, len(m.memLB))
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
		if p.Mode == "party" && e.PartyWins <= 0 {
			continue
		}
		if p.Mode == "no_mercy" && e.NoMercyWins <= 0 {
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
		case "no_mercy_wins":
			if a.NoMercyWins != b.NoMercyWins {
				return a.NoMercyWins > b.NoMercyWins
			}
		case "uno_catches":
			if a.UnoCatches != b.UnoCatches {
				return a.UnoCatches > b.UnoCatches
			}
		case "best_round_score":
			if a.BestRoundScore != b.BestRoundScore {
				return a.BestRoundScore > b.BestRoundScore
			}
		case "best_streak":
			if a.BestStreak != b.BestStreak {
				return a.BestStreak > b.BestStreak
			}
		}
		if a.EloRating != b.EloRating {
			return a.EloRating > b.EloRating
		}
		if a.BestRoundScore != b.BestRoundScore {
			return a.BestRoundScore > b.BestRoundScore
		}
		return a.PlayerID < b.PlayerID
	})

	var myEntry *mgmodel.UnoLeaderboardEntry
	filtered := make([]mgmodel.UnoLeaderboardEntry, 0, len(allEligible))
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
	return mgmodel.UnoLeaderboardResponse{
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
