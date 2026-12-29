package kittens

import "sort"

// StepAI executes ONE atomic AI decision (or resolves an expired Nope window) and returns
// (acted, error). Designed for paced client/server AI loops and headless fuzz simulations.
func (g *GameState) StepAI() (bool, error) {
	if g == nil || g.Phase == PhaseMatchOver {
		return false, nil
	}

	switch g.Phase {
	case PhaseNopeWindow:
		return g.stepAINopeWindow()

	case PhaseAwaitingFavorGive:
		if g.PendingFavor == nil {
			return false, nil
		}
		tIdx := g.playerIndexByID(g.PendingFavor.TargetID)
		if tIdx < 0 || !g.Players[tIdx].IsAI {
			return false, nil
		}
		return true, g.aiGiveFavor(tIdx)

	case PhaseAwaitingDefusePlace:
		idx := g.playerIndexByID(g.PendingBombActorID)
		if idx < 0 || !g.Players[idx].IsAI {
			return false, nil
		}
		return true, g.aiPlaceBomb(idx, false)

	case PhaseAwaitingImplodingPlace:
		idx := g.playerIndexByID(g.PendingBombActorID)
		if idx < 0 || !g.Players[idx].IsAI {
			return false, nil
		}
		return true, g.aiPlaceBomb(idx, true)

	case PhaseAwaitingAlterFuture:
		if g.CurrentPlayerIndex < 0 || !g.Players[g.CurrentPlayerIndex].IsAI {
			return false, nil
		}
		return true, g.aiCommitAlterFuture(g.CurrentPlayerIndex)

	case PhaseAwaitingBuryPlace:
		if g.CurrentPlayerIndex < 0 || !g.Players[g.CurrentPlayerIndex].IsAI {
			return false, nil
		}
		return true, g.aiPlaceBury(g.CurrentPlayerIndex)

	case PhaseWaitingTurn:
		if g.CurrentPlayerIndex < 0 || !g.Players[g.CurrentPlayerIndex].IsAI {
			return false, nil
		}
		return true, g.aiTakeTurn(g.CurrentPlayerIndex)
	}
	return false, nil
}

func (g *GameState) stepAINopeWindow() (bool, error) {
	pa := g.PendingAction
	if pa == nil {
		return false, nil
	}

	// Let one un-decided alive AI decide whether to Nope/Yup or pass_nope.
	for i := range g.Players {
		p := &g.Players[i]
		if !p.Alive || !p.IsAI || !g.canActorPassNope(p.ID) {
			continue
		}
		if g.canActorPlayNope(p.ID) && g.aiShouldNope(i, pa) {
			err := g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayNope})
			return true, err
		}
		err := g.ApplyAction(p.ID, ActionPayload{Action: ActionPassNope})
		return true, err
	}

	// If window expired (e.g. a human didn't click pass), resolve it cleanly.
	if g.nowMs() >= pa.DeadlineMs || g.allEligiblePassedNope() {
		g.resolvePendingAction()
		return true, nil
	}
	return false, nil
}

func (g *GameState) aiShouldNope(idx int, pa *PendingAction) bool {
	p := &g.Players[idx]
	// Don't burn Nope on already-cancelled opponent action unless we are the original actor wanting a Yup!
	currentlyCancelled := pa.NopeCount%2 == 1
	if currentlyCancelled {
		// Only original actor (on hard/medium) considers Yupping back a crucial Attack/Skip/Combo.
		if pa.ActorID != p.ID || p.AIDifficulty == AIEasy {
			return false
		}
		if pa.CardCode == CodeAttack || pa.CardCode == CodeTargetedAttack || pa.CardCode == CodeSuperSkip || pa.CardCode == CodeCatomicBomb {
			return p.AIDifficulty == AIHard || g.RNG.Intn(100) < 55
		}
		return false
	}

	// Action is currently LIVE (even nopeCount); decide whether to cancel it!
	threatScore := 0
	isTargeted := pa.TargetPlayerID == p.ID
	nextIdx := g.nextAliveIndex(g.playerIndexByID(pa.ActorID), g.Direction)
	isNextVictim := nextIdx == idx

	switch {
	case pa.CardCode == CodeTargetedAttack && isTargeted:
		threatScore = 85
	case pa.CardCode == CodeAttack && isNextVictim:
		threatScore = 75
	case pa.CardCode == CodeCatomicBomb && isNextVictim:
		threatScore = 95
	case pa.CardCode == CodeCurseCatButt && isTargeted:
		threatScore = 70
	case pa.CardCode == CodeFavor && isTargeted:
		threatScore = 60
	case pa.ComboKind == ComboTriple && isTargeted && pa.RequestedCode == CodeDefuse:
		threatScore = 90
	case pa.ComboKind == ComboPair && isTargeted && len(p.Hand) <= 3:
		threatScore = 70
	case pa.ComboKind == ComboFive:
		threatScore = 55
	}

	if threatScore == 0 {
		return false
	}
	switch p.AIDifficulty {
	case AIEasy:
		return threatScore >= 85 && g.RNG.Intn(100) < 35
	case AIMedium:
		return g.RNG.Intn(100) < threatScore-15
	default:
		return g.RNG.Intn(100) < threatScore
	}
}

func (g *GameState) aiGiveFavor(idx int) error {
	p := &g.Players[idx]
	if len(p.Hand) == 0 {
		return ErrCardNotInHand
	}
	if p.IsBlind {
		return g.ApplyAction(p.ID, ActionPayload{
			Action: ActionGiveFavorCard,
			CardID: "blind_0",
		})
	}
	// Pick least valuable card (or Exploding Kitten trap on Hard if holding one via Streaking!).
	bestIdx := 0
	bestPriority := 999
	for i, c := range p.Hand {
		prio := aiCardKeepValue(c.Code)
		// Tactical bomb gift: on Hard, handing over a held Exploding Kitten can KO the requester!
		if c.Code == CodeExplodingKitten && p.AIDifficulty == AIHard {
			prio = -100
		}
		if prio < bestPriority {
			bestPriority = prio
			bestIdx = i
		}
	}
	return g.ApplyAction(p.ID, ActionPayload{
		Action: ActionGiveFavorCard,
		CardID: p.Hand[bestIdx].ID,
	})
}

func aiCardKeepValue(code CardCode) int {
	switch code {
	case CodeTacocat, CodeCatermelon, CodeHairyPotato, CodeBeardCat, CodeRainbowRalph:
		return 10
	case CodeFeralCat:
		return 20
	case CodeSwapTopBottom, CodeShuffle:
		return 30
	case CodeSeeFuture, CodeFavor, CodeCurseCatButt:
		return 40
	case CodeAlterFuture, CodeBury, CodeDrawBottom:
		return 50
	case CodeSkip, CodeReverse:
		return 60
	case CodeAttack, CodeTargetedAttack, CodeSuperSkip, CodeCatomicBomb:
		return 75
	case CodeNope:
		return 85
	case CodeStreakingKitten:
		return 95
	case CodeDefuse:
		return 100
	default:
		return 50
	}
}

func (g *GameState) aiPlaceBomb(idx int, isImploding bool) error {
	p := &g.Players[idx]
	maxIdx := len(g.DrawPile)
	insertIdx := 0

	switch p.AIDifficulty {
	case AIEasy:
		insertIdx = g.RNG.Intn(maxIdx + 1)
	case AIMedium:
		if maxIdx == 0 {
			insertIdx = 0
		} else if g.TurnsRemaining > 1 && g.PendingBombEndsTurn {
			// Still have another turn to draw! Bury deeper than our remaining draws.
			insertIdx = g.TurnsRemaining
			if insertIdx > maxIdx {
				insertIdx = maxIdx
			}
		} else {
			// Put at top (0) or second (1) to ambush the next player!
			choices := 2
			if maxIdx < 1 {
				choices = 1
			}
			insertIdx = g.RNG.Intn(choices)
		}
	default: // Hard
		if g.TurnsRemaining > 1 && g.PendingBombEndsTurn {
			// Don't draw our own bomb on the next stacked turn!
			insertIdx = g.TurnsRemaining
			if insertIdx > maxIdx {
				insertIdx = maxIdx
			}
		} else if isImploding && maxIdx >= 1 {
			// Face-up Imploding Kitten at index 0 warns next player; index 1 catches them off-guard if they skip/draw!
			if g.RNG.Intn(100) < 65 {
				insertIdx = 1
			} else {
				insertIdx = 0
			}
		} else {
			insertIdx = 0
		}
	}

	act := ActionPlaceBomb
	if isImploding {
		act = ActionPlaceImploding
	}
	return g.ApplyAction(p.ID, ActionPayload{
		Action:      act,
		InsertIndex: &insertIdx,
	})
}

func (g *GameState) aiCommitAlterFuture(idx int) error {
	p := &g.Players[idx]
	k := 3
	if len(g.DrawPile) < k {
		k = len(g.DrawPile)
	}
	top := make([]Card, k)
	copy(top, g.DrawPile[:k])

	// Push hazards away from index 0 (unless Hard AI plans to immediately Attack/Skip next!).
	hasEscape := g.playerHasCode(idx, CodeSkip) || g.playerHasCode(idx, CodeSuperSkip) ||
		g.playerHasCode(idx, CodeAttack) || g.playerHasCode(idx, CodeTargetedAttack) ||
		g.playerHasCode(idx, CodeReverse) || g.playerHasCode(idx, CodeDrawBottom)

	sort.SliceStable(top, func(i, j int) bool {
		hi := IsHazardCard(top[i].Code)
		hj := IsHazardCard(top[j].Code)
		if p.AIDifficulty == AIHard && hasEscape && g.TurnsRemaining == 1 {
			// Put hazard on top so we can Attack/Skip it onto next player!
			if hi != hj {
				return hi
			}
		} else {
			// Push hazard as deep as possible among top 3.
			if hi != hj {
				return !hi
			}
		}
		return aiCardKeepValue(top[i].Code) > aiCardKeepValue(top[j].Code)
	})

	ids := make([]string, k)
	for i := range top {
		ids[i] = top[i].ID
	}
	return g.ApplyAction(p.ID, ActionPayload{
		Action:         ActionCommitAlterFuture,
		OrderedCardIDs: ids,
	})
}

func (g *GameState) aiPlaceBury(idx int) error {
	p := &g.Players[idx]
	maxIdx := len(g.DrawPile)
	insertIdx := maxIdx
	if g.PendingBuryCard != nil && aiCardKeepValue(g.PendingBuryCard.Code) >= 60 {
		// Keep great cards near bottom so opponent doesn't draw them right away.
		insertIdx = maxIdx
	} else if maxIdx > 0 {
		insertIdx = g.RNG.Intn(maxIdx + 1)
	}
	return g.ApplyAction(p.ID, ActionPayload{
		Action:      ActionPlaceBury,
		InsertIndex: &insertIdx,
	})
}

func (g *GameState) aiPickStrongestOpponent(actorID string, requireCards bool) string {
	bestID := ""
	bestCards := -1
	for i := range g.Players {
		op := &g.Players[i]
		if !op.Alive || op.ID == actorID {
			continue
		}
		if requireCards && len(op.Hand) == 0 {
			continue
		}
		if len(op.Hand) > bestCards {
			bestCards = len(op.Hand)
			bestID = op.ID
		}
	}
	return bestID
}

func (g *GameState) aiTakeTurn(idx int) error {
	p := &g.Players[idx]

	// If cursed blind, just draw safely to remove the curse (unless desperate).
	if p.IsBlind {
		return g.ApplyAction(p.ID, ActionPayload{Action: ActionDrawCard})
	}

	bombChance := 0.0
	if len(g.DrawPile) > 0 {
		bombChance = float64(g.countHazardsInDrawPile()) / float64(len(g.DrawPile))
	}

	knownTopHazard := false
	if len(g.DrawPile) > 0 && g.DrawPile[0].Code == CodeImplodingKitten && g.DrawPile[0].FaceUp {
		knownTopHazard = true
	}
	if g.PeekOwnerID == p.ID && len(g.PrivatePeekCards) > 0 && IsHazardCard(g.PrivatePeekCards[0].Code) {
		knownTopHazard = true
	}
	knownTopSafe := g.PeekOwnerID == p.ID && len(g.PrivatePeekCards) > 0 && !IsHazardCard(g.PrivatePeekCards[0].Code)
	if g.aiKnownOwnerID == p.ID {
		if g.aiKnownTopHazard {
			knownTopHazard = true
			knownTopSafe = false
		} else {
			knownTopSafe = true
		}
	}

	// 1. If we don't know top card and bomb risk >= 20% (or stacked turns), play See/Alter Future first!
	if !knownTopHazard && !knownTopSafe && (bombChance >= 0.20 || g.TurnsRemaining > 1) {
		if cIdx := g.findCardCodeInHand(idx, CodeAlterFuture); cIdx >= 0 && len(g.DrawPile) >= 2 && p.AIDifficulty != AIEasy {
			return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
		}
		if cIdx := g.findCardCodeInHand(idx, CodeSeeFuture); cIdx >= 0 && len(g.DrawPile) >= 1 {
			return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
		}
	}

	// 2. Opportunistic Combos & utility actions (when hand is healthy and top isn't known safe draw).
	if p.AIDifficulty != AIEasy {
		// 5-card combo to recover a Defuse from discardPile!
		if fiveIDs := FindFiveCandidate(p.Hand); len(fiveIDs) == 5 {
			for _, dc := range g.DiscardPile {
				if dc.Code == CodeDefuse {
					return g.ApplyAction(p.ID, ActionPayload{
						Action:        ActionPlayCombo,
						ComboKind:     ComboFive,
						CardIDs:       fiveIDs,
						DiscardCardID: dc.ID,
					})
				}
			}
		}
		// 3-card combo to steal Defuse from strongest opponent!
		if tripleIDs := FindTripleCandidate(p.Hand); len(tripleIDs) == 3 {
			if target := g.aiPickStrongestOpponent(p.ID, true); target != "" {
				return g.ApplyAction(p.ID, ActionPayload{
					Action:         ActionPlayCombo,
					ComboKind:      ComboTriple,
					CardIDs:        tripleIDs,
					TargetPlayerID: target,
					RequestedCode:  CodeDefuse,
				})
			}
		}
		// 2-card pair combo!
		if pairIDs := FindPairCandidate(p.Hand); len(pairIDs) == 2 {
			if target := g.aiPickStrongestOpponent(p.ID, true); target != "" && g.RNG.Intn(100) < 65 {
				return g.ApplyAction(p.ID, ActionPayload{
					Action:         ActionPlayCombo,
					ComboKind:      ComboPair,
					CardIDs:        pairIDs,
					TargetPlayerID: target,
				})
			}
		}
		// Curse of the Cat Butt on uncursed opponent.
		if cIdx := g.findCardCodeInHand(idx, CodeCurseCatButt); cIdx >= 0 && g.RNG.Intn(100) < 55 {
			for i := range g.Players {
				op := &g.Players[i]
				if op.Alive && op.ID != p.ID && !op.IsBlind && len(op.Hand) >= 2 {
					return g.ApplyAction(p.ID, ActionPayload{
						Action:         ActionPlayCard,
						CardID:         p.Hand[cIdx].ID,
						TargetPlayerID: op.ID,
					})
				}
			}
		}
		// Favor if low on cards or missing Defuse.
		if cIdx := g.findCardCodeInHand(idx, CodeFavor); cIdx >= 0 && (!g.playerHasCode(idx, CodeDefuse) || len(p.Hand) <= 4) {
			if target := g.aiPickStrongestOpponent(p.ID, true); target != "" {
				return g.ApplyAction(p.ID, ActionPayload{
					Action:         ActionPlayCard,
					CardID:         p.Hand[cIdx].ID,
					TargetPlayerID: target,
				})
			}
		}
	}

	// 3. Avoid drawing if top is a KNOWN hazard OR bomb risk >= 45% (or stacked turns >= 2).
	avoidThreshold := 0.45
	if p.AIDifficulty == AIHard {
		avoidThreshold = 0.35
	} else if p.AIDifficulty == AIEasy {
		avoidThreshold = 0.65
	}
	if knownTopHazard || (!knownTopSafe && (bombChance >= avoidThreshold || g.TurnsRemaining >= 2)) {
		if g.TurnsRemaining >= 2 {
			if cIdx := g.findCardCodeInHand(idx, CodeSuperSkip); cIdx >= 0 {
				return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
			}
		}
		// Aggressive Attack / Targeted Attack to weaponize a known top bomb!
		if cIdx := g.findCardCodeInHand(idx, CodeTargetedAttack); cIdx >= 0 {
			if target := g.aiPickStrongestOpponent(p.ID, false); target != "" {
				return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID, TargetPlayerID: target})
			}
		}
		if cIdx := g.findCardCodeInHand(idx, CodeAttack); cIdx >= 0 {
			return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
		}
		if cIdx := g.findCardCodeInHand(idx, CodeSuperSkip); cIdx >= 0 {
			return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
		}
		if cIdx := g.findCardCodeInHand(idx, CodeSkip); cIdx >= 0 {
			return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
		}
		if cIdx := g.findCardCodeInHand(idx, CodeReverse); cIdx >= 0 {
			return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
		}
		if cIdx := g.findCardCodeInHand(idx, CodeDrawBottom); cIdx >= 0 {
			return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
		}
		if cIdx := g.findCardCodeInHand(idx, CodeCatomicBomb); cIdx >= 0 {
			return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
		}
		if knownTopHazard {
			if cIdx := g.findCardCodeInHand(idx, CodeSwapTopBottom); cIdx >= 0 && len(g.DrawPile) >= 2 {
				return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
			}
			if cIdx := g.findCardCodeInHand(idx, CodeShuffle); cIdx >= 0 {
				return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
			}
		}
		if !knownTopHazard {
			if cIdx := g.findCardCodeInHand(idx, CodeBury); cIdx >= 0 && len(g.DrawPile) >= 1 {
				return g.ApplyAction(p.ID, ActionPayload{Action: ActionPlayCard, CardID: p.Hand[cIdx].ID})
			}
		}
	}

	// 4. Default: draw from top of DrawPile to end turn!
	return g.ApplyAction(p.ID, ActionPayload{Action: ActionDrawCard})
}
