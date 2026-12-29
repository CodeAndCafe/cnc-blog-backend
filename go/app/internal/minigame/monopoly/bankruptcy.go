package monopoly

import (
	"fmt"
)

func (g *GameState) enqueueDebt(debt PendingDebt) {
	if g.PendingDebt == nil {
		cp := debt
		g.PendingDebt = &cp
		g.Phase = PhaseDebtResolution
		return
	}
	g.DebtQueue = append(g.DebtQueue, debt)
}

// PayDebt settles the active PendingDebt once the debtor has sufficient cash.
func (g *GameState) PayDebt(playerID string) (*GameEvent, error) {
	if g.Phase != PhaseDebtResolution || g.PendingDebt == nil {
		return nil, ErrInvalidPhase
	}
	debt := *g.PendingDebt
	if debt.DebtorID != playerID {
		return nil, ErrNotYourTurn
	}
	debtor, _ := g.findPlayer(playerID)
	if debtor == nil || debtor.Bankrupt {
		return nil, ErrNotYourTurn
	}
	if debtor.Cash < debt.Amount {
		return nil, ErrInsufficientFunds
	}

	debtor.Cash -= debt.Amount
	switch debt.CreditorID {
	case "":
		if debt.ToFreeParkingPot && g.Rules.FreeParkingPot {
			g.FreeParkingPot += debt.Amount
		}
	case "multi":
		for _, cred := range debt.Creditors {
			if cp, _ := g.findPlayer(cred.PlayerID); cp != nil && !cp.Bankrupt {
				cp.Cash += cred.Amount
			}
		}
	default:
		if cp, _ := g.findPlayer(debt.CreditorID); cp != nil && !cp.Bankrupt {
			cp.Cash += debt.Amount
		}
	}

	g.PendingDebt = nil
	ev := g.appendEvent(GameEvent{
		Type:    "debt_paid",
		ActorID: debtor.ID,
		Amount:  debt.Amount,
		Message: fmt.Sprintf("%s đã thanh toán khoản nợ %dK (%s)", debtor.DisplayName, debt.Amount, debt.Reason),
	})

	// Special case: 3rd failed Jail doubles forced 500K bail -> now leave Jail and move by that roll!
	if debt.FromJailThirdFail {
		debtor.InJail = false
		debtor.JailTurns = 0
		d1, d2 := debt.PendingJailMoveDice[0], debt.PendingJailMoveDice[1]
		g.HasExtraRoll = false
		g.ConsecutiveDoubles = 0
		g.movePlayerForwardAndResolve(debtor, d1+d2, false)
		return ev, nil
	}

	if g.ResumePhase == "" && !g.AdvanceTurnAfterResolution && debt.NextPhase != "" {
		g.ResumePhase = debt.NextPhase
	}
	g.resumeAfterSubPhase()
	return ev, nil
}

// DeclareBankruptcy enforces anti-fake-bankruptcy and executes creditor, bank, or multi-creditor bankruptcy.
func (g *GameState) DeclareBankruptcy(playerID string) (*GameEvent, error) {
	if g.Phase == PhaseGameOver {
		return nil, ErrGameAlreadyOver
	}
	debtor, _ := g.findPlayer(playerID)
	if debtor == nil || debtor.Bankrupt {
		return nil, ErrNotYourTurn
	}

	var debt PendingDebt
	switch g.Phase {
	case PhaseDebtResolution:
		if g.PendingDebt == nil || g.PendingDebt.DebtorID != playerID {
			return nil, ErrNotYourTurn
		}
		debt = *g.PendingDebt
	case PhaseMortgageTransfer:
		// Cascade bankruptcy: player cannot even liquidate enough for the mandatory 10% transfer fee.
		if len(g.PendingMortgageTransfers) == 0 || g.PendingMortgageTransfers[0].OwnerID != playerID {
			return nil, ErrNotYourTurn
		}
		item := g.PendingMortgageTransfers[0]
		debt = PendingDebt{
			DebtorID:   playerID,
			CreditorID: "",
			Amount:     item.TransferFee,
			Reason:     fmt.Sprintf("Phá sản dây chuyền do không đủ phí chuyển nhượng 10%% (%s)", VietnamBoard[item.TileID].Name),
			NextPhase:  g.ResumePhase,
		}
	default:
		return nil, ErrInvalidPhase
	}

	// Anti-fake-bankruptcy invariant: block voluntary bankruptcy if liquidatable assets >= debt.
	if g.MaxLiquidatableCash(playerID) >= debt.Amount {
		return nil, ErrCannotVoluntarilyBankrupt
	}

	// Clear any pending trade involving the bankrupt player.
	if g.PendingTrade != nil && (g.PendingTrade.FromPlayerID == playerID || g.PendingTrade.ToPlayerID == playerID) {
		g.PendingTrade = nil
	}

	// If the current turn player goes bankrupt, advance the turn once any auctions/transfers finish.
	if g.currentPlayer().ID == playerID {
		g.AdvanceTurnAfterResolution = true
		g.HasExtraRoll = false
		g.ConsecutiveDoubles = 0
	}

	// Remove any pending mortgage transfers owned by this now-bankrupt player.
	filteredTransfers := g.PendingMortgageTransfers[:0]
	for _, tr := range g.PendingMortgageTransfers {
		if tr.OwnerID != playerID {
			filteredTransfers = append(filteredTransfers, tr)
		}
	}
	g.PendingMortgageTransfers = filteredTransfers
	g.PendingDebt = nil

	// Sell all debtor buildings back to the Bank at 50% refund, returning exact physical pieces.
	g.liquidateAllBuildingsOfPlayer(debtor)

	switch debt.CreditorID {
	case "":
		return g.executeBankBankruptcy(debtor, debt)
	case "multi":
		return g.executeMultiCreditorBankruptcy(debtor, debt)
	default:
		creditor, _ := g.findPlayer(debt.CreditorID)
		if creditor == nil || creditor.Bankrupt {
			return g.executeBankBankruptcy(debtor, debt)
		}
		return g.executePlayerCreditorBankruptcy(debtor, creditor, debt)
	}
}

func (g *GameState) liquidateAllBuildingsOfPlayer(p *PlayerState) {
	for tid, prop := range g.Properties {
		if prop.OwnerID != p.ID || prop.Houses <= 0 {
			continue
		}
		tile := VietnamBoard[tid]
		refundUnit := tile.HouseCost / 2
		if prop.Houses == 5 {
			g.BankHotels++
			p.Cash += 5 * refundUnit
		} else {
			g.BankHouses += prop.Houses
			p.Cash += prop.Houses * refundUnit
		}
		prop.Houses = 0
	}
}

func (g *GameState) markBankrupt(p *PlayerState) {
	p.Bankrupt = true
	p.InJail = false
	p.JailTurns = 0
	g.EliminationCounter++
	p.EliminationOrder = g.EliminationCounter
}

func (g *GameState) executePlayerCreditorBankruptcy(debtor, creditor *PlayerState, debt PendingDebt) (*GameEvent, error) {
	cashTransferred := debtor.Cash
	if cashTransferred > 0 {
		creditor.Cash += cashTransferred
		debtor.Cash = 0
	}

	// Transfer all GOOJF cards to creditor.
	if len(debtor.GOOJFCards) > 0 {
		creditor.GOOJFCards = append(creditor.GOOJFCards, debtor.GOOJFCards...)
		debtor.GOOJFCards = []GOOJFCard{}
	}

	// Transfer all properties preserving mortgaged status.
	owned := g.ownedTileIDsSorted(debtor.ID)
	var inheritedMortgaged []PendingMortgageTransfer
	for _, tid := range owned {
		prop := g.Properties[tid]
		prop.OwnerID = creditor.ID
		if prop.Mortgaged {
			tile := VietnamBoard[tid]
			inheritedMortgaged = append(inheritedMortgaged, PendingMortgageTransfer{
				OwnerID:        creditor.ID,
				TileID:         tid,
				MortgageValue:  tile.MortgageValue,
				TransferFee:    MortgageTransferFee(tile),
				UnmortgageCost: UnmortgageCost(tile),
				Source:         "bankruptcy",
			})
		}
	}

	creditor.BankruptciesInflicted++
	g.markBankrupt(debtor)

	ev := g.appendEvent(GameEvent{
		Type:    "bankruptcy",
		ActorID: debtor.ID,
		Amount:  cashTransferred,
		Message: fmt.Sprintf("%s phá sản trước %s! Toàn bộ tài sản đã được chuyển giao (%s)", debtor.DisplayName, creditor.DisplayName, debt.Reason),
	})

	// If only 1 player remains, game ends immediately without needing mortgage fee resolution.
	if g.checkForSoleWinner() {
		g.finishGame("last_standing")
		return ev, nil
	}
	if g.checkVietnamQuickWin(creditor.ID) {
		return ev, nil
	}

	if len(inheritedMortgaged) > 0 {
		g.PendingMortgageTransfers = append(g.PendingMortgageTransfers, inheritedMortgaged...)
	}
	if g.ResumePhase == "" && !g.AdvanceTurnAfterResolution && debt.NextPhase != "" {
		g.ResumePhase = debt.NextPhase
	}
	g.resumeAfterSubPhase()
	return ev, nil
}

func (g *GameState) executeBankBankruptcy(debtor *PlayerState, debt PendingDebt) (*GameEvent, error) {
	// Return all GOOJF cards to their exact origin decks.
	for _, card := range debtor.GOOJFCards {
		g.returnGOOJFToOriginDeck(card)
	}
	debtor.GOOJFCards = []GOOJFCard{}

	// Remaining cash goes to Bank.
	debtor.Cash = 0

	// Clear mortgages and ownership on all properties, then queue sequential Bank auctions.
	owned := g.ownedTileIDsSorted(debtor.ID)
	for _, tid := range owned {
		prop := g.Properties[tid]
		prop.OwnerID = ""
		prop.Mortgaged = false
		prop.Houses = 0
	}

	g.markBankrupt(debtor)
	ev := g.appendEvent(GameEvent{
		Type:    "bankruptcy_bank",
		ActorID: debtor.ID,
		Message: fmt.Sprintf("%s phá sản trước Ngân hàng (%s)! Các bất động sản sẽ được đem ra đấu giá", debtor.DisplayName, debt.Reason),
	})

	if g.checkForSoleWinner() {
		g.finishGame("last_standing")
		return ev, nil
	}

	nextPhase := debt.NextPhase
	if nextPhase == "" {
		nextPhase = g.afterLandingPhase()
	}
	if len(owned) > 0 {
		g.StartBankBankruptcyAuctions(owned, nextPhase)
		return ev, nil
	}
	if g.ResumePhase == "" && !g.AdvanceTurnAfterResolution {
		g.ResumePhase = nextPhase
	}
	g.resumeAfterSubPhase()
	return ev, nil
}

// executeMultiCreditorBankruptcy handles CH15 Chairman (500K to each player) insolvency:
// mortgages all remaining unmortgaged tiles for liquid cash, splits total raised cash evenly
// among unpaid creditors, returns GOOJF cards to origin decks, and clears mortgages for Bank auctions.
func (g *GameState) executeMultiCreditorBankruptcy(debtor *PlayerState, debt PendingDebt) (*GameEvent, error) {
	owned := g.ownedTileIDsSorted(debtor.ID)
	for _, tid := range owned {
		prop := g.Properties[tid]
		if !prop.Mortgaged {
			prop.Mortgaged = true
			debtor.Cash += VietnamBoard[tid].MortgageValue
		}
	}

	// Collect living creditors and split raised cash fairly (integer division + 10K steps for remainder).
	livingCreditors := make([]*PlayerState, 0, len(debt.Creditors))
	for _, c := range debt.Creditors {
		if cp, _ := g.findPlayer(c.PlayerID); cp != nil && !cp.Bankrupt {
			livingCreditors = append(livingCreditors, cp)
		}
	}
	raised := debtor.Cash
	debtor.Cash = 0
	if len(livingCreditors) > 0 && raised > 0 {
		perCred := raised / len(livingCreditors)
		rem := raised % len(livingCreditors)
		for i, cp := range livingCreditors {
			share := perCred
			if i < rem {
				share++
			}
			cp.Cash += share
		}
	}

	// Return GOOJF cards to exact origin decks.
	for _, card := range debtor.GOOJFCards {
		g.returnGOOJFToOriginDeck(card)
	}
	debtor.GOOJFCards = []GOOJFCard{}

	// Revert properties to Bank unmortgaged for sequential Bank Auctions.
	for _, tid := range owned {
		prop := g.Properties[tid]
		prop.OwnerID = ""
		prop.Mortgaged = false
		prop.Houses = 0
	}

	g.markBankrupt(debtor)
	ev := g.appendEvent(GameEvent{
		Type:    "bankruptcy_multi_creditor",
		ActorID: debtor.ID,
		Amount:  raised,
		Message: fmt.Sprintf("%s phá sản trước nhiều chủ nợ! Chia đều %dK cho các người chơi còn lại và đấu giá bất động sản", debtor.DisplayName, raised),
	})

	if g.checkForSoleWinner() {
		g.finishGame("last_standing")
		return ev, nil
	}

	nextPhase := debt.NextPhase
	if nextPhase == "" {
		nextPhase = g.afterLandingPhase()
	}
	if len(owned) > 0 {
		g.StartBankBankruptcyAuctions(owned, nextPhase)
		return ev, nil
	}
	if g.ResumePhase == "" && !g.AdvanceTurnAfterResolution {
		g.ResumePhase = nextPhase
	}
	g.resumeAfterSubPhase()
	return ev, nil
}
