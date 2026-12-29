package uno

// TopDiscard returns a pointer to the top card of the discard pile, or nil if empty.
func (g *GameState) TopDiscard() *Card {
	if len(g.DiscardPile) == 0 {
		return nil
	}
	c := g.DiscardPile[len(g.DiscardPile)-1]
	return &c
}

// CanStackCard reports whether card can be stacked on top of an active PendingDrawCount stack.
func (g *GameState) CanStackCard(card Card) bool {
	if g.PendingDrawCount <= 0 || card.DrawPenalty <= 0 {
		return false
	}
	if g.Rules.CrossTierStacking {
		return card.DrawPenalty >= g.StackMinPenalty
	}
	switch g.StackMinPenalty {
	case 2:
		return g.Rules.StackDraw2 && card.Code == CodeD2
	case 4:
		return g.Rules.StackDraw4 && (card.Code == CodeWD4 || card.Code == CodeWRD4)
	default:
		return card.DrawPenalty >= g.StackMinPenalty
	}
}

// CanPlayCardInBaseState checks if card matches ActiveColor, topDiscard code, or is Wild (when no draw stack applies).
func (g *GameState) CanPlayCardInBaseState(card Card) bool {
	if card.Color == ColorWild {
		return true
	}
	if card.Color == g.ActiveColor {
		return true
	}
	top := g.TopDiscard()
	if top != nil && card.Code == top.Code {
		return true
	}
	return false
}

// CanStackOnChallenge reports whether challenger may stack a WD4 during PhaseAwaitingChallenge
// (Party mode with both wild4Challenge and stackDraw4 enabled, when offender still holds cards).
func (g *GameState) CanStackOnChallenge() bool {
	if g.Phase != PhaseAwaitingChallenge || g.PendingChallenge == nil {
		return false
	}
	if !g.Rules.Wild4Challenge || !g.Rules.StackDraw4 {
		return false
	}
	offIdx := g.playerIndexByID(g.PendingChallenge.OffenderID)
	if offIdx < 0 || len(g.Players[offIdx].Hand) == 0 {
		return false
	}
	return true
}

// CanPlayCard reports whether playerIdx may legally play card right now under the current phase.
func (g *GameState) CanPlayCard(playerIdx int, card Card) bool {
	if playerIdx < 0 || playerIdx >= len(g.Players) {
		return false
	}
	p := &g.Players[playerIdx]
	if p.Eliminated {
		return false
	}

	switch g.Phase {
	case PhaseAwaitingChallenge:
		if !g.CanStackOnChallenge() {
			return false
		}
		if g.PendingChallenge == nil || p.ID != g.PendingChallenge.ChallengerID {
			return false
		}
		if g.Rules.CrossTierStacking {
			return card.DrawPenalty >= g.StackMinPenalty && card.DrawPenalty > 0
		}
		return card.Code == CodeWD4 || card.Code == CodeWRD4

	case PhaseAwaitingDrawnDecision:
		if playerIdx != g.CurrentPlayerIndex || card.ID != g.DrawnCardID {
			return false
		}
		return g.CanPlayCardInBaseState(card)

	case PhaseWaitingTurn:
		if playerIdx != g.CurrentPlayerIndex {
			return false
		}
		if g.PendingDrawCount > 0 {
			return g.CanStackCard(card)
		}
		return g.CanPlayCardInBaseState(card)

	default:
		return false
	}
}

// CanJumpIn reports whether a non-active player may interrupt with an exact color+code Jump-In card.
func (g *GameState) CanJumpIn(playerIdx int, card Card) bool {
	if !g.Rules.JumpIn || g.Phase != PhaseWaitingTurn || g.PendingDrawCount > 0 {
		return false
	}
	if playerIdx < 0 || playerIdx >= len(g.Players) || playerIdx == g.CurrentPlayerIndex {
		return false
	}
	if g.Players[playerIdx].Eliminated {
		return false
	}
	top := g.TopDiscard()
	if top == nil || card.Color == ColorWild || top.Color == ColorWild {
		return false
	}
	return card.Color == top.Color && card.Code == top.Code
}

// PlayableCardIDs returns the IDs of cards in playerID's hand that can be played (or jumped-in) right now.
func (g *GameState) PlayableCardIDs(playerID string) []string {
	idx := g.playerIndexByID(playerID)
	if idx < 0 || g.Players[idx].Eliminated {
		return []string{}
	}
	p := &g.Players[idx]
	out := make([]string, 0, len(p.Hand))
	for _, c := range p.Hand {
		if g.CanPlayCard(idx, c) || g.CanJumpIn(idx, c) {
			out = append(out, c.ID)
		}
	}
	return out
}

// HasPlayableCard reports whether playerIdx has at least one legal play in the current phase.
func (g *GameState) HasPlayableCard(playerIdx int) bool {
	if playerIdx < 0 || playerIdx >= len(g.Players) || g.Players[playerIdx].Eliminated {
		return false
	}
	for _, c := range g.Players[playerIdx].Hand {
		if g.CanPlayCard(playerIdx, c) {
			return true
		}
	}
	return false
}
