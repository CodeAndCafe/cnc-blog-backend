package monopoly

import (
	"errors"
	"slices"
	"testing"
)

func removeCardFromDeck(deck *[]string, cardID string) {
	if idx := slices.Index(*deck, cardID); idx >= 0 {
		*deck = append((*deck)[:idx], (*deck)[idx+1:]...)
	}
}

func placeCardOnTop(deck *[]string, cardID string) {
	removeCardFromDeck(deck, cardID)
	*deck = append([]string{cardID}, *deck...)
}

func TestAll32CardsHaveValidSentimentAndDynamicTravelSentiment(t *testing.T) {
	allCards := append(slices.Clone(ChanceCardsVN), CommunityChestCardsVN...)
	if len(allCards) != 32 {
		t.Fatalf("expected 32 total cards, got %d", len(allCards))
	}
	for _, c := range allCards {
		switch c.Sentiment {
		case SentimentPositive, SentimentNegative, SentimentNeutral:
		default:
			t.Fatalf("card %s has invalid sentiment %q", c.ID, c.Sentiment)
		}
	}

	g := newDeterministicGame(t, 2, GameRulesConfig{})
	p1 := &g.Players[0]
	p1.Position = 7 // Co Hoi tile 7

	// 1. Travel to GO (CH01) -> always positive.
	ch01, _ := GetCardSpec("CH01")
	if got := g.EvaluateCardSentiment("p1", ch01); got != SentimentPositive {
		t.Fatalf("CH01 sentiment = %q, want positive", got)
	}

	// 2. Travel to Landmark 81 (CH04): unowned -> positive, self-owned -> positive,
	//    opponent unmortgaged -> negative, opponent mortgaged -> positive!
	ch04, _ := GetCardSpec("CH04")
	if got := g.EvaluateCardSentiment("p1", ch04); got != SentimentPositive {
		t.Fatalf("CH04 unowned sentiment = %q, want positive", got)
	}
	g.Properties[39].OwnerID = "p1"
	if got := g.EvaluateCardSentiment("p1", ch04); got != SentimentPositive {
		t.Fatalf("CH04 self-owned sentiment = %q, want positive", got)
	}
	g.Properties[39].OwnerID = "p2"
	if got := g.EvaluateCardSentiment("p1", ch04); got != SentimentNegative {
		t.Fatalf("CH04 opponent unmortgaged sentiment = %q, want negative", got)
	}
	g.Properties[39].Mortgaged = true
	if got := g.EvaluateCardSentiment("p1", ch04); got != SentimentPositive {
		t.Fatalf("CH04 opponent mortgaged sentiment = %q, want positive", got)
	}

	// 3. NoRentInJail: opponent jailed on unmortgaged tile -> positive!
	g.Properties[39].Mortgaged = false
	g.Rules.NoRentInJail = true
	g.Players[1].InJail = true
	if got := g.EvaluateCardSentiment("p1", ch04); got != SentimentPositive {
		t.Fatalf("CH04 opponent in jail with NoRentInJail sentiment = %q, want positive", got)
	}
	g.Players[1].InJail = false
	g.Rules.NoRentInJail = false

	// 4. CH11 (GoBack 3): from tile 7 -> tile 4 (Income Tax) => negative; from tile 36 -> tile 33 (Khi Van) => neutral.
	ch11, _ := GetCardSpec("CH11")
	p1.Position = 7
	if got := g.EvaluateCardSentiment("p1", ch11); got != SentimentNegative {
		t.Fatalf("CH11 from 7 (to Tax 4) sentiment = %q, want negative", got)
	}
	p1.Position = 36
	if got := g.EvaluateCardSentiment("p1", ch11); got != SentimentNeutral {
		t.Fatalf("CH11 from 36 (to Khi Van 33) sentiment = %q, want neutral", got)
	}
}

func TestDeferredCardRevealBlocksMutationsAndSupportsUtilityAckAlias(t *testing.T) {
	g := newDeterministicGame(t, 2, GameRulesConfig{})
	g.Properties[1].OwnerID = "p1"
	g.Properties[3].OwnerID = "p1"
	g.Properties[12].OwnerID = "p2"
	g.Players[0].Position = 7
	placeCardOnTop(&g.ChanceDeck, "CH08") // Advance nearest utility -> tile 12 (owned by p2)

	g.resolveTileLanding(&g.Players[0], 7, 5, 1, false)
	if g.Phase != PhaseCardReveal || g.PendingCard == nil {
		t.Fatalf("expected PhaseCardReveal, got phase=%s pending=%+v", g.Phase, g.PendingCard)
	}
	if g.PendingCard.TileIndex != 7 || g.PendingCard.Sentiment != SentimentNegative {
		t.Fatalf("unexpected PendingCard metadata: %+v", g.PendingCard)
	}
	// Check card_drawn event has tileId, cardId, cardDeck, sentiment.
	lastEv := g.Events[len(g.Events)-1]
	if lastEv.Type != "card_drawn" || lastEv.TileID == nil || *lastEv.TileID != 7 || lastEv.CardID != "CH08" || lastEv.Sentiment != SentimentNegative {
		t.Fatalf("unexpected card_drawn event: %+v", lastEv)
	}

	// Wrong player cannot acknowledge.
	if _, err := g.ApplyAction("p2", ActionPayload{Type: ActionAcknowledgeCard}); !errors.Is(err, ErrNotYourTurn) {
		t.Fatalf("expected ErrNotYourTurn for p2 acknowledge, got %v", err)
	}
	// Building, mortgaging, and trading must be blocked during PhaseCardReveal.
	t1 := 1
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionBuildHouse, TileID: &t1}); !errors.Is(err, ErrInvalidPhase) {
		t.Fatalf("expected ErrInvalidPhase for BuildHouse during PhaseCardReveal, got %v", err)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionMortgage, TileID: &t1}); !errors.Is(err, ErrInvalidPhase) {
		t.Fatalf("expected ErrInvalidPhase for Mortgage during PhaseCardReveal, got %v", err)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionProposeTrade, ToPlayerID: "p2", OfferCash: 100}); !errors.Is(err, ErrInvalidPhase) {
		t.Fatalf("expected ErrInvalidPhase for ProposeTrade during PhaseCardReveal, got %v", err)
	}

	// Acknowledge CH08 -> moves to tile 12 and enters PhaseUtilityCardRoll!
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("acknowledge CH08 failed: %v", err)
	}
	if g.Phase != PhaseUtilityCardRoll || g.PendingCard != nil || g.Players[0].Position != 12 {
		t.Fatalf("expected PhaseUtilityCardRoll at 12, got phase=%s pos=%d pending=%+v", g.Phase, g.Players[0].Position, g.PendingCard)
	}

	// Calling ActionAcknowledgeCard in PhaseUtilityCardRoll must also roll utility dice cleanly so clients never stall!
	cashBefore := g.Players[0].Cash
	g.SetDiceRoller(queuedDice([2]int{3, 4})) // sum 7 -> 700K rent
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("acknowledge during PhaseUtilityCardRoll failed: %v", err)
	}
	if g.Phase != PhasePostRoll || g.Players[0].Cash != cashBefore-700 {
		t.Fatalf("expected utility rent 700K and PhasePostRoll, phase=%s cashDelta=%d", g.Phase, cashBefore-g.Players[0].Cash)
	}
	assertInvariants(t, g)
}

func TestExplicitJailEntryGOOJFConfirmationAllThreeTriggersAndBlocks(t *testing.T) {
	// Trigger 1: Tile 30 (go_to_jail_tile) -> Confirm Use GOOJF!
	g := newDeterministicGame(t, 2, GameRulesConfig{})
	removeCardFromDeck(&g.ChanceDeck, "CH10")
	removeCardFromDeck(&g.CommunityDeck, "CC05")
	g.Players[0].GOOJFCards = []GOOJFCard{
		{CardID: "CH10", Deck: DeckChance},
		{CardID: "CC05", Deck: DeckCommunityChest},
	}
	g.Properties[1].OwnerID = "p1"
	g.Properties[3].OwnerID = "p1"
	g.Players[0].Position = 26
	g.SetDiceRoller(queuedDice([2]int{2, 2})) // Doubles to tile 30!

	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("roll to tile 30 failed: %v", err)
	}
	if g.Phase != PhaseJailEntryGOOJF || g.PendingJailEntry == nil {
		t.Fatalf("expected PhaseJailEntryGOOJF, got phase=%s pending=%+v", g.Phase, g.PendingJailEntry)
	}
	if g.PendingJailEntry.Source != "go_to_jail_tile" || g.PendingJailEntry.GoojfCount != 2 {
		t.Fatalf("unexpected PendingJailEntry: %+v", g.PendingJailEntry)
	}
	if g.HasExtraRoll || g.ConsecutiveDoubles != 0 {
		t.Fatalf("doubles state must clear immediately on jail trigger: extra=%v consec=%d", g.HasExtraRoll, g.ConsecutiveDoubles)
	}
	if len(g.Players[0].GOOJFCards) != 2 {
		t.Fatalf("GOOJF must NEVER be auto-consumed before explicit confirmation")
	}

	// Trades and asset management must be blocked mid-prompt so player cannot trade away GOOJF.
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionProposeTrade, ToPlayerID: "p2", OfferGOOJF: 1, RequestCash: 500}); !errors.Is(err, ErrInvalidPhase) {
		t.Fatalf("expected ErrInvalidPhase for ProposeTrade during PhaseJailEntryGOOJF, got %v", err)
	}
	t1 := 1
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionBuildHouse, TileID: &t1}); !errors.Is(err, ErrInvalidPhase) {
		t.Fatalf("expected ErrInvalidPhase for BuildHouse during PhaseJailEntryGOOJF, got %v", err)
	}

	// Confirm using GOOJF -> consumes ONLY CH10 back to ChanceDeck, keeps CC05, moves to 10 Just Visiting (InJail=false)!
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionConfirmJailUseGOOJF}); err != nil {
		t.Fatalf("ConfirmJailUseGOOJF failed: %v", err)
	}
	if g.Phase != PhasePostRoll || g.PendingJailEntry != nil || g.Players[0].InJail || g.Players[0].Position != JailTileIndex {
		t.Fatalf("after ConfirmJailUseGOOJF: phase=%s inJail=%v pos=%d pending=%+v", g.Phase, g.Players[0].InJail, g.Players[0].Position, g.PendingJailEntry)
	}
	if len(g.Players[0].GOOJFCards) != 1 || g.Players[0].GOOJFCards[0].CardID != "CC05" || !slices.Contains(g.ChanceDeck, "CH10") {
		t.Fatalf("expected CH10 returned to ChanceDeck and CC05 kept: hand=%+v", g.Players[0].GOOJFCards)
	}
	assertInvariants(t, g)

	// Trigger 2: Card CH12 (card) -> Decline GOOJF (keep CC05 and enter Jail!).
	g.Phase = PhasePreRoll
	g.Players[0].Position = 7
	g.ChanceDeck = append([]string{"CH12"}, g.ChanceDeck...)
	g.resolveTileLanding(&g.Players[0], 7, 5, 1, false)
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("acknowledge CH12 failed: %v", err)
	}
	if g.Phase != PhaseJailEntryGOOJF || g.PendingJailEntry == nil || g.PendingJailEntry.Source != "card" || g.PendingJailEntry.CardID != "CH12" {
		t.Fatalf("expected PhaseJailEntryGOOJF from card CH12, got phase=%s pending=%+v", g.Phase, g.PendingJailEntry)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionConfirmJailEnter}); err != nil {
		t.Fatalf("ConfirmJailEnter failed: %v", err)
	}
	if g.Phase != PhasePostRoll || !g.Players[0].InJail || g.Players[0].Position != JailTileIndex || len(g.Players[0].GOOJFCards) != 1 {
		t.Fatalf("after ConfirmJailEnter: phase=%s inJail=%v pos=%d cards=%d", g.Phase, g.Players[0].InJail, g.Players[0].Position, len(g.Players[0].GOOJFCards))
	}
	assertInvariants(t, g)

	// Trigger 3: 3rd consecutive doubles (three_doubles) -> NO GO salary, pauses in PhaseJailEntryGOOJF,
	// and accepts ActionUseGOOJF alias cleanly!
	g.Phase = PhasePreRoll
	g.Players[0].InJail = false
	g.Players[0].Position = 38
	g.ConsecutiveDoubles = 2
	cashBefore := g.Players[0].Cash
	g.SetDiceRoller(queuedDice([2]int{3, 3}))
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("3rd doubles roll failed: %v", err)
	}
	if g.Phase != PhaseJailEntryGOOJF || g.PendingJailEntry == nil || g.PendingJailEntry.Source != "three_doubles" {
		t.Fatalf("expected PhaseJailEntryGOOJF from three_doubles, got phase=%s pending=%+v", g.Phase, g.PendingJailEntry)
	}
	if g.Players[0].Cash != cashBefore {
		t.Fatalf("3rd doubles must NOT grant GO salary: cash=%d want=%d", g.Players[0].Cash, cashBefore)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionUseGOOJF}); err != nil {
		t.Fatalf("ActionUseGOOJF alias during PhaseJailEntryGOOJF failed: %v", err)
	}
	if g.Phase != PhasePostRoll || g.Players[0].InJail || g.Players[0].Position != JailTileIndex || !slices.Contains(g.CommunityDeck, "CC05") {
		t.Fatalf("after three_doubles GOOJF use: phase=%s inJail=%v pos=%d", g.Phase, g.Players[0].InJail, g.Players[0].Position)
	}
	assertInvariants(t, g)
}

func TestBotJailEntryGOOJFStrategicDecision(t *testing.T) {
	// Early game (many unowned tiles, no opponent built monopoly) -> bot USES GOOJF!
	g := newDeterministicGame(t, 2, GameRulesConfig{})
	g.Players[0].PlayerType = PlayerTypeBot
	g.Players[0].BotDifficulty = BotHard
	removeCardFromDeck(&g.ChanceDeck, "CH10")
	g.Players[0].GOOJFCards = []GOOJFCard{{CardID: "CH10", Deck: DeckChance}}
	g.sendToJail(&g.Players[0], "go_to_jail_tile", "Vào tù", "")

	actor, act, ok := g.DecideBotAction()
	if !ok || actor != "p1" || act.Type != ActionConfirmJailUseGOOJF {
		t.Fatalf("early-game bot should use GOOJF, got ok=%v actor=%q act=%+v", ok, actor, act)
	}

	// Late game (unowned < 6 AND opponent has built monopoly) -> bot KEEPS GOOJF & enters Jail to stay safe!
	for tid, prop := range g.Properties {
		if tid%2 == 0 {
			prop.OwnerID = "p2"
		} else {
			prop.OwnerID = "p1"
		}
	}
	for _, tid := range []int{16, 18, 19} {
		g.Properties[tid].OwnerID = "p2"
		g.Properties[tid].Houses = 3
		g.BankHouses -= 3
	}
	actor2, act2, ok2 := g.DecideBotAction()
	if !ok2 || actor2 != "p1" || act2.Type != ActionConfirmJailEnter {
		t.Fatalf("late-game bot facing built monopolies should keep GOOJF & enter Jail, got ok=%v actor=%q act=%+v", ok2, actor2, act2)
	}
}

func TestVietnameseRuleIncomeTaxChoiceAndBotDecision(t *testing.T) {
	rules := GameRulesConfig{IncomeTaxChoice: true, FreeParkingPot: true}
	if rules.RuleMode() != RuleHouse {
		t.Fatalf("expected RuleHouse when IncomeTaxChoice is on")
	}
	g := newDeterministicGame(t, 2, rules)
	g.Players[0].Cash = 12000 // Net worth = 12000 -> 10% = 1200K < 2000K fixed!
	g.SetDiceRoller(queuedDice([2]int{1, 3})) // Tile 4 (Thue Thu Nhap)

	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("roll to tile 4 failed: %v", err)
	}
	if g.Phase != PhaseTaxChoice || g.PendingTaxChoice == nil {
		t.Fatalf("expected PhaseTaxChoice, got phase=%s pending=%+v", g.Phase, g.PendingTaxChoice)
	}
	if g.PendingTaxChoice.TileIndex != 4 || g.PendingTaxChoice.FixedAmount != 2000 || g.PendingTaxChoice.PercentAmount != 1200 {
		t.Fatalf("unexpected PendingTaxChoice: %+v", g.PendingTaxChoice)
	}

	// Trades blocked during PhaseTaxChoice.
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionProposeTrade, ToPlayerID: "p2", OfferCash: 100}); !errors.Is(err, ErrInvalidPhase) {
		t.Fatalf("expected ErrInvalidPhase for ProposeTrade during PhaseTaxChoice, got %v", err)
	}

	// Bot picks min(fixed, percent) -> "percent" (1200K < 2000K)!
	g.Players[0].PlayerType = PlayerTypeBot
	_, botAct, ok := g.DecideBotAction()
	if !ok || botAct.Type != ActionChooseIncomeTax || botAct.TaxChoice != "percent" {
		t.Fatalf("expected bot to pick percent (1200 < 2000), got %+v", botAct)
	}
	g.Players[0].PlayerType = PlayerTypeUser

	// Choose "percent" -> pays 1200K into FreeParkingPot and advances to PhasePostRoll!
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionChooseIncomeTax, TaxChoice: "percent"}); err != nil {
		t.Fatalf("ChooseIncomeTax percent failed: %v", err)
	}
	if g.Phase != PhasePostRoll || g.PendingTaxChoice != nil || g.Players[0].Cash != 10800 || g.FreeParkingPot != 1200 {
		t.Fatalf("after percent tax: phase=%s cash=%d pot=%d", g.Phase, g.Players[0].Cash, g.FreeParkingPot)
	}

	// Rich player (net worth 30000 -> 10% = 3000K > 2000K) -> bot picks "fixed"!
	g.Phase = PhasePreRoll
	g.Players[0].Cash = 30000
	g.Players[0].Position = 0
	g.resolveTileLanding(&g.Players[0], 4, 4, 1, false)
	g.Players[0].PlayerType = PlayerTypeBot
	_, botAct2, ok2 := g.DecideBotAction()
	if !ok2 || botAct2.Type != ActionChooseIncomeTax || botAct2.TaxChoice != "fixed" {
		t.Fatalf("expected rich bot to pick fixed (2000 < 3000), got %+v", botAct2)
	}
	if _, err := g.ApplyAction("p1", botAct2); err != nil {
		t.Fatalf("ChooseIncomeTax fixed failed: %v", err)
	}
	if g.Players[0].Cash != 28000 || g.FreeParkingPot != 3200 {
		t.Fatalf("after fixed tax: cash=%d pot=%d", g.Players[0].Cash, g.FreeParkingPot)
	}
}

func TestVietnameseRuleNoRentInJailAndSkipAuctionOnDecline(t *testing.T) {
	// 1. NoRentInJail: jailed owner collects 0K rent and emits no_rent_owner_in_jail.
	g := newDeterministicGame(t, 2, GameRulesConfig{NoRentInJail: true})
	g.Properties[39].OwnerID = "p2"
	g.Players[1].InJail = true
	g.Players[1].Position = JailTileIndex
	p1Cash := g.Players[0].Cash
	p2Cash := g.Players[1].Cash

	if got := g.CalculateRent(39, 7, 1); got != 0 {
		t.Fatalf("CalculateRent with NoRentInJail and owner in jail = %d, want 0", got)
	}
	g.resolveTileLanding(&g.Players[0], 39, 7, 1, false)
	if g.Players[0].Cash != p1Cash || g.Players[1].Cash != p2Cash || g.Phase != PhasePostRoll {
		t.Fatalf("expected 0K rent paid when owner in jail: p1=%d p2=%d phase=%s", g.Players[0].Cash, g.Players[1].Cash, g.Phase)
	}
	if g.Events[len(g.Events)-1].Type != "no_rent_owner_in_jail" {
		t.Fatalf("expected no_rent_owner_in_jail event, got %q", g.Events[len(g.Events)-1].Type)
	}

	// CH08 on jailed owner's utility under NoRentInJail waives rent without entering PhaseUtilityCardRoll.
	g.Properties[12].OwnerID = "p2"
	g.Players[0].Position = 7
	g.ChanceDeck = []string{"CH08"}
	g.resolveTileLanding(&g.Players[0], 7, 5, 1, false)
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionAcknowledgeCard}); err != nil {
		t.Fatalf("ack CH08 under NoRentInJail failed: %v", err)
	}
	if g.Phase != PhasePostRoll || g.PendingUtilityTileID != nil || g.Players[0].Cash != p1Cash {
		t.Fatalf("CH08 on jailed owner utility should waive rent cleanly, phase=%s cash=%d", g.Phase, g.Players[0].Cash)
	}

	// 2. SkipAuctionOnDecline: declining skips auction directly to PhasePostRoll (and PhasePreRoll on doubles!).
	g2 := newDeterministicGame(t, 2, GameRulesConfig{SkipAuctionOnDecline: true})
	g2.SetDiceRoller(queuedDice([2]int{1, 2})) // Tile 3 (unowned)
	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("roll failed: %v", err)
	}
	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionDeclineProperty}); err != nil {
		t.Fatalf("decline failed: %v", err)
	}
	if g2.Phase != PhasePostRoll || g2.Auction != nil || g2.Properties[3].OwnerID != "" {
		t.Fatalf("SkipAuctionOnDecline should skip auction straight to PhasePostRoll: phase=%s auction=%+v", g2.Phase, g2.Auction)
	}

	// Doubles + decline -> PhasePreRoll (so player does not deadlock with HasExtraRoll=true!).
	g2.Phase = PhasePreRoll
	g2.Players[0].Position = 0
	g2.SetDiceRoller(queuedDice([2]int{3, 3})) // Doubles to tile 6 (unowned)
	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("doubles roll failed: %v", err)
	}
	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionDeclineProperty}); err != nil {
		t.Fatalf("decline after doubles failed: %v", err)
	}
	if g2.Phase != PhasePreRoll || !g2.HasExtraRoll || g2.Auction != nil {
		t.Fatalf("SkipAuctionOnDecline on doubles should return to PhasePreRoll with extra roll, phase=%s extra=%v", g2.Phase, g2.HasExtraRoll)
	}
}

func TestVietnameseQuickWinBuyAuctionTradeAndBankruptcy(t *testing.T) {
	// 1. Win via BuyProperty completing 4th Railroad (even if opponent has higher NetWorth!).
	g := newDeterministicGame(t, 2, GameRulesConfig{VietnamQuickWin: true})
	g.Properties[5].OwnerID = "p1"
	g.Properties[15].OwnerID = "p1"
	g.Properties[25].OwnerID = "p1"
	g.Players[1].Cash = 90000 // Opponent has far higher NetWorth!
	g.Players[0].Position = 32
	g.SetDiceRoller(queuedDice([2]int{1, 2})) // Lands on 35 (Ga Sai Gon)
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionRollDice}); err != nil {
		t.Fatalf("roll to Ga Sai Gon failed: %v", err)
	}
	if _, err := g.ApplyAction("p1", ActionPayload{Type: ActionBuyProperty}); err != nil {
		t.Fatalf("buy 4th RR failed: %v", err)
	}
	if g.Phase != PhaseGameOver || g.WinnerID != "p1" || g.EndReason != "vietnam_quick_win_railroads" || g.FinalStandings[0].PlayerID != "p1" {
		t.Fatalf("expected p1 instant railroad quick win at placement 1: phase=%s winner=%q reason=%q standings=%+v",
			g.Phase, g.WinnerID, g.EndReason, g.FinalStandings)
	}

	// 2. Win via Auction completing 3rd Color Monopoly.
	g2 := newDeterministicGame(t, 2, GameRulesConfig{VietnamQuickWin: true})
	for _, tid := range []int{1, 3, 6, 8, 9, 37} { // 2 full monopolies (Brown, LightBlue) + 1/2 DarkBlue
		g2.Properties[tid].OwnerID = "p2"
	}
	t39 := 39
	g2.Phase = PhaseBuyOrAuction
	g2.PendingBuyTileID = &t39
	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionDeclineProperty}); err != nil {
		t.Fatalf("decline 39: %v", err)
	}
	if _, err := g2.ApplyAction("p1", ActionPayload{Type: ActionAuctionPass}); err != nil {
		t.Fatalf("p1 pass: %v", err)
	}
	if _, err := g2.ApplyAction("p2", ActionPayload{Type: ActionAuctionBid, Amount: 100}); err != nil {
		t.Fatalf("p2 win auction: %v", err)
	}
	if g2.Phase != PhaseGameOver || g2.WinnerID != "p2" || g2.EndReason != "vietnam_quick_win_monopolies" {
		t.Fatalf("expected p2 quick win via auction 3rd monopoly: phase=%s winner=%q reason=%q", g2.Phase, g2.WinnerID, g2.EndReason)
	}

	// 3. Win via Trade completing 4th Railroad.
	g3 := newDeterministicGame(t, 2, GameRulesConfig{VietnamQuickWin: true})
	g3.Properties[5].OwnerID = "p1"
	g3.Properties[15].OwnerID = "p1"
	g3.Properties[25].OwnerID = "p1"
	g3.Properties[35].OwnerID = "p2"
	if _, err := g3.ApplyAction("p1", ActionPayload{Type: ActionProposeTrade, ToPlayerID: "p2", OfferCash: 2500, RequestTileIDs: []int{35}}); err != nil {
		t.Fatalf("propose trade: %v", err)
	}
	if _, err := g3.ApplyAction("p2", ActionPayload{Type: ActionAcceptTrade}); err != nil {
		t.Fatalf("accept trade: %v", err)
	}
	if g3.Phase != PhaseGameOver || g3.WinnerID != "p1" || g3.EndReason != "vietnam_quick_win_railroads" {
		t.Fatalf("expected p1 quick win via trade: phase=%s winner=%q reason=%q", g3.Phase, g3.WinnerID, g3.EndReason)
	}

	// 4. Win via Bankruptcy transfer (3-player game so p3 still alive, p2 inherits 3rd monopoly from p1!).
	g4 := newDeterministicGame(t, 3, GameRulesConfig{VietnamQuickWin: true})
	for _, tid := range []int{1, 3, 6, 8, 9, 37} {
		g4.Properties[tid].OwnerID = "p2"
	}
	g4.Properties[39].OwnerID = "p1"
	g4.Properties[39].Mortgaged = true
	g4.Players[0].Cash = 50
	g4.enqueueDebt(PendingDebt{DebtorID: "p1", CreditorID: "p2", Amount: 2000, Reason: "Rent", NextPhase: PhasePostRoll})
	if _, err := g4.ApplyAction("p1", ActionPayload{Type: ActionDeclareBankruptcy}); err != nil {
		t.Fatalf("bankruptcy failed: %v", err)
	}
	if g4.Phase != PhaseGameOver || g4.WinnerID != "p2" || g4.EndReason != "vietnam_quick_win_monopolies" {
		t.Fatalf("expected p2 quick win via bankruptcy inheritance: phase=%s winner=%q reason=%q", g4.Phase, g4.WinnerID, g4.EndReason)
	}
}

func TestRuleModePurityAndTurnLimitNormalize(t *testing.T) {
	official := GameRulesConfig{}
	if official.RuleMode() != RuleOfficial {
		t.Fatalf("default GameRulesConfig must be RuleOfficial, got %s", official.RuleMode())
	}

	houseConfigs := []GameRulesConfig{
		{FreeParkingPot: true},
		{DoubleGoSalary: true},
		{TurnLimit: 35},
		{TurnLimit: 60},
		{TurnLimit: 100},
		{IncomeTaxChoice: true},
		{NoRentInJail: true},
		{SkipAuctionOnDecline: true},
		{VietnamQuickWin: true},
	}
	for i, cfg := range houseConfigs {
		if cfg.RuleMode() != RuleHouse {
			t.Fatalf("houseConfig[%d] (%+v) returned %s, want RuleHouse", i, cfg, cfg.RuleMode())
		}
	}

	normCases := []struct {
		in, want int
	}{
		{-10, 0},
		{0, 0},
		{15, 35},
		{35, 35},
		{45, 60},
		{60, 60},
		{80, 100},
		{100, 100},
		{999, 100},
	}
	for _, tc := range normCases {
		got := (GameRulesConfig{TurnLimit: tc.in}).Normalize().TurnLimit
		if got != tc.want {
			t.Errorf("Normalize(TurnLimit=%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
