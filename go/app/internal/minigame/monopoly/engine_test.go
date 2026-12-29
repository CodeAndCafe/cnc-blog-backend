package monopoly

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func queuedDice(pairs ...[2]int) DiceRoller {
	idx := 0
	return func() (int, int) {
		if idx >= len(pairs) {
			return 1, 2
		}
		p := pairs[idx]
		idx++
		return p[0], p[1]
	}
}

func testPlayers(n int) []PlayerConfig {
	names := []string{"An", "Bình", "Chi", "Dũng"}
	tokens := []TokenID{TokenNonLa, TokenXichLo, TokenDragon, TokenCoffee}
	out := make([]PlayerConfig, n)
	for i := 0; i < n; i++ {
		out[i] = PlayerConfig{
			ID:          "p" + string(rune('1'+i)),
			PlayerType:  PlayerTypeUser,
			DisplayName: names[i],
			TokenID:     tokens[i],
		}
	}
	return out
}

func newDeterministicGame(t *testing.T, n int, rules GameRulesConfig) *GameState {
	t.Helper()
	// Roll-off gives p1 highest so p1 always goes first in seat order p1, p2, ...
	rollOff := make([][2]int, n)
	for i := 0; i < n; i++ {
		if i == 0 {
			rollOff[i] = [2]int{6, 6}
		} else {
			rollOff[i] = [2]int{1, 1}
		}
	}
	g, err := NewGame("test-game", ModeOnline, rules, BotMedium, testPlayers(n), 42, queuedDice(rollOff...))
	if err != nil {
		t.Fatalf("NewGame failed: %v", err)
	}
	return g
}

func assertInvariants(t *testing.T, g *GameState) {
	t.Helper()
	boardHouses := 0
	boardHotels := 0
	for tid, prop := range g.Properties {
		if prop.OwnerID != "" {
			p, _ := g.findPlayer(prop.OwnerID)
			if p == nil || p.Bankrupt {
				t.Fatalf("tile %d owned by missing/bankrupt player %q", tid, prop.OwnerID)
			}
		}
		if prop.Houses < 0 || prop.Houses > 5 {
			t.Fatalf("tile %d invalid houses=%d", tid, prop.Houses)
		}
		if prop.Houses == 5 {
			boardHotels++
		} else {
			boardHouses += prop.Houses
		}
		if prop.Mortgaged && prop.Houses > 0 {
			t.Fatalf("tile %d is both mortgaged and has %d houses", tid, prop.Houses)
		}
	}
	if g.BankHouses < 0 || g.BankHouses+boardHouses != MaxBankHouses {
		t.Fatalf("house conservation violated: bank=%d board=%d sum=%d want=%d", g.BankHouses, boardHouses, g.BankHouses+boardHouses, MaxBankHouses)
	}
	if g.BankHotels < 0 || g.BankHotels+boardHotels != MaxBankHotels {
		t.Fatalf("hotel conservation violated: bank=%d board=%d sum=%d want=%d", g.BankHotels, boardHotels, g.BankHotels+boardHotels, MaxBankHotels)
	}
	// Check non-negative cash and GOOJF card conservation (exact 1 CH10, exact 1 CC05).
	ch10Count := 0
	cc05Count := 0
	for _, id := range g.ChanceDeck {
		if id == "CH10" {
			ch10Count++
		}
	}
	for _, id := range g.CommunityDeck {
		if id == "CC05" {
			cc05Count++
		}
	}
	if g.PendingCard != nil && g.PendingCard.Card.Effect == CardEffectGOOJF {
		if g.PendingCard.Card.ID == "CH10" && g.PendingCard.Card.Deck == DeckChance {
			ch10Count++
		}
		if g.PendingCard.Card.ID == "CC05" && g.PendingCard.Card.Deck == DeckCommunityChest {
			cc05Count++
		}
	}
	if g.Phase == PhaseGameOver {
		if g.PendingCard != nil || g.PendingJailEntry != nil || g.PendingTaxChoice != nil {
			t.Fatalf("game_over still has pending states: card=%+v jail=%+v tax=%+v", g.PendingCard, g.PendingJailEntry, g.PendingTaxChoice)
		}
	}
	for _, p := range g.Players {
		if p.Cash < 0 {
			t.Fatalf("player %s has negative cash %d", p.ID, p.Cash)
		}
		if p.Bankrupt && len(p.GOOJFCards) > 0 {
			t.Fatalf("bankrupt player %s still holds GOOJF cards", p.ID)
		}
		for _, c := range p.GOOJFCards {
			if c.CardID == "CH10" && c.Deck == DeckChance {
				ch10Count++
			}
			if c.CardID == "CC05" && c.Deck == DeckCommunityChest {
				cc05Count++
			}
		}
	}
	if ch10Count != 1 || cc05Count != 1 {
		t.Fatalf("GOOJF conservation violated: ch10=%d cc05=%d", ch10Count, cc05Count)
	}
}

func TestBoardAndCardsIntegrityAndZeroDashes(t *testing.T) {
	if len(VietnamBoard) != 40 {
		t.Fatalf("len(VietnamBoard) = %d, want 40", len(VietnamBoard))
	}
	for i, tile := range VietnamBoard {
		if tile.ID != i {
			t.Fatalf("tile[%d].ID = %d", i, tile.ID)
		}
		if strings.ContainsAny(tile.Name, "\u2014\u2013") {
			t.Fatalf("tile %d name contains em/en dash: %q", i, tile.Name)
		}
		if tile.Price > 0 && tile.MortgageValue != tile.Price/2 {
			t.Fatalf("tile %d mortgage %d != price/2 (%d)", i, tile.MortgageValue, tile.Price/2)
		}
	}
	if len(ChanceCardsVN) != 16 || len(CommunityChestCardsVN) != 16 {
		t.Fatalf("deck sizes = (%d, %d), want (16, 16)", len(ChanceCardsVN), len(CommunityChestCardsVN))
	}
	for _, c := range append(slices.Clone(ChanceCardsVN), CommunityChestCardsVN...) {
		if strings.ContainsAny(c.Title+c.Description, "\u2014\u2013") {
			t.Fatalf("card %s contains em/en dash", c.ID)
		}
	}
	if VietnamBoard[39].Name != "Landmark 81" || VietnamBoard[39].Price != 4000 || VietnamBoard[39].Rents[5] != 20000 {
		t.Fatalf("unexpected tile 39 spec: %+v", VietnamBoard[39])
	}
}

func TestRule01TurnOrderRollOffTieReRolls(t *testing.T) {
	players := []PlayerState{
		{ID: "p1", DisplayName: "An"},
		{ID: "p2", DisplayName: "Bình"},
		{ID: "p3", DisplayName: "Chi"},
	}
	// Round 1: p1=8, p2=10, p3=10 (tie between p2 & p3)
	// Round 2 (only p2 & p3 re-roll): p2=7, p3=11 -> p3 wins!
	ordered, rounds := RunTurnOrderRollOff(players, queuedDice(
		[2]int{4, 4}, [2]int{5, 5}, [2]int{6, 4},
		[2]int{3, 4}, [2]int{6, 5},
	))
	if len(rounds) != 2 {
		t.Fatalf("rounds = %d, want 2", len(rounds))
	}
	if len(rounds[0].TiedIDs) != 2 || rounds[1].WinnerID != "p3" {
		t.Fatalf("unexpected roll-off history: %+v", rounds)
	}
	if ordered[0].ID != "p3" || ordered[1].ID != "p1" || ordered[2].ID != "p2" {
		t.Fatalf("expected clockwise rotation [p3, p1, p2], got [%s, %s, %s]", ordered[0].ID, ordered[1].ID, ordered[2].ID)
	}
}

func TestRule02ThreeConsecutiveDoublesInstantJailNoGoSalary(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{})
	g.Players[0].Position = 38 // Right before GO!
	g.ConsecutiveDoubles = 2
	cashBefore := g.Players[0].Cash
	g.SetDiceRoller(queuedDice([2]int{2, 2})) // Would have passed GO if allowed to move!

	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("RollDice failed: %v", err)
	}
	p1 := g.Players[0]
	if !p1.InJail || p1.Position != JailTileIndex {
		t.Fatalf("expected p1 instant Jail at 10, got inJail=%v pos=%d", p1.InJail, p1.Position)
	}
	if p1.Cash != cashBefore {
		t.Fatalf("3rd consecutive doubles must NOT award GO salary: cash=%d want=%d", p1.Cash, cashBefore)
	}
	if g.HasExtraRoll || g.Phase != PhasePostRoll {
		t.Fatalf("expected PhasePostRoll & no extra roll, got phase=%s extra=%v", g.Phase, g.HasExtraRoll)
	}
}

func TestRule03GoSalaryAndDoubleGoHouseRule(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{DoubleGoSalary: true})
	g.Players[0].Position = 35
	cashBefore := g.Players[0].Cash
	g.SetDiceRoller(queuedDice([2]int{2, 3})) // Exact land on tile 0!

	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("RollDice failed: %v", err)
	}
	if g.Players[0].Position != 0 || g.Players[0].Cash != cashBefore+DoubleGoSalaryK {
		t.Fatalf("expected exact GO land +4000K, pos=%d cash=%d", g.Players[0].Position, g.Players[0].Cash)
	}
}

func TestRule04MandatoryAuctionIncludesDeclinerAndJailedAndZeroBids(t *testing.T) {
	g := newDeterministicGame(t, 3, GameRulesConfig{})
	// Put p2 in Jail: jailed players MUST still be allowed to bid!
	g.Players[1].InJail = true
	g.Players[1].Position = JailTileIndex
	g.SetDiceRoller(queuedDice([2]int{1, 2})) // p1 lands on tile 3 (Dat Mui Ca Mau, 600K)

	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("RollDice failed: %v", err)
	}
	if g.Phase != PhaseBuyOrAuction {
		t.Fatalf("expected PhaseBuyOrAuction, got %s", g.Phase)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionDeclineProperty}); err != nil {
		t.Fatalf("DeclineProperty failed: %v", err)
	}
	if g.Phase != PhaseAuction || g.Auction == nil {
		t.Fatalf("expected PhaseAuction")
	}
	// p1 (decliner) bids 10K, p2 (in Jail!) bids 50K, p3 passes, p1 passes -> p2 wins at 50K!
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAuctionBid, Amount: 10}); err != nil {
		t.Fatalf("decliner bid failed: %v", err)
	}
	if _, err := g.ApplyAction("p2", ActionPayload{Type: ActionAuctionBid, Amount: 50}); err != nil {
		t.Fatalf("jailed player bid failed: %v", err)
	}
	if _, err := g.ApplyAction("p3", ActionPayload{Type: ActionAuctionPass}); err != nil {
		t.Fatalf("p3 pass failed: %v", err)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAuctionPass}); err != nil {
		t.Fatalf("p1 pass failed: %v", err)
	}
	if g.Properties[3].OwnerID != "p2" || g.Players[1].Cash != StartingCashK-50 {
		t.Fatalf("expected p2 won tile 3 for 50K, owner=%q cash=%d", g.Properties[3].OwnerID, g.Players[1].Cash)
	}

	// Test 0 bids -> stays unowned.
	g.Phase = PhaseBuyOrAuction
	t1 := 1
	g.PendingBuyTileID = &t1
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionDeclineProperty}); err != nil {
		t.Fatalf("decline tile 1: %v", err)
	}
	for _, pid := range []string{"p1", "p2", "p3"} {
		if _, err := g.ApplyAction(pid, ActionPayload{Type: ActionAuctionPass}); err != nil {
			t.Fatalf("%s pass: %v", pid, err)
		}
	}
	if g.Properties[1].OwnerID != "" || g.Phase != PhasePostRoll {
		t.Fatalf("expected tile 1 unowned after 0 bids, owner=%q phase=%s", g.Properties[1].OwnerID, g.Phase)
	}
}

func TestRule05ExactRentMonopolyMortgagedSiblingRRUtilityAndChanceCards(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{})

	// 1. Monopoly x2 even when sibling tile is mortgaged!
	g.Properties[1].OwnerID = "p2"
	g.Properties[3].OwnerID = "p2"
	g.Properties[3].Mortgaged = true
	if got := g.CalculateRent(1, 7, 1); got != 40 { // base 20 * 2 = 40
		t.Fatalf("monopoly with mortgaged sibling rent = %d, want 40", got)
	}
	if got := g.CalculateRent(3, 7, 1); got != 0 { // mortgaged tile itself charges 0
		t.Fatalf("mortgaged tile rent = %d, want 0", got)
	}

	// 2. Railroads count mortgaged railroads too (owns 4, 1 mortgaged -> unmortgaged charges 2000K).
	for _, rr := range []int{5, 15, 25, 35} {
		g.Properties[rr].OwnerID = "p2"
	}
	g.Properties[15].Mortgaged = true
	if got := g.CalculateRent(5, 7, 1); got != 2000 {
		t.Fatalf("4 RRs (1 mortgaged) rent = %d, want 2000", got)
	}
	if got := g.CalculateRent(5, 7, 2); got != 4000 { // Chance CH06/07 2x multiplier
		t.Fatalf("Chance 2x RR rent = %d, want 4000", got)
	}

	// 3. Utilities count mortgaged utilities too (owns 2, 1 mortgaged -> 100 * dice).
	g.Properties[12].OwnerID = "p2"
	g.Properties[28].OwnerID = "p2"
	g.Properties[28].Mortgaged = true
	if got := g.CalculateRent(12, 8, 1); got != 800 {
		t.Fatalf("2 Utilities (1 mortgaged) rent = %d, want 800", got)
	}

	// 4. CH06 Nearest RR from tile 36 -> deferred card_reveal -> acknowledge -> tile 5 passes GO (+2000K) and charges 2x RR rent (4000K)!
	g.Players[0].Position = 36
	g.Players[0].Cash = 10000
	g.Players[1].Cash = 10000
	g.ChanceDeck = []string{"CH06"}
	g.resolveTileLanding(&g.Players[0], 36, 7, 1, false)
	if g.Phase != PhaseCardReveal || g.PendingCard == nil || g.PendingCard.Card.ID != "CH06" || g.Players[0].Position != 36 {
		t.Fatalf("CH06 expected deferred PhaseCardReveal at 36, got phase=%s pos=%d pending=%+v", g.Phase, g.Players[0].Position, g.PendingCard)
	}
	if g.PendingCard.Sentiment != SentimentNegative {
		t.Fatalf("CH06 landing on opponent RR should have negative sentiment, got %q", g.PendingCard.Sentiment)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("acknowledge CH06 failed: %v", err)
	}
	if g.Players[0].Position != 5 {
		t.Fatalf("CH06 from 36 should land on tile 5, got %d", g.Players[0].Position)
	}
	// +2000 GO - 4000 (2x RR rent) = 8000
	if g.Players[0].Cash != 8000 || g.Players[1].Cash != 14000 {
		t.Fatalf("CH06 cash mismatch: p1=%d p2=%d, want 8000/14000", g.Players[0].Cash, g.Players[1].Cash)
	}

	// 5. CH08 Nearest Utility from tile 36 -> deferred card_reveal -> acknowledge -> tile 12 passes GO (+2000K),
	//    requires fresh 2d6 * 100K, and rolling DOUBLES on that utility dice must NOT grant an extra turn!
	g.Players[0].Position = 36
	g.Players[0].Cash = 10000
	g.Players[1].Cash = 10000
	g.HasExtraRoll = false
	g.ConsecutiveDoubles = 0
	g.ChanceDeck = []string{"CH08"}
	g.resolveTileLanding(&g.Players[0], 36, 5, 1, false)
	if g.Phase != PhaseCardReveal || g.PendingCard == nil || g.PendingCard.Card.ID != "CH08" {
		t.Fatalf("CH08 expected PhaseCardReveal first, got phase=%s", g.Phase)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("acknowledge CH08 failed: %v", err)
	}
	if g.Phase != PhaseUtilityCardRoll || g.Players[0].Position != 12 {
		t.Fatalf("CH08 expected PhaseUtilityCardRoll at 12, got phase=%s pos=%d", g.Phase, g.Players[0].Position)
	}
	g.SetDiceRoller(queuedDice([2]int{5, 5})) // Doubles 10! Must pay 1000K and NOT get extra roll!
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollUtilityDice}); err != nil {
		t.Fatalf("RollUtilityDice failed: %v", err)
	}
	if g.HasExtraRoll || g.ConsecutiveDoubles != 0 || g.Phase != PhasePostRoll {
		t.Fatalf("utility card roll doubles must NOT grant extra roll: extra=%v consec=%d phase=%s", g.HasExtraRoll, g.ConsecutiveDoubles, g.Phase)
	}
	// 10000 + 2000 (GO) - 1000 (10*100K) = 11000
	if g.Players[0].Cash != 11000 || g.Players[1].Cash != 11000 {
		t.Fatalf("CH08 cash mismatch: p1=%d p2=%d, want 11000/11000", g.Players[0].Cash, g.Players[1].Cash)
	}
}

func TestRule06StrictBankSupplyEvenBuildAndHousingShortageHotelDowngrade(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{})
	// Give p1 Orange monopoly (16, 18, 19) with HouseCost = 1000K.
	for _, tid := range []int{16, 18, 19} {
		g.Properties[tid].OwnerID = "p1"
	}
	g.Players[0].Cash = 50000

	// Reject building if any sibling is mortgaged.
	g.Properties[19].Mortgaged = true
	if _, err := g.BuildHouse("p1", 16); !errors.Is(err, ErrGroupMortgaged) {
		t.Fatalf("expected ErrGroupMortgaged, got %v", err)
	}
	g.Properties[19].Mortgaged = false

	// Build evenly to 1 house on 16, then attempting 2nd on 16 must fail with ErrUnevenBuilding.
	if _, err := g.BuildHouse("p1", 16); err != nil {
		t.Fatalf("build 16: %v", err)
	}
	if _, err := g.BuildHouse("p1", 16); !errors.Is(err, ErrUnevenBuilding) {
		t.Fatalf("expected ErrUnevenBuilding, got %v", err)
	}

	// Build all 3 tiles evenly up to Hotels (5).
	for round := 0; round < 5; round++ {
		for _, tid := range []int{16, 18, 19} {
			if g.Properties[tid].Houses <= round {
				if _, err := g.BuildHouse("p1", tid); err != nil {
					t.Fatalf("build round %d tile %d: %v", round, tid, err)
				}
			}
		}
	}
	if g.BankHouses != MaxBankHouses || g.BankHotels != MaxBankHotels-3 {
		t.Fatalf("after 3 hotels: bankHouses=%d bankHotels=%d", g.BankHouses, g.BankHotels)
	}

	// Create strict housing shortage: place 30 houses on other tiles so BankHouses == 2!
	otherGroups := [][]int{{6, 8, 9}, {11, 13, 14}, {21, 23, 24}, {26, 27, 29}}
	placed := 0
	for _, grp := range otherGroups {
		for _, tid := range grp {
			g.Properties[tid].OwnerID = "p2"
			add := 3
			if placed+add > 30 {
				add = 30 - placed
			}
			g.Properties[tid].Houses = add
			placed += add
		}
	}
	g.BankHouses = MaxBankHouses - placed // 32 - 30 = 2 houses left in Bank!
	assertInvariants(t, g)

	// Selling hotel on 16 with [5, 5, 5] and BankHouses=2 must liquidate all 3 hotels down to [0, 1, 1]!
	cashBefore := g.Players[0].Cash
	if _, err := g.SellHouse("p1", 16); err != nil {
		t.Fatalf("SellHouse under shortage failed: %v", err)
	}
	// Levels before = 15, after = 2 ([0, 1, 1]), sold = 13 levels * 500K = 6500K!
	if g.Properties[16].Houses != 0 || g.Properties[18].Houses != 1 || g.Properties[19].Houses != 1 {
		t.Fatalf("shortage downgrade expected [0,1,1], got [%d,%d,%d]",
			g.Properties[16].Houses, g.Properties[18].Houses, g.Properties[19].Houses)
	}
	if g.Players[0].Cash != cashBefore+6500 || g.BankHouses != 0 || g.BankHotels != MaxBankHotels {
		t.Fatalf("shortage refund/bank mismatch: cashDelta=%d bankH=%d bankHt=%d",
			g.Players[0].Cash-cashBefore, g.BankHouses, g.BankHotels)
	}
	assertInvariants(t, g)

	// Test [5, 4, 4] with BankHouses == 0 -> selling hotel on 16 converts to [2, 3, 3] using existing 8 houses!
	g.Properties[16].Houses = 5
	g.Properties[18].Houses = 4
	g.Properties[19].Houses = 4
	// Adjust p2 houses so total board houses = 32 (BankHouses = 0) and 1 hotel (BankHotels = 11).
	g.Properties[6].Houses = 0
	g.Properties[8].Houses = 0
	g.Properties[9].Houses = 1 // 30 - 8 = 22 on p2 + 8 on p1 = 30 -> add 2 more on p2 to hit 32!
	g.Properties[6].Houses = 2
	g.BankHouses = 0
	g.BankHotels = MaxBankHotels - 1
	assertInvariants(t, g)

	cashBefore2 := g.Players[0].Cash
	if _, err := g.SellHouse("p1", 16); err != nil {
		t.Fatalf("SellHouse [5,4,4] shortage failed: %v", err)
	}
	// Before: 13 levels (1 hotel + 8 houses). After: 8 houses ([2, 3, 3]), 0 hotels. Levels sold = 5 -> +2500K!
	if g.Properties[16].Houses != 2 || g.Properties[18].Houses != 3 || g.Properties[19].Houses != 3 {
		t.Fatalf("expected [2,3,3], got [%d,%d,%d]",
			g.Properties[16].Houses, g.Properties[18].Houses, g.Properties[19].Houses)
	}
	if g.Players[0].Cash != cashBefore2+2500 {
		t.Fatalf("cashDelta = %d, want 2500", g.Players[0].Cash-cashBefore2)
	}
	assertInvariants(t, g)
}

func TestRule07MortgageTransferFeeAndCascadeBankruptcy(t *testing.T) {
	g := newDeterministicGame(t, 3, GameRulesConfig{})
	// p1 owes 2000K rent to p2; p1 has only 50K cash and a mortgaged Landmark 81 (mortgage=2000K, 10% fee=200K).
	// p2 has only 50K cash and owns tile 1 (already mortgaged) so p2 CANNOT afford the 200K 10% fee!
	g.Properties[39].OwnerID = "p1"
	g.Properties[39].Mortgaged = true
	g.Players[0].Cash = 50
	g.Properties[1].OwnerID = "p2"
	g.Properties[1].Mortgaged = true
	g.Players[1].Cash = 50 // After getting 50K from p1 -> 100K < 200K fee -> CASCADE BANKRUPTCY!

	g.enqueueDebt(PendingDebt{
		DebtorID:   "p1",
		CreditorID: "p2",
		Amount:     2000,
		Reason:     "Tiền thuê",
		NextPhase:  PhasePostRoll,
	})
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionDeclareBankruptcy}); err != nil {
		t.Fatalf("p1 bankruptcy failed: %v", err)
	}
	if !g.Players[0].Bankrupt || g.Phase != PhaseMortgageTransfer || len(g.PendingMortgageTransfers) != 1 {
		t.Fatalf("expected p2 in PhaseMortgageTransfer, phase=%s len=%d", g.Phase, len(g.PendingMortgageTransfers))
	}
	if g.Players[1].Cash != 100 || g.Properties[39].OwnerID != "p2" {
		t.Fatalf("p2 inheritance mismatch: cash=%d owner39=%q", g.Players[1].Cash, g.Properties[39].OwnerID)
	}

	// p2 attempts keep_mortgaged with 100K < 200K -> enters debt_resolution -> declares cascade bankruptcy to Bank!
	if _, err := g.ApplyAction("p2", ActionPayload{Type: ActionResolveMortgageTransfer, Choice: "keep_mortgaged"}); err != nil {
		t.Fatalf("p2 keep_mortgaged failed: %v", err)
	}
	if g.Phase != PhaseDebtResolution || g.PendingDebt == nil || g.PendingDebt.Amount != 200 {
		t.Fatalf("expected p2 debt_resolution for 200K, got phase=%s debt=%+v", g.Phase, g.PendingDebt)
	}
	if _, err := g.ApplyAction("p2", ActionPayload{Type: ActionDeclareBankruptcy}); err != nil {
		t.Fatalf("p2 cascade bankruptcy failed: %v", err)
	}
	// Only p3 remains -> Game Over with p3 winning!
	if !g.Players[1].Bankrupt || g.Phase != PhaseGameOver || g.WinnerID != "p3" {
		t.Fatalf("expected p3 sole winner after cascade bankruptcy, phase=%s winner=%q", g.Phase, g.WinnerID)
	}
	assertInvariants(t, g)
}

func TestRule08JailThreeWaysOutForcedBailAndFullRightsInJail(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{})

	// 1. Pay 500K bail before roll -> doubles STILL grants extra turn!
	g.Players[0].InJail = true
	g.Players[0].Position = JailTileIndex
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionPayBail}); err != nil {
		t.Fatalf("PayBail failed: %v", err)
	}
	g.SetDiceRoller(queuedDice([2]int{3, 3})) // Lands on 16 (Bien My Khe)
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("RollDice after bail failed: %v", err)
	}
	if !g.HasExtraRoll {
		t.Fatal("doubles after paying bail MUST grant extra turn")
	}

	// 2. Use GOOJF returns exact card to its exact origin deck, doubles grants extra turn!
	g.Phase = PhasePreRoll
	g.HasExtraRoll = false
	g.ConsecutiveDoubles = 0
	g.Players[0].InJail = true
	g.Players[0].Position = JailTileIndex
	// Move CC05 from CommunityDeck to p1 hand.
	idx := slices.Index(g.CommunityDeck, "CC05")
	g.CommunityDeck = append(g.CommunityDeck[:idx], g.CommunityDeck[idx+1:]...)
	g.Players[0].GOOJFCards = []GOOJFCard{{CardID: "CC05", Deck: DeckCommunityChest}}

	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionUseGOOJF}); err != nil {
		t.Fatalf("UseGOOJF failed: %v", err)
	}
	if !slices.Contains(g.CommunityDeck, "CC05") || slices.Contains(g.ChanceDeck, "CC05") {
		t.Fatal("CC05 must return to CommunityDeck and NOT ChanceDeck")
	}
	assertInvariants(t, g)

	// 3. Roll doubles in Jail -> leaves Jail, moves, NO extra turn!
	g.Players[0].InJail = true
	g.Players[0].Position = JailTileIndex
	g.SetDiceRoller(queuedDice([2]int{2, 2})) // Lands on 14
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("jail doubles roll failed: %v", err)
	}
	if g.Players[0].InJail || g.Players[0].Position != 14 || g.HasExtraRoll {
		t.Fatalf("jail doubles escape mismatch: inJail=%v pos=%d extra=%v", g.Players[0].InJail, g.Players[0].Position, g.HasExtraRoll)
	}

	// 4. 3rd failed doubles attempt -> mandatory 500K bail via debt resolution -> moves by THAT roll!
	g.Phase = PhasePreRoll
	g.Players[0].InJail = true
	g.Players[0].Position = JailTileIndex
	g.Players[0].JailTurns = 2
	g.Players[0].Cash = 100
	g.Properties[1].OwnerID = "p1" // Can mortgage for 300K
	g.Properties[3].OwnerID = "p1" // Can mortgage for 300K
	g.SetDiceRoller(queuedDice([2]int{2, 5})) // 3rd fail, sum = 7 -> tile 17!
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("3rd jail roll failed: %v", err)
	}
	if g.Phase != PhaseDebtResolution || !g.PendingDebt.FromJailThirdFail {
		t.Fatalf("expected debt_resolution FromJailThirdFail, got phase=%s", g.Phase)
	}
	t1, t3 := 1, 3
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionMortgage, TileID: &t1}); err != nil {
		t.Fatalf("mortgage 1: %v", err)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionMortgage, TileID: &t3}); err != nil {
		t.Fatalf("mortgage 3: %v", err)
	}
	// Make Khi Van tile 17 draw a simple collect card (CC08 +200K).
	g.CommunityDeck = []string{"CC08"}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionPayDebt}); err != nil {
		t.Fatalf("PayDebt forced bail failed: %v", err)
	}
	if g.Phase != PhaseCardReveal || g.Players[0].InJail || g.Players[0].Position != 17 || g.Players[0].Cash != 200 {
		t.Fatalf("expected PhaseCardReveal at 17 before ack: phase=%s inJail=%v pos=%d cash=%d", g.Phase, g.Players[0].InJail, g.Players[0].Position, g.Players[0].Cash)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("acknowledge CC08 after forced bail failed: %v", err)
	}
	if g.Players[0].InJail || g.Players[0].Position != 17 || g.Players[0].Cash != 400 {
		// 100 + 300 + 300 - 500 + 200 = 400
		t.Fatalf("after forced bail move: inJail=%v pos=%d cash=%d", g.Players[0].InJail, g.Players[0].Position, g.Players[0].Cash)
	}
}

func TestRule09CH11GoBack3Tile36To33ChainDraw(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{})
	g.Players[0].Position = 36
	cashBefore := g.Players[0].Cash
	g.ChanceDeck = []string{"CH11"}
	g.CommunityDeck = []string{"CC02"} // +2000K!

	g.resolveTileLanding(&g.Players[0], 36, 6, 1, false)
	if g.Phase != PhaseCardReveal || g.PendingCard == nil || g.PendingCard.Card.ID != "CH11" || g.Players[0].Position != 36 {
		t.Fatalf("expected 1st PhaseCardReveal for CH11 at 36, got phase=%s pos=%d", g.Phase, g.Players[0].Position)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("acknowledge CH11 failed: %v", err)
	}
	if g.Players[0].Position != 33 || g.Phase != PhaseCardReveal || g.PendingCard == nil || g.PendingCard.Card.ID != "CC02" || g.PendingCard.TileIndex != 33 {
		t.Fatalf("expected 2nd PhaseCardReveal for CC02 at 33, got pos=%d phase=%s pending=%+v", g.Players[0].Position, g.Phase, g.PendingCard)
	}
	if g.Players[0].Cash != cashBefore {
		t.Fatalf("CC02 cash must NOT apply before 2nd acknowledge_card: cash=%d want=%d", g.Players[0].Cash, cashBefore)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("acknowledge CC02 failed: %v", err)
	}
	if g.Players[0].Cash != cashBefore+2000 || g.Phase != PhasePostRoll {
		t.Fatalf("expected Khi Van chain draw CC02 +2000K, cash=%d want=%d phase=%s", g.Players[0].Cash, cashBefore+2000, g.Phase)
	}
}

func TestRule10CH13AndCC14RepairsLockedAtCardDraw(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{})
	g.Properties[1].OwnerID = "p1"
	g.Properties[3].OwnerID = "p1"
	g.Properties[1].Houses = 5 // 1 hotel
	g.Properties[3].Houses = 4 // 4 houses
	g.BankHotels--
	g.BankHouses -= 4
	g.Players[0].Cash = 500 // CC14 = 4*400 + 1*1150 = 2750K!

	g.CommunityDeck = []string{"CC14"}
	g.resolveTileLanding(&g.Players[0], 2, 4, 1, false)
	if g.Phase != PhaseCardReveal {
		t.Fatalf("expected PhaseCardReveal for CC14, got %s", g.Phase)
	}
	// Selling houses during PhaseCardReveal must be blocked so player cannot dodge repair debt!
	t1 := 1
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionSellHouse, TileID: &t1}); !errors.Is(err, ErrInvalidPhase) {
		t.Fatalf("expected ErrInvalidPhase for SellHouse during PhaseCardReveal, got %v", err)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("acknowledge CC14 failed: %v", err)
	}
	if g.Phase != PhaseDebtResolution || g.PendingDebt == nil || g.PendingDebt.Amount != 2750 {
		t.Fatalf("expected locked CC14 debt 2750K, got %+v", g.PendingDebt)
	}
	// Selling a house MUST NOT decrease the locked repair debt!
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionSellHouse, TileID: &t1}); err != nil {
		t.Fatalf("SellHouse during repair debt failed: %v", err)
	}
	if g.PendingDebt.Amount != 2750 {
		t.Fatalf("repair debt mutated after selling house: got %d want 2750", g.PendingDebt.Amount)
	}
}

func TestRule11CH15MultiCreditorBankruptcyAndBankBankruptcySequentialAuctions(t *testing.T) {
	// Part A: CH15 Chairman (500K to each of 3 opponents = 1500K) multi-creditor bankruptcy.
	g := newDeterministicGame(t, 4, GameRulesConfig{})
	g.Players[0].Cash = 200
	g.Properties[1].OwnerID = "p1" // mortgage value 300K -> total raised = 500K split among 3 creditors!
	g.Properties[1].Mortgaged = false
	g.ChanceDeck = append([]string{"CH15"}, g.ChanceDeck...)

	g.resolveTileLanding(&g.Players[0], 7, 7, 1, false)
	if g.Phase != PhaseCardReveal {
		t.Fatalf("expected PhaseCardReveal for CH15, got %s", g.Phase)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("acknowledge CH15 failed: %v", err)
	}
	if g.Phase != PhaseDebtResolution || g.PendingDebt.CreditorID != "multi" || g.PendingDebt.Amount != 1500 {
		t.Fatalf("expected multi-creditor debt 1500K, got %+v", g.PendingDebt)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionDeclareBankruptcy}); err != nil {
		t.Fatalf("CH15 multi-creditor bankruptcy failed: %v", err)
	}
	// 500K raised split across p2, p3, p4 -> 167, 167, 166 (total 500K conserved!).
	gained := (g.Players[1].Cash - StartingCashK) + (g.Players[2].Cash - StartingCashK) + (g.Players[3].Cash - StartingCashK)
	if gained != 500 {
		t.Fatalf("multi-creditor total distributed = %d, want 500", gained)
	}
	// Tile 1 must be unmortgaged and IMMEDIATELY in Bank Auction!
	if g.Phase != PhaseAuction || g.Auction == nil || g.Auction.TileID != 1 || g.Properties[1].Mortgaged {
		t.Fatalf("expected Bank Auction for unmortgaged tile 1, phase=%s auction=%+v mort=%v", g.Phase, g.Auction, g.Properties[1].Mortgaged)
	}
	assertInvariants(t, g)

	// Part B: Bank Bankruptcy clears mortgages on multiple properties and auctions EVERY ONE sequentially.
	g2 := newDeterministicGame(t, 3, GameRulesConfig{})
	g2.Players[0].Cash = 100
	g2.Properties[5].OwnerID = "p1"
	g2.Properties[5].Mortgaged = true
	g2.Properties[15].OwnerID = "p1"
	g2.Properties[15].Mortgaged = true
	g2.enqueueDebt(PendingDebt{DebtorID: "p1", CreditorID: "", Amount: 2000, Reason: "Thuế Thu Nhập", NextPhase: PhasePostRoll})

	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionDeclareBankruptcy}); err != nil {
		t.Fatalf("bank bankruptcy failed: %v", err)
	}
	if g2.Phase != PhaseAuction || g2.Auction == nil || g2.Auction.TileID != 5 || len(g2.Auction.QueueTileIDs) != 1 || g2.Auction.QueueTileIDs[0] != 15 {
		t.Fatalf("expected sequential bank auctions [5, 15], got %+v", g2.Auction)
	}
	if g2.Properties[5].Mortgaged || g2.Properties[15].Mortgaged {
		t.Fatal("bank bankruptcy must clear mortgages before auctions")
	}
	// Finish auction 1 (tile 5 -> p2 wins) -> auction 2 (tile 15) MUST start immediately!
	if _, err := g2.ApplyAction("p2", ActionPayload{Type: ActionAuctionBid, Amount: 100}); err != nil {
		t.Fatalf("bid tile 5: %v", err)
	}
	if _, err := g2.ApplyAction("p3", ActionPayload{Type: ActionAuctionPass}); err != nil {
		t.Fatalf("pass tile 5: %v", err)
	}
	if g2.Properties[5].OwnerID != "p2" || g2.Phase != PhaseAuction || g2.Auction == nil || g2.Auction.TileID != 15 {
		t.Fatalf("expected 2nd bank auction for tile 15, phase=%s auction=%+v", g2.Phase, g2.Auction)
	}
}

func TestRule12AtomicTradeValidationAndMortgageTransfer(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{})
	g.Properties[1].OwnerID = "p1"
	g.Properties[3].OwnerID = "p1"
	g.Properties[1].Houses = 1
	g.BankHouses--
	g.Properties[5].OwnerID = "p2"
	g.Properties[5].Mortgaged = true

	// Trading tile 3 must FAIL because sibling tile 1 in Brown group has a house!
	if _, err := g.ApplyAction("p1", ActionPayload{
		Type:           ActionProposeTrade,
		ToPlayerID:     "p2",
		OfferTileIDs:   []int{3},
		RequestTileIDs: []int{5},
	}); !errors.Is(err, ErrGroupHasBuildings) {
		t.Fatalf("expected ErrGroupHasBuildings, got %v", err)
	}

	// Sell the house on tile 1, then trade succeeds and triggers 10% mortgage transfer for p1!
	t1 := 1
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionSellHouse, TileID: &t1}); err != nil {
		t.Fatalf("sell house: %v", err)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{
		Type:           ActionProposeTrade,
		ToPlayerID:     "p2",
		OfferCash:      500,
		OfferTileIDs:   []int{3},
		RequestTileIDs: []int{5},
	}); err != nil {
		t.Fatalf("ProposeTrade failed: %v", err)
	}
	if _, err := g.ApplyAction("p2", ActionPayload{Type: ActionAcceptTrade}); err != nil {
		t.Fatalf("AcceptTrade failed: %v", err)
	}
	if g.Phase != PhaseMortgageTransfer || len(g.PendingMortgageTransfers) != 1 || g.PendingMortgageTransfers[0].OwnerID != "p1" {
		t.Fatalf("expected PhaseMortgageTransfer for p1, phase=%s transfers=%+v", g.Phase, g.PendingMortgageTransfers)
	}
	// p1 chooses unmortgage_now (1100K = 110% of 1000K) -> tile 5 becomes unmortgaged and returns to PhasePreRoll!
	cashBefore := g.Players[0].Cash
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionResolveMortgageTransfer, Choice: "unmortgage_now"}); err != nil {
		t.Fatalf("ResolveMortgageTransfer failed: %v", err)
	}
	if g.Properties[5].Mortgaged || g.Players[0].Cash != cashBefore-1100 || g.Phase != PhasePreRoll {
		t.Fatalf("after unmortgage_now: mort=%v cashDelta=%d phase=%s", g.Properties[5].Mortgaged, cashBefore-g.Players[0].Cash, g.Phase)
	}
	assertInvariants(t, g)
}

func TestRule13AntiFakeBankruptcyGuard(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{})
	g.Players[0].Cash = 100
	g.Properties[39].OwnerID = "p1" // Mortgage value 2000K -> MaxLiquidatableCash = 2100K >= 1500K!
	g.enqueueDebt(PendingDebt{DebtorID: "p1", CreditorID: "p2", Amount: 1500, Reason: "Rent", NextPhase: PhasePostRoll})

	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionDeclareBankruptcy}); !errors.Is(err, ErrCannotVoluntarilyBankrupt) {
		t.Fatalf("expected ErrCannotVoluntarilyBankrupt when liquidatable >= debt, got %v", err)
	}
}

func TestRule14HouseRulesFreeParkingPotAndTurnLimit(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{FreeParkingPot: true, TurnLimit: 60})
	if g.RuleMode != RuleHouse {
		t.Fatalf("expected RuleHouse, got %s", g.RuleMode)
	}
	// Tax goes into FreeParkingPot, landing on tile 20 collects it.
	g.resolveTileLanding(&g.Players[0], 4, 4, 1, false)
	if g.FreeParkingPot != 2000 {
		t.Fatalf("expected FreeParkingPot=2000, got %d", g.FreeParkingPot)
	}
	cashBefore := g.Players[0].Cash
	g.resolveTileLanding(&g.Players[0], 20, 6, 1, false)
	if g.FreeParkingPot != 0 || g.Players[0].Cash != cashBefore+2000 {
		t.Fatalf("expected collecting 2000K FreeParkingPot, pot=%d cash=%d", g.FreeParkingPot, g.Players[0].Cash)
	}

	// Turn limit ends game cleanly at turn 60.
	g.TurnNumber = 60
	g.Phase = PhasePostRoll
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionEndTurn}); err != nil {
		t.Fatalf("EndTurn at turn limit failed: %v", err)
	}
	if g.Phase != PhaseGameOver || g.EndReason != "turn_limit" || len(g.FinalStandings) != 2 {
		t.Fatalf("expected game_over by turn_limit, phase=%s reason=%s", g.Phase, g.EndReason)
	}
}

func TestRule15HardAIHouseShortageLockAndScoringELO(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{})
	g.Players[0].PlayerType = PlayerTypeBot
	g.Players[0].BotDifficulty = BotHard
	g.Players[0].Cash = 20000
	for _, tid := range []int{16, 18, 19} {
		g.Properties[tid].OwnerID = "p1"
		g.Properties[tid].Houses = 4
	}
	// Give opponent an unbuilt monopoly and leave only 6 Bank houses -> Hard bot must lock 4 houses!
	for _, tid := range []int{1, 3} {
		g.Properties[tid].OwnerID = "p2"
	}
	g.BankHouses = 6
	if _, ok := g.botPickBuild(&g.Players[0]); ok {
		t.Fatal("Hard bot should hold 4-house shortage lock instead of upgrading to hotel when BankHouses<=8")
	}

	// Verify scoring & ELO delta.
	g.Players[0].PlayerType = PlayerTypeUser
	g.Players[1].PlayerType = PlayerTypeBot
	g.Players[1].BotDifficulty = BotHard
	g.Players[1].Bankrupt = true
	g.Players[0].BankruptciesInflicted = 1
	g.finishGame("last_standing")
	if len(g.FinalStandings) != 2 || g.FinalStandings[0].Score <= 0 || g.FinalStandings[0].EloDelta <= 0 {
		t.Fatalf("unexpected FinalStandings: %+v", g.FinalStandings)
	}
}

func TestEdgeCaseCC09MultiDebtorAndJailedFullRights(t *testing.T) {
	// 1. CC09 Birthday (+100K from each opponent) queues debts for broke opponents cleanly.
	g := newDeterministicGame(t, 3, GameRulesConfig{})
	g.Players[0].Cash = 1000
	g.Players[1].Cash = 500 // Pays 100K immediately
	g.Players[2].Cash = 40  // Short on cash -> queued into PendingDebt!
	g.Properties[1].OwnerID = "p3"
	g.CommunityDeck = append([]string{"CC09"}, g.CommunityDeck...)

	g.resolveTileLanding(&g.Players[0], 2, 2, 1, false)
	if g.Phase != PhaseCardReveal {
		t.Fatalf("expected PhaseCardReveal for CC09, got %s", g.Phase)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("acknowledge CC09 failed: %v", err)
	}
	if g.Players[0].Cash != 1100 || g.Players[1].Cash != 400 {
		t.Fatalf("CC09 immediate collection failed: p1=%d p2=%d", g.Players[0].Cash, g.Players[1].Cash)
	}
	if g.Phase != PhaseDebtResolution || g.PendingDebt == nil || g.PendingDebt.DebtorID != "p3" || g.PendingDebt.CreditorID != "p1" {
		t.Fatalf("expected p3 PendingDebt for CC09, phase=%s debt=%+v", g.Phase, g.PendingDebt)
	}
	t1 := 1
	if _, err := g.ApplyAction("p3", ActionPayload{Type: ActionMortgage, TileID: &t1}); err != nil {
		t.Fatalf("p3 mortgage for CC09: %v", err)
	}
	if _, err := g.ApplyAction("p3", ActionPayload{Type: ActionPayDebt}); err != nil {
		t.Fatalf("p3 pay CC09 debt: %v", err)
	}
	if g.Players[0].Cash != 1200 || g.Phase != PhasePostRoll {
		t.Fatalf("after CC09 debt paid: p1Cash=%d phase=%s", g.Players[0].Cash, g.Phase)
	}

	// 2. Player in Jail retains full rights: collect rent, build/sell, mortgage/unmortgage, trade!
	g2 := newDeterministicGame(t, 2, GameRulesConfig{})
	g2.Players[0].InJail = true
	g2.Players[0].Position = JailTileIndex
	g2.Properties[1].OwnerID = "p1"
	g2.Properties[3].OwnerID = "p1"
	g2.Properties[5].OwnerID = "p2"

	// Build house while in Jail!
	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionBuildHouse, TileID: &t1}); err != nil {
		t.Fatalf("jailed player build house failed: %v", err)
	}
	// Sell house while in Jail!
	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionSellHouse, TileID: &t1}); err != nil {
		t.Fatalf("jailed player sell house failed: %v", err)
	}
	// Mortgage & unmortgage while in Jail!
	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionMortgage, TileID: &t1}); err != nil {
		t.Fatalf("jailed player mortgage failed: %v", err)
	}
	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionUnmortgage, TileID: &t1}); err != nil {
		t.Fatalf("jailed player unmortgage failed: %v", err)
	}
	// Trade while in Jail!
	if _, err := g2.ApplyAction("p1", ActionPayload{
		Type: ActionProposeTrade, ToPlayerID: "p2", OfferCash: 200, RequestTileIDs: []int{5},
	}); err != nil {
		t.Fatalf("jailed player propose trade failed: %v", err)
	}
	if _, err := g2.ApplyAction("p2", ActionPayload{Type: ActionAcceptTrade}); err != nil {
		t.Fatalf("accept trade with jailed player failed: %v", err)
	}
	// Collect rent while in Jail when p2 lands on p1's tile 5!
	p1CashBefore := g2.Players[0].Cash
	g2.resolveTileLanding(&g2.Players[1], 5, 5, 1, false)
	if g2.Players[0].Cash != p1CashBefore+250 {
		t.Fatalf("jailed player must still collect rent: cashDelta=%d want 250", g2.Players[0].Cash-p1CashBefore)
	}
	assertInvariants(t, g2)
}

func TestRegressionAcceptTradeBlockedInAuctionAndMortgagedTradeDuringDebtNoDeadlock(t *testing.T) {
	// 1. Pre-roll proposed trade MUST NOT be accepted once an Auction begins.
	g := newDeterministicGame(t, 2, GameRulesConfig{})
	g.Properties[5].OwnerID = "p1"
	if _, err := g.ApplyAction("p1", ActionPayload{
		Type: ActionProposeTrade, ToPlayerID: "p2", OfferTileIDs: []int{5}, RequestCash: 1000,
	}); err != nil {
		t.Fatalf("propose pre-roll trade: %v", err)
	}
	g.SetDiceRoller(queuedDice([2]int{1, 2})) // tile 3 -> buy_or_auction
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("roll: %v", err)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionDeclineProperty}); err != nil {
		t.Fatalf("decline: %v", err)
	}
	if g.Phase != PhaseAuction {
		t.Fatalf("expected PhaseAuction, got %s", g.Phase)
	}
	if _, err := g.ApplyAction("p2", ActionPayload{Type: ActionAcceptTrade}); !errors.Is(err, ErrInvalidPhase) {
		t.Fatalf("expected ErrInvalidPhase for AcceptTrade during PhaseAuction, got %v", err)
	}

	// 2. Accepting a mortgaged-property trade DURING PhaseDebtResolution transitions cleanly:
	//    PhaseDebtResolution -> PhaseMortgageTransfer -> PhaseDebtResolution -> PayDebt -> PhasePostRoll (ZERO deadlock!).
	g2 := newDeterministicGame(t, 2, GameRulesConfig{})
	g2.Players[0].Cash = 100
	g2.Properties[5].OwnerID = "p1"
	g2.Properties[5].Mortgaged = true
	g2.Players[1].Cash = 5000
	g2.enqueueDebt(PendingDebt{
		DebtorID:   "p1",
		CreditorID: "",
		Amount:     1000,
		Reason:     "Thuế Đặc Biệt",
		NextPhase:  PhasePostRoll,
	})
	if _, err := g2.ApplyAction("p1", ActionPayload{
		Type: ActionProposeTrade, ToPlayerID: "p2", OfferTileIDs: []int{5}, RequestCash: 1200,
	}); err != nil {
		t.Fatalf("propose rescue trade during debt: %v", err)
	}
	if _, err := g2.ApplyAction("p2", ActionPayload{Type: ActionAcceptTrade}); err != nil {
		t.Fatalf("accept rescue trade during debt: %v", err)
	}
	if g2.Phase != PhaseMortgageTransfer || len(g2.PendingMortgageTransfers) != 1 || g2.PendingMortgageTransfers[0].OwnerID != "p2" {
		t.Fatalf("expected PhaseMortgageTransfer for p2, phase=%s transfers=%+v", g2.Phase, g2.PendingMortgageTransfers)
	}
	if _, err := g2.ApplyAction("p2", ActionPayload{Type: ActionResolveMortgageTransfer, Choice: "keep_mortgaged"}); err != nil {
		t.Fatalf("p2 resolve mortgage transfer: %v", err)
	}
	if g2.Phase != PhaseDebtResolution || g2.PendingDebt == nil {
		t.Fatalf("expected return to PhaseDebtResolution after transfer, got phase=%s debt=%+v", g2.Phase, g2.PendingDebt)
	}
	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionPayDebt}); err != nil {
		t.Fatalf("p1 pay debt after rescue trade: %v", err)
	}
	if g2.Phase != PhasePostRoll || g2.PendingDebt != nil || g2.Players[0].Cash != 300 {
		t.Fatalf("expected PhasePostRoll (cash=300) after paying debt, got phase=%s debt=%+v cash=%d", g2.Phase, g2.PendingDebt, g2.Players[0].Cash)
	}
	assertInvariants(t, g2)
}

// TestStress500FullAIGames simulates 500 full AI Monopoly matches across 2-4 players,
// all 3 difficulties, and both official and house rules, verifying ZERO panics, ZERO deadlocks,
// strict 32-house / 12-hotel supply conservation, property conservation, and non-negative cash.
func TestStress500FullAIGames(t *testing.T) {
	difficulties := []BotDifficulty{BotEasy, BotMedium, BotHard}
	for gameIdx := 0; gameIdx < 500; gameIdx++ {
		playerCount := 2 + (gameIdx % 3) // 2, 3, or 4 players
		diff := difficulties[gameIdx%len(difficulties)]
		rules := GameRulesConfig{}
		switch gameIdx % 7 {
		case 0:
			// Official rules with generous safety cap only if natural marathon exceeds 400 turns
			rules = GameRulesConfig{TurnLimit: 0}
		case 1:
			rules = GameRulesConfig{FreeParkingPot: true, TurnLimit: 100}
		case 2:
			rules = GameRulesConfig{DoubleGoSalary: true, TurnLimit: 60}
		case 3:
			// Classic Vietnamese Sato/Phuong Nga preset
			rules = GameRulesConfig{
				FreeParkingPot:  true,
				DoubleGoSalary:  true,
				IncomeTaxChoice: true,
				NoRentInJail:    true,
				TurnLimit:       100,
			}
		case 4:
			// Vietnamese ZingPlay Quick Win preset (35 turns)
			rules = GameRulesConfig{
				DoubleGoSalary:  true,
				VietnamQuickWin: true,
				TurnLimit:       35,
			}
		case 5:
			// Traditional VN family rule: skip auction on decline
			rules = GameRulesConfig{
				SkipAuctionOnDecline: true,
				NoRentInJail:         true,
				TurnLimit:            60,
			}
		case 6:
			// All Vietnamese rules enabled together
			rules = GameRulesConfig{
				FreeParkingPot:       true,
				DoubleGoSalary:       true,
				IncomeTaxChoice:      true,
				NoRentInJail:         true,
				SkipAuctionOnDecline: true,
				VietnamQuickWin:      true,
				TurnLimit:            100,
			}
		}

		cfgs := make([]PlayerConfig, playerCount)
		for i := 0; i < playerCount; i++ {
			cfgs[i] = PlayerConfig{
				ID:            "bot-" + string(rune('1'+i)),
				PlayerType:    PlayerTypeBot,
				DisplayName:   "Bot " + string(rune('A'+i)),
				TokenID:       DefaultTokenForSeat(i),
				BotDifficulty: difficulties[(gameIdx+i)%len(difficulties)],
			}
		}

		seed := uint64(100001 + gameIdx*7919)
		g, err := NewGame("stress", ModeSoloAI, rules, diff, cfgs, seed, nil)
		if err != nil {
			t.Fatalf("game %d NewGame failed: %v", gameIdx, err)
		}

		const maxSteps = 4000
		steps := 0
		for g.Phase != PhaseGameOver && steps < maxSteps {
			_, acted, stepErr := g.StepAI()
			if stepErr != nil {
				t.Fatalf("game %d step %d (phase=%s turn=%d) StepAI error: %v", gameIdx, steps, g.Phase, g.TurnNumber, stepErr)
			}
			if !acted {
				t.Fatalf("game %d step %d deadlocked: StepAI returned acted=false in phase=%s", gameIdx, steps, g.Phase)
			}
			steps++
			if steps%25 == 0 {
				assertInvariants(t, g)
			}
			// Guard against ultra-long official-rule stalemates (e.g. two easy bots never building):
			if rules.TurnLimit == 0 && g.TurnNumber >= 400 {
				g.finishGame("stress_turn_cap")
				break
			}
		}
		if g.Phase != PhaseGameOver {
			t.Fatalf("game %d did not finish within %d steps (phase=%s turn=%d)", gameIdx, maxSteps, g.Phase, g.TurnNumber)
		}
		assertInvariants(t, g)
		if len(g.FinalStandings) != playerCount || g.WinnerID == "" {
			t.Fatalf("game %d invalid FinalStandings: len=%d winner=%q", gameIdx, len(g.FinalStandings), g.WinnerID)
		}
	}
}
