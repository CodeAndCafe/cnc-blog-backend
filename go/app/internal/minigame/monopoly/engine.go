package monopoly

import (
	"fmt"
	"math/rand/v2"
	"strings"
)

// NewGame initializes a complete server-authoritative Vietnamese Monopoly match,
// executes the turn-order roll-off (with tie re-rolls), shuffles both card decks,
// and positions the first player in PhasePreRoll.
func NewGame(
	id string,
	mode GameMode,
	rules GameRulesConfig,
	botDifficulty BotDifficulty,
	configs []PlayerConfig,
	seed uint64,
	customDice DiceRoller,
) (*GameState, error) {
	if len(configs) < MinPlayers || len(configs) > MaxPlayers {
		return nil, fmt.Errorf("số lượng người chơi phải từ %d đến %d", MinPlayers, MaxPlayers)
	}
	normRules := rules.Normalize()
	if mode != ModeOnline && mode != ModeSoloAI {
		mode = ModeSoloAI
	}
	if botDifficulty != BotEasy && botDifficulty != BotMedium && botDifficulty != BotHard {
		botDifficulty = BotMedium
	}

	var rng *rand.Rand
	if seed != 0 {
		rng = rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	} else {
		rng = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	}

	players := make([]PlayerState, len(configs))
	usedTokens := make(map[TokenID]bool, len(configs))
	for i, cfg := range configs {
		tok := cfg.TokenID
		if !IsValidTokenID(tok) || usedTokens[tok] {
			for _, spec := range CollectibleTokens {
				if !usedTokens[spec.ID] {
					tok = spec.ID
					break
				}
			}
		}
		usedTokens[tok] = true
		diff := cfg.BotDifficulty
		if cfg.PlayerType == PlayerTypeBot && diff == "" {
			diff = botDifficulty
		}
		elo := cfg.CurrentELO
		if elo <= 0 {
			elo = defaultELOForPlayer(cfg.PlayerType, diff)
		}
		players[i] = PlayerState{
			ID:            cfg.ID,
			SeatIndex:     i,
			PlayerType:    cfg.PlayerType,
			DisplayName:   strings.TrimSpace(cfg.DisplayName),
			Username:      strings.TrimSpace(cfg.Username),
			AvatarURL:     strings.TrimSpace(cfg.AvatarURL),
			AvatarSeed:    strings.TrimSpace(cfg.AvatarSeed),
			TokenID:       tok,
			BotDifficulty: diff,
			Cash:          StartingCashK,
			Position:      0,
			GOOJFCards:    []GOOJFCard{},
			CurrentELO:    elo,
		}
	}

	props := make(map[int]*PropertyState, 28)
	for _, tile := range VietnamBoard {
		if IsPurchasableTile(tile.ID) {
			props[tile.ID] = &PropertyState{TileID: tile.ID}
		}
	}

	g := &GameState{
		ID:                       id,
		Mode:                     mode,
		Rules:                    normRules,
		RuleMode:                 normRules.RuleMode(),
		BotDifficulty:            botDifficulty,
		Phase:                    PhasePreRoll,
		TurnNumber:               1,
		CurrentPlayerIdx:         0,
		BankHouses:               MaxBankHouses,
		BankHotels:               MaxBankHotels,
		Players:                  players,
		Properties:               props,
		PendingMortgageTransfers: []PendingMortgageTransfer{},
		Events:                   []GameEvent{},
		rng:                      rng,
		diceRoller:               customDice,
	}

	g.initShuffledDecks()
	ordered, rounds := RunTurnOrderRollOff(g.Players, g.rollDicePair)
	g.Players = ordered
	g.RollOffHistory = rounds

	first := g.Players[0]
	g.appendEvent(GameEvent{
		Type:    "game_started",
		ActorID: first.ID,
		Message: fmt.Sprintf("Ván đấu bắt đầu! %s thắng lượt tung phân thứ tự và đi trước", first.DisplayName),
	})
	return g, nil
}

// RunTurnOrderRollOff performs the official Monopoly opening dice roll-off,
// re-rolling only tied high rollers until a unique starter is determined,
// then rotates seat order clockwise starting from that winner.
func RunTurnOrderRollOff(players []PlayerState, roll DiceRoller) ([]PlayerState, []RollOffRound) {
	if len(players) <= 1 {
		out := make([]PlayerState, len(players))
		copy(out, players)
		return out, nil
	}
	candidates := make([]int, len(players))
	for i := range players {
		candidates[i] = i
	}

	var rounds []RollOffRound
	winnerSeat := 0
	for roundNum := 1; roundNum <= 20; roundNum++ {
		rolls := make(map[string][2]int, len(candidates))
		bestSum := -1
		var top []int
		for _, idx := range candidates {
			d1, d2 := roll()
			rolls[players[idx].ID] = [2]int{d1, d2}
			sum := d1 + d2
			if sum > bestSum {
				bestSum = sum
				top = []int{idx}
			} else if sum == bestSum {
				top = append(top, idx)
			}
		}
		if len(top) == 1 || roundNum == 20 {
			winnerSeat = top[0]
			rounds = append(rounds, RollOffRound{
				Round:    roundNum,
				Rolls:    rolls,
				WinnerID: players[winnerSeat].ID,
			})
			break
		}
		tiedIDs := make([]string, len(top))
		for i, idx := range top {
			tiedIDs[i] = players[idx].ID
		}
		rounds = append(rounds, RollOffRound{
			Round:   roundNum,
			Rolls:   rolls,
			TiedIDs: tiedIDs,
		})
		candidates = top
	}

	ordered := make([]PlayerState, len(players))
	for i := 0; i < len(players); i++ {
		src := (winnerSeat + i) % len(players)
		ordered[i] = players[src]
		ordered[i].SeatIndex = i
	}
	return ordered, rounds
}

// SetDiceRoller overrides the dice roller (used in deterministic tests).
func (g *GameState) SetDiceRoller(r DiceRoller) {
	g.diceRoller = r
}

func (g *GameState) randIntN(n int) int {
	if n <= 1 {
		return 0
	}
	if g.rng == nil {
		return rand.IntN(n)
	}
	return g.rng.IntN(n)
}

func (g *GameState) rollDicePair() (int, int) {
	if g.diceRoller != nil {
		d1, d2 := g.diceRoller()
		if d1 < 1 {
			d1 = 1
		}
		if d1 > 6 {
			d1 = 6
		}
		if d2 < 1 {
			d2 = 1
		}
		if d2 > 6 {
			d2 = 6
		}
		return d1, d2
	}
	return g.randIntN(6) + 1, g.randIntN(6) + 1
}

func (g *GameState) findPlayer(id string) (*PlayerState, int) {
	for i := range g.Players {
		if g.Players[i].ID == id {
			return &g.Players[i], i
		}
	}
	return nil, -1
}

func (g *GameState) currentPlayer() *PlayerState {
	if len(g.Players) == 0 {
		return nil
	}
	return &g.Players[g.CurrentPlayerIdx]
}

func (g *GameState) activePlayerCount() int {
	n := 0
	for i := range g.Players {
		if !g.Players[i].Bankrupt {
			n++
		}
	}
	return n
}

func (g *GameState) checkForSoleWinner() bool {
	return g.activePlayerCount() <= 1
}

func (g *GameState) appendEvent(ev GameEvent) *GameEvent {
	g.EventSeq++
	ev.Seq = g.EventSeq
	g.Events = append(g.Events, ev)
	if len(g.Events) > MaxEventLogLen {
		g.Events = g.Events[len(g.Events)-MaxEventLogLen:]
	}
	return &g.Events[len(g.Events)-1]
}

func (g *GameState) afterLandingPhase() GamePhase {
	if g.HasExtraRoll {
		return PhasePreRoll
	}
	return PhasePostRoll
}

// resumeAfterSubPhase centralizes post-subphase transitions (debts, mortgage transfers,
// auctions, turn advancement, and game-over detection) so chained rules never deadlock.
func (g *GameState) resumeAfterSubPhase() {
	if g.Phase == PhaseGameOver {
		return
	}
	if g.checkForSoleWinner() {
		g.finishGame("last_standing")
		return
	}
	if g.PendingDebt != nil {
		g.Phase = PhaseDebtResolution
		return
	}
	for len(g.DebtQueue) > 0 {
		next := g.DebtQueue[0]
		g.DebtQueue = g.DebtQueue[1:]
		debtor, _ := g.findPlayer(next.DebtorID)
		if debtor == nil || debtor.Bankrupt {
			continue
		}
		if next.CreditorID != "" && next.CreditorID != "multi" {
			if cred, _ := g.findPlayer(next.CreditorID); cred == nil || cred.Bankrupt {
				next.CreditorID = ""
			}
		}
		cp := next
		g.PendingDebt = &cp
		g.Phase = PhaseDebtResolution
		return
	}
	// Prune any mortgage transfers for already-bankrupt owners.
	if len(g.PendingMortgageTransfers) > 0 {
		alive := g.PendingMortgageTransfers[:0]
		for _, item := range g.PendingMortgageTransfers {
			if owner, _ := g.findPlayer(item.OwnerID); owner != nil && !owner.Bankrupt {
				alive = append(alive, item)
			}
		}
		g.PendingMortgageTransfers = alive
		if len(g.PendingMortgageTransfers) > 0 {
			g.Phase = PhaseMortgageTransfer
			return
		}
	}
	if g.Auction != nil {
		g.Phase = PhaseAuction
		return
	}
	if g.PendingCard != nil {
		g.Phase = PhaseCardReveal
		return
	}
	if g.PendingJailEntry != nil {
		g.Phase = PhaseJailEntryGOOJF
		return
	}
	if g.PendingTaxChoice != nil {
		g.Phase = PhaseTaxChoice
		return
	}
	if g.AdvanceTurnAfterResolution {
		g.AdvanceTurnAfterResolution = false
		g.ResumePhase = ""
		g.advanceToNextPlayer()
		return
	}
	if g.ResumePhase != "" {
		resumed := g.ResumePhase
		g.ResumePhase = ""
		switch resumed {
		case PhasePreRoll, PhasePostRoll:
			g.Phase = resumed
			return
		case PhaseBuyOrAuction:
			if g.PendingBuyTileID != nil {
				g.Phase = resumed
				return
			}
		case PhaseCardReveal:
			if g.PendingCard != nil {
				g.Phase = resumed
				return
			}
		case PhaseUtilityCardRoll:
			if g.PendingUtilityTileID != nil {
				g.Phase = resumed
				return
			}
		case PhaseJailEntryGOOJF:
			if g.PendingJailEntry != nil {
				g.Phase = resumed
				return
			}
		case PhaseTaxChoice:
			if g.PendingTaxChoice != nil {
				g.Phase = resumed
				return
			}
		case PhaseAuction:
			if g.Auction != nil {
				g.Phase = resumed
				return
			}
		case PhaseDebtResolution:
			if g.PendingDebt != nil {
				g.Phase = resumed
				return
			}
		case PhaseMortgageTransfer:
			if len(g.PendingMortgageTransfers) > 0 {
				g.Phase = resumed
				return
			}
		}
	}
	g.Phase = g.afterLandingPhase()
}

// ApplyAction validates and applies a single player/bot command against the authoritative GameState.
func (g *GameState) ApplyAction(actorID string, payload ActionPayload) (*GameEvent, error) {
	if g.Phase == PhaseGameOver {
		return nil, ErrGameAlreadyOver
	}
	switch payload.Type {
	case ActionRollDice:
		if g.Phase == PhaseUtilityCardRoll {
			return g.RollUtilityDice(actorID)
		}
		return g.RollDice(actorID)
	case ActionRollUtilityDice:
		return g.RollUtilityDice(actorID)
	case ActionAcknowledgeCard:
		return g.AcknowledgeCard(actorID)
	case ActionConfirmJailUseGOOJF:
		return g.ConfirmJailUseGOOJF(actorID)
	case ActionConfirmJailEnter:
		return g.ConfirmJailEnter(actorID)
	case ActionChooseIncomeTax:
		choice := payload.TaxChoice
		if choice == "" {
			choice = payload.Choice
		}
		return g.ChooseIncomeTax(actorID, choice)
	case ActionPayBail:
		return g.PayBail(actorID)
	case ActionUseGOOJF:
		if g.Phase == PhaseJailEntryGOOJF {
			return g.ConfirmJailUseGOOJF(actorID)
		}
		return g.UseGOOJF(actorID)
	case ActionBuyProperty:
		return g.BuyProperty(actorID)
	case ActionDeclineProperty:
		return g.DeclineProperty(actorID)
	case ActionAuctionBid:
		return g.AuctionBid(actorID, payload.Amount)
	case ActionAuctionPass:
		return g.AuctionPass(actorID)
	case ActionBuildHouse:
		if payload.TileID == nil {
			return nil, ErrInvalidTile
		}
		return g.BuildHouse(actorID, *payload.TileID)
	case ActionSellHouse:
		if payload.TileID == nil {
			return nil, ErrInvalidTile
		}
		return g.SellHouse(actorID, *payload.TileID)
	case ActionMortgage:
		if payload.TileID == nil {
			return nil, ErrInvalidTile
		}
		return g.MortgageProperty(actorID, *payload.TileID)
	case ActionUnmortgage:
		if payload.TileID == nil {
			return nil, ErrInvalidTile
		}
		return g.UnmortgageProperty(actorID, *payload.TileID)
	case ActionResolveMortgageTransfer:
		return g.ResolveMortgageTransfer(actorID, payload.Choice)
	case ActionProposeTrade:
		return g.ProposeTrade(actorID, payload)
	case ActionAcceptTrade:
		return g.AcceptTrade(actorID)
	case ActionRejectTrade:
		return g.RejectTrade(actorID)
	case ActionCancelTrade:
		return g.CancelTrade(actorID)
	case ActionPayDebt:
		return g.PayDebt(actorID)
	case ActionDeclareBankruptcy:
		return g.DeclareBankruptcy(actorID)
	case ActionEndTurn:
		return g.EndTurn(actorID)
	default:
		return nil, ErrInvalidAction
	}
}

// PayBail pays 500K before rolling to exit Jail; subsequent doubles still grants an extra turn.
func (g *GameState) PayBail(playerID string) (*GameEvent, error) {
	if g.Phase != PhasePreRoll {
		return nil, ErrInvalidPhase
	}
	p := g.currentPlayer()
	if p == nil || p.ID != playerID || p.Bankrupt {
		return nil, ErrNotYourTurn
	}
	if !p.InJail {
		return nil, ErrNotInJail
	}
	if p.Cash < JailBailK {
		return nil, ErrInsufficientFunds
	}
	p.Cash -= JailBailK
	if g.Rules.FreeParkingPot {
		g.FreeParkingPot += JailBailK
	}
	p.InJail = false
	p.JailTurns = 0
	return g.appendEvent(GameEvent{
		Type:    "jail_bail_paid",
		ActorID: p.ID,
		Amount:  JailBailK,
		Message: fmt.Sprintf("%s đóng bảo lãnh %dK để ra tù trước khi tung xúc xắc", p.DisplayName, JailBailK),
	}), nil
}

// UseGOOJF plays a held Get Out of Jail Free card before rolling and returns it to its exact origin deck.
func (g *GameState) UseGOOJF(playerID string) (*GameEvent, error) {
	if g.Phase != PhasePreRoll {
		return nil, ErrInvalidPhase
	}
	p := g.currentPlayer()
	if p == nil || p.ID != playerID || p.Bankrupt {
		return nil, ErrNotYourTurn
	}
	if !p.InJail {
		return nil, ErrNotInJail
	}
	if len(p.GOOJFCards) == 0 {
		return nil, ErrNoGOOJFCard
	}
	card := p.GOOJFCards[0]
	p.GOOJFCards = p.GOOJFCards[1:]
	g.returnGOOJFToOriginDeck(card)
	p.InJail = false
	p.JailTurns = 0
	return g.appendEvent(GameEvent{
		Type:     "jail_goojf_used",
		ActorID:  p.ID,
		CardID:   card.CardID,
		CardDeck: string(card.Deck),
		Message:  fmt.Sprintf("%s sử dụng thẻ Ra Tù Miễn Phí (%s)", p.DisplayName, card.CardID),
	}), nil
}

// RollDice rolls 2d6 for the active player, handling Jail attempts, 3rd consecutive doubles,
// GO salary, and full tile landing resolution.
func (g *GameState) RollDice(playerID string) (*GameEvent, error) {
	if g.Phase != PhasePreRoll {
		return nil, ErrInvalidPhase
	}
	p := g.currentPlayer()
	if p == nil || p.ID != playerID || p.Bankrupt {
		return nil, ErrNotYourTurn
	}

	if g.PendingCard != nil && g.PendingCard.Card.Effect == CardEffectGOOJF {
		g.returnGOOJFToOriginDeck(GOOJFCard{CardID: g.PendingCard.Card.ID, Deck: g.PendingCard.Card.Deck})
	}
	g.LastCard = nil
	g.LastCardPlayerID = ""
	g.LastCardTileIndex = nil
	g.PendingCard = nil
	g.PendingJailEntry = nil
	g.PendingTaxChoice = nil
	g.PendingBuyTileID = nil
	g.PendingUtilityTileID = nil
	d1, d2 := g.rollDicePair()
	g.LastDice = [2]int{d1, d2}
	isDoubles := d1 == d2
	sum := d1 + d2

	// Case 1: Rolling while in Jail.
	if p.InJail {
		if isDoubles {
			p.InJail = false
			p.JailTurns = 0
			g.HasExtraRoll = false // Official rule: leaving Jail via doubles grants NO extra turn!
			g.ConsecutiveDoubles = 0
			ev := g.appendEvent(GameEvent{
				Type:    "jail_doubles_escape",
				ActorID: p.ID,
				Dice:    []int{d1, d2},
				Message: fmt.Sprintf("%s tung đôi [%d, %d] thoát khỏi Nhà Tù và đi %d ô (không được thêm lượt)", p.DisplayName, d1, d2, sum),
			})
			g.movePlayerForwardAndResolve(p, sum, false)
			return ev, nil
		}

		p.JailTurns++
		if p.JailTurns < 3 {
			g.HasExtraRoll = false
			g.ConsecutiveDoubles = 0
			g.Phase = PhasePostRoll
			return g.appendEvent(GameEvent{
				Type:    "jail_roll_failed",
				ActorID: p.ID,
				Dice:    []int{d1, d2},
				Message: fmt.Sprintf("%s tung [%d, %d] chưa ra đôi (lượt tù %d/3)", p.DisplayName, d1, d2, p.JailTurns),
			}), nil
		}

		// 3rd failed doubles attempt -> mandatory 500K bail, then move by THAT roll!
		if p.Cash >= JailBailK {
			p.Cash -= JailBailK
			if g.Rules.FreeParkingPot {
				g.FreeParkingPot += JailBailK
			}
			p.InJail = false
			p.JailTurns = 0
			g.HasExtraRoll = false
			g.ConsecutiveDoubles = 0
			ev := g.appendEvent(GameEvent{
				Type:    "jail_forced_bail",
				ActorID: p.ID,
				Amount:  JailBailK,
				Dice:    []int{d1, d2},
				Message: fmt.Sprintf("%s hết 3 lượt tù, bắt buộc đóng bảo lãnh %dK và di chuyển %d ô", p.DisplayName, JailBailK, sum),
			})
			g.movePlayerForwardAndResolve(p, sum, false)
			return ev, nil
		}

		// Cannot pay 500K right away -> enter debt resolution, then move by [d1, d2] once paid.
		g.HasExtraRoll = false
		g.ConsecutiveDoubles = 0
		g.enqueueDebt(PendingDebt{
			DebtorID:            p.ID,
			CreditorID:          "",
			Amount:              JailBailK,
			Reason:              "Tiền bảo lãnh ra tù bắt buộc (lượt 3)",
			ToFreeParkingPot:    true,
			FromJailThirdFail:   true,
			PendingJailMoveDice: [2]int{d1, d2},
			NextPhase:           PhasePostRoll,
		})
		return g.appendEvent(GameEvent{
			Type:    "jail_forced_bail_debt",
			ActorID: p.ID,
			Amount:  JailBailK,
			Dice:    []int{d1, d2},
			Message: fmt.Sprintf("%s thiếu tiền đóng bảo lãnh bắt buộc %dK ở lượt tù thứ 3, cần thanh lý tài sản", p.DisplayName, JailBailK),
		}), nil
	}

	// Case 2: Normal roll outside Jail.
	if isDoubles {
		g.ConsecutiveDoubles++
		// Official rule: 3rd consecutive doubles -> instant Jail BEFORE moving (NO GO salary!).
		if g.ConsecutiveDoubles >= 3 {
			g.sendToJail(p, "three_doubles", fmt.Sprintf("%s tung đôi 3 lần liên tiếp [%d, %d]! Vào Tù ngay lập tức (không nhận lương Bắt Đầu)", p.DisplayName, d1, d2), "")
			return &g.Events[len(g.Events)-1], nil
		}
		g.HasExtraRoll = true
	} else {
		g.ConsecutiveDoubles = 0
		g.HasExtraRoll = false
	}

	ev := g.appendEvent(GameEvent{
		Type:    "dice_rolled",
		ActorID: p.ID,
		Dice:    []int{d1, d2},
		Message: fmt.Sprintf("%s tung xúc xắc [%d, %d] (tổng %d)", p.DisplayName, d1, d2, sum),
	})
	g.movePlayerForwardAndResolve(p, sum, isDoubles)
	return ev, nil
}

// RollUtilityDice handles the fresh 2d6 throw required by Chance CH08 on an owned Utility.
// Official rule: this throw NEVER counts as doubles.
func (g *GameState) RollUtilityDice(playerID string) (*GameEvent, error) {
	if g.Phase != PhaseUtilityCardRoll || g.PendingUtilityTileID == nil {
		return nil, ErrInvalidPhase
	}
	p := g.currentPlayer()
	if p == nil || p.ID != playerID || p.Bankrupt {
		return nil, ErrNotYourTurn
	}
	tileID := *g.PendingUtilityTileID
	g.PendingUtilityTileID = nil
	prop := g.Properties[tileID]
	tile := VietnamBoard[tileID]

	d1, d2 := g.rollDicePair()
	g.LastUtilityDice = [2]int{d1, d2}
	rent := 100 * (d1 + d2)
	tid := tileID

	if prop == nil || prop.OwnerID == "" || prop.OwnerID == p.ID || prop.Mortgaged {
		g.resumeAfterSubPhase()
		return g.appendEvent(GameEvent{
			Type:    "utility_card_roll",
			ActorID: p.ID,
			TileID:  &tid,
			Dice:    []int{d1, d2},
			Message: fmt.Sprintf("%s tung xúc xắc tiện ích [%d, %d]", p.DisplayName, d1, d2),
		}), nil
	}

	owner, _ := g.findPlayer(prop.OwnerID)
	if g.Rules.NoRentInJail && owner != nil && owner.InJail {
		ev := g.appendEvent(GameEvent{
			Type:    "no_rent_owner_in_jail",
			ActorID: p.ID,
			TileID:  &tid,
			Dice:    []int{d1, d2},
			Message: fmt.Sprintf("%s đến %s nhưng chủ sở hữu %s đang ở trong Tù (miễn tiền thuê 0K)", p.DisplayName, tile.Name, owner.DisplayName),
		})
		g.Phase = g.afterLandingPhase()
		return ev, nil
	}
	ev := g.appendEvent(GameEvent{
		Type:    "utility_card_rent",
		ActorID: p.ID,
		TileID:  &tid,
		Amount:  rent,
		Dice:    []int{d1, d2},
		Message: fmt.Sprintf("%s tung [%d, %d] trả tiền thuê tiện ích 100K x %d = %dK tại %s cho %s", p.DisplayName, d1, d2, d1+d2, rent, tile.Name, owner.DisplayName),
	})
	g.chargePlayer(p, owner.ID, rent, fmt.Sprintf("Tiền thuê tiện ích %s (Thẻ Cơ Hội)", tile.Name), false, g.afterLandingPhase())
	return ev, nil
}

// BuyProperty purchases the tile currently offered in PhaseBuyOrAuction at list price.
func (g *GameState) BuyProperty(playerID string) (*GameEvent, error) {
	if g.Phase != PhaseBuyOrAuction || g.PendingBuyTileID == nil {
		return nil, ErrInvalidPhase
	}
	p := g.currentPlayer()
	if p == nil || p.ID != playerID || p.Bankrupt {
		return nil, ErrNotYourTurn
	}
	tileID := *g.PendingBuyTileID
	tile := VietnamBoard[tileID]
	prop := g.Properties[tileID]
	if prop == nil || prop.OwnerID != "" {
		return nil, ErrInvalidPhase
	}
	if p.Cash < tile.Price {
		return nil, ErrInsufficientFunds
	}
	p.Cash -= tile.Price
	prop.OwnerID = p.ID
	prop.Mortgaged = false
	prop.Houses = 0
	g.PendingBuyTileID = nil
	g.Phase = g.afterLandingPhase()
	tid := tileID
	ev := g.appendEvent(GameEvent{
		Type:    "property_bought",
		ActorID: p.ID,
		TileID:  &tid,
		Amount:  tile.Price,
		Message: fmt.Sprintf("%s mua %s với giá %dK", p.DisplayName, tile.Name, tile.Price),
	})
	g.checkVietnamQuickWin(p.ID)
	return ev, nil
}

// DeclineProperty declines purchase at list price and triggers a Mandatory Auction
// (or skips directly to the next turn phase when SkipAuctionOnDecline is enabled).
func (g *GameState) DeclineProperty(playerID string) (*GameEvent, error) {
	if g.Phase != PhaseBuyOrAuction || g.PendingBuyTileID == nil {
		return nil, ErrInvalidPhase
	}
	p := g.currentPlayer()
	if p == nil || p.ID != playerID || p.Bankrupt {
		return nil, ErrNotYourTurn
	}
	tileID := *g.PendingBuyTileID
	g.PendingBuyTileID = nil
	tile := VietnamBoard[tileID]
	tid := tileID
	if g.Rules.SkipAuctionOnDecline {
		g.Phase = g.afterLandingPhase()
		return g.appendEvent(GameEvent{
			Type:    "property_declined",
			ActorID: p.ID,
			TileID:  &tid,
			Message: fmt.Sprintf("%s không mua %s (bỏ qua đấu giá)", p.DisplayName, tile.Name),
		}), nil
	}
	g.appendEvent(GameEvent{
		Type:    "property_declined",
		ActorID: p.ID,
		TileID:  &tid,
		Message: fmt.Sprintf("%s từ chối mua %s, chuyển sang đấu giá bắt buộc", p.DisplayName, tile.Name),
	})
	g.startAuction(tileID, "declined_purchase", nil, g.afterLandingPhase())
	return &g.Events[len(g.Events)-1], nil
}

// EndTurn completes the current player's turn and passes play to the next non-bankrupt player.
func (g *GameState) EndTurn(playerID string) (*GameEvent, error) {
	if g.Phase != PhasePostRoll {
		return nil, ErrInvalidPhase
	}
	p := g.currentPlayer()
	if p == nil || p.ID != playerID || p.Bankrupt {
		return nil, ErrNotYourTurn
	}
	if g.HasExtraRoll {
		return nil, ErrInvalidPhase
	}
	if g.PendingTrade != nil {
		// Automatically expire unanswered outgoing trade on end turn so turns stay fluid.
		g.PendingTrade = nil
	}
	p.BuildActionsThisTurn = 0
	ev := g.appendEvent(GameEvent{
		Type:    "turn_ended",
		ActorID: p.ID,
		Message: fmt.Sprintf("%s kết thúc lượt", p.DisplayName),
	})
	g.advanceToNextPlayer()
	return ev, nil
}

func (g *GameState) advanceToNextPlayer() {
	if g.checkForSoleWinner() {
		g.finishGame("last_standing")
		return
	}
	if g.Rules.TurnLimit > 0 && g.TurnNumber >= g.Rules.TurnLimit {
		g.finishGame("turn_limit")
		return
	}

	n := len(g.Players)
	for offset := 1; offset <= n; offset++ {
		nextIdx := (g.CurrentPlayerIdx + offset) % n
		if !g.Players[nextIdx].Bankrupt {
			g.CurrentPlayerIdx = nextIdx
			g.Players[nextIdx].BuildActionsThisTurn = 0
			break
		}
	}
	g.TurnNumber++
	g.ConsecutiveDoubles = 0
	g.HasExtraRoll = false
	if g.PendingCard != nil && g.PendingCard.Card.Effect == CardEffectGOOJF {
		g.returnGOOJFToOriginDeck(GOOJFCard{CardID: g.PendingCard.Card.ID, Deck: g.PendingCard.Card.Deck})
	}
	g.LastCard = nil
	g.LastCardPlayerID = ""
	g.LastCardTileIndex = nil
	g.PendingCard = nil
	g.PendingJailEntry = nil
	g.PendingTaxChoice = nil
	g.PendingBuyTileID = nil
	g.PendingUtilityTileID = nil
	g.Phase = PhasePreRoll
}

func (g *GameState) finishGameWithForcedWinner(reason, winnerID string) {
	g.WinnerID = winnerID
	g.finishGame(reason)
}

func (g *GameState) finishGame(reason string) {
	if g.PendingCard != nil && g.PendingCard.Card.Effect == CardEffectGOOJF {
		g.returnGOOJFToOriginDeck(GOOJFCard{CardID: g.PendingCard.Card.ID, Deck: g.PendingCard.Card.Deck})
	}
	g.Phase = PhaseGameOver
	g.EndReason = reason
	g.Auction = nil
	g.PendingTrade = nil
	g.PendingDebt = nil
	g.DebtQueue = nil
	g.PendingMortgageTransfers = nil
	g.PendingCard = nil
	g.PendingJailEntry = nil
	g.PendingTaxChoice = nil
	g.PendingBuyTileID = nil
	g.PendingUtilityTileID = nil

	standings := ComputeFinalStandings(g)
	g.FinalStandings = standings
	if len(standings) > 0 {
		g.WinnerID = standings[0].PlayerID
		g.appendEvent(GameEvent{
			Type:    "game_over",
			ActorID: standings[0].PlayerID,
			Amount:  standings[0].NetWorth,
			Message: fmt.Sprintf("Ván đấu kết thúc! %s giành chiến thắng với tổng tài sản %dK (Điểm: %d)", standings[0].DisplayName, standings[0].NetWorth, standings[0].Score),
		})
	}
}
