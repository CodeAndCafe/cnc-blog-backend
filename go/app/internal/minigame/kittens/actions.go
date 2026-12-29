package kittens

import (
	"fmt"
	"strconv"
	"strings"
)

func (g *GameState) resolveBlindOrExactCard(playerIdx int, cardID string) (int, error) {
	hand := g.Players[playerIdx].Hand
	if len(hand) == 0 {
		return -1, ErrCardNotInHand
	}
	if g.Players[playerIdx].IsBlind {
		if strings.HasPrefix(cardID, "blind_") {
			idx, err := strconv.Atoi(strings.TrimPrefix(cardID, "blind_"))
			if err == nil && idx >= 0 && idx < len(hand) {
				return idx, nil
			}
			return -1, ErrCardNotInHand
		}
		if cardID == "" {
			return g.RNG.Intn(len(hand)), nil
		}
	}
	idx := g.findCardInHand(playerIdx, cardID)
	if idx < 0 {
		return -1, ErrCardNotInHand
	}
	return idx, nil
}

func (g *GameState) pickRandomValidTarget(actorID string, requireCards bool) string {
	cands := make([]string, 0, len(g.Players))
	for i := range g.Players {
		p := &g.Players[i]
		if !p.Alive || p.ID == actorID {
			continue
		}
		if requireCards && len(p.Hand) == 0 {
			continue
		}
		cands = append(cands, p.ID)
	}
	if len(cands) == 0 {
		return ""
	}
	return cands[g.RNG.Intn(len(cands))]
}

func (g *GameState) applyPlayCard(actorID string, payload ActionPayload) error {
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
	cardIdx, err := g.resolveBlindOrExactCard(actorIdx, payload.CardID)
	if err != nil {
		return err
	}
	card := p.Hand[cardIdx]

	// Blind Curse play: blind slots can hit any card in hand.
	if p.IsBlind {
		played := removeCardAt(&p.Hand, cardIdx)
		if played.Code == CodeExplodingKitten {
			g.appendLog(p.ID, p.DisplayName, "blind_bomb", CodeExplodingKitten, "", fmt.Sprintf("%s đánh mù trúng đúng Mèo Nổ đang giữ trong tay!", p.DisplayName))
			g.handleExplodingKitten(actorIdx, played, false, false)
			return nil
		}
		if !IsSinglePlayableAction(played.Code) {
			g.DiscardPile = append(g.DiscardPile, played)
			g.appendLog(p.ID, p.DisplayName, "blind_wasted", played.Code, "", fmt.Sprintf("%s đánh mù lá %s (không thể kích hoạt nên bị bỏ bài).", p.DisplayName, CardNameVI(played.Code)))
			return nil
		}
		targetID := strings.TrimSpace(payload.TargetPlayerID)
		if RequiresTarget(played.Code) {
			needCards := played.Code == CodeFavor
			if !g.isValidOpponentTarget(actorID, targetID, needCards) {
				targetID = g.pickRandomValidTarget(actorID, needCards)
			}
			if targetID == "" {
				g.DiscardPile = append(g.DiscardPile, played)
				g.appendLog(p.ID, p.DisplayName, "blind_wasted", played.Code, "", fmt.Sprintf("%s đánh mù lá %s nhưng không có mục tiêu hợp lệ.", p.DisplayName, CardNameVI(played.Code)))
				return nil
			}
		}
		if played.Code == CodeSwapTopBottom && len(g.DrawPile) < 2 {
			g.DiscardPile = append(g.DiscardPile, played)
			g.appendLog(p.ID, p.DisplayName, "blind_wasted", played.Code, "", fmt.Sprintf("%s đánh mù lá %s nhưng chồng bài không đủ 2 lá.", p.DisplayName, CardNameVI(played.Code)))
			return nil
		}
		g.DiscardPile = append(g.DiscardPile, played)
		g.enterNopeWindow(&PendingAction{
			Kind:           "card",
			ActorID:        actorID,
			LastActorID:    actorID,
			CardCode:       played.Code,
			CardIDs:        []string{played.ID},
			TargetPlayerID: targetID,
			NopeChain:      []NopeStep{},
			PassedActorIDs: []string{},
			DeadlineMs:     g.nowMs() + int64(g.NopeWindowMs),
		})
		return nil
	}

	if !IsSinglePlayableAction(card.Code) {
		return ErrCardNotPlayable
	}
	targetID := strings.TrimSpace(payload.TargetPlayerID)
	if RequiresTarget(card.Code) {
		needCards := card.Code == CodeFavor
		if !g.isValidOpponentTarget(actorID, targetID, needCards) {
			return ErrInvalidTarget
		}
	}
	if card.Code == CodeSwapTopBottom && len(g.DrawPile) < 2 {
		return ErrCardNotPlayable
	}

	played := removeCardAt(&p.Hand, cardIdx)
	g.DiscardPile = append(g.DiscardPile, played)

	g.enterNopeWindow(&PendingAction{
		Kind:           "card",
		ActorID:        actorID,
		LastActorID:    actorID,
		CardCode:       played.Code,
		CardIDs:        []string{played.ID},
		TargetPlayerID: targetID,
		NopeChain:      []NopeStep{},
		PassedActorIDs: []string{},
		DeadlineMs:     g.nowMs() + int64(g.NopeWindowMs),
	})
	return nil
}

func (g *GameState) isValidOpponentTarget(actorID, targetID string, requireCards bool) bool {
	if targetID == "" || targetID == actorID {
		return false
	}
	idx := g.playerIndexByID(targetID)
	if idx < 0 || !g.Players[idx].Alive {
		return false
	}
	if requireCards && len(g.Players[idx].Hand) == 0 {
		return false
	}
	return true
}

func (g *GameState) enterNopeWindow(pa *PendingAction) {
	g.PendingAction = pa
	g.Phase = PhaseNopeWindow
	actorIdx := g.playerIndexByID(pa.ActorID)
	actorName := ""
	if actorIdx >= 0 {
		actorName = g.Players[actorIdx].DisplayName
	}
	if pa.Kind == "card" {
		targetNote := ""
		if pa.TargetPlayerID != "" {
			if tIdx := g.playerIndexByID(pa.TargetPlayerID); tIdx >= 0 {
				targetNote = " lên " + g.Players[tIdx].DisplayName
			}
		}
		g.appendLog(pa.ActorID, actorName, "play_card", pa.CardCode, pa.TargetPlayerID, fmt.Sprintf("%s đánh lá %s%s.", actorName, CardNameVI(pa.CardCode), targetNote))
	} else {
		g.appendLog(pa.ActorID, actorName, "play_combo", "", pa.TargetPlayerID, fmt.Sprintf("%s kích hoạt %s.", actorName, comboLabelVI(pa.ComboKind)))
	}
}

func (g *GameState) canActorPlayNope(actorID string) bool {
	if g.Phase != PhaseNopeWindow || g.PendingAction == nil || actorID == "" {
		return false
	}
	if actorID == g.PendingAction.LastActorID {
		return false
	}
	idx := g.playerIndexByID(actorID)
	if idx < 0 || !g.Players[idx].Alive || g.Players[idx].IsBlind {
		return false
	}
	return g.playerHasCode(idx, CodeNope)
}

func (g *GameState) canActorPassNope(actorID string) bool {
	if g.Phase != PhaseNopeWindow || g.PendingAction == nil || actorID == "" {
		return false
	}
	if actorID == g.PendingAction.LastActorID {
		return false
	}
	idx := g.playerIndexByID(actorID)
	if idx < 0 || !g.Players[idx].Alive {
		return false
	}
	for _, id := range g.PendingAction.PassedActorIDs {
		if id == actorID {
			return false
		}
	}
	return true
}

func (g *GameState) allEligiblePassedNope() bool {
	if g.PendingAction == nil {
		return true
	}
	passed := make(map[string]bool, len(g.PendingAction.PassedActorIDs))
	for _, id := range g.PendingAction.PassedActorIDs {
		passed[id] = true
	}
	for i := range g.Players {
		p := &g.Players[i]
		if !p.Alive || p.ID == g.PendingAction.LastActorID {
			continue
		}
		if !passed[p.ID] {
			return false
		}
	}
	return true
}

func (g *GameState) applyPlayNope(actorID string, payload ActionPayload) error {
	if g.Phase != PhaseNopeWindow || g.PendingAction == nil {
		return ErrInvalidPhase
	}
	if !g.canActorPlayNope(actorID) {
		return ErrCannotNope
	}
	actorIdx := g.playerIndexByID(actorID)
	p := &g.Players[actorIdx]

	nopeIdx := -1
	if payload.CardID != "" {
		cand := g.findCardInHand(actorIdx, payload.CardID)
		if cand >= 0 && p.Hand[cand].Code == CodeNope {
			nopeIdx = cand
		}
	}
	if nopeIdx < 0 {
		nopeIdx = g.findCardCodeInHand(actorIdx, CodeNope)
	}
	if nopeIdx < 0 {
		return ErrCannotNope
	}

	nopeCard := removeCardAt(&p.Hand, nopeIdx)
	g.DiscardPile = append(g.DiscardPile, nopeCard)
	p.NopesPlayed++
	g.NopesPlayed++

	pa := g.PendingAction
	pa.NopeCount++
	pa.LastActorID = actorID
	pa.PassedActorIDs = []string{}
	pa.DeadlineMs = g.nowMs() + int64(g.NopeWindowMs)
	isYup := pa.NopeCount%2 == 0
	pa.NopeChain = append(pa.NopeChain, NopeStep{
		ActorID:   actorID,
		ActorName: p.DisplayName,
		CardID:    nopeCard.ID,
		IsYup:     isYup,
	})

	if isYup {
		g.emitCallout("yup", "YUP!", "emerald", actorID)
		g.appendLog(actorID, p.DisplayName, "yup", CodeNope, "", fmt.Sprintf("%s phản đòn YUP! (NOPE x%d) - phục hồi hiệu lực hành động!", p.DisplayName, pa.NopeCount))
	} else {
		g.emitCallout("nope", "NOPE!", "rose", actorID)
		g.appendLog(actorID, p.DisplayName, "nope", CodeNope, "", fmt.Sprintf("%s vỗ lá NOPE! (x%d) - chặn đứng hành động trên bàn!", p.DisplayName, pa.NopeCount))
	}
	return nil
}

func (g *GameState) applyPassNope(actorID string) error {
	if g.Phase != PhaseNopeWindow || g.PendingAction == nil {
		return ErrInvalidPhase
	}
	if !g.canActorPassNope(actorID) {
		// Idempotent no-op if already passed, error if eliminated/non-player.
		idx := g.playerIndexByID(actorID)
		if idx < 0 || !g.Players[idx].Alive {
			return ErrPlayerEliminated
		}
		return nil
	}
	g.PendingAction.PassedActorIDs = append(g.PendingAction.PassedActorIDs, actorID)
	if g.allEligiblePassedNope() {
		g.resolvePendingAction()
	}
	return nil
}

func (g *GameState) applyResolveNope(actorID string) error {
	if g.Phase != PhaseNopeWindow || g.PendingAction == nil {
		return ErrInvalidPhase
	}
	if g.playerIndexByID(actorID) < 0 {
		return ErrNotYourTurn
	}
	if g.nowMs() < g.PendingAction.DeadlineMs && !g.allEligiblePassedNope() {
		return ErrNopeWindowActive
	}
	g.resolvePendingAction()
	return nil
}

func (g *GameState) resolvePendingAction() {
	pa := g.PendingAction
	if pa == nil {
		return
	}
	g.PendingAction = nil
	g.Phase = PhaseWaitingTurn

	actorIdx := g.playerIndexByID(pa.ActorID)
	actorName := ""
	if actorIdx >= 0 {
		actorName = g.Players[actorIdx].DisplayName
	}

	if pa.NopeCount%2 == 1 {
		label := CardNameVI(pa.CardCode)
		if pa.Kind != "card" {
			label = comboLabelVI(pa.ComboKind)
		}
		g.appendLog(pa.ActorID, actorName, "nope_cancelled", pa.CardCode, "", fmt.Sprintf("Hành động %s của %s bị vô hiệu hóa hoàn toàn bởi NOPE!", label, actorName))
		return
	}

	if pa.Kind == "card" {
		g.executeSingleCard(actorIdx, pa)
	} else {
		g.executeCombo(actorIdx, pa)
	}
}

func (g *GameState) executeSingleCard(actorIdx int, pa *PendingAction) {
	if actorIdx < 0 || !g.Players[actorIdx].Alive {
		return
	}
	p := &g.Players[actorIdx]

	switch pa.CardCode {
	case CodeAttack:
		nextTurns := 2
		if g.UnderAttack {
			nextTurns = g.TurnsRemaining + 2
		}
		g.UnderAttack = true
		g.TurnsRemaining = nextTurns
		g.CurrentPlayerIndex = g.nextAliveIndex(actorIdx, g.Direction)
		g.TurnNumber++
		victim := g.Players[g.CurrentPlayerIndex]
		g.emitCallout("attack", fmt.Sprintf("ATTACK x%d!", nextTurns), "amber", p.ID)
		g.appendLog(p.ID, p.DisplayName, "attack", CodeAttack, victim.ID, fmt.Sprintf("%s tung Tấn Công! %s phải đi liên tiếp %d lượt.", p.DisplayName, victim.DisplayName, nextTurns))

	case CodeTargetedAttack:
		tIdx := g.playerIndexByID(pa.TargetPlayerID)
		if tIdx < 0 || !g.Players[tIdx].Alive {
			tIdx = g.nextAliveIndex(actorIdx, g.Direction)
		}
		nextTurns := 2
		if g.UnderAttack {
			nextTurns = g.TurnsRemaining + 2
		}
		g.UnderAttack = true
		g.TurnsRemaining = nextTurns
		g.CurrentPlayerIndex = tIdx
		g.TurnNumber++
		victim := g.Players[tIdx]
		g.emitCallout("targeted_attack", fmt.Sprintf("ATTACK x%d!", nextTurns), "amber", p.ID)
		g.appendLog(p.ID, p.DisplayName, "targeted_attack", CodeTargetedAttack, victim.ID, fmt.Sprintf("%s chỉ định Tấn Công %s với %d lượt liên tiếp!", p.DisplayName, victim.DisplayName, nextTurns))

	case CodeSkip:
		g.appendLog(p.ID, p.DisplayName, "skip", CodeSkip, "", fmt.Sprintf("%s dùng Bỏ Lượt, thoát 1 lượt rút bài.", p.DisplayName))
		g.consumeOneTurn()

	case CodeSuperSkip:
		g.TurnsRemaining = 1
		g.UnderAttack = false
		g.emitCallout("super_skip", "SUPER SKIP!", "sky", p.ID)
		g.appendLog(p.ID, p.DisplayName, "super_skip", CodeSuperSkip, "", fmt.Sprintf("%s tung Siêu Bỏ Lượt, xóa sạch toàn bộ lượt chồng chất!", p.DisplayName))
		g.consumeOneTurn()

	case CodeReverse:
		g.Direction = -g.Direction
		dirText := "thuận chiều kim đồng hồ"
		if g.Direction < 0 {
			dirText = "ngược chiều kim đồng hồ"
		}
		g.emitCallout("reverse", "REVERSE!", "cyan", p.ID)
		g.appendLog(p.ID, p.DisplayName, "reverse", CodeReverse, "", fmt.Sprintf("%s đảo chiều bàn chơi (%s) và kết thúc 1 lượt.", p.DisplayName, dirText))
		g.consumeOneTurn()

	case CodeFavor:
		tIdx := g.playerIndexByID(pa.TargetPlayerID)
		if tIdx < 0 || !g.Players[tIdx].Alive || len(g.Players[tIdx].Hand) == 0 {
			g.appendLog(p.ID, p.DisplayName, "favor_empty", CodeFavor, pa.TargetPlayerID, fmt.Sprintf("Lá Xin Xỏ của %s không có hiệu lực vì mục tiêu không còn bài.", p.DisplayName))
			return
		}
		g.PendingFavor = &PendingFavorContext{
			RequesterID: p.ID,
			TargetID:    g.Players[tIdx].ID,
		}
		g.Phase = PhaseAwaitingFavorGive
		g.appendLog(p.ID, p.DisplayName, "favor", CodeFavor, g.Players[tIdx].ID, fmt.Sprintf("%s yêu cầu %s cống nạp 1 lá bài.", p.DisplayName, g.Players[tIdx].DisplayName))

	case CodeShuffle:
		ShuffleCards(g.RNG, g.DrawPile)
		g.clearPeek()
		g.appendLog(p.ID, p.DisplayName, "shuffle", CodeShuffle, "", fmt.Sprintf("%s xào lại toàn bộ %d lá trong chồng bài!", p.DisplayName, len(g.DrawPile)))

	case CodeSeeFuture:
		k := 3
		if len(g.DrawPile) < k {
			k = len(g.DrawPile)
		}
		peek := make([]Card, k)
		copy(peek, g.DrawPile[:k])
		g.PeekOwnerID = p.ID
		g.PrivatePeekCards = peek
		if k > 0 {
			g.aiKnownOwnerID = p.ID
			g.aiKnownTopHazard = IsHazardCard(peek[0].Code)
		}
		g.appendLog(p.ID, p.DisplayName, "see_future", CodeSeeFuture, "", fmt.Sprintf("%s bí mật soi trước %d lá trên cùng của chồng bài.", p.DisplayName, k))

	case CodeAlterFuture:
		k := 3
		if len(g.DrawPile) < k {
			k = len(g.DrawPile)
		}
		if k == 0 {
			g.appendLog(p.ID, p.DisplayName, "alter_future", CodeAlterFuture, "", fmt.Sprintf("%s dùng Đổi Tương Lai nhưng chồng bài đã trống.", p.DisplayName))
			return
		}
		peek := make([]Card, k)
		copy(peek, g.DrawPile[:k])
		g.PeekOwnerID = p.ID
		g.PrivatePeekCards = peek
		g.Phase = PhaseAwaitingAlterFuture
		g.appendLog(p.ID, p.DisplayName, "alter_future", CodeAlterFuture, "", fmt.Sprintf("%s đang bí mật xem và sắp xếp lại %d lá trên cùng.", p.DisplayName, k))

	case CodeDrawBottom:
		if len(g.DrawPile) == 0 {
			g.consumeOneTurn()
			return
		}
		bottomIdx := len(g.DrawPile) - 1
		drawn := g.DrawPile[bottomIdx]
		g.DrawPile = g.DrawPile[:bottomIdx]
		g.appendLog(p.ID, p.DisplayName, "draw_bottom", CodeDrawBottom, "", fmt.Sprintf("%s rút lá dưới đáy chồng bài.", p.DisplayName))
		g.handleDrawnCard(actorIdx, drawn)

	case CodeSwapTopBottom:
		if len(g.DrawPile) >= 2 {
			last := len(g.DrawPile) - 1
			g.DrawPile[0], g.DrawPile[last] = g.DrawPile[last], g.DrawPile[0]
			g.clearPeek()
			g.appendLog(p.ID, p.DisplayName, "swap_top_bottom", CodeSwapTopBottom, "", fmt.Sprintf("%s tráo đổi lá trên cùng và lá dưới đáy chồng bài.", p.DisplayName))
		}

	case CodeBury:
		if len(g.DrawPile) == 0 {
			g.consumeOneTurn()
			return
		}
		topCard := g.DrawPile[0]
		g.DrawPile = g.DrawPile[1:]
		g.clearPeek()
		if IsHazardCard(topCard.Code) {
			g.handleDrawnCard(actorIdx, topCard)
			return
		}
		cp := topCard
		g.PendingBuryCard = &cp
		g.PeekOwnerID = p.ID
		g.PrivatePeekCards = []Card{topCard}
		g.Phase = PhaseAwaitingBuryPlace
		g.appendLog(p.ID, p.DisplayName, "bury", CodeBury, "", fmt.Sprintf("%s bí mật xem lá đầu tiên và chuẩn bị chôn lại vào chồng bài.", p.DisplayName))

	case CodeCatomicBomb:
		bombs := make([]Card, 0, 4)
		rest := make([]Card, 0, len(g.DrawPile))
		for _, c := range g.DrawPile {
			if c.Code == CodeExplodingKitten {
				bombs = append(bombs, c)
			} else {
				rest = append(rest, c)
			}
		}
		ShuffleCards(g.RNG, rest)
		g.DrawPile = append(bombs, rest...)
		g.clearPeek()
		g.emitCallout("catomic_bomb", "CATOMIC BOMB!", "rose", p.ID)
		g.appendLog(p.ID, p.DisplayName, "catomic_bomb", CodeCatomicBomb, "", fmt.Sprintf("%s kích hoạt Bom Nguyên Tử Mèo! Đưa toàn bộ %d Mèo Nổ lên đỉnh chồng bài và kết thúc lượt.", p.DisplayName, len(bombs)))
		g.consumeOneTurn()

	case CodeCurseCatButt:
		tIdx := g.playerIndexByID(pa.TargetPlayerID)
		if tIdx < 0 || !g.Players[tIdx].Alive {
			return
		}
		g.Players[tIdx].IsBlind = true
		g.emitCallout("blind_curse", "BLIND CURSE!", "purple", p.ID)
		g.appendLog(p.ID, p.DisplayName, "curse_cat_butt", CodeCurseCatButt, g.Players[tIdx].ID, fmt.Sprintf("%s tung Lời Nguyền Mù Bài lên %s! Toàn bộ bài trên tay bị úp kín cho đến khi rút lá an toàn.", p.DisplayName, g.Players[tIdx].DisplayName))
	}
}

func (g *GameState) applyDrawCard(actorID string) error {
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
	if len(g.DrawPile) == 0 {
		g.consumeOneTurn()
		return nil
	}
	topCard := g.DrawPile[0]
	g.DrawPile = g.DrawPile[1:]
	g.handleDrawnCard(actorIdx, topCard)
	return nil
}

func (g *GameState) applyGiveFavorCard(actorID string, payload ActionPayload) error {
	if g.Phase != PhaseAwaitingFavorGive || g.PendingFavor == nil {
		return ErrInvalidPhase
	}
	if actorID != g.PendingFavor.TargetID {
		return ErrNotYourTurn
	}
	targetIdx := g.playerIndexByID(actorID)
	reqIdx := g.playerIndexByID(g.PendingFavor.RequesterID)
	if targetIdx < 0 || reqIdx < 0 {
		return ErrInvalidTarget
	}

	cardIdx, err := g.resolveBlindOrExactCard(targetIdx, payload.CardID)
	if err != nil {
		return err
	}
	given := removeCardAt(&g.Players[targetIdx].Hand, cardIdx)
	g.PendingFavor = nil
	g.Phase = PhaseWaitingTurn
	g.appendLog(actorID, g.Players[targetIdx].DisplayName, "favor_give", "", g.Players[reqIdx].ID, fmt.Sprintf("%s đã đưa 1 lá bài cho %s.", g.Players[targetIdx].DisplayName, g.Players[reqIdx].DisplayName))
	g.transferCardToPlayer(targetIdx, reqIdx, given)
	return nil
}

func (g *GameState) resolveInsertIndex(insertIdx *int) (int, error) {
	maxIdx := len(g.DrawPile)
	if insertIdx == nil || *insertIdx == -1 {
		return g.RNG.Intn(maxIdx + 1), nil
	}
	if *insertIdx < 0 || *insertIdx > maxIdx {
		return 0, ErrInvalidIndex
	}
	return *insertIdx, nil
}

func (g *GameState) applyPlaceBomb(actorID string, insertIdx *int) error {
	if g.Phase != PhaseAwaitingDefusePlace || g.PendingBombCard == nil {
		return ErrInvalidPhase
	}
	if actorID != g.PendingBombActorID {
		return ErrNotYourTurn
	}
	idx, err := g.resolveInsertIndex(insertIdx)
	if err != nil {
		return err
	}
	bomb := *g.PendingBombCard
	endsTurn := g.PendingBombEndsTurn
	g.PendingBombCard = nil
	g.PendingBombActorID = ""
	g.PendingBombEndsTurn = false

	insertCardAt(&g.DrawPile, idx, bomb)
	g.clearPeek()
	g.Phase = PhaseWaitingTurn

	actorIdx := g.playerIndexByID(actorID)
	actorName := ""
	if actorIdx >= 0 {
		actorName = g.Players[actorIdx].DisplayName
	}
	// NEVER log idx! Bomb placement position is strictly secret.
	g.appendLog(actorID, actorName, "place_bomb", "", "", fmt.Sprintf("%s đã bí mật giấu Mèo Nổ trở lại chồng bài.", actorName))
	if endsTurn {
		g.consumeOneTurn()
	}
	return nil
}

func (g *GameState) applyPlaceImploding(actorID string, insertIdx *int) error {
	if g.Phase != PhaseAwaitingImplodingPlace || g.PendingBombCard == nil {
		return ErrInvalidPhase
	}
	if actorID != g.PendingBombActorID {
		return ErrNotYourTurn
	}
	idx, err := g.resolveInsertIndex(insertIdx)
	if err != nil {
		return err
	}
	bomb := *g.PendingBombCard
	bomb.FaceUp = true
	endsTurn := g.PendingBombEndsTurn
	g.PendingBombCard = nil
	g.PendingBombActorID = ""
	g.PendingBombEndsTurn = false

	insertCardAt(&g.DrawPile, idx, bomb)
	g.clearPeek()
	g.Phase = PhaseWaitingTurn

	actorIdx := g.playerIndexByID(actorID)
	actorName := ""
	if actorIdx >= 0 {
		actorName = g.Players[actorIdx].DisplayName
	}
	g.appendLog(actorID, actorName, "place_imploding", CodeImplodingKitten, "", fmt.Sprintf("%s đã đặt Mèo Tự Hủy đang ngửa trở lại chồng bài.", actorName))
	if endsTurn {
		g.consumeOneTurn()
	}
	return nil
}

func (g *GameState) applyCommitAlterFuture(actorID string, orderedIDs []string) error {
	if g.Phase != PhaseAwaitingAlterFuture {
		return ErrInvalidPhase
	}
	actorIdx := g.playerIndexByID(actorID)
	if actorIdx < 0 || actorIdx != g.CurrentPlayerIndex {
		return ErrNotYourTurn
	}

	k := 3
	if len(g.DrawPile) < k {
		k = len(g.DrawPile)
	}
	if len(orderedIDs) != k {
		return ErrInvalidOrder
	}

	byID := make(map[string]Card, k)
	for i := 0; i < k; i++ {
		byID[g.DrawPile[i].ID] = g.DrawPile[i]
	}
	reordered := make([]Card, k)
	used := make(map[string]bool, k)
	for i, id := range orderedIDs {
		card, ok := byID[id]
		if !ok || used[id] {
			return ErrInvalidOrder
		}
		used[id] = true
		reordered[i] = card
	}

	copy(g.DrawPile[:k], reordered)
	g.clearPeek()
	if k > 0 {
		g.aiKnownOwnerID = actorID
		g.aiKnownTopHazard = IsHazardCard(reordered[0].Code)
	}
	g.Phase = PhaseWaitingTurn
	g.appendLog(actorID, g.Players[actorIdx].DisplayName, "alter_future_commit", CodeAlterFuture, "", fmt.Sprintf("%s đã hoàn tất sắp xếp lại %d lá trên cùng.", g.Players[actorIdx].DisplayName, k))
	return nil
}

func (g *GameState) applyPlaceBury(actorID string, insertIdx *int) error {
	if g.Phase != PhaseAwaitingBuryPlace || g.PendingBuryCard == nil {
		return ErrInvalidPhase
	}
	actorIdx := g.playerIndexByID(actorID)
	if actorIdx < 0 || actorIdx != g.CurrentPlayerIndex {
		return ErrNotYourTurn
	}
	idx, err := g.resolveInsertIndex(insertIdx)
	if err != nil {
		return err
	}

	card := *g.PendingBuryCard
	g.PendingBuryCard = nil
	insertCardAt(&g.DrawPile, idx, card)
	g.clearPeek()
	g.Phase = PhaseWaitingTurn
	g.appendLog(actorID, g.Players[actorIdx].DisplayName, "place_bury", CodeBury, "", fmt.Sprintf("%s đã bí mật chôn lá bài trở lại chồng bài.", g.Players[actorIdx].DisplayName))
	g.consumeOneTurn()
	return nil
}

func (g *GameState) applyDismissPeek(actorID string) error {
	if g.PeekOwnerID == actorID && g.Phase == PhaseWaitingTurn {
		g.PeekOwnerID = ""
		g.PrivatePeekCards = nil
	}
	return nil
}

func (g *GameState) applySendEmote(actorID string, emote EmoteID) error {
	if !IsValidEmoteID(emote) {
		return ErrInvalidAction
	}
	idx := g.playerIndexByID(actorID)
	if idx < 0 {
		return ErrNotYourTurn
	}
	nowMs := g.nowMs()
	g.EmoteSeq++
	g.LastEmote = &EmoteEvent{
		Seq:         g.EmoteSeq,
		ActorID:     actorID,
		PlayerID:    actorID,
		DisplayName: g.Players[idx].DisplayName,
		EmoteID:     emote,
		SentAtMs:    nowMs,
		TimestampMs: nowMs,
	}
	return nil
}
