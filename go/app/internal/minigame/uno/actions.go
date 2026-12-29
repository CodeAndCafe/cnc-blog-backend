package uno

import (
	"fmt"
	"strings"
)

// ApplyAction validates and applies one player action to g.
func (g *GameState) ApplyAction(actorID string, action ActionPayload) error {
	actorIdx := g.playerIndexByID(actorID)
	if actorIdx < 0 {
		return ErrInvalidAction
	}

	act := ActionType(strings.ToLower(strings.TrimSpace(string(action.Action))))
	if act == ActionSendEmote {
		return g.applySendEmote(actorIdx, action.EmoteID)
	}

	if g.Phase == PhaseMatchOver {
		return ErrGameAlreadyOver
	}

	if act == ActionNextRound {
		if g.Phase != PhaseRoundOver {
			return ErrInvalidPhase
		}
		g.RoundNumber++
		g.TurnNumber++
		g.dealRound()
		return nil
	}

	if g.Phase == PhaseRoundOver {
		return ErrInvalidPhase
	}

	if g.Players[actorIdx].Eliminated {
		return ErrInvalidAction
	}

	switch act {
	case ActionCallUno:
		return g.applyCallUno(actorIdx)
	case ActionCatchUno:
		return g.applyCatchUno(actorIdx, action.TargetPlayerID)
	case ActionJumpIn:
		return g.applyJumpIn(actorIdx, action)
	case ActionPlayCard:
		return g.applyPlayCard(actorIdx, action.CardID, action.ChosenColor, action.SwapTargetID)
	case ActionSelectColor:
		return g.applySelectColor(actorIdx, action.ChosenColor)
	case ActionDrawCard:
		return g.applyDrawCard(actorIdx)
	case ActionPlayDrawnCard:
		return g.applyPlayDrawnCard(actorIdx, action.ChosenColor, action.SwapTargetID)
	case ActionKeepAndPass:
		return g.applyKeepAndPass(actorIdx)
	case ActionChallengeWild4:
		return g.applyChallengeWild4(actorIdx)
	case ActionAcceptDraw4:
		return g.applyAcceptDraw4(actorIdx)
	case ActionSelectSwapTarget:
		return g.applySelectSwapTarget(actorIdx, action.SwapTargetID)
	default:
		return ErrInvalidAction
	}
}

func (g *GameState) applySendEmote(actorIdx int, emote EmoteID) error {
	e := EmoteID(strings.ToLower(strings.TrimSpace(string(emote))))
	if !IsValidEmoteID(e) {
		return ErrInvalidAction
	}
	nowMs := g.nowMs()
	g.EmoteSeq++
	g.LastEmote = &EmoteEvent{
		Seq:         g.EmoteSeq,
		ActorID:     g.Players[actorIdx].ID,
		PlayerID:    g.Players[actorIdx].ID,
		DisplayName: g.Players[actorIdx].DisplayName,
		EmoteID:     e,
		SentAtMs:    nowMs,
		TimestampMs: nowMs,
	}
	return nil
}

func (g *GameState) applyCallUno(actorIdx int) error {
	p := &g.Players[actorIdx]
	if actorIdx == g.CurrentPlayerIndex && len(p.Hand) == 2 && (g.Phase == PhaseWaitingTurn || g.Phase == PhaseAwaitingDrawnDecision) {
		if !p.UnoPreArmed {
			p.UnoPreArmed = true
			p.UnoCallsCount++
			g.appendLog(ActionLogEntry{
				ActorID: p.ID,
				Kind:    "call_uno",
				Text:    fmt.Sprintf("%s hô UNO!", p.DisplayName),
			})
			g.setCallout("uno", "UNO!!", g.ActiveColor, p.ID)
		}
		return nil
	}
	if len(p.Hand) == 1 && p.UnoVulnerable {
		p.UnoVulnerable = false
		p.UnoExposedAtMs = 0
		p.UnoCalled = true
		p.UnoCallsCount++
		g.appendLog(ActionLogEntry{
			ActorID: p.ID,
			Kind:    "call_uno",
			Text:    fmt.Sprintf("%s kịp hô UNO!", p.DisplayName),
		})
		g.setCallout("uno", "UNO!!", g.ActiveColor, p.ID)
		return nil
	}
	return ErrInvalidAction
}

func (g *GameState) applyCatchUno(callerIdx int, targetID string) error {
	targetIdx := g.playerIndexByID(targetID)
	if targetIdx < 0 || targetIdx == callerIdx || g.Players[targetIdx].Eliminated {
		return ErrInvalidTarget
	}
	target := &g.Players[targetIdx]
	if !target.UnoVulnerable || len(target.Hand) != 1 {
		return ErrUnoNotVulnerable
	}
	if g.nowMs()-target.UnoExposedAtMs < UnoCatchGraceMs {
		return ErrUnoGracePeriod
	}

	target.UnoVulnerable = false
	target.UnoExposedAtMs = 0
	g.Players[callerIdx].UnoCatches++
	g.LastMercyAttackerID = g.Players[callerIdx].ID

	drawn, _, _ := g.drawCardsForPlayer(targetIdx, 2)
	g.appendLog(ActionLogEntry{
		ActorID:  g.Players[callerIdx].ID,
		TargetID: target.ID,
		Kind:     "catch_uno",
		Count:    len(drawn),
		Text:     fmt.Sprintf("%s bắt lỗi quên hô UNO của %s (+%d lá)!", g.Players[callerIdx].DisplayName, target.DisplayName, len(drawn)),
	})
	g.setCallout("catch_uno", "CATCH UNO +2!", g.ActiveColor, g.Players[callerIdx].ID)
	return nil
}

func (g *GameState) applyJumpIn(actorIdx int, action ActionPayload) error {
	if !g.Rules.JumpIn || g.Phase != PhaseWaitingTurn || g.PendingDrawCount > 0 {
		return ErrInvalidPhase
	}
	if action.ExpectedDiscardVersion != g.DiscardVersion {
		return ErrStaleDiscardVersion
	}
	if actorIdx == g.CurrentPlayerIndex {
		return ErrInvalidAction
	}
	card, ok := findCardInHand(g.Players[actorIdx].Hand, action.CardID)
	if !ok {
		return ErrCardNotInHand
	}
	if !g.CanJumpIn(actorIdx, card) {
		return ErrCardNotPlayable
	}

	g.CurrentPlayerIndex = actorIdx
	g.appendLog(ActionLogEntry{
		ActorID: g.Players[actorIdx].ID,
		Kind:    "jump_in",
		Card:    &card,
		Text:    fmt.Sprintf("%s nhảy cóc đánh %s!", g.Players[actorIdx].DisplayName, FormatCardNameVi(card)),
	})
	g.setCallout("jump_in", "JUMP-IN!", card.Color, g.Players[actorIdx].ID)
	return g.applyPlayCard(actorIdx, action.CardID, action.ChosenColor, action.SwapTargetID)
}

func (g *GameState) applyPlayCard(actorIdx int, cardID string, chosenColor Color, swapTargetID string) error {
	p := &g.Players[actorIdx]
	cardPos := -1
	for i, c := range p.Hand {
		if c.ID == cardID {
			cardPos = i
			break
		}
	}
	if cardPos < 0 {
		return ErrCardNotInHand
	}
	card := p.Hand[cardPos]

	if g.Phase == PhaseAwaitingChallenge {
		if g.PendingChallenge == nil || p.ID != g.PendingChallenge.ChallengerID {
			return ErrNotYourTurn
		}
		if !g.CanPlayCard(actorIdx, card) {
			return ErrCardNotPlayable
		}
		g.PendingChallenge = nil
		g.Phase = PhaseWaitingTurn
		g.CurrentPlayerIndex = actorIdx
	} else if g.Phase == PhaseWaitingTurn {
		if actorIdx != g.CurrentPlayerIndex {
			return ErrNotYourTurn
		}
		if !g.CanPlayCard(actorIdx, card) {
			return ErrCardNotPlayable
		}
	} else {
		return ErrInvalidPhase
	}

	if card.Color == ColorWild && chosenColor != "" && !IsValidPlayableColor(chosenColor) {
		return ErrInvalidColor
	}

	if g.Rules.SevenZeroSwap && card.Code == Code7 && swapTargetID != "" && len(p.Hand) > 1 {
		tIdx := g.playerIndexByID(swapTargetID)
		if tIdx < 0 || tIdx == actorIdx || g.Players[tIdx].Eliminated {
			return ErrInvalidTarget
		}
	}

	g.closeOtherUnoWindows(p.ID)
	g.LastChallengeResult = nil

	prevActiveColor := g.ActiveColor
	pendingDrawBeforePlay := g.PendingDrawCount
	var matchingCard *Card
	for _, hc := range p.Hand {
		if hc.Color != ColorWild && hc.Color == prevActiveColor {
			cp := hc
			matchingCard = &cp
			break
		}
	}

	p.Hand = append(p.Hand[:cardPos], p.Hand[cardPos+1:]...)
	p.CardsPlayed++
	g.ConsecutiveNoPlayTurns = 0
	g.TurnNumber++

	extraDiscarded := 0
	if card.Code == CodeDiscardAll {
		remaining := make([]Card, 0, len(p.Hand))
		for _, hc := range p.Hand {
			if hc.Color == card.Color {
				g.DiscardPile = append(g.DiscardPile, hc)
				extraDiscarded++
			} else {
				remaining = append(remaining, hc)
			}
		}
		p.Hand = remaining
		p.CardsPlayed += extraDiscarded
	}

	g.DiscardPile = append(g.DiscardPile, card)
	g.DiscardVersion++
	g.syncPostPlayUnoState(actorIdx)

	cardCopy := card
	g.appendLog(ActionLogEntry{
		ActorID: p.ID,
		Kind:    "play_card",
		Card:    &cardCopy,
		Count:   1 + extraDiscarded,
		Text:    fmt.Sprintf("%s đánh lá %s", p.DisplayName, FormatCardNameVi(card)),
	})
	if card.Code == CodeDiscardAll {
		g.setCallout("discard_all", fmt.Sprintf("DISCARD ALL (%d)!", 1+extraDiscarded), card.Color, p.ID)
	}

	if card.Color == ColorWild {
		needsChallenge := card.Code == CodeWD4 && g.Rules.Wild4Challenge && pendingDrawBeforePlay == 0
		if chosenColor == "" && (len(p.Hand) > 0 || needsChallenge) {
			g.PendingWild = &PendingWildContext{
				ActorID:               p.ID,
				Card:                  card,
				PendingDrawBeforePlay: pendingDrawBeforePlay,
				HadMatchingColor:      matchingCard != nil,
				MatchingColorCard:     matchingCard,
				ActiveColorBeforePlay: prevActiveColor,
			}
			g.Phase = PhaseAwaitingColor
			g.CurrentPlayerIndex = actorIdx
			g.setCallout("wild", "WILD!", ColorWild, p.ID)
			return nil
		}
		if IsValidPlayableColor(chosenColor) {
			g.ActiveColor = chosenColor
		}
	} else {
		g.ActiveColor = card.Color
	}

	return g.resolvePlayedCard(actorIdx, card, pendingDrawBeforePlay, matchingCard, prevActiveColor, swapTargetID)
}

func (g *GameState) applySelectColor(actorIdx int, chosenColor Color) error {
	if g.Phase != PhaseAwaitingColor {
		return ErrInvalidPhase
	}
	if actorIdx != g.CurrentPlayerIndex {
		return ErrNotYourTurn
	}
	if !IsValidPlayableColor(chosenColor) {
		return ErrInvalidColor
	}

	g.ActiveColor = chosenColor
	g.appendLog(ActionLogEntry{
		ActorID: g.Players[actorIdx].ID,
		Kind:    "select_color",
		Color:   chosenColor,
		Text:    fmt.Sprintf("%s chọn màu %s", g.Players[actorIdx].DisplayName, FormatColorNameVi(chosenColor)),
	})
	g.setCallout("wild", "WILD!", chosenColor, g.Players[actorIdx].ID)

	if g.OpeningWildPending {
		g.OpeningWildPending = false
		g.Phase = PhaseWaitingTurn
		g.CurrentPlayerIndex = actorIdx
		return nil
	}

	pw := g.PendingWild
	g.PendingWild = nil
	if pw == nil {
		g.Phase = PhaseWaitingTurn
		g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		return nil
	}

	return g.resolvePlayedCard(actorIdx, pw.Card, pw.PendingDrawBeforePlay, pw.MatchingColorCard, pw.ActiveColorBeforePlay, "")
}

func (g *GameState) resolvePlayedCard(
	actorIdx int,
	card Card,
	pendingDrawBeforePlay int,
	matchingCard *Card,
	prevActiveColor Color,
	swapTargetID string,
) error {
	p := &g.Players[actorIdx]

	if card.Code == CodeWD4 && g.Rules.Wild4Challenge && pendingDrawBeforePlay == 0 {
		g.PendingDrawCount = 4
		g.StackMinPenalty = 4
		g.LastMercyAttackerID = p.ID
		nextIdx := g.nextActiveIndex(actorIdx, g.Direction)
		g.PendingChallenge = &PendingWild4Challenge{
			OffenderID:            p.ID,
			ChallengerID:          g.Players[nextIdx].ID,
			HadMatchingColor:      matchingCard != nil,
			MatchingColorCard:     matchingCard,
			ActiveColorBeforePlay: prevActiveColor,
			ChosenColor:           g.ActiveColor,
			CardID:                card.ID,
		}
		g.CurrentPlayerIndex = nextIdx
		g.Phase = PhaseAwaitingChallenge
		g.setCallout("stack", "WILD +4!", g.ActiveColor, p.ID)
		return nil
	}

	if len(p.Hand) == 0 {
		if card.DrawPenalty > 0 && !(card.Code == CodeWRD4 && g.ActivePlayerCount() == 2) {
			if card.Code == CodeWRD4 {
				g.Direction = -g.Direction
			}
			totalPenalty := pendingDrawBeforePlay + card.DrawPenalty
			g.PendingDrawCount = 0
			g.StackMinPenalty = 0
			g.LastMercyAttackerID = p.ID
			nextIdx := g.nextActiveIndex(actorIdx, g.Direction)
			g.drawCardsForPlayer(nextIdx, totalPenalty)
		}
		if g.Phase != PhaseRoundOver && g.Phase != PhaseMatchOver {
			g.finishRound(actorIdx, "empty_hand", false)
		}
		return nil
	}

	switch card.Code {
	case CodeSkip:
		skipped := g.nextActiveIndex(actorIdx, g.Direction)
		g.CurrentPlayerIndex = g.nextActiveIndex(skipped, g.Direction)
		g.Phase = PhaseWaitingTurn
		g.setCallout("skip", "SKIP!", card.Color, p.ID)

	case CodeSkipEveryone:
		g.CurrentPlayerIndex = actorIdx
		g.Phase = PhaseWaitingTurn
		g.setCallout("skip_everyone", "SKIP EVERYONE!", card.Color, p.ID)

	case CodeRev:
		g.Direction = -g.Direction
		if g.ActivePlayerCount() == 2 {
			g.CurrentPlayerIndex = actorIdx
		} else {
			g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		}
		g.Phase = PhaseWaitingTurn
		g.setCallout("reverse", "REVERSE!", card.Color, p.ID)

	case CodeD2:
		g.PendingDrawCount += 2
		g.StackMinPenalty = 2
		g.LastMercyAttackerID = p.ID
		nextIdx := g.nextActiveIndex(actorIdx, g.Direction)
		g.setCallout("stack", fmt.Sprintf("STACK +%d!", g.PendingDrawCount), card.Color, p.ID)
		if g.Rules.StackDraw2 || g.Rules.CrossTierStacking {
			g.CurrentPlayerIndex = nextIdx
			g.Phase = PhaseWaitingTurn
		} else {
			count := g.PendingDrawCount
			g.PendingDrawCount = 0
			g.StackMinPenalty = 0
			g.drawCardsForPlayer(nextIdx, count)
			if g.Phase != PhaseRoundOver && g.Phase != PhaseMatchOver {
				g.CurrentPlayerIndex = g.nextActiveIndex(nextIdx, g.Direction)
				g.Phase = PhaseWaitingTurn
			}
		}

	case CodeWD4:
		g.PendingDrawCount += 4
		g.StackMinPenalty = 4
		g.LastMercyAttackerID = p.ID
		nextIdx := g.nextActiveIndex(actorIdx, g.Direction)
		g.setCallout("stack", fmt.Sprintf("STACK +%d!", g.PendingDrawCount), g.ActiveColor, p.ID)
		if g.Rules.StackDraw4 || g.Rules.CrossTierStacking {
			g.CurrentPlayerIndex = nextIdx
			g.Phase = PhaseWaitingTurn
		} else {
			count := g.PendingDrawCount
			g.PendingDrawCount = 0
			g.StackMinPenalty = 0
			g.drawCardsForPlayer(nextIdx, count)
			if g.Phase != PhaseRoundOver && g.Phase != PhaseMatchOver {
				g.CurrentPlayerIndex = g.nextActiveIndex(nextIdx, g.Direction)
				g.Phase = PhaseWaitingTurn
			}
		}

	case CodeWRD4:
		g.Direction = -g.Direction
		g.PendingDrawCount += 4
		g.StackMinPenalty = 4
		g.LastMercyAttackerID = p.ID
		g.setCallout("stack", fmt.Sprintf("REVERSE +%d!", g.PendingDrawCount), g.ActiveColor, p.ID)
		if g.ActivePlayerCount() == 2 {
			g.CurrentPlayerIndex = actorIdx
		} else {
			g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		}
		g.Phase = PhaseWaitingTurn

	case CodeWD6:
		g.PendingDrawCount += 6
		g.StackMinPenalty = 6
		g.LastMercyAttackerID = p.ID
		g.setCallout("stack", fmt.Sprintf("STACK +%d!", g.PendingDrawCount), g.ActiveColor, p.ID)
		g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		g.Phase = PhaseWaitingTurn

	case CodeWD10:
		g.PendingDrawCount += 10
		g.StackMinPenalty = 10
		g.LastMercyAttackerID = p.ID
		g.setCallout("stack", fmt.Sprintf("STACK +%d!", g.PendingDrawCount), g.ActiveColor, p.ID)
		g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		g.Phase = PhaseWaitingTurn

	case Code0:
		if g.Rules.SevenZeroSwap {
			g.rotateAllActiveHands()
			g.setCallout("zero_pass", "0 PASS ALL!", card.Color, p.ID)
		}
		g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		g.Phase = PhaseWaitingTurn

	case Code7:
		if g.Rules.SevenZeroSwap {
			if swapTargetID != "" {
				tIdx := g.playerIndexByID(swapTargetID)
				g.swapHands(actorIdx, tIdx)
				g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
				g.Phase = PhaseWaitingTurn
				return nil
			}
			g.CurrentPlayerIndex = actorIdx
			g.Phase = PhaseAwaitingSwapTarget
			return nil
		}
		g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		g.Phase = PhaseWaitingTurn

	case CodeWild:
		g.setCallout("wild", "WILD!", g.ActiveColor, p.ID)
		g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		g.Phase = PhaseWaitingTurn

	default:
		g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		g.Phase = PhaseWaitingTurn
	}
	return nil
}

func (g *GameState) rotateAllActiveHands() {
	active := make([]int, 0, len(g.Players))
	for i := range g.Players {
		if !g.Players[i].Eliminated {
			active = append(active, i)
		}
	}
	m := len(active)
	if m < 2 {
		return
	}
	saved := make([][]Card, m)
	for k, seatIdx := range active {
		saved[k] = g.Players[seatIdx].Hand
	}
	for k, seatIdx := range active {
		var src int
		if g.Direction >= 0 {
			src = (k - 1 + m) % m
		} else {
			src = (k + 1) % m
		}
		g.Players[seatIdx].Hand = saved[src]
		g.syncPassiveUnoSafety(seatIdx)
	}
	g.appendLog(ActionLogEntry{
		Kind: "pass_all_hands",
		Text: "Luật số 0: Toàn bộ bài trên bàn xoay theo chiều đánh!",
	})
}

func (g *GameState) swapHands(aIdx, bIdx int) {
	g.Players[aIdx].Hand, g.Players[bIdx].Hand = g.Players[bIdx].Hand, g.Players[aIdx].Hand
	g.syncPassiveUnoSafety(aIdx)
	g.syncPassiveUnoSafety(bIdx)
	g.appendLog(ActionLogEntry{
		ActorID:  g.Players[aIdx].ID,
		TargetID: g.Players[bIdx].ID,
		Kind:     "swap_hands",
		Text:     fmt.Sprintf("%s đổi toàn bộ bài với %s!", g.Players[aIdx].DisplayName, g.Players[bIdx].DisplayName),
	})
	g.setCallout("seven_swap", "7 SWAP!", g.ActiveColor, g.Players[aIdx].ID)
}

func (g *GameState) applySelectSwapTarget(actorIdx int, targetID string) error {
	if g.Phase != PhaseAwaitingSwapTarget {
		return ErrInvalidPhase
	}
	if actorIdx != g.CurrentPlayerIndex {
		return ErrNotYourTurn
	}
	targetIdx := g.playerIndexByID(targetID)
	if targetIdx < 0 || targetIdx == actorIdx || g.Players[targetIdx].Eliminated {
		return ErrInvalidTarget
	}

	g.swapHands(actorIdx, targetIdx)
	g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
	g.Phase = PhaseWaitingTurn
	return nil
}

func (g *GameState) applyChallengeWild4(actorIdx int) error {
	if g.Phase != PhaseAwaitingChallenge || g.PendingChallenge == nil {
		return ErrInvalidPhase
	}
	ch := g.PendingChallenge
	if g.Players[actorIdx].ID != ch.ChallengerID {
		return ErrNotYourTurn
	}

	offenderIdx := g.playerIndexByID(ch.OffenderID)
	g.PendingChallenge = nil
	g.PendingDrawCount = 0
	g.StackMinPenalty = 0
	g.TurnNumber++

	if ch.HadMatchingColor {
		g.LastMercyAttackerID = g.Players[actorIdx].ID
		drawn, _, _ := g.drawCardsForPlayer(offenderIdx, 4)
		var proof *Card
		if ch.MatchingColorCard != nil {
			cp := *ch.MatchingColorCard
			proof = &cp
		}
		g.LastChallengeResult = &ChallengeResult{
			Seq:                g.EventSeq + 1,
			OffenderID:         ch.OffenderID,
			ChallengerID:       ch.ChallengerID,
			Guilty:             true,
			RevealedColorMatch: proof,
			PriorActiveColor:   ch.ActiveColorBeforePlay,
			PenaltyCards:       len(drawn),
			PenaltyTargetID:    ch.OffenderID,
		}
		g.appendLog(ActionLogEntry{
			ActorID:  ch.ChallengerID,
			TargetID: ch.OffenderID,
			Kind:     "challenge_guilty",
			Card:     proof,
			Count:    len(drawn),
			Text:     fmt.Sprintf("Tố cáo thành công! %s gian lận Wild+4 và phải rút %d lá!", g.Players[offenderIdx].DisplayName, len(drawn)),
		})
		g.setCallout("bluff_caught", "BLUFF CAUGHT +4!", ch.ActiveColorBeforePlay, ch.ChallengerID)
		if g.Phase != PhaseRoundOver && g.Phase != PhaseMatchOver {
			g.CurrentPlayerIndex = actorIdx
			g.Phase = PhaseWaitingTurn
		}
		return nil
	}

	g.LastMercyAttackerID = ch.OffenderID
	drawn, _, _ := g.drawCardsForPlayer(actorIdx, 6)
	g.LastChallengeResult = &ChallengeResult{
		Seq:                g.EventSeq + 1,
		OffenderID:         ch.OffenderID,
		ChallengerID:       ch.ChallengerID,
		Guilty:             false,
		RevealedColorMatch: nil,
		PriorActiveColor:   ch.ActiveColorBeforePlay,
		PenaltyCards:       len(drawn),
		PenaltyTargetID:    ch.ChallengerID,
	}
	g.appendLog(ActionLogEntry{
		ActorID:  ch.ChallengerID,
		TargetID: ch.OffenderID,
		Kind:     "challenge_failed",
		Count:    len(drawn),
		Text:     fmt.Sprintf("Tố cáo thất bại! %s rút %d lá và mất lượt!", g.Players[actorIdx].DisplayName, len(drawn)),
	})
	g.setCallout("challenge_failed", "CHALLENGE FAILED +6!", g.ActiveColor, ch.OffenderID)

	if g.Phase == PhaseRoundOver || g.Phase == PhaseMatchOver {
		return nil
	}
	if offenderIdx >= 0 && len(g.Players[offenderIdx].Hand) == 0 {
		g.finishRound(offenderIdx, "empty_hand", false)
		return nil
	}
	g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
	g.Phase = PhaseWaitingTurn
	return nil
}

func (g *GameState) applyAcceptDraw4(actorIdx int) error {
	if g.Phase != PhaseAwaitingChallenge || g.PendingChallenge == nil {
		return ErrInvalidPhase
	}
	ch := g.PendingChallenge
	if g.Players[actorIdx].ID != ch.ChallengerID {
		return ErrNotYourTurn
	}

	offenderIdx := g.playerIndexByID(ch.OffenderID)
	count := g.PendingDrawCount
	if count <= 0 {
		count = 4
	}
	g.PendingChallenge = nil
	g.PendingDrawCount = 0
	g.StackMinPenalty = 0
	g.LastMercyAttackerID = ch.OffenderID
	g.TurnNumber++

	drawn, _, _ := g.drawCardsForPlayer(actorIdx, count)
	g.appendLog(ActionLogEntry{
		ActorID: g.Players[actorIdx].ID,
		Kind:    "accept_draw4",
		Count:   len(drawn),
		Text:    fmt.Sprintf("%s chấp nhận rút %d lá", g.Players[actorIdx].DisplayName, len(drawn)),
	})

	if g.Phase == PhaseRoundOver || g.Phase == PhaseMatchOver {
		return nil
	}
	if offenderIdx >= 0 && len(g.Players[offenderIdx].Hand) == 0 {
		g.finishRound(offenderIdx, "empty_hand", false)
		return nil
	}
	g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
	g.Phase = PhaseWaitingTurn
	return nil
}

func (g *GameState) applyDrawCard(actorIdx int) error {
	if g.Phase != PhaseWaitingTurn {
		return ErrInvalidPhase
	}
	if actorIdx != g.CurrentPlayerIndex {
		return ErrNotYourTurn
	}

	p := &g.Players[actorIdx]
	g.closeOtherUnoWindows(p.ID)
	g.LastChallengeResult = nil
	g.TurnNumber++

	if g.PendingDrawCount > 0 {
		count := g.PendingDrawCount
		g.PendingDrawCount = 0
		g.StackMinPenalty = 0
		drawn, _, exhausted := g.drawCardsForPlayer(actorIdx, count)
		g.LastMercyAttackerID = ""
		g.appendLog(ActionLogEntry{
			ActorID: p.ID,
			Kind:    "draw_penalty",
			Count:   len(drawn),
			Text:    fmt.Sprintf("%s rút %d lá phạt cộng dồn", p.DisplayName, len(drawn)),
		})
		if g.Phase == PhaseRoundOver || g.Phase == PhaseMatchOver {
			return nil
		}
		if exhausted && len(drawn) == 0 {
			g.ConsecutiveNoPlayTurns++
			if g.ConsecutiveNoPlayTurns >= g.ActivePlayerCount() {
				g.finishRoundStalemate()
				return nil
			}
		} else {
			g.ConsecutiveNoPlayTurns = 0
		}
		g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		g.Phase = PhaseWaitingTurn
		return nil
	}

	if g.Rules.DrawUntilPlayable {
		totalDrawn := 0
		for {
			drawn, eliminated, exhausted := g.drawCardsForPlayer(actorIdx, 1)
			totalDrawn += len(drawn)
			if g.Phase == PhaseRoundOver || g.Phase == PhaseMatchOver {
				return nil
			}
			if eliminated {
				g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
				g.Phase = PhaseWaitingTurn
				return nil
			}
			if exhausted {
				g.appendLog(ActionLogEntry{
					ActorID: p.ID,
					Kind:    "draw_card",
					Count:   totalDrawn,
					Text:    fmt.Sprintf("%s rút %d lá (hết bài để rút)", p.DisplayName, totalDrawn),
				})
				g.ConsecutiveNoPlayTurns++
				if g.ConsecutiveNoPlayTurns >= g.ActivePlayerCount() {
					g.finishRoundStalemate()
					return nil
				}
				g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
				g.Phase = PhaseWaitingTurn
				return nil
			}
			card := drawn[0]
			if g.CanPlayCardInBaseState(card) {
				g.appendLog(ActionLogEntry{
					ActorID: p.ID,
					Kind:    "draw_card",
					Count:   totalDrawn,
					Text:    fmt.Sprintf("%s rút %d lá tìm bài đánh", p.DisplayName, totalDrawn),
				})
				if g.Rules.ForcePlay {
					return g.applyPlayCard(actorIdx, card.ID, "", "")
				}
				g.DrawnCardID = card.ID
				g.Phase = PhaseAwaitingDrawnDecision
				return nil
			}
		}
	}

	drawn, eliminated, exhausted := g.drawCardsForPlayer(actorIdx, 1)
	if g.Phase == PhaseRoundOver || g.Phase == PhaseMatchOver {
		return nil
	}
	if eliminated {
		g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		g.Phase = PhaseWaitingTurn
		return nil
	}
	if exhausted {
		g.appendLog(ActionLogEntry{
			ActorID: p.ID,
			Kind:    "draw_empty",
			Text:    fmt.Sprintf("Chồng bài đã hết, %s qua lượt", p.DisplayName),
		})
		g.ConsecutiveNoPlayTurns++
		if g.ConsecutiveNoPlayTurns >= g.ActivePlayerCount() {
			g.finishRoundStalemate()
			return nil
		}
		g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
		g.Phase = PhaseWaitingTurn
		return nil
	}

	card := drawn[0]
	g.appendLog(ActionLogEntry{
		ActorID: p.ID,
		Kind:    "draw_card",
		Count:   1,
		Text:    fmt.Sprintf("%s rút 1 lá bài", p.DisplayName),
	})

	if g.CanPlayCardInBaseState(card) {
		if g.Rules.ForcePlay {
			return g.applyPlayCard(actorIdx, card.ID, "", "")
		}
		g.DrawnCardID = card.ID
		g.Phase = PhaseAwaitingDrawnDecision
		return nil
	}

	if len(g.DrawPile) == 0 && len(g.DiscardPile) <= 1 {
		g.ConsecutiveNoPlayTurns++
		if g.ConsecutiveNoPlayTurns >= g.ActivePlayerCount() {
			g.finishRoundStalemate()
			return nil
		}
	}
	g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
	g.Phase = PhaseWaitingTurn
	return nil
}

func (g *GameState) applyPlayDrawnCard(actorIdx int, chosenColor Color, swapTargetID string) error {
	if g.Phase != PhaseAwaitingDrawnDecision {
		return ErrInvalidPhase
	}
	if actorIdx != g.CurrentPlayerIndex {
		return ErrNotYourTurn
	}
	cardID := g.DrawnCardID
	if cardID == "" {
		return ErrInvalidPhase
	}
	g.DrawnCardID = ""
	g.Phase = PhaseWaitingTurn
	return g.applyPlayCard(actorIdx, cardID, chosenColor, swapTargetID)
}

func (g *GameState) applyKeepAndPass(actorIdx int) error {
	if g.Phase != PhaseAwaitingDrawnDecision {
		return ErrInvalidPhase
	}
	if actorIdx != g.CurrentPlayerIndex {
		return ErrNotYourTurn
	}
	if g.Rules.ForcePlay {
		return ErrInvalidAction
	}
	g.DrawnCardID = ""
	g.Phase = PhaseWaitingTurn
	if len(g.DrawPile) == 0 && len(g.DiscardPile) <= 1 {
		g.ConsecutiveNoPlayTurns++
		if g.ConsecutiveNoPlayTurns >= g.ActivePlayerCount() {
			g.finishRoundStalemate()
			return nil
		}
	}
	g.CurrentPlayerIndex = g.nextActiveIndex(actorIdx, g.Direction)
	return nil
}
