package kittens

import (
	"fmt"
	"math"
)

// ProjectedPlayerState is the viewer-sanitized seat state.
// Hand is populated ONLY for the viewer's own seat (and masked if isBlind === true!).
type ProjectedPlayerState struct {
	ID              string       `json:"id"`
	SeatIndex       int          `json:"seatIndex"`
	PlayerType      PlayerType   `json:"playerType"`
	PlayerID        *string      `json:"playerId,omitempty"`
	DisplayName     string       `json:"displayName"`
	Username        string       `json:"username,omitempty"`
	AvatarURL       string       `json:"avatarUrl,omitempty"`
	AvatarSeed      string       `json:"avatarSeed,omitempty"`
	AvatarID        AvatarID     `json:"avatarId"`
	IsAI            bool         `json:"isAi"`
	AIDifficulty    AIDifficulty `json:"aiDifficulty,omitempty"`
	Hand            []Card       `json:"hand"`
	CardCount       int          `json:"cardCount"`
	Alive           bool         `json:"alive"`
	Eliminated      bool         `json:"eliminated"`
	EliminatedOrder int          `json:"eliminatedOrder,omitempty"`
	EliminatedBy    string       `json:"eliminatedBy,omitempty"`
	IsBlind         bool         `json:"isBlind"`
	DefusesUsed     int          `json:"defusesUsed"`
	NopesPlayed     int          `json:"nopesPlayed"`
	CombosPlayed    int          `json:"combosPlayed"`
	CardsDrawn      int          `json:"cardsDrawn"`
}

// ProjectedPendingAction exposes the public Nope stack and viewer-specific reaction permissions.
type ProjectedPendingAction struct {
	Kind           string     `json:"kind"`
	ActorID        string     `json:"actorId"`
	LastActorID    string     `json:"lastActorId"`
	CardCode       CardCode   `json:"cardCode,omitempty"`
	ComboKind      ComboKind  `json:"comboKind,omitempty"`
	TargetPlayerID string     `json:"targetPlayerId,omitempty"`
	RequestedCode  CardCode   `json:"requestedCode,omitempty"`
	DiscardCardID  string     `json:"discardCardId,omitempty"`
	NopeCount      int        `json:"nopeCount"`
	IsCancelled    bool       `json:"isCancelled"`
	NopeChain      []NopeStep `json:"nopeChain"`
	PassedActorIDs []string   `json:"passedActorIds"`
	DeadlineMs     int64      `json:"deadlineMs"`
	CanViewerNope  bool       `json:"canViewerNope"`
	CanViewerPass  bool       `json:"canViewerPass"`
}

// ProjectedGameState is the strictly Zero-Leak, viewer-scoped match snapshot.
// DrawPile cards, opponent hands, other players' privatePeekCards, pendingBuryCard,
// and secret insertIndex are NEVER leaked.
type ProjectedGameState struct {
	MatchID            string                  `json:"matchId"`
	RoomCode           string                  `json:"roomCode"`
	Mode               Mode                    `json:"mode"`
	TableTheme         TableTheme              `json:"tableTheme"`
	TurnTimeoutSec     int                     `json:"turnTimeoutSec"`
	NopeWindowMs       int                     `json:"nopeWindowMs"`
	TotalDeckSize      int                     `json:"totalDeckSize"`
	Phase              Phase                   `json:"phase"`
	TurnNumber         int                     `json:"turnNumber"`
	Direction          int                     `json:"direction"`
	CurrentPlayerIndex int                     `json:"currentPlayerIndex"`
	CurrentPlayerID    string                  `json:"currentPlayerId"`
	PendingActorID     string                  `json:"pendingActorId,omitempty"`
	TurnsRemaining     int                     `json:"turnsRemaining"`
	UnderAttack        bool                    `json:"underAttack"`
	DrawPileCount      int                     `json:"drawPileCount"`
	ExplodingRemaining int                     `json:"explodingRemaining"`
	BombChancePct      float64                 `json:"bombChancePct"`
	TopCardPublic      *Card                   `json:"topCardPublic"`
	DiscardPile        []Card                  `json:"discardPile"`
	DiscardCount       int                     `json:"discardCount"`
	TopDiscard         *Card                   `json:"topDiscard"`
	PendingAction      *ProjectedPendingAction `json:"pendingAction,omitempty"`
	PendingFavor       *PendingFavorContext    `json:"pendingFavor,omitempty"`
	PendingBombCode    CardCode                `json:"pendingBombCode,omitempty"`
	PrivatePeekCards   []Card                  `json:"privatePeekCards"`
	PendingBuryCard    *Card                   `json:"pendingBuryCard,omitempty"`
	PlayableCardIDs    []string                `json:"playableCardIds"`
	WinnerID           string                  `json:"winnerId,omitempty"`
	Players            []ProjectedPlayerState  `json:"players"`
	Standings          []Standing              `json:"standings,omitempty"`
	ActionLog          []ActionLogEntry        `json:"actionLog"`
	LastEmote          *EmoteEvent             `json:"lastEmote,omitempty"`
	LastCallout        *CalloutEvent           `json:"lastCallout,omitempty"`
}

// PlayableCardIDs returns the single-card IDs viewerActorID can currently click to play.
func (g *GameState) PlayableCardIDs(viewerActorID string) []string {
	if g == nil || viewerActorID == "" || g.Phase == PhaseMatchOver {
		return []string{}
	}
	idx := g.playerIndexByID(viewerActorID)
	if idx < 0 || !g.Players[idx].Alive {
		return []string{}
	}
	p := &g.Players[idx]

	switch g.Phase {
	case PhaseNopeWindow:
		if p.IsBlind || !g.canActorPlayNope(viewerActorID) {
			return []string{}
		}
		out := make([]string, 0, 2)
		for _, c := range p.Hand {
			if c.Code == CodeNope {
				out = append(out, c.ID)
			}
		}
		return out

	case PhaseAwaitingFavorGive:
		if g.PendingFavor == nil || g.PendingFavor.TargetID != viewerActorID {
			return []string{}
		}
		out := make([]string, len(p.Hand))
		for i, c := range p.Hand {
			if p.IsBlind {
				out[i] = fmt.Sprintf("blind_%d", i)
			} else {
				out[i] = c.ID
			}
		}
		return out

	case PhaseWaitingTurn:
		if idx != g.CurrentPlayerIndex {
			return []string{}
		}
		if p.IsBlind {
			out := make([]string, len(p.Hand))
			for i := range p.Hand {
				out[i] = fmt.Sprintf("blind_%d", i)
			}
			return out
		}
		out := make([]string, 0, len(p.Hand))
		for _, c := range p.Hand {
			if !IsSinglePlayableAction(c.Code) {
				continue
			}
			if c.Code == CodeFavor && !g.hasAnyTargetWithCards(viewerActorID) {
				continue
			}
			if RequiresTarget(c.Code) && !g.hasAnyAliveOpponent(viewerActorID) {
				continue
			}
			if c.Code == CodeSwapTopBottom && len(g.DrawPile) < 2 {
				continue
			}
			out = append(out, c.ID)
		}
		return out

	default:
		return []string{}
	}
}

// ProjectForViewer constructs a strictly Zero-Leak, viewer-scoped snapshot of g.
func (g *GameState) ProjectForViewer(viewerActorID string) *ProjectedGameState {
	if g == nil {
		return nil
	}

	curID := ""
	if g.CurrentPlayerIndex >= 0 && g.CurrentPlayerIndex < len(g.Players) {
		curID = g.Players[g.CurrentPlayerIndex].ID
	}

	pendingActorID := ""
	switch g.Phase {
	case PhaseWaitingTurn, PhaseAwaitingAlterFuture, PhaseAwaitingBuryPlace:
		pendingActorID = curID
	case PhaseAwaitingFavorGive:
		if g.PendingFavor != nil {
			pendingActorID = g.PendingFavor.TargetID
		}
	case PhaseAwaitingDefusePlace, PhaseAwaitingImplodingPlace:
		pendingActorID = g.PendingBombActorID
		if pendingActorID == "" {
			pendingActorID = curID
		}
	}

	players := make([]ProjectedPlayerState, len(g.Players))
	for i := range g.Players {
		p := &g.Players[i]
		hand := []Card{}
		if viewerActorID != "" && p.ID == viewerActorID {
			if p.IsBlind {
				// Mask card identities completely so even inspecting wire JSON reveals nothing while cursed.
				hand = make([]Card, len(p.Hand))
				for hIdx := range p.Hand {
					hand[hIdx] = Card{
						ID:       fmt.Sprintf("blind_%d", hIdx),
						Code:     CodeBlind,
						Category: CategoryBlind,
					}
				}
			} else {
				hand = make([]Card, len(p.Hand))
				copy(hand, p.Hand)
			}
		}
		var pidPtr *string
		if !p.IsAI && p.ID != "" {
			cp := p.ID
			pidPtr = &cp
		}
		players[i] = ProjectedPlayerState{
			ID:              p.ID,
			SeatIndex:       p.SeatIndex,
			PlayerType:      p.PlayerType,
			PlayerID:        pidPtr,
			DisplayName:     p.DisplayName,
			Username:        p.Username,
			AvatarURL:       p.AvatarURL,
			AvatarSeed:      p.AvatarSeed,
			AvatarID:        p.AvatarID,
			IsAI:            p.IsAI,
			AIDifficulty:    p.AIDifficulty,
			Hand:            hand,
			CardCount:       len(p.Hand),
			Alive:           p.Alive,
			Eliminated:      p.Eliminated,
			EliminatedOrder: p.EliminatedOrder,
			EliminatedBy:    p.EliminatedBy,
			IsBlind:         p.IsBlind,
			DefusesUsed:     p.DefusesUsed,
			NopesPlayed:     p.NopesPlayed,
			CombosPlayed:    p.CombosPlayed,
			CardsDrawn:      p.CardsDrawn,
		}
	}

	explodingRemaining := g.countHazardsInDrawPile()
	bombChance := 0.0
	if len(g.DrawPile) > 0 {
		bombChance = math.Round((float64(explodingRemaining)/float64(len(g.DrawPile)))*1000) / 10
	}

	// topCardPublic is non-nil ONLY when drawPile[0] is a face-up Imploding Kitten!
	var topCardPublic *Card
	if len(g.DrawPile) > 0 && g.DrawPile[0].Code == CodeImplodingKitten && g.DrawPile[0].FaceUp {
		cp := g.DrawPile[0]
		topCardPublic = &cp
	}

	discardCopy := make([]Card, len(g.DiscardPile))
	copy(discardCopy, g.DiscardPile)
	var topDiscard *Card
	if len(discardCopy) > 0 {
		cp := discardCopy[len(discardCopy)-1]
		topDiscard = &cp
	}

	var projPending *ProjectedPendingAction
	if g.Phase == PhaseNopeWindow && g.PendingAction != nil {
		pa := g.PendingAction
		chainCopy := make([]NopeStep, len(pa.NopeChain))
		copy(chainCopy, pa.NopeChain)
		passedCopy := make([]string, len(pa.PassedActorIDs))
		copy(passedCopy, pa.PassedActorIDs)
		projPending = &ProjectedPendingAction{
			Kind:           pa.Kind,
			ActorID:        pa.ActorID,
			LastActorID:    pa.LastActorID,
			CardCode:       pa.CardCode,
			ComboKind:      pa.ComboKind,
			TargetPlayerID: pa.TargetPlayerID,
			RequestedCode:  pa.RequestedCode,
			DiscardCardID:  pa.DiscardCardID,
			NopeCount:      pa.NopeCount,
			IsCancelled:    pa.NopeCount%2 == 1,
			NopeChain:      chainCopy,
			PassedActorIDs: passedCopy,
			DeadlineMs:     pa.DeadlineMs,
			CanViewerNope:  g.canActorPlayNope(viewerActorID),
			CanViewerPass:  g.canActorPassNope(viewerActorID),
		}
	}

	var favorCopy *PendingFavorContext
	if g.Phase == PhaseAwaitingFavorGive && g.PendingFavor != nil {
		cp := *g.PendingFavor
		favorCopy = &cp
	}

	var pendingBombCode CardCode
	if (g.Phase == PhaseAwaitingDefusePlace || g.Phase == PhaseAwaitingImplodingPlace) && g.PendingBombCard != nil {
		pendingBombCode = g.PendingBombCard.Code
	}

	// PrivatePeekCards: STRICTLY visible ONLY to g.PeekOwnerID!
	privatePeek := []Card{}
	if viewerActorID != "" && g.PeekOwnerID == viewerActorID && len(g.PrivatePeekCards) > 0 {
		privatePeek = make([]Card, len(g.PrivatePeekCards))
		copy(privatePeek, g.PrivatePeekCards)
	}

	// PendingBuryCard: STRICTLY visible ONLY to currentPlayerId during awaiting_bury_place!
	var pendingBury *Card
	if g.Phase == PhaseAwaitingBuryPlace && g.PendingBuryCard != nil && viewerActorID != "" && viewerActorID == curID {
		cp := *g.PendingBuryCard
		pendingBury = &cp
	}

	var standings []Standing
	if len(g.FinalStandings) > 0 {
		standings = make([]Standing, len(g.FinalStandings))
		copy(standings, g.FinalStandings)
	}

	logCopy := make([]ActionLogEntry, len(g.ActionLog))
	copy(logCopy, g.ActionLog)

	var emoteCopy *EmoteEvent
	if g.LastEmote != nil {
		cp := *g.LastEmote
		emoteCopy = &cp
	}

	var calloutCopy *CalloutEvent
	if g.LastCallout != nil {
		cp := *g.LastCallout
		calloutCopy = &cp
	}

	return &ProjectedGameState{
		MatchID:            g.MatchID,
		RoomCode:           g.RoomCode,
		Mode:               g.Mode,
		TableTheme:         g.TableTheme,
		TurnTimeoutSec:     g.TurnTimeoutSec,
		NopeWindowMs:       g.NopeWindowMs,
		TotalDeckSize:      g.TotalDeckSize,
		Phase:              g.Phase,
		TurnNumber:         g.TurnNumber,
		Direction:          g.Direction,
		CurrentPlayerIndex: g.CurrentPlayerIndex,
		CurrentPlayerID:    curID,
		PendingActorID:     pendingActorID,
		TurnsRemaining:     g.TurnsRemaining,
		UnderAttack:        g.UnderAttack,
		DrawPileCount:      len(g.DrawPile),
		ExplodingRemaining: explodingRemaining,
		BombChancePct:      bombChance,
		TopCardPublic:      topCardPublic,
		DiscardPile:        discardCopy,
		DiscardCount:       len(discardCopy),
		TopDiscard:         topDiscard,
		PendingAction:      projPending,
		PendingFavor:       favorCopy,
		PendingBombCode:    pendingBombCode,
		PrivatePeekCards:   privatePeek,
		PendingBuryCard:    pendingBury,
		PlayableCardIDs:    g.PlayableCardIDs(viewerActorID),
		WinnerID:           g.WinnerID,
		Players:            players,
		Standings:          standings,
		ActionLog:          logCopy,
		LastEmote:          emoteCopy,
		LastCallout:        calloutCopy,
	}
}
