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

func TestSanitizeGuestDisplayNameAndLeaderboardQueryNormalize(t *testing.T) {
	if got := SanitizeGuestDisplayName("  <script>An   Bình</script>\n\t "); got != "scriptAn Bình/script" {
		t.Fatalf("SanitizeGuestDisplayName = %q", got)
	}
	if got := SanitizeGuestDisplayName("   A   B   C   "); got != "A B C" {
		t.Fatalf("SanitizeGuestDisplayName collapse = %q", got)
	}
	longName := strings.Repeat("Ư", 50)
	if got := []rune(SanitizeGuestDisplayName(longName)); len(got) != MaxGuestNameRunes {
		t.Fatalf("expected truncated runes=%d, got %d", MaxGuestNameRunes, len(got))
	}

	q := LeaderboardQuery{
		Filter:   "GUEST",
		RuleMode: "ALL",
		Sort:     "PEAK_NET_WORTH",
		Limit:    999,
		Offset:   -5,
	}.Normalize()
	if q.Filter != "guest" || q.RuleMode != "all" || q.Sort != "peak_net_worth" || q.Limit != MaxLeaderboardSize || q.Offset != 0 {
		t.Fatalf("unexpected normalized query: %+v", q)
	}

	gq := GunnyLeaderboardQuery{
		Filter: "REGISTERED",
		Sort:   "PIT_KOS",
		Limit:  999,
		Offset: -2,
	}.Normalize()
	if gq.Filter != "member" || gq.Sort != "pit_kos" || gq.Limit != MaxGunnyLeaderboardSize || gq.Offset != 0 {
		t.Fatalf("unexpected normalized gunny query: %+v", gq)
	}
}

func TestPostgresGuestMatchLeaderboardAndClaimIntegration(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live PG minigame test: %v", err)
	}
	t.Cleanup(func() { pool.Close() })

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Skipf("skipping live PG minigame test (unreachable): %v", err)
	}
	var one int
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		conn.Release()
		t.Skipf("skipping live PG minigame test (ping failed): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_minigame_%d", time.Now().UnixNano())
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

	// Build a scoped pool pinned to tmpSchema via search_path so transactions hit tmpSchema.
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

	// Seed a registered user for claim test.
	var userID uuid.UUID
	if err := scopedPool.QueryRow(
		ctx,
		`INSERT INTO users (username, email, full_name, email_verified) VALUES ('pg_typhu', 'pg_typhu@test.local', 'Nguyễn Tỷ Phú', TRUE) RETURNING id`,
	).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	// 1. Create & rename guest profile.
	guest, appErr := CreateGuestProfile(ctx, scopedPool, "Khách Hà Nội")
	if appErr != nil {
		t.Fatalf("CreateGuestProfile: %v", appErr)
	}
	updated, appErr := UpdateGuestDisplayName(ctx, scopedPool, guest.ID, "Khách Hoàn Kiếm")
	if appErr != nil || updated.DisplayName != "Khách Hoàn Kiếm" {
		t.Fatalf("UpdateGuestDisplayName: (%+v, %v)", updated, appErr)
	}

	// 2. Record a completed official match with guest winner + bot opponent.
	now := time.Now().UTC()
	matchID := base.GenerateUUID()
	guestID := guest.ID
	if recErr := RecordCompletedMatch(ctx, scopedPool, MatchRecordInput{
		MatchID:          matchID,
		RoomCode:         "PG0001",
		Mode:             "solo_ai",
		RuleMode:         "official",
		BotDifficulty:    "hard",
		RulesJSON:        []byte(`{"freeParkingPot":false,"doubleGoSalary":false,"turnLimit":0}`),
		WinnerPlayerType: "guest",
		WinnerPlayerID:   &guestID,
		WinnerName:       "Khách Hoàn Kiếm",
		TotalTurns:       38,
		DurationSeconds:  420,
		CreatedAt:        now.Add(-7 * time.Minute),
		FinishedAt:       now,
		Players: []MatchPlayerInput{
			{
				PlayerType:            "guest",
				PlayerID:              &guestID,
				DisplayName:           "Khách Hoàn Kiếm",
				AvatarSeed:            guest.AvatarSeed,
				TokenID:               "dragon",
				Placement:             1,
				NetWorth:              45000,
				FinalCash:             18000,
				PropertiesOwned:       11,
				MonopoliesCount:       3,
				BankruptciesInflicted: 1,
				Score:                 72000,
				EloDelta:              26,
			},
			{
				PlayerType:  "bot",
				DisplayName: "Tỷ Phú Minh Khôi",
				TokenID:     "nonla",
				Placement:   2,
				NetWorth:    0,
				Score:       0,
			},
		},
	}); recErr != nil {
		t.Fatalf("RecordCompletedMatch: %v", recErr)
	}

	// 3. Query leaderboard, replay-idempotency, filter-aware myEntry, and guest history.
	// Replaying RecordCompletedMatch with the exact same MatchID must be a strict no-op!
	if replayErr := RecordCompletedMatch(ctx, scopedPool, MatchRecordInput{
		MatchID:          matchID,
		RoomCode:         "PG0001",
		Mode:             "solo_ai",
		RuleMode:         "official",
		BotDifficulty:    "hard",
		WinnerPlayerType: "guest",
		WinnerPlayerID:   &guestID,
		WinnerName:       "Khách Hoàn Kiếm",
		TotalTurns:       38,
		DurationSeconds:  420,
		CreatedAt:        now.Add(-7 * time.Minute),
		FinishedAt:       now,
		Players: []MatchPlayerInput{
			{PlayerType: "guest", PlayerID: &guestID, DisplayName: "Khách Hoàn Kiếm", TokenID: "dragon", Placement: 1, Score: 72000, EloDelta: 26},
		},
	}); replayErr != nil {
		t.Fatalf("replay RecordCompletedMatch: %v", replayErr)
	}
	page, appErr := QueryLeaderboard(ctx, scopedPool, LeaderboardQuery{Filter: "guest", RuleMode: "official", Sort: "elo"})
	if appErr != nil || page.Total != 1 || len(page.Entries) != 1 || page.Entries[0].ELO != 1226 || page.Entries[0].GamesPlayed != 1 {
		t.Fatalf("QueryLeaderboard guest (after idempotent replay): (%+v, %v)", page, appErr)
	}
	me, appErr := QueryMyLeaderboardEntry(ctx, scopedPool, LeaderboardQuery{Filter: "all", RuleMode: "official", Sort: "elo"}, "guest", guest.ID)
	if appErr != nil || me == nil || me.Rank != 1 {
		t.Fatalf("QueryMyLeaderboardEntry guest: (%+v, %v)", me, appErr)
	}
	// Guest must receive nil myEntry when viewing filter=registered!
	meWrongFilter, appErr := QueryMyLeaderboardEntry(ctx, scopedPool, LeaderboardQuery{Filter: "registered", RuleMode: "official", Sort: "elo"}, "guest", guest.ID)
	if appErr != nil || meWrongFilter != nil {
		t.Fatalf("expected nil myEntry for guest under filter=registered, got (%+v, %v)", meWrongFilter, appErr)
	}
	hist, appErr := QueryMatchHistory(ctx, scopedPool, "guest", guest.ID, 10, 0)
	if appErr != nil || len(hist) != 1 || hist[0].RoomCode != "PG0001" {
		t.Fatalf("QueryMatchHistory guest: (%+v, %v)", hist, appErr)
	}

	// 3b. Record a completed Gunny match for the same guest and test Gunny leaderboard + rename + atomic claim!
	gunnyMatchID := base.GenerateUUID()
	if gRecErr := RecordCompletedGunnyMatch(ctx, scopedPool, GunnyMatchRecordInput{
		MatchID:          gunnyMatchID,
		RoomCode:         "GN0001",
		Mode:             "boss_raid",
		MapID:            "gulu",
		BossID:           "gulu_king",
		BotDifficulty:    "medium",
		WinnerPlayerType: "guest",
		WinnerPlayerID:   &guestID,
		WinnerName:       "Khách Hoàn Kiếm",
		TotalTurns:       14,
		DurationSeconds:  180,
		CreatedAt:        now.Add(-3 * time.Minute),
		FinishedAt:       now,
		Players: []GunnyMatchPlayerInput{
			{
				PlayerType:  "guest",
				PlayerID:    &guestID,
				DisplayName: "Khách Hoàn Kiếm",
				AvatarSeed:  guest.AvatarSeed,
				Team:        1,
				WeaponID:    "ronglua",
				AvatarID:    "mage",
				Placement:   1,
				DamageDealt: 5820,
				Kills:       3,
				PitKOs:      1,
				BestHit:     640,
				BossKilled:  true,
				Score:       14200,
				EloDelta:    24,
				IsBot:       false,
			},
		},
	}); gRecErr != nil {
		t.Fatalf("RecordCompletedGunnyMatch: %v", gRecErr)
	}
	if _, renErr := UpdateGuestDisplayName(ctx, scopedPool, guest.ID, "Xạ Thủ Hoàn Kiếm"); renErr != nil {
		t.Fatalf("UpdateGuestDisplayName atomic: %v", renErr)
	}
	gPage, appErr := QueryGunnyLeaderboard(ctx, scopedPool, GunnyLeaderboardQuery{Filter: "guest", Sort: "boss_clears"})
	if appErr != nil || gPage.Total != 1 || gPage.Entries[0].DisplayName != "Xạ Thủ Hoàn Kiếm" || gPage.Entries[0].BossClears != 1 || gPage.Entries[0].PitKOs != 1 {
		t.Fatalf("QueryGunnyLeaderboard guest after rename: (%+v, %v)", gPage, appErr)
	}

	// 4. Claim guest session into registered user -> Monopoly + Gunny stats & history merge atomically!
	merged, appErr := ClaimGuestProfileToUser(ctx, scopedPool, guest.ID, userID, "pg_typhu", "Nguyễn Tỷ Phú", "")
	if appErr != nil || merged != 2 {
		t.Fatalf("ClaimGuestProfileToUser: merged=%d err=%v (want 2 across Monopoly+Gunny)", merged, appErr)
	}
	regPage, appErr := QueryLeaderboard(ctx, scopedPool, LeaderboardQuery{Filter: "registered", RuleMode: "official", Sort: "best_score"})
	if appErr != nil || regPage.Total != 1 || regPage.Entries[0].PlayerID != userID.String() || regPage.Entries[0].BestScore != 72000 {
		t.Fatalf("QueryLeaderboard registered after claim: (%+v, %v)", regPage, appErr)
	}
	guestPageAfter, appErr := QueryLeaderboard(ctx, scopedPool, LeaderboardQuery{Filter: "guest", RuleMode: "official", Sort: "elo"})
	if appErr != nil || guestPageAfter.Total != 0 {
		t.Fatalf("expected 0 guest leaderboard rows after claim, got %+v", guestPageAfter)
	}
	userHist, appErr := QueryMatchHistory(ctx, scopedPool, "user", userID, 10, 0)
	if appErr != nil || len(userHist) != 1 || userHist[0].MatchID != matchID.String() {
		t.Fatalf("QueryMatchHistory user after claim: (%+v, %v)", userHist, appErr)
	}
	gRegPage, appErr := QueryGunnyLeaderboard(ctx, scopedPool, GunnyLeaderboardQuery{Filter: "member", Sort: "elo"})
	if appErr != nil || gRegPage.Total != 1 || gRegPage.Entries[0].PlayerID != userID.String() || gRegPage.Entries[0].BossClears != 1 {
		t.Fatalf("QueryGunnyLeaderboard member after claim: (%+v, %v)", gRegPage, appErr)
	}
	gGuestAfter, appErr := QueryGunnyLeaderboard(ctx, scopedPool, GunnyLeaderboardQuery{Filter: "guest", Sort: "elo"})
	if appErr != nil || gGuestAfter.Total != 0 {
		t.Fatalf("expected 0 gunny guest rows after claim, got %+v", gGuestAfter)
	}
	gUserHist, appErr := QueryGunnyMatchHistory(ctx, scopedPool, "user", userID, 10, 0)
	if appErr != nil || len(gUserHist) != 1 || gUserHist[0].MatchID != gunnyMatchID.String() {
		t.Fatalf("QueryGunnyMatchHistory user after claim: (%+v, %v)", gUserHist, appErr)
	}
}
