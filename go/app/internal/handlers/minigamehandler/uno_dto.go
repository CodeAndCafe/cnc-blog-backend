package minigamehandler

import (
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/uno"
)

// UnoRoomPlayerSummaryDTO represents one seated player in a UNO lobby or match.
type UnoRoomPlayerSummaryDTO struct {
	ID           string           `json:"id"`
	SeatIndex    int              `json:"seatIndex"`
	PlayerType   uno.PlayerType   `json:"playerType"`
	PlayerID     *string          `json:"playerId"`
	DisplayName  string           `json:"displayName"`
	Username     *string          `json:"username,omitempty"`
	AvatarURL    *string          `json:"avatarUrl,omitempty"`
	AvatarSeed   *string          `json:"avatarSeed,omitempty"`
	AvatarID     uno.AvatarID     `json:"avatarId"`
	IsHost       bool             `json:"isHost"`
	IsAI         bool             `json:"isAi"`
	AIDifficulty uno.AIDifficulty `json:"aiDifficulty,omitempty"`
	Ready        bool             `json:"ready"`
	Connected    bool             `json:"connected"`
}

// UnoRoomSnapshotDTO is the strictly viewer-projected UNO room + game snapshot.
// Never broadcast a single UnoRoomSnapshotDTO across multiple viewers; always build
// per-viewer via rm.SnapshotForViewer(viewerActorID).
type UnoRoomSnapshotDTO struct {
	ID            string                    `json:"id"`
	RoomCode      string                    `json:"roomCode"`
	Name          string                    `json:"name"`
	Status        string                    `json:"status"` // "waiting" | "playing" | "finished"
	Mode          uno.Mode                  `json:"mode"`
	Rules         uno.RulesConfig           `json:"rules"`
	TableTheme    uno.TableTheme            `json:"tableTheme"`
	MaxPlayers    int                       `json:"maxPlayers"`
	IsPrivate     bool                      `json:"isPrivate"`
	IsSoloAI      bool                      `json:"isSoloAi"`
	RequestedAI   int                       `json:"requestedAi"`
	AIDifficulty  uno.AIDifficulty          `json:"aiDifficulty"`
	HostActorID   string                    `json:"hostActorId"`
	MyActorID     *string                   `json:"myActorId,omitempty"`
	Players       []UnoRoomPlayerSummaryDTO `json:"players"`
	GameState     *uno.ProjectedGameState   `json:"gameState"`
	LastEmote     *uno.EmoteEvent           `json:"lastEmote,omitempty"`
	TurnStartedAt int64                     `json:"turnStartedAt"`
	Version       int64                     `json:"version"`
	CreatedAt     string                    `json:"createdAt"`
	UpdatedAt     string                    `json:"updatedAt"`
}

type unoWireActionRequest struct {
	Action                 string `json:"action"`
	Type                   string `json:"type,omitempty"`
	CardID                 string `json:"cardId,omitempty"`
	ChosenColor            string `json:"chosenColor,omitempty"`
	SwapTargetID           string `json:"swapTargetId,omitempty"`
	TargetPlayerID         string `json:"targetPlayerId,omitempty"`
	ExpectedDiscardVersion int64  `json:"expectedDiscardVersion,omitempty"`
	EmoteID                string `json:"emoteId,omitempty"`
}

func (w unoWireActionRequest) resolvedAction() uno.ActionType {
	raw := strings.TrimSpace(w.Action)
	if raw == "" {
		raw = strings.TrimSpace(w.Type)
	}
	return uno.ActionType(strings.ToLower(raw))
}

func (w unoWireActionRequest) toEngineAction() uno.ActionPayload {
	return uno.ActionPayload{
		Action:                 w.resolvedAction(),
		CardID:                 strings.TrimSpace(w.CardID),
		ChosenColor:            uno.Color(strings.ToUpper(strings.TrimSpace(w.ChosenColor))),
		SwapTargetID:           strings.TrimSpace(w.SwapTargetID),
		TargetPlayerID:         strings.TrimSpace(w.TargetPlayerID),
		ExpectedDiscardVersion: w.ExpectedDiscardVersion,
		EmoteID:                uno.EmoteID(strings.ToLower(strings.TrimSpace(w.EmoteID))),
	}
}

func formatUnoDurationSecs(start, end time.Time) int {
	if end.Before(start) {
		return 0
	}
	return int(end.Sub(start).Seconds())
}
