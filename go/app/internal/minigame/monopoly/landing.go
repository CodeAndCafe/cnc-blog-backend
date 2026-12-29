package monopoly

import (
	"fmt"
	"slices"
)

func (g *GameState) sendToJail(p *PlayerState, reason string) {
	p.Position = JailTileIndex
	p.InJail = true
	p.JailTurns = 0
	g.ConsecutiveDoubles = 0
	g.HasExtraRoll = false
	g.Phase = PhasePostRoll
	tid := JailTileIndex
	g.appendEvent(GameEvent{
		Type:    "sent_to_jail",
		ActorID: p.ID,
		TileID:  &tid,
		Message: reason,
	})
}

func (g *GameState) awardGoSalary(p *PlayerState, exactLand bool) {
	amount := GoSalaryK
	if exactLand && g.Rules.DoubleGoSalary {
		amount = DoubleGoSalaryK
	}
	p.Cash += amount
	tid := 0
	g.appendEvent(GameEvent{
		Type:    "go_salary",
		ActorID: p.ID,
		TileID:  &tid,
		Amount:  amount,
		Message: fmt.Sprintf("%s nhận lương Bắt Đầu +%dK", p.DisplayName, amount),
	})
}

func (g *GameState) movePlayerForwardAndResolve(p *PlayerState, steps int, _ bool) {
	oldPos := p.Position
	rawNext := oldPos + steps
	newPos := rawNext % BoardSize
	p.Position = newPos
	if newPos == 0 {
		g.awardGoSalary(p, true)
	} else if rawNext >= BoardSize {
		g.awardGoSalary(p, false)
	}
	g.resolveTileLanding(p, newPos, steps, 1, false)
}

func (g *GameState) advancePlayerToTileAndResolve(p *PlayerState, targetTile int, allowGoSalary bool, rrMultiplier int, isUtilityCard bool) {
	oldPos := p.Position
	p.Position = targetTile
	if allowGoSalary {
		if targetTile == 0 {
			g.awardGoSalary(p, true)
		} else if targetTile < oldPos {
			g.awardGoSalary(p, false)
		}
	}
	diceSum := g.LastDice[0] + g.LastDice[1]
	g.resolveTileLanding(p, targetTile, diceSum, rrMultiplier, isUtilityCard)
}

func (g *GameState) resolveTileLanding(p *PlayerState, tileID int, diceSum int, rrMultiplier int, isUtilityCard bool) {
	tile := VietnamBoard[tileID]
	tid := tileID

	switch tile.Type {
	case TileTypeGo, TileTypeJail:
		g.Phase = g.afterLandingPhase()

	case TileTypeFreeParking:
		if g.Rules.FreeParkingPot && g.FreeParkingPot > 0 {
			pot := g.FreeParkingPot
			g.FreeParkingPot = 0
			p.Cash += pot
			g.appendEvent(GameEvent{
				Type:    "free_parking_pot",
				ActorID: p.ID,
				TileID:  &tid,
				Amount:  pot,
				Message: fmt.Sprintf("%s nhận toàn bộ quỹ Đỗ Xe Miễn Phí +%dK", p.DisplayName, pot),
			})
		}
		g.Phase = g.afterLandingPhase()

	case TileTypeGoToJail:
		g.sendToJail(p, fmt.Sprintf("%s đi vào ô Vào Tù! Vào Nhà Tù ngay lập tức (không nhận lương Bắt Đầu)", p.DisplayName))

	case TileTypeTax:
		g.appendEvent(GameEvent{
			Type:    "tax_due",
			ActorID: p.ID,
			TileID:  &tid,
			Amount:  tile.TaxAmount,
			Message: fmt.Sprintf("%s đến ô %s, nộp %dK", p.DisplayName, tile.Name, tile.TaxAmount),
		})
		g.chargePlayer(p, "", tile.TaxAmount, tile.Name, true, g.afterLandingPhase())

	case TileTypeChance:
		card := g.drawCard(DeckChance)
		g.resolveCard(p, card)

	case TileTypeCommunityChest:
		card := g.drawCard(DeckCommunityChest)
		g.resolveCard(p, card)

	case TileTypeProperty, TileTypeRailroad, TileTypeUtility:
		prop := g.Properties[tileID]
		if prop.OwnerID == "" {
			t := tileID
			g.PendingBuyTileID = &t
			g.Phase = PhaseBuyOrAuction
			return
		}
		if prop.OwnerID == p.ID {
			g.Phase = g.afterLandingPhase()
			return
		}
		if prop.Mortgaged {
			g.appendEvent(GameEvent{
				Type:    "rent_waived_mortgaged",
				ActorID: p.ID,
				TileID:  &tid,
				Message: fmt.Sprintf("%s đến %s nhưng ô này đang cầm cố (miễn tiền thuê)", p.DisplayName, tile.Name),
			})
			g.Phase = g.afterLandingPhase()
			return
		}

		// Chance CH08 on an owned, unmortgaged Utility requires a fresh 2d6 throw (100K * dice, never doubles).
		if isUtilityCard && tile.Type == TileTypeUtility {
			t := tileID
			g.PendingUtilityTileID = &t
			g.Phase = PhaseUtilityCardRoll
			return
		}

		rent := g.CalculateRent(tileID, diceSum, rrMultiplier)
		owner, _ := g.findPlayer(prop.OwnerID)
		g.appendEvent(GameEvent{
			Type:    "rent_charged",
			ActorID: p.ID,
			TileID:  &tid,
			Amount:  rent,
			Message: fmt.Sprintf("%s trả tiền thuê %dK tại %s cho %s", p.DisplayName, rent, tile.Name, owner.DisplayName),
		})
		g.chargePlayer(p, owner.ID, rent, fmt.Sprintf("Tiền thuê %s", tile.Name), false, g.afterLandingPhase())
	}
}

// CalculateRent computes exact official Monopoly rent for an owned, unmortgaged tile.
func (g *GameState) CalculateRent(tileID int, diceSum int, rrMultiplier int) int {
	tile, ok := GetTile(tileID)
	if !ok {
		return 0
	}
	prop := g.Properties[tileID]
	if prop == nil || prop.OwnerID == "" || prop.Mortgaged {
		return 0
	}
	switch tile.Type {
	case TileTypeProperty:
		if prop.Houses > 0 {
			return tile.Rents[prop.Houses]
		}
		baseRent := tile.Rents[0]
		// Official rule: unimproved monopoly doubles base rent even if a sibling tile is mortgaged.
		if g.HasMonopoly(prop.OwnerID, tile.Group) {
			return baseRent * 2
		}
		return baseRent

	case TileTypeRailroad:
		// Official rule: count all railroads owned by owner INCLUDING mortgaged ones.
		count := g.CountOwnedInGroup(prop.OwnerID, ColorRailroad)
		rrRents := [5]int{0, 250, 500, 1000, 2000}
		if count > 4 {
			count = 4
		}
		if rrMultiplier < 1 {
			rrMultiplier = 1
		}
		return rrRents[count] * rrMultiplier

	case TileTypeUtility:
		// Official rule: count all utilities owned by owner INCLUDING mortgaged ones.
		count := g.CountOwnedInGroup(prop.OwnerID, ColorUtility)
		if count >= 2 {
			return 100 * diceSum
		}
		return 40 * diceSum
	}
	return 0
}

func (g *GameState) resolveCard(p *PlayerState, card MonopolyCardSpec) {
	cp := card
	g.LastCard = &cp
	deckLabel := "Cơ Hội"
	if card.Deck == DeckCommunityChest {
		deckLabel = "Khí Vận"
	}
	g.appendEvent(GameEvent{
		Type:      "card_drawn",
		ActorID:   p.ID,
		CardID:    card.ID,
		CardDeck:  string(card.Deck),
		CardTitle: card.Title,
		Message:   fmt.Sprintf("%s rút thẻ %s: %s - %s", p.DisplayName, deckLabel, card.Title, card.Description),
	})

	switch card.Effect {
	case CardEffectAdvanceToTile:
		g.advancePlayerToTileAndResolve(p, card.TargetTile, true, 1, false)

	case CardEffectAdvanceNearestRR:
		target, passesGo := NearestRailroad(p.Position)
		p.Position = target
		if passesGo {
			g.awardGoSalary(p, false)
		}
		g.resolveTileLanding(p, target, g.LastDice[0]+g.LastDice[1], 2, false)

	case CardEffectAdvanceNearestUtl:
		target, passesGo := NearestUtility(p.Position)
		p.Position = target
		if passesGo {
			g.awardGoSalary(p, false)
		}
		g.resolveTileLanding(p, target, g.LastDice[0]+g.LastDice[1], 1, true)

	case CardEffectGoBackSpaces:
		// Official rule: backward movement NEVER grants GO salary; tile 36 -> tile 33 triggers Khi Van chain draw!
		newPos := (p.Position - card.Amount + BoardSize) % BoardSize
		p.Position = newPos
		g.resolveTileLanding(p, newPos, g.LastDice[0]+g.LastDice[1], 1, false)

	case CardEffectGoToJail:
		g.sendToJail(p, fmt.Sprintf("%s phải vào Tù theo thẻ %s (không nhận lương Bắt Đầu)", p.DisplayName, card.ID))

	case CardEffectCollectBank:
		p.Cash += card.Amount
		g.Phase = g.afterLandingPhase()

	case CardEffectPayBank:
		g.chargePlayer(p, "", card.Amount, card.Title, true, g.afterLandingPhase())

	case CardEffectGOOJF:
		p.GOOJFCards = append(p.GOOJFCards, GOOJFCard{CardID: card.ID, Deck: card.Deck})
		g.Phase = g.afterLandingPhase()

	case CardEffectRepairs:
		// Official rule: repair debt is LOCKED immediately at card draw (cannot sell houses to lower it).
		houses, hotels := g.CountPlayerBuildings(p.ID)
		total := houses*card.PerHouse + hotels*card.PerHotel
		if total <= 0 {
			g.Phase = g.afterLandingPhase()
			return
		}
		g.chargePlayer(p, "", total, fmt.Sprintf("%s (%d nhà, %d khách sạn)", card.Title, houses, hotels), true, g.afterLandingPhase())

	case CardEffectPayEachPlayer:
		// CH15 Chairman: 500K to each non-bankrupt opponent (multi-creditor atomic obligation).
		var creditors []CreditorObligation
		total := 0
		for i := range g.Players {
			op := &g.Players[i]
			if op.ID == p.ID || op.Bankrupt {
				continue
			}
			creditors = append(creditors, CreditorObligation{PlayerID: op.ID, Amount: card.Amount})
			total += card.Amount
		}
		if total == 0 {
			g.Phase = g.afterLandingPhase()
			return
		}
		if p.Cash >= total {
			p.Cash -= total
			for _, cred := range creditors {
				if cp, _ := g.findPlayer(cred.PlayerID); cp != nil {
					cp.Cash += cred.Amount
				}
			}
			g.Phase = g.afterLandingPhase()
			return
		}
		g.enqueueDebt(PendingDebt{
			DebtorID:   p.ID,
			CreditorID: "multi",
			Creditors:  creditors,
			Amount:     total,
			Reason:     card.Title,
			NextPhase:  g.afterLandingPhase(),
		})

	case CardEffectCollectEachPlayer:
		// CC09 Birthday: +100K from each non-bankrupt opponent (queue debt for any opponent short on cash).
		nextPhase := g.afterLandingPhase()
		for i := range g.Players {
			op := &g.Players[i]
			if op.ID == p.ID || op.Bankrupt {
				continue
			}
			if op.Cash >= card.Amount {
				op.Cash -= card.Amount
				p.Cash += card.Amount
			} else {
				g.enqueueDebt(PendingDebt{
					DebtorID:   op.ID,
					CreditorID: p.ID,
					Amount:     card.Amount,
					Reason:     fmt.Sprintf("%s (%s)", card.Title, p.DisplayName),
					NextPhase:  nextPhase,
				})
			}
		}
		if g.PendingDebt == nil {
			g.Phase = nextPhase
		} else {
			g.ResumePhase = nextPhase
		}
	}
}

func (g *GameState) chargePlayer(debtor *PlayerState, creditorID string, amount int, reason string, toFreeParking bool, nextPhase GamePhase) {
	if amount <= 0 {
		g.Phase = nextPhase
		return
	}
	if debtor.Cash >= amount {
		debtor.Cash -= amount
		if creditorID == "" {
			if toFreeParking && g.Rules.FreeParkingPot {
				g.FreeParkingPot += amount
			}
		} else if cred, _ := g.findPlayer(creditorID); cred != nil && !cred.Bankrupt {
			cred.Cash += amount
		}
		g.Phase = nextPhase
		return
	}
	g.enqueueDebt(PendingDebt{
		DebtorID:         debtor.ID,
		CreditorID:       creditorID,
		Amount:           amount,
		Reason:           reason,
		ToFreeParkingPot: toFreeParking,
		NextPhase:        nextPhase,
	})
}

// Clone returns a deep copy of GameState safe for JSON serialization without holding locks.
func (g *GameState) Clone() *GameState {
	if g == nil {
		return nil
	}
	cp := *g
	cp.rng = nil
	cp.diceRoller = nil

	cp.Players = make([]PlayerState, len(g.Players))
	for i := range g.Players {
		cp.Players[i] = g.Players[i]
		cp.Players[i].GOOJFCards = slices.Clone(g.Players[i].GOOJFCards)
	}
	cp.Properties = make(map[int]*PropertyState, len(g.Properties))
	for k, v := range g.Properties {
		if v != nil {
			vc := *v
			cp.Properties[k] = &vc
		}
	}
	cp.ChanceDeck = slices.Clone(g.ChanceDeck)
	cp.CommunityDeck = slices.Clone(g.CommunityDeck)
	if g.LastCard != nil {
		lc := *g.LastCard
		cp.LastCard = &lc
	}
	if g.PendingBuyTileID != nil {
		v := *g.PendingBuyTileID
		cp.PendingBuyTileID = &v
	}
	if g.PendingUtilityTileID != nil {
		v := *g.PendingUtilityTileID
		cp.PendingUtilityTileID = &v
	}
	if g.Auction != nil {
		ac := *g.Auction
		ac.EligiblePlayerIDs = slices.Clone(g.Auction.EligiblePlayerIDs)
		ac.PassedPlayerIDs = slices.Clone(g.Auction.PassedPlayerIDs)
		ac.QueueTileIDs = slices.Clone(g.Auction.QueueTileIDs)
		cp.Auction = &ac
	}
	if g.PendingTrade != nil {
		tc := *g.PendingTrade
		tc.OfferTileIDs = slices.Clone(g.PendingTrade.OfferTileIDs)
		tc.RequestTileIDs = slices.Clone(g.PendingTrade.RequestTileIDs)
		cp.PendingTrade = &tc
	}
	if g.PendingDebt != nil {
		dc := *g.PendingDebt
		dc.Creditors = slices.Clone(g.PendingDebt.Creditors)
		cp.PendingDebt = &dc
	}
	cp.DebtQueue = slices.Clone(g.DebtQueue)
	cp.PendingMortgageTransfers = slices.Clone(g.PendingMortgageTransfers)
	if len(g.RollOffHistory) > 0 {
		cp.RollOffHistory = make([]RollOffRound, len(g.RollOffHistory))
		for i, r := range g.RollOffHistory {
			rc := r
			rc.TiedIDs = slices.Clone(r.TiedIDs)
			rc.Rolls = make(map[string][2]int, len(r.Rolls))
			for k, v := range r.Rolls {
				rc.Rolls[k] = v
			}
			cp.RollOffHistory[i] = rc
		}
	}
	cp.Events = make([]GameEvent, len(g.Events))
	for i, ev := range g.Events {
		ec := ev
		if ev.TileID != nil {
			t := *ev.TileID
			ec.TileID = &t
		}
		ec.Dice = slices.Clone(ev.Dice)
		cp.Events[i] = ec
	}
	cp.FinalStandings = slices.Clone(g.FinalStandings)
	return &cp
}
