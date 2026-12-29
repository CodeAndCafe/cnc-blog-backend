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

func TestKittensLeaderboardQueryNormalizeAndSignature(t *testing.T) {
	q := KittensLeaderboardQuery{
		Filter: "REGISTERED",
		Mode:   "CHAOS",
		Sort:   "DEFUSES",
		Search: "  meo_%bom\\1  ",
		Limit:  999,
		Offset: -5,
	}.Normalize()
	if q.Filter != "member" || q.Mode != "chaos" || q.Sort != "defuses_used" || q.Limit != MaxKittensLeaderboardSize || q.Offset != 0 {
		t.Fatalf("unexpected normalized kittens query: %+v", q)
	}
	if q.Search != `meo_%bom\1` {
		t.Fatalf("unexpected normalized search: %q", q.Search)
	}
	if sig := q.CacheSignature(); !strings.Contains(sig, "member|chaos|defuses_used|") {
		t.Fatalf("unexpected cache signature: %q", sig)
	}
}

func TestPostgresKittensMatchLeaderboardRenameAndAtomic4GameClaim(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live PG kittens test: %v", err)
	}
	t.Cleanup(func() { pool.Close() })

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Skipf("skipping live PG kittens test (unreachable): %v", err)
	}
	var one int
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		conn.Release()
		t.Skipf("skipping live PG kittens test (ping failed): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_minigame_kittens_%d", time.Now().UnixNano())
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
		`INSERT INTO users (username, email, full_name, email_verified) VALUES ('kittens_champ', 'kittens@test.local', 'Meo Dai Vuong', TRUE) RETURNING id`,
	).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	guest, appErr := CreateGuestProfile(ctx, scopedPool, "Khách Gỡ Bom")
	if appErr != nil {
		t.Fatalf("CreateGuestProfile: %v", appErr)
	}
	guestID := guest.ID
	now := time.Now().UTC()

	// Seed 1 Monopoly + 1 Gunny + 1 UNO + 1 Kittens match for this guest to prove atomic 4-game claim.
	if recErr := RecordCompletedMatch(ctx, scopedPool, MatchRecordInput{
		MatchID: base.GenerateUUID(), RoomCode: "MN0001", Mode: "solo_ai", RuleMode: "official",
		WinnerPlayerType: "guest", WinnerPlayerID: &guestID, WinnerName: guest.DisplayName,
		TotalTurns: 20, DurationSeconds: 150, CreatedAt: now.Add(-12 * time.Minute), FinishedAt: now.Add(-10 * time.Minute),
		Players: []MatchPlayerInput{{
			PlayerType: "guest", PlayerID: &guestID, DisplayName: guest.DisplayName,
			TokenID: "dragon", Placement: 1, Score: 45000, EloDelta: 18,
		}},
	}); recErr != nil {
		t.Fatalf("RecordCompletedMatch: %v", recErr)
	}

	if recErr := RecordCompletedGunnyMatch(ctx, scopedPool, GunnyMatchRecordInput{
		MatchID: base.GenerateUUID(), RoomCode: "GN0001", Mode: "solo_pvp", MapID: "bridge",
		WinnerPlayerType: "guest", WinnerPlayerID: &guestID, WinnerName: guest.DisplayName,
		TotalTurns: 12, DurationSeconds: 120, CreatedAt: now.Add(-9 * time.Minute), FinishedAt: now.Add(-7 * time.Minute),
		Players: []GunnyMatchPlayerInput{{
			PlayerType: "guest", PlayerID: &guestID, DisplayName: guest.DisplayName,
			Team: 1, WeaponID: "luudan", AvatarID: "knight", Placement: 1, Score: 9000, EloDelta: 22,
		}},
	}); recErr != nil {
		t.Fatalf("RecordCompletedGunnyMatch: %v", recErr)
	}

	if recErr := RecordCompletedUnoMatch(ctx, scopedPool, UnoMatchRecordInput{
		MatchID: base.GenerateUUID(), RoomCode: "UN0001", Mode: "classic", Status: "finished",
		RoundsPlayed: 1, TurnsPlayed: 28, WinnerPlayerType: "guest", WinnerPlayerID: &guestID, WinnerName: guest.DisplayName,
		WinningScore: 180, DurationSec: 160, StartedAt: now.Add(-6 * time.Minute), FinishedAt: now.Add(-4 * time.Minute),
		Players: []UnoMatchPlayerInput{{
			SeatIndex: 0, PlayerType: "guest", PlayerID: &guestID, DisplayName: guest.DisplayName,
			AvatarID: "fox", FinalRank: 1, FinalScore: 180, BestRoundScore: 180, EloBefore: 1200, EloAfter: 1220, EloDelta: 20,
		}},
	}); recErr != nil {
		t.Fatalf("RecordCompletedUnoMatch: %v", recErr)
	}

	kMatchID := base.GenerateUUID()
	kRec := KittensMatchRecordInput{
		MatchID: kMatchID, RoomCode: "KT0001", Mode: "chaos", Status: "finished",
		TurnsPlayed: 31, NopesPlayed: 5, DefusesUsed: 3,
		WinnerPlayerType: "guest", WinnerPlayerID: &guestID, WinnerName: guest.DisplayName,
		DurationSec: 210, StartedAt: now.Add(-3 * time.Minute), FinishedAt: now.Add(-1 * time.Minute),
		Players: []KittensMatchPlayerInput{
			{
				SeatIndex: 0, PlayerType: "guest", PlayerID: &guestID, DisplayName: guest.DisplayName,
				AvatarSeed: guest.AvatarSeed, AvatarID: "defuser", FinalRank: 1, Survived: true,
				DefusesUsed: 2, NopesPlayed: 3, CombosPlayed: 2, CardsDrawn: 11,
				EloBefore: 1200, EloAfter: 1236, EloDelta: 36,
			},
			{
				SeatIndex: 1, PlayerType: "bot", PlayerID: nil, DisplayName: "Mèo Bom Bot",
				AvatarID: "bomber", IsAI: true, AIDifficulty: "hard", FinalRank: 2, Survived: false,
				DefusesUsed: 1, NopesPlayed: 2, CombosPlayed: 1, CardsDrawn: 9,
				EliminatedBy: "imploding_kitten", EloBefore: 1450, EloAfter: 1450, EloDelta: 0,
			},
		},
	}
	if recErr := RecordCompletedKittensMatch(ctx, scopedPool, kRec); recErr != nil {
		t.Fatalf("RecordCompletedKittensMatch: %v", recErr)
	}
	// Duplicate match ID must be strictly idempotent.
	if recErr := RecordCompletedKittensMatch(ctx, scopedPool, kRec); recErr != nil {
		t.Fatalf("idempotent RecordCompletedKittensMatch: %v", recErr)
	}

	// Verify ELO lookup, rename propagation, leaderboard, and match history before claim.
	elos := LookupKittensPlayerELOs(ctx, scopedPool, []PlayerKey{{PlayerType: "guest", PlayerID: guestID}})
	if got := elos[PlayerKey{PlayerType: "guest", PlayerID: guestID}]; got != 1236 {
		t.Fatalf("LookupKittensPlayerELOs = %d, want 1236", got)
	}

	if _, updErr := UpdateGuestDisplayName(ctx, scopedPool, guestID, "Siêu Mèo Gỡ Bom"); updErr != nil {
		t.Fatalf("UpdateGuestDisplayName: %v", updErr)
	}

	lbPage, lbErr := QueryKittensLeaderboard(ctx, scopedPool, KittensLeaderboardQuery{
		Mode:   "chaos",
		Sort:   "defuses_used",
		Search: "Siêu Mèo",
	})
	if lbErr != nil || lbPage.Total != 1 || len(lbPage.Entries) != 1 {
		t.Fatalf("QueryKittensLeaderboard failed: page=%+v err=%v", lbPage, lbErr)
	}
	if lbPage.Entries[0].DisplayName != "Siêu Mèo Gỡ Bom" || lbPage.Entries[0].DefusesUsed != 2 || lbPage.Entries[0].NopesPlayed != 3 {
		t.Fatalf("unexpected kittens leaderboard row: %+v", lbPage.Entries[0])
	}

	myBefore, myErr := QueryMyKittensLeaderboardEntry(ctx, scopedPool, KittensLeaderboardQuery{Mode: "chaos", Sort: "elo"}, "guest", guestID)
	if myErr != nil || myBefore == nil || myBefore.Rank != 1 || myBefore.ChaosWins != 1 {
		t.Fatalf("QueryMyKittensLeaderboardEntry before claim: %+v err=%v", myBefore, myErr)
	}

	histBefore, histErr := QueryKittensMatchHistory(ctx, scopedPool, "guest", guestID, 10, 0)
	if histErr != nil || len(histBefore) != 1 || !histBefore[0].Won || !histBefore[0].Survived {
		t.Fatalf("QueryKittensMatchHistory before claim: %+v err=%v", histBefore, histErr)
	}

	// Atomic 4-game claim into registered user.
	merged, claimErr := ClaimGuestProfileToUser(ctx, scopedPool, guestID, userID, "kittens_champ", "Meo Dai Vuong", "https://cdn.test/cat.webp")
	if claimErr != nil {
		t.Fatalf("ClaimGuestProfileToUser: %v", claimErr)
	}
	if merged != 4 {
		t.Fatalf("ClaimGuestProfileToUser merged = %d, want 4 (Monopoly + Gunny + UNO + Kittens)", merged)
	}

	myAfter, myAfterErr := QueryMyKittensLeaderboardEntry(ctx, scopedPool, KittensLeaderboardQuery{Mode: "chaos", Filter: "member"}, "user", userID)
	if myAfterErr != nil || myAfter == nil || myAfter.EloRating != 1236 || myAfter.DefusesUsed != 2 || myAfter.CombosPlayed != 2 {
		t.Fatalf("QueryMyKittensLeaderboardEntry after claim: %+v err=%v", myAfter, myAfterErr)
	}

	histAfter, histAfterErr := QueryKittensMatchHistory(ctx, scopedPool, "user", userID, 10, 0)
	if histAfterErr != nil || len(histAfter) != 1 || histAfter[0].MatchID != kMatchID.String() {
		t.Fatalf("QueryKittensMatchHistory after claim: %+v err=%v", histAfter, histAfterErr)
	}
}
