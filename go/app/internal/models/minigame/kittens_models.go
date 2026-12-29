package minigame

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	DefaultKittensLeaderboardSize = 20
	MaxKittensLeaderboardSize     = 100
)

// KittensLeaderboardEntry is one ranked row returned by GET /api/minigames/kittens/leaderboard.
type KittensLeaderboardEntry struct {
	Rank          int     `json:"rank"`
	PlayerType    string  `json:"playerType"` // "user" | "guest"
	PlayerID      string  `json:"playerId"`
	DisplayName   string  `json:"displayName"`
	Username      *string `json:"username"`
	AvatarURL     *string `json:"avatarUrl"`
	AvatarSeed    *string `json:"avatarSeed"`
	EloRating     int     `json:"eloRating"`
	PeakElo       int     `json:"peakElo"`
	MatchesPlayed int     `json:"matchesPlayed"`
	Wins          int     `json:"wins"`
	Losses        int     `json:"losses"`
	WinRate       float64 `json:"winRate"`
	ClassicWins   int     `json:"classicWins"`
	ImplodingWins int     `json:"implodingWins"`
	ChaosWins     int     `json:"chaosWins"`
	DefusesUsed   int     `json:"defusesUsed"`
	NopesPlayed   int     `json:"nopesPlayed"`
	CombosPlayed  int     `json:"combosPlayed"`
	CurrentStreak int     `json:"currentStreak"`
	BestStreak    int     `json:"bestStreak"`
	LastPlayedAt  *string `json:"lastPlayedAt"`
}

// KittensLeaderboardQuery encapsulates validated filter, mode, sort, search, and pagination params.
type KittensLeaderboardQuery struct {
	Filter string // "all" | "member" | "guest"
	Mode   string // "all" | "classic" | "imploding" | "chaos"
	Sort   string // "elo" | "wins" | "chaos_wins" | "defuses_used" | "nopes_played" | "best_streak"
	Search string
	Limit  int
	Offset int
}

// Normalize clamps and validates KittensLeaderboardQuery fields to safe allow-listed values.
func (q KittensLeaderboardQuery) Normalize() KittensLeaderboardQuery {
	switch strings.ToLower(strings.TrimSpace(q.Filter)) {
	case "member", "members", "registered", "user", "users":
		q.Filter = "member"
	case "guest", "guests":
		q.Filter = "guest"
	default:
		q.Filter = "all"
	}
	switch strings.ToLower(strings.TrimSpace(q.Mode)) {
	case "classic":
		q.Mode = "classic"
	case "imploding":
		q.Mode = "imploding"
	case "chaos":
		q.Mode = "chaos"
	default:
		q.Mode = "all"
	}
	switch strings.ToLower(strings.TrimSpace(q.Sort)) {
	case "wins":
		q.Sort = "wins"
	case "chaos_wins", "chaos":
		q.Sort = "chaos_wins"
	case "defuses_used", "defuses":
		q.Sort = "defuses_used"
	case "nopes_played", "nopes":
		q.Sort = "nopes_played"
	case "best_streak", "streak":
		q.Sort = "best_streak"
	default:
		q.Sort = "elo"
	}
	q.Search = strings.TrimSpace(q.Search)
	if len([]rune(q.Search)) > 48 {
		q.Search = string([]rune(q.Search)[:48])
	}
	if q.Limit <= 0 {
		q.Limit = DefaultKittensLeaderboardSize
	}
	if q.Limit > MaxKittensLeaderboardSize {
		q.Limit = MaxKittensLeaderboardSize
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	return q
}

// CacheSignature returns a deterministic key string for Valkey caching.
func (q KittensLeaderboardQuery) CacheSignature() string {
	return fmt.Sprintf("%s|%s|%s|%s|%d|%d", q.Filter, q.Mode, q.Sort, strings.ToLower(q.Search), q.Limit, q.Offset)
}

// KittensLeaderboardPage is the cacheable shared page of Exploding Kittens leaderboard entries.
type KittensLeaderboardPage struct {
	Entries []KittensLeaderboardEntry `json:"entries"`
	Total   int                       `json:"total"`
	Limit   int                       `json:"limit"`
	Offset  int                       `json:"offset"`
	Filter  string                    `json:"filter"`
	Mode    string                    `json:"mode"`
	Sort    string                    `json:"sort"`
	Search  string                    `json:"search,omitempty"`
}

// KittensLeaderboardResponse is the full JSON envelope returned to clients.
type KittensLeaderboardResponse struct {
	Entries []KittensLeaderboardEntry `json:"entries"`
	MyEntry *KittensLeaderboardEntry  `json:"myEntry,omitempty"`
	Total   int                       `json:"total"`
	Limit   int                       `json:"limit"`
	Offset  int                       `json:"offset"`
	Filter  string                    `json:"filter"`
	Mode    string                    `json:"mode"`
	Sort    string                    `json:"sort"`
	Search  string                    `json:"search,omitempty"`
}

// KittensMatchHistoryItem represents one finished Exploding Kittens match from a viewer's perspective.
type KittensMatchHistoryItem struct {
	ID               string `json:"id"`
	MatchID          string `json:"matchId"`
	RoomCode         string `json:"roomCode"`
	Mode             string `json:"mode"`
	Status           string `json:"status"`
	TurnsPlayed      int    `json:"turnsPlayed"`
	MatchNopes       int    `json:"matchNopes"`
	MatchDefuses     int    `json:"matchDefuses"`
	WinnerName       string `json:"winnerName"`
	WinnerPlayerType string `json:"winnerPlayerType"`
	Won              bool   `json:"won"`
	Survived         bool   `json:"survived"`
	DurationSec      int    `json:"durationSec"`
	SeatIndex        int    `json:"seatIndex"`
	AvatarID         string `json:"avatarId"`
	FinalRank        int    `json:"finalRank"`
	DefusesUsed      int    `json:"defusesUsed"`
	NopesPlayed      int    `json:"nopesPlayed"`
	CombosPlayed     int    `json:"combosPlayed"`
	CardsDrawn       int    `json:"cardsDrawn"`
	EliminatedBy     string `json:"eliminatedBy"`
	EloBefore        int    `json:"eloBefore"`
	EloAfter         int    `json:"eloAfter"`
	EloDelta         int    `json:"eloDelta"`
	FinishedAt       string `json:"finishedAt"`
}

// KittensPlayerStats stores pre-match ELO and games played for accurate K-factor computation.
type KittensPlayerStats struct {
	EloRating     int
	MatchesPlayed int
}

// KittensMatchPlayerInput carries one player's authoritative Exploding Kittens finish stats.
type KittensMatchPlayerInput struct {
	SeatIndex    int
	PlayerType   string
	PlayerID     *uuid.UUID
	DisplayName  string
	Username     string
	AvatarURL    string
	AvatarSeed   string
	AvatarID     string
	IsAI         bool
	AIDifficulty string
	FinalRank    int
	Survived     bool
	DefusesUsed  int
	NopesPlayed  int
	CombosPlayed int
	CardsDrawn   int
	EliminatedBy string
	EloBefore    int
	EloAfter     int
	EloDelta     int
}

// KittensMatchRecordInput carries one completed Exploding Kittens match for atomic persistence.
type KittensMatchRecordInput struct {
	MatchID          uuid.UUID
	RoomCode         string
	Mode             string
	Status           string
	TurnsPlayed      int
	NopesPlayed      int
	DefusesUsed      int
	WinnerPlayerType string
	WinnerPlayerID   *uuid.UUID
	WinnerName       string
	DurationSec      int
	StartedAt        time.Time
	FinishedAt       time.Time
	Players          []KittensMatchPlayerInput
}
