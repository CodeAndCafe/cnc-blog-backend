package monopoly

import (
	"sort"
)

// groupStrategicPriority ranks street color groups by statistical Monopoly ROI.
var groupStrategicPriority = map[ColorGroup]int{
	ColorOrange:    100,
	ColorRed:       95,
	ColorPink:      85,
	ColorYellow:    80,
	ColorLightBlue: 75,
	ColorGreen:     65,
	ColorDarkBlue:  60,
	ColorBrown:     45,
	ColorRailroad:  70,
	ColorUtility:   35,
}

// NextAIActor returns the bot player ID that must act next, or ("", false) if a human must act or game is over.
func (g *GameState) NextAIActor() (string, bool) {
	if g == nil || g.Phase == PhaseGameOver {
		return "", false
	}
	// 1. Incoming trade addressed to a bot (only during phases where trades can be accepted).
	if g.PendingTrade != nil && !isTradeBlockedPhase(g.Phase) {
		if target, _ := g.findPlayer(g.PendingTrade.ToPlayerID); target != nil && !target.Bankrupt && target.PlayerType == PlayerTypeBot {
			return target.ID, true
		}
		return "", false
	}
	// 2. Active auction waiting on a bot bidder.
	if g.Phase == PhaseAuction && g.Auction != nil {
		if bidder, _ := g.findPlayer(g.Auction.CurrentBidderID); bidder != nil && !bidder.Bankrupt && bidder.PlayerType == PlayerTypeBot {
			return bidder.ID, true
		}
		return "", false
	}
	// 3. Deferred card reveal waiting on a bot acknowledgement.
	if g.Phase == PhaseCardReveal && g.PendingCard != nil {
		if actor, _ := g.findPlayer(g.PendingCard.PlayerID); actor != nil && !actor.Bankrupt && actor.PlayerType == PlayerTypeBot {
			return actor.ID, true
		}
		return "", false
	}
	// 4. Jail-entry GOOJF confirmation waiting on a bot decision.
	if g.Phase == PhaseJailEntryGOOJF && g.PendingJailEntry != nil {
		if actor, _ := g.findPlayer(g.PendingJailEntry.PlayerID); actor != nil && !actor.Bankrupt && actor.PlayerType == PlayerTypeBot {
			return actor.ID, true
		}
		return "", false
	}
	// 5. Vietnamese Income Tax choice waiting on a bot decision.
	if g.Phase == PhaseTaxChoice && g.PendingTaxChoice != nil {
		if actor, _ := g.findPlayer(g.PendingTaxChoice.PlayerID); actor != nil && !actor.Bankrupt && actor.PlayerType == PlayerTypeBot {
			return actor.ID, true
		}
		return "", false
	}
	// 6. Pending 10% mortgage transfer waiting on a bot owner.
	if g.Phase == PhaseMortgageTransfer && len(g.PendingMortgageTransfers) > 0 {
		if owner, _ := g.findPlayer(g.PendingMortgageTransfers[0].OwnerID); owner != nil && !owner.Bankrupt && owner.PlayerType == PlayerTypeBot {
			return owner.ID, true
		}
		return "", false
	}
	// 7. Debt resolution waiting on a bot debtor.
	if g.Phase == PhaseDebtResolution && g.PendingDebt != nil {
		if debtor, _ := g.findPlayer(g.PendingDebt.DebtorID); debtor != nil && !debtor.Bankrupt && debtor.PlayerType == PlayerTypeBot {
			return debtor.ID, true
		}
		return "", false
	}
	// 8. Current turn player is a bot.
	if cur := g.currentPlayer(); cur != nil && !cur.Bankrupt && cur.PlayerType == PlayerTypeBot {
		return cur.ID, true
	}
	return "", false
}

// StepAI computes and executes one deterministic/strategic AI bot action.
// Returns (event, acted, err). When no bot needs to act, returns (nil, false, nil).
func (g *GameState) StepAI() (*GameEvent, bool, error) {
	actorID, payload, ok := g.DecideBotAction()
	if !ok {
		return nil, false, nil
	}
	ev, err := g.ApplyAction(actorID, payload)
	if err != nil {
		return nil, false, err
	}
	return ev, true, nil
}

// DecideBotAction picks the next legal, strategic action for whichever bot currently needs to act.
func (g *GameState) DecideBotAction() (string, ActionPayload, bool) {
	actorID, ok := g.NextAIActor()
	if !ok {
		return "", ActionPayload{}, false
	}
	bot, _ := g.findPlayer(actorID)
	if bot == nil || bot.Bankrupt {
		return "", ActionPayload{}, false
	}

	// 1. Evaluate incoming TradeOffer when trades are permitted.
	if g.PendingTrade != nil && !isTradeBlockedPhase(g.Phase) && g.PendingTrade.ToPlayerID == bot.ID {
		if g.botShouldAcceptTrade(bot, g.PendingTrade) {
			return bot.ID, ActionPayload{Type: ActionAcceptTrade}, true
		}
		return bot.ID, ActionPayload{Type: ActionRejectTrade}, true
	}

	switch g.Phase {
	case PhaseAuction:
		return bot.ID, g.botDecideAuction(bot), true

	case PhaseCardReveal:
		return bot.ID, ActionPayload{Type: ActionAcknowledgeCard}, true

	case PhaseUtilityCardRoll:
		return bot.ID, ActionPayload{Type: ActionRollUtilityDice}, true

	case PhaseJailEntryGOOJF:
		return bot.ID, g.botDecideJailEntry(bot), true

	case PhaseTaxChoice:
		return bot.ID, g.botDecideTaxChoice(), true

	case PhaseMortgageTransfer:
		return bot.ID, g.botDecideMortgageTransfer(bot), true

	case PhaseDebtResolution:
		return bot.ID, g.botDecideDebtResolution(bot), true

	case PhaseBuyOrAuction:
		return bot.ID, g.botDecideBuyOrAuction(bot), true

	case PhasePreRoll:
		return bot.ID, g.botDecidePreRoll(bot), true

	case PhasePostRoll:
		return bot.ID, g.botDecidePostRoll(bot), true
	}
	return "", ActionPayload{}, false
}

func (g *GameState) botDecideJailEntry(bot *PlayerState) ActionPayload {
	if len(bot.GOOJFCards) == 0 {
		return ActionPayload{Type: ActionConfirmJailEnter}
	}
	unowned := g.countUnownedProperties()
	dangerousBoard := g.opponentHasBuiltMonopoly(bot.ID)
	if unowned >= 6 || !dangerousBoard {
		return ActionPayload{Type: ActionConfirmJailUseGOOJF}
	}
	return ActionPayload{Type: ActionConfirmJailEnter}
}

func (g *GameState) botDecideTaxChoice() ActionPayload {
	if g.PendingTaxChoice != nil && g.PendingTaxChoice.PercentAmount < g.PendingTaxChoice.FixedAmount {
		return ActionPayload{Type: ActionChooseIncomeTax, TaxChoice: "percent"}
	}
	return ActionPayload{Type: ActionChooseIncomeTax, TaxChoice: "fixed"}
}

func (g *GameState) botCashReserve(diff BotDifficulty) int {
	switch diff {
	case BotHard:
		return 1000
	case BotMedium:
		return 1600
	default:
		return 2600
	}
}

func (g *GameState) countUnownedProperties() int {
	n := 0
	for _, prop := range g.Properties {
		if prop.OwnerID == "" {
			n++
		}
	}
	return n
}

func (g *GameState) opponentHasBuiltMonopoly(botID string) bool {
	for i := range g.Players {
		op := &g.Players[i]
		if op.ID == botID || op.Bankrupt {
			continue
		}
		h, ht := g.CountPlayerBuildings(op.ID)
		if h >= 3 || ht >= 1 {
			return true
		}
	}
	return false
}

func (g *GameState) opponentHasUnbuiltMonopoly(botID string) bool {
	for i := range g.Players {
		op := &g.Players[i]
		if op.ID == botID || op.Bankrupt {
			continue
		}
		for _, grp := range StreetColorGroups {
			if g.HasMonopoly(op.ID, grp) && !g.AnyGroupMortgaged(grp) {
				for _, tid := range GetColorGroupTiles(grp) {
					if g.Properties[tid].Houses < 4 {
						return true
					}
				}
			}
		}
	}
	return false
}

func (g *GameState) botDecidePreRoll(bot *PlayerState) ActionPayload {
	// Jail exit strategy: exit early when board is unowned, stay late when opponents built hotels!
	if bot.InJail {
		unowned := g.countUnownedProperties()
		dangerousBoard := g.opponentHasBuiltMonopoly(bot.ID)
		wantExitEarly := unowned >= 6 || !dangerousBoard
		if bot.BotDifficulty == BotEasy {
			wantExitEarly = len(bot.GOOJFCards) > 0 || bot.Cash >= 2500
		}
		if wantExitEarly {
			if len(bot.GOOJFCards) > 0 {
				return ActionPayload{Type: ActionUseGOOJF}
			}
			minCash := 1500
			if bot.BotDifficulty == BotMedium {
				minCash = 2000
			} else if bot.BotDifficulty == BotEasy {
				minCash = 2500
			}
			if bot.Cash >= minCash {
				return ActionPayload{Type: ActionPayBail}
			}
		}
		return ActionPayload{Type: ActionRollDice}
	}

	// Optional pre-roll management (capped to avoid excessive build/unmortgage loops).
	if bot.BuildActionsThisTurn < 8 {
		if act, ok := g.botPickUnmortgage(bot); ok {
			bot.BuildActionsThisTurn++
			return act
		}
		if act, ok := g.botPickBuild(bot); ok {
			bot.BuildActionsThisTurn++
			return act
		}
	}

	// Strategic trade proposal (at most once per turn, only for medium/hard bots).
	if bot.BotDifficulty != BotEasy && bot.LastTradeAttemptTurn < g.TurnNumber && g.PendingTrade == nil {
		bot.LastTradeAttemptTurn = g.TurnNumber
		if act, ok := g.botProposeStrategicTrade(bot); ok {
			return act
		}
	}

	return ActionPayload{Type: ActionRollDice}
}

func (g *GameState) botDecidePostRoll(bot *PlayerState) ActionPayload {
	if bot.BuildActionsThisTurn < 8 {
		if act, ok := g.botPickUnmortgage(bot); ok {
			bot.BuildActionsThisTurn++
			return act
		}
		if act, ok := g.botPickBuild(bot); ok {
			bot.BuildActionsThisTurn++
			return act
		}
	}
	return ActionPayload{Type: ActionEndTurn}
}

func (g *GameState) tileCompletesMonopoly(playerID string, tileID int) bool {
	tile := VietnamBoard[tileID]
	if tile.Type != TileTypeProperty {
		return false
	}
	groupTiles := GetColorGroupTiles(tile.Group)
	owned := 0
	for _, tid := range groupTiles {
		if tid == tileID {
			continue
		}
		if g.Properties[tid].OwnerID == playerID {
			owned++
		}
	}
	return owned == len(groupTiles)-1
}

func (g *GameState) tileBlocksOpponentMonopoly(botID string, tileID int) bool {
	tile := VietnamBoard[tileID]
	if tile.Type != TileTypeProperty {
		return false
	}
	groupTiles := GetColorGroupTiles(tile.Group)
	for i := range g.Players {
		op := &g.Players[i]
		if op.ID == botID || op.Bankrupt {
			continue
		}
		owned := 0
		for _, tid := range groupTiles {
			if tid != tileID && g.Properties[tid].OwnerID == op.ID {
				owned++
			}
		}
		if owned == len(groupTiles)-1 {
			return true
		}
	}
	return false
}

func (g *GameState) botDecideBuyOrAuction(bot *PlayerState) ActionPayload {
	if g.PendingBuyTileID == nil {
		return ActionPayload{Type: ActionDeclineProperty}
	}
	tileID := *g.PendingBuyTileID
	tile := VietnamBoard[tileID]
	if bot.Cash < tile.Price {
		return ActionPayload{Type: ActionDeclineProperty}
	}
	if g.tileCompletesMonopoly(bot.ID, tileID) {
		return ActionPayload{Type: ActionBuyProperty}
	}
	if bot.BotDifficulty != BotEasy && g.tileBlocksOpponentMonopoly(bot.ID, tileID) {
		return ActionPayload{Type: ActionBuyProperty}
	}
	switch bot.BotDifficulty {
	case BotHard:
		if bot.Cash-tile.Price >= 200 || tile.Group == ColorOrange || tile.Group == ColorRed || tile.Group == ColorRailroad {
			return ActionPayload{Type: ActionBuyProperty}
		}
	case BotMedium:
		if bot.Cash-tile.Price >= 500 {
			return ActionPayload{Type: ActionBuyProperty}
		}
	default:
		if bot.Cash-tile.Price >= 1200 {
			return ActionPayload{Type: ActionBuyProperty}
		}
	}
	return ActionPayload{Type: ActionDeclineProperty}
}

func (g *GameState) botDecideAuction(bot *PlayerState) ActionPayload {
	a := g.Auction
	if a == nil {
		return ActionPayload{Type: ActionAuctionPass}
	}
	tile := VietnamBoard[a.TileID]
	minBid := MinAuctionBidK
	if a.HighestBid > 0 {
		minBid = a.HighestBid + AuctionStepK
	}
	if bot.Cash < minBid {
		return ActionPayload{Type: ActionAuctionPass}
	}

	mult := 1.0
	switch bot.BotDifficulty {
	case BotEasy:
		mult = 0.85
	case BotMedium:
		mult = 1.05
	case BotHard:
		mult = 1.15
	}
	if g.tileCompletesMonopoly(bot.ID, a.TileID) {
		switch bot.BotDifficulty {
		case BotHard:
			mult = 1.65
		case BotMedium:
			mult = 1.35
		default:
			mult = 1.10
		}
	} else if bot.BotDifficulty != BotEasy && g.tileBlocksOpponentMonopoly(bot.ID, a.TileID) {
		if bot.BotDifficulty == BotHard {
			mult = 1.40
		} else {
			mult = 1.20
		}
	} else if tile.Group == ColorOrange || tile.Group == ColorRed {
		mult += 0.10
	}

	maxWilling := int(float64(tile.Price) * mult)
	reserve := 300
	if bot.BotDifficulty == BotEasy {
		reserve = 1000
	} else if bot.BotDifficulty == BotMedium {
		reserve = 600
	}
	if g.tileCompletesMonopoly(bot.ID, a.TileID) {
		reserve = 100
	}
	affordableMax := bot.Cash - reserve
	if affordableMax < minBid {
		// Still grab a bargain if price is very cheap and within cash.
		if minBid <= tile.Price/3 && minBid <= bot.Cash {
			return ActionPayload{Type: ActionAuctionBid, Amount: minBid}
		}
		return ActionPayload{Type: ActionAuctionPass}
	}
	if maxWilling > affordableMax {
		maxWilling = affordableMax
	}
	if minBid > maxWilling {
		return ActionPayload{Type: ActionAuctionPass}
	}

	bid := minBid
	// Jump faster when far below maxWilling to keep auctions crisp.
	gap := maxWilling - minBid
	if gap >= 400 {
		bid = minBid + 100
	} else if gap >= 150 {
		bid = minBid + 40
	}
	if bid > maxWilling {
		bid = maxWilling
	}
	// Keep bids on clean 10K increments.
	bid = (bid / AuctionStepK) * AuctionStepK
	if bid < minBid {
		bid = minBid
	}
	if bid > bot.Cash {
		bid = bot.Cash
	}
	return ActionPayload{Type: ActionAuctionBid, Amount: bid}
}

func (g *GameState) botPickUnmortgage(bot *PlayerState) (ActionPayload, bool) {
	reserve := g.botCashReserve(bot.BotDifficulty)
	owned := g.ownedTileIDsSorted(bot.ID)
	// Prioritize unmortgaging properties in completed monopolies first.
	sort.SliceStable(owned, func(i, j int) bool {
		ti, tj := VietnamBoard[owned[i]], VietnamBoard[owned[j]]
		mi := g.HasMonopoly(bot.ID, ti.Group)
		mj := g.HasMonopoly(bot.ID, tj.Group)
		if mi != mj {
			return mi
		}
		return groupStrategicPriority[ti.Group] > groupStrategicPriority[tj.Group]
	})
	for _, tid := range owned {
		prop := g.Properties[tid]
		if !prop.Mortgaged {
			continue
		}
		cost := UnmortgageCost(VietnamBoard[tid])
		if bot.Cash-cost >= reserve {
			t := tid
			return ActionPayload{Type: ActionUnmortgage, TileID: &t}, true
		}
	}
	return ActionPayload{}, false
}

func (g *GameState) botPickBuild(bot *PlayerState) (ActionPayload, bool) {
	reserve := g.botCashReserve(bot.BotDifficulty)
	if bot.BotDifficulty == BotHard {
		reserve = 800
	}
	type buildCand struct {
		tileID   int
		priority int
		houses   int
	}
	var cands []buildCand
	for _, grp := range StreetColorGroups {
		if !g.HasMonopoly(bot.ID, grp) || g.AnyGroupMortgaged(grp) {
			continue
		}
		for _, tid := range GetColorGroupTiles(grp) {
			if err := g.CanBuildOnTile(bot.ID, tid); err != nil {
				continue
			}
			tile := VietnamBoard[tid]
			prop := g.Properties[tid]
			// Hard bot 4-house shortage lock: hold 4 houses instead of upgrading to hotel
			// when Bank houses are scarce and opponents have unbuilt monopolies.
			if bot.BotDifficulty == BotHard && prop.Houses == 4 && g.BankHouses <= 8 && g.opponentHasUnbuiltMonopoly(bot.ID) {
				continue
			}
			if bot.Cash-tile.HouseCost < reserve {
				// Hard bots still push to the lucrative 3-house sweet spot even with tighter cash.
				if !(bot.BotDifficulty == BotHard && prop.Houses < 3 && bot.Cash-tile.HouseCost >= 400) {
					continue
				}
			}
			cands = append(cands, buildCand{
				tileID:   tid,
				priority: groupStrategicPriority[grp],
				houses:   prop.Houses,
			})
		}
	}
	if len(cands) == 0 {
		return ActionPayload{}, false
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].priority != cands[j].priority {
			return cands[i].priority > cands[j].priority
		}
		if cands[i].houses != cands[j].houses {
			return cands[i].houses < cands[j].houses
		}
		return cands[i].tileID < cands[j].tileID
	})
	tid := cands[0].tileID
	return ActionPayload{Type: ActionBuildHouse, TileID: &tid}, true
}

func (g *GameState) botDecideMortgageTransfer(bot *PlayerState) ActionPayload {
	item := g.PendingMortgageTransfers[0]
	tile := VietnamBoard[item.TileID]
	reserve := g.botCashReserve(bot.BotDifficulty)
	if bot.Cash-item.UnmortgageCost >= reserve && (g.HasMonopoly(bot.ID, tile.Group) || tile.Group == ColorOrange || tile.Group == ColorRed) {
		return ActionPayload{Type: ActionResolveMortgageTransfer, Choice: "unmortgage_now"}
	}
	if bot.Cash >= item.TransferFee {
		return ActionPayload{Type: ActionResolveMortgageTransfer, Choice: "keep_mortgaged"}
	}
	if g.MaxLiquidatableCash(bot.ID) >= item.TransferFee {
		return g.botPickLiquidationStep(bot)
	}
	return ActionPayload{Type: ActionDeclareBankruptcy}
}

func (g *GameState) botDecideDebtResolution(bot *PlayerState) ActionPayload {
	debt := g.PendingDebt
	if debt == nil {
		return ActionPayload{Type: ActionEndTurn}
	}
	if bot.Cash >= debt.Amount {
		return ActionPayload{Type: ActionPayDebt}
	}
	if g.MaxLiquidatableCash(bot.ID) < debt.Amount {
		return ActionPayload{Type: ActionDeclareBankruptcy}
	}
	return g.botPickLiquidationStep(bot)
}

// botPickLiquidationStep picks one legal asset liquidation action (strictly increasing cash):
// 1. Mortgage non-monopoly properties (lowest priority first).
// 2. Sell houses evenly from lowest-priority monopolies.
// 3. Mortgage remaining unmortgaged properties.
func (g *GameState) botPickLiquidationStep(bot *PlayerState) ActionPayload {
	owned := g.ownedTileIDsSorted(bot.ID)

	// 1. Non-monopoly unmortgaged tiles first.
	var nonMono []int
	for _, tid := range owned {
		prop := g.Properties[tid]
		tile := VietnamBoard[tid]
		if !prop.Mortgaged && !g.HasMonopoly(bot.ID, tile.Group) {
			if tile.Type != TileTypeProperty || !g.AnyGroupHasBuildings(tile.Group) {
				nonMono = append(nonMono, tid)
			}
		}
	}
	if len(nonMono) > 0 {
		sort.SliceStable(nonMono, func(i, j int) bool {
			return groupStrategicPriority[VietnamBoard[nonMono[i]].Group] < groupStrategicPriority[VietnamBoard[nonMono[j]].Group]
		})
		t := nonMono[0]
		return ActionPayload{Type: ActionMortgage, TileID: &t}
	}

	// 2. Sell buildings evenly (lowest priority group first, highest house count in group).
	var sellable []int
	for _, tid := range owned {
		if g.CanSellOnTile(bot.ID, tid) == nil {
			sellable = append(sellable, tid)
		}
	}
	if len(sellable) > 0 {
		sort.SliceStable(sellable, func(i, j int) bool {
			gi := groupStrategicPriority[VietnamBoard[sellable[i]].Group]
			gj := groupStrategicPriority[VietnamBoard[sellable[j]].Group]
			if gi != gj {
				return gi < gj
			}
			return g.Properties[sellable[i]].Houses > g.Properties[sellable[j]].Houses
		})
		t := sellable[0]
		return ActionPayload{Type: ActionSellHouse, TileID: &t}
	}

	// 3. Mortgage remaining unmortgaged monopoly tiles.
	for _, tid := range owned {
		prop := g.Properties[tid]
		tile := VietnamBoard[tid]
		if !prop.Mortgaged && (tile.Type != TileTypeProperty || !g.AnyGroupHasBuildings(tile.Group)) {
			t := tid
			return ActionPayload{Type: ActionMortgage, TileID: &t}
		}
	}
	return ActionPayload{Type: ActionDeclareBankruptcy}
}

func (g *GameState) botProposeStrategicTrade(bot *PlayerState) (ActionPayload, bool) {
	// Look for a street color group where bot is missing exactly 1 tile owned by a single opponent.
	for _, grp := range StreetColorGroups {
		groupTiles := GetColorGroupTiles(grp)
		if g.AnyGroupHasBuildings(grp) {
			continue
		}
		missingID := -1
		ownedCount := 0
		for _, tid := range groupTiles {
			if g.Properties[tid].OwnerID == bot.ID {
				ownedCount++
			} else {
				missingID = tid
			}
		}
		if ownedCount != len(groupTiles)-1 || missingID < 0 {
			continue
		}
		ownerID := g.Properties[missingID].OwnerID
		if ownerID == "" || ownerID == bot.ID {
			continue
		}
		owner, _ := g.findPlayer(ownerID)
		if owner == nil || owner.Bankrupt {
			continue
		}
		tile := VietnamBoard[missingID]
		offerCash := int(float64(tile.Price) * 1.4)
		offerCash = (offerCash / 50) * 50
		if offerCash < tile.Price+200 {
			offerCash = tile.Price + 200
		}
		if bot.Cash-offerCash < g.botCashReserve(bot.BotDifficulty) {
			continue
		}
		return ActionPayload{
			Type:           ActionProposeTrade,
			ToPlayerID:     owner.ID,
			OfferCash:      offerCash,
			RequestTileIDs: []int{missingID},
		}, true
	}
	return ActionPayload{}, false
}

func (g *GameState) botShouldAcceptTrade(bot *PlayerState, tr *TradeOffer) bool {
	// Ensure bot can afford any immediate 10% mortgage transfer fees on incoming mortgaged tiles.
	transferFees := 0
	for _, tid := range tr.OfferTileIDs {
		if prop := g.Properties[tid]; prop != nil && prop.Mortgaged {
			transferFees += MortgageTransferFee(VietnamBoard[tid])
		}
	}
	if bot.Cash+tr.OfferCash-tr.RequestCash < transferFees {
		return false
	}

	gained := tr.OfferCash + tr.OfferGOOJF*500
	given := tr.RequestCash + tr.RequestGOOJF*500
	botCompletesMono := false
	oppCompletesMono := false

	for _, tid := range tr.OfferTileIDs {
		tile := VietnamBoard[tid]
		val := tile.Price
		if g.Properties[tid].Mortgaged {
			val = tile.Price / 2
		}
		if g.tileCompletesMonopoly(bot.ID, tid) {
			val = int(float64(val) * 1.6)
			botCompletesMono = true
		}
		gained += val
	}
	for _, tid := range tr.RequestTileIDs {
		tile := VietnamBoard[tid]
		val := tile.Price
		if g.Properties[tid].Mortgaged {
			val = tile.Price / 2
		}
		if g.tileCompletesMonopoly(tr.FromPlayerID, tid) {
			val = int(float64(val) * 1.8)
			oppCompletesMono = true
		}
		given += val
	}

	// Hard/medium bots refuse handing an opponent a monopoly unless they also get a monopoly or huge premium.
	if oppCompletesMono && !botCompletesMono {
		if bot.BotDifficulty == BotHard {
			return gained >= int(float64(given)*1.5)
		}
		if bot.BotDifficulty == BotMedium {
			return gained >= int(float64(given)*1.3)
		}
	}
	if bot.BotDifficulty == BotEasy {
		return gained >= int(float64(given)*0.85)
	}
	if bot.BotDifficulty == BotMedium {
		return gained >= given
	}
	return gained >= int(float64(given)*1.08)
}
