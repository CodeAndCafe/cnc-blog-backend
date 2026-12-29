package uno

// ProjectedPlayerState is the viewer-sanitized seat state.
// Hand is populated ONLY for the viewer's own seat; all other seats receive an empty slice.
type ProjectedPlayerState struct {
	ID                   string       `json:"id"`
	SeatIndex            int          `json:"seatIndex"`
	PlayerType           PlayerType   `json:"playerType"`
	PlayerID             *string      `json:"playerId,omitempty"`
	DisplayName          string       `json:"displayName"`
	Username             string       `json:"username,omitempty"`
	AvatarURL            string       `json:"avatarUrl,omitempty"`
	AvatarSeed           string       `json:"avatarSeed,omitempty"`
	AvatarID             AvatarID     `json:"avatarId"`
	IsAI                 bool         `json:"isAi"`
	AIDifficulty         AIDifficulty `json:"aiDifficulty,omitempty"`
	Hand                 []Card       `json:"hand"`
	CardCount            int          `json:"cardCount"`
	Score                int          `json:"score"`
	RoundPoints          int          `json:"roundPoints"`
	RoundScore           int          `json:"roundScore"`
	Eliminated           bool         `json:"eliminated"`
	UnoPreArmed          bool         `json:"unoPreArmed"`
	UnoCalled            bool         `json:"unoCalled"`
	UnoVulnerable        bool         `json:"unoVulnerable"`
	UnoVulnerableSinceMs *int64       `json:"unoVulnerableSinceMs,omitempty"`
	CanBeCaught          bool         `json:"canBeCaught"`
	CardsPlayed          int          `json:"cardsPlayed"`
	UnoCalls             int          `json:"unoCalls"`
	UnoCatches           int          `json:"unoCatches"`
}

// ProjectedPendingWild exposes ONLY public Wild color-selection metadata while in awaiting_color.
// Bluff verification fields (HadMatchingColor, MatchingColorCard) are strictly omitted!
type ProjectedPendingWild struct {
	CardID                string `json:"cardId"`
	Context               string `json:"context"` // "first_discard" | "play"
	ActorID               string `json:"actorId"`
	PriorActiveColor      Color  `json:"priorActiveColor"`
	PendingDrawBeforePlay int    `json:"pendingDrawBeforePlay"`
}

// ProjectedChallengeState exposes ONLY public Wild+4 challenge info before resolution.
// HadMatchingColor and MatchingColorCard are strictly omitted until resolved!
type ProjectedChallengeState struct {
	OffenderID            string `json:"offenderId"`
	ChallengerID          string `json:"challengerId"`
	ActiveColorBeforePlay Color  `json:"activeColorBeforePlay"`
	PriorActiveColor      Color  `json:"priorActiveColor"`
	ChosenColor           Color  `json:"chosenColor"`
	CanStackDraw4         bool   `json:"canStackDraw4"`
	OffenderHadZeroCards  bool   `json:"offenderHadZeroCards"`
}

// ProjectedGameState is the strictly anti-cheat, viewer-scoped match snapshot.
// DrawPile is NEVER included on this struct; only DrawPileCount and DiscardPreview (last 5 cards).
type ProjectedGameState struct {
	MatchID             string                   `json:"matchId"`
	RoomCode            string                   `json:"roomCode"`
	Mode                Mode                     `json:"mode"`
	DeckSize            int                      `json:"deckSize"`
	Rules               RulesConfig              `json:"rules"`
	TableTheme          TableTheme               `json:"tableTheme"`
	Phase               Phase                    `json:"phase"`
	RoundNumber         int                      `json:"roundNumber"`
	TurnNumber          int                      `json:"turnNumber"`
	Direction           int                      `json:"direction"`
	CurrentPlayerIndex  int                      `json:"currentPlayerIndex"`
	CurrentPlayerID     string                   `json:"currentPlayerId"`
	ActiveColor         Color                    `json:"activeColor"`
	DrawPileCount       int                      `json:"drawPileCount"`
	DiscardCount        int                      `json:"discardCount"`
	DiscardVersion      int64                    `json:"discardVersion"`
	TopDiscard          *Card                    `json:"topDiscard"`
	DiscardPreview      []Card                   `json:"discardPreview"`
	PendingDrawCount    int                      `json:"pendingDrawCount"`
	StackMinPenalty     int                      `json:"stackMinPenalty"`
	DrawnCardID         string                   `json:"drawnCardId,omitempty"`
	PendingDrawnCardID  string                   `json:"pendingDrawnCardId,omitempty"`
	PendingSwapActorID  string                   `json:"pendingSwapActorId,omitempty"`
	PendingWildActorID  string                   `json:"pendingWildActorId,omitempty"`
	PendingWild         *ProjectedPendingWild    `json:"pendingWild,omitempty"`
	PlayableCardIDs     []string                 `json:"playableCardIds"`
	PendingChallenge    *ProjectedChallengeState `json:"pendingChallenge,omitempty"`
	LastChallengeResult *ChallengeResult         `json:"lastChallengeResult,omitempty"`
	RoundWinnerID       string                   `json:"roundWinnerId,omitempty"`
	RoundEndReason      string                   `json:"roundEndReason,omitempty"`
	RoundWinReason      string                   `json:"roundWinReason,omitempty"`
	RoundPointsAwarded  int                      `json:"roundPointsAwarded,omitempty"`
	MatchWinnerID       string                   `json:"matchWinnerId,omitempty"`
	Players             []ProjectedPlayerState   `json:"players"`
	Standings           []Standing               `json:"standings,omitempty"`
	ActionLog           []ActionLogEntry         `json:"actionLog"`
	LastEmote           *EmoteEvent              `json:"lastEmote,omitempty"`
	LastCallout         *CalloutEvent            `json:"lastCallout,omitempty"`
}

// ProjectForViewer constructs a zero-leak viewer-sanitized snapshot of g.
// Only viewerActorID's own seat contains Hand cards; every opponent seat receives an empty Hand
// and only CardCount. DrawPile cards are never exposed.
func (g *GameState) ProjectForViewer(viewerActorID string) *ProjectedGameState {
	if g == nil {
		return nil
	}

	nowMs := g.nowMs()
	players := make([]ProjectedPlayerState, len(g.Players))
	roundPointsAwarded := 0
	for i := range g.Players {
		p := &g.Players[i]
		hand := []Card{}
		unoPreArmed := false
		if viewerActorID != "" && p.ID == viewerActorID {
			hand = make([]Card, len(p.Hand))
			copy(hand, p.Hand)
			unoPreArmed = p.UnoPreArmed
		}
		var pidPtr *string
		if !p.IsAI && p.ID != "" {
			cp := p.ID
			pidPtr = &cp
		}
		var vulnSince *int64
		if p.UnoVulnerable && p.UnoExposedAtMs > 0 {
			ts := p.UnoExposedAtMs
			vulnSince = &ts
		}
		if p.ID == g.RoundWinnerID {
			roundPointsAwarded = p.RoundPoints
		}
		canBeCaught := p.UnoVulnerable && !p.Eliminated && len(p.Hand) == 1 && (nowMs-p.UnoExposedAtMs) >= UnoCatchGraceMs
		players[i] = ProjectedPlayerState{
			ID:                   p.ID,
			SeatIndex:            p.SeatIndex,
			PlayerType:           p.PlayerType,
			PlayerID:             pidPtr,
			DisplayName:          p.DisplayName,
			Username:             p.Username,
			AvatarURL:            p.AvatarURL,
			AvatarSeed:           p.AvatarSeed,
			AvatarID:             p.AvatarID,
			IsAI:                 p.IsAI,
			AIDifficulty:         p.AIDifficulty,
			Hand:                 hand,
			CardCount:            len(p.Hand),
			Score:                p.Score,
			RoundPoints:          p.RoundPoints,
			RoundScore:           p.RoundPoints,
			Eliminated:           p.Eliminated,
			UnoPreArmed:          unoPreArmed,
			UnoCalled:            p.UnoCalled,
			UnoVulnerable:        p.UnoVulnerable,
			UnoVulnerableSinceMs: vulnSince,
			CanBeCaught:          canBeCaught,
			CardsPlayed:          p.CardsPlayed,
			UnoCalls:             p.UnoCallsCount,
			UnoCatches:           p.UnoCatches,
		}
	}

	var topDiscard *Card
	discardPreview := []Card{}
	if len(g.DiscardPile) > 0 {
		top := g.DiscardPile[len(g.DiscardPile)-1]
		topDiscard = &top
		start := len(g.DiscardPile) - 5
		if start < 0 {
			start = 0
		}
		discardPreview = make([]Card, len(g.DiscardPile)-start)
		copy(discardPreview, g.DiscardPile[start:])
	}

	curID := ""
	if g.CurrentPlayerIndex >= 0 && g.CurrentPlayerIndex < len(g.Players) {
		curID = g.Players[g.CurrentPlayerIndex].ID
	}

	drawnID := ""
	if g.Phase == PhaseAwaitingDrawnDecision && viewerActorID != "" && viewerActorID == curID {
		drawnID = g.DrawnCardID
	}

	pendingSwapActor := ""
	if g.Phase == PhaseAwaitingSwapTarget {
		pendingSwapActor = curID
	}

	pendingWildActor := ""
	var pendingWild *ProjectedPendingWild
	if g.Phase == PhaseAwaitingColor {
		pendingWildActor = curID
		if g.OpeningWildPending {
			cardID := ""
			if topDiscard != nil {
				cardID = topDiscard.ID
			}
			pendingWild = &ProjectedPendingWild{
				CardID:                cardID,
				Context:               "first_discard",
				ActorID:               curID,
				PriorActiveColor:      g.ActiveColor,
				PendingDrawBeforePlay: 0,
			}
		} else if g.PendingWild != nil {
			pendingWild = &ProjectedPendingWild{
				CardID:                g.PendingWild.Card.ID,
				Context:               "play",
				ActorID:               g.PendingWild.ActorID,
				PriorActiveColor:      g.PendingWild.ActiveColorBeforePlay,
				PendingDrawBeforePlay: g.PendingWild.PendingDrawBeforePlay,
			}
		}
	}

	playable := []string{}
	if viewerActorID != "" {
		playable = g.PlayableCardIDs(viewerActorID)
	}

	var pendingCh *ProjectedChallengeState
	if g.PendingChallenge != nil {
		offIdx := g.playerIndexByID(g.PendingChallenge.OffenderID)
		offZero := offIdx >= 0 && len(g.Players[offIdx].Hand) == 0
		pendingCh = &ProjectedChallengeState{
			OffenderID:            g.PendingChallenge.OffenderID,
			ChallengerID:          g.PendingChallenge.ChallengerID,
			ActiveColorBeforePlay: g.PendingChallenge.ActiveColorBeforePlay,
			PriorActiveColor:      g.PendingChallenge.ActiveColorBeforePlay,
			ChosenColor:           g.PendingChallenge.ChosenColor,
			CanStackDraw4:         g.CanStackOnChallenge(),
			OffenderHadZeroCards:  offZero,
		}
	}

	var lastCh *ChallengeResult
	if g.LastChallengeResult != nil {
		cp := *g.LastChallengeResult
		if g.LastChallengeResult.RevealedColorMatch != nil {
			cardCp := *g.LastChallengeResult.RevealedColorMatch
			cp.RevealedColorMatch = &cardCp
		}
		lastCh = &cp
	}

	var standings []Standing
	if len(g.FinalStandings) > 0 {
		standings = make([]Standing, len(g.FinalStandings))
		copy(standings, g.FinalStandings)
	}

	logCopy := make([]ActionLogEntry, len(g.ActionLog))
	for i := range g.ActionLog {
		logCopy[i] = g.ActionLog[i]
		if g.ActionLog[i].Card != nil {
			c := *g.ActionLog[i].Card
			logCopy[i].Card = &c
		}
	}

	var emoteCopy *EmoteEvent
	if g.LastEmote != nil {
		e := *g.LastEmote
		emoteCopy = &e
	}

	var calloutCopy *CalloutEvent
	if g.LastCallout != nil {
		c := *g.LastCallout
		calloutCopy = &c
	}

	winReason := g.RoundEndReason
	if winReason == "mercy_last_standing" {
		winReason = "last_standing"
	}

	return &ProjectedGameState{
		MatchID:             g.MatchID,
		RoomCode:            g.RoomCode,
		Mode:                g.Rules.Mode,
		DeckSize:            DeckSize(g.Rules.Mode),
		Rules:               g.Rules,
		TableTheme:          g.TableTheme,
		Phase:               g.Phase,
		RoundNumber:         g.RoundNumber,
		TurnNumber:          g.TurnNumber,
		Direction:           g.Direction,
		CurrentPlayerIndex:  g.CurrentPlayerIndex,
		CurrentPlayerID:     curID,
		ActiveColor:         g.ActiveColor,
		DrawPileCount:       len(g.DrawPile),
		DiscardCount:        len(g.DiscardPile),
		DiscardVersion:      g.DiscardVersion,
		TopDiscard:          topDiscard,
		DiscardPreview:      discardPreview,
		PendingDrawCount:    g.PendingDrawCount,
		StackMinPenalty:     g.StackMinPenalty,
		DrawnCardID:         drawnID,
		PendingDrawnCardID:  drawnID,
		PendingSwapActorID:  pendingSwapActor,
		PendingWildActorID:  pendingWildActor,
		PendingWild:         pendingWild,
		PlayableCardIDs:     playable,
		PendingChallenge:    pendingCh,
		LastChallengeResult: lastCh,
		RoundWinnerID:       g.RoundWinnerID,
		RoundEndReason:      g.RoundEndReason,
		RoundWinReason:      winReason,
		RoundPointsAwarded:  roundPointsAwarded,
		MatchWinnerID:       g.MatchWinnerID,
		Players:             players,
		Standings:           standings,
		ActionLog:           logCopy,
		LastEmote:           emoteCopy,
		LastCallout:         calloutCopy,
	}
}
