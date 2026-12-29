package minigame

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

func TestUnoLeaderboardQueryNormalizeAndLikeEscape(t *testing.T) {
	q := UnoLeaderboardQuery{
		Filter: "REGISTERED",
		Mode:   "NOMERCY",
		Sort:   "CATCHES",
		Search: "  uno_%player\\1  ",
		Limit:  999,
		Offset: -10,
	}.Normalize()
	if q.Filter != "member" || q.Mode != "no_mercy" || q.Sort != "uno_catches" || q.Limit != MaxUnoLeaderboardSize || q.Offset != 0 {
		t.Fatalf("unexpected normalized uno query: %+v", q)
	}
	if q.Search != `uno_%player\1` {
		t.Fatalf("unexpected normalized search: %q", q.Search)
	}
	if got := escapeLikePattern(q.Search); got != `%uno\_\%player\\1%` {
		t.Fatalf("escapeLikePattern = %q", got)
	}
	if sig := q.CacheSignature(); !strings.Contains(sig, "member|no_mercy|uno_catches|") {
		t.Fatalf("unexpected cache signature: %q", sig)
	}
}

func TestPostgresUnoMatchLeaderboardRenameAndAtomic3GameClaim(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live PG uno test: %v", err)
	}
	t.Cleanup(func() { pool.Close() })

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Skipf("skipping live PG uno test (unreachable): %v", err)
	}
	var one int
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		conn.Release()
		t.Skipf("skipping live PG uno test (ping failed): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_minigame_uno_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		conn.Release()
		t.Fatalf("create schema: %v", err)
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		conn.Release()
		t.Fatalf("set search_path: %v", err)
	}
	if err := db.EnsureSchema(ctx, conn); err != nil {
		conn.Release()
		t.Fatalf("EnsureSchema: %v", err)
	}
	conn.Release()

	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	scopedPool, err := db.CreateLazyPool(ctx, dbURL+sep+"search_path="+tmpSchema)
	if err != nil {
		t.Fatalf("scoped pool: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
		scopedPool.Close()
	})

	var userID uuid.UUID
	if err := scopedPool.QueryRow(
		ctx,
		`INSERT INTO users (username, email, full_name, email_verified) VALUES ('uno_champion', 'uno_champ@test.local', 'Minh UNO', TRUE) RETURNING id`,
	).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	guest, appErr := CreateGuestProfile(ctx, scopedPool, "Khách Bài Thủ")
	if appErr != nil {
		t.Fatalf("CreateGuestProfile: %v", appErr)
	}
	guestID := guest.ID
	now := time.Now().UTC()

	// Seed 1 Monopoly + 1 Gunny + 1 UNO match for this guest.
	if recErr := RecordCompletedMatch(ctx, scopedPool, MatchRecordInput{
		MatchID: base.GenerateUUID(), RoomCode: "MN0001", Mode: "solo_ai", RuleMode: "official",
		WinnerPlayerType: "guest", WinnerPlayerID: &guestID, WinnerName: guest.DisplayName,
		TotalTurns: 25, DurationSeconds: 180, CreatedAt: now.Add(-10 * time.Minute), FinishedAt: now.Add(-7 * time.Minute),
		Players: []MatchPlayerInput{{
			PlayerType: "guest", PlayerID: &guestID, DisplayName: guest.DisplayName,
			TokenID: "dragon", Placement: 1, Score: 50000, EloDelta: 20,
		}},
	}); recErr != nil {
		t.Fatalf("RecordCompletedMatch: %v", recErr)
	}
	if gErr := RecordCompletedGunnyMatch(ctx, scopedPool, GunnyMatchRecordInput{
		MatchID: base.GenerateUUID(), RoomCode: "GN0002", Mode: "solo_pvp", MapID: "bridge",
		WinnerPlayerType: "guest", WinnerPlayerID: &guestID, WinnerName: guest.DisplayName,
		TotalTurns: 12, DurationSeconds: 120, CreatedAt: now.Add(-6 * time.Minute), FinishedAt: now.Add(-4 * time.Minute),
		Players: []GunnyMatchPlayerInput{{
			PlayerType: "guest", PlayerID: &guestID, DisplayName: guest.DisplayName,
			Team: 1, WeaponID: "luudan", AvatarID: "knight", Placement: 1, Score: 9000, EloDelta: 18,
		}},
	}); gErr != nil {
		t.Fatalf("RecordCompletedGunnyMatch: %v", gErr)
	}

	unoMatchID := base.GenerateUUID()
	unoRec := UnoMatchRecordInput{
		MatchID:          unoMatchID,
		RoomCode:         "UN0001",
		Mode:             "no_mercy",
		RulesJSON:        []byte(`{"mode":"no_mercy","mercyLimit":25}`),
		Status:           "finished",
		RoundsPlayed:     1,
		TurnsPlayed:      32,
		WinnerPlayerType: "guest",
		WinnerPlayerID:   &guestID,
		WinnerName:       guest.DisplayName,
		WinningScore:     410,
		DurationSec:      145,
		StartedAt:        now.Add(-3 * time.Minute),
		FinishedAt:       now,
		Players: []UnoMatchPlayerInput{
			{
				SeatIndex:       0,
				PlayerType:      "guest",
				PlayerID:        &guestID,
				DisplayName:     guest.DisplayName,
				AvatarSeed:      guest.AvatarSeed,
				AvatarID:        "fox",
				IsAI:            false,
				FinalRank:       1,
				FinalScore:      410,
				BestRoundScore:  410,
				CardsRemaining:  0,
				CardsPlayed:     14,
				UnoCalls:        2,
				UnoCatches:      1,
				MercyEliminated: false,
				MercyKOs:        1,
				EloBefore:       1200,
				EloAfter:        1234,
				EloDelta:        34,
			},
			{
				SeatIndex:       1,
				PlayerType:      "bot",
				DisplayName:     "Bot Cáo",
				AvatarID:        "oni",
				IsAI:            true,
				AIDifficulty:    "hard",
				FinalRank:       2,
				FinalScore:      0,
				CardsRemaining:  0,
				CardsPlayed:     9,
				MercyEliminated: true,
				EloBefore:       1450,
				EloAfter:        1450,
				EloDelta:        0,
			},
		},
	}
	if uErr := RecordCompletedUnoMatch(ctx, scopedPool, unoRec); uErr != nil {
		t.Fatalf("RecordCompletedUnoMatch: %v", uErr)
	}
	// Idempotent replay must not double-count!
	if uErr := RecordCompletedUnoMatch(ctx, scopedPool, unoRec); uErr != nil {
		t.Fatalf("RecordCompletedUnoMatch replay: %v", uErr)
	}

	// Lookup ELO & rename guest atomically across all 3 leaderboards.
	elos := LookupUnoPlayerELOs(ctx, scopedPool, []PlayerKey{{PlayerType: "guest", PlayerID: guestID}})
	if elos[PlayerKey{PlayerType: "guest", PlayerID: guestID}] != 1234 {
		t.Fatalf("LookupUnoPlayerELOs = %+v, want 1234", elos)
	}
	if _, renErr := UpdateGuestDisplayName(ctx, scopedPool, guestID, "Cao Thủ UNO"); renErr != nil {
		t.Fatalf("UpdateGuestDisplayName: %v", renErr)
	}

	// Search + mode filter + myEntry check.
	page, lbErr := QueryUnoLeaderboard(ctx, scopedPool, UnoLeaderboardQuery{
		Filter: "guest", Mode: "no_mercy", Sort: "uno_catches", Search: "Cao Thủ",
	})
	if lbErr != nil || page.Total != 1 || page.Entries[0].DisplayName != "Cao Thủ UNO" || page.Entries[0].NoMercyWins != 1 || page.Entries[0].MercyKOs != 1 || page.Entries[0].CurrentStreak != 1 {
		t.Fatalf("QueryUnoLeaderboard guest: (%+v, %v)", page, lbErr)
	}
	me, meErr := QueryMyUnoLeaderboardEntry(ctx, scopedPool, UnoLeaderboardQuery{Filter: "all", Mode: "no_mercy", Sort: "elo"}, "guest", guestID)
	if meErr != nil || me == nil || me.Rank != 1 || me.PeakElo != 1234 {
		t.Fatalf("QueryMyUnoLeaderboardEntry guest: (%+v, %v)", me, meErr)
	}

	// Claim guest into registered user -> all 3 games (Monopoly + Gunny + UNO) merge atomically!
	merged, claimErr := ClaimGuestProfileToUser(ctx, scopedPool, guestID, userID, "uno_champion", "Minh UNO", "")
	if claimErr != nil || merged != 3 {
		t.Fatalf("ClaimGuestProfileToUser 3-game merge: merged=%d err=%v, want 3", merged, claimErr)
	}

	regPage, lbErr := QueryUnoLeaderboard(ctx, scopedPool, UnoLeaderboardQuery{Filter: "member", Mode: "no_mercy", Sort: "elo"})
	if lbErr != nil || regPage.Total != 1 || regPage.Entries[0].PlayerID != userID.String() || regPage.Entries[0].UnoCatches != 1 {
		t.Fatalf("QueryUnoLeaderboard member after claim: (%+v, %v)", regPage, lbErr)
	}
	guestAfter, _ := QueryUnoLeaderboard(ctx, scopedPool, UnoLeaderboardQuery{Filter: "guest"})
	if guestAfter.Total != 0 {
		t.Fatalf("expected 0 guest uno rows after claim, got %d", guestAfter.Total)
	}
	hist, hErr := QueryUnoMatchHistory(ctx, scopedPool, "user", userID, 10, 0)
	if hErr != nil || len(hist) != 1 || hist[0].MatchID != unoMatchID.String() || !hist[0].Won || hist[0].EloDelta != 34 {
		t.Fatalf("QueryUnoMatchHistory user after claim: (%+v, %v)", hist, hErr)
	}
}
