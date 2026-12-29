package uno

import "math"

// StepAI executes a single tactical AI action if an AI bot needs to act right now.
// Returns (true, nil) when an AI acted, or (false, nil) when awaiting human input or match over.
func (g *GameState) StepAI() (bool, error) {
	if g.Phase == PhaseMatchOver {
		return false, nil
	}

	// If round ended and all seats are AI (automated simulation/fuzz), start next round.
	if g.Phase == PhaseRoundOver {
		if g.allPlayersAI() {
			return true, g.ApplyAction(g.Players[0].ID, ActionPayload{Action: ActionNextRound})
		}
		return false, nil
	}

	// 1. Check if any active AI bot can catch an opponent who forgot to call UNO (after 1200ms grace).
	if acted, err := g.tryAICatchUno(); acted || err != nil {
		return acted, err
	}

	// 2. Check if any AI player dropped to 1 card and is vulnerable -> call UNO immediately!
	for i := range g.Players {
		p := &g.Players[i]
		if p.IsAI && !p.Eliminated && len(p.Hand) == 1 && p.UnoVulnerable {
			return true, g.ApplyAction(p.ID, ActionPayload{Action: ActionCallUno})
		}
	}

	cur := &g.Players[g.CurrentPlayerIndex]

	// 3. Opportunistic Jump-In by non-active AI bots only when current turn is also AI
	//    (so human players are never interrupted mid-click on their own turn).
	if cur.IsAI && g.Rules.JumpIn && g.Phase == PhaseWaitingTurn && g.PendingDrawCount == 0 {
		if acted, err := g.tryAIJumpIn(); acted || err != nil {
			return acted, err
		}
	}

	if !cur.IsAI || cur.Eliminated {
		return false, nil
	}

	switch g.Phase {
	case PhaseAwaitingColor:
		col := g.chooseAIColor(g.CurrentPlayerIndex, cur.AIDifficulty)
		return true, g.ApplyAction(cur.ID, ActionPayload{
			Action:      ActionSelectColor,
			ChosenColor: col,
		})

	case PhaseAwaitingSwapTarget:
		targetID := g.chooseAISwapTarget(g.CurrentPlayerIndex, cur.AIDifficulty)
		return true, g.ApplyAction(cur.ID, ActionPayload{
			Action:       ActionSelectSwapTarget,
			SwapTargetID: targetID,
		})

	case PhaseAwaitingChallenge:
		return true, g.executeAIChallengeDecision(g.CurrentPlayerIndex)

	case PhaseAwaitingDrawnDecision:
		return true, g.executeAIDrawnDecision(g.CurrentPlayerIndex)

	case PhaseWaitingTurn:
		return true, g.executeAITurn(g.CurrentPlayerIndex)

	default:
		return false, nil
	}
}

func (g *GameState) allPlayersAI() bool {
	for i := range g.Players {
		if !g.Players[i].IsAI {
			return false
		}
	}
	return true
}

func (g *GameState) tryAICatchUno() (bool, error) {
	nowMs := g.nowMs()
	for tIdx := range g.Players {
		target := &g.Players[tIdx]
		if target.Eliminated || !target.UnoVulnerable || len(target.Hand) != 1 {
			continue
		}
		if nowMs-target.UnoExposedAtMs < UnoCatchGraceMs {
			continue
		}
		for cIdx := range g.Players {
			catcher := &g.Players[cIdx]
			if cIdx == tIdx || !catcher.IsAI || catcher.Eliminated {
				continue
			}
			prob := 0.70
			switch catcher.AIDifficulty {
			case AIEasy:
				prob = 0.35
			case AIHard:
				prob = 0.95
			}
			if g.RNG.Float64() < prob {
				return true, g.ApplyAction(catcher.ID, ActionPayload{
					Action:         ActionCatchUno,
					TargetPlayerID: target.ID,
				})
			}
		}
	}
	return false, nil
}

func (g *GameState) tryAIJumpIn() (bool, error) {
	for i := range g.Players {
		p := &g.Players[i]
		if i == g.CurrentPlayerIndex || !p.IsAI || p.Eliminated {
			continue
		}
		prob := 0.55
		switch p.AIDifficulty {
		case AIEasy:
			prob = 0.25
		case AIHard:
			prob = 0.85
		}
		for _, c := range p.Hand {
			if g.CanJumpIn(i, c) && g.RNG.Float64() < prob {
				swapID := ""
				if g.Rules.SevenZeroSwap && c.Code == Code7 && len(p.Hand) > 1 {
					swapID = g.chooseAISwapTarget(i, p.AIDifficulty)
				}
				return true, g.ApplyAction(p.ID, ActionPayload{
					Action:                 ActionJumpIn,
					CardID:                 c.ID,
					SwapTargetID:           swapID,
					ExpectedDiscardVersion: g.DiscardVersion,
				})
			}
		}
	}
	return false, nil
}

func (g *GameState) executeAIChallengeDecision(actorIdx int) error {
	p := &g.Players[actorIdx]
	ch := g.PendingChallenge
	if ch == nil {
		return g.ApplyAction(p.ID, ActionPayload{Action: ActionAcceptDraw4})
	}

	// If Party mode allows stacking WD4 on challenge, prefer stacking on Medium/Hard when holding WD4!
	if g.CanStackOnChallenge() && p.AIDifficulty != AIEasy {
		for _, c := range p.Hand {
			if g.CanPlayCard(actorIdx, c) {
				col := g.chooseAIColor(actorIdx, p.AIDifficulty)
				return g.ApplyAction(p.ID, ActionPayload{
					Action:      ActionPlayCard,
					CardID:      c.ID,
					ChosenColor: col,
				})
			}
		}
	}

	offIdx := g.playerIndexByID(ch.OffenderID)
	offCards := 0
	if offIdx >= 0 {
		offCards = len(g.Players[offIdx].Hand)
	}

	shouldChallenge := false
	switch p.AIDifficulty {
	case AIEasy:
		shouldChallenge = g.RNG.Float64() < 0.30
	case AIMedium:
		// If offender emptied hand, accepting loses immediately so always challenge; else challenge if >= 4 cards.
		shouldChallenge = offCards == 0 || offCards >= 4
	default:
		// Hard AI estimates bluff probability from offender hand size and seen cards of ActiveColorBeforePlay.
		if offCards == 0 {
			shouldChallenge = true
		} else {
			seenColor := 0
			for _, d := range g.DiscardPile {
				if d.Color == ch.ActiveColorBeforePlay {
					seenColor++
				}
			}
			for _, hc := range p.Hand {
				if hc.Color == ch.ActiveColorBeforePlay {
					seenColor++
				}
			}
			totalOfColor := 25.0
			if g.Rules.Mode == ModeNoMercy {
				totalOfColor = 36.0
			}
			remainingOfColor := math.Max(1.0, totalOfColor-float64(seenColor))
			unknownPool := math.Max(remainingOfColor, float64(len(g.DrawPile)+offCards))
			pNoMatch := math.Pow(1.0-math.Min(0.9, remainingOfColor/unknownPool), float64(offCards))
			pBluff := 1.0 - pNoMatch
			shouldChallenge = pBluff >= 0.48
		}
	}

	if shouldChallenge {
		return g.ApplyAction(p.ID, ActionPayload{Action: ActionChallengeWild4})
	}
	return g.ApplyAction(p.ID, ActionPayload{Action: ActionAcceptDraw4})
}

func (g *GameState) executeAIDrawnDecision(actorIdx int) error {
	p := &g.Players[actorIdx]
	card, ok := findCardInHand(p.Hand, g.DrawnCardID)
	if !ok {
		return g.ApplyAction(p.ID, ActionPayload{Action: ActionKeepAndPass})
	}

	// Pre-arm UNO if playing drawn card drops hand to 1!
	if len(p.Hand) == 2 && !p.UnoPreArmed && g.shouldAIPreArmUno(p.AIDifficulty) {
		return g.ApplyAction(p.ID, ActionPayload{Action: ActionCallUno})
	}

	// Easy bot occasionally keeps Wilds; Medium/Hard always play playable drawn card (except 2P WRD4 suicide!).
	if card.Code == CodeWRD4 && g.ActivePlayerCount() == 2 && len(p.Hand) > 1 && !g.Rules.ForcePlay {
		return g.ApplyAction(p.ID, ActionPayload{Action: ActionKeepAndPass})
	}
	if p.AIDifficulty == AIEasy && !g.Rules.ForcePlay && card.Color == ColorWild && g.RNG.Float64() < 0.25 {
		return g.ApplyAction(p.ID, ActionPayload{Action: ActionKeepAndPass})
	}

	col := Color("")
	if card.Color == ColorWild {
		col = g.chooseAIColor(actorIdx, p.AIDifficulty)
	}
	swapID := ""
	if g.Rules.SevenZeroSwap && card.Code == Code7 && len(p.Hand) > 1 {
		swapID = g.chooseAISwapTarget(actorIdx, p.AIDifficulty)
	}
	return g.ApplyAction(p.ID, ActionPayload{
		Action:       ActionPlayDrawnCard,
		ChosenColor:  col,
		SwapTargetID: swapID,
	})
}

func (g *GameState) executeAITurn(actorIdx int) error {
	p := &g.Players[actorIdx]
	playable := make([]Card, 0, len(p.Hand))
	for _, c := range p.Hand {
		if g.CanPlayCard(actorIdx, c) {
			playable = append(playable, c)
		}
	}

	if len(playable) == 0 {
		return g.ApplyAction(p.ID, ActionPayload{Action: ActionDrawCard})
	}

	// Pre-arm UNO before playing down from 2 cards to 1 card!
	if len(p.Hand) == 2 && !p.UnoPreArmed && g.shouldAIPreArmUno(p.AIDifficulty) {
		return g.ApplyAction(p.ID, ActionPayload{Action: ActionCallUno})
	}

	chosen := g.chooseAICard(actorIdx, playable)

	col := Color("")
	if chosen.Color == ColorWild {
		col = g.chooseAIColorExcluding(actorIdx, p.AIDifficulty, chosen.ID)
	}
	swapID := ""
	if g.Rules.SevenZeroSwap && chosen.Code == Code7 && len(p.Hand) > 1 {
		swapID = g.chooseAISwapTarget(actorIdx, p.AIDifficulty)
	}

	return g.ApplyAction(p.ID, ActionPayload{
		Action:       ActionPlayCard,
		CardID:       chosen.ID,
		ChosenColor:  col,
		SwapTargetID: swapID,
	})
}

func (g *GameState) shouldAIPreArmUno(diff AIDifficulty) bool {
	switch diff {
	case AIEasy:
		return g.RNG.Float64() < 0.55
	case AIMedium:
		return g.RNG.Float64() < 0.85
	default:
		return true
	}
}

func (g *GameState) chooseAICard(actorIdx int, playable []Card) Card {
	p := &g.Players[actorIdx]
	if len(playable) == 1 {
		return playable[0]
	}

	if p.AIDifficulty == AIEasy {
		return playable[g.RNG.Intn(len(playable))]
	}

	// When stacking a draw penalty, save the highest draw penalty card for later (play lowest legal penalty).
	if g.PendingDrawCount > 0 {
		best := playable[0]
		for _, c := range playable[1:] {
			if c.DrawPenalty < best.DrawPenalty {
				best = c
			}
		}
		return best
	}

	nextIdx := g.nextActiveIndex(actorIdx, g.Direction)
	nextCards := len(g.Players[nextIdx].Hand)
	prevIdx := g.nextActiveIndex(actorIdx, -g.Direction)
	prevCards := len(g.Players[prevIdx].Hand)
	minOppCards := g.minOpponentCardCount(actorIdx)

	colorCounts := map[Color]int{}
	for _, hc := range p.Hand {
		if hc.Color != ColorWild {
			colorCounts[hc.Color]++
		}
	}

	best := playable[0]
	bestScore := -1e9
	for _, c := range playable {
		score := float64(c.Points)

		// Strongly prefer non-wild cards so wilds stay as emergency insurance.
		if c.Color == ColorWild {
			score -= 60
		} else {
			// Prefer colors we hold multiples of (keep options open).
			score += float64(colorCounts[c.Color]) * 6
		}

		// DISCARDALL synergy: massive bonus when clearing multiple same-color cards!
		if c.Code == CodeDiscardAll {
			same := colorCounts[c.Color] - 1
			score += float64(same) * 45
		}

		// Never self-backfire WRD4 in 2P unless it is our last card or forced!
		if c.Code == CodeWRD4 && g.ActivePlayerCount() == 2 && len(p.Hand) > 1 {
			score -= 250
		}

		// Attack next player aggressively when they are close to winning (<= 3 cards).
		if nextCards <= 3 {
			if c.DrawPenalty > 0 && !(c.Code == CodeWRD4 && g.ActivePlayerCount() == 2) {
				score += 55 + float64(c.DrawPenalty)*5
			}
			if c.Code == CodeSkip || c.Code == CodeSkipEveryone || (c.Code == CodeRev && g.ActivePlayerCount() == 2) {
				score += 45
			}
		}

		// 7-Swap tactical evaluation.
		if g.Rules.SevenZeroSwap && c.Code == Code7 && len(p.Hand) > 1 {
			if minOppCards < len(p.Hand)-1 {
				score += float64(len(p.Hand)-minOppCards) * 28
			} else {
				score -= 45
			}
		}

		// 0-Pass-All tactical evaluation (Hard AI checks incoming hand size from previous seat!).
		if g.Rules.SevenZeroSwap && c.Code == Code0 && len(p.Hand) > 1 {
			if p.AIDifficulty == AIHard {
				if prevCards < len(p.Hand)-1 {
					score += float64(len(p.Hand)-prevCards) * 22
				} else {
					score -= 35
				}
			}
		}

		// Hard AI checks WD4 bluff risk when Wild4Challenge is active.
		if p.AIDifficulty == AIHard && c.Code == CodeWD4 && g.Rules.Wild4Challenge {
			hasMatch := false
			for _, hc := range p.Hand {
				if hc.Color != ColorWild && hc.Color == g.ActiveColor {
					hasMatch = true
					break
				}
			}
			if hasMatch {
				score -= 90
			}
		}

		if score > bestScore {
			bestScore = score
			best = c
		}
	}
	return best
}

func (g *GameState) chooseAIColor(actorIdx int, diff AIDifficulty) Color {
	return g.chooseAIColorExcluding(actorIdx, diff, "")
}

func (g *GameState) chooseAIColorExcluding(actorIdx int, diff AIDifficulty, excludeCardID string) Color {
	p := &g.Players[actorIdx]
	if diff == AIEasy {
		for _, hc := range p.Hand {
			if hc.ID != excludeCardID && IsValidPlayableColor(hc.Color) {
				return hc.Color
			}
		}
		return PlayableColors[g.RNG.Intn(len(PlayableColors))]
	}

	weights := map[Color]int{
		ColorRed:    0,
		ColorYellow: 0,
		ColorGreen:  0,
		ColorBlue:   0,
	}
	for _, hc := range p.Hand {
		if hc.ID == excludeCardID || !IsValidPlayableColor(hc.Color) {
			continue
		}
		w := 10
		if diff == AIHard {
			w += hc.Points
			if hc.Code == CodeDiscardAll {
				w += 25
			}
		}
		weights[hc.Color] += w
	}

	// Hard AI also slightly favors colors seen heavily in discard (scarcer in opponents' hands).
	if diff == AIHard {
		for _, d := range g.DiscardPile {
			if IsValidPlayableColor(d.Color) {
				weights[d.Color]++
			}
		}
	}

	bestCol := PlayableColors[0]
	bestW := -1
	for _, col := range PlayableColors {
		if weights[col] > bestW {
			bestW = weights[col]
			bestCol = col
		}
	}
	if bestW <= 0 {
		return PlayableColors[g.RNG.Intn(len(PlayableColors))]
	}
	return bestCol
}

func (g *GameState) chooseAISwapTarget(actorIdx int, diff AIDifficulty) string {
	candidates := make([]int, 0, len(g.Players)-1)
	for i := range g.Players {
		if i != actorIdx && !g.Players[i].Eliminated {
			candidates = append(candidates, i)
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	if diff == AIEasy {
		return g.Players[candidates[g.RNG.Intn(len(candidates))]].ID
	}

	bestIdx := candidates[0]
	for _, idx := range candidates[1:] {
		a, b := &g.Players[idx], &g.Players[bestIdx]
		if len(a.Hand) < len(b.Hand) || (len(a.Hand) == len(b.Hand) && a.Score > b.Score) {
			bestIdx = idx
		}
	}
	return g.Players[bestIdx].ID
}

func (g *GameState) minOpponentCardCount(actorIdx int) int {
	minCount := 999
	for i := range g.Players {
		if i != actorIdx && !g.Players[i].Eliminated && len(g.Players[i].Hand) < minCount {
			minCount = len(g.Players[i].Hand)
		}
	}
	return minCount
}
