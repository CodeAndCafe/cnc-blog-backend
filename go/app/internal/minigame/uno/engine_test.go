package uno

import (
	"fmt"
	"strings"
	"testing"
)

func assertCardConservation(t *testing.T, g *GameState, label string) {
	t.Helper()
	wantTotal := DeckSize(g.Rules.Mode)
	seen := make(map[string]string, wantTotal)
	total := 0

	add := func(where string, cards []Card) {
		for _, c := range cards {
			if prev, dup := seen[c.ID]; dup {
				t.Fatalf("[%s] duplicate card ID %s in %s and %s", label, c.ID, prev, where)
			}
			seen[c.ID] = where
			total++
		}
	}

	add("drawPile", g.DrawPile)
	add("discardPile", g.DiscardPile)
	for i := range g.Players {
		p := &g.Players[i]
		if p.Eliminated && len(p.Hand) != 0 {
			t.Fatalf("[%s] eliminated player %s still holds %d cards", label, p.ID, len(p.Hand))
		}
		add("hand:"+p.ID, p.Hand)
	}

	if total != wantTotal {
		t.Fatalf("[%s] card conservation violated: got %d cards, want %d (draw=%d discard=%d)",
			label, total, wantTotal, len(g.DrawPile), len(g.DiscardPile))
	}
	if !IsValidPlayableColor(g.ActiveColor) {
		t.Fatalf("[%s] invalid ActiveColor %q", label, g.ActiveColor)
	}
}

func makeTestPlayers(n int, isAI bool) []PlayerConfig {
	out := make([]PlayerConfig, n)
	diffs := []AIDifficulty{AIEasy, AIMedium, AIHard, AIMedium}
	for i := 0; i < n; i++ {
		pt := PlayerTypeUser
		if isAI {
			pt = PlayerTypeBot
		}
		out[i] = PlayerConfig{
			ID:           fmt.Sprintf("p%d", i+1),
			PlayerType:   pt,
			DisplayName:  fmt.Sprintf("Player %d", i+1),
			AvatarID:     OrderedAvatarIDs[i%len(OrderedAvatarIDs)],
			IsAI:         isAI,
			AIDifficulty: diffs[i%len(diffs)],
			CurrentELO:   1200,
		}
	}
	return out
}

// buildCustomGame constructs a clean, deterministic game with exact hands, top discard, and remaining deck in drawPile
// while preserving strict card conservation (108 or 168 cards).
func buildCustomGame(
	t *testing.T,
	rules RulesConfig,
	nPlayers int,
	hands [][]string,
	topDiscardID string,
	extraDiscardIDs []string,
	nowMsFn func() int64,
) *GameState {
	t.Helper()
	g, err := NewGame(NewGameConfig{
		MatchID:  "test-match",
		RoomCode: "TST001",
		Rules:    rules,
		Seed:     42,
		Players:  makeTestPlayers(nPlayers, false),
		NowMs:    nowMsFn,
	})
	if err != nil {
		t.Fatalf("NewGame: %v", err)
	}

	fullDeck := BuildDeck(g.Rules.Mode)
	byID := make(map[string]Card, len(fullDeck))
	for _, c := range fullDeck {
		byID[c.ID] = c
	}
	used := make(map[string]bool, len(fullDeck))
	take := func(id string) Card {
		c, ok := byID[id]
		if !ok {
			t.Fatalf("unknown card ID %q for mode %s", id, g.Rules.Mode)
		}
		if used[id] {
			t.Fatalf("card ID %q already assigned in custom setup", id)
		}
		used[id] = true
		return c
	}

	g.Phase = PhaseWaitingTurn
	g.Direction = 1
	g.CurrentPlayerIndex = 0
	g.PendingDrawCount = 0
	g.StackMinPenalty = 0
	g.PendingChallenge = nil
	g.PendingWild = nil
	g.OpeningWildPending = false
	g.DrawnCardID = ""
	g.DiscardPile = nil

	for _, id := range extraDiscardIDs {
		g.DiscardPile = append(g.DiscardPile, take(id))
	}
	top := take(topDiscardID)
	g.DiscardPile = append(g.DiscardPile, top)
	g.DiscardVersion = 10
	if IsValidPlayableColor(top.Color) {
		g.ActiveColor = top.Color
	} else {
		g.ActiveColor = ColorRed
	}

	for i := range g.Players {
		g.Players[i].Hand = nil
		g.Players[i].Eliminated = false
		g.Players[i].UnoPreArmed = false
		g.Players[i].UnoCalled = false
		g.Players[i].UnoVulnerable = false
		if i < len(hands) {
			for _, id := range hands[i] {
				g.Players[i].Hand = append(g.Players[i].Hand, take(id))
			}
		}
	}

	g.DrawPile = make([]Card, 0, len(fullDeck)-len(used))
	for _, c := range fullDeck {
		if !used[c.ID] {
			g.DrawPile = append(g.DrawPile, c)
		}
	}
	assertCardConservation(t, g, "custom_setup")
	return g
}

func TestDeckCompositionExactCountsAndUniqueIDs(t *testing.T) {
	d108 := BuildDeck(ModeClassic)
	if len(d108) != 108 {
		t.Fatalf("classic deck len = %d, want 108", len(d108))
	}
	seen108 := map[string]bool{}
	counts108 := map[CardCode]int{}
	for _, c := range d108 {
		if seen108[c.ID] {
			t.Fatalf("duplicate id %s in deck_108", c.ID)
		}
		seen108[c.ID] = true
		counts108[c.Code]++
	}
	if counts108[Code0] != 4 || counts108[Code1] != 8 || counts108[CodeSkip] != 8 || counts108[CodeRev] != 8 || counts108[CodeD2] != 8 || counts108[CodeWild] != 4 || counts108[CodeWD4] != 4 {
		t.Fatalf("unexpected deck_108 counts: %+v", counts108)
	}

	d168 := BuildDeck(ModeNoMercy)
	if len(d168) != 168 {
		t.Fatalf("no_mercy deck len = %d, want 168", len(d168))
	}
	seen168 := map[string]bool{}
	counts168 := map[CardCode]int{}
	for _, c := range d168 {
		if seen168[c.ID] {
			t.Fatalf("duplicate id %s in deck_168", c.ID)
		}
		seen168[c.ID] = true
		counts168[c.Code]++
	}
	if counts168[Code0] != 8 || counts168[Code1] != 8 || counts168[CodeSkip] != 12 || counts168[CodeRev] != 12 ||
		counts168[CodeD2] != 16 || counts168[CodeSkipEveryone] != 12 || counts168[CodeDiscardAll] != 12 ||
		counts168[CodeWild] != 4 || counts168[CodeWRD4] != 8 || counts168[CodeWD6] != 8 || counts168[CodeWD10] != 4 {
		t.Fatalf("unexpected deck_168 counts: %+v", counts168)
	}
}

func TestFirstDiscardFlipRules(t *testing.T) {
	// Test across 150 seeds in both classic and no_mercy to observe every opening card rule cleanly.
	sawWild := false
	sawSkip := false
	sawRev := false
	sawD2 := false
	sawSkipEveryone := false

	for seed := int64(1); seed <= 250; seed++ {
		for _, mode := range []Mode{ModeClassic, ModeNoMercy} {
			for _, np := range []int{2, 4} {
				g, err := NewGame(NewGameConfig{
					MatchID: "open", RoomCode: "OPN001",
					Rules:   DefaultRulesForMode(mode),
					Seed:    seed,
					Players: makeTestPlayers(np, false),
				})
				if err != nil {
					t.Fatalf("NewGame: %v", err)
				}
				assertCardConservation(t, g, fmt.Sprintf("open_%s_%d_%d", mode, np, seed))
				top := g.TopDiscard()
				if top == nil {
					t.Fatal("missing opening discard")
				}
				if isWildDrawCard(top.Code) {
					t.Fatalf("opening discard must never be Wild Draw, got %s", top.ID)
				}
				switch top.Code {
				case CodeWild:
					sawWild = true
					if g.Phase != PhaseAwaitingColor || g.CurrentPlayerIndex != 0 {
						t.Fatalf("opening WILD expected awaiting_color seat 0, got phase=%s seat=%d", g.Phase, g.CurrentPlayerIndex)
					}
					if err := g.ApplyAction("p1", ActionPayload{Action: ActionSelectColor, ChosenColor: ColorBlue}); err != nil {
						t.Fatalf("select opening wild color: %v", err)
					}
					if g.Phase != PhaseWaitingTurn || g.CurrentPlayerIndex != 0 || g.ActiveColor != ColorBlue {
						t.Fatalf("after opening wild color expected seat 0 waiting_turn Blue, got phase=%s seat=%d color=%s", g.Phase, g.CurrentPlayerIndex, g.ActiveColor)
					}
				case CodeSkip:
					sawSkip = true
					if g.CurrentPlayerIndex != 1 {
						t.Fatalf("opening SKIP expected seat 1, got %d", g.CurrentPlayerIndex)
					}
				case CodeSkipEveryone:
					sawSkipEveryone = true
					if g.CurrentPlayerIndex != np-1 {
						t.Fatalf("opening SKIPEVERYONE expected dealer seat %d, got %d", np-1, g.CurrentPlayerIndex)
					}
				case CodeRev:
					sawRev = true
					if g.Direction != -1 || g.CurrentPlayerIndex != np-1 {
						t.Fatalf("opening REV expected dir=-1 seat=%d, got dir=%d seat=%d", np-1, g.Direction, g.CurrentPlayerIndex)
					}
				case CodeD2:
					sawD2 = true
					if len(g.Players[0].Hand) != InitialHandSize+2 || g.CurrentPlayerIndex != 1 {
						t.Fatalf("opening D2 expected seat 0 cards=%d seat=1, got cards=%d seat=%d", InitialHandSize+2, len(g.Players[0].Hand), g.CurrentPlayerIndex)
					}
				}
			}
		}
	}
	if !sawWild || !sawSkip || !sawRev || !sawD2 || !sawSkipEveryone {
		t.Fatalf("expected to observe all opening flip branches: wild=%v skip=%v rev=%v d2=%v skipAll=%v",
			sawWild, sawSkip, sawRev, sawD2, sawSkipEveryone)
	}
}

func TestTwoPlayerReverseAndNoMercyWRD4Backfire(t *testing.T) {
	// 1. 2P Reverse = Skip -> P1 plays again.
	g := buildCustomGame(t, DefaultRulesForMode(ModeClassic), 2, [][]string{
		{"R_REV_1", "B_5_1"},
		{"G_2_1", "Y_3_1"},
	}, "R_1_1", nil, nil)
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "R_REV_1"}); err != nil {
		t.Fatalf("play REV: %v", err)
	}
	if g.CurrentPlayerIndex != 0 || g.Direction != -1 {
		t.Fatalf("2P REV expected P1 turn dir=-1, got seat=%d dir=%d", g.CurrentPlayerIndex, g.Direction)
	}
	assertCardConservation(t, g, "2p_rev")

	// 2. 2P No Mercy WRD4 backfires onto P1 -> P1 must stack >= 4 or draw 4!
	nm := buildCustomGame(t, DefaultRulesForMode(ModeNoMercy), 2, [][]string{
		{"W_WRD4_1", "W_WD6_1", "R_3_1"},
		{"G_2_1", "Y_3_1"},
	}, "R_1_1", nil, nil)
	if err := nm.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "W_WRD4_1", ChosenColor: ColorBlue}); err != nil {
		t.Fatalf("play WRD4: %v", err)
	}
	if nm.CurrentPlayerIndex != 0 || nm.PendingDrawCount != 4 || nm.StackMinPenalty != 4 || nm.Direction != -1 {
		t.Fatalf("2P WRD4 expected backfire onto P1 with +4 stack, got seat=%d pending=%d min=%d dir=%d",
			nm.CurrentPlayerIndex, nm.PendingDrawCount, nm.StackMinPenalty, nm.Direction)
	}
	// P1 stacks WD6 on top of its own backfired WRD4 -> +10 sent to P2!
	if err := nm.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "W_WD6_1", ChosenColor: ColorGreen}); err != nil {
		t.Fatalf("stack WD6 on WRD4: %v", err)
	}
	if nm.CurrentPlayerIndex != 1 || nm.PendingDrawCount != 10 || nm.StackMinPenalty != 6 {
		t.Fatalf("expected P2 facing +10 min=6, got seat=%d pending=%d min=%d",
			nm.CurrentPlayerIndex, nm.PendingDrawCount, nm.StackMinPenalty)
	}
	assertCardConservation(t, nm, "2p_wrd4_stack")
}

func TestWild4ChallengeGuiltyInnocentAcceptAndPartyStack(t *testing.T) {
	// Case A: GUILTY bluff on offender's LAST card (0 cards left!) -> offender draws 4, round DOES NOT end, challenger keeps turn!
	gGuilty := buildCustomGame(t, DefaultRulesForMode(ModeClassic), 2, [][]string{
		{"W_WD4_1", "R_9_1"},
		{"B_2_1", "G_4_1"},
	}, "R_1_1", nil, nil)
	// First check bluff with 2 cards: play W_WD4_1 while holding R_9_1 (matching activeColor R).
	if err := gGuilty.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "W_WD4_1", ChosenColor: ColorYellow}); err != nil {
		t.Fatalf("play WD4 guilty: %v", err)
	}
	if gGuilty.Phase != PhaseAwaitingChallenge || gGuilty.CurrentPlayerIndex != 1 {
		t.Fatalf("expected awaiting_challenge for P2, got phase=%s seat=%d", gGuilty.Phase, gGuilty.CurrentPlayerIndex)
	}
	// Anti-cheat: projection before resolution MUST NOT expose HadMatchingColor or MatchingColorCard.
	projP2 := gGuilty.ProjectForViewer("p2")
	if projP2.PendingChallenge == nil || projP2.PendingChallenge.OffenderID != "p1" || projP2.LastChallengeResult != nil {
		t.Fatalf("unexpected pre-resolution projection: %+v", projP2.PendingChallenge)
	}
	if err := gGuilty.ApplyAction("p2", ActionPayload{Action: ActionChallengeWild4}); err != nil {
		t.Fatalf("challenge_wild4 guilty: %v", err)
	}
	if gGuilty.Phase != PhaseWaitingTurn || gGuilty.CurrentPlayerIndex != 1 || len(gGuilty.Players[0].Hand) != 5 {
		t.Fatalf("guilty challenge expected P1=5 cards & P2 turn, got phase=%s seat=%d p1Cards=%d",
			gGuilty.Phase, gGuilty.CurrentPlayerIndex, len(gGuilty.Players[0].Hand))
	}
	if gGuilty.LastChallengeResult == nil || !gGuilty.LastChallengeResult.Guilty || gGuilty.LastChallengeResult.RevealedColorMatch == nil || gGuilty.LastChallengeResult.RevealedColorMatch.ID != "R_9_1" {
		t.Fatalf("expected revealed proof R_9_1, got %+v", gGuilty.LastChallengeResult)
	}
	assertCardConservation(t, gGuilty, "wd4_guilty")

	// Case B: LEGAL Wild+4 on offender's LAST card (0 cards left!) -> challenger draws 6, offender wins round immediately!
	gLegal := buildCustomGame(t, DefaultRulesForMode(ModeClassic), 2, [][]string{
		{"W_WD4_1"},
		{"B_2_1", "G_4_1"},
	}, "R_1_1", nil, nil)
	if err := gLegal.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "W_WD4_1", ChosenColor: ColorGreen}); err != nil {
		t.Fatalf("play WD4 legal last card: %v", err)
	}
	if gLegal.Phase != PhaseAwaitingChallenge {
		t.Fatalf("last-card WD4 with challenge enabled must enter awaiting_challenge, got %s", gLegal.Phase)
	}
	if err := gLegal.ApplyAction("p2", ActionPayload{Action: ActionChallengeWild4}); err != nil {
		t.Fatalf("challenge_wild4 legal: %v", err)
	}
	if gLegal.Phase != PhaseMatchOver || gLegal.MatchWinnerID != "p1" || len(gLegal.Players[1].Hand) != 8 {
		t.Fatalf("legal challenge failed: phase=%s winner=%s p2Cards=%d", gLegal.Phase, gLegal.MatchWinnerID, len(gLegal.Players[1].Hand))
	}
	if gLegal.LastChallengeResult == nil || gLegal.LastChallengeResult.Guilty || gLegal.LastChallengeResult.PenaltyCards != 6 {
		t.Fatalf("expected innocent challenge result +6, got %+v", gLegal.LastChallengeResult)
	}
	assertCardConservation(t, gLegal, "wd4_legal_last")

	// Case C: Party mode with BOTH wild4Challenge && stackDraw4 -> challenger stacks WD4 (+4 -> +8) and waives challenge!
	partyRules := DefaultRulesForMode(ModeParty)
	partyRules.Wild4Challenge = true
	partyRules.StackDraw4 = true
	gParty := buildCustomGame(t, partyRules, 3, [][]string{
		{"W_WD4_1", "B_5_1"},
		{"W_WD4_2", "G_3_1"},
		{"Y_7_1", "R_8_1"},
	}, "R_1_1", nil, nil)
	if err := gParty.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "W_WD4_1", ChosenColor: ColorBlue}); err != nil {
		t.Fatalf("party p1 WD4: %v", err)
	}
	if gParty.Phase != PhaseAwaitingChallenge || !gParty.CanStackOnChallenge() {
		t.Fatalf("party expected stackable awaiting_challenge")
	}
	if err := gParty.ApplyAction("p2", ActionPayload{Action: ActionPlayCard, CardID: "W_WD4_2", ChosenColor: ColorRed}); err != nil {
		t.Fatalf("party p2 stack WD4 on challenge: %v", err)
	}
	if gParty.Phase != PhaseWaitingTurn || gParty.CurrentPlayerIndex != 2 || gParty.PendingDrawCount != 8 {
		t.Fatalf("expected P3 facing +8 waiting_turn, got phase=%s seat=%d pending=%d",
			gParty.Phase, gParty.CurrentPlayerIndex, gParty.PendingDrawCount)
	}
	assertCardConservation(t, gParty, "wd4_party_stack")

	// Case D: Two-step Wild+4 (omit inline color -> awaiting_color -> select_color -> awaiting_challenge -> accept_draw4 on last card!)
	gTwoStep := buildCustomGame(t, DefaultRulesForMode(ModeClassic), 2, [][]string{
		{"W_WD4_1"},
		{"B_2_1", "G_4_1"},
	}, "R_1_1", nil, nil)
	if err := gTwoStep.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "W_WD4_1"}); err != nil {
		t.Fatalf("two-step WD4: %v", err)
	}
	if gTwoStep.Phase != PhaseAwaitingColor {
		t.Fatalf("expected awaiting_color, got %s", gTwoStep.Phase)
	}
	if err := gTwoStep.ApplyAction("p1", ActionPayload{Action: ActionSelectColor, ChosenColor: ColorBlue}); err != nil {
		t.Fatalf("select_color after WD4: %v", err)
	}
	if gTwoStep.Phase != PhaseAwaitingChallenge || gTwoStep.ActiveColor != ColorBlue {
		t.Fatalf("expected awaiting_challenge Blue, got phase=%s color=%s", gTwoStep.Phase, gTwoStep.ActiveColor)
	}
	if err := gTwoStep.ApplyAction("p2", ActionPayload{Action: ActionAcceptDraw4}); err != nil {
		t.Fatalf("accept_draw4: %v", err)
	}
	if gTwoStep.Phase != PhaseMatchOver || gTwoStep.MatchWinnerID != "p1" || len(gTwoStep.Players[1].Hand) != 6 {
		t.Fatalf("accept_draw4 on last card expected p1 win & p2=6 cards, got phase=%s winner=%s p2=%d",
			gTwoStep.Phase, gTwoStep.MatchWinnerID, len(gTwoStep.Players[1].Hand))
	}
	assertCardConservation(t, gTwoStep, "wd4_twostep_accept")
}

func TestDrawnDecisionPlayOrKeepAndSendEmote(t *testing.T) {
	// Put a playable Red card on top of DrawPile so draw_card enters awaiting_drawn_decision!
	g := buildCustomGame(t, DefaultRulesForMode(ModeClassic), 2, [][]string{
		{"B_2_1", "G_3_1"},
		{"Y_4_1", "G_5_1"},
	}, "R_1_1", nil, nil)
	// Move R_9_1 to top (end) of DrawPile.
	for i, c := range g.DrawPile {
		if c.ID == "R_9_1" {
			last := len(g.DrawPile) - 1
			g.DrawPile[i], g.DrawPile[last] = g.DrawPile[last], g.DrawPile[i]
			break
		}
	}
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionDrawCard}); err != nil {
		t.Fatalf("draw_card: %v", err)
	}
	if g.Phase != PhaseAwaitingDrawnDecision || g.DrawnCardID != "R_9_1" {
		t.Fatalf("expected awaiting_drawn_decision R_9_1, got phase=%s drawn=%s", g.Phase, g.DrawnCardID)
	}
	// Anti-cheat: P2 projection must NOT see P1's drawnCardId!
	if p2View := g.ProjectForViewer("p2"); p2View.DrawnCardID != "" {
		t.Fatalf("p2 view leaked p1 drawnCardId=%q", p2View.DrawnCardID)
	}
	// Send cosmetic emote without mutating phase/turn.
	if err := g.ApplyAction("p2", ActionPayload{Action: ActionSendEmote, EmoteID: EmoteSweat}); err != nil {
		t.Fatalf("send_emote: %v", err)
	}
	if g.Phase != PhaseAwaitingDrawnDecision || g.LastEmote == nil || g.LastEmote.EmoteID != EmoteSweat {
		t.Fatalf("send_emote unexpectedly mutated phase or failed: phase=%s emote=%+v", g.Phase, g.LastEmote)
	}
	// P1 plays the drawn card!
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayDrawnCard}); err != nil {
		t.Fatalf("play_drawn_card: %v", err)
	}
	if g.Phase != PhaseWaitingTurn || g.CurrentPlayerIndex != 1 || g.TopDiscard().ID != "R_9_1" {
		t.Fatalf("after play_drawn_card expected P2 waiting_turn top=R_9_1, got phase=%s seat=%d top=%s",
			g.Phase, g.CurrentPlayerIndex, g.TopDiscard().ID)
	}
	assertCardConservation(t, g, "drawn_decision")
}

func TestUnoPreArmGraceCatchAndAutoCloseWindow(t *testing.T) {
	now := int64(10_000)
	clock := func() int64 { return now }

	// 1. Pre-arm at 2 cards protects player when dropping to 1 card.
	g1 := buildCustomGame(t, DefaultRulesForMode(ModeClassic), 2, [][]string{
		{"R_2_1", "B_5_1"},
		{"R_9_1", "G_4_1"},
	}, "R_1_1", nil, clock)
	if err := g1.ApplyAction("p1", ActionPayload{Action: ActionCallUno}); err != nil {
		t.Fatalf("pre-arm call_uno: %v", err)
	}
	if err := g1.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "R_2_1"}); err != nil {
		t.Fatalf("play down to 1: %v", err)
	}
	if !g1.Players[0].UnoCalled || g1.Players[0].UnoVulnerable {
		t.Fatalf("pre-armed player should be safe: called=%v vuln=%v", g1.Players[0].UnoCalled, g1.Players[0].UnoVulnerable)
	}

	// 2. Dropping without pre-arm sets vulnerable, enforces 1200ms grace, then allows catch (+2)!
	g2 := buildCustomGame(t, DefaultRulesForMode(ModeClassic), 2, [][]string{
		{"R_2_1", "B_5_1"},
		{"R_9_1", "G_4_1"},
	}, "R_1_1", nil, clock)
	if err := g2.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "R_2_1"}); err != nil {
		t.Fatalf("play uncalled: %v", err)
	}
	if !g2.Players[0].UnoVulnerable {
		t.Fatal("expected p1 to be unoVulnerable")
	}
	// Inside 1200ms grace -> must reject with ErrUnoGracePeriod!
	now += 800
	if err := g2.ApplyAction("p2", ActionPayload{Action: ActionCatchUno, TargetPlayerID: "p1"}); err != ErrUnoGracePeriod {
		t.Fatalf("expected ErrUnoGracePeriod at 800ms, got %v", err)
	}
	// After 1200ms grace -> catch succeeds, P1 draws 2 cards!
	now += 500
	if err := g2.ApplyAction("p2", ActionPayload{Action: ActionCatchUno, TargetPlayerID: "p1"}); err != nil {
		t.Fatalf("catch_uno after grace failed: %v", err)
	}
	if len(g2.Players[0].Hand) != 3 || g2.Players[0].UnoVulnerable || g2.Players[1].UnoCatches != 1 {
		t.Fatalf("post-catch state invalid: p1Cards=%d vuln=%v p2Catches=%d",
			len(g2.Players[0].Hand), g2.Players[0].UnoVulnerable, g2.Players[1].UnoCatches)
	}
	assertCardConservation(t, g2, "uno_catch")

	// 3. Auto-close window as soon as next player plays or draws.
	g3 := buildCustomGame(t, DefaultRulesForMode(ModeClassic), 2, [][]string{
		{"R_2_1", "B_5_1"},
		{"R_9_1", "G_4_1"},
	}, "R_1_1", nil, clock)
	_ = g3.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "R_2_1"})
	now += 2000
	if err := g3.ApplyAction("p2", ActionPayload{Action: ActionPlayCard, CardID: "R_9_1"}); err != nil {
		t.Fatalf("p2 play: %v", err)
	}
	if g3.Players[0].UnoVulnerable {
		t.Fatal("expected p1 unoVulnerable window to auto-close when p2 acted")
	}
}

func TestJumpInRaceSevenSwapZeroPassAllAndDiscardAllSkipEveryone(t *testing.T) {
	// 1. Jump-In race with expectedDiscardVersion
	party := DefaultRulesForMode(ModeParty)
	g := buildCustomGame(t, party, 3, [][]string{
		{"B_2_1", "G_3_1"},
		{"Y_4_1", "G_5_1"},
		{"R_1_2", "Y_8_1"}, // P3 has exact duplicate of topDiscard R_1_1!
	}, "R_1_1", nil, nil)
	if err := g.ApplyAction("p3", ActionPayload{Action: ActionJumpIn, CardID: "R_1_2", ExpectedDiscardVersion: 999}); err != ErrStaleDiscardVersion {
		t.Fatalf("stale discard version expected ErrStaleDiscardVersion, got %v", err)
	}
	if err := g.ApplyAction("p3", ActionPayload{Action: ActionJumpIn, CardID: "R_1_2", ExpectedDiscardVersion: g.DiscardVersion}); err != nil {
		t.Fatalf("valid jump_in failed: %v", err)
	}
	// After P3 jumps in with R_1_2, turn continues to P1 (seat 0).
	if g.CurrentPlayerIndex != 0 || g.TopDiscard().ID != "R_1_2" {
		t.Fatalf("after P3 jump-in expected seat 0 top=R_1_2, got seat=%d top=%s", g.CurrentPlayerIndex, g.TopDiscard().ID)
	}
	assertCardConservation(t, g, "jump_in")

	// 2. 7-Swap two-step + passive 1-card UNO safety
	g7 := buildCustomGame(t, party, 3, [][]string{
		{"R_7_1", "B_9_1", "Y_8_1"},
		{"G_2_1"},
		{"B_3_1", "Y_4_1"},
	}, "R_1_1", nil, nil)
	if err := g7.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "R_7_1"}); err != nil {
		t.Fatalf("play 7 two-step: %v", err)
	}
	if g7.Phase != PhaseAwaitingSwapTarget {
		t.Fatalf("expected awaiting_swap_target, got %s", g7.Phase)
	}
	if err := g7.ApplyAction("p1", ActionPayload{Action: ActionSelectSwapTarget, SwapTargetID: "p2"}); err != nil {
		t.Fatalf("select swap target: %v", err)
	}
	// P1 now holds G_2_1 (1 card passively -> unoCalled=true, unoVulnerable=false!).
	if len(g7.Players[0].Hand) != 1 || g7.Players[0].Hand[0].ID != "G_2_1" || !g7.Players[0].UnoCalled || g7.Players[0].UnoVulnerable {
		t.Fatalf("7-swap passive 1-card rule failed: hand=%v called=%v vuln=%v",
			g7.Players[0].Hand, g7.Players[0].UnoCalled, g7.Players[0].UnoVulnerable)
	}
	if len(g7.Players[1].Hand) != 2 {
		t.Fatalf("p2 expected 2 cards after swap, got %d", len(g7.Players[1].Hand))
	}
	assertCardConservation(t, g7, "7_swap")

	// 3. 0-Pass-All clockwise rotation + passive 1-card safety
	g0 := buildCustomGame(t, party, 3, [][]string{
		{"R_0_1", "Y_1_1"}, // after playing R_0_1, P1 has [Y_1_1] -> passes to P2!
		{"B_2_1", "B_3_1"}, // passes to P3!
		{"G_4_1"},          // passes to P1!
	}, "R_5_1", nil, nil)
	if err := g0.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "R_0_1"}); err != nil {
		t.Fatalf("play 0 pass-all: %v", err)
	}
	if g0.Players[0].Hand[0].ID != "G_4_1" || !g0.Players[0].UnoCalled || g0.Players[0].UnoVulnerable {
		t.Fatalf("0-pass P1 expected [G_4_1] safe, got %v called=%v vuln=%v", g0.Players[0].Hand, g0.Players[0].UnoCalled, g0.Players[0].UnoVulnerable)
	}
	if g0.Players[1].Hand[0].ID != "Y_1_1" || !g0.Players[1].UnoCalled || g0.Players[1].UnoVulnerable {
		t.Fatalf("0-pass P2 expected [Y_1_1] safe, got %v called=%v vuln=%v", g0.Players[1].Hand, g0.Players[1].UnoCalled, g0.Players[1].UnoVulnerable)
	}
	if len(g0.Players[2].Hand) != 2 {
		t.Fatalf("0-pass P3 expected 2 cards, got %d", len(g0.Players[2].Hand))
	}
	assertCardConservation(t, g0, "0_pass")

	// 4. No Mercy DISCARDALL + SKIPEVERYONE
	nm := buildCustomGame(t, DefaultRulesForMode(ModeNoMercy), 3, [][]string{
		{"R_DISCARDALL_1", "R_D2_1", "R_SKIP_1", "B_5_1"},
		{"R_SKIPEVERYONE_1", "Y_4_1"},
		{"G_3_1", "Y_9_1"},
	}, "R_1_1", nil, nil)
	if err := nm.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "R_DISCARDALL_1"}); err != nil {
		t.Fatalf("play DISCARDALL: %v", err)
	}
	// R_D2_1 & R_SKIP_1 must be discarded beneath R_DISCARDALL_1 without triggering +2 or Skip!
	if nm.TopDiscard().ID != "R_DISCARDALL_1" || len(nm.Players[0].Hand) != 1 || nm.PendingDrawCount != 0 || nm.CurrentPlayerIndex != 1 {
		t.Fatalf("DISCARDALL invariant failed: top=%s p1Cards=%d pending=%d seat=%d",
			nm.TopDiscard().ID, len(nm.Players[0].Hand), nm.PendingDrawCount, nm.CurrentPlayerIndex)
	}
	// P2 plays SKIPEVERYONE -> P2 keeps turn!
	if err := nm.ApplyAction("p2", ActionPayload{Action: ActionPlayCard, CardID: "R_SKIPEVERYONE_1"}); err != nil {
		t.Fatalf("play SKIPEVERYONE: %v", err)
	}
	if nm.CurrentPlayerIndex != 1 {
		t.Fatalf("SKIPEVERYONE expected P2 to keep turn, got seat=%d", nm.CurrentPlayerIndex)
	}
	assertCardConservation(t, nm, "discardall_skipeveryone")
}

func TestNoMercyEliminationMidStackAndStalemateAndMultiRoundELO(t *testing.T) {
	// 1. Mercy Elimination mid-stack (+10 onto 20-card hand halts at 25 cards, returns all 25 to drawPile, +250 Last Standing!)
	nmDeck := BuildDeck(ModeNoMercy)
	p2Cards := make([]string, 0, 20)
	for _, c := range nmDeck {
		if len(p2Cards) == 20 {
			break
		}
		if c.ID != "W_WD10_1" && c.ID != "R_1_1" && c.ID != "B_2_1" && c.ID != "G_3_1" {
			p2Cards = append(p2Cards, c.ID)
		}
	}
	nm := buildCustomGame(t, DefaultRulesForMode(ModeNoMercy), 2, [][]string{
		{"W_WD10_1", "B_2_1"},
		p2Cards,
	}, "R_1_1", nil, nil)
	if err := nm.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "W_WD10_1", ChosenColor: ColorBlue}); err != nil {
		t.Fatalf("play WD10: %v", err)
	}
	// P2 accepts +10 stack -> reaches 25 on the 5th drawn card -> instant Mercy KO!
	if err := nm.ApplyAction("p2", ActionPayload{Action: ActionDrawCard}); err != nil {
		t.Fatalf("p2 draw stack mercy: %v", err)
	}
	if !nm.Players[1].Eliminated || len(nm.Players[1].Hand) != 0 || nm.Phase != PhaseMatchOver || nm.MatchWinnerID != "p1" {
		t.Fatalf("mercy KO failed: elim=%v p2Hand=%d phase=%s winner=%s",
			nm.Players[1].Eliminated, len(nm.Players[1].Hand), nm.Phase, nm.MatchWinnerID)
	}
	if nm.Players[0].Score != LastStandingBonus || nm.Players[0].MercyKOsCaused != 1 {
		t.Fatalf("expected +250 bonus & 1 mercy KO, got score=%d kos=%d", nm.Players[0].Score, nm.Players[0].MercyKOsCaused)
	}
	assertCardConservation(t, nm, "mercy_ko")

	// 2. Draw pile exhaustion & Stalemate (lowest hand points wins!)
	st := buildCustomGame(t, DefaultRulesForMode(ModeClassic), 2, [][]string{
		{"G_2_1"},           // 2 pts
		{"Y_9_1", "B_D2_1"}, // 29 pts
	}, "R_5_1", nil, nil)
	// Move entire DrawPile into P2's hand? Better: put remaining non-playable cards in P2's hand, empty DrawPile!
	// Wait: let's move DrawPile into P2's hand so DrawPile is empty and DiscardPile has only 1 card (conservation = 108!).
	st.Players[1].Hand = append(st.Players[1].Hand, st.DrawPile...)
	st.DrawPile = nil
	assertCardConservation(t, st, "stalemate_setup")
	if err := st.ApplyAction("p1", ActionPayload{Action: ActionDrawCard}); err != nil {
		t.Fatalf("p1 draw empty: %v", err)
	}
	if err := st.ApplyAction("p2", ActionPayload{Action: ActionDrawCard}); err != nil {
		t.Fatalf("p2 draw empty: %v", err)
	}
	if st.Phase != PhaseMatchOver || st.RoundEndReason != "stalemate" || st.MatchWinnerID != "p1" {
		t.Fatalf("expected stalemate win by p1, got phase=%s reason=%s winner=%s", st.Phase, st.RoundEndReason, st.MatchWinnerID)
	}
	assertCardConservation(t, st, "stalemate_done")

	// 3. Multi-round targetScore=200 & Pairwise Multiplayer ELO math
	mrRules := DefaultRulesForMode(ModeClassic)
	mrRules.TargetScore = 200
	mr := buildCustomGame(t, mrRules, 2, [][]string{
		{"R_2_1"},
		{"B_5_1"},
	}, "R_1_1", nil, nil)
	if err := mr.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "R_2_1"}); err != nil {
		t.Fatalf("win round 1: %v", err)
	}
	if mr.Phase != PhaseRoundOver || mr.Players[0].Score != 5 {
		t.Fatalf("expected round_over with score 5, got phase=%s score=%d", mr.Phase, mr.Players[0].Score)
	}
	if err := mr.ApplyAction("p1", ActionPayload{Action: ActionNextRound}); err != nil {
		t.Fatalf("next_round: %v", err)
	}
	if mr.RoundNumber != 2 || mr.Players[0].Score != 5 {
		t.Fatalf("expected round 2 preserving score 5, got round=%d score=%d", mr.RoundNumber, mr.Players[0].Score)
	}
	assertCardConservation(t, mr, "multi_round")

	// Check Pairwise Multiplayer ELO exact calculation (4 equal 1200 players, <30 games -> K=40, classic=1.0).
	// Rank 1 beats 3 equal opponents: (40 * 1.0 / 3) * (3 * 0.5) = +20!
	// Rank 4 loses to 3 equal opponents: (40 * 1.0 / 3) * (3 * -0.5) = -20!
	eloGame := buildCustomGame(t, DefaultRulesForMode(ModeClassic), 4, [][]string{
		{"R_2_1"},
		{"B_1_1"},
		{"G_5_1", "G_6_1"},
		{"Y_D2_1", "W_WILD_1"},
	}, "R_1_1", nil, nil)
	if err := eloGame.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "R_2_1"}); err != nil {
		t.Fatalf("elo win: %v", err)
	}
	if len(eloGame.FinalStandings) != 4 {
		t.Fatalf("expected 4 standings, got %d", len(eloGame.FinalStandings))
	}
	if eloGame.FinalStandings[0].EloDelta != 20 || eloGame.FinalStandings[3].EloDelta != -20 {
		t.Fatalf("unexpected pairwise ELO deltas: rank1=%d rank4=%d (want +20/-20)",
			eloGame.FinalStandings[0].EloDelta, eloGame.FinalStandings[3].EloDelta)
	}
}

func TestProjectionStrictZeroLeak(t *testing.T) {
	g, err := NewGame(NewGameConfig{
		MatchID: "proj-1", RoomCode: "PRJ001",
		Rules:   DefaultRulesForMode(ModeNoMercy),
		Seed:    777,
		Players: makeTestPlayers(3, false),
	})
	if err != nil {
		t.Fatalf("NewGame: %v", err)
	}

	p1View := g.ProjectForViewer("p1")
	if len(p1View.Players[0].Hand) != len(g.Players[0].Hand) {
		t.Fatalf("p1 should see own hand (%d), got %d", len(g.Players[0].Hand), len(p1View.Players[0].Hand))
	}
	if len(p1View.Players[1].Hand) != 0 || len(p1View.Players[2].Hand) != 0 {
		t.Fatalf("p1 view leaked opponent hands: p2=%d p3=%d", len(p1View.Players[1].Hand), len(p1View.Players[2].Hand))
	}
	if p1View.Players[1].CardCount != len(g.Players[1].Hand) || p1View.DrawPileCount != len(g.DrawPile) {
		t.Fatalf("projection counts mismatch")
	}

	specView := g.ProjectForViewer("")
	for i, pl := range specView.Players {
		if len(pl.Hand) != 0 {
			t.Fatalf("spectator view leaked seat %d hand (%d cards)", i, len(pl.Hand))
		}
	}

	// Verify ActionLog uses human-readable Vietnamese card names (never raw deck IDs like R_8_2 / W_WILD_3)
	// and LastCallout + safe PendingWild projection populate cleanly.
	gw := buildCustomGame(t, DefaultRulesForMode(ModeClassic), 2, [][]string{
		{"W_WILD_3", "R_8_2"},
		{"Y_8_2", "B_2_1"},
	}, "R_1_1", nil, nil)
	if err := gw.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "W_WILD_3"}); err != nil {
		t.Fatalf("play two-step wild: %v", err)
	}
	v1 := gw.ProjectForViewer("p1")
	if v1.Phase != PhaseAwaitingColor || v1.PendingWildActorID != "p1" || v1.PendingWild == nil || v1.PendingWild.ActorID != "p1" || v1.PendingWild.Context != "play" {
		t.Fatalf("expected safe PendingWild projection for awaiting_color, got actor=%q pw=%+v", v1.PendingWildActorID, v1.PendingWild)
	}
	if v1.LastCallout == nil || v1.LastCallout.Kind != "wild" || v1.LastCallout.Label == "" {
		t.Fatalf("expected LastCallout on Wild play, got %+v", v1.LastCallout)
	}
	for _, entry := range v1.ActionLog {
		if strings.Contains(entry.Text, "W_WILD_3") || strings.Contains(entry.Text, "R_1_1") {
			t.Fatalf("ActionLog leaked raw card ID in text: %q", entry.Text)
		}
	}
	if FormatCardNameVi(Card{Color: ColorYellow, Code: Code8}) != "Vàng 8" || FormatCardNameVi(Card{Color: ColorWild, Code: CodeWD6}) != "Wild +6" {
		t.Fatalf("unexpected FormatCardNameVi formatting")
	}
}

// TestFuzz1000MatchesConservationAndTermination runs 1,050 randomized full AI matches
// across classic, party (random toggles), and no_mercy (2, 3, and 4 players), asserting
// AFTER EVERY SINGLE ACTION strict 108/168 card conservation, zero duplicate IDs,
// valid activeColor, and finite match completion.
func TestFuzz1000MatchesConservationAndTermination(t *testing.T) {
	const totalMatches = 1050
	modes := []Mode{ModeClassic, ModeParty, ModeNoMercy}
	playerCounts := []int{2, 3, 4}

	totalSteps := 0
	mercyKOs := 0
	stalemates := 0
	challenges := 0

	for m := 0; m < totalMatches; m++ {
		mode := modes[m%len(modes)]
		np := playerCounts[(m/len(modes))%len(playerCounts)]
		rules := DefaultRulesForMode(mode)
		if mode == ModeParty {
			// Exercise all combinations of the 7 Party toggles across the fuzz corpus!
			rules.StackDraw2 = (m & 1) != 0
			rules.StackDraw4 = (m & 2) != 0
			rules.SevenZeroSwap = (m & 4) != 0
			rules.JumpIn = (m & 8) != 0
			rules.DrawUntilPlayable = (m & 16) != 0
			rules.Wild4Challenge = (m & 32) != 0
			rules.ForcePlay = (m & 64) != 0
		}
		// Include multi-round targetScore=200 matches in ~5% of the corpus!
		if m%20 == 0 {
			rules.TargetScore = 200
		}

		simNow := int64(1_000_000)
		g, err := NewGame(NewGameConfig{
			MatchID:  fmt.Sprintf("fuzz-%d", m),
			RoomCode: fmt.Sprintf("FZ%04d", m),
			Rules:    rules,
			Seed:     int64(m*7919 + 1337),
			Players:  makeTestPlayers(np, true),
			NowMs:    func() int64 { return simNow },
		})
		if err != nil {
			t.Fatalf("fuzz match %d NewGame failed: %v", m, err)
		}
		assertCardConservation(t, g, fmt.Sprintf("m%d_init", m))

		const maxStepsPerMatch = 4500
		step := 0
		for g.Phase != PhaseMatchOver && step < maxStepsPerMatch {
			simNow += 700 // Advance simulated clock so 1200ms UNO catch window opens naturally
			acted, stepErr := g.StepAI()
			if stepErr != nil {
				t.Fatalf("fuzz match %d (mode=%s np=%d step=%d phase=%s) StepAI error: %v",
					m, mode, np, step, g.Phase, stepErr)
			}
			if !acted {
				t.Fatalf("fuzz match %d (mode=%s np=%d step=%d phase=%s) stalled with acted=false",
					m, mode, np, step, g.Phase)
			}
			step++
			totalSteps++
			assertCardConservation(t, g, fmt.Sprintf("m%d_s%d", m, step))
			if g.LastChallengeResult != nil {
				challenges++
			}
		}

		if g.Phase != PhaseMatchOver {
			t.Fatalf("fuzz match %d (mode=%s np=%d rules=%+v) did not terminate within %d steps (phase=%s round=%d)",
				m, mode, np, rules, maxStepsPerMatch, g.Phase, g.RoundNumber)
		}
		if g.MatchWinnerID == "" || len(g.FinalStandings) != np {
			t.Fatalf("fuzz match %d missing winner/standings: winner=%q standings=%d", m, g.MatchWinnerID, len(g.FinalStandings))
		}
		if strings.Contains(g.RoundEndReason, "mercy") {
			mercyKOs++
		}
		if g.RoundEndReason == "stalemate" {
			stalemates++
		}
	}

	t.Logf("100%% PASS: %d randomized full AI matches (%d total action steps, %d mercy KOs, %d stalemates, %d challenge frames) with ZERO card conservation violations!",
		totalMatches, totalSteps, mercyKOs, stalemates, challenges)
}
