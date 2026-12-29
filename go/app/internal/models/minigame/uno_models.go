package minigame

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	DefaultUnoLeaderboardSize = 20
	MaxUnoLeaderboardSize     = 100
)

// UnoLeaderboardEntry is one ranked row returned by GET /api/minigames/uno/leaderboard.
type UnoLeaderboardEntry struct {
	Rank           int     `json:"rank"`
	PlayerType     string  `json:"playerType"` // "user" | "guest"
	PlayerID       string  `json:"playerId"`
	DisplayName    string  `json:"displayName"`
	Username       *string `json:"username"`
	AvatarURL      *string `json:"avatarUrl"`
	AvatarSeed     *string `json:"avatarSeed"`
	EloRating      int     `json:"eloRating"`
	PeakElo        int     `json:"peakElo"`
	MatchesPlayed  int     `json:"matchesPlayed"`
	Wins           int     `json:"wins"`
	Losses         int     `json:"losses"`
	WinRate        float64 `json:"winRate"`
	ClassicWins    int     `json:"classicWins"`
	PartyWins      int     `json:"partyWins"`
	NoMercyWins    int     `json:"noMercyWins"`
	UnoCatches     int     `json:"unoCatches"`
	MercyKOs       int     `json:"mercyKos"`
	BestRoundScore int     `json:"bestRoundScore"`
	TotalPoints    int64   `json:"totalPoints"`
	CurrentStreak  int     `json:"currentStreak"`
	BestStreak     int     `json:"bestStreak"`
	LastPlayedAt   *string `json:"lastPlayedAt"`
}

// UnoLeaderboardQuery encapsulates validated filter, mode, sort, search, and pagination parameters.
type UnoLeaderboardQuery struct {
	Filter string // "all" | "member" | "guest"
	Mode   string // "all" | "classic" | "party" | "no_mercy"
	Sort   string // "elo" | "wins" | "no_mercy_wins" | "uno_catches" | "best_round_score" | "best_streak"
	Search string
	Limit  int
	Offset int
}

// Normalize clamps and validates UnoLeaderboardQuery fields to safe allow-listed values.
func (q UnoLeaderboardQuery) Normalize() UnoLeaderboardQuery {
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
	case "party":
		q.Mode = "party"
	case "no_mercy", "nomercy":
		q.Mode = "no_mercy"
	default:
		q.Mode = "all"
	}
	switch strings.ToLower(strings.TrimSpace(q.Sort)) {
	case "wins":
		q.Sort = "wins"
	case "no_mercy_wins", "nomercy_wins":
		q.Sort = "no_mercy_wins"
	case "uno_catches", "catches":
		q.Sort = "uno_catches"
	case "best_round_score", "best_score", "score":
		q.Sort = "best_round_score"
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
		q.Limit = DefaultUnoLeaderboardSize
	}
	if q.Limit > MaxUnoLeaderboardSize {
		q.Limit = MaxUnoLeaderboardSize
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	return q
}

// CacheSignature returns a deterministic key string for Valkey caching.
func (q UnoLeaderboardQuery) CacheSignature() string {
	return fmt.Sprintf("%s|%s|%s|%s|%d|%d", q.Filter, q.Mode, q.Sort, strings.ToLower(q.Search), q.Limit, q.Offset)
}

// UnoLeaderboardPage is the cacheable shared page of UNO leaderboard entries.
type UnoLeaderboardPage struct {
	Entries []UnoLeaderboardEntry `json:"entries"`
	Total   int                   `json:"total"`
	Limit   int                   `json:"limit"`
	Offset  int                   `json:"offset"`
	Filter  string                `json:"filter"`
	Mode    string                `json:"mode"`
	Sort    string                `json:"sort"`
	Search  string                `json:"search,omitempty"`
}

// UnoLeaderboardResponse is the full JSON envelope returned to clients.
type UnoLeaderboardResponse struct {
	Entries []UnoLeaderboardEntry `json:"entries"`
	MyEntry *UnoLeaderboardEntry  `json:"myEntry,omitempty"`
	Total   int                   `json:"total"`
	Limit   int                   `json:"limit"`
	Offset  int                   `json:"offset"`
	Filter  string                `json:"filter"`
	Mode    string                `json:"mode"`
	Sort    string                `json:"sort"`
	Search  string                `json:"search,omitempty"`
}

// UnoMatchHistoryItem represents one finished UNO match from a viewer's perspective.
type UnoMatchHistoryItem struct {
	ID               string `json:"id"`
	MatchID          string `json:"matchId"`
	RoomCode         string `json:"roomCode"`
	Mode             string `json:"mode"`
	Status           string `json:"status"`
	RoundsPlayed     int    `json:"roundsPlayed"`
	TurnsPlayed      int    `json:"turnsPlayed"`
	WinnerName       string `json:"winnerName"`
	WinnerPlayerType string `json:"winnerPlayerType"`
	Won              bool   `json:"won"`
	WinningScore     int    `json:"winningScore"`
	DurationSec      int    `json:"durationSec"`
	SeatIndex        int    `json:"seatIndex"`
	AvatarID         string `json:"avatarId"`
	FinalRank        int    `json:"finalRank"`
	FinalScore       int    `json:"finalScore"`
	CardsRemaining   int    `json:"cardsRemaining"`
	CardsPlayed      int    `json:"cardsPlayed"`
	UnoCalls         int    `json:"unoCalls"`
	UnoCatches       int    `json:"unoCatches"`
	MercyEliminated  bool   `json:"mercyEliminated"`
	EloBefore        int    `json:"eloBefore"`
	EloAfter         int    `json:"eloAfter"`
	EloDelta         int    `json:"eloDelta"`
	FinishedAt       string `json:"finishedAt"`
}

// UnoPlayerStats stores pre-match ELO and games played for accurate K-factor computation.
type UnoPlayerStats struct {
	EloRating     int
	MatchesPlayed int
}

// UnoMatchPlayerInput carries one player's authoritative UNO finish stats for DB persistence.
type UnoMatchPlayerInput struct {
	SeatIndex       int
	PlayerType      string
	PlayerID        *uuid.UUID
	DisplayName     string
	Username        string
	AvatarURL       string
	AvatarSeed      string
	AvatarID        string
	IsAI            bool
	AIDifficulty    string
	FinalRank       int
	FinalScore      int
	BestRoundScore  int
	CardsRemaining  int
	CardsPlayed     int
	UnoCalls        int
	UnoCatches      int
	MercyEliminated bool
	MercyKOs        int
	EloBefore       int
	EloAfter        int
	EloDelta        int
}

// UnoMatchRecordInput carries one completed UNO match for atomic persistence.
type UnoMatchRecordInput struct {
	MatchID          uuid.UUID
	RoomCode         string
	Mode             string
	RulesJSON        []byte
	Status           string
	RoundsPlayed     int
	TurnsPlayed      int
	WinnerPlayerType string
	WinnerPlayerID   *uuid.UUID
	WinnerName       string
	WinningScore     int
	DurationSec      int
	StartedAt        time.Time
	FinishedAt       time.Time
	Players          []UnoMatchPlayerInput
}
