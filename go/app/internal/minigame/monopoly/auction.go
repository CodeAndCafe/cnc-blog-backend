package monopoly

import (
	"fmt"
	"slices"
)

// startAuction launches a Mandatory Auction for tileID starting at 10K.
// All non-bankrupt players (including decliner and jailed players) are eligible to bid.
func (g *GameState) startAuction(tileID int, reason string, queueRest []int, nextPhase GamePhase) {
	eligible := g.orderedEligibleAuctionPlayers()
	if len(eligible) == 0 {
		g.Auction = nil
		g.resumeAfterSubPhase()
		return
	}
	g.Auction = &AuctionState{
		TileID:                tileID,
		Reason:                reason,
		HighestBid:            0,
		HighestBidderID:       "",
		MinNextBid:            MinAuctionBidK,
		EligiblePlayerIDs:     eligible,
		PassedPlayerIDs:       []string{},
		CurrentBidderID:       eligible[0],
		QueueTileIDs:          queueRest,
		NextPhaseAfterAuction: nextPhase,
	}
	g.Phase = PhaseAuction
	tile := VietnamBoard[tileID]
	tid := tileID
	g.appendEvent(GameEvent{
		Type:    "auction_started",
		TileID:  &tid,
		Amount:  MinAuctionBidK,
		Message: fmt.Sprintf("Mở đấu giá %s (khởi điểm %dK)", tile.Name, MinAuctionBidK),
	})
}

// StartBankBankruptcyAuctions queues sequential Bank auctions for all tiles returned to the Bank.
func (g *GameState) StartBankBankruptcyAuctions(tileIDs []int, nextPhase GamePhase) {
	if len(tileIDs) == 0 {
		g.resumeAfterSubPhase()
		return
	}
	rest := make([]int, 0, len(tileIDs)-1)
	if len(tileIDs) > 1 {
		rest = append(rest, tileIDs[1:]...)
	}
	g.startAuction(tileIDs[0], "bank_bankruptcy", rest, nextPhase)
}

func (g *GameState) orderedEligibleAuctionPlayers() []string {
	n := len(g.Players)
	out := make([]string, 0, n)
	if n == 0 {
		return out
	}
	// Start clockwise from the current player (all non-bankrupt players, including decliner and jailed players).
	for offset := 0; offset < n; offset++ {
		idx := (g.CurrentPlayerIdx + offset) % n
		if !g.Players[idx].Bankrupt {
			out = append(out, g.Players[idx].ID)
		}
	}
	return out
}

func (a *AuctionState) remainingBidders() []string {
	rem := make([]string, 0, len(a.EligiblePlayerIDs))
	for _, pid := range a.EligiblePlayerIDs {
		if !slices.Contains(a.PassedPlayerIDs, pid) {
			rem = append(rem, pid)
		}
	}
	return rem
}

func (a *AuctionState) nextBidderAfter(actorID string) string {
	n := len(a.EligiblePlayerIDs)
	if n == 0 {
		return ""
	}
	startIdx := 0
	for i, pid := range a.EligiblePlayerIDs {
		if pid == actorID {
			startIdx = i
			break
		}
	}
	for offset := 1; offset <= n; offset++ {
		cand := a.EligiblePlayerIDs[(startIdx+offset)%n]
		if !slices.Contains(a.PassedPlayerIDs, cand) {
			return cand
		}
	}
	return ""
}

// AuctionBid places a valid bid for playerID in the active auction.
func (g *GameState) AuctionBid(playerID string, amount int) (*GameEvent, error) {
	if g.Phase != PhaseAuction || g.Auction == nil {
		return nil, ErrInvalidPhase
	}
	a := g.Auction
	if a.CurrentBidderID != playerID {
		return nil, ErrNotYourTurn
	}
	if slices.Contains(a.PassedPlayerIDs, playerID) || !slices.Contains(a.EligiblePlayerIDs, playerID) {
		return nil, ErrInvalidBid
	}
	p, _ := g.findPlayer(playerID)
	if p == nil || p.Bankrupt {
		return nil, ErrInvalidBid
	}
	minRequired := MinAuctionBidK
	if a.HighestBid > 0 {
		minRequired = a.HighestBid + AuctionStepK
	}
	if amount < minRequired || amount > p.Cash {
		return nil, ErrInvalidBid
	}

	a.HighestBid = amount
	a.HighestBidderID = playerID
	a.MinNextBid = amount + AuctionStepK

	tile := VietnamBoard[a.TileID]
	tid := a.TileID
	ev := g.appendEvent(GameEvent{
		Type:    "auction_bid",
		ActorID: p.ID,
		TileID:  &tid,
		Amount:  amount,
		Message: fmt.Sprintf("%s trả giá %dK cho %s", p.DisplayName, amount, tile.Name),
	})

	// If everyone else already passed, the bidder wins immediately.
	rem := a.remainingBidders()
	if len(rem) == 1 && rem[0] == playerID {
		return g.finishCurrentAuction(), nil
	}

	a.CurrentBidderID = a.nextBidderAfter(playerID)
	return ev, nil
}

// AuctionPass withdraws playerID from the active auction.
func (g *GameState) AuctionPass(playerID string) (*GameEvent, error) {
	if g.Phase != PhaseAuction || g.Auction == nil {
		return nil, ErrInvalidPhase
	}
	a := g.Auction
	if a.CurrentBidderID != playerID {
		return nil, ErrNotYourTurn
	}
	if slices.Contains(a.PassedPlayerIDs, playerID) || !slices.Contains(a.EligiblePlayerIDs, playerID) {
		return nil, ErrInvalidBid
	}
	p, _ := g.findPlayer(playerID)
	a.PassedPlayerIDs = append(a.PassedPlayerIDs, playerID)

	tile := VietnamBoard[a.TileID]
	tid := a.TileID
	ev := g.appendEvent(GameEvent{
		Type:    "auction_pass",
		ActorID: playerID,
		TileID:  &tid,
		Message: fmt.Sprintf("%s bỏ lượt đấu giá %s", p.DisplayName, tile.Name),
	})

	rem := a.remainingBidders()
	// Case 1: Nobody left (0 bids -> stays unowned).
	if len(rem) == 0 {
		return g.finishCurrentAuction(), nil
	}
	// Case 2: Exactly 1 bidder left AND that bidder already holds the highest bid -> immediate win!
	if len(rem) == 1 && a.HighestBidderID == rem[0] {
		return g.finishCurrentAuction(), nil
	}
	// Case 3: 1 bidder left with 0 bids so far, or >= 2 bidders left -> continue to next bidder.
	a.CurrentBidderID = a.nextBidderAfter(playerID)
	return ev, nil
}

func (g *GameState) finishCurrentAuction() *GameEvent {
	a := g.Auction
	tile := VietnamBoard[a.TileID]
	tid := a.TileID
	queueRest := a.QueueTileIDs
	reason := a.Reason
	nextPhase := a.NextPhaseAfterAuction

	var ev *GameEvent
	winnerID := ""
	if a.HighestBidderID != "" && a.HighestBid > 0 {
		winner, _ := g.findPlayer(a.HighestBidderID)
		if winner != nil && !winner.Bankrupt && winner.Cash >= a.HighestBid {
			winner.Cash -= a.HighestBid
			prop := g.Properties[a.TileID]
			prop.OwnerID = winner.ID
			prop.Mortgaged = false
			prop.Houses = 0
			winnerID = winner.ID
			ev = g.appendEvent(GameEvent{
				Type:    "auction_won",
				ActorID: winner.ID,
				TileID:  &tid,
				Amount:  a.HighestBid,
				Message: fmt.Sprintf("%s thắng đấu giá %s với giá %dK", winner.DisplayName, tile.Name, a.HighestBid),
			})
		}
	}
	if ev == nil {
		ev = g.appendEvent(GameEvent{
			Type:    "auction_no_bids",
			TileID:  &tid,
			Message: fmt.Sprintf("Không có người trả giá, %s tiếp tục thuộc về Ngân hàng", tile.Name),
		})
	}

	g.Auction = nil
	if winnerID != "" && g.checkVietnamQuickWin(winnerID) {
		return ev
	}
	if len(queueRest) > 0 && g.activePlayerCount() > 1 {
		nextTile := queueRest[0]
		rest := queueRest[1:]
		g.startAuction(nextTile, reason, rest, nextPhase)
		return ev
	}

	if g.ResumePhase == "" && !g.AdvanceTurnAfterResolution && (nextPhase == PhasePreRoll || nextPhase == PhasePostRoll) {
		g.ResumePhase = nextPhase
	}
	g.resumeAfterSubPhase()
	return ev
}
