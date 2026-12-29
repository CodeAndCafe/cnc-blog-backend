package minigame

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

// LookupKittensPlayerStats batch-fetches current ELO ratings and matches played
// from minigame_kittens_leaderboard.
func LookupKittensPlayerStats(ctx context.Context, q base.DBTX, keys []PlayerKey) map[PlayerKey]KittensPlayerStats {
	out := make(map[PlayerKey]KittensPlayerStats, len(keys))
	if q == nil || len(keys) == 0 {
		return out
	}
	ids := make([]uuid.UUID, 0, len(keys))
	for _, k := range keys {
		if k.PlayerID != uuid.Nil {
			ids = append(ids, k.PlayerID)
		}
	}
	if len(ids) == 0 {
		return out
	}
	rows, err := q.Query(
		ctx,
		`SELECT player_type, player_id, elo_rating, matches_played
		 FROM minigame_kittens_leaderboard
		 WHERE player_id = ANY($1)`,
		ids,
	)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var pt string
		var pid uuid.UUID
		var elo, played int
		if rows.Scan(&pt, &pid, &elo, &played) == nil {
			out[PlayerKey{PlayerType: pt, PlayerID: pid}] = KittensPlayerStats{
				EloRating:     elo,
				MatchesPlayed: played,
			}
		}
	}
	return out
}

// LookupKittensPlayerELOs batch-fetches current ELO ratings from minigame_kittens_leaderboard.
func LookupKittensPlayerELOs(ctx context.Context, q base.DBTX, keys []PlayerKey) map[PlayerKey]int {
	stats := LookupKittensPlayerStats(ctx, q, keys)
	out := make(map[PlayerKey]int, len(stats))
	for k, v := range stats {
		out[k] = v.EloRating
	}
	return out
}

// RecordCompletedKittensMatch persists a finished Exploding Kittens match, all player results,
// and atomically upserts minigame_kittens_leaderboard for every human (registered user or guest).
func RecordCompletedKittensMatch(ctx context.Context, pool *pgxpool.Pool, rec KittensMatchRecordInput) *apperr.AppError {
	if pool == nil {
		return nil
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return apperr.FromError(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	status := rec.Status
	if status != "aborted" {
		status = "finished"
	}

	tag, err := tx.Exec(
		ctx,
		`INSERT INTO minigame_kittens_matches (
		     id, room_code, mode, status,
		     turns_played, nopes_played, defuses_used,
		     winner_player_type, winner_player_id, winner_name,
		     duration_sec, started_at, finished_at, created_at
		 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $13)
		 ON CONFLICT (id) DO NOTHING`,
		rec.MatchID, rec.RoomCode, rec.Mode, status,
		rec.TurnsPlayed, rec.NopesPlayed, rec.DefusesUsed,
		rec.WinnerPlayerType, rec.WinnerPlayerID, rec.WinnerName,
		rec.DurationSec, rec.StartedAt.UTC(), rec.FinishedAt.UTC(),
	)
	if err != nil {
		return apperr.FromError(err)
	}
	if tag.RowsAffected() == 0 {
		if err := tx.Commit(ctx); err != nil {
			return apperr.FromError(err)
		}
		return nil
	}

	for _, pl := range rec.Players {
		if _, err := tx.Exec(
			ctx,
			`INSERT INTO minigame_kittens_match_players (
			     id, match_id, seat_index, player_type, player_id, display_name,
			     avatar_id, is_ai, ai_difficulty, final_rank, survived,
			     defuses_used, nopes_played, combos_played, cards_drawn,
			     eliminated_by, elo_before, elo_after, elo_delta, created_at
			 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)`,
			base.GenerateUUID(), rec.MatchID, pl.SeatIndex, pl.PlayerType, pl.PlayerID, pl.DisplayName,
			pl.AvatarID, pl.IsAI, pl.AIDifficulty, pl.FinalRank, pl.Survived,
			pl.DefusesUsed, pl.NopesPlayed, pl.CombosPlayed, pl.CardsDrawn,
			pl.EliminatedBy, pl.EloBefore, pl.EloAfter, pl.EloDelta, rec.FinishedAt.UTC(),
		); err != nil {
			return apperr.FromError(err)
		}

		if pl.IsAI || (pl.PlayerType != "user" && pl.PlayerType != "guest") || pl.PlayerID == nil || *pl.PlayerID == uuid.Nil {
			continue
		}

		winInc := 0
		lossInc := 1
		classicWin := 0
		implodingWin := 0
		chaosWin := 0
		if pl.FinalRank == 1 {
			winInc = 1
			lossInc = 0
			switch rec.Mode {
			case "classic":
				classicWin = 1
			case "imploding":
				implodingWin = 1
			case "chaos":
				chaosWin = 1
			}
		}

		initialELO := pl.EloAfter
		if initialELO <= 0 {
			initialELO = 1200 + pl.EloDelta
		}
		if initialELO < 100 {
			initialELO = 100
		}
		initialPeak := initialELO
		if initialPeak < 1200 {
			initialPeak = 1200
		}

		if _, err := tx.Exec(
			ctx,
			`INSERT INTO minigame_kittens_leaderboard (
			     player_type, player_id, display_name, username, avatar_seed, avatar_url,
			     elo_rating, peak_elo, matches_played, wins, losses,
			     classic_wins, imploding_wins, chaos_wins,
			     defuses_used, nopes_played, combos_played,
			     current_streak, best_streak, last_played_at, updated_at
			 ) VALUES (
			     $1, $2, $3, $4, $5, $6,
			     $7, $8, 1, $9, $10,
			     $11, $12, $13,
			     $14, $15, $16,
			     $9, $9, $17, NOW()
			 )
			 ON CONFLICT (player_type, player_id) DO UPDATE SET
			     display_name = EXCLUDED.display_name,
			     username = CASE WHEN EXCLUDED.username <> '' THEN EXCLUDED.username ELSE minigame_kittens_leaderboard.username END,
			     avatar_seed = CASE WHEN EXCLUDED.avatar_seed <> '' THEN EXCLUDED.avatar_seed ELSE minigame_kittens_leaderboard.avatar_seed END,
			     avatar_url = CASE WHEN EXCLUDED.avatar_url <> '' THEN EXCLUDED.avatar_url ELSE minigame_kittens_leaderboard.avatar_url END,
			     elo_rating = GREATEST(100, minigame_kittens_leaderboard.elo_rating + $18),
			     peak_elo = GREATEST(minigame_kittens_leaderboard.peak_elo, GREATEST(100, minigame_kittens_leaderboard.elo_rating + $18)),
			     matches_played = minigame_kittens_leaderboard.matches_played + 1,
			     wins = minigame_kittens_leaderboard.wins + EXCLUDED.wins,
			     losses = minigame_kittens_leaderboard.losses + EXCLUDED.losses,
			     classic_wins = minigame_kittens_leaderboard.classic_wins + EXCLUDED.classic_wins,
			     imploding_wins = minigame_kittens_leaderboard.imploding_wins + EXCLUDED.imploding_wins,
			     chaos_wins = minigame_kittens_leaderboard.chaos_wins + EXCLUDED.chaos_wins,
			     defuses_used = minigame_kittens_leaderboard.defuses_used + EXCLUDED.defuses_used,
			     nopes_played = minigame_kittens_leaderboard.nopes_played + EXCLUDED.nopes_played,
			     combos_played = minigame_kittens_leaderboard.combos_played + EXCLUDED.combos_played,
			     current_streak = CASE WHEN EXCLUDED.wins > 0 THEN minigame_kittens_leaderboard.current_streak + 1 ELSE 0 END,
			     best_streak = GREATEST(
			         minigame_kittens_leaderboard.best_streak,
			         CASE WHEN EXCLUDED.wins > 0 THEN minigame_kittens_leaderboard.current_streak + 1 ELSE 0 END
			     ),
			     last_played_at = EXCLUDED.last_played_at,
			     updated_at = NOW()`,
			pl.PlayerType, *pl.PlayerID, pl.DisplayName, pl.Username, pl.AvatarSeed, pl.AvatarURL,
			initialELO, initialPeak, winInc, lossInc,
			classicWin, implodingWin, chaosWin,
			pl.DefusesUsed, pl.NopesPlayed, pl.CombosPlayed,
			rec.FinishedAt.UTC(), pl.EloDelta,
		); err != nil {
			return apperr.FromError(err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return apperr.FromError(err)
	}
	return nil
}

// claimKittensGuestInTx atomically reassigns Exploding Kittens match rows and merges
// leaderboard stats inside the parent ClaimGuestProfileToUser transaction.
func claimKittensGuestInTx(
	ctx context.Context,
	tx pgx.Tx,
	guestID, userID uuid.UUID,
	username, displayName, avatarURL string,
) (int, error) {
	kTag, err := tx.Exec(
		ctx,
		`UPDATE minigame_kittens_match_players
		 SET player_type = 'user', player_id = $1, display_name = $2
		 WHERE player_type = 'guest' AND player_id = $3`,
		userID, displayName, guestID,
	)
	if err != nil {
		return 0, err
	}
	kMerged := int(kTag.RowsAffected())

	if _, err := tx.Exec(
		ctx,
		`UPDATE minigame_kittens_matches
		 SET winner_player_type = 'user', winner_player_id = $1, winner_name = $2
		 WHERE winner_player_type = 'guest' AND winner_player_id = $3`,
		userID, displayName, guestID,
	); err != nil {
		return 0, err
	}

	var (
		kELO, kPeak, kMatches, kWins, kLosses          int
		kClassic, kImploding, kChaos                   int
		kDefuses, kNopes, kCombos                      int
		kCurStreak, kBestStreak                        int
		kLastPlayed                                    time.Time
	)
	klbErr := tx.QueryRow(
		ctx,
		`SELECT elo_rating, peak_elo, matches_played, wins, losses,
		        classic_wins, imploding_wins, chaos_wins,
		        defuses_used, nopes_played, combos_played,
		        current_streak, best_streak, last_played_at
		 FROM minigame_kittens_leaderboard
		 WHERE player_type = 'guest' AND player_id = $1 FOR UPDATE`,
		guestID,
	).Scan(
		&kELO, &kPeak, &kMatches, &kWins, &kLosses,
		&kClassic, &kImploding, &kChaos,
		&kDefuses, &kNopes, &kCombos,
		&kCurStreak, &kBestStreak, &kLastPlayed,
	)
	if klbErr == nil {
		if kMerged < kMatches {
			kMerged = kMatches
		}
		_, err = tx.Exec(
			ctx,
			`INSERT INTO minigame_kittens_leaderboard (
			     player_type, player_id, display_name, username, avatar_seed, avatar_url,
			     elo_rating, peak_elo, matches_played, wins, losses,
			     classic_wins, imploding_wins, chaos_wins,
			     defuses_used, nopes_played, combos_played,
			     current_streak, best_streak, last_played_at, updated_at
			 ) VALUES (
			     'user', $1, $2, $3, '', $4,
			     $5, $6, $7, $8, $9,
			     $10, $11, $12,
			     $13, $14, $15,
			     $16, $17, $18, NOW()
			 )
			 ON CONFLICT (player_type, player_id) DO UPDATE SET
			     display_name = EXCLUDED.display_name,
			     username = EXCLUDED.username,
			     avatar_url = CASE WHEN EXCLUDED.avatar_url <> '' THEN EXCLUDED.avatar_url ELSE minigame_kittens_leaderboard.avatar_url END,
			     elo_rating = GREATEST(minigame_kittens_leaderboard.elo_rating, EXCLUDED.elo_rating),
			     peak_elo = GREATEST(minigame_kittens_leaderboard.peak_elo, EXCLUDED.peak_elo),
			     matches_played = minigame_kittens_leaderboard.matches_played + EXCLUDED.matches_played,
			     wins = minigame_kittens_leaderboard.wins + EXCLUDED.wins,
			     losses = minigame_kittens_leaderboard.losses + EXCLUDED.losses,
			     classic_wins = minigame_kittens_leaderboard.classic_wins + EXCLUDED.classic_wins,
			     imploding_wins = minigame_kittens_leaderboard.imploding_wins + EXCLUDED.imploding_wins,
			     chaos_wins = minigame_kittens_leaderboard.chaos_wins + EXCLUDED.chaos_wins,
			     defuses_used = minigame_kittens_leaderboard.defuses_used + EXCLUDED.defuses_used,
			     nopes_played = minigame_kittens_leaderboard.nopes_played + EXCLUDED.nopes_played,
			     combos_played = minigame_kittens_leaderboard.combos_played + EXCLUDED.combos_played,
			     current_streak = CASE
			         WHEN EXCLUDED.last_played_at > minigame_kittens_leaderboard.last_played_at THEN EXCLUDED.current_streak
			         ELSE minigame_kittens_leaderboard.current_streak
			     END,
			     best_streak = GREATEST(minigame_kittens_leaderboard.best_streak, EXCLUDED.best_streak),
			     last_played_at = GREATEST(minigame_kittens_leaderboard.last_played_at, EXCLUDED.last_played_at),
			     updated_at = NOW()`,
			userID, displayName, username, avatarURL,
			kELO, kPeak, kMatches, kWins, kLosses,
			kClassic, kImploding, kChaos,
			kDefuses, kNopes, kCombos,
			kCurStreak, kBestStreak, kLastPlayed,
		)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(
			ctx,
			`DELETE FROM minigame_kittens_leaderboard WHERE player_type = 'guest' AND player_id = $1`,
			guestID,
		); err != nil {
			return 0, err
		}
	} else if !errors.Is(klbErr, pgx.ErrNoRows) {
		return 0, klbErr
	}
	return kMerged, nil
}

func kittensLeaderboardWhereAndOrder(params KittensLeaderboardQuery, argStart int) (whereClause string, orderClause string, args []any) {
	whereParts := []string{"matches_played > 0"}
	switch params.Filter {
	case "member":
		whereParts = append(whereParts, "player_type = 'user'")
	case "guest":
		whereParts = append(whereParts, "player_type = 'guest'")
	}
	switch params.Mode {
	case "classic":
		whereParts = append(whereParts, "classic_wins > 0")
	case "imploding":
		whereParts = append(whereParts, "imploding_wins > 0")
	case "chaos":
		whereParts = append(whereParts, "chaos_wins > 0")
	}
	if params.Search != "" {
		whereParts = append(whereParts, fmt.Sprintf("(display_name ILIKE $%d ESCAPE '\\' OR username ILIKE $%d ESCAPE '\\')", argStart, argStart))
		args = append(args, escapeLikePattern(params.Search))
	}
	whereClause = strings.Join(whereParts, " AND ")

	switch params.Sort {
	case "wins":
		orderClause = "wins DESC, elo_rating DESC, player_id ASC"
	case "chaos_wins":
		orderClause = "chaos_wins DESC, elo_rating DESC, player_id ASC"
	case "defuses_used":
		orderClause = "defuses_used DESC, elo_rating DESC, player_id ASC"
	case "nopes_played":
		orderClause = "nopes_played DESC, elo_rating DESC, player_id ASC"
	case "best_streak":
		orderClause = "best_streak DESC, elo_rating DESC, player_id ASC"
	default:
		orderClause = "elo_rating DESC, wins DESC, player_id ASC"
	}
	return whereClause, orderClause, args
}

func scanKittensLeaderboardRow(row pgx.Row, rank int) (KittensLeaderboardEntry, error) {
	var (
		e          KittensLeaderboardEntry
		pid        uuid.UUID
		username   string
		avatarSeed string
		avatarURL  string
		lastPlayed *time.Time
	)
	err := row.Scan(
		&e.PlayerType, &pid, &e.DisplayName, &username, &avatarSeed, &avatarURL,
		&e.EloRating, &e.PeakElo, &e.MatchesPlayed, &e.Wins, &e.Losses,
		&e.ClassicWins, &e.ImplodingWins, &e.ChaosWins,
		&e.DefusesUsed, &e.NopesPlayed, &e.CombosPlayed,
		&e.CurrentStreak, &e.BestStreak, &lastPlayed,
	)
	if err != nil {
		return KittensLeaderboardEntry{}, err
	}
	e.Rank = rank
	e.PlayerID = pid.String()
	if username != "" {
		u := username
		e.Username = &u
	}
	if avatarURL != "" {
		a := avatarURL
		e.AvatarURL = &a
	}
	if avatarSeed != "" {
		s := avatarSeed
		e.AvatarSeed = &s
	}
	if lastPlayed != nil {
		formatted := base.FormatJSISO(lastPlayed.UTC())
		e.LastPlayedAt = &formatted
	}
	e.WinRate = computeWinRate(e.Wins, e.MatchesPlayed)
	return e, nil
}

// QueryKittensLeaderboard returns a paginated, filtered, mode-scoped, searchable Exploding Kittens leaderboard page.
func QueryKittensLeaderboard(ctx context.Context, q base.DBTX, rawParams KittensLeaderboardQuery) (KittensLeaderboardPage, *apperr.AppError) {
	params := rawParams.Normalize()
	page := KittensLeaderboardPage{
		Entries: []KittensLeaderboardEntry{},
		Limit:   params.Limit,
		Offset:  params.Offset,
		Filter:  params.Filter,
		Mode:    params.Mode,
		Sort:    params.Sort,
		Search:  params.Search,
	}
	if q == nil {
		return page, nil
	}

	whereCount, _, countArgs := kittensLeaderboardWhereAndOrder(params, 1)
	if err := q.QueryRow(
		ctx,
		"SELECT COUNT(*) FROM minigame_kittens_leaderboard WHERE "+whereCount,
		countArgs...,
	).Scan(&page.Total); err != nil {
		return page, apperr.FromError(err)
	}
	if page.Total == 0 {
		return page, nil
	}

	whereList, orderClause, filterArgs := kittensLeaderboardWhereAndOrder(params, 3)
	queryArgs := append([]any{params.Limit, params.Offset}, filterArgs...)
	sql := fmt.Sprintf(
		`SELECT player_type, player_id, display_name, username, avatar_seed, avatar_url,
		        elo_rating, peak_elo, matches_played, wins, losses,
		        classic_wins, imploding_wins, chaos_wins,
		        defuses_used, nopes_played, combos_played,
		        current_streak, best_streak, last_played_at
		 FROM minigame_kittens_leaderboard
		 WHERE %s
		 ORDER BY %s
		 LIMIT $1 OFFSET $2`,
		whereList, orderClause,
	)
	rows, err := q.Query(ctx, sql, queryArgs...)
	if err != nil {
		return page, apperr.FromError(err)
	}
	defer rows.Close()

	idx := 0
	for rows.Next() {
		entry, scanErr := scanKittensLeaderboardRow(rows, params.Offset+idx+1)
		if scanErr != nil {
			return page, apperr.FromError(scanErr)
		}
		page.Entries = append(page.Entries, entry)
		idx++
	}
	if err := rows.Err(); err != nil {
		return page, apperr.FromError(err)
	}
	return page, nil
}

// QueryMyKittensLeaderboardEntry fetches the viewer's own Exploding Kittens leaderboard entry and exact rank.
func QueryMyKittensLeaderboardEntry(
	ctx context.Context,
	q base.DBTX,
	rawParams KittensLeaderboardQuery,
	playerType string,
	playerID uuid.UUID,
) (*KittensLeaderboardEntry, *apperr.AppError) {
	if q == nil || playerID == uuid.Nil || (playerType != "user" && playerType != "guest") {
		return nil, nil
	}
	params := rawParams.Normalize()
	if params.Filter == "member" && playerType != "user" {
		return nil, nil
	}
	if params.Filter == "guest" && playerType != "guest" {
		return nil, nil
	}

	row := q.QueryRow(
		ctx,
		`SELECT player_type, player_id, display_name, username, avatar_seed, avatar_url,
		        elo_rating, peak_elo, matches_played, wins, losses,
		        classic_wins, imploding_wins, chaos_wins,
		        defuses_used, nopes_played, combos_played,
		        current_streak, best_streak, last_played_at
		 FROM minigame_kittens_leaderboard
		 WHERE player_type = $1 AND player_id = $2`,
		playerType, playerID,
	)
	entry, err := scanKittensLeaderboardRow(row, 1)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.FromError(err)
	}
	if entry.MatchesPlayed <= 0 {
		return nil, nil
	}
	if params.Mode == "classic" && entry.ClassicWins <= 0 {
		return nil, nil
	}
	if params.Mode == "imploding" && entry.ImplodingWins <= 0 {
		return nil, nil
	}
	if params.Mode == "chaos" && entry.ChaosWins <= 0 {
		return nil, nil
	}

	rankParams := params
	rankParams.Search = ""
	whereClause, _, _ := kittensLeaderboardWhereAndOrder(rankParams, 4)

	var rankCond string
	var args []any
	switch params.Sort {
	case "wins":
		rankCond = "(wins > $1 OR (wins = $1 AND elo_rating > $2) OR (wins = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.Wins, entry.EloRating, playerID}
	case "chaos_wins":
		rankCond = "(chaos_wins > $1 OR (chaos_wins = $1 AND elo_rating > $2) OR (chaos_wins = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.ChaosWins, entry.EloRating, playerID}
	case "defuses_used":
		rankCond = "(defuses_used > $1 OR (defuses_used = $1 AND elo_rating > $2) OR (defuses_used = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.DefusesUsed, entry.EloRating, playerID}
	case "nopes_played":
		rankCond = "(nopes_played > $1 OR (nopes_played = $1 AND elo_rating > $2) OR (nopes_played = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.NopesPlayed, entry.EloRating, playerID}
	case "best_streak":
		rankCond = "(best_streak > $1 OR (best_streak = $1 AND elo_rating > $2) OR (best_streak = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.BestStreak, entry.EloRating, playerID}
	default:
		rankCond = "(elo_rating > $1 OR (elo_rating = $1 AND wins > $2) OR (elo_rating = $1 AND wins = $2 AND player_id < $3))"
		args = []any{entry.EloRating, entry.Wins, playerID}
	}

	var rank int
	rankSQL := fmt.Sprintf("SELECT 1 + COUNT(*) FROM minigame_kittens_leaderboard WHERE %s AND %s", whereClause, rankCond)
	if rErr := q.QueryRow(ctx, rankSQL, args...).Scan(&rank); rErr == nil {
		entry.Rank = rank
	}
	return &entry, nil
}

// QueryKittensMatchHistory returns recent finished Exploding Kittens matches for playerType + playerID.
func QueryKittensMatchHistory(
	ctx context.Context,
	q base.DBTX,
	playerType string,
	playerID uuid.UUID,
	limit, offset int,
) ([]KittensMatchHistoryItem, *apperr.AppError) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	out := []KittensMatchHistoryItem{}
	if q == nil || playerID == uuid.Nil || (playerType != "user" && playerType != "guest") {
		return out, nil
	}

	rows, err := q.Query(
		ctx,
		`SELECT m.id, m.room_code, m.mode, m.status, m.turns_played,
		        m.nopes_played, m.defuses_used,
		        m.winner_name, m.winner_player_type, m.duration_sec,
		        mp.seat_index, mp.avatar_id, mp.final_rank, mp.survived,
		        mp.defuses_used, mp.nopes_played, mp.combos_played, mp.cards_drawn,
		        mp.eliminated_by, mp.elo_before, mp.elo_after, mp.elo_delta, m.finished_at
		 FROM minigame_kittens_match_players mp
		 JOIN minigame_kittens_matches m ON m.id = mp.match_id
		 WHERE mp.player_type = $1 AND mp.player_id = $2
		 ORDER BY m.finished_at DESC, m.id DESC
		 LIMIT $3 OFFSET $4`,
		playerType, playerID, limit, offset,
	)
	if err != nil {
		return out, apperr.FromError(err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			item       KittensMatchHistoryItem
			matchID    uuid.UUID
			finishedAt time.Time
		)
		if err := rows.Scan(
			&matchID, &item.RoomCode, &item.Mode, &item.Status, &item.TurnsPlayed,
			&item.MatchNopes, &item.MatchDefuses,
			&item.WinnerName, &item.WinnerPlayerType, &item.DurationSec,
			&item.SeatIndex, &item.AvatarID, &item.FinalRank, &item.Survived,
			&item.DefusesUsed, &item.NopesPlayed, &item.CombosPlayed, &item.CardsDrawn,
			&item.EliminatedBy, &item.EloBefore, &item.EloAfter, &item.EloDelta, &finishedAt,
		); err != nil {
			return out, apperr.FromError(err)
		}
		item.ID = matchID.String()
		item.MatchID = matchID.String()
		item.Won = item.FinalRank == 1
		item.FinishedAt = base.FormatJSISO(finishedAt.UTC())
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return out, apperr.FromError(err)
	}
	return out, nil
}
