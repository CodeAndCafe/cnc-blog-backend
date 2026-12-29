package minigamehandler

import (
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/kittens"
)

// KittensRoomPlayerSummaryDTO represents one seated player in an Exploding Kittens lobby or match.
type KittensRoomPlayerSummaryDTO struct {
	ID           string               `json:"id"`
	SeatIndex    int                  `json:"seatIndex"`
	PlayerType   kittens.PlayerType   `json:"playerType"`
	PlayerID     *string              `json:"playerId"`
	DisplayName  string               `json:"displayName"`
	Username     *string              `json:"username,omitempty"`
	AvatarURL    *string              `json:"avatarUrl,omitempty"`
	AvatarSeed   *string              `json:"avatarSeed,omitempty"`
	AvatarID     kittens.AvatarID     `json:"avatarId"`
	IsHost       bool                 `json:"isHost"`
	IsAI         bool                 `json:"isAi"`
	AIDifficulty kittens.AIDifficulty `json:"aiDifficulty,omitempty"`
	Ready        bool                 `json:"ready"`
	Connected    bool                 `json:"connected"`
}

// KittensRoomSnapshotDTO is the strictly viewer-projected Exploding Kittens room + game snapshot.
// Never broadcast a single KittensRoomSnapshotDTO across multiple viewers; always build
// per-viewer via rm.SnapshotForViewer(viewerActorID).
type KittensRoomSnapshotDTO struct {
	ID             string                        `json:"id"`
	RoomCode       string                        `json:"roomCode"`
	Name           string                        `json:"name"`
	Status         string                        `json:"status"` // "waiting" | "playing" | "finished"
	Mode           kittens.Mode                  `json:"mode"`
	TableTheme     kittens.TableTheme            `json:"tableTheme"`
	MaxPlayers     int                           `json:"maxPlayers"`
	TurnTimeoutSec int                           `json:"turnTimeoutSec"`
	NopeWindowMs   int                           `json:"nopeWindowMs"`
	IsPrivate      bool                          `json:"isPrivate"`
	IsSoloAI       bool                          `json:"isSoloAi"`
	RequestedAI    int                           `json:"requestedAi"`
	AIDifficulty   kittens.AIDifficulty          `json:"aiDifficulty"`
	HostActorID    string                        `json:"hostActorId"`
	MyActorID      *string                       `json:"myActorId,omitempty"`
	Players        []KittensRoomPlayerSummaryDTO `json:"players"`
	GameState      *kittens.ProjectedGameState   `json:"gameState"`
	LastEmote      *kittens.EmoteEvent           `json:"lastEmote,omitempty"`
	TurnStartedAt  int64                         `json:"turnStartedAt"`
	Version        int64                         `json:"version"`
	CreatedAt      string                        `json:"createdAt"`
	UpdatedAt      string                        `json:"updatedAt"`
}

type kittensWireActionRequest struct {
	Action         string   `json:"action"`
	Type           string   `json:"type,omitempty"`
	CardID         string   `json:"cardId,omitempty"`
	CardIDs        []string `json:"cardIds,omitempty"`
	ComboKind      string   `json:"comboKind,omitempty"`
	TargetPlayerID string   `json:"targetPlayerId,omitempty"`
	RequestedCode  string   `json:"requestedCode,omitempty"`
	DiscardCardID  string   `json:"discardCardId,omitempty"`
	InsertIndex    *int     `json:"insertIndex,omitempty"`
	OrderedCardIDs []string `json:"orderedCardIds,omitempty"`
	EmoteID        string   `json:"emoteId,omitempty"`
}

func (w kittensWireActionRequest) resolvedAction() kittens.ActionType {
	raw := strings.TrimSpace(w.Action)
	if raw == "" {
		raw = strings.TrimSpace(w.Type)
	}
	return kittens.ActionType(strings.ToLower(raw))
}

func (w kittensWireActionRequest) toEngineAction() kittens.ActionPayload {
	cleanIDs := make([]string, 0, len(w.CardIDs))
	for _, id := range w.CardIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			cleanIDs = append(cleanIDs, trimmed)
		}
	}
	cleanOrder := make([]string, 0, len(w.OrderedCardIDs))
	for _, id := range w.OrderedCardIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			cleanOrder = append(cleanOrder, trimmed)
		}
	}
	return kittens.ActionPayload{
		Action:         w.resolvedAction(),
		CardID:         strings.TrimSpace(w.CardID),
		CardIDs:        cleanIDs,
		ComboKind:      kittens.ComboKind(strings.ToLower(strings.TrimSpace(w.ComboKind))),
		TargetPlayerID: strings.TrimSpace(w.TargetPlayerID),
		RequestedCode:  kittens.CardCode(strings.ToLower(strings.TrimSpace(w.RequestedCode))),
		DiscardCardID:  strings.TrimSpace(w.DiscardCardID),
		InsertIndex:    w.InsertIndex,
		OrderedCardIDs: cleanOrder,
		EmoteID:        kittens.EmoteID(strings.ToLower(strings.TrimSpace(w.EmoteID))),
	}
}

func formatKittensDurationSecs(start, end time.Time) int {
	if end.Before(start) {
		return 0
	}
	return int(end.Sub(start).Seconds())
}
