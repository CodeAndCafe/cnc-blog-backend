package minigame

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	DefaultGunnyLeaderboardSize = 20
	MaxGunnyLeaderboardSize     = 100
)

// GunnyLeaderboardEntry is one ranked row returned by GET /api/minigames/gunny/leaderboard.
type GunnyLeaderboardEntry struct {
	Rank         int     `json:"rank"`
	PlayerType   string  `json:"playerType"` // "user" | "guest"
	PlayerID     string  `json:"playerId"`
	DisplayName  string  `json:"displayName"`
	Username     *string `json:"username"`
	AvatarURL    *string `json:"avatarUrl"`
	AvatarSeed   *string `json:"avatarSeed"`
	EloRating    int     `json:"eloRating"`
	GamesPlayed  int     `json:"gamesPlayed"`
	Wins         int     `json:"wins"`
	WinRate      float64 `json:"winRate"`
	BossClears   int     `json:"bossClears"`
	TotalDamage  int64   `json:"totalDamage"`
	PitKOs       int     `json:"pitKos"`
	BestHit      int     `json:"bestHit"`
	BestScore    int     `json:"bestScore"`
	LastPlayedAt *string `json:"lastPlayedAt"`
}

// GunnyLeaderboardQuery encapsulates validated filter, sort, and pagination parameters.
type GunnyLeaderboardQuery struct {
	Filter string // "all" | "member" | "guest"
	Sort   string // "elo" | "wins" | "boss_clears" | "pit_kos" | "best_score"
	Limit  int
	Offset int
}

// Normalize clamps and validates GunnyLeaderboardQuery fields to safe allow-listed values.
func (q GunnyLeaderboardQuery) Normalize() GunnyLeaderboardQuery {
	switch strings.ToLower(strings.TrimSpace(q.Filter)) {
	case "member", "members", "registered", "user", "users":
		q.Filter = "member"
	case "guest", "guests":
		q.Filter = "guest"
	default:
		q.Filter = "all"
	}
	switch strings.ToLower(strings.TrimSpace(q.Sort)) {
	case "wins":
		q.Sort = "wins"
	case "boss_clears", "boss":
		q.Sort = "boss_clears"
	case "pit_kos", "pit_ko", "bury":
		q.Sort = "pit_kos"
	case "best_score", "score":
		q.Sort = "best_score"
	default:
		q.Sort = "elo"
	}
	if q.Limit <= 0 {
		q.Limit = DefaultGunnyLeaderboardSize
	}
	if q.Limit > MaxGunnyLeaderboardSize {
		q.Limit = MaxGunnyLeaderboardSize
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	return q
}

// CacheSignature returns a deterministic key string for Valkey caching.
func (q GunnyLeaderboardQuery) CacheSignature() string {
	return fmt.Sprintf("%s|%s|%d|%d", q.Filter, q.Sort, q.Limit, q.Offset)
}

// GunnyLeaderboardPage is the cacheable shared page of Gunny leaderboard entries.
type GunnyLeaderboardPage struct {
	Entries []GunnyLeaderboardEntry `json:"entries"`
	Total   int                     `json:"total"`
	Limit   int                     `json:"limit"`
	Offset  int                     `json:"offset"`
	Filter  string                  `json:"filter"`
	Sort    string                  `json:"sort"`
}

// GunnyLeaderboardResponse is the full JSON envelope returned to clients.
type GunnyLeaderboardResponse struct {
	Entries []GunnyLeaderboardEntry `json:"entries"`
	MyEntry *GunnyLeaderboardEntry  `json:"myEntry,omitempty"`
	Total   int                     `json:"total"`
	Limit   int                     `json:"limit"`
	Offset  int                     `json:"offset"`
	Filter  string                  `json:"filter"`
	Sort    string                  `json:"sort"`
}

// GunnyMatchHistoryItem represents one finished Gunny match from a viewer's perspective.
type GunnyMatchHistoryItem struct {
	ID               string  `json:"id"`
	MatchID          string  `json:"matchId"`
	RoomCode         string  `json:"roomCode"`
	Mode             string  `json:"mode"`
	MapID            string  `json:"mapId"`
	BossID           *string `json:"bossId"`
	BotDifficulty    *string `json:"botDifficulty"`
	WinnerName       string  `json:"winnerName"`
	WinnerPlayerType string  `json:"winnerPlayerType"`
	Won              bool    `json:"won"`
	TotalTurns       int     `json:"totalTurns"`
	DurationSeconds  int     `json:"durationSeconds"`
	Team             int     `json:"team"`
	WeaponID         string  `json:"weaponId"`
	AvatarID         string  `json:"avatarId"`
	Placement        int     `json:"placement"`
	DamageDealt      int     `json:"damageDealt"`
	Kills            int     `json:"kills"`
	PitKOs           int     `json:"pitKos"`
	BossKilled       bool    `json:"bossKilled"`
	Score            int     `json:"score"`
	EloDelta         int     `json:"eloDelta"`
	FinishedAt       string  `json:"finishedAt"`
}

// GunnyMatchPlayerInput carries one player's authoritative Gunny finish stats for DB persistence.
type GunnyMatchPlayerInput struct {
	PlayerType  string
	PlayerID    *uuid.UUID
	DisplayName string
	Username    string
	AvatarURL   string
	AvatarSeed  string
	Team        int
	WeaponID    string
	AvatarID    string
	Placement   int
	DamageDealt int
	Kills       int
	PitKOs      int
	BestHit     int
	BossKilled  bool
	Score       int
	EloDelta    int
	IsBot       bool
}

// GunnyMatchRecordInput carries one completed Gunny match for atomic persistence.
type GunnyMatchRecordInput struct {
	MatchID          uuid.UUID
	RoomCode         string
	Mode             string
	MapID            string
	BossID           string
	BotDifficulty    string
	WinnerPlayerType string
	WinnerPlayerID   *uuid.UUID
	WinnerName       string
	TotalTurns       int
	DurationSeconds  int
	CreatedAt        time.Time
	FinishedAt       time.Time
	Players          []GunnyMatchPlayerInput
}
