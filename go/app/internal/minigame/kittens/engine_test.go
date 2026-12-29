package kittens

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

func intPtr(v int) *int { return &v }

func makeTestPlayers(n int, allAI bool) []PlayerConfig {
	out := make([]PlayerConfig, n)
	diffs := []AIDifficulty{AIEasy, AIMedium, AIHard}
	for i := 0; i < n; i++ {
		pt := PlayerTypeUser
		if allAI {
			pt = PlayerTypeBot
		}
		out[i] = PlayerConfig{
			ID:           fmt.Sprintf("p%d", i+1),
			PlayerType:   pt,
			DisplayName:  fmt.Sprintf("Người Chơi %d", i+1),
			AvatarID:     OrderedAvatarIDs[i%len(OrderedAvatarIDs)],
			IsAI:         allAI,
			AIDifficulty: diffs[i%len(diffs)],
			CurrentELO:   1200,
		}
	}
	return out
}

func passAllNope(t *testing.T, g *GameState) {
	t.Helper()
	for i := range g.Players {
		if g.Phase != PhaseNopeWindow || g.PendingAction == nil {
			return
		}
		p := &g.Players[i]
		if !p.Alive || p.ID == g.PendingAction.LastActorID {
			continue
		}
		if err := g.ApplyAction(p.ID, ActionPayload{Action: ActionPassNope}); err != nil {
			t.Fatalf("pass_nope for %s: %v", p.ID, err)
		}
	}
}

func newControlledGame(t *testing.T, mode Mode, hands [][]Card, drawPile []Card, discard []Card) *GameState {
	t.Helper()
	players := make([]PlayerState, len(hands))
	total := len(drawPile) + len(discard)
	for i, h := range hands {
		total += len(h)
		cp := make([]Card, len(h))
		copy(cp, h)
		players[i] = PlayerState{
			ID:          fmt.Sprintf("p%d", i+1),
			SeatIndex:   i,
			PlayerType:  PlayerTypeUser,
			DisplayName: fmt.Sprintf("Mèo %d", i+1),
			AvatarID:    OrderedAvatarIDs[i%len(OrderedAvatarIDs)],
			Hand:        cp,
			Alive:       true,
			InitialELO:  1200,
		}
	}
	var clock int64 = 1_700_000_000_000
	dp := make([]Card, len(drawPile))
	copy(dp, drawPile)
	dc := make([]Card, len(discard))
	copy(dc, discard)
	return &GameState{
		MatchID:            "test-match",
		RoomCode:           "KT0001",
		Mode:               mode,
		TableTheme:         DefaultTableThemeForMode(mode),
		TurnTimeoutSec:     20,
		NopeWindowMs:       4000,
		TotalDeckSize:      total,
		Phase:              PhaseWaitingTurn,
		TurnNumber:         1,
		Direction:          1,
		CurrentPlayerIndex: 0,
		TurnsRemaining:     1,
		Players:            players,
		DrawPile:           dp,
		DiscardPile:        dc,
		ActionLog:          []ActionLogEntry{},
		RNG:                NewRNG(42),
		NowMsFn:            func() int64 { return clock },
	}
}

func TestNewGameDeckCountsAndConservationAllModes(t *testing.T) {
	modes := []Mode{ModeClassic, ModeImploding, ModeChaos}
	for _, m := range modes {
		for n := MinPlayers; n <= MaxPlayers; n++ {
			g, err := NewGame(NewGameConfig{
				MatchID:  "m1",
				RoomCode: "ROOM01",
				Mode:     m,
				Seed:     int64(n*100 + len(m)),
				Players:  makeTestPlayers(n, false),
			})
			if err != nil {
				t.Fatalf("NewGame(%s, %d): %v", m, n, err)
			}
			if g.TotalDeckSize != ExpectedDeckSize(m, n) {
				t.Fatalf("mode=%s n=%d totalDeck=%d want=%d", m, n, g.TotalDeckSize, ExpectedDeckSize(m, n))
			}
			for i, p := range g.Players {
				if len(p.Hand) != 8 {
					t.Fatalf("mode=%s n=%d p%d hand=%d want 8", m, n, i, len(p.Hand))
				}
				if !g.playerHasCode(i, CodeDefuse) {
					t.Fatalf("mode=%s n=%d p%d missing starting defuse", m, n, i)
				}
			}
			if err := g.AssertConservation(); err != nil {
				t.Fatalf("mode=%s n=%d conservation: %v", m, n, err)
			}
		}
	}
}

func TestNopeYupNopeChainAndEarlyResolveGuard(t *testing.T) {
	now := int64(10000)
	g := newControlledGame(t, ModeClassic,
		[][]Card{
			{MakeCard(CodeAttack, 1), MakeCard(CodeNope, 1)},
			{MakeCard(CodeNope, 2), MakeCard(CodeNope, 3)},
		},
		[]Card{MakeCard(CodeTacocat, 1), MakeCard(CodeExplodingKitten, 1)},
		nil,
	)
	g.NowMsFn = func() int64 { return now }

	// P1 plays Attack -> enters nope_window.
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "attack_1"}); err != nil {
		t.Fatalf("play attack: %v", err)
	}
	if g.Phase != PhaseNopeWindow {
		t.Fatalf("phase = %s, want nope_window", g.Phase)
	}
	// Early resolve_nope before deadline must fail.
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionResolveNope}); !errors.Is(err, ErrNopeWindowActive) {
		t.Fatalf("expected ErrNopeWindowActive, got %v", err)
	}
	// P1 cannot Nope own live action.
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayNope}); !errors.Is(err, ErrCannotNope) {
		t.Fatalf("expected ErrCannotNope for self-nope, got %v", err)
	}

	// 1. P2 plays NOPE (count=1, odd -> cancelled if resolved now).
	if err := g.ApplyAction("p2", ActionPayload{Action: ActionPlayNope}); err != nil {
		t.Fatalf("p2 nope: %v", err)
	}
	if g.PendingAction.NopeCount != 1 || g.LastCallout.Label != "NOPE!" {
		t.Fatalf("unexpected nope state: %+v callout=%+v", g.PendingAction, g.LastCallout)
	}

	// 2. P1 plays YUP (count=2, even -> restored!).
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayNope}); err != nil {
		t.Fatalf("p1 yup: %v", err)
	}
	if g.PendingAction.NopeCount != 2 || g.LastCallout.Label != "YUP!" {
		t.Fatalf("unexpected yup state: %+v callout=%+v", g.PendingAction, g.LastCallout)
	}

	// 3. P2 plays NOPE again (count=3, odd -> cancelled!).
	if err := g.ApplyAction("p2", ActionPayload{Action: ActionPlayNope}); err != nil {
		t.Fatalf("p2 second nope: %v", err)
	}
	if g.PendingAction.NopeCount != 3 {
		t.Fatalf("nopeCount = %d, want 3", g.PendingAction.NopeCount)
	}

	// P1 passes -> resolves immediately as CANCELLED!
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPassNope}); err != nil {
		t.Fatalf("p1 pass_nope: %v", err)
	}
	if g.Phase != PhaseWaitingTurn || g.CurrentPlayerIndex != 0 || g.TurnsRemaining != 1 {
		t.Fatalf("cancelled attack should keep P1 turn (1): phase=%s cur=%d turns=%d", g.Phase, g.CurrentPlayerIndex, g.TurnsRemaining)
	}
	if err := g.AssertConservation(); err != nil {
		t.Fatalf("conservation: %v", err)
	}
}

func TestAttackStackingSuperSkipReverseTargetedAttack(t *testing.T) {
	g := newControlledGame(t, ModeChaos,
		[][]Card{
			{MakeCard(CodeAttack, 1)},
			{MakeCard(CodeTargetedAttack, 1)},
			{MakeCard(CodeSkip, 1), MakeCard(CodeReverse, 1), MakeCard(CodeSuperSkip, 1)},
		},
		[]Card{MakeCard(CodeTacocat, 1), MakeCard(CodeTacocat, 2), MakeCard(CodeExplodingKitten, 1)},
		nil,
	)

	// P1 plays Attack -> P2 gets 2 turns.
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "attack_1"}); err != nil {
		t.Fatalf("p1 attack: %v", err)
	}
	passAllNope(t, g)
	if g.CurrentPlayerIndex != 1 || g.TurnsRemaining != 2 || !g.UnderAttack {
		t.Fatalf("after P1 attack: cur=%d turns=%d underAttack=%v", g.CurrentPlayerIndex, g.TurnsRemaining, g.UnderAttack)
	}

	// P2 plays Targeted Attack on P3 -> stacks to 2 + 2 = 4 turns!
	if err := g.ApplyAction("p2", ActionPayload{Action: ActionPlayCard, CardID: "targeted_attack_1", TargetPlayerID: "p3"}); err != nil {
		t.Fatalf("p2 targeted_attack: %v", err)
	}
	passAllNope(t, g)
	if g.CurrentPlayerIndex != 2 || g.TurnsRemaining != 4 {
		t.Fatalf("after P2 targeted attack: cur=%d turns=%d", g.CurrentPlayerIndex, g.TurnsRemaining)
	}

	// P3 plays Skip -> 3 turns remaining.
	if err := g.ApplyAction("p3", ActionPayload{Action: ActionPlayCard, CardID: "skip_1"}); err != nil {
		t.Fatalf("p3 skip: %v", err)
	}
	passAllNope(t, g)
	if g.CurrentPlayerIndex != 2 || g.TurnsRemaining != 3 {
		t.Fatalf("after P3 skip: cur=%d turns=%d", g.CurrentPlayerIndex, g.TurnsRemaining)
	}

	// P3 plays Reverse -> flips direction (-1) and reduces to 2 turns remaining.
	if err := g.ApplyAction("p3", ActionPayload{Action: ActionPlayCard, CardID: "reverse_1"}); err != nil {
		t.Fatalf("p3 reverse: %v", err)
	}
	passAllNope(t, g)
	if g.Direction != -1 || g.CurrentPlayerIndex != 2 || g.TurnsRemaining != 2 {
		t.Fatalf("after P3 reverse: dir=%d cur=%d turns=%d", g.Direction, g.CurrentPlayerIndex, g.TurnsRemaining)
	}

	// P3 plays Super Skip -> ends ALL remaining turns and advances in direction -1 (P3 -> P2)!
	if err := g.ApplyAction("p3", ActionPayload{Action: ActionPlayCard, CardID: "super_skip_1"}); err != nil {
		t.Fatalf("p3 super_skip: %v", err)
	}
	passAllNope(t, g)
	if g.CurrentPlayerIndex != 1 || g.TurnsRemaining != 1 || g.UnderAttack {
		t.Fatalf("after P3 super_skip: cur=%d turns=%d underAttack=%v", g.CurrentPlayerIndex, g.TurnsRemaining, g.UnderAttack)
	}
	if err := g.AssertConservation(); err != nil {
		t.Fatalf("conservation: %v", err)
	}
}

func TestDefuseSecretPlacementAndZeroLeakProjection(t *testing.T) {
	g := newControlledGame(t, ModeClassic,
		[][]Card{
			{MakeCard(CodeDefuse, 1), MakeCard(CodeTacocat, 1)},
			{MakeCard(CodeDefuse, 2), MakeCard(CodeNope, 1)},
		},
		[]Card{MakeCard(CodeExplodingKitten, 1), MakeCard(CodeCatermelon, 1), MakeCard(CodeBeardCat, 1)},
		nil,
	)

	// P1 draws Exploding Kitten -> auto-Defuses immediately (NEVER enters nope_window!).
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionDrawCard}); err != nil {
		t.Fatalf("draw bomb: %v", err)
	}
	if g.Phase != PhaseAwaitingDefusePlace {
		t.Fatalf("phase = %s, want awaiting_defuse_place", g.Phase)
	}
	if g.PendingBombCard == nil || g.PendingBombActorID != "p1" || g.Players[0].DefusesUsed != 1 {
		t.Fatalf("unexpected defuse state")
	}

	// Out-of-bounds index must fail.
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlaceBomb, InsertIndex: intPtr(99)}); !errors.Is(err, ErrInvalidIndex) {
		t.Fatalf("expected ErrInvalidIndex, got %v", err)
	}

	// Place secretly at index 1.
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlaceBomb, InsertIndex: intPtr(1)}); err != nil {
		t.Fatalf("place_bomb: %v", err)
	}
	if g.DrawPile[1].Code != CodeExplodingKitten || g.CurrentPlayerIndex != 1 {
		t.Fatalf("bomb not at index 1 or turn not passed: draw=%+v cur=%d", g.DrawPile, g.CurrentPlayerIndex)
	}

	// Verify projection for P2 leaks ZERO insertIndex and ZERO P1 hand cards.
	p2Proj := g.ProjectForViewer("p2")
	raw, _ := json.Marshal(p2Proj)
	wire := string(raw)
	if strings.Contains(wire, "tacocat_1") || strings.Contains(wire, "catermelon_1") || strings.Contains(wire, "insertIndex") {
		t.Fatalf("zero-leak violation in P2 projection: %s", wire)
	}
	if err := g.AssertConservation(); err != nil {
		t.Fatalf("conservation: %v", err)
	}
}

func TestImplodingKittenTwoPhaseFaceUpUnavoidableKO(t *testing.T) {
	ik := MakeCard(CodeImplodingKitten, 1)
	ik.FaceUp = false
	g := newControlledGame(t, ModeChaos,
		[][]Card{
			{MakeCard(CodeDefuse, 1)},
			{MakeCard(CodeDefuse, 2), MakeCard(CodeStreakingKitten, 1)},
		},
		[]Card{ik, MakeCard(CodeTacocat, 1), MakeCard(CodeBeardCat, 1)},
		nil,
	)

	// Phase 1: P1 draws face-down Imploding Kitten -> flips faceUp=true, awaiting_imploding_place.
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionDrawCard}); err != nil {
		t.Fatalf("draw face-down imploding: %v", err)
	}
	if g.Phase != PhaseAwaitingImplodingPlace || !g.PendingBombCard.FaceUp {
		t.Fatalf("expected awaiting_imploding_place with FaceUp=true, got phase=%s card=%+v", g.Phase, g.PendingBombCard)
	}

	// P1 puts face-up Imploding Kitten at index 0 (top of DrawPile)!
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlaceImploding, InsertIndex: intPtr(0)}); err != nil {
		t.Fatalf("place_imploding: %v", err)
	}
	// Now topCardPublic MUST expose face-up Imploding Kitten to ALL viewers!
	proj := g.ProjectForViewer("p2")
	if proj.TopCardPublic == nil || proj.TopCardPublic.Code != CodeImplodingKitten || !proj.TopCardPublic.FaceUp {
		t.Fatalf("expected TopCardPublic to expose face-up imploding_kitten, got %+v", proj.TopCardPublic)
	}

	// Phase 2: P2 (holding BOTH Defuse AND Streaking Kitten!) draws face-up Imploding Kitten -> INSTANT KO!
	if err := g.ApplyAction("p2", ActionPayload{Action: ActionDrawCard}); err != nil {
		t.Fatalf("p2 draw face-up imploding: %v", err)
	}
	if g.Phase != PhaseMatchOver || g.WinnerID != "p1" || !g.Players[1].Eliminated || g.Players[1].EliminatedBy != "imploding_kitten" {
		t.Fatalf("expected instant unavoidable imploding KO for P2: phase=%s winner=%s p2=%+v", g.Phase, g.WinnerID, g.Players[1])
	}
	if err := g.AssertConservation(); err != nil {
		t.Fatalf("conservation: %v", err)
	}
}

func TestStreakingKittenHoldTheftAndLossExplosion(t *testing.T) {
	// Subtest A: Hold 1 Exploding Kitten safely, then thief steals the bomb via Pair combo!
	g := newControlledGame(t, ModeChaos,
		[][]Card{
			{MakeCard(CodeStreakingKitten, 1)},
			{MakeCard(CodeTacocat, 1), MakeCard(CodeFeralCat, 1)}, // No Defuse!
		},
		[]Card{MakeCard(CodeExplodingKitten, 1), MakeCard(CodeCatermelon, 1)},
		nil,
	)

	// P1 draws Exploding Kitten while holding Streaking Kitten -> safely kept in hand!
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionDrawCard}); err != nil {
		t.Fatalf("p1 draw with streaking: %v", err)
	}
	if !g.Players[0].Alive || !g.playerHasCode(0, CodeExplodingKitten) || g.CurrentPlayerIndex != 1 {
		t.Fatalf("p1 should safely hold exploding_kitten: alive=%v hand=%+v", g.Players[0].Alive, g.Players[0].Hand)
	}
	// Make P1 hold ONLY the bomb so P2's Pair combo deterministically steals it, OR test via Triple combo!
	g2 := newControlledGame(t, ModeChaos,
		[][]Card{
			{MakeCard(CodeStreakingKitten, 1), MakeCard(CodeExplodingKitten, 1)},
			{MakeCard(CodeTacocat, 1), MakeCard(CodeTacocat, 2), MakeCard(CodeFeralCat, 1)}, // P2 has no Defuse!
		},
		[]Card{MakeCard(CodeCatermelon, 1)},
		nil,
	)
	g2.CurrentPlayerIndex = 1
	// P2 uses Triple combo requesting exploding_kitten -> P2 receives bomb without Defuse -> P2 EXPLODES!
	if err := g2.ApplyAction("p2", ActionPayload{
		Action:         ActionPlayCombo,
		ComboKind:      ComboTriple,
		CardIDs:        []string{"tacocat_1", "tacocat_2", "feral_cat_1"},
		TargetPlayerID: "p1",
		RequestedCode:  CodeExplodingKitten,
	}); err != nil {
		t.Fatalf("p2 triple steal bomb: %v", err)
	}
	passAllNope(t, g2)
	if g2.Phase != PhaseMatchOver || g2.WinnerID != "p1" || !g2.Players[1].Eliminated {
		t.Fatalf("thief stealing bomb without defuse must explode: phase=%s winner=%s", g2.Phase, g2.WinnerID)
	}
	if err := g2.AssertConservation(); err != nil {
		t.Fatalf("g2 conservation: %v", err)
	}

	// Subtest B: P2 steals P1's streaking_kitten via Triple combo while P1 holds exploding_kitten + defuse -> P1 must Defuse!
	g3 := newControlledGame(t, ModeChaos,
		[][]Card{
			{MakeCard(CodeStreakingKitten, 1), MakeCard(CodeExplodingKitten, 1), MakeCard(CodeDefuse, 1)},
			{MakeCard(CodeBeardCat, 1), MakeCard(CodeBeardCat, 2), MakeCard(CodeFeralCat, 1)},
		},
		[]Card{MakeCard(CodeCatermelon, 1)},
		nil,
	)
	g3.CurrentPlayerIndex = 1
	if err := g3.ApplyAction("p2", ActionPayload{
		Action:         ActionPlayCombo,
		ComboKind:      ComboTriple,
		CardIDs:        []string{"beard_cat_1", "beard_cat_2", "feral_cat_1"},
		TargetPlayerID: "p1",
		RequestedCode:  CodeStreakingKitten,
	}); err != nil {
		t.Fatalf("p2 steal streaking: %v", err)
	}
	passAllNope(t, g3)
	if g3.Phase != PhaseAwaitingDefusePlace || g3.PendingBombActorID != "p1" {
		t.Fatalf("victim losing streaking_kitten must enter awaiting_defuse_place for p1: phase=%s actor=%s", g3.Phase, g3.PendingBombActorID)
	}
	// P1 places defused bomb back -> turn stays with P2 (since bomb was triggered mid-P2's turn)!
	if err := g3.ApplyAction("p1", ActionPayload{Action: ActionPlaceBomb, InsertIndex: intPtr(0)}); err != nil {
		t.Fatalf("p1 place_bomb: %v", err)
	}
	if g3.Phase != PhaseWaitingTurn || g3.CurrentPlayerIndex != 1 {
		t.Fatalf("after mid-turn defuse, turn should remain P2: phase=%s cur=%d", g3.Phase, g3.CurrentPlayerIndex)
	}
	if err := g3.AssertConservation(); err != nil {
		t.Fatalf("g3 conservation: %v", err)
	}
}

func TestAllCombosAlterFutureBuryCatomicDrawBottomSwapAndBlindCurse(t *testing.T) {
	// 1. Alter Future exact permutation validation + See Future + Swap + Draw Bottom + Catomic Bomb + Bury + Curse + 5-combo!
	g := newControlledGame(t, ModeChaos,
		[][]Card{
			{
				MakeCard(CodeSeeFuture, 1),
				MakeCard(CodeAlterFuture, 1),
				MakeCard(CodeSwapTopBottom, 1),
				MakeCard(CodeCurseCatButt, 1),
				MakeCard(CodeFavor, 1),
				MakeCard(CodeTacocat, 1),
				MakeCard(CodeCatermelon, 1),
				MakeCard(CodeHairyPotato, 1),
				MakeCard(CodeBeardCat, 1),
				MakeCard(CodeRainbowRalph, 1),
			},
			{
				MakeCard(CodeBury, 1),
				MakeCard(CodeDrawBottom, 1),
				MakeCard(CodeCatomicBomb, 1),
				MakeCard(CodeSkip, 1),
				MakeCard(CodeDefuse, 2),
			},
		},
		[]Card{
			MakeCard(CodeShuffle, 1),
			MakeCard(CodeExplodingKitten, 1),
			MakeCard(CodeAttack, 1),
			MakeCard(CodeReverse, 1),
		},
		[]Card{MakeCard(CodeDefuse, 1), MakeCard(CodeExplodingKitten, 2)},
	)

	// See Future: visible ONLY to P1!
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "see_future_1"}); err != nil {
		t.Fatalf("see_future: %v", err)
	}
	passAllNope(t, g)
	p1Proj := g.ProjectForViewer("p1")
	p2Proj := g.ProjectForViewer("p2")
	if len(p1Proj.PrivatePeekCards) != 3 || len(p2Proj.PrivatePeekCards) != 0 {
		t.Fatalf("privatePeekCards leak! p1=%d p2=%d", len(p1Proj.PrivatePeekCards), len(p2Proj.PrivatePeekCards))
	}

	// Alter Future: reject invalid permutation, accept valid permutation!
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "alter_future_1"}); err != nil {
		t.Fatalf("alter_future: %v", err)
	}
	passAllNope(t, g)
	if g.Phase != PhaseAwaitingAlterFuture {
		t.Fatalf("expected awaiting_alter_future, got %s", g.Phase)
	}
	if err := g.ApplyAction("p1", ActionPayload{
		Action:         ActionCommitAlterFuture,
		OrderedCardIDs: []string{"shuffle_1", "shuffle_1", "attack_1"},
	}); !errors.Is(err, ErrInvalidOrder) {
		t.Fatalf("expected ErrInvalidOrder on duplicate IDs, got %v", err)
	}
	if err := g.ApplyAction("p1", ActionPayload{
		Action:         ActionCommitAlterFuture,
		OrderedCardIDs: []string{"attack_1", "shuffle_1", "exploding_kitten_1"},
	}); err != nil {
		t.Fatalf("commit_alter_future: %v", err)
	}
	if g.DrawPile[0].ID != "attack_1" || g.DrawPile[2].ID != "exploding_kitten_1" {
		t.Fatalf("alter_future did not reorder top 3: %+v", g.DrawPile[:3])
	}
	if afterAlter := g.ProjectForViewer("p1"); len(afterAlter.PrivatePeekCards) != 0 {
		t.Fatalf("commit_alter_future must clear PrivatePeekCards, got %+v", afterAlter.PrivatePeekCards)
	}

	// 5-Card Combo: reject hazard pick, accept non-hazard Defuse from discard!
	fiveIDs := []string{"tacocat_1", "catermelon_1", "hairy_potato_1", "beard_cat_1", "rainbow_ralph_1"}
	if err := g.ApplyAction("p1", ActionPayload{
		Action:        ActionPlayCombo,
		ComboKind:     ComboFive,
		CardIDs:       fiveIDs,
		DiscardCardID: "exploding_kitten_2",
	}); !errors.Is(err, ErrInvalidCombo) {
		t.Fatalf("expected ErrInvalidCombo for hazard discard pick, got %v", err)
	}
	if err := g.ApplyAction("p1", ActionPayload{
		Action:        ActionPlayCombo,
		ComboKind:     ComboFive,
		CardIDs:       fiveIDs,
		DiscardCardID: "defuse_1",
	}); err != nil {
		t.Fatalf("five combo: %v", err)
	}
	passAllNope(t, g)
	if !g.playerHasCode(0, CodeDefuse) {
		t.Fatalf("p1 should have recovered defuse_1 from discardPile")
	}

	// Swap Top & Bottom: swaps attack_1 and reverse_1!
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "swap_top_bottom_1"}); err != nil {
		t.Fatalf("swap_top_bottom: %v", err)
	}
	passAllNope(t, g)
	if g.DrawPile[0].ID != "reverse_1" || g.DrawPile[len(g.DrawPile)-1].ID != "attack_1" {
		t.Fatalf("swap_top_bottom failed: top=%s bottom=%s", g.DrawPile[0].ID, g.DrawPile[len(g.DrawPile)-1].ID)
	}

	// Curse of the Cat Butt on P2 -> P2's own projected hand is masked as blind_0..blind_n!
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "curse_cat_butt_1", TargetPlayerID: "p2"}); err != nil {
		t.Fatalf("curse_cat_butt: %v", err)
	}
	passAllNope(t, g)
	p2BlindProj := g.ProjectForViewer("p2")
	if !p2BlindProj.Players[1].IsBlind || p2BlindProj.Players[1].Hand[0].Code != CodeBlind || p2BlindProj.Players[1].Hand[0].ID != "blind_0" {
		t.Fatalf("blind projection failed: %+v", p2BlindProj.Players[1])
	}

	// Favor on blind P2 -> P2 gives blind_3 (skip_1)!
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "favor_1", TargetPlayerID: "p2"}); err != nil {
		t.Fatalf("favor: %v", err)
	}
	passAllNope(t, g)
	if err := g.ApplyAction("p2", ActionPayload{Action: ActionGiveFavorCard, CardID: "blind_3"}); err != nil {
		t.Fatalf("give_favor_card while blind: %v", err)
	}

	// P1 ends turn by drawing reverse_1.
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionDrawCard}); err != nil {
		t.Fatalf("p1 draw: %v", err)
	}
	// P2 is blind; drawing safe card clears blind!
	if err := g.ApplyAction("p2", ActionPayload{Action: ActionDrawCard}); err != nil {
		t.Fatalf("p2 draw to cure blind: %v", err)
	}
	if g.Players[1].IsBlind {
		t.Fatalf("safe draw must cure isBlind")
	}

	// Back to P1: P1 uses Skip to pass to P2 so we test Bury + DrawBottom + CatomicBomb on P2!
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "skip_1"}); err != nil {
		t.Fatalf("p1 skip: %v", err)
	}
	passAllNope(t, g)

	// P2 plays Catomic Bomb -> puts exploding_kitten_1 at DrawPile[0] and ends turn!
	if err := g.ApplyAction("p2", ActionPayload{Action: ActionPlayCard, CardID: "catomic_bomb_1"}); err != nil {
		t.Fatalf("p2 catomic_bomb: %v", err)
	}
	passAllNope(t, g)
	if g.DrawPile[0].Code != CodeExplodingKitten || g.CurrentPlayerIndex != 0 {
		t.Fatalf("catomic_bomb must move exploding_kitten to top and end turn: top=%+v cur=%d", g.DrawPile[0], g.CurrentPlayerIndex)
	}

	// P1 draws top bomb -> Defuses -> puts bomb at index 1 (below attack_1).
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionDrawCard}); err != nil {
		t.Fatalf("p1 draw catomic bomb: %v", err)
	}
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlaceBomb, InsertIndex: intPtr(1)}); err != nil {
		t.Fatalf("p1 place_bomb: %v", err)
	}

	// P2 plays Bury -> views non-hazard attack_1 privately (ONLY P2 sees pendingBuryCard!), buries at index 1!
	if err := g.ApplyAction("p2", ActionPayload{Action: ActionPlayCard, CardID: "bury_1"}); err != nil {
		t.Fatalf("p2 bury: %v", err)
	}
	passAllNope(t, g)
	if g.Phase != PhaseAwaitingBuryPlace {
		t.Fatalf("expected awaiting_bury_place, got %s", g.Phase)
	}
	if g.ProjectForViewer("p1").PendingBuryCard != nil || g.ProjectForViewer("p2").PendingBuryCard == nil {
		t.Fatalf("pendingBuryCard privacy violation!")
	}
	if err := g.ApplyAction("p2", ActionPayload{Action: ActionPlaceBury, InsertIndex: intPtr(1)}); err != nil {
		t.Fatalf("p2 place_bury: %v", err)
	}

	// P1 plays Draw Bottom? Give P1 turn back after P2's Bury ended P2's turn -> P1 is current!
	// P1 uses Reverse to pass back to P2, then P2 uses Draw Bottom!
	if err := g.ApplyAction("p1", ActionPayload{Action: ActionPlayCard, CardID: "reverse_1"}); err != nil {
		t.Fatalf("p1 reverse: %v", err)
	}
	passAllNope(t, g)
	if err := g.ApplyAction("p2", ActionPayload{Action: ActionPlayCard, CardID: "draw_bottom_1"}); err != nil {
		t.Fatalf("p2 draw_bottom: %v", err)
	}
	passAllNope(t, g)
	if err := g.AssertConservation(); err != nil {
		t.Fatalf("final conservation: %v", err)
	}
}

func TestPairwiseELOModeMultipliersAndRanking(t *testing.T) {
	g := newControlledGame(t, ModeChaos,
		[][]Card{{}, {}, {}},
		nil,
		nil,
	)
	g.Players[0].Alive = true
	g.Players[1].Alive = false
	g.Players[1].Eliminated = true
	g.Players[1].EliminatedOrder = 2 // second to die -> rank 2
	g.Players[2].Alive = false
	g.Players[2].Eliminated = true
	g.Players[2].EliminatedOrder = 1 // first to die -> rank 3
	g.WinnerID = "p1"

	standings := ComputeFinalStandings(g)
	if len(standings) != 3 {
		t.Fatalf("standings len = %d, want 3", len(standings))
	}
	if standings[0].PlayerID != "p1" || standings[0].FinalRank != 1 || standings[0].EloDelta <= 0 {
		t.Fatalf("unexpected rank 1: %+v", standings[0])
	}
	if standings[1].PlayerID != "p2" || standings[1].FinalRank != 2 || standings[1].EloDelta != 0 {
		t.Fatalf("unexpected rank 2: %+v", standings[1])
	}
	if standings[2].PlayerID != "p3" || standings[2].FinalRank != 3 || standings[2].EloDelta >= 0 {
		t.Fatalf("unexpected rank 3: %+v", standings[2])
	}
	if ModeELOMultiplier(ModeClassic) != 1.0 || ModeELOMultiplier(ModeImploding) != 1.1 || ModeELOMultiplier(ModeChaos) != 1.2 {
		t.Fatalf("unexpected mode ELO multipliers")
	}
}

func TestFuzz1050MatchesStrictCardConservationAndTermination(t *testing.T) {
	modes := []Mode{ModeClassic, ModeImploding, ModeChaos}
	rawCopyIDPattern := regexp.MustCompile(`\b(exploding_kitten|imploding_kitten|defuse|nope|attack|targeted_attack|skip|super_skip|reverse|favor|shuffle|see_future|alter_future|draw_bottom|swap_top_bottom|bury|catomic_bomb|curse_cat_butt|streaking_kitten|feral_cat|tacocat|catermelon|hairy_potato|beard_cat|rainbow_ralph)_[0-9]+\b`)

	totalMatches := 0
	totalSteps := 0
	totalNopes := 0
	totalDefuses := 0

	for mIdx, mode := range modes {
		for i := 0; i < 350; i++ {
			numPlayers := MinPlayers + (i % (MaxPlayers - MinPlayers + 1)) // 2..5
			seed := int64(mIdx*100000 + i*31 + numPlayers + 7)
			var clock int64 = 1_700_000_000_000

			g, err := NewGame(NewGameConfig{
				MatchID:      fmt.Sprintf("fuzz-%s-%d", mode, i),
				RoomCode:     "FZ0001",
				Mode:         mode,
				Seed:         seed,
				NopeWindowMs: 4000,
				Players:      makeTestPlayers(numPlayers, true),
				NowMs:        func() int64 { return clock },
			})
			if err != nil {
				t.Fatalf("NewGame(%s, %d): %v", mode, numPlayers, err)
			}

			steps := 0
			const maxSteps = 2500
			for g.Phase != PhaseMatchOver {
				steps++
				if steps > maxSteps {
					t.Fatalf("match %s #%d (n=%d seed=%d) exceeded %d steps (phase=%s draw=%d)",
						mode, i, numPlayers, seed, maxSteps, g.Phase, len(g.DrawPile))
				}
				acted, stepErr := g.StepAI()
				if stepErr != nil {
					t.Fatalf("match %s #%d step %d error: %v", mode, i, steps, stepErr)
				}
				if !acted {
					clock += 5000
					acted2, stepErr2 := g.StepAI()
					if stepErr2 != nil || !acted2 {
						t.Fatalf("match %s #%d stalled at step %d (phase=%s err=%v)", mode, i, steps, g.Phase, stepErr2)
					}
				}
				if err := g.AssertConservation(); err != nil {
					t.Fatalf("match %s #%d step %d conservation failed: %v", mode, i, steps, err)
				}
			}

			if g.WinnerID == "" || len(g.FinalStandings) != numPlayers {
				t.Fatalf("match %s #%d invalid finish: winner=%q standings=%d", mode, i, g.WinnerID, len(g.FinalStandings))
			}
			// Verify action logs contain zero raw copy IDs and zero em/en dashes.
			for _, entry := range g.ActionLog {
				if rawCopyIDPattern.MatchString(entry.Text) {
					t.Fatalf("raw card ID leaked in ActionLog: %q", entry.Text)
				}
				if strings.ContainsAny(entry.Text, "\u2014\u2013") {
					t.Fatalf("em/en dash found in ActionLog: %q", entry.Text)
				}
			}

			totalMatches++
			totalSteps += steps
			totalNopes += g.NopesPlayed
			totalDefuses += g.DefusesUsed
		}
	}

	if totalMatches != 1050 {
		t.Fatalf("totalMatches = %d, want 1050", totalMatches)
	}
	t.Logf("1050-match fuzz passed: matches=%d totalSteps=%d totalDefuses=%d totalNopes=%d",
		totalMatches, totalSteps, totalDefuses, totalNopes)
}
