package kittens

import (
	"fmt"
	"strings"
)

func comboLabelVI(kind ComboKind) string {
	switch kind {
	case ComboPair:
		return "Combo Đôi (x2)"
	case ComboTriple:
		return "Combo Ba (x3)"
	case ComboFive:
		return "Combo Ngũ Sắc (x5)"
	default:
		return "Combo"
	}
}

func comboCalloutLabel(kind ComboKind) string {
	switch kind {
	case ComboPair:
		return "COMBO x2!"
	case ComboTriple:
		return "COMBO x3!"
	case ComboFive:
		return "COMBO x5!"
	default:
		return "COMBO!"
	}
}

// ValidatePairCombo checks whether 2 cards form a legal 2-of-a-kind Exploding Kittens combo.
func ValidatePairCombo(cards []Card) bool {
	if len(cards) != 2 {
		return false
	}
	a, b := cards[0], cards[1]
	if IsHazardCard(a.Code) || IsHazardCard(b.Code) {
		return false
	}
	if a.Code == b.Code {
		return true
	}
	if (a.Code == CodeFeralCat && IsCatCard(b.Code)) || (b.Code == CodeFeralCat && IsCatCard(a.Code)) {
		return true
	}
	return false
}

// ValidateTripleCombo checks whether 3 cards form a legal 3-of-a-kind Exploding Kittens combo.
func ValidateTripleCombo(cards []Card) bool {
	if len(cards) != 3 {
		return false
	}
	var baseCode CardCode
	hasFeral := false
	for _, c := range cards {
		if IsHazardCard(c.Code) {
			return false
		}
		if c.Code == CodeFeralCat {
			hasFeral = true
			continue
		}
		if baseCode == "" {
			baseCode = c.Code
		} else if c.Code != baseCode {
			return false
		}
	}
	// If any Feral Cat is used as wildcard, the non-feral cards must be Cat cards (or all 3 Feral Cats).
	if hasFeral && baseCode != "" && !IsCatCard(baseCode) {
		return false
	}
	return true
}

// ValidateFiveCombo checks whether 5 cards all have distinct non-hazard codes.
func ValidateFiveCombo(cards []Card) bool {
	if len(cards) != 5 {
		return false
	}
	seen := make(map[CardCode]bool, 5)
	for _, c := range cards {
		if IsHazardCard(c.Code) {
			return false
		}
		if seen[c.Code] {
			return false
		}
		seen[c.Code] = true
	}
	return true
}

func (g *GameState) applyPlayCombo(actorID string, payload ActionPayload) error {
	if g.Phase != PhaseWaitingTurn {
		return ErrInvalidPhase
	}
	actorIdx := g.playerIndexByID(actorID)
	if actorIdx < 0 || !g.Players[actorIdx].Alive {
		return ErrPlayerEliminated
	}
	if actorIdx != g.CurrentPlayerIndex {
		return ErrNotYourTurn
	}
	p := &g.Players[actorIdx]
	if p.IsBlind {
		return ErrInvalidCombo
	}

	// Resolve unique cards from actor's hand.
	selected := make([]Card, 0, len(payload.CardIDs))
	seenID := make(map[string]bool, len(payload.CardIDs))
	for _, cid := range payload.CardIDs {
		cid = strings.TrimSpace(cid)
		if cid == "" || seenID[cid] {
			return ErrInvalidCombo
		}
		hIdx := g.findCardInHand(actorIdx, cid)
		if hIdx < 0 {
			return ErrCardNotInHand
		}
		c := p.Hand[hIdx]
		// Prevent voluntarily discarding Streaking Kitten while holding an Exploding Kitten.
		if c.Code == CodeStreakingKitten && g.playerHasCode(actorIdx, CodeExplodingKitten) {
			return ErrInvalidCombo
		}
		seenID[cid] = true
		selected = append(selected, c)
	}

	targetID := strings.TrimSpace(payload.TargetPlayerID)
	reqCode := CardCode(strings.ToLower(strings.TrimSpace(string(payload.RequestedCode))))
	discardID := strings.TrimSpace(payload.DiscardCardID)
	paKind := ""

	switch payload.ComboKind {
	case ComboPair:
		if !ValidatePairCombo(selected) {
			return ErrInvalidCombo
		}
		if !g.isValidOpponentTarget(actorID, targetID, true) {
			return ErrInvalidTarget
		}
		paKind = "combo_pair"

	case ComboTriple:
		if !ValidateTripleCombo(selected) {
			return ErrInvalidCombo
		}
		if !g.isValidOpponentTarget(actorID, targetID, true) {
			return ErrInvalidTarget
		}
		if !IsValidCardCode(reqCode) || reqCode == CodeBlind {
			return ErrInvalidCombo
		}
		paKind = "combo_triple"

	case ComboFive:
		if !ValidateFiveCombo(selected) {
			return ErrInvalidCombo
		}
		if discardID == "" {
			return ErrInvalidCombo
		}
		foundDiscard := false
		for _, dc := range g.DiscardPile {
			if dc.ID == discardID {
				if IsHazardCard(dc.Code) {
					return ErrInvalidCombo
				}
				foundDiscard = true
				break
			}
		}
		if !foundDiscard {
			return ErrInvalidCombo
		}
		paKind = "combo_five"

	default:
		return ErrInvalidCombo
	}

	// Remove all selected cards from actor's hand into DiscardPile.
	for _, c := range selected {
		hIdx := g.findCardInHand(actorIdx, c.ID)
		if hIdx >= 0 {
			removed := removeCardAt(&p.Hand, hIdx)
			g.DiscardPile = append(g.DiscardPile, removed)
		}
	}

	ids := make([]string, len(selected))
	for i, c := range selected {
		ids[i] = c.ID
	}

	g.enterNopeWindow(&PendingAction{
		Kind:           paKind,
		ActorID:        actorID,
		LastActorID:    actorID,
		CardIDs:        ids,
		ComboKind:      payload.ComboKind,
		TargetPlayerID: targetID,
		RequestedCode:  reqCode,
		DiscardCardID:  discardID,
		NopeChain:      []NopeStep{},
		PassedActorIDs: []string{},
		DeadlineMs:     g.nowMs() + int64(g.NopeWindowMs),
	})
	return nil
}

func (g *GameState) executeCombo(actorIdx int, pa *PendingAction) {
	if actorIdx < 0 || !g.Players[actorIdx].Alive {
		return
	}
	p := &g.Players[actorIdx]
	p.CombosPlayed++
	g.emitCallout("combo", comboCalloutLabel(pa.ComboKind), "amber", p.ID)

	switch pa.ComboKind {
	case ComboPair:
		tIdx := g.playerIndexByID(pa.TargetPlayerID)
		if tIdx < 0 || !g.Players[tIdx].Alive || len(g.Players[tIdx].Hand) == 0 {
			g.appendLog(p.ID, p.DisplayName, "combo_miss", "", pa.TargetPlayerID, fmt.Sprintf("%s dùng Combo Đôi nhưng mục tiêu không còn lá bài nào.", p.DisplayName))
			return
		}
		stealIdx := g.RNG.Intn(len(g.Players[tIdx].Hand))
		stolen := removeCardAt(&g.Players[tIdx].Hand, stealIdx)
		g.appendLog(p.ID, p.DisplayName, "combo_pair", "", g.Players[tIdx].ID, fmt.Sprintf("%s kích hoạt Combo Đôi và rút trộm 1 lá bài từ %s!", p.DisplayName, g.Players[tIdx].DisplayName))
		g.transferCardToPlayer(tIdx, actorIdx, stolen)

	case ComboTriple:
		tIdx := g.playerIndexByID(pa.TargetPlayerID)
		if tIdx < 0 || !g.Players[tIdx].Alive {
			return
		}
		foundIdx := g.findCardCodeInHand(tIdx, pa.RequestedCode)
		if foundIdx < 0 {
			g.appendLog(p.ID, p.DisplayName, "combo_triple_miss", pa.RequestedCode, g.Players[tIdx].ID, fmt.Sprintf("%s dùng Combo Ba đòi lá %s nhưng %s không có!", p.DisplayName, CardNameVI(pa.RequestedCode), g.Players[tIdx].DisplayName))
			return
		}
		stolen := removeCardAt(&g.Players[tIdx].Hand, foundIdx)
		g.appendLog(p.ID, p.DisplayName, "combo_triple_hit", pa.RequestedCode, g.Players[tIdx].ID, fmt.Sprintf("%s dùng Combo Ba cướp thành công lá %s từ %s!", p.DisplayName, CardNameVI(pa.RequestedCode), g.Players[tIdx].DisplayName))
		g.transferCardToPlayer(tIdx, actorIdx, stolen)

	case ComboFive:
		pickIdx := -1
		for i, dc := range g.DiscardPile {
			if dc.ID == pa.DiscardCardID && !IsHazardCard(dc.Code) {
				pickIdx = i
				break
			}
		}
		if pickIdx < 0 {
			g.appendLog(p.ID, p.DisplayName, "combo_five_miss", "", "", fmt.Sprintf("%s dùng Combo Ngũ Sắc nhưng lá chọn không còn trong chồng bỏ.", p.DisplayName))
			return
		}
		picked := removeCardAt(&g.DiscardPile, pickIdx)
		p.Hand = append(p.Hand, picked)
		g.appendLog(p.ID, p.DisplayName, "combo_five", picked.Code, "", fmt.Sprintf("%s dùng Combo Ngũ Sắc lấy lại lá %s từ chồng bỏ!", p.DisplayName, CardNameVI(picked.Code)))
	}
}

// FindPairCandidate returns a pair of card IDs suitable for a 2-of-a-kind combo (preferring Cat cards).
func FindPairCandidate(hand []Card) []string {
	// 1. Prefer pairing 2 identical Cat cards first.
	byCat := make(map[CardCode][]string)
	var ferals []string
	for _, c := range hand {
		if c.Code == CodeFeralCat {
			ferals = append(ferals, c.ID)
			continue
		}
		if IsCatCard(c.Code) {
			byCat[c.Code] = append(byCat[c.Code], c.ID)
		}
	}
	for _, ids := range byCat {
		if len(ids) >= 2 {
			return []string{ids[0], ids[1]}
		}
	}
	// 2. Pair a Cat card + Feral Cat.
	if len(ferals) >= 1 {
		for _, ids := range byCat {
			if len(ids) >= 1 {
				return []string{ids[0], ferals[0]}
			}
		}
	}
	if len(ferals) >= 2 {
		return []string{ferals[0], ferals[1]}
	}
	return nil
}

// FindTripleCandidate returns 3 Cat card IDs (with optional Feral Cat wildcards) for a 3-of-a-kind combo.
func FindTripleCandidate(hand []Card) []string {
	byCat := make(map[CardCode][]string)
	var ferals []string
	for _, c := range hand {
		if c.Code == CodeFeralCat {
			ferals = append(ferals, c.ID)
			continue
		}
		if IsCatCard(c.Code) {
			byCat[c.Code] = append(byCat[c.Code], c.ID)
		}
	}
	for _, ids := range byCat {
		if len(ids) >= 3 {
			return []string{ids[0], ids[1], ids[2]}
		}
		if len(ids)+len(ferals) >= 3 {
			out := append([]string{}, ids...)
			need := 3 - len(out)
			out = append(out, ferals[:need]...)
			return out
		}
	}
	if len(ferals) >= 3 {
		return []string{ferals[0], ferals[1], ferals[2]}
	}
	return nil
}

// FindFiveCandidate returns 5 distinct low-value non-hazard card IDs (avoiding Defuse/Nope/Streaking).
func FindFiveCandidate(hand []Card) []string {
	seen := make(map[CardCode]bool)
	var out []string
	// Pass 1: Cat cards and low-priority actions.
	for _, c := range hand {
		if IsHazardCard(c.Code) || c.Code == CodeDefuse || c.Code == CodeNope || c.Code == CodeStreakingKitten {
			continue
		}
		if !seen[c.Code] {
			seen[c.Code] = true
			out = append(out, c.ID)
			if len(out) == 5 {
				return out
			}
		}
	}
	return nil
}
