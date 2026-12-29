package monopoly

import (
	"fmt"
	"slices"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

func dedupeSortedInts(in []int) ([]int, bool) {
	if len(in) == 0 {
		return []int{}, true
	}
	out := make([]int, len(in))
	copy(out, in)
	slices.Sort(out)
	for i := 1; i < len(out); i++ {
		if out[i] == out[i-1] {
			return nil, false
		}
	}
	return out, true
}

func (g *GameState) validateTradeItems(from, to *PlayerState, offerCash, reqCash int, offerTiles, reqTiles []int, offerGOOJF, reqGOOJF int) error {
	if from == nil || to == nil || from.Bankrupt || to.Bankrupt || from.ID == to.ID {
		return ErrInvalidTrade
	}
	if offerCash < 0 || reqCash < 0 || offerGOOJF < 0 || reqGOOJF < 0 {
		return ErrInvalidTrade
	}
	if offerCash > from.Cash || reqCash > to.Cash {
		return ErrInsufficientFunds
	}
	if offerGOOJF > len(from.GOOJFCards) || reqGOOJF > len(to.GOOJFCards) {
		return ErrNoGOOJFCard
	}
	hasAnyItem := offerCash > 0 || reqCash > 0 || len(offerTiles) > 0 || len(reqTiles) > 0 || offerGOOJF > 0 || reqGOOJF > 0
	if !hasAnyItem {
		return ErrInvalidTrade
	}

	for _, tid := range offerTiles {
		tile, ok := GetTile(tid)
		if !ok || !IsPurchasableTile(tid) {
			return ErrInvalidTile
		}
		prop := g.Properties[tid]
		if prop == nil || prop.OwnerID != from.ID {
			return ErrNotPropertyOwner
		}
		// Official rule: cannot trade any property if ANY tile in its color group has buildings.
		if tile.Type == TileTypeProperty && g.AnyGroupHasBuildings(tile.Group) {
			return ErrGroupHasBuildings
		}
	}
	for _, tid := range reqTiles {
		tile, ok := GetTile(tid)
		if !ok || !IsPurchasableTile(tid) {
			return ErrInvalidTile
		}
		prop := g.Properties[tid]
		if prop == nil || prop.OwnerID != to.ID {
			return ErrNotPropertyOwner
		}
		if tile.Type == TileTypeProperty && g.AnyGroupHasBuildings(tile.Group) {
			return ErrGroupHasBuildings
		}
	}
	return nil
}

func isTradeBlockedPhase(phase GamePhase) bool {
	switch phase {
	case PhaseGameOver,
		PhaseAuction,
		PhaseCardReveal,
		PhaseUtilityCardRoll,
		PhaseJailEntryGOOJF,
		PhaseTaxChoice,
		PhaseMortgageTransfer:
		return true
	default:
		return false
	}
}

// ProposeTrade creates an atomic player-to-player trade proposal.
func (g *GameState) ProposeTrade(fromPlayerID string, payload ActionPayload) (*GameEvent, error) {
	if isTradeBlockedPhase(g.Phase) {
		return nil, ErrInvalidPhase
	}
	if g.PendingTrade != nil {
		return nil, ErrInvalidTrade
	}
	from, _ := g.findPlayer(fromPlayerID)
	to, _ := g.findPlayer(payload.ToPlayerID)
	offerTiles, ok1 := dedupeSortedInts(payload.OfferTileIDs)
	reqTiles, ok2 := dedupeSortedInts(payload.RequestTileIDs)
	if !ok1 || !ok2 {
		return nil, ErrInvalidTrade
	}
	if err := g.validateTradeItems(
		from, to,
		payload.OfferCash, payload.RequestCash,
		offerTiles, reqTiles,
		payload.OfferGOOJF, payload.RequestGOOJF,
	); err != nil {
		return nil, err
	}

	g.PendingTrade = &TradeOffer{
		ID:             base.GenerateUUID().String(),
		FromPlayerID:   from.ID,
		ToPlayerID:     to.ID,
		OfferCash:      payload.OfferCash,
		RequestCash:    payload.RequestCash,
		OfferTileIDs:   offerTiles,
		RequestTileIDs: reqTiles,
		OfferGOOJF:     payload.OfferGOOJF,
		RequestGOOJF:   payload.RequestGOOJF,
		Status:         "pending",
	}
	return g.appendEvent(GameEvent{
		Type:    "trade_proposed",
		ActorID: from.ID,
		Message: fmt.Sprintf("%s gửi đề nghị giao dịch cho %s", from.DisplayName, to.DisplayName),
	}), nil
}

// AcceptTrade executes the active TradeOffer atomically and triggers 10% mortgage transfer
// resolution for any mortgaged properties that changed hands.
func (g *GameState) AcceptTrade(playerID string) (*GameEvent, error) {
	if isTradeBlockedPhase(g.Phase) || g.PendingTrade == nil {
		return nil, ErrInvalidPhase
	}
	tr := g.PendingTrade
	if tr.ToPlayerID != playerID {
		return nil, ErrNotYourTurn
	}
	from, _ := g.findPlayer(tr.FromPlayerID)
	to, _ := g.findPlayer(tr.ToPlayerID)
	if err := g.validateTradeItems(
		from, to,
		tr.OfferCash, tr.RequestCash,
		tr.OfferTileIDs, tr.RequestTileIDs,
		tr.OfferGOOJF, tr.RequestGOOJF,
	); err != nil {
		g.PendingTrade = nil
		return nil, err
	}

	// 1. Atomic cash swap.
	from.Cash = from.Cash - tr.OfferCash + tr.RequestCash
	to.Cash = to.Cash - tr.RequestCash + tr.OfferCash

	// 2. Atomic GOOJF card swap preserving exact origin decks.
	if tr.OfferGOOJF > 0 {
		moved := append([]GOOJFCard(nil), from.GOOJFCards[:tr.OfferGOOJF]...)
		from.GOOJFCards = from.GOOJFCards[tr.OfferGOOJF:]
		to.GOOJFCards = append(to.GOOJFCards, moved...)
	}
	if tr.RequestGOOJF > 0 {
		moved := append([]GOOJFCard(nil), to.GOOJFCards[:tr.RequestGOOJF]...)
		to.GOOJFCards = to.GOOJFCards[tr.RequestGOOJF:]
		from.GOOJFCards = append(from.GOOJFCards, moved...)
	}

	// 3. Atomic property ownership swap + 10% mortgage transfer queue.
	var newTransfers []PendingMortgageTransfer
	for _, tid := range tr.OfferTileIDs {
		prop := g.Properties[tid]
		prop.OwnerID = to.ID
		if prop.Mortgaged {
			tile := VietnamBoard[tid]
			newTransfers = append(newTransfers, PendingMortgageTransfer{
				OwnerID:        to.ID,
				TileID:         tid,
				MortgageValue:  tile.MortgageValue,
				TransferFee:    MortgageTransferFee(tile),
				UnmortgageCost: UnmortgageCost(tile),
				Source:         "trade",
			})
		}
	}
	for _, tid := range tr.RequestTileIDs {
		prop := g.Properties[tid]
		prop.OwnerID = from.ID
		if prop.Mortgaged {
			tile := VietnamBoard[tid]
			newTransfers = append(newTransfers, PendingMortgageTransfer{
				OwnerID:        from.ID,
				TileID:         tid,
				MortgageValue:  tile.MortgageValue,
				TransferFee:    MortgageTransferFee(tile),
				UnmortgageCost: UnmortgageCost(tile),
				Source:         "trade",
			})
		}
	}

	g.PendingTrade = nil
	ev := g.appendEvent(GameEvent{
		Type:    "trade_accepted",
		ActorID: to.ID,
		Message: fmt.Sprintf("%s đồng ý giao dịch với %s", to.DisplayName, from.DisplayName),
	})

	firstCheck, secondCheck := from.ID, to.ID
	if cur := g.currentPlayer(); cur != nil && cur.ID == to.ID {
		firstCheck, secondCheck = to.ID, from.ID
	}
	if g.checkVietnamQuickWin(firstCheck, secondCheck) {
		return ev, nil
	}

	if len(newTransfers) > 0 {
		// Only save base turn phases in ResumePhase; subphases like PhaseDebtResolution
		// resume automatically via PendingDebt/DebtQueue checks in resumeAfterSubPhase().
		if (g.Phase == PhasePreRoll || g.Phase == PhaseBuyOrAuction || g.Phase == PhasePostRoll) && g.ResumePhase == "" {
			g.ResumePhase = g.Phase
		}
		g.PendingMortgageTransfers = append(g.PendingMortgageTransfers, newTransfers...)
		g.Phase = PhaseMortgageTransfer
	}
	return ev, nil
}

// RejectTrade declines an incoming TradeOffer.
func (g *GameState) RejectTrade(playerID string) (*GameEvent, error) {
	if g.PendingTrade == nil {
		return nil, ErrInvalidPhase
	}
	if g.PendingTrade.ToPlayerID != playerID {
		return nil, ErrNotYourTurn
	}
	to, _ := g.findPlayer(playerID)
	from, _ := g.findPlayer(g.PendingTrade.FromPlayerID)
	g.PendingTrade = nil
	return g.appendEvent(GameEvent{
		Type:    "trade_rejected",
		ActorID: playerID,
		Message: fmt.Sprintf("%s từ chối đề nghị giao dịch của %s", to.DisplayName, from.DisplayName),
	}), nil
}

// CancelTrade withdraws an outgoing TradeOffer.
func (g *GameState) CancelTrade(playerID string) (*GameEvent, error) {
	if g.PendingTrade == nil {
		return nil, ErrInvalidPhase
	}
	if g.PendingTrade.FromPlayerID != playerID {
		return nil, ErrNotYourTurn
	}
	from, _ := g.findPlayer(playerID)
	g.PendingTrade = nil
	return g.appendEvent(GameEvent{
		Type:    "trade_cancelled",
		ActorID: playerID,
		Message: fmt.Sprintf("%s đã hủy đề nghị giao dịch", from.DisplayName),
	}), nil
}
