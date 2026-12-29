package kittens

import (
	"fmt"
	"time"
)

// NewGame initializes a deterministic Exploding Kittens match with exact card conservation.
func NewGame(cfg NewGameConfig) (*GameState, error) {
	n := len(cfg.Players)
	if n < MinPlayers || n > MaxPlayers {
		return nil, fmt.Errorf("số người chơi phải từ %d đến %d", MinPlayers, MaxPlayers)
	}
	mode := cfg.Mode
	if !IsValidMode(mode) {
		mode = ModeClassic
	}
	theme := cfg.TableTheme
	if !IsValidTableTheme(theme) {
		theme = DefaultTableThemeForMode(mode)
	}

	nowFn := cfg.NowMs
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UTC().UnixMilli() }
	}
	rng := NewRNG(cfg.Seed)

	// 1. Build and shuffle safe base deck (non-hazard, non-defuse).
	safeDeck := BuildSafeBaseDeck(mode)
	ShuffleCards(rng, safeDeck)

	// 2. Deal 7 safe cards + 1 Defuse to each player.
	players := make([]PlayerState, n)
	dealCursor := 0
	defuseCopy := 1
	for i, pc := range cfg.Players {
		av := pc.AvatarID
		if !IsValidAvatarID(av) {
			av = OrderedAvatarIDs[i%len(OrderedAvatarIDs)]
		}
		diff := pc.AIDifficulty
		if pc.IsAI && !IsValidDifficulty(diff) {
			diff = AIMedium
		}
		hand := make([]Card, 0, InitialSafeDeal+1)
		for k := 0; k < InitialSafeDeal; k++ {
			hand = append(hand, safeDeck[dealCursor])
			dealCursor++
		}
		hand = append(hand, MakeCard(CodeDefuse, defuseCopy))
		defuseCopy++

		players[i] = PlayerState{
			ID:            pc.ID,
			SeatIndex:     i,
			PlayerType:    pc.PlayerType,
			DisplayName:   pc.DisplayName,
			Username:      pc.Username,
			AvatarURL:     pc.AvatarURL,
			AvatarSeed:    pc.AvatarSeed,
			AvatarID:      av,
			IsAI:          pc.IsAI,
			AIDifficulty:  diff,
			Hand:          hand,
			Alive:         true,
			InitialELO:    pc.CurrentELO,
			MatchesPlayed: pc.MatchesPlayed,
		}
	}

	// 3. Assemble DrawPile: remaining safe cards + extra Defuses + Hazard cards.
	drawPile := make([]Card, 0, len(safeDeck)-dealCursor+n+6)
	drawPile = append(drawPile, safeDeck[dealCursor:]...)

	totalDefuses := TotalDefuseCount(n)
	for defuseCopy <= totalDefuses {
		drawPile = append(drawPile, MakeCard(CodeDefuse, defuseCopy))
		defuseCopy++
	}
	hazards := BuildHazardCards(mode, n)
	drawPile = append(drawPile, hazards...)
	ShuffleCards(rng, drawPile)

	totalDeck := len(drawPile)
	for i := range players {
		totalDeck += len(players[i].Hand)
	}

	g := &GameState{
		MatchID:            cfg.MatchID,
		RoomCode:           cfg.RoomCode,
		Mode:               mode,
		TableTheme:         theme,
		TurnTimeoutSec:     NormalizeTurnTimeoutSec(cfg.TurnTimeoutSec),
		NopeWindowMs:       NormalizeNopeWindowMs(cfg.NopeWindowMs),
		TotalDeckSize:      totalDeck,
		Phase:              PhaseWaitingTurn,
		TurnNumber:         1,
		Direction:          1,
		CurrentPlayerIndex: 0,
		TurnsRemaining:     1,
		UnderAttack:        false,
		Players:            players,
		DrawPile:           drawPile,
		DiscardPile:        []Card{},
		ActionLog:          []ActionLogEntry{},
		RNG:                rng,
		NowMsFn:            nowFn,
	}

	g.appendLog("", "", "match_start", "", "", fmt.Sprintf("Ván Mèo Nổ Đại Chiến bắt đầu! %d người chơi cùng %d lá trong chồng bài.", n, len(g.DrawPile)))
	return g, nil
}

func (g *GameState) nowMs() int64 {
	if g.NowMsFn != nil {
		return g.NowMsFn()
	}
	return time.Now().UTC().UnixMilli()
}

// ApplyAction validates and applies one authoritative player or AI action.
func (g *GameState) ApplyAction(actorID string, payload ActionPayload) error {
	if g == nil {
		return ErrInvalidAction
	}
	if payload.Action == ActionSendEmote {
		return g.applySendEmote(actorID, payload.EmoteID)
	}
	if g.Phase == PhaseMatchOver {
		return ErrGameAlreadyOver
	}

	switch payload.Action {
	case ActionPlayCard:
		return g.applyPlayCard(actorID, payload)
	case ActionPlayCombo:
		return g.applyPlayCombo(actorID, payload)
	case ActionPlayNope:
		return g.applyPlayNope(actorID, payload)
	case ActionPassNope:
		return g.applyPassNope(actorID)
	case ActionResolveNope:
		return g.applyResolveNope(actorID)
	case ActionDrawCard:
		return g.applyDrawCard(actorID)
	case ActionGiveFavorCard:
		return g.applyGiveFavorCard(actorID, payload)
	case ActionPlaceBomb:
		return g.applyPlaceBomb(actorID, payload.InsertIndex)
	case ActionPlaceImploding:
		return g.applyPlaceImploding(actorID, payload.InsertIndex)
	case ActionCommitAlterFuture:
		return g.applyCommitAlterFuture(actorID, payload.OrderedCardIDs)
	case ActionPlaceBury:
		return g.applyPlaceBury(actorID, payload.InsertIndex)
	case ActionDismissPeek:
		return g.applyDismissPeek(actorID)
	default:
		return ErrInvalidAction
	}
}

func (g *GameState) playerIndexByID(id string) int {
	for i := range g.Players {
		if g.Players[i].ID == id {
			return i
		}
	}
	return -1
}

func (g *GameState) aliveCount() int {
	count := 0
	for i := range g.Players {
		if g.Players[i].Alive {
			count++
		}
	}
	return count
}

func (g *GameState) nextAliveIndex(from int, dir int) int {
	n := len(g.Players)
	if n == 0 {
		return 0
	}
	if dir >= 0 {
		dir = 1
	} else {
		dir = -1
	}
	for step := 1; step <= n; step++ {
		idx := (from + step*dir + n*step) % n
		if g.Players[idx].Alive {
			return idx
		}
	}
	return from
}

func (g *GameState) hasAnyAliveOpponent(actorID string) bool {
	for i := range g.Players {
		if g.Players[i].Alive && g.Players[i].ID != actorID {
			return true
		}
	}
	return false
}

func (g *GameState) hasAnyTargetWithCards(actorID string) bool {
	for i := range g.Players {
		if g.Players[i].Alive && g.Players[i].ID != actorID && len(g.Players[i].Hand) > 0 {
			return true
		}
	}
	return false
}

func (g *GameState) countHazardsInDrawPile() int {
	c := 0
	for _, card := range g.DrawPile {
		if IsHazardCard(card.Code) {
			c++
		}
	}
	return c
}

func (g *GameState) findCardInHand(playerIdx int, cardID string) int {
	hand := g.Players[playerIdx].Hand
	for i := range hand {
		if hand[i].ID == cardID {
			return i
		}
	}
	return -1
}

func (g *GameState) findCardCodeInHand(playerIdx int, code CardCode) int {
	hand := g.Players[playerIdx].Hand
	for i := range hand {
		if hand[i].Code == code {
			return i
		}
	}
	return -1
}

func (g *GameState) playerHasCode(playerIdx int, code CardCode) bool {
	return g.findCardCodeInHand(playerIdx, code) >= 0
}

func removeCardAt(cards *[]Card, idx int) Card {
	s := *cards
	c := s[idx]
	copy(s[idx:], s[idx+1:])
	*cards = s[:len(s)-1]
	return c
}

func insertCardAt(cards *[]Card, idx int, c Card) {
	s := *cards
	if idx < 0 {
		idx = 0
	}
	if idx > len(s) {
		idx = len(s)
	}
	s = append(s, Card{})
	copy(s[idx+1:], s[idx:])
	s[idx] = c
	*cards = s
}

func (g *GameState) clearPeek() {
	g.PeekOwnerID = ""
	g.PrivatePeekCards = nil
	g.aiKnownOwnerID = ""
	g.aiKnownTopHazard = false
}

func (g *GameState) consumeOneTurn() {
	if g.Phase == PhaseMatchOver {
		return
	}
	g.TurnsRemaining--
	if g.TurnsRemaining <= 0 {
		g.TurnsRemaining = 1
		g.UnderAttack = false
		g.CurrentPlayerIndex = g.nextAliveIndex(g.CurrentPlayerIndex, g.Direction)
	}
	g.TurnNumber++
}

func (g *GameState) handleDrawnCard(actorIdx int, card Card) {
	p := &g.Players[actorIdx]
	p.CardsDrawn++
	g.clearPeek()

	if card.Code == CodeImplodingKitten {
		if !card.FaceUp {
			card.FaceUp = true
			p.IsBlind = false
			cp := card
			g.PendingBombCard = &cp
			g.PendingBombActorID = p.ID
			g.PendingBombEndsTurn = true
			g.Phase = PhaseAwaitingImplodingPlace
			g.emitCallout("imploding_reveal", "IMPLODING!", "purple", p.ID)
			g.appendLog(p.ID, p.DisplayName, "imploding_reveal", CodeImplodingKitten, "", fmt.Sprintf("%s rút trúng Mèo Tự Hủy úp! Lật ngửa lá bài và đặt lại vào chồng bài.", p.DisplayName))
			return
		}
		g.emitCallout("imploding_ko", "IMPLODING!", "purple", p.ID)
		g.appendLog(p.ID, p.DisplayName, "imploding_ko", CodeImplodingKitten, "", fmt.Sprintf("%s rút phải Mèo Tự Hủy đang ngửa và bị loại ngay lập tức (không thể Gỡ Bom)!", p.DisplayName))
		g.eliminatePlayer(actorIdx, card, "imploding_kitten")
		return
	}

	if card.Code == CodeExplodingKitten {
		g.handleExplodingKitten(actorIdx, card, true, true)
		return
	}

	// Safe card draw: clear Blind Curse and end 1 turn.
	p.Hand = append(p.Hand, card)
	wasBlind := p.IsBlind
	p.IsBlind = false
	if wasBlind {
		g.appendLog(p.ID, p.DisplayName, "draw_safe", "", "", fmt.Sprintf("%s rút 1 lá bài an toàn và hóa giải Lời Nguyền Mù Bài.", p.DisplayName))
	} else {
		g.appendLog(p.ID, p.DisplayName, "draw_safe", "", "", fmt.Sprintf("%s rút 1 lá bài an toàn.", p.DisplayName))
	}
	g.consumeOneTurn()
}

func (g *GameState) handleExplodingKitten(actorIdx int, card Card, allowStreaking bool, endsTurn bool) {
	p := &g.Players[actorIdx]

	// Streaking Kitten passive: safely keep up to 1 Exploding Kitten in hand.
	if allowStreaking && g.playerHasCode(actorIdx, CodeStreakingKitten) && !g.playerHasCode(actorIdx, CodeExplodingKitten) {
		p.Hand = append(p.Hand, card)
		p.IsBlind = false
		if endsTurn {
			// Zero-leak log: opponents must not know the Streaking Kitten holder just kept a bomb!
			g.appendLog(p.ID, p.DisplayName, "draw_safe", "", "", fmt.Sprintf("%s rút 1 lá bài an toàn.", p.DisplayName))
			g.consumeOneTurn()
		} else {
			g.Phase = PhaseWaitingTurn
		}
		return
	}

	// Auto-Defuse if holding at least one Defuse card.
	if defIdx := g.findCardCodeInHand(actorIdx, CodeDefuse); defIdx >= 0 {
		defCard := removeCardAt(&p.Hand, defIdx)
		g.DiscardPile = append(g.DiscardPile, defCard)
		p.DefusesUsed++
		g.DefusesUsed++
		p.IsBlind = false
		cp := card
		g.PendingBombCard = &cp
		g.PendingBombActorID = p.ID
		g.PendingBombEndsTurn = endsTurn
		g.Phase = PhaseAwaitingDefusePlace
		g.emitCallout("defused", "DEFUSED!", "emerald", p.ID)
		g.appendLog(p.ID, p.DisplayName, "defuse", CodeDefuse, "", fmt.Sprintf("%s kích hoạt Gỡ Bom kịp thời! Đang bí mật nhét lại Mèo Nổ vào chồng bài.", p.DisplayName))
		return
	}

	// No Streaking shield and no Defuse -> KA-BOOM!
	g.emitCallout("kaboom", "KA-BOOM!", "rose", p.ID)
	g.appendLog(p.ID, p.DisplayName, "explode", CodeExplodingKitten, "", fmt.Sprintf("%s không có Gỡ Bom và đã nổ tung bởi Mèo Nổ!", p.DisplayName))
	g.eliminatePlayer(actorIdx, card, "exploding_kitten")
}

func (g *GameState) eliminatePlayer(idx int, hazard Card, reason string) {
	p := &g.Players[idx]
	// Conserve every card: move the triggering hazard and the eliminated player's hand to DiscardPile.
	g.DiscardPile = append(g.DiscardPile, hazard)
	if len(p.Hand) > 0 {
		g.DiscardPile = append(g.DiscardPile, p.Hand...)
		p.Hand = []Card{}
	}
	p.Alive = false
	p.Eliminated = true
	p.IsBlind = false
	g.EliminationCount++
	p.EliminatedOrder = g.EliminationCount
	p.EliminatedBy = reason
	if g.PeekOwnerID == p.ID {
		g.clearPeek()
	}

	// Check for Last Survivor victory.
	if g.aliveCount() <= 1 {
		winnerIdx := -1
		for i := range g.Players {
			if g.Players[i].Alive {
				winnerIdx = i
				break
			}
		}
		if winnerIdx >= 0 {
			g.WinnerID = g.Players[winnerIdx].ID
			g.CurrentPlayerIndex = winnerIdx
			g.emitCallout("victory", "VICTORY!", "amber", g.WinnerID)
			g.appendLog(g.WinnerID, g.Players[winnerIdx].DisplayName, "victory", "", "", fmt.Sprintf("%s là chiến binh mèo sống sót cuối cùng và giành chiến thắng!", g.Players[winnerIdx].DisplayName))
		}
		g.Phase = PhaseMatchOver
		g.PendingAction = nil
		g.PendingFavor = nil
		g.PendingBombCard = nil
		g.PendingBombActorID = ""
		g.PendingBuryCard = nil
		g.FinalStandings = ComputeFinalStandings(g)
		return
	}

	g.Phase = PhaseWaitingTurn
	if idx == g.CurrentPlayerIndex {
		g.TurnsRemaining = 1
		g.UnderAttack = false
		g.CurrentPlayerIndex = g.nextAliveIndex(idx, g.Direction)
		g.TurnNumber++
	}
}

func (g *GameState) transferCardToPlayer(fromIdx, toIdx int, card Card) {
	if card.Code == CodeExplodingKitten {
		g.handleExplodingKitten(toIdx, card, true, false)
		return
	}

	g.Players[toIdx].Hand = append(g.Players[toIdx].Hand, card)

	// Streaking Kitten vulnerability: if fromIdx just lost Streaking Kitten while holding a bomb!
	if card.Code == CodeStreakingKitten {
		if bombIdx := g.findCardCodeInHand(fromIdx, CodeExplodingKitten); bombIdx >= 0 {
			bomb := removeCardAt(&g.Players[fromIdx].Hand, bombIdx)
			g.appendLog(
				g.Players[fromIdx].ID,
				g.Players[fromIdx].DisplayName,
				"streaking_lost_bomb",
				CodeExplodingKitten,
				"",
				fmt.Sprintf("%s vừa mất Mèo Trần Truồng nên Mèo Nổ trong tay lập tức kích hoạt!", g.Players[fromIdx].DisplayName),
			)
			g.handleExplodingKitten(fromIdx, bomb, false, false)
		}
	}
}

func (g *GameState) appendLog(actorID, actorName, kind string, cardCode CardCode, targetID, text string) {
	g.EventSeq++
	entry := ActionLogEntry{
		Seq:       g.EventSeq,
		Turn:      g.TurnNumber,
		ActorID:   actorID,
		ActorName: actorName,
		Kind:      kind,
		CardCode:  cardCode,
		TargetID:  targetID,
		Text:      text,
	}
	g.ActionLog = append(g.ActionLog, entry)
	if len(g.ActionLog) > MaxActionLogLength {
		g.ActionLog = g.ActionLog[len(g.ActionLog)-MaxActionLogLength:]
	}
}

func (g *GameState) emitCallout(kind, label, accent, actorID string) {
	g.CalloutSeq++
	g.LastCallout = &CalloutEvent{
		Seq:     g.CalloutSeq,
		Kind:    kind,
		Label:   label,
		Accent:  accent,
		ActorID: actorID,
	}
}

// AssertConservation verifies the strict Exploding Kittens card conservation invariant:
// len(drawPile) + len(discardPile) + sum(len(hand)) + pendingHeld === TotalDeckSize
// with zero duplicate card IDs.
func (g *GameState) AssertConservation() error {
	seen := make(map[string]string, g.TotalDeckSize)
	add := func(loc string, c Card) error {
		if c.ID == "" {
			return fmt.Errorf("empty card ID in %s", loc)
		}
		if prev, dup := seen[c.ID]; dup {
			return fmt.Errorf("duplicate card ID %q in %s and %s", c.ID, prev, loc)
		}
		seen[c.ID] = loc
		return nil
	}

	for _, c := range g.DrawPile {
		if err := add("drawPile", c); err != nil {
			return err
		}
	}
	for _, c := range g.DiscardPile {
		if err := add("discardPile", c); err != nil {
			return err
		}
	}
	for i := range g.Players {
		loc := fmt.Sprintf("player[%d]", i)
		for _, c := range g.Players[i].Hand {
			if err := add(loc, c); err != nil {
				return err
			}
		}
	}
	pendingHeld := 0
	if g.PendingBombCard != nil {
		pendingHeld++
		if err := add("pendingBombCard", *g.PendingBombCard); err != nil {
			return err
		}
	}
	if g.PendingBuryCard != nil {
		pendingHeld++
		if err := add("pendingBuryCard", *g.PendingBuryCard); err != nil {
			return err
		}
	}

	total := len(g.DrawPile) + len(g.DiscardPile) + pendingHeld
	for i := range g.Players {
		total += len(g.Players[i].Hand)
	}
	if total != g.TotalDeckSize {
		return fmt.Errorf("conservation violation: total=%d want=%d (draw=%d discard=%d pending=%d)",
			total, g.TotalDeckSize, len(g.DrawPile), len(g.DiscardPile), pendingHeld)
	}
	if len(seen) != g.TotalDeckSize {
		return fmt.Errorf("unique card count=%d want=%d", len(seen), g.TotalDeckSize)
	}
	return nil
}
