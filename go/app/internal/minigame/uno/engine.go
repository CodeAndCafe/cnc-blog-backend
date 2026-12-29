package uno

import (
	"fmt"
	"time"
)

// NewGame initializes a server-authoritative UNO match and deals Round 1.
func NewGame(cfg NewGameConfig) (*GameState, error) {
	if len(cfg.Players) < MinPlayers || len(cfg.Players) > MaxPlayers {
		return nil, fmt.Errorf("số người chơi phải từ %d đến %d", MinPlayers, MaxPlayers)
	}
	rules := NormalizeRules(cfg.Rules)
	theme := cfg.TableTheme
	if !IsValidTableTheme(theme) {
		theme = DefaultTableThemeForMode(rules.Mode)
	}
	nowFn := cfg.NowMs
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}

	players := make([]PlayerState, len(cfg.Players))
	for i, pc := range cfg.Players {
		av := pc.AvatarID
		if !IsValidAvatarID(av) {
			av = OrderedAvatarIDs[i%len(OrderedAvatarIDs)]
		}
		diff := pc.AIDifficulty
		if pc.IsAI && !IsValidDifficulty(diff) {
			diff = AIMedium
		}
		initELO := pc.CurrentELO
		if pc.IsAI {
			initELO = BotELOAnchor(diff)
		} else if initELO <= 0 {
			initELO = DefaultInitialELO
		}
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
			InitialELO:    initELO,
			MatchesPlayed: pc.MatchesPlayed,
		}
	}

	g := &GameState{
		MatchID:     cfg.MatchID,
		RoomCode:    cfg.RoomCode,
		Rules:       rules,
		TableTheme:  theme,
		Phase:       PhaseWaitingTurn,
		RoundNumber: 1,
		TurnNumber:  1,
		Direction:   1,
		ActiveColor: ColorRed,
		Players:     players,
		RNG:         NewRNG(cfg.Seed),
		NowMsFn:     nowFn,
	}

	g.dealRound()
	return g, nil
}

func (g *GameState) nowMs() int64 {
	if g.NowMsFn != nil {
		return g.NowMsFn()
	}
	return time.Now().UnixMilli()
}

func (g *GameState) playerIndexByID(id string) int {
	for i := range g.Players {
		if g.Players[i].ID == id {
			return i
		}
	}
	return -1
}

// ActivePlayerCount returns the number of non-eliminated players in the current round.
func (g *GameState) ActivePlayerCount() int {
	n := 0
	for i := range g.Players {
		if !g.Players[i].Eliminated {
			n++
		}
	}
	return n
}

func (g *GameState) nextActiveIndex(fromIdx, dir int) int {
	n := len(g.Players)
	if n == 0 {
		return 0
	}
	step := 1
	if dir < 0 {
		step = -1
	}
	idx := fromIdx
	for i := 0; i < n; i++ {
		idx = (idx + step + n) % n
		if !g.Players[idx].Eliminated {
			return idx
		}
	}
	return fromIdx
}

func (g *GameState) appendLog(entry ActionLogEntry) {
	g.EventSeq++
	entry.Seq = g.EventSeq
	entry.Round = g.RoundNumber
	entry.Turn = g.TurnNumber
	if entry.ActorName == "" && entry.ActorID != "" {
		if idx := g.playerIndexByID(entry.ActorID); idx >= 0 {
			entry.ActorName = g.Players[idx].DisplayName
		}
	}
	g.ActionLog = append(g.ActionLog, entry)
	if len(g.ActionLog) > MaxActionLogLength {
		g.ActionLog = g.ActionLog[len(g.ActionLog)-MaxActionLogLength:]
	}
}

func (g *GameState) setCallout(kind, label string, color Color, actorID string) {
	g.CalloutSeq++
	g.LastCallout = &CalloutEvent{
		Seq:     g.CalloutSeq,
		Kind:    kind,
		Label:   label,
		Color:   color,
		ActorID: actorID,
	}
}

func (g *GameState) dealRound() {
	deck := BuildDeck(g.Rules.Mode)
	ShuffleCards(deck, g.RNG)

	g.DrawPile = deck
	g.DiscardPile = nil
	g.PendingDrawCount = 0
	g.StackMinPenalty = 0
	g.DrawnCardID = ""
	g.OpeningWildPending = false
	g.PendingWild = nil
	g.PendingChallenge = nil
	g.LastChallengeResult = nil
	g.LastCallout = nil
	g.LastMercyAttackerID = ""
	g.ConsecutiveNoPlayTurns = 0
	g.RoundWinnerID = ""
	g.RoundEndReason = ""
	g.Direction = 1
	g.CurrentPlayerIndex = 0
	g.Phase = PhaseWaitingTurn

	for i := range g.Players {
		p := &g.Players[i]
		p.Hand = make([]Card, 0, InitialHandSize)
		p.RoundPoints = 0
		p.Eliminated = false
		p.UnoPreArmed = false
		p.UnoCalled = false
		p.UnoVulnerable = false
		p.UnoExposedAtMs = 0
	}

	// Deal 7 cards per player.
	for c := 0; c < InitialHandSize; c++ {
		for i := range g.Players {
			card, _ := g.drawOneCard()
			g.Players[i].Hand = append(g.Players[i].Hand, card)
		}
	}

	// Flip opening discard card; any Wild Draw returns to drawPile and reshuffles.
	var first Card
	for {
		card, ok := g.drawOneCard()
		if !ok {
			break
		}
		if isWildDrawCard(card.Code) {
			g.DrawPile = append(g.DrawPile, card)
			ShuffleCards(g.DrawPile, g.RNG)
			continue
		}
		first = card
		break
	}
	g.DiscardPile = []Card{first}
	g.DiscardVersion++

	dealerIdx := len(g.Players) - 1
	firstCopy := first
	g.appendLog(ActionLogEntry{
		Kind: "round_start",
		Card: &firstCopy,
		Text: fmt.Sprintf("Ván %d bắt đầu với lá %s", g.RoundNumber, FormatCardNameVi(first)),
	})

	switch first.Code {
	case CodeWild:
		g.ActiveColor = ColorRed
		g.CurrentPlayerIndex = 0
		g.Phase = PhaseAwaitingColor
		g.OpeningWildPending = true
		g.setCallout("wild", "WILD!", ColorWild, g.Players[0].ID)
	case CodeSkip:
		g.ActiveColor = first.Color
		g.CurrentPlayerIndex = g.nextActiveIndex(0, 1)
		g.Phase = PhaseWaitingTurn
		g.setCallout("skip", "SKIP!", first.Color, g.Players[0].ID)
	case CodeSkipEveryone:
		g.ActiveColor = first.Color
		g.CurrentPlayerIndex = dealerIdx
		g.Phase = PhaseWaitingTurn
		g.setCallout("skip_everyone", "SKIP EVERYONE!", first.Color, g.Players[dealerIdx].ID)
	case CodeRev:
		g.ActiveColor = first.Color
		g.Direction = -1
		g.CurrentPlayerIndex = dealerIdx
		g.Phase = PhaseWaitingTurn
		g.setCallout("reverse", "REVERSE!", first.Color, g.Players[dealerIdx].ID)
	case CodeD2:
		g.ActiveColor = first.Color
		g.drawCardsForPlayer(0, 2)
		g.CurrentPlayerIndex = g.nextActiveIndex(0, 1)
		g.Phase = PhaseWaitingTurn
		g.setCallout("stack", "+2!", first.Color, g.Players[0].ID)
	default:
		// 0, 7, DISCARDALL, and numbers act as plain colored opening cards.
		g.ActiveColor = first.Color
		g.CurrentPlayerIndex = 0
		g.Phase = PhaseWaitingTurn
	}
}

func (g *GameState) drawOneCard() (Card, bool) {
	if len(g.DrawPile) == 0 {
		if len(g.DiscardPile) <= 1 {
			return Card{}, false
		}
		top := g.DiscardPile[len(g.DiscardPile)-1]
		recycled := make([]Card, len(g.DiscardPile)-1)
		copy(recycled, g.DiscardPile[:len(g.DiscardPile)-1])
		g.DiscardPile = []Card{top}
		ShuffleCards(recycled, g.RNG)
		g.DrawPile = recycled
	}
	n := len(g.DrawPile)
	card := g.DrawPile[n-1]
	g.DrawPile = g.DrawPile[:n-1]
	return card, true
}

func (g *GameState) checkMercyElimination(playerIdx int) bool {
	if g.Rules.MercyLimit <= 0 {
		return false
	}
	p := &g.Players[playerIdx]
	if p.Eliminated || len(p.Hand) < g.Rules.MercyLimit {
		return false
	}

	p.Eliminated = true
	p.MercyElimCount++
	p.UnoPreArmed = false
	p.UnoCalled = false
	p.UnoVulnerable = false
	p.UnoExposedAtMs = 0

	if g.LastMercyAttackerID != "" && g.LastMercyAttackerID != p.ID {
		if atkIdx := g.playerIndexByID(g.LastMercyAttackerID); atkIdx >= 0 {
			g.Players[atkIdx].MercyKOsCaused++
		}
	}

	// Return all 25+ cards to drawPile and reshuffle (strict card conservation).
	g.DrawPile = append(g.DrawPile, p.Hand...)
	p.Hand = nil
	ShuffleCards(g.DrawPile, g.RNG)

	g.PendingDrawCount = 0
	g.StackMinPenalty = 0
	g.LastMercyAttackerID = ""

	g.appendLog(ActionLogEntry{
		ActorID: p.ID,
		Kind:    "mercy_ko",
		Count:   g.Rules.MercyLimit,
		Text:    fmt.Sprintf("%s bị loại Mercy KO (>= %d lá)!", p.DisplayName, g.Rules.MercyLimit),
	})
	g.setCallout("mercy_ko", "MERCY KO!", g.ActiveColor, p.ID)

	if g.ActivePlayerCount() == 1 {
		for i := range g.Players {
			if !g.Players[i].Eliminated {
				g.finishRound(i, "mercy_last_standing", true)
				break
			}
		}
	}
	return true
}

func (g *GameState) drawCardsForPlayer(playerIdx int, count int) (drawn []Card, eliminated bool, exhausted bool) {
	drawn = make([]Card, 0, count)
	for i := 0; i < count; i++ {
		card, ok := g.drawOneCard()
		if !ok {
			return drawn, false, true
		}
		p := &g.Players[playerIdx]
		p.Hand = append(p.Hand, card)
		drawn = append(drawn, card)
		if len(p.Hand) > 1 {
			p.UnoPreArmed = false
			p.UnoCalled = false
			p.UnoVulnerable = false
			p.UnoExposedAtMs = 0
		}
		if g.checkMercyElimination(playerIdx) {
			return drawn, true, false
		}
	}
	return drawn, false, false
}

func (g *GameState) closeOtherUnoWindows(actorID string) {
	for i := range g.Players {
		if g.Players[i].ID != actorID && g.Players[i].UnoVulnerable {
			g.Players[i].UnoVulnerable = false
			g.Players[i].UnoExposedAtMs = 0
		}
	}
}

func (g *GameState) syncPostPlayUnoState(playerIdx int) {
	p := &g.Players[playerIdx]
	if len(p.Hand) == 1 {
		if p.UnoPreArmed {
			p.UnoPreArmed = false
			p.UnoCalled = true
			p.UnoVulnerable = false
			p.UnoExposedAtMs = 0
		} else {
			p.UnoCalled = false
			p.UnoVulnerable = true
			p.UnoExposedAtMs = g.nowMs()
		}
		return
	}
	p.UnoPreArmed = false
	p.UnoCalled = false
	p.UnoVulnerable = false
	p.UnoExposedAtMs = 0
}

func (g *GameState) syncPassiveUnoSafety(playerIdx int) {
	p := &g.Players[playerIdx]
	p.UnoPreArmed = false
	if len(p.Hand) == 1 {
		p.UnoCalled = true
		p.UnoVulnerable = false
		p.UnoExposedAtMs = 0
		return
	}
	p.UnoCalled = false
	p.UnoVulnerable = false
	p.UnoExposedAtMs = 0
}

func (g *GameState) finishRound(winnerIdx int, reason string, lastStandingBonus bool) {
	points := 0
	for i := range g.Players {
		if i == winnerIdx {
			continue
		}
		points += HandPoints(g.Players[i].Hand)
	}
	if lastStandingBonus {
		points += LastStandingBonus
	}

	w := &g.Players[winnerIdx]
	w.RoundPoints = points
	w.Score += points
	if points > w.BestRoundScore {
		w.BestRoundScore = points
	}
	g.RoundWinnerID = w.ID
	g.RoundEndReason = reason
	g.PendingDrawCount = 0
	g.StackMinPenalty = 0
	g.PendingChallenge = nil
	g.PendingWild = nil
	g.DrawnCardID = ""

	g.appendLog(ActionLogEntry{
		ActorID: w.ID,
		Kind:    "round_over",
		Count:   points,
		Text:    fmt.Sprintf("%s thắng ván %d (+%d điểm)!", w.DisplayName, g.RoundNumber, points),
	})
	g.setCallout("victory", "UNO VICTORY!", g.ActiveColor, w.ID)

	if g.Rules.TargetScore <= 0 || w.Score >= g.Rules.TargetScore {
		g.Phase = PhaseMatchOver
		g.MatchWinnerID = w.ID
		g.FinalStandings = ComputeFinalStandings(g)
		return
	}
	g.Phase = PhaseRoundOver
}

func (g *GameState) finishRoundStalemate() {
	bestIdx := -1
	bestPts := -1
	bestCards := -1
	for i := range g.Players {
		if g.Players[i].Eliminated {
			continue
		}
		pts := HandPoints(g.Players[i].Hand)
		cards := len(g.Players[i].Hand)
		if bestIdx < 0 || pts < bestPts || (pts == bestPts && cards < bestCards) {
			bestIdx = i
			bestPts = pts
			bestCards = cards
		}
	}
	if bestIdx < 0 {
		bestIdx = 0
	}
	g.finishRound(bestIdx, "stalemate", false)
}

func findCardInHand(hand []Card, cardID string) (Card, bool) {
	for _, c := range hand {
		if c.ID == cardID {
			return c, true
		}
	}
	return Card{}, false
}
